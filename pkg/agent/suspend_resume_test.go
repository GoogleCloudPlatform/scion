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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// resumeSuspender is a MockRuntime with the optional runtime.Suspender
// capability; supported is what SuspendSupported reports.
type resumeSuspender struct {
	*runtime.MockRuntime
	supported bool
}

func (r *resumeSuspender) SuspendSupported() bool                        { return r.supported }
func (r *resumeSuspender) Suspend(context.Context, runtime.RunRef) error { return nil }
func (r *resumeSuspender) Resume(context.Context, runtime.RunRef) error  { return nil }

var _ runtime.Suspender = (*resumeSuspender)(nil)

// preCleanCalls records the runtime calls Start's pre-clean and Run make.
type preCleanCalls struct {
	calls     []string
	runResume bool
}

// preCleanMock returns a MockRuntime named name whose first List reports
// one tz-agent entry of identityProjB in phase, with run run-a.
func preCleanMock(name, phase string, rec *preCleanCalls) *runtime.MockRuntime {
	return &runtime.MockRuntime{
		NameFunc: func() string { return name },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			if len(rec.calls) > 0 {
				return nil, nil // after the pre-clean and the Run
			}
			return []api.AgentInfo{{
				ID:          "agent-1",
				ContainerID: "atespace-1/proj--tz-agent",
				RunID:       "run-a",
				Name:        "tz-agent",
				Phase:       phase,
				ProjectID:   identityProjB,
				Labels:      map[string]string{"scion.name": "tz-agent", api.LabelRunID: "run-a", "scion.project_id": identityProjB},
			}}, nil
		},
		DeleteFunc: func(context.Context, runtime.RunRef) error {
			rec.calls = append(rec.calls, "delete")
			return nil
		},
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			rec.calls = append(rec.calls, "run:"+cfg.Labels[api.LabelRunID])
			rec.runResume = cfg.Resume
			return "atespace-1/proj--tz-agent", nil
		},
	}
}

