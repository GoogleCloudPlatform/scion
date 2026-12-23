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
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// controllableSynthProvider lets card-play unit tests gate, fail, cancel, or
// count SynthesizeSpeech / SynthesizeSpeechWithTranscript calls deterministically.
type controllableSynthProvider struct {
	*SimProvider
	mu           sync.Mutex
	failNext     int
	failErr      error
	holds        map[string]chan struct{} // keyed by refID
	entered      chan string
	canceled     chan string
	synthCalls   atomic.Int32
	transcriptFn func(refID, text string) string
}

func newControllableSynthProvider() *controllableSynthProvider {
	return &controllableSynthProvider{
		SimProvider: NewSimProvider(),
		holds:       make(map[string]chan struct{}),
		entered:     make(chan string, 32),
		canceled:    make(chan string, 32),
		failErr:     errors.New("forced synthesis failure"),
	}
}

func (p *controllableSynthProvider) holdRef(refID string) func() {
	ch := make(chan struct{})
	p.mu.Lock()
	p.holds[refID] = ch
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (p *controllableSynthProvider) setFailNext(n int) {
	p.mu.Lock()
	p.failNext = n
	p.mu.Unlock()
}

func (p *controllableSynthProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.synthCalls.Add(1)
	p.mu.Lock()
	hold := p.holds[refID]
	delete(p.holds, refID)
	p.mu.Unlock()

	select {
	case p.entered <- refID:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			select {
			case p.canceled <- refID:
			default:
			}
			return nil, ctx.Err()
		}
	}

	p.mu.Lock()
	shouldFail := p.failNext > 0
	if shouldFail {
		p.failNext--
	}
	ferr := p.failErr
	p.mu.Unlock()
	if shouldFail {
		return nil, ferr
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, format, frameCount)
}

func (p *controllableSynthProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	p.mu.Lock()
	fn := p.transcriptFn
	p.mu.Unlock()
	if fn != nil {
		return frames, fn(refID, text), nil
	}
	return frames, text, nil
}

func newCardPlaySession(t *testing.T, prov Provider, playRetry bool) (*Session, uint64) {
	t.Helper()
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_cardplay_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	var caps []string
	if playRetry {
		caps = []string{CapabilityPlayRetryV1}
	}
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities:          caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if ready.PlayRetryV1 != playRetry {
		t.Fatalf("ready.PlayRetryV1 = %v, want %v", ready.PlayRetryV1, playRetry)
	}
	sess.DrainOutboundOrdered()
	return sess, ready.Epoch
}

func TestPlayRetryV1_ValidationAndCapabilityNegotiation(t *testing.T) {
	// Valid attempt_id on selected passes.
	valid := CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: 1,
		MessageID: "msg_1", Action: CardActionSelected, AttemptID: "pa-1_ok",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid CardActionMessage rejected: %v", err)
	}

	// Invalid characters rejected.
	for _, bad := range []string{"pa 1", "pa/1", "pa:1", strings.Repeat("a", MaxIdentifierLen+1)} {
		m := valid
		m.AttemptID = bad
		if err := m.Validate(); err == nil {
			t.Errorf("expected Validate error for attempt_id %q", bad)
		}
	}

	// AttemptID on displayed/dismissed rejected.
	for _, act := range []CardActionKind{CardActionDisplayed, CardActionDismissed} {
		m := valid
		m.Action = act
		if err := m.Validate(); err == nil {
			t.Errorf("expected Validate error for attempt_id on action %q", act)
		}
	}

	// AttemptID sent without negotiating play_retry_v1 rejected by AdmitCardAction.
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, false)
	if sess.PlayRetryNegotiated() {
		t.Fatal("PlayRetryNegotiated() = true on legacy session")
	}
	_, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "msg_1", Action: CardActionSelected, AttemptID: "pa-1",
	})
	if err == nil {
		t.Fatal("expected error when attempt_id sent without play_retry_v1")
	}
}

