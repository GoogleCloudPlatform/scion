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

// Private offline red proof for #12717 F1 (overlay only; never committed).
// Assertions encode Design decision 179cc3ed: recap order and implicit recall
// focus are scoped to the current connection epoch; after reconnect play,
// detail and exact need a fresh presentation or an explicit current authorized
// selection; durable cards are preserved; another item is never substituted.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var f1Quotes = map[string]string{
	"A1": "Basil for the window.",
	"A2": "Thyme for the border.",
	"B1": "Mint for the patio.",
	"D":  "Deck stain arrives Friday.",
}

type f1Turn struct {
	captions   []string
	sources    []AnswerSourceMessage
	starts     []PlaybackStartMessage
	frames     int
	errors     []SessionErrorMessage
	newQueries []recall.Query
	focusAfter string
}

func (r f1Turn) String() string {
	var states []string
	for _, s := range r.sources {
		states = append(states, string(s.State))
	}
	var pbs []string
	for _, p := range r.starts {
		pbs = append(pbs, fmt.Sprintf("%s(total=%d ids=%v)", p.Kind, p.TotalFrames, p.MessageIDs))
	}
	var qs []string
	for _, q := range r.newQueries {
		ref := "<nil>"
		if q.SourceRef != nil {
			ref = q.SourceRef.MessageID + "/" + q.SourceRef.AgentID
		}
		qs = append(qs, fmt.Sprintf("{exact=%v ref=%s}", q.Exact, ref))
	}
	return fmt.Sprintf("captions=%q answer_source=%v playback=%v frames_emitted=%d errors=%d queries=%v focus_after=[%s]",
		r.captions, states, pbs, r.frames, len(r.errors), qs, r.focusAfter)
}

func (r f1Turn) boundTo() []string {
	var out []string
	for _, q := range r.newQueries {
		if q.SourceRef != nil {
			out = append(out, q.SourceRef.MessageID)
		}
	}
	return out
}

func (r f1Turn) verified() bool {
	for _, s := range r.sources {
		if s.State == AnswerSourceVerified {
			return true
		}
	}
	return false
}

func (r f1Turn) captionHas(sub string) bool {
	for _, c := range r.captions {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func newF1Env(t *testing.T) *probeEnv {
	t.Helper()
	e := newProbeEnv(t)
	e.rec.revoked = map[string]bool{}
	e.rec.revokedAtCB = map[string]bool{}
	for id, q := range f1Quotes {
		f := e.rec.byMsgID[id]
		f.QuotedText = q
		switch id {
		case "A1":
			f.Speaker, f.AgentID = "Ann", "agent_ann"
		case "A2":
			f.Speaker, f.AgentID = "Cam", "agent_cam"
		case "B1":
			f.Speaker, f.AgentID = "Bob", "agent_bob"
		case "D":
			f.Speaker, f.AgentID = "Dee", "agent_dee"
		}
		e.rec.byMsgID[id] = f
	}
	answer := func(f recall.Facts) (SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return SpokenResponse{Text: fmt.Sprintf("The %s agent said %s", f.Facts[0].Speaker, f.Facts[0].QuotedText), FrameCount: 3}, nil
		}
		return SpokenResponse{Text: "I am not sure which one.", FrameCount: 3}, nil
	}
	e.prov.RegisterReadRoute("tell me more", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
		Answer: answer,
	})
	e.prov.RegisterReadRoute("exactly", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: answer,
	})
	return e
}

func (e *probeEnv) f1Focus() string {
	var ids []string
	for _, f := range e.s.FocusedAnswerSources() {
		ids = append(ids, f.MessageID+"@"+f.AgentID)
	}
	return strings.Join(ids, ",")
}

// f1Drain drains the outbound queue, counting frames and cancelling any
// playback so the next turn starts idle.
func (e *probeEnv) f1Drain(r *f1Turn) {
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			r.frames++
			continue
		}
		switch m := it.Message.(type) {
		case CaptionUpdateMessage:
			if m.Speaker == CaptionSpeakerAssistant && strings.TrimSpace(m.Text) != "" {
				r.captions = append(r.captions, m.Text)
			}
		case AnswerSourceMessage:
			r.sources = append(r.sources, m)
		case SessionErrorMessage:
			r.errors = append(r.errors, m)
		case PlaybackStartMessage:
			r.starts = append(r.starts, m)
			_ = e.s.HandleSessionCancel(SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
				Generation: m.Generation, PlaybackID: m.PlaybackID, Reason: "f1_probe"})
		}
	}
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			r.frames++
		}
	}
}

