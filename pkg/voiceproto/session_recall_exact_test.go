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

type s5TestRecaller struct {
	byMsgID     map[string]recall.Fact
	defaultList []recall.Fact
	queries     []recall.Query
	revoked     map[string]bool
	revokedAtCB map[string]bool
}

func (r *s5TestRecaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.queries = append(r.queries, q)
	now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	known := []string{"build-red", "build-blue", "red", "blue", "ops-admin"}
	if q.SourceRef != nil {
		if r.revoked[q.SourceRef.AgentID] {
			return recall.Facts{Status: recall.StatusEmpty, AsOf: now, KnownNames: known}, nil
		}
		f, ok := r.byMsgID[q.SourceRef.MessageID]
		if !ok || f.AgentID != q.SourceRef.AgentID {
			return recall.Facts{Status: recall.StatusEmpty, AsOf: now, KnownNames: known}, nil
		}
		return recall.Facts{Status: recall.StatusOK, AsOf: now, Facts: []recall.Fact{f}, KnownNames: known}, nil
	}
	var out []recall.Fact
	for _, f := range r.defaultList {
		if !r.revoked[f.AgentID] {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return recall.Facts{Status: recall.StatusEmpty, AsOf: now, KnownNames: known}, nil
	}
	return recall.Facts{Status: recall.StatusOK, AsOf: now, Facts: out, KnownNames: known}, nil
}

func (r *s5TestRecaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	for _, f := range facts {
		if r.revoked[f.AgentID] || r.revokedAtCB[f.AgentID] {
			return false, nil
		}
	}
	return true, nil
}

func s5SetupSession(t *testing.T, sim *SimProvider, disp *SimDispatcher, rec Recaller) (*Session, uint64) {
	t.Helper()
	s := NewSession(sim, disp, SessionConfig{SessionID: "vs_exact_" + t.Name(), FeedCorrelation: true})
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 20)
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	s.DrainOutbound()
	return s, ready.Epoch
}

func s5CommitTurn(t *testing.T, s *Session, epoch uint64, seq int, transcript string) ([]AnswerSourceMessage, []CaptionUpdateMessage) {
	t.Helper()
	utt := "u_exact_" + string(rune('a'+seq))
	req := "r_exact_" + string(rune('a'+seq))
	stream := uint32(20 + seq)
	if err := s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
		UtteranceID: utt, StreamID: stream, Trigger: TriggerPTT,
		Audio: DefaultAudioFormat(),
	}, req, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
		UtteranceID: utt, StreamID: stream, Disposition: InputDispositionCommit,
		Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	msgs, _ := s.DrainOutbound()
	var srcs []AnswerSourceMessage
	var caps []CaptionUpdateMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case AnswerSourceMessage:
			srcs = append(srcs, v)
		case CaptionUpdateMessage:
			caps = append(caps, v)
		case PlaybackStartMessage:
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: v.Generation, PlaybackID: v.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}
	return srcs, caps
}

func TestExactRead_NoFocusNeverSilentlyPicksNewestCard(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "build-blue", Project: "blue",
			RecordedAt: time.Date(2026, 12, 23, 17, 45, 0, 0, time.UTC),
			QuotedText: "Build blue finished linting.", Verified: true,
			MessageID: "msg-newest", AgentID: "agent-blue",
		}},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)
	var reasons []recall.FallbackReason
	s.SetRecallFallbackObserver(func(r recall.FallbackReason) { reasons = append(reasons, r) })

	// Newer card arrives (must NOT set focus!).
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-newest", Sender: "build-blue", SenderAgentID: "agent-blue",
		Project: "blue", Summary: "Build blue finished linting.", ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	s.DrainOutbound()
	if got := s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("arrival must never set focus, got %+v", got)
	}

	// Un-hinted exact read with no focus must NOT silently pick msg-newest.
	sim.RegisterReadRoute("what did they say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-blue agent said Build blue finished linting.", FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 1, "What did they say exactly?")
	if len(rec.queries) != 0 {
		t.Fatalf("unfocused exact read must not read durable store, got %d queries", len(rec.queries))
	}
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnavailable {
		t.Fatalf("sources = %+v, want unavailable", srcs)
	}
	if len(caps) == 0 || strings.Contains(caps[0].Text, "linting") {
		t.Fatalf("unfocused exact read leaked newest card: %+v", caps)
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] != recall.FallbackReasonOriginalUnavailable {
		t.Fatalf("fallback reasons = %+v, want %q", reasons, recall.FallbackReasonOriginalUnavailable)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}

