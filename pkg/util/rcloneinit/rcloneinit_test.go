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

package rcloneinit_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/rcloneinit"
	rcloneconfig "github.com/rclone/rclone/fs/config"
)

const (
	helperModeEnv = "RCLONEINIT_TEST_HELPER_MODE"
	childBinEnv   = "RCLONEINIT_TEST_CHILD_BIN"
)

const childProbeSource = `package main

import (
	"encoding/json"
	"os"
)

func main() {
	val, ok := os.LookupEnv("RCLONE_CONFIG")
	_ = json.NewEncoder(os.Stdout).Encode(struct {
		Val     string ` + "`json:\"val\"`" + `
		Present bool   ` + "`json:\"present\"`" + `
	}{Val: val, Present: ok})
}
`

func buildChildProbe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(childProbeSource), 0o600); err != nil {
		t.Fatalf("write child probe: %v", err)
	}
	bin := filepath.Join(dir, "envprobe")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build child probe: %v\n%s", err, out)
	}
	return bin
}

type helperReport struct {
	PreRestoreVal      string `json:"pre_restore_val"`
	PreRestorePresent  bool   `json:"pre_restore_present"`
	PostRestoreVal     string `json:"post_restore_val"`
	PostRestorePresent bool   `json:"post_restore_present"`
	ChildVal           string `json:"child_val"`
	ChildPresent       bool   `json:"child_present"`
	ConfigPath         string `json:"config_path"`
	SecondRestoreKept  bool   `json:"second_restore_kept"`
}

// TestHelper_Process is invoked as a subprocess by the tests below so each
// case runs in a fresh process where pkg/util/rcloneinit.init() and
// github.com/rclone/rclone/fs/config.init() execute against controlled
// HOME/XDG_CONFIG_HOME/APPDATA/RCLONE_CONFIG values.
func TestHelper_Process(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode == "" {
		return
	}

	var rep helperReport
	rep.PreRestoreVal, rep.PreRestorePresent = os.LookupEnv("RCLONE_CONFIG")
	rep.ConfigPath = rcloneconfig.GetConfigPath()

	rcloneinit.Restore()

	rep.PostRestoreVal, rep.PostRestorePresent = os.LookupEnv("RCLONE_CONFIG")

	// Spawn a separate child binary (one that does not import rcloneinit)
	// after Restore() with inherited environment (cmd.Env == nil) to verify
	// what child processes actually inherit.
	childBin := os.Getenv(childBinEnv)
	if childBin == "" {
		t.Fatalf("%s not set", childBinEnv)
	}
	childCmd := exec.Command(childBin)
	childOut, err := childCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child probe failed: %v\n%s", err, childOut)
	}
	var childRep struct {
		Val     string `json:"val"`
		Present bool   `json:"present"`
	}
	if err := json.Unmarshal(childOut, &childRep); err != nil {
		t.Fatalf("unmarshal child report: %v\nraw: %s", err, childOut)
	}
	rep.ChildVal = childRep.Val
	rep.ChildPresent = childRep.Present

	// Verify Restore() is idempotent and does not unset a later caller-set value.
	const sentinel = "caller-set-after-restore"
	if err := os.Setenv("RCLONE_CONFIG", sentinel); err != nil {
		t.Fatalf("Setenv sentinel: %v", err)
	}
	rcloneinit.Restore()
	gotAfterSecond, okAfterSecond := os.LookupEnv("RCLONE_CONFIG")
	rep.SecondRestoreKept = okAfterSecond && gotAfterSecond == sentinel

	out, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal helper report: %v", err)
	}
	_, _ = os.Stdout.WriteString("HELPER_REPORT:" + string(out) + "\n")
}

func runHelper(t *testing.T, mode string, envOverrides map[string]string) helperReport {
	t.Helper()
	childBin := buildChildProbe(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelper_Process$")
	env := cleanBaseEnv(os.Environ())
	env = append(env, helperModeEnv+"="+mode, childBinEnv+"="+childBin)
	for k, v := range envOverrides {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper subprocess failed: %v\n%s", err, out)
	}
	line, ok := extractPrefixedLine(string(out), "HELPER_REPORT:")
	if !ok {
		t.Fatalf("helper output missing HELPER_REPORT:\n%s", out)
	}
	var rep helperReport
	if err := json.Unmarshal([]byte(line), &rep); err != nil {
		t.Fatalf("unmarshal helper report: %v\nraw: %s", err, line)
	}
	return rep
}

func cleanBaseEnv(base []string) []string {
	drop := map[string]bool{
		"RCLONE_CONFIG":   true,
		"XDG_CONFIG_HOME": true,
		"HOME":            true,
		"USERPROFILE":     true,
		"APPDATA":         true,
		helperModeEnv:     true,
		childBinEnv:       true,
	}
	var out []string
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "SCION_") || drop[upper] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func extractPrefixedLine(s, prefix string) (string, bool) {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix), true
		}
	}
	return "", false
}

