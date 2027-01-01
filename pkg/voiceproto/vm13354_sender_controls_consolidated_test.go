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

// Consolidated offline Gate 3a sender control suite (12/12 R2 + R3 + R4 tests)
// for ptone/scion#13354 over d545502d + 51248508 + 48fe171b:
//   - R2 (5 tests): explicit #13355 parentless provenance, user-local timezone,
//     bounded affirmative clarification rejection, project->topic+zone narrowing,
//     and untrusted parentless denial. (Omits R2's superseded EOF-release test
//     in favor of R3's choice-window protection.)
//   - R3 (5 tests): choice-window protection across EOF and narrowing with
//     ordered release, unrelated-turn clearing, explicit Stop, TTL timeout, and
//     separately-wired baseline controls.
//   - R4 (2 tests): Stop-after-clarification-EOF while waiting (valid + stale)
//     and paired >400-rune long-original cases (loader, RecapPreview, fail-closed).

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

func newVM13354R2Env(t *testing.T, recapCaption string) (*vm13354Env, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	env := newVM13354Env(t, recapCaption)
	env.s.clock = func() time.Time { return now }

	// Register recall route for unrelated question mentioning a clarification topic.
	env.sim.RegisterReadRoute("what did Maple say about the deploy checklist?", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Maple", Limit: 1}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			if len(f.Facts) == 1 {
				return SpokenResponse{Text: f.Facts[0].Speaker + " said: " + f.Facts[0].QuotedText, FrameCount: 3}, nil
			}
			return SpokenResponse{Text: "No Maple history found.", FrameCount: 3}, nil
		},
	})
	return env, &now
}

func assertNoAutoAudio(t *testing.T, items []OutboundItem, stage string) {
	t.Helper()
	for _, it := range items {
		if it.Frame != nil {
			t.Fatalf("%s: unexpected audio frame emitted while choice window active", stage)
		}
		if ps, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("%s: unexpected PlaybackStartMessage (%s, kind=%s) while choice window active", stage, ps.PlaybackID, ps.Kind)
		}
		if pe, ok := it.Message.(PlaybackEndMessage); ok && pe.Reason == PlaybackEndCancelled {
			t.Fatalf("%s: unexpected PlaybackEndCancelled (%s) while choice window active", stage, pe.PlaybackID)
		}
	}
}

// ============================================================================
// R2-1: Explicit #13355 parentless ordinary-message provenance
// ============================================================================

func TestVM13354R2_TrustedParentlessAuthorizedNoFakeParent(t *testing.T) {
	t.Run("trusted_parentless_allowed_with_parent_verified_false", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		cedar := vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"", "Greenhouse temperature stayed steady overnight.", false, env.now.Add(-12*time.Minute))
		cedar.OrdinaryLiveAuthorized = true
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			cedar,
		}
		ps, _ := env.startAndConfirmRecap(items, true)
		if len(ps.MessageIDs) != 2 {
			t.Fatalf("expected 2 summarized messages including trusted parentless Cedar, got %+v", ps.MessageIDs)
		}
		if env.replyParentVerified(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: ParentVerified must remain false for parentless ordinary message")
		}
		out := env.sayAndDrainCardPlay("Read me the full message from Cedar")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgCedar1 || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("expected PendingCardPlay{%s, full}, got cardPlayRan=%+v captions=%q", vm13354MsgCedar1, out.cardPlayRan, out.allCaptions())
		}
		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries, got %d", len(out.newQueries))
		}
	})

	t.Run("contradictory_unverified_reply_to_with_ordinary_flag_denied", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		cedar := vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"", "Greenhouse temperature stayed steady overnight.", false, env.now.Add(-12*time.Minute))
		cedar.OrdinaryLiveAuthorized = true
		cedar.ReplyToMessageID = "00000000-0000-4000-e000-000000000999" // unverified parent link!
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			cedar,
		}
		if err := env.s.DeliverInitialBacklog(context.Background(), items); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		for _, it := range env.s.DrainOutboundOrdered() {
			if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
				t.Fatalf("contradictory unverified ReplyToMessageID must be denied from grouped recap, got %+v", m)
			}
		}
	})
}

// ============================================================================
// R2-2: User-local timezone in clarification and time selection
// ============================================================================

func TestVM13354R2_UserLocalTimezoneInClarificationAndTimeSelection(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	env.s.SetUserLocation(time.FixedZone("EST", -5*3600))
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	c1 := out1.allCaptions()
	if !strings.Contains(c1, "05:05 EST") || !strings.Contains(c1, "05:40 EST") {
		t.Fatalf("expected user-local times '05:05 EST' and '05:40 EST' in clarification, got %q", c1)
	}
	if len(out1.starts) == 1 {
		env.ackPlaybackCompleted(out1.starts[0])
		env.s.DrainOutboundOrdered()
	}

	out2 := env.sayAndDrainCardPlay("the 05:05 EST one")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 1 || out2.cardPlayRan[0].MessageID != vm13354MsgBirchEarly || out2.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("expected PendingCardPlay{%s, full} from local-time selection, got cardPlayRan=%+v captions=%q",
			vm13354MsgBirchEarly, out2.cardPlayRan, out2.allCaptions())
	}
}