// f1Say commits one trusted-transcript turn (recall routes).
func (e *probeEnv) f1Say(text string) f1Turn {
	e.t.Helper()
	before := len(e.rec.queries)
	e.n++
	uid := fmt.Sprintf("f1u%d", e.n)
	if err := e.s.HandleInputStart(InputStartMessage{V: ProtocolVersion, Type: TypeInputStart, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(100 + e.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat()}, "req_"+uid, text); err != nil {
		e.t.Fatalf("HandleInputStart: %v", err)
	}
	if err := e.s.HandleInputEnd(context.Background(), InputEndMessage{V: ProtocolVersion, Type: TypeInputEnd, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(100 + e.n), Disposition: InputDispositionCommit, Reason: InputEndRelease}); err != nil {
		e.t.Fatalf("HandleInputEnd: %v", err)
	}
	var r f1Turn
	e.f1Drain(&r)
	r.newQueries = append([]recall.Query(nil), e.rec.queries[before:]...)
	r.focusAfter = e.f1Focus()
	e.t.Logf("turn %q -> %s", text, r)
	return r
}

func (e *probeEnv) f1Reconnect() {
	e.t.Helper()
	e.s.Disconnect()
	e.s.BeginTransportConnect()
	ready, err := e.s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		SessionID:    "vs_probe",
		Visible:      true,
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if ready.Epoch <= e.epoch {
		e.t.Fatalf("epoch did not advance: %d -> %d", e.epoch, ready.Epoch)
	}
	e.epoch = ready.Epoch
	e.s.DrainOutboundOrdered()
	e.t.Logf("reconnected: epoch=%d focus_ledger=[%s] presented=[%s]", e.epoch, e.f1Focus(), e.presentedIDs())
}

func (e *probeEnv) f1Revoke(agent string) {
	e.rec.revoked[agent] = true
	e.s.SetAccessChecker(func(_ context.Context, id string) bool { return !e.rec.revoked[id] })
}

func (e *probeEnv) f1CardAction(action CardActionKind, id string) f1Turn {
	e.t.Helper()
	msg := CardActionMessage{V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch, MessageID: id, Action: action}
	var err error
	if action == CardActionFocus || action == CardActionClearFocus {
		err = e.s.HandleFocusCardAction(context.Background(), msg)
	} else {
		err = e.s.HandleCardAction(context.Background(), msg)
	}
	if err != nil {
		e.t.Fatalf("card action %s %s: %v", action, id, err)
	}
	var r f1Turn
	e.f1Drain(&r)
	r.focusAfter = e.f1Focus()
	e.t.Logf("card.action %s %s -> %s", action, id, r)
	return r
}

// f1WithLiveRecap delivers the 1-item-per-group backlog, confirms foreground
// presentation via recap.presented ACK, and leaves the recap audio playing.
func (e *probeEnv) f1WithLiveRecap() PlaybackStartMessage {
	e.t.Helper()
	if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
		probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
		probeIncoming("A2", "Cam", "agent_cam", "Thyme.", 2),
		probeIncoming("B1", "Bob", "agent_bob", "Mint.", 1),
	}); err != nil {
		e.t.Fatal(err)
	}
	var ps PlaybackStartMessage
	var recapID string
	frames := 0
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			frames++
		}
		switch m := it.Message.(type) {
		case CaptionUpdateMessage:
			if m.RecapID != "" {
				recapID = m.RecapID
			}
		case PlaybackStartMessage:
			if m.Kind == PlaybackKindCatchupRecap {
				ps = m
			}
		}
	}
	if ps.PlaybackID == "" || recapID == "" {
		e.t.Fatalf("recap did not start (pb=%q recapID=%q)", ps.PlaybackID, recapID)
	}
	if err := e.s.HandleRecapPresented(RecapPresentedMessage{
		V: ProtocolVersion, Type: TypeRecapPresented, Epoch: e.epoch,
		RecapID: recapID, PlaybackID: ps.PlaybackID, Generation: ps.Generation,
	}); err != nil {
		e.t.Fatalf("HandleRecapPresented: %v", err)
	}
	e.s.DrainOutboundOrdered()
	e.t.Logf("live recap: playback=%s total_frames=%d frames_emitted=%d ledger=[%s]", ps.PlaybackID, ps.TotalFrames, frames, e.f1Focus())
	return ps
}

