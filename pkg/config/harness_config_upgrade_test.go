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
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func fixedTime() time.Time {
	return time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
}

// A harness type with no bundled harness-config (no embeds, no harnesses/
// entry) has nothing to upgrade from: UpgradeHarnessConfig must say so
// instead of returning an empty plan, with and without Force, and must not
// touch the directory (ptone/scion#3133).
func TestUpgradeHarnessConfig_NotBundledReturnsError(t *testing.T) {
	configYAML := `harness: custom
image: scion-custom:latest
user: scion
provisioner:
  type: container-script
  interface_version: 1
`
	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
	}{
		{name: "no harnesses fs"},
		{name: "harnesses fs without entry", fsys: fstest.MapFS{
			"myh/config.yaml": &fstest.MapFile{Data: []byte(upgradeFixtureConfig)},
		}},
	} {
		for _, force := range []bool{false, true} {
			hcDir := filepath.Join(t.TempDir(), "custom")
			if err := os.MkdirAll(hcDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
				t.Fatal(err)
			}
			opts := HarnessConfigUpgradeOptions{Now: fixedTime, Force: force}
			if tc.fsys != nil {
				opts.HarnessesFS = tc.fsys
			}
			plan, err := UpgradeHarnessConfig(hcDir, &MockHarness{NameVal: "generic"}, opts)
			if !errors.Is(err, ErrHarnessConfigNotBundled) {
				t.Fatalf("%s force=%v: err = %v, want ErrHarnessConfigNotBundled", tc.name, force, err)
			}
			// The message names the declared type, not the generic
			// harness an unknown type resolves to.
			if msg := err.Error(); !strings.Contains(msg, `"custom"`) || strings.Contains(msg, `"generic"`) {
				t.Errorf("%s force=%v: error %q should name the declared type \"custom\"", tc.name, force, msg)
			}
			if plan != nil {
				t.Errorf("%s force=%v: expected nil plan, got %+v", tc.name, force, plan)
			}
			assertFileContents(t, hcDir, map[string]string{"config.yaml": configYAML})
		}
	}
}

// An up-to-date bundled harness-config already on container-script is a
// no-op.
func TestUpgradeHarnessConfig_ContainerScriptUnchanged(t *testing.T) {
	configYAML := upgradeFixtureConfig + "provisioner:\n  type: container-script\n  interface_version: 1\n"
	hcDir, harnessesFS := upgradeFixture(t, "myh", map[string]string{
		"config.yaml":      configYAML,
		"provision.py":     "# bundled provision v2",
		"scion_harness.py": "# bundled lib v2",
		"capture_auth.py":  "# bundled capture v2",
		"dialect.yaml":     "# bundled dialect",
	})
	plan, err := UpgradeHarnessConfig(hcDir, &MockHarness{NameVal: "myh"}, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("UpgradeHarnessConfig failed: %v", err)
	}
	if plan.Changed || len(plan.Actions) != 0 {
		t.Errorf("container-script config should not be changed, got %+v", plan.Actions)
	}
}

