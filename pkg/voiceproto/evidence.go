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
	"strings"
	"sync"
	"time"
)

// InputEvidence holds independent provider-supplied user input transcription
// for a committed utterance turn. It is kept strictly separate from model
// tool arguments, lives only in memory, is never logged or persisted or
// forwarded to the browser, and is cleared when the turn ends.
type InputEvidence struct {
	Text   string
	Final  bool
	Source string
	ItemID string
	// Conflicting is true when multiple distinct final transcriptions arrived
	// for the same turn/item before sealing.
	Conflicting bool
	// Unavailable is true when the turn's evidence window was ambiguous or
	// compromised (for example an out-of-window transcription frame, a prior
	// non-final turn on an itemless connection, or reader queue overflow).
	// Downstream gates fail closed on Unavailable.
	Unavailable bool
	// ArrivedAt records when the latest accepted input evidence chunk arrived.
	ArrivedAt time.Time
	// ProposalToFinalWait records the duration from tool proposal (or
	// response.done) to final same-turn input evidence arrival (0 when final
	// arrived before proposal or when final never arrived).
	ProposalToFinalWait time.Duration
	// Dropped counts content-free drop reasons observed by the per-turn bucket.
	Dropped EvidenceDropCounts
}

// Clone returns a shallow value copy of e (nil-safe).
func (e *InputEvidence) Clone() *InputEvidence {
	if e == nil {
		return nil
	}
	cp := *e
	return &cp
}

// Clear zeroes all in-memory fields so transcript text does not linger past
// the end of the turn.
func (e *InputEvidence) Clear() {
	if e == nil {
		return
	}
	*e = InputEvidence{}
}

// EvidenceTurnKey uniquely identifies a committed turn for evidence binding.
type EvidenceTurnKey struct {
	Epoch       uint64
	UtteranceID string
	StreamID    uint32
}

// EvidenceBucketState is the lifecycle state of a per-turn EvidenceBucket.
type EvidenceBucketState string

const (
	EvidenceBucketOpen     EvidenceBucketState = "open"
	EvidenceBucketSealed   EvidenceBucketState = "sealed"
	EvidenceBucketCanceled EvidenceBucketState = "canceled"
)

// EvidenceDropReason is a closed, content-free reason category explaining why
// an inbound input-transcription event was dropped.
type EvidenceDropReason string

const (
	EvidenceDropNone        EvidenceDropReason = ""
	EvidenceDropLate        EvidenceDropReason = "late_evidence"
	EvidenceDropWrongTurn   EvidenceDropReason = "wrong_turn"
	EvidenceDropWrongItem   EvidenceDropReason = "wrong_item"
	EvidenceDropAfterCancel EvidenceDropReason = "after_cancel"
	EvidenceDropConflicting EvidenceDropReason = "conflicting_final"
	EvidenceDropEmptyFinal  EvidenceDropReason = "empty_final"
	EvidenceDropUnavailable EvidenceDropReason = "evidence_unavailable"
)

// EvidenceDropCounts holds content-free drop counters per bucket.
type EvidenceDropCounts struct {
	Late        int
	WrongTurn   int
	WrongItem   int
	AfterCancel int
	Conflicting int
	EmptyFinal  int
	Unavailable int
}

// SealedEvidence is the immutable snapshot produced by sealing an
// EvidenceBucket. Partial (non-final) text is never promoted to Final.
type SealedEvidence struct {
	TurnKey             EvidenceTurnKey
	ItemID              string
	Source              string
	Text                string
	Final               bool
	Conflicting         bool
	Unavailable         bool
	Canceled            bool
	SealedAt            time.Time
	ProposalToFinalWait time.Duration
	Dropped             EvidenceDropCounts
}

// Clear zeroes transcript text on the sealed snapshot when the turn ends.
func (s *SealedEvidence) Clear() {
	if s == nil {
		return
	}
	s.Text = ""
}

// EvidenceObserver is an optional in-memory Session callback that receives the
// sealed per-turn evidence snapshot before it is zeroed at the end of
// RunCommittedTurn. It is used for offline tests and O4 measurement while
// pre-send enforcement is staged; observers must not log or persist Text.
type EvidenceObserver func(key EvidenceTurnKey, sealed *SealedEvidence)

