// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// scriptedSpokenProvider is a fake provider whose per-turn plans are scripted.
// verified models whether the adapter can supply independent final input
// evidence (OpenAI-style true, Gemini audio-only style false).
type scriptedSpokenProvider struct {
	mu       sync.Mutex
	plans    []func() ProviderPlan
	verified bool
	planned  int
	// transcript, when set, maps the requested text to the transcript the
	// provider reports for the synthesized audio (default: faithful).
	transcript func(text string) string
	synth      int
	// synthHook, when set, runs on every synthesis call and may fail it (for
	// example an exhausted budget) or change session state mid-synthesis.
	synthHook func(n int) error
}

func (p *scriptedSpokenProvider) HasVerifiedSpeechInput() bool { return p.verified }

func (p *scriptedSpokenProvider) push(f func() ProviderPlan) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plans = append(p.plans, f)
}

func (p *scriptedSpokenProvider) PlanUtterance(context.Context, UtteranceRequest) (ProviderPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.planned++
	if len(p.plans) == 0 {
		return ProviderPlan{}, nil
	}
	f := p.plans[0]
	p.plans = p.plans[1:]
	return f(), nil
}

func (p *scriptedSpokenProvider) RespondToReceipt(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{Text: "Okay, I sent it.", FrameCount: 2}, nil
}

func (p *scriptedSpokenProvider) SynthesizeSpeechWithTranscript(ctx context.Context, ref string, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, ref, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	if p.transcript != nil {
		return frames, p.transcript(text), nil
	}
	return frames, text, nil
}

func (p *scriptedSpokenProvider) synthCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.synth
}

func (p *scriptedSpokenProvider) SynthesizeSpeech(_ context.Context, _ string, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	p.synth++
	n, hook := p.synth, p.synthHook
	p.mu.Unlock()
	if hook != nil {
		if err := hook(n); err != nil {
			return nil, err
		}
	}
	// Roughly 40ms of speech per character, like real synthesis.
	if n := 2 * len(text); n > frameCount {
		frameCount = n
	}
	if frameCount <= 0 {
		frameCount = 1
	}
	frames := make([][]byte, frameCount)
	for i := range frames {
		frames[i] = make([]byte, format.BytesPerFrame())
	}
	return frames, nil
}

// fakeTripleAuthority is a controllable atomic authority.
type fakeTripleAuthority struct {
	mu    sync.Mutex
	t     spoken.Triple
	err   error
	reads int
	// onRead runs on every read, before the value is returned (races).
	onRead func(n int, a *fakeTripleAuthority)
}

func (a *fakeTripleAuthority) ReadTriple(context.Context, string) (spoken.Triple, error) {
	a.mu.Lock()
	a.reads++
	n := a.reads
	hook := a.onRead
	a.mu.Unlock()
	if hook != nil {
		hook(n, a)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.t, a.err
}

func (a *fakeTripleAuthority) set(t spoken.Triple) {
	a.mu.Lock()
	a.t, a.err = t, nil
	a.mu.Unlock()
}

type spokenHarness struct {
	t     *testing.T
	sess  *Session
	prov  *scriptedSpokenProvider
	disp  *SimDispatcher
	auth  *fakeTripleAuthority
	clk   *draftTestClock
	epoch uint64
	utt   int
}

func newSpokenHarness(t *testing.T, verified bool, mode spoken.Mode) *spokenHarness {
	t.Helper()
	return newSpokenHarnessWith(t, verified, mode, nil)
}

// unknownDispatcher wraps a dispatcher and answers every dispatch with an
// unconfirmed delivery, counting attempts.
type unknownDispatcher struct {
	Dispatcher
	attempts int
}

func (u *unknownDispatcher) Dispatch(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
	u.attempts++
	return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeUnknown, Reason: "delivery unconfirmed"}, nil
}

func newSpokenHarnessWith(t *testing.T, verified bool, mode spoken.Mode, wrap func(Dispatcher) Dispatcher) *spokenHarness {
	t.Helper()
	return newSpokenHarnessCaps(t, verified, mode, wrap, []string{CapabilitySpokenConfirmV1})
}

