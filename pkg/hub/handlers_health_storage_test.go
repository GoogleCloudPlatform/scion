// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storageHealth runs the workspace_storage check, GET /readyz and GET /healthz
// on e's server and returns the check value, the readyz code and body, and
// the healthz status and workspace_storage value.
type storageHealth struct {
	check         string
	readyzCode    int
	readyzBody    string
	healthzStatus string
	healthzCheck  string
}

func (e *storageCleanupEnv) storageHealth(t *testing.T) storageHealth {
	t.Helper()
	var out storageHealth
	checks := map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	out.check = checks["workspace_storage"]
	rec := doRequest(t, e.srv, http.MethodGet, "/readyz", nil)
	out.readyzCode, out.readyzBody = rec.Code, rec.Body.String()
	rec = doRequest(t, e.srv, http.MethodGet, "/healthz", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var hz struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &hz), rec.Body.String())
	out.healthzStatus, out.healthzCheck = hz.Status, hz.Checks["workspace_storage"]
	return out
}

func (e *storageCleanupEnv) addProject(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, e.s.CreateProject(context.Background(), &store.Project{ID: tid(name), Slug: name, Name: name}))
}

func assertNotReady(t *testing.T, h storageHealth, want string) {
	t.Helper()
	assert.Equal(t, want, h.check)
	assert.Equal(t, http.StatusServiceUnavailable, h.readyzCode, "readyz body: %s", h.readyzBody)
	assert.Contains(t, h.readyzBody, "workspace storage not available")
	assert.Equal(t, HealthStatusUnhealthy, h.healthzStatus)
	assert.Equal(t, want, h.healthzCheck)
}

func assertReady(t *testing.T, h storageHealth) {
	t.Helper()
	assert.Equal(t, HealthStatusHealthy, h.check)
	assert.Equal(t, http.StatusOK, h.readyzCode, "readyz body: %s", h.readyzBody)
	assert.Equal(t, HealthStatusHealthy, h.healthzCheck)
}

// An nfs Hub whose share is not mounted (the mount point is empty) while it
// has projects is not ready: workspace_storage is unhealthy, /readyz 503,
// /healthz unhealthy.
func TestWorkspaceStorageHealth_NFSEmptyMountPoint_NotReady(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-empty-p")
	require.NoError(t, os.RemoveAll(e.subRoot))
	assertNotReady(t, e.storageHealth(t), workspaceStorageShareEmpty)
}

// A mounted share without the configured sub-path root, on a Hub with
// projects, is not ready either, with its own fixed text.
func TestWorkspaceStorageHealth_NFSMissingSubPathRoot_NotReady(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-noroot-p")
	require.NoError(t, os.RemoveAll(e.subRoot))
	require.NoError(t, os.MkdirAll(filepath.Join(e.share, "other-tree"), 0o755))
	assertNotReady(t, e.storageHealth(t), workspaceStorageNoTree)
}

// A share with its project tree is ready, and on nfs the tree is reported
// only through workspace_storage: there is no separate project_storage_tree
// key.
func TestWorkspaceStorageHealth_NFSHealthyShare_Ready(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-ok-p")
	assertReady(t, e.storageHealth(t))
	checks := e.srv.healthChecks(context.Background())
	_, has := checks[projectStorageTreeCheck]
	assert.False(t, has, "nfs reports the tree through workspace_storage only: %v", checks)
}

// A fresh Hub with no projects on an empty share stays ready: the project
// tree appears with the first project.
func TestWorkspaceStorageHealth_NFSFreshHubEmptyShare_Ready(t *testing.T) {
	e := newStorageCleanupEnv(t)
	require.NoError(t, os.RemoveAll(e.subRoot))
	entries, err := os.ReadDir(e.share)
	require.NoError(t, err)
	require.Empty(t, entries, "the share is empty")
	assertReady(t, e.storageHealth(t))
}

// A hung tree probe is bounded by workspaceHealthTimeout and reads as not
// ready; repeated checks join the one in-flight probe instead of starting
// another.
func TestWorkspaceStorageHealth_NFSHungTreeProbe_BoundedSingleInFlight(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-hung-p")
	var calls atomic.Int32
	release := make(chan struct{})
	prevProbe, prevTimeout := projectTreeHealthProbe, workspaceHealthTimeout
	projectTreeHealthProbe = func(projectfs.Layout) error { calls.Add(1); <-release; return nil }
	workspaceHealthTimeout = 50 * time.Millisecond
	t.Cleanup(func() { close(release); projectTreeHealthProbe, workspaceHealthTimeout = prevProbe, prevTimeout })

	for i := 0; i < 3; i++ {
		start := time.Now()
		checks := map[string]string{}
		e.srv.checkWorkspaceStorageHealth(checks)
		assert.Less(t, time.Since(start), 4*workspaceHealthTimeout, "the check is bounded")
		assert.Equal(t, workspaceStorageTreeTimedOut, checks["workspace_storage"])
	}
	assert.Equal(t, int32(1), calls.Load(), "one in-flight tree probe across repeated checks")
	rec := doRequest(t, e.srv, http.MethodGet, "/readyz", nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, int32(1), calls.Load(), "readyz joins the same in-flight probe")
}