func TestFreshHome_NoRcloneDirCreatedAndChildEnvClean(t *testing.T) {
	tmpHome := t.TempDir()
	overrides := map[string]string{
		"HOME":        tmpHome,
		"USERPROFILE": tmpHome,
	}
	if runtime.GOOS == "windows" {
		overrides["APPDATA"] = filepath.Join(tmpHome, "AppData", "Roaming")
	}

	rep := runHelper(t, "fresh", overrides)

	entries, err := os.ReadDir(tmpHome)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", tmpHome, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected fresh HOME to remain empty, found %d entries", len(entries))
	}
	if !rep.PreRestorePresent || rep.PreRestoreVal != os.DevNull {
		t.Errorf("pre-restore RCLONE_CONFIG = (%q, %v), want (%q, true)", rep.PreRestoreVal, rep.PreRestorePresent, os.DevNull)
	}
	if rep.PostRestorePresent {
		t.Errorf("post-restore RCLONE_CONFIG = (%q, true), want unset", rep.PostRestoreVal)
	}
	if rep.ChildPresent {
		t.Errorf("child process inherited RCLONE_CONFIG = (%q, true), want unset", rep.ChildVal)
	}
	if !rep.SecondRestoreKept {
		t.Errorf("second Restore() unexpectedly cleared caller-set RCLONE_CONFIG")
	}
	if rep.ConfigPath == "" || rep.ConfigPath == os.DevNull {
		t.Errorf("rclone default ConfigPath = %q, want default rclone.conf path", rep.ConfigPath)
	}
}

func TestExistingRcloneConf_StillFoundAndLoaded(t *testing.T) {
	tmpHome := t.TempDir()
	var confDir string
	overrides := map[string]string{
		"HOME":        tmpHome,
		"USERPROFILE": tmpHome,
	}
	if runtime.GOOS == "windows" {
		appData := filepath.Join(tmpHome, "AppData", "Roaming")
		overrides["APPDATA"] = appData
		confDir = filepath.Join(appData, "rclone")
	} else {
		confDir = filepath.Join(tmpHome, ".config", "rclone")
	}

	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", confDir, err)
	}
	confPath := filepath.Join(confDir, "rclone.conf")
	if err := os.WriteFile(confPath, []byte("[testremote]\ntype = local\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", confPath, err)
	}

	rep := runHelper(t, "existing", overrides)

	if rep.ConfigPath != confPath {
		t.Errorf("rclone ConfigPath = %q, want %q", rep.ConfigPath, confPath)
	}
	if data, err := os.ReadFile(rep.ConfigPath); err != nil || !strings.Contains(string(data), "[testremote]") {
		t.Errorf("ReadFile(%q) = (%q, %v), want existing rclone.conf content", rep.ConfigPath, string(data), err)
	}
	if rep.PostRestorePresent {
		t.Errorf("post-restore RCLONE_CONFIG = (%q, true), want unset", rep.PostRestoreVal)
	}
	if rep.ChildPresent {
		t.Errorf("child process inherited RCLONE_CONFIG = (%q, true), want unset", rep.ChildVal)
	}
}

func TestExistingRcloneConf_XDGConfigHomeStillFound(t *testing.T) {
	tmpHome := t.TempDir()
	tmpXDG := filepath.Join(t.TempDir(), "xdg-config")
	confDir := filepath.Join(tmpXDG, "rclone")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", confDir, err)
	}
	confPath := filepath.Join(confDir, "rclone.conf")
	if err := os.WriteFile(confPath, []byte("[xdgremote]\ntype = local\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", confPath, err)
	}

	overrides := map[string]string{
		"HOME":            tmpHome,
		"USERPROFILE":     tmpHome,
		"XDG_CONFIG_HOME": tmpXDG,
	}
	if runtime.GOOS == "windows" {
		overrides["APPDATA"] = filepath.Join(tmpHome, "AppData", "Roaming")
	}

	rep := runHelper(t, "existing-xdg", overrides)

	if rep.ConfigPath != confPath {
		t.Errorf("rclone ConfigPath = %q, want %q", rep.ConfigPath, confPath)
	}
	if rep.PostRestorePresent {
		t.Errorf("post-restore RCLONE_CONFIG = (%q, true), want unset", rep.PostRestoreVal)
	}
	if rep.ChildPresent {
		t.Errorf("child process inherited RCLONE_CONFIG = (%q, true), want unset", rep.ChildVal)
	}
}

func TestUserSuppliedRcloneConfig_PreservedForProcessAndChildren(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{name: "custom path", value: filepath.Join(t.TempDir(), "custom-rclone.conf")},
		{name: "explicit empty string", value: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			overrides := map[string]string{
				"HOME":          tmpHome,
				"USERPROFILE":   tmpHome,
				"RCLONE_CONFIG": tc.value,
			}
			if runtime.GOOS == "windows" {
				overrides["APPDATA"] = filepath.Join(tmpHome, "AppData", "Roaming")
			}

			rep := runHelper(t, "user-supplied", overrides)

			entries, err := os.ReadDir(tmpHome)
			if err != nil {
				t.Fatalf("ReadDir(%q): %v", tmpHome, err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected fresh HOME to remain empty, found %d entries", len(entries))
			}
			if !rep.PreRestorePresent || rep.PreRestoreVal != tc.value {
				t.Errorf("pre-restore RCLONE_CONFIG = (%q, %v), want (%q, true)", rep.PreRestoreVal, rep.PreRestorePresent, tc.value)
			}
			if !rep.PostRestorePresent || rep.PostRestoreVal != tc.value {
				t.Errorf("post-restore RCLONE_CONFIG = (%q, %v), want (%q, true)", rep.PostRestoreVal, rep.PostRestorePresent, tc.value)
			}
			if !rep.ChildPresent || rep.ChildVal != tc.value {
				t.Errorf("child RCLONE_CONFIG = (%q, %v), want (%q, true)", rep.ChildVal, rep.ChildPresent, tc.value)
			}
		})
	}
}
