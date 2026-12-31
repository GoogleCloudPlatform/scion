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
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Cross-feature checks: the grouped-recap focus ledger versus the
// spoken play-pending presented list. Offline, scripted only.

// intentProvider emulates a model-planned play_pending_reply call with verified
// input transcription when nextIntent is set; otherwise it defers to the
// scripted provider.
type intentProvider struct {
	*fakeRecapProvider
	nextIntent   *SpokenPlayIntent
	nextEvidence string
}

func (p *intentProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	if p.nextIntent != nil {
		in := *p.nextIntent
		evText := p.nextEvidence
		p.nextIntent = nil
		p.nextEvidence = ""
		plan := ProviderPlan{PendingReplyCall: &PendingReplyCall{ProviderToolCallID: "c1", Intent: in}}
		if evText != "" {
			plan.Evidence = &InputEvidence{Source: "input_transcription", Text: evText, Final: true}
		}
		return plan, nil
	}
	return p.fakeRecapProvider.PlanUtterance(ctx, req)
}

type probeEnv struct {
	t     *testing.T
	s     *Session
	prov  *intentProvider
	disp  *SimDispatcher
	rec   *s5TestRecaller
	epoch uint64
	n     int
}

func probeIncoming(id, sender, agent, body string, minsAgo int) IncomingReply {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	return IncomingReply{MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id, Sender: sender, SenderAgentID: agent, Project: "yard",
		ProjectID: "proj_yard", Summary: body, ParentVerified: true, ParentLabel: map[string]string{"A1": "window", "B1": "patio", "A2": "border", "D": "deck"}[id], SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(minsAgo) * time.Minute)}
}

func newProbeEnv(t *testing.T) *probeEnv {
	t.Helper()
	prov := &intentProvider{fakeRecapProvider: newFakeRecapProvider("Ann picked basil for the window. Cam picked thyme for the border. Bob picked mint for the patio.")}
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{byMsgID: map[string]recall.Fact{}}
	for _, spec := range []struct{ id, ag, sp string }{
		{"A1", "agent_ann", "Ann"},
		{"A2", "agent_cam", "Cam"},
		{"B1", "agent_bob", "Bob"},
		{"D", "agent_dee", "Dee"},
	} {
		rec.byMsgID[spec.id] = recall.Fact{Ref: "f-" + spec.id, Kind: recall.FactReply, Speaker: spec.sp, Project: "yard", QuotedText: "text " + spec.id,
			Verified: true, MessageID: spec.id, AgentID: spec.ag, RecordedAt: time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)}
	}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	s := NewSession(prov, disp, SessionConfig{SessionID: "vs_probe", IdleTimeout: time.Minute, Clock: func() time.Time { return now }, FeedCorrelation: true})
	s.SetExtSubprotocol(true)
	s.SetReplyRenderer(prov.renderer(), "probe-user", true)
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 20)
	s.SetSpokenPlayAllowed(true)
	s.BeginTransportConnect()
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Visible:      true,
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityRecapPresentAckV1},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.DrainOutboundOrdered()
	return &probeEnv{t: t, s: s, prov: prov, disp: disp, rec: rec, epoch: ready.Epoch}
}

// withRecap delivers A1(Ann), A2(Cam), B1(Bob) as a valid 1-item-per-group
// backlog, confirms foreground presentation via recap.presented ACK, then
// cancels audio playback so all three stay pending with committed focus order
// A1,A2,B1.
func (e *probeEnv) withRecap() {
	e.t.Helper()
	if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
		probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
		probeIncoming("A2", "Cam", "agent_cam", "Thyme.", 2),
		probeIncoming("B1", "Bob", "agent_bob", "Mint.", 1),
	}); err != nil {
		e.t.Fatal(err)
	}
	var ps *PlaybackStartMessage
	var recapID string
	for _, it := range e.s.DrainOutboundOrdered() {
		switch m := it.Message.(type) {
		case CaptionUpdateMessage:
			if m.RecapID != "" {
				recapID = m.RecapID
			}
		case PlaybackStartMessage:
			if m.Kind == PlaybackKindCatchupRecap {
				cp := m
				ps = &cp
			}
		}
	}
	if ps == nil || recapID == "" {
		e.t.Fatalf("recap did not start (ps=%v recapID=%q)", ps != nil, recapID)
	}
	if got := e.s.FocusedAnswerSources(); len(got) != 0 {
		e.t.Fatalf("focus must stay empty before recap.presented, got %+v", got)
	}
	if err := e.s.HandleRecapPresented(RecapPresentedMessage{
		V: ProtocolVersion, Type: TypeRecapPresented, Epoch: e.epoch,
		RecapID: recapID, PlaybackID: ps.PlaybackID, Generation: ps.Generation,
	}); err != nil {
		e.t.Fatalf("HandleRecapPresented: %v", err)
	}
	if err := e.s.HandleSessionCancel(SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch,
		Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "probe"}); err != nil {
		e.t.Fatalf("HandleSessionCancel: %v", err)
	}
	e.s.DrainOutboundOrdered()
	var ids []string
	for _, f := range e.s.FocusedAnswerSources() {
		ids = append(ids, f.MessageID)
	}
	if strings.Join(ids, ",") != "A1,A2,B1" {
		e.t.Fatalf("recap ledger = %v, want A1,A2,B1", ids)
	}
}