func TestExactRead_DeliberateCardSelectionSetsFocusAndSurvivesInterveningArrival(t *testing.T) {
	const origBody = "First, I requested clarification. Second, I shared an earlier riddle. Third, I chose teal."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{
		byMsgID: map[string]recall.Fact{
			"msg-focused": {
				Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
				RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
				QuotedText: origBody, Verified: true,
				MessageID: "msg-focused", AgentID: "agent-red",
			},
			"msg-newer": {
				Ref: "f2", Kind: recall.FactReply, Speaker: "build-blue", Project: "blue",
				RecordedAt: time.Date(2026, 12, 23, 17, 45, 0, 0, time.UTC),
				QuotedText: "Newer unrelated reply.", Verified: true,
				MessageID: "msg-newer", AgentID: "agent-blue",
			},
		},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// Deliver focused card as backlog (must NOT set focus yet).
	if err := s.DeliverInitialBacklog(context.Background(), []IncomingReply{{
		MessageID: "msg-focused", Sender: "build-red", SenderAgentID: "agent-red",
		Project: "red", Summary: origBody, ParentVerified: true,
	}}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}
	if got := s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("restored backlog card must never set focus, got %+v", got)
	}

	// User deliberately selects/plays msg-focused -> sets focus!
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionSelected, MessageID: "msg-focused",
	}); err != nil {
		t.Fatalf("HandleCardAction(selected): %v", err)
	}
	msgs, _ = s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}

	// Newer unrelated card arrives -> must NOT steal focus!
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-newer", Sender: "build-blue", SenderAgentID: "agent-blue",
		Project: "blue", Summary: "Newer unrelated reply.", ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	msgs, _ = s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}

	// Exact follow-up ("read it all") binds strictly to msg-focused!
	sim.RegisterReadRoute("read it all", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + origBody, FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 1, "Read it all.")
	if len(rec.queries) != 1 || !rec.queries[0].Exact || rec.queries[0].SourceRef == nil || rec.queries[0].SourceRef.MessageID != "msg-focused" {
		t.Fatalf("queries = %+v, want Exact=true SourceRef.MessageID=msg-focused", rec.queries)
	}
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceVerified {
		t.Fatalf("sources = %+v, want verified", srcs)
	}
	if len(caps) == 0 || !strings.Contains(caps[0].Text, origBody) {
		t.Fatalf("caption = %+v, want whole original", caps)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}

func TestExactRead_SameAgentMultiSourceAmbiguousAndSourceTextNeverForcesExact(t *testing.T) {
	// Source text mentions "read it all" and a joke, but user asks for a recap -> NOT exact!
	const bodyWithReadItAll = "I told an earlier joke and said read it all if you want the full log."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{
			{
				Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
				RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
				QuotedText: bodyWithReadItAll, Verified: true,
				MessageID: "msg-r1", AgentID: "agent-red",
			},
			{
				Ref: "f2", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
				RecordedAt: time.Date(2026, 12, 23, 17, 35, 0, 0, time.UTC),
				QuotedText: "Second reply from build-red.", Verified: true,
				MessageID: "msg-r2", AgentID: "agent-red",
			},
		},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// Turn 1: Recap mentioning a source that contains "read it all" -> Exact MUST be false.
	sim.RegisterReadRoute("recap", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 2}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + bodyWithReadItAll, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 1, "Give me a recap of what build-red said.")
	if len(rec.queries) != 1 || rec.queries[0].Exact {
		t.Fatalf("recap turn must not enter exact mode even when source contains 'read it all': %+v", rec.queries)
	}

	// Turn 2: Focused answer cited 2 distinct replies from build-red -> ambiguous!
	sim.RegisterReadRoute("tell me what they said", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "Which reply?", FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 2, "Tell me what they said.")
	if len(rec.queries) != 1 {
		t.Fatalf("same-agent multi-source ambiguity must not call Recaller.Read again, got %d", len(rec.queries))
	}
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnavailable {
		t.Fatalf("sources = %+v, want unavailable", srcs)
	}
	if len(caps) != 2 || caps[0].Text != AmbiguousReceiptFallbackSpokenText || caps[1].Text != RecallAmbiguousSourceText {
		t.Fatalf("caption = %+v, want %q", caps, RecallAmbiguousSourceText)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}