// EvidenceBucket collects independent provider input transcription for a single
// committed turn, enforcing turn/item binding, single-shot sealing, cancel
// isolation, and non-promotion of partial transcripts.
type EvidenceBucket struct {
	mu                  sync.Mutex
	key                 EvidenceTurnKey
	committedItemID     string
	requireItemBinding  bool
	incrementalChunks   bool
	source              string
	state               EvidenceBucketState
	partialBuf          strings.Builder
	finalText           string
	hasFinal            bool
	conflicting         bool
	unavailable         bool
	arrivedAt           time.Time
	proposalToFinalWait time.Duration
	sealed              *SealedEvidence
	dropped             EvidenceDropCounts
}

// NewEvidenceBucket creates an open EvidenceBucket bound to key and source.
func NewEvidenceBucket(key EvidenceTurnKey, source string) *EvidenceBucket {
	return &EvidenceBucket{
		key:    key,
		source: source,
		state:  EvidenceBucketOpen,
	}
}

// RequireItemBinding configures the bucket to fail closed on any input event
// that arrives before SetCommittedItemID binds a non-empty item_id, or that
// carries an empty or mismatched item_id. Adapters whose wire protocol carries
// per-turn item IDs (such as OpenAI Realtime) enable this to prevent stale
// transcription events from a prior turn on the same connection from entering
// the new turn's bucket.
func (b *EvidenceBucket) RequireItemBinding() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen {
		return
	}
	b.requireItemBinding = true
}

// SetIncrementalChunks configures the bucket for providers whose input
// transcription arrives as incremental fragments with a finished marker (such
// as Gemini Live). When enabled, a final event accumulates with prior partial
// chunks unless the final event already repeats the partial prefix; an empty
// accumulated result still fails closed as empty_final.
func (b *EvidenceBucket) SetIncrementalChunks(enabled bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen {
		return
	}
	b.incrementalChunks = enabled
}

// MarkUnavailable marks the turn's evidence window as unavailable (fail
// closed). Buffered text is cleared and any subsequent AddInput calls are
// dropped as evidence_unavailable so ambiguous text is never attributed to the
// turn.
func (b *EvidenceBucket) MarkUnavailable() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen {
		return
	}
	b.unavailable = true
	b.partialBuf.Reset()
	b.finalText = ""
	b.hasFinal = false
	b.conflicting = false
}

// SetCommittedItemID binds the bucket to the provider's committed buffer item
// identifier (for example OpenAI's input_audio_buffer.committed item_id). Once
// set, events carrying a different non-empty item_id are dropped as wrong_item.
func (b *EvidenceBucket) SetCommittedItemID(itemID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen {
		return
	}
	if b.committedItemID == "" && strings.TrimSpace(itemID) != "" {
		b.committedItemID = strings.TrimSpace(itemID)
	}
}

// State returns the current lifecycle state of the bucket.
func (b *EvidenceBucket) State() EvidenceBucketState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// HasFinal reports whether at least one final transcription has been accepted.
func (b *EvidenceBucket) HasFinal() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hasFinal
}

// IsUnavailable reports whether the bucket has been marked Unavailable.
func (b *EvidenceBucket) IsUnavailable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unavailable
}

