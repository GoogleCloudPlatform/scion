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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

type stubProactiveTriager struct {
	mu               sync.Mutex
	detail           ProactiveSourceDetail
	detailErr        error
	deferErr         error
	dismissErr       error
	readCalls        int
	lastReadUpdateID string
	deferCalls       int
	dismissCalls     int
	lastDeferRev     int64
	lastDeferMod     string
	lastDismRev      int64
}

func (s *stubProactiveTriager) CheckAndReadUpdate(_ context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readCalls++
	s.lastReadUpdateID = ref.UpdateID
	return s.detail, s.detailErr
}

func (s *stubProactiveTriager) DeferUpdate(_ context.Context, _ string, expectedRevision int64, mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deferCalls++
	s.lastDeferRev = expectedRevision
	s.lastDeferMod = mode
	return s.deferErr
}

func (s *stubProactiveTriager) DismissUpdate(_ context.Context, _ string, expectedRevision int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dismissCalls++
	s.lastDismRev = expectedRevision
	return s.dismissErr
}

// memoryProposingProvider wraps SimProvider and emits a ProposeMemoryCall on
// every utterance to prove proactive triage blocks #12551 memory writes.
type memoryProposingProvider struct {
	*SimProvider
}

func (p memoryProposingProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	plan, err := p.SimProvider.PlanUtterance(ctx, req)
	if err != nil {
		return plan, err
	}
	plan.ProposeMemoryCall = &memory.ProposeMemoryCall{
		ProviderToolCallID: "mem-call-1",
		RequestID:          req.RequestID,
		Kind:               "fact",
		Key:                "proactive_note",
		Value:              "Build failed",
		ScopeHint:          "global",
	}
	return plan, nil
}

func testTriageDirectory() []DirectoryAgent {
	return []DirectoryAgent{
		{AgentID: "agent-build", DisplayName: "Build", Project: "Atlas", Allowed: true},
		{AgentID: "agent-design", DisplayName: "Design", Project: "Atlas", Allowed: true},
	}
}

func newProactiveTriageTestSession(t *testing.T, provider Provider, dispatcher Dispatcher) (*Session, *stubProactiveTriager) {
	t.Helper()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sess := NewSession(provider, dispatcher, SessionConfig{
		SessionID:            "sess-triage-1",
		UserID:               "user-1",
		Clock:                func() time.Time { return now },
		Directory:            testTriageDirectory(),
		EnforcePreSendGround: true,
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)

	triager := &stubProactiveTriager{
		detail: ProactiveSourceDetail{
			Allowed:    true,
			Sender:     "Build",
			Project:    "Atlas",
			Category:   "blocker",
			Summary:    "The release is blocked on a failing test.",
			DetailText: "Auth integration suite failed on token refresh timeout.",
		},
	}
	sess.SetProactiveTriager(triager)

	hello := SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Capabilities: []string{CapabilityProactive, CapabilityDraft},
		Audio:        DefaultAudioFormat(),
	}
	if _, err := sess.HandleHello(context.Background(), hello); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()
	return sess, triager
}

func runTranscriptTurn(t *testing.T, sess *Session, uttID, transcript string) []Message {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       sess.Epoch(),
		UtteranceID: uttID,
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req-"+uttID, transcript); err != nil {
		t.Fatalf("HandleInputStart(%q): %v", transcript, err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       sess.Epoch(),
		UtteranceID: uttID,
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(%q): %v", transcript, err)
	}
	msgs, _ := sess.DrainOutbound()
	return msgs
}

func extractCaptions(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok {
			out = append(out, c.Text)
		}
	}
	return out
}

