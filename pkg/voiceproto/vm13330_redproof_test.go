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

// Private offline red proof for ptone/scion#13330 (overlay only; never committed).
// Uses only APIs present on the unpatched combined F1/R1 overlay (9502a1b6 +
// a82a6651) so it compiles cleanly on both unpatched (RED) and patched (GREEN).

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

const (
	vm13330CapName      = "recap_present_ack_v1"
	vm13330IncompleteTx = "The catch-up recap didn't finish, so I'm not sure which reply you mean. Which agent's reply would you like?"
)

type vm13330Recaller struct {
	mu      sync.Mutex
	byMsgID map[string]recall.Fact
	byAgent map[string]recall.Fact
	revoked map[string]bool
	queries []recall.Query
}

func (r *vm13330Recaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, q)
	now := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	if q.SourceRef != nil {
		f, ok := r.byMsgID[q.SourceRef.MessageID]
		if !ok || r.revoked[f.AgentID] {
			return recall.Facts{Status: recall.StatusEmpty, AsOf: now}, nil
		}
		return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{f}, AsOf: now, KnownNames: []string{"Ann", "Bob", "Cam", "Dee", "yard"}}, nil
	}
	for _, fr := range q.Requests {
		if fr.TargetHint != "" {
			for _, f := range r.byAgent {
				if strings.EqualFold(f.Speaker, fr.TargetHint) && !r.revoked[f.AgentID] {
					return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{f}, AsOf: now, KnownNames: []string{"Ann", "Bob", "Cam", "Dee", "yard"}}, nil
				}
			}
		}
	}
	return recall.Facts{Status: recall.StatusEmpty, AsOf: now}, nil
}

func (r *vm13330Recaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range facts {
		if r.revoked[f.AgentID] {
			return false, nil
		}
	}
	return true, nil
}

func (r *vm13330Recaller) queryCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queries)
}

func (r *vm13330Recaller) queriesSince(n int) []recall.Query {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n >= len(r.queries) {
		return nil
	}
	out := make([]recall.Query, len(r.queries)-n)
	copy(out, r.queries[n:])
	return out
}

type vm13330TurnOut struct {
	captions   []string
	sources    []AnswerSourceMessage
	starts     []PlaybackStartMessage
	frames     int
	errors     []SessionErrorMessage
	newQueries []recall.Query
}

