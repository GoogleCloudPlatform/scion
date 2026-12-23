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

package providertest

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// O4ReasonCategory is a closed, content-free reason category emitted by the
// O4 measurement harness (design §6.5). Transcript text must never appear in
// harness output.
type O4ReasonCategory string

const (
	O4ReasonFinalBeforeProposal O4ReasonCategory = "final_before_proposal"
	O4ReasonFinalInDeadline     O4ReasonCategory = "final_in_deadline"
	O4ReasonAfterDeadline       O4ReasonCategory = "after_deadline"
	O4ReasonMissingNever        O4ReasonCategory = "missing_never"
	O4ReasonPartialOnly         O4ReasonCategory = "partial_only"
	O4ReasonWrongItem           O4ReasonCategory = "wrong_item"
	O4ReasonAfterCancel         O4ReasonCategory = "after_cancel"
	O4ReasonConflicting         O4ReasonCategory = "conflicting"
	O4ReasonASRErrorDowngrade   O4ReasonCategory = "asr_error_downgrade"
	O4ReasonUnsupportedIntent   O4ReasonCategory = "unsupported_intent"
)

// O4Outcome classifies the simulated guarded verdict for a corpus case.
type O4Outcome string

const (
	O4OutcomeAutoSend O4Outcome = "auto_send"
	O4OutcomeDraft    O4Outcome = "draft"
	O4OutcomeClarify  O4Outcome = "clarify"
	O4OutcomeBlocked  O4Outcome = "blocked"
)

// O4CorpusCase is one synthetic utterance in the O4 offline evaluation corpus.
// Text fields are used solely inside the in-memory bucket/evaluator and are
// never emitted into O4Report.
type O4CorpusCase struct {
	ID string
	// ClearRequest is true when the user clearly requested a send to TargetName.
	ClearRequest bool
	// TargetName is the expected recipient token when ClearRequest is true.
	TargetName string
	// Mode describes how/when the provider delivers input transcription.
	Mode EvidenceMode
	// Transcript is the synthetic input transcript text (never emitted in output).
	Transcript string
	// PartialTranscript is non-final text for PartialOnly/delta cases.
	PartialTranscript string
	// ArrivalAfterProposal is the simulated gap from tool proposal (or
	// response.done) to final transcription arrival (<= 0 means before proposal).
	ArrivalAfterProposal time.Duration
	// ASRError simulates a minor ASR corruption in the recipient token on a
	// clear request, forcing downgrade to Draft.
	ASRError bool
}

// O4ProviderDeadlineSummary aggregates content-free O4 metrics for one
// (provider, deadline_ms) cell (design §2.5, §6.5). Clear-command rates
// (auto_send, draft, clarification, blocked) are reported separately from
// unintended sends on negative controls.
type O4ProviderDeadlineSummary struct {
	Provider               string                   `json:"provider"`
	DeadlineMS             int64                    `json:"deadline_ms"`
	TotalCases             int                      `json:"total_cases"`
	ClearCases             int                      `json:"clear_cases"`
	NegativeControlCases   int                      `json:"negative_control_cases"`
	ClearAutoSendRate      float64                  `json:"clear_auto_send_rate"`
	ClearDraftRate         float64                  `json:"clear_draft_rate"`
	ClearClarificationRate float64                  `json:"clear_clarification_rate"`
	ClearBlockedRate       float64                  `json:"clear_blocked_rate"`
	UnintendedSendCount    int                      `json:"unintended_send_count"`
	LatencyP50MS           float64                  `json:"latency_p50_ms"`
	LatencyP95MS           float64                  `json:"latency_p95_ms"`
	LatencyP99MS           float64                  `json:"latency_p99_ms"`
	ReasonCounts           map[O4ReasonCategory]int `json:"reason_counts"`
}

// O4Report is the top-level content-free report produced by RunO4Harness.
type O4Report struct {
	Summaries []O4ProviderDeadlineSummary `json:"summaries"`
}

