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
	"sync/atomic"
	"testing"
	"time"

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
	listHandler func(call int) ([]api.AgentInfo, error)
	listCalls   int
}

func (r *deliverExecMockRuntime) List(_ context.Context, _ map[string]string) ([]api.AgentInfo, error) {
	r.mu.Lock()
	r.listCalls++
	call := r.listCalls
	lh := r.listHandler
	out := make([]api.AgentInfo, len(r.agents))
	copy(out, r.agents)
	r.mu.Unlock()
	if lh != nil {
		return lh(call)
	}
	return out, nil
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
				return `{"v":1,"outcome":"not_ready_timeout","stage":"ready","verified":false,"attempts":1,"ready_diag":{"reason":"pane_unmatched","detail":"top ⏎ ∅"}}`, nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		err := mgr.Message(context.Background(), "a1", "", "hello", true)
		if !errors.Is(err, ErrAwaitingSession) || !errors.Is(err, ErrHarnessNotReady) {
			t.Fatalf("expected ErrAwaitingSession + ErrHarnessNotReady, got %v", err)
		}
		var notReadyErr *HarnessNotReadyError
		if !errors.As(err, &notReadyErr) {
			t.Fatalf("expected *HarnessNotReadyError via errors.As, got %T (%v)", err, err)
		}
		if notReadyErr.Diag == nil || notReadyErr.Diag.Reason != tmuxdeliver.ReadyReasonPaneUnmatched || notReadyErr.Diag.Detail != "top ⏎ ∅" {
			t.Fatalf("unexpected ReadyDiag: %+v", notReadyErr.Diag)
		}
		if !strings.Contains(err.Error(), "harness pane did not become ready") {
			t.Fatalf("Error() = %q, want pane-readiness description", err.Error())
		}
		if strings.Contains(err.Error(), "conduit session not connected") {
			t.Fatalf("Error() = %q, must not claim conduit session not connected", err.Error())
		}
	})
}

