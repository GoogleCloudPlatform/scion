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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type comboSenderRecaller struct {
	now time.Time
}

func (r *comboSenderRecaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	for _, fr := range q.Requests {
		if strings.EqualFold(fr.TargetHint, "maple") {
			return recall.Facts{
				Status:     recall.StatusOK,
				AsOf:       r.now,
				KnownNames: []string{"Birch", "Cedar", "Maple", "orchard"},
				Facts: []recall.Fact{{
					Ref:        "f_maple",
					Kind:       recall.FactReply,
					Speaker:    "Maple",
					Project:    "orchard",
					QuotedText: "Quarterly backup green.",
					Verified:   true,
					MessageID:  "msg-maple-hist",
					AgentID:    "ag-maple",
					RecordedAt: r.now.Add(-30 * time.Minute),
				}},
			}, nil
		}
	}
	return recall.Facts{
		Status:     recall.StatusEmpty,
		AsOf:       r.now,
		KnownNames: []string{"Birch", "Cedar", "Maple", "orchard"},
	}, nil
}

func (r *comboSenderRecaller) CheckAccess(_ context.Context, _ []recall.Fact) (bool, error) {
	return true, nil
}

// comboSenderEnv wires a self-contained offline voiceproto.Session combining:
//   - #13357 Hub recap watchdog (Epoch + StartedAt before pumping)
//   - #13354 R5/R7 (extSubprotocol, autoPlaybackGate, Automatic/UserInitiated,
//     InterruptActiveAutomaticPlayback)
//   - #13354 R4 paired sender fix (summarySources, summaryClarify,
//     deferredGroupedCatchup, Stop-during-clarification, Stop-after-EOF)
type comboSenderEnv struct {
	t           *testing.T
	s           *Session
	sim         *SimProvider
	disp        *SimDispatcher
	gen         *replyrender.FakeGenerator
	now         *time.Time
	autoAllowed *atomic.Bool
	epoch       uint64
	seq         int
}

func newComboSenderEnv(t *testing.T, recapText string) *comboSenderEnv {
	t.Helper()
	now := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	autoAllowed := &atomic.Bool{}
	autoAllowed.Store(true)

	sim := NewSimProvider()
	exactAnswer := func(f recall.Facts) (SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return SpokenResponse{
				Text:       fmt.Sprintf("%s said: %s", f.Facts[0].Speaker, f.Facts[0].QuotedText),
				FrameCount: 3,
			}, nil
		}
		return SpokenResponse{Text: "I am not sure which message you mean.", FrameCount: 3}, nil
	}
	sim.RegisterReadRoute("what did Maple say", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Maple", Limit: 1}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("the deploy checklist one", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Birch", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("Read me the full message from Birch", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Birch", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})

	prov := &r5R2TranscriptProvider{SimProvider: sim}
	disp := NewSimDispatcher(nil)
	s := NewSession(prov, disp, SessionConfig{
		SessionID:          "vs_combo_sender_r4_r5r7",
		UserID:             "u_combo_sender",
		IdleTimeout:        10 * time.Minute,
		Clock:              func() time.Time { return now },
		CreditWindowFrames: 12,
		FeedCorrelation:    true,
	})
	s.SetExtSubprotocol(true)
	s.SetSpokenPlayAllowed(true)
	s.SetRecall(&comboSenderRecaller{now: now}, true)
	s.SetRecallTuning(time.Second, time.Minute, 50)
	s.SetAutoPlaybackGate(func(context.Context) bool {
		return autoAllowed.Load()
	})
	gen := &replyrender.FakeGenerator{
		Provider: "gemini",
		Model:    "synth-model",
		Response: recapText,
	}
	s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{
		Generator:    gen,
		BudgetTokens: 10000,
	}), "u_combo_sender", true)

	s.BeginTransportConnect()
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
		Capabilities: []string{
			CapabilityOfferStatusV1,
			CapabilityCatchupRecapV1,
			CapabilityRecapPresentAckV1,
			CapabilityPlayRetryV1,
			CapabilityReplyRendererV1,
		},
		Visible:    true,
		AudioReady: true,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_ = s.DrainOutboundOrdered()

	return &comboSenderEnv{
		t:           t,
		s:           s,
		sim:         sim,
		disp:        disp,
		gen:         gen,
		now:         &now,
		autoAllowed: autoAllowed,
		epoch:       ready.Epoch,
	}
}

