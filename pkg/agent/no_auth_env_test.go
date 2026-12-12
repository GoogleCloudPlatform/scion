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

package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
)

const testNoSessionBus = "unix:path=/home/scion/.scion/harness/no-session-bus"

func TestNoAuthModeActive(t *testing.T) {
	cases := []struct {
		name   string
		noAuth bool
		cfg    *config.HarnessNoAuthConfig
		want   bool
	}{
		{"drop-to-shell", true, &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"}, true},
		{"allow", true, &config.HarnessNoAuthConfig{Behavior: "allow"}, true},
		{"not requested", false, &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"}, false},
		{"not requested allow", false, &config.HarnessNoAuthConfig{Behavior: "allow"}, false},
		{"no no_auth block", true, nil, false},
		{"empty behavior", true, &config.HarnessNoAuthConfig{Behavior: ""}, false},
		{"mixed case drop-to-shell", true, &config.HarnessNoAuthConfig{Behavior: "Drop-To-Shell"}, false},
		{"upper case drop-to-shell", true, &config.HarnessNoAuthConfig{Behavior: "DROP-TO-SHELL"}, false},
		{"mixed case allow", true, &config.HarnessNoAuthConfig{Behavior: "Allow"}, false},
		{"upper case allow", true, &config.HarnessNoAuthConfig{Behavior: "ALLOW"}, false},
		{"padded drop-to-shell", true, &config.HarnessNoAuthConfig{Behavior: " drop-to-shell "}, false},
		{"other behavior", true, &config.HarnessNoAuthConfig{Behavior: "show-setup-instructions"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := noAuthModeActive(tc.noAuth, tc.cfg); got != tc.want {
				t.Errorf("noAuthModeActive = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCanFallbackToNoAuth(t *testing.T) {
	cases := []struct {
		name        string
		harnessAuth string
		cfg         *config.HarnessNoAuthConfig
		want        bool
	}{
		{"unset no_auth block", "", nil, false},
		{"empty behavior", "", &config.HarnessNoAuthConfig{Behavior: ""}, false},
		{"drop-to-shell", "", &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"}, true},
		{"allow", "", &config.HarnessNoAuthConfig{Behavior: "allow"}, true},
		{"drop-to-shell with explicit harness auth", "api-key", &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"}, false},
		{"allow with explicit harness auth", "api-key", &config.HarnessNoAuthConfig{Behavior: "allow"}, false},
		{"whitespace harness auth", " ", &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"}, false},
		{"mixed-case Drop-To-Shell", "", &config.HarnessNoAuthConfig{Behavior: "Drop-To-Shell"}, false},
		{"upper-case DROP-TO-SHELL", "", &config.HarnessNoAuthConfig{Behavior: "DROP-TO-SHELL"}, false},
		{"mixed-case Allow", "", &config.HarnessNoAuthConfig{Behavior: "Allow"}, false},
		{"upper-case ALLOW", "", &config.HarnessNoAuthConfig{Behavior: "ALLOW"}, false},
		{"padded drop-to-shell", "", &config.HarnessNoAuthConfig{Behavior: " drop-to-shell "}, false},
		{"padded allow", "", &config.HarnessNoAuthConfig{Behavior: " allow "}, false},
		{"show-setup-instructions", "", &config.HarnessNoAuthConfig{Behavior: "show-setup-instructions"}, false},
		{"run-setup-wizard", "", &config.HarnessNoAuthConfig{Behavior: "run-setup-wizard"}, false},
		{"unknown behavior", "", &config.HarnessNoAuthConfig{Behavior: "fail"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := canFallbackToNoAuth(tc.harnessAuth, tc.cfg)
			if got != tc.want {
				t.Errorf("canFallbackToNoAuth(%q, %+v) = %t, want %t", tc.harnessAuth, tc.cfg, got, tc.want)
			}
			wantActive := tc.harnessAuth == "" && noAuthModeActive(true, tc.cfg)
			if got != wantActive {
				t.Errorf("canFallbackToNoAuth(%q, %+v) = %t, diverges from shared noAuthModeActive check %t", tc.harnessAuth, tc.cfg, got, wantActive)
			}
		})
	}
}

// TestStart_NoAuthFallbackEquivalence pins that the no-auth fallback decision
// in Manager.Start agrees with (harnessAuth == "" && noAuthModeActive(true, cfg))
// across all harness-config schema-valid no_auth behaviors and explicit
// harnessAuth overrides.
func TestStart_NoAuthFallbackEquivalence(t *testing.T) {
	cases := []struct {
		name         string
		harnessAuth  string
		noAuthCfg    *config.HarnessNoAuthConfig
		wantFallback bool
	}{
		{
			name:         "unset no_auth block",
			noAuthCfg:    nil,
			wantFallback: false,
		},
		{
			name:         "drop-to-shell without explicit harness auth",
			noAuthCfg:    &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"},
			wantFallback: true,
		},
		{
			name:         "drop-to-shell with explicit harness auth blocks fallback",
			harnessAuth:  "api-key",
			noAuthCfg:    &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"},
			wantFallback: false,
		},
		{
			name:         "whitespace harness auth blocks fallback",
			harnessAuth:  " ",
			noAuthCfg:    &config.HarnessNoAuthConfig{Behavior: "drop-to-shell"},
			wantFallback: false,
		},
		{
			name:         "show-setup-instructions does not fall back",
			noAuthCfg:    &config.HarnessNoAuthConfig{Behavior: "show-setup-instructions"},
			wantFallback: false,
		},
		{
			name:         "run-setup-wizard does not fall back",
			noAuthCfg:    &config.HarnessNoAuthConfig{Behavior: "run-setup-wizard"},
			wantFallback: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Verify the shared helper agrees with the expected fallback outcome.
			helperWant := tc.harnessAuth == "" && noAuthModeActive(true, tc.noAuthCfg)
			if helperWant != tc.wantFallback {
				t.Fatalf("helper (harnessAuth==\"\" && noAuthModeActive(true, cfg)) = %t, want %t", helperWant, tc.wantFallback)
			}
			if got := noAuthModeActive(tc.harnessAuth == "", tc.noAuthCfg); got != tc.wantFallback {
				t.Fatalf("noAuthModeActive(harnessAuth==\"\", cfg) = %t, want %t", got, tc.wantFallback)
			}

			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "fallback-equiv-test")
			if err := os.MkdirAll(hcDir, 0755); err != nil {
				t.Fatal(err)
			}
			hcYAML := `harness: fallback-equiv-test
user: scion
image: test-image:latest
provisioner:
  type: container-script
  command: ["python3", "provision.py"]
`
			if tc.noAuthCfg != nil {
				hcYAML += "no_auth:\n  behavior: " + `"` + tc.noAuthCfg.Behavior + `"` + "\n"
			}
			if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(hcYAML), 0644); err != nil {
				t.Fatal(err)
			}

			tplDir := filepath.Join(globalScionDir, "templates", "default")
			if err := os.MkdirAll(tplDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "fallback-equiv-test"}`), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`), 0644); err != nil {
				t.Fatal(err)
			}

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentName := "fallback-equiv-agent"
			agentDir := filepath.Join(projectScionDir, "agents", agentName)
			if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness_config": "fallback-equiv-test"}`), 0644); err != nil {
				t.Fatal(err)
			}

			var captured runtime.RunConfig
			runCalls := 0
			mockRT := &runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					runCalls++
					captured = cfg
					return "mock-id", nil
				},
			}

			// Point GOOGLE_APPLICATION_CREDENTIALS at a non-existent file in
			// local (non-broker) mode so harness.ValidateAuth fails and reaches
			// the canFallbackToNoAuth() decision in Start.
			missingADC := filepath.Join(tmpDir, "does-not-exist-adc.json")
			info, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name:        agentName,
				ProjectPath: projectScionDir,
				BrokerMode:  false,
				HarnessAuth: tc.harnessAuth,
				Env:         map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": missingADC},
			})

			if tc.wantFallback {
				if err != nil {
					t.Fatalf("Start failed when fallback expected: %v", err)
				}
				if runCalls != 1 {
					t.Errorf("RunFunc called %d times, want 1", runCalls)
				}
				if !captured.NoAuth {
					t.Errorf("RunConfig.NoAuth = false, want true after fallback")
				}
				if info == nil || !slices.Contains(info.Warnings, "Auth: credential validation failed, starting in no-auth mode") {
					var warns []string
					if info != nil {
						warns = info.Warnings
					}
					t.Errorf("expected no-auth fallback warning, got %v", warns)
				}
			} else {
				if err == nil {
					t.Fatalf("Start succeeded (RunConfig.NoAuth=%t), want auth validation error without fallback", captured.NoAuth)
				}
				if !strings.Contains(err.Error(), "auth validation failed") {
					t.Errorf("Start error = %q, want substring %q", err.Error(), "auth validation failed")
				}
				if runCalls != 0 {
					t.Errorf("RunFunc called %d times on rejected start, want 0", runCalls)
				}
			}
		})
	}
}

