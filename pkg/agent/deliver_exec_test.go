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
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

type deliverExecMockRuntime struct {
	runtime.MockRuntime
	mu          sync.Mutex
	agents      []api.AgentInfo
	execCalls   [][]string
	stdinCalls  []string
	execHandler func(cmd []string, stdin string) (string, error)
}

func (r *deliverExecMockRuntime) List(_ context.Context, _ map[string]string) ([]api.AgentInfo, error) {
	return r.agents, nil
}

func (r *deliverExecMockRuntime) Exec(_ context.Context, _ string, cmd []string) (string, error) {
	r.mu.Lock()
	r.execCalls = append(r.execCalls, append([]string(nil), cmd...))
	h := r.execHandler
	r.mu.Unlock()
	if h != nil {
		return h(cmd, "")
	}
	return "", nil
}

func (r *deliverExecMockRuntime) ExecWithStdin(_ context.Context, _ string, cmd []string, stdin io.Reader) (string, error) {
	var body string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		body = string(b)
	}
	r.mu.Lock()
	r.execCalls = append(r.execCalls, append([]string(nil), cmd...))
	r.stdinCalls = append(r.stdinCalls, body)
	h := r.execHandler
	r.mu.Unlock()
	if h != nil {
		return h(cmd, body)
	}
	return "", nil
}

func TestDeliverExec_SciontoolDeliverAndCapabilitiesCache(t *testing.T) {
	var capsCount int
	var gotStdin string
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{
			ID:              "agent-1",
			Name:            "agent-1",
			ContainerID:     "ctr-new-1",
			ContainerStatus: "running",
		}},
		execHandler: func(cmd []string, stdin string) (string, error) {
			joined := strings.Join(cmd, " ")
			if joined == "sciontool deliver --capabilities" {
				capsCount++
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}` + "\n", nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				gotStdin = stdin
				return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1,"ready_ms":50,"confirm_ms":120}` + "\n", nil
			}
			return "", errors.New("unexpected legacy exec: " + joined)
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()

	var gotOutcomes []tmuxdeliver.Result
	ctx := WithDeliveryMessageID(context.Background(), "msg-1")
	ctx = WithDeliveryOutcomeHandler(ctx, func(res tmuxdeliver.Result) {
		gotOutcomes = append(gotOutcomes, res)
	})

	if err := mgr.Message(ctx, "agent-1", "", "hello verified", true); err != nil {
		t.Fatalf("first Message failed: %v", err)
	}
	if err := mgr.Message(ctx, "agent-1", "", "second verified", true); err != nil {
		t.Fatalf("second Message failed: %v", err)
	}

	if capsCount != 1 {
		t.Fatalf("expected --capabilities to be probed once per container ID, got %d", capsCount)
	}
	if gotStdin != "second verified" {
		t.Fatalf("expected stdin 'second verified', got %q", gotStdin)
	}
	if len(gotOutcomes) != 2 || !gotOutcomes[0].Verified || gotOutcomes[0].Verify != "hook:prompt-submit" {
		t.Fatalf("unexpected outcomes: %+v", gotOutcomes)
	}
}

func TestDeliverExec_OutcomeMapping(t *testing.T) {
	t.Run("unconfirmed invokes outcome handler without error or success handler", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "a1", Name: "a1", ContainerID: "ctr-unconf", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
				}
				return `{"v":1,"outcome":"unconfirmed","stage":"confirm","verified":false,"attempts":2}`, nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		var gotOutcome tmuxdeliver.Result
		var gotSuccess bool
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) { gotOutcome = res })
		ctx = WithDeliverySuccessHandler(ctx, func() { gotSuccess = true })
		if err := mgr.Message(ctx, "a1", "", "hello", true); err != nil {
			t.Fatalf("expected nil error for unconfirmed, got %v", err)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Attempts != 2 {
			t.Fatalf("unexpected outcome: %+v", gotOutcome)
		}
		if gotSuccess {
			t.Fatal("success handler must not fire on unconfirmed")
		}
	})

	t.Run("not_ready_timeout returns ErrHarnessNotReady and ErrAwaitingSession", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "a1", Name: "a1", ContainerID: "ctr-notready", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
				}
				return `{"v":1,"outcome":"not_ready_timeout","stage":"ready","verified":false,"attempts":1}`, nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		err := mgr.Message(context.Background(), "a1", "", "hello", true)
		if !errors.Is(err, ErrAwaitingSession) || !errors.Is(err, ErrHarnessNotReady) {
			t.Fatalf("expected ErrAwaitingSession + ErrHarnessNotReady, got %v", err)
		}
	})
}