func TestCardPlay_RepeatedFailureThenSuccess_WithAttemptCorrelation(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, true)

	// Initial delivery fails synthesis -> card enters speech_failed.
	prov.setFailNext(2) // cue (1) + reply (1) or reply failure; let's fail initial + 1st retry.
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_fail", Sender: "build-red", Project: "red",
		Summary: "Build finished with warning.", FrameCount: 3,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	sess.DrainOutboundOrdered()
	rec, ok := sess.Reply("m_fail")
	if !ok || rec.PlaybackState != CardPlaybackSpeechFailed || !rec.CardPreserved {
		t.Fatalf("initial reply state = %+v, want speech_failed + CardPreserved", rec)
	}

	// Retry 1 (pa-1): force synthesis failure -> card-scoped session.error + reply.card(speech_failed, attempt_id=pa-1).
	prov.setFailNext(1)
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_fail", Action: CardActionSelected, AttemptID: "pa-1",
	}); err != nil {
		t.Fatalf("HandleCardAction(pa-1): %v", err)
	}
	out1 := sess.DrainOutboundOrdered()
	var gotErr1 *SessionErrorMessage
	var gotCard1 *ReplyCardMessage
	for _, it := range out1 {
		if it.Frame != nil {
			t.Fatalf("unexpected audio frame on failed retry")
		}
		switch m := it.Message.(type) {
		case SessionErrorMessage:
			mc := m
			gotErr1 = &mc
		case ReplyCardMessage:
			mc := m
			gotCard1 = &mc
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback.start %+v on failed retry", m)
		}
	}
	if gotErr1 == nil || gotErr1.Code != ErrCodeSpeechFailed || gotErr1.Stage != ErrorStageSpeechSynthesis || gotErr1.MessageID != "m_fail" || gotErr1.AttemptID != "pa-1" {
		t.Fatalf("retry 1 session.error = %+v, want speech_failed/speech_synthesis/m_fail/pa-1", gotErr1)
	}
	if gotCard1 == nil || gotCard1.PlaybackState != CardPlaybackSpeechFailed || gotCard1.AttemptID != "pa-1" {
		t.Fatalf("retry 1 reply.card = %+v, want speech_failed with attempt_id=pa-1", gotCard1)
	}

	// Retry 2 (pa-2): succeeds -> playback.start(kind=reply, attempt_id=pa-2) + reply.card(playing, attempt_id=pa-2), ZERO cue.
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_fail", Action: CardActionSelected, AttemptID: "pa-2",
	}); err != nil {
		t.Fatalf("HandleCardAction(pa-2): %v", err)
	}
	out2 := sess.DrainOutboundOrdered()
	var gotStart *PlaybackStartMessage
	var gotCard2 *ReplyCardMessage
	for _, it := range out2 {
		if it.Frame != nil {
			continue
		}
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			if m.Kind == PlaybackKindCue {
				t.Fatalf("manual Play must not emit arrival cue")
			}
			mc := m
			gotStart = &mc
		case ReplyCardMessage:
			mc := m
			gotCard2 = &mc
		}
	}
	if gotStart == nil || gotStart.Kind != PlaybackKindReply || gotStart.AttemptID != "pa-2" {
		t.Fatalf("retry 2 playback.start = %+v, want kind=reply attempt_id=pa-2", gotStart)
	}
	if gotCard2 == nil || gotCard2.PlaybackState != CardPlaybackPlaying || gotCard2.AttemptID != "pa-2" {
		t.Fatalf("retry 2 reply.card = %+v, want playing attempt_id=pa-2", gotCard2)
	}
}