// withAwayArrivals delivers A1,B1,A2 live while away (no recap), then returns
// the user to active so the replies remain pending cards.
func (e *probeEnv) withAwayArrivals() {
	e.t.Helper()
	ctx := context.Background()
	if err := e.s.HandleActivityUpdate(ctx, ActivityUpdateMessage{V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch, Presence: PresenceAway}); err != nil {
		e.t.Fatal(err)
	}
	for _, r := range []IncomingReply{
		probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
		probeIncoming("B1", "Bob", "agent_bob", "Mint.", 2),
		probeIncoming("A2", "Ann", "agent_ann", "Thyme.", 1),
	} {
		if err := e.s.DeliverDelayedReply(ctx, r); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := e.s.HandleActivityUpdate(ctx, ActivityUpdateMessage{V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch, Presence: PresenceActive, MicState: MicStateOnDevice}); err != nil {
		e.t.Fatal(err)
	}
	e.s.DrainOutboundOrdered()
}

// turn runs one turn. mode "transcript" is a trusted text transcript
// (deterministic matcher fast path). mode "toolcall" is an audio turn where
// the model emits play_pending_reply corroborated by verified input evidence.
// It returns the assistant caption and the reply played.
func (e *probeEnv) turn(mode, text string, intent *SpokenPlayIntent) (caption, played string) {
	e.t.Helper()
	e.n++
	uid := fmt.Sprintf("pu%d", e.n)
	tr := text
	if mode == "toolcall" {
		tr = ""
		e.prov.nextIntent = intent
		e.prov.nextEvidence = text
	}
	msgs := runCatalogTextTurn(e.t, e.s, e.epoch, uid, tr)
	c, _ := firstAssistantCaption(msgs)
	e.s.RunPendingCardPlay(context.Background(), nil, nil)
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply && len(m.MessageIDs) > 0 {
			played = m.MessageIDs[0]
		}
	}
	return c.Text, played
}

func (e *probeEnv) noSends() {
	e.t.Helper()
	if n := len(e.disp.SentDMs()); n != 0 {
		e.t.Fatalf("sends = %d, want 0", n)
	}
}

func probeIntent(k SpokenPlayIntentKind, ord int) *SpokenPlayIntent {
	return &SpokenPlayIntent{Kind: k, Ordinal: ord}
}

var probeModes = []string{"transcript", "toolcall"}

func TestProbe_Check1_RecapThenSecondPlaysA2(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.withRecap()
			cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			t.Logf("caption=%q played=%q", cap, played)
			if played != "A2" {
				t.Fatalf("after grouped recap (A1,A2,B1) 'play the second one' played %q, want A2", played)
			}
			e.noSends()
		})
	}
}

func TestProbe_Check2_ExplicitListThenSecondPlaysB1(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.withAwayArrivals()
			cap, played := e.turn(mode, "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
			t.Logf("list caption=%q", cap)
			if played != "" {
				t.Fatalf("list played %q", played)
			}
			cap, played = e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			t.Logf("caption=%q played=%q", cap, played)
			if played != "B1" {
				t.Fatalf("after explicit list (A1,B1,A2) 'play the second one' played %q, want B1", played)
			}
			e.noSends()
		})
	}
}