func TestProactiveTriage_FocusIsolationAndUnheardNeverSetsActive(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)

	sess.SetPrimaryFocus(PrimaryFocusRef{
		Label:   "Design",
		Topic:   "the mockup",
		AgentID: "agent-design",
		Project: "Atlas",
	})

	// Unheard background update never sets activeUpdateRef.
	if _, ok := sess.ActiveUpdateRef(); ok {
		t.Fatal("expected no activeUpdateRef before any update is presented or spoken")
	}

	// Speaking/presenting a proactive update sets activeUpdateRef without
	// overwriting primaryFocus.
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-1",
		Revision:      2,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       "The release is blocked on a failing test.",
	})

	pf, ok := sess.PrimaryFocus()
	if !ok || pf.Label != "Design" || pf.Topic != "the mockup" {
		t.Fatalf("primaryFocus clobbered: %+v (ok=%v)", pf, ok)
	}
	au, ok := sess.ActiveUpdateRef()
	if !ok || au.UpdateID != "upd-1" {
		t.Fatalf("activeUpdateRef = %+v (ok=%v), want upd-1", au, ok)
	}

	// "Back to the mockup" clears activeUpdateRef and restores primaryFocus.
	msgs := runTranscriptTurn(t, sess, "utt-back", "Back to the mockup")
	if _, ok := sess.ActiveUpdateRef(); ok {
		t.Fatal("expected activeUpdateRef cleared after 'Back to the mockup'")
	}
	pf, ok = sess.PrimaryFocus()
	if !ok || pf.Label != "Design" || pf.Topic != "the mockup" {
		t.Fatalf("primaryFocus lost after return: %+v", pf)
	}
	caps := strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "Back to the mockup.") {
		t.Fatalf("captions = %q, want 'Back to the mockup.'", caps)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(disp.SentDMs()))
	}
}

func TestProactiveTriage_WhatFailed_ReadRecallAndLacksDetail(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, sim, disp)

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-1",
		Revision:      2,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       "The release is blocked on a failing test.",
	})

	// 1. Report has detail -> speaks attributed summary, zero sends.
	msgs := runTranscriptTurn(t, sess, "utt-1", "What failed?")
	if triager.readCalls != 1 {
		t.Fatalf("readCalls = %d, want 1", triager.readCalls)
	}
	caps := strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "From Build: Auth integration suite failed on token refresh timeout.") {
		t.Fatalf("captions = %q, want attributed detail", caps)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends on 'What failed?', got %d", len(disp.SentDMs()))
	}

	// 2. Report lacks detail -> offers to ask Build without sending.
	triager.detail.LacksDetail = true
	msgs = runTranscriptTurn(t, sess, "utt-2", "What failed?")
	caps = strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "The report doesn't list the failing test. Want me to ask Build?") {
		t.Fatalf("captions = %q, want lacks-detail offer", caps)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends when offering to ask Build, got %d", len(disp.SentDMs()))
	}
}

func TestProactiveTriage_AmbiguousPresentedUpdatesAsksWhichOne(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, sim, disp)

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-1", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-2", Revision: 1, Sender: "QA", Project: "Atlas", Category: "blocker",
	})

	msgs := runTranscriptTurn(t, sess, "utt-ambig", "What failed?")
	if triager.readCalls != 0 {
		t.Fatalf("expected 0 reads on ambiguous intent, got %d", triager.readCalls)
	}
	caps := strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "Which update do you mean") || !strings.Contains(caps, "Build") || !strings.Contains(caps, "QA") {
		t.Fatalf("captions = %q, want clarification asking Build or QA", caps)
	}
}

func TestProactiveTriage_LaterAndDismissWithRevisionCheck(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, sim, disp)

	sess.SetPrimaryFocus(PrimaryFocusRef{Label: "Design", Topic: "the mockup"})
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-1", Revision: 3, Sender: "Build", Project: "Atlas", Category: "blocker",
	})

	// "Later"
	msgs := runTranscriptTurn(t, sess, "utt-later", "Later")
	if triager.deferCalls != 1 || triager.lastDeferRev != 3 || triager.lastDeferMod != "next_session" {
		t.Fatalf("defer = (calls=%d rev=%d mode=%q), want (1, 3, next_session)",
			triager.deferCalls, triager.lastDeferRev, triager.lastDeferMod)
	}
	if _, ok := sess.ActiveUpdateRef(); ok {
		t.Fatal("expected activeUpdateRef cleared after Later")
	}
	if pf, ok := sess.PrimaryFocus(); !ok || pf.Label != "Design" {
		t.Fatalf("expected primaryFocus Design preserved, got %+v", pf)
	}
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "Deferred Build's update.") {
		t.Fatalf("captions = %q, want deferred ack", caps)
	}

	// "Dismiss that update"
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-2", Revision: 5, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	msgs = runTranscriptTurn(t, sess, "utt-dismiss", "Dismiss that update")
	if triager.dismissCalls != 1 || triager.lastDismRev != 5 {
		t.Fatalf("dismiss = (calls=%d rev=%d), want (1, 5)", triager.dismissCalls, triager.lastDismRev)
	}
	if _, ok := sess.ActiveUpdateRef(); ok {
		t.Fatal("expected activeUpdateRef cleared after Dismiss")
	}
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "Dismissed.") {
		t.Fatalf("captions = %q, want Dismissed.", caps)
	}

	// Revision conflict
	triager.dismissErr = ErrProactiveRevisionConflict
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-3", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	msgs = runTranscriptTurn(t, sess, "utt-conflict", "Dismiss")
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "already changed") {
		t.Fatalf("captions = %q, want revision conflict notice", caps)
	}
}

