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

package voiceproto

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type unknownSendDispatcher struct {
	*SimDispatcher
	forceUnknown bool
}

func (d *unknownSendDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (DispatchReceipt, error) {
	if d.forceUnknown {
		return DispatchReceipt{}, errors.New("network timeout waiting for receipt")
	}
	return d.SimDispatcher.Dispatch(ctx, req)
}

func TestRecall_UnknownSendPreReadAuthzIsolationAndDedupe(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	newSess := func(t *testing.T, readReq recall.FactRequest, hubFacts recall.Facts, allow bool) (*Session, *SimProvider, *fakeRecaller, uint64) {
		t.Helper()
		sim := NewSimProvider()
		sim.RegisterReadRoute("check sent", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{readReq}},
			Answer: func(f recall.Facts) (SpokenResponse, error) {
				if len(f.Facts) > 0 && f.Facts[0].Delivery == recall.DeliveryUnknownNoReceipt {
					return SpokenResponse{
						Text:       "I tried to message designer but never got confirmation, so I can't say it was sent.",
						FrameCount: 4,
					}, nil
				}
				return SpokenResponse{Text: RecallEmptyText, FrameCount: 2}, nil
			},
		})
		disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "ag-designer-uuid", Project: "alpha", Allowed: true}})
		sess := NewSession(sim, disp, SessionConfig{
			SessionID:       "vs_unknown_send_sec1",
			Clock:           func() time.Time { return now },
			FeedCorrelation: true,
		})
		rec := &fakeRecaller{facts: hubFacts, allow: allow}
		sess.SetRecall(rec, true)
		sess.SetRecallTuning(0, time.Hour, 0)
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()
		return sess, sim, rec, ready.Epoch
	}

	runAsk := func(t *testing.T, sess *Session, epoch uint64, utt string) ([]Message, []AudioFrame) {
		t.Helper()
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch, UtteranceID: utt,
			StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_"+utt, "check sent"); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch, UtteranceID: utt,
			StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err != nil {
			var se *ProviderStageError
			if !errors.As(err, &se) || !se.Handled {
				t.Fatal(err)
			}
		}
		return sess.DrainOutbound()
	}

	emptyHub := recall.Facts{Status: recall.StatusEmpty, AsOf: now, Notes: []string{recall.WindowLimitedNote}}

	t.Run("AuthorizedUnknownSendMergedAndSpoken", func(t *testing.T) {
		sess, _, _, epoch := newSess(t, recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3}, emptyHub, true)
		sess.mu.Lock()
		sess.recordUnknownSendLocked(DispatchReceipt{RequestID: "req_s1", Outcome: ToolOutcomeUnknown, Recipient: "designer", Project: "alpha"}, "ag-designer-uuid", "Check the build logs.", "designer", "alpha")
		sess.mu.Unlock()

		msgs, frames := runAsk(t, sess, epoch, "u1")
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
			t.Fatalf("answer.source = %+v, want verified", srcs)
		}
		if err := srcs[0].Validate(); err != nil {
			t.Fatalf("answer.source Validate: %v", err)
		}
		if len(srcs[0].Sources) != 1 || srcs[0].Sources[0].Delivery != DeliveryUnknownNoReceipt {
			t.Fatalf("sources = %+v", srcs[0].Sources)
		}
		if len(frames) == 0 {
			t.Fatal("expected spoken audio")
		}
	})

	t.Run("RevokedUnknownSendDroppedBeforeProviderNoOracle", func(t *testing.T) {
		// Revoked before read: CheckAccess drops the candidate BEFORE RespondToRead.
		// Provider sees StatusEmpty (0 facts, no body leaked) and client sees
		// RecallEmptyText (indistinguishable from non-existent agent, NOT access_changed).
		sess, sim, _, epoch := newSess(t, recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3}, emptyHub, false)
		sess.mu.Lock()
		sess.recordUnknownSendLocked(DispatchReceipt{RequestID: "req_s1", Outcome: ToolOutcomeUnknown, Recipient: "designer", Project: "alpha"}, "ag-designer-uuid", "SECRET-REVOKED-BODY", "designer", "alpha")
		sess.mu.Unlock()

		msgs, frames := runAsk(t, sess, epoch, "u1")
		obs := sim.ReadsObserved()
		if len(obs) != 1 || obs[0].Status != recall.StatusEmpty || len(obs[0].Facts) != 0 {
			t.Fatalf("provider received revoked unknown send: %+v", obs)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State == AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 {
			t.Fatalf("revoked pre-read must not emit access_changed oracle: %+v", srcs)
		}
		caps := assistantCaptions(msgs)
		if len(caps) != 1 || caps[0] != RecallEmptyText {
			t.Fatalf("caption = %q, want %q", caps, RecallEmptyText)
		}
		if len(frames) != 0 {
			t.Fatal("revoked pre-read must not emit audio")
		}
	})

	t.Run("HintDoesNotMatchAgentID", func(t *testing.T) {
		// Untrusted model target_hint equal to Hub AgentID must never match.
		sess, sim, _, epoch := newSess(t, recall.FactRequest{Kind: recall.KindSent, TargetHint: "ag-designer-uuid", Limit: 3}, emptyHub, true)
		sess.mu.Lock()
		sess.recordUnknownSendLocked(DispatchReceipt{RequestID: "req_s1", Outcome: ToolOutcomeUnknown, Recipient: "designer", Project: "alpha"}, "ag-designer-uuid", "PRIVATE-BODY", "designer", "alpha")
		sess.mu.Unlock()

		runAsk(t, sess, epoch, "u1")
		obs := sim.ReadsObserved()
		if len(obs) != 1 || len(obs[0].Facts) != 0 {
			t.Fatalf("target_hint matched AgentID directly: %+v", obs)
		}
	})

	t.Run("ProjectHintFailsClosedWhenUnknownProjectEmpty", func(t *testing.T) {
		sess, sim, _, epoch := newSess(t, recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", ProjectHint: "beta", Limit: 3}, emptyHub, true)
		sess.mu.Lock()
		sess.recordUnknownSendLocked(DispatchReceipt{RequestID: "req_s1", Outcome: ToolOutcomeUnknown, Recipient: "designer", Project: ""}, "ag-designer-uuid", "NO-PROJECT-BODY", "designer", "")
		sess.mu.Unlock()

		runAsk(t, sess, epoch, "u1")
		obs := sim.ReadsObserved()
		if len(obs) != 1 || len(obs[0].Facts) != 0 {
			t.Fatalf("empty u.Project bled into project_hint=beta: %+v", obs)
		}
	})

	t.Run("SpeechOriginEmptyAgentIDFailsClosedBeforeProvider", func(t *testing.T) {
		// Non-enforcing speech-origin send records AgentID == "".
		// It must fail closed before RespondToRead (no body leak, no access_changed).
		sim := NewSimProvider()
		sim.RegisterUtteranceRoute("tell designer to check logs", ProviderToolCall{
			TargetHint: "designer", ProjectHint: "alpha", Body: "SPEECH-NO-ID-BODY",
		})
		sim.RegisterReadRoute("check sent", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindSent, TargetHint: "designer", Limit: 3}}},
			Answer: func(f recall.Facts) (SpokenResponse, error) {
				return SpokenResponse{Text: RecallEmptyText, FrameCount: 2}, nil
			},
		})
		disp := &unknownSendDispatcher{
			SimDispatcher: NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}}),
			forceUnknown:  true,
		}
		sess := NewSession(sim, disp, SessionConfig{
			SessionID: "vs_speech_empty_id", Clock: func() time.Time { return now }, FeedCorrelation: true,
		})
		rec := &fakeRecaller{facts: emptyHub, allow: true}
		sess.SetRecall(rec, true)
		sess.SetRecallTuning(0, time.Hour, 0)
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		// Turn 1: non-enforcing speech send fails -> ToolOutcomeUnknown with AgentID == "".
		_ = sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "u_send",
			StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_send", "tell designer to check logs")
		_ = sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "u_send",
			StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		})
		sess.DrainOutbound()

		// Turn 2: recall fails closed without leaking body or emitting access_changed.
		msgs, _ := runAsk(t, sess, ready.Epoch, "u_read")
		obs := sim.ReadsObserved()
		if len(obs) != 1 || len(obs[0].Facts) != 0 {
			t.Fatalf("empty-AgentID unknown send must fail closed before provider: %+v", obs)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State == AnswerSourceAccessChanged {
			t.Fatalf("unexpected access_changed on empty-AgentID unknown send: %+v", srcs)
		}
	})

	t.Run("DeduplicatesAgainstHubRowForSameSend", func(t *testing.T) {
		hubWithSend := recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactSent, Speaker: "you", Recipient: "designer", Project: "alpha",
				RecordedAt: now.Add(-10 * time.Second), QuotedText: "Check the build logs.",
				Delivery: recall.DeliverySent, MessageID: "msg-hub-1", AgentID: "ag-designer-uuid",
			}},
		}
		sess, sim, _, epoch := newSess(t, recall.FactRequest{Kind: recall.KindSent, TargetHint: "designer", Limit: 3}, hubWithSend, true)
		sess.mu.Lock()
		sess.recordUnknownSendLocked(DispatchReceipt{RequestID: "req_s1", Outcome: ToolOutcomeUnknown, Recipient: "designer", Project: "alpha"}, "ag-designer-uuid", "Check the build logs.", "designer", "alpha")
		sess.mu.Unlock()

		runAsk(t, sess, epoch, "u1")
		obs := sim.ReadsObserved()
		if len(obs) != 1 || len(obs[0].Facts) != 1 || obs[0].Facts[0].Delivery != recall.DeliverySent {
			t.Fatalf("expected Hub row without duplicate unknown_no_receipt, got %+v", obs)
		}
	})
}

