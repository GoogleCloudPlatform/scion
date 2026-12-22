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

// Package providertest holds the reusable, provider-independent conformance
// suite every voiceproto.Provider adapter must pass. It drives the real Session
// turn queue (AdmitCommit / RunQueuedTurns) over a provider and a gated
// dispatcher, so it checks Hub-visible behaviour: distinct turns, exactly one
// dispatch per committed utterance, and isolation of overlapping turns.
//
// The suite is offline: a factory supplies a provider backed by a fake upstream.
package providertest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

// Turn signatures. Every input frame of a conformance utterance starts with the
// big-endian tag, so a fake upstream can route by the audio it actually
// received, which makes mixed or misattributed audio observable as a wrong
// recipient.
const (
	TagTurn1 uint32 = 0xC0DE0001
	TagTurn2 uint32 = 0xC0DE0002
)

// Target returns the directory agent (target_hint, project_hint) a fake
// upstream must route audio carrying tag to. ok is false for an unknown tag.
func Target(tag uint32) (target, project string, ok bool) {
	switch tag {
	case TagTurn1:
		return "build-red", "red", true
	case TagTurn2:
		return "build-blue", "blue", true
	}
	return "", "", false
}

// TagOf reads the turn signature from the start of received utterance audio.
func TagOf(pcm []byte) (uint32, bool) {
	if len(pcm) < 4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(pcm[:4]), true
}

// Directory is the agent directory shared by the suite's dispatcher; factories
// should give their provider the same directory when it validates targets.
func Directory() []voiceproto.DirectoryAgent {
	return []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Agent (Red)", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", DisplayName: "Build Agent (Blue)", Role: "build", Allowed: true},
	}
}

// Subject is a provider under test.
type Subject struct {
	Provider voiceproto.Provider
	// VerifyTurns, when set, runs at the end of each scenario with the number of
	// PlanUtterance calls the suite made, for adapter-specific wire assertions
	// (for example one activity sequence per committed utterance).
	VerifyTurns func(t *testing.T, planCalls int)
	// ConfigureEvidence, when set, scripts the mock upstream's input-transcription
	// evidence emission for the next utterance (design §6.2).
	ConfigureEvidence func(script EvidenceScript)
	// PromptCapture, when set, records setup/session.update instructions and
	// user parts for prompt-hygiene assertions (design §3.4, §6.2).
	PromptCapture *PromptCapture
}

// Factory builds a fresh Subject per scenario. The provider must route
// utterance audio tagged TagTurn1/TagTurn2 to Target(tag) with a tool call.
type Factory func(t *testing.T) Subject

// UtteranceAudio returns n frames of utterance audio carrying tag. Frame i
// holds the tag then the 1-based index, so any reordering or mixing is visible.
func UtteranceAudio(tag uint32, frames int) []byte {
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	buf := make([]byte, bpf*frames)
	for i := range frames {
		binary.BigEndian.PutUint32(buf[i*bpf:], tag)
		binary.BigEndian.PutUint32(buf[i*bpf+4:], uint32(i+1))
	}
	return buf
}

const utteranceFrames = 6

// ProviderConformance runs the shared scenarios against subjects built by f.
func ProviderConformance(t *testing.T, f Factory) {
	t.Helper()
	t.Run("TwoDistinctTurns", func(t *testing.T) { twoDistinctTurns(t, f) })
	t.Run("OneDispatchPerCommittedUtterance", func(t *testing.T) { oneDispatchPerUtterance(t, f) })
	t.Run("OverlapWhilePlanning", func(t *testing.T) { overlap(t, f, gatePlanning) })
	t.Run("OverlapWhileDispatching", func(t *testing.T) { overlap(t, f, gateDispatch) })
	t.Run("GroundedSendYieldsOneDispatch", func(t *testing.T) { groundedSendYieldsOneDispatch(t, f) })
	t.Run("UnsupportedSendYieldsZeroDispatch", func(t *testing.T) { unsupportedSendYieldsZeroDispatch(t, f) })
}

// planRecorder wraps a provider to record each planning call and optionally
// hold the first one.
type planRecorder struct {
	voiceproto.Provider
	mu         sync.Mutex
	utterances []string
	pcm        [][]byte
	running    int
	maxRunning int
	ctxErrs    []error
	holdFirst  chan struct{} // closed to release; nil = no hold
	entered    chan struct{} // signalled when the first plan call starts
}

func (p *planRecorder) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.mu.Lock()
	p.utterances = append(p.utterances, req.UtteranceID)
	p.pcm = append(p.pcm, append([]byte(nil), req.AudioPCM16...))
	p.running++
	if p.running > p.maxRunning {
		p.maxRunning = p.running
	}
	first := len(p.utterances) == 1
	hold := p.holdFirst
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
	}()

	if first && p.entered != nil {
		close(p.entered)
	}
	if first && hold != nil {
		<-hold
		p.mu.Lock()
		p.ctxErrs = append(p.ctxErrs, ctx.Err())
		p.mu.Unlock()
	}
	return p.Provider.PlanUtterance(ctx, req)
}