// The workspace_storage values and the /readyz body never carry the host
// base, the mount root or the configured sub-path value (/healthz and
// /readyz are unauthenticated).
func TestWorkspaceStorageHealth_NFSTextsArePathFree(t *testing.T) {
	e := newStorageCleanupEnv(t)
	const subPath = "zq7-subpath-value"
	e.srv.config.ProjectStorageConfig.NFS.SubPathRoot = subPath
	subRoot := filepath.Join(e.share, subPath)
	require.NoError(t, os.MkdirAll(subRoot, 0o755))
	require.NoError(t, os.RemoveAll(e.subRoot))
	e.addProject(t, "ws-text-p")
	mountRoot := e.srv.config.ProjectStorageConfig.NFS.MountRoot
	forbidden := []string{e.share, mountRoot, subPath, e.home}

	var seen []string
	collect := func() {
		h := e.storageHealth(t)
		seen = append(seen, h.check, h.readyzBody, h.healthzCheck)
	}
	collect() // healthy
	require.NoError(t, os.RemoveAll(subRoot))
	collect() // empty or not mounted
	require.NoError(t, os.MkdirAll(filepath.Join(e.share, "other"), 0o755))
	collect() // no project tree
	prevProbe := projectTreeHealthProbe
	projectTreeHealthProbe = func(projectfs.Layout) error { return errors.New("probe failed at " + subRoot) }
	t.Cleanup(func() { projectTreeHealthProbe = prevProbe })
	collect() // could not be checked
	assert.Contains(t, seen, workspaceStorageTreeError)
	for _, v := range seen {
		for _, f := range forbidden {
			assert.NotContains(t, v, f)
		}
	}
}

// The mount stat and the tree probe share ONE deadline: a stat that takes
// about 70% of the timeout followed by a hung tree probe ends at about 1x
// the timeout, not 2x.
func TestWorkspaceStorageHealth_NFSSharedDeadline(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-deadline-p")
	release := make(chan struct{})
	prevStat, prevProbe, prevTimeout := workspaceHealthStat, projectTreeHealthProbe, workspaceHealthTimeout
	workspaceHealthTimeout = time.Second
	workspaceHealthStat = func(p string) (os.FileInfo, error) { time.Sleep(700 * time.Millisecond); return os.Stat(p) }
	projectTreeHealthProbe = func(projectfs.Layout) error { <-release; return nil }
	t.Cleanup(func() {
		close(release)
		workspaceHealthStat, projectTreeHealthProbe, workspaceHealthTimeout = prevStat, prevProbe, prevTimeout
	})

	start := time.Now()
	checks := map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	elapsed := time.Since(start)
	assert.Equal(t, workspaceStorageTreeTimedOut, checks["workspace_storage"])
	assert.Less(t, elapsed, 1500*time.Millisecond, "one shared deadline (about 1x the timeout), not 2x")
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "the tree probe waits out the rest of the deadline")
}

// A probe that finished is not reused: the next check starts a new probe,
// and its value follows the new result.
func TestWorkspaceStorageHealth_NFSReprobeAfterCompletedProbe(t *testing.T) {
	e := newStorageCleanupEnv(t)
	e.addProject(t, "ws-reprobe-p")
	var calls atomic.Int32
	release := make(chan struct{})
	finished := make(chan struct{})
	prevProbe, prevTimeout := projectTreeHealthProbe, workspaceHealthTimeout
	workspaceHealthTimeout = 50 * time.Millisecond
	projectTreeHealthProbe = func(projectfs.Layout) error {
		if calls.Add(1) == 1 {
			<-release
			defer close(finished)
		}
		return nil
	}
	t.Cleanup(func() { projectTreeHealthProbe, workspaceHealthTimeout = prevProbe, prevTimeout })

	checks := map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	require.Equal(t, workspaceStorageTreeTimedOut, checks["workspace_storage"])

	close(release)
	<-finished
	// The probe goroutine removes its in-flight entry before it closes done;
	// wait until that entry is gone.
	require.Eventually(t, func() bool {
		empty := true
		projectTreeProbesInFlight.Range(func(any, any) bool { empty = false; return false })
		return empty
	}, 2*time.Second, 5*time.Millisecond)

	checks = map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	assert.Equal(t, int32(2), calls.Load(), "a completed probe is not reused")
	assert.Equal(t, HealthStatusHealthy, checks["workspace_storage"], "the value follows the new result")
}