func TestDeliverExec_LegacyFallbackWithOldImage(t *testing.T) {
	var capsProbes int
	var sawLoadBuffer bool
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "old-1", Name: "old-1", ContainerID: "ctr-old-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			joined := strings.Join(cmd, " ")
			if joined == "sciontool deliver --capabilities" {
				capsProbes++
				return "Error: unknown command \"deliver\" for \"sciontool\"", errors.New("exit status 1")
			}
			if strings.Contains(joined, "load-buffer") {
				sawLoadBuffer = true
			}
			return "", nil
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()

	var gotOutcome tmuxdeliver.Result
	ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) {
		gotOutcome = res
	})
	if err := mgr.Message(ctx, "old-1", "", "hello legacy", true); err != nil {
		t.Fatalf("legacy fallback failed: %v", err)
	}
	if capsProbes != 1 {
		t.Fatalf("expected 1 capabilities probe, got %d", capsProbes)
	}
	if !sawLoadBuffer {
		t.Fatal("expected legacy tmux load-buffer exec")
	}
	if gotOutcome.Outcome != tmuxdeliver.OutcomeDelivered || gotOutcome.Verified || gotOutcome.Verify != "legacy" {
		t.Fatalf("expected delivered verified=false verify=legacy, got %+v", gotOutcome)
	}
}

func TestDeliverExec_TransientProbeErrorNotCached(t *testing.T) {
	var capsProbes int
	var sciontoolDeliverCalls int
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "trans-1", Name: "trans-1", ContainerID: "ctr-trans-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			joined := strings.Join(cmd, " ")
			if joined == "sciontool deliver --capabilities" {
				capsProbes++
				if capsProbes <= 2 { // initial probe + single retry both fail transiently
					return "", context.DeadlineExceeded
				}
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				sciontoolDeliverCalls++
				return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`, nil
			}
			return "", nil
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()

	var outcomes []tmuxdeliver.Result
	ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) {
		outcomes = append(outcomes, res)
	})

	// First delivery: probe times out -> falls back to legacy without caching false.
	if err := mgr.Message(ctx, "trans-1", "", "first", true); err != nil {
		t.Fatalf("first Message failed: %v", err)
	}
	// Second delivery: probe succeeds -> uses sciontool deliver.
	if err := mgr.Message(ctx, "trans-1", "", "second", true); err != nil {
		t.Fatalf("second Message failed: %v", err)
	}

	if capsProbes != 3 {
		t.Fatalf("expected 3 capabilities probes (2 on first delivery + 1 on second), got %d", capsProbes)
	}
	if sciontoolDeliverCalls != 1 {
		t.Fatalf("expected second delivery to use sciontool deliver, got %d calls", sciontoolDeliverCalls)
	}
	if len(outcomes) != 2 || outcomes[0].Verify != "legacy" || !outcomes[1].Verified {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}
}

func TestDeliverExec_InterruptPassesNoReadyWaitOnVerifyNone(t *testing.T) {
	var deliverArgv []string
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "int-1", Name: "int-1", ContainerID: "ctr-int-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				deliverArgv = append([]string(nil), cmd...)
				return `{"v":1,"outcome":"delivered","stage":"submit","verified":false,"verify":"none","attempts":1}`, nil
			}
			return "", nil
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()

	if err := mgr.Message(context.Background(), "int-1", "", "stop now", true); err != nil {
		t.Fatalf("interrupt Message failed: %v", err)
	}
	joined := strings.Join(deliverArgv, " ")
	if !strings.Contains(joined, "--interrupt") || !strings.Contains(joined, "--no-ready-wait") {
		t.Fatalf("expected --interrupt and --no-ready-wait for verify=none interrupt, got %q", joined)
	}
}

func TestDeliverExec_EmptyProbeOutputNotCached(t *testing.T) {
	capsProbes := 0
	sciontoolDeliverCalls := 0
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "empty-1", Name: "empty-1", ContainerID: "ctr-empty-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
				capsProbes++
				if capsProbes <= 2 { // initial probe + single retry both return empty stdout
					return "", nil // exit 0 with empty output must not be cached as unsupported
				}
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				sciontoolDeliverCalls++
				return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`, nil
			}
			return "", nil
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()

	if err := mgr.Message(context.Background(), "empty-1", "", "first", true); err != nil {
		t.Fatalf("first Message failed: %v", err)
	}
	if err := mgr.Message(context.Background(), "empty-1", "", "second", true); err != nil {
		t.Fatalf("second Message failed: %v", err)
	}
	if capsProbes != 3 {
		t.Fatalf("expected 3 probes (2 on first delivery + 1 on second) after empty exit-0 output, got %d", capsProbes)
	}
	if sciontoolDeliverCalls != 1 {
		t.Fatalf("expected second delivery to use sciontool deliver, got %d calls", sciontoolDeliverCalls)
	}
}