func TestRecall_LifecycleAnswerSourceValidationAndRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	lifecycleFacts := recall.Facts{
		Status: recall.StatusOK,
		AsOf:   now,
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactLifecycle, Speaker: "designer", Project: "alpha",
			Lifecycle: &recall.Lifecycle{
				Phase: "running", Activity: "completed", ObservedAt: now.Add(-time.Minute),
				Stale: false, Note: "marked completed in the Hub",
			},
			AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha"},
	}

	// Model violates wording rule ("finished the report") -> deterministic
	// fallback uses "marked completed in the Hub" and still carries valid
	// lifecycle answer.source.
	r := newRecallRig(t, lifecycleFacts, "The designer finished the report.", true)
	r.sess.SetRecallTuning(0, time.Hour, 2) // rate limit = 2 reads/min

	msgs1, frames1 := r.ask(t, "what did the designer say")
	assertNoSendArtifacts(t, r, msgs1)
	if len(frames1) != 0 {
		t.Fatal("no selected provider speech was available: no bundled audio may play")
	}
	srcs := answerSources(msgs1)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceUnverifiedFallback || srcs[0].AnswerKind != AnswerKindStatus {
		t.Fatalf("answer.source = %+v", srcs)
	}
	if err := srcs[0].Validate(); err != nil {
		t.Fatalf("answer.source Validate: %v", err)
	}
	if len(srcs[0].Sources) != 1 || srcs[0].Sources[0].Kind != SourceKindLifecycle ||
		srcs[0].Sources[0].Lifecycle == nil || srcs[0].Sources[0].Lifecycle.Phase != "running" ||
		srcs[0].Sources[0].Lifecycle.Activity != "completed" {
		t.Fatalf("lifecycle source = %+v", srcs[0].Sources)
	}
	caps := assistantCaptions(msgs1)
	if len(caps) != 2 || caps[1] != AudioUnavailableText || !strings.Contains(caps[0], "marked completed in the Hub") || strings.Contains(caps[0], "finished the report") {
		t.Fatalf("fallback caption = %q", caps)
	}

	// Second read allowed; third read hits per-session rate limit.
	r.ask(t, "what did the designer say")
	msgs3, _ := r.ask(t, "what did the designer say")
	srcs3 := answerSources(msgs3)
	if len(srcs3) != 1 || srcs3[0].State != AnswerSourceUnavailable {
		t.Fatalf("rate-limited answer.source = %+v, want unavailable", srcs3)
	}
	if r.rec.reads != 2 {
		t.Fatalf("hub reads = %d, want 2 (rate limited on 3rd)", r.rec.reads)
	}
}
