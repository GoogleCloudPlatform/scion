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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

func hasEnvKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// TestStart_FreshStartWithPriorCompleted_SendsCompletionNoticeOnly verifies
// that a fresh start/restart (Resume=false, Task="") of an agent whose prior
// run completed passes only a completion notice, preserves prompt.md on disk,
// and does not set SCION_INITIAL_TASK=1 (ptone/scion#8900).
func TestStart_FreshStartWithPriorCompleted_SendsCompletionNoticeOnly(t *testing.T) {
	_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
		return nil, nil
	})
	agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
	const origPrompt = "Read your brief at /brief.md and follow it"
	if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origPrompt), 0o644); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	var got runtime.RunConfig
	mgr := NewManager(&runtime.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			got = cfg
			return "mock-id", nil
		},
	})
	if _, err := mgr.Start(context.Background(), api.StartOptions{
		Name:        "resume-test",
		ProjectPath: projectScionDir,
		BrokerMode:  true,
		NoAuth:      true,
		Resume:      false,
		PriorStatus: &api.PriorStatus{
			Activity: "completed",
			Summary:  "PR #123 opened",
			At:       ts,
		},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	wantNotice := "Your previous run completed at 2026-11-23T12:00:00Z (PR #123 opened). Wait for new instructions; do not restart the original task unless instructed."
	if got.Task != wantNotice {
		t.Errorf("RunConfig.Task =\n  %q\nwant:\n  %q", got.Task, wantNotice)
	}
	if hasEnvKey(got.Env, envInitialTask) {
		t.Errorf("SCION_INITIAL_TASK must not be set for a completion notice; env=%s", testutil.FormatEnvSlice(got.Env))
	}
	diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	if string(diskPrompt) != origPrompt {
		t.Errorf("prompt.md on disk was modified: got %q, want %q", string(diskPrompt), origPrompt)
	}
}

// TestStart_EphemeralResumeWithPriorCompleted_SendsCompletionNoticeOnly
// verifies that resuming an ephemeral agent whose prior run completed sends
// the completion notice instead of replaying prompt.md.
func TestStart_EphemeralResumeWithPriorCompleted_SendsCompletionNoticeOnly(t *testing.T) {
	_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
		return nil, nil
	})
	agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
	const origPrompt = "the original task"
	if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origPrompt), 0o644); err != nil {
		t.Fatal(err)
	}

	var got runtime.RunConfig
	mgr := NewManager(ephemeralMockRuntime{&runtime.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			got = cfg
			return "mock-id", nil
		},
	}})
	if _, err := mgr.Start(context.Background(), api.StartOptions{
		Name:        "resume-test",
		ProjectPath: projectScionDir,
		BrokerMode:  true,
		NoAuth:      true,
		Resume:      true,
		Persistence: api.PersistenceEphemeral,
		PriorStatus: &api.PriorStatus{
			Activity: "completed",
			Summary:  "all checks green",
		},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got.Resume {
		t.Error("RunConfig.Resume = true, want false for ephemeral agent")
	}
	wantNotice := "Your previous run completed (all checks green). Wait for new instructions; do not restart the original task unless instructed."
	if got.Task != wantNotice {
		t.Errorf("RunConfig.Task = %q, want %q", got.Task, wantNotice)
	}
	if hasEnvKey(got.Env, envInitialTask) {
		t.Error("SCION_INITIAL_TASK must not be set for a completion notice")
	}
	diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	if string(diskPrompt) != origPrompt {
		t.Errorf("prompt.md on disk was modified: got %q, want %q", string(diskPrompt), origPrompt)
	}
}

// TestStart_ExplicitTaskOverridesPriorCompleted verifies that an explicit new
// task still wins over PriorStatus, overwrites prompt.md, and sets
// SCION_INITIAL_TASK=1.
func TestStart_ExplicitTaskOverridesPriorCompleted(t *testing.T) {
	_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
		return nil, nil
	})
	agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
	if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte("old task"), 0o644); err != nil {
		t.Fatal(err)
	}

	var got runtime.RunConfig
	mgr := NewManager(&runtime.MockRuntime{
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			got = cfg
			return "mock-id", nil
		},
	})
	if _, err := mgr.Start(context.Background(), api.StartOptions{
		Name:        "resume-test",
		ProjectPath: projectScionDir,
		BrokerMode:  true,
		NoAuth:      true,
		Resume:      false,
		Task:        "new explicit task",
		PriorStatus: &api.PriorStatus{
			Activity: "completed",
			Summary:  "old summary",
		},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got.Task != "new explicit task" {
		t.Errorf("RunConfig.Task = %q, want %q", got.Task, "new explicit task")
	}
	if !hasEnvKey(got.Env, envInitialTask) {
		t.Error("SCION_INITIAL_TASK must be set for an explicit task")
	}
	diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
	if err != nil {
		t.Fatalf("read prompt.md: %v", err)
	}
	if string(diskPrompt) != "new explicit task" {
		t.Errorf("prompt.md = %q, want %q", string(diskPrompt), "new explicit task")
	}
}

func writeTestContainerScriptHarnessConfig(t *testing.T, name, taskFlag string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	taskFlagLine := ""
	if taskFlag != "" {
		taskFlagLine = "  task_flag: " + taskFlag + "\n"
	}
	cfgYAML := "harness: " + name + "\n" +
		"image: test-image:latest\n" +
		"provisioner:\n" +
		"  type: container-script\n" +
		"  interface_version: 1\n" +
		"  command: [\"python3\", \"$HOME/.scion/harness/provision.py\"]\n" +
		"  timeout: 10s\n" +
		"  lifecycle_events: [\"pre-start\"]\n" +
		"command:\n" +
		"  base: [\"" + name + "\"]\n" +
		"  resume_flag: \"--continue\"\n" +
		taskFlagLine
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provision.py"), []byte("#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestStart_SuspendedResumeWithPriorCompleted_TaskFlagVsNonTaskFlag verifies
// that on suspended resume (Resume=true, Task=""):
//   - task_flag harnesses receive the status-aware completion notice without
//     overwriting prompt.md or setting SCION_INITIAL_TASK=1;
//   - non-task_flag harnesses remain promptless.
func TestStart_SuspendedResumeWithPriorCompleted_TaskFlagVsNonTaskFlag(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	prior := &api.PriorStatus{
		Activity: "completed",
		Summary:  "PR merged",
		At:       ts,
	}

	t.Run("task_flag harness receives status-aware resume notice", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
		if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte("original brief"), 0o644); err != nil {
			t.Fatal(err)
		}
		hcDir := writeTestContainerScriptHarnessConfig(t, "gemini-cli", "--prompt-interactive")

		var got runtime.RunConfig
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				got = cfg
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			PriorStatus:       prior,
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		wantNotice := harness.ResumePromptForPriorStatus(prior)
		if got.Task != wantNotice {
			t.Errorf("RunConfig.Task =\n  %q\nwant:\n  %q", got.Task, wantNotice)
		}
		if hasEnvKey(got.Env, envInitialTask) {
			t.Error("SCION_INITIAL_TASK must not be set for a resume status notice")
		}
		diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
		if err != nil {
			t.Fatalf("read prompt.md: %v", err)
		}
		if string(diskPrompt) != "original brief" {
			t.Errorf("prompt.md modified: got %q, want %q", string(diskPrompt), "original brief")
		}
	})

	t.Run("non-task_flag harness stays promptless", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
		if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte("original brief"), 0o644); err != nil {
			t.Fatal(err)
		}
		hcDir := writeTestContainerScriptHarnessConfig(t, "claude", "")

		var got runtime.RunConfig
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				got = cfg
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			HarnessConfig:     "claude",
			HarnessConfigPath: hcDir,
			PriorStatus:       prior,
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		if got.Task != "" {
			t.Errorf("RunConfig.Task = %q, want empty (promptless) for non-task_flag harness", got.Task)
		}
		if hasEnvKey(got.Env, envInitialTask) {
			t.Error("SCION_INITIAL_TASK must not be set for a promptless resume")
		}
	})
}