func comboIncoming(id, sender, agentID, project, parentLabel, summary string, createdAt time.Time) IncomingReply {
	return IncomingReply{
		MessageID:          id,
		SourceKey:          "message:" + id,
		ReplyToMessageID:   "parent-" + id,
		Sender:             sender,
		SenderAgentID:      agentID,
		Project:            project,
		ProjectID:          "proj-" + project,
		ParentLabel:        parentLabel,
		Summary:            summary,
		FrameCount:         2,
		ParentVerified:     true,
		SensitivityChecked: true,
		CreatedAt:          createdAt,
	}
}

func (e *comboSenderEnv) startRecap(items []IncomingReply) (PlaybackStartMessage, CaptionUpdateMessage) {
	e.t.Helper()
	if err := e.s.DeliverInitialBacklog(context.Background(), items); err != nil {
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
		e.t.Fatalf("expected catchup_recap start+caption, got ps=%+v cap=%+v", ps, capMsg)
	}
	return ps, capMsg
}

func (e *comboSenderEnv) confirmRecap(ps PlaybackStartMessage, capMsg CaptionUpdateMessage) {
	e.t.Helper()
	if err := e.s.HandleRecapPresented(RecapPresentedMessage{
		V: ProtocolVersion, Type: TypeRecapPresented, Epoch: e.epoch,
		RecapID: capMsg.RecapID, PlaybackID: ps.PlaybackID, Generation: ps.Generation,
	}); err != nil {
		e.t.Fatalf("HandleRecapPresented: %v", err)
	}
	e.ackCompleted(ps)
	_ = e.s.DrainOutboundOrdered()
}

func (e *comboSenderEnv) ackCompleted(ps PlaybackStartMessage) {
	e.t.Helper()
	lastSeq := int64(ps.TotalFrames - 1)
	if lastSeq < 0 {
		lastSeq = 0
	}
	if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation,
		Seq: lastSeq, Status: PlaybackAckCompleted,
	}); err != nil {
		e.t.Fatalf("HandlePlaybackAck(%s): %v", ps.PlaybackID, err)
	}
}

type comboTurnResult struct {
	starts         []PlaybackStartMessage
	cardPlayStarts []PlaybackStartMessage
	captions       []string
}

func (r comboTurnResult) allCaptions() string {
	return strings.Join(r.captions, " | ")
}

func (e *comboSenderEnv) sayAndDrainCardPlay(text string) comboTurnResult {
	e.t.Helper()
	e.seq++
	uid := fmt.Sprintf("u_combo_%d", e.seq)
	streamID := uint32(10 + e.seq)
	if err := e.s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: e.epoch,
		UtteranceID: uid, StreamID: streamID, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+uid, text); err != nil {
		e.t.Fatalf("HandleInputStart(%q): %v", text, err)
	}
	if err := e.s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: e.epoch,
		UtteranceID: uid, StreamID: streamID, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		e.t.Fatalf("HandleInputEnd(%q): %v", text, err)
	}

	var res comboTurnResult
	for _, it := range e.s.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok {
			res.starts = append(res.starts, ps)
		}
		if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.Speaker == CaptionSpeakerAssistant {
			res.captions = append(res.captions, capMsg.Text)
		}
	}

	e.s.RunPendingCardPlay(context.Background(), nil, nil)
	for _, it := range e.s.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok {
			res.cardPlayStarts = append(res.cardPlayStarts, ps)
		}
		if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.Speaker == CaptionSpeakerAssistant {
			res.captions = append(res.captions, capMsg.Text)
		}
	}
	return res
}