func TestCardPlay_VerifyTranscriptPreservedOnRetry(t *testing.T) {
	prov := newControllableSynthProvider()
	prov.transcriptFn = func(_, _ string) string { return "completely wrong words" }
	sess, ep := newCardPlaySession(t, prov, true)

	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_vt", Sender: "build-red", Project: "red",
		Summary: "All 12 unit tests passed.", FrameCount: 3,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	sess.DrainOutboundOrdered()

	// Explicit Play retry with bad transcript: audio withheld, card preserved,
	// emits BOTH session.error(speech_failed, stage=speech_synthesis) AND reply.card(speech_failed, attempt_id=pa-vt).
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_vt", Action: CardActionSelected, AttemptID: "pa-vt",
	}); err != nil {
		t.Fatalf("HandleCardAction: %v", err)
	}
	var gotErr *SessionErrorMessage
	var gotCard *ReplyCardMessage
	for _, it := range sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatalf("unverified audio frame must be withheld")
		}
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			t.Fatalf("unverified playback.start must be withheld: %+v", m)
		case SessionErrorMessage:
			mc := m
			gotErr = &mc
		case ReplyCardMessage:
			mc := m
			gotCard = &mc
		}
	}
	if gotErr == nil || gotErr.Code != ErrCodeSpeechFailed || gotErr.Stage != ErrorStageSpeechSynthesis || gotErr.MessageID != "m_vt" || gotErr.AttemptID != "pa-vt" {
		t.Fatalf("VerifyTranscript retry error = %+v", gotErr)
	}
	if gotCard == nil || gotCard.PlaybackState != CardPlaybackSpeechFailed || gotCard.AttemptID != "pa-vt" {
		t.Fatalf("VerifyTranscript retry card = %+v", gotCard)
	}
}

func TestCardPlay_AdmissionChecks_CaptureAwayIdleUnavailableCompletedDismissed(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, true)

	// Deliver a reply while away so it stays pending (not auto-played).
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("away: %v", err)
	}
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_1", Sender: "build-red", Project: "red", Summary: "Ready.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	sess.DrainOutboundOrdered()

	// 1. Unknown card -> card_play_unavailable.
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_unknown", Action: CardActionSelected, AttemptID: "pa-u",
	}); err == nil {
		t.Fatal("expected error for unknown card")
	}
	assertCardPlayError(t, sess.DrainOutboundOrdered(), ErrCodeInvalidMessage, ErrorStageCardPlayUnavailable, "m_unknown", "pa-u")

	// 2. User away -> card_play_away.
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_1", Action: CardActionSelected, AttemptID: "pa-away",
	}); err == nil {
		t.Fatal("expected error while user is away")
	}
	assertCardPlayError(t, sess.DrainOutboundOrdered(), ErrCodeInvalidMessage, ErrorStageCardPlayAway, "m_1", "pa-away")

	// 3. Active input capture -> card_play_capture_active AND preserves active utterance.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ep,
		UtteranceID: "utt-1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-1", ""); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	sess.DrainOutboundOrdered()
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_1", Action: CardActionSelected, AttemptID: "pa-cap",
	}); err == nil {
		t.Fatal("expected error during active capture")
	}
	assertCardPlayError(t, sess.DrainOutboundOrdered(), ErrCodeInvalidMessage, ErrorStageCardPlayCaptureActive, "m_1", "pa-cap")
	if !sess.HasActiveInput() {
		t.Fatal("active utterance must be preserved when card play is refused")
	}

	// Discard capture -> return to idle open mic (PresenceActive, MicStateOnDevice).
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ep,
		UtteranceID: "utt-1", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep,
		Presence: PresenceActive, MicState: MicStateOnDevice,
	}); err != nil {
		t.Fatalf("active on_device: %v", err)
	}
	sess.DrainOutboundOrdered()

	// 4. Idle open mic -> admitted and plays!
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_1", Action: CardActionSelected, AttemptID: "pa-idle",
	}); err != nil {
		t.Fatalf("expected play allowed during idle open mic: %v", err)
	}
	var pbStart PlaybackStartMessage
	for _, it := range sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			pbStart = m
		}
	}
	if pbStart.PlaybackID == "" || pbStart.AttemptID != "pa-idle" {
		t.Fatalf("expected reply playback.start with attempt_id=pa-idle, got %+v", pbStart)
	}

	// Complete playback -> subsequent select on completed live card is allowed (preserves replay of heard replies).
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
		PlaybackID: pbStart.PlaybackID, Generation: pbStart.Generation,
		Seq: int64(pbStart.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}
	sess.DrainOutboundOrdered()
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_1", Action: CardActionSelected, AttemptID: "pa-replay",
	}); err != nil {
		t.Fatalf("expected replay of completed live card to succeed: %v", err)
	}
	var pbReplay PlaybackStartMessage
	for _, it := range sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			pbReplay = m
		}
	}
	if pbReplay.PlaybackID == "" || pbReplay.AttemptID != "pa-replay" {
		t.Fatalf("expected replay playback.start with attempt_id=pa-replay, got %+v", pbReplay)
	}
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
		PlaybackID: pbReplay.PlaybackID, Generation: pbReplay.Generation,
		Seq: int64(pbReplay.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(replay): %v", err)
	}
	sess.DrainOutboundOrdered()

	// 5. Dismissed card -> card_play_unavailable.
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_2", Sender: "build-red", Project: "red", Summary: "Second.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply m_2: %v", err)
	}
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_2", Action: CardActionDismissed,
	}); err != nil {
		t.Fatalf("dismiss m_2: %v", err)
	}
	sess.DrainOutboundOrdered()
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_2", Action: CardActionSelected, AttemptID: "pa-dis",
	}); err == nil {
		t.Fatal("expected error for dismissed card")
	}
	assertCardPlayError(t, sess.DrainOutboundOrdered(), ErrCodeInvalidMessage, ErrorStageCardPlayUnavailable, "m_2", "pa-dis")
}

