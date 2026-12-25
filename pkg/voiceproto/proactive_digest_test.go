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
)

type digestTestTriager struct {
	mu        sync.Mutex
	details   map[string]ProactiveSourceDetail
	readIDs   []string
	deferred  []string
	dismissed []string
}

func (d *digestTestTriager) CheckAndReadUpdate(_ context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readIDs = append(d.readIDs, ref.UpdateID)
	if det, ok := d.details[ref.UpdateID]; ok {
		return det, nil
	}
	return ProactiveSourceDetail{Allowed: false}, nil
}

func (d *digestTestTriager) DeferUpdate(_ context.Context, updateID string, _ int64, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deferred = append(d.deferred, updateID)
	return nil
}

func (d *digestTestTriager) DismissUpdate(_ context.Context, updateID string, _ int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dismissed = append(d.dismissed, updateID)
	return nil
}

func TestProactiveDigest_AcceptHighlightsAndFollowUpGroundedSend(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)
	sess.enforcePreSendGround = true
	sess.draftAllowed = true
	sess.draftNegotiated = true

	triager := &digestTestTriager{
		details: map[string]ProactiveSourceDetail{
			"u-blocker": {
				Allowed:  true,
				Sender:   "Build",
				Project:  "Atlas",
				Category: "blocker",
				Summary:  "Release is blocked on checkout test.",
			},
			"u-decision": {
				Allowed:         true,
				Sender:          "Design",
				Project:         "Atlas",
				Category:        "decision",
				DecisionPending: true,
				Summary:         "Approve the updated typography scale?",
			},
			"u-sensitive": {
				Allowed:   true,
				Sender:    "Security",
				Project:   "Orion",
				Category:  "blocker",
				Sensitive: true,
				Summary:   "SECRET_API_KEY_XYZ_999 leaked",
			},
			"u-revoked": {
				Allowed: false,
			},
		},
	}
	sess.SetProactiveTriager(triager)

	sess.SetPrimaryFocus(PrimaryFocusRef{
		Label:   "Design",
		Topic:   "the mockup",
		AgentID: "agent-design",
		Project: "Atlas",
	})

	var highlightsCount, deferCount int
	sess.SetProactiveDigestObserver(
		func() { highlightsCount++ },
		func() { deferCount++ },
	)

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sess.clock = func() time.Time { return now }

	items := []ProactiveUpdateRef{
		{
			UpdateID:      "u-blocker",
			Revision:      2,
			SenderAgentID: "agent-build",
			Sender:        "Build",
			ProjectID:     "p-atlas",
			Project:       "Atlas",
			Category:      "blocker",
			Summary:       "Release is blocked on checkout test.",
		},
		{
			UpdateID:      "u-decision",
			Revision:      1,
			SenderAgentID: "agent-design",
			Sender:        "Design",
			ProjectID:     "p-atlas",
			Project:       "Atlas",
			Category:      "decision",
			DecisionID:    "dec-1",
			Summary:       "Approve the updated typography scale?",
		},
		{
			UpdateID:      "u-sensitive",
			Revision:      1,
			SenderAgentID: "agent-sec",
			Sender:        "Security",
			ProjectID:     "p-orion",
			Project:       "Orion",
			Category:      "blocker",
			Summary:       "SECRET_API_KEY_XYZ_999 leaked",
			Sensitive:     true,
		},
		{
			UpdateID:      "u-revoked",
			Revision:      1,
			SenderAgentID: "agent-ops",
			Sender:        "Ops",
			ProjectID:     "p-orion",
			Project:       "Orion",
			Category:      "completion",
			Summary:       "Should never be spoken after access revocation.",
		},
	}

	sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
		DigestID:  "digest-1",
		Items:     items,
		OfferedAt: now,
	})

	// 1. User says "Yes" -> re-verifies all items, reads attributed highlights,
	//    drops revoked item, keeps sensitive item generic, announces decision
	//    needs review on screen, 0 sends, 0 approvals, primaryFocus preserved.
	out := runTranscriptTurn(t, sess, "yes-1", "Yes")
	joined := strings.Join(extractCaptions(out), " ")
	if !strings.Contains(joined, "Build in Atlas: Release is blocked on checkout test.") {
		t.Fatalf("expected Build highlight in captions, got %q", joined)
	}
	if !strings.Contains(joined, "Review decision is available on screen.") {
		t.Fatalf("expected decision review notice in captions, got %q", joined)
	}
	if !strings.Contains(joined, "Security in Orion has a new update to review.") {
		t.Fatalf("expected generic sensitive notice in captions, got %q", joined)
	}
	if strings.Contains(joined, "SECRET_API_KEY_XYZ_999") {
		t.Fatalf("sensitive summary leaked into captions: %q", joined)
	}
	if strings.Contains(joined, "Ops") || strings.Contains(joined, "revocation") {
		t.Fatalf("revoked update leaked into captions: %q", joined)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends on recall/highlights, got %d", len(disp.SentDMs()))
	}
	if highlightsCount != 1 || deferCount != 0 {
		t.Fatalf("expected highlights=1 defer=0, got %d/%d", highlightsCount, deferCount)
	}
	if _, stillActive := sess.ActiveDigestOffer(); stillActive {
		t.Fatalf("expected activeDigestOffer cleared after reading highlights")
	}
	pf, ok := sess.PrimaryFocus()
	if !ok || pf.Label != "Design" || pf.Topic != "the mockup" {
		t.Fatalf("primaryFocus disturbed: %+v (ok=%v)", pf, ok)
	}

	// 2. Follow-up "Tell Build to investigate the checkout test" -> routes
	//    exclusively through #12555 draft.update confirmation (0 sends until
	//    explicit confirmation, then exactly 1 send).
	out = runTranscriptTurn(t, sess, "followup-1", "Tell Build to investigate the checkout test")
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends before explicit draft confirmation, got %d", len(disp.SentDMs()))
	}
	var draftMsg *DraftUpdateMessage
	for _, msg := range out {
		if dm, ok := msg.(DraftUpdateMessage); ok {
			cp := dm
			draftMsg = &cp
		}
	}
	if draftMsg == nil || draftMsg.State != DraftStateDraft || draftMsg.Token == "" {
		t.Fatalf("expected pending #12555 draft.update before send, got %#v (msgs=%#v)", draftMsg, out)
	}

	// Explicit unambiguous confirmation via draft.action send.
	if err := sess.HandleDraftAction(ctx, DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  draftMsg.DraftID,
		Revision: draftMsg.Revision,
		Action:   DraftActionSend,
		ActionID: "act-digest-confirm-1",
		Token:    draftMsg.Token,
	}); err != nil {
		t.Fatalf("HandleDraftAction send failed: %v", err)
	}
	if len(disp.SentDMs()) != 1 {
		t.Fatalf("expected exactly 1 send after explicit confirmation, got %d", len(disp.SentDMs()))
	}
	if disp.SentDMs()[0].Recipient != "agent-build" {
		t.Fatalf("expected dispatch to agent-build, got %q", disp.SentDMs()[0].Recipient)
	}
}

