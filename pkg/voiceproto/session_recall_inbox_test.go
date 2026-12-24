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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// inboxRecaller serves a canned Inbox read and records every call. CheckAccess
// answers the Inbox sentinel only; it has no write method.
type inboxRecaller struct {
	mu          sync.Mutex
	facts       recall.Facts
	readErr     error
	reads       int
	queries     []recall.Query
	accessCalls int
	accessFacts [][]recall.Fact
	allow       bool
	delay       time.Duration
}

func (r *inboxRecaller) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	r.reads++
	r.queries = append(r.queries, q)
	f, err, d := r.facts, r.readErr, r.delay
	r.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return recall.Facts{}, ctx.Err()
		}
	}
	return f, err
}

func (r *inboxRecaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accessCalls++
	r.accessFacts = append(r.accessFacts, facts)
	return r.allow, nil
}

func seededInbox(t *testing.T) recall.Facts {
	t.Helper()
	ok := func(n int) recall.InboxSource { return recall.InboxSource{State: "ok", Count: n} }
	sum := recall.ProjectInbox(recall.InboxRaw{
		GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC),
		Total:       7,
		Sources: map[string]recall.InboxSource{
			recall.InboxSrcDecisions: ok(2), recall.InboxSrcAgentSecrets: ok(0), recall.InboxSrcAgentExecutions: ok(0),
			recall.InboxSrcWaiting: ok(0), recall.InboxSrcPendingSecrets: ok(0), recall.InboxSrcChat: ok(3),
			recall.InboxSrcReviews: {State: "ok", HasToAddress: true, ToAddress: 1, HasRequested: true, Requested: 1},
		},
	})
	return recall.Facts{Status: recall.StatusOK, AsOf: sum.GeneratedAt, Inbox: &sum}
}

type inboxRig struct {
	sess  *Session
	rec   *inboxRecaller
	sim   *SimProvider
	disp  *SimDispatcher
	epoch uint64
	n     int
	ready SessionReadyMessage
}

type inboxRigOpts struct {
	ext        bool
	helloCaps  []string
	kinds      []recall.Kind
	negotiated bool
	answer     func(recall.Facts) (SpokenResponse, error)
}

func newInboxRig(t *testing.T, facts recall.Facts, o inboxRigOpts) *inboxRig {
	t.Helper()
	sim := NewSimProvider()
	script := InboxReadScript()
	if o.answer != nil {
		script.Answer = o.answer
	}
	sim.RegisterReadRoute("what needs my attention", script)
	sim.RegisterReadRoute("which voice replies", script)
	sim.RegisterReadRoute("replies from designer", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
	})
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	sess := NewSession(sim, disp, SessionConfig{SessionID: "vs_inbox_0001", FeedCorrelation: true})
	sess.SetExtSubprotocol(o.ext)
	rec := &inboxRecaller{facts: facts, allow: true}
	sess.SetRecall(rec, o.negotiated)
	sess.SetReadKinds(o.kinds)
	sess.SetRecallTuning(0, time.Hour, 0)
	caps := append([]string{CapabilityRecall}, o.helloCaps...)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: caps,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	return &inboxRig{sess: sess, rec: rec, sim: sim, disp: disp, epoch: ready.Epoch, ready: ready}
}

func (r *inboxRig) ask(t *testing.T, transcript string) ([]Message, []AudioFrame) {
	t.Helper()
	r.n++
	utt := "utt_inbox_" + string(rune('a'+r.n))
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+utt, transcript); err != nil {
		t.Fatal(err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.n), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		var se *ProviderStageError
		if !errors.As(err, &se) || !se.Handled {
			t.Fatal(err)
		}
	}
	return r.sess.DrainOutbound()
}

func inboxOnly() inboxRigOpts {
	return inboxRigOpts{ext: true, helloCaps: []string{CapabilityInboxReadV1}, kinds: []recall.Kind{recall.KindInbox}, negotiated: true}
}

