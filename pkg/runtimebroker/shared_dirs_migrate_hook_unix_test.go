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

//go:build unix

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs/migrate"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func newTestLogBuffer() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})), &buf
}

// TestMigrateLocalSharedDirs_SymlinksListedInDryRunAndReport verifies that
// symbolic links inside node-local shared directories are never copied, that a
// dry run changes nothing on disk while listing every symbolic link that will
// not be copied, and that the startup migration report names every skipped
// link (not just a refused count).
func TestMigrateLocalSharedDirs_SymlinksListedInDryRunAndReport(t *testing.T) {
	f := newSharedRootFixture(t, true)
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	legacy := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs")
	if err := os.MkdirAll(filepath.Join(legacy, "scratchpad", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "scratchpad", "notes.txt"), []byte("from broker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(legacy, "scratchpad", "latest.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(legacy, "scratchpad", "sub", "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(legacy, "links-only"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.txt", filepath.Join(legacy, "links-only", "dangling.md")); err != nil {
		t.Fatal(err)
	}

	// Dry run: changes nothing on disk and lists every symbolic link that will not be copied.
	dryRes, err := f.srv.migrateLocalSharedDirsOpts(context.Background(), migrate.Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	dryLogger, dryBuf := newTestLogBuffer()
	logSharedDirsMigrationResults(dryLogger, dryRes)

	if _, err := os.Stat(filepath.Join(f.root, "shared-dirs")); !os.IsNotExist(err) {
		t.Fatalf("dry run created shared-dirs on share (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "provision")); !os.IsNotExist(err) {
		t.Fatalf("dry run created provision state dir on share (err=%v)", err)
	}
	for _, want := range []string{
		"outcome=would-merge",
		"latest.md (symlink)",
		"sub/escape.txt (symlink)",
		"dangling.md (symlink)",
	} {
		if !strings.Contains(dryBuf.String(), want) {
			t.Fatalf("dry-run report lacks %q:\n%s", want, dryBuf.String())
		}
	}

	// Real startup migration: copies regular files, skips symlinks, and names every skipped link.
	res, err := f.srv.migrateLocalSharedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runLogger, runBuf := newTestLogBuffer()
	logSharedDirsMigrationResults(runLogger, res)

	shared := filepath.Join(f.root, "shared-dirs")
	got, err := os.ReadFile(filepath.Join(shared, "scratchpad", "notes.txt"))
	if err != nil || string(got) != "from broker" {
		t.Fatalf("notes.txt = (%q, %v), want %q", got, err, "from broker")
	}
	for _, skipped := range []string{
		filepath.Join(shared, "scratchpad", "latest.md"),
		filepath.Join(shared, "scratchpad", "sub", "escape.txt"),
		filepath.Join(shared, "links-only", "dangling.md"),
	} {
		if _, err := os.Lstat(skipped); !os.IsNotExist(err) {
			t.Fatalf("symlink %s should not exist on target, got err=%v", skipped, err)
		}
	}
	for _, want := range []string{
		"outcome=merged",
		"level=WARN",
		"latest.md (symlink)",
		"sub/escape.txt (symlink)",
		"dangling.md (symlink)",
		".migrated-",
	} {
		if !strings.Contains(runBuf.String(), want) {
			t.Fatalf("migration report lacks %q:\n%s", want, runBuf.String())
		}
	}
}

// TestMigrateLocalSharedDirs_SymlinkedPathComponentsRefusedAndReported checks
// that a symbolic link at project-configs/<slug>__<id8>, at its shared-dirs
// directory, or at shared-dirs/<name> refuses that move without following the
// link and is named in the migration report.
func TestMigrateLocalSharedDirs_SymlinkedPathComponentsRefusedAndReported(t *testing.T) {
	t.Run("shared-dir leaf is symlink", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "a.txt"), []byte("SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
		sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs")
		if err := os.MkdirAll(sdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(sdDir, "scratchpad")); err != nil {
			t.Fatal(err)
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		logger, buf := newTestLogBuffer()
		logSharedDirsMigrationResults(logger, res)
		if !strings.Contains(buf.String(), "scratchpad") || !strings.Contains(buf.String(), "symlink") {
			t.Fatalf("report did not name symlinked shared-dir leaf:\n%s", buf.String())
		}
		if _, err := os.Lstat(filepath.Join(f.root, "shared-dirs", "scratchpad")); !os.IsNotExist(err) {
			t.Fatalf("target created for symlinked shared-dir leaf: %v", err)
		}
	})

	t.Run("shared-dirs parent is symlink", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir() // empty outside dir: os.ReadDir would silently see 0 entries if followed
		cfgDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(cfgDir, "shared-dirs")); err != nil {
			t.Fatal(err)
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		logger, buf := newTestLogBuffer()
		logSharedDirsMigrationResults(logger, res)
		if !strings.Contains(buf.String(), "shared-dirs") || !strings.Contains(buf.String(), "symlink") {
			t.Fatalf("report did not name symlinked shared-dirs directory:\n%s", buf.String())
		}
	})

	t.Run("project-configs entry is symlink", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		root := filepath.Join(globalDir, config.ProjectConfigsDir)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "web__0f9e8d7c")); err != nil {
			t.Fatal(err)
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		logger, buf := newTestLogBuffer()
		logSharedDirsMigrationResults(logger, res)
		if !strings.Contains(buf.String(), "web__0f9e8d7c") || !strings.Contains(buf.String(), "symlink") {
			t.Fatalf("report did not name symlinked project-configs entry:\n%s", buf.String())
		}
	})
}

// The broker start hook moves shared dirs it kept node-local
// (~/.scion/project-configs/<slug>__<id8>/shared-dirs/<name>) into the
// project's shared-dir leaves on the share: copy-only, never overwriting,
// the source kept as .migrated-<ts>; a second run moves nothing; projects
// not on the share are left alone.
func TestMigrateLocalSharedDirs(t *testing.T) {
	f := newSharedRootFixture(t, true)
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs")
	other := filepath.Join(globalDir, config.ProjectConfigsDir, "other__11111111", "shared-dirs", "scratchpad", "keep.txt")
	for path, content := range map[string]string{
		filepath.Join(legacy, "scratchpad", "notes.txt"): "from broker",
		filepath.Join(legacy, "scratchpad", "clash.txt"): "broker version",
		filepath.Join(legacy, "data", "d.txt"):           "data",
		other:                                            "other project",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shared := filepath.Join(f.root, "shared-dirs")
	if err := os.MkdirAll(filepath.Join(shared, "scratchpad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "scratchpad", "clash.txt"), []byte("share version"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := f.srv.migrateLocalSharedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Failed() {
			t.Fatalf("move failed: %+v", r)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(shared, "scratchpad", "notes.txt"): "from broker",
		filepath.Join(shared, "scratchpad", "clash.txt"): "share version",
		filepath.Join(shared, "data", "d.txt"):           "data",
		other:                                            "other project",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s = (%q, %v), want %q", path, got, err, want)
		}
	}
	kept, _ := filepath.Glob(filepath.Join(legacy, "scratchpad.migrated-*", "clash.txt"))
	if len(kept) != 1 {
		t.Errorf("the source must be kept as .migrated-<ts> with its conflicting file, got %v", kept)
	}

	res, err = f.srv.migrateLocalSharedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Moved() || r.Failed() {
			t.Errorf("second run: %+v, want no moves", r)
		}
	}
}

// The hook does nothing on a broker whose shared dirs are not on a shared
// Layout, and refuses (retrying at the next start) when the share is not
// mounted.
func TestMigrateLocalSharedDirs_Preconditions(t *testing.T) {
	setupTestScionEnv(t)
	srv, _ := newSharedLayoutServer(t, projectfs.Layout{Backend: projectfs.BackendLocal})
	if res, err := srv.migrateLocalSharedDirs(context.Background()); err != nil || res != nil {
		t.Fatalf("local layout: (%v, %v), want nothing", res, err)
	}
	f := newSharedRootFixture(t, true)
	if err := os.RemoveAll(f.layout.HostBase); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.migrateLocalSharedDirs(context.Background()); err == nil {
		t.Fatal("an unmounted share must refuse")
	}
}

// inspectableMockRuntime extends scionrt.MockRuntime with scionrt.MountInspector
// for testing shared-dir bind-mount inspection and deferral.
type inspectableMockRuntime struct {
	*scionrt.MockRuntime
	mu          sync.Mutex
	inspectFunc func(ctx context.Context, id string) (scionrt.InspectedBinds, error)
}

func (r *inspectableMockRuntime) InspectBindMounts(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
	r.mu.Lock()
	fn := r.inspectFunc
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, id)
	}
	return scionrt.InspectedBinds{ReportedKnown: true}, nil
}