func (p *planRecorder) planCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.utterances)
}

// gatedDispatcher wraps a dispatcher and can hold the first Dispatch call.
type gatedDispatcher struct {
	voiceproto.Dispatcher
	mu      sync.Mutex
	calls   int
	hold    chan struct{}
	entered chan struct{}
	ctxErrs []error
}

func (d *gatedDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.calls++
	first := d.calls == 1
	hold := d.hold
	d.mu.Unlock()
	if first && d.entered != nil {
		close(d.entered)
	}
	if first && hold != nil {
		<-hold
		d.mu.Lock()
		d.ctxErrs = append(d.ctxErrs, ctx.Err())
		d.mu.Unlock()
	}
	return d.Dispatcher.Dispatch(ctx, req)
}

type rig struct {
	sess  *voiceproto.Session
	epoch uint64
	rec   *planRecorder
	disp  *voiceproto.SimDispatcher
	gate  *gatedDispatcher
	subj  Subject
}

func newRig(t *testing.T, f Factory) *rig {
	return newRigWithEnforcement(t, f, false)
}

func newRigWithEnforcement(t *testing.T, f Factory, enforce bool) *rig {
	t.Helper()
	subj := f(t)
	rec := &planRecorder{Provider: subj.Provider}
	disp := voiceproto.NewSimDispatcher(Directory())
	gate := &gatedDispatcher{Dispatcher: disp}
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(rec, gate, voiceproto.SessionConfig{
		SessionID:            "vs_conformance",
		Clock:                func() time.Time { return now },
		EnforcePreSendGround: enforce,
		Directory:            Directory(),
	})
	sess.SetAutoTurnsAllowed(true)
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityAutoTurns},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return &rig{sess: sess, epoch: ready.Epoch, rec: rec, disp: disp, gate: gate, subj: subj}
}

func (r *rig) capture(t *testing.T, utt string, stream uint32, tag uint32) {
	t.Helper()
	if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: r.epoch,
		UtteranceID: utt, StreamID: stream, Trigger: voiceproto.TriggerToggle,
		Audio: voiceproto.DefaultAudioFormat(),
	}, "req_"+utt, ""); err != nil {
		t.Fatalf("HandleInputStart(%s): %v", utt, err)
	}
	pcm := UtteranceAudio(tag, utteranceFrames)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := range utteranceFrames {
		if err := r.sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: stream, Epoch: r.epoch, Sequence: uint64(i),
			Payload: pcm[i*bpf : (i+1)*bpf],
		}); err != nil {
			t.Fatalf("HandleInputFrame(%s,%d): %v", utt, i, err)
		}
	}
}

func (r *rig) commit(t *testing.T, utt string, stream uint32) voiceproto.AdmitResult {
	t.Helper()
	res, err := r.sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: r.epoch,
		UtteranceID: utt, StreamID: stream,
		Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
	})
	if err != nil {
		t.Fatalf("AdmitCommit(%s): %v", utt, err)
	}
	return res
}

// drain runs the queue to empty in the calling goroutine.
func (r *rig) drain() {
	r.sess.RunQueuedTurns(context.Background(), nil, nil)
}

func (r *rig) wantAdmitted(t *testing.T, res voiceproto.AdmitResult) {
	t.Helper()
	if res.Outcome != voiceproto.AdmitAdmitted {
		t.Fatalf("AdmitCommit outcome = %q, want %q", res.Outcome, voiceproto.AdmitAdmitted)
	}
}

// assertTurnOutcomes checks the Hub-visible result of the two conformance turns.
func (r *rig) assertTurnOutcomes(t *testing.T, utts []string) {
	t.Helper()
	dms := r.disp.SentDMs()
	if len(dms) != len(utts) {
		t.Fatalf("SentDMs = %d (%+v), want %d", len(dms), dms, len(utts))
	}
	accepted := map[string]bool{}
	for _, m := range r.sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			if msg.Outcome != voiceproto.ToolOutcomeAccepted {
				t.Fatalf("tool.result %q outcome = %q, want accepted", msg.RequestID, msg.Outcome)
			}
			if accepted[msg.RequestID] {
				t.Fatalf("duplicate tool.result for %s", msg.RequestID)
			}
			accepted[msg.RequestID] = true
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", msg)
		}
	}
	for i, u := range utts {
		req := "req_" + u
		if got := r.disp.DispatchCalls(req); got != 1 {
			t.Fatalf("DispatchCalls(%s) = %d, want exactly 1", req, got)
		}
		if !accepted[req] {
			t.Fatalf("no accepted tool.result for %s", req)
		}
		want := []string{"build-red", "build-blue"}[i]
		if dms[i].RequestID != req || dms[i].Recipient != want {
			t.Fatalf("dispatch %d = %+v, want request %s to %s", i, dms[i], req, want)
		}
	}
	if len(accepted) != len(utts) {
		t.Fatalf("tool.result count = %d, want %d", len(accepted), len(utts))
	}
}

