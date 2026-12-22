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
	"fmt"
	"strings"
	"sync"
)

// EvidenceSource identifies where independent user-input evidence came from.
type EvidenceSource string

const (
	SourceUnknown     EvidenceSource = ""
	SourceGeminiInput EvidenceSource = "gemini_input_transcription"
	SourceOpenAIInput EvidenceSource = "openai_input_transcription"
	SourceSimulator   EvidenceSource = "simulator"
	SourceTextTurn    EvidenceSource = "text_turn"
)

// TurnKey binds evidence to a single committed voice turn.
type TurnKey struct {
	Epoch       uint64
	UtteranceID string
	StreamID    uint32
}

// Evidence is a single provider-supplied user-input transcription observation,
// kept strictly separate from model-generated tool arguments.
type Evidence struct {
	Text   string
	Final  bool
	Source EvidenceSource
	ItemID string
}

// Zero clears sensitive transcript text from memory.
func (e *Evidence) Zero() {
	if e == nil {
		return
	}
	e.Text = ""
	e.ItemID = ""
	e.Final = false
}

// String returns a redacted summary safe for logs; it never includes Text.
func (e Evidence) String() string {
	return fmt.Sprintf("Evidence{source=%q final=%t len=%d has_item=%t}", e.Source, e.Final, len(e.Text), e.ItemID != "")
}

// BucketState is the lifecycle state of an EvidenceBucket.
type BucketState string

const (
	BucketOpen     BucketState = "open"
	BucketSealed   BucketState = "sealed"
	BucketCanceled BucketState = "canceled"
)

// DropReason is a fixed, loggable vocabulary explaining why an evidence event
// was ignored by an EvidenceBucket.
type DropReason string

const (
	DropNone             DropReason = ""
	DropLateEvidence     DropReason = "late_evidence"
	DropWrongTurn        DropReason = "wrong_turn"
	DropWrongItem        DropReason = "wrong_item"
	DropAfterCancel      DropReason = "after_cancel"
	DropConflictingFinal DropReason = "conflicting_final"
)

// DropCounts tracks ignored evidence events by reason category.
type DropCounts struct {
	LateEvidence     int
	WrongTurn        int
	WrongItem        int
	AfterCancel      int
	ConflictingFinal int
}

// Total returns the total number of dropped events.
func (d DropCounts) Total() int {
	return d.LateEvidence + d.WrongTurn + d.WrongItem + d.AfterCancel + d.ConflictingFinal
}

// SealedEvidence is the immutable snapshot produced once an EvidenceBucket is
// sealed (or canceled). Partial (non-final) text is never promoted into Text:
// when only partial evidence arrived before sealing, PartialOnly is true,
// Final is false, and Text is empty.
type SealedEvidence struct {
	TurnKey     TurnKey
	ItemID      string
	Source      EvidenceSource
	Text        string
	Final       bool
	PartialOnly bool
	Conflicting bool
	Canceled    bool
	Drops       DropCounts
}

// Zero clears sensitive transcript text from the sealed snapshot.
func (s *SealedEvidence) Zero() {
	if s == nil {
		return
	}
	s.Text = ""
	s.ItemID = ""
}

// String returns a redacted summary safe for logs; it never includes Text.
func (s SealedEvidence) String() string {
	return fmt.Sprintf(
		"SealedEvidence{source=%q final=%t partial_only=%t conflicting=%t canceled=%t len=%d drops=%d}",
		s.Source, s.Final, s.PartialOnly, s.Conflicting, s.Canceled, len(s.Text), s.Drops.Total(),
	)
}

// EvidenceBucket collects turn-bound user-input transcription events until
// sealed or canceled. It is safe for concurrent use.
type EvidenceBucket struct {
	mu          sync.Mutex
	turnKey     TurnKey
	itemID      string
	source      EvidenceSource
	state       BucketState
	acceptedAny bool
	hasPartial  bool
	hasFinal    bool
	finalText   string
	finalNorm   string
	conflicting bool
	drops       DropCounts
	sealedSnap  *SealedEvidence
}

// NewEvidenceBucket creates an open EvidenceBucket bound to turnKey and
// optional provider itemID. If itemID is empty, it may be bound later via
// BindItemID before evidence arrives.
func NewEvidenceBucket(turnKey TurnKey, itemID string, source EvidenceSource) *EvidenceBucket {
	return &EvidenceBucket{
		turnKey: turnKey,
		itemID:  strings.TrimSpace(itemID),
		source:  source,
		state:   BucketOpen,
	}
}