func TestProactiveDigest_LaterDefersAllAndPreservesPrimaryFocus(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)
	sess.enforcePreSendGround = true
	sess.draftAllowed = true
	sess.draftNegotiated = true

	triager := &digestTestTriager{}
	sess.SetProactiveTriager(triager)

	sess.SetPrimaryFocus(PrimaryFocusRef{
		Label: "Design",
		Topic: "the mockup",
	})

	var highlightsCount, deferCount int
	sess.SetProactiveDigestObserver(
		func() { highlightsCount++ },
		func() { deferCount++ },
	)

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sess.clock = func() time.Time { return now }

	sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
		DigestID: "digest-later",
		Items: []ProactiveUpdateRef{
			{UpdateID: "u-1", Revision: 3, Sender: "Build"},
			{UpdateID: "u-2", Revision: 4, Sender: "QA"},
		},
		OfferedAt: now,
	})

	out := runTranscriptTurn(t, sess, "later-1", "Later")
	joined := strings.Join(extractCaptions(out), " ")
	if !strings.Contains(joined, "Deferred your updates.") {
		t.Fatalf("expected deferral acknowledgment, got %q", joined)
	}
	if len(triager.deferred) != 2 {
		t.Fatalf("expected 2 deferred items, got %d", len(triager.deferred))
	}
	if len(triager.dismissed) != 0 {
		t.Fatalf("expected 0 dismissed items on Later, got %d", len(triager.dismissed))
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends on Later, got %d", len(disp.SentDMs()))
	}
	if highlightsCount != 0 || deferCount != 1 {
		t.Fatalf("expected highlights=0 defer=1, got %d/%d", highlightsCount, deferCount)
	}
	if _, active := sess.ActiveDigestOffer(); active {
		t.Fatalf("expected activeDigestOffer cleared after Later")
	}
	pf, ok := sess.PrimaryFocus()
	if !ok || pf.Label != "Design" || pf.Topic != "the mockup" {
		t.Fatalf("primaryFocus disturbed: %+v", pf)
	}
}