func assertNoWrites(t *testing.T, r *inboxRig, msgs []Message) {
	t.Helper()
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("inbox read sent %d DMs, want 0", n)
	}
	for _, m := range msgs {
		switch v := m.(type) {
		case ToolResultMessage:
			t.Fatalf("inbox answer produced a tool.result: %+v", v)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", v)
		}
	}
}

func TestInbox_SeededScenarioVerifiedSpokenAndCaptionedIdentically(t *testing.T) {
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	if !r.ready.HasCapability(CapabilityInboxReadV1) || !r.ready.HasCapability(CapabilityRecall) {
		t.Fatalf("ready capabilities = %v", r.ready.Capabilities)
	}
	msgs, frames := r.ask(t, "what needs my attention?")
	assertNoWrites(t, r, msgs)

	srcs := answerSources(msgs)
	if len(srcs) != 1 {
		t.Fatalf("answer.source = %+v", srcs)
	}
	a := srcs[0]
	if a.State != AnswerSourceVerified || a.AnswerKind != AnswerKindInbox || a.Inbox == nil || a.Reason != "" {
		t.Fatalf("answer.source = %+v", a)
	}
	if err := a.Validate(); err != nil {
		t.Fatalf("emitted frame fails its own validator: %v", err)
	}
	if len(a.Sources) != 1 || a.Sources[0].Kind != SourceKindHub || a.Sources[0].Label != "Scion Inbox" {
		t.Fatalf("sources = %+v", a.Sources)
	}
	want := "Two decisions need you. One review needs your response. You've been asked to review one item. Three unread conversations."
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != want {
		t.Fatalf("captions = %q", caps)
	}
	if len(frames) == 0 {
		t.Fatal("a guard-approved Inbox answer is spoken")
	}
	counts := map[string]int{}
	for _, g := range a.Inbox.Groups {
		counts[g.ID] = g.Count
	}
	if counts["decisions"] != 2 || counts["reviews_to_address"] != 1 || counts["reviews_requested"] != 1 || counts["unread_conversations"] != 3 || a.Inbox.Total != 7 || a.Inbox.Partial {
		t.Fatalf("inbox = %+v", a.Inbox)
	}
	// One read of exactly the closed request, one access recheck of the
	// content-free sentinel, nothing else.
	if r.rec.reads != 1 || len(r.rec.queries[0].Requests) != 1 || r.rec.queries[0].Requests[0] != (recall.FactRequest{Kind: recall.KindInbox}) {
		t.Fatalf("reads=%d queries=%+v", r.rec.reads, r.rec.queries)
	}
	if r.rec.accessCalls != 1 || len(r.rec.accessFacts[0]) != 1 || r.rec.accessFacts[0][0].Kind != recall.FactInbox || r.rec.accessFacts[0][0].AgentID != "" || r.rec.accessFacts[0][0].QuotedText != "" {
		t.Fatalf("access = %+v", r.rec.accessFacts)
	}
	// The provider saw only the closed payload.
	obs := r.sim.ReadsObserved()
	if len(obs) != 1 || obs[0].Inbox == nil {
		t.Fatalf("observed = %+v", obs)
	}
	raw, _ := json.Marshal(obs[0].ModelPayload())
	if strings.Contains(string(raw), "agentIds") || strings.Contains(string(raw), "expires") {
		t.Fatalf("payload = %s", raw)
	}
}