func encodeBindLabel(t *testing.T, binds []scionrt.BindMount) string {
	t.Helper()
	b, err := json.Marshal(binds)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func TestMigrateLocalSharedDirs_DeferBoundDirAndMigrateUnbound(t *testing.T) {
	f := newSharedRootFixture(t, true)
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs")
	for path, content := range map[string]string{
		filepath.Join(legacy, "scratchpad", "notes.txt"): "bound-notes",
		filepath.Join(legacy, "scratch", "ok.txt"):       "sibling-prefix-not-bound",
		filepath.Join(legacy, "data", "d.txt"):           "unbound-data",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	scratchpadSrc := filepath.Join(legacy, "scratchpad")
	rt := &inspectableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{
					{
						ID:          "agent-1",
						Name:        "dev-1",
						ContainerID: "abcdef1234567890",
						Phase:       "running",
						ProjectID:   filepath.Base(f.root),
						Labels:      map[string]string{"scion.name": "dev-1"},
					},
					{
						// Stopped container binding data must NOT defer data.
						ID:          "agent-stopped",
						Name:        "stopped-1",
						ContainerID: "1111222233334444",
						Phase:       "stopped",
						ProjectID:   filepath.Base(f.root),
						Labels:      map[string]string{"scion.name": "stopped-1"},
					},
					{
						// Non-scion container must be ignored.
						ContainerID: "9999888877776666",
						Phase:       "running",
						Labels:      map[string]string{},
					},
				}, nil
			},
		},
		inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
			if id == "abcdef1234567890" {
				return scionrt.InspectedBinds{
					ReportedKnown: true,
					Reported: []scionrt.BindMount{
						// Docker Desktop /host_mnt prefix should still match.
						{Source: "/host_mnt" + scratchpadSrc, Destination: "/scion-volumes/scratchpad"},
					},
				}, nil
			}
			return scionrt.InspectedBinds{
				ReportedKnown: true,
				Reported: []scionrt.BindMount{
					{Source: filepath.Join(legacy, "data"), Destination: "/scion-volumes/data"},
				},
			}, nil
		},
	}
	f.srv.runtime = rt

	res, err := f.srv.migrateLocalSharedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var deferredRes *migrate.Result
	for i := range res {
		if res[i].Outcome == migrate.OutcomeDeferred {
			deferredRes = &res[i]
		}
	}
	if deferredRes == nil {
		t.Fatalf("expected OutcomeDeferred for bound scratchpad, got %+v", res)
	}
	if !strings.HasSuffix(deferredRes.Source, "scratchpad") {
		t.Fatalf("deferred source = %q, want scratchpad", deferredRes.Source)
	}
	if len(deferredRes.AffectedAgents) != 1 || deferredRes.AffectedAgents[0].Name != "dev-1" || deferredRes.AffectedAgents[0].Runtime != "docker" {
		t.Fatalf("AffectedAgents = %+v, want [dev-1/docker]", deferredRes.AffectedAgents)
	}

	// Bound source must remain untouched on disk (no .migrated backup, no target created).
	if got, err := os.ReadFile(filepath.Join(scratchpadSrc, "notes.txt")); err != nil || string(got) != "bound-notes" {
		t.Fatalf("bound scratchpad source modified: (%q, %v)", got, err)
	}
	if backups, _ := filepath.Glob(filepath.Join(legacy, "scratchpad.migrated-*")); len(backups) != 0 {
		t.Fatalf("bound scratchpad must not be renamed to .migrated-*, got %v", backups)
	}
	if _, err := os.Stat(filepath.Join(f.root, "shared-dirs", "scratchpad")); !os.IsNotExist(err) {
		t.Fatalf("bound scratchpad target must not be created, err=%v", err)
	}

	// Unbound "scratch" (path-boundary check vs "scratchpad") and "data" must migrate.
	for path, want := range map[string]string{
		filepath.Join(f.root, "shared-dirs", "scratch", "ok.txt"): "sibling-prefix-not-bound",
		filepath.Join(f.root, "shared-dirs", "data", "d.txt"):     "unbound-data",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = (%q, %v), want %q", path, got, err, want)
		}
	}

	// Broker logger must log OutcomeDeferred at WARN level (not INFO migrated).
	logger, buf := newTestLogBuffer()
	logSharedDirsMigrationResults(logger, []migrate.Result{*deferredRes})
	out := buf.String()
	for _, want := range []string{
		"level=WARN",
		"outcome=deferred",
		"affected_agents=",
		"dev-1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("deferred broker log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "migrated to the shared tree") {
		t.Fatalf("deferred result must not log as migrated:\n%s", out)
	}
}