func TestHarnessNotReadyError_UnwrapAndError(t *testing.T) {
	t.Run("with_diag", func(t *testing.T) {
		err := &HarnessNotReadyError{
			Diag: &tmuxdeliver.ReadyDiag{
				Reason: tmuxdeliver.ReadyReasonSettling,
				Detail: "tail",
			},
		}
		if !errors.Is(err, ErrHarnessNotReady) {
			t.Fatalf("errors.Is(err, ErrHarnessNotReady) = false, want true")
		}
		if !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("errors.Is(err, ErrAwaitingSession) = false, want true")
		}
		if !strings.Contains(err.Error(), tmuxdeliver.ReadyReasonSettling) {
			t.Fatalf("Error() = %q, want reason %q", err.Error(), tmuxdeliver.ReadyReasonSettling)
		}
		if !strings.Contains(err.Error(), "harness pane did not become ready") {
			t.Fatalf("Error() = %q, want pane-readiness description", err.Error())
		}
		if strings.Contains(err.Error(), "conduit session not connected") {
			t.Fatalf("Error() = %q, must not claim conduit session not connected", err.Error())
		}
		var got *HarnessNotReadyError
		if !errors.As(err, &got) || got.Diag == nil || got.Diag.Reason != tmuxdeliver.ReadyReasonSettling {
			t.Fatalf("errors.As failed: got=%+v", got)
		}
	})

	t.Run("nil_diag", func(t *testing.T) {
		err := &HarnessNotReadyError{}
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("errors.Is failed for nil diag: %v", err)
		}
		if !strings.Contains(err.Error(), ErrHarnessNotReady.Error()) {
			t.Fatalf("Error() = %q, want fallback containing %q", err.Error(), ErrHarnessNotReady.Error())
		}
		if !strings.Contains(err.Error(), "harness pane did not become ready") {
			t.Fatalf("Error() = %q, want pane-readiness description", err.Error())
		}
		if strings.Contains(err.Error(), "conduit session not connected") {
			t.Fatalf("Error() = %q, must not claim conduit session not connected", err.Error())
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

	// First delivery: probe times out -> holds as not_ready without caching false
	// and without falling back to legacy blind paste.
	err := mgr.Message(ctx, "trans-1", "", "first", true)
	if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
		t.Fatalf("first Message expected ErrHarnessNotReady+ErrAwaitingSession, got %v", err)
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
	if len(outcomes) != 1 || !outcomes[0].Verified {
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

	t.Run("sciontool deliver tool error reports unconfirmed without legacy paste or not_ready", func(t *testing.T) {
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "claude-2", Name: "claude-2", ContainerID: "ctr-c2", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}`, nil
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

		var gotOutcome tmuxdeliver.Result
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) {
			gotOutcome = res
		})
		err := mgr.Message(ctx, "claude-2", "", "hello", true)
		if err != nil {
			t.Fatalf("expected nil error (unconfirmed outcome) on post-start tool error for verify=hook, got %v", err)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Verified {
			t.Fatalf("expected OutcomeUnconfirmed verified=false, got %+v", gotOutcome)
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

func TestDeliverExec_VerifyNoneParity_InterruptAndCloseDoNotBlockOnReadiness(t *testing.T) {
	t.Run("interrupt reaches sciontool deliver without waiting for buffered readiness wait", func(t *testing.T) {
		var readyFlag atomic.Bool
		probeSeen := make(chan struct{}, 1)
		var mu sync.Mutex
		var deliverCalls [][]string

		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "vnone-1", Name: "vnone-1", ContainerID: "ctr-vnone-1", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"none"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sh" && cmd[1] == "-c" {
					select {
					case probeSeen <- struct{}{}:
					default:
					}
					return hookProbe(readyFlag.Load()), nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					mu.Lock()
					deliverCalls = append(deliverCalls, append([]string(nil), cmd...))
					mu.Unlock()
					return `{"v":1,"outcome":"delivered","stage":"submit","verified":false,"verify":"none","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + joined)
			},
		}

		mgr := NewManager(rt).(*AgentManager)
		mgr.readyTimings = harnessReadyTimings{
			PollInterval:   20 * time.Millisecond,
			Deadline:       4 * time.Second,
			Settle:         10 * time.Millisecond,
			SettleFallback: 10 * time.Millisecond,
		}
		mgr.msgBuffer.Close()
		mgr.msgBuffer = NewMessageBuffer(10*time.Millisecond, func(agentID, projectID string, message string, interrupt bool) error {
			return mgr.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
		})
		mgr.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			return mgr.deliver(context.Background(), deliveryRequest{
				agentID: f.agentID, projectID: f.projectID, message: f.text,
				messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
				hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
			})
		}
		mgr.msgBuffer.waitReady = mgr.waitHarnessReady
		defer mgr.Close()

		flushDone := make(chan struct{}, 1)
		flushCtx := WithDeliverySuccessHandler(context.Background(), func() {
			select {
			case flushDone <- struct{}{}:
			default:
			}
		})
		if err := mgr.Message(flushCtx, "vnone-1", "", "buffered msg", false); err != nil {
			t.Fatalf("buffered Message: %v", err)
		}

		// Wait until the buffered flush is actively polling readiness outside injectionLock.
		select {
		case <-probeSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for broker-side readiness probe on verify=none")
		}

		// Concurrent interrupt with a short ctx must NOT block behind the 4s readiness wait.
		intStart := time.Now()
		intCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := mgr.Message(intCtx, "vnone-1", "", "urgent interrupt", true); err != nil {
			t.Fatalf("interrupt blocked behind readiness wait (took %v): %v", time.Since(intStart), err)
		}
		if elapsed := time.Since(intStart); elapsed >= 500*time.Millisecond {
			t.Fatalf("interrupt took %v, want < 500ms", elapsed)
		}

		// Release readiness so the buffered flush completes cleanly.
		readyFlag.Store(true)
		select {
		case <-flushDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for buffered flush after marker appeared")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(deliverCalls) != 2 {
			t.Fatalf("expected 2 sciontool deliver calls (interrupt + flush), got %d: %v", len(deliverCalls), deliverCalls)
		}
		intJoined := strings.Join(deliverCalls[0], " ")
		if !strings.Contains(intJoined, "--interrupt") || !strings.Contains(intJoined, "--no-ready-wait") {
			t.Fatalf("first deliver call (interrupt) = %q, want --interrupt and --no-ready-wait", intJoined)
		}
		flushJoined := strings.Join(deliverCalls[1], " ")
		if strings.Contains(flushJoined, "--interrupt") || !strings.Contains(flushJoined, "--no-ready-wait") {
			t.Fatalf("second deliver call (flush) = %q, want --no-ready-wait without --interrupt", flushJoined)
		}
	})

	t.Run("MessageBuffer.Close does not block on readiness for verify=none", func(t *testing.T) {
		var readyProbes atomic.Int32
		var mu sync.Mutex
		var deliverCalls [][]string

		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "vnone-close", Name: "vnone-close", ContainerID: "ctr-vnone-close", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"none"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sh" && cmd[1] == "-c" {
					readyProbes.Add(1)
					return hookProbe(false), nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					mu.Lock()
					deliverCalls = append(deliverCalls, append([]string(nil), cmd...))
					mu.Unlock()
					return `{"v":1,"outcome":"delivered","stage":"submit","verified":false,"verify":"none","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + joined)
			},
		}

		mgr := NewManager(rt).(*AgentManager)
		mgr.readyTimings = harnessReadyTimings{
			PollInterval:   50 * time.Millisecond,
			Deadline:       10 * time.Second,
			Settle:         10 * time.Millisecond,
			SettleFallback: 10 * time.Millisecond,
		}
		mgr.msgBuffer.Close()
		mgr.msgBuffer = NewMessageBuffer(5*time.Second, func(agentID, projectID string, message string, interrupt bool) error {
			return mgr.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
		})
		mgr.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			return mgr.deliver(context.Background(), deliveryRequest{
				agentID: f.agentID, projectID: f.projectID, message: f.text,
				messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
				hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
			})
		}
		mgr.msgBuffer.waitReady = mgr.waitHarnessReady

		if err := mgr.Message(context.Background(), "vnone-close", "", "shutdown msg", false); err != nil {
			t.Fatalf("Message: %v", err)
		}

		closeStart := time.Now()
		mgr.Close()
		if elapsed := time.Since(closeStart); elapsed >= time.Second {
			t.Fatalf("Close() blocked for %v (want < 1s)", elapsed)
		}
		if readyProbes.Load() != 0 {
			t.Fatalf("Close() ran %d readiness probes, want 0", readyProbes.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(deliverCalls) != 1 || !strings.Contains(strings.Join(deliverCalls[0], " "), "--no-ready-wait") {
			t.Fatalf("expected 1 Close flush deliver call with --no-ready-wait, got %v", deliverCalls)
		}
	})
}

func TestDeliverExec_ContainerVerifyHookOverridesGenericBrokerHarness(t *testing.T) {
	// Agent has empty ProjectPath (no scion-agent.json), so broker resolves
	// harness to "generic" (ds.Verify == "none"), simulating K8s.
	genericAgent := api.AgentInfo{ID: "k8s-claude", Name: "k8s-claude", ContainerID: "ctr-k8s-claude", ContainerStatus: "running"}

	t.Run("interrupt does not pass --no-ready-wait when container reports verify=hook", func(t *testing.T) {
		var deliverArgv []string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{genericAgent},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverArgv = append([]string(nil), cmd...)
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + strings.Join(cmd, " "))
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		if err := mgr.Message(context.Background(), "k8s-claude", "", "stop", true); err != nil {
			t.Fatalf("Message interrupt: %v", err)
		}
		joined := strings.Join(deliverArgv, " ")
		if !strings.Contains(joined, "--interrupt") {
			t.Fatalf("expected --interrupt in %q", joined)
		}
		if strings.Contains(joined, "--no-ready-wait") {
			t.Fatalf("container verify=hook interrupt must NOT pass --no-ready-wait, got %q", joined)
		}
	})

	t.Run("transient probe error holds as not_ready without legacy paste even when broker resolves generic", func(t *testing.T) {
		origBackoff := deliverCapsRetryBackoff
		deliverCapsRetryBackoff = 0
		t.Cleanup(func() { deliverCapsRetryBackoff = origBackoff })

		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{genericAgent},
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

		err := mgr.Message(context.Background(), "k8s-claude", "", "hello", true)
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession, got %v", err)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
	})

	t.Run("tool error reports unconfirmed without legacy paste or not_ready when container reports verify=hook", func(t *testing.T) {
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{genericAgent},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					return "", errors.New("exit status 1: exec transport failed")
				}
				if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
					legacyPasteCalls++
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
		err := mgr.Message(ctx, "k8s-claude", "", "hello", true)
		if err != nil {
			t.Fatalf("expected nil error (unconfirmed outcome), got %v", err)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Verified {
			t.Fatalf("expected OutcomeUnconfirmed verified=false, got %+v", gotOutcome)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
	})

	t.Run("broker ready-wait skip follows container verify mode not broker harness", func(t *testing.T) {
		// Case 1: broker resolves generic (verify=none), container reports verify=hook
		// -> broker MUST skip waitHarnessReady and NOT pass --no-ready-wait.
		var hookReadyProbes atomic.Int32
		var hookDeliverArgv []string
		rtHook := &deliverExecMockRuntime{
			agents: []api.AgentInfo{genericAgent},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sh" && cmd[1] == "-c" {
					hookReadyProbes.Add(1)
					return hookProbe(true), nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					hookDeliverArgv = append([]string(nil), cmd...)
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + joined)
			},
		}
		mgrHook := NewManager(rtHook).(*AgentManager)
		mgrHook.readyTimings = fastReadyTimings
		mgrHook.msgBuffer.Close()
		mgrHook.msgBuffer = NewMessageBuffer(10*time.Millisecond, func(agentID, projectID string, message string, interrupt bool) error {
			return mgrHook.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
		})
		mgrHook.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			return mgrHook.deliver(context.Background(), deliveryRequest{
				agentID: f.agentID, projectID: f.projectID, message: f.text,
				messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
				hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
			})
		}
		mgrHook.msgBuffer.waitReady = mgrHook.waitHarnessReady
		defer mgrHook.Close()

		doneHook := make(chan struct{}, 1)
		ctxHook := WithDeliverySuccessHandler(context.Background(), func() { doneHook <- struct{}{} })
		if err := mgrHook.Message(ctxHook, "k8s-claude", "", "hello hook", false); err != nil {
			t.Fatalf("Message (hook): %v", err)
		}
		select {
		case <-doneHook:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for hook flush")
		}
		if hookReadyProbes.Load() != 0 {
			t.Fatalf("expected broker to skip readiness wait for container verify=hook, got %d probes", hookReadyProbes.Load())
		}
		if strings.Contains(strings.Join(hookDeliverArgv, " "), "--no-ready-wait") {
			t.Fatalf("expected no --no-ready-wait for container verify=hook, got %v", hookDeliverArgv)
		}

		// Case 2: broker resolves claude (verify=hook), container reports verify=none
		// -> broker MUST run waitHarnessReady and pass --no-ready-wait.
		var noneReadyProbes atomic.Int32
		var noneDeliverArgv []string
		rtNone := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "claude-optout", Name: "claude-optout", ContainerID: "ctr-optout", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"none"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sh" && cmd[1] == "-c" {
					noneReadyProbes.Add(1)
					return hookProbe(true), nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					noneDeliverArgv = append([]string(nil), cmd...)
					return `{"v":1,"outcome":"delivered","stage":"submit","verified":false,"verify":"none","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + joined)
			},
		}
		mgrNone := NewManager(rtNone).(*AgentManager)
		mgrNone.newHarness = func(string) api.Harness { return harness.New("claude") }
		mgrNone.readyTimings = fastReadyTimings
		mgrNone.msgBuffer.Close()
		mgrNone.msgBuffer = NewMessageBuffer(10*time.Millisecond, func(agentID, projectID string, message string, interrupt bool) error {
			return mgrNone.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
		})
		mgrNone.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			return mgrNone.deliver(context.Background(), deliveryRequest{
				agentID: f.agentID, projectID: f.projectID, message: f.text,
				messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
				hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
			})
		}
		mgrNone.msgBuffer.waitReady = mgrNone.waitHarnessReady
		defer mgrNone.Close()

		doneNone := make(chan struct{}, 1)
		ctxNone := WithDeliverySuccessHandler(context.Background(), func() { doneNone <- struct{}{} })
		if err := mgrNone.Message(ctxNone, "claude-optout", "", "hello optout", false); err != nil {
			t.Fatalf("Message (optout): %v", err)
		}
		select {
		case <-doneNone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for optout flush")
		}
		if noneReadyProbes.Load() == 0 {
			t.Fatal("expected broker to run readiness wait when container reports verify=none")
		}
		if !strings.Contains(strings.Join(noneDeliverArgv, " "), "--no-ready-wait") {
			t.Fatalf("expected --no-ready-wait when container reports verify=none, got %v", noneDeliverArgv)
		}
	})
}