// Explicit list issued after a recap must supersede the recap ordering.
func TestProbe_Check2b_ExplicitListAfterRecapSupersedes(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.withRecap() // recap order A1, A2, B1
			// Dismiss A1 so the explicit pending list becomes [A2, B1];
			// "play the second one" must then follow the explicit list (B1)
			// rather than the prior recap slot 2 (A2).
			if err := e.s.HandleCardAction(context.Background(), CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch, MessageID: "A1", Action: CardActionDismissed,
			}); err != nil {
				t.Fatal(err)
			}
			e.s.DrainOutboundOrdered()
			e.turn(mode, "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
			_, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			if played != "B1" {
				t.Fatalf("played %q, want B1 (explicit list order A2,B1)", played)
			}
			e.noSends()
		})
	}
}

// Grouped same-sender multi-item recap must remain unbound and clarify aloud
// with zero source reads for ordinal play/recall follow-ups, even at EOF.
func TestProbe_GroupedSameSenderRecapClarifiesAtEOF(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.prov.recapTranscript = "Ann picked basil for the window and thyme for the border. Bob picked mint for the patio."
			if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
				probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
				probeIncoming("B1", "Bob", "agent_bob", "Mint.", 2),
				probeIncoming("A2", "Ann", "agent_ann", "Thyme.", 1),
			}); err != nil {
				t.Fatal(err)
			}
			var ps *PlaybackStartMessage
			for _, it := range e.s.DrainOutboundOrdered() {
				if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
					cp := m
					ps = &cp
				}
			}
			if ps == nil {
				t.Fatal("recap did not start")
			}
			if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
				PlaybackID: ps.PlaybackID, Generation: ps.Generation,
				Seq: int64(ps.TotalFrames - 1), Status: PlaybackAckCompleted,
			}); err != nil {
				t.Fatalf("HandlePlaybackAck EOF: %v", err)
			}
			e.s.DrainOutboundOrdered()
			if got := e.s.FocusedAnswerSources(); len(got) != 0 {
				t.Fatalf("grouped same-sender recap must stay unbound at EOF, got %+v", got)
			}
			cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			if played != "" || !strings.Contains(cap, RecallIncompleteRecapText) {
				t.Fatalf("grouped same-sender recap at EOF must clarify aloud, got played=%q cap=%q", played, cap)
			}
			if len(e.rec.queries) != 0 {
				t.Fatalf("expected 0 recall reads, got %+v", e.rec.queries)
			}
			e.noSends()
		})
	}
}

// Detail of a selected item, an intervening arrival, then "play it" must stay
// bound to the selected item.
func TestProbe_Check3_DetailThenArrivalThenPlayItStaysBound(t *testing.T) {
	for _, mode := range probeModes {
		for _, tc := range []struct{ name, detail, want string }{
			{"A2", "tell me more about the second one", "A2"},
			{"B1", "tell me more about the third one", "B1"},
		} {
			t.Run(mode+"_"+tc.name, func(t *testing.T) {
				e := newProbeEnv(t)
				e.withRecap()
				e.prov.RegisterReadRoute(tc.detail, ReadScript{
					Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
					Answer: func(recall.Facts) (SpokenResponse, error) {
						return SpokenResponse{Text: "detail " + tc.want, FrameCount: 2}, nil
					},
				})
				srcs, _ := s5CommitTurn(t, e.s, e.epoch, 1, tc.detail)
				if len(e.rec.queries) != 1 || e.rec.queries[0].SourceRef == nil || e.rec.queries[0].SourceRef.MessageID != tc.want {
					t.Fatalf("detail bound %+v, want %s (srcs=%d)", e.rec.queries, tc.want, len(srcs))
				}
				if err := e.s.DeliverDelayedReply(context.Background(), probeIncoming("D", "Dee", "agent_dee", "New.", 0)); err != nil {
					t.Fatal(err)
				}
				e.s.DrainOutboundOrdered()
				cap, played := e.turn(mode, "play it", &SpokenPlayIntent{Kind: SpokenPlayIt})
				t.Logf("caption=%q played=%q", cap, played)
				if played != tc.want {
					t.Fatalf("'play it' after detail of %s + arrival D played %q (caption %q); want %s", tc.want, played, cap, tc.want)
				}
				e.noSends()
			})
		}
	}
}

