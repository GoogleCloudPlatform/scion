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

package runtimebroker

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

const driftHCBody = "harness: claude\nimage: scion-claude:test\n"

func writeDriftFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// driftEnv returns a server logging to the returned buffer, the global
// .scion dir (where broker-local harness-configs live in the test env) and a
// hub-hydrated copy of "hc" holding config.yaml and provision.py.
func driftEnv(t *testing.T) (*Server, *bytes.Buffer, string, string) {
	t.Helper()
	srv, _, dotScion := dispatchTestEnv(t, false)
	var logBuf bytes.Buffer
	srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, nil))
	hydrated := filepath.Join(t.TempDir(), "cache", "hc")
	writeDriftFile(t, filepath.Join(hydrated, "config.yaml"), driftHCBody)
	writeDriftFile(t, filepath.Join(hydrated, "provision.py"), "print('v2')\n")
	return srv, &logBuf, dotScion, hydrated
}

func writeLocalHC(t *testing.T, dotScion string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(dotScion, "harness-configs", "hc")
	for name, body := range files {
		writeDriftFile(t, filepath.Join(dir, name), body)
	}
	return dir
}

func driftWarned(logBuf *bytes.Buffer) bool {
	out := logBuf.String()
	return strings.Contains(out, "level=WARN") && strings.Contains(out, "Harness-config drift")
}

func TestHarnessConfigDrift_WarnsWhenContentDiffers(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	local := writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":  driftHCBody,
		"provision.py": "print('v1')\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "sha256:record")

	if !driftWarned(logBuf) {
		t.Fatalf("expected a drift WARN, got log: %s", logBuf.String())
	}
	out := logBuf.String()
	for _, want := range []string{"hub_hydrated_path=" + hydrated, "on_disk_path=" + local, "harness_config=hc", "agent_id=agent-1",
		"hydrated_content_hash=sha256:", "on_disk_content_hash=sha256:", "dispatch_content_hash=sha256:record"} {
		if !strings.Contains(out, want) {
			t.Errorf("drift WARN missing %q: %s", want, out)
		}
	}
}

func TestHarnessConfigDrift_NoWarnWhenEqual(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":  driftHCBody,
		"provision.py": "print('v2')\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if driftWarned(logBuf) {
		t.Errorf("no drift WARN expected for equal content, got log: %s", logBuf.String())
	}
}

// The hash covers paths (ptone/scion#5658), so a copy whose only
// difference is a renamed file is drift.
func TestHarnessConfigDrift_WarnsForRenameOnlyDifference(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":          driftHCBody,
		"scripts/provision.py": "print('v2')\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if !driftWarned(logBuf) {
		t.Errorf("expected a drift WARN for a rename-only difference, got log: %s", logBuf.String())
	}
}

// The hash covers the executable bit (ptone/scion#5658), so a copy whose
// only difference is chmod +x on a file is drift.
func TestHarnessConfigDrift_WarnsForChmodOnlyDifference(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes carry no executable bit on Windows")
	}
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	local := writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":  driftHCBody,
		"provision.py": "print('v2')\n",
	})
	if err := os.Chmod(filepath.Join(local, "provision.py"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if !driftWarned(logBuf) {
		t.Errorf("expected a drift WARN for a chmod-only difference, got log: %s", logBuf.String())
	}
}

// Line endings are normalized before hashing, as the hub does when it
// stores a harness-config, so a CRLF copy of the same content is not drift.
func TestHarnessConfigDrift_NoWarnForCRLFOnlyDifference(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":  strings.ReplaceAll(driftHCBody, "\n", "\r\n"),
		"provision.py": "print('v2')\r\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if driftWarned(logBuf) {
		t.Errorf("no drift WARN expected for a line-ending-only difference, got log: %s", logBuf.String())
	}
}