// upgradeFixture writes a harness-config directory named dirName (with
// harness: myh) and returns it together with a matching harnesses/ FS.
func upgradeFixture(t *testing.T, dirName string, existing map[string]string) (string, fstest.MapFS) {
	t.Helper()
	hcDir := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(hcDir, 0755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range existing {
		if err := os.WriteFile(filepath.Join(hcDir, rel), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	harnessesFS := fstest.MapFS{
		"myh/config.yaml":      &fstest.MapFile{Data: []byte(upgradeFixtureConfig)},
		"myh/provision.py":     &fstest.MapFile{Data: []byte("# bundled provision v2")},
		"myh/scion_harness.py": &fstest.MapFile{Data: []byte("# bundled lib v2")},
		"myh/capture_auth.py":  &fstest.MapFile{Data: []byte("# bundled capture v2")},
		"myh/dialect.yaml":     &fstest.MapFile{Data: []byte("# bundled dialect")},
	}
	return hcDir, harnessesFS
}

const upgradeFixtureConfig = "harness: myh\nimage: img:latest\nuser: scion\n"

var staleScripts = map[string]string{
	"provision.py":     "# stale provision v1",
	"scion_harness.py": "# stale lib v1",
	"capture_auth.py":  "# stale capture v1",
}

func actionsOfType(plan *HarnessConfigUpgradePlan, typ string) map[string]HarnessConfigUpgradeAction {
	out := map[string]HarnessConfigUpgradeAction{}
	for _, a := range plan.Actions {
		if a.Type == typ {
			out[a.Path] = a
		}
	}
	return out
}

func assertFileContents(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for rel, wantContent := range want {
		data, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(data) != wantContent {
			t.Errorf("%s = %q, want %q", rel, string(data), wantContent)
		}
	}
}

// TestUpgradeHarnessConfig_RefreshesProvisionerScriptsWithoutForce verifies
// that a non-force upgrade of a bundled harness-config (directory name equals
// the harness name) replaces stale provisioner scripts with the bundled
// copies, backs each one up first, reports refresh_file actions, and
// preserves locally edited tracked bundled files.
func TestUpgradeHarnessConfig_RefreshesProvisionerScriptsWithoutForce(t *testing.T) {
	manifestData, err := json.Marshal(harnessConfigSeedManifest{
		Version: harnessConfigSeedManifestVersion,
		Files: map[string]string{
			"dialect.yaml": sha256Digest([]byte("# bundled dialect v1")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	existing := map[string]string{
		"config.yaml":                 upgradeFixtureConfig,
		"dialect.yaml":                "# user dialect",
		HarnessConfigSeedManifestFile: string(manifestData),
	}
	for rel, content := range staleScripts {
		existing[rel] = content
	}
	hcDir, harnessesFS := upgradeFixture(t, "myh", existing)
	h := &MockHarness{NameVal: "myh"}

	// Dry run reports the refresh without writing anything.
	plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
		DryRun:      true,
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("UpgradeHarnessConfig (dry run) failed: %v", err)
	}
	if !plan.Changed {
		t.Error("dry-run plan should report changes")
	}
	refreshed := actionsOfType(plan, "refresh_file")
	if len(refreshed) != 3 {
		t.Errorf("refresh_file actions = %v, want provision.py, scion_harness.py and capture_auth.py", refreshed)
	}
	for rel := range staleScripts {
		a, ok := refreshed[rel]
		if !ok {
			t.Errorf("missing refresh_file action for %s", rel)
			continue
		}
		if strings.Contains(a.Detail, "replaced") || strings.Contains(a.Detail, "backup") {
			t.Errorf("dry-run detail for %s should be neutral, got %q", rel, a.Detail)
		}
	}
	if len(plan.Backups) != 0 {
		t.Errorf("dry run should not write backups, got %v", plan.Backups)
	}
	assertFileContents(t, hcDir, staleScripts)

	plan, err = UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("UpgradeHarnessConfig failed: %v", err)
	}
	assertFileContents(t, hcDir, map[string]string{
		"provision.py":     "# bundled provision v2",
		"scion_harness.py": "# bundled lib v2",
		"capture_auth.py":  "# bundled capture v2",
		"dialect.yaml":     "# user dialect",
	})

	// Each replaced script was backed up with the same naming as config.yaml.
	if len(plan.Backups) != 3 {
		t.Fatalf("backups = %v, want 3", plan.Backups)
	}
	ts := fixedTime().UTC().Format("20060102T150405Z")
	for rel, staleContent := range staleScripts {
		backup := filepath.Join(hcDir, rel+".bak."+ts)
		data, err := os.ReadFile(backup)
		if err != nil {
			t.Errorf("missing backup for %s: %v", rel, err)
			continue
		}
		if string(data) != staleContent {
			t.Errorf("backup of %s = %q, want %q", rel, string(data), staleContent)
		}
		if a := actionsOfType(plan, "refresh_file")[rel]; !strings.Contains(a.Detail, filepath.Base(backup)) {
			t.Errorf("refresh_file detail for %s = %q, want it to name the backup", rel, a.Detail)
		}
	}

	// A second upgrade is a no-op once scripts match the bundle.
	plan, err = UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("second UpgradeHarnessConfig failed: %v", err)
	}
	if plan.Changed {
		t.Errorf("second upgrade should be a no-op, got actions %+v", plan.Actions)
	}
}

// TestUpgradeHarnessConfig_CustomNamedConfigKeepsScripts is the regression
// test for a custom-named harness-config that reuses a bundled harness type
// (e.g. "install --name my-myh" with harness: myh). Upgrade must keep its own
// provisioner scripts, while still running its other actions such as adding
// missing support files.
func TestUpgradeHarnessConfig_CustomNamedConfigKeepsScripts(t *testing.T) {
	custom := map[string]string{
		"provision.py":     "# my customised provisioner",
		"scion_harness.py": "# my lib",
		"capture_auth.py":  "# my capture",
	}
	existing := map[string]string{"config.yaml": upgradeFixtureConfig}
	for rel, content := range custom {
		existing[rel] = content
	}
	hcDir, harnessesFS := upgradeFixture(t, "my-myh", existing)
	h := &MockHarness{NameVal: "myh"}

	for _, dryRun := range []bool{true, false} {
		plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			DryRun:      dryRun,
			Now:         fixedTime,
			HarnessesFS: harnessesFS,
		})
		if err != nil {
			t.Fatalf("UpgradeHarnessConfig (dryRun=%v) failed: %v", dryRun, err)
		}
		if got := actionsOfType(plan, "refresh_file"); len(got) != 0 {
			t.Errorf("dryRun=%v: custom-named config got refresh_file actions %v", dryRun, got)
		}
		if len(plan.Backups) != 0 {
			t.Errorf("dryRun=%v: unexpected backups %v", dryRun, plan.Backups)
		}
		if _, ok := actionsOfType(plan, "add_file")["dialect.yaml"]; !ok {
			t.Errorf("dryRun=%v: expected add_file dialect.yaml, got %+v", dryRun, plan.Actions)
		}
		assertFileContents(t, hcDir, custom)
	}
	assertFileContents(t, hcDir, map[string]string{"dialect.yaml": "# bundled dialect"})
}

// TestUpgradeHarnessConfig_SkipsSymlinkedProvisionerScript verifies that
// upgrade neither writes through nor replaces a symlinked provisioner script,
// and reports it as a skip_file action.
func TestUpgradeHarnessConfig_SkipsSymlinkedProvisionerScript(t *testing.T) {
	hcDir, harnessesFS := upgradeFixture(t, "myh", map[string]string{
		"config.yaml":      upgradeFixtureConfig,
		"scion_harness.py": "# bundled lib v2",
		"capture_auth.py":  "# bundled capture v2",
		"dialect.yaml":     "# bundled dialect",
	})
	linkTarget := filepath.Join(t.TempDir(), "my-provision.py")
	if err := os.WriteFile(linkTarget, []byte("# my linked provision"), 0644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(hcDir, "provision.py")
	if err := os.Symlink(linkTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	plan, err := UpgradeHarnessConfig(hcDir, &MockHarness{NameVal: "myh"}, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("UpgradeHarnessConfig failed: %v", err)
	}
	if _, ok := actionsOfType(plan, "skip_file")["provision.py"]; !ok {
		t.Errorf("expected skip_file provision.py, got %+v", plan.Actions)
	}
	if got := actionsOfType(plan, "refresh_file"); len(got) != 0 {
		t.Errorf("unexpected refresh_file actions %v", got)
	}
	if plan.Changed {
		t.Errorf("skipping a symlink should not count as a change, got %+v", plan.Actions)
	}
	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("provision.py symlink was replaced")
	}
	assertFileContents(t, filepath.Dir(linkTarget), map[string]string{"my-provision.py": "# my linked provision"})
}

// TestUpgradeHarnessConfig_SkipsSeedSkipFiles verifies that a non-force upgrade
// skips the same build-only files as seeding (seedSkipFiles), still copies
// legitimate support files, and leaves any skipped file already present in
// home/ untouched (ptone/scion#9195).
func TestUpgradeHarnessConfig_SkipsSeedSkipFiles(t *testing.T) {
	configYAML := "harness: myh\nimage: img:latest\nuser: scion\nconfig_dir: .myh\n"
	hcDir := filepath.Join(t.TempDir(), "myh")
	existingReadmeDir := filepath.Join(hcDir, "home", ".myh")
	if err := os.MkdirAll(existingReadmeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
		t.Fatal(err)
	}
	const existingReadmeContent = "# pre-existing readme in agent home"
	existingReadmePath := filepath.Join(existingReadmeDir, "README.md")
	if err := os.WriteFile(existingReadmePath, []byte(existingReadmeContent), 0644); err != nil {
		t.Fatal(err)
	}

	harnessesFS := fstest.MapFS{
		"myh/config.yaml":       &fstest.MapFile{Data: []byte(configYAML)},
		"myh/dialect.yaml":      &fstest.MapFile{Data: []byte("# bundled dialect")},
		"myh/home/.bashrc":      &fstest.MapFile{Data: []byte("# bundled bashrc")},
		"myh/home/.gitkeep":     &fstest.MapFile{Data: []byte("")},
		"myh/Dockerfile":        &fstest.MapFile{Data: []byte("FROM scratch")},
		"myh/cloudbuild.yaml":   &fstest.MapFile{Data: []byte("steps: []")},
		"myh/README.md":         &fstest.MapFile{Data: []byte("# bundled readme")},
		"myh/provision_test.py": &fstest.MapFile{Data: []byte("# test")},
		"myh/init-firewall.sh":  &fstest.MapFile{Data: []byte("#!/bin/bash")},
		"myh/.gitkeep":          &fstest.MapFile{Data: []byte("")},
	}

	h := &MockHarness{NameVal: "myh"}
	for _, dryRun := range []bool{true, false} {
		plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			DryRun:      dryRun,
			Now:         fixedTime,
			HarnessesFS: harnessesFS,
		})
		if err != nil {
			t.Fatalf("UpgradeHarnessConfig (dryRun=%v) failed: %v", dryRun, err)
		}
		added := actionsOfType(plan, "add_file")
		if _, ok := added["dialect.yaml"]; !ok {
			t.Errorf("dryRun=%v: expected add_file dialect.yaml, got %+v", dryRun, plan.Actions)
		}
		if _, ok := added["home/.bashrc"]; !ok {
			t.Errorf("dryRun=%v: expected add_file home/.bashrc, got %+v", dryRun, plan.Actions)
		}
		for _, a := range plan.Actions {
			if IsHarnessConfigSeedSkipFile(a.Path) {
				t.Errorf("dryRun=%v: unexpected action for skipped file: %+v", dryRun, a)
			}
		}
	}

	// Legitimate support files were copied.
	assertFileContents(t, hcDir, map[string]string{
		"dialect.yaml": "# bundled dialect",
		"home/.bashrc": "# bundled bashrc",
	})

	// Skipped build-only files were not copied into targetDir or home/.
	for _, rel := range []string{
		"Dockerfile",
		"home/.myh/Dockerfile",
		"cloudbuild.yaml",
		"home/.myh/cloudbuild.yaml",
		"provision_test.py",
		"home/.myh/provision_test.py",
		"init-firewall.sh",
		"home/.myh/init-firewall.sh",
		".gitkeep",
		"home/.gitkeep",
		"home/.myh/.gitkeep",
		"README.md",
	} {
		if _, err := os.Lstat(filepath.Join(hcDir, rel)); err == nil {
			t.Errorf("expected skipped file %s not to be copied on upgrade", rel)
		}
	}

	// A skipped file already present in home/ is left untouched.
	assertFileContents(t, hcDir, map[string]string{
		"home/.myh/README.md": existingReadmeContent,
	})

	// A second upgrade is a no-op.
	plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("second UpgradeHarnessConfig failed: %v", err)
	}
	if plan.Changed || len(plan.Actions) != 0 {
		t.Errorf("second upgrade should be a no-op, got changed=%v actions=%+v", plan.Changed, plan.Actions)
	}
}