func TestProactiveTriage_FollowUpSend_MandatoryPreSendDraftReview(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)
	sess.enforcePreSendGround = true
	sess.draftAllowed = true
	sess.draftNegotiated = true

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-1",
		Revision:      2,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       "The release is blocked on a failing test.",
	})

	// "Tell them to investigate" MUST enter #12555 draft.update review with
	// zero DispatchDelegate calls before explicit confirmation.
	msgs := runTranscriptTurn(t, sess, "utt-send", "Tell them to investigate")
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches before explicit draft confirmation, got %d", len(disp.SentDMs()))
	}

	var draftMsg *DraftUpdateMessage
	for _, m := range msgs {
		if d, ok := m.(DraftUpdateMessage); ok {
			cp := d
			draftMsg = &cp
		}
	}
	if draftMsg == nil {
		t.Fatalf("expected draft.update frame for proactive follow-up send, got messages: %#v", msgs)
	}
	if draftMsg.RecipientLabel != "Build" || !strings.Contains(strings.ToLower(draftMsg.Body), "investigate") {
		t.Fatalf("draft.update = (target=%q body=%q), want Build / investigate", draftMsg.RecipientLabel, draftMsg.Body)
	}

	// Explicit confirmation executes DispatchDelegate exactly once.
	if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  draftMsg.DraftID,
		Revision: draftMsg.Revision,
		Token:    draftMsg.Token,
		Action:   DraftActionSend,
		ActionID: "act-confirm-1",
	}); err != nil {
		t.Fatalf("HandleDraftAction(confirm): %v", err)
	}
	dispatches := disp.SentDMs()
	if len(dispatches) != 1 {
		t.Fatalf("expected exactly 1 dispatch after explicit confirm, got %d", len(dispatches))
	}
	if dispatches[0].Recipient != "agent-build" {
		t.Fatalf("dispatched recipient = %q, want agent-build", dispatches[0].Recipient)
	}
}

func TestProactiveTriage_FollowUpSend_NonEnforcingSessionFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess := NewSession(sim, disp, SessionConfig{
		SessionID:            "sess-triage-non-enforcing",
		UserID:               "user-1",
		Clock:                func() time.Time { return now },
		Directory:            testTriageDirectory(),
		EnforcePreSendGround: false,
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)

	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Capabilities: []string{CapabilityProactive, CapabilityDraft},
		Audio:        DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if ready.Draft || sess.DraftNegotiated() {
		t.Fatalf("non-enforcing session must not negotiate draft capability: ready.Draft=%v negotiated=%v", ready.Draft, sess.DraftNegotiated())
	}
	_, _ = sess.DrainOutbound()

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-1",
		Revision:      2,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       "The release is blocked on a failing test.",
	})

	msgs := runTranscriptTurn(t, sess, "utt-send-non-enforcing", "Tell them to investigate")
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches on non-enforcing session proactive follow-up, got %d", len(disp.SentDMs()))
	}
	caps := strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, LegacyDraftGuidanceText) {
		t.Fatalf("captions = %q, want legacy no-send guidance %q", caps, LegacyDraftGuidanceText)
	}
}

