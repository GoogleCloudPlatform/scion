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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type catalogStubProvider struct {
	planCalls int
	planFn    func(req UtteranceRequest) (ProviderPlan, error)
	readResp  func(facts recall.Facts) SpokenResponse
}

func (p *catalogStubProvider) PlanUtterance(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
	p.planCalls++
	if p.planFn != nil {
		return p.planFn(req)
	}
	return ProviderPlan{}, nil
}

func (p *catalogStubProvider) RespondToReceipt(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{Text: "Done.", FrameCount: 2}, nil
}

func (p *catalogStubProvider) RespondToRead(_ context.Context, _ string, facts recall.Facts) (SpokenResponse, error) {
	if p.readResp != nil {
		return p.readResp(facts), nil
	}
	return SpokenResponse{Text: "Checked.", FrameCount: 2}, nil
}

func (p *catalogStubProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, _ AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount <= 0 {
		frameCount = 2
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, DefaultAudioFormat().BytesPerFrame())
	}
	return out, nil
}

type catalogStubRecaller struct {
	calls   int
	lastQ   recall.Query
	readFn  func(q recall.Query) (recall.Facts, error)
	checkOK bool
}

func (r *catalogStubRecaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.calls++
	r.lastQ = q
	if r.readFn != nil {
		return r.readFn(q)
	}
	return recall.Facts{Status: recall.StatusOK, AsOf: time.Now().UTC()}, nil
}

func (r *catalogStubRecaller) CheckAccess(_ context.Context, _ []recall.Fact) (bool, error) {
	return r.checkOK, nil
}

func helloForCatalogTest(sess *Session, caps []string, ext bool) SessionReadyMessage {
	sess.SetExtSubprotocol(ext)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		panic(err)
	}
	_ = sess.DrainOutboundOrdered()
	return ready
}

func runCatalogTextTurn(t *testing.T, sess *Session, epoch uint64, uid, transcript string) []Message {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uid,
		StreamID:    1,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req_"+uid, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uid,
		StreamID:    1,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	items := sess.DrainOutboundOrdered()
	var msgs []Message
	for _, it := range items {
		if it.Message != nil {
			msgs = append(msgs, it.Message)
		}
	}
	return msgs
}

func firstAssistantCaption(msgs []Message) (CaptionUpdateMessage, bool) {
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
			return c, true
		}
	}
	return CaptionUpdateMessage{}, false
}

func TestCatalogHelp_ZeroExtraPlanningTurnsZeroSendsPositiveAndNegative(t *testing.T) {
	prov := &catalogStubProvider{}
	disp := NewSimDispatcher([]DirectoryAgent{
		{AgentID: "designer", Project: "alpha", DisplayName: "Designer", Allowed: true},
	})
	facts := catalog.SessionFacts{
		Revision:                  1,
		Provider:                  "gemini",
		RecallEnabled:             true,
		ProjectCountReadAvailable: true,
		AuthorizedAgentCount:      1,
		EnforcePreSendGround:      false,
		ProviderSupportsRecall:    true,
		ClientSupportsDraft:       true,
		ClientSupportsRecall:      true,
		ClientSupportsDirect:      true,
		ClientSupportsHelpCatalog: true,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:     "vs_cat_help_1",
		RecallAllowed: true,
		CatalogFacts:  &facts,
	})
	sess.SetRecall(&catalogStubRecaller{checkOK: true}, true)
	ready := helloForCatalogTest(sess, []string{CapabilityDirectAnswers, CapabilityHelpCatalogV1, CapabilityDraft, CapabilityRecall}, true)
	if ready.Help == nil || len(ready.Help.Items) == 0 {
		t.Fatalf("expected session.ready.help populated, got %+v", ready.Help)
	}
	if !slices.Contains(ready.Capabilities, CapabilityHelpCatalogV1) {
		t.Fatalf("expected help_catalog_v1 granted in %v", ready.Capabilities)
	}

	// Positive help: zero planning turns, zero sends, zero drafts.
	msgs := runCatalogTextTurn(t, sess, ready.Epoch, "u_pos", "What can you help me with?")
	if prov.planCalls != 0 {
		t.Fatalf("positive help invoked PlanUtterance %d times, want 0", prov.planCalls)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("positive help dispatched %d messages, want 0", len(disp.SentDMs()))
	}
	capMsg, ok := firstAssistantCaption(msgs)
	if !ok || !strings.Contains(capMsg.Text, "send a message to an agent") {
		t.Fatalf("unexpected positive help caption: ok=%v msg=%+v", ok, capMsg)
	}

	// Negative help: zero planning turns, zero sends, names unavailable Inbox.
	msgsNeg := runCatalogTextTurn(t, sess, ready.Epoch, "u_neg", "What can't you do?")
	if prov.planCalls != 0 {
		t.Fatalf("negative help invoked PlanUtterance %d times, want 0", prov.planCalls)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("negative help dispatched %d messages, want 0", len(disp.SentDMs()))
	}
	negCap, ok := firstAssistantCaption(msgsNeg)
	if !ok || !strings.Contains(negCap.Text, "Scion Inbox") {
		t.Fatalf("unexpected negative help caption: ok=%v msg=%+v", ok, negCap)
	}
	if diag := sess.CatalogDiagnostics(); diag.LocalHelpAnswers != 2 {
		t.Fatalf("LocalHelpAnswers = %d, want 2", diag.LocalHelpAnswers)
	}
}