func TestInbox_NotAnsweredFromVoiceReplyQueue(t *testing.T) {
	// The Voice reply queue (5 pending replies) is not an input; a question
	// about it, named in a trusted transcript, is refused before any read.
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	msgs, frames := r.ask(t, "which voice replies haven't played?")
	assertNoWrites(t, r, msgs)
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceUnavailable || a[0].Reason != AnswerReasonUnavailableHere || a[0].Inbox != nil || len(a[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v", a)
	}
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != InboxReplyQueueText || strings.Contains(caps[0], "decision") {
		t.Fatalf("captions = %q", caps)
	}
	if r.rec.reads != 0 || len(frames) != 0 {
		t.Fatalf("reads=%d frames=%d, want no read and no audio", r.rec.reads, len(frames))
	}
}

func TestInbox_PartialAndClearAreNeverConfused(t *testing.T) {
	mk := func(chat recall.InboxSource, total int, decisions int) recall.Facts {
		ok := func(n int) recall.InboxSource { return recall.InboxSource{State: "ok", Count: n} }
		sum := recall.ProjectInbox(recall.InboxRaw{
			GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC), Total: total,
			Sources: map[string]recall.InboxSource{
				recall.InboxSrcDecisions: ok(decisions), recall.InboxSrcAgentSecrets: ok(0), recall.InboxSrcAgentExecutions: ok(0),
				recall.InboxSrcWaiting: ok(0), recall.InboxSrcPendingSecrets: ok(0), recall.InboxSrcChat: chat,
				recall.InboxSrcReviews: {State: "ok", HasToAddress: true, HasRequested: true},
			},
		})
		return recall.Facts{Status: recall.StatusOK, AsOf: sum.GeneratedAt, Inbox: &sum}
	}
	t.Run("chat timed out, rest zero", func(t *testing.T) {
		r := newInboxRig(t, mk(recall.InboxSource{State: "error", TimedOut: true}, 0, 0), inboxOnly())
		msgs, _ := r.ask(t, "what needs my attention")
		a := answerSources(msgs)[0]
		if a.State != AnswerSourceVerified || a.Inbox == nil || !a.Inbox.Partial || a.Inbox.Complete {
			t.Fatalf("answer.source = %+v", a)
		}
		if got := assistantCaptions(msgs)[0]; got != "I couldn't check chat. Nothing else is pending." {
			t.Fatalf("caption = %q", got)
		}
	})
	t.Run("data plus failed chat", func(t *testing.T) {
		r := newInboxRig(t, mk(recall.InboxSource{State: "error"}, 2, 2), inboxOnly())
		msgs, _ := r.ask(t, "what needs my attention")
		if got := assistantCaptions(msgs)[0]; got != "Two decisions need you. I couldn't check chat." {
			t.Fatalf("caption = %q", got)
		}
	})
	t.Run("complete zero is clear", func(t *testing.T) {
		r := newInboxRig(t, mk(recall.InboxSource{State: "ok"}, 0, 0), inboxOnly())
		msgs, _ := r.ask(t, "what needs my attention")
		a := answerSources(msgs)[0]
		if a.State != AnswerSourceVerified || !a.Inbox.Complete || a.Inbox.Total != 0 {
			t.Fatalf("answer.source = %+v", a)
		}
		if got := assistantCaptions(msgs)[0]; got != recall.InboxClearText {
			t.Fatalf("caption = %q", got)
		}
	})
	t.Run("model claims caught up on a partial read", func(t *testing.T) {
		o := inboxOnly()
		o.answer = func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "You're all caught up.", FrameCount: 4}, nil
		}
		r := newInboxRig(t, mk(recall.InboxSource{State: "error", TimedOut: true}, 0, 0), o)
		msgs, frames := r.ask(t, "what needs my attention")
		a := answerSources(msgs)[0]
		if a.State != AnswerSourceUnverifiedFallback || a.Inbox == nil {
			t.Fatalf("answer.source = %+v", a)
		}
		if got := assistantCaptions(msgs)[0]; got != "I couldn't check chat. Nothing else is pending." {
			t.Fatalf("fallback caption = %q", got)
		}
		if len(frames) != 0 {
			t.Fatal("a rejected model answer must be caption-only")
		}
	})
}