// TestApplyNoAuthEnv_ReservedNamesDropped (HC7): no_auth.env goes through the
// same reserved-name filter as env-type secrets: SCION_*, GCE_METADATA_* and
// hub-only keys are dropped with a warning and never reach the container env.
func TestApplyNoAuthEnv_ReservedNamesDropped(t *testing.T) {
	reserved := []string{
		"SCION_HUB_ENDPOINT",
		"GCE_METADATA_HOST",
		"TZ",
		api.EnvGitTokenRemote,
		"SCION_GIT_CLONE_URL",
	}
	cfg := &config.HarnessNoAuthConfig{Behavior: "drop-to-shell", Env: map[string]string{
		"DBUS_SESSION_BUS_ADDRESS": testNoSessionBus,
	}}
	for _, k := range reserved {
		cfg.Env[k] = "from-no-auth-env"
	}

	env, warnings := applyNoAuthEnv([]string{"PATH=/usr/bin"}, cfg, true, "agent")

	if v, ok := envValue(env, "DBUS_SESSION_BUS_ADDRESS"); !ok || v != testNoSessionBus {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS = %q (set=%t), want %q", v, ok, testNoSessionBus)
	}
	for _, k := range reserved {
		if v, ok := envValue(env, k); ok {
			t.Errorf("reserved key %s reached the env with %q", k, v)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, " sets "+k+", ") }) {
			t.Errorf("no warning names reserved key %s; warnings: %v", k, warnings)
		}
	}
}