func writeTestDeclarativeGenericHarnessConfig(t *testing.T, name, taskFlag string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	taskFlagLine := ""
	if taskFlag != "" {
		taskFlagLine = "  task_flag: " + taskFlag + "\n"
	}
	cfgYAML := "harness: " + name + "\n" +
		"image: test-image:latest\n" +
		"command:\n" +
		"  base: [\"" + name + "\"]\n" +
		"  resume_flag: \"--continue\"\n" +
		taskFlagLine
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestStart_WakeForMessage_TaskFlagHarness_DefersResumePrompt (T2) verifies
// that on a message-triggered wake (WakeForMessage=true + OnDeferredResume):
//   - task_flag ContainerScriptHarness configs start promptless with no
//     task_flag in argv, invoke OnDeferredResume once with
//     WakeResumeInstruction and ResumePromptForPriorStatus, omit
//     SCION_INITIAL_TASK, and preserve prompt.md;
//   - non-task_flag harnesses and custom DeclarativeGenericHarness configs
//     with only command.task_flag (which do not inject a CLI resume prompt)
//     remain unchanged and do not invoke the callback.
func TestStart_WakeForMessage_TaskFlagHarness_DefersResumePrompt(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	prior := &api.PriorStatus{
		Activity: "completed",
		Summary:  "PR merged",
		At:       ts,
	}

	tests := []struct {
		name           string
		harnessName    string
		taskFlag       string
		declarativeGen bool
		wantDeferred   bool
		wantArgv       []string
	}{
		{
			name:         "container-script task_flag harness defers prompt",
			harnessName:  "gemini-cli",
			taskFlag:     "--prompt-interactive",
			wantDeferred: true,
			wantArgv:     []string{"gemini-cli", "--continue"},
		},
		{
			name:           "declarative-generic with command.task_flag only stays unchanged",
			harnessName:    "custom-cli",
			taskFlag:       "--prompt",
			declarativeGen: true,
			wantDeferred:   false,
			wantArgv:       []string{"custom-cli", "--continue"},
		},
		{
			name:         "non-task_flag harness stays unchanged",
			harnessName:  "claude",
			taskFlag:     "",
			wantDeferred: false,
			wantArgv:     []string{"claude", "--continue"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			})
			agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
			const origPrompt = "original brief"
			if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origPrompt), 0o644); err != nil {
				t.Fatal(err)
			}

			var hcDir string
			if tc.declarativeGen {
				hcDir = writeTestDeclarativeGenericHarnessConfig(t, tc.harnessName, tc.taskFlag)
			} else {
				hcDir = writeTestContainerScriptHarnessConfig(t, tc.harnessName, tc.taskFlag)
			}

			var got runtime.RunConfig
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
				RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
					got = cfg
					return "mock-id", nil
				},
			})

			var deferredCalls int
			var gotWake, gotStandalone string
			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name:              "resume-test",
				ProjectPath:       projectScionDir,
				BrokerMode:        true,
				NoAuth:            true,
				Resume:            true,
				WakeForMessage:    true,
				HarnessConfig:     tc.harnessName,
				HarnessConfigPath: hcDir,
				PriorStatus:       prior,
				OnDeferredResume: func(wake, standalone string) {
					deferredCalls++
					gotWake = wake
					gotStandalone = standalone
				},
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}

			if got.Task != "" {
				t.Errorf("RunConfig.Task = %q, want empty (promptless)", got.Task)
			}
			gotArgv := got.Harness.GetCommand(got.Task, got.Resume, nil)
			if strings.Join(gotArgv, " ") != strings.Join(tc.wantArgv, " ") {
				t.Errorf("argv = %v, want %v", gotArgv, tc.wantArgv)
			}
			if hasEnvKey(got.Env, envInitialTask) {
				t.Error("SCION_INITIAL_TASK must be absent on message wake")
			}
			diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
			if err != nil {
				t.Fatalf("read prompt.md: %v", err)
			}
			if string(diskPrompt) != origPrompt {
				t.Errorf("prompt.md modified: got %q, want %q", string(diskPrompt), origPrompt)
			}

			if tc.wantDeferred {
				if deferredCalls != 1 {
					t.Fatalf("OnDeferredResume called %d times, want 1", deferredCalls)
				}
				if wantWake := harness.WakeResumeInstruction(prior); gotWake != wantWake {
					t.Errorf("wake instruction =\n  %q\nwant:\n  %q", gotWake, wantWake)
				}
				if wantStandalone := harness.ResumePromptForPriorStatus(prior); gotStandalone != wantStandalone {
					t.Errorf("standalone instruction =\n  %q\nwant:\n  %q", gotStandalone, wantStandalone)
				}
			} else if deferredCalls != 0 {
				t.Errorf("OnDeferredResume called %d times, want 0", deferredCalls)
			}
		})
	}
}