// TestUpgradeHarnessConfig_SkipsPatternMatchedFiles verifies that a non-force
// upgrade skips pattern-matched test files (*.test.mjs, *_test.py) and
// __init__.py, still copies runtime support files, and leaves pre-existing
// pattern-matched files in home/ untouched (ptone/scion#9200).
func TestUpgradeHarnessConfig_SkipsPatternMatchedFiles(t *testing.T) {
	configYAML := "harness: myh\nimage: img:latest\nuser: scion\nconfig_dir: .myh\n"
	hcDir := filepath.Join(t.TempDir(), "myh")
	existingPluginsDir := filepath.Join(hcDir, "home", ".myh", "plugins")
	if err := os.MkdirAll(existingPluginsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
		t.Fatal(err)
	}
	const existingTestContent = "// pre-existing user test file"
	if err := os.WriteFile(filepath.Join(existingPluginsDir, "scion-bridge.test.mjs"), []byte(existingTestContent), 0644); err != nil {
		t.Fatal(err)
	}

	harnessesFS := fstest.MapFS{
		"myh/config.yaml":                             &fstest.MapFile{Data: []byte(configYAML)},
		"myh/helper_test.py":                          &fstest.MapFile{Data: []byte("# helper test")},
		"myh/__init__.py":                             &fstest.MapFile{Data: []byte("")},
		"myh/root.test.mjs":                           &fstest.MapFile{Data: []byte("// root test")},
		"myh/home/.myh/plugins/scion-bridge.js":       &fstest.MapFile{Data: []byte("// bundled bridge")},
		"myh/home/.myh/plugins/scion-bridge.test.mjs": &fstest.MapFile{Data: []byte("// bundled test")},
		"myh/home/.myh/plugins/other.test.mjs":        &fstest.MapFile{Data: []byte("// other bundled test")},
	}

	h := &MockHarness{NameVal: "myh"}
	for _, dryRun := range []bool{true, false} {
		plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			DryRun:      dryRun,
			Now:         fixedTime,
			HarnessesFS: harnessesFS,
		})
		if err != nil {
			t.Fatalf("UpgradeHarnessConfig (dryRun=%v) failed: %v", dryRun, err)
		}
		added := actionsOfType(plan, "add_file")
		if _, ok := added["home/.myh/plugins/scion-bridge.js"]; !ok {
			t.Errorf("dryRun=%v: expected add_file home/.myh/plugins/scion-bridge.js, got %+v", dryRun, plan.Actions)
		}
		for _, a := range plan.Actions {
			base := filepath.Base(a.Path)
			if base == "helper_test.py" || base == "__init__.py" || base == "root.test.mjs" || base == "scion-bridge.test.mjs" || base == "other.test.mjs" {
				t.Errorf("dryRun=%v: unexpected action for skipped file: %+v", dryRun, a)
			}
		}
	}

	// Legitimate runtime file was copied; pre-existing test file is untouched.
	assertFileContents(t, hcDir, map[string]string{
		"home/.myh/plugins/scion-bridge.js":       "// bundled bridge",
		"home/.myh/plugins/scion-bridge.test.mjs": existingTestContent,
	})

	// Pattern-matched and __init__.py files were not copied.
	for _, rel := range []string{
		"helper_test.py",
		"home/.myh/helper_test.py",
		"__init__.py",
		"home/.myh/__init__.py",
		"root.test.mjs",
		"home/.myh/root.test.mjs",
		"home/.myh/plugins/other.test.mjs",
	} {
		if _, err := os.Lstat(filepath.Join(hcDir, filepath.FromSlash(rel))); err == nil {
			t.Errorf("expected skipped file %s not to be copied on upgrade", rel)
		}
	}

	// Second upgrade is a no-op.
	plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
		Now:         fixedTime,
		HarnessesFS: harnessesFS,
	})
	if err != nil {
		t.Fatalf("second UpgradeHarnessConfig failed: %v", err)
	}
	if plan.Changed || len(plan.Actions) != 0 {
		t.Errorf("second upgrade should be a no-op, got changed=%v actions=%+v", plan.Changed, plan.Actions)
	}
}