// Dropped returns a snapshot of content-free drop counters.
func (b *EvidenceBucket) Dropped() EvidenceDropCounts {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// SetProposalToFinalWait records the measured wait from tool proposal to final
// evidence arrival while the bucket is open.
func (b *EvidenceBucket) SetProposalToFinalWait(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen || d < 0 {
		return
	}
	b.proposalToFinalWait = d
}

// AddInput records a partial or final input transcription chunk. It is accepted
// only while the bucket is open, key matches the bucket's turnKey, and itemID
// matches the committed item (when bound). Rejected chunks are counted under
// closed drop reason categories without mutating accepted state.
func (b *EvidenceBucket) AddInput(key EvidenceTurnKey, itemID, text string, final bool, now time.Time) EvidenceDropReason {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case EvidenceBucketCanceled:
		b.dropped.AfterCancel++
		return EvidenceDropAfterCancel
	case EvidenceBucketSealed:
		b.dropped.Late++
		return EvidenceDropLate
	}
	if b.unavailable {
		b.dropped.Unavailable++
		return EvidenceDropUnavailable
	}

	if key != b.key {
		b.dropped.WrongTurn++
		return EvidenceDropWrongTurn
	}

	trimmedItem := strings.TrimSpace(itemID)
	if b.requireItemBinding {
		if b.committedItemID == "" || trimmedItem == "" || trimmedItem != b.committedItemID {
			b.dropped.WrongItem++
			return EvidenceDropWrongItem
		}
	} else if b.committedItemID != "" && trimmedItem != "" && trimmedItem != b.committedItemID {
		b.dropped.WrongItem++
		return EvidenceDropWrongItem
	}

	if final {
		trimmed := strings.TrimSpace(text)
		if b.incrementalChunks {
			prev := strings.TrimSpace(b.partialBuf.String())
			switch {
			case prev == "":
				// No prior partials: use trimmed text as-is.
			case trimmed == "":
				// Terminator chunk after non-empty partials: finalize accumulated text.
				trimmed = prev
			case strings.HasPrefix(strings.ToLower(trimmed), strings.ToLower(prev)):
				// Provider sent cumulative text on the finished event: avoid duplicating prev.
			default:
				// Incremental final fragment: append to accumulated partials.
				b.partialBuf.WriteString(text)
				trimmed = strings.TrimSpace(b.partialBuf.String())
			}
		}
		if trimmed == "" {
			b.dropped.EmptyFinal++
			return EvidenceDropEmptyFinal
		}
		if b.hasFinal {
			if !strings.EqualFold(b.finalText, trimmed) {
				b.conflicting = true
				b.dropped.Conflicting++
				return EvidenceDropConflicting
			}
			// Identical duplicate final is harmless; keep first.
			return EvidenceDropNone
		}
		b.finalText = trimmed
		b.hasFinal = true
		b.arrivedAt = now
		return EvidenceDropNone
	}

	// Partial delta: append without promoting to final.
	if text != "" {
		b.partialBuf.WriteString(text)
		b.arrivedAt = now
	}
	return EvidenceDropNone
}

// Seal freezes the bucket once and returns its SealedEvidence snapshot.
// Partial-only text is NEVER promoted to Final (O4). Calling Seal on an already
// sealed or canceled bucket returns the immutable snapshot without changing it.
func (b *EvidenceBucket) Seal(now time.Time) SealedEvidence {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.sealed != nil {
		cp := *b.sealed
		cp.Dropped = b.dropped
		return cp
	}

	if b.state == EvidenceBucketCanceled {
		snap := SealedEvidence{
			TurnKey:  b.key,
			ItemID:   b.committedItemID,
			Source:   b.source,
			Canceled: true,
			SealedAt: now,
			Dropped:  b.dropped,
		}
		b.sealed = &snap
		return snap
	}

	b.state = EvidenceBucketSealed
	text := ""
	if !b.unavailable {
		if b.hasFinal && !b.conflicting {
			text = b.finalText
		} else if !b.hasFinal {
			// Retain partial text only as non-final diagnostic input inside the
			// sealed snapshot; Final remains strictly false so downstream gates
			// treat partial-only at deadline as missing (never promoted to final).
			text = strings.TrimSpace(b.partialBuf.String())
		}
	}
	snap := SealedEvidence{
		TurnKey:             b.key,
		ItemID:              b.committedItemID,
		Source:              b.source,
		Text:                text,
		Final:               !b.unavailable && b.hasFinal && !b.conflicting,
		Conflicting:         !b.unavailable && b.conflicting,
		Unavailable:         b.unavailable,
		SealedAt:            now,
		ProposalToFinalWait: b.proposalToFinalWait,
		Dropped:             b.dropped,
	}
	b.sealed = &snap
	return snap
}

// Cancel transitions an open bucket to canceled and clears buffered text so
// late evidence cannot revive a canceled turn.
func (b *EvidenceBucket) Cancel() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != EvidenceBucketOpen {
		return
	}
	b.state = EvidenceBucketCanceled
	b.partialBuf.Reset()
	b.finalText = ""
	b.hasFinal = false
	b.conflicting = false
}

// Zero clears all in-memory transcript text held by the bucket.
func (b *EvidenceBucket) Zero() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.partialBuf.Reset()
	b.finalText = ""
	if b.sealed != nil {
		b.sealed.Clear()
	}
}

// ToInputEvidence converts a SealedEvidence snapshot into an InputEvidence
// struct suitable for ProviderPlan.Evidence.
func (s SealedEvidence) ToInputEvidence() *InputEvidence {
	return &InputEvidence{
		Text:                s.Text,
		Final:               s.Final,
		Source:              s.Source,
		ItemID:              s.ItemID,
		Conflicting:         s.Conflicting,
		Unavailable:         s.Unavailable,
		ArrivedAt:           s.SealedAt,
		ProposalToFinalWait: s.ProposalToFinalWait,
		Dropped:             s.Dropped,
	}
}