func TestProactiveTriage_DecisionNeverApprovedAndNeverWritesMemory(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, memoryProposingProvider{SimProvider: sim}, disp)

	triager.detail = ProactiveSourceDetail{
		Allowed:         true,
		Sender:          "Design",
		Project:         "Atlas",
		Category:        "decision",
		DecisionPending: true,
		Summary:         "Approve the updated typography scale?",
		DetailText:      "Approve the updated typography scale?",
	}
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:   "upd-dec",
		Revision:   1,
		Sender:     "Design",
		Project:    "Atlas",
		Category:   "decision",
		DecisionID: "dec-1",
		Summary:    "Approve the updated typography scale?",
	})

	// 1. Asking for details mentions "Review decision is available on screen."
	msgs := runTranscriptTurn(t, sess, "utt-dec-read", "What's the decision?")
	caps := strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "Review decision is available on screen.") {
		t.Fatalf("captions = %q, want Review decision notice", caps)
	}

	// 2. Saying "Approve it" is refused, never approves, never dispatches.
	msgs = runTranscriptTurn(t, sess, "utt-dec-approve", "Approve it")
	caps = strings.Join(extractCaptions(msgs), " ")
	if !strings.Contains(caps, "cannot be approved by voice") || !strings.Contains(caps, "Review decision") {
		t.Fatalf("captions = %q, want decision approval refusal", caps)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches on decision approval attempt, got %d", len(disp.SentDMs()))
	}

	// 3. No memory proposal message emitted (proactive never writes #12551 memory).
	for _, m := range msgs {
		if m.MessageType() == TypeMemoryProposal {
			t.Fatalf("unexpected memory.proposal emitted during proactive triage: %#v", m)
		}
	}
}

func TestProactiveTriage_PrimaryFocusWiredFromNormalForegroundActivity(t *testing.T) {
	sim := NewSimProvider()
	sim.RegisterUtteranceRouteWithEvidence("Ask Design in Atlas to check the header spacing", ProviderToolCall{
		TargetHint:  "Design",
		ProjectHint: "Atlas",
		Body:        "check the header spacing",
	}, &InputEvidence{
		Source: "test",
		Text:   "Ask Design in Atlas to check the header spacing",
		Final:  true,
	})
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, sim, disp)

	// Normal foreground turn targeting Design enters pre-send draft review and
	// sets primaryFocus automatically upon explicit draft confirmation (no
	// manual SetPrimaryFocus call).
	fgMsgs := runTranscriptTurn(t, sess, "utt-fg-1", "Ask Design in Atlas to check the header spacing")
	var fgDraft *DraftUpdateMessage
	for _, m := range fgMsgs {
		if d, ok := m.(DraftUpdateMessage); ok {
			cp := d
			fgDraft = &cp
		}
	}
	if fgDraft == nil {
		t.Fatalf("expected draft.update for foreground send under EnforcePreSendGround, got %#v", fgMsgs)
	}
	if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  fgDraft.DraftID,
		Revision: fgDraft.Revision,
		Token:    fgDraft.Token,
		Action:   DraftActionSend,
		ActionID: "act-fg-confirm-1",
	}); err != nil {
		t.Fatalf("HandleDraftAction(confirm foreground): %v", err)
	}
	_, _ = sess.DrainOutbound()
	pf, ok := sess.PrimaryFocus()
	if !ok || pf.Label != "Design" {
		t.Fatalf("expected primaryFocus automatically set to Design from foreground turn, got %+v (ok=%v)", pf, ok)
	}

	// Proactive update spoken from Build sets activeUpdateRef without
	// overwriting Design primaryFocus.
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-1",
		Revision:      2,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       "The release is blocked on a failing test.",
	})

	// "What failed?" -> verified recall detail, primaryFocus still Design.
	msgs := runTranscriptTurn(t, sess, "utt-details", "What failed?")
	if triager.readCalls != 1 {
		t.Fatalf("readCalls = %d, want 1", triager.readCalls)
	}
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "From Build:") {
		t.Fatalf("captions = %q, want attributed Build detail", caps)
	}

	// "Back to Design" -> speaks "Back to Design." and preserves primaryFocus.
	msgs = runTranscriptTurn(t, sess, "utt-return", "Back to Design")
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "Back to Design.") {
		t.Fatalf("captions = %q, want 'Back to Design.'", caps)
	}
	if _, hasActive := sess.ActiveUpdateRef(); hasActive {
		t.Fatal("expected activeUpdateRef cleared after returning to Design")
	}
	if pf, ok := sess.PrimaryFocus(); !ok || pf.Label != "Design" {
		t.Fatalf("primaryFocus lost: %+v (ok=%v)", pf, ok)
	}
}

