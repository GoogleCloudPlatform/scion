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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func threadBindFacts() []recall.Fact {
	var f []recall.Fact
	for _, id := range []string{"A", "B", "C"} {
		f = append(f, recall.Fact{Kind: recall.FactReply, MessageID: id, AgentID: "agent-" + id, Verified: true, Speaker: "Agent" + id})
	}
	return f
}

// TestBuildRecallQuery_FocusFollowUpBinding pins positional and detail
// follow-up binding to an ordered focus ledger, for detail and exact turns,
// with and without an interrupted (resumed) playback in between.
func TestBuildRecallQuery_FocusFollowUpBinding(t *testing.T) {
	repliesCall := func() *recall.ReadCall {
		return &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
	}
	cases := []struct {
		name      string
		utterance string
		exact     bool
		wantBound string // message id, "" when unbound
		wantCands int
		wantPre   bool
	}{
		{"detail_second", "tell me more about the second one", false, "B", 0, false},
		{"exact_second", "what exactly did the second one say?", true, "B", 0, false},
		{"detail_last", "give me more detail on the last one", false, "C", 0, false},
		{"detail_first", "tell me more about the first message", false, "A", 0, false},
		{"detail_no_position_clarifies", "tell me more", false, "", 3, false},
		// A position beyond the ledger ends the turn as unavailable: no
		// candidates, so a later access recheck can never bind a survivor.
		{"ordinal_out_of_range_unavailable", "tell me more about the fifth one", false, "", 0, true},
		{"exact_no_position_clarifies", "what exactly did they say?", true, "", 3, false},
		{"unrelated_question_stays_unbound", "what is the weather like", false, "", 0, false},
	}
	for _, interrupted := range []bool{false, true} {
		for _, tc := range cases {
			tc := tc
			name := tc.name
			if interrupted {
				name += "_after_interrupt"
			}
			t.Run(name, func(t *testing.T) {
				d := NewSimDispatcher(nil)
				s, epoch := s5SetupSession(t, NewSimProvider(), d, &s5TestRecaller{})
				s.mu.Lock()
				s.recordFocusedSourcesLocked("u", threadBindFacts())
				if interrupted {
					s.activePlayback = &activePlaybackState{PlaybackID: "p", Kind: PlaybackKindReply, MessageIDs: []string{"A", "B", "C"}}
				}
				s.mu.Unlock()
				if interrupted {
					s.InterruptActivePlayback("test")
				}
				// An intervening arrival never steals the ledger.
				if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
					MessageID: "D", Sender: "AgentD", SenderAgentID: "agent-D", Project: "p", Summary: "Build finished.", ParentVerified: true,
				}); err != nil {
					t.Fatal(err)
				}
				_ = epoch
				s.mu.Lock()
				defer s.mu.Unlock()
				q, pre, _, cands := s.buildRecallQueryLocked(repliesCall(), tc.exact, tc.utterance)
				got := ""
				if q.SourceRef != nil {
					got = q.SourceRef.MessageID
				}
				if got != tc.wantBound || len(cands) != tc.wantCands || (pre != nil) != tc.wantPre {
					t.Fatalf("bound=%q cands=%d pre=%v; want bound=%q cands=%d pre=%v", got, len(cands), pre != nil, tc.wantBound, tc.wantCands, tc.wantPre)
				}
				if len(d.SentDMs()) != 0 {
					t.Fatal("unexpected send")
				}
			})
		}
	}
}

func TestBuildRecallQuery_SoleFocusDetailBindsAndStaleOrdinalUnavailable(t *testing.T) {
	s, _ := s5SetupSession(t, NewSimProvider(), NewSimDispatcher(nil), &s5TestRecaller{})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordFocusedSourcesLocked("u", threadBindFacts()[1:2])
	call := &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
	q, pre, _, _ := s.buildRecallQueryLocked(call, false, "tell me more")
	if q.SourceRef == nil || q.SourceRef.MessageID != "B" || pre != nil {
		t.Fatalf("sole focus detail: %+v pre=%v", q.SourceRef, pre)
	}
	q, pre, _, _ = s.buildRecallQueryLocked(call, false, "tell me more about the third one")
	if q.SourceRef != nil || pre == nil || pre.Status != recall.StatusEmpty {
		t.Fatalf("stale ordinal must be unavailable, got %+v pre=%+v", q.SourceRef, pre)
	}
}