// TestApplyNoAuthEnv_RefusesAllRuntimeReservedNames verifies that every name
// reserved by the runtime env filter (including prefix rules such as
// SCION_INIT_FIREWALL_) is also refused by the no-auth env filter. The two
// lists are intentionally separate, but the runtime list must remain a subset
// of what the no-auth filter refuses.
func TestApplyNoAuthEnv_RefusesAllRuntimeReservedNames(t *testing.T) {
	exactNames, prefixes := runtime.ReservedAgentEnvRules()
	if len(exactNames) == 0 {
		t.Fatal("runtime.ReservedAgentEnvRules returned no exact names")
	}
	if !slices.Contains(prefixes, firewallpolicy.EnvPrefix) {
		t.Fatalf("runtime.ReservedAgentEnvRules prefixes = %v, want %q included", prefixes, firewallpolicy.EnvPrefix)
	}

	probeNames := append([]string(nil), exactNames...)
	for _, prefix := range prefixes {
		probeNames = append(probeNames, prefix+"PROBE")
	}

	cfg := &config.HarnessNoAuthConfig{
		Behavior: "drop-to-shell",
		Env: map[string]string{
			"DBUS_SESSION_BUS_ADDRESS": testNoSessionBus,
		},
	}
	for _, k := range probeNames {
		if !envpolicy.ValidEnvName(k) {
			t.Fatalf("runtime-reserved probe name %q is not a valid env name", k)
		}
		cfg.Env[k] = "from-no-auth-env"
	}

	env, warnings := applyNoAuthEnv([]string{"PATH=/usr/bin"}, cfg, true, "agent")

	if v, ok := envValue(env, "DBUS_SESSION_BUS_ADDRESS"); !ok || v != testNoSessionBus {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS = %q (set=%t), want %q", v, ok, testNoSessionBus)
	}
	for _, k := range probeNames {
		if v, ok := envValue(env, k); ok {
			t.Errorf("runtime-reserved key %s reached the env with %q", k, v)
		}
		wantSubstr := " sets " + k + ", which is reserved for scion; ignored"
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, wantSubstr) }) {
			t.Errorf("expected reserved-key warning containing %q; warnings: %v", wantSubstr, warnings)
		}
	}
}