func TestExactRead_MultiSourceFocusRechecksAccessAndPrunesRevoked(t *testing.T) {
	const bodyRed = "Red reply text."
	const bodyBlue = "Blue reply text."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	redFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: bodyRed, Verified: true, MessageID: "msg-red", AgentID: "agent-red",
	}
	blueFact := recall.Fact{
		Ref: "f2", Kind: recall.FactReply, Speaker: "build-blue", Project: "blue",
		RecordedAt: time.Date(2026, 12, 23, 17, 35, 0, 0, time.UTC),
		QuotedText: bodyBlue, Verified: true, MessageID: "msg-blue", AgentID: "agent-blue",
	}
	rec := &s5TestRecaller{
		byMsgID:     map[string]recall.Fact{"msg-red": redFact, "msg-blue": blueFact},
		defaultList: []recall.Fact{redFact, blueFact},
		revoked:     map[string]bool{},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)
	var reasons []recall.FallbackReason
	s.SetRecallFallbackObserver(func(r recall.FallbackReason) { reasons = append(reasons, r) })

	// Turn 1 focuses both build-red and build-blue.
	sim.RegisterReadRoute("recap", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 2}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + bodyRed, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 1, "Give me a recap.")

	// Revoke BOTH agents: exact follow-up must NOT name revoked agents and must clear focus.
	rec.revoked["agent-red"] = true
	rec.revoked["agent-blue"] = true
	sim.RegisterReadRoute("what did they say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "Unavailable.", FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 2, "What did they say exactly?")
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnavailable {
		t.Fatalf("all-revoked multi-source: sources=%+v, want unavailable", srcs)
	}
	if len(caps) == 0 || caps[0].Text != RecallOriginalUnavailableText ||
		strings.Contains(caps[0].Text, "build-red") || strings.Contains(caps[0].Text, "build-blue") {
		t.Fatalf("all-revoked multi-source leaked revoked agent labels: %+v", caps)
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] != recall.FallbackReasonAccessRevoked {
		t.Fatalf("fallback reasons=%+v, want %q", reasons, recall.FallbackReasonAccessRevoked)
	}
	if got := s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("focus should be cleared after all sources revoked, got %+v", got)
	}

	// Re-focus both, then revoke ONLY build-blue -> sole surviving authorized source (build-red) binds cleanly!
	rec.revoked["agent-red"] = false
	rec.revoked["agent-blue"] = false
	_, _ = s5CommitTurn(t, s, epoch, 3, "Give me a recap.")
	rec.revoked["agent-blue"] = true
	sim.RegisterReadRoute("read it all", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + bodyRed, FrameCount: 2}, nil
		},
	})
	srcs3, caps3 := s5CommitTurn(t, s, epoch, 4, "Read it all.")
	if len(srcs3) == 0 || srcs3[len(srcs3)-1].State != AnswerSourceVerified {
		t.Fatalf("one-revoked multi-source: sources=%+v, want verified for surviving source", srcs3)
	}
	if len(caps3) == 0 || !strings.Contains(caps3[0].Text, bodyRed) {
		t.Fatalf("one-revoked multi-source: caption=%+v, want %q", caps3, bodyRed)
	}
}

func TestExactRead_BoundSourceRefNeverMergesUnknownSends(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	redFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: "Red original reply.", Verified: true, MessageID: "msg-red", AgentID: "agent-red",
	}
	rec := &s5TestRecaller{
		byMsgID:     map[string]recall.Fact{"msg-red": redFact},
		defaultList: []recall.Fact{redFact},
		revoked:     map[string]bool{},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// Record an unrelated session-local unknown send to build-blue.
	s.mu.Lock()
	s.recordUnknownSendLocked(DispatchReceipt{
		RequestID: "req-unk-blue",
		Outcome:   ToolOutcomeUnknown,
		Recipient: "build-blue",
		Project:   "blue",
	}, "agent-blue", "Unrelated unknown send body", "build-blue", "blue")
	s.mu.Unlock()

	// Turn 1 focuses build-red (msg-red).
	sim.RegisterReadRoute("recap", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said Red original reply.", FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 1, "Give me a recap.")

	// Revoke agent-red, then issue an exact read whose model args also include
	// a KindSent request for build-blue. Bound SourceRef must stay unavailable
	// and never merge build-blue's unknown send.
	rec.revoked["agent-red"] = true
	sim.RegisterReadRoute("what did they say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{
			{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1, Exact: true},
			{Kind: recall.KindSent, TargetHint: "build-blue", Limit: 1, Exact: true},
		}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "I tried to message build-blue but never got confirmation, so I can't say it was sent.", FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 2, "What did they say exactly?")
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnavailable {
		t.Fatalf("revoked bound exact read merged unknownSends: sources=%+v, want unavailable", srcs)
	}
	if len(caps) == 0 || caps[0].Text != RecallOriginalUnavailableText {
		t.Fatalf("caption=%+v, want %q", caps, RecallOriginalUnavailableText)
	}
}