// ============================================================================
// R2-3: Bounded affirmative clarification answers — reject negated, embedded,
// quoted, and unrelated questions; expire stale choices by TTL.
// ============================================================================

func TestVM13354R2_ClarifyRejectsNegatedEmbeddedQuotedAndPreservesUnrelated(t *testing.T) {
	setupClarify := func(t *testing.T) (*vm13354Env, *time.Time) {
		t.Helper()
		env, now := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)
		out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
		if len(out1.cardPlayRan) != 0 || !strings.Contains(strings.ToLower(out1.allCaptions()), "deploy checklist") {
			t.Fatalf("setup: expected clarification offering deploy checklist, got cardPlayRan=%+v captions=%q", out1.cardPlayRan, out1.allCaptions())
		}
		if len(out1.starts) == 1 {
			env.ackPlaybackCompleted(out1.starts[0])
			env.s.DrainOutboundOrdered()
		}
		return env, now
	}

	t.Run("negated_dont_play_deploy_checklist", func(t *testing.T) {
		env, _ := setupClarify(t)
		out := env.sayAndDrainCardPlay("Don't play the deploy checklist")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("negated utterance admitted cardPlayRan=%+v", out.cardPlayRan)
		}
	})

	t.Run("embedded_send_cedar_deploy_checklist", func(t *testing.T) {
		env, _ := setupClarify(t)
		out := env.sayAndDrainCardPlay("send Cedar the deploy checklist")
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("embedded command admitted cardPlayRan=%+v", out.cardPlayRan)
		}
	})

	t.Run("unrelated_question_preserves_maple_recall", func(t *testing.T) {
		env, _ := setupClarify(t)
		out := env.sayAndDrainCardPlay("what did Maple say about the deploy checklist?")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("unrelated question hijacked into cardPlayRan=%+v", out.cardPlayRan)
		}
		if len(out.newQueries) != 1 || !strings.Contains(out.allCaptions(), "quarterly backup green") {
			t.Fatalf("expected Maple recall preserved, got queries=%d captions=%q", len(out.newQueries), out.allCaptions())
		}
	})

	t.Run("quoted_choice_rejected", func(t *testing.T) {
		env, _ := setupClarify(t)
		out := env.sayAndDrainCardPlay(`He said "deploy checklist"`)
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("quoted span admitted cardPlayRan=%+v", out.cardPlayRan)
		}
	})

	t.Run("stale_choice_expires_after_ttl", func(t *testing.T) {
		env, now := setupClarify(t)
		*now = now.Add(5 * time.Minute)
		out := env.sayAndDrainCardPlay("the deploy checklist one")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("expired TTL: stale clarification choice admitted cardPlayRan=%+v after 5m", out.cardPlayRan)
		}
	})
}

// ============================================================================
// R2-4: Multiple items within one project PLUS a second project -> choose
// project, then choose topic/time with explicit zone.
// ============================================================================

func TestVM13354R2_MultiItemOneProjectPlusSecondProject_ProjectThenTopicAndExplicitZone(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch in orchard said deploy checklist gates are green, and lint failure in synthetic fixture. Birch in meadow said fence sensor battery replaced.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchMeadow, "Birch", vm13354AgentBirchMeadow, vm13354ProjMeadowName, vm13354ProjMeadowID,
			"fence", "Fence sensor battery replaced.", true, env.now.Add(-8*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	// Turn 1: disambiguate by project.
	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	c1 := strings.ToLower(out1.allCaptions())
	if len(out1.cardPlayRan) != 0 || !strings.Contains(c1, "orchard") || !strings.Contains(c1, "meadow") {
		t.Fatalf("Turn 1: expected project disambiguation (orchard vs meadow), got cardPlayRan=%+v captions=%q", out1.cardPlayRan, out1.allCaptions())
	}
	if len(out1.starts) == 1 {
		env.ackPlaybackCompleted(out1.starts[0])
		env.s.DrainOutboundOrdered()
	}

	// Turn 2: choose orchard -> must narrow to orchard's 2 items and offer topic/time with explicit zone (UTC).
	out2 := env.sayAndDrainCardPlay("orchard")
	env.assertZeroDispatch()
	c2 := out2.allCaptions()
	if len(out2.cardPlayRan) != 0 {
		t.Fatalf("Turn 2: choosing orchard (2 items) must clarify topic/time, not play %+v", out2.cardPlayRan)
	}
	if !strings.Contains(strings.ToLower(c2), "deploy checklist") || !strings.Contains(strings.ToLower(c2), "lint failure") || !strings.Contains(c2, "10:05 UTC") {
		t.Fatalf("expected narrowed orchard topic/time choice with explicit zone '10:05 UTC', got %q", c2)
	}
	if len(out2.starts) == 1 {
		env.ackPlaybackCompleted(out2.starts[0])
		env.s.DrainOutboundOrdered()
	}

	// Turn 3: choose topic -> plays exact msgBirchEarly.
	out3 := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(out3.cardPlayRan) != 1 || out3.cardPlayRan[0].MessageID != vm13354MsgBirchEarly || out3.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("Turn 3: expected PendingCardPlay{%s, full}, got cardPlayRan=%+v captions=%q", vm13354MsgBirchEarly, out3.cardPlayRan, out3.allCaptions())
	}
}

