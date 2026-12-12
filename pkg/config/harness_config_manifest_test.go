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

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
)

func readTestSeedManifest(t *testing.T, targetDir string) harnessConfigSeedManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(targetDir, HarnessConfigSeedManifestFile))
	if err != nil {
		t.Fatalf("read seed manifest: %v", err)
	}
	var m harnessConfigSeedManifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal seed manifest: %v", err)
	}
	return m
}

func makeManifestBundleFS(version string, extra map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		"h/config.yaml":                 &fstest.MapFile{Data: []byte("harness: h\nimage: img:" + version + "\nuser: scion\n")},
		"h/provision.py":                &fstest.MapFile{Data: []byte("# provision " + version)},
		"h/dialect.yaml":                &fstest.MapFile{Data: []byte("dialect: " + version + "\n")},
		"h/home/.bashrc":                &fstest.MapFile{Data: []byte("# bashrc " + version + "\n")},
		"h/home/.codex/scion_notify.sh": &fstest.MapFile{Data: []byte("#!/bin/sh\necho " + version + "\n")},
		"h/Dockerfile":                  &fstest.MapFile{Data: []byte("FROM scratch")},
		"h/helper_test.py":              &fstest.MapFile{Data: []byte("# test")},
	}
	for k, v := range extra {
		fsys["h/"+k] = &fstest.MapFile{Data: []byte(v)}
	}
	return fsys
}

func TestSeedHarnessConfigFromDir_FreshSeedWritesManifest(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir(v1): %v", err)
	}

	m := readTestSeedManifest(t, targetDir)
	if m.Version != harnessConfigSeedManifestVersion {
		t.Fatalf("manifest version = %d, want %d", m.Version, harnessConfigSeedManifestVersion)
	}
	wantTracked := map[string]string{
		"dialect.yaml":                sha256Digest([]byte("dialect: v1\n")),
		"home/.bashrc":                sha256Digest([]byte("# bashrc v1\n")),
		"home/.codex/scion_notify.sh": sha256Digest([]byte("#!/bin/sh\necho v1\n")),
	}
	if len(m.Files) != len(wantTracked) {
		t.Fatalf("manifest files = %v, want %v", m.Files, wantTracked)
	}
	for rel, wantHash := range wantTracked {
		if got := m.Files[rel]; got != wantHash {
			t.Errorf("manifest[%q] = %q, want %q", rel, got, wantHash)
		}
	}
	for _, excluded := range []string{"Dockerfile", "helper_test.py", "config.yaml", "provision.py"} {
		if _, ok := m.Files[excluded]; ok {
			t.Errorf("manifest unexpectedly tracked %q", excluded)
		}
	}

	// Second seed with identical bundle is a no-op and does not rewrite manifest.
	manifestPath := filepath.Join(targetDir, HarnessConfigSeedManifestFile)
	beforeInfo, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("second SeedHarnessConfigFromDir(v1): %v", err)
	}
	afterInfo, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Errorf("manifest was rewritten on unchanged seed: %v -> %v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
}

func TestSeedHarnessConfigFromDir_TrackedUnmodifiedRefresh(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	notifyPath := filepath.Join(targetDir, "home", ".codex", "scion_notify.sh")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(notifyPath, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2: %v", err)
	}

	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml":                "dialect: v2\n",
		"home/.bashrc":                "# bashrc v2\n",
		"home/.codex/scion_notify.sh": "#!/bin/sh\necho v2\n",
	})

	if runtime.GOOS != "windows" {
		info, err := os.Stat(notifyPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("scion_notify.sh mode = %v, want 0755 preserved", info.Mode().Perm())
		}
	}

	if _, err := os.Stat(filepath.Join(targetDir, HarnessConfigUpgradeBackupsDir)); !os.IsNotExist(err) {
		t.Errorf("expected no backups for tracked unmodified refresh, stat err = %v", err)
	}

	m := readTestSeedManifest(t, targetDir)
	if m.Files["dialect.yaml"] != sha256Digest([]byte("dialect: v2\n")) {
		t.Errorf("manifest dialect.yaml = %q, want v2 hash", m.Files["dialect.yaml"])
	}
}