func TestExactRead_DisplayNameHintAndStrayModelHintCannotBypassFocus(t *testing.T) {
	const focusedBody = "Focused build-red reply."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	redFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: focusedBody, Verified: true, MessageID: "msg-red-focused", AgentID: "agent-red",
	}
	rec := &s5TestRecaller{
		byMsgID:     map[string]recall.Fact{"msg-red-focused": redFact},
		defaultList: []recall.Fact{redFact},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	sim.RegisterReadRoute("recap", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + focusedBody, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 1, "Give me a recap.")

	// Case A: Display-name hint "Build Red" matches slug "build-red" and binds to SourceRef.
	sim.RegisterReadRoute("build red say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Build Red", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + focusedBody, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 2, "What did Build Red say exactly?")
	lastQ := rec.queries[len(rec.queries)-1]
	if lastQ.SourceRef == nil || lastQ.SourceRef.MessageID != "msg-red-focused" {
		t.Fatalf("display-name hint did not bind to focus SourceRef: %+v", lastQ)
	}

	// Case B: Bare "Read it all." where model injects a stray hint "build-blue"
	// must ignore the unmentioned hint and bind strictly to focused build-red!
	sim.RegisterReadRoute("read it all", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-blue", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + focusedBody, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 3, "Read it all.")
	lastQ = rec.queries[len(rec.queries)-1]
	if lastQ.SourceRef == nil || lastQ.SourceRef.MessageID != "msg-red-focused" {
		t.Fatalf("stray model hint bypassed focus binding: %+v", lastQ)
	}
}

func TestExactRead_PreResolvedTurnsRespectRateLimit(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{}
	s, epoch := s5SetupSession(t, sim, disp, rec)
	s.SetRecallTuning(time.Second, time.Minute, 1) // 1 recall read per minute
	var reasons []recall.FallbackReason
	s.SetRecallFallbackObserver(func(r recall.FallbackReason) { reasons = append(reasons, r) })

	sim.RegisterReadRoute("what did they say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "Which one?", FrameCount: 2}, nil
		},
	})
	// First preResolved turn consumes the 1/min allowance.
	_, _ = s5CommitTurn(t, s, epoch, 1, "What did they say exactly?")
	// Second preResolved turn hits the rate limit -> FallbackReasonLookupUnavailable.
	srcs, caps := s5CommitTurn(t, s, epoch, 2, "What did they say exactly?")
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnavailable {
		t.Fatalf("rate-limited preResolved sources=%+v, want unavailable", srcs)
	}
	if len(caps) == 0 || caps[0].Text != RecallOriginalUnavailableText {
		t.Fatalf("rate-limited caption=%+v, want %q", caps, RecallOriginalUnavailableText)
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] != recall.FallbackReasonLookupUnavailable {
		t.Fatalf("fallback reasons=%+v, want %q", reasons, recall.FallbackReasonLookupUnavailable)
	}
}

func TestExactRead_LongOriginalDisclosesOnceAndKeepsSourceCard(t *testing.T) {
	longBody := strings.Repeat("Clarification detail sentence. ", 18) // > 500 chars
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	longFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: strings.TrimSpace(longBody), Verified: true,
		MessageID: "msg-long-1", AgentID: "agent-red",
	}
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{longFact},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)
	var reasons []recall.FallbackReason
	s.SetRecallFallbackObserver(func(r recall.FallbackReason) { reasons = append(reasons, r) })

	sim.RegisterReadRoute("what did build-red say exactly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The build-red agent said " + strings.TrimSpace(longBody), FrameCount: 2}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 1, "What did build-red say exactly?")
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceUnverifiedFallback {
		t.Fatalf("long exact read sources=%+v, want unverified_fallback", srcs)
	}
	if len(srcs[len(srcs)-1].Sources) != 1 || srcs[len(srcs)-1].Sources[0].CardRef == nil ||
		srcs[len(srcs)-1].Sources[0].CardRef.MessageID != "msg-long-1" {
		t.Fatalf("long exact read must keep source card linked: %+v", srcs[len(srcs)-1].Sources)
	}
	if len(caps) != 2 || caps[0].Text != RecallRepeatUnavailableText || caps[1].Text != RecallOriginalTooLongText {
		t.Fatalf("long exact read caption=%+v, want %q", caps, RecallOriginalTooLongText)
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] != recall.FallbackReasonOriginalTooLong {
		t.Fatalf("fallback reasons=%+v, want %q", reasons, recall.FallbackReasonOriginalTooLong)
	}
}

