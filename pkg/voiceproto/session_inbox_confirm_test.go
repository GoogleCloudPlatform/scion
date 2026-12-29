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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// scriptedConfirmProvider wraps SimProvider to script per-turn plans, audio-only
// evidence, and direct replies for Inbox confirmation tests.
type scriptedConfirmProvider struct {
	*SimProvider
	turns           []func(UtteranceRequest) ProviderPlan
	idx             int
	synthTranscript func(text string) string
	synthAsked      []string
}

func (p *scriptedConfirmProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	if p.idx < len(p.turns) {
		fn := p.turns[p.idx]
		p.idx++
		return fn(req), nil
	}
	return p.SimProvider.PlanUtterance(ctx, req)
}

func (p *scriptedConfirmProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	p.synthAsked = append(p.synthAsked, text)
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	if p.synthTranscript != nil {
		return frames, p.synthTranscript(text), nil
	}
	return frames, text, nil
}

type inboxConfirmRig struct {
	sess  *Session
	rec   *inboxRecaller
	prov  *scriptedConfirmProvider
	disp  *SimDispatcher
	diag  *turnDiagRecorder
	epoch uint64
	now   time.Time
	seq   int
}

func newInboxConfirmRig(t *testing.T, turns ...func(UtteranceRequest) ProviderPlan) *inboxConfirmRig {
	t.Helper()
	sim := NewSimProvider()
	sim.RegisterReadRoute("what's in my scion inbox", InboxReadScript())
	sim.RegisterReadRoute("send agent build a message", InboxReadScript())
	prov := &scriptedConfirmProvider{SimProvider: sim, turns: turns}
	agents := []DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}}
	disp := NewSimDispatcher(agents)
	rig := &inboxConfirmRig{
		prov: prov,
		disp: disp,
		diag: &turnDiagRecorder{},
		now:  time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_inbox_confirm",
		DiagProvider:         "gemini",
		Directory:            agents,
		EnforcePreSendGround: true,
		FeedCorrelation:      true,
		Clock:                func() time.Time { return rig.now },
	})
	sess.SetExtSubprotocol(true)
	rec := &inboxRecaller{facts: seededInbox(t), allow: true}
	sess.SetRecall(rec, true)
	sess.SetReadKinds([]recall.Kind{recall.KindInbox})
	sess.SetRecallTuning(0, time.Hour, 0)
	sess.SetOnTurnDiag(rig.diag.add)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityRecall, CapabilityInboxReadV1, CapabilityDirectAnswers},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	rig.sess = sess
	rig.rec = rec
	rig.epoch = ready.Epoch
	return rig
}

func (r *inboxConfirmRig) turn(t *testing.T, transcript string) ([]Message, []AudioFrame) {
	t.Helper()
	r.seq++
	utt := "utt_ic_" + string(rune('a'+r.seq))
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.seq), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+utt, transcript); err != nil {
		t.Fatal(err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.seq), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatal(err)
	}
	return r.sess.DrainOutbound()
}

func inboxPlan(callID string, ev *InputEvidence) func(UtteranceRequest) ProviderPlan {
	return func(req UtteranceRequest) ProviderPlan {
		return ProviderPlan{
			ReadCall: &recall.ReadCall{
				ProviderToolCallID: callID,
				RequestID:          req.RequestID,
				Args:               recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindInbox}}},
			},
			Evidence: ev,
		}
	}
}