func TestCardPlay_DuplicateTapDedup_And_SwitchNoSilentRetry_And_DismissalMidSynth(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, true)

	// Deliver A and B while failing synthesis so both are in speech_failed.
	prov.setFailNext(4)
	for _, id := range []string{"m_A", "m_B"} {
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: id, Sender: "build-red", Project: "red", Summary: "Reply " + id, FrameCount: 2,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply(%s): %v", id, err)
		}
	}
	sess.DrainOutboundOrdered()
	prov.setFailNext(0)
	for len(prov.entered) > 0 {
		<-prov.entered
	}
	callsBefore := prov.synthCalls.Load()

	// 1. Hold m_A synthesis open; admit pa-1 and start worker.
	releaseA := prov.holdRef("m_A")
	admitted, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_A", Action: CardActionSelected, AttemptID: "pa-1",
	})
	if err != nil || !admitted {
		t.Fatalf("AdmitCardAction(pa-1): admitted=%v err=%v", admitted, err)
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		sess.RunPendingCardPlay(context.Background(), nil, nil)
	}()

	select {
	case ref := <-prov.entered:
		if ref != "m_A" {
			t.Fatalf("entered ref = %q, want m_A", ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_A synthesis to start")
	}

	// Duplicate tap on m_A (pa-2) while pa-1 is synthesizing -> card_play_busy, pa-1 NOT canceled.
	admitted2, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_A", Action: CardActionSelected, AttemptID: "pa-2",
	})
	if err != nil || admitted2 {
		t.Fatalf("duplicate tap: admitted=%v err=%v, want false, nil", admitted2, err)
	}
	assertCardPlayError(t, sess.DrainOutboundOrdered(), ErrCodeInvalidMessage, ErrorStageCardPlayBusy, "m_A", "pa-2")

	// 2. Switch to m_B (pa-3) while m_A is synthesizing -> cancels m_A, preserves m_A as speech_failed (no silent retry!), plays m_B.
	admittedB, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_B", Action: CardActionSelected, AttemptID: "pa-3",
	})
	if err != nil || !admittedB {
		t.Fatalf("AdmitCardAction(m_B): admitted=%v err=%v", admittedB, err)
	}
	select {
	case ref := <-prov.canceled:
		if ref != "m_A" {
			t.Fatalf("canceled ref = %q, want m_A", ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_A synthesis cancellation")
	}
	releaseA()
	<-workerDone

	// Only 2 synthesis calls occurred: m_A (canceled) and m_B (played). Zero duplicate for pa-2!
	if got := prov.synthCalls.Load() - callsBefore; got != 2 {
		t.Fatalf("synth calls = %d, want 2 (1 canceled m_A + 1 m_B)", got)
	}
	recA, _ := sess.Reply("m_A")
	if recA.PlaybackState != CardPlaybackSpeechFailed {
		t.Fatalf("superseded m_A state = %q, want %q (must not become queued for silent retry)", recA.PlaybackState, CardPlaybackSpeechFailed)
	}
	var pbB PlaybackStartMessage
	for _, it := range sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			pbB = m
		}
	}
	if pbB.AttemptID != "pa-3" || len(pbB.MessageIDs) != 1 || pbB.MessageIDs[0] != "m_B" {
		t.Fatalf("expected m_B playback.start with attempt_id=pa-3, got %+v", pbB)
	}

	// Complete m_B -> verify m_A is NOT silently retried!
	callsBeforeAck := prov.synthCalls.Load()
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
		PlaybackID: pbB.PlaybackID, Generation: pbB.Generation,
		Seq: int64(pbB.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(m_B): %v", err)
	}
	if prov.synthCalls.Load() != callsBeforeAck {
		t.Fatalf("superseded speech_failed m_A was silently retried after m_B completed!")
	}

	// 3. Dismissal mid-synthesis cancels synth and emits no late card/playback for m_A.
	for len(prov.entered) > 0 {
		<-prov.entered
	}
	releaseA2 := prov.holdRef("m_A")
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_A", Action: CardActionSelected, AttemptID: "pa-4",
	}); err != nil {
		t.Fatalf("AdmitCardAction(pa-4): %v", err)
	}
	workerDone2 := make(chan struct{})
	go func() {
		defer close(workerDone2)
		sess.RunPendingCardPlay(context.Background(), nil, nil)
	}()
	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_A pa-4 synthesis")
	}
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_A", Action: CardActionDismissed,
	}); err != nil {
		t.Fatalf("dismiss m_A: %v", err)
	}
	select {
	case <-prov.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_A dismissal cancellation")
	}
	releaseA2()
	<-workerDone2
	for _, it := range sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatalf("unexpected audio frame after dismissal")
		}
		if m, ok := it.Message.(ReplyCardMessage); ok && m.MessageID == "m_A" {
			t.Fatalf("dismissed card m_A revived: %+v", m)
		}
		if m, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("dismissed card m_A started playback: %+v", m)
		}
	}
}