const (
	// Original wording held by the durable recaller for the three recap items.
	threadMsgA = "I moved the demo to Friday afternoon."
	threadMsgB = "Two people couldn't vote. I'd like to leave the poll open until noon, and approval is pending."
	threadMsgC = "Please send over the final slides when they're ready."
)

// newThreadRecapSession builds a recall + catch-up recap session (scripted
// SimProvider; no live model) with three synthetic backlog items A/B/C.
func newThreadRecapSession(t *testing.T) (*Session, *fakeRecapProvider, *SimDispatcher, *s5TestRecaller, uint64) {
	t.Helper()
	prov := newFakeRecapProvider("The garden planner picked basil for the window, mint for the patio, and thyme for the border.")
	disp := NewSimDispatcher(nil)
	mk := func(id, text string) recall.Fact {
		return recall.Fact{Ref: "f-" + id, Kind: recall.FactReply, Speaker: "garden-planner", Project: "yard", QuotedText: text,
			Verified: true, MessageID: id, AgentID: "agent_gp", RecordedAt: time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)}
	}
	rec := &s5TestRecaller{byMsgID: map[string]recall.Fact{
		"msg_window": mk("msg_window", threadMsgA),
		"msg_patio":  mk("msg_patio", threadMsgB),
		"msg_border": mk("msg_border", threadMsgC),
	}}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	s := NewSession(prov, disp, SessionConfig{SessionID: "vs_thread_bind", IdleTimeout: time.Minute, Clock: func() time.Time { return now }, FeedCorrelation: true})
	s.SetReplyRenderer(prov.renderer(), "tb-user", true)
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 20)
	s.BeginTransportConnect()
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.DrainOutboundOrdered()
	if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
		t.Fatal(err)
	}
	return s, prov, disp, rec, ready.Epoch
}

// TestThreadBind_ZeroClickRecapDetailExactStaysOnSelectedItem is the offline
// (scripted SimProvider routes, no live model) three-turn scenario:
// recap -> "tell me more about the second one" -> intervening arrival D ->
// exact quote of B. No manual card selection, zero extra summarizer calls and
// zero sends.
func TestThreadBind_ZeroClickRecapDetailExactStaysOnSelectedItem(t *testing.T) {
	s, prov, disp, rec, epoch := newThreadRecapSession(t)

	// Turn 1: the recap itself (spoken zero-click) establishes the ordered ledger.
	items := s.DrainOutboundOrdered()
	var recapStarted bool
	for _, it := range items {
		if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindCatchupRecap {
			recapStarted = true
			_ = s.HandleSessionCancel(SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done"})
		}
	}
	if !recapStarted || prov.recapCalls != 1 {
		t.Fatalf("recap started=%v calls=%d", recapStarted, prov.recapCalls)
	}
	s.DrainOutbound()
	got := s.FocusedAnswerSources()
	if len(got) != 3 || got[0].MessageID != "msg_window" || got[1].MessageID != "msg_patio" || got[2].MessageID != "msg_border" {
		t.Fatalf("recap focus ledger = %+v, want ordered A,B,C", got)
	}

	// Intervening arrival D must not move focus.
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-D", Sender: "builder", SenderAgentID: "agent-builder", Project: "scion", Summary: "Build 42 finished green.", ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	s.DrainOutbound()

	// Turn 2: non-exact detail on the second item.
	prov.RegisterReadRoute("tell me more about the second one", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "garden-planner said " + threadMsgB, FrameCount: 2}, nil
		},
	})
	srcs, _ := s5CommitTurn(t, s, epoch, 1, "Tell me more about the second one.")
	if len(rec.queries) != 1 || rec.queries[0].SourceRef == nil || rec.queries[0].SourceRef.MessageID != "msg_patio" {
		t.Fatalf("detail query = %+v, want SourceRef msg-B", rec.queries)
	}
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceVerified {
		t.Fatalf("detail answer sources = %+v, want verified", srcs)
	}

	// Turn 3: exact quote still resolves to B, not D.
	prov.RegisterReadRoute("what exactly did she say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "garden-planner said " + threadMsgB, FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 2, "What exactly did she say?")
	last := rec.queries[len(rec.queries)-1]
	if len(rec.queries) != 2 || last.SourceRef == nil || last.SourceRef.MessageID != "msg_patio" || !last.Exact {
		t.Fatalf("exact query = %+v, want exact SourceRef msg-B", rec.queries)
	}
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceVerified {
		t.Fatalf("exact answer sources = %+v", srcs)
	}
	if len(caps) == 0 || !strings.Contains(caps[0].Text, "approval is pending") {
		t.Fatalf("exact caption = %+v, want original B wording", caps)
	}
	if prov.recapCalls != 1 {
		t.Fatalf("summarizer/recap calls = %d, want 1 (the recap only)", prov.recapCalls)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("sends = %d, want 0", len(disp.SentDMs()))
	}
}