func TestCatalogHelp_RecallOffRejectsReplyClaim(t *testing.T) {
	snap := catalog.Resolve(catalog.SessionFacts{
		Revision:             1,
		RecallEnabled:        false,
		AuthorizedAgentCount: 1,
	})
	out, ok := ValidateDirectAnswer("I can read recent replies.", DirectAnswerCheckContext{
		Transcript: "What can you do?",
		Catalog:    &snap,
	})
	if ok {
		t.Fatalf("expected model reply claiming disabled replies to be rejected, got ok=true out=%+v", out)
	}
	if strings.Contains(strings.ToLower(out.Text), "replies") {
		t.Fatalf("prepared fallback must omit disabled replies: %q", out.Text)
	}
}

func TestCatalog_MidSessionRevocationRejectsBeforeRecallerRead(t *testing.T) {
	rec := &catalogStubRecaller{checkOK: true}
	prov := &catalogStubProvider{
		planFn: func(req UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				ReadCall: &recall.ReadCall{
					ProviderToolCallID: "tc_inbox_stale",
					RequestID:          req.RequestID,
					Args: recall.ReadArgs{
						Facts: []recall.FactRequest{{Kind: recall.KindInbox}},
					},
				},
			}, nil
		},
	}
	disp := NewSimDispatcher(nil)
	facts := catalog.SessionFacts{
		Revision:                  1,
		Provider:                  "gemini",
		RecallEnabled:             true,
		InboxReadAvailable:        true,
		ProviderSupportsRecall:    true,
		ClientSupportsRecall:      true,
		ClientSupportsHelpCatalog: true,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:     "vs_cat_revoke",
		RecallAllowed: true,
		CatalogFacts:  &facts,
	})
	sess.SetRecall(rec, true)
	ready := helloForCatalogTest(sess, []string{CapabilityDirectAnswers, CapabilityHelpCatalogV1, CapabilityRecall}, true)

	// Revoke Inbox mid-session -> revision 2 pushes session.help without inbox_summary.
	rev2 := facts
	rev2.Revision = 2
	rev2.InboxReadAvailable = false
	if !sess.RefreshCatalog(rev2) {
		t.Fatal("RefreshCatalog rev 2 failed")
	}
	// Stale revision must be ignored.
	if sess.RefreshCatalog(facts) {
		t.Fatal("stale revision 1 should be rejected")
	}
	pushed := sess.DrainOutboundOrdered()
	sawHelpPush := false
	for _, it := range pushed {
		if hm, ok := it.Message.(SessionHelpMessage); ok {
			sawHelpPush = true
			if hm.Help.Revision != 2 {
				t.Fatalf("session.help revision = %d, want 2", hm.Help.Revision)
			}
			for _, item := range hm.Help.Items {
				if item.TaskID == string(catalog.TaskInboxSummary) {
					t.Fatal("revoked inbox_summary must be removed from session.help")
				}
			}
		}
	}
	if !sawHelpPush {
		t.Fatal("expected session.help push frame on RefreshCatalog")
	}

	// Model still holds rev-1 instructions and calls read_context(kind="inbox").
	msgs := runCatalogTextTurn(t, sess, ready.Epoch, "u_stale_inbox", "Any updates?")
	if rec.calls != 0 {
		t.Fatalf("revoked read must be rejected before recaller.Read; got %d calls", rec.calls)
	}
	sawUnavailableHere := false
	for _, m := range msgs {
		if as, ok := m.(AnswerSourceMessage); ok && as.State == AnswerSourceUnavailableHere {
			sawUnavailableHere = true
		}
	}
	if !sawUnavailableHere {
		t.Fatalf("expected AnswerSourceUnavailableHere, got %+v", msgs)
	}
	diag := sess.CatalogDiagnostics()
	if diag.DisabledReads != 1 || diag.RejectedModelResponses != 0 {
		t.Fatalf("unexpected diagnostics: %+v (want DisabledReads=1, RejectedModelResponses=0)", diag)
	}
}