func assertUserInitiatedJSON(t *testing.T, ps PlaybackStartMessage, wantPresent bool) {
	t.Helper()
	raw, err := json.Marshal(ps)
	if err != nil {
		t.Fatalf("marshal PlaybackStartMessage: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal PlaybackStartMessage: %v", err)
	}
	val, exists := m["user_initiated"]
	if wantPresent {
		if !exists || val != true {
			t.Fatalf("expected user_initiated=true in %s", string(raw))
		}
	} else {
		if exists {
			t.Fatalf("expected user_initiated omitted in %s", string(raw))
		}
	}
}

func assertZeroPlaybackStartsOrFrames(t *testing.T, items []OutboundItem, label string) {
	t.Helper()
	for _, it := range items {
		if it.Frame != nil {
			t.Fatalf("%s: unexpected audio frame emitted", label)
		}
		if ps, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("%s: unexpected PlaybackStartMessage (%s kind=%s)", label, ps.PlaybackID, ps.Kind)
		}
	}
}

// ============================================================================
// Combo 1: Serialized playback/sender invariants across #13357 + R5/R7 + R4.
// ============================================================================

func TestCombo_SenderR4OverR5R7_SerializedRecapFencesAndWatchdog(t *testing.T) {
	env := newComboSenderEnv(t, "Birch said deploy checklist gates are green, and lint failure in fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		comboIncoming("msg-birch-1", "Birch", "ag-birch", "orchard", "deploy checklist",
			"Deploy checklist gates are green.", time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		comboIncoming("msg-birch-2", "Birch", "ag-birch", "orchard", "lint failure",
			"Lint failure in fixture.", time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		comboIncoming("msg-cedar-1", "Cedar", "ag-cedar", "orchard", "greenhouse",
			"Greenhouse temperature stayed steady overnight.", env.now.Add(-12*time.Minute)),
	}

	ps, capMsg := env.startRecap(items)
	// Single Epoch, Automatic=true, user_initiated omitted on wire, watchdog scope active.
	assertUserInitiatedJSON(t, ps, false)
	if !env.s.HasActiveAutomaticPlayback() {
		t.Fatalf("expected HasActiveAutomaticPlayback=true during automatic recap")
	}
	if !env.s.IsAutomaticPlaybackGeneration(ps.Generation) {
		t.Fatalf("expected IsAutomaticPlaybackGeneration(%d)=true during automatic recap", ps.Generation)
	}
	scope, ok := env.s.ActivePlaybackWatchdogScope()
	if !ok || scope.Epoch != ps.Epoch || scope.PlaybackID != ps.PlaybackID || scope.Generation != ps.Generation {
		t.Fatalf("watchdog scope mismatch: ok=%v scope=%+v ps=%+v", ok, scope, ps)
	}

	// Confirm recap -> automatic playback clears and summarySources binds cleanly.
	env.confirmRecap(ps, capMsg)
	if env.s.HasActiveAutomaticPlayback() {
		t.Fatalf("expected HasActiveAutomaticPlayback=false after recap EOF")
	}

	// Unambiguous named-sender spoken full-original play emits UserInitiated=true
	// and is NOT classified as automatic playback.
	out := env.sayAndDrainCardPlay("Read me the full message from Cedar")
	if len(env.disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(env.disp.SentDMs()))
	}
	if len(out.cardPlayStarts) != 1 || out.cardPlayStarts[0].Kind != PlaybackKindReply {
		t.Fatalf("expected 1 manual reply playback.start for Cedar, got %+v", out.cardPlayStarts)
	}
	assertUserInitiatedJSON(t, out.cardPlayStarts[0], true)
	if env.s.HasActiveAutomaticPlayback() {
		t.Fatalf("spoken manual full-original Play must NOT be classified as automatic playback")
	}
	env.ackCompleted(out.cardPlayStarts[0])
}

// ============================================================================
// Combo 2: Stop during clarification (mid-flight AND post-EOF) with R5/R7 + #13357.
// ============================================================================