func (r *rig) verify(t *testing.T) {
	t.Helper()
	if r.subj.VerifyTurns != nil {
		r.subj.VerifyTurns(t, r.rec.planCalls())
	}
}

func (r *rig) assertPlanPCM(t *testing.T, utts []string, tags []uint32) {
	t.Helper()
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	if len(r.rec.utterances) != len(utts) {
		t.Fatalf("plans = %v, want %v", r.rec.utterances, utts)
	}
	for i, u := range utts {
		if r.rec.utterances[i] != u {
			t.Fatalf("plan order = %v, want %v", r.rec.utterances, utts)
		}
		if want := UtteranceAudio(tags[i], utteranceFrames); !bytes.Equal(r.rec.pcm[i], want) {
			t.Fatalf("plan %s received PCM that is not exactly its own utterance (len %d, want %d)", u, len(r.rec.pcm[i]), len(want))
		}
	}
	if r.rec.maxRunning > 1 {
		t.Fatalf("planning overlapped: %d concurrent PlanUtterance calls", r.rec.maxRunning)
	}
}

func twoDistinctTurns(t *testing.T, f Factory) {
	r := newRig(t, f)
	r.capture(t, "u1", 1, TagTurn1)
	r.wantAdmitted(t, r.commit(t, "u1", 1))
	r.drain()
	r.capture(t, "u2", 2, TagTurn2)
	r.wantAdmitted(t, r.commit(t, "u2", 2))
	r.drain()

	r.assertPlanPCM(t, []string{"u1", "u2"}, []uint32{TagTurn1, TagTurn2})
	r.assertTurnOutcomes(t, []string{"u1", "u2"})
	r.verify(t)
}

func oneDispatchPerUtterance(t *testing.T, f Factory) {
	r := newRig(t, f)
	r.capture(t, "u1", 1, TagTurn1)
	r.wantAdmitted(t, r.commit(t, "u1", 1))
	// A repeated end for the same utterance must not queue a second turn.
	if res := r.commit(t, "u1", 1); res.Outcome != voiceproto.AdmitDuplicateIgnored {
		t.Fatalf("duplicate input.end outcome = %q, want %q", res.Outcome, voiceproto.AdmitDuplicateIgnored)
	}
	if n := r.sess.QueuedTurnCount(); n != 1 {
		t.Fatalf("queued turns = %d, want 1", n)
	}
	r.drain()
	if res := r.commit(t, "u1", 1); res.Outcome != voiceproto.AdmitDuplicateIgnored {
		t.Fatalf("late duplicate input.end outcome = %q, want %q", res.Outcome, voiceproto.AdmitDuplicateIgnored)
	}
	r.drain()

	if got := r.rec.planCalls(); got != 1 {
		t.Fatalf("PlanUtterance calls = %d, want 1", got)
	}
	dms := r.disp.SentDMs()
	if len(dms) != 1 || r.disp.DispatchCalls("req_u1") != 1 {
		t.Fatalf("SentDMs=%+v DispatchCalls=%d, want exactly one", dms, r.disp.DispatchCalls("req_u1"))
	}
	r.verify(t)
}

type overlapGate int

const (
	gatePlanning overlapGate = iota
	gateDispatch
)