// TestStart_WakeForMessage_DeferredResumeOrderingAndCancel verifies that
// AgentManager.Start calls OnDeferredResumePrepare before Runtime.Run with the
// harness's ReadySpec, calls OnDeferredResume only after Runtime.Run succeeds,
// and calls OnDeferredResumeCancel (never OnDeferredResume) when Runtime.Run
// returns an error.
func TestStart_WakeForMessage_DeferredResumeOrderingAndCancel(t *testing.T) {
	hcDir := writeTestContainerScriptHarnessConfig(t, "gemini-cli", "--prompt-interactive")
	prior := &api.PriorStatus{Activity: "completed", Summary: "done"}

	t.Run("prepare before Run, arm after Run succeeds", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		var events []string
		var gotReady api.ReadySpec
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				events = append(events, "run")
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			WakeForMessage:    true,
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			PriorStatus:       prior,
			OnDeferredResumePrepare: func(_, _ string, ready api.ReadySpec) {
				events = append(events, "prepare")
				gotReady = ready
			},
			OnDeferredResume: func(_, _ string) {
				events = append(events, "arm")
			},
			OnDeferredResumeCancel: func() {
				events = append(events, "cancel")
			},
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if want := "prepare,run,arm"; strings.Join(events, ",") != want {
			t.Fatalf("event order = %q, want %q", strings.Join(events, ","), want)
		}
		if gotReady.Strategy == "" {
			t.Errorf("OnDeferredResumePrepare received empty ReadySpec: %+v", gotReady)
		}
	})

	t.Run("Run error cancels deferred resume without arming", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		var events []string
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				events = append(events, "run")
				return "", errors.New("container start failed")
			},
		})
		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			WakeForMessage:    true,
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			PriorStatus:       prior,
			OnDeferredResumePrepare: func(_, _ string, _ api.ReadySpec) {
				events = append(events, "prepare")
			},
			OnDeferredResume: func(_, _ string) {
				events = append(events, "arm")
			},
			OnDeferredResumeCancel: func() {
				events = append(events, "cancel")
			},
		})
		if err == nil {
			t.Fatal("expected Start error when Runtime.Run fails")
		}
		if want := "prepare,run,cancel"; strings.Join(events, ",") != want {
			t.Fatalf("event order = %q, want %q", strings.Join(events, ","), want)
		}
	})
}