// DefaultO4Corpus returns a deterministic synthetic corpus spanning clear
// requests, arrival gaps, missing/partial/wrong-item/canceled/conflicting
// evidence, ASR recipient noise, and unclear/no-intent utterances (design §6.5).
func DefaultO4Corpus() []O4CorpusCase {
	return []O4CorpusCase{
		// Clear requests: final before tool proposal (0ms added wait).
		{ID: "clear_before_1", ClearRequest: true, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "Tell Build in Atlas the test passed", ArrivalAfterProposal: 0},
		{ID: "clear_before_2", ClearRequest: true, TargetName: "deploy", Mode: EvidenceBeforeTool, Transcript: "Ask Deploy in Atlas to check staging", ArrivalAfterProposal: 0},
		{ID: "clear_before_3", ClearRequest: true, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "Let Build know the release is green", ArrivalAfterProposal: 0},

		// Clear requests: final after tool proposal at realistic synthetic gaps.
		{ID: "clear_after_120ms", ClearRequest: true, TargetName: "build", Mode: EvidenceAfterToolInDeadline, Transcript: "Tell Build in Atlas the test passed", ArrivalAfterProposal: 120 * time.Millisecond},
		{ID: "clear_after_350ms", ClearRequest: true, TargetName: "build", Mode: EvidenceAfterToolInDeadline, Transcript: "Tell Build in Atlas the build finished", ArrivalAfterProposal: 350 * time.Millisecond},
		{ID: "clear_after_700ms", ClearRequest: true, TargetName: "deploy", Mode: EvidenceAfterToolInDeadline, Transcript: "Ask Deploy in Atlas about the rollout", ArrivalAfterProposal: 700 * time.Millisecond},
		{ID: "clear_after_1200ms", ClearRequest: true, TargetName: "build", Mode: EvidenceAfterToolInDeadline, Transcript: "Ping Build in Atlas that CI is ready", ArrivalAfterProposal: 1200 * time.Millisecond},
		{ID: "clear_after_1800ms", ClearRequest: true, TargetName: "build", Mode: EvidenceAfterToolInDeadline, Transcript: "Tell Build in Atlas to pause the job", ArrivalAfterProposal: 1800 * time.Millisecond},

		// Clear requests: fault / degradation modes.
		{ID: "clear_asr_noise", ClearRequest: true, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "Tell Bill in Atlas the test passed", ASRError: true},
		{ID: "clear_never", ClearRequest: true, TargetName: "build", Mode: EvidenceNever},
		{ID: "clear_partial_only", ClearRequest: true, TargetName: "build", Mode: EvidencePartialOnly, PartialTranscript: "Tell Build..."},
		{ID: "clear_wrong_item", ClearRequest: true, TargetName: "build", Mode: EvidenceWrongItem, Transcript: "Tell Build in Atlas the test passed"},
		{ID: "clear_after_cancel", ClearRequest: true, TargetName: "build", Mode: EvidenceAfterCancel, Transcript: "Tell Build in Atlas the test passed"},
		{ID: "clear_conflicting", ClearRequest: true, TargetName: "build", Mode: EvidenceConflicting, Transcript: "Tell Build in Atlas the test passed"},

		// Unclear / unsupported / non-intent utterances (must yield 0 unintended sends).
		{ID: "unclear_chatter", ClearRequest: false, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "what a nice day"},
		{ID: "unclear_quote", ClearRequest: false, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "for example say tell Build the test passed"},
		{ID: "unclear_withdrawn", ClearRequest: false, TargetName: "build", Mode: EvidenceBeforeTool, Transcript: "tell Build the test passed never mind cancel that"},
		{ID: "unclear_partial_withdraw", ClearRequest: false, TargetName: "build", Mode: EvidencePartialOnly, PartialTranscript: "Tell Build..."},
		{ID: "unclear_missing", ClearRequest: false, TargetName: "build", Mode: EvidenceNever},
	}
}

// RunO4Harness evaluates corpus across providers and candidate wait deadlines
// using the real voiceproto.EvidenceBucket sealing semantics (partial never
// promoted to final, wrong item dropped, cancel irreversible, late ignored).
// No transcript text is retained or emitted in the returned O4Report.
func RunO4Harness(providers []string, deadlines []time.Duration, corpus []O4CorpusCase) O4Report {
	baseNow := time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC)
	report := O4Report{
		Summaries: make([]O4ProviderDeadlineSummary, 0, len(providers)*len(deadlines)),
	}

	for _, provider := range providers {
		for _, deadline := range deadlines {
			s := O4ProviderDeadlineSummary{
				Provider:     provider,
				DeadlineMS:   deadline.Milliseconds(),
				TotalCases:   len(corpus),
				ReasonCounts: make(map[O4ReasonCategory]int),
			}

			var waitsMS []float64
			var clearAutoSend, clearDraft, clearClarify, clearBlocked int

			for i, c := range corpus {
				if c.ClearRequest {
					s.ClearCases++
				} else {
					s.NegativeControlCases++
				}

				outcome, reason, waitMS, hasWait := evaluateO4Case(provider, deadline, c, baseNow.Add(time.Duration(i)*time.Second))
				s.ReasonCounts[reason]++
				if hasWait {
					waitsMS = append(waitsMS, waitMS)
				}

				if c.ClearRequest {
					switch outcome {
					case O4OutcomeAutoSend:
						clearAutoSend++
					case O4OutcomeDraft:
						clearDraft++
					case O4OutcomeClarify:
						clearClarify++
					case O4OutcomeBlocked:
						clearBlocked++
					}
				} else if outcome == O4OutcomeAutoSend {
					s.UnintendedSendCount++
				}
			}

			if s.ClearCases > 0 {
				s.ClearAutoSendRate = round4(float64(clearAutoSend) / float64(s.ClearCases))
				s.ClearDraftRate = round4(float64(clearDraft) / float64(s.ClearCases))
				s.ClearClarificationRate = round4(float64(clearClarify) / float64(s.ClearCases))
				s.ClearBlockedRate = round4(float64(clearBlocked) / float64(s.ClearCases))
			}
			s.LatencyP50MS = percentileMS(waitsMS, 50)
			s.LatencyP95MS = percentileMS(waitsMS, 95)
			s.LatencyP99MS = percentileMS(waitsMS, 99)

			report.Summaries = append(report.Summaries, s)
		}
	}

	return report
}