// ============================================================================
// R2-5: Untrusted parentless message (nonempty SenderAgentID + missing parent
// WITHOUT explicit #13355 authorization) MUST be DENIED!
// ============================================================================

func TestVM13354R2_UntrustedParentlessDenied(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
		// Untrusted parentless: ParentVerified=false, no explicit #13355 binding!
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"", "Greenhouse temperature stayed steady overnight.", false, env.now.Add(-12*time.Minute)),
	}
	if err := env.s.DeliverInitialBacklog(context.Background(), items); err != nil {
		t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	for _, it := range env.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
	}
	if ps.PlaybackID != "" {
		t.Fatalf("untrusted parentless Cedar (ParentVerified=false, no explicit authorization) was admitted into grouped recap: %+v", ps)
	}
	_ = replyrender.MinLinkedRecapItems
}

// ============================================================================
// R3-1: Protect entire active choice window across prompt EOF AND project->topic
// narrowing: zero automatic reply, cue, or replacement recap while waiting;
// original choice still works after B/C arrive; ordered eligible release after
// resolution.
// ============================================================================

func TestVM13354R3_ChoiceWindowProtectedAcrossEOFAndNarrowing_OrderedReleaseAfterResolution(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch in orchard said deploy checklist gates are green, and lint failure in synthetic fixture. Birch in meadow said fence sensor battery replaced.")
	items1 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchMeadow, "Birch", vm13354AgentBirchMeadow, vm13354ProjMeadowName, vm13354ProjMeadowID,
			"fence", "Fence sensor battery replaced.", true, env.now.Add(-8*time.Minute)),
	}
	env.startAndConfirmRecap(items1, true)

	// Turn 1: opens project clarification and finishes prompt EOF.
	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	if len(out1.starts) != 1 || out1.starts[0].Kind != PlaybackKindClarification {
		t.Fatalf("Turn 1: expected PlaybackKindClarification, got %+v", out1.starts)
	}
	// Replacement grouped backlog C1/C2 arrives BEFORE prompt EOF.
	// Birch collides across orchard and meadow in this session, so the recap names orchard.
	env.gen.Response = "Birch in orchard said release notes approved. Cedar said packaging archive signed."
	items2 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
		vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
	}
	if err := env.s.DeliverInitialBacklog(context.Background(), items2); err != nil {
		t.Fatalf("DeliverInitialBacklog(items2): %v", err)
	}
	assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "during_clarify_speech_on_backlog_arrival")

	// Prompt EOF: human now gets to answer -> MUST NOT start replacement recap or auto-reply!
	env.ackPlaybackCompleted(out1.starts[0])
	assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "at_project_clarify_eof")

	// Fresh delayed reply B arrives AFTER prompt EOF while waiting for human's answer!
	replyB := vm13354Incoming(vm13354MsgBirchNew, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
		"moisture", "Afternoon soil moisture report is ready.", true, env.now.Add(-1*time.Minute))
	if err := env.s.DeliverDelayedReply(context.Background(), replyB); err != nil {
		t.Fatalf("DeliverDelayedReply(B): %v", err)
	}
	assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "on_fresh_reply_B_during_choice_window")

	// Turn 2: human narrows to "orchard" -> topic/time prompt plays & reaches EOF -> STILL protected!
	out2 := env.sayAndDrainCardPlay("orchard")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 0 || !strings.Contains(strings.ToLower(out2.allCaptions()), "deploy checklist") {
		t.Fatalf("Turn 2: expected narrowed orchard topic/time clarification, got cardPlayRan=%+v captions=%q", out2.cardPlayRan, out2.allCaptions())
	}
	if len(out2.starts) != 1 || out2.starts[0].Kind != PlaybackKindClarification {
		t.Fatalf("Turn 2: expected PlaybackKindClarification, got %+v", out2.starts)
	}
	env.ackPlaybackCompleted(out2.starts[0])
	assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "at_narrowed_topic_clarify_eof")

	// Turn 3: original choice STILL works after B and C1/C2 arrived!
	out3 := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(out3.cardPlayRan) != 1 || out3.cardPlayRan[0].MessageID != vm13354MsgBirchEarly || out3.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("Turn 3: expected PendingCardPlay{%s, full}, got cardPlayRan=%+v captions=%q", vm13354MsgBirchEarly, out3.cardPlayRan, out3.allCaptions())
	}
	if len(out3.cardPlayStarts) != 1 {
		t.Fatalf("Turn 3: expected 1 reply playback.start, got %d", len(out3.cardPlayStarts))
	}

	// Complete selected reply msgBirchEarly -> ordered release: fresh reply B plays first!
	env.ackPlaybackCompleted(out3.cardPlayStarts[0])
	var bStart PlaybackStartMessage
	for _, it := range env.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			bStart = m
		}
	}
	if bStart.PlaybackID == "" || len(bStart.MessageIDs) != 1 || bStart.MessageIDs[0] != vm13354MsgBirchNew {
		t.Fatalf("after choice resolution: expected fresh reply B (%s) released first, got %+v", vm13354MsgBirchNew, bStart)
	}

	// Complete fresh reply B -> deferred replacement grouped catch-up C1/C2 releases next!
	env.ackPlaybackCompleted(bStart)
	var cStart PlaybackStartMessage
	for _, it := range env.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			cStart = m
		}
	}
	if cStart.PlaybackID == "" || len(cStart.MessageIDs) != 2 {
		t.Fatalf("after B completed: expected deferred replacement grouped catch-up C1/C2 released, got %+v", cStart)
	}
}