func TestSeedHarnessConfigFromDir_TrackedLocalEditPreserved(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: custom\n")
	writeFile(t, filepath.Join(targetDir, "home", ".bashrc"), "# custom bashrc\n")

	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2: %v", err)
	}

	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml":                "dialect: custom\n",
		"home/.bashrc":                "# custom bashrc\n",
		"home/.codex/scion_notify.sh": "#!/bin/sh\necho v2\n",
	})

	m := readTestSeedManifest(t, targetDir)
	if m.Files["dialect.yaml"] != sha256Digest([]byte("dialect: v1\n")) {
		t.Errorf("manifest dialect.yaml should retain v1 hash, got %q", m.Files["dialect.yaml"])
	}
	if m.Files["home/.bashrc"] != sha256Digest([]byte("# bashrc v1\n")) {
		t.Errorf("manifest home/.bashrc should retain v1 hash, got %q", m.Files["home/.bashrc"])
	}
	if m.Files["home/.codex/scion_notify.sh"] != sha256Digest([]byte("#!/bin/sh\necho v2\n")) {
		t.Errorf("manifest scion_notify.sh should update to v2 hash, got %q", m.Files["home/.codex/scion_notify.sh"])
	}
}

func TestSeedHarnessConfigFromDir_RevertedEditResumesRefresh(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}
	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: custom\n")

	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2 (edited): %v", err)
	}
	assertFileContents(t, targetDir, map[string]string{"dialect.yaml": "dialect: custom\n"})

	// Revert to v1 bytes -> next seed v2 refreshes it.
	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: v1\n")
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2 (reverted): %v", err)
	}
	assertFileContents(t, targetDir, map[string]string{"dialect.yaml": "dialect: v2\n"})
	m := readTestSeedManifest(t, targetDir)
	if m.Files["dialect.yaml"] != sha256Digest([]byte("dialect: v2\n")) {
		t.Errorf("manifest dialect.yaml = %q, want v2 hash", m.Files["dialect.yaml"])
	}
}

