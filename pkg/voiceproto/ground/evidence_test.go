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

package ground

import (
	"strings"
	"sync"
	"testing"
)

func TestEvidenceBucket_LifecycleAndSealing(t *testing.T) {
	tk := TurnKey{Epoch: 1, UtteranceID: "utt-1", StreamID: 7}
	otherTK := TurnKey{Epoch: 1, UtteranceID: "utt-2", StreamID: 7}

	t.Run("final_accepted_then_late_dropped", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "item-1", SourceOpenAIInput)

		if ok, reason := b.AddInput(tk, "item-1", "Tell Build", false); !ok || reason != DropNone {
			t.Fatalf("partial AddInput = (%v, %q), want (true, %q)", ok, reason, DropNone)
		}
		if ok, reason := b.AddInput(tk, "item-1", "Tell Build in Atlas the test passed", true); !ok || reason != DropNone {
			t.Fatalf("final AddInput = (%v, %q), want (true, %q)", ok, reason, DropNone)
		}

		snap := b.Seal()
		if !snap.Final || snap.PartialOnly || snap.Conflicting || snap.Canceled {
			t.Fatalf("unexpected sealed flags: %+v", snap)
		}
		if snap.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("sealed text = %q, want final text", snap.Text)
		}

		// Late evidence after seal must be dropped and never mutate the sealed snapshot.
		if ok, reason := b.AddInput(tk, "item-1", "never mind", true); ok || reason != DropLateEvidence {
			t.Fatalf("late AddInput = (%v, %q), want (false, %q)", ok, reason, DropLateEvidence)
		}
		if snap2 := b.Seal(); snap2.Text != "Tell Build in Atlas the test passed" || snap2.Drops.LateEvidence != 1 {
			t.Fatalf("second Seal = %+v, want unchanged text and LateEvidence=1", snap2)
		}
		// Cancel after seal does not alter sealed state.
		if b.Cancel() {
			t.Fatal("Cancel() after Seal() returned true, want false")
		}
		if b.State() != BucketSealed {
			t.Fatalf("State() = %q, want %q", b.State(), BucketSealed)
		}
	})

	t.Run("partial_only_never_promoted_and_late_correction_ignored", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "item-p", SourceGeminiInput)
		if ok, reason := b.AddInput(tk, "item-p", "Tell Build", false); !ok || reason != DropNone {
			t.Fatalf("partial AddInput = (%v, %q), want (true, %q)", ok, reason, DropNone)
		}

		// Deadline fires before final arrives: Seal() must NOT promote partial text.
		snap := b.Seal()
		if snap.Final {
			t.Fatal("PartialOnly bucket sealed with Final=true; timeout must never promote partial text")
		}
		if !snap.PartialOnly {
			t.Fatal("PartialOnly bucket sealed with PartialOnly=false, want true")
		}
		if snap.Text != "" {
			t.Fatalf("PartialOnly sealed Text = %q, want empty", snap.Text)
		}

		// Late correction or withdrawal after sealing is ignored.
		if ok, reason := b.AddInput(tk, "item-p", "Tell Build actually cancel that", true); ok || reason != DropLateEvidence {
			t.Fatalf("late correction AddInput = (%v, %q), want (false, %q)", ok, reason, DropLateEvidence)
		}

		// Verdict on PartialOnly must ask open clarification with zero names and no draft.
		v := Decide(Input{
			Evidence: &snap,
			Call: ProposedCall{
				TargetHint:  "build",
				ProjectHint: "atlas",
				Body:        "hello",
			},
			Resolved: ResolvedTarget{
				Status:      ResolutionResolved,
				AgentID:     "agent-build",
				ProjectID:   "proj-atlas",
				ProjectName: "Atlas",
				DisplayName: "Build",
				Slug:        "build",
				MatchKind:   MatchExact,
			},
			Origin: OriginSpeech,
		})
		if v.Kind != VerdictAskRecipient || v.Reason != ReasonPartialEvidence {
			t.Fatalf("PartialOnly Decide = %+v, want AskRecipient/partial_evidence", v)
		}
		if len(v.Candidates) != 0 {
			t.Fatalf("PartialOnly Candidates = %+v, want empty (no target named)", v.Candidates)
		}
	})

	t.Run("wrong_turn_and_wrong_item_dropped", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "", SourceOpenAIInput)
		if !b.BindItemID("item-committed") {
			t.Fatal("BindItemID failed on open unbound bucket")
		}
		if b.BindItemID("item-other") {
			t.Fatal("BindItemID allowed rebinding to a different item")
		}

		if ok, reason := b.AddInput(otherTK, "item-committed", "Tell Build hi", true); ok || reason != DropWrongTurn {
			t.Fatalf("wrong turn AddInput = (%v, %q), want (false, %q)", ok, reason, DropWrongTurn)
		}
		if ok, reason := b.AddInput(tk, "item-other", "Tell Build hi", true); ok || reason != DropWrongItem {
			t.Fatalf("wrong item AddInput = (%v, %q), want (false, %q)", ok, reason, DropWrongItem)
		}

		snap := b.Seal()
		if snap.Final || snap.PartialOnly || snap.Text != "" {
			t.Fatalf("unexpected snap after only dropped events: %+v", snap)
		}
		if snap.Drops.WrongTurn != 1 || snap.Drops.WrongItem != 1 || snap.Drops.Total() != 2 {
			t.Fatalf("unexpected drop counts: %+v", snap.Drops)
		}
	})

	t.Run("bind_item_id_refused_after_evidence_accepted", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "", SourceOpenAIInput)
		if ok, reason := b.AddInput(tk, "item-old", "Tell Build hi", true); !ok || reason != DropNone {
			t.Fatalf("first AddInput = (%v, %q), want (true, none)", ok, reason)
		}
		if b.BindItemID("item-new") {
			t.Fatal("BindItemID succeeded after evidence from another item was already accepted")
		}
		if ok, reason := b.AddInput(tk, "item-new", "Tell Build bye", true); ok || reason != DropWrongItem {
			t.Fatalf("second item AddInput = (%v, %q), want (false, %q)", ok, reason, DropWrongItem)
		}
		snap := b.Seal()
		if snap.ItemID != "item-old" || snap.Text != "Tell Build hi" {
			t.Fatalf("sealed snap = %+v, want ItemID=item-old Text=Tell Build hi", snap)
		}
	})

	t.Run("cancel_drops_subsequent_evidence", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "item-c", SourceGeminiInput)
		_, _ = b.AddInput(tk, "item-c", "Tell Build hi", true)
		if !b.Cancel() {
			t.Fatal("Cancel() returned false on open bucket")
		}
		if b.State() != BucketCanceled {
			t.Fatalf("State() = %q, want %q", b.State(), BucketCanceled)
		}
		if ok, reason := b.AddInput(tk, "item-c", "Tell Build hi", true); ok || reason != DropAfterCancel {
			t.Fatalf("after cancel AddInput = (%v, %q), want (false, %q)", ok, reason, DropAfterCancel)
		}
		snap := b.Seal()
		if !snap.Canceled || snap.Final || snap.Text != "" {
			t.Fatalf("canceled Seal = %+v, want Canceled=true Final=false Text=\"\"", snap)
		}
		if snap.Drops.AfterCancel != 1 {
			t.Fatalf("AfterCancel = %d, want 1", snap.Drops.AfterCancel)
		}
	})

	t.Run("conflicting_finals_fail_closed", func(t *testing.T) {
		b := NewEvidenceBucket(tk, "item-x", SourceOpenAIInput)
		if ok, _ := b.AddInput(tk, "item-x", "Tell Build hello", true); !ok {
			t.Fatal("first final rejected")
		}
		// Identical duplicate final is accepted.
		if ok, reason := b.AddInput(tk, "item-x", "tell build hello!", true); !ok || reason != DropNone {
			t.Fatalf("duplicate equivalent final = (%v, %q), want (true, none)", ok, reason)
		}
		// Different final for the same item marks bucket conflicting.
		if ok, reason := b.AddInput(tk, "item-x", "Tell Deploy goodbye", true); ok || reason != DropConflictingFinal {
			t.Fatalf("conflicting final = (%v, %q), want (false, %q)", ok, reason, DropConflictingFinal)
		}
		snap := b.Seal()
		if !snap.Conflicting || snap.Final || snap.Text != "" {
			t.Fatalf("conflicting Seal = %+v, want Conflicting=true Final=false Text=\"\"", snap)
		}
	})
}

