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

package hubtestutil

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const runTestMainSubprocessEnv = "HUBTESTUTIL_TESTMAIN_SUBPROCESS"

func TestMain(m *testing.M) {
	if os.Getenv(runTestMainSubprocessEnv) == "1" {
		os.Exit(RunTestMain(m))
	}
	os.Exit(m.Run())
}

// TestClearAmbientScionEnv verifies that ClearAmbientScionEnv unsets every key
// in AmbientScionEnvKeys and every variable matching AmbientScionEnvPrefixes
// while preserving deliberate test opt-in variables.
func TestClearAmbientScionEnv(t *testing.T) {
	cleared := append([]string(nil), AmbientScionEnvKeys...)
	cleared = append(cleared,
		"SCION_HUB_TOKEN",
		"SCION_HUB_PROFILE",
		"SCION_SERVER_HUB_HOST",
		"SCION_SEED_SERVER_HUB_EXPERIMENTS",
	)
	preserved := map[string]string{
		"SCION_TEST_POSTGRES_URL":            "postgres://sentinel/test",
		"SCION_TEST_POSTGRES_DSN":            "sentinel-dsn",
		"SCION_TZ_CHILD":                     "sentinel-tz",
		"SCION_PERF_BUDGET_WRITE_WEB_SCHEMA": "sentinel-perf",
		"SCION_HUB_TEST_MEM_GUARD_CHILD":     "1",
		"SCION_HUB_TEST_MEM_CAP_BYTES":       "1048576",
		"SCION_HUB_TEST_MEM_GUARD_INTERVAL":  "50ms",
		"SCION_HUB_TEST_LEAK_REPORT":         "1",
		"SCION_HUB_TEST_LEAK_GUARD_OFF":      "1",
	}

	for _, k := range cleared {
		t.Setenv(k, "ambient-sentinel")
	}
	for k, v := range preserved {
		t.Setenv(k, v)
	}

	ClearAmbientScionEnv()

	for _, k := range cleared {
		if val, ok := os.LookupEnv(k); ok {
			t.Errorf("expected ClearAmbientScionEnv to unset %s, still set to %q", k, val)
		}
	}
	for k, want := range preserved {
		if got, ok := os.LookupEnv(k); !ok || got != want {
			t.Errorf("expected ClearAmbientScionEnv to preserve %s=%q, got (%q, ok=%v)", k, want, got, ok)
		}
	}
}

// TestRunTestMain_ClearsAmbientScionEnv verifies that RunTestMain clears
// ambient SCION_* / SCION_HUB_* / SCION_SERVER_* / SCION_SEED_* environment
// variables before running tests while preserving deliberate test opt-ins.
// Because this file has no build tag, running the package under both the
// default (!integration) and -tags integration builds exercises both
// RunTestMain variants.
func TestRunTestMain_ClearsAmbientScionEnv(t *testing.T) {
	cleared := []string{
		"SCION_PROJECT_ID",
		"SCION_HUB_PROJECT_ID",
		"SCION_PROJECT_TYPE",
		"SCION_AGENT_ID",
		"SCION_HOST_UID",
		"SCION_CLI_MODE",
		"SCION_HUB_ENDPOINT",
		"SCION_HUB_URL",
		"SCION_HUB_TOKEN",
		"SCION_HUB_PROFILE",
		"SCION_SERVER_HUB_HOST",
		"SCION_SEED_SERVER_HUB_EXPERIMENTS",
	}
	preserved := map[string]string{
		"SCION_TEST_POSTGRES_DSN":            "sentinel-dsn",
		"SCION_TZ_CHILD":                     "sentinel-tz",
		"SCION_PERF_BUDGET_WRITE_WEB_SCHEMA": "sentinel-perf",
		"SCION_HUB_TEST_MEM_GUARD_CHILD":     "1",
		"SCION_HUB_TEST_CUSTOM_CONTROL":      "sentinel-hub-test",
	}

	if os.Getenv(runTestMainSubprocessEnv) == "1" {
		for _, k := range cleared {
			if val, ok := os.LookupEnv(k); ok {
				t.Errorf("expected RunTestMain to unset %s, still set to %q", k, val)
			}
		}
		for k, want := range preserved {
			if got, ok := os.LookupEnv(k); !ok || got != want {
				t.Errorf("expected RunTestMain to preserve %s=%q, got (%q, ok=%v)", k, want, got, ok)
			}
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	override := map[string]bool{
		runTestMainSubprocessEnv:  true,
		"SCION_TEST_POSTGRES_URL": true,
	}
	for _, k := range cleared {
		override[k] = true
	}
	for k := range preserved {
		override[k] = true
	}

	// Start from the current environment without overridden keys or
	// SCION_TEST_POSTGRES_URL (so the integration RunTestMain's
	// enttest.MainSetup does not attempt to connect to an external Postgres
	// server).
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if override[name] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, runTestMainSubprocessEnv+"=1")
	for _, k := range cleared {
		env = append(env, k+"=ambient-sentinel")
	}
	for k, v := range preserved {
		env = append(env, k+"="+v)
	}

	cmd := exec.Command(exe, "-test.v", "-test.run=^TestRunTestMain_ClearsAmbientScionEnv$")
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subprocess RunTestMain failed: %v\n%s", err, out)
	}
}