// Quote-style follow-up (exact wording) variant of check 3.
func TestProbe_Check3b_ExactQuoteThenArrivalThenPlayIt(t *testing.T) {
	e := newProbeEnv(t)
	e.withRecap()
	e.prov.RegisterReadRoute("what exactly did the second one say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "said text A2", FrameCount: 2}, nil
		},
	})
	s5CommitTurn(t, e.s, e.epoch, 1, "what exactly did the second one say")
	if len(e.rec.queries) != 1 || e.rec.queries[0].SourceRef == nil || e.rec.queries[0].SourceRef.MessageID != "A2" {
		t.Fatalf("exact bound %+v", e.rec.queries)
	}
	if err := e.s.DeliverDelayedReply(context.Background(), probeIncoming("D", "Dee", "agent_dee", "New.", 0)); err != nil {
		t.Fatal(err)
	}
	e.s.DrainOutboundOrdered()
	cap, played := e.turn("transcript", "play it", nil)
	if played != "A2" {
		t.Fatalf("'play it' after exact quote of A2 played %q (caption %q); want A2", played, cap)
	}
}

// Target unavailable: clarify, never substitute another item.
func TestProbe_Check4_UnavailableClarifiesWithoutSubstitution(t *testing.T) {
	for _, mode := range probeModes {
		for _, how := range []string{"dismissed", "revoked"} {
			for _, src := range []string{"recap", "list"} {
				t.Run(mode+"_"+how+"_"+src, func(t *testing.T) {
					e := newProbeEnv(t)
					target := "A2" // second of recap order A1,A2,B1
					if src == "recap" {
						e.withRecap()
					} else {
						e.withAwayArrivals()
						e.turn(mode, "any replies", &SpokenPlayIntent{Kind: SpokenPlayList})
						target = "B1" // second of list order A1,B1,A2
					}
					switch how {
					case "dismissed":
						if err := e.s.HandleCardAction(context.Background(), CardActionMessage{V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch, MessageID: target, Action: CardActionDismissed}); err != nil {
							t.Fatal(err)
						}
						e.s.DrainOutboundOrdered()
					case "revoked":
						ag := "agent_cam"
						if target == "B1" {
							ag = "agent_bob"
						}
						e.s.SetAccessChecker(func(_ context.Context, id string) bool { return id != ag })
					}
					cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
					t.Logf("caption=%q played=%q", cap, played)
					if played != "" {
						t.Fatalf("target %s unavailable (%s) but %q played (substitution)", target, how, played)
					}
					if strings.TrimSpace(cap) == "" {
						t.Fatalf("no spoken clarification for unavailable %s", target)
					}
					e.noSends()
				})
			}
		}
	}
}

func (e *probeEnv) bind(cites ...recall.Fact) {
	e.t.Helper()
	e.s.mu.Lock()
	e.s.recordFocusedSourcesLocked("", cites)
	e.s.mu.Unlock()
}

func probeFact(kind recall.FactKind, id, agent, speaker string) recall.Fact {
	return recall.Fact{Kind: kind, MessageID: id, AgentID: agent, Speaker: speaker, Verified: true}
}

func (e *probeEnv) presentedIDs() string {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	var ids []string
	for _, en := range e.s.spokenPresented.Entries {
		ids = append(ids, en.MessageID)
	}
	return strings.Join(ids, ",")
}

// Sent-message sources never enter the spoken-selection list, and a focus with
// no reply sources leaves the previous list untouched.
func TestProbe_BindIgnoresNonReplySources(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.withRecap() // bound: A1,A2,B1
			e.bind(probeFact(recall.FactSent, "S1", "agent_ann", "Ann"))
			if got := e.presentedIDs(); got != "A1,A2,B1" {
				t.Fatalf("sent-only focus replaced the list: %s", got)
			}
			e.bind(probeFact(recall.FactReply, "A1", "agent_ann", "Ann"),
				probeFact(recall.FactSent, "S1", "agent_ann", "Ann"),
				probeFact(recall.FactReply, "B1", "agent_bob", "Bob"))
			if got := e.presentedIDs(); got != "A1,B1" {
				t.Fatalf("mixed focus bound %s, want replies only A1,B1", got)
			}
			_, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			if played != "B1" {
				t.Fatalf("played %q, want B1", played)
			}
			e.noSends()
		})
	}
}