func TestCardPlay_LegacyPeer_OmitsAllAdditiveFields(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, false)

	// Fail initial delivery so card is in speech_failed.
	prov.setFailNext(2)
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_leg", Sender: "build-red", Project: "red", Summary: "Legacy test.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	sess.DrainOutboundOrdered()

	// Trigger refusal (unknown card), failed retry, and successful retry without play_retry_v1.
	_, _ = sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_missing", Action: CardActionSelected,
	})
	prov.setFailNext(1)
	_ = sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_leg", Action: CardActionSelected,
	})
	_ = sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_leg", Action: CardActionSelected,
	})

	for _, it := range sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			continue
		}
		raw, err := MarshalMessage(it.Message)
		if err != nil {
			t.Fatalf("MarshalMessage: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("Unmarshal raw: %v", err)
		}
		for _, forbidden := range []string{"play_retry_v1", "attempt_id"} {
			if _, exists := obj[forbidden]; exists {
				t.Errorf("legacy %s envelope leaked %q: %s", it.Message.MessageType(), forbidden, string(raw))
			}
		}
		if it.Message.MessageType() == TypeSessionError {
			if _, exists := obj["message_id"]; exists {
				t.Errorf("legacy session.error leaked message_id: %s", string(raw))
			}
			if st, _ := obj["stage"].(string); strings.HasPrefix(st, "card_play_") {
				t.Errorf("legacy session.error leaked card_play stage %q: %s", st, string(raw))
			}
		}
	}
}