func f1NoStaleBinding(t *testing.T, r f1Turn, stale ...string) {
	t.Helper()
	for _, b := range r.boundTo() {
		for _, s := range stale {
			if b == s {
				t.Errorf("RED: turn bound to %s from the prior-epoch focus ledger (want fresh presentation or explicit current selection)", b)
			}
		}
	}
	if r.verified() {
		t.Errorf("RED: verified answer emitted from prior-epoch focus: %s", r)
	}
	for _, id := range stale {
		if r.captionHas(f1Quotes[id]) {
			t.Errorf("RED: caption quotes %s (%q) from prior-epoch focus", id, f1Quotes[id])
		}
	}
	if r.frames > 0 && r.verified() {
		t.Errorf("RED: %d answer frames released from prior-epoch focus", r.frames)
	}
}

// 1. Fresh selection positives (same epoch).
func TestVM12717F1_FreshSelection_RecapDetailExact(t *testing.T) {
	for _, tc := range []struct{ ord, want string }{{"second", "A2"}, {"third", "B1"}} {
		t.Run(tc.want, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			d := e.f1Say("tell me more about the " + tc.ord + " one")
			if got := d.boundTo(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("detail bound %v, want %s", got, tc.want)
			}
			if !d.verified() || !d.captionHas(f1Quotes[tc.want]) || d.frames == 0 || len(d.starts) != 1 {
				t.Fatalf("detail not a verified spoken answer: %s", d)
			}
			x := e.f1Say("what exactly did it say")
			if got := x.boundTo(); len(got) != 1 || got[0] != tc.want || !x.newQueries[0].Exact {
				t.Fatalf("exact bound %v, want exact %s", got, tc.want)
			}
			if !x.verified() || !x.captionHas(f1Quotes[tc.want]) || x.frames == 0 || len(x.starts) != 1 {
				t.Fatalf("exact not a verified spoken quote: %s", x)
			}
			e.noSends()
		})
	}
}

// 2. NC-3: reconnect / stale focus ledger.
func TestVM12717F1_NC3_ReconnectStaleFocus(t *testing.T) {
	t.Run("ledger_cleared_on_hello", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		if got := e.f1Focus(); got != "" {
			t.Errorf("RED: recall focus ledger survived reconnect: [%s]", got)
		}
		if got := e.s.presentedEntriesLockedCopy(); len(got) != 0 {
			t.Errorf("spoken presented list survived reconnect: %v", got)
		}
	})
	for _, mode := range probeModes {
		t.Run("play_"+mode, func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Reconnect()
			cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			t.Logf("play after reconnect: caption=%q played=%q focus=[%s]", cap, played, e.f1Focus())
			if played != "" {
				t.Errorf("RED: 'play the second one' after reconnect played %q from prior-epoch recap order", played)
			}
			if strings.TrimSpace(cap) == "" {
				t.Errorf("no clarification after reconnect")
			}
			e.noSends()
		})
	}
	t.Run("detail", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		r := e.f1Say("tell me more about the second one")
		f1NoStaleBinding(t, r, "A1", "A2", "B1")
		e.noSends()
	})
	t.Run("exact", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		r := e.f1Say("what exactly did the second one say")
		f1NoStaleBinding(t, r, "A1", "A2", "B1")
		e.noSends()
	})
	t.Run("exact_unhinted_after_detail", func(t *testing.T) {
		// recap -> detail of A2 (epoch N) -> reconnect -> "what exactly did it say"
		e := newF1Env(t)
		e.withRecap()
		if d := e.f1Say("tell me more about the second one"); !d.verified() {
			t.Fatalf("setup detail not verified: %s", d)
		}
		e.f1Reconnect()
		r := e.f1Say("what exactly did it say")
		f1NoStaleBinding(t, r, "A2")
		e.noSends()
	})
	t.Run("fresh_list_then_detail_binds_list_order", func(t *testing.T) {
		// recap A1,A2,B1 (epoch N) -> reconnect -> dismiss A1 -> explicit list A2,B1 (epoch N+1)
		// -> "tell me more about the second one" must follow the fresh list (B1), not stale slot 2 (A2).
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		e.f1CardAction(CardActionDismissed, "A1")
		lc, _ := e.turn("transcript", "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
		t.Logf("fresh list caption=%q presented=[%s] focus=[%s]", lc, e.presentedIDs(), e.f1Focus())
		r := e.f1Say("tell me more about the second one")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" {
			t.Errorf("RED: detail after fresh list bound %v, want B1 (fresh list order A2,B1); stale recap order gives A2", got)
		}
		if r.captionHas(f1Quotes["A2"]) {
			t.Errorf("RED: quoted A2 from prior-epoch recap order while user heard B1 second")
		}
		_, played := e.turn("transcript", "play the second one", probeIntent(SpokenPlayOrdinal, 2))
		t.Logf("play the second one after detail -> %q", played)
		e.noSends()
	})
	t.Run("explicit_card_select_after_reconnect_then_exact", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		e.f1CardAction(CardActionSelected, "A2")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "A2" || !r.verified() || !r.captionHas(f1Quotes["A2"]) || r.frames == 0 {
			t.Errorf("explicit current selection should proceed: %s", r)
		}
		e.noSends()
	})
}