func TestFocusCardAction_AcceptRefusalAndNoSideEffects(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	restoredFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: "Restored reply text.", Verified: true,
		MessageID: "msg-restored", AgentID: "agent-red",
	}
	rec := &s5TestRecaller{
		byMsgID: map[string]recall.Fact{"msg-restored": restoredFact},
		revoked: map[string]bool{},
	}
	// Allow s5TestRecaller to resolve AgentID=="" by MessageID for durable focus.
	durableRec := &durableFocusRecaller{inner: rec}
	s, epoch := s5SetupSession(t, sim, disp, durableRec)

	// 1. Focus on unknown message_id -> focus_unavailable, ledger stays empty, zero playback/sends.
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-does-not-exist",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus unknown): %v", err)
	}
	msgs, frames := s.DrainOutbound()
	if len(frames) != 0 || len(disp.SentDMs()) != 0 {
		t.Fatalf("focus refusal must emit 0 audio frames and 0 sends: frames=%d sends=%d", len(frames), len(disp.SentDMs()))
	}
	var gotErr *SessionErrorMessage
	for _, m := range msgs {
		if e, ok := m.(SessionErrorMessage); ok {
			gotErr = &e
		}
	}
	if gotErr == nil || gotErr.Code != ErrCodeFocusUnavailable || !gotErr.Recoverable {
		t.Fatalf("expected recoverable focus_unavailable error, got %+v", gotErr)
	}
	if got := s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("ledger must remain empty on refusal, got %+v", got)
	}

	// 2. Focus on restored durable card (not in s.replies) -> accepted silently, ledger updated.
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-restored",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus restored): %v", err)
	}
	msgs, frames = s.DrainOutbound()
	if len(msgs) != 0 || len(frames) != 0 {
		t.Fatalf("accepted focus must be silent with 0 frames, got msgs=%+v frames=%d", msgs, len(frames))
	}
	if got := s.FocusedAnswerSources(); len(got) != 1 || got[0].MessageID != "msg-restored" {
		t.Fatalf("ledger = %+v, want msg-restored", got)
	}

	// 3. Refusal on a subsequent unknown focus MUST leave existing ledger unchanged!
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-still-unknown",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus unknown 2): %v", err)
	}
	s.DrainOutbound()
	if got := s.FocusedAnswerSources(); len(got) != 1 || got[0].MessageID != "msg-restored" {
		t.Fatalf("refusal must leave existing focus unchanged, got %+v", got)
	}

	// 4. clear_focus clears ledger silently with zero side effects.
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionClearFocus,
	}); err != nil {
		t.Fatalf("HandleCardAction(clear_focus): %v", err)
	}
	msgs, frames = s.DrainOutbound()
	if len(msgs) != 0 || len(frames) != 0 || len(s.FocusedAnswerSources()) != 0 {
		t.Fatalf("clear_focus failed: msgs=%+v frames=%d focus=%+v", msgs, len(frames), s.FocusedAnswerSources())
	}
}

type durableFocusRecaller struct {
	inner *s5TestRecaller
}

func (d *durableFocusRecaller) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	if q.SourceRef != nil && q.SourceRef.AgentID == "" {
		d.inner.queries = append(d.inner.queries, q)
		if f, ok := d.inner.byMsgID[q.SourceRef.MessageID]; ok && !d.inner.revoked[f.AgentID] {
			return recall.Facts{Status: recall.StatusOK, AsOf: time.Now().UTC(), Facts: []recall.Fact{f}}, nil
		}
		return recall.Facts{Status: recall.StatusEmpty, AsOf: time.Now().UTC()}, nil
	}
	return d.inner.Read(ctx, q)
}

func (d *durableFocusRecaller) CheckAccess(ctx context.Context, facts []recall.Fact) (bool, error) {
	return d.inner.CheckAccess(ctx, facts)
}