func TestInboxConfirm_AbsentInputAsksThenYesReads(t *testing.T) {
	rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))

	// Turn 1: absent input + model proposes Inbox read -> asks confirmation, 0 reads, 0 access checks, 0 DMs.
	msgs1, frames1 := rig.turn(t, "")
	if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("turn 1 side effects: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
	}
	if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxConfirmPromptText {
		t.Fatalf("turn 1 captions = %q, want [%q]", caps, InboxConfirmPromptText)
	}
	if len(frames1) == 0 {
		t.Fatal("turn 1 confirmation prompt should be spoken")
	}
	srcs1 := answerSources(msgs1)
	if len(srcs1) != 1 || srcs1[0].State != AnswerSourceAmbiguous || srcs1[0].Inbox != nil {
		t.Fatalf("turn 1 answer.source = %+v", srcs1)
	}
	if err := srcs1[0].Validate(); err != nil {
		t.Fatalf("turn 1 answer.source invalid: %v", err)
	}
	completes := rig.diag.byStage(TurnDiagStageComplete)
	if len(completes) != 1 || completes[0].InputCategory != TurnInputAbsent || completes[0].ProposedOp != TurnOpRead || completes[0].ExecutedOp != TurnOpNone {
		t.Fatalf("turn 1 diag = %+v", completes)
	}

	// Turn 2: explicit affirmative -> reads Inbox once, 1 access check, 0 DMs.
	msgs2, frames2 := rig.turn(t, "Yes")
	if rig.rec.reads != 1 || rig.rec.accessCalls != 1 || len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("turn 2 counts: reads=%d access=%d dms=%d, want 1/1/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
	}
	if len(frames2) == 0 {
		t.Fatal("turn 2 confirmed Inbox answer should be spoken")
	}
	wantSpeech := "Two decisions need you. One review needs your response. You've been asked to review one item. Three unread conversations."
	if caps := assistantCaptions(msgs2); len(caps) != 1 || caps[0] != wantSpeech {
		t.Fatalf("turn 2 captions = %q, want [%q]", caps, wantSpeech)
	}
	srcs2 := answerSources(msgs2)
	if len(srcs2) != 1 || srcs2[0].State != AnswerSourceVerified || srcs2[0].AnswerKind != AnswerKindInbox || srcs2[0].Inbox == nil || srcs2[0].Inbox.Total != 7 {
		t.Fatalf("turn 2 answer.source = %+v", srcs2)
	}
	completes = rig.diag.byStage(TurnDiagStageComplete)
	if len(completes) != 2 || completes[1].ExecutedOp != TurnOpRead {
		t.Fatalf("turn 2 diag = %+v", completes[1])
	}

	// Turn 3: another "yes" after confirmation was consumed must NOT re-read Inbox.
	rig.turn(t, "yes")
	if rig.rec.reads != 1 || len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("turn 3 re-read Inbox: reads=%d dms=%d", rig.rec.reads, len(rig.disp.SentDMs()))
	}
}

func TestInboxConfirm_AudioOnlyEvidenceAffirmativeReadsAndNeverSends(t *testing.T) {
	// Turn 1: absent input proposes Inbox read.
	// Turn 2: audio-only turn whose sealed Evidence is "yes", even if the model
	// spuriously proposes a send ToolCall -> confirmation reads Inbox and NEVER sends.
	rig := newInboxConfirmRig(t,
		inboxPlan("fc_1", &InputEvidence{Source: "openai_input_transcription", Unavailable: true}),
		func(req UtteranceRequest) ProviderPlan {
			return ProviderPlan{
				ToolCall: &ProviderToolCall{
					ProviderToolCallID: "fc_send_bad",
					RequestID:          req.RequestID,
					TargetHint:         "build",
					ProjectHint:        "atlas",
					Body:               "hello",
				},
				Evidence: &InputEvidence{
					Source: "openai_input_transcription",
					Text:   "Yes, please.",
					Final:  true,
				},
			}
		},
	)

	msgs1, _ := rig.turn(t, "")
	if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("turn 1: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
	}
	if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxConfirmPromptText {
		t.Fatalf("turn 1 captions = %q", caps)
	}

	msgs2, _ := rig.turn(t, "")
	if rig.rec.reads != 1 || rig.rec.accessCalls != 1 || len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("turn 2: reads=%d access=%d dms=%d, want 1/1/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
	}
	for _, m := range msgs2 {
		if tr, ok := m.(ToolResultMessage); ok {
			t.Fatalf("confirmation produced tool.result: %+v", tr)
		}
	}
	srcs2 := answerSources(msgs2)
	if len(srcs2) != 1 || srcs2[0].State != AnswerSourceVerified || srcs2[0].AnswerKind != AnswerKindInbox {
		t.Fatalf("turn 2 answer.source = %+v", srcs2)
	}
	completes := rig.diag.byStage(TurnDiagStageComplete)
	if len(completes) != 2 || completes[1].ExecutedOp != TurnOpRead {
		t.Fatalf("turn 2 diag = %+v", completes[1])
	}
}