func TestDeliverExec_LegacyCapabilitiesWithoutResolvedVerify(t *testing.T) {
	// Images whose --capabilities output omits resolved_verify keep legacy
	// verify=none behaviour (pass --no-ready-wait, fall back to legacy on tool error).
	var deliverArgv []string
	var legacyPasteCalls int
	rt := &deliverExecMockRuntime{
		agents: []api.AgentInfo{{ID: "mid-1", Name: "mid-1", ContainerID: "ctr-mid-1", ContainerStatus: "running"}},
		execHandler: func(cmd []string, _ string) (string, error) {
			joined := strings.Join(cmd, " ")
			if joined == "sciontool deliver --capabilities" {
				return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}` + "\n", nil
			}
			if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
				deliverArgv = append([]string(nil), cmd...)
				return "", errors.New("exit status 1: tool error")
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

	if err := mgr.Message(context.Background(), "mid-1", "", "hello mid", true); err != nil {
		t.Fatalf("expected legacy fallback when resolved_verify is absent, got %v", err)
	}
	if !strings.Contains(strings.Join(deliverArgv, " "), "--no-ready-wait") {
		t.Fatalf("expected --no-ready-wait when resolved_verify is absent, got %v", deliverArgv)
	}
	if legacyPasteCalls != 1 {
		t.Fatalf("expected 1 legacy paste call on tool error, got %d", legacyPasteCalls)
	}
}

func TestDeliverExec_CapabilitiesCacheScopedByRunAndEvictsOnUnavailable(t *testing.T) {
	t.Run("same ContainerID with new RunID upgrades unsupported to supported+hook", func(t *testing.T) {
		var capsProbes int
		var sciontoolDeliverCalls int
		var legacyPasteCalls int
		upgraded := false

		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "k8s-pod-1",
				Name:            "k8s-pod-1",
				ContainerID:     "scion-pod-reused",
				RunID:           "run-old",
				ContainerStatus: "running",
			}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					capsProbes++
					if !upgraded {
						return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
					}
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					sciontoolDeliverCalls++
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				if strings.Contains(joined, "paste-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		// Run 1: old image caches unsupported under (scion-pod-reused, run-old).
		if err := mgr.Message(context.Background(), "k8s-pod-1", "", "msg run 1", true); err != nil {
			t.Fatalf("run 1 Message failed: %v", err)
		}
		if legacyPasteCalls != 1 || sciontoolDeliverCalls != 0 || capsProbes != 1 {
			t.Fatalf("after run 1: legacy=%d sciontool=%d probes=%d, want 1/0/1", legacyPasteCalls, sciontoolDeliverCalls, capsProbes)
		}

		// Run 2: same ContainerID, new RunID, upgraded image -> must re-probe and use sciontool deliver with 0 new legacy pastes.
		upgraded = true
		rt.agents[0].RunID = "run-new"
		if err := mgr.Message(context.Background(), "k8s-pod-1", "", "msg run 2", true); err != nil {
			t.Fatalf("run 2 Message failed: %v", err)
		}
		if legacyPasteCalls != 1 {
			t.Fatalf("upgraded run must not legacy-paste; total legacyPasteCalls=%d, want 1", legacyPasteCalls)
		}
		if sciontoolDeliverCalls != 1 || capsProbes != 2 {
			t.Fatalf("after run 2: sciontool=%d probes=%d, want 1/2", sciontoolDeliverCalls, capsProbes)
		}
	})

	t.Run("same ContainerID with new RunID downgrades supported+hook to old image", func(t *testing.T) {
		var capsProbes int
		var sciontoolDeliverCalls int
		var legacyPasteCalls int
		downgraded := false

		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "k8s-pod-2",
				Name:            "k8s-pod-2",
				ContainerID:     "scion-pod-downgrade",
				RunID:           "run-hook",
				ContainerStatus: "running",
			}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					capsProbes++
					if !downgraded {
						return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
					}
					return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					if downgraded {
						return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
					}
					sciontoolDeliverCalls++
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				if strings.Contains(joined, "paste-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		// Run 1: supported+hook.
		if err := mgr.Message(context.Background(), "k8s-pod-2", "", "msg run 1", true); err != nil {
			t.Fatalf("run 1 Message failed: %v", err)
		}
		if sciontoolDeliverCalls != 1 || legacyPasteCalls != 0 || capsProbes != 1 {
			t.Fatalf("after run 1: sciontool=%d legacy=%d probes=%d, want 1/0/1", sciontoolDeliverCalls, legacyPasteCalls, capsProbes)
		}

		// Run 2: same ContainerID, new RunID, downgraded image -> must re-probe and use legacy path (never hold not_ready).
		downgraded = true
		rt.agents[0].RunID = "run-old-img"
		if err := mgr.Message(context.Background(), "k8s-pod-2", "", "msg run 2", true); err != nil {
			t.Fatalf("run 2 Message on downgraded image failed (must not hold not_ready): %v", err)
		}
		if legacyPasteCalls != 1 || capsProbes != 2 {
			t.Fatalf("after run 2: legacy=%d probes=%d, want 1/2", legacyPasteCalls, capsProbes)
		}
	})

	t.Run("definitive unavailable error on cached supported+hook evicts entry and re-probes", func(t *testing.T) {
		var capsProbes int
		var deliverAttempts int
		var legacyPasteCalls int
		downgraded := false

		// Same ContainerID and empty RunID (simulating a container replaced
		// in-place without a RunID change).
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "pod-same-run",
				Name:            "pod-same-run",
				ContainerID:     "ctr-same-id",
				ContainerStatus: "running",
			}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					capsProbes++
					if !downgraded {
						return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
					}
					return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverAttempts++
					if downgraded {
						return `Error: unknown command "deliver" for "sciontool"`, errors.New("exit status 1")
					}
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				if strings.Contains(joined, "paste-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		// Message 1 caches supported+hook.
		if err := mgr.Message(context.Background(), "pod-same-run", "", "msg 1", true); err != nil {
			t.Fatalf("msg 1 failed: %v", err)
		}

		// Container is replaced in-place with an older image (no RunID change).
		// Message 2 hits cached supported+hook, gets unknown command from
		// `sciontool deliver`, evicts the cache, re-probes, and falls back to legacy.
		downgraded = true
		if err := mgr.Message(context.Background(), "pod-same-run", "", "msg 2", true); err != nil {
			t.Fatalf("msg 2 failed (expected eviction + re-probe + legacy fallback): %v", err)
		}
		if capsProbes != 2 || deliverAttempts != 2 || legacyPasteCalls != 1 {
			t.Fatalf("after msg 2: probes=%d deliverAttempts=%d legacy=%d, want 2/2/1", capsProbes, deliverAttempts, legacyPasteCalls)
		}

		// Message 3 uses the newly cached unsupported entry without re-probing.
		if err := mgr.Message(context.Background(), "pod-same-run", "", "msg 3", true); err != nil {
			t.Fatalf("msg 3 failed: %v", err)
		}
		if capsProbes != 2 || deliverAttempts != 2 || legacyPasteCalls != 2 {
			t.Fatalf("after msg 3: probes=%d deliverAttempts=%d legacy=%d, want 2/2/2", capsProbes, deliverAttempts, legacyPasteCalls)
		}
	})
}

func TestDeliverExec_CancelledInterruptAndPostStartErrorsReportUnconfirmed(t *testing.T) {
	extractFlagValue := func(argv []string, flag string) (string, bool) {
		for i := 0; i < len(argv)-1; i++ {
			if argv[i] == flag {
				return argv[i+1], true
			}
		}
		return "", false
	}

	t.Run("cancelled-ctx interrupt passes bounded --deadline and reports unconfirmed (never not_ready)", func(t *testing.T) {
		var deliverArgv []string
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-int", Name: "hook-int", ContainerID: "ctr-hook-int", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverArgv = append([]string(nil), cmd...)
					// Simulate caller ctx cancellation killing the exec client while
					// sciontool deliver may keep running inside the container.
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

		callerBudget := 30 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), callerBudget)
		defer cancel()
		var gotOutcome tmuxdeliver.Result
		ctx = WithDeliveryOutcomeHandler(ctx, func(res tmuxdeliver.Result) {
			gotOutcome = res
		})

		err := mgr.Message(ctx, "hook-int", "", "urgent", true)
		if err != nil {
			t.Fatalf("cancelled interrupt must report unconfirmed (nil err), never not_ready; got %v", err)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Verified {
			t.Fatalf("expected OutcomeUnconfirmed verified=false, got %+v", gotOutcome)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
		rawDL, ok := extractFlagValue(deliverArgv, "--deadline")
		if !ok {
			t.Fatalf("expected --deadline flag on caller-ctx interrupt, got argv %v", deliverArgv)
		}
		gotDL, perr := time.ParseDuration(rawDL)
		if perr != nil {
			t.Fatalf("parse --deadline %q: %v", rawDL, perr)
		}
		if gotDL <= 0 || gotDL >= callerBudget {
			t.Fatalf("expected 0 < --deadline < %v, got %v", callerBudget, gotDL)
		}
	})

	t.Run("interrupt without ctx deadline passes bounded default --deadline", func(t *testing.T) {
		var deliverArgv []string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-int-bg", Name: "hook-int-bg", ContainerID: "ctr-hook-int-bg", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverArgv = append([]string(nil), cmd...)
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		if err := mgr.Message(context.Background(), "hook-int-bg", "", "urgent", true); err != nil {
			t.Fatalf("Message: %v", err)
		}
		rawDL, ok := extractFlagValue(deliverArgv, "--deadline")
		if !ok {
			t.Fatalf("expected --deadline on interrupt without ctx deadline, got %v", deliverArgv)
		}
		gotDL, perr := time.ParseDuration(rawDL)
		if perr != nil || gotDL != deliverInterruptDefault {
			t.Fatalf("expected --deadline=%v, got %q (err=%v)", deliverInterruptDefault, rawDL, perr)
		}
	})

	t.Run("buffered flush exec dying after start or unparsable output reports unconfirmed (never not_ready)", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			out    string
			retErr error
		}{
			{name: "exec stream died after start", out: "", retErr: errors.New("exit status 137: stream closed")},
			{name: "unparsable deliver stdout", out: "partial garbage\n", retErr: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var deliverArgv []string
				var legacyPasteCalls int
				rt := &deliverExecMockRuntime{
					agents: []api.AgentInfo{{ID: "hook-buf", Name: "hook-buf", ContainerID: "ctr-hook-buf-" + tc.name, ContainerStatus: "running"}},
					execHandler: func(cmd []string, _ string) (string, error) {
						joined := strings.Join(cmd, " ")
						if joined == "sciontool deliver --capabilities" {
							return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
						}
						if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
							deliverArgv = append([]string(nil), cmd...)
							return tc.out, tc.retErr
						}
						if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
							legacyPasteCalls++
						}
						return "", nil
					},
				}

				mgr := NewManager(rt).(*AgentManager)
				mgr.msgBuffer.Close()
				mgr.msgBuffer = NewMessageBuffer(10*time.Millisecond, func(agentID, projectID string, message string, interrupt bool) error {
					return mgr.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
				})
				mgr.msgBuffer.deliverFlush = func(f bufferedFlush) error {
					return mgr.deliver(context.Background(), deliveryRequest{
						agentID: f.agentID, projectID: f.projectID, message: f.text,
						messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
						hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
					})
				}
				mgr.msgBuffer.waitReady = mgr.waitHarnessReady
				defer mgr.Close()

				outcomeCh := make(chan tmuxdeliver.Result, 1)
				failureCh := make(chan error, 1)
				ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) {
					outcomeCh <- res
				})
				ctx = WithDeliveryFailureHandler(ctx, func(err error) {
					failureCh <- err
				})
				if err := mgr.Message(ctx, "hook-buf", "", "buffered hello", false); err != nil {
					t.Fatalf("Message: %v", err)
				}

				select {
				case res := <-outcomeCh:
					if res.Outcome != tmuxdeliver.OutcomeUnconfirmed || res.Verified {
						t.Fatalf("expected OutcomeUnconfirmed verified=false, got %+v", res)
					}
				case err := <-failureCh:
					t.Fatalf("expected unconfirmed outcome, not failure/not_ready: %v", err)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for unconfirmed outcome")
				}
				if _, hasDL := extractFlagValue(deliverArgv, "--deadline"); hasDL {
					t.Fatalf("buffered flush (unbounded ctx) should omit --deadline, got %v", deliverArgv)
				}
				if legacyPasteCalls != 0 {
					t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
				}
			})
		}
	})

	t.Run("sciontool not_ready_timeout still returns not_ready", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-nr", Name: "hook-nr", ContainerID: "ctr-hook-nr", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n", nil
				}
				return `{"v":1,"outcome":"not_ready_timeout","stage":"ready","verified":false,"attempts":1}` + "\n", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := mgr.Message(ctx, "hook-nr", "", "urgent", true)
		if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession on sciontool not_ready_timeout, got %v", err)
		}
	})
}

func TestDeliverExec_VerifyHookPreStartNotReady(t *testing.T) {
	const hookCapsJSON = `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n"

	t.Run("ctx already done before execRunner.Run returns not_ready without invoking exec", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			makeCtx func() (context.Context, context.CancelFunc)
		}{
			{
				name: "canceled",
				makeCtx: func() (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, cancel
				},
			},
			{
				name: "deadline exceeded",
				makeCtx: func() (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var deliverCalls int
				var legacyPasteCalls int
				agentInfo := api.AgentInfo{ID: "hook-ctx", Name: "hook-ctx", ContainerID: "ctr-hook-ctx-" + tc.name, ContainerStatus: "running"}
				rt := &deliverExecMockRuntime{
					agents: []api.AgentInfo{agentInfo},
					execHandler: func(cmd []string, _ string) (string, error) {
						joined := strings.Join(cmd, " ")
						if joined == "sciontool deliver --capabilities" {
							return hookCapsJSON, nil
						}
						if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
							deliverCalls++
							return "", context.Canceled
						}
						if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
							legacyPasteCalls++
						}
						return "", nil
					},
				}

				mgr := NewManager(rt).(*AgentManager)
				defer mgr.Close()
				// Seed capabilities cache (steady-state after first delivery) so
				// probeDeliverSubcommand succeeds without exec and deliverViaSciontool
				// observes the already-done context.
				mgr.deliverCaps.set(deliverCapsKeyFor(&agentInfo), deliverCapsEntry{
					supported:      true,
					resolvedVerify: "hook",
				})

				ctx, cancel := tc.makeCtx()
				defer cancel()
				var outcomeCalled, successCalled bool
				ctx = WithDeliveryOutcomeHandler(ctx, func(tmuxdeliver.Result) { outcomeCalled = true })
				ctx = WithDeliverySuccessHandler(ctx, func() { successCalled = true })

				err := mgr.Message(ctx, "hook-ctx", "", "hello", true)
				if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
					t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession, got %v", err)
				}
				if deliverCalls != 0 {
					t.Fatalf("expected 0 sciontool deliver exec calls when ctx already done, got %d", deliverCalls)
				}
				if outcomeCalled || successCalled {
					t.Fatalf("expected neither outcome nor success handler to fire (outcome=%v success=%v)", outcomeCalled, successCalled)
				}
				if legacyPasteCalls != 0 {
					t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
				}
			})
		}
	})

	t.Run("container not running, restarting, or absent before execRunner.Run skips exec and returns not_ready", func(t *testing.T) {
		cases := []struct {
			name        string
			preRunState func(containerID string) ([]api.AgentInfo, error)
		}{
			{
				name: "exited",
				preRunState: func(cid string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "Exited (1) 1 second ago"}}, nil
				},
			},
			{
				name: "restarting",
				preRunState: func(cid string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "Restarting (1) 1 second ago"}}, nil
				},
			},
			{
				name: "stopped",
				preRunState: func(cid string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "stopped"}}, nil
				},
			},
			{
				name: "pending",
				preRunState: func(cid string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "Pending"}}, nil
				},
			},
			{
				name: "succeeded",
				preRunState: func(cid string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "Succeeded"}}, nil
				},
			},
			{
				name: "absent from runtime list",
				preRunState: func(string) ([]api.AgentInfo, error) {
					return nil, nil
				},
			},
			{
				name: "pre-run list returns ErrContainerNotFound",
				preRunState: func(string) ([]api.AgentInfo, error) {
					return nil, runtime.ErrContainerNotFound
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cid := "ctr-pre-" + tc.name
				var deliverCalls int
				var legacyPasteCalls int
				rt := &deliverExecMockRuntime{
					agents: []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "running"}},
					listHandler: func(call int) ([]api.AgentInfo, error) {
						if call == 1 {
							// Initial target lookup in deliver() sees the running container.
							return []api.AgentInfo{{ID: "hook-pre", Name: "hook-pre", ContainerID: cid, ContainerStatus: "running"}}, nil
						}
						// Pre-exec state check in deliverViaSciontool sees the non-running/absent container.
						return tc.preRunState(cid)
					},
					execHandler: func(cmd []string, _ string) (string, error) {
						joined := strings.Join(cmd, " ")
						if joined == "sciontool deliver --capabilities" {
							return hookCapsJSON, nil
						}
						if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
							deliverCalls++
							return "", errors.New("unexpected sciontool deliver exec")
						}
						if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
							legacyPasteCalls++
						}
						return "", nil
					},
				}

				mgr := NewManager(rt)
				defer mgr.Close()

				var outcomeCalled, successCalled bool
				ctx := WithDeliveryOutcomeHandler(context.Background(), func(tmuxdeliver.Result) { outcomeCalled = true })
				ctx = WithDeliverySuccessHandler(ctx, func() { successCalled = true })

				err := mgr.Message(ctx, "hook-pre", "", "hello", true)
				if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
					t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession for %q, got %v", tc.name, err)
				}
				if deliverCalls != 0 {
					t.Fatalf("expected 0 sciontool deliver exec calls when container is %q, got %d", tc.name, deliverCalls)
				}
				if outcomeCalled || successCalled {
					t.Fatalf("expected neither outcome nor success handler to fire (outcome=%v success=%v)", outcomeCalled, successCalled)
				}
				if legacyPasteCalls != 0 {
					t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
				}
			})
		}
	})

	t.Run("buffered flush skips exec and reports not_ready when container stopped before Run", func(t *testing.T) {
		var deliverCalls int
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-buf-pre", Name: "hook-buf-pre", ContainerID: "ctr-hook-buf-pre", ContainerStatus: "running"}},
			listHandler: func(call int) ([]api.AgentInfo, error) {
				if call == 1 {
					return []api.AgentInfo{{ID: "hook-buf-pre", Name: "hook-buf-pre", ContainerID: "ctr-hook-buf-pre", ContainerStatus: "running"}}, nil
				}
				return []api.AgentInfo{{ID: "hook-buf-pre", Name: "hook-buf-pre", ContainerID: "ctr-hook-buf-pre", ContainerStatus: "Exited (1)"}}, nil
			},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return hookCapsJSON, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverCalls++
					return "", errors.New("unexpected sciontool deliver exec")
				}
				if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}

		mgr := NewManager(rt).(*AgentManager)
		mgr.msgBuffer.Close()
		mgr.msgBuffer = NewMessageBuffer(10*time.Millisecond, func(agentID, projectID string, message string, interrupt bool) error {
			return mgr.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
		})
		mgr.msgBuffer.deliverFlush = func(f bufferedFlush) error {
			return mgr.deliver(context.Background(), deliveryRequest{
				agentID: f.agentID, projectID: f.projectID, message: f.text,
				messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
				hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
			})
		}
		mgr.msgBuffer.waitReady = mgr.waitHarnessReady
		defer mgr.Close()

		outcomeCh := make(chan tmuxdeliver.Result, 1)
		failureCh := make(chan error, 1)
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) { outcomeCh <- res })
		ctx = WithDeliveryFailureHandler(ctx, func(err error) { failureCh <- err })

		if err := mgr.Message(ctx, "hook-buf-pre", "", "buffered hello", false); err != nil {
			t.Fatalf("Message: %v", err)
		}

		select {
		case err := <-failureCh:
			if !errors.Is(err, ErrHarnessNotReady) || !errors.Is(err, ErrAwaitingSession) {
				t.Fatalf("expected ErrHarnessNotReady+ErrAwaitingSession, got %v", err)
			}
		case res := <-outcomeCh:
			t.Fatalf("expected not_ready failure, got outcome %+v", res)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for not_ready failure")
		}
		if deliverCalls != 0 {
			t.Fatalf("expected 0 sciontool deliver exec calls, got %d", deliverCalls)
		}
		if legacyPasteCalls != 0 {
			t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
		}
	})

	t.Run("pre-run List error fails closed and proceeds to exec", func(t *testing.T) {
		var deliverCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-listerr", Name: "hook-listerr", ContainerID: "ctr-hook-listerr", ContainerStatus: "running"}},
			listHandler: func(call int) ([]api.AgentInfo, error) {
				if call == 1 {
					return []api.AgentInfo{{ID: "hook-listerr", Name: "hook-listerr", ContainerID: "ctr-hook-listerr", ContainerStatus: "running"}}, nil
				}
				return nil, errors.New("transient daemon list error")
			},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return hookCapsJSON, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverCalls++
					return "", errors.New("exit status 1: exec failed")
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		var gotOutcome tmuxdeliver.Result
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) { gotOutcome = res })
		err := mgr.Message(ctx, "hook-listerr", "", "hello", true)
		if err != nil {
			t.Fatalf("expected nil error (unconfirmed) on post-Run failure after List error, got %v", err)
		}
		if deliverCalls != 1 {
			t.Fatalf("expected 1 sciontool deliver call when pre-run List fails transiently, got %d", deliverCalls)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Verified {
			t.Fatalf("expected OutcomeUnconfirmed verified=false, got %+v", gotOutcome)
		}
	})

	t.Run("any post-Run error stays unconfirmed even with runtime-like text and mid-exec container exit", func(t *testing.T) {
		cases := []struct {
			name        string
			out         string
			retErr      error
			afterStatus string
			removeAfter bool
		}{
			{
				name:        "docker container not running text + exited mid-run",
				out:         "Error response from daemon: container ctr-post-1 is not running\n",
				retErr:      errors.New("docker failed: exit status 1: Error response from daemon: container ctr-post-1 is not running"),
				afterStatus: "Exited (1) 1 second ago",
			},
			{
				name:        "docker container restarting text + restarting mid-run",
				out:         "Error response from daemon: Container ctr-post-1 is restarting, wait until the container is running\n",
				retErr:      errors.New("docker failed: exit status 1: Error response from daemon: Container ctr-post-1 is restarting, wait until the container is running"),
				afterStatus: "Restarting (1) 1 second ago",
			},
			{
				name:        "podman state improper text + exited mid-run",
				out:         "Error: can only create exec sessions on running containers: container state improper\n",
				retErr:      errors.New("podman failed: exit status 125: Error: can only create exec sessions on running containers: container state improper"),
				afterStatus: "Exited (0) 1 second ago",
			},
			{
				name:        "cloudrun sandbox not running text + stopped mid-run",
				out:         "Error: sandbox sb-1 is not running\n",
				retErr:      errors.New("sandbox failed: exit status 1"),
				afterStatus: "stopped",
			},
			{
				name:        "k8s container waiting to start text + pending mid-run",
				out:         "",
				retErr:      errors.New(`exec failed: container "agent" in pod "p1" is waiting to start: PodInitializing (stderr: )`),
				afterStatus: "Pending",
			},
			{
				name:        "k8s completed pod text + succeeded mid-run",
				out:         "",
				retErr:      errors.New("exec failed: cannot exec into a container in a completed pod; current phase is Succeeded (stderr: )"),
				afterStatus: "Succeeded",
			},
			{
				name:        "runtime ErrContainerNotFound from Run + absent mid-run",
				out:         "",
				retErr:      runtime.ErrContainerNotFound,
				removeAfter: true,
			},
			{
				name:        "generic exec exit 1 + exited mid-run",
				out:         "",
				retErr:      errors.New("exit status 1: container exec failed"),
				afterStatus: "Exited (1)",
			},
			{
				name:        "stream closed + exited mid-run",
				out:         "",
				retErr:      errors.New("exit status 137: stream closed"),
				afterStatus: "Exited (137)",
			},
			{
				name:        "tmux no server running + exited mid-run",
				out:         "no server running on /tmp/tmux-1000/default\n",
				retErr:      errors.New("exit status 1"),
				afterStatus: "Exited (1)",
			},
			{
				name:        "in-container free-text output says container is not running + exited mid-run",
				out:         "debug log: container foo is not running in test fixture\n",
				retErr:      errors.New("docker failed: exit status 1: debug log: container foo is not running in test fixture"),
				afterStatus: "Exited (1)",
			},
			{
				name:        "multi-line command output embeds daemon error line + exited mid-run",
				out:         "sciontool: started\nError response from daemon: container ctr-1 is not running\n",
				retErr:      errors.New("sandbox failed: exit status 1"),
				afterStatus: "stopped",
			},
			{
				name:   "ctx deadline during exec",
				out:    "",
				retErr: context.DeadlineExceeded,
			},
			{
				name:   "ctx canceled during exec",
				out:    "",
				retErr: context.Canceled,
			},
			{
				name:   "unparseable stdout",
				out:    "not-json\n",
				retErr: nil,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var deliverCalls int
				var legacyPasteCalls int
				var rt *deliverExecMockRuntime
				rt = &deliverExecMockRuntime{
					agents: []api.AgentInfo{{ID: "hook-post", Name: "hook-post", ContainerID: "ctr-post-" + tc.name, ContainerStatus: "running"}},
					execHandler: func(cmd []string, _ string) (string, error) {
						joined := strings.Join(cmd, " ")
						if joined == "sciontool deliver --capabilities" {
							return hookCapsJSON, nil
						}
						if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
							deliverCalls++
							rt.mu.Lock()
							if tc.removeAfter {
								rt.agents = nil
							} else if tc.afterStatus != "" {
								rt.agents[0].ContainerStatus = tc.afterStatus
							}
							rt.mu.Unlock()
							return tc.out, tc.retErr
						}
						if strings.Contains(joined, "paste-buffer") || strings.Contains(joined, "load-buffer") {
							legacyPasteCalls++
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

				err := mgr.Message(ctx, "hook-post", "", "hello", true)
				if err != nil {
					t.Fatalf("expected nil error (unconfirmed) for post-start %q, got %v", tc.name, err)
				}
				if deliverCalls != 1 {
					t.Fatalf("expected 1 sciontool deliver call for %q, got %d", tc.name, deliverCalls)
				}
				if gotOutcome.Outcome != tmuxdeliver.OutcomeUnconfirmed || gotOutcome.Verified {
					t.Fatalf("expected OutcomeUnconfirmed verified=false for %q, got %+v", tc.name, gotOutcome)
				}
				if legacyPasteCalls != 0 {
					t.Fatalf("expected 0 legacy paste calls, got %d", legacyPasteCalls)
				}
			})
		}
	})

	t.Run("success path unchanged", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-ok", Name: "hook-ok", ContainerID: "ctr-hook-ok", ContainerStatus: "running"}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return hookCapsJSON, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + strings.Join(cmd, " "))
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		var gotOutcome tmuxdeliver.Result
		var successCalled bool
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) { gotOutcome = res })
		ctx = WithDeliverySuccessHandler(ctx, func() { successCalled = true })

		if err := mgr.Message(ctx, "hook-ok", "", "hello", true); err != nil {
			t.Fatalf("expected nil error on success, got %v", err)
		}
		if gotOutcome.Outcome != tmuxdeliver.OutcomeDelivered || !gotOutcome.Verified {
			t.Fatalf("expected OutcomeDelivered verified=true, got %+v", gotOutcome)
		}
		if !successCalled {
			t.Fatal("expected success handler to fire on delivered")
		}
	})

	t.Run("verify=none container hitting deliverExecPreStart falls through to legacy path", func(t *testing.T) {
		const noneCapsJSON = `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"none"}` + "\n"
		var deliverCalls int
		var legacyPasteCalls int
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "none-pre", Name: "none-pre", ContainerID: "ctr-none-pre", ContainerStatus: "running"}},
			listHandler: func(call int) ([]api.AgentInfo, error) {
				if call == 1 {
					return []api.AgentInfo{{ID: "none-pre", Name: "none-pre", ContainerID: "ctr-none-pre", ContainerStatus: "running"}}, nil
				}
				return []api.AgentInfo{{ID: "none-pre", Name: "none-pre", ContainerID: "ctr-none-pre", ContainerStatus: "Exited (1)"}}, nil
			},
			execHandler: func(cmd []string, _ string) (string, error) {
				joined := strings.Join(cmd, " ")
				if joined == "sciontool deliver --capabilities" {
					return noneCapsJSON, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					deliverCalls++
					return "", errors.New("unexpected sciontool deliver exec")
				}
				if strings.Contains(joined, "paste-buffer") {
					legacyPasteCalls++
				}
				return "", nil
			},
		}

		mgr := NewManager(rt)
		defer mgr.Close()

		var gotOutcome tmuxdeliver.Result
		ctx := WithDeliveryOutcomeHandler(context.Background(), func(res tmuxdeliver.Result) { gotOutcome = res })
		err := mgr.Message(ctx, "none-pre", "", "hello", true)
		if errors.Is(err, ErrHarnessNotReady) {
			t.Fatalf("verify=none must not return ErrHarnessNotReady on pre-start error, got %v", err)
		}
		if err != nil {
			t.Fatalf("expected legacy fallback to succeed on verify=none, got %v", err)
		}
		if deliverCalls != 0 {
			t.Fatalf("expected 0 sciontool deliver calls when container stopped before Run, got %d", deliverCalls)
		}
		if legacyPasteCalls != 1 {
			t.Fatalf("expected 1 legacy paste-buffer call, got %d", legacyPasteCalls)
		}
		if gotOutcome.Verify != "legacy" {
			t.Fatalf("expected legacy verify outcome, got %+v", gotOutcome)
		}
	})
}