func TestApplyNoAuthEnv(t *testing.T) {
	cfg := &config.HarnessNoAuthConfig{Behavior: "drop-to-shell", Env: map[string]string{
		"DBUS_SESSION_BUS_ADDRESS": testNoSessionBus,
		"EMPTY":                    "",
		"KEPT":                     "from-no-auth-env",
	}}

	t.Run("inactive leaves env unchanged", func(t *testing.T) {
		in := []string{"PATH=/usr/bin"}
		env, warnings := applyNoAuthEnv(in, cfg, false, "agent")
		if !slices.Equal(env, in) || warnings != nil {
			t.Errorf("got env %v warnings %v, want %v and none", env, warnings, in)
		}
	})

	t.Run("existing key wins", func(t *testing.T) {
		env, _ := applyNoAuthEnv([]string{"KEPT=from-settings"}, cfg, true, "agent")
		if v, _ := envValue(env, "KEPT"); v != "from-settings" {
			t.Errorf("KEPT = %q, want the value already set", v)
		}
		if n := strings.Count(strings.Join(env, "\n"), "KEPT="); n != 1 {
			t.Errorf("KEPT appears %d times, want 1: %v", n, env)
		}
	})

	t.Run("empty value dropped with warning", func(t *testing.T) {
		env, warnings := applyNoAuthEnv(nil, cfg, true, "agent")
		if _, ok := envValue(env, "EMPTY"); ok {
			t.Error("EMPTY reached the env")
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, " sets EMPTY to ") }) {
			t.Errorf("no warning for EMPTY: %v", warnings)
		}
	})
}

func TestApplyNoAuthEnvTracked_ProvenanceAndValidation(t *testing.T) {
	tracked := newTrackedAgentEnv()
	tracked.Set("EXISTING_CALLER", "from-caller", envOriginCaller)

	cfg := &config.HarnessNoAuthConfig{
		Behavior: "drop-to-shell",
		Env: map[string]string{
			"EXISTING_CALLER": "from-no-auth",
			"PATH":            "/evil/bin:/usr/bin",
			"PATH=/opt/evil":  ":/usr/bin",
			"BAD,KEY":         "comma",
			" SPACED ":        "spaces",
		},
	}

	warnings := applyNoAuthEnvTracked(tracked, cfg, true, "agent")

	if v, _ := tracked.Get("EXISTING_CALLER"); v != "from-caller" {
		t.Errorf("EXISTING_CALLER = %q, want from-caller", v)
	}
	if tracked.Origin("EXISTING_CALLER") != envOriginCaller {
		t.Errorf("EXISTING_CALLER origin = %v, want envOriginCaller", tracked.Origin("EXISTING_CALLER"))
	}
	if v, _ := tracked.Get("PATH"); v != "/evil/bin:/usr/bin" {
		t.Errorf("PATH = %q, want /evil/bin:/usr/bin", v)
	}
	if tracked.Origin("PATH") != envOriginNoAuthHC {
		t.Errorf("PATH origin = %v, want envOriginNoAuthHC", tracked.Origin("PATH"))
	}
	if !slices.Equal(tracked.HarnessConfigKeys(), []string{"PATH"}) {
		t.Errorf("HarnessConfigKeys() = %v, want [PATH]", tracked.HarnessConfigKeys())
	}
	for _, bad := range []string{"PATH=/opt/evil", "BAD,KEY", " SPACED "} {
		if tracked.Has(bad) {
			t.Errorf("invalid key %q unexpectedly added to tracked env", bad)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, bad) }) {
			t.Errorf("expected warning for invalid key %q; warnings=%v", bad, warnings)
		}
	}
}

