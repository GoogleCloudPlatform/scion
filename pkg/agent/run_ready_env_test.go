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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestRunAgent_SetsHarnessReadyEnv starts an agent from a declarative
// harness-config (it has a command, so it resolves to the config's own
// harness rather than Generic) and checks the container gets
// SCION_HARNESS_READY with the config's resolved ready spec, on the first
// start and on a resume. The resume step proves the broker's value
// overwrites one in the caller-supplied env (StartOptions.Env). The value in
// the template's env never reaches the container: SCION_-prefixed template
// keys are reserved and dropped, which the first start checks.
func TestRunAgent_SetsHarnessReadyEnv(t *testing.T) {
	for _, tt := range []struct {
		name    string
		harness string
		ready   string
		want    api.ReadySpec
	}{
		{
			name:    "hook block",
			harness: "custom-tool",
			ready:   "ready:\n  strategy: hook\n  settle: 2s\n  timeout: 30s\n",
			want:    api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 2 * time.Second, Timeout: 30 * time.Second},
		},
		{
			name:    "custom harness without a block uses the delay defaults",
			harness: "custom-tool",
			want:    state.DefaultReadySpec(state.ReadyStrategyDelay),
		},
		{
			name:    "built-in harness without a block uses its bundle's block",
			harness: "claude",
			want:    state.DefaultReadySpec(state.ReadyStrategyHook),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			oldWd, _ := os.Getwd()
			_ = os.Chdir(tmpDir)
			t.Cleanup(func() { _ = os.Chdir(oldWd) })
			t.Setenv("HOME", tmpDir)

			const staleValue = `{"strategy":"delay","settle_ms":2}`
			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "ready-hc")
			_ = os.MkdirAll(filepath.Join(hcDir, "home"), 0o755)
			_ = os.WriteFile(filepath.Join(hcDir, "config.yaml"),
				[]byte("harness: "+tt.harness+"\nuser: scion\nimage: scion-claude:latest\ncommand:\n  base: [tool]\n"+tt.ready), 0o644)
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			_ = os.MkdirAll(tplDir, 0o755)
			tplEnv := strings.ReplaceAll(staleValue, `"`, `\"`)
			_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"),
				[]byte(`{"default_harness_config":"ready-hc","env":{"`+state.HarnessReadyEnv+`":"`+tplEnv+`"}}`), 0o644)
			_ = os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`), 0o644)
			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			_ = os.MkdirAll(projectScionDir, 0o755)

			var captured runtime.RunConfig
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, config runtime.RunConfig) (string, error) {
					captured = config
					return "mock-id", nil
				},
			})
			check := func(step string) {
				t.Helper()
				var values []string
				for _, e := range captured.Env {
					if v, ok := strings.CutPrefix(e, state.HarnessReadyEnv+"="); ok {
						values = append(values, v)
					}
				}
				if len(values) != 1 {
					t.Fatalf("%s: %s values = %q, want exactly one", step, state.HarnessReadyEnv, values)
				}
				for k := range captured.FallbackEnv {
					if k == state.HarnessReadyEnv {
						t.Errorf("%s: %s in FallbackEnv; reserved template keys must be dropped", step, k)
					}
				}
				got, err := state.ParseReadySpecEnv(values[0])
				if err != nil {
					t.Fatalf("%s: %s = %q does not parse: %v", step, state.HarnessReadyEnv, values[0], err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("%s: %s = %+v, want %+v", step, state.HarnessReadyEnv, got, tt.want)
				}
			}

			allowHydratedTemplate(t, tplDir)
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: "ready-agent", Template: tplDir, ProjectPath: projectScionDir, NoAuth: true,
			}); err != nil {
				t.Fatalf("create Start: %v", err)
			}
			check("create (template env dropped)")

			captured = runtime.RunConfig{}
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: "ready-agent", ProjectPath: projectScionDir, Resume: true,
				NoAuth: true, Env: map[string]string{state.HarnessReadyEnv: staleValue},
			}); err != nil {
				t.Fatalf("resume Start: %v", err)
			}
			check("resume (caller env)")
		})
	}
}

// TestRunAgent_SetsHarnessDeliveryEnv verifies that AgentManager.Start
// unconditionally injects SCION_HARNESS_DELIVERY from the resolved harness
// DeliverySpec on both first start and resume, overwriting any template or
// caller-supplied env value.
func TestRunAgent_SetsHarnessDeliveryEnv(t *testing.T) {
	tmpDir := t.TempDir()
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	t.Setenv("HOME", tmpDir)

	const spoofedValue = `{"verify":"none","retries":0}`
	globalScionDir := filepath.Join(tmpDir, ".scion")
	hcDir := filepath.Join(globalScionDir, "harness-configs", "claude-hc")
	_ = os.MkdirAll(filepath.Join(hcDir, "home"), 0o755)
	_ = os.WriteFile(filepath.Join(hcDir, "config.yaml"),
		[]byte("harness: claude\nuser: scion\nimage: scion-claude:latest\ncommand:\n  base: [claude]\n"), 0o644)
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0o755)
	tplEnv := strings.ReplaceAll(spoofedValue, `"`, `\"`)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"),
		[]byte(`{"default_harness_config":"claude-hc","env":{"`+state.HarnessDeliveryEnv+`":"`+tplEnv+`"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`), 0o644)
	projectScionDir := filepath.Join(tmpDir, "project", ".scion")
	_ = os.MkdirAll(projectScionDir, 0o755)

	var captured runtime.RunConfig
	mgr := NewManager(&runtime.MockRuntime{
		ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{}, nil
		},
		RunFunc: func(ctx context.Context, config runtime.RunConfig) (string, error) {
			captured = config
			return "mock-id", nil
		},
	})

	check := func(step string) {
		t.Helper()
		var values []string
		for _, e := range captured.Env {
			if v, ok := strings.CutPrefix(e, state.HarnessDeliveryEnv+"="); ok {
				values = append(values, v)
			}
		}
		if len(values) != 1 {
			t.Fatalf("%s: %s values = %q, want exactly one", step, state.HarnessDeliveryEnv, values)
		}
		got, err := state.ParseDeliverySpecEnv(values[0])
		if err != nil {
			t.Fatalf("%s: %s = %q does not parse: %v", step, state.HarnessDeliveryEnv, values[0], err)
		}
		if got.Verify != state.DeliveryVerifyHook {
			t.Fatalf("%s: Verify = %q, want %q", step, got.Verify, state.DeliveryVerifyHook)
		}
		if len(got.VerifyEvents) != 1 || got.VerifyEvents[0] != state.DeliveryVerifyEventPromptSubmit {
			t.Fatalf("%s: VerifyEvents = %v, want [%s]", step, got.VerifyEvents, state.DeliveryVerifyEventPromptSubmit)
		}
		if got.VerifyTimeout != 10*time.Second || got.Retries != 1 {
			t.Fatalf("%s: VerifyTimeout=%v Retries=%d, want 10s / 1", step, got.VerifyTimeout, got.Retries)
		}
	}

	allowHydratedTemplate(t, tplDir)
	if _, err := mgr.Start(context.Background(), api.StartOptions{
		Name: "delivery-agent", Template: tplDir, ProjectPath: projectScionDir, NoAuth: true,
	}); err != nil {
		t.Fatalf("create Start: %v", err)
	}
	check("create (template env dropped)")

	captured = runtime.RunConfig{}
	if _, err := mgr.Start(context.Background(), api.StartOptions{
		Name: "delivery-agent", ProjectPath: projectScionDir, Resume: true,
		NoAuth: true, Env: map[string]string{state.HarnessDeliveryEnv: spoofedValue},
	}); err != nil {
		t.Fatalf("resume Start: %v", err)
	}
	check("resume (caller env overwritten)")
}

