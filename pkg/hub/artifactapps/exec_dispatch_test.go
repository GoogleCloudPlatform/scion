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

package artifactapps

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

type fakeExecTransport struct {
	mu        sync.Mutex
	placement TargetPlacement
	startFn   func(ctx context.Context, req AppExecDispatch) (AppExecOutcome, error)
	pollFn    func(ctx context.Context, agentID, launchID, deliveryID string) (AppExecStatusResult, error)
	starts    []AppExecDispatch
	pollCount atomic.Int32
}

func (f *fakeExecTransport) ResolveExecTarget(_ context.Context, projectID, agentID string) (TargetPlacement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.placement
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	return p, nil
}

func (f *fakeExecTransport) StartExec(ctx context.Context, req AppExecDispatch) (AppExecOutcome, error) {
	f.mu.Lock()
	f.starts = append(f.starts, req)
	fn := f.startFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return AppExecOutcome{Kind: AppExecStarted}, nil
}

func (f *fakeExecTransport) PollExecStatus(ctx context.Context, agentID, launchID, deliveryID string) (AppExecStatusResult, error) {
	f.pollCount.Add(1)
	f.mu.Lock()
	fn := f.pollFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, agentID, launchID, deliveryID)
	}
	return AppExecStatusResult{Running: true}, nil
}

func TestDispatcher_ExecRouting_ZeroLLMAndReferenceOnlyContext(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	st := openTestArtifactStore(t)
	artID, verID := seedAppArtifact(t, st, now)

	argv := []string{"/home/scion/handlers/todo.sh", "--mode", "fast"}
	argvDigest := agentcontrol.ExecArgvDigest(argv)
	_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
		ArtifactID:   artID,
		Action:       "explainVariance",
		OwnerAgentID: "agent-1",
		ProjectID:    "proj-1",
		Argv:         argv,
		ArgvDigest:   argvDigest,
		Workdir:      artifacts.DefaultAppHandlerWorkdir,
		TimeoutS:     45,
		Now:          now,
	})
	if err != nil {
		t.Fatalf("UpsertAppHandler: %v", err)
	}

	req := admitTestReq(t, st, artID, verID, now)

	// Reference transport must NEVER be called for a handled action.
	refTransport := &fakeTransport{
		placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		outcome:   DeliveryOutcome{Kind: DeliveryAccepted},
		onDispatch: func(_ AppReferenceDelivery) {
			t.Error("BrokerTransport.DispatchReference must not be called when exec handler is registered")
		},
	}

	var changed []string
	execTransport := &fakeExecTransport{
		placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		startFn: func(ctx context.Context, dispatch AppExecDispatch) (AppExecOutcome, error) {
			// Verify zero viewer bytes in argv and reference-only trigger context shape.
			for _, a := range dispatch.Argv {
				if strings.Contains(a, "Q4") || strings.Contains(a, "user-ada") {
					t.Errorf("viewer data leaked into argv: %q", a)
				}
			}
			if dispatch.Workdir != "~" {
				t.Errorf("Workdir = %q, want ~", dispatch.Workdir)
			}
			if dispatch.TimeoutS != 45 {
				t.Errorf("TimeoutS = %d, want 45", dispatch.TimeoutS)
			}
			tcBytes, err := json.Marshal(AppExecTriggerContext{
				V:          AppExecTriggerContextVersion,
				Kind:       AppExecTriggerContextKind,
				ArtifactID: dispatch.ArtifactID,
				RequestID:  dispatch.RequestID,
				Action:     dispatch.Action,
				Seq:        dispatch.Seq,
				Deadline:   dispatch.Deadline.UTC().Format(time.RFC3339),
			})
			if err != nil {
				t.Fatalf("marshal trigger context: %v", err)
			}
			tcStr := string(tcBytes)
			if strings.Contains(tcStr, "Q4") || strings.Contains(tcStr, "user-ada") {
				t.Errorf("viewer input or viewer ID leaked into SCION_TRIGGER_CONTEXT: %s", tcStr)
			}
			// Simulate in-container handler calling get + respond (fast-handler race!).
			fetched, err := st.FetchAppRequestForOwner(ctx, dispatch.ArtifactID, dispatch.RequestID, "agent-1", now.Add(time.Second))
			if err != nil {
				t.Fatalf("FetchAppRequestForOwner: %v", err)
			}
			if fetched.Action != "explainVariance" {
				t.Fatalf("fetched.Action = %q, want explainVariance", fetched.Action)
			}
			resJSON := `{"explanation":"deterministic answer"}`
			digest := artifacts.ComputeAppResponseDigest(resJSON, "", "")
			if _, _, err := st.RespondAppRequest(ctx, dispatch.ArtifactID, dispatch.RequestID, "agent-1", resJSON, "", digest, now.Add(2*time.Second)); err != nil {
				t.Fatalf("RespondAppRequest: %v", err)
			}
			return AppExecOutcome{Kind: AppExecStarted}, nil
		},
	}

	disp := NewDispatcher(Deps{
		ArtifactStore:    func() artifacts.Store { return st },
		FeatureEnabled:   func() bool { return true },
		Transport:        refTransport,
		ExecTransport:    execTransport,
		OnRequestChanged: func(id string) { changed = append(changed, id) },
		Now:              func() time.Time { return now },
	})

	if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
		t.Fatalf("DispatchTargetOnce: %v", err)
	}
	if len(refTransport.dispatched) != 0 {
		t.Fatalf("expected 0 tmux deliveries, got %d", len(refTransport.dispatched))
	}
	if len(execTransport.starts) != 1 {
		t.Fatalf("expected 1 exec start, got %d", len(execTransport.starts))
	}

	// Fast-handler completed state must be preserved even after MarkAppRequestExecSent runs.
	got, err := st.GetAppRequest(ctx, artID, req.ID)
	if err != nil {
		t.Fatalf("GetAppRequest: %v", err)
	}
	if got.State != artifacts.AppRequestStateCompleted {
		t.Fatalf("State = %q, want completed", got.State)
	}
	if got.ResultJSON != `{"explanation":"deterministic answer"}` {
		t.Fatalf("ResultJSON = %q", got.ResultJSON)
	}
	_ = changed
}