func newSpokenHarnessCaps(t *testing.T, verified bool, mode spoken.Mode, wrap func(Dispatcher) Dispatcher, caps []string) *spokenHarness {
	t.Helper()
	dir := []DirectoryAgent{
		{AgentID: "scout-atlas", Project: "Atlas", DisplayName: "Scout", Role: "scout", Allowed: true},
		{AgentID: "scout-orbit", Project: "Orbit", DisplayName: "Scout", Role: "scout", Allowed: true},
	}
	disp := NewSimDispatcher(dir)
	prov := &scriptedSpokenProvider{verified: verified}
	auth := &fakeTripleAuthority{t: spoken.Triple{Mode: mode, PrefRev: 3, PolicyRev: 7}}
	clk := newDraftTestClock()
	var d Dispatcher = disp
	if wrap != nil {
		d = wrap(disp)
	}
	sess := NewSession(prov, d, SessionConfig{
		SessionID:     "vs_spoken_0001",
		UserID:        "user-spoken",
		Clock:         clk.Now,
		Directory:     dir,
		SpokenConfirm: &SpokenConfirmConfig{Authority: auth},
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return &spokenHarness{t: t, sess: sess, prov: prov, disp: disp, auth: auth, clk: clk, epoch: ready.Epoch}
}

// spokenSendPlan builds the plan a (possibly adversarial) model would return for a
// spoken send request, with the independent evidence text.
func spokenSendPlan(evidenceText string, verified bool, target, project, body string) func() ProviderPlan {
	return func() ProviderPlan {
		ev := &InputEvidence{Text: evidenceText, Final: verified, Source: "scripted"}
		if !verified {
			ev = &InputEvidence{Unavailable: true, Source: "scripted"}
		}
		return ProviderPlan{
			ToolCall: &ProviderToolCall{TargetHint: target, ProjectHint: project, Body: body, ProviderToolCallID: "call_1"},
			Evidence: ev,
		}
	}
}

func spokenEvidencePlan(text string, final bool) func() ProviderPlan {
	return func() ProviderPlan {
		return ProviderPlan{Evidence: &InputEvidence{Text: text, Final: final, Source: "scripted"}}
	}
}

// turn runs one complete spoken turn from already-active capture: input.start,
// 300ms of capture, input.end(commit). It returns after the turn ran.
func (h *spokenHarness) turn() {
	h.t.Helper()
	h.utt++
	h.turnWith(uint32(h.utt), 300*time.Millisecond)
}

// turnWith runs one spoken turn on an explicit stream number whose capture
// lasts the given duration after input.start.
func (h *spokenHarness) turnWith(streamID uint32, capture time.Duration) {
	h.t.Helper()
	id := "utt_" + string(rune('a'+streamID)) + "_" + string(rune('a'+h.utt))
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: id, StreamID: streamID,
		Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_"+id, ""); err != nil {
		h.t.Fatalf("HandleInputStart: %v", err)
	}
	h.clk.Advance(capture)
	if err := h.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: h.epoch, UtteranceID: id, StreamID: streamID,
		Disposition: InputDispositionCommit, Reason: InputEndStop,
	}); err != nil && !errors.Is(err, ErrUnmatchedInputEnd) {
		h.t.Fatalf("HandleInputEnd: %v", err)
	}
}

// say scripts the provider for the next turn and runs it.
func (h *spokenHarness) say(plan func() ProviderPlan) {
	h.t.Helper()
	h.prov.push(plan)
	h.turn()
}

// sayOn scripts the provider and runs the turn on an explicit stream number.
func (h *spokenHarness) sayOn(streamID uint32, plan func() ProviderPlan) {
	h.t.Helper()
	h.prov.push(plan)
	h.utt++
	h.turnWith(streamID, 300*time.Millisecond)
}

// playOut acks every frame of the active playback in real (fake-clock) time
// and completes it. It returns the spoken caption text.
func (h *spokenHarness) playOut() string {
	h.t.Helper()
	msgs := h.sess.OutboundMessages()
	var start *PlaybackStartMessage
	text := ""
	for i := range msgs {
		switch m := msgs[i].(type) {
		case PlaybackStartMessage:
			mm := m
			start = &mm
		case CaptionUpdateMessage:
			if m.Speaker == CaptionSpeakerAssistant {
				text = m.Text
			}
		}
	}
	if start == nil {
		h.t.Fatalf("no playback started; messages=%v", msgs)
	}
	h.sess.DrainOutbound()
	frameDur := time.Duration(DefaultAudioFormat().FrameDurationMs) * time.Millisecond
	for i := 0; i < start.TotalFrames; i++ {
		h.clk.Advance(frameDur)
		status := PlaybackAckProgress
		if i == start.TotalFrames-1 {
			status = PlaybackAckCompleted
		}
		if err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.epoch, PlaybackID: start.PlaybackID,
			Generation: start.Generation, Seq: int64(i), Status: status,
		}); err != nil {
			h.t.Fatalf("playback ack %d: %v", i, err)
		}
	}
	return text
}

// lastCaption returns the most recent assistant caption text since the last
// drain and clears the outbound queue.
func (h *spokenHarness) lastCaption() string {
	h.t.Helper()
	text := ""
	for _, m := range h.sess.OutboundMessages() {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
			text = c.Text
		}
	}
	h.sess.DrainOutbound()
	return text
}

func (h *spokenHarness) sent() int { return len(h.disp.SentDMs()) }

// afterEchoGuard advances past the default echo tail so fresh capture may qualify.
func (h *spokenHarness) afterEchoGuard() {
	h.clk.Advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
}