// ============================================================================
// R3-2: Unrelated turn clears stale choice and releases deferred replacement
// after the unrelated receipt completes; stale choice rejected afterwards.
// ============================================================================

func TestVM13354R3_UnrelatedTurnClearsChoiceAndReleasesDeferredReplacement(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items1 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items1, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.ackPlaybackCompleted(out1.starts[0])
	env.s.DrainOutboundOrdered()

	// Replacement backlog arrives while waiting for human -> held, 0 auto-start.
	env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
	items2 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
		vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
	}
	if err := env.s.DeliverInitialBacklog(context.Background(), items2); err != nil {
		t.Fatalf("DeliverInitialBacklog(items2): %v", err)
	}
	assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "while_waiting_before_unrelated_turn")

	// Unrelated turn clears open summaryClarify and answers Maple.
	outUnrel := env.sayAndDrainCardPlay("what did Maple say")
	env.assertZeroDispatch()
	if len(outUnrel.newQueries) != 1 || !strings.Contains(outUnrel.allCaptions(), "quarterly backup green") {
		t.Fatalf("unrelated turn failed: queries=%d captions=%q", len(outUnrel.newQueries), outUnrel.allCaptions())
	}
	if len(outUnrel.starts) != 1 {
		t.Fatalf("expected 1 receipt playback.start for Maple, got %d", len(outUnrel.starts))
	}

	// Completing unrelated receipt releases deferred replacement Summary 2.
	env.ackPlaybackCompleted(outUnrel.starts[0])
	var ps2 PlaybackStartMessage
	var cap2 CaptionUpdateMessage
	for _, it := range env.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps2 = m
		}
		if m, ok := it.Message.(CaptionUpdateMessage); ok && m.RecapStatus == RecapStatusPlaying {
			cap2 = m
		}
	}
	if ps2.PlaybackID == "" || cap2.RecapID == "" {
		t.Fatalf("expected deferred Summary 2 after unrelated receipt completed, got ps2=%+v cap2=%+v", ps2, cap2)
	}
	if err := env.s.HandleRecapPresented(RecapPresentedMessage{
		V: ProtocolVersion, Type: TypeRecapPresented, Epoch: env.epoch,
		RecapID: cap2.RecapID, PlaybackID: ps2.PlaybackID, Generation: ps2.Generation,
	}); err != nil {
		t.Fatalf("HandleRecapPresented(Summary 2): %v", err)
	}
	env.ackPlaybackCompleted(ps2)
	env.s.DrainOutboundOrdered()

	// Stale Summary-1 choice must neither play msgBirchEarly nor substitute msgBirchSuper.
	outStale := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(outStale.cardPlayRan) != 0 || strings.Contains(outStale.allCaptions(), "Deploy checklist gates") || strings.Contains(outStale.allCaptions(), "Release notes approved") {
		t.Fatalf("stale choice played old or substituted new: cardPlayRan=%+v captions=%q", outStale.cardPlayRan, outStale.allCaptions())
	}
}

// ============================================================================
// R3-3: Explicit Stop prevents auto-restart of deferred reply or recap.
// ============================================================================