// TestRunAgent_SessionStartStallPromotion verifies that AgentManager.Start
// promotes Class B harnesses (codex, opencode, muse-code) from stock delay
// (8s) to hook (1.5s settle, 90s timeout) in SCION_HARNESS_READY and
// OnDeferredResumePrepare when lifecycle.session_start_stall_detection is
// present in SCION_HUB_EXPERIMENTS, keeps them on delay when absent, leaves
// Class C harnesses (including antigravity) unchanged while preserving
// antigravity's pane_pattern, pane_diagnostics, and delivery.verify, and
// respects explicit user overrides.
func TestRunAgent_SessionStartStallPromotion(t *testing.T) {
	hookDefault := state.DefaultReadySpec(state.ReadyStrategyHook)
	delayDefault := state.DefaultReadySpec(state.ReadyStrategyDelay)
	antigravityDelay := delayDefault
	antigravityDelay.PanePattern = config.AntigravityReadyPanePattern
	antigravityDelay.PaneDiagnostics = []api.PaneDiagnostic{
		{
			Code:    config.AntigravityComposerExtraLinesCode,
			Pattern: config.AntigravityComposerExtraLinesPattern,
			Clear:   true,
		},
	}

	for _, tt := range []struct {
		name               string
		harness            string
		readyYAML          string
		hubExperiments     string
		wantSpec           api.ReadySpec
		wantMode           string
		wantDeliveryVerify string
	}{
		{
			name:           "codex_on_promoted",
			harness:        "codex",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: "hub.conduit," + experimentSessionStartStallDetection,
			wantSpec:       hookDefault,
			wantMode:       state.ReadyModeHook,
		},
		{
			name:           "codex_off_stays_delay",
			harness:        "codex",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: "hub.conduit",
			wantSpec:       delayDefault,
			wantMode:       state.ReadyModeSettle,
		},
		{
			name:               "antigravity_on_stays_delay_preserves_pane_and_delivery",
			harness:            "antigravity",
			readyYAML:          "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments:     experimentSessionStartStallDetection,
			wantSpec:           antigravityDelay,
			wantMode:           state.ReadyModeSettle,
			wantDeliveryVerify: state.DeliveryVerifyHook,
		},
		{
			name:               "antigravity_off_stays_delay_preserves_pane_and_delivery",
			harness:            "antigravity",
			readyYAML:          "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments:     "",
			wantSpec:           antigravityDelay,
			wantMode:           state.ReadyModeSettle,
			wantDeliveryVerify: state.DeliveryVerifyHook,
		},
		{
			name:           "opencode_on_promoted",
			harness:        "opencode",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       hookDefault,
			wantMode:       state.ReadyModeHook,
		},
		{
			name:           "muse_code_on_promoted",
			harness:        "muse-code",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       hookDefault,
			wantMode:       state.ReadyModeHook,
		},
		{
			name:           "copilot_class_c_stays_delay_even_when_on",
			harness:        "copilot",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       delayDefault,
			wantMode:       state.ReadyModeSettle,
		},
		{
			name:           "hermes_class_c_stays_delay_even_when_on",
			harness:        "hermes",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 8s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       delayDefault,
			wantMode:       state.ReadyModeSettle,
		},
		{
			name:           "codex_explicit_delay_override_preserved_when_on",
			harness:        "codex",
			readyYAML:      "ready:\n  strategy: delay\n  settle: 15s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 15 * time.Second},
			wantMode:       state.ReadyModeSettle,
		},
		{
			name:           "codex_explicit_hook_override_preserved_when_on",
			harness:        "codex",
			readyYAML:      "ready:\n  strategy: hook\n  settle: 3s\n  timeout: 45s\n",
			hubExperiments: experimentSessionStartStallDetection,
			wantSpec:       api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 3 * time.Second, Timeout: 45 * time.Second},
			wantMode:       state.ReadyModeHook,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			oldWd, _ := os.Getwd()
			_ = os.Chdir(tmpDir)
			t.Cleanup(func() { _ = os.Chdir(oldWd) })
			t.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			hcDir := filepath.Join(globalScionDir, "harness-configs", "promo-hc")
			_ = os.MkdirAll(filepath.Join(hcDir, "home"), 0o755)
			_ = os.WriteFile(filepath.Join(hcDir, "config.yaml"),
				[]byte("harness: "+tt.harness+"\nuser: scion\nimage: scion-test:latest\ncommand:\n  base: [tool]\n  task_flag: -p\n  resume_flag: --resume\n"+tt.readyYAML), 0o644)
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			_ = os.MkdirAll(tplDir, 0o755)
			_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"),
				[]byte(`{"default_harness_config":"promo-hc","task_flag":"-p"}`), 0o644)
			_ = os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
`), 0o644)
			projectScionDir := filepath.Join(tmpDir, "project", ".scion")
			_ = os.MkdirAll(projectScionDir, 0o755)

			var captured runtime.RunConfig
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					captured = cfg
					return "mock-id", nil
				},
			})

			checkEnv := func(step string) {
				t.Helper()
				var readyRaw, deliveryRaw string
				for _, e := range captured.Env {
					if v, ok := strings.CutPrefix(e, state.HarnessReadyEnv+"="); ok {
						readyRaw = v
					}
					if v, ok := strings.CutPrefix(e, state.HarnessDeliveryEnv+"="); ok {
						deliveryRaw = v
					}
				}
				if readyRaw == "" {
					t.Fatalf("%s: missing %s in container env", step, state.HarnessReadyEnv)
				}
				got, err := state.ParseReadySpecEnv(readyRaw)
				if err != nil {
					t.Fatalf("%s: ParseReadySpecEnv(%q): %v", step, readyRaw, err)
				}
				if !reflect.DeepEqual(got, tt.wantSpec) {
					t.Errorf("%s: ReadySpec = %+v, want %+v", step, got, tt.wantSpec)
				}
				if mode := state.ReadyModeForStrategy(got.Strategy); mode != tt.wantMode {
					t.Errorf("%s: ReadyModeForStrategy(%q) = %q, want %q", step, got.Strategy, mode, tt.wantMode)
				}
				if tt.wantDeliveryVerify != "" {
					ds, err := state.ParseDeliverySpecEnv(deliveryRaw)
					if err != nil {
						t.Fatalf("%s: ParseDeliverySpecEnv(%q): %v", step, deliveryRaw, err)
					}
					if ds.Verify != tt.wantDeliveryVerify {
						t.Errorf("%s: DeliverySpec.Verify = %q, want %q", step, ds.Verify, tt.wantDeliveryVerify)
					}
				}
			}

			allowHydratedTemplate(t, tplDir)
			startEnv := map[string]string{}
			if tt.hubExperiments != "" {
				startEnv["SCION_HUB_EXPERIMENTS"] = tt.hubExperiments
			}

			// 1. Fresh start with task.
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: "promo-agent", Template: tplDir, ProjectPath: projectScionDir,
				Task: "do work", NoAuth: true, Env: startEnv,
			}); err != nil {
				t.Fatalf("fresh tasked Start: %v", err)
			}
			checkEnv("fresh tasked start")

			// 1b. Fresh promptless start (no initial task).
			captured = runtime.RunConfig{}
			promptlessEnv := map[string]string{}
			if tt.hubExperiments != "" {
				promptlessEnv["SCION_HUB_EXPERIMENTS"] = tt.hubExperiments
			}
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: "promo-agent-promptless", Template: tplDir, ProjectPath: projectScionDir,
				Task: "", NoAuth: true, Env: promptlessEnv,
			}); err != nil {
				t.Fatalf("fresh promptless Start: %v", err)
			}
			checkEnv("fresh promptless start")

			// 2. Non-native resume with WakeForMessage (verifies both SCION_HARNESS_READY
			//    and OnDeferredResumePrepare receive the resolved/promoted ReadySpec).
			captured = runtime.RunConfig{}
			var deferredReady api.ReadySpec
			var deferredPrepared bool
			resumeEnv := map[string]string{}
			if tt.hubExperiments != "" {
				resumeEnv["SCION_HUB_EXPERIMENTS"] = tt.hubExperiments
			}
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name: "promo-agent", ProjectPath: projectScionDir, Resume: true,
				WakeForMessage: true, NoAuth: true, Env: resumeEnv,
				OnDeferredResumePrepare: func(_, _ string, ready api.ReadySpec) {
					deferredPrepared = true
					deferredReady = ready
				},
				OnDeferredResume: func(_, _ string) {},
			}); err != nil {
				t.Fatalf("resume Start: %v", err)
			}
			checkEnv("non-native resume")
			if !deferredPrepared {
				t.Fatalf("OnDeferredResumePrepare was not called on resume with WakeForMessage")
			}
			if !reflect.DeepEqual(deferredReady, tt.wantSpec) {
				t.Errorf("OnDeferredResumePrepare ready = %+v, want %+v", deferredReady, tt.wantSpec)
			}

			// 3. Native Suspender memory restore cancels deferred resume without
			//    arming OnDeferredResume (sciontool init / watchHarnessReady do not re-run).
			var armed, cancelled bool
			mgrRestore := NewManager(&runtime.MockRuntime{
				ListFunc: func(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{}, nil
				},
				RunFunc: func(ctx context.Context, cfg runtime.RunConfig) (string, error) {
					if cfg.OnMemoryRestored != nil {
						cfg.OnMemoryRestored()
					}
					return "mock-id", nil
				},
			})
			restoreEnv := map[string]string{}
			if tt.hubExperiments != "" {
				restoreEnv["SCION_HUB_EXPERIMENTS"] = tt.hubExperiments
			}
			if _, err := mgrRestore.Start(context.Background(), api.StartOptions{
				Name: "promo-agent", ProjectPath: projectScionDir, Resume: true,
				WakeForMessage: true, NoAuth: true, Env: restoreEnv,
				OnDeferredResumePrepare: func(_, _ string, _ api.ReadySpec) {},
				OnDeferredResume:        func(_, _ string) { armed = true },
				OnDeferredResumeCancel:  func() { cancelled = true },
			}); err != nil {
				t.Fatalf("memory-restore resume Start: %v", err)
			}
			if !cancelled {
				t.Errorf("OnMemoryRestored did not trigger OnDeferredResumeCancel")
			}
			if armed {
				t.Errorf("OnMemoryRestored must not arm OnDeferredResume")
			}
		})
	}
}
