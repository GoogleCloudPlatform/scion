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
	"testing"
	"time"
)

func TestEvidenceBucket_SealingLateWrongItemCancelAndConflicting(t *testing.T) {
	now := time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC)
	key := EvidenceTurnKey{Epoch: 1, UtteranceID: "u1", StreamID: 1}
	otherKey := EvidenceTurnKey{Epoch: 1, UtteranceID: "u2", StreamID: 2}

	t.Run("final_and_late_dropped", func(t *testing.T) {
		b := NewEvidenceBucket(key, "openai_input_transcription")
		b.SetCommittedItemID("item_1")
		if r := b.AddInput(key, "item_1", "Tell Build ", false, now); r != EvidenceDropNone {
			t.Fatalf("partial drop = %q, want none", r)
		}
		if b.HasFinal() {
			t.Fatal("partial must not set HasFinal")
		}
		if r := b.AddInput(key, "item_1", "Tell Build in Atlas the test passed", true, now.Add(50*time.Millisecond)); r != EvidenceDropNone {
			t.Fatalf("final drop = %q, want none", r)
		}
		if !b.HasFinal() {
			t.Fatal("expected HasFinal after final input")
		}
		b.SetProposalToFinalWait(50 * time.Millisecond)

		snap := b.Seal(now.Add(60 * time.Millisecond))
		if !snap.Final || snap.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("sealed = %+v, want final text", snap)
		}
		if snap.ProposalToFinalWait != 50*time.Millisecond {
			t.Fatalf("wait = %v, want 50ms", snap.ProposalToFinalWait)
		}

		// Late evidence after seal must be ignored and counted.
		if r := b.AddInput(key, "item_1", "actually tell Deploy", true, now.Add(200*time.Millisecond)); r != EvidenceDropLate {
			t.Fatalf("late drop = %q, want %q", r, EvidenceDropLate)
		}
		snap2 := b.Seal(now.Add(250 * time.Millisecond))
		if snap2.Text != snap.Text || snap2.Dropped.Late != 1 {
			t.Fatalf("post-late seal = %+v, want unchanged text and Late=1", snap2)
		}

		b.Zero()
		if b.sealed.Text != "" {
			t.Fatal("Zero did not clear sealed text")
		}
	})

	t.Run("partial_only_never_promoted_to_final", func(t *testing.T) {
		b := NewEvidenceBucket(key, "gemini_input_transcription")
		if r := b.AddInput(key, "", "Tell Build...", false, now); r != EvidenceDropNone {
			t.Fatalf("partial drop = %q, want none", r)
		}
		snap := b.Seal(now.Add(1500 * time.Millisecond))
		if snap.Final {
			t.Fatal("partial-only evidence at deadline MUST NOT be promoted to Final")
		}
		// Late withdrawal/correction after seal is dropped.
		if r := b.AddInput(key, "", "actually cancel that", true, now.Add(1600*time.Millisecond)); r != EvidenceDropLate {
			t.Fatalf("late drop = %q, want %q", r, EvidenceDropLate)
		}
		if snap2 := b.Seal(now.Add(1700 * time.Millisecond)); snap2.Final {
			t.Fatal("late final after seal must not flip Final to true")
		}
	})

	t.Run("wrong_turn_and_wrong_item_dropped", func(t *testing.T) {
		b := NewEvidenceBucket(key, "openai_input_transcription")
		b.SetCommittedItemID("item_turn1")

		if r := b.AddInput(otherKey, "item_turn1", "wrong turn", true, now); r != EvidenceDropWrongTurn {
			t.Fatalf("wrong turn drop = %q, want %q", r, EvidenceDropWrongTurn)
		}
		if r := b.AddInput(key, "item_other", "wrong item", true, now); r != EvidenceDropWrongItem {
			t.Fatalf("wrong item drop = %q, want %q", r, EvidenceDropWrongItem)
		}
		snap := b.Seal(now.Add(10 * time.Millisecond))
		if snap.Final || snap.Text != "" {
			t.Fatalf("expected empty non-final snap, got %+v", snap)
		}
		if snap.Dropped.WrongTurn != 1 || snap.Dropped.WrongItem != 1 {
			t.Fatalf("dropped = %+v, want WrongTurn=1 WrongItem=1", snap.Dropped)
		}
	})

	t.Run("cancel_rejects_late_evidence", func(t *testing.T) {
		b := NewEvidenceBucket(key, "gemini_input_transcription")
		_ = b.AddInput(key, "", "Tell Build", false, now)
		b.Cancel()
		if b.State() != EvidenceBucketCanceled {
			t.Fatalf("state = %q, want canceled", b.State())
		}
		if r := b.AddInput(key, "", "Tell Build in Atlas the test passed", true, now.Add(10*time.Millisecond)); r != EvidenceDropAfterCancel {
			t.Fatalf("after cancel drop = %q, want %q", r, EvidenceDropAfterCancel)
		}
		snap := b.Seal(now.Add(20 * time.Millisecond))
		if !snap.Canceled || snap.Final || snap.Text != "" || snap.Dropped.AfterCancel != 1 {
			t.Fatalf("canceled snap = %+v", snap)
		}
	})

	t.Run("conflicting_finals_flagged_not_final", func(t *testing.T) {
		b := NewEvidenceBucket(key, "openai_input_transcription")
		b.SetCommittedItemID("item_1")
		if r := b.AddInput(key, "item_1", "Tell Build the test passed", true, now); r != EvidenceDropNone {
			t.Fatalf("first final drop = %q", r)
		}
		if r := b.AddInput(key, "item_1", "Tell Deploy the test passed", true, now.Add(5*time.Millisecond)); r != EvidenceDropConflicting {
			t.Fatalf("second conflicting final drop = %q, want %q", r, EvidenceDropConflicting)
		}
		snap := b.Seal(now.Add(10 * time.Millisecond))
		if !snap.Conflicting || snap.Final || snap.Text != "" || snap.Dropped.Conflicting != 1 {
			t.Fatalf("conflicting snap = %+v, want Conflicting=true Final=false Text=''", snap)
		}
	})

	t.Run("require_item_binding_rejects_unbound_and_empty_item", func(t *testing.T) {
		b := NewEvidenceBucket(key, "openai_input_transcription")
		b.RequireItemBinding()

		// Before SetCommittedItemID, any transcription event must be dropped as wrong_item.
		if r := b.AddInput(key, "item_prior_turn", "Tell Build in Atlas stale", true, now); r != EvidenceDropWrongItem {
			t.Fatalf("pre-binding drop = %q, want %q", r, EvidenceDropWrongItem)
		}
		if b.HasFinal() {
			t.Fatal("pre-binding event must not set HasFinal")
		}

		b.SetCommittedItemID("item_turn2")
		// Empty itemID must also be rejected when item binding is required.
		if r := b.AddInput(key, "", "missing item id", true, now.Add(5*time.Millisecond)); r != EvidenceDropWrongItem {
			t.Fatalf("empty item drop = %q, want %q", r, EvidenceDropWrongItem)
		}
		if r := b.AddInput(key, "item_turn2", "Tell Deploy in Atlas fresh", true, now.Add(10*time.Millisecond)); r != EvidenceDropNone {
			t.Fatalf("bound item drop = %q, want none", r)
		}
		snap := b.Seal(now.Add(15 * time.Millisecond))
		if !snap.Final || snap.Conflicting || snap.Text != "Tell Deploy in Atlas fresh" || snap.Dropped.WrongItem != 2 {
			t.Fatalf("sealed = %+v, want Final=true Conflicting=false Text='Tell Deploy in Atlas fresh' WrongItem=2", snap)
		}
	})

	t.Run("empty_final_fails_closed_without_promoting_partial", func(t *testing.T) {
		b := NewEvidenceBucket(key, "openai_input_transcription")
		b.RequireItemBinding()
		b.SetCommittedItemID("item_1")

		_ = b.AddInput(key, "item_1", "Tell Build...", false, now)
		if r := b.AddInput(key, "item_1", "   ", true, now.Add(10*time.Millisecond)); r != EvidenceDropEmptyFinal {
			t.Fatalf("empty final drop = %q, want %q", r, EvidenceDropEmptyFinal)
		}
		if b.HasFinal() {
			t.Fatal("empty final must not set HasFinal")
		}
		snap := b.Seal(now.Add(20 * time.Millisecond))
		if snap.Final || snap.Dropped.EmptyFinal != 1 {
			t.Fatalf("sealed = %+v, want Final=false EmptyFinal=1", snap)
		}
	})

	t.Run("incremental_chunks_accumulate_and_reject_empty_final", func(t *testing.T) {
		bEmpty := NewEvidenceBucket(key, "gemini_input_transcription")
		bEmpty.SetIncrementalChunks(true)
		if r := bEmpty.AddInput(key, "", "   ", true, now); r != EvidenceDropEmptyFinal {
			t.Fatalf("empty incremental final drop = %q, want %q", r, EvidenceDropEmptyFinal)
		}
		if snap := bEmpty.Seal(now.Add(5 * time.Millisecond)); snap.Final || snap.Dropped.EmptyFinal != 1 {
			t.Fatalf("empty incremental snap = %+v, want Final=false EmptyFinal=1", snap)
		}

		bFrag := NewEvidenceBucket(key, "gemini_input_transcription")
		bFrag.SetIncrementalChunks(true)
		_ = bFrag.AddInput(key, "", "Tell Build in Atlas ", false, now)
		if r := bFrag.AddInput(key, "", "the test passed", true, now.Add(10*time.Millisecond)); r != EvidenceDropNone {
			t.Fatalf("fragment final drop = %q, want none", r)
		}
		snap := bFrag.Seal(now.Add(15 * time.Millisecond))
		if !snap.Final || snap.Text != "Tell Build in Atlas the test passed" {
			t.Fatalf("incremental snap = %+v, want Final=true full accumulated text", snap)
		}
	})

	t.Run("mark_unavailable_fails_closed_and_drops_inputs", func(t *testing.T) {
		b := NewEvidenceBucket(key, "gemini_input_transcription")
		_ = b.AddInput(key, "", "Tell Build", false, now)
		b.MarkUnavailable()
		if r := b.AddInput(key, "", "Tell Build in Atlas the test passed", true, now.Add(5*time.Millisecond)); r != EvidenceDropUnavailable {
			t.Fatalf("unavailable drop = %q, want %q", r, EvidenceDropUnavailable)
		}
		snap := b.Seal(now.Add(10 * time.Millisecond))
		if !snap.Unavailable || snap.Final || snap.Text != "" || snap.Dropped.Unavailable != 1 {
			t.Fatalf("unavailable snap = %+v, want Unavailable=true Final=false Text='' Dropped.Unavailable=1", snap)
		}
	})
}