func startForPreClean(t *testing.T, rt runtime.Runtime, resume bool) {
	t.Helper()
	projectScionDir, _ := startTZFixture(t, "", `""`)
	if _, err := NewManager(rt).Start(context.Background(), api.StartOptions{
		Name: "tz-agent", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true, RunID: "run-b",
		Resume: resume,
		Env:    map[string]string{"SCION_PROJECT_ID": identityProjB},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

// A resume of an entry its native-suspend runtime reports as suspended
// keeps the entry: no pre-clean Delete, and Run is called with Resume so
// the runtime restores it in place.
func TestStart_ResumeKeepsNativelySuspendedEntry(t *testing.T) {
	rec := &preCleanCalls{}
	rt := &resumeSuspender{MockRuntime: preCleanMock("substrate", "suspended", rec), supported: true}
	startForPreClean(t, rt, true)
	if len(rec.calls) != 1 || rec.calls[0] != "run:run-b" {
		t.Fatalf("runtime calls = %v, want only run:run-b (no delete)", rec.calls)
	}
	if !rec.runResume {
		t.Errorf("Run got Resume=false, want true")
	}
}

// Every other case keeps today's pre-clean delete: runtimes without native
// suspend (docker, podman, kubernetes, cloudrun), a Suspender that does not
// support it as configured, an entry that is not suspended, and a start
// that is not a resume.
func TestStart_PreCleanStillDeletesUnlessNativeSuspendedResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume bool
		newRT  func(rec *preCleanCalls) runtime.Runtime
	}{
		{"docker suspended resume", true, func(rec *preCleanCalls) runtime.Runtime { return preCleanMock("docker", "suspended", rec) }},
		{"podman suspended resume", true, func(rec *preCleanCalls) runtime.Runtime { return preCleanMock("podman", "suspended", rec) }},
		{"kubernetes suspended resume", true, func(rec *preCleanCalls) runtime.Runtime {
			return preCleanMock("kubernetes", "suspended", rec)
		}},
		{"cloudrun suspended resume", true, func(rec *preCleanCalls) runtime.Runtime { return preCleanMock("cloudrun", "suspended", rec) }},
		{"docker stopped resume", true, func(rec *preCleanCalls) runtime.Runtime { return preCleanMock("docker", "stopped", rec) }},
		{"suspender unsupported", true, func(rec *preCleanCalls) runtime.Runtime {
			return &resumeSuspender{MockRuntime: preCleanMock("substrate", "suspended", rec)}
		}},
		{"suspender stopped entry", true, func(rec *preCleanCalls) runtime.Runtime {
			return &resumeSuspender{MockRuntime: preCleanMock("substrate", "stopped", rec), supported: true}
		}},
		{"suspender not a resume", false, func(rec *preCleanCalls) runtime.Runtime {
			return &resumeSuspender{MockRuntime: preCleanMock("substrate", "suspended", rec), supported: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &preCleanCalls{}
			startForPreClean(t, tc.newRT(rec), tc.resume)
			if len(rec.calls) < 2 || rec.calls[0] != "delete" || rec.calls[1] != "run:run-b" {
				t.Fatalf("runtime calls = %v, want delete then run:run-b", rec.calls)
			}
		})
	}
}

// TestStart_PreCleanGuardsAgentUUIDAndTaskOnNativeSuspend (F2) verifies that a
// natively suspended entry is NOT kept in place when a new Hub agent UUID
// reuses the same slug, when SCION_AGENT_ID is missing against a UUID-labelled
// entry, or when Start carries a new Task.
func TestStart_PreCleanGuardsAgentUUIDAndTaskOnNativeSuspend(t *testing.T) {
	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
	)
	newUUIDSuspendedMock := func(rec *preCleanCalls) runtime.Runtime {
		mock := preCleanMock("substrate", "suspended", rec)
		origList := mock.ListFunc
		mock.ListFunc = func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
			items, err := origList(ctx, filter)
			for i := range items {
				items[i].ID = uuidA
				items[i].Labels[api.LabelAgentID] = uuidA
			}
			return items, err
		}
		return &resumeSuspender{MockRuntime: mock, supported: true}
	}

	t.Run("matching UUID and empty task keeps suspended entry", func(t *testing.T) {
		rec := &preCleanCalls{}
		projectScionDir, _ := startTZFixture(t, "", `""`)
		if _, err := NewManager(newUUIDSuspendedMock(rec)).Start(context.Background(), api.StartOptions{
			Name: "tz-agent", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true, RunID: "run-b",
			Resume: true,
			Env:    map[string]string{"SCION_PROJECT_ID": identityProjB, "SCION_AGENT_ID": uuidA},
		}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if len(rec.calls) != 1 || rec.calls[0] != "run:run-b" {
			t.Fatalf("runtime calls = %v, want [run:run-b] (no delete)", rec.calls)
		}
	})

	for _, tc := range []struct {
		name         string
		dispatchedID string
		task         string
	}{
		{"slug reused by different agent UUID deletes stale suspended entry", uuidB, ""},
		{"UUID-labelled suspended entry without SCION_AGENT_ID deletes", "", ""},
		{"matching UUID with explicit new task deletes and recreates", uuidA, "run a fresh task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &preCleanCalls{}
			projectScionDir, _ := startTZFixture(t, "", `""`)
			env := map[string]string{"SCION_PROJECT_ID": identityProjB}
			if tc.dispatchedID != "" {
				env["SCION_AGENT_ID"] = tc.dispatchedID
			}
			if _, err := NewManager(newUUIDSuspendedMock(rec)).Start(context.Background(), api.StartOptions{
				Name: "tz-agent", ProjectPath: projectScionDir, BrokerMode: true, NoAuth: true, RunID: "run-b",
				Resume: true,
				Task:   tc.task,
				Env:    env,
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if len(rec.calls) < 2 || rec.calls[0] != "delete" || rec.calls[1] != "run:run-b" {
				t.Fatalf("runtime calls = %v, want delete then run:run-b", rec.calls)
			}
		})
	}
}

// TestList_PreservesSuspendedRuntimePhaseOverRunningAgentInfo reproduces the
// live-GKE forceHeartbeatAll("suspend", id) race: SubstrateRuntime.List()
// returns Phase="suspended" and ContainerStatus="" immediately after SuspendActor
// checkpoints the microVM, while the broker-host agent-info.json still holds
// Phase="running", Activity="working" from launch. AgentManager.List() must
// preserve Phase="suspended" and clear stale Activity rather than reporting the
// checkpointed microVM as running.
func TestList_PreservesSuspendedRuntimePhaseOverRunningAgentInfo(t *testing.T) {
	t.Run("suspended runtime entry beats stale running agent-info.json", func(t *testing.T) {
		tmpDir := t.TempDir()
		projectPath := filepath.Join(tmpDir, ".scion")
		agentName := "sub-agent"
		agentHome := filepath.Join(projectPath, "agents", agentName, "home")
		if err := os.MkdirAll(agentHome, 0755); err != nil {
			t.Fatal(err)
		}

		info := api.AgentInfo{
			Name:     agentName,
			Template: "claude-tpl",
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWorking),
		}
		infoData, err := json.MarshalIndent(info, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), infoData, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectPath, "agents", agentName, "scion-agent.json"), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}

		mock := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					Name:            agentName,
					ProjectPath:     projectPath,
					Phase:           string(state.PhaseSuspended),
					Activity:        string(state.ActivityWorking),
					ContainerStatus: "",
					Runtime:         "substrate",
				}}, nil
			},
		}

		listed, err := NewManager(mock).List(context.Background(), nil)
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(listed) != 1 {
			t.Fatalf("len(listed) = %d, want 1", len(listed))
		}
		got := listed[0]
		if got.Phase != string(state.PhaseSuspended) {
			t.Errorf("Phase = %q, want %q (must not be overwritten by stale running agent-info.json)", got.Phase, state.PhaseSuspended)
		}
		if got.Activity != "" {
			t.Errorf("Activity = %q, want empty when runtime entry is suspended", got.Activity)
		}
		if got.ContainerStatus != "" {
			t.Errorf("ContainerStatus = %q, want empty", got.ContainerStatus)
		}
		if got.Template != "claude-tpl" {
			t.Errorf("Template = %q, want %q enriched from agent-info.json", got.Template, "claude-tpl")
		}

		// List must not rewrite on-disk agent-info.json for non-terminal states
		// (ptone/scion#4766).
		afterBytes, err := os.ReadFile(filepath.Join(agentHome, "agent-info.json"))
		if err != nil {
			t.Fatalf("ReadFile(agent-info.json) after List() = %v", err)
		}
		var onDisk api.AgentInfo
		if err := json.Unmarshal(afterBytes, &onDisk); err != nil {
			t.Fatalf("Unmarshal(agent-info.json) after List() = %v", err)
		}
		if onDisk.Phase != string(state.PhaseRunning) || onDisk.Activity != string(state.ActivityWorking) {
			t.Errorf("on-disk agent-info.json mutated by List(): got Phase=%q Activity=%q, want Phase=%q Activity=%q",
				onDisk.Phase, onDisk.Activity, state.PhaseRunning, state.ActivityWorking)
		}
	})

	t.Run("resumed running runtime entry beats suspended agent-info.json", func(t *testing.T) {
		tmpDir := t.TempDir()
		projectPath := filepath.Join(tmpDir, ".scion")
		agentName := "resumed-agent"
		agentHome := filepath.Join(projectPath, "agents", agentName, "home")
		if err := os.MkdirAll(agentHome, 0755); err != nil {
			t.Fatal(err)
		}

		info := api.AgentInfo{
			Name:  agentName,
			Phase: string(state.PhaseSuspended),
		}
		infoData, err := json.MarshalIndent(info, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), infoData, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectPath, "agents", agentName, "scion-agent.json"), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}

		mock := &runtime.MockRuntime{
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					Name:        agentName,
					ProjectPath: projectPath,
					Phase:       string(state.PhaseRunning),
					Runtime:     "substrate",
				}}, nil
			},
		}

		listed, err := NewManager(mock).List(context.Background(), nil)
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(listed) != 1 || listed[0].Phase != string(state.PhaseRunning) {
			t.Fatalf("listed = %+v, want Phase=%q", listed, state.PhaseRunning)
		}
	})
}