func TestCombo_SenderR4OverR5R7_StopDuringClarification_MidFlightAndAfterEOF(t *testing.T) {
	setupClarify := func(t *testing.T) (*comboSenderEnv, PlaybackStartMessage) {
		t.Helper()
		env := newComboSenderEnv(t, "Birch said deploy checklist gates are green, and lint failure in fixture. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			comboIncoming("msg-birch-1", "Birch", "ag-birch", "orchard", "deploy checklist",
				"Deploy checklist gates are green.", time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
			comboIncoming("msg-birch-2", "Birch", "ag-birch", "orchard", "lint failure",
				"Lint failure in fixture.", time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
			comboIncoming("msg-cedar-1", "Cedar", "ag-cedar", "orchard", "greenhouse",
				"Greenhouse temperature stayed steady overnight.", env.now.Add(-12*time.Minute)),
		}
		ps, capMsg := env.startRecap(items)
		env.confirmRecap(ps, capMsg)

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		if len(out.starts) != 1 || out.starts[0].Kind != PlaybackKindClarification {
			t.Fatalf("expected PlaybackKindClarification, got %+v", out.starts)
		}
		return env, out.starts[0]
	}

	enqueueBAndC := func(t *testing.T, env *comboSenderEnv) {
		t.Helper()
		replyB := comboIncoming("msg-birch-B", "Birch", "ag-birch", "orchard", "moisture",
			"Afternoon soil moisture report is ready.", env.now.Add(-1*time.Minute))
		if err := env.s.DeliverDelayedReply(context.Background(), replyB); err != nil {
			t.Fatalf("DeliverDelayedReply(B): %v", err)
		}
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "on_B_arrival_during_clarify")

		env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
		items2 := []IncomingReply{
			comboIncoming("msg-birch-C1", "Birch", "ag-birch", "orchard", "release notes",
				"Release notes approved.", env.now.Add(-2*time.Minute)),
			comboIncoming("msg-cedar-C2", "Cedar", "ag-cedar", "orchard", "packaging",
				"Packaging archive signed.", env.now.Add(-1*time.Minute)),
		}
		if err := env.s.DeliverInitialBacklog(context.Background(), items2); err != nil {
			t.Fatalf("DeliverInitialBacklog(C1/C2): %v", err)
		}
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "on_C1C2_arrival_during_clarify")
	}

	verifyPostStopCleanReset := func(t *testing.T, env *comboSenderEnv) {
		t.Helper()
		// 1. Unrelated turn completes without leaking/restarting B or C1/C2.
		outUnrel := env.sayAndDrainCardPlay("what did Maple say")
		if len(outUnrel.starts) != 1 {
			t.Fatalf("expected 1 receipt start for Maple, got %d", len(outUnrel.starts))
		}
		env.ackCompleted(outUnrel.starts[0])
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "after_unrelated_turn_post_stop")

		// 2. Old clarification choice does NOT play Birch (state reset cleanly).
		outStale := env.sayAndDrainCardPlay("the deploy checklist one")
		if len(outStale.cardPlayStarts) != 0 || strings.Contains(outStale.allCaptions(), "Deploy checklist gates") {
			t.Fatalf("stale choice leaked after Stop: cardPlayStarts=%+v captions=%q", outStale.cardPlayStarts, outStale.allCaptions())
		}
		if len(outStale.starts) == 1 {
			env.ackCompleted(outStale.starts[0])
			_ = env.s.DrainOutboundOrdered()
		}

		// 3. Manual Play of B remains available with UserInitiated=true.
		admitted, err := env.s.AdmitCardAction(CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: env.epoch,
			MessageID: "msg-birch-B", Action: CardActionSelected,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitCardAction(B) after Stop failed: admitted=%v err=%v", admitted, err)
		}
		env.s.RunPendingCardPlay(context.Background(), nil, nil)
		var manualPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				manualPS = ps
			}
		}
		if manualPS.PlaybackID == "" || len(manualPS.MessageIDs) != 1 || manualPS.MessageIDs[0] != "msg-birch-B" {
			t.Fatalf("expected manual Play of B, got %+v", manualPS)
		}
		assertUserInitiatedJSON(t, manualPS, true)
		env.ackCompleted(manualPS)
		_ = env.s.DrainOutboundOrdered()

		// 4. Fresh arrival after Stop plays automatically with user_initiated omitted.
		fresh := comboIncoming("msg-fresh-D", "Cedar", "ag-cedar", "orchard", "fresh",
			"Fresh update after stop.", *env.now)
		if err := env.s.DeliverDelayedReply(context.Background(), fresh); err != nil {
			t.Fatalf("DeliverDelayedReply(fresh): %v", err)
		}
		var freshPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				freshPS = ps
			}
		}
		if freshPS.PlaybackID == "" || len(freshPS.MessageIDs) != 1 || freshPS.MessageIDs[0] != "msg-fresh-D" {
			t.Fatalf("expected automatic Play of fresh arrival D, got %+v", freshPS)
		}
		assertUserInitiatedJSON(t, freshPS, false)
	}

	t.Run("mid_flight_stop_during_clarification_halts_immediately_and_settles_watchdog", func(t *testing.T) {
		env, clarifyPS := setupClarify(t)
		if env.s.HasActiveAutomaticPlayback() {
			t.Fatalf("clarification prompt must NOT be automatic playback")
		}
		enqueueBAndC(t, env)

		scope, settled, err := env.s.HandleSessionCancelWithScope(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
			Generation: clarifyPS.Generation, PlaybackID: clarifyPS.PlaybackID, Reason: "user_stop",
		})
		if err != nil {
			t.Fatalf("HandleSessionCancelWithScope: %v", err)
		}
		if !settled || scope.PlaybackID != clarifyPS.PlaybackID || scope.Generation != clarifyPS.Generation {
			t.Fatalf("expected settled watchdog scope matching clarifyPS, got settled=%v scope=%+v", settled, scope)
		}
		items := env.s.DrainOutboundOrdered()
		var sawCancelled bool
		for _, it := range items {
			if pe, ok := it.Message.(PlaybackEndMessage); ok && pe.PlaybackID == clarifyPS.PlaybackID && pe.Reason == PlaybackEndCancelled {
				sawCancelled = true
			}
			if ps, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("mid-flight Stop must not trigger auto playback.start: %+v", ps)
			}
		}
		if !sawCancelled {
			t.Fatalf("expected PlaybackEndCancelled for clarification playback %s", clarifyPS.PlaybackID)
		}
		if _, active := env.s.ActivePlaybackWatchdogScope(); active {
			t.Fatalf("expected no active watchdog scope after Stop")
		}
		verifyPostStopCleanReset(t, env)
	})

	t.Run("post_eof_stop_during_clarification_empty_playback_id_fences_and_resets_cleanly", func(t *testing.T) {
		env, clarifyPS := setupClarify(t)
		env.ackCompleted(clarifyPS)
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "at_clarify_eof")
		enqueueBAndC(t, env)

		_, settled, err := env.s.HandleSessionCancelWithScope(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
			Generation: clarifyPS.Generation, PlaybackID: "", Reason: "user_stop",
		})
		if err != nil {
			t.Fatalf("HandleSessionCancelWithScope(post-EOF): %v", err)
		}
		if settled {
			t.Fatalf("post-EOF Stop has no active playback to settle")
		}
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "after_post_eof_stop")
		verifyPostStopCleanReset(t, env)
	})
}