// Upgrade backups, atomic-write leftovers, and seed manifests are not
// harness-config content.
func TestHarnessConfigDrift_NoWarnForTransientFilesOnly(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":                      driftHCBody,
		"provision.py":                     "print('v2')\n",
		"config.yaml.bak.20260915T101112Z": "old content\n",
		".provision.py.tmp-12345":          "partial\n",
		".scion-seed-manifest.json":        `{"version":1,"files":{"dialect.yaml":"sha256:abc"}}` + "\n",
		// Transient directories are pruned with everything below them.
		"sub.bak.20260915T101112Z/x":                      "backup dir content\n",
		".scion-upgrade-backups/20260915T101112Z/home/a":  "old home file\n",
		".scion-upgrade-backups/20260915T101112Z/dialect": "old dialect\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if driftWarned(logBuf) {
		t.Errorf("no drift WARN expected when only transient files differ, got log: %s", logBuf.String())
	}
}

// Build and test files omitted by seeding (seedSkipFiles / seedSkipPatterns)
// may exist on the hub-hydrated copy without existing in a seeded local copy;
// they must not trigger drift, while real changes to seeded files still must.
func TestHarnessConfigDrift_NoWarnForSeedSkipFilesOnHubSide(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	for name, body := range map[string]string{
		"Dockerfile":                      "FROM scratch\n",
		"README.md":                       "# harness\n",
		"cloudbuild.yaml":                 "steps: []\n",
		"init-firewall.sh":                "#!/bin/sh\n",
		"nested/__init__.py":              "",
		"provision_test.py":               "def test_ok(): pass\n",
		"sub/helper_test.py":              "def test_sub(): pass\n",
		"home/.config/plugins/a.test.mjs": "test('ok', () => {})\n",
	} {
		writeDriftFile(t, filepath.Join(hydrated, filepath.FromSlash(name)), body)
	}
	local := writeLocalHC(t, dotScion, map[string]string{
		"config.yaml":  driftHCBody,
		"provision.py": "print('v2')\n",
	})

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")
	if driftWarned(logBuf) {
		t.Fatalf("no drift WARN expected when only seed-skipped files exist on hub side, got log: %s", logBuf.String())
	}

	// A real change to a seeded file must still report drift.
	writeDriftFile(t, filepath.Join(local, "provision.py"), "print('v3')\n")
	logBuf.Reset()
	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")
	if !driftWarned(logBuf) {
		t.Errorf("expected drift WARN after modifying a seeded file, got log: %s", logBuf.String())
	}
}

// A cleanly seeded built-in harness-config must not report drift against the
// full bundled hub copy (which retains seed-skipped files like Dockerfile and
// provision_test.py), while modifying or adding a seeded file must report drift.
func TestHarnessConfigDrift_NoWarnForFreshSeed(t *testing.T) {
	srv, _, dotScion := dispatchTestEnv(t, false)
	var logBuf bytes.Buffer
	srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, nil))

	// Materialize the full bundled harness directory as the hub-hydrated copy.
	hydrated := filepath.Join(t.TempDir(), "cache", "claude")
	err := fs.WalkDir(harnesses.FS, "claude", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel("claude", p)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(harnesses.FS, p)
		if err != nil {
			return err
		}
		writeDriftFile(t, filepath.Join(hydrated, rel), string(data))
		return nil
	})
	if err != nil {
		t.Fatalf("materialize bundled harness: %v", err)
	}

	// Seed the broker-local copy through the real seeding path.
	local := filepath.Join(dotScion, "harness-configs", "claude")
	if err := config.SeedHarnessConfigFromDir(local, harnesses.FS, "claude", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir: %v", err)
	}

	srv.warnHarnessConfigDrift("agent-1", "claude", hydrated, "", "")
	if driftWarned(&logBuf) {
		t.Fatalf("no drift WARN expected for a freshly seeded harness-config, got log: %s", logBuf.String())
	}

	// Changing a seeded file must report drift.
	writeDriftFile(t, filepath.Join(local, "provision.py"), "# local modification\n")
	logBuf.Reset()
	srv.warnHarnessConfigDrift("agent-1", "claude", hydrated, "", "")
	if !driftWarned(&logBuf) {
		t.Errorf("expected drift WARN after modifying a seeded file, got log: %s", logBuf.String())
	}

	// Restoring the seeded file and adding an extra non-skipped file must report drift.
	if err := config.SeedHarnessConfigFromDir(local, harnesses.FS, "claude", true); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	writeDriftFile(t, filepath.Join(local, "home", ".claude", "extra.json"), "{}\n")
	logBuf.Reset()
	srv.warnHarnessConfigDrift("agent-1", "claude", hydrated, "", "")
	if !driftWarned(&logBuf) {
		t.Errorf("expected drift WARN after adding an extra seeded file, got log: %s", logBuf.String())
	}
}

