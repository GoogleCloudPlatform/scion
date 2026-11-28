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

package telemetry

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sandboxHomeDir is the per-binary throwaway directory TestMain points HOME,
// USERPROFILE and the XDG base directories at, so host/container markers such
// as ~/.scion/analytics-outbox-hub and ~/.scion/telemetry-gcp-credentials.json
// never leak into telemetry tests.
var sandboxHomeDir string

// postTestMainScionEnv snapshots every SCION_* env var still set right after
// TestMain finishes scrubbing, before m.Run().
var postTestMainScionEnv map[string]string

// resolveRealGoCaches exports GOCACHE, GOMODCACHE and GOPATH before TestMain
// redirects HOME and XDG_CACHE_HOME to a throwaway directory, so child `go`
// invocations (e.g. cross_process_evidence_test.go) keep using the real caches
// instead of populating read-only module caches under sandboxHomeDir.
func resolveRealGoCaches() {
	names := []string{"GOCACHE", "GOMODCACHE", "GOPATH"}
	var missing []string
	for _, name := range names {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return
	}
	out, err := exec.Command("go", append([]string{"env"}, missing...)...).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to resolve real %s via `go env`: %v\n", strings.Join(missing, ", "), err)
		return
	}
	values := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(values) != len(missing) {
		fmt.Fprintf(os.Stderr, "TestMain: unexpected `go env %s` output (%d line(s), want %d)\n", strings.Join(missing, " "), len(values), len(missing))
		return
	}
	for i, name := range missing {
		if values[i] == "" {
			continue
		}
		_ = os.Setenv(name, values[i])
	}
}

func disableGoTelemetry(configHome string) error {
	dir := filepath.Join(configHome, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o644)
}

func removeSandboxHome(dir string) error {
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.Mode()&0o200 == 0 {
			_ = os.Chmod(path, info.Mode()|0o200)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// scrubAmbientScionEnv unsets every SCION_* environment variable except
// SCION_TEST_* helper-process controls, so tests in this package do not depend
// on the host or agent container's ambient SCION_* environment.
func scrubAmbientScionEnv() {
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(key, "SCION_") {
			continue
		}
		if strings.HasPrefix(key, "SCION_TEST_") {
			continue
		}
		_ = os.Unsetenv(key)
	}
}

// TestMain isolates pkg/sciontool/telemetry tests from the host/container's
// ambient SCION_* environment variables and HOME-relative markers (such as
// ~/.scion/analytics-outbox-hub and ~/.scion/telemetry-gcp-credentials.json).
func TestMain(m *testing.M) {
	// TestMetricHookChild re-execs this test binary with SCION_TEST_HOOK_PORT
	// and explicit synthetic SCION_* identity vars on top of the parent test
	// binary's already-scrubbed environment. Preserve those child inputs.
	if os.Getenv("SCION_TEST_HOOK_PORT") != "" {
		os.Exit(m.Run())
	}

	scrubAmbientScionEnv()
	resolveRealGoCaches()

	tmpHome, err := os.MkdirTemp("", "sciontool-telemetry-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to create sandbox home: %v\n", err)
		os.Exit(1)
	}
	sandboxHomeDir = tmpHome
	_ = os.Setenv("HOME", tmpHome)
	_ = os.Setenv("USERPROFILE", tmpHome)
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpHome, ".config"))
	if err := disableGoTelemetry(filepath.Join(tmpHome, ".config")); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to disable go telemetry in sandbox home: %v\n", err)
	}
	_ = os.Setenv("XDG_DATA_HOME", filepath.Join(tmpHome, ".local", "share"))
	_ = os.Setenv("XDG_CACHE_HOME", filepath.Join(tmpHome, ".cache"))
	_ = os.Setenv("XDG_STATE_HOME", filepath.Join(tmpHome, ".local", "state"))

	postTestMainScionEnv = make(map[string]string)
	for _, entry := range os.Environ() {
		if key, val, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(key, "SCION_") {
			postTestMainScionEnv[key] = val
		}
	}

	code := m.Run()
	if err := removeSandboxHome(tmpHome); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to remove sandbox home %s: %v\n", tmpHome, err)
	}
	os.Exit(code)
}

func TestHermetic_AmbientScionEnvCleared(t *testing.T) {
	if postTestMainScionEnv == nil {
		t.Fatal("postTestMainScionEnv was not captured by TestMain")
	}
	for key := range postTestMainScionEnv {
		if strings.HasPrefix(key, "SCION_TEST_") {
			continue
		}
		t.Errorf("ambient %s is set after TestMain scrub; TestMain must clear it", key)
	}
	for _, key := range []string{
		EnvUsageHubIngest,
		"SCION_USAGE_SOURCE",
		"SCION_HARNESS",
		"SCION_LAUNCH_ID",
		"SCION_MODEL",
		"SCION_AGENT_ID",
		"SCION_AGENT_SLUG",
		"SCION_BROKER_ID",
		"SCION_BROKER_NAME",
		"SCION_HUB_NAME",
		EnvEnabled,
		EnvCloudEnabled,
		EnvCloudProvider,
		EnvProjectID,
		EnvMetadataMode,
		EnvGCPCredentials,
	} {
		if _, set := postTestMainScionEnv[key]; set {
			t.Errorf("%s is set after TestMain scrub; TestMain must clear it", key)
		}
	}
}

func TestHermetic_HomeIsSandboxed(t *testing.T) {
	if sandboxHomeDir == "" {
		t.Fatal("sandboxHomeDir was not set by TestMain")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("os.UserHomeDir(): %v", err)
	}
	if home != sandboxHomeDir {
		t.Errorf("os.UserHomeDir() = %q, want sandboxHomeDir %q", home, sandboxHomeDir)
	}
	if IsHubOutboxActive(home) {
		t.Errorf("IsHubOutboxActive(%q) = true in sandbox home, want false", home)
	}
	if _, err := os.Stat(filepath.Join(home, WellKnownGCPCredentialsPath)); err == nil {
		t.Errorf("well-known GCP credentials file exists in sandbox home %q", home)
	}
}