func TestMigrateLocalSharedDirs_FailClosedOnInspectAndListErrors(t *testing.T) {
	t.Run("rt.List error defers all", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
		if err := os.MkdirAll(sdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sdDir, "a.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.srv.runtime = &inspectableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
					return nil, errors.New("daemon unreachable")
				},
			},
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 1 || res[0].Outcome != migrate.OutcomeDeferred || !strings.Contains(res[0].DeferredReason, "daemon unreachable") {
			t.Fatalf("got %+v, want OutcomeDeferred with list error", res)
		}
		if _, err := os.Stat(filepath.Join(sdDir, "a.txt")); err != nil {
			t.Fatalf("source must remain untouched: %v", err)
		}
	})

	t.Run("InspectBindMounts error defers matching project", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
		if err := os.MkdirAll(sdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sdDir, "a.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.srv.runtime = &inspectableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "podman" },
				ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{
						ID:          "agent-err",
						Name:        "err-agent",
						ContainerID: "deadbeef1234",
						Phase:       "running",
						ProjectID:   filepath.Base(f.root),
						Labels:      map[string]string{"scion.name": "err-agent"},
					}}, nil
				},
			},
			inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
				return scionrt.InspectedBinds{}, errors.New("inspect timeout")
			},
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 1 || res[0].Outcome != migrate.OutcomeDeferred || !strings.Contains(res[0].DeferredReason, "inspect timeout") {
			t.Fatalf("got %+v, want OutcomeDeferred with inspect error", res)
		}
		if len(res[0].AffectedAgents) != 1 || res[0].AffectedAgents[0].Name != "err-agent" {
			t.Fatalf("AffectedAgents = %+v, want [err-agent]", res[0].AffectedAgents)
		}
	})

	t.Run("Apple container missing LabelBindSources fails closed, present label matches", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
		if err := os.MkdirAll(sdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sdDir, "a.txt"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		var labels map[string]string
		f.srv.runtime = &inspectableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "container" },
				ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{
						ID:          "apple-1",
						Name:        "mac-dev",
						ContainerID: "apple-ctr-1",
						Phase:       "running",
						ProjectID:   filepath.Base(f.root),
						Labels:      map[string]string{"scion.name": "mac-dev"},
					}}, nil
				},
			},
			inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
				return scionrt.InspectedBinds{ReportedKnown: false, Labels: labels}, nil
			},
		}

		// Missing LabelBindSources -> fail closed.
		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 1 || res[0].Outcome != migrate.OutcomeDeferred {
			t.Fatalf("missing LabelBindSources: got %+v, want OutcomeDeferred", res)
		}

		// Present LabelBindSources naming sdDir -> deferred with mac-dev.
		labels = map[string]string{
			scionrt.LabelBindSources: encodeBindLabel(t, []scionrt.BindMount{{Source: sdDir, Destination: "/scion-volumes/scratchpad"}}),
		}
		res, err = f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 1 || res[0].Outcome != migrate.OutcomeDeferred || len(res[0].AffectedAgents) != 1 || res[0].AffectedAgents[0].Name != "mac-dev" {
			t.Fatalf("present LabelBindSources: got %+v, want OutcomeDeferred with mac-dev", res)
		}
	})
}