func (o vm13330TurnOut) hasCaption(sub string) bool {
	for _, c := range o.captions {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func (o vm13330TurnOut) boundIDs() []string {
	var out []string
	for _, q := range o.newQueries {
		if q.SourceRef != nil {
			out = append(out, q.SourceRef.MessageID)
		}
	}
	return out
}

type vm13330Provider struct {
	*SimProvider
}

func (p *vm13330Provider) SynthesizeSpeechWithTranscript(ctx context.Context, utteranceID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, utteranceID, text, format, frameCount)
	return frames, text, err
}

type vm13330Env struct {
	t      *testing.T
	s      *Session
	sim    *SimProvider
	rec    *vm13330Recaller
	epoch  uint64
	turnNo int
	now    time.Time
}

func newVM13330Env(t *testing.T, ext bool, visible bool, caps []string) *vm13330Env {
	t.Helper()
	now := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	sim := NewSimProvider()
	rec := &vm13330Recaller{
		byMsgID: map[string]recall.Fact{
			"A": {Ref: "fA", Kind: recall.FactReply, Speaker: "Ann", Project: "yard", QuotedText: "Basil for the window.", Verified: true, MessageID: "A", AgentID: "agent_ann", RecordedAt: now.Add(-3 * time.Minute)},
			"B": {Ref: "fB", Kind: recall.FactReply, Speaker: "Bob", Project: "yard", QuotedText: "Mint for the patio.", Verified: true, MessageID: "B", AgentID: "agent_bob", RecordedAt: now.Add(-2 * time.Minute)},
			"C": {Ref: "fC", Kind: recall.FactReply, Speaker: "Cam", Project: "yard", QuotedText: "Thyme for the border.", Verified: true, MessageID: "C", AgentID: "agent_cam", RecordedAt: now.Add(-1 * time.Minute)},
			"D": {Ref: "fD", Kind: recall.FactReply, Speaker: "Dee", Project: "yard", QuotedText: "Deck stain arrives Friday.", Verified: true, MessageID: "D", AgentID: "agent_dee", RecordedAt: now},
		},
		byAgent: map[string]recall.Fact{},
		revoked: map[string]bool{},
	}
	rec.byAgent["agent_ann"] = rec.byMsgID["A"]
	rec.byAgent["agent_bob"] = rec.byMsgID["B"]
	rec.byAgent["agent_cam"] = rec.byMsgID["C"]
	rec.byAgent["agent_dee"] = rec.byMsgID["D"]

	answer := func(f recall.Facts) (SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return SpokenResponse{Text: fmt.Sprintf("The %s agent said %s", f.Facts[0].Speaker, f.Facts[0].QuotedText), FrameCount: 3}, nil
		}
		return SpokenResponse{Text: "I am not sure which one.", FrameCount: 3}, nil
	}
	sim.RegisterReadRoute("the second one", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("the first one", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("the third one", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("the last one", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("tell me more", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("what exactly did it say", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}}, Answer: answer})
	sim.RegisterReadRoute("second one from Bob", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Bob", Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("third one from Cam", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Cam", Limit: 1, Exact: true}}}, Answer: answer})
	sim.RegisterReadRoute("what did Bob say", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Bob", Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("what did Dee say", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Dee", Limit: 1}}}, Answer: answer})
	sim.RegisterReadRoute("read Bob's reply verbatim", ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Bob", Limit: 1, Exact: true}}}, Answer: answer})

	approved := "Ann picked basil for the window. Bob picked mint for the patio. Cam picked thyme for the border."
	gen := &replyrender.FakeGenerator{Provider: "sim", Model: "sim", Response: approved}

	s := NewSession(&vm13330Provider{SimProvider: sim}, NewSimDispatcher(nil), SessionConfig{
		SessionID:       "vs_13330",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
		IdleTimeout:     time.Minute,
	})
	s.SetExtSubprotocol(ext)
	s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_13330", true)
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 50)
	s.SetSpokenPlayAllowed(true)
	s.SetAccessChecker(func(_ context.Context, id string) bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return !rec.revoked[id]
	})
	s.BeginTransportConnect()

	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		SessionID:    "vs_13330",
		Visible:      visible,
		AudioReady:   true,
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	s.DrainOutboundOrdered()

	return &vm13330Env{t: t, s: s, sim: sim, rec: rec, epoch: ready.Epoch, now: now}
}

func (e *vm13330Env) backlogABC() []IncomingReply {
	mk := func(id, sender, agent, label, body string, mins int) IncomingReply {
		return IncomingReply{
			MessageID:          id,
			SourceKey:          "message:" + id,
			ReplyToMessageID:   "req_" + id,
			Sender:             sender,
			SenderAgentID:      agent,
			Project:            "yard",
			ProjectID:          "pr_yard",
			Summary:            body,
			FrameCount:         4,
			ParentVerified:     true,
			ParentLabel:        label,
			SensitivityChecked: true,
			CreatedAt:          e.now.Add(-time.Duration(mins) * time.Minute),
		}
	}
	return []IncomingReply{
		mk("A", "Ann", "agent_ann", "window", "Basil.", 3),
		mk("B", "Bob", "agent_bob", "patio", "Mint.", 2),
		mk("C", "Cam", "agent_cam", "border", "Thyme.", 1),
	}
}

func (e *vm13330Env) startRecap() (PlaybackStartMessage, CaptionUpdateMessage) {
	e.t.Helper()
	if err := e.s.DeliverInitialBacklog(context.Background(), e.backlogABC()); err != nil {
		e.t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	var capMsg CaptionUpdateMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
		if m, ok := it.Message.(CaptionUpdateMessage); ok && m.RecapStatus == RecapStatusPlaying {
			capMsg = m
		}
	}
	if ps.PlaybackID == "" || capMsg.RecapID == "" {
		e.t.Fatalf("recap did not start: ps=%+v cap=%+v", ps, capMsg)
	}
	return ps, capMsg
}