func TestCatalog_SourceMismatchAndTransientErrorSeparation(t *testing.T) {
	// 1. Unambiguous Inbox ask + mistaken replies call -> rewritten to fresh solo inbox lookup.
	rec := &catalogStubRecaller{checkOK: true}
	prov := &catalogStubProvider{
		planFn: func(req UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				ReadCall: &recall.ReadCall{
					ProviderToolCallID: "tc_rep_1",
					RequestID:          req.RequestID,
					Args: recall.ReadArgs{
						Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "holly", Limit: 5}},
					},
				},
			}, nil
		},
	}
	disp := NewSimDispatcher(nil)
	facts := catalog.SessionFacts{
		Revision:                  1,
		RecallEnabled:             true,
		InboxReadAvailable:        true,
		VoiceQueueReadAvailable:   true,
		ProviderSupportsRecall:    true,
		ClientSupportsRecall:      true,
		ClientSupportsHelpCatalog: true,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:     "vs_cat_mismatch",
		RecallAllowed: true,
		CatalogFacts:  &facts,
	})
	sess.SetRecall(rec, true)
	ready := helloForCatalogTest(sess, []string{CapabilityDirectAnswers, CapabilityHelpCatalogV1, CapabilityRecall}, true)

	_ = runCatalogTextTurn(t, sess, ready.Epoch, "u_inbox_rewrite", "What needs my attention?")
	if rec.calls != 1 {
		t.Fatalf("expected 1 rewritten inbox read, got %d", rec.calls)
	}
	if len(rec.lastQ.Requests) != 1 || rec.lastQ.Requests[0].Kind != recall.KindInbox || rec.lastQ.Requests[0].TargetHint != "" || rec.lastQ.Requests[0].Limit != 0 {
		t.Fatalf("rewritten query must be fresh solo inbox with no hints/limit, got %+v", rec.lastQ.Requests)
	}

	// 2. Genuine ambiguity ("What's waiting for me?") -> clarify before reading either.
	recCallsBefore := rec.calls
	msgsAmb := runCatalogTextTurn(t, sess, ready.Epoch, "u_ambig", "What's waiting for me?")
	if rec.calls != recCallsBefore {
		t.Fatalf("ambiguous ask must clarify before reading either source; calls=%d", rec.calls)
	}
	sawAmbiguous := false
	for _, m := range msgsAmb {
		if as, ok := m.(AnswerSourceMessage); ok && as.State == AnswerSourceAmbiguous {
			sawAmbiguous = true
		}
	}
	if !sawAmbiguous {
		t.Fatalf("expected AnswerSourceAmbiguous, got %+v", msgsAmb)
	}

	// 3. Transient backend error -> AnswerSourceReadFailed + TransientReadErrors incremented.
	rec.readFn = func(q recall.Query) (recall.Facts, error) {
		return recall.Facts{}, errors.New("backend db error")
	}
	msgsErr := runCatalogTextTurn(t, sess, ready.Epoch, "u_err", "What did Holly say?")
	sawReadFailed := false
	for _, m := range msgsErr {
		if as, ok := m.(AnswerSourceMessage); ok && as.State == AnswerSourceReadFailed {
			sawReadFailed = true
		}
	}
	if !sawReadFailed {
		t.Fatalf("expected AnswerSourceReadFailed, got %+v", msgsErr)
	}
	diag := sess.CatalogDiagnostics()
	if diag.SourceMismatchRejections != 2 || diag.TransientReadErrors != 1 || diag.DisabledReads != 0 {
		t.Fatalf("unexpected diagnostics separation: %+v", diag)
	}
}

