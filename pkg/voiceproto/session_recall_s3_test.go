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

func TestRecall_UnknownSendMergedIntoSentQuery(t *testing.T) {
	sim := NewSimProvider()
	sim.RegisterUtteranceRoute("tell designer to check logs", ProviderToolCall{
		TargetHint: "designer", ProjectHint: "alpha", Body: "Check the build logs.",
	})
	sim.RegisterReadRoute("did my message to designer go through", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindSent, TargetHint: "designer", Limit: 3}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			if len(f.Facts) != 1 || f.Facts[0].Delivery != recall.DeliveryUnknownNoReceipt {
				t.Errorf("model expected 1 unknown_no_receipt fact, got %+v", f)
			}
			return SpokenResponse{
				Text:       "I tried to message designer but never got confirmation, so I can't say it was sent.",
				FrameCount: 4,
			}, nil
		},
	})

	baseDisp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	disp := &unknownSendDispatcher{SimDispatcher: baseDisp, forceUnknown: true}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sess := NewSession(sim, disp, SessionConfig{
		SessionID:       "vs_unknown_send_s3",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	// Hub returns empty (no durable receipt stored), so Session must merge unknownSends.
	rec := &fakeRecaller{
		facts: recall.Facts{Status: recall.StatusEmpty, AsOf: now, Notes: []string{recall.WindowLimitedNote}},
		allow: true,
	}
	sess.SetRecall(rec, true)
	sess.SetRecallTuning(0, time.Hour, 0)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()

	commitTurn := func(utt, req, transcript string) ([]Message, []AudioFrame) {
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: utt,
			StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, req, transcript); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: utt,
			StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err != nil {
			var se *ProviderStageError
			if !errors.As(err, &se) || !se.Handled {
				t.Fatal(err)
			}
		}
		return sess.DrainOutbound()
	}

	// Turn 1: send ends without receipt -> ToolOutcomeUnknown.
	msgs1, _ := commitTurn("utt_1", "req_1", "tell designer to check logs")
	sawUnknown := false
	for _, m := range msgs1 {
		if tr, ok := m.(ToolResultMessage); ok && tr.Outcome == ToolOutcomeUnknown {
			sawUnknown = true
		}
	}
	if !sawUnknown {
		t.Fatalf("expected ToolOutcomeUnknown from turn 1, got %+v", msgs1)
	}

	// Turn 2: recall kind="sent" merges unknownSends as unknown_no_receipt.
	msgs2, frames2 := commitTurn("utt_2", "req_2", "did my message to designer go through")
	srcs := answerSources(msgs2)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want verified", srcs)
	}
	if err := srcs[0].Validate(); err != nil {
		t.Fatalf("answer.source Validate failed: %v", err)
	}
	if len(srcs[0].Sources) != 1 || srcs[0].Sources[0].Kind != SourceKindSent ||
		srcs[0].Sources[0].Delivery != DeliveryUnknownNoReceipt {
		t.Fatalf("sources = %+v, want one sent unknown_no_receipt", srcs[0].Sources)
	}
	if len(frames2) == 0 {
		t.Fatal("expected spoken audio for grounded unknown_no_receipt answer")
	}

	// Turn 3: if CheckAccess revokes access before playback, even merged
	// unknownSends are suppressed to access_changed.
	rec.setAllow(false)
	msgs3, frames3 := commitTurn("utt_3", "req_3", "did my message to designer go through")
	srcs3 := answerSources(msgs3)
	if len(srcs3) != 1 || srcs3[0].State != AnswerSourceAccessChanged || len(srcs3[0].Sources) != 0 {
		t.Fatalf("revoked answer.source = %+v, want access_changed with no sources", srcs3)
	}
	if len(frames3) != 0 {
		t.Fatal("revoked unknown send must not emit audio")
	}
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
		t.Fatal("fallback must be caption-only")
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
	if len(caps) != 1 || !strings.Contains(caps[0], "marked completed in the Hub") || strings.Contains(caps[0], "finished the report") {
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