// TestStart_NonWakeResume_Unchanged (T3) verifies that non-wake resumes
// (manual resume, etc.) produce byte-for-byte identical argv to before moving
// DefaultResumePrompt selection from GetCommand into AgentManager.Start,
// including nil prior status, working prior status, and completed prior status.
func TestStart_NonWakeResume_Unchanged(t *testing.T) {
	ts := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	workingPrior := &api.PriorStatus{Activity: "working", Summary: "editing tests", At: ts}
	completedPrior := &api.PriorStatus{Activity: "completed", Summary: "PR merged", At: ts}

	tests := []struct {
		name           string
		harnessName    string
		taskFlag       string
		declarativeGen bool
		prior          *api.PriorStatus
		wantArgv       []string
	}{
		{
			name:        "task_flag prior nil gets DefaultResumePrompt",
			harnessName: "gemini-cli",
			taskFlag:    "--prompt-interactive",
			prior:       nil,
			wantArgv:    []string{"gemini-cli", "--continue", "--prompt-interactive", harness.DefaultResumePrompt},
		},
		{
			name:        "task_flag prior working gets status-aware prompt",
			harnessName: "gemini-cli",
			taskFlag:    "--prompt-interactive",
			prior:       workingPrior,
			wantArgv:    []string{"gemini-cli", "--continue", "--prompt-interactive", harness.ResumePromptForPriorStatus(workingPrior)},
		},
		{
			name:        "task_flag prior completed gets completion-aware prompt",
			harnessName: "gemini-cli",
			taskFlag:    "--prompt-interactive",
			prior:       completedPrior,
			wantArgv:    []string{"gemini-cli", "--continue", "--prompt-interactive", harness.ResumePromptForPriorStatus(completedPrior)},
		},
		{
			name:           "declarative-generic command.task_flag only stays promptless on manual resume",
			harnessName:    "custom-cli",
			taskFlag:       "--prompt",
			declarativeGen: true,
			prior:          nil,
			wantArgv:       []string{"custom-cli", "--continue"},
		},
		{
			name:           "declarative-generic command.task_flag only with prior completed stays promptless on manual resume",
			harnessName:    "custom-cli",
			taskFlag:       "--prompt",
			declarativeGen: true,
			prior:          completedPrior,
			wantArgv:       []string{"custom-cli", "--continue"},
		},
		{
			name:        "non-task_flag prior nil stays promptless",
			harnessName: "claude",
			taskFlag:    "",
			prior:       nil,
			wantArgv:    []string{"claude", "--continue"},
		},
		{
			name:        "non-task_flag prior working stays promptless",
			harnessName: "claude",
			taskFlag:    "",
			prior:       workingPrior,
			wantArgv:    []string{"claude", "--continue"},
		},
		{
			name:        "non-task_flag prior completed stays promptless",
			harnessName: "claude",
			taskFlag:    "",
			prior:       completedPrior,
			wantArgv:    []string{"claude", "--continue"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			})
			var hcDir string
			if tc.declarativeGen {
				hcDir = writeTestDeclarativeGenericHarnessConfig(t, tc.harnessName, tc.taskFlag)
			} else {
				hcDir = writeTestContainerScriptHarnessConfig(t, tc.harnessName, tc.taskFlag)
			}

			var got runtime.RunConfig
			mgr := NewManager(&runtime.MockRuntime{
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
				RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
					got = cfg
					return "mock-id", nil
				},
			})

			if _, err := mgr.Start(context.Background(), api.StartOptions{
				Name:              "resume-test",
				ProjectPath:       projectScionDir,
				BrokerMode:        true,
				NoAuth:            true,
				Resume:            true,
				WakeForMessage:    false,
				HarnessConfig:     tc.harnessName,
				HarnessConfigPath: hcDir,
				PriorStatus:       tc.prior,
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}

			gotArgv := got.Harness.GetCommand(got.Task, got.Resume, nil)
			if len(gotArgv) != len(tc.wantArgv) {
				t.Fatalf("argv = %#v, want %#v", gotArgv, tc.wantArgv)
			}
			for i := range gotArgv {
				if gotArgv[i] != tc.wantArgv[i] {
					t.Errorf("argv[%d] = %q, want %q", i, gotArgv[i], tc.wantArgv[i])
				}
			}
			if hasEnvKey(got.Env, envInitialTask) {
				t.Error("SCION_INITIAL_TASK must be absent on non-wake resume")
			}
		})
	}
}