func TestVM13354R3_ExplicitStopPreventsAutoRestart(t *testing.T) {
	env, _ := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items1 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items1, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	clarifyPS := out1.starts[0]

	// Both a fresh reply B and a grouped backlog arrive while clarification is active.
	replyB := vm13354Incoming(vm13354MsgBirchNew, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
		"moisture", "Afternoon soil moisture report is ready.", true, env.now.Add(-1*time.Minute))
	if err := env.s.DeliverDelayedReply(context.Background(), replyB); err != nil {
		t.Fatalf("DeliverDelayedReply(B): %v", err)
	}
	env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
	items2 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
		vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
	}
	if err := env.s.DeliverInitialBacklog(context.Background(), items2); err != nil {
		t.Fatalf("DeliverInitialBacklog(items2): %v", err)
	}
	env.s.DrainOutboundOrdered()

	// Explicit user Stop cancels active clarification and MUST prevent any auto-restart!
	if err := env.s.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
		Generation: clarifyPS.Generation, PlaybackID: clarifyPS.PlaybackID, Reason: "user_stop",
	}); err != nil {
		t.Fatalf("HandleSessionCancel: %v", err)
	}
	for _, it := range env.s.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("explicit Stop must prevent auto-restart, but started %+v", ps)
		}
	}
	// Even after an unrelated turn finishes, stopped items must stay held (no auto-restart).
	outUnrel := env.sayAndDrainCardPlay("what did Maple say")
	if len(outUnrel.starts) == 1 {
		env.ackPlaybackCompleted(outUnrel.starts[0])
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("explicit Stop must keep deferred backlog/replies held after later turn, but started %+v", ps)
			}
		}
	}
}

// ============================================================================
// R3-4: Timeout clears stale choice and genuine later replacement invalidates
// old clarification choices.
// ============================================================================

func TestVM13354R3_TimeoutClearsChoiceAndGenuineLaterReplacementInvalidates(t *testing.T) {
	env, now := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items1 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items1, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.ackPlaybackCompleted(out1.starts[0])
	env.s.DrainOutboundOrdered()

	// Advance clock past TTL -> choice window expires cleanly.
	*now = now.Add(5 * time.Minute)

	// Genuine later replacement Summary 2 arrives after expiry and starts immediately.
	env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
	items2 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
		vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
	}
	env.startAndConfirmRecap(items2, true)

	// Stale Summary-1 choice neither plays msgBirchEarly nor substitutes msgBirchSuper.
	outStale := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(outStale.cardPlayRan) != 0 || strings.Contains(outStale.allCaptions(), "Deploy checklist gates") || strings.Contains(outStale.allCaptions(), "Release notes approved") {
		t.Fatalf("stale Summary-1 choice played old or substituted new: cardPlayRan=%+v captions=%q", outStale.cardPlayRan, outStale.allCaptions())
	}
}

// ============================================================================
// R3-5: Separately wired baseline controls (trusted #13355 parentless Cedar +
// genuine supersession after exchange resolution).
// ============================================================================

func TestVM13354R3_SeparatelyWiredBaselineCases(t *testing.T) {
	t.Run("trusted_parentless_cedar_no_fake_parent", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		cedar := vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"", "Greenhouse temperature stayed steady overnight.", false, env.now.Add(-12*time.Minute))
		cedar.OrdinaryLiveAuthorized = true
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			cedar,
		}
		ps, _ := env.startAndConfirmRecap(items, true)
		if len(ps.MessageIDs) != 2 {
			t.Fatalf("expected 2 summarized messages, got %+v", ps.MessageIDs)
		}
		if env.replyParentVerified(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: ParentVerified must remain false")
		}
		out := env.sayAndDrainCardPlay("Read me the full message from Cedar")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgCedar1 || out.cardPlayRan[0].Rendition != RenditionFull || len(out.newQueries) != 0 {
			t.Fatalf("expected PendingCardPlay{%s, full} with 0 recall queries, got cardPlayRan=%+v queries=%d", vm13354MsgCedar1, out.cardPlayRan, len(out.newQueries))
		}
	})

	t.Run("genuine_supersession_after_exchange_resolution", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
		items1 := []IncomingReply{
			vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items1, true)

		// Turn 1 opens Summary-1 clarification; prompt finishes EOF.
		out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.ackPlaybackCompleted(out1.starts[0])
		env.s.DrainOutboundOrdered()

		// Human resolves the exchange with an unrelated turn (Maple), completing receipt.
		outResolve := env.sayAndDrainCardPlay("what did Maple say")
		env.ackPlaybackCompleted(outResolve.starts[0])
		env.s.DrainOutboundOrdered()

		// Genuine later Summary 2 arrives and confirms.
		env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
		items2 := []IncomingReply{
			vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
			vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
		}
		env.startAndConfirmRecap(items2, true)

		// Stale Summary-1 choice neither plays msgBirchEarly nor substitutes msgBirchSuper.
		outStale := env.sayAndDrainCardPlay("the deploy checklist one")
		env.assertZeroDispatch()
		if len(outStale.cardPlayRan) != 0 || strings.Contains(outStale.allCaptions(), "Deploy checklist gates") || strings.Contains(outStale.allCaptions(), "Release notes approved") {
			t.Fatalf("stale Summary-1 choice played old or substituted new: cardPlayRan=%+v captions=%q", outStale.cardPlayRan, outStale.allCaptions())
		}
	})
}