func TestSharedDirsMigrationHook_RetryOnStopAndCleanExit(t *testing.T) {
	f := newSharedRootFixture(t, true)
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
	if err := os.MkdirAll(sdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdDir, "notes.txt"), []byte("retry-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	running := true
	firstListed := make(chan struct{})
	var listOnce sync.Once
	f.srv.runtime = &inspectableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				listOnce.Do(func() { close(firstListed) })
				mu.Lock()
				isRunning := running
				mu.Unlock()
				if !isRunning {
					return nil, nil
				}
				return []api.AgentInfo{{
					ID:          "agent-1",
					Name:        "dev-1",
					ContainerID: "ctr-1234567890",
					Phase:       "running",
					ProjectID:   filepath.Base(f.root),
					Labels:      map[string]string{"scion.name": "dev-1"},
				}}, nil
			},
		},
		inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
			return scionrt.InspectedBinds{
				ReportedKnown: true,
				Reported:      []scionrt.BindMount{{Source: sdDir, Destination: "/scion-volumes/scratchpad"}},
			}, nil
		},
	}
	// Long ticker so we prove the event-driven trigger wakes the loop.
	f.srv.sharedDirsMigrateInterval = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.srv.startSharedDirsMigrationHook(ctx)

	select {
	case <-firstListed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial migration pass")
	}

	// Give the initial pass a moment to complete and confirm the loop stays alive
	// while the dir is deferred.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-f.srv.sharedDirsMigrateDone:
		t.Fatal("migration loop exited while shared dir was still deferred")
	default:
	}
	if _, err := os.Stat(filepath.Join(f.root, "shared-dirs", "scratchpad")); !os.IsNotExist(err) {
		t.Fatalf("deferred shared dir must not be migrated yet, err=%v", err)
	}

	// Simulate container stop + retry trigger.
	mu.Lock()
	running = false
	mu.Unlock()
	f.srv.triggerSharedDirsMigrationRetry()

	select {
	case <-f.srv.sharedDirsMigrateDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for migration loop to converge and exit")
	}

	got, err := os.ReadFile(filepath.Join(f.root, "shared-dirs", "scratchpad", "notes.txt"))
	if err != nil || string(got) != "retry-me" {
		t.Fatalf("migrated notes.txt = (%q, %v), want %q", got, err, "retry-me")
	}
}