// TestStart_WakeForMessage_SkipsDeferredResumeOnMemoryRestoredActor verifies
// that when waking a task_flag harness (gemini-cli) with WakeForMessage=true:
//   - if the native-suspending runtime restores the guest memory snapshot in
//     place (calling cfg.OnMemoryRestored), OnDeferredResume is NOT called
//     because the harness process never restarted;
//   - if the runtime recreates or re-bootstraps the container without memory
//     restoration (cfg.OnMemoryRestored not called), OnDeferredResume IS called
//     once so the waking message receives the resume suffix.
func TestStart_WakeForMessage_SkipsDeferredResumeOnMemoryRestoredActor(t *testing.T) {
	hcDir := writeTestContainerScriptHarnessConfig(t, "gemini-cli", "--prompt-interactive")
	prior := &api.PriorStatus{Activity: "completed", Summary: "done"}

	for _, tc := range []struct {
		name           string
		memoryRestored bool
		wantDeferred   int
	}{
		{"memory-restored native resume skips OnDeferredResume", true, 0},
		{"re-bootstrapped or recreated resume invokes OnDeferredResume", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, projectScionDir := newResumePhaseTestFixture(t, func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			})
			rec := &preCleanCalls{}
			mock := preCleanMock("substrate", "suspended", rec)
			mock.ListFunc = func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				if len(rec.calls) > 0 {
					return nil, nil
				}
				return []api.AgentInfo{{
					ID:          "agent-1",
					ContainerID: "atespace-1/proj--resume-test",
					RunID:       "run-a",
					Name:        "resume-test",
					Phase:       "suspended",
					ProjectID:   identityProjB,
					Labels:      map[string]string{"scion.name": "resume-test", api.LabelRunID: "run-a", "scion.project_id": identityProjB},
				}}, nil
			}
			mock.RunFunc = func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				rec.calls = append(rec.calls, "run")
				if tc.memoryRestored && cfg.OnMemoryRestored != nil {
					cfg.OnMemoryRestored()
				}
				return "atespace-1/proj--resume-test", nil
			}
			rt := &resumeSuspender{MockRuntime: mock, supported: true}

			var prepareCalls, deferredCalls, cancelCalls int
			if _, err := NewManager(rt).Start(context.Background(), api.StartOptions{
				Name:              "resume-test",
				ProjectPath:       projectScionDir,
				BrokerMode:        true,
				NoAuth:            true,
				Resume:            true,
				WakeForMessage:    true,
				HarnessConfig:     "gemini-cli",
				HarnessConfigPath: hcDir,
				PriorStatus:       prior,
				Env:               map[string]string{"SCION_PROJECT_ID": identityProjB},
				OnDeferredResumePrepare: func(_, _ string, _ api.ReadySpec) {
					prepareCalls++
				},
				OnDeferredResume: func(_, _ string) {
					deferredCalls++
				},
				OnDeferredResumeCancel: func() {
					cancelCalls++
				},
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if prepareCalls != 1 {
				t.Fatalf("OnDeferredResumePrepare calls = %d, want 1", prepareCalls)
			}
			if deferredCalls != tc.wantDeferred {
				t.Fatalf("OnDeferredResume calls = %d, want %d", deferredCalls, tc.wantDeferred)
			}
			wantCancel := 0
			if tc.memoryRestored {
				wantCancel = 1
			}
			if cancelCalls != wantCancel {
				t.Fatalf("OnDeferredResumeCancel calls = %d, want %d", cancelCalls, wantCancel)
			}
		})
	}
}