func TestCatalog_MemoryProviderSwitch_BothToolsAndMissingToolFixtures(t *testing.T) {
	// Fixture A (P3 #7840 both-tools-enabled): Gemini -> OpenAI -> Gemini keeps
	// propose_memory available throughout, with 0 writes on help turns.
	for _, provName := range []string{"gemini", "openai", "gemini"} {
		snap := catalog.Resolve(catalog.SessionFacts{
			Revision:                      1,
			Provider:                      provName,
			MemoryEnabled:                 true,
			MemorySnapshotLoaded:          true,
			ProviderSupportsMemoryContext: true,
			ProviderSupportsListMemory:    true,
			ProviderSupportsProposeMemory: true,
			ClientSupportsMemory:          true,
		})
		if !snap.AllowsMemoryPropose() || !snap.AllowsMemoryList() || !snap.AllowsMemoryUse() {
			t.Fatalf("provider=%s expected all memory tasks available", provName)
		}
	}

	// Fixture B (missing-tool negative fixture): propose_memory absent -> omits
	// save example, refreshes session.help, rejects model-proposed save with 0
	// writes and RejectedModelResponses incremented, while keeping TaskMemoryUse intact.
	prov := &catalogStubProvider{
		planFn: func(req UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				ProposeMemoryCall: &memory.ProposeMemoryCall{
					ProviderToolCallID: "fc_prop_bad",
					RequestID:          req.RequestID,
					Kind:               "preference",
					Key:                "style",
					Value:              "concise",
					DisplayText:        "Prefer concise answers",
				},
			}, nil
		},
	}
	disp := NewSimDispatcher(nil)
	facts := catalog.SessionFacts{
		Revision:                      1,
		Provider:                      "openai",
		MemoryEnabled:                 true,
		MemorySnapshotLoaded:          true,
		ProviderSupportsMemoryContext: true,
		ProviderSupportsListMemory:    true,
		ProviderSupportsProposeMemory: false,
		ClientSupportsMemory:          true,
		ClientSupportsHelpCatalog:     true,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:    "vs_cat_mem_missing",
		CatalogFacts: &facts,
	})
	sess.SetMemoryAllowed(true)
	ready := helloForCatalogTest(sess, []string{CapabilityDirectAnswers, CapabilityHelpCatalogV1, CapabilityMemory}, true)
	for _, it := range ready.Help.Items {
		if it.TaskID == string(catalog.TaskMemoryPropose) {
			t.Fatal("missing-tool fixture must omit memory_propose from session.ready.help")
		}
	}
	if !sess.CatalogSnapshot().AllowsMemoryUse() {
		t.Fatal("missing-tool fixture must keep authorized TaskMemoryUse intact")
	}
	msgs := runCatalogTextTurn(t, sess, ready.Epoch, "u_prop", "Remember I prefer concise answers")
	for _, m := range msgs {
		if m.MessageType() == TypeMemoryProposal {
			t.Fatal("missing-tool fixture must not emit memory.proposal")
		}
	}
	if diag := sess.CatalogDiagnostics(); diag.RejectedModelResponses != 1 {
		t.Fatalf("expected RejectedModelResponses=1, got %+v", diag)
	}
}

func TestCatalog_OldBrowserToNewHubOmitsHelpField(t *testing.T) {
	prov := &catalogStubProvider{}
	disp := NewSimDispatcher(nil)
	facts := catalog.SessionFacts{
		Revision:             1,
		AuthorizedAgentCount: 1,
	}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:    "vs_cat_old_peer",
		CatalogFacts: &facts,
	})
	// Old peer sends nil capabilities.
	ready := helloForCatalogTest(sess, nil, false)
	if ready.Help != nil {
		t.Fatalf("old peer must not receive session.ready.help, got %+v", ready.Help)
	}
	if len(ready.Capabilities) != 0 {
		t.Fatalf("old peer must not receive unknown capabilities, got %v", ready.Capabilities)
	}
	// RefreshCatalog must not emit session.help to old peer.
	facts.Revision = 2
	sess.RefreshCatalog(facts)
	for _, it := range sess.DrainOutboundOrdered() {
		if it.Message != nil && it.Message.MessageType() == TypeSessionHelp {
			t.Fatal("old peer must never receive session.help push frame")
		}
	}
}

func TestCatalog_NewBrowserToOldEightTokenHubCompatibility(t *testing.T) {
	const oldHubMaxHelloCaps = 8
	eightTokenCaps := []string{
		CapabilityContinuity,
		CapabilityDraft,
		CapabilityDirectAnswers,
		CapabilityOfferStatusV1,
		CapabilityPlayRetryV1,
		CapabilityDiagnosticsV1,
		CapabilityCatchupRecapV1,
		CapabilityRecallFocusV1,
	}
	if len(eightTokenCaps) != oldHubMaxHelloCaps {
		t.Fatalf("expected exactly %d tokens, got %d", oldHubMaxHelloCaps, len(eightTokenCaps))
	}

	hello := SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: eightTokenCaps,
	}
	if err := hello.Validate(); err != nil {
		t.Fatalf("8-token hello failed validation: %v", err)
	}

	// Simulate an older Hub without help_catalog_v1 support: accepts an 8-token
	// hello cleanly with zero closure, preserves existing grants, and omits help.
	prov := &catalogStubProvider{}
	disp := NewSimDispatcher(nil)
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_old_8tok_hub",
		EnforcePreSendGround: true,
		RecallAllowed:        true,
	})
	ready := helloForCatalogTest(sess, eightTokenCaps, true)
	if ready.Help != nil {
		t.Fatalf("older Hub without help_catalog_v1 must omit session.ready.help, got %+v", ready.Help)
	}
	if ready.HasCapability(CapabilityHelpCatalogV1) {
		t.Fatalf("older Hub must not grant help_catalog_v1: %v", ready.Capabilities)
	}
	for _, want := range []string{CapabilityContinuity, CapabilityDraft, CapabilityDirectAnswers} {
		if !ready.HasCapability(want) {
			t.Fatalf("existing grant %q dropped on older Hub: %v", want, ready.Capabilities)
		}
	}
}