func TestErrContainerNotRunning_PrePasteVsPostPaste(t *testing.T) {
	t.Run("errNoRunningContainer matches both ErrAgentNotFound and ErrContainerNotRunning", func(t *testing.T) {
		err := errNoRunningContainer("agent-1")
		if !errors.Is(err, ErrAgentNotFound) {
			t.Fatalf("expected ErrAgentNotFound, got %v", err)
		}
		if !errors.Is(err, ErrContainerNotRunning) {
			t.Fatalf("expected ErrContainerNotRunning, got %v", err)
		}
	})

	t.Run("verify=hook pre-start stopped container wraps ErrContainerNotRunning", func(t *testing.T) {
		const hookCapsJSON = `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}` + "\n"
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{ID: "hook-stop", Name: "hook-stop", ContainerID: "ctr-hook-stop", ContainerStatus: "running"}},
			listHandler: func(call int) ([]api.AgentInfo, error) {
				if call == 1 {
					return []api.AgentInfo{{ID: "hook-stop", Name: "hook-stop", ContainerID: "ctr-hook-stop", ContainerStatus: "running"}}, nil
				}
				return []api.AgentInfo{{ID: "hook-stop", Name: "hook-stop", ContainerID: "ctr-hook-stop", ContainerStatus: "Exited (0)"}}, nil
			},
			execHandler: func(cmd []string, _ string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return hookCapsJSON, nil
				}
				t.Fatalf("unexpected exec after container stopped: %v", cmd)
				return "", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		err := mgr.Message(context.Background(), "hook-stop", "", "hello", true)
		if !errors.Is(err, ErrContainerNotRunning) {
			t.Fatalf("expected ErrContainerNotRunning, got %v", err)
		}
		if !errors.Is(err, ErrAwaitingSession) {
			t.Fatalf("expected ErrAwaitingSession, got %v", err)
		}
	})

	t.Run("execDeliveryError wraps pre-paste container-not-running but not daemon-down or post-paste", func(t *testing.T) {
		prePaste := execDeliveryError(context.Background(), "a1", []string{"Enter"},
			errors.New("Error response from daemon: container ctr-1 is not running"))
		if !errors.Is(prePaste, ErrContainerNotRunning) {
			t.Fatalf("expected pre-paste container-not-running to wrap ErrContainerNotRunning, got %v", prePaste)
		}
		var partial *PartialDeliveryError
		if errors.As(prePaste, &partial) {
			t.Fatalf("pre-paste error must not be PartialDeliveryError: %v", prePaste)
		}

		daemonDown := execDeliveryError(context.Background(), "a1", []string{"Enter"},
			errors.New("Cannot connect: docker daemon is not running"))
		if errors.Is(daemonDown, ErrContainerNotRunning) {
			t.Fatalf("daemon-down error must not wrap ErrContainerNotRunning, got %v", daemonDown)
		}

		postPaste := execDeliveryError(context.Background(), "a1", []string{"Enter"},
			&tmuxdeliver.PartialError{
				Stage: tmuxdeliver.StageSubmit,
				Err:   errors.New("Error response from daemon: container ctr-1 is not running"),
			})
		if !errors.As(postPaste, &partial) {
			t.Fatalf("post-paste error must be PartialDeliveryError, got %v", postPaste)
		}
		if errors.Is(postPaste, ErrContainerNotRunning) {
			t.Fatalf("post-paste PartialDeliveryError must NEVER wrap ErrContainerNotRunning: %v", postPaste)
		}
	})
}