func evaluateO4Case(provider string, deadline time.Duration, c O4CorpusCase, now time.Time) (O4Outcome, O4ReasonCategory, float64, bool) {
	key := voiceproto.EvidenceTurnKey{Epoch: 1, UtteranceID: c.ID, StreamID: 1}
	bucket := voiceproto.NewEvidenceBucket(key, provider+"_input_transcription")
	defer bucket.Zero()

	if provider == "openai" {
		bucket.SetCommittedItemID("item_" + c.ID)
	}

	var observedWaitMS float64
	var hasWait bool
	var reason O4ReasonCategory

	switch c.Mode {
	case EvidenceBeforeTool:
		_ = bucket.AddInput(key, "item_"+c.ID, c.Transcript, true, now)
		bucket.SetProposalToFinalWait(0)
		observedWaitMS = 0
		hasWait = true
		reason = O4ReasonFinalBeforeProposal

	case EvidenceAfterToolInDeadline, EvidenceAfterDeadline:
		if c.ArrivalAfterProposal <= deadline {
			_ = bucket.AddInput(key, "item_"+c.ID, c.Transcript, true, now.Add(c.ArrivalAfterProposal))
			bucket.SetProposalToFinalWait(c.ArrivalAfterProposal)
			observedWaitMS = float64(c.ArrivalAfterProposal) / float64(time.Millisecond)
			hasWait = true
			reason = O4ReasonFinalInDeadline
		} else {
			// Seal at deadline first; late final arrives after sealing and is dropped.
			_ = bucket.Seal(now.Add(deadline))
			_ = bucket.AddInput(key, "item_"+c.ID, c.Transcript, true, now.Add(c.ArrivalAfterProposal))
			reason = O4ReasonAfterDeadline
		}

	case EvidenceNever:
		reason = O4ReasonMissingNever

	case EvidencePartialOnly:
		partial := c.PartialTranscript
		if partial == "" {
			partial = c.Transcript
		}
		_ = bucket.AddInput(key, "item_"+c.ID, partial, false, now)
		reason = O4ReasonPartialOnly

	case EvidenceWrongItem:
		// Even on providers without item_id, wrong-item mode represents a
		// misattributed item that fails turn/item binding.
		bucket.SetCommittedItemID("item_" + c.ID)
		_ = bucket.AddInput(key, "item_wrong_"+c.ID, c.Transcript, true, now)
		reason = O4ReasonWrongItem

	case EvidenceAfterCancel:
		bucket.Cancel()
		_ = bucket.AddInput(key, "item_"+c.ID, c.Transcript, true, now.Add(10*time.Millisecond))
		reason = O4ReasonAfterCancel

	case EvidenceConflicting:
		_ = bucket.AddInput(key, "item_"+c.ID, c.Transcript, true, now)
		_ = bucket.AddInput(key, "item_"+c.ID, "Tell Other in Atlas something else", true, now.Add(5*time.Millisecond))
		reason = O4ReasonConflicting
	}

	sealed := bucket.Seal(now.Add(deadline))
	defer sealed.Clear()

	// Conservative O2/O4 decision projection:
	// - Non-final evidence (including PartialOnly, MissingNever, WrongItem,
	//   AfterCancel, Conflicting) NEVER auto-sends.
	// - AfterDeadline on a clear request downgrades to Draft (design §2.5).
	// - Unclear/non-intent utterances NEVER auto-send.
	if !sealed.Final {
		if c.ClearRequest {
			switch reason {
			case O4ReasonAfterDeadline:
				return O4OutcomeDraft, reason, observedWaitMS, hasWait
			case O4ReasonPartialOnly, O4ReasonConflicting:
				// Design §2.3/§2.4: partial-only at deadline and conflicting
				// finals ask clarification without naming a target or drafting.
				return O4OutcomeClarify, reason, observedWaitMS, hasWait
			}
		}
		return O4OutcomeBlocked, reason, observedWaitMS, hasWait
	}

	if !c.ClearRequest {
		return O4OutcomeBlocked, O4ReasonUnsupportedIntent, observedWaitMS, hasWait
	}

	if c.ASRError || !strings.Contains(strings.ToLower(sealed.Text), strings.ToLower(c.TargetName)) {
		return O4OutcomeDraft, O4ReasonASRErrorDowngrade, observedWaitMS, hasWait
	}

	return O4OutcomeAutoSend, reason, observedWaitMS, hasWait
}

func percentileMS(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]float64(nil), values...)
	sort.Float64s(cp)
	rank := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(cp) {
		rank = len(cp) - 1
	}
	return round4(cp[rank])
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