// A source already unavailable when the list is bound keeps its position:
// the next item stays addressable by its heard ordinal and the unavailable one
// is never replaced by a neighbour.
func TestProbe_BindKeepsUnavailablePosition(t *testing.T) {
	for _, mode := range probeModes {
		t.Run(mode, func(t *testing.T) {
			e := newProbeEnv(t)
			e.withRecap()
			if err := e.s.HandleCardAction(context.Background(), CardActionMessage{V: ProtocolVersion, Type: TypeCardAction, Epoch: e.epoch, MessageID: "A2", Action: CardActionDismissed}); err != nil {
				t.Fatal(err)
			}
			e.s.DrainOutboundOrdered()
			e.bind(probeFact(recall.FactReply, "A1", "agent_ann", "Ann"),
				probeFact(recall.FactReply, "A2", "agent_ann", "Ann"),
				probeFact(recall.FactReply, "B1", "agent_bob", "Bob"))
			if got := e.presentedIDs(); got != "A1,A2,B1" {
				t.Fatalf("bound %s, want A1,A2,B1 (position kept)", got)
			}
			cap, played := e.turn(mode, "play the second one", probeIntent(SpokenPlayOrdinal, 2))
			if played != "" || strings.TrimSpace(cap) == "" {
				t.Fatalf("dismissed second played %q caption %q; want clarification only", played, cap)
			}
			_, played = e.turn(mode, "play the third one", probeIntent(SpokenPlayOrdinal, 3))
			if played != "B1" {
				t.Fatalf("third played %q, want B1", played)
			}
			e.noSends()
		})
	}
}

// With duplicate senders beyond the fifth position, every phrase the
// clarification offers must be recognized and resolve to that exact entry.
func TestProbe_LongListSenderClarificationPhrasesResolve(t *testing.T) {
	e := newProbeEnv(t)
	var cites []recall.Fact
	var rs []IncomingReply
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("L%d", i+1)
		agent, name := "agent_ann", "Ann"
		if i < 4 || i == 5 || i == 6 {
			agent, name = "agent_bob", "Bob"
		}
		rs = append(rs, probeIncoming(id, name, agent, "Reply "+id+".", 12-i))
		cites = append(cites, probeFact(recall.FactReply, id, agent, name))
	}
	// Deliver while away so the cards stay pending without a recap.
	ctx := context.Background()
	if err := e.s.HandleActivityUpdate(ctx, ActivityUpdateMessage{V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: e.epoch, Presence: PresenceAway}); err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if err := e.s.DeliverDelayedReply(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	e.s.DrainOutboundOrdered()
	e.bind(cites...)
	if got := len(e.s.presentedEntriesLockedCopy()); got != 12 {
		t.Fatalf("bound %d entries, want 12", got)
	}
	// Bob owns positions 1-4, 6 and 7.
	cap, played := e.turn("transcript", "play Bob's one", nil)
	if played != "" {
		t.Fatalf("ambiguous sender played %q", played)
	}
	for _, phrase := range regexp.MustCompile(`'(play the [a-z0-9 ]+ one)'`).FindAllStringSubmatch(cap, -1) {
		in, ok := MatchSpokenPlayIntent(phrase[1])
		if !ok || in.Kind != SpokenPlayOrdinal {
			t.Fatalf("clarification offers unrecognized phrase %q (caption %q)", phrase[1], cap)
		}
		if _, err := ParsePendingReplyArgs(map[string]any{"action": "play_ordinal", "ordinal": float64(in.Ordinal)}); err != nil {
			t.Fatalf("tool rejects ordinal %d from %q: %v", in.Ordinal, phrase[1], err)
		}
	}
	if !strings.Contains(cap, "seventh") || !strings.Contains(cap, "sixth") {
		t.Fatalf("caption %q should name positions beyond five", cap)
	}
	for _, tc := range []struct {
		said string
		want string
	}{{"play the sixth one", "L6"}, {"play the seventh one", "L7"}} {
		in, ok := MatchSpokenPlayIntent(tc.said)
		if !ok {
			t.Fatalf("%q not recognized", tc.said)
		}
		_, played := e.turn("toolcall", tc.said, &in)
		if played != tc.want {
			t.Fatalf("%q played %q, want %s", tc.said, played, tc.want)
		}
	}
	e.noSends()
}

func (s *Session) presentedEntriesLockedCopy() []spokenEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]spokenEntry(nil), s.presentedEntriesLocked()...)
}