func assertCardPlayError(t *testing.T, items []OutboundItem, wantCode ErrorCode, wantStage ErrorStage, wantMsgID, wantAttemptID string) {
	t.Helper()
	for _, it := range items {
		if it.Frame != nil {
			continue
		}
		if e, ok := it.Message.(SessionErrorMessage); ok {
			if e.Code == wantCode && e.Stage == wantStage && e.MessageID == wantMsgID && e.AttemptID == wantAttemptID {
				return
			}
			t.Fatalf("session.error = %+v, want code=%q stage=%q msg=%q attempt=%q", e, wantCode, wantStage, wantMsgID, wantAttemptID)
		}
	}
	t.Fatalf("no session.error found; want code=%q stage=%q msg=%q attempt=%q", wantCode, wantStage, wantMsgID, wantAttemptID)
}

func TestCardPlay_PendingDropEmitsTerminalDiag(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, true)

	// Seed 3 speech_failed cards so none auto-play.
	prov.setFailNext(6)
	for _, id := range []string{"m_1", "m_2", "m_3"} {
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: id, Sender: "build-red", Project: "red", Summary: "Pending drop " + id, FrameCount: 2,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply(%s): %v", id, err)
		}
	}
	sess.DrainOutboundOrdered()
	prov.setFailNext(0)

	var diagMu sync.Mutex
	var events []ReplyDiagEvent
	unreg := sess.SetOnReplyDiag(func(ev ReplyDiagEvent) {
		diagMu.Lock()
		events = append(events, ev)
		diagMu.Unlock()
	})
	defer unreg()

	popTerminals := func(msgID string) []string {
		diagMu.Lock()
		defer diagMu.Unlock()
		var out []string
		for _, ev := range events {
			if ev.ManualPlay && ev.Stage == "reply.play_terminal" && ev.MessageID == msgID {
				out = append(out, ev.Outcome)
			}
		}
		events = nil
		return out
	}

	admit := func(msgID, attemptID string) {
		t.Helper()
		ok, err := sess.AdmitCardAction(CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
			MessageID: msgID, Action: CardActionSelected, AttemptID: attemptID,
		})
		if err != nil || !ok {
			t.Fatalf("AdmitCardAction(%s): ok=%v err=%v", msgID, ok, err)
		}
	}

	// 1. Overwritten by selecting a different card while still pending.
	admit("m_1", "pa-1")
	admit("m_2", "pa-2")
	if got := popTerminals("m_1"); len(got) != 1 || got[0] != "superseded" {
		t.Fatalf("overwrite pending m_1 terminals = %v, want [superseded]", got)
	}

	// 2. Dropped by HandleInputStart while still pending.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ep,
		UtteranceID: "utt-drop", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-drop", ""); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if got := popTerminals("m_2"); len(got) != 1 || got[0] != "superseded" {
		t.Fatalf("input.start pending m_2 terminals = %v, want [superseded]", got)
	}
	_ = sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ep,
		UtteranceID: "utt-drop", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	})

	// 3. Dropped by PresenceAway while still pending.
	admit("m_2", "pa-3")
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("PresenceAway: %v", err)
	}
	if got := popTerminals("m_2"); len(got) != 1 || got[0] != "superseded" {
		t.Fatalf("away pending m_2 terminals = %v, want [superseded]", got)
	}
	_ = sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceActive,
	})

	// 4. Dropped by CardActionDismissed while still pending.
	admit("m_3", "pa-4")
	if _, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep,
		MessageID: "m_3", Action: CardActionDismissed,
	}); err != nil {
		t.Fatalf("dismiss m_3: %v", err)
	}
	if got := popTerminals("m_3"); len(got) != 1 || got[0] != "superseded" {
		t.Fatalf("dismiss pending m_3 terminals = %v, want [superseded]", got)
	}

	// 5. Dropped by Disconnect while still pending.
	admit("m_1", "pa-5")
	sess.Disconnect()
	if got := popTerminals("m_1"); len(got) != 1 || got[0] != "disconnected" {
		t.Fatalf("disconnect pending m_1 terminals = %v, want [disconnected]", got)
	}
}