func TestProactiveTriage_UnrelatedMemoryProposalAndCommandsNotHijacked(t *testing.T) {
	// (a) Unrelated "Remember that I prefer concise summaries" must NOT be
	// silently swallowed; it exits triage and proceeds through normal memory
	// proposal handling.
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sess := NewSession(memoryProposingProvider{SimProvider: sim}, disp, SessionConfig{
		SessionID: "sess-mem-unblocked",
		UserID:    "user-1",
		Clock:     func() time.Time { return now },
		Directory: testTriageDirectory(),
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	sess.SetMemoryAllowed(true)
	_, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Capabilities: []string{CapabilityProactive, CapabilityDraft, CapabilityMemory},
		Audio:        DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-1", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})

	msgs := runTranscriptTurn(t, sess, "utt-mem", "Remember that I prefer concise summaries")
	if _, hasActive := sess.ActiveUpdateRef(); hasActive {
		t.Fatal("expected non-triage turn to clear activeUpdateRef")
	}
	var sawMemoryProposal bool
	for _, m := range msgs {
		if m.MessageType() == TypeMemoryProposal {
			sawMemoryProposal = true
		}
	}
	if !sawMemoryProposal {
		t.Fatalf("expected unrelated memory turn to reach normal memory.proposal flow, got %#v", msgs)
	}

	// (b) Unrelated utterances containing "later" or "back to the" are NOT
	// hijacked as proactive triage.
	sim2 := NewSimProvider()
	dir2 := append(testTriageDirectory(), DirectoryAgent{
		AgentID: "agent-bob", DisplayName: "Bob", Project: "Atlas", Allowed: true,
	})
	disp2 := NewSimDispatcher(dir2)
	sess2, triager2 := newProactiveTriageTestSession(t, sim2, disp2)

	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-2", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	_ = runTranscriptTurn(t, sess2, "utt-later-bob", "later today tell Bob hello")
	if triager2.deferCalls != 0 {
		t.Fatalf("unrelated 'later today tell Bob hello' hijacked as defer: deferCalls=%d", triager2.deferCalls)
	}
	if _, hasActive := sess2.ActiveUpdateRef(); hasActive {
		t.Fatal("expected non-triage utterance to exit activeUpdateRef")
	}

	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-3", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	msgs = runTranscriptTurn(t, sess2, "utt-repo", "go back to the repo and run tests")
	if caps := strings.Join(extractCaptions(msgs), " "); strings.Contains(caps, "Back to ") {
		t.Fatalf("unrelated 'go back to the repo and run tests' hijacked as ReturnPrimary: %q", caps)
	}
	if _, hasActive := sess2.ActiveUpdateRef(); hasActive {
		t.Fatal("expected non-triage utterance to exit activeUpdateRef")
	}

	// (c) Fail closed when triager is nil: Later and Details never claim
	// success or return cached summary without live verification.
	sess2.SetProactiveTriager(nil)
	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-4", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
		Summary: "Cached secret summary",
	})
	msgs = runTranscriptTurn(t, sess2, "utt-nil-details", "What failed?")
	if caps := strings.Join(extractCaptions(msgs), " "); strings.Contains(caps, "Cached secret summary") || !strings.Contains(caps, "couldn't check") {
		t.Fatalf("expected fail-closed details when triager==nil, got %q", caps)
	}
	msgs = runTranscriptTurn(t, sess2, "utt-nil-later", "Later")
	if caps := strings.Join(extractCaptions(msgs), " "); strings.Contains(caps, "Deferred") || !strings.Contains(caps, "couldn't defer") {
		t.Fatalf("expected fail-closed later when triager==nil, got %q", caps)
	}
}