func TestDeliverExec_ProbeRetriesOnceOnTransientFailure(t *testing.T) {
	origBackoff := deliverCapsRetryBackoff
	deliverCapsRetryBackoff = 0
	t.Cleanup(func() { deliverCapsRetryBackoff = origBackoff })

	capsProbes := 0
	deliverCalls := 0
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "retry-1", Name: "retry-1", ContainerID: "ctr-retry-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			joined := strings.Join(cmd, " ")
			if joined == "sciontool deliver --capabilities" {
				capsProbes++
				if capsProbes == 1 {
					return "", context.DeadlineExceeded
				}
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				deliverCalls++
				return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}`, nil
			}
			return "", errors.New("unexpected legacy exec: " + joined)
		},
	}

	mgr := NewManager(rt)
	defer mgr.Close()
	mgr.(*AgentManager).newHarness = func(string) api.Harness { return harness.New("claude") }

	if err := mgr.Message(context.Background(), "retry-1", "", "hello retry", true); err != nil {
		t.Fatalf("expected single probe retry to succeed for verify=hook, got %v", err)
	}
	if capsProbes != 2 || deliverCalls != 1 {
		t.Fatalf("expected capsProbes=2 deliverCalls=1, got %d / %d", capsProbes, deliverCalls)
	}
}

func TestDeliverExec_VerifyHookNoLegacyFallbackOnTransientOrToolError(t *testing.T) {
	t.Run("transient probe error returns not_ready without legacy paste", func(t *testing.T) {
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "claude-1", Name: "claude-1", ContainerID: "ctr-c1", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return "", context.DeadlineExceeded
				}
				if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()
		mgr.(*AgentManager).newHarness = func(string) api.Harness { return harness.New("claude") }

		err := mgr.Message(context.Background(), "claude-1", "", "hello", true)
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession on transient probe failure for verify=hook, got %v", err)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
	})

	t.Run("sciontool deliver tool error returns not_ready without legacy paste", func(t *testing.T) {
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "claude-2", Name: "claude-2", ContainerID: "ctr-c2", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}`, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					return "", errors.New("exit status 1: container exec failed")
				}
				if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()
		mgr.(*AgentManager).newHarness = func(string) api.Harness { return harness.New("claude") }

		err := mgr.Message(context.Background(), "claude-2", "", "hello", true)
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession on tool error for verify=hook, got %v", err)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
	})

	t.Run("definitive unavailable probe falls back to legacy paste", func(t *testing.T) {
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "claude-3", Name: "claude-3", ContainerID: "ctr-c3", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
				}
				if strings.Contains(joined, "paste-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()
		mgr.(*AgentManager).newHarness = func(string) api.Harness { return harness.New("claude") }

		if err := mgr.Message(context.Background(), "claude-3", "", "hello", true); err != nil {
			t.Fatalf("expected legacy fallback to succeed on definitively unavailable old image, got %v", err)
		}
		if legacyPasteCalls != 1 {
			t.Fatalf("expected 1 legacy paste call, got %d", legacyPasteCalls)
		}
	})
}