func TestHubCompatibleContentHash_IgnoresSeedManifestAndBackups(t *testing.T) {
	dir := t.TempDir()
	writeDriftFile(t, filepath.Join(dir, "config.yaml"), driftHCBody)
	writeDriftFile(t, filepath.Join(dir, "dialect.yaml"), "dialect: claude\n")
	writeDriftFile(t, filepath.Join(dir, "home", ".bashrc"), "# bashrc\n")

	before, err := hubCompatibleContentHash(dir)
	if err != nil {
		t.Fatalf("hubCompatibleContentHash(before): %v", err)
	}

	writeDriftFile(t, filepath.Join(dir, ".scion-seed-manifest.json"), `{"version":1,"files":{"dialect.yaml":"sha256:deadbeef"}}`+"\n")
	writeDriftFile(t, filepath.Join(dir, ".scion-upgrade-backups", "20261212T170000Z", "dialect.yaml"), "old dialect\n")
	writeDriftFile(t, filepath.Join(dir, ".scion-upgrade-backups", "20261212T170000Z", "home", ".bashrc"), "old bashrc\n")

	after, err := hubCompatibleContentHash(dir)
	if err != nil {
		t.Fatalf("hubCompatibleContentHash(after): %v", err)
	}
	if after != before {
		t.Errorf("hubCompatibleContentHash changed after adding manifest and backups: %s -> %s", before, after)
	}
}

func TestHarnessConfigDrift_NoWarnWhenNoLocalCopy(t *testing.T) {
	srv, logBuf, _, hydrated := driftEnv(t)

	srv.warnHarnessConfigDrift("agent-1", "hc", hydrated, "", "")

	if driftWarned(logBuf) {
		t.Errorf("no drift WARN expected without an on-disk copy, got log: %s", logBuf.String())
	}
}

// The hash matches the hub's content hash for the same files, so equal
// content compares equal to a hub record's content_hash.
func TestHubCompatibleContentHash_MatchesTransferHash(t *testing.T) {
	dir := t.TempDir()
	writeDriftFile(t, filepath.Join(dir, "config.yaml"), driftHCBody)
	writeDriftFile(t, filepath.Join(dir, "sub", "provision.py"), "print('x')\n")
	files, err := transfer.CollectFiles(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := transfer.ComputeContentHashV2(files)
	got, err := hubCompatibleContentHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("hubCompatibleContentHash = %s, want %s", got, want)
	}
}

// buildStartContext runs the drift check for a hub-hydrated harness-config.
func TestBuildStartContext_HarnessConfigDriftWarn(t *testing.T) {
	srv, logBuf, dotScion, hydrated := driftEnv(t)
	writeLocalHC(t, dotScion, map[string]string{"config.yaml": driftHCBody})

	_, err := srv.buildStartContext(context.Background(), startContextInputs{
		Operation: opCreate,
		AgentID:   "agent-1",
		Name:      "agent-1",
		Config:    &CreateAgentConfig{HarnessConfig: "hc"},
		Prehydrated: prehydratedBundle{
			HarnessConfigDone: true,
			HarnessConfigPath: hydrated,
		},
	})

	if err != nil {
		t.Fatalf("buildStartContext: %v", err)
	}
	if !driftWarned(logBuf) {
		t.Errorf("expected a drift WARN from buildStartContext, got log: %s", logBuf.String())
	}
}

// TestSameDir covers warnHarnessConfigDrift's short-circuit when the
// broker-local copy found by name is the hydrated directory itself (the same
// path, or a symlink to it).
func TestSameDir(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if !sameDir(dir, dir) || !sameDir(dir, link) {
		t.Error("expected the same directory (directly and via a symlink) to match")
	}
	if sameDir(dir, other) {
		t.Error("expected different directories not to match")
	}
}