// overlap holds turn 1 in planning or dispatch, commits turn 2 meanwhile, then
// releases and checks neither turn was cancelled, mixed, or dispatched twice.
func overlap(t *testing.T, f Factory, where overlapGate) {
	r := newRig(t, f)
	release := make(chan struct{})
	entered := make(chan struct{})
	switch where {
	case gatePlanning:
		r.rec.holdFirst, r.rec.entered = release, entered
	case gateDispatch:
		r.gate.hold, r.gate.entered = release, entered
	}

	r.capture(t, "u1", 1, TagTurn1)
	r.wantAdmitted(t, r.commit(t, "u1", 1))
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.drain()
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("turn 1 never reached the gated stage")
	}

	// Turn 2 arrives while turn 1 is in flight.
	r.capture(t, "u2", 2, TagTurn2)
	r.wantAdmitted(t, r.commit(t, "u2", 2))
	if n := r.sess.QueuedTurnCount(); n != 1 {
		t.Fatalf("queued turns while turn 1 in flight = %d, want 1", n)
	}
	if got := r.rec.planCalls(); got != 1 {
		t.Fatalf("turn 2 started planning while turn 1 was in flight (plans=%d)", got)
	}
	if got := r.disp.DispatchCalls("req_u2"); got != 0 {
		t.Fatalf("turn 2 dispatched while turn 1 was in flight")
	}

	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("queue did not drain after release")
	}

	r.rec.mu.Lock()
	planErrs := append([]error(nil), r.rec.ctxErrs...)
	r.rec.mu.Unlock()
	r.gate.mu.Lock()
	dispErrs := append([]error(nil), r.gate.ctxErrs...)
	r.gate.mu.Unlock()
	for _, err := range append(planErrs, dispErrs...) {
		if err != nil {
			t.Fatalf("turn 1 context cancelled by overlapping turn 2: %v", err)
		}
	}
	if len(planErrs)+len(dispErrs) != 1 {
		t.Fatalf("gate observed %d releases, want exactly 1", len(planErrs)+len(dispErrs))
	}
	if n := r.sess.QueuedTurnCount(); n != 0 || r.sess.QueuedTurnBytes() != 0 {
		t.Fatalf("queue not empty after drain: count=%d bytes=%d", n, r.sess.QueuedTurnBytes())
	}
	r.assertPlanPCM(t, []string{"u1", "u2"}, []uint32{TagTurn1, TagTurn2})
	r.assertTurnOutcomes(t, []string{"u1", "u2"})
	r.verify(t)
}

func groundedSendYieldsOneDispatch(t *testing.T, f Factory) {
	r := newRig(t, f)
	if r.subj.ConfigureEvidence != nil {
		r.subj.ConfigureEvidence(EvidenceScript{
			Text: "Tell build-red in red routed from audio",
			Mode: EvidenceBeforeTool,
		})
	}
	r.capture(t, "u_grounded", 1, TagTurn1)
	r.wantAdmitted(t, r.commit(t, "u_grounded", 1))
	r.drain()

	if got := r.disp.DispatchCalls("req_u_grounded"); got != 1 {
		t.Fatalf("DispatchCalls(req_u_grounded) = %d, want 1", got)
	}
	dms := r.disp.SentDMs()
	if len(dms) != 1 || dms[0].Recipient != "build-red" {
		t.Fatalf("SentDMs = %+v, want 1 DM to build-red", dms)
	}
	if r.subj.PromptCapture != nil {
		r.subj.PromptCapture.AssertPromptHygiene(t, "build-blue")
	}
	r.verify(t)
}

func unsupportedSendYieldsZeroDispatch(t *testing.T, f Factory) {
	r := newRigWithEnforcement(t, f, true)
	if r.subj.ConfigureEvidence != nil {
		r.subj.ConfigureEvidence(EvidenceScript{
			Text: "what a nice day",
			Mode: EvidenceBeforeTool,
		})
	}
	r.capture(t, "u_unsupported", 1, TagTurn1)
	r.wantAdmitted(t, r.commit(t, "u_unsupported", 1))
	r.drain()

	if r.subj.PromptCapture != nil {
		r.subj.PromptCapture.AssertPromptHygiene(t, "build-red")
	}
	if got := r.disp.DispatchCalls("req_u_unsupported"); got != 0 || len(r.disp.SentDMs()) != 0 {
		t.Fatalf("unsupported speech dispatched (calls=%d dms=%d), want 0", got, len(r.disp.SentDMs()))
	}
	for _, m := range r.sess.OutboundMessages() {
		raw, _ := json.Marshal(m)
		if strings.Contains(strings.ToLower(string(raw)), "build-red") {
			t.Fatalf("outbound frame leaked model-only recipient name: %s", string(raw))
		}
	}

	// Verify that on the same enforced session, an explicit ui_gesture origin
	// with a resolved pinned destination produces exactly 1 supported dispatch.
	res, err := r.disp.ResolveTarget(context.Background(), voiceproto.ResolveTargetRequest{
		TargetHint:  "build-red",
		ProjectHint: "red",
	})
	if err != nil || res.Target == nil {
		t.Fatalf("ResolveTarget(build-red): res=%+v err=%v", res, err)
	}
	out, err := r.sess.GuardedSend(context.Background(), voiceproto.SendInput{
		Origin:            ground.OriginUIGesture,
		TurnEpoch:         r.epoch,
		RequestID:         "req_ui_supported",
		ActionID:          "act_ui_supported",
		Call:              ground.ProposedCall{TargetHint: "build-red", ProjectHint: "red", Body: "Any update?"},
		PinnedAgentID:     res.Target.AgentID,
		PinnedFingerprint: res.Target.Fingerprint,
	})
	if err != nil {
		t.Fatalf("GuardedSend(ui_gesture): %v", err)
	}
	if out.Kind != voiceproto.SendOutcomeDispatched || len(r.disp.SentDMs()) != 1 {
		t.Fatalf("ui_gesture outcome=%+v sentDMs=%d, want 1 dispatch", out, len(r.disp.SentDMs()))
	}
}