func TestExactRead_FirstTurnDirectExplicitExactAndFactQuestionWithExactly(t *testing.T) {
	const hollyBody = "I voted for Tuesday afternoon because Thursday conflicts with the release."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	hollyFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "holly", Project: "poll",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: hollyBody, Verified: true,
		MessageID: "msg-holly-1", AgentID: "agent-holly",
	}
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{hollyFact},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// A newer unrelated reply arrives before Turn 1 (no prior selection/focus).
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-unrelated-newer", Sender: "build-blue", SenderAgentID: "agent-blue",
		Project: "blue", Summary: "Unrelated newer reply.", ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}

	// (1a) First turn: "What exactly did Holly say on the poll?" -> straight to Holly's original words.
	sim.RegisterReadRoute("holly say on the poll", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The holly agent said " + hollyBody, FrameCount: 2}, nil
		},
	})
	srcs1, caps1 := s5CommitTurn(t, s, epoch, 1, "What exactly did Holly say on the poll?")
	if len(srcs1) == 0 || srcs1[len(srcs1)-1].State != AnswerSourceVerified {
		t.Fatalf("first-turn exact: sources=%+v, want verified", srcs1)
	}
	if len(caps1) == 0 || !strings.Contains(caps1[0].Text, hollyBody) {
		t.Fatalf("first-turn exact: caption=%+v, want %q", caps1, hollyBody)
	}

	// (1b) Clear focus, then "What specifically did Holly say on the poll?" -> straight to Holly's original words.
	s.ClearFocus()
	srcs2, caps2 := s5CommitTurn(t, s, epoch, 2, "What specifically did Holly say on the poll?")
	if len(srcs2) == 0 || srcs2[len(srcs2)-1].State != AnswerSourceVerified {
		t.Fatalf("first-turn specifically: sources=%+v, want verified", srcs2)
	}
	if len(caps2) == 0 || !strings.Contains(caps2[0].Text, hollyBody) {
		t.Fatalf("first-turn specifically: caption=%+v, want %q", caps2, hollyBody)
	}

	// (1c) Two replies fit Holly on first turn -> clarify (no content).
	s.ClearFocus()
	hollyFact2 := hollyFact
	hollyFact2.Ref = "f2"
	hollyFact2.MessageID = "msg-holly-2"
	hollyFact2.QuotedText = "Actually Wednesday morning works too."
	rec.defaultList = []recall.Fact{hollyFact, hollyFact2}
	srcs3, caps3 := s5CommitTurn(t, s, epoch, 3, "What exactly did Holly say on the poll?")
	if len(srcs3) == 0 || srcs3[len(srcs3)-1].State != AnswerSourceUnavailable {
		t.Fatalf("two matching replies on direct exact: sources=%+v, want unavailable/clarify", srcs3)
	}
	if len(caps3) != 2 || caps3[0].Text != AmbiguousReceiptFallbackSpokenText || caps3[1].Text != RecallAmbiguousSourceText {
		t.Fatalf("two matching replies caption=%+v, want %q", caps3, RecallAmbiguousSourceText)
	}

	// (2) "How many votes exactly?" -> NOT exact-read mode (Query.Exact == false).
	rec.defaultList = []recall.Fact{hollyFact}
	sim.RegisterReadRoute("how many votes", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The holly agent said " + hollyBody, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 4, "How many votes exactly?")
	lastQ := rec.queries[len(rec.queries)-1]
	if lastQ.Exact {
		t.Fatalf("'How many votes exactly?' must NOT trigger exact-read mode: query=%+v", lastQ)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}

func TestFocusCardAction_LiveReplyRevokedDeniedAndDurableRateLimited(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{
		byMsgID: map[string]recall.Fact{},
		revoked: map[string]bool{},
	}
	durableRec := &durableFocusRecaller{inner: rec}
	s, epoch := s5SetupSession(t, sim, disp, durableRec)

	// Deliver a live reply into s.replies.
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-live-1", Sender: "build-red", SenderAgentID: "agent-red",
		Project: "red", Summary: "Live reply body.", ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}

	// Revoke agent-red AFTER delivery, then send CardActionFocus on live reply.
	rec.revoked["agent-red"] = true
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-live-1",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus revoked live): %v", err)
	}
	msgs, _ = s.DrainOutbound()
	var sawUnavailable bool
	for _, m := range msgs {
		if e, ok := m.(SessionErrorMessage); ok && e.Code == ErrCodeFocusUnavailable && e.Recoverable {
			sawUnavailable = true
		}
	}
	if !sawUnavailable {
		t.Fatalf("expected recoverable focus_unavailable for revoked live reply, got %+v", msgs)
	}
	if got := s.FocusedAnswerSources(); len(got) != 0 {
		t.Fatalf("revoked live reply must not set focus, got %+v", got)
	}

	// Durable focus lookup rate limit: with readsPerMinute=1, second durable
	// lookup must be rejected without calling Recaller.Read.
	s.SetRecallTuning(time.Second, time.Minute, 1)
	_ = s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-durable-1",
	})
	s.DrainOutbound()
	readsAfterFirst := len(rec.queries)
	_ = s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-durable-2",
	})
	msgs, _ = s.DrainOutbound()
	if len(rec.queries) != readsAfterFirst {
		t.Fatalf("rate-limited durable focus must not call Recaller.Read: before=%d after=%d", readsAfterFirst, len(rec.queries))
	}
	sawUnavailable = false
	for _, m := range msgs {
		if e, ok := m.(SessionErrorMessage); ok && e.Code == ErrCodeFocusUnavailable && e.Recoverable {
			sawUnavailable = true
		}
	}
	if !sawUnavailable {
		t.Fatalf("expected recoverable focus_unavailable when durable focus rate-limited, got %+v", msgs)
	}
}