func TestInbox_NonOKResultsCarryNoCounts(t *testing.T) {
	for name, tc := range map[string]struct {
		facts  recall.Facts
		err    error
		state  AnswerSourceState
		reason AnswerReason
		text   string
	}{
		"denied":      {recall.Facts{Status: recall.StatusUnavailable, Reason: "unavailable_here"}, nil, AnswerSourceUnavailable, AnswerReasonUnavailableHere, InboxUnavailableHereText},
		"read failed": {recall.Facts{}, errors.New("boom"), AnswerSourceUnavailable, AnswerReasonReadFailed, InboxReadFailedText},
		"timeout":     {recall.Facts{Status: recall.StatusTimeout}, nil, AnswerSourceLookupTimeout, "", RecallTimeoutText},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInboxRig(t, tc.facts, inboxOnly())
			r.rec.readErr = tc.err
			msgs, frames := r.ask(t, "what needs my attention")
			assertNoWrites(t, r, msgs)
			a := answerSources(msgs)
			if len(a) != 1 || a[0].State != tc.state || a[0].Reason != tc.reason || a[0].AnswerKind != AnswerKindInbox ||
				a[0].Inbox != nil || len(a[0].Sources) != 0 {
				t.Fatalf("answer.source = %+v", a)
			}
			if err := a[0].Validate(); err != nil {
				t.Fatal(err)
			}
			if got := assistantCaptions(msgs); len(got) != 1 || got[0] != tc.text {
				t.Fatalf("captions = %q", got)
			}
			if len(frames) != 0 || r.rec.accessCalls != 0 {
				t.Fatalf("frames=%d access=%d", len(frames), r.rec.accessCalls)
			}
		})
	}
}

func TestInbox_AllGroupsFailedIsReadFailedNotClear(t *testing.T) {
	sum := recall.ProjectInbox(recall.InboxRaw{GeneratedAt: time.Now(), Sources: map[string]recall.InboxSource{}})
	r := newInboxRig(t, recall.Facts{Status: recall.StatusOK, Inbox: &sum, AsOf: time.Now()}, inboxOnly())
	msgs, _ := r.ask(t, "what needs my attention")
	a := answerSources(msgs)[0]
	if a.State != AnswerSourceUnavailable || a.Reason != AnswerReasonReadFailed || a.Inbox != nil {
		t.Fatalf("answer.source = %+v", a)
	}
}

func TestInbox_AccessLostBeforePlaybackDropsAudioAndCounts(t *testing.T) {
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	r.rec.allow = false
	msgs, frames := r.ask(t, "what needs my attention")
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceAccessChanged || a[0].Inbox != nil || len(a[0].Sources) != 0 || a[0].AnswerKind != AnswerKindInbox {
		t.Fatalf("answer.source = %+v", a)
	}
	if got := assistantCaptions(msgs); len(got) != 1 || got[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q", got)
	}
	if len(frames) != 0 {
		t.Fatal("audio must be dropped")
	}
}

func TestInbox_ReadDisabledModelCallsKindNotEnabled(t *testing.T) {
	// Legacy-only session; the model proposes inbox anyway (stale instructions).
	o := inboxRigOpts{ext: true, helloCaps: []string{CapabilityInboxReadV1}, negotiated: true}
	r := newInboxRig(t, seededInbox(t), o)
	if r.ready.HasCapability(CapabilityInboxReadV1) {
		t.Fatal("inbox_read_v1 echoed although the Hub did not enable the kind")
	}
	msgs, frames := r.ask(t, "what needs my attention")
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceUnavailable || a[0].Inbox != nil {
		t.Fatalf("answer.source = %+v", a)
	}
	if r.rec.reads != 0 || len(frames) != 0 {
		t.Fatalf("reads=%d frames=%d", r.rec.reads, len(frames))
	}
}