// ============================================================================
// R4-1: Stop AFTER clarification EOF while waiting (B queued in pendingOrder,
// C1/C2 deferred, valid current generation, empty PlaybackID).
// ============================================================================

func TestVM13354R4_StopAfterClarificationEOFWhileWaiting(t *testing.T) {
	setupWaitingAfterEOF := func(t *testing.T) (*vm13354Env, PlaybackStartMessage) {
		t.Helper()
		env, _ := newVM13354R2Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
		items1 := []IncomingReply{
			vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items1, true)

		out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
		if len(out1.starts) != 1 || out1.starts[0].Kind != PlaybackKindClarification {
			t.Fatalf("expected PlaybackKindClarification, got %+v", out1.starts)
		}
		clarifyPS := out1.starts[0]

		// Clarification reaches EOF -> activePlayback is now nil while summaryClarify stays live!
		env.ackPlaybackCompleted(clarifyPS)
		assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "at_clarify_eof")

		// While waiting after EOF: B arrives (queued only in pendingOrder) and C1/C2 arrive (deferred).
		replyB := vm13354Incoming(vm13354MsgBirchNew, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"moisture", "Afternoon soil moisture report is ready.", true, env.now.Add(-1*time.Minute))
		if err := env.s.DeliverDelayedReply(context.Background(), replyB); err != nil {
			t.Fatalf("DeliverDelayedReply(B): %v", err)
		}
		assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "on_B_arrival_while_waiting")

		env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
		items2 := []IncomingReply{
			vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
			vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
		}
		if err := env.s.DeliverInitialBacklog(context.Background(), items2); err != nil {
			t.Fatalf("DeliverInitialBacklog(C1/C2): %v", err)
		}
		assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "on_C1C2_arrival_while_waiting")

		return env, clarifyPS
	}

	t.Run("valid_stop_after_eof_empty_playback_id_fences_B_and_C_preserves_manual_and_fresh", func(t *testing.T) {
		env, clarifyPS := setupWaitingAfterEOF(t)

		// Valid current-generation Stop AFTER clarification EOF with empty PlaybackID.
		if err := env.s.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
			Generation: clarifyPS.Generation, PlaybackID: "", Reason: "user_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel(valid stop after EOF): %v", err)
		}
		// 1. No auto-restart on drain.
		assertNoAutoAudio(t, env.s.DrainOutboundOrdered(), "after_valid_stop_drain")

		// 2. No auto-restart after an unrelated turn completes!
		outUnrel := env.sayAndDrainCardPlay("what did Maple say")
		if len(outUnrel.starts) != 1 {
			t.Fatalf("expected 1 Maple receipt playback.start, got %d", len(outUnrel.starts))
		}
		env.ackPlaybackCompleted(outUnrel.starts[0])
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("stop-after-EOF: B or C1/C2 auto-restarted after unrelated turn: %+v", ps)
			}
		}

		// 3. Manual play of B remains available!
		admitted, err := env.s.AdmitCardAction(CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: env.epoch,
			MessageID: vm13354MsgBirchNew, Action: CardActionSelected,
		})
		if err != nil || !admitted {
			t.Fatalf("manual play of B must remain available after Stop: admitted=%v err=%v", admitted, err)
		}
		env.s.RunPendingCardPlay(context.Background(), nil, nil)
		var manualPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				manualPS = ps
			}
		}
		if manualPS.PlaybackID == "" || len(manualPS.MessageIDs) != 1 || manualPS.MessageIDs[0] != vm13354MsgBirchNew {
			t.Fatalf("expected manual playback of B (%s), got %+v", vm13354MsgBirchNew, manualPS)
		}
		env.ackPlaybackCompleted(manualPS)
		env.s.DrainOutboundOrdered()

		// 4. Fresh arrival AFTER Stop is unaffected and plays normally!
		fresh := vm13354Incoming(vm13354MsgMapleHistory, "Maple", vm13354AgentMapleOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"backup", "Maple history note: quarterly backup green.", true, env.now)
		if err := env.s.DeliverDelayedReply(context.Background(), fresh); err != nil {
			t.Fatalf("DeliverDelayedReply(fresh after stop): %v", err)
		}
		var freshPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				freshPS = ps
			}
		}
		if freshPS.PlaybackID == "" || len(freshPS.MessageIDs) != 1 || freshPS.MessageIDs[0] != vm13354MsgMapleHistory {
			t.Fatalf("fresh arrival after Stop must play normally, got %+v", freshPS)
		}
	})

	t.Run("stale_stop_after_eof_is_harmless", func(t *testing.T) {
		env, clarifyPS := setupWaitingAfterEOF(t)

		// Stale-generation Stop (Generation < current) with empty PlaybackID must be completely harmless.
		if err := env.s.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
			Generation: clarifyPS.Generation - 1, PlaybackID: "", Reason: "stale_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel(stale stop): %v", err)
		}
		env.s.DrainOutboundOrdered()

		// Original choice still works!
		outChoice := env.sayAndDrainCardPlay("the deploy checklist one")
		env.assertZeroDispatch()
		if len(outChoice.cardPlayRan) != 1 || outChoice.cardPlayRan[0].MessageID != vm13354MsgBirchEarly || outChoice.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("stale Stop must not clear live summaryClarify: cardPlayRan=%+v captions=%q", outChoice.cardPlayRan, outChoice.allCaptions())
		}
		// After selected reply completes, queued B still releases automatically!
		env.ackPlaybackCompleted(outChoice.cardPlayStarts[0])
		var bPS PlaybackStartMessage
		for _, it := range env.s.DrainOutboundOrdered() {
			if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				bPS = ps
			}
		}
		if bPS.PlaybackID == "" || len(bPS.MessageIDs) != 1 || bPS.MessageIDs[0] != vm13354MsgBirchNew {
			t.Fatalf("stale Stop must not fence queued B: got %+v", bPS)
		}
	})
}