func TestProactiveTriage_PrunesPresentedUpdatesOnDismissAndTTLExpiry(t *testing.T) {
	// (a) Speak A (Build) -> "Dismiss" -> speak B (QA) -> "What failed?"
	// must resolve unambiguously to B with exactly one CheckAndReadUpdate for B.
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, triager := newProactiveTriageTestSession(t, sim, disp)

	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-a", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	_ = runTranscriptTurn(t, sess, "utt-dismiss-a", "Dismiss")
	if triager.dismissCalls != 1 {
		t.Fatalf("dismissCalls = %d, want 1", triager.dismissCalls)
	}

	triager.detail = ProactiveSourceDetail{
		Allowed:    true,
		Sender:     "QA",
		Project:    "Atlas",
		Category:   "blocker",
		DetailText: "Checkout canary timed out.",
	}
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-b", Revision: 1, Sender: "QA", Project: "Atlas", Category: "blocker",
	})
	msgs := runTranscriptTurn(t, sess, "utt-details-b", "What failed?")
	if triager.readCalls != 1 || triager.lastReadUpdateID != "upd-b" {
		t.Fatalf("CheckAndReadUpdate = (calls=%d, id=%q), want (1, upd-b)", triager.readCalls, triager.lastReadUpdateID)
	}
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "From QA: Checkout canary timed out.") {
		t.Fatalf("captions = %q, want attributed QA detail (zero ambiguity)", caps)
	}

	// (b) Clock-advance TTL test: speak A (Build), advance clock past
	// DefaultActiveUpdateTTL (>2m) -> standalone expiry clears A cleanly, AND
	// when B (QA) arrives afterwards, "What failed?" resolves unambiguously to B.
	var clkMu sync.Mutex
	curTime := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		curTime = curTime.Add(d)
		clkMu.Unlock()
	}

	sim2 := NewSimProvider()
	disp2 := NewSimDispatcher(testTriageDirectory())
	sess2 := NewSession(sim2, disp2, SessionConfig{
		SessionID: "sess-ttl",
		UserID:    "user-1",
		Clock:     getNow,
		Directory: testTriageDirectory(),
	})
	sess2.SetExtSubprotocol(true)
	sess2.SetProactiveAllowed(true)
	triager2 := &stubProactiveTriager{
		detail: ProactiveSourceDetail{
			Allowed:    true,
			Sender:     "QA",
			Project:    "Atlas",
			Category:   "blocker",
			DetailText: "Checkout canary timed out.",
		},
	}
	sess2.SetProactiveTriager(triager2)
	if _, err := sess2.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Capabilities: []string{CapabilityProactive, CapabilityDraft},
		Audio:        DefaultAudioFormat(),
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess2.DrainOutbound()

	// Standalone expiry: speak A, advance > 2m, then ask "What failed?" -> A
	// expires cleanly and CheckAndReadUpdate is NOT called.
	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-a-ttl", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	advance(DefaultActiveUpdateTTL + 5*time.Second)
	_ = runTranscriptTurn(t, sess2, "utt-after-ttl", "What failed?")
	if triager2.readCalls != 0 {
		t.Fatalf("expected 0 reads after TTL expiry, got %d", triager2.readCalls)
	}
	if _, hasActive := sess2.ActiveUpdateRef(); hasActive {
		t.Fatal("expected activeUpdateRef cleared after TTL expiry")
	}

	// Expiry across two updates: speak A, advance > 2m, speak B (QA) ->
	// "What failed?" resolves unambiguously to B (A pruned by TTL).
	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-a-old", Revision: 1, Sender: "Build", Project: "Atlas", Category: "blocker",
	})
	advance(DefaultActiveUpdateTTL + 5*time.Second)
	sess2.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID: "upd-b-fresh", Revision: 1, Sender: "QA", Project: "Atlas", Category: "blocker",
	})
	msgs = runTranscriptTurn(t, sess2, "utt-details-fresh", "What failed?")
	if triager2.readCalls != 1 || triager2.lastReadUpdateID != "upd-b-fresh" {
		t.Fatalf("CheckAndReadUpdate = (calls=%d, id=%q), want (1, upd-b-fresh)", triager2.readCalls, triager2.lastReadUpdateID)
	}
	if caps := strings.Join(extractCaptions(msgs), " "); !strings.Contains(caps, "From QA: Checkout canary timed out.") {
		t.Fatalf("captions = %q, want attributed QA detail after old update TTL expiry", caps)
	}
}