func TestDispatcher_ExecRouting_AmbiguousSendNoBlindReExec(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	st := openTestArtifactStore(t)
	artID, verID := seedAppArtifact(t, st, now)

	argv := []string{"/home/scion/handlers/todo.sh"}
	_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
		ArtifactID:   artID,
		Action:       "explainVariance",
		OwnerAgentID: "agent-1",
		ProjectID:    "proj-1",
		Argv:         argv,
		ArgvDigest:   agentcontrol.ExecArgvDigest(argv),
		Workdir:      "~",
		TimeoutS:     30,
		Now:          now,
	})
	if err != nil {
		t.Fatalf("UpsertAppHandler: %v", err)
	}

	req := admitTestReq(t, st, artID, verID, now)

	refTransport := &fakeTransport{
		placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
	}
	execTransport := &fakeExecTransport{
		placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		startFn: func(_ context.Context, _ AppExecDispatch) (AppExecOutcome, error) {
			return AppExecOutcome{Kind: AppExecAmbiguous}, nil
		},
		pollFn: func(_ context.Context, _, _, _ string) (AppExecStatusResult, error) {
			return AppExecStatusResult{Unknown: true, Outcome: "unknown"}, nil
		},
	}

	featureOn := true
	curNow := now
	disp := NewDispatcher(Deps{
		ArtifactStore:  func() artifacts.Store { return st },
		FeatureEnabled: func() bool { return featureOn },
		Transport:      refTransport,
		ExecTransport:  execTransport,
		Now:            func() time.Time { return curNow },
	})

	if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
		t.Fatalf("DispatchTargetOnce: %v", err)
	}

	// Request MUST transition to sent (not stay claimed) so lease recovery
	// never requeues and blindly re-execs it.
	afterSend, err := st.GetAppRequest(ctx, artID, req.ID)
	if err != nil {
		t.Fatalf("GetAppRequest: %v", err)
	}
	if afterSend.State != artifacts.AppRequestStateSent {
		t.Fatalf("State after ambiguous exec send = %q, want sent", afterSend.State)
	}

	// Advance past 30s lease TTL and run SweepOnce: RecoverExpiredAppLeases
	// must NOT recover or requeue it!
	curNow = now.Add(45 * time.Second)
	stats, err := disp.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if stats.RecoveredLeases != 0 {
		t.Fatalf("RecoveredLeases = %d, want 0 (no blind re-exec)", stats.RecoveredLeases)
	}
	if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
		t.Fatalf("second DispatchTargetOnce: %v", err)
	}
	if len(execTransport.starts) != 1 {
		t.Fatalf("exec starts = %d, want 1 (must never blind re-exec)", len(execTransport.starts))
	}

	// Toggle hub.artifacts_apps OFF mid-run: PollSentExecOnce must STILL run
	// (AC18) and fail the 404 unknown run promptly with cannot_answer.
	featureOn = false
	if err := disp.PollSentExecOnce(ctx); err != nil {
		t.Fatalf("PollSentExecOnce: %v", err)
	}
	afterPoll, err := st.GetAppRequest(ctx, artID, req.ID)
	if err != nil {
		t.Fatalf("GetAppRequest after poll: %v", err)
	}
	if afterPoll.State != artifacts.AppRequestStateFailed || afterPoll.ErrorCode != artifacts.AppErrorCannotAnswer {
		t.Fatalf("afterPoll = (%q, %q), want (failed, cannot_answer)", afterPoll.State, afterPoll.ErrorCode)
	}
}