// listProjectsFaultStore fails ListProjects while its switch is armed; with
// block set it blocks until the context is done instead.
type listProjectsFaultStore struct {
	store.Store
	fault *storeFaultSwitch
	block bool
}

var errListProjectsFault = errors.New("injected list projects fault")

func (w *listProjectsFaultStore) ListProjects(ctx context.Context, f store.ProjectFilter, o store.ListOptions) (*store.ListResult[store.Project], error) {
	if !w.fault.Active() {
		return w.Store.ListProjects(ctx, f, o)
	}
	if w.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errListProjectsFault
}

// A project-list read that blocks fails closed within the bound: the store
// read gets only the rest of the shared deadline.
func TestWorkspaceStorageHealth_NFSBlockingStoreFailsClosedWithinBound(t *testing.T) {
	e := newStorageCleanupEnv(t)
	failing, fault := installStoreFault(t, e.srv, func(inner store.Store, f *storeFaultSwitch) *listProjectsFaultStore {
		return &listProjectsFaultStore{Store: inner, fault: f}
	})
	failing.block = true
	prevTimeout := workspaceHealthTimeout
	workspaceHealthTimeout = 500 * time.Millisecond
	t.Cleanup(func() { workspaceHealthTimeout = prevTimeout })
	require.NoError(t, os.RemoveAll(e.subRoot))
	fault.Arm()

	start := time.Now()
	checks := map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	assert.Equal(t, workspaceStorageShareEmpty, checks["workspace_storage"], "fails closed")
	assert.Less(t, time.Since(start), 750*time.Millisecond, "bounded by the shared deadline")
}

// A store error while deciding whether the Hub has projects fails closed: an
// empty share then reads as not mounted, not as a fresh Hub.
func TestWorkspaceStorageHealth_NFSStoreErrorFailsClosed(t *testing.T) {
	e := newStorageCleanupEnv(t)
	_, fault := installStoreFault(t, e.srv, func(inner store.Store, f *storeFaultSwitch) *listProjectsFaultStore {
		return &listProjectsFaultStore{Store: inner, fault: f}
	})
	require.NoError(t, os.RemoveAll(e.subRoot))
	fault.Arm()
	checks := map[string]string{}
	e.srv.checkWorkspaceStorageHealth(checks)
	assert.Equal(t, workspaceStorageShareEmpty, checks["workspace_storage"])
}