// 3. NC-1: full chain + revocation before exact.
func TestVM12717F1_NC1_DetailRevokeExact(t *testing.T) {
	e := newF1Env(t)
	e.withRecap()
	d := e.f1Say("tell me more about the second one")
	if got := d.boundTo(); len(got) != 1 || got[0] != "A2" || !d.verified() {
		t.Fatalf("setup detail: %s", d)
	}
	e.f1Revoke("agent_cam")
	x := e.f1Say("what exactly did it say")
	for _, b := range x.boundTo() {
		if b != "A2" {
			t.Errorf("RED: exact rebound to %s after revoking A2's sender", b)
		}
	}
	if x.verified() || x.captionHas(f1Quotes["A2"]) || x.captionHas(f1Quotes["B1"]) || x.captionHas("Cam") {
		t.Errorf("RED: exact leaked or substituted after revocation: %s", x)
	}
	if !x.captionHas(RecallOriginalUnavailableText) && !x.captionHas(RecallAccessChangedText) {
		t.Errorf("want unavailable/access-changed caption, got %s", x)
	}
	if strings.Contains(x.focusAfter, "agent_cam") {
		t.Errorf("RED: focus retains revoked sender: [%s]", x.focusAfter)
	}
	e.noSends()
}

// 4. NC-4: revocation between recap and detail (recall route).
func TestVM12717F1_NC4_RevokeBetweenRecapAndDetail(t *testing.T) {
	for _, utt := range []string{"tell me more about the second one", "what exactly did the second one say"} {
		t.Run(strings.ReplaceAll(utt, " ", "_"), func(t *testing.T) {
			e := newF1Env(t)
			e.withRecap()
			e.f1Revoke("agent_cam")
			r := e.f1Say(utt)
			for _, b := range r.boundTo() {
				if b != "A2" {
					t.Errorf("RED: bound neighbour %s instead of revoked A2", b)
				}
			}
			if r.verified() || r.captionHas(f1Quotes["A2"]) || r.captionHas(f1Quotes["B1"]) || r.captionHas(f1Quotes["A1"]) {
				t.Errorf("RED: substituted or leaked: %s", r)
			}
			if len(r.captions) == 0 {
				t.Errorf("no clarification")
			}
			if strings.Contains(r.focusAfter, "agent_cam") {
				t.Errorf("RED: focus retains revoked sender: [%s]", r.focusAfter)
			}
			e.noSends()
		})
	}
}