func TestInbox_AdapterRefusalIsReadDisabledAnswer(t *testing.T) {
	// The provider refuses to plan a kind the session did not declare.
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	r.sim.SetReadKinds([]recall.Kind{recall.KindReplies})
	msgs, _ := r.ask(t, "what needs my attention")
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceUnavailable || a[0].Reason != AnswerReasonUnavailableHere || a[0].AnswerKind != AnswerKindInbox {
		t.Fatalf("answer.source = %+v", a)
	}
	if got := assistantCaptions(msgs); len(got) != 1 || got[0] != InboxUnavailableHereText {
		t.Fatalf("captions = %q", got)
	}
	if r.rec.reads != 0 {
		t.Fatal("a refused kind must never reach the Hub")
	}
}

func TestInbox_LegacyKindRefusedWhenOnlyInboxEnabled(t *testing.T) {
	// Only the inbox kind enabled: the reply kinds never read.
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	msgs, _ := r.ask(t, "replies from designer please")
	if r.rec.reads != 0 {
		t.Fatalf("reads = %d: a legacy kind must not read when only inbox is enabled", r.rec.reads)
	}
	a := answerSources(msgs)
	if len(a) != 1 || a[0].State != AnswerSourceUnavailable || a[0].Inbox != nil || a[0].Reason != "" {
		t.Fatalf("answer.source = %+v", a)
	}
}

func TestInbox_OldPeersAndNonExtNeverSeeInbox(t *testing.T) {
	for name, o := range map[string]inboxRigOpts{
		"ext without inbox_read_v1 in hello": {ext: true, kinds: []recall.Kind{recall.KindInbox}, negotiated: true},
		"non-ext with inbox_read_v1":         {ext: false, helloCaps: []string{CapabilityInboxReadV1}, kinds: []recall.Kind{recall.KindInbox}, negotiated: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInboxRig(t, seededInbox(t), o)
			if r.ready.HasCapability(CapabilityInboxReadV1) {
				t.Fatalf("ready capabilities = %v", r.ready.Capabilities)
			}
			if raw, _ := json.Marshal(r.ready); strings.Contains(string(raw), "inbox_read") {
				t.Fatalf("ready frame mentions inbox: %s", raw)
			}
			if r.sess.InboxReadNegotiated() {
				t.Fatal("inbox negotiated")
			}
			msgs, frames := r.ask(t, "what needs my attention")
			if r.rec.reads != 0 || len(frames) != 0 {
				t.Fatalf("reads=%d frames=%d", r.rec.reads, len(frames))
			}
			for _, a := range answerSources(msgs) {
				if a.Inbox != nil || a.AnswerKind == AnswerKindInbox || a.Reason != "" {
					t.Fatalf("old peer received an inbox answer: %+v", a)
				}
			}
		})
	}
}

func TestInbox_ReadyFrameStaysValidWithEveryCapability(t *testing.T) {
	// MaxHelloCapabilities was 8 and the ext ready echo can list more than that.
	caps := []string{CapabilityAutoTurns, CapabilityOfferStatusV1, CapabilityDiagnosticsV1, CapabilityPlayRetryV1, CapabilityCatchupRecapV1,
		CapabilityDraft, CapabilityDirectAnswers, CapabilityReplyRendererV1, CapabilityContinuity, CapabilityRecall, CapabilityMemory, CapabilityInboxReadV1}
	ready := SessionReadyMessage{V: ProtocolVersion, Type: TypeSessionReady, SessionID: "s", Epoch: 1, Audio: DefaultAudioFormat(),
		CreditWindowFrames: 12, IdleTimeoutMs: 60000, Capabilities: caps}
	if err := ready.Validate(); err != nil {
		t.Fatalf("a 12-capability ready frame must validate: %v", err)
	}
	if MaxHelloCapabilities != 24 {
		t.Fatalf("MaxHelloCapabilities = %d, want 24", MaxHelloCapabilities)
	}
	ready.Capabilities = slices.Repeat([]string{"c"}, MaxHelloCapabilities+1)
	if ready.Validate() == nil {
		t.Fatal("more than 24 capabilities must be rejected")
	}
	hello := SessionHelloMessage{V: 1, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: slices.Repeat([]string{"c"}, MaxHelloCapabilities+1)}
	if hello.Validate() == nil {
		t.Fatal("hello with more than 24 capabilities must be rejected")
	}
}