func (e *vm13330Env) say(text string) vm13330TurnOut {
	e.t.Helper()
	e.turnNo++
	before := e.rec.queryCount()
	uid := fmt.Sprintf("u13330_%d", e.turnNo)
	if err := e.s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(10 + e.turnNo), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+uid, text); err != nil {
		e.t.Fatalf("HandleInputStart(%q): %v", text, err)
	}
	if err := e.s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(10 + e.turnNo), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		e.t.Fatalf("HandleInputEnd(%q): %v", text, err)
	}
	var out vm13330TurnOut
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			out.frames++
			continue
		}
		switch m := it.Message.(type) {
		case CaptionUpdateMessage:
			out.captions = append(out.captions, m.Text)
		case AnswerSourceMessage:
			out.sources = append(out.sources, m)
		case PlaybackStartMessage:
			out.starts = append(out.starts, m)
		case SessionErrorMessage:
			out.errors = append(out.errors, m)
		}
	}
	out.newQueries = e.rec.queriesSince(before)
	return out
}

func (e *vm13330Env) ackRecapCompleted(ps PlaybackStartMessage) {
	e.t.Helper()
	last := int64(ps.TotalFrames - 1)
	if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation,
		Seq: last, Status: PlaybackAckCompleted,
	}); err != nil {
		e.t.Fatalf("HandlePlaybackAck(completed): %v", err)
	}
	e.s.DrainOutboundOrdered()
}

func TestVM13330_RedProof_HiddenConnectZeroAck(t *testing.T) {
	e := newVM13330Env(t, true, false, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName})
	e.startRecap()

	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("hidden connect 0-ack prematurely bound focus ledger: %+v", got)
	}
	out := e.say("the second one")
	if len(out.newQueries) != 0 {
		t.Fatalf("expected 0 source reads on unconfirmed hidden recap ordinal, got %d (%+v)", len(out.newQueries), out.newQueries)
	}
	if !out.hasCaption(vm13330IncompleteTx) || out.frames == 0 {
		t.Fatalf("expected spoken clarification %q with audio frames; captions=%q frames=%d", vm13330IncompleteTx, out.captions, out.frames)
	}
	if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 reply played credit, got %+v", acks)
	}
}

func TestVM13330_RedProof_VisibleToHiddenZeroAck(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName})
	visFalse := false
	if err := e.s.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch,
		Presence: PresenceBackground, Visible: &visFalse,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}
	e.s.DrainOutboundOrdered()
	e.startRecap()

	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("visible->hidden 0-ack prematurely bound focus ledger: %+v", got)
	}
	out := e.say("the second one")
	if len(out.newQueries) != 0 {
		t.Fatalf("expected 0 source reads, got %d", len(out.newQueries))
	}
	if !out.hasCaption(vm13330IncompleteTx) || out.frames == 0 {
		t.Fatalf("expected spoken clarification; captions=%q frames=%d", out.captions, out.frames)
	}
}

func TestVM13330_RedProof_VisibleStartStoppedAtZeroAck(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName})
	ps, _ := e.startRecap()

	if err := e.s.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
	}); err != nil {
		t.Fatalf("HandleSessionCancel: %v", err)
	}
	e.s.DrainOutboundOrdered()

	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("0-ack stopped recap prematurely bound focus ledger: %+v", got)
	}
	out := e.say("the second one")
	if len(out.newQueries) != 0 {
		t.Fatalf("expected 0 source reads after 0-ack stop, got %d", len(out.newQueries))
	}
	if !out.hasCaption(vm13330IncompleteTx) || out.frames == 0 {
		t.Fatalf("expected spoken clarification after 0-ack stop; captions=%q frames=%d", out.captions, out.frames)
	}
	if acks := e.s.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 reply played credit, got %+v", acks)
	}
}

func TestVM13330_RedProof_RemovedBBeforeCommitPreservesPositions(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1})
	ps, _ := e.startRecap()

	// Mark B dismissed/removed before commit without cancelling the active recap,
	// and also invoke recordFocusedRecapLocked directly (unpatched skips B and
	// shifts C into position 1 = "second").
	e.s.mu.Lock()
	e.s.replies["B"].Dismissed = true
	e.s.recordFocusedRecapLocked([]string{"A", "B", "C"})
	e.s.mu.Unlock()
	e.ackRecapCompleted(ps)

	second := e.say("the second one")
	if len(second.newQueries) != 0 {
		t.Fatalf("removing B shifted C into 'second' (or triggered read): queries=%+v captions=%q", second.newQueries, second.captions)
	}
	if second.hasCaption("Thyme") || second.hasCaption("Mint") {
		t.Fatalf("removing B leaked neighbor or dismissed body on 'second': captions=%q", second.captions)
	}

	third := e.say("the third one")
	if got := third.boundIDs(); len(got) != 1 || got[0] != "C" {
		t.Fatalf("expected 'third' to remain C, got bound=%v captions=%q", got, third.captions)
	}
}