func TestInboxConfirm_DeclineCancelAndUnrelatedClearPending(t *testing.T) {
	cases := []struct {
		name       string
		secondTurn string
	}{
		{name: "decline_no", secondTurn: "no"},
		{name: "decline_no_thanks", secondTurn: "No, thanks."},
		{name: "cancel", secondTurn: "cancel"},
		{name: "cancel_never_mind", secondTurn: "never mind"},
		{name: "unrelated_question", secondTurn: "what time is it"},
		{name: "send_shaped_yes", secondTurn: "yes, send Build a message"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newInboxConfirmRig(t,
				inboxPlan("fc_1", nil),
				func(UtteranceRequest) ProviderPlan {
					return ProviderPlan{
						DirectReply: "It is noon.",
						Direct:      &DirectOutcome{Kind: DirectOutcomeAnswer, Text: "It is noon."},
					}
				},
				func(UtteranceRequest) ProviderPlan {
					return ProviderPlan{}
				},
			)

			// Turn 1: absent input asks confirmation.
			msgs1, _ := rig.turn(t, "")
			if rig.rec.reads != 0 || rig.rec.accessCalls != 0 {
				t.Fatalf("turn 1: reads=%d access=%d", rig.rec.reads, rig.rec.accessCalls)
			}
			if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxConfirmPromptText {
				t.Fatalf("turn 1 captions = %q", caps)
			}

			// Turn 2: decline / cancel / unrelated -> 0 reads, 0 access checks, 0 DMs, clears pending.
			rig.turn(t, tc.secondTurn)
			if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
				t.Fatalf("turn 2 (%q): reads=%d access=%d dms=%d", tc.secondTurn, rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
			}

			// Turn 3: a later "yes" must NOT trigger the expired Inbox read.
			rig.turn(t, "yes")
			if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
				t.Fatalf("turn 3 late yes triggered expired read: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
			}
		})
	}
}

func TestInboxConfirm_TTLExpiryAndCancelMessageClearPending(t *testing.T) {
	t.Run("ttl_expiry", func(t *testing.T) {
		rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))
		rig.turn(t, "")
		if rig.rec.reads != 0 {
			t.Fatalf("turn 1 reads = %d", rig.rec.reads)
		}
		rig.now = rig.now.Add(DefaultPendingInboxConfirmTTL + time.Second)
		rig.turn(t, "yes")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("expired confirmation still read: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
	})

	t.Run("handle_cancel_clears", func(t *testing.T) {
		rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))
		msgs, _ := rig.turn(t, "")
		var gen uint64
		var pbid string
		for _, m := range msgs {
			if ps, ok := m.(PlaybackStartMessage); ok {
				gen, pbid = ps.Generation, ps.PlaybackID
			}
		}
		if err := rig.sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: rig.epoch, Generation: gen, PlaybackID: pbid, Reason: "user_stop",
		}); err != nil {
			t.Fatal(err)
		}
		rig.sess.DrainOutbound()
		rig.turn(t, "yes")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("canceled confirmation still read: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
	})

	t.Run("disconnect_resume_before_yes_clears", func(t *testing.T) {
		rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))
		rig.turn(t, "")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 {
			t.Fatalf("turn 1: reads=%d access=%d", rig.rec.reads, rig.rec.accessCalls)
		}
		rig.sess.Disconnect()
		ready2, err := rig.sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityRecall, CapabilityInboxReadV1, CapabilityDirectAnswers},
		})
		if err != nil {
			t.Fatal(err)
		}
		rig.epoch = ready2.Epoch
		rig.sess.DrainOutbound()
		rig.turn(t, "yes")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("post-disconnect yes triggered read: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
	})

	t.Run("absent_second_turn_speaks_limitation_and_clears", func(t *testing.T) {
		rig := newInboxConfirmRig(t,
			inboxPlan("fc_1", nil),
			inboxPlan("fc_2", nil),
			func(UtteranceRequest) ProviderPlan { return ProviderPlan{} },
		)
		rig.turn(t, "")
		msgs2, frames2 := rig.turn(t, "")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("unverified second turn read Inbox: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		if caps := assistantCaptions(msgs2); len(caps) != 1 || caps[0] != InboxConfirmUnverifiableText {
			t.Fatalf("turn 2 captions = %q, want [%q]", caps, InboxConfirmUnverifiableText)
		}
		if len(frames2) == 0 {
			t.Fatal("expected spoken truthful limitation on turn 2")
		}
		// Pending state was cleared: a later "yes" must not read.
		rig.turn(t, "yes")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("turn 3 late yes triggered read: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
	})
}

