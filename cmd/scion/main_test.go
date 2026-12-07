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

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildScionBinary(t *testing.T) string {
	t.Helper()
	binName := "scion"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build ./cmd/scion failed: %v\n%s", err, out)
	}
	return binPath
}

// cleanEnvForFreshHome returns a copy of os.Environ() with SCION_*,
// RCLONE_CONFIG, XDG_CONFIG_HOME, HOME, USERPROFILE, and APPDATA removed,
// then sets the provided overrides.
func cleanEnvForFreshHome(overrides map[string]string) []string {
	drop := map[string]bool{
		"RCLONE_CONFIG":   true,
		"XDG_CONFIG_HOME": true,
		"HOME":            true,
		"USERPROFILE":     true,
		"APPDATA":         true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "SCION_") || drop[upper] {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("scion --version created unexpected entries under fresh HOME: %v", names)
	}
}

func TestStartup_FreshHomeDoesNotCreateRcloneConfigDir(t *testing.T) {
	binPath := buildScionBinary(t)

	t.Run("default HOME without XDG_CONFIG_HOME", func(t *testing.T) {
		tmpHome := t.TempDir()
		overrides := map[string]string{
			"HOME":        tmpHome,
			"USERPROFILE": tmpHome,
		}
		if runtime.GOOS == "windows" {
			overrides["APPDATA"] = filepath.Join(tmpHome, "AppData", "Roaming")
		}

		cmd := exec.Command(binPath, "--version")
		cmd.Env = cleanEnvForFreshHome(overrides)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scion --version failed: %v\n%s", err, out)
		}

		assertDirEmpty(t, tmpHome)
	})

	t.Run("explicit XDG_CONFIG_HOME", func(t *testing.T) {
		tmpHome := t.TempDir()
		tmpXDG := filepath.Join(t.TempDir(), "xdg-config")
		overrides := map[string]string{
			"HOME":            tmpHome,
			"USERPROFILE":     tmpHome,
			"XDG_CONFIG_HOME": tmpXDG,
		}
		if runtime.GOOS == "windows" {
			overrides["APPDATA"] = filepath.Join(tmpHome, "AppData", "Roaming")
		}

		cmd := exec.Command(binPath, "--version")
		cmd.Env = cleanEnvForFreshHome(overrides)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scion --version failed: %v\n%s", err, out)
		}

		assertDirEmpty(t, tmpHome)
		if _, err := os.Stat(tmpXDG); !os.IsNotExist(err) {
			t.Fatalf("scion --version created unexpected XDG_CONFIG_HOME dir %q (err=%v)", tmpXDG, err)
		}
	})
}
