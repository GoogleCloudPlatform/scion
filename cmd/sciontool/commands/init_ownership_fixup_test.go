/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/services"
)

type capturedLogRecord struct {
	msg   string
	attrs map[string]any
}

type capturingSlogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingSlogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingSlogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *capturingSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingSlogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingSlogHandler) find(msg string) (capturedLogRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.msg == msg {
			return r, true
		}
	}
	return capturedLogRecord{}, false
}

func captureSlog(t *testing.T) *capturingSlogHandler {
	t.Helper()
	h := &capturingSlogHandler{}
	orig := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(orig) })
	return h
}

func TestPostPreStartOwnershipFixup_SkipsWalkWhenNoRootHook(t *testing.T) {
	origGeteuid, origChown := postPreStartGeteuid, runChownTreeRootOwned
	t.Cleanup(func() { postPreStartGeteuid, runChownTreeRootOwned = origGeteuid, origChown })

	workspace := t.TempDir()
	agentHome := t.TempDir()
	t.Setenv("SCION_WORKSPACE_PATH", workspace)

	var chownCalls int
	postPreStartGeteuid = func() int { return 0 }
	runChownTreeRootOwned = func(root string, uid, gid int, requirePrivilegeDrop bool) (int, int, error) {
		chownCalls++
		return 10, 1, nil
	}

	logs := captureSlog(t)
	postPreStartOwnershipFixup(1000, 1001, agentHome, true, false)

	if chownCalls != 0 {
		t.Fatalf("runChownTreeRootOwned called %d times, want 0 when no pre-start hook ran as root", chownCalls)
	}
	rec, ok := logs.find("sciontool init: ownership fixup skipped")
	if !ok {
		t.Fatalf("expected slog message %q, got %+v", "sciontool init: ownership fixup skipped", logs.records)
	}
	if got := rec.attrs["reason"]; got != "no_root_pre_start_hook" {
		t.Errorf("skip log reason = %v, want %q", got, "no_root_pre_start_hook")
	}
}

func TestPostPreStartOwnershipFixup_WalksAndLogsCountsAndTimingWhenRootHookRan(t *testing.T) {
	origGeteuid, origChown := postPreStartGeteuid, runChownTreeRootOwned
	t.Cleanup(func() { postPreStartGeteuid, runChownTreeRootOwned = origGeteuid, origChown })

	workspace := t.TempDir()
	agentHome := t.TempDir()
	t.Setenv("SCION_WORKSPACE_PATH", workspace)

	var walkedDirs []string
	postPreStartGeteuid = func() int { return 0 }
	runChownTreeRootOwned = func(root string, uid, gid int, requirePrivilegeDrop bool) (int, int, error) {
		walkedDirs = append(walkedDirs, root)
		if root == workspace {
			return 12, 3, nil
		}
		return 8, 2, nil
	}

	logs := captureSlog(t)
	postPreStartOwnershipFixup(1000, 1001, agentHome, true, true)

	wantDirs := []string{workspace, agentHome}
	if !reflect.DeepEqual(walkedDirs, wantDirs) {
		t.Fatalf("walked dirs = %v, want %v", walkedDirs, wantDirs)
	}

	rec, ok := logs.find("sciontool init: ownership fixup complete")
	if !ok {
		t.Fatalf("expected slog message %q, got %+v", "sciontool init: ownership fixup complete", logs.records)
	}
	elapsed, ok := rec.attrs["elapsed_ms"].(int64)
	if !ok || elapsed < 0 {
		t.Errorf("elapsed_ms = %T(%v), want non-negative int64", rec.attrs["elapsed_ms"], rec.attrs["elapsed_ms"])
	}
	if got := rec.attrs["walked"]; got != int64(20) {
		t.Errorf("walked = %T(%v), want int64(20)", got, got)
	}
	if got := rec.attrs["changed"]; got != int64(5) {
		t.Errorf("changed = %T(%v), want int64(5)", got, got)
	}
}