// ============================================================================
// Combo 3: Mid-flight mute during automatic recap vs foreground clarification
// and spoken manual Play.
// ============================================================================

func TestCombo_SenderR4OverR5R7_MidFlightMute_AutoRecapVsClarificationAndManualPlay(t *testing.T) {
	t.Run("mid_flight_mute_interrupts_auto_recap_fences_sender_and_recovers_cleanly_on_unmute", func(t *testing.T) {
		env := newComboSenderEnv(t, "Birch said deploy checklist gates are green. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			comboIncoming("msg-birch-m1", "Birch", "ag-birch", "orchard", "deploy checklist",
				"Deploy checklist gates are green.", env.now.Add(-15*time.Minute)),
			comboIncoming("msg-cedar-m1", "Cedar", "ag-cedar", "orchard", "greenhouse",
				"Greenhouse temperature stayed steady overnight.", env.now.Add(-12*time.Minute)),
		}
		ps, _ := env.startRecap(items)
		if !env.s.HasActiveAutomaticPlayback() {
			t.Fatalf("expected active automatic playback before mute")
		}

		// Flip device to muted mid-flight and interrupt automatic playback.
		env.autoAllowed.Store(false)
		if !env.s.InterruptActiveAutomaticPlayback("device_muted") {
			t.Fatalf("expected InterruptActiveAutomaticPlayback to return true for active automatic recap")
		}
		if env.s.HasActiveAutomaticPlayback() {
			t.Fatalf("expected HasActiveAutomaticPlayback=false after mid-flight mute")
		}
		var sawCancelled, sawInterruptedCaption bool
		for _, it := range env.s.DrainOutboundOrdered() {
			if pe, ok := it.Message.(PlaybackEndMessage); ok && pe.PlaybackID == ps.PlaybackID && pe.Reason == PlaybackEndCancelled && pe.Message == "device_muted" {
				sawCancelled = true
			}
			if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusInterrupted {
				sawInterruptedCaption = true
			}
		}
		if !sawCancelled || !sawInterruptedCaption {
			t.Fatalf("expected PlaybackEndCancelled(device_muted) + RecapStatusInterrupted, got cancelled=%v caption=%v", sawCancelled, sawInterruptedCaption)
		}
		if acks := env.s.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 played acks on mid-flight mute, got %d", len(acks))
		}
		if recaps := env.s.DrainReplyRecapAcks(); len(recaps) != 0 {
			t.Fatalf("expected 0 recap acks on mid-flight mute, got %d", len(recaps))
		}

		// Unconfirmed muted recap MUST leave named-sender lookup fenced (0 card plays, 0 dispatches).
		outFenced := env.sayAndDrainCardPlay("Read me the full message from Birch")
		if len(outFenced.cardPlayStarts) != 0 || strings.Contains(outFenced.allCaptions(), "Deploy checklist gates") {
			t.Fatalf("interrupted muted recap must fence named-sender playback: starts=%+v captions=%q", outFenced.cardPlayStarts, outFenced.allCaptions())
		}
		if len(outFenced.starts) == 1 {
			env.ackCompleted(outFenced.starts[0])
			_ = env.s.DrainOutboundOrdered()
		}

		// While muted, fresh delayed reply emits 0 automatic playback starts/frames.
		mutedReply := comboIncoming("msg-muted-B", "Cedar", "ag-cedar", "orchard", "muted",
			"Arrived while muted.", env.now.Add(-1*time.Minute))
		if err := env.s.DeliverDelayedReply(context.Background(), mutedReply); err != nil {
			t.Fatalf("DeliverDelayedReply(while muted): %v", err)
		}
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "while_muted_fresh_reply")

		// Unmute: manual Play of Birch still works (UserInitiated=true) and fresh arrival plays automatically.
		env.autoAllowed.Store(true)
		admitted, err := env.s.AdmitCardAction(CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: env.epoch,
			MessageID: "msg-birch-m1", Action: CardActionSelected,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitCardAction(msg-birch-m1) after unmute failed: admitted=%v err=%v", admitted, err)
		}
		env.s.RunPendingCardPlay(context.Background(), nil, nil)
		var manualPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
				manualPS = m
			}
		}
		if manualPS.PlaybackID == "" || len(manualPS.MessageIDs) != 1 || manualPS.MessageIDs[0] != "msg-birch-m1" {
			t.Fatalf("expected manual Play after unmute, got %+v", manualPS)
		}
		assertUserInitiatedJSON(t, manualPS, true)
		env.ackCompleted(manualPS)
		_ = env.s.DrainOutboundOrdered()

		freshAfterUnmute := comboIncoming("msg-unmuted-C", "Birch", "ag-birch", "orchard", "unmuted",
			"Fresh arrival after unmute.", *env.now)
		if err := env.s.DeliverDelayedReply(context.Background(), freshAfterUnmute); err != nil {
			t.Fatalf("DeliverDelayedReply(after unmute): %v", err)
		}
		var autoPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
				autoPS = m
			}
		}
		if autoPS.PlaybackID == "" || len(autoPS.MessageIDs) != 1 || autoPS.MessageIDs[0] != "msg-unmuted-C" {
			t.Fatalf("expected automatic Play of fresh arrival after unmute, got %+v", autoPS)
		}
		assertUserInitiatedJSON(t, autoPS, false)
	})

	t.Run("mid_flight_mute_preserves_foreground_clarification_and_manual_play_while_blocking_auto_drain", func(t *testing.T) {
		env := newComboSenderEnv(t, "Birch said deploy checklist gates are green, and lint failure in fixture. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			comboIncoming("msg-birch-1", "Birch", "ag-birch", "orchard", "deploy checklist",
				"Deploy checklist gates are green.", time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
			comboIncoming("msg-birch-2", "Birch", "ag-birch", "orchard", "lint failure",
				"Lint failure in fixture.", time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
			comboIncoming("msg-cedar-1", "Cedar", "ag-cedar", "orchard", "greenhouse",
				"Greenhouse temperature stayed steady overnight.", env.now.Add(-12*time.Minute)),
		}
		ps, capMsg := env.startRecap(items)
		env.confirmRecap(ps, capMsg)

		// Open foreground clarification.
		out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
		if len(out1.starts) != 1 || out1.starts[0].Kind != PlaybackKindClarification {
			t.Fatalf("expected PlaybackKindClarification, got %+v", out1.starts)
		}
		// Fresh reply B arrives during clarification -> held.
		replyB := comboIncoming("msg-birch-B", "Birch", "ag-birch", "orchard", "moisture",
			"Afternoon soil moisture report is ready.", env.now.Add(-1*time.Minute))
		if err := env.s.DeliverDelayedReply(context.Background(), replyB); err != nil {
			t.Fatalf("DeliverDelayedReply(B): %v", err)
		}
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "on_B_arrival_during_clarify")

		// Device flips to muted mid-flight during foreground clarification:
		// InterruptActiveAutomaticPlayback MUST return false and NOT corrupt clarification.
		env.autoAllowed.Store(false)
		if env.s.InterruptActiveAutomaticPlayback("device_muted") {
			t.Fatalf("mid-flight mute must NOT interrupt foreground clarification")
		}
		for _, it := range env.s.DrainOutboundOrdered() {
			if pe, ok := it.Message.(PlaybackEndMessage); ok && pe.Reason == PlaybackEndCancelled {
				t.Fatalf("unexpected cancellation of foreground clarification on mute: %+v", pe)
			}
		}

		// Clarification finishes EOF; user picks "the deploy checklist one" while muted ->
		// intentional spoken manual Play MUST still succeed with UserInitiated=true!
		env.ackCompleted(out1.starts[0])
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "at_clarify_eof_while_muted")

		outChoice := env.sayAndDrainCardPlay("the deploy checklist one")
		if len(outChoice.cardPlayStarts) != 1 || outChoice.cardPlayStarts[0].Kind != PlaybackKindReply {
			t.Fatalf("expected spoken manual Play while muted, got %+v captions=%q", outChoice.cardPlayStarts, outChoice.allCaptions())
		}
		choicePS := outChoice.cardPlayStarts[0]
		if len(choicePS.MessageIDs) != 1 || choicePS.MessageIDs[0] != "msg-birch-1" {
			t.Fatalf("expected msg-birch-1, got %+v", choicePS.MessageIDs)
		}
		assertUserInitiatedJSON(t, choicePS, true)

		// InterruptActiveAutomaticPlayback during manual Play MUST also return false.
		if env.s.InterruptActiveAutomaticPlayback("device_muted") {
			t.Fatalf("mid-flight mute must NOT interrupt intentional manual Play")
		}

		// Completing manual Play while STILL muted MUST NOT auto-drain queued reply B!
		env.ackCompleted(choicePS)
		assertZeroPlaybackStartsOrFrames(t, env.s.DrainOutboundOrdered(), "after_manual_play_eof_while_still_muted")
	})
}