// TestStart_HermesFreshStartWithPriorCompleted verifies that a taskless fresh
// start/restart of a completed Hermes agent (bundled harnesses/hermes config,
// no command.task_flag) drops the system-generated prior-completion notice and
// succeeds promptless (RunConfig.Task == "", SCION_INITIAL_TASK unset), while
// an explicit user-provided task with the same PriorStatus is still refused
// with ErrHermesTaskStartUnsupported before container creation
// (ptone/scion#10085).
func TestStart_HermesFreshStartWithPriorCompleted(t *testing.T) {
	hermesBundleSrc, err := filepath.Abs(filepath.Join("..", "..", "harnesses", "hermes"))
	if err != nil {
		t.Fatalf("resolve bundled hermes harness path: %v", err)
	}
	prior := &api.PriorStatus{
		Activity: "completed",
		Summary:  "PR #10091 opened",
		At:       time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
	}

	t.Run("empty task succeeds promptless", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
		const origPrompt = "old prompt on disk"
		if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origPrompt), 0o644); err != nil {
			t.Fatal(err)
		}
		hcDir := filepath.Join(t.TempDir(), "hermes")
		if err := os.CopyFS(hcDir, os.DirFS(hermesBundleSrc)); err != nil {
			t.Fatalf("copy bundled hermes harness: %v", err)
		}

		var got runtime.RunConfig
		var runCalled bool
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				runCalled = true
				got = cfg
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			Resume:            false,
			HarnessConfig:     "hermes",
			HarnessConfigPath: hcDir,
			Env:               map[string]string{"OPENAI_API_KEY": "test-key"},
			PriorStatus:       prior,
		}); err != nil {
			t.Fatalf("Start with empty task and completed PriorStatus: %v", err)
		}

		if !runCalled {
			t.Fatal("expected runtime Run to be called")
		}
		if got.Task != "" {
			t.Errorf("RunConfig.Task = %q, want empty", got.Task)
		}
		if hasEnvKey(got.Env, envInitialTask) {
			t.Errorf("SCION_INITIAL_TASK must not be set for a promptless restart; env=%s", testutil.FormatEnvSlice(got.Env))
		}
		diskPrompt, err := os.ReadFile(filepath.Join(agentDir, "prompt.md"))
		if err != nil {
			t.Fatalf("read prompt.md: %v", err)
		}
		if string(diskPrompt) != origPrompt {
			t.Errorf("prompt.md on disk was modified: got %q, want %q", string(diskPrompt), origPrompt)
		}
	})

	t.Run("explicit task is still refused with ErrHermesTaskStartUnsupported", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		hcDir := filepath.Join(t.TempDir(), "hermes")
		if err := os.CopyFS(hcDir, os.DirFS(hermesBundleSrc)); err != nil {
			t.Fatalf("copy bundled hermes harness: %v", err)
		}

		var runCalled bool
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "mock-id", nil
			},
		})
		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			Resume:            false,
			Task:              "run a new task",
			HarnessConfig:     "hermes",
			HarnessConfigPath: hcDir,
			Env:               map[string]string{"OPENAI_API_KEY": "test-key"},
			PriorStatus:       prior,
		})
		if !errors.Is(err, harness.ErrHermesTaskStartUnsupported) {
			t.Fatalf("Start error = %v, want %v", err, harness.ErrHermesTaskStartUnsupported)
		}
		if runCalled {
			t.Fatal("runtime Run must not be called when Hermes tasked start is refused")
		}
	})
}