func TestSharedDirsMigrationHook_ExitsImmediatelyWhenNothingDeferred(t *testing.T) {
	f := newSharedRootFixture(t, true)
	f.srv.sharedDirsMigrateInterval = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.srv.startSharedDirsMigrationHook(ctx)

	select {
	case <-f.srv.sharedDirsMigrateDone:
	case <-time.After(5 * time.Second):
		t.Fatal("migration loop should exit cleanly when nothing is deferred")
	}
}

func TestSharedDirsMigrationHook_StopCancelsPendingRetryLoop(t *testing.T) {
	f := newSharedRootFixture(t, true)
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
	if err := os.MkdirAll(sdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdDir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.srv.runtime = &inspectableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return nil, errors.New("still down")
			},
		},
	}
	f.srv.sharedDirsMigrateInterval = time.Hour

	f.srv.startSharedDirsMigrationHook(context.Background())
	time.Sleep(100 * time.Millisecond)
	f.srv.stopSharedDirsMigrationHook()

	select {
	case <-f.srv.sharedDirsMigrateDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stopSharedDirsMigrationHook did not cancel retry loop")
	}
}

func TestCheckSharedDirInUse_SiblingFlatBrokers(t *testing.T) {
	t.Run("stopped sibling agent and non-MountInspector sibling do not block migration", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		projectID := filepath.Base(f.root)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		scratchDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
		dataDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "data")
		for _, dir := range []string{scratchDir, dataDir} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("payload"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Sibling A has an OwnershipStateActive record for a stopped agent in
		// projectID (0 running containers) and a MountInspector runtime.
		ownStore := NewOwnershipStore(t.TempDir(), "sibling-podman")
		if err := ownStore.BeginRun(projectID, "stopped-agent-1", "stopped-agent", "run-1"); err != nil {
			t.Fatalf("BeginRun: %v", err)
		}
		live, err := ownStore.HasLiveAgents(projectID)
		if err != nil || !live {
			t.Fatalf("HasLiveAgents = (%v, %v), want (true, nil)", live, err)
		}

		locks := NewWorkspaceLocks()
		f.srv.workspaceLocks = locks
		siblingA := &Server{
			runtime: &inspectableMockRuntime{
				MockRuntime: &scionrt.MockRuntime{
					NameFunc: func() string { return "podman" },
					ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
						return []api.AgentInfo{{
							ID:          "stopped-agent-1",
							Name:        "stopped-agent",
							ContainerID: "ctr-stopped-1",
							Phase:       "stopped",
							ProjectID:   projectID,
							Labels:      map[string]string{"scion.name": "stopped-agent"},
						}}, nil
					},
				},
				inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
					t.Fatalf("stopped container %s should not be inspected", id)
					return scionrt.InspectedBinds{}, nil
				},
			},
		}
		locks.registerWorkspaceUser(siblingA, &workspaceUser{
			instance:            "sibling-podman",
			projectInUse:        ownStore.HasLiveAgents,
			inspectableRuntimes: siblingA.sweptRuntimes,
		})

		// Sibling C is a non-MountInspector flat instance (e.g. Kubernetes)
		// that also reports live agents in projectID.
		siblingK8s := &Server{
			runtime: &scionrt.MockRuntime{
				NameFunc: func() string { return "kubernetes" },
			},
		}
		locks.registerWorkspaceUser(siblingK8s, &workspaceUser{
			instance:            "sibling-k8s",
			projectInUse:        func(pid string) (bool, error) { return pid == projectID, nil },
			inspectableRuntimes: siblingK8s.sweptRuntimes,
		})

		// Neither CheckSharedDirInUse nor migrateLocalSharedDirs should defer.
		agents, err := f.srv.CheckSharedDirInUse(context.Background(), projectID, "scratchpad", scratchDir)
		if err != nil || len(agents) != 0 {
			t.Fatalf("CheckSharedDirInUse with stopped/k8s siblings = (%+v, %v), want (nil, nil)", agents, err)
		}

		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatalf("migrateLocalSharedDirs: %v", err)
		}
		if len(res) != 2 {
			t.Fatalf("got %d results, want 2: %+v", len(res), res)
		}
		for _, r := range res {
			if !r.Moved() {
				t.Fatalf("result %s outcome = %s (err=%v, reason=%q), want moved", r.Source, r.Outcome, r.Err, r.DeferredReason)
			}
		}
	})

	t.Run("running container on sibling flat broker defers only bound shared dir", func(t *testing.T) {
		f := newSharedRootFixture(t, true)
		projectID := filepath.Base(f.root)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			t.Fatal(err)
		}
		scratchDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
		dataDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "data")
		for _, dir := range []string{scratchDir, dataDir} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("payload"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		locks := NewWorkspaceLocks()
		f.srv.workspaceLocks = locks
		siblingA := &Server{
			runtime: &inspectableMockRuntime{
				MockRuntime: &scionrt.MockRuntime{
					NameFunc: func() string { return "podman" },
					ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
						return []api.AgentInfo{{
							ID:          "sib-agent-1",
							Name:        "sib-dev",
							ContainerID: "podman1234567890",
							Phase:       "running",
							ProjectID:   projectID,
							Labels:      map[string]string{"scion.name": "sib-dev"},
						}}, nil
					},
				},
				inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
					return scionrt.InspectedBinds{
						ReportedKnown: true,
						Reported:      []scionrt.BindMount{{Source: scratchDir, Destination: "/scion-volumes/scratchpad"}},
					}, nil
				},
			},
		}
		locks.registerWorkspaceUser(siblingA, &workspaceUser{
			instance:            "sibling-podman",
			inspectableRuntimes: siblingA.sweptRuntimes,
		})

		// CheckSharedDirInUse reports sibling's running agent for scratchpad,
		// and nothing for unbound data.
		agents, err := f.srv.CheckSharedDirInUse(context.Background(), projectID, "scratchpad", scratchDir)
		if err != nil {
			t.Fatalf("CheckSharedDirInUse(scratchpad) unexpected error: %v", err)
		}
		if len(agents) != 1 || agents[0].Name != "sib-dev" || agents[0].Runtime != "podman" {
			t.Fatalf("CheckSharedDirInUse(scratchpad) = %+v, want [sib-dev/podman]", agents)
		}
		agents, err = f.srv.CheckSharedDirInUse(context.Background(), projectID, "data", dataDir)
		if err != nil || len(agents) != 0 {
			t.Fatalf("CheckSharedDirInUse(data) = (%+v, %v), want (nil, nil)", agents, err)
		}

		// migrateLocalSharedDirs defers scratchpad with sib-dev and moves data.
		res, err := f.srv.migrateLocalSharedDirs(context.Background())
		if err != nil {
			t.Fatalf("migrateLocalSharedDirs: %v", err)
		}
		byName := map[string]migrate.Result{}
		for _, r := range res {
			byName[filepath.Base(r.Source)] = r
		}
		sr, ok := byName["scratchpad"]
		if !ok || sr.Outcome != migrate.OutcomeDeferred {
			t.Fatalf("scratchpad result = %+v, want OutcomeDeferred", sr)
		}
		if len(sr.AffectedAgents) != 1 || sr.AffectedAgents[0].Name != "sib-dev" || sr.AffectedAgents[0].Runtime != "podman" {
			t.Fatalf("scratchpad AffectedAgents = %+v, want [sib-dev/podman]", sr.AffectedAgents)
		}
		dr, ok := byName["data"]
		if !ok || !dr.Moved() {
			t.Fatalf("data result = %+v, want moved", dr)
		}
	})
}