func TestInboxConfirm_PreservesExistingPaths(t *testing.T) {
	t.Run("verified_send_shaped_refused_before_read", func(t *testing.T) {
		rig := newInboxConfirmRig(t, inboxPlan("fc_1", nil))
		msgs, _ := rig.turn(t, "Send agent Build a message")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != catalog.CanonicalInboxSendShapedText {
			t.Fatalf("captions = %q, want [%q]", caps, catalog.CanonicalInboxSendShapedText)
		}
		c := rig.diag.byStage(TurnDiagStageComplete)[0]
		if c.InputCategory != TurnInputSendShaped || c.ExecutedOp != TurnOpNone {
			t.Fatalf("diag = %+v", c)
		}
	})

	t.Run("explicit_verified_inbox_proceeds_unchanged", func(t *testing.T) {
		rig := newInboxConfirmRig(t)
		msgs, frames := rig.turn(t, "what's in my scion inbox")
		if rig.rec.reads != 1 || rig.rec.accessCalls != 1 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		if len(frames) == 0 {
			t.Fatal("expected spoken Inbox answer")
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified || srcs[0].AnswerKind != AnswerKindInbox {
			t.Fatalf("answer.source = %+v", srcs)
		}
		c := rig.diag.byStage(TurnDiagStageComplete)[0]
		if c.InputCategory != TurnInputNeutral || c.ExecutedOp != TurnOpRead {
			t.Fatalf("diag = %+v", c)
		}
	})

	t.Run("non_inbox_audio_only_turn_not_blocked", func(t *testing.T) {
		rig := newInboxConfirmRig(t, func(UtteranceRequest) ProviderPlan {
			return ProviderPlan{
				DirectReply: "Which agent did you mean?",
				Direct:      &DirectOutcome{Kind: DirectOutcomeClarification, Text: "Which agent did you mean?"},
			}
		})
		msgs, _ := rig.turn(t, "")
		if rig.rec.reads != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("reads=%d dms=%d", rig.rec.reads, len(rig.disp.SentDMs()))
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != CanonicalClarificationText(nil) {
			t.Fatalf("non-Inbox audio-only turn was blocked: captions=%q", caps)
		}
	})
}

type unverifiedSpeechConfirmProvider struct {
	*scriptedConfirmProvider
	verifiedSpeech bool
}

func (p *unverifiedSpeechConfirmProvider) HasVerifiedSpeechInput() bool {
	return p.verifiedSpeech
}

func newInboxConfirmRigWithConfig(
	t *testing.T,
	verifiedSpeechProvider *bool,
	catalogFacts *catalog.SessionFacts,
	turns ...func(UtteranceRequest) ProviderPlan,
) *inboxConfirmRig {
	t.Helper()
	sim := NewSimProvider()
	sim.RegisterReadRoute("what's in my scion inbox", InboxReadScript())
	sim.RegisterReadRoute("send agent build a message", InboxReadScript())
	scripted := &scriptedConfirmProvider{SimProvider: sim, turns: turns}
	var prov Provider = scripted
	if verifiedSpeechProvider != nil {
		prov = &unverifiedSpeechConfirmProvider{
			scriptedConfirmProvider: scripted,
			verifiedSpeech:          *verifiedSpeechProvider,
		}
	}
	agents := []DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}}
	disp := NewSimDispatcher(agents)
	rig := &inboxConfirmRig{
		prov: scripted,
		disp: disp,
		diag: &turnDiagRecorder{},
		now:  time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_inbox_confirm_refined_d",
		DiagProvider:         "gemini",
		Directory:            agents,
		EnforcePreSendGround: true,
		FeedCorrelation:      true,
		CatalogFacts:         catalogFacts,
		Clock:                func() time.Time { return rig.now },
	})
	sess.SetExtSubprotocol(true)
	rec := &inboxRecaller{facts: seededInbox(t), allow: true}
	sess.SetRecall(rec, true)
	sess.SetReadKinds([]recall.Kind{recall.KindInbox})
	sess.SetRecallTuning(0, time.Hour, 0)
	sess.SetOnTurnDiag(rig.diag.add)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityRecall, CapabilityInboxReadV1, CapabilityDirectAnswers},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	rig.sess = sess
	rig.rec = rec
	rig.epoch = ready.Epoch
	return rig
}