func TestUpgradeHarnessConfig_BundledFileManifestParity(t *testing.T) {
	t.Run("tracked unmodified refresh and local edit preservation", func(t *testing.T) {
		v1 := fstest.MapFS{
			"myh/config.yaml":             &fstest.MapFile{Data: []byte(upgradeFixtureConfig)},
			"myh/dialect.yaml":            &fstest.MapFile{Data: []byte("# dialect v1")},
			"myh/home/.bashrc":            &fstest.MapFile{Data: []byte("# bashrc v1")},
			"myh/home/.myh/settings.json": &fstest.MapFile{Data: []byte(`{"v":1}`)},
		}
		v2 := fstest.MapFS{
			"myh/config.yaml":             &fstest.MapFile{Data: []byte(upgradeFixtureConfig)},
			"myh/dialect.yaml":            &fstest.MapFile{Data: []byte("# dialect v2")},
			"myh/home/.bashrc":            &fstest.MapFile{Data: []byte("# bashrc v2")},
			"myh/home/.myh/settings.json": &fstest.MapFile{Data: []byte(`{"v":2}`)},
		}

		hcDir := filepath.Join(t.TempDir(), "myh")
		if err := SeedHarnessConfigFromDir(hcDir, v1, "myh", false); err != nil {
			t.Fatalf("seed v1: %v", err)
		}
		// Edit settings.json locally; chmod +x on home/.bashrc.
		writeFile(t, filepath.Join(hcDir, "home", ".myh", "settings.json"), `{"local":true}`)
		if runtime.GOOS != "windows" {
			if err := os.Chmod(filepath.Join(hcDir, "home", ".bashrc"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		h := &MockHarness{NameVal: "myh"}
		// Dry run reports actions without writing files, backups, or updating manifest.
		dryPlan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			DryRun:      true,
			Now:         fixedTime,
			HarnessesFS: v2,
		})
		if err != nil {
			t.Fatalf("dry-run upgrade: %v", err)
		}
		if !dryPlan.Changed {
			t.Fatal("dry-run plan should report Changed=true")
		}
		if len(dryPlan.Backups) != 0 {
			t.Errorf("dry-run should write no backups, got %v", dryPlan.Backups)
		}
		refreshed := actionsOfType(dryPlan, "refresh_file")
		for _, rel := range []string{"dialect.yaml", "home/.bashrc"} {
			if _, ok := refreshed[rel]; !ok {
				t.Errorf("dry-run missing refresh_file for %s, got %+v", rel, dryPlan.Actions)
			}
		}
		skipped := actionsOfType(dryPlan, "skip_file")
		if a, ok := skipped["home/.myh/settings.json"]; !ok || a.Detail != "local modifications detected; preserved" {
			t.Errorf("dry-run skip_file for settings.json = %+v, want local modifications preserved", a)
		}
		assertFileContents(t, hcDir, map[string]string{
			"dialect.yaml":            "# dialect v1",
			"home/.bashrc":            "# bashrc v1",
			"home/.myh/settings.json": `{"local":true}`,
		})
		if _, err := os.Stat(filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir)); !os.IsNotExist(err) {
			t.Errorf("dry-run created backup dir: %v", err)
		}

		// Real run refreshes unmodified files with backups under .scion-upgrade-backups/.
		plan, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			Now:         fixedTime,
			HarnessesFS: v2,
		})
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		assertFileContents(t, hcDir, map[string]string{
			"dialect.yaml":            "# dialect v2",
			"home/.bashrc":            "# bashrc v2",
			"home/.myh/settings.json": `{"local":true}`,
		})
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filepath.Join(hcDir, "home", ".bashrc"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o755 {
				t.Errorf("home/.bashrc mode = %v, want 0755 preserved", info.Mode().Perm())
			}
		}
		ts := fixedTime().UTC().Format("20060102T150405Z")
		wantBackups := map[string]string{
			filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir, ts, "dialect.yaml"):    "# dialect v1",
			filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir, ts, "home", ".bashrc"): "# bashrc v1",
		}
		if len(plan.Backups) != len(wantBackups) {
			t.Fatalf("plan.Backups = %v, want %d entries", plan.Backups, len(wantBackups))
		}
		for bpath, wantBody := range wantBackups {
			got, err := os.ReadFile(bpath)
			if err != nil {
				t.Fatalf("read backup %s: %v", bpath, err)
			}
			if string(got) != wantBody {
				t.Errorf("backup %s = %q, want %q", bpath, string(got), wantBody)
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(bpath)
				if err != nil {
					t.Fatalf("stat backup %s: %v", bpath, err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("backup %s mode = %04o, want 0600", bpath, info.Mode().Perm())
				}
			}
		}
		if runtime.GOOS != "windows" {
			for _, dirPath := range []string{
				filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir),
				filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir, ts),
				filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir, ts, "home"),
			} {
				info, err := os.Stat(dirPath)
				if err != nil {
					t.Fatalf("stat backup dir %s: %v", dirPath, err)
				}
				if info.Mode().Perm() != 0o700 {
					t.Errorf("backup dir %s mode = %04o, want 0700", dirPath, info.Mode().Perm())
				}
			}
		}

		// Second run: unmodified files are unchanged; locally edited file still skips without Changed.
		plan2, err := UpgradeHarnessConfig(hcDir, h, HarnessConfigUpgradeOptions{
			Now:         fixedTime,
			HarnessesFS: v2,
		})
		if err != nil {
			t.Fatalf("second upgrade: %v", err)
		}
		if plan2.Changed {
			t.Errorf("second upgrade should not report Changed, got actions %+v", plan2.Actions)
		}
		if _, ok := actionsOfType(plan2, "skip_file")["home/.myh/settings.json"]; !ok {
			t.Errorf("expected skip_file for locally modified settings.json on second run, got %+v", plan2.Actions)
		}
	})

	t.Run("cold-start without manifest backs up and refreshes", func(t *testing.T) {
		hcDir := filepath.Join(t.TempDir(), "myh")
		writeFile(t, filepath.Join(hcDir, "config.yaml"), upgradeFixtureConfig)
		writeFile(t, filepath.Join(hcDir, "dialect.yaml"), "# pre-manifest dialect")
		writeFile(t, filepath.Join(hcDir, "home", ".bashrc"), "# pre-manifest bashrc")

		v2 := fstest.MapFS{
			"myh/config.yaml":  &fstest.MapFile{Data: []byte(upgradeFixtureConfig)},
			"myh/dialect.yaml": &fstest.MapFile{Data: []byte("# dialect v2")},
			"myh/home/.bashrc": &fstest.MapFile{Data: []byte("# bashrc v2")},
		}

		plan, err := UpgradeHarnessConfig(hcDir, &MockHarness{NameVal: "myh"}, HarnessConfigUpgradeOptions{
			Now:         fixedTime,
			HarnessesFS: v2,
		})
		if err != nil {
			t.Fatalf("cold-start upgrade: %v", err)
		}
		if !plan.Changed {
			t.Fatal("expected cold-start upgrade Changed=true")
		}
		assertFileContents(t, hcDir, map[string]string{
			"dialect.yaml": "# dialect v2",
			"home/.bashrc": "# bashrc v2",
		})
		ts := fixedTime().UTC().Format("20060102T150405Z")
		assertFileContents(t, filepath.Join(hcDir, HarnessConfigUpgradeBackupsDir, ts), map[string]string{
			"dialect.yaml": "# pre-manifest dialect",
			"home/.bashrc": "# pre-manifest bashrc",
		})
		m := readTestSeedManifest(t, hcDir)
		if m.Files["home/.bashrc"] != sha256Digest([]byte("# bashrc v2")) {
			t.Errorf("manifest home/.bashrc = %q, want v2 hash", m.Files["home/.bashrc"])
		}
	})
}