func TestProactiveDigest_BoundedTTLAndNonHijackingUnrelatedTurn(t *testing.T) {
	sim := NewSimProvider()
	disp := NewSimDispatcher(testTriageDirectory())
	sess, _ := newProactiveTriageTestSession(t, sim, disp)
	sess.enforcePreSendGround = true
	sess.draftAllowed = true
	sess.draftNegotiated = true

	triager := &digestTestTriager{}
	sess.SetProactiveTriager(triager)

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	sess.clock = func() time.Time { return now }

	// 1. Unrelated foreground utterance exits digest offer cleanly without
	//    hijacking or calling triager.
	sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
		DigestID:  "digest-nonhijack",
		Items:     []ProactiveUpdateRef{{UpdateID: "u-1", Revision: 1, Sender: "Build"}},
		OfferedAt: now,
	})
	_ = runTranscriptTurn(t, sess, "unrelated-1", "What is the status of the mockup")
	if _, active := sess.ActiveDigestOffer(); active {
		t.Fatalf("expected activeDigestOffer cleared on unrelated turn")
	}
	if len(triager.deferred) != 0 || len(triager.readIDs) != 0 {
		t.Fatalf("unrelated turn should not invoke digest triager")
	}

	// 2. Expired digest offer (> DefaultActiveDigestTTL) does not hijack "Yes".
	sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
		DigestID:  "digest-expired",
		Items:     []ProactiveUpdateRef{{UpdateID: "u-1", Revision: 1, Sender: "Build"}},
		OfferedAt: now,
	})
	now = now.Add(DefaultActiveDigestTTL + time.Second)
	_ = runTranscriptTurn(t, sess, "expired-yes", "Yes")
	if _, active := sess.ActiveDigestOffer(); active {
		t.Fatalf("expected expired activeDigestOffer cleared")
	}
	if len(triager.readIDs) != 0 {
		t.Fatalf("expired digest offer must not read highlights")
	}

	// 3. Decision voice-approval refusal never approves.
	sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
		DigestID: "digest-approve",
		Items: []ProactiveUpdateRef{{
			UpdateID: "u-dec",
			Revision: 1,
			Sender:   "Design",
			Category: "decision",
		}},
		OfferedAt: now,
	})
	out := runTranscriptTurn(t, sess, "approve-refuse", "Approve it")
	joined := strings.Join(extractCaptions(out), " ")
	if !strings.Contains(joined, "Decisions cannot be approved by voice.") {
		t.Fatalf("expected voice approval refusal, got %q", joined)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 sends on approval refusal, got %d", len(disp.SentDMs()))
	}
}

type hookDigestTriager struct {
	digestTestTriager
	onRead  func()
	onDefer func()
}

func (h *hookDigestTriager) CheckAndReadUpdate(ctx context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error) {
	if h.onRead != nil {
		h.onRead()
	}
	return h.digestTestTriager.CheckAndReadUpdate(ctx, ref)
}

func (h *hookDigestTriager) DeferUpdate(ctx context.Context, updateID string, rev int64, mode string) error {
	if h.onDefer != nil {
		h.onDefer()
	}
	return h.digestTestTriager.DeferUpdate(ctx, updateID, rev, mode)
}

func TestProactiveDigest_ConcurrentNewerOfferPreservedAcrossUnlockedIO(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("accept highlights preserves newer concurrent offer", func(t *testing.T) {
		sim := NewSimProvider()
		disp := NewSimDispatcher(testTriageDirectory())
		sess, _ := newProactiveTriageTestSession(t, sim, disp)
		sess.clock = func() time.Time { return now }

		triager := &hookDigestTriager{
			digestTestTriager: digestTestTriager{
				details: map[string]ProactiveSourceDetail{
					"u-1": {Allowed: true, Sender: "Build", Project: "Atlas", Category: "blocker", Summary: "Old blocker."},
				},
			},
			onRead: func() {
				sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
					DigestID:  "digest-newer-read",
					Items:     []ProactiveUpdateRef{{UpdateID: "u-new", Revision: 1, Sender: "QA"}},
					OfferedAt: now,
				})
			},
		}
		sess.SetProactiveTriager(triager)
		sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
			DigestID:  "digest-old-read",
			Items:     []ProactiveUpdateRef{{UpdateID: "u-1", Revision: 1, Sender: "Build"}},
			OfferedAt: now,
		})

		_ = runTranscriptTurn(t, sess, "yes-concurrent", "Yes")
		got, ok := sess.ActiveDigestOffer()
		if !ok || got.DigestID != "digest-newer-read" {
			t.Fatalf("expected newer concurrent digest offer preserved, got %+v (ok=%v)", got, ok)
		}
	})

	t.Run("defer preserves newer concurrent offer", func(t *testing.T) {
		sim := NewSimProvider()
		disp := NewSimDispatcher(testTriageDirectory())
		sess, _ := newProactiveTriageTestSession(t, sim, disp)
		sess.clock = func() time.Time { return now }

		triager := &hookDigestTriager{
			onDefer: func() {
				sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
					DigestID:  "digest-newer-defer",
					Items:     []ProactiveUpdateRef{{UpdateID: "u-new", Revision: 1, Sender: "QA"}},
					OfferedAt: now,
				})
			},
		}
		sess.SetProactiveTriager(triager)
		sess.RecordActiveDigestOffer(ProactiveDigestOfferRef{
			DigestID:  "digest-old-defer",
			Items:     []ProactiveUpdateRef{{UpdateID: "u-1", Revision: 1, Sender: "Build"}},
			OfferedAt: now,
		})

		_ = runTranscriptTurn(t, sess, "later-concurrent", "Later")
		got, ok := sess.ActiveDigestOffer()
		if !ok || got.DigestID != "digest-newer-defer" {
			t.Fatalf("expected newer concurrent digest offer preserved, got %+v (ok=%v)", got, ok)
		}
	})
}