func inboxCatalogFacts(verifiedSpeech bool) *catalog.SessionFacts {
	return &catalog.SessionFacts{
		Revision:                       1,
		Provider:                       "gemini",
		RecallEnabled:                  true,
		InboxReadAvailable:             true,
		EnforcePreSendGround:           true,
		AuthorizedAgentCount:           1,
		CallerCanOpenInbox:             true,
		ProviderSupportsRecall:         true,
		ProviderHasVerifiedSpeechInput: verifiedSpeech,
		ClientSupportsRecall:           true,
	}
}

func TestInboxConfirm_SkipsUnanswerablePromptWithoutVerifiedSpeechInput(t *testing.T) {
	falseVal := false
	modes := []struct {
		name         string
		provVerified *bool
		facts        *catalog.SessionFacts
	}{
		{
			name:         "catalog_ProviderHasVerifiedSpeechInput_false",
			provVerified: nil,
			facts:        inboxCatalogFacts(false),
		},
		{
			name:         "provider_VerifiedSpeechInputReporter_false",
			provVerified: &falseVal,
			facts:        nil,
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("speaks_limitation_once_no_pending_and_stale_yes_no_read", func(t *testing.T) {
				rig := newInboxConfirmRigWithConfig(t, mode.provVerified, mode.facts,
					inboxPlan("fc_1", nil),
					func(UtteranceRequest) ProviderPlan { return ProviderPlan{} },
				)

				// Turn 1: unverified Inbox proposal -> skips prompt, speaks limitation once,
				// leaves pendingInboxConfirm nil, 0 reads, 0 access checks, 0 DMs, executed_op=none.
				msgs1, frames1 := rig.turn(t, "")
				if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("turn 1 side effects: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
				if rig.sess.recall.pendingInboxConfirm != nil {
					t.Fatalf("turn 1 left pendingInboxConfirm set: %+v", rig.sess.recall.pendingInboxConfirm)
				}
				if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxUnverifiedRequestText {
					t.Fatalf("turn 1 captions = %q, want [%q]", caps, InboxUnverifiedRequestText)
				}
				if len(frames1) == 0 {
					t.Fatal("turn 1 expected spoken limitation")
				}
				srcs1 := answerSources(msgs1)
				wantKind := AnswerKindRecall
				if mode.facts != nil && mode.facts.CallerCanOpenInbox {
					wantKind = AnswerKindInbox
				}
				if len(srcs1) != 1 || srcs1[0].State != AnswerSourceAmbiguous || srcs1[0].AnswerKind != wantKind || srcs1[0].Inbox != nil || len(srcs1[0].Sources) != 0 {
					t.Fatalf("turn 1 answer.source = %+v, want state=%q kind=%q", srcs1, AnswerSourceAmbiguous, wantKind)
				}
				if err := srcs1[0].Validate(); err != nil {
					t.Fatalf("turn 1 answer.source invalid: %v", err)
				}
				completes := rig.diag.byStage(TurnDiagStageComplete)
				if len(completes) != 1 || completes[0].InputCategory != TurnInputAbsent || completes[0].ProposedOp != TurnOpRead || completes[0].ExecutedOp != TurnOpNone {
					t.Fatalf("turn 1 diag = %+v", completes)
				}

				// Turn 2: stale trusted "Yes" after limitation must NOT read or send.
				rig.turn(t, "Yes")
				if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("turn 2 stale yes side effects: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
			})

			t.Run("next_unrelated_turn_not_blocked", func(t *testing.T) {
				rig := newInboxConfirmRigWithConfig(t, mode.provVerified, mode.facts,
					inboxPlan("fc_1", nil),
					func(UtteranceRequest) ProviderPlan {
						return ProviderPlan{
							DirectReply: "Which agent did you mean?",
							Direct:      &DirectOutcome{Kind: DirectOutcomeClarification, Text: "Which agent did you mean?"},
						}
					},
				)
				msgs1, _ := rig.turn(t, "")
				if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxUnverifiedRequestText {
					t.Fatalf("turn 1 captions = %q, want [%q]", caps, InboxUnverifiedRequestText)
				}

				msgs2, _ := rig.turn(t, "")
				if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("turn 2 side effects: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
				if caps := assistantCaptions(msgs2); len(caps) != 1 || caps[0] != CanonicalClarificationText(nil) {
					t.Fatalf("turn 2 unrelated turn captions = %q, want [%q]", caps, CanonicalClarificationText(nil))
				}
			})

			t.Run("repeated_audio_only_inbox_proposal_zero_side_effects", func(t *testing.T) {
				rig := newInboxConfirmRigWithConfig(t, mode.provVerified, mode.facts,
					inboxPlan("fc_1", nil),
					inboxPlan("fc_2", nil),
					func(UtteranceRequest) ProviderPlan { return ProviderPlan{} },
				)
				msgs1, _ := rig.turn(t, "")
				msgs2, frames2 := rig.turn(t, "")
				if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("repeated audio-only inbox side effects: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
				if rig.sess.recall.pendingInboxConfirm != nil {
					t.Fatalf("repeated turn left pendingInboxConfirm set: %+v", rig.sess.recall.pendingInboxConfirm)
				}
				if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxUnverifiedRequestText {
					t.Fatalf("turn 1 captions = %q", caps)
				}
				if caps := assistantCaptions(msgs2); len(caps) != 1 || caps[0] != InboxUnverifiedRequestText {
					t.Fatalf("turn 2 captions = %q, want [%q]", caps, InboxUnverifiedRequestText)
				}
				if len(frames2) == 0 {
					t.Fatal("turn 2 expected spoken limitation")
				}
				rig.turn(t, "Yes")
				if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("turn 3 stale yes side effects: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
			})

			t.Run("verified_explicit_inbox_and_send_shaped_preserved", func(t *testing.T) {
				rig := newInboxConfirmRigWithConfig(t, mode.provVerified, mode.facts)
				msgs, frames := rig.turn(t, "what's in my scion inbox")
				if rig.rec.reads != 1 || rig.rec.accessCalls != 1 || len(rig.disp.SentDMs()) != 0 {
					t.Fatalf("explicit inbox: reads=%d access=%d dms=%d, want 1/1/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
				}
				if len(frames) == 0 {
					t.Fatal("expected spoken Inbox answer")
				}
				srcs := answerSources(msgs)
				if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified || srcs[0].AnswerKind != AnswerKindInbox {
					t.Fatalf("explicit inbox answer.source = %+v", srcs)
				}

				rigSend := newInboxConfirmRigWithConfig(t, mode.provVerified, mode.facts, inboxPlan("fc_send", nil))
				msgsSend, _ := rigSend.turn(t, "Send agent Build a message")
				if rigSend.rec.reads != 0 || rigSend.rec.accessCalls != 0 || len(rigSend.disp.SentDMs()) != 0 {
					t.Fatalf("send_shaped: reads=%d access=%d dms=%d, want 0/0/0", rigSend.rec.reads, rigSend.rec.accessCalls, len(rigSend.disp.SentDMs()))
				}
				if caps := assistantCaptions(msgsSend); len(caps) != 1 || caps[0] != catalog.CanonicalInboxSendShapedText {
					t.Fatalf("send_shaped captions = %q, want [%q]", caps, catalog.CanonicalInboxSendShapedText)
				}
			})
		})
	}

	t.Run("catalog_ProviderHasVerifiedSpeechInput_true_retains_confirmation_prompt", func(t *testing.T) {
		rig := newInboxConfirmRigWithConfig(t, nil, inboxCatalogFacts(true), inboxPlan("fc_1", nil))
		msgs1, frames1 := rig.turn(t, "")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("turn 1: reads=%d access=%d dms=%d, want 0/0/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		if rig.sess.recall.pendingInboxConfirm == nil {
			t.Fatal("expected pendingInboxConfirm to be set when ProviderHasVerifiedSpeechInput is true")
		}
		if caps := assistantCaptions(msgs1); len(caps) != 1 || caps[0] != InboxConfirmPromptText {
			t.Fatalf("turn 1 captions = %q, want [%q]", caps, InboxConfirmPromptText)
		}
		if len(frames1) == 0 {
			t.Fatal("expected spoken confirmation prompt")
		}
		rig.turn(t, "Yes")
		if rig.rec.reads != 1 || rig.rec.accessCalls != 1 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("turn 2 confirmed read: reads=%d access=%d dms=%d, want 1/1/0", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
	})
}

func TestInboxConfirm_UnverifiedRequestAnswerKindGatedOnCallerCanOpenInbox(t *testing.T) {
	t.Run("authorized_caller_with_inbox_cap_emits_AnswerKindInbox", func(t *testing.T) {
		facts := inboxCatalogFacts(false)
		facts.CallerCanOpenInbox = true
		rig := newInboxConfirmRigWithConfig(t, nil, facts, inboxPlan("fc_1", nil))

		msgs, _ := rig.turn(t, "")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("unexpected side effects: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceAmbiguous || srcs[0].AnswerKind != AnswerKindInbox || srcs[0].Inbox != nil || len(srcs[0].Sources) != 0 {
			t.Fatalf("answer.source = %+v, want ambiguous/inbox without payload", srcs)
		}
		if err := srcs[0].Validate(); err != nil {
			t.Fatalf("answer.source invalid: %v", err)
		}
	})

	t.Run("unauthorized_caller_emits_AnswerKindRecall", func(t *testing.T) {
		facts := inboxCatalogFacts(false)
		facts.CallerCanOpenInbox = false
		rig := newInboxConfirmRigWithConfig(t, nil, facts, inboxPlan("fc_1", nil))

		msgs, _ := rig.turn(t, "")
		if rig.rec.reads != 0 || rig.rec.accessCalls != 0 || len(rig.disp.SentDMs()) != 0 {
			t.Fatalf("unexpected side effects: reads=%d access=%d dms=%d", rig.rec.reads, rig.rec.accessCalls, len(rig.disp.SentDMs()))
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceAmbiguous || srcs[0].AnswerKind != AnswerKindRecall || srcs[0].Inbox != nil {
			t.Fatalf("answer.source = %+v, want ambiguous/recall", srcs)
		}
	})

	t.Run("legacy_client_without_inbox_read_v1_emits_AnswerKindRecall", func(t *testing.T) {
		facts := inboxCatalogFacts(false)
		facts.CallerCanOpenInbox = true
		prov := &scriptedConfirmProvider{SimProvider: NewSimProvider(), turns: []func(UtteranceRequest) ProviderPlan{inboxPlan("fc_1", nil)}}
		disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}})
		sess := NewSession(prov, disp, SessionConfig{
			SessionID:            "vs_inbox_legacy_cap",
			Directory:            []DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}},
			EnforcePreSendGround: true,
			CatalogFacts:         facts,
		})
		sess.SetExtSubprotocol(true)
		rec := &inboxRecaller{facts: seededInbox(t), allow: true}
		sess.SetRecall(rec, true)
		sess.SetReadKinds([]recall.Kind{recall.KindInbox})
		sess.SetRecallTuning(0, time.Hour, 0)
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityRecall, CapabilityDirectAnswers}, // no CapabilityInboxReadV1
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()

		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u_leg", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_leg", ""); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_leg", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err != nil {
			t.Fatal(err)
		}
		msgs, _ := sess.DrainOutbound()
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable || srcs[0].AnswerKind != AnswerKindRecall || srcs[0].Inbox != nil {
			t.Fatalf("legacy client answer.source = %+v, want unavailable/recall without inbox payload", srcs)
		}
	})

	t.Run("mid_session_catalog_revocation_drops_AnswerKindInbox", func(t *testing.T) {
		facts := inboxCatalogFacts(false)
		facts.CallerCanOpenInbox = true
		rig := newInboxConfirmRigWithConfig(t, nil, facts, inboxPlan("fc_1", nil), inboxPlan("fc_2", nil))

		msgs1, _ := rig.turn(t, "")
		if srcs1 := answerSources(msgs1); len(srcs1) != 1 || srcs1[0].AnswerKind != AnswerKindInbox {
			t.Fatalf("turn 1 answer.source = %+v, want inbox", srcs1)
		}

		rev2 := *facts
		rev2.Revision = 2
		rev2.CallerCanOpenInbox = false
		if !rig.sess.RefreshCatalog(rev2) {
			t.Fatal("RefreshCatalog rev 2 failed")
		}
		rig.sess.DrainOutbound()

		msgs2, _ := rig.turn(t, "")
		if srcs2 := answerSources(msgs2); len(srcs2) != 1 || srcs2[0].State != AnswerSourceAmbiguous || srcs2[0].AnswerKind != AnswerKindRecall {
			t.Fatalf("turn 2 answer.source = %+v, want ambiguous/recall after revocation", srcs2)
		}
	})

	t.Run("generic_ambiguous_recall_and_confirm_prompt_stay_AnswerKindRecall", func(t *testing.T) {
		// Verified-speech confirmation prompt must remain AnswerKindRecall.
		factsVerified := inboxCatalogFacts(true)
		factsVerified.CallerCanOpenInbox = true
		rigConfirm := newInboxConfirmRigWithConfig(t, nil, factsVerified, inboxPlan("fc_1", nil))
		msgsConfirm, _ := rigConfirm.turn(t, "")
		if srcs := answerSources(msgsConfirm); len(srcs) != 1 || srcs[0].State != AnswerSourceAmbiguous || srcs[0].AnswerKind != AnswerKindRecall {
			t.Fatalf("confirm prompt answer.source = %+v, want ambiguous/recall", srcs)
		}

		// Ambiguous "What's waiting for me?" recall mismatch must remain AnswerKindRecall.
		factsAmb := inboxCatalogFacts(false)
		factsAmb.CallerCanOpenInbox = true
		factsAmb.VoiceQueueReadAvailable = true
		rigAmb := newInboxConfirmRigWithConfig(t, nil, factsAmb, inboxPlan("fc_amb", nil))
		msgsAmb, _ := rigAmb.turn(t, "What's waiting for me?")
		if srcs := answerSources(msgsAmb); len(srcs) != 1 || srcs[0].State != AnswerSourceAmbiguous || srcs[0].AnswerKind != AnswerKindRecall {
			t.Fatalf("generic ambiguous recall answer.source = %+v, want ambiguous/recall", srcs)
		}
	})
}