func TestAnswerSourceValidate_InboxAndReason(t *testing.T) {
	asOf := time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC)
	groups := func() []InboxGroupCount {
		var g []InboxGroupCount
		for _, id := range recall.InboxGroupIDs() {
			g = append(g, InboxGroupCount{ID: string(id), State: "ok"})
		}
		return g
	}
	good := func() AnswerSourceMessage {
		return AnswerSourceMessage{
			V: 1, Type: TypeAnswerSource, Epoch: 1, UtteranceID: "u", State: AnswerSourceVerified, AnswerKind: AnswerKindInbox, AsOf: asOf,
			Sources: []AnswerSource{{Ref: "i1", Kind: SourceKindHub, Label: "Scion Inbox", RecordedAt: asOf}},
			Inbox:   &AnswerInbox{GeneratedAt: asOf, Complete: true, Href: recall.InboxHref, Groups: groups()},
		}
	}
	if err := good().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*AnswerSourceMessage){
		"bad href":     func(m *AnswerSourceMessage) { m.Inbox.Href = "/elsewhere" },
		"seven groups": func(m *AnswerSourceMessage) { m.Inbox.Groups = m.Inbox.Groups[:7] },
		"swapped ids": func(m *AnswerSourceMessage) {
			m.Inbox.Groups[0], m.Inbox.Groups[1] = m.Inbox.Groups[1], m.Inbox.Groups[0]
		},
		"non-ok with count":    func(m *AnswerSourceMessage) { m.Inbox.Groups[3].State, m.Inbox.Groups[3].Count = "failed", 2 },
		"non-ok capped":        func(m *AnswerSourceMessage) { m.Inbox.Groups[3].State, m.Inbox.Groups[3].Capped = "timed_out", true },
		"bad state":            func(m *AnswerSourceMessage) { m.Inbox.Groups[0].State = "weird" },
		"count too large":      func(m *AnswerSourceMessage) { m.Inbox.Groups[0].Count = recall.MaxInboxCount + 1 },
		"inbox on wrong kind":  func(m *AnswerSourceMessage) { m.AnswerKind = AnswerKindRecall },
		"inbox on unavailable": func(m *AnswerSourceMessage) { m.State = AnswerSourceUnavailable; m.Sources = nil },
		"missing inbox object": func(m *AnswerSourceMessage) { m.Inbox = nil },
		"reason on verified":   func(m *AnswerSourceMessage) { m.Reason = AnswerReasonReadFailed },
		"unknown reason": func(m *AnswerSourceMessage) {
			m.State = AnswerSourceUnavailable
			m.Inbox, m.Sources, m.Reason = nil, nil, "nope"
		},
		"zero generated_at": func(m *AnswerSourceMessage) { m.Inbox.GeneratedAt = time.Time{} },
	} {
		m := good()
		mut(&m)
		if m.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	un := AnswerSourceMessage{V: 1, Type: TypeAnswerSource, Epoch: 1, UtteranceID: "u", State: AnswerSourceUnavailable, AnswerKind: AnswerKindInbox, Reason: AnswerReasonUnavailableHere, AsOf: asOf}
	if err := un.Validate(); err != nil {
		t.Fatal(err)
	}
	// Legacy frames stay byte-identical: no new keys without an inbox answer.
	legacy := AnswerSourceMessage{V: 1, Type: TypeAnswerSource, Epoch: 1, UtteranceID: "u", State: AnswerSourceUnavailable, AnswerKind: AnswerKindRecall, AsOf: asOf}
	raw, _ := json.Marshal(legacy)
	if strings.Contains(string(raw), "reason") || strings.Contains(string(raw), `"inbox"`) {
		t.Fatalf("legacy frame grew keys: %s", raw)
	}
}