func TestRecordSpokenProactiveUpdate_SensitiveScrubsSummary(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)

	const secretSummary = "SENSITIVE_SPOKEN_HISTORY_SECRET"
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-sensitive-spoken",
		Revision:      1,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       secretSummary,
		Sensitive:     true,
	})
	au, ok := sess.ActiveUpdateRef()
	if !ok {
		t.Fatal("expected activeUpdateRef after RecordSpokenProactiveUpdate")
	}
	if !au.Sensitive {
		t.Fatal("expected activeUpdateRef.Sensitive == true")
	}
	if au.Summary != "" {
		t.Fatalf("activeUpdateRef.Summary = %q, want empty when Sensitive=true", au.Summary)
	}

	sess.PresentProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-sensitive-presented",
		Revision:      1,
		SenderAgentID: "agent-qa",
		Sender:        "QA",
		Project:       "Atlas",
		Category:      "blocker",
		Summary:       secretSummary,
		Sensitive:     true,
	})
	au2, ok := sess.ActiveUpdateRef()
	if !ok {
		t.Fatal("expected activeUpdateRef after PresentProactiveUpdate")
	}
	if !au2.Sensitive || au2.Summary != "" {
		t.Fatalf("PresentProactiveUpdate activeUpdateRef = %+v, want Sensitive=true and empty Summary", au2)
	}

	// Non-sensitive update preserves Summary as before.
	const normalSummary = "Normal non-sensitive summary."
	sess.RecordSpokenProactiveUpdate(ProactiveUpdateRef{
		UpdateID:      "upd-normal",
		Revision:      1,
		SenderAgentID: "agent-build",
		Sender:        "Build",
		Project:       "Atlas",
		Category:      "completion",
		Summary:       normalSummary,
		Sensitive:     false,
	})
	au3, ok := sess.ActiveUpdateRef()
	if !ok || au3.Sensitive || au3.Summary != normalSummary {
		t.Fatalf("non-sensitive activeUpdateRef = %+v, want Sensitive=false and Summary=%q", au3, normalSummary)
	}
}

type summaryOnlyTestTriager struct {
	stubProactiveTriager
	summaryCalls int
	summaryFn    func(ref ProactiveUpdateRef) ProactiveSourceDetail
}

func (s *summaryOnlyTestTriager) CheckUpdateSummary(_ context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error) {
	s.summaryCalls++
	if s.summaryFn != nil {
		return s.summaryFn(ref), nil
	}
	return s.detail, nil
}

func TestProactiveDigest_AcceptSensitiveDriftAndSummaryOnlyTriager(t *testing.T) {
	const cachedCanary = "CANARY_CACHED_DIGEST_SUMMARY"
	const liveCanary = "CANARY_LIVE_DIGEST_SUMMARY"

	for _, tc := range []struct {
		name          string
		itemSensitive bool
		liveSensitive bool
	}{
		{name: "item_false_live_true", itemSensitive: false, liveSensitive: true},
		{name: "item_true_live_false", itemSensitive: true, liveSensitive: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := NewSimProvider()
			disp := NewSimDispatcher(testTriageDirectory())
			sess := NewSession(sim, disp, SessionConfig{
				SessionID: "sess-digest-sens-" + tc.name,
				UserID:    "user-1",
				Directory: testTriageDirectory(),
			})
			sess.SetExtSubprotocol(true)
			sess.SetProactiveAllowed(true)

			triager := &summaryOnlyTestTriager{
				summaryFn: func(ref ProactiveUpdateRef) ProactiveSourceDetail {
					return ProactiveSourceDetail{
						Allowed:   true,
						Sender:    ref.Sender,
						Project:   ref.Project,
						Category:  ref.Category,
						Sensitive: tc.liveSensitive,
						Summary:   liveCanary,
					}
				},
			}
			sess.SetProactiveTriager(triager)
			_, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Capabilities: []string{CapabilityProactive},
				Audio:        DefaultAudioFormat(),
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			_, _ = sess.DrainOutbound()

			sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
				DigestID: "dig-1",
				Items: []ProactiveUpdateRef{{
					UpdateID:  "upd-sens-1",
					Revision:  1,
					Sender:    "Build",
					Project:   "Atlas",
					Category:  "blocker",
					Summary:   cachedCanary,
					Sensitive: tc.itemSensitive,
				}},
			})

			msgs := runTranscriptTurn(t, sess, "utt-yes", "yes")
			if triager.summaryCalls != 1 {
				t.Fatalf("CheckUpdateSummary calls = %d, want 1", triager.summaryCalls)
			}
			if triager.readCalls != 0 {
				t.Fatalf("CheckAndReadUpdate calls = %d, want 0 when ProactiveSummaryTriager is implemented", triager.readCalls)
			}
			caps := strings.Join(extractCaptions(msgs), " ")
			if strings.Contains(caps, cachedCanary) || strings.Contains(caps, liveCanary) {
				t.Fatalf("digest highlight caption leaked sensitive summary: %q", caps)
			}
			au, ok := sess.ActiveUpdateRef()
			if !ok || !au.Sensitive || au.Summary != "" {
				t.Fatalf("activeUpdateRef = %+v (ok=%v), want Sensitive=true and empty Summary", au, ok)
			}
		})
	}
}