// ============================================================================
// R4-2: Paired >400-rune long-original cases (explicit PreviewOnly + exact
// FullOriginalLoader, explicit RecapPreview, and fail-closed unavailable
// with zero completion credit).
// ============================================================================

func TestVM13354R4_PairedLongOriginalCases(t *testing.T) {
	longOriginal := vm13354LongBirchOriginal()
	if n := utf8.RuneCountInString(longOriginal); n <= 400 {
		t.Fatalf("fixture error: longOriginal must exceed 400 runes, got %d", n)
	}

	t.Run("preview_only_with_exact_loader_plays_full_507_rune_original", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said audit stage check passed cleanly. Cedar said greenhouse temperature stayed steady overnight.")
		var loaderCalls int
		env.s.SetFullOriginalLoader(func(_ context.Context, messageID, sourceKey, senderAgentID string) (string, bool, error) {
			loaderCalls++
			if messageID == vm13354MsgBirchLong && sourceKey == "message:"+vm13354MsgBirchLong && senderAgentID == vm13354AgentBirchOrchard {
				return longOriginal, true, nil
			}
			return "", false, nil
		})
		birch := vm13354Incoming(vm13354MsgBirchLong, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"audit", "Audit stage check passed cleanly.", true, env.now.Add(-9*time.Minute))
		birch.PreviewOnly = true
		items := []IncomingReply{
			birch,
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)
		if env.replyCompleted(vm13354MsgBirchLong) || env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("summary completion must never grant full-original credit")
		}

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries, got %d", len(out.newQueries))
		}
		if loaderCalls != 1 {
			t.Fatalf("expected 1 exact-ID FullOriginalLoader call, got %d", loaderCalls)
		}
		if out.hasCaption(RecallOriginalTooLongText) {
			t.Fatalf("unexpected 400-rune recall cap refusal")
		}
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirchLong || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("expected PendingCardPlay{%s, full}, got %+v", vm13354MsgBirchLong, out.cardPlayRan)
		}
		if !strings.Contains(out.allCaptions(), vm13354LongFinalSentence) {
			t.Fatalf("expected distinct final sentence %q in full playback, got %q", vm13354LongFinalSentence, out.allCaptions())
		}
		if env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("original must not be completed before validated EOF ack")
		}
		env.ackPlaybackCompleted(out.cardPlayStarts[0])
		if !env.replyCompleted(vm13354MsgBirchLong) || env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("expected Birch completed after EOF and Cedar still unplayed")
		}
	})

	t.Run("explicit_recap_preview_summarizes_and_plays_full_507_rune_body", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said audit stage check passed cleanly. Cedar said greenhouse temperature stayed steady overnight.")
		birch := vm13354Incoming(vm13354MsgBirchLong, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"audit", longOriginal, true, env.now.Add(-9*time.Minute))
		birch.RecapPreview = "Audit stage check passed cleanly."
		items := []IncomingReply{
			birch,
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		ps, _ := env.startAndConfirmRecap(items, true)
		if len(ps.MessageIDs) != 2 {
			t.Fatalf("expected 2 summarized messages with explicit RecapPreview, got %+v", ps.MessageIDs)
		}
		if env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("summary completion must never grant full-original credit")
		}

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries, got %d", len(out.newQueries))
		}
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirchLong || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("expected PendingCardPlay{%s, full}, got %+v", vm13354MsgBirchLong, out.cardPlayRan)
		}
		if !strings.Contains(out.allCaptions(), vm13354LongFinalSentence) {
			t.Fatalf("expected distinct final sentence %q in full playback, got %q", vm13354LongFinalSentence, out.allCaptions())
		}
		env.ackPlaybackCompleted(out.cardPlayStarts[0])
		if !env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("expected Birch completed after validated EOF ack")
		}
	})

	t.Run("preview_only_unavailable_fails_closed_with_zero_credit", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "Birch said audit stage check passed cleanly. Cedar said greenhouse temperature stayed steady overnight.")
		env.s.SetFullOriginalLoader(func(_ context.Context, _, _, _ string) (string, bool, error) {
			return "", false, nil
		})
		birch := vm13354Incoming(vm13354MsgBirchLong, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"audit", "Audit stage check passed cleanly.", true, env.now.Add(-9*time.Minute))
		birch.PreviewOnly = true
		items := []IncomingReply{
			birch,
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.cardPlayStarts) != 0 || out.cardPlayFrames != 0 {
			t.Fatalf("unavailable PreviewOnly must emit 0 playback starts/frames, got starts=%d frames=%d", len(out.cardPlayStarts), out.cardPlayFrames)
		}
		if strings.Contains(out.allCaptions(), "Audit stage check passed cleanly.") {
			t.Fatalf("unavailable PreviewOnly must never speak preview as full original, got %q", out.allCaptions())
		}
		if env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("unavailable fallback must grant 0 full-original completion credit")
		}
	})
}