// The shared backends other than nfs keep the non-critical
// project_storage_tree key, and a missing tree there leaves the Hub ready.
func TestWorkspaceStorageHealth_CloudRunVolumeKeepsProjectStorageTree(t *testing.T) {
	e := newStorageCleanupEnv(t)
	prev := volumeMountBase
	volumeMountBase = t.TempDir()
	t.Cleanup(func() { volumeMountBase = prev })
	require.NoError(t, os.MkdirAll(filepath.Join(volumeMountBase, "vol"), 0o755))
	e.srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend:        "cloudrun-volume",
		CloudRunVolume: &config.V1CloudRunVolumeConfig{VolumeName: "vol"},
	}
	e.addProject(t, "ws-crv-p")
	checks := e.srv.healthChecks(context.Background())
	assert.Equal(t, HealthStatusHealthy, checks["workspace_storage"])
	assert.True(t, strings.HasPrefix(checks[projectStorageTreeCheck], "degraded:"), "got %q", checks[projectStorageTreeCheck])
	assert.False(t, criticalHealthChecks[projectStorageTreeCheck])
	rec := doRequest(t, e.srv, http.MethodGet, "/readyz", nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

type storageWarnRecord struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

type storageWarnHandler struct {
	mu      sync.Mutex
	records []storageWarnRecord
}

func (h *storageWarnHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *storageWarnHandler) Handle(_ context.Context, r slog.Record) error {
	rec := storageWarnRecord{
		level:   r.Level,
		message: r.Message,
		attrs:   make(map[string]string),
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}
func (h *storageWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *storageWarnHandler) WithGroup(string) slog.Handler      { return h }

func (h *storageWarnHandler) storageWarns() []storageWarnRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []storageWarnRecord
	for _, r := range h.records {
		if r.level == slog.LevelWarn && r.message == "Shared project storage is not visible at startup" {
			out = append(out, r)
		}
	}
	return out
}

func captureStorageWarns(t *testing.T) *storageWarnHandler {
	t.Helper()
	h := &storageWarnHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

func TestStartupWarn_SharedProjectStorageNotVisible(t *testing.T) {
	t.Run("not visible empty share logs one WARN without mount options and leaves readyz 503", func(t *testing.T) {
		e := newStorageCleanupEnv(t)
		e.srv.config.ProjectStorageConfig.NFS.MountOptions = "vers=3,hard,secret-mount-opt=xyz"
		e.addProject(t, "startup-warn-empty")
		require.NoError(t, os.RemoveAll(e.subRoot))

		h := captureStorageWarns(t)
		e.srv.warnSharedProjectStorageNotVisible(context.Background())

		warns := h.storageWarns()
		require.Len(t, warns, 1, "expected exactly one startup WARN when share is not visible")
		assert.Equal(t, "nfs", warns[0].attrs["backend"])
		assert.Equal(t, e.share, warns[0].attrs["path"])
		assert.NotEmpty(t, warns[0].attrs["reason"])
		for _, v := range warns[0].attrs {
			assert.NotContains(t, v, "secret-mount-opt")
			assert.NotContains(t, v, "vers=3")
		}

		// /readyz behaviour is unchanged (still 503).
		assertNotReady(t, e.storageHealth(t), workspaceStorageShareEmpty)
	})

	t.Run("missing mount point logs one WARN", func(t *testing.T) {
		e := newStorageCleanupEnv(t)
		require.NoError(t, os.RemoveAll(e.share))

		h := captureStorageWarns(t)
		e.srv.warnSharedProjectStorageNotVisible(context.Background())

		warns := h.storageWarns()
		require.Len(t, warns, 1, "expected exactly one startup WARN when mount point is missing")
		assert.Equal(t, "nfs", warns[0].attrs["backend"])
		assert.Equal(t, e.share, warns[0].attrs["path"])
		assert.Equal(t, "mount not available", warns[0].attrs["reason"])
	})

	t.Run("visible share logs no WARN and stays ready", func(t *testing.T) {
		e := newStorageCleanupEnv(t)
		e.addProject(t, "startup-warn-ok")

		h := captureStorageWarns(t)
		e.srv.warnSharedProjectStorageNotVisible(context.Background())

		assert.Empty(t, h.storageWarns(), "no startup WARN when share is visible")
		assertReady(t, e.storageHealth(t))
	})

	t.Run("local storage logs no WARN", func(t *testing.T) {
		e := newStorageCleanupEnv(t)
		e.srv.config.ProjectStorageConfig = nil

		h := captureStorageWarns(t)
		e.srv.warnSharedProjectStorageNotVisible(context.Background())

		assert.Empty(t, h.storageWarns(), "no startup WARN on local storage")
	})

	t.Run("StartBackgroundServices invokes startup visibility warning", func(t *testing.T) {
		e := newStorageCleanupEnv(t)
		e.addProject(t, "startup-warn-bg")
		require.NoError(t, os.RemoveAll(e.subRoot))

		promoteDone := make(chan struct{})
		e.srv.legacyProvisionPromoteFn = func(pctx context.Context) legacyPromotionCounts {
			defer close(promoteDone)
			return e.srv.promoteLegacyProvisionMarkers(pctx)
		}

		h := captureStorageWarns(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer shutdownCancel()
			assert.NoError(t, e.srv.Shutdown(shutdownCtx))
			assert.NoError(t, shutdownCtx.Err(), "timed out waiting for server shutdown")
			// Wait for the unjoined shared-storage startup passes to finish
			// before newStorageCleanupEnv's store Close and t.TempDir cleanup run.
			select {
			case <-promoteDone:
			case <-time.After(10 * time.Second):
				t.Errorf("timed out waiting for legacy provision promotion to stop")
			}
			assert.Eventually(t, func() bool {
				logs := e.logs.String()
				return strings.Contains(logs, "project configuration identity: pass finished") ||
					strings.Contains(logs, "project configuration identity: pass stopped before all projects were reached")
			}, 10*time.Second, 5*time.Millisecond, "timed out waiting for project configuration identity pass to stop")
			assert.Eventually(t, func() bool {
				e.srv.storageMigrationNotice.mu.Lock()
				defer e.srv.storageMigrationNotice.mu.Unlock()
				return !e.srv.storageMigrationNotice.running &&
					(e.srv.storageMigrationNotice.key != "" || !e.srv.storageMigrationNotice.failedAt.IsZero())
			}, 10*time.Second, 5*time.Millisecond, "timed out waiting for storage migration notice plan to stop")
		})
		e.srv.StartBackgroundServices(ctx)

		warns := h.storageWarns()
		require.Len(t, warns, 1, "StartBackgroundServices must log one startup WARN when share is not visible")
		assert.Equal(t, e.share, warns[0].attrs["path"])
	})
}