func TestCheckSharedDirInUse_UnrelatedProjectInspectFailureDoesNotMisclassifyBoundDir(t *testing.T) {
	f := newSharedRootFixture(t, true)
	projectA := filepath.Base(f.root)
	projectB := "other-project-id"
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		t.Fatal(err)
	}
	sdDir := filepath.Join(globalDir, config.ProjectConfigsDir, "web__0f9e8d7c", "shared-dirs", "scratchpad")
	if err := os.MkdirAll(sdDir, 0o755); err != nil {
		t.Fatal(err)
	}

	f.srv.runtime = &inspectableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{
					{
						ID:          "a-1",
						Name:        "dev-a",
						ContainerID: "ctr-a-123456",
						Phase:       "running",
						ProjectID:   projectA,
						Labels:      map[string]string{"scion.name": "dev-a"},
					},
					{
						ID:          "b-1",
						Name:        "dev-b",
						ContainerID: "ctr-b-123456",
						Phase:       "running",
						ProjectID:   projectB,
						Labels:      map[string]string{"scion.name": "dev-b"},
					},
				}, nil
			},
		},
		inspectFunc: func(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
			if id == "ctr-b-123456" {
				return scionrt.InspectedBinds{}, errors.New("inspect failed for project B")
			}
			return scionrt.InspectedBinds{
				ReportedKnown: true,
				Reported:      []scionrt.BindMount{{Source: sdDir, Destination: "/scion-volumes/scratchpad"}},
			}, nil
		},
	}

	// Project A's bound dir must return the bound agent with nil error, not
	// wrap its deferral reason as an inspection error due to Project B.
	agents, err := f.srv.CheckSharedDirInUse(context.Background(), projectA, "scratchpad", sdDir)
	if err != nil {
		t.Fatalf("CheckSharedDirInUse(projectA) unexpected error: %v", err)
	}
	if len(agents) != 1 || agents[0].Name != "dev-a" {
		t.Fatalf("CheckSharedDirInUse(projectA) = %+v, want [dev-a]", agents)
	}

	// Project B must still fail closed with an error naming the inspect failure.
	sdDirB := filepath.Join(globalDir, config.ProjectConfigsDir, "other__11111111", "shared-dirs", "scratchpad")
	agentsB, errB := f.srv.CheckSharedDirInUse(context.Background(), projectB, "scratchpad", sdDirB)
	if errB == nil || !strings.Contains(errB.Error(), "inspect failed for project B") {
		t.Fatalf("CheckSharedDirInUse(projectB) = (%+v, %v), want inspect error", agentsB, errB)
	}
	if len(agentsB) != 1 || agentsB[0].Name != "dev-b" {
		t.Fatalf("CheckSharedDirInUse(projectB) agents = %+v, want [dev-b]", agentsB)
	}
}