// TestStart_NativeSuspendResume_MissingBrokerLocalState verifies that a broker
// pod restart wiping the ephemeral container rootfs still lets AgentManager.Start
// resume a natively suspended Substrate actor in place (re-provisioning the
// ephemeral agent metadata directory and keeping RunConfig.Resume=true without
// false state-loss warnings), while a non-suspended resume with missing local
// state still fails closed with ErrAgentStateDirUnavailable.
func TestStart_NativeSuspendResume_MissingBrokerLocalState(t *testing.T) {
	t.Run("natively suspended actor survives missing broker local dir", func(t *testing.T) {
		projectScionDir, hcDir := setupResumeStateFixture(t, "sub-restarted", false, false, "schema_version: \"1\"\n")

		var gotRunCfg runtime.RunConfig
		calls := 0
		mock := &runtime.MockRuntime{
			NameFunc: func() string { return "substrate" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				phase := string(state.PhaseSuspended)
				if calls > 0 {
					phase = string(state.PhaseRunning)
				}
				return []api.AgentInfo{{
					ID:          "11111111-1111-4111-8111-111111111111",
					ContainerID: "scion-proj/proj--sub-restarted",
					RunID:       "run-pre-restart",
					Name:        "sub-restarted",
					Phase:       phase,
					ProjectID:   identityProjB,
					Labels: map[string]string{
						"scion.name":       "sub-restarted",
						api.LabelAgentID:   "11111111-1111-4111-8111-111111111111",
						api.LabelRunID:     "run-pre-restart",
						"scion.project_id": identityProjB,
					},
				}}, nil
			},
			RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
				calls++
				gotRunCfg = cfg
				if cfg.OnMemoryRestored != nil {
					cfg.OnMemoryRestored()
				}
				return "scion-proj/proj--sub-restarted", nil
			},
		}
		rt := &resumeSuspender{MockRuntime: mock, supported: true}

		info, err := NewManager(rt).Start(context.Background(), api.StartOptions{
			Name:              "sub-restarted",
			ProjectPath:       projectScionDir,
			Template:          "dev-tpl",
			Image:             "repo/scion@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			RunID:             "run-post-restart",
			Env: map[string]string{
				"SCION_PROJECT_ID": identityProjB,
				"SCION_AGENT_ID":   "11111111-1111-4111-8111-111111111111",
			},
		})
		if err != nil {
			t.Fatalf("Start() error = %v, want nil for natively suspended resume after broker pod restart", err)
		}
		if !gotRunCfg.Resume {
			t.Errorf("RunConfig.Resume = false, want true so SubstrateRuntime restores the suspended actor in place")
		}
		if info.StartNotice != "" {
			t.Errorf("StartNotice = %q, want empty when native suspend preserved memory and workspace", info.StartNotice)
		}
	})

	t.Run("missing broker local dir without suspended actor still fails closed", func(t *testing.T) {
		projectScionDir, hcDir := setupResumeStateFixture(t, "sub-gone", false, false, "schema_version: \"1\"\n")
		mock := &runtime.MockRuntime{
			NameFunc: func() string { return "substrate" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			},
		}
		rt := &resumeSuspender{MockRuntime: mock, supported: true}

		_, err := NewManager(rt).Start(context.Background(), api.StartOptions{
			Name:              "sub-gone",
			ProjectPath:       projectScionDir,
			Template:          "dev-tpl",
			Image:             "repo/scion@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			HarnessConfig:     "gemini-cli",
			HarnessConfigPath: hcDir,
			BrokerMode:        true,
			NoAuth:            true,
			Resume:            true,
			Env: map[string]string{
				"SCION_PROJECT_ID": identityProjB,
			},
		})
		if !errors.Is(err, config.ErrAgentStateDirUnavailable) {
			t.Fatalf("Start() error = %v, want errors.Is(err, config.ErrAgentStateDirUnavailable)", err)
		}
	})
}