// TestStart_NonResumePriorStatus_WrapsFallbackBriefWithoutOverwritingPrompt
// verifies Area 3 behavior for Resume=false starts when PriorStatus is non-nil
// and non-completed:
//   - PriorStatus == nil replays the original brief verbatim with SCION_INITIAL_TASK=1;
//   - PriorStatus != nil (idle / waiting_for_input) wraps the brief with prior
//     activity/timestamp/summary, omits SCION_INITIAL_TASK, and never overwrites
//     prompt.md across consecutive restarts;
//   - TaskIsFallback=true with an absent prompt.md seeds raw brief, not wrapper;
//   - WakeForMessage=true defers the restart notice behind queued messages.
func TestStart_NonResumePriorStatus_WrapsFallbackBriefWithoutOverwritingPrompt(t *testing.T) {
	ts := time.Date(2026, 12, 10, 20, 15, 0, 0, time.UTC)
	const origBrief = "Read your brief at /workspace/brief.md and follow it."

	t.Run("prior nil replays fallback verbatim with SCION_INITIAL_TASK", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
		if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origBrief), 0o644); err != nil {
			t.Fatal(err)
		}
		hcDir := writeTestContainerScriptHarnessConfig(t, "claude", "")

		var got runtime.RunConfig
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				got = cfg
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            false,
			Task:              origBrief,
			TaskIsFallback:    true,
			HarnessConfig:     "claude",
			HarnessConfigPath: hcDir,
			PriorStatus:       nil,
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if got.Task != origBrief {
			t.Errorf("RunConfig.Task = %q, want %q", got.Task, origBrief)
		}
		if !hasEnvKey(got.Env, envInitialTask) {
			t.Error("SCION_INITIAL_TASK must be set on first-ever start (PriorStatus == nil)")
		}
	})

	t.Run("idle and waiting_for_input wrap brief and keep prompt.md idempotent across two restarts", func(t *testing.T) {
		for _, activity := range []string{"idle", "waiting_for_input"} {
			t.Run(activity, func(t *testing.T) {
				_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					return nil, nil
				})
				agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
				promptPath := filepath.Join(agentDir, "prompt.md")
				// Start with prompt.md absent to verify TaskIsFallback seeds raw brief only.
				_ = os.Remove(promptPath)
				hcDir := writeTestContainerScriptHarnessConfig(t, "claude", "")

				prior := &api.PriorStatus{
					Activity: activity,
					Summary:  "waiting on review",
					At:       ts,
				}
				var got1, got2 runtime.RunConfig
				call := 0
				mgr := NewManager(&runtime.MockRuntime{
					ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
					RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
						call++
						if call == 1 {
							got1 = cfg
						} else {
							got2 = cfg
						}
						return "mock-id", nil
					},
				})

				// Restart 1: Hub sends AppliedConfig.Task with TaskIsFallback=true.
				if _, err := mgr.Start(context.Background(), api.StartOptions{
					Name:              "resume-test",
					ProjectPath:       projectScionDir,
					BrokerMode:        true,
					NoAuth:            true,
					Resume:            false,
					Task:              origBrief,
					TaskIsFallback:    true,
					HarnessConfig:     "claude",
					HarnessConfigPath: hcDir,
					PriorStatus:       prior,
				}); err != nil {
					t.Fatalf("Start 1: %v", err)
				}

				diskPrompt1, err := os.ReadFile(promptPath)
				if err != nil {
					t.Fatalf("read prompt.md after restart 1: %v", err)
				}
				if string(diskPrompt1) != origBrief {
					t.Fatalf("prompt.md after restart 1 = %q, want raw brief %q", string(diskPrompt1), origBrief)
				}

				// Restart 2: Broker reads prompt.md with Task="".
				if _, err := mgr.Start(context.Background(), api.StartOptions{
					Name:              "resume-test",
					ProjectPath:       projectScionDir,
					BrokerMode:        true,
					NoAuth:            true,
					Resume:            false,
					Task:              "",
					HarnessConfig:     "claude",
					HarnessConfigPath: hcDir,
					PriorStatus:       prior,
				}); err != nil {
					t.Fatalf("Start 2: %v", err)
				}

				diskPrompt2, err := os.ReadFile(promptPath)
				if err != nil {
					t.Fatalf("read prompt.md after restart 2: %v", err)
				}
				if string(diskPrompt2) != origBrief {
					t.Fatalf("prompt.md after restart 2 = %q, want raw brief %q", string(diskPrompt2), origBrief)
				}

				for idx, got := range []runtime.RunConfig{got1, got2} {
					if !strings.Contains(got.Task, "Restarted in a fresh harness session (last reported status: "+activity+" at 2026-12-10T20:15:00Z, summary: \"waiting on review\").") {
						t.Errorf("restart %d: Task missing status header: %q", idx+1, got.Task)
					}
					if !strings.Contains(got.Task, "Original start brief (reference only):\n"+origBrief) {
						t.Errorf("restart %d: Task missing reference brief: %q", idx+1, got.Task)
					}
					if strings.Count(got.Task, "Restarted in a fresh harness session") != 1 {
						t.Errorf("restart %d: Task must not double-wrap: %q", idx+1, got.Task)
					}
					if hasEnvKey(got.Env, envInitialTask) {
						t.Errorf("restart %d: SCION_INITIAL_TASK must be absent for prior-status restart notice", idx+1)
					}
				}
			})
		}
	})

	t.Run("WakeForMessage defers restart notice behind queued messages", func(t *testing.T) {
		_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return nil, nil
		})
		agentDir := filepath.Join(projectScionDir, "agents", "resume-test")
		if err := os.WriteFile(filepath.Join(agentDir, "prompt.md"), []byte(origBrief), 0o644); err != nil {
			t.Fatal(err)
		}
		hcDir := writeTestContainerScriptHarnessConfig(t, "claude", "")

		var (
			gotCfg        runtime.RunConfig
			preparedWake  string
			preparedStand string
			armedWake     string
			armedStand    string
			cancelCalled  bool
		)
		mgr := NewManager(&runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				gotCfg = cfg
				return "mock-id", nil
			},
		})
		if _, err := mgr.Start(context.Background(), api.StartOptions{
			Name:              "resume-test",
			ProjectPath:       projectScionDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            false,
			Task:              origBrief,
			TaskIsFallback:    true,
			WakeForMessage:    true,
			HarnessConfig:     "claude",
			HarnessConfigPath: hcDir,
			PriorStatus: &api.PriorStatus{
				Activity: "idle",
				Summary:  "waiting for owner",
				At:       ts,
			},
			OnDeferredResumePrepare: func(wake, standalone string, _ api.ReadySpec) {
				preparedWake = wake
				preparedStand = standalone
			},
			OnDeferredResume: func(wake, standalone string) {
				armedWake = wake
				armedStand = standalone
			},
			OnDeferredResumeCancel: func() {
				cancelCalled = true
			},
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		if gotCfg.Task != "" {
			t.Errorf("RunConfig.Task = %q, want empty when deferred via WakeForMessage", gotCfg.Task)
		}
		if hasEnvKey(gotCfg.Env, envInitialTask) {
			t.Error("SCION_INITIAL_TASK must be absent when restart notice is deferred")
		}
		if cancelCalled {
			t.Error("OnDeferredResumeCancel must not be called on successful start")
		}
		const wantWake = "Restarted in a fresh session (last reported status: idle). Check workspace/messages as needed."
		if preparedWake != wantWake || armedWake != wantWake {
			t.Errorf("deferred wake = (%q, %q), want %q", preparedWake, armedWake, wantWake)
		}
		if !strings.Contains(preparedStand, "Restarted in a fresh harness session") || !strings.Contains(preparedStand, origBrief) {
			t.Errorf("deferred standalone = %q, want full restart notice with brief", preparedStand)
		}
		if armedStand != preparedStand {
			t.Errorf("armed standalone mismatch: got %q, want %q", armedStand, preparedStand)
		}
	})
}