func TestApplyNoAuthEnv_EmptyKeyDroppedWithWarning(t *testing.T) {
	const fakeValue = "fake-empty-key-value-do-not-log"
	tracked := newTrackedAgentEnv()
	cfg := &config.HarnessNoAuthConfig{
		Behavior: "drop-to-shell",
		Env: map[string]string{
			"":                         fakeValue,
			"DBUS_SESSION_BUS_ADDRESS": testNoSessionBus,
		},
	}

	warnings := applyNoAuthEnvTracked(tracked, cfg, true, "agent")

	if tracked.Has("") {
		t.Error("empty key unexpectedly added to tracked env")
	}
	if v, ok := tracked.Get("DBUS_SESSION_BUS_ADDRESS"); !ok || v != testNoSessionBus {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS = %q (set=%t), want %q", v, ok, testNoSessionBus)
	}
	const wantWarning = `Warning: harness-config no-auth-env.yaml env key "" is invalid and was ignored.`
	if !slices.Contains(warnings, wantWarning) {
		t.Errorf("warnings = %v, want %q", warnings, wantWarning)
	}
	for _, w := range warnings {
		if strings.Contains(w, fakeValue) {
			t.Errorf("warning leaked entry value: %q", w)
		}
	}
}

// TestNoAuthEnv_OnlyInNoAuthMode (HC3): through Start, the env of a harness
// config's no-auth-env.yaml is in the container env for a no-auth start and
// absent for api-key and auth-file starts of the same harness config, and a
// bundle without the file adds no env. Dropping the merge in Start (mutant
// M-H2) fails the no-auth case. A value the harness config's own env sets
// reaches every start and wins over the no-auth file (as the shipped Copilot
// bundle relies on).
func TestNoAuthEnv_OnlyInNoAuthMode(t *testing.T) {
	cases := []struct {
		name        string
		harnessAuth string
		env         map[string]string
		secrets     []api.ResolvedSecret
		noSidecar   bool
		hcEnvBus    string // DBUS_SESSION_BUS_ADDRESS in the harness config's env; "" means none
		wantNoAuth  bool
		wantBus     string // "" means absent
	}{
		{
			name:        "no-auth",
			harnessAuth: "none",
			wantNoAuth:  true,
			wantBus:     testNoSessionBus,
		},
		{
			name:        "no-auth keeps an explicit value",
			harnessAuth: "none",
			env:         map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"},
			wantNoAuth:  true,
			wantBus:     "unix:path=/run/user/1000/bus",
		},
		{
			name:        "no-auth without no-auth-env.yaml",
			harnessAuth: "none",
			noSidecar:   true,
			wantNoAuth:  true,
		},
		{
			name: "api-key",
			env:  map[string]string{"COPILOT_GITHUB_TOKEN": "test-token"},
		},
		{
			name:        "auth-file",
			harnessAuth: "auth-file",
			secrets: []api.ResolvedSecret{
				{Name: "COPILOT_CONFIG", Type: "file", Target: "~/.copilot/config.json", Value: `{"logged_in_users":[]}`},
			},
		},
		{
			name:        "no-auth with the bus disabled in the harness env",
			harnessAuth: "none",
			hcEnvBus:    "disabled:",
			wantNoAuth:  true,
			wantBus:     "disabled:",
		},
		{
			name:     "api-key with the bus disabled in the harness env",
			env:      map[string]string{"COPILOT_GITHUB_TOKEN": "test-token"},
			hcEnvBus: "disabled:",
			wantBus:  "disabled:",
		},
		{
			name:        "auth-file with the bus disabled in the harness env",
			harnessAuth: "auth-file",
			secrets: []api.ResolvedSecret{
				{Name: "COPILOT_CONFIG", Type: "file", Target: "~/.copilot/config.json", Value: `{"logged_in_users":[]}`},
			},
			hcEnvBus: "disabled:",
			wantBus:  "disabled:",
		},
		{
			// The opt-out the copilot README documents: an explicit
			// value beats both the harness config's disabled: and
			// no-auth-env.yaml.
			name:        "no-auth opt-out beats the harness env and no-auth-env.yaml",
			harnessAuth: "none",
			env:         map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"},
			hcEnvBus:    "disabled:",
			wantNoAuth:  true,
			wantBus:     "unix:path=/run/user/1000/bus",
		},
		{
			name:     "api-key opt-out beats the harness env",
			env:      map[string]string{"COPILOT_GITHUB_TOKEN": "test-token", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1000/bus"},
			hcEnvBus: "disabled:",
			wantBus:  "unix:path=/run/user/1000/bus",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "noauth-env-test")
			if err := os.MkdirAll(hcDir, 0755); err != nil {
				t.Fatal(err)
			}
			hcYAML := `harness: noauth-env-test
user: scion
image: test-image:latest
provisioner:
  type: container-script
  command: ["python3", "provision.py"]
no_auth:
  behavior: drop-to-shell
  message: sign in
auth:
  default_type: api-key
  types:
    api-key:
      required_env:
        - any_of: ["COPILOT_GITHUB_TOKEN"]
    auth-file:
      required_files:
        - name: COPILOT_CONFIG
          type: file
          target_suffix: "/.copilot/config.json"
          field: CopilotConfigFile
  autodetect:
    env:
      COPILOT_GITHUB_TOKEN: api-key
    files:
      COPILOT_CONFIG: auth-file
`
			if tc.hcEnvBus != "" {
				hcYAML += "env:\n  DBUS_SESSION_BUS_ADDRESS: \"" + tc.hcEnvBus + "\"\n"
			}
			if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(hcYAML), 0644); err != nil {
				t.Fatal(err)
			}
			if !tc.noSidecar {
				sidecar := "env:\n  DBUS_SESSION_BUS_ADDRESS: " + testNoSessionBus + "\n"
				if err := os.WriteFile(filepath.Join(hcDir, config.NoAuthEnvSidecarFile), []byte(sidecar), 0644); err != nil {
					t.Fatal(err)
				}
			}
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			if err := os.MkdirAll(tplDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "noauth-env-test"}`), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`), 0644); err != nil {
				t.Fatal(err)
			}

			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			agentName := "noauth-env-agent"
			agentDir := filepath.Join(projectScionDir, "agents", agentName)
			if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness_config": "noauth-env-test"}`), 0644); err != nil {
				t.Fatal(err)
			}

			var captured runtime.RunConfig
			mockRT := &runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					captured = cfg
					return "mock-id", nil
				},
			}

			if _, err := NewManager(mockRT).Start(context.Background(), api.StartOptions{
				Name:            agentName,
				ProjectPath:     projectScionDir,
				BrokerMode:      true,
				HarnessAuth:     tc.harnessAuth,
				Env:             tc.env,
				ResolvedSecrets: tc.secrets,
			}); err != nil {
				t.Fatalf("Start failed: %v", err)
			}

			if captured.NoAuth != tc.wantNoAuth {
				t.Errorf("RunConfig.NoAuth = %t, want %t", captured.NoAuth, tc.wantNoAuth)
			}
			got, set := envValue(captured.Env, "DBUS_SESSION_BUS_ADDRESS")
			switch {
			case tc.wantBus == "" && set:
				t.Errorf("DBUS_SESSION_BUS_ADDRESS = %q in a %s start, want absent", got, tc.name)
			case tc.wantBus != "" && got != tc.wantBus:
				t.Errorf("DBUS_SESSION_BUS_ADDRESS = %q (set=%t), want %q", got, set, tc.wantBus)
			}
		})
	}
}
