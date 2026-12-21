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
	"strings"
	"sync/atomic"
	"testing"
)

type fixedPlanProvider struct {
	planCalls atomic.Int32
	plan      ProviderPlan
	planErr   error
}

func (p *fixedPlanProvider) PlanUtterance(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
	p.planCalls.Add(1)
	return p.plan, p.planErr
}

func (p *fixedPlanProvider) RespondToReceipt(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{Text: "ok", FrameCount: 1}, nil
}

func (p *fixedPlanProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount <= 0 {
		frameCount = 1
	}
	frames := make([][]byte, frameCount)
	for i := range frames {
		frames[i] = make([]byte, format.BytesPerFrame())
	}
	return frames, nil
}

func newNoDispatchTestSession(t *testing.T, prov Provider) (*Session, *SimDispatcher, uint64) {
	t.Helper()
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
	})
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_notool_0001"})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return sess, disp, ready.Epoch
}

func TestSession_CommittedNoToolTurn_EmitsSafeNoDispatchOutcome(t *testing.T) {
	prov := &fixedPlanProvider{plan: ProviderPlan{}}
	sess, disp, epoch := newNoDispatchTestSession(t, prov)

	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: "utt_notool_1",
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_notool_1", "Ask build-red for status"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: "utt_notool_1",
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}

	if got := prov.planCalls.Load(); got != 1 {
		t.Fatalf("PlanUtterance calls = %d, want 1 (zero auto-retry)", got)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatched %d DMs, want 0", len(disp.SentDMs()))
	}
	if len(sess.OutboundFrames()) != 0 {
		t.Fatalf("emitted %d audio frames, want 0", len(sess.OutboundFrames()))
	}

	msgs := sess.OutboundMessages()
	var captions []CaptionUpdateMessage
	for _, m := range msgs {
		switch m := m.(type) {
		case ToolResultMessage:
			t.Fatalf("unexpected tool.result receipt on no-dispatch turn: %+v", m)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error on no-dispatch turn: %+v", m)
		case PlaybackStartMessage, PlaybackEndMessage:
			t.Fatalf("unexpected playback control message on no-dispatch turn: %+v", m)
		case CaptionUpdateMessage:
			captions = append(captions, m)
		}
	}

	if len(captions) != 1 {
		t.Fatalf("expected 1 visible no-dispatch caption.update, got %d (%+v)", len(captions), captions)
	}
	capMsg := captions[0]
	if capMsg.Speaker != CaptionSpeakerAssistant || !capMsg.Final {
		t.Fatalf("expected final assistant caption, got speaker=%q final=%v", capMsg.Speaker, capMsg.Final)
	}
	if capMsg.PlaybackID != "" || capMsg.Generation != 0 {
		t.Fatalf("expected caption without playback binding, got playback_id=%q generation=%d", capMsg.PlaybackID, capMsg.Generation)
	}
	if strings.TrimSpace(capMsg.Text) == "" {
		t.Fatal("expected non-empty safe no-dispatch caption text")
	}
	if strings.Contains(strings.ToLower(capMsg.Text), "sent") {
		t.Fatalf("no-dispatch outcome must not contain 'sent' wording: %q", capMsg.Text)
	}

	var sawTimeline bool
	for _, ev := range sess.Timeline() {
		if ev.Kind == TimelineNoDispatch && ev.Detail == "utt_notool_1" {
			sawTimeline = true
		}
	}
	if !sawTimeline {
		t.Fatalf("expected %q timeline event for utt_notool_1, got %+v", TimelineNoDispatch, sess.Timeline())
	}
}

func TestSession_CommittedDirectClarification_PassesUnmuted(t *testing.T) {
	prov := &fixedPlanProvider{plan: ProviderPlan{DirectReply: "Which build agent should I ask?"}}
	sess, disp, epoch := newNoDispatchTestSession(t, prov)

	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: "utt_clarify_1",
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_clarify_1", "Ask the build agent"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: "utt_clarify_1",
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}

	if len(disp.SentDMs()) != 0 {
		t.Fatalf("clarification turn dispatched %d DMs, want 0", len(disp.SentDMs()))
	}
	if len(sess.OutboundFrames()) == 0 {
		t.Fatal("expected unmuted audio frames for valid clarification question")
	}

	var sawClarification bool
	for _, m := range sess.OutboundMessages() {
		if capMsg, ok := m.(CaptionUpdateMessage); ok && capMsg.Text == "Which build agent should I ask?" {
			sawClarification = true
		}
		if errMsg, ok := m.(SessionErrorMessage); ok {
			t.Fatalf("unexpected session.error on valid clarification: %+v", errMsg)
		}
	}
	if !sawClarification {
		t.Fatal("expected clarification caption to pass unmuted")
	}
}

func TestSession_InputEndDiscard_StaysQuietWithZeroDispatchOrError(t *testing.T) {
	prov := &fixedPlanProvider{plan: ProviderPlan{}}
	sess, disp, epoch := newNoDispatchTestSession(t, prov)

	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: "utt_discard_1",
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_discard_1", "Ask build-red for status"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: "utt_discard_1",
		StreamID:    1,
		Disposition: InputDispositionDiscard,
		Reason:      InputEndCancel,
	}); err != nil {
		t.Fatalf("HandleInputEnd(discard): %v", err)
	}

	if got := prov.planCalls.Load(); got != 0 {
		t.Fatalf("PlanUtterance calls = %d, want 0 on discard", got)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatched %d DMs on discard, want 0", len(disp.SentDMs()))
	}
	if len(sess.OutboundFrames()) != 0 {
		t.Fatalf("emitted %d audio frames on discard, want 0", len(sess.OutboundFrames()))
	}
	if msgs := sess.OutboundMessages(); len(msgs) != 0 {
		t.Fatalf("expected 0 outbound messages on discard, got %+v", msgs)
	}
}