func TestExactRead_UnfocusedFiltersSecondaryRequestsAndPassesTopicTerms(t *testing.T) {
	const hollyBody = "I voted for Tuesday on the poll."
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "holly", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
			QuotedText: hollyBody, Verified: true, MessageID: "msg-holly-poll", AgentID: "agent-holly",
		}},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// Hostile/confused model emits two FactRequests (holly + unmentioned other).
	sim.RegisterReadRoute("holly say on the poll", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{
			{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true},
			{Kind: recall.KindReplies, TargetHint: "other-agent", Limit: 1, Exact: true},
		}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "The holly agent said " + hollyBody, FrameCount: 2}, nil
		},
	})
	_, _ = s5CommitTurn(t, s, epoch, 1, "What exactly did Holly say on the poll?")
	if len(rec.queries) != 1 {
		t.Fatalf("expected 1 query, got %d", len(rec.queries))
	}
	q := rec.queries[0]
	if len(q.Requests) != 1 || q.Requests[0].TargetHint != "holly" {
		t.Fatalf("unmentioned secondary FactRequest was not filtered: %+v", q.Requests)
	}
	if len(q.TopicTerms) != 1 || q.TopicTerms[0] != "poll" {
		t.Fatalf("TopicTerms = %v, want [poll]", q.TopicTerms)
	}
}

func TestSessionHello_AllDefinedCapabilitiesWithinMaxHelloCapabilities(t *testing.T) {
	allCaps := []string{
		CapabilityAutoTurns,
		CapabilityOfferStatusV1,
		CapabilityDiagnosticsV1,
		CapabilityPlayRetryV1,
		CapabilityCatchupRecapV1,
		CapabilityDraft,
		CapabilityContinuity,
		CapabilityRecall,
		CapabilityRecallFocusV1,
		CapabilityDirectAnswers,
		CapabilityReplyRendererV1,
		CapabilityReplyStateV1,
	}
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	s := NewSession(sim, disp, SessionConfig{
		SessionID:     "vs_all_caps",
		RecallAllowed: true,
	})
	s.SetExtSubprotocol(true)
	s.SetAutoTurnsAllowed(true)
	s.SetRecall(&s5TestRecaller{}, true)
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), Capabilities: allCaps,
	})
	if err != nil {
		t.Fatalf("HandleHello with all %d capabilities failed: %v", len(allCaps), err)
	}
	if !ready.HasCapability(CapabilityRecallFocusV1) {
		t.Fatalf("ready.Capabilities = %v, want %q", ready.Capabilities, CapabilityRecallFocusV1)
	}

	// Exceeding MaxHelloCapabilities must still be rejected.
	tooMany := make([]string, MaxHelloCapabilities+1)
	for i := range tooMany {
		tooMany[i] = "cap_" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
	}
	badHello := SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), Capabilities: tooMany,
	}
	if err := badHello.Validate(); err == nil {
		t.Fatalf("expected error for %d capabilities (> %d)", len(tooMany), MaxHelloCapabilities)
	}
}