func TestVM13330_RedProof_WireNegotiationAndRecapPresentedDecode(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName})
	// Re-hello on same socket to inspect SessionReadyMessage capabilities directly.
	ready, err := e.s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), SessionID: "vs_13330", Visible: true, AudioReady: true,
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.HasCapability(vm13330CapName) {
		t.Fatalf("expected %s echoed in session.ready.capabilities, got %v", vm13330CapName, ready.Capabilities)
	}

	validJSON := []byte(`{"v":1,"type":"recap.presented","epoch":2,"recap_id":"recap_0001","playback_id":"pb_0001","generation":1}`)
	if _, err := UnmarshalMessage(validJSON); err != nil {
		t.Fatalf("expected valid recap.presented JSON to decode, got %v", err)
	}

	// Client-supplied source IDs MUST be rejected.
	forgedJSON := []byte(`{"v":1,"type":"recap.presented","epoch":2,"recap_id":"recap_0001","playback_id":"pb_0001","generation":1,"message_ids":["A","B","C"]}`)
	if _, err := UnmarshalMessage(forgedJSON); err == nil {
		t.Fatalf("expected client-supplied message_ids on recap.presented to be rejected")
	}
}

func TestVM13330_RedProof_UnconfirmedOrdinalWithSpeakerHint(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, vm13330CapName})
	ps, _ := e.startRecap()

	if err := e.s.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation, Reason: "user_stop",
	}); err != nil {
		t.Fatalf("HandleSessionCancel: %v", err)
	}
	e.s.DrainOutboundOrdered()

	// Ordinal WITH confirmed speaker hint must still clarify aloud with 0 source reads.
	hinted := e.say("what did the second one from Bob say")
	if len(hinted.newQueries) != 0 {
		t.Fatalf("expected 0 source reads for unconfirmed ordinal with speaker hint, got %d (%+v)", len(hinted.newQueries), hinted.newQueries)
	}
	if !hinted.hasCaption(vm13330IncompleteTx) || hinted.frames == 0 {
		t.Fatalf("expected spoken clarification for hinted unconfirmed ordinal; captions=%q frames=%d", hinted.captions, hinted.frames)
	}
	if hinted.hasCaption("Mint") {
		t.Fatalf("leaked B's body on unconfirmed hinted ordinal: %q", hinted.captions)
	}

	// Independent explicit request (no ordinal) MUST still be allowed.
	explicit := e.say("what did Bob say")
	if len(explicit.newQueries) == 0 || !explicit.hasCaption("Mint") {
		t.Fatalf("expected independent explicit request for Bob to succeed; queries=%d captions=%q", len(explicit.newQueries), explicit.captions)
	}
}

func TestVM13330_RedProof_GroupedSameSenderMultiItemClarifiesAtEOF(t *testing.T) {
	e := newVM13330Env(t, true, true, []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1})
	approved := "Ann picked basil for the window and thyme for the border. Bob picked mint for the patio."
	gen := &replyrender.FakeGenerator{Provider: "sim", Model: "sim", Response: approved}
	e.s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_13330", true)

	mk := func(id, sender, agent, label, body string, mins int) IncomingReply {
		return IncomingReply{
			MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id,
			Sender: sender, SenderAgentID: agent, Project: "yard", ProjectID: "pr_yard",
			Summary: body, FrameCount: 4, ParentVerified: true, ParentLabel: label,
			SensitivityChecked: true, CreatedAt: e.now.Add(-time.Duration(mins) * time.Minute),
		}
	}
	if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
		mk("A", "Ann", "agent_ann", "window", "Basil.", 3),
		mk("B", "Bob", "agent_bob", "patio", "Mint.", 2),
		mk("C", "Ann", "agent_ann", "border", "Thyme.", 1),
	}); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
	}
	if ps.PlaybackID == "" {
		t.Fatalf("grouped recap did not start")
	}
	e.ackRecapCompleted(ps)

	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("grouped same-sender multi-item recap bound ordered slots at EOF: %+v", got)
	}
	out := e.say("the second one")
	if len(out.newQueries) != 0 || !out.hasCaption(vm13330IncompleteTx) || out.frames == 0 {
		t.Fatalf("grouped recap at EOF must clarify aloud with 0 reads; queries=%d captions=%q frames=%d", len(out.newQueries), out.captions, out.frames)
	}
}