// BindItemID binds the committed provider item ID while the bucket is open,
// unbound, and has not yet accepted any evidence. Subsequent AddInput calls
// with a different item ID are dropped as DropWrongItem.
func (b *EvidenceBucket) BindItemID(itemID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != BucketOpen || b.acceptedAny {
		return false
	}
	trimmed := strings.TrimSpace(itemID)
	if trimmed == "" {
		return false
	}
	if b.itemID != "" && b.itemID != trimmed {
		return false
	}
	b.itemID = trimmed
	return true
}

// AddInput records a user-input transcription event if the bucket is open,
// turnKey matches, and itemID matches any bound item ID. It returns (true,
// DropNone) when accepted, or (false, reason) when dropped and counted.
//
// Two distinct non-empty final transcripts for the same item mark the bucket as
// conflicting (and count DropConflictingFinal) so the gate fails closed.
func (b *EvidenceBucket) AddInput(turnKey TurnKey, itemID string, text string, final bool) (bool, DropReason) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if turnKey != b.turnKey {
		b.drops.WrongTurn++
		return false, DropWrongTurn
	}
	switch b.state {
	case BucketCanceled:
		b.drops.AfterCancel++
		return false, DropAfterCancel
	case BucketSealed:
		b.drops.LateEvidence++
		return false, DropLateEvidence
	}

	trimmedItem := strings.TrimSpace(itemID)
	if b.itemID != "" && trimmedItem != b.itemID {
		b.drops.WrongItem++
		return false, DropWrongItem
	}
	if b.itemID == "" && trimmedItem != "" {
		b.itemID = trimmedItem
	}
	b.acceptedAny = true

	trimmedText := strings.TrimSpace(text)
	if !final {
		if trimmedText != "" {
			b.hasPartial = true
		}
		return true, DropNone
	}

	// Final transcript event.
	if trimmedText == "" {
		return true, DropNone
	}
	norm := strings.Join(tokenize(trimmedText), " ")
	if b.hasFinal {
		if norm != b.finalNorm {
			b.conflicting = true
			b.finalText = ""
			b.drops.ConflictingFinal++
			return false, DropConflictingFinal
		}
		// Identical duplicate final is harmless.
		return true, DropNone
	}

	b.hasFinal = true
	b.finalText = trimmedText
	b.finalNorm = norm
	return true, DropNone
}

// Seal transitions an open bucket to sealed and returns the immutable
// SealedEvidence snapshot. Calling Seal more than once returns a copy of the
// original sealed snapshot; late events after Seal never mutate it.
//
// Partial (non-final) evidence is never promoted to final: if only partial
// evidence arrived, the snapshot has Final=false, PartialOnly=true, Text="".
func (b *EvidenceBucket) Seal() SealedEvidence {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.sealedSnap != nil {
		snap := *b.sealedSnap
		snap.Drops = b.drops
		return snap
	}

	if b.state == BucketCanceled {
		snap := SealedEvidence{
			TurnKey:  b.turnKey,
			ItemID:   b.itemID,
			Source:   b.source,
			Canceled: true,
			Drops:    b.drops,
		}
		b.sealedSnap = &snap
		return snap
	}

	b.state = BucketSealed
	snap := SealedEvidence{
		TurnKey: b.turnKey,
		ItemID:  b.itemID,
		Source:  b.source,
		Drops:   b.drops,
	}
	switch {
	case b.conflicting:
		snap.Conflicting = true
	case b.hasFinal:
		snap.Final = true
		snap.Text = b.finalText
	case b.hasPartial:
		snap.PartialOnly = true
	}

	// Zero mutable working fields now that the snapshot is sealed.
	b.finalText = ""
	b.finalNorm = ""
	b.sealedSnap = &snap
	return snap
}

// Cancel transitions an open bucket to canceled and clears any buffered text.
// If the bucket is already sealed, Cancel does not retroactively alter the
// sealed state (returns false).
func (b *EvidenceBucket) Cancel() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == BucketSealed {
		return false
	}
	b.state = BucketCanceled
	b.acceptedAny = false
	b.finalText = ""
	b.finalNorm = ""
	b.hasFinal = false
	b.hasPartial = false
	b.conflicting = false
	b.sealedSnap = &SealedEvidence{
		TurnKey:  b.turnKey,
		ItemID:   b.itemID,
		Source:   b.source,
		Canceled: true,
	}
	return true
}

// State returns the current lifecycle state of the bucket.
func (b *EvidenceBucket) State() BucketState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Drops returns a copy of the current drop counters.
func (b *EvidenceBucket) Drops() DropCounts {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.drops
}

// Zero clears any retained transcript text in the bucket and its sealed
// snapshot. Call when the turn ends.
func (b *EvidenceBucket) Zero() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finalText = ""
	b.finalNorm = ""
	if b.sealedSnap != nil {
		b.sealedSnap.Zero()
	}
}