// 5. NC-6: focus prune after mid-recap access loss.
func TestVM12717F1_NC6_MidRecapAccessLossPrunesFocus(t *testing.T) {
	setup := func(t *testing.T) *probeEnv {
		e := newF1Env(t)
		e.f1WithLiveRecap()
		e.f1Revoke("agent_cam")
		e.s.InterruptRecapOnAccessLoss("agent_cam")
		var r f1Turn
		e.f1Drain(&r)
		t.Logf("after InterruptRecapOnAccessLoss: %s ledger=[%s] presented=[%s]", r, e.f1Focus(), e.presentedIDs())
		return e
	}
	t.Run("ledger_pruned", func(t *testing.T) {
		e := setup(t)
		if got := e.f1Focus(); strings.Contains(got, "agent_cam") {
			t.Errorf("RED: focus ledger still holds revoked sender after mid-recap access loss: [%s]", got)
		}
	})
	t.Run("exact_second_no_substitution", func(t *testing.T) {
		e := setup(t)
		r := e.f1Say("what exactly did the second one say")
		for _, b := range r.boundTo() {
			if b != "A2" {
				t.Errorf("RED: second-one exact rebound to %s", b)
			}
		}
		if r.verified() || r.captionHas(f1Quotes["B1"]) || r.captionHas(f1Quotes["A2"]) {
			t.Errorf("RED: substituted or leaked: %s", r)
		}
	})
	t.Run("detail_third_keeps_position_B1", func(t *testing.T) {
		e := setup(t)
		r := e.f1Say("tell me more about the third one")
		if got := r.boundTo(); len(got) != 1 || got[0] != "B1" || !r.verified() {
			t.Errorf("heard position 3 (B1, still authorized) should stay addressable: %s", r)
		}
	})
	for _, mode := range probeModes {
		t.Run("play_second_"+mode, func(t *testing.T) {
			e := setup(t)
			cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			t.Logf("caption=%q played=%q", cap, played)
			if played != "" {
				t.Errorf("RED: played %q for revoked second item", played)
			}
		})
	}
}

// 6. Card focus (Go session seam).
func TestVM12717F1_CardFocus(t *testing.T) {
	t.Run("focus_recap_item_then_exact", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1CardAction(CardActionFocus, "A2")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "A2" || !r.verified() || r.frames == 0 {
			t.Errorf("focus A2 then exact: %s", r)
		}
	})
	t.Run("reconnect_then_focus_then_exact", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Reconnect()
		e.f1CardAction(CardActionFocus, "A2")
		r := e.f1Say("what exactly did it say")
		if got := r.boundTo(); len(got) != 1 || got[0] != "A2" || !r.verified() || r.frames == 0 {
			t.Errorf("explicit current focus should proceed: %s", r)
		}
	})
	t.Run("focus_revoked_recap_item_refused_then_unhinted_exact", func(t *testing.T) {
		e := newF1Env(t)
		e.withRecap()
		e.f1Revoke("agent_ann")
		e.f1Revoke("agent_cam")
		fr := e.f1CardAction(CardActionFocus, "A2")
		if len(fr.errors) == 0 || fr.errors[0].Code != ErrCodeFocusUnavailable {
			t.Errorf("want focus_unavailable, got %s", fr)
		}
		r := e.f1Say("what exactly did it say")
		for _, b := range r.boundTo() {
			if b == "B1" {
				t.Errorf("DECISION-DEPENDENT: refused focus on A2 followed by un-hinted exact quoted the sole surviving recap item B1: %s", r)
			}
		}
	})
}

// 8. Reachable non-recap focus paths surviving reconnect.
func TestVM12717F1_NonRecapFocusSurvivesReconnect(t *testing.T) {
	t.Run("card_selected", func(t *testing.T) {
		e := newF1Env(t)
		e.withAwayArrivals()
		e.f1CardAction(CardActionSelected, "A2")
		e.f1Reconnect()
		r := e.f1Say("what exactly did it say")
		f1NoStaleBinding(t, r, "A2")
	})
	t.Run("card_focus", func(t *testing.T) {
		e := newF1Env(t)
		e.withAwayArrivals()
		e.f1CardAction(CardActionFocus, "A2")
		e.f1Reconnect()
		r := e.f1Say("what exactly did it say")
		f1NoStaleBinding(t, r, "A2")
	})
	t.Run("recall_answer_focus", func(t *testing.T) {
		e := newF1Env(t)
		e.withAwayArrivals()
		e.f1CardAction(CardActionSelected, "B1")
		if d := e.f1Say("tell me more"); !d.verified() {
			t.Fatalf("setup detail: %s", d)
		}
		e.f1Reconnect()
		r := e.f1Say("tell me more")
		f1NoStaleBinding(t, r, "B1")
	})
}

var _ = time.Second