func TestUtteranceMentionsHint_PunctuationAndPossessives(t *testing.T) {
	cases := []struct {
		name      string
		utterance string
		hint      string
		want      bool
	}{
		{"trailing question mark", "Tell me exactly what was said by build-red?", "build-red", true},
		{"trailing period", "Read the full reply from build-red.", "build-red", true},
		{"comma and exclamation", "Read it all, build-red!", "build-red", true},
		{"ascii possessive", "What was build-red's reply?", "build-red", true},
		{"curly possessive", "Read Holly\u2019s reply verbatim", "holly", true},
		{"quoted hint", `What did "build-red" say exactly?`, "build-red", true},
		{"unicode letters preserved", "Read Jos\u00e9's reply verbatim?", "Jos\u00e9", true},
		{"unicode letters distinct from ascii prefix", "Read Jos's reply verbatim?", "Jos\u00e9", false},
		{"whole-word boundary suffix", "What did hollywood say exactly?", "holly", false},
		{"whole-word boundary plural", "What did hollys say exactly?", "holly", false},
		{"punctuation-only hint", "What did they say?", "...", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := utteranceMentionsHint(tc.utterance, tc.hint); got != tc.want {
				t.Fatalf("utteranceMentionsHint(%q, %q) = %v, want %v", tc.utterance, tc.hint, got, tc.want)
			}
		})
	}
}

func TestExactRead_HintWithPunctuationOrPossessiveResolvesNamedAgentOverUnrelatedFocus(t *testing.T) {
	const (
		blueBody  = "Blue deployment is green."
		hollyBody = "I voted for Tuesday afternoon."
	)
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	blueFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "build-blue", Project: "blue",
		RecordedAt: time.Date(2026, 12, 23, 17, 25, 0, 0, time.UTC),
		QuotedText: blueBody, Verified: true,
		MessageID: "msg-blue-1", AgentID: "agent-blue",
	}
	hollyFact := recall.Fact{
		Ref: "f1", Kind: recall.FactReply, Speaker: "holly", Project: "poll",
		RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
		QuotedText: hollyBody, Verified: true,
		MessageID: "msg-holly-1", AgentID: "agent-holly",
	}
	rec := &s5TestRecaller{
		byMsgID: map[string]recall.Fact{
			"msg-blue-1":  blueFact,
			"msg-holly-1": hollyFact,
		},
		defaultList: []recall.Fact{hollyFact},
	}
	s, epoch := s5SetupSession(t, sim, disp, rec)

	// Focus an unrelated card (build-blue).
	if err := s.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg-blue-1", Sender: "build-blue", SenderAgentID: "agent-blue",
		Project: "blue", Summary: blueBody, ParentVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := s.DrainOutbound()
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			_ = s.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
				Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "test_done",
			})
			s.DrainOutbound()
		}
	}
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-blue-1",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus blue): %v", err)
	}
	s.DrainOutbound()

	// Ask for Holly's exact wording using trailing punctuation.
	sim.RegisterReadRoute("holly", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 1, Exact: true}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			if len(f.Facts) == 1 {
				return SpokenResponse{Text: "The " + f.Facts[0].Speaker + " agent said " + f.Facts[0].QuotedText, FrameCount: 2}, nil
			}
			return SpokenResponse{Text: RecallOriginalUnavailableText, FrameCount: 1}, nil
		},
	})
	srcs, caps := s5CommitTurn(t, s, epoch, 1, "Read it all from Holly?")
	if len(srcs) == 0 || srcs[len(srcs)-1].State != AnswerSourceVerified {
		t.Fatalf("punctuation hint: sources=%+v, want verified", srcs)
	}
	if len(caps) == 0 || !strings.Contains(caps[0].Text, hollyBody) {
		t.Fatalf("punctuation hint: caption=%+v, want %q (not unrelated blue focus)", caps, hollyBody)
	}

	// Re-focus blue, then ask with possessive "Holly's".
	if err := s.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		Action: CardActionFocus, MessageID: "msg-blue-1",
	}); err != nil {
		t.Fatalf("HandleCardAction(focus blue): %v", err)
	}
	s.DrainOutbound()
	srcs2, caps2 := s5CommitTurn(t, s, epoch, 2, "Read Holly's reply verbatim.")
	if len(srcs2) == 0 || srcs2[len(srcs2)-1].State != AnswerSourceVerified {
		t.Fatalf("possessive hint: sources=%+v, want verified", srcs2)
	}
	if len(caps2) == 0 || !strings.Contains(caps2[0].Text, hollyBody) {
		t.Fatalf("possessive hint: caption=%+v, want %q (not unrelated blue focus)", caps2, hollyBody)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}
