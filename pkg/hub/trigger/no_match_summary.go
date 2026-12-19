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

package trigger

import (
	"cmp"
	"encoding/json"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

const (
	// NoMatchSummaryVersion is the persisted JSON schema version for
	// trigger_events.no_match_summary (ptone/scion#9780).
	NoMatchSummaryVersion = 1
	// DefaultNoMatchCandidateLimit is the maximum number of candidate entries
	// retained in a persisted no-match summary.
	DefaultNoMatchCandidateLimit = 5
	// DefaultNoMatchSummaryCapBytes is the hard byte cap on serialized
	// no_match_summary JSON (2 KiB).
	DefaultNoMatchSummaryCapBytes = store.MaxTriggerEventNoMatchSummaryBytes
)

// NoMatchRejectedBy identifies the first non-passing match_rules element for a
// candidate trigger whose match_types matched. Content-free: element index and
// closed-set class/reason only (never provenance or rule text).
type NoMatchRejectedBy struct {
	Index  int    `json:"i"`
	Class  string `json:"class"`
	Reason string `json:"reason,omitempty"`
}

// NoMatchCandidate is one content-free candidate entry in a persisted
// no-match summary. Never carries Trigger.Name, subject values, attribute
// values, provenance, or rule text.
type NoMatchCandidate struct {
	TriggerID  string               `json:"trigger_id"`
	Revision   int                  `json:"revision"`
	Outcome    string               `json:"outcome"`
	Reason     string               `json:"reason,omitempty"`
	Types      CandidateTypesResult `json:"types"`
	RejectedBy *NoMatchRejectedBy   `json:"rejected_by,omitempty"`
}

// NoMatchSummary is the persisted JSON v1 document stored in
// trigger_events.no_match_summary and returned as noMatch on
// GET /api/v1/projects/{id}/trigger-events/{eventId} (ptone/scion#9780).
// HiddenCount is read-side only (populated on GET for agent callers) and is
// never set by BuildNoMatchSummary or persisted.
type NoMatchSummary struct {
	Version     int                `json:"v"`
	Evaluated   int                `json:"evaluated"`
	Truncated   bool               `json:"truncated,omitempty"`
	Sampled     bool               `json:"sampled,omitempty"`
	Candidates  []NoMatchCandidate `json:"candidates,omitempty"`
	HiddenCount int                `json:"hiddenCount,omitempty"`
}

// BuildSampledNoMatchSummary returns the minimal JSON v1 summary written when
// the per-source no-match limiter has been exceeded.
func BuildSampledNoMatchSummary(evaluated int) []byte {
	b, _ := json.Marshal(NoMatchSummary{
		Version:   NoMatchSummaryVersion,
		Evaluated: evaluated,
		Sampled:   true,
	})
	return b
}

// BuildNoMatchSummary constructs a bounded, content-free JSON v1 no-match
// summary from evaluated CandidateTrace entries. Returns (nil, false) when
// cands is empty.
func BuildNoMatchSummary(cands []CandidateTrace, limit, capBytes int) ([]byte, bool) {
	if len(cands) == 0 {
		return nil, false
	}
	if limit <= 0 {
		limit = DefaultNoMatchCandidateLimit
	}
	if capBytes <= 0 {
		capBytes = DefaultNoMatchSummaryCapBytes
	}

	type ranked struct {
		rank int
		cand CandidateTrace
	}
	ordered := make([]ranked, len(cands))
	for i, c := range cands {
		ordered[i] = ranked{
			rank: noMatchReasonRank(c.Reason),
			cand: c,
		}
	}
	slices.SortStableFunc(ordered, func(a, b ranked) int {
		return cmp.Compare(a.rank, b.rank)
	})

	keep := min(len(ordered), limit)
	out := make([]NoMatchCandidate, keep)
	for i := 0; i < keep; i++ {
		out[i] = toNoMatchCandidate(ordered[i].cand)
	}

	summary := NoMatchSummary{
		Version:    NoMatchSummaryVersion,
		Evaluated:  len(cands),
		Truncated:  len(cands) > keep,
		Candidates: out,
	}

	if b, err := json.Marshal(summary); err == nil && len(b) <= capBytes {
		return b, true
	}

	// Step 1 of cap degradation: drop rejected_by from all candidates.
	for i := range summary.Candidates {
		summary.Candidates[i].RejectedBy = nil
	}
	if b, err := json.Marshal(summary); err == nil && len(b) <= capBytes {
		return b, true
	}

	// Step 2 of cap degradation: drop candidates from the tail.
	for len(summary.Candidates) > 0 {
		summary.Candidates = summary.Candidates[:len(summary.Candidates)-1]
		summary.Truncated = true
		if b, err := json.Marshal(summary); err == nil && len(b) <= capBytes {
			return b, true
		}
	}

	// Fallback for tiny caps: bare header with truncated=true.
	summary.Candidates = nil
	summary.Truncated = true
	b, _ := json.Marshal(summary)
	return b, true
}

func toNoMatchCandidate(c CandidateTrace) NoMatchCandidate {
	nc := NoMatchCandidate{
		TriggerID: c.Trigger.ID,
		Revision:  c.Trigger.Revision,
		Outcome:   c.Outcome,
		Reason:    c.Reason,
		Types:     CandidateTypesResult{Match: c.Types.Match},
	}
	if c.Types.Match && c.Reason != CandidateReasonTypes {
		for _, el := range c.Elements {
			if el.Class != triggerrule.MatchClassMatched {
				nc.RejectedBy = &NoMatchRejectedBy{
					Index:  el.Index,
					Class:  el.Class,
					Reason: el.Reason,
				}
				break
			}
		}
	}
	return nc
}

// noMatchReasonRank orders candidates by closeness to firing (§3.1):
//
//	0: element_false (types matched, where element evaluated false)
//	1: uncertain / budget / failed (and other post-type evaluation stops)
//	2: paused / source_mismatch (and source/origin exclusions)
//	3: types mismatch (and fallback)
func noMatchReasonRank(reason string) int {
	switch reason {
	case CandidateReasonElementFalse:
		return 0
	case CandidateReasonUncertain,
		CandidateReasonBudget,
		CandidateReasonFailed,
		CandidateReasonNotEvaluated,
		CandidateReasonSourceUnauthorized,
		CandidateReasonAgentNotAllowed,
		CandidateReasonInitiatorNotAuthorized,
		CandidateReasonCorruptActions:
		return 1
	case CandidateReasonPaused,
		CandidateReasonSourceMismatch,
		CandidateReasonAgentMessagesExcluded,
		CandidateReasonDirectExcluded,
		CandidateReasonSourceKindDisabled:
		return 2
	case CandidateReasonTypes:
		return 3
	default:
		return 3
	}
}