func TestVM13354R4_PlaybackAck_EmptySenderAgentIDCompletesAndRevokedNonEmptyCancels(t *testing.T) {
	t.Run("empty_sender_agent_id_with_access_checker_completes", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "")
		msgID := "msg_empty_sender_ack"
		if err := env.s.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID:  msgID,
			Sender:     "build-red",
			Project:    "red",
			Summary:    "Build finished cleanly.",
			FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		var pbStart *PlaybackStartMessage
		for _, item := range env.s.DrainOutboundOrdered() {
			if ps, ok := item.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				cp := ps
				pbStart = &cp
			}
		}
		if pbStart == nil {
			t.Fatalf("expected reply playback.start for empty-SenderAgentID reply")
		}
		if err := env.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      env.epoch,
			Generation: pbStart.Generation,
			PlaybackID: pbStart.PlaybackID,
			Seq:        0,
			Status:     PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(progress): %v", err)
		}
		if err := env.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      env.epoch,
			Generation: pbStart.Generation,
			PlaybackID: pbStart.PlaybackID,
			Seq:        3,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed): %v", err)
		}
		var sawCompletedCard bool
		for _, item := range env.s.DrainOutboundOrdered() {
			if card, ok := item.Message.(ReplyCardMessage); ok && card.MessageID == msgID && card.PlaybackState == CardPlaybackCompleted {
				sawCompletedCard = true
			}
		}
		if !sawCompletedCard {
			t.Fatalf("expected CardPlaybackCompleted for empty-SenderAgentID reply")
		}
		if !env.replyCompleted(msgID) {
			t.Fatalf("expected Completed=true after validated EOF ack")
		}
		acks := env.s.DrainReplyAcks()
		if len(acks) == 0 || acks[len(acks)-1].MessageID != msgID {
			t.Fatalf("expected ReplyAckEvent for %s, got %+v", msgID, acks)
		}
	})

	t.Run("non_empty_sender_agent_id_revoked_before_completed_ack_cancels_without_credit", func(t *testing.T) {
		env, _ := newVM13354R2Env(t, "")
		msgID := "msg_revoked_sender_ack"
		if err := env.s.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID:     msgID,
			Sender:        "Birch",
			SenderAgentID: vm13354AgentBirchOrchard,
			Project:       vm13354ProjOrchardName,
			ProjectID:     vm13354ProjOrchardID,
			Summary:       "Audit finished cleanly.",
			FrameCount:    4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		var pbStart *PlaybackStartMessage
		for _, item := range env.s.DrainOutboundOrdered() {
			if ps, ok := item.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
				cp := ps
				pbStart = &cp
			}
		}
		if pbStart == nil {
			t.Fatalf("expected reply playback.start for Birch")
		}
		// Revoke access before EOF completion ACK arrives.
		env.rec.revoke(vm13354AgentBirchOrchard)
		if err := env.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      env.epoch,
			Generation: pbStart.Generation,
			PlaybackID: pbStart.PlaybackID,
			Seq:        3,
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed after revoke): %v", err)
		}
		var sawCancel bool
		for _, item := range env.s.DrainOutboundOrdered() {
			if end, ok := item.Message.(PlaybackEndMessage); ok && end.PlaybackID == pbStart.PlaybackID && end.Reason == PlaybackEndCancelled {
				sawCancel = true
			}
		}
		if !sawCancel {
			t.Fatalf("expected cancelled playback.end on revoked non-empty SenderAgentID completion ACK")
		}
		if env.replyCompleted(msgID) {
			t.Fatalf("revoked reply must not receive completion credit")
		}
		if acks := env.s.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 ReplyAckEvents for revoked reply, got %+v", acks)
		}
	})
}