func TestFormatAffectedAgentForLog(t *testing.T) {
	tests := []struct {
		name  string
		agent migrate.AffectedAgent
		want  string
	}{
		{
			name: "all fields",
			agent: migrate.AffectedAgent{
				Name:        "dev-1",
				ID:          "agent-1",
				ContainerID: "0123456789abcdef",
				Runtime:     "docker",
			},
			want: "dev-1 (id=agent-1, container=0123456789ab, runtime=docker)",
		},
		{
			name: "fallback to ID",
			agent: migrate.AffectedAgent{
				ID:      "agent-2",
				Runtime: "podman",
			},
			want: "agent-2 (id=agent-2, runtime=podman)",
		},
		{
			name: "fallback to short container ID",
			agent: migrate.AffectedAgent{
				ContainerID: "fedcba9876543210",
			},
			want: "fedcba987654 (container=fedcba987654)",
		},
		{
			name:  "all identifiers empty",
			agent: migrate.AffectedAgent{},
			want:  "unknown",
		},
		{
			name: "all identifiers empty with runtime",
			agent: migrate.AffectedAgent{
				Runtime: "docker",
			},
			want: "unknown (runtime=docker)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatAffectedAgentForLog(tc.agent); got != tc.want {
				t.Errorf("formatAffectedAgentForLog(%+v) = %q, want %q", tc.agent, got, tc.want)
			}
		})
	}
}