// TestThreadBind_RecapClaimLostSpeaksExplicitLimitation pins that when another
// tab owns the recap claim the requesting tab neither speaks a second recap nor
// stays silent: a cue alone is not an outcome, so an explicit written
// limitation caption must be emitted and no recap playback may start.
func TestThreadBind_RecapClaimLostSpeaksExplicitLimitation(t *testing.T) {
	prov := newFakeRecapProvider("unused")
	s := newRecapTestSession(t, prov)
	s.SetRecapClaimer(func(context.Context, []string) ([]string, func(), bool) { return nil, nil, false })
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if err := s.DeliverInitialBacklog(context.Background(), gardenBacklogReplies(now)); err != nil {
		t.Fatal(err)
	}
	var limitation, recap bool
	for _, it := range s.DrainOutboundOrdered() {
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			if m.Kind == PlaybackKindCatchupRecap {
				recap = true
			}
		case CaptionUpdateMessage:
			if strings.Contains(m.Text, "Another window is already reading your catch-up recap") && m.RecapStatus == RecapStatusCountOnly {
				limitation = true
			}
		}
	}
	if recap || prov.recapCalls != 0 {
		t.Fatalf("claim-lost tab must not play a second recap (recap=%v calls=%d)", recap, prov.recapCalls)
	}
	if !limitation {
		t.Fatal("claim-lost tab gave no explicit limitation caption")
	}
}

// TestThreadBind_InterleavedSendersLedgerFollowsSpokenOrder pins that the recap
// ledger follows the order the recap is spoken (grouped by sender), not
// arrival order: arrival A1, B1, A2 is spoken A1, A2, B1.
func TestThreadBind_InterleavedSendersLedgerFollowsSpokenOrder(t *testing.T) {
	prov := newFakeRecapProvider("Ann picked basil for the window and thyme for the border. Bob picked mint for the patio.")
	s := newRecapTestSession(t, prov)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mk := func(id, sender, agent, body, label string, minsAgo int) IncomingReply {
		return IncomingReply{MessageID: id, SourceKey: "message:" + id, ReplyToMessageID: "req_" + id, Sender: sender, SenderAgentID: agent, Project: "yard",
			ProjectID: "proj_yard", Summary: body, ParentVerified: true, ParentLabel: label, SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(minsAgo) * time.Minute)}
	}
	if err := s.DeliverInitialBacklog(context.Background(), []IncomingReply{
		mk("A1", "Ann", "agent_ann", "Basil for the window.", "window", 3),
		mk("B1", "Bob", "agent_bob", "Mint for the patio.", "patio", 2),
		mk("A2", "Ann", "agent_ann", "Thyme for the border.", "border", 1),
	}); err != nil {
		t.Fatal(err)
	}
	var started bool
	for _, it := range s.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindCatchupRecap {
			started = true
		}
	}
	if !started {
		t.Fatal("recap did not start")
	}
	got := s.FocusedAnswerSources()
	if len(got) != 3 || got[0].MessageID != "A1" || got[1].MessageID != "A2" || got[2].MessageID != "B1" {
		t.Fatalf("ledger = %+v, want spoken order A1,A2,B1", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	call := &recall.ReadCall{Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies}}}}
	for _, tc := range []struct{ utt, want string }{
		{"tell me more about the first one", "A1"},
		{"tell me more about the second one", "A2"},
		{"tell me more about the third one", "B1"},
	} {
		q, _, _, _ := s.buildRecallQueryLocked(call, false, tc.utt)
		if q.SourceRef == nil || q.SourceRef.MessageID != tc.want {
			t.Fatalf("%q bound %+v, want %s", tc.utt, q.SourceRef, tc.want)
		}
	}
}