func TestAnswerInboxWireKeySet(t *testing.T) {
	raw, err := json.Marshal(AnswerInbox{GeneratedAt: time.Now(), Groups: []InboxGroupCount{{ID: "decisions", State: "ok"}}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	var got []string
	for k := range m {
		got = append(got, k)
	}
	slices.Sort(got)
	if want := []string{"complete", "generated_at", "groups", "href", "partial", "total", "total_capped"}; !slices.Equal(got, want) {
		t.Fatalf("answer.source.inbox keys = %v, want %v", got, want)
	}
	var g map[string]json.RawMessage
	var groups []json.RawMessage
	_ = json.Unmarshal(m["groups"], &groups)
	_ = json.Unmarshal(groups[0], &g)
	var gk []string
	for k := range g {
		gk = append(gk, k)
	}
	slices.Sort(gk)
	if want := []string{"capped", "count", "id", "state"}; !slices.Equal(gk, want) {
		t.Fatalf("group keys = %v, want %v", gk, want)
	}
}

// An exact-wording phrasing must not turn the solo Inbox read into a focused
// verbatim-reply read: no focus binding, no needs-target fallback, Exact unset.
func TestInbox_ExactPhrasingDoesNotRouteThroughFocusedReplyBinding(t *testing.T) {
	r := newInboxRig(t, seededInbox(t), inboxOnly())
	msgs, _ := r.ask(t, "read it all exactly, what needs my attention?")
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified || srcs[0].AnswerKind != AnswerKindInbox {
		t.Fatalf("answer.source = %+v", srcs)
	}
	if r.rec.reads != 1 || r.rec.queries[0].Exact {
		t.Fatalf("reads=%d queries=%+v", r.rec.reads, r.rec.queries)
	}
}

// A peer that did not negotiate inbox_read_v1 never receives an Inbox-shaped
// frame, even when the model calls the inbox kind anyway: the answer is the
// plain legacy unavailable outcome with the legacy caption.
func TestInbox_UnnegotiatedPeersGetLegacyShapedUnavailable(t *testing.T) {
	peers := map[string]inboxRigOpts{
		"ext without inbox_read_v1": {ext: true, kinds: recall.LegacyKinds(), negotiated: true},
		"non-ext recall peer":       {ext: false, helloCaps: []string{CapabilityInboxReadV1}, kinds: recall.LegacyKinds(), negotiated: true},
	}
	paths := map[string]func(*inboxRig){
		"session kind gate": func(*inboxRig) {},
		"adapter refusal":   func(r *inboxRig) { r.sim.SetReadKinds([]recall.Kind{recall.KindReplies}) },
	}
	for peer, o := range peers {
		for path, setup := range paths {
			t.Run(peer+"/"+path, func(t *testing.T) {
				r := newInboxRig(t, seededInbox(t), o)
				if r.ready.HasCapability(CapabilityInboxReadV1) {
					t.Fatal("inbox_read_v1 must not be echoed")
				}
				setup(r)
				msgs, frames := r.ask(t, "what needs my attention")
				srcs := answerSources(msgs)
				if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable {
					t.Fatalf("answer.source = %+v", srcs)
				}
				raw, err := json.Marshal(srcs[0])
				if err != nil {
					t.Fatal(err)
				}
				for _, banned := range []string{`"inbox"`, `"reason"`} {
					if strings.Contains(string(raw), banned) {
						t.Fatalf("frame leaks %s to an un-negotiated peer: %s", banned, raw)
					}
				}
				if srcs[0].AnswerKind == AnswerKindInbox || srcs[0].Inbox != nil || srcs[0].Reason != "" {
					t.Fatalf("answer.source = %+v", srcs[0])
				}
				if got := assistantCaptions(msgs); len(got) != 1 || got[0] != RecallUnavailableText {
					t.Fatalf("captions = %q", got)
				}
				if r.rec.reads != 0 || len(frames) != 0 {
					t.Fatalf("reads=%d frames=%d", r.rec.reads, len(frames))
				}
			})
		}
	}
}