func TestEvidence_PrivacyRedactionAndZero(t *testing.T) {
	secret := "secret-transcript-phrase-canary"
	ev := Evidence{Text: secret, Final: true, Source: SourceGeminiInput, ItemID: "item-1"}
	if strings.Contains(ev.String(), secret) {
		t.Fatalf("Evidence.String() leaked transcript text: %q", ev.String())
	}
	ev.Zero()
	if ev.Text != "" || ev.ItemID != "" || ev.Final {
		t.Fatalf("Evidence.Zero() did not clear fields: %+v", ev)
	}

	tk := TurnKey{Epoch: 2, UtteranceID: "utt-z", StreamID: 1}
	b := NewEvidenceBucket(tk, "item-z", SourceOpenAIInput)
	_, _ = b.AddInput(tk, "item-z", secret, true)
	snap := b.Seal()
	if strings.Contains(snap.String(), secret) {
		t.Fatalf("SealedEvidence.String() leaked transcript text: %q", snap.String())
	}
	b.Zero()
	snap2 := b.Seal()
	if snap2.Text != "" {
		t.Fatalf("after bucket.Zero(), Seal().Text = %q, want empty", snap2.Text)
	}
	snap.Zero()
	if snap.Text != "" {
		t.Fatalf("after snap.Zero(), snap.Text = %q, want empty", snap.Text)
	}
}

func TestEvidenceBucket_ConcurrentRaceClean(t *testing.T) {
	tk := TurnKey{Epoch: 3, UtteranceID: "utt-race", StreamID: 9}
	b := NewEvidenceBucket(tk, "item-r", SourceOpenAIInput)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = b.AddInput(tk, "item-r", "Tell Build the test passed", j%5 == 0)
				_ = b.State()
				_ = b.Drops()
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = b.Seal()
	}()
	wg.Wait()

	snap := b.Seal()
	if b.State() != BucketSealed {
		t.Fatalf("final state = %q, want sealed", b.State())
	}
	_ = snap.String()
	b.Zero()
}