func TestSeedHarnessConfigFromDir_ColdStartBackupRefreshAndRecovery(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	writeFile(t, filepath.Join(targetDir, "config.yaml"), "harness: h\nimage: img:old\nuser: scion\n")
	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: pre-manifest-edit\n")
	writeFile(t, filepath.Join(targetDir, "home", ".bashrc"), "# pre-manifest-bashrc\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(targetDir, "home", ".bashrc"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	v2 := makeManifestBundleFS("v2", nil)
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("cold-start seed v2: %v", err)
	}

	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml": "dialect: v2\n",
		"home/.bashrc": "# bashrc v2\n",
	})
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(targetDir, "home", ".bashrc"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("home/.bashrc mode = %v, want 0755 preserved", info.Mode().Perm())
		}
	}

	// Verify backups live under .scion-upgrade-backups/<UTC>/<rel> with
	// owner-only permissions (0700 dirs, 0600 files) and never inside home/.
	backupsRoot := filepath.Join(targetDir, HarnessConfigUpgradeBackupsDir)
	entries, err := os.ReadDir(backupsRoot)
	if err != nil {
		t.Fatalf("read backups root: %v", err)
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("expected 1 timestamped backup dir, got %v", entries)
	}
	stampDir := filepath.Join(backupsRoot, entries[0].Name())
	assertFileContents(t, stampDir, map[string]string{
		"dialect.yaml": "dialect: pre-manifest-edit\n",
		"home/.bashrc": "# pre-manifest-bashrc\n",
	})
	if runtime.GOOS != "windows" {
		for _, dirPath := range []string{
			backupsRoot,
			stampDir,
			filepath.Join(stampDir, "home"),
		} {
			info, err := os.Stat(dirPath)
			if err != nil {
				t.Fatalf("stat backup dir %s: %v", dirPath, err)
			}
			if info.Mode().Perm() != 0o700 {
				t.Errorf("backup dir %s mode = %04o, want 0700", dirPath, info.Mode().Perm())
			}
		}
		for _, filePath := range []string{
			filepath.Join(stampDir, "dialect.yaml"),
			filepath.Join(stampDir, "home", ".bashrc"),
		} {
			info, err := os.Stat(filePath)
			if err != nil {
				t.Fatalf("stat backup file %s: %v", filePath, err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("backup file %s mode = %04o, want 0600", filePath, info.Mode().Perm())
			}
		}
	}

	// Ensure no backup files leaked into home/.
	homeEntries, err := os.ReadDir(filepath.Join(targetDir, "home"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range homeEntries {
		if IsHarnessConfigTransientFile(e.Name()) {
			t.Errorf("transient/backup entry %q leaked into home/", e.Name())
		}
	}

	// Recovery loop: operator restores from backup; subsequent upgrade to v3 preserves it.
	restoredDialect, err := os.ReadFile(filepath.Join(stampDir, "dialect.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), string(restoredDialect))

	v3 := makeManifestBundleFS("v3", nil)
	if err := SeedHarnessConfigFromDir(targetDir, v3, "h", false); err != nil {
		t.Fatalf("seed v3 after recovery: %v", err)
	}
	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml": "dialect: pre-manifest-edit\n",
		"home/.bashrc": "# bashrc v3\n",
	})
}

func TestSeedHarnessConfigFromDir_ExistingManifestAbsentKeyPreservesUserFile(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	// User creates a file at a path that v2 later introduces to the bundle.
	writeFile(t, filepath.Join(targetDir, "home", ".custom-tool.json"), `{"user":true}`)

	v2 := makeManifestBundleFS("v2", map[string]string{
		"home/.custom-tool.json": `{"bundled":true}`,
	})
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2: %v", err)
	}

	assertFileContents(t, targetDir, map[string]string{
		"home/.custom-tool.json": `{"user":true}`,
		"dialect.yaml":           "dialect: v2\n",
	})
	m := readTestSeedManifest(t, targetDir)
	if _, ok := m.Files["home/.custom-tool.json"]; ok {
		t.Error("expected user-created file to remain omitted from manifest")
	}
}

func TestSeedHarnessConfigFromDir_CorruptManifestFailsSafe(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"invalid json", "{not-json"},
		{"unsupported version", `{"version":99,"files":{}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetDir := filepath.Join(t.TempDir(), "h")
			writeFile(t, filepath.Join(targetDir, "config.yaml"), "harness: h\nimage: img:v1\nuser: scion\n")
			writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: existing\n")
			writeFile(t, filepath.Join(targetDir, HarnessConfigSeedManifestFile), tc.content)

			v2 := makeManifestBundleFS("v2", nil)
			if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
				t.Fatalf("seed v2 with corrupt manifest: %v", err)
			}

			// Existing regular file preserved; missing bundled file still created.
			assertFileContents(t, targetDir, map[string]string{
				"dialect.yaml":                "dialect: existing\n",
				"home/.bashrc":                "# bashrc v2\n",
				HarnessConfigSeedManifestFile: tc.content,
			})
		})
	}
}

func TestSeedHarnessConfigFromDir_SymlinksSkippedOnBundledFiles(t *testing.T) {
	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "h")
	if err := os.MkdirAll(filepath.Join(targetDir, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	dialectTarget := filepath.Join(tmpDir, "my-dialect.yaml")
	bashrcTarget := filepath.Join(tmpDir, "my-bashrc")
	writeFile(t, dialectTarget, "dialect: linked\n")
	writeFile(t, bashrcTarget, "# linked bashrc\n")

	dialectLink := filepath.Join(targetDir, "dialect.yaml")
	bashrcLink := filepath.Join(targetDir, "home", ".bashrc")
	if err := os.Symlink(dialectTarget, dialectLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(bashrcTarget, bashrcLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	v2 := makeManifestBundleFS("v2", nil)
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2 with symlinks: %v", err)
	}

	for _, link := range []string{dialectLink, bashrcLink} {
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("symlink %s was replaced", link)
		}
	}
	assertFileContents(t, tmpDir, map[string]string{
		"my-dialect.yaml": "dialect: linked\n",
		"my-bashrc":       "# linked bashrc\n",
	})
	m := readTestSeedManifest(t, targetDir)
	for _, rel := range []string{"dialect.yaml", "home/.bashrc"} {
		if _, ok := m.Files[rel]; ok {
			t.Errorf("symlinked %q should be omitted from manifest", rel)
		}
	}
}

func TestSeedHarnessConfigFromDir_ForceOverwritesAndUpdatesManifest(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}
	writeFile(t, filepath.Join(targetDir, "dialect.yaml"), "dialect: custom\n")
	writeFile(t, filepath.Join(targetDir, HarnessConfigSeedManifestFile), "{corrupt")

	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", true); err != nil {
		t.Fatalf("force seed v2: %v", err)
	}

	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml": "dialect: v2\n",
		"home/.bashrc": "# bashrc v2\n",
	})
	m := readTestSeedManifest(t, targetDir)
	if m.Files["dialect.yaml"] != sha256Digest([]byte("dialect: v2\n")) {
		t.Errorf("manifest dialect.yaml = %q, want v2 hash", m.Files["dialect.yaml"])
	}
}

func TestSeedHarnessConfigFromDir_DowngradeAndReupgrade(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", nil)
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2: %v", err)
	}
	// Locally edit home/.bashrc; leave dialect.yaml unmodified.
	writeFile(t, filepath.Join(targetDir, "home", ".bashrc"), "# custom bashrc\n")

	// Downgrade to v1: unmodified dialect.yaml rolls back; edited .bashrc stays preserved.
	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("downgrade seed v1: %v", err)
	}
	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml": "dialect: v1\n",
		"home/.bashrc": "# custom bashrc\n",
	})

	// Re-upgrade to v2: unmodified dialect.yaml returns to v2; edited .bashrc stays preserved.
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("re-upgrade seed v2: %v", err)
	}
	assertFileContents(t, targetDir, map[string]string{
		"dialect.yaml": "dialect: v2\n",
		"home/.bashrc": "# custom bashrc\n",
	})
}

func TestSeedHarnessConfigFromDir_RemovedFileFromNewerBundle(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "h")
	v1 := makeManifestBundleFS("v1", map[string]string{
		"home/.legacy": "legacy v1\n",
	})
	v2 := makeManifestBundleFS("v2", nil)

	if err := SeedHarnessConfigFromDir(targetDir, v1, "h", false); err != nil {
		t.Fatalf("seed v1: %v", err)
	}
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("seed v2: %v", err)
	}

	// File is not deleted from disk, and its manifest entry is retained while present.
	assertFileContents(t, targetDir, map[string]string{"home/.legacy": "legacy v1\n"})
	m := readTestSeedManifest(t, targetDir)
	if _, ok := m.Files["home/.legacy"]; !ok {
		t.Error("expected manifest to retain entry for removed bundled file still on disk")
	}

	// Once removed from disk, the stale manifest entry is dropped on next seed.
	if err := os.Remove(filepath.Join(targetDir, "home", ".legacy")); err != nil {
		t.Fatal(err)
	}
	if err := SeedHarnessConfigFromDir(targetDir, v2, "h", false); err != nil {
		t.Fatalf("second seed v2: %v", err)
	}
	m = readTestSeedManifest(t, targetDir)
	if _, ok := m.Files["home/.legacy"]; ok {
		t.Error("expected stale manifest entry to be dropped once absent from disk")
	}
}