// TestRunInit_OwnershipWalkSkippedWithoutRootHook_ResolveWorkingDirStillRuns
// pins both the skip path and the ResolveWorkingDir invariant when no
// pre-start hook ran as root: chownTreeRootOwned is never invoked, the skip is
// logged, and ResolveWorkingDir still runs after clone and before sidecars.
func TestRunInit_OwnershipWalkSkippedWithoutRootHook_ResolveWorkingDirStillRuns(t *testing.T) {
	t.Setenv("SCION_HARNESS", "")
	t.Setenv("SCION_HOOKS_DIR", t.TempDir())
	workspace := t.TempDir()
	agentHome := t.TempDir()
	t.Setenv("SCION_WORKSPACE_PATH", workspace)
	setupRunInitAsRootlessScion(t, agentHome)
	writeServicesYAML(t, agentHome)

	origSetup, origGeteuid, origChown := runSetupHostUser, postPreStartGeteuid, runChownTreeRootOwned
	t.Cleanup(func() {
		runSetupHostUser = origSetup
		postPreStartGeteuid = origGeteuid
		runChownTreeRootOwned = origChown
	})
	runSetupHostUser = func(bool) (int, int, bool) { return 1000, 1000, false }
	postPreStartGeteuid = func() int { return 0 }

	var order []string
	var chownCalls int
	var logs *capturingSlogHandler
	runChownTreeRootOwned = func(root string, uid, gid int, requirePrivilegeDrop bool) (int, int, error) {
		chownCalls++
		order = append(order, "chown")
		return 1, 0, nil
	}
	withRunGitCloneWorkspace(t, func(uid, gid int, home string, requirePrivilegeDrop bool) error {
		// Install slog capture after RunInit's log.Init() has configured the
		// default slog handler, so capture works regardless of test order.
		logs = captureSlog(t)
		order = append(order, "clone")
		return nil
	})
	withRunServicesStart(t, func(_ context.Context, _ *services.Manager, _ []api.ServiceSpec, _, _ int, _ string, _ bool) error {
		order = append(order, "sidecars")
		return nil
	})

	resolvedDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	opts := InitRunOptions{
		DisableTermSignalForwarding: true,
		WorkingDir:                  "/this-directory-must-never-be-used",
		ResolveWorkingDir: func() (string, error) {
			order = append(order, "resolve")
			return resolvedDir, nil
		},
	}

	// Exit code is ignored here: targetUID=1000 causes supervisor.Run to fail
	// with EPERM in an unprivileged test process, well after clone, pre-start,
	// ownership fixup, ResolveWorkingDir, and sidecars have all completed.
	_ = RunInit([]string{"sh", "-c", "true"}, opts)

	if chownCalls != 0 {
		t.Fatalf("runChownTreeRootOwned called %d times, want 0 when no pre-start hook ran as root", chownCalls)
	}
	wantOrder := []string{"clone", "resolve", "sidecars"}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("call order = %v, want %v", order, wantOrder)
	}
	if _, ok := logs.find("sciontool init: ownership fixup skipped"); !ok {
		t.Errorf("expected slog message %q during RunInit, got %+v", "sciontool init: ownership fixup skipped", logs.records)
	}
}

// TestRunInit_OwnershipWalkRunsBeforeResolveWorkingDirWhenRootHookRan pins the
// ResolveWorkingDir ordering invariant end-to-end when a root pre-start hook
// actually runs: the real postPreStartOwnershipFixup walks workspace and home
// BEFORE ResolveWorkingDir is called and logs timing and counts.
func TestRunInit_OwnershipWalkRunsBeforeResolveWorkingDirWhenRootHookRan(t *testing.T) {
	t.Setenv("SCION_HARNESS", "")
	hooksDir := t.TempDir()
	preStartDir := filepath.Join(hooksDir, "pre-start.d")
	if err := os.MkdirAll(preStartDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(preStartDir, "10-root-hook"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("SCION_HOOKS_DIR", hooksDir)

	workspace := t.TempDir()
	agentHome := t.TempDir()
	t.Setenv("SCION_WORKSPACE_PATH", workspace)
	setupRunInitAsRootlessScion(t, agentHome)
	writeServicesYAML(t, agentHome)

	origSetup, origGeteuid, origChown := runSetupHostUser, postPreStartGeteuid, runChownTreeRootOwned
	t.Cleanup(func() {
		runSetupHostUser = origSetup
		postPreStartGeteuid = origGeteuid
		runChownTreeRootOwned = origChown
	})
	runSetupHostUser = func(bool) (int, int, bool) { return 1000, 1000, false }
	postPreStartGeteuid = func() int { return 0 }

	var order []string
	var logs *capturingSlogHandler
	runChownTreeRootOwned = func(root string, uid, gid int, requirePrivilegeDrop bool) (int, int, error) {
		order = append(order, "chown:"+root)
		return 5, 1, nil
	}
	withRunGitCloneWorkspace(t, func(uid, gid int, home string, requirePrivilegeDrop bool) error {
		logs = captureSlog(t)
		order = append(order, "clone")
		return nil
	})
	withRunServicesStart(t, func(_ context.Context, _ *services.Manager, _ []api.ServiceSpec, _, _ int, _ string, _ bool) error {
		order = append(order, "sidecars")
		return nil
	})

	resolvedDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	opts := InitRunOptions{
		DisableTermSignalForwarding: true,
		WorkingDir:                  "/this-directory-must-never-be-used",
		ResolveWorkingDir: func() (string, error) {
			order = append(order, "resolve")
			return resolvedDir, nil
		},
	}

	// Exit code is ignored here for the same reason as above.
	_ = RunInit([]string{"sh", "-c", "true"}, opts)

	wantOrder := []string{"clone", "chown:" + workspace, "chown:" + agentHome, "resolve", "sidecars"}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("call order = %v, want %v (ownership walk must run before ResolveWorkingDir when a root pre-start hook ran)", order, wantOrder)
	}
	rec, ok := logs.find("sciontool init: ownership fixup complete")
	if !ok {
		t.Fatalf("expected slog message %q during RunInit, got %+v", "sciontool init: ownership fixup complete", logs.records)
	}
	if got := rec.attrs["walked"]; got != int64(10) {
		t.Errorf("walked = %T(%v), want int64(10)", got, got)
	}
	if got := rec.attrs["changed"]; got != int64(2) {
		t.Errorf("changed = %T(%v), want int64(2)", got, got)
	}
	if elapsed, ok := rec.attrs["elapsed_ms"].(int64); !ok || elapsed < 0 {
		t.Errorf("elapsed_ms = %T(%v), want non-negative int64", rec.attrs["elapsed_ms"], rec.attrs["elapsed_ms"])
	}
}