func TestDispatcher_ExecRouting_CrashTimeoutBusyAndNoLLMFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Subtest 1: Handler crashes (nonzero) -> PollSentExecOnce fails promptly with cannot_answer.
	t.Run("crash_fails_promptly", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		argv := []string{"/home/scion/handlers/fail.sh"}
		_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
			ArtifactID: artID, Action: "*", OwnerAgentID: "agent-1", ProjectID: "proj-1",
			Argv: argv, ArgvDigest: agentcontrol.ExecArgvDigest(argv), Workdir: "~", TimeoutS: 30, Now: now,
		})
		if err != nil {
			t.Fatalf("UpsertAppHandler: %v", err)
		}
		req := admitTestReq(t, st, artID, verID, now)
		ec := 2
		execTransport := &fakeExecTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
			startFn: func(_ context.Context, _ AppExecDispatch) (AppExecOutcome, error) {
				return AppExecOutcome{Kind: AppExecStarted}, nil
			},
			pollFn: func(_ context.Context, _, _, _ string) (AppExecStatusResult, error) {
				return AppExecStatusResult{Finished: true, Outcome: "nonzero", ExitCode: &ec, DurationMS: 42}, nil
			},
		}
		var notified bool
		disp := NewDispatcher(Deps{
			ArtifactStore:    func() artifacts.Store { return st },
			FeatureEnabled:   func() bool { return true },
			Transport:        &fakeTransport{placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true}},
			ExecTransport:    execTransport,
			OnRequestChanged: func(string) { notified = true },
			Now:              func() time.Time { return now },
		})
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		if err := disp.PollSentExecOnce(ctx); err != nil {
			t.Fatalf("PollSentExecOnce: %v", err)
		}
		got, _ := st.GetAppRequest(ctx, artID, req.ID)
		if got.State != artifacts.AppRequestStateFailed || got.ErrorCode != artifacts.AppErrorCannotAnswer {
			t.Fatalf("got = (%q, %q), want (failed, cannot_answer)", got.State, got.ErrorCode)
		}
		if !notified {
			t.Fatal("expected OnRequestChanged to wake viewer")
		}
	})

	// Subtest 2: 409 busy defers without charging an attempt and never falls back to LLM.
	t.Run("busy_defers_no_fallback", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		argv := []string{"/home/scion/handlers/busy.sh"}
		_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
			ArtifactID: artID, Action: "explainVariance", OwnerAgentID: "agent-1", ProjectID: "proj-1",
			Argv: argv, ArgvDigest: agentcontrol.ExecArgvDigest(argv), Workdir: "~", TimeoutS: 30, Now: now,
		})
		if err != nil {
			t.Fatalf("UpsertAppHandler: %v", err)
		}
		req := admitTestReq(t, st, artID, verID, now)
		refTransport := &fakeTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		execTransport := &fakeExecTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
			startFn: func(_ context.Context, _ AppExecDispatch) (AppExecOutcome, error) {
				return AppExecOutcome{Kind: AppExecDeferred, RetryAfter: 2 * time.Second}, nil
			},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:  func() artifacts.Store { return st },
			FeatureEnabled: func() bool { return true },
			Transport:      refTransport,
			ExecTransport:  execTransport,
			Now:            func() time.Time { return now },
		})
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, _ := st.GetAppRequest(ctx, artID, req.ID)
		if got.State != artifacts.AppRequestStateQueued || got.AttemptCount != 0 {
			t.Fatalf("got = (%q, attempts=%d), want (queued, 0)", got.State, got.AttemptCount)
		}
		if len(refTransport.dispatched) != 0 {
			t.Fatal("must not fall back to LLM reference delivery")
		}
	})

	// Subtest 3: Fail-closed when ExecTransport is nil (never falls back to LLM).
	t.Run("nil_exec_transport_fails_closed", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		argv := []string{"/home/scion/handlers/todo.sh"}
		_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
			ArtifactID: artID, Action: "explainVariance", OwnerAgentID: "agent-1", ProjectID: "proj-1",
			Argv: argv, ArgvDigest: agentcontrol.ExecArgvDigest(argv), Workdir: "~", TimeoutS: 30, Now: now,
		})
		if err != nil {
			t.Fatalf("UpsertAppHandler: %v", err)
		}
		req := admitTestReq(t, st, artID, verID, now)
		refTransport := &fakeTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:  func() artifacts.Store { return st },
			FeatureEnabled: func() bool { return true },
			Transport:      refTransport,
			ExecTransport:  nil,
			Now:            func() time.Time { return now },
		})
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, _ := st.GetAppRequest(ctx, artID, req.ID)
		if got.State != artifacts.AppRequestStateFailed || got.ErrorCode != artifacts.AppErrorAgentUnavailable {
			t.Fatalf("got = (%q, %q), want (failed, agent_unavailable)", got.State, got.ErrorCode)
		}
		if len(refTransport.dispatched) != 0 {
			t.Fatal("must not fall back to LLM reference delivery")
		}
	})

	// Subtest 4: Fail-closed when hub.artifacts_apps is disabled.
	t.Run("feature_disabled_does_not_dispatch", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		req := admitTestReq(t, st, artID, verID, now)
		execTransport := &fakeExecTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:  func() artifacts.Store { return st },
			FeatureEnabled: func() bool { return false },
			Transport:      &fakeTransport{placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true}},
			ExecTransport:  execTransport,
			Now:            func() time.Time { return now },
		})
		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		got, _ := st.GetAppRequest(ctx, artID, req.ID)
		if got.State != artifacts.AppRequestStateQueued {
			t.Fatalf("State = %q, want queued when feature is off", got.State)
		}
		if len(execTransport.starts) != 0 {
			t.Fatal("must not dispatch exec when hub.artifacts_apps is off")
		}
	})

	// Subtest 5: Self-test request dispatches via StartExec without calling EvaluatePolicy or BrokerTransport.
	t.Run("self_test_dispatches_via_exec_and_skips_viewer_policy", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		argv := []string{"/home/scion/handlers/todo.sh"}
		argvDigest := agentcontrol.ExecArgvDigest(argv)
		_, err := st.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
			ArtifactID: artID, Action: "explainVariance", OwnerAgentID: "agent-1", ProjectID: "proj-1",
			Argv: argv, ArgvDigest: argvDigest, Workdir: "~", TimeoutS: 30, Now: now,
		})
		if err != nil {
			t.Fatalf("UpsertAppHandler: %v", err)
		}
		snapJSON, _ := json.Marshal(artifacts.AppAuthoritySnapshot{
			PrincipalKind:  artifacts.PrincipalKindAgent,
			PrincipalID:    "agent-1",
			CredentialKind: artifacts.AppCredentialKindSelfTest,
			ProjectID:      "proj-1",
		})
		req, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
			ArtifactID:        artID,
			VersionID:         verID,
			Seq:               1,
			ProjectID:         "proj-1",
			ViewerID:          artifacts.AppSelfTestViewerPrefix + "agent-1",
			TargetAgentID:     "agent-1",
			ManifestDigest:    "digest-1",
			AuthoritySnapshot: string(snapJSON),
			OperationID:       "00000000-0000-4000-8000-000000000099",
			IntentDigest:      "intent-self-test",
			Action:            "explainVariance",
			InputJSON:         `{"quarter":"Q4"}`,
			Now:               now,
		})
		if err != nil {
			t.Fatalf("AdmitAppRequest: %v", err)
		}

		policyCalled := false
		execTransport := &fakeExecTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
			pollFn: func(context.Context, string, string, string) (AppExecStatusResult, error) {
				ec := 1
				return AppExecStatusResult{Finished: true, Outcome: "exit_nonzero", ExitCode: &ec, DurationMS: 42}, nil
			},
		}
		refTransport := &fakeTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:  func() artifacts.Store { return st },
			FeatureEnabled: func() bool { return true },
			Transport:      refTransport,
			ExecTransport:  execTransport,
			RevalidateViewer: func(_ context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
				return snap.CredentialKind == artifacts.AppCredentialKindSelfTest && snap.PrincipalID == ownerAgentID && snap.ProjectID == projectID, nil
			},
			EvaluatePolicy: func(context.Context, string, string, string, string, artifacts.AppAuthoritySnapshot) error {
				policyCalled = true
				return artifacts.ErrAppPolicyDenied
			},
			Now: func() time.Time { return now },
		})

		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		if policyCalled {
			t.Fatal("EvaluatePolicy must not be called for owner self-test requests")
		}
		if len(refTransport.dispatched) != 0 {
			t.Fatal("BrokerTransport must not be called for self-test exec handler")
		}
		if len(execTransport.starts) != 1 || execTransport.starts[0].RequestID != req.ID {
			t.Fatalf("expected 1 StartExec for %s, got %+v", req.ID, execTransport.starts)
		}
		// PollSentExecOnce detects non-zero exit without response and marks failed/cannot_answer.
		if err := disp.PollSentExecOnce(ctx); err != nil {
			t.Fatalf("PollSentExecOnce: %v", err)
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateFailed || got.ErrorCode != artifacts.AppErrorCannotAnswer {
			t.Fatalf("got = (%q, %q), want (failed, cannot_answer)", got.State, got.ErrorCode)
		}
	})

	// Subtest 6: Self-test whose handler was deleted before claim cancels instead of falling back to LLM delivery.
	t.Run("self_test_deleted_handler_cancels_without_llm_fallback", func(t *testing.T) {
		st := openTestArtifactStore(t)
		artID, verID := seedAppArtifact(t, st, now)
		snapJSON, _ := json.Marshal(artifacts.AppAuthoritySnapshot{
			PrincipalKind:  artifacts.PrincipalKindAgent,
			PrincipalID:    "agent-1",
			CredentialKind: artifacts.AppCredentialKindSelfTest,
			ProjectID:      "proj-1",
		})
		req, _, err := st.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
			ArtifactID:        artID,
			VersionID:         verID,
			Seq:               1,
			ProjectID:         "proj-1",
			ViewerID:          artifacts.AppSelfTestViewerPrefix + "agent-1",
			TargetAgentID:     "agent-1",
			ManifestDigest:    "digest-1",
			AuthoritySnapshot: string(snapJSON),
			OperationID:       "00000000-0000-4000-8000-000000000100",
			IntentDigest:      "intent-self-test-deleted",
			Action:            "explainVariance",
			InputJSON:         `{"quarter":"Q4"}`,
			Now:               now,
		})
		if err != nil {
			t.Fatalf("AdmitAppRequest: %v", err)
		}

		refTransport := &fakeTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		execTransport := &fakeExecTransport{
			placement: TargetPlacement{AgentID: "agent-1", ProjectID: "proj-1", RunID: "run-1", BrokerID: "broker-1", Running: true, Compatible: true},
		}
		disp := NewDispatcher(Deps{
			ArtifactStore:  func() artifacts.Store { return st },
			FeatureEnabled: func() bool { return true },
			Transport:      refTransport,
			ExecTransport:  execTransport,
			RevalidateViewer: func(_ context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (bool, error) {
				return snap.CredentialKind == artifacts.AppCredentialKindSelfTest && snap.PrincipalID == ownerAgentID && snap.ProjectID == projectID, nil
			},
			Now: func() time.Time { return now },
		})

		if err := disp.DispatchTargetOnce(ctx, "agent-1"); err != nil {
			t.Fatalf("DispatchTargetOnce: %v", err)
		}
		if len(refTransport.dispatched) != 0 {
			t.Fatal("self-test request must never fall back to LLM reference delivery when handler is missing")
		}
		got, err := st.GetAppRequest(ctx, artID, req.ID)
		if err != nil {
			t.Fatalf("GetAppRequest: %v", err)
		}
		if got.State != artifacts.AppRequestStateCanceled || got.ErrorCode != artifacts.AppErrorAppInvalidated {
			t.Fatalf("got = (%q, %q), want (canceled, app_invalidated)", got.State, got.ErrorCode)
		}
	})
}
