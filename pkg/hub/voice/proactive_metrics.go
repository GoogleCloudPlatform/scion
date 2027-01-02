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

package voice

import (
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
)

// ProactiveInterruptReason is a closed-set, content-free reason category for
// proactive speech interruptions (ptone/scion#12549, ptone/scion#12978).
//
// Closed vocabulary:
//   - "barge_in": user barge-in, speech start, PTT, or explicit user stop
//   - "mute": device or agent muted
//   - "lease_loss": playback lease lost or superseded
//   - "visibility": page hidden, backgrounded, away, or ineligible
//   - "prefs_changed": proactive preferences changed
//   - "topic_closed": update topic resolved, superseded, or closed
//   - "client_close": client connection closed
//   - "client_interrupted": client sent an interrupted playback.ack (never inferred as playback_error)
//   - "playback_error": explicit playback/audio error reported
//   - "other": any other uncategorized stop reason
type ProactiveInterruptReason string

const (
	ProactiveInterruptBargeIn           ProactiveInterruptReason = "barge_in"
	ProactiveInterruptMute              ProactiveInterruptReason = "mute"
	ProactiveInterruptLeaseLoss         ProactiveInterruptReason = "lease_loss"
	ProactiveInterruptVisibility        ProactiveInterruptReason = "visibility"
	ProactiveInterruptPrefsChanged      ProactiveInterruptReason = "prefs_changed"
	ProactiveInterruptTopicClosed       ProactiveInterruptReason = "topic_closed"
	ProactiveInterruptClientClose       ProactiveInterruptReason = "client_close"
	ProactiveInterruptClientInterrupted ProactiveInterruptReason = "client_interrupted"
	ProactiveInterruptPlaybackError     ProactiveInterruptReason = "playback_error"
	ProactiveInterruptOther             ProactiveInterruptReason = "other"
)

// ClassifyProactiveInterruptReason maps an internal playback stop reason to a
// closed-set ProactiveInterruptReason. Raw strings are never stored.
// "client_interrupted" and "playback_error" are classified explicitly; an
// interrupted playback.ack is never inferred as "playback_error".
func ClassifyProactiveInterruptReason(raw string) ProactiveInterruptReason {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case norm == "client_interrupted":
		return ProactiveInterruptClientInterrupted
	case norm == "playback_error":
		return ProactiveInterruptPlaybackError
	case strings.Contains(norm, "barge"), strings.Contains(norm, "speech_start"), strings.Contains(norm, "ptt"), strings.Contains(norm, "user_stop"):
		return ProactiveInterruptBargeIn
	case strings.Contains(norm, "mute"):
		return ProactiveInterruptMute
	case strings.Contains(norm, "lease"):
		return ProactiveInterruptLeaseLoss
	case strings.Contains(norm, "hidden"), strings.Contains(norm, "background"), strings.Contains(norm, "ineligible"), strings.Contains(norm, "away"):
		return ProactiveInterruptVisibility
	case strings.Contains(norm, "prefs"):
		return ProactiveInterruptPrefsChanged
	case strings.Contains(norm, "topic"):
		return ProactiveInterruptTopicClosed
	case strings.Contains(norm, "close"):
		return ProactiveInterruptClientClose
	case strings.Contains(norm, "client_interrupted"):
		return ProactiveInterruptClientInterrupted
	case strings.Contains(norm, "playback_error"):
		return ProactiveInterruptPlaybackError
	default:
		return ProactiveInterruptOther
	}
}

func sanitizeProactiveInterruptReason(r ProactiveInterruptReason) ProactiveInterruptReason {
	switch r {
	case ProactiveInterruptBargeIn,
		ProactiveInterruptMute,
		ProactiveInterruptLeaseLoss,
		ProactiveInterruptVisibility,
		ProactiveInterruptPrefsChanged,
		ProactiveInterruptTopicClosed,
		ProactiveInterruptClientClose,
		ProactiveInterruptClientInterrupted,
		ProactiveInterruptPlaybackError,
		ProactiveInterruptOther:
		return r
	default:
		return ProactiveInterruptOther
	}
}

// ProactiveRefusalReason is a closed-set, content-free reason category for
// duplicate-attempt or claim refusals.
//
// Closed vocabulary:
//   - "already_claimed": positive evidence that another attempt already claimed the update
//   - "not_claimable": store returned ErrVoiceProactiveNotClaimable (missing row, closed topic, expiry, revision conflict, or concurrent claim)
//   - "rate_limited": rate-budget check rejected the claim
//   - "lease_lost": playback lease lost or superseded during claim
//   - "duplicate_submission": duplicate proactive update submission rejected
//   - "claim_error": unexpected/transient store error during claim (never miscounted as already_claimed)
type ProactiveRefusalReason string

const (
	ProactiveRefusalAlreadyClaimed      ProactiveRefusalReason = "already_claimed"
	ProactiveRefusalNotClaimable        ProactiveRefusalReason = "not_claimable"
	ProactiveRefusalRateLimited         ProactiveRefusalReason = "rate_limited"
	ProactiveRefusalLeaseLost           ProactiveRefusalReason = "lease_lost"
	ProactiveRefusalDuplicateSubmission ProactiveRefusalReason = "duplicate_submission"
	ProactiveRefusalClaimError          ProactiveRefusalReason = "claim_error"
)

func sanitizeProactiveRefusalReason(r ProactiveRefusalReason) ProactiveRefusalReason {
	switch r {
	case ProactiveRefusalAlreadyClaimed,
		ProactiveRefusalNotClaimable,
		ProactiveRefusalRateLimited,
		ProactiveRefusalLeaseLost,
		ProactiveRefusalDuplicateSubmission,
		ProactiveRefusalClaimError:
		return r
	default:
		return ProactiveRefusalClaimError
	}
}

// refusalDiagnosticReason keeps a claim-time "rate_limited" refusal distinct
// from the gate reason of the same name in live diagnostics.
func refusalDiagnosticReason(r ProactiveRefusalReason) string {
	if r == ProactiveRefusalRateLimited {
		return "claim_rate_limited"
	}
	return string(r)
}

// ProactiveSpeechOutcomeReason is a closed-set, content-free reason category
// for downstream proactive speech outcomes after eligibility gates pass
// (ptone/scion#12978). Kept strictly separate from ProactiveGateReason.
//
// Closed vocabulary:
//   - "synth_failed": provider TTS synthesis failed before frames were released
//   - "verify_rejected": synthesized audio failed post-synthesis verification
//   - "skipped_busy": session was busy with foreground or other playback
//   - "interrupted_before_claim": speech was cancelled before claim committed
type ProactiveSpeechOutcomeReason string

const (
	ProactiveSpeechOutcomeSynthFailed            ProactiveSpeechOutcomeReason = "synth_failed"
	ProactiveSpeechOutcomeVerifyRejected         ProactiveSpeechOutcomeReason = "verify_rejected"
	ProactiveSpeechOutcomeSkippedBusy            ProactiveSpeechOutcomeReason = "skipped_busy"
	ProactiveSpeechOutcomeInterruptedBeforeClaim ProactiveSpeechOutcomeReason = "interrupted_before_claim"
)

func isValidProactiveSpeechOutcome(r ProactiveSpeechOutcomeReason) bool {
	switch r {
	case ProactiveSpeechOutcomeSynthFailed,
		ProactiveSpeechOutcomeVerifyRejected,
		ProactiveSpeechOutcomeSkippedBusy,
		ProactiveSpeechOutcomeInterruptedBeforeClaim:
		return true
	default:
		return false
	}
}

// ProactiveAckOutcome is a closed-set, content-free outcome category for
// terminal proactive playback acknowledgments settled by FlushAcks
// (ptone/scion#12978).
//
// Closed vocabulary:
//   - "completed": playback completed and settled as spoken
//   - "interrupted": playback ended before completion
type ProactiveAckOutcome string

const (
	ProactiveAckOutcomeCompleted   ProactiveAckOutcome = "completed"
	ProactiveAckOutcomeInterrupted ProactiveAckOutcome = "interrupted"
)

func isValidProactiveAckOutcome(o ProactiveAckOutcome) bool {
	switch o {
	case ProactiveAckOutcomeCompleted, ProactiveAckOutcomeInterrupted:
		return true
	default:
		return false
	}
}

// ProactiveHoldBucket is a closed-set latency bucket for hold times between
// update created_at and automatic speech start.
type ProactiveHoldBucket string

const (
	ProactiveHoldUnder1500ms ProactiveHoldBucket = "lt_1500ms"
	ProactiveHold1500msTo5s  ProactiveHoldBucket = "1500ms_to_5s"
	ProactiveHold5sTo30s     ProactiveHoldBucket = "5s_to_30s"
	ProactiveHold30sTo2m     ProactiveHoldBucket = "30s_to_2m"
	ProactiveHoldOver2m      ProactiveHoldBucket = "gte_2m"
)

func classifyProactiveHoldBucket(d time.Duration) ProactiveHoldBucket {
	switch {
	case d < 1500*time.Millisecond:
		return ProactiveHoldUnder1500ms
	case d < 5*time.Second:
		return ProactiveHold1500msTo5s
	case d < 30*time.Second:
		return ProactiveHold5sTo30s
	case d < 2*time.Minute:
		return ProactiveHold30sTo2m
	default:
		return ProactiveHoldOver2m
	}
}

// ProactiveMetricsSnapshot is a point-in-time, strictly content-free snapshot
// of anonymized proactive update counters and hold-time buckets. It contains
// zero message content, zero summaries, zero sender/project names, zero user
// IDs, and zero update IDs.
type ProactiveMetricsSnapshot struct {
	HoldTimeCount        int64                                  `json:"hold_time_count"`
	HoldTimeTotalMs      int64                                  `json:"hold_time_total_ms"`
	HoldTimeMaxMs        int64                                  `json:"hold_time_max_ms"`
	HoldTimeBuckets      map[ProactiveHoldBucket]int64          `json:"hold_time_buckets"`
	Interruptions        map[ProactiveInterruptReason]int64     `json:"interruptions"`
	ManualPlays          int64                                  `json:"manual_plays"`
	ClaimRefusals        map[ProactiveRefusalReason]int64       `json:"claim_refusals"`
	SpeechOutcomes       map[ProactiveSpeechOutcomeReason]int64 `json:"speech_outcomes"`
	AckOutcomes          map[ProactiveAckOutcome]int64          `json:"ack_outcomes"`
	DigestOffers         int64                                  `json:"digest_offers"`
	DigestHighlightsRead int64                                  `json:"digest_highlights_read"`
	DigestDefers         int64                                  `json:"digest_defers"`
}

// ProactiveMetrics records strictly content-free anonymized operational
// metrics for Voice Mode proactive updates (ptone/scion#12549).
type ProactiveMetrics struct {
	mu                   sync.Mutex
	holdTimeCount        int64
	holdTimeTotalMs      int64
	holdTimeMaxMs        int64
	holdTimeBuckets      map[ProactiveHoldBucket]int64
	interruptions        map[ProactiveInterruptReason]int64
	manualPlays          int64
	claimRefusals        map[ProactiveRefusalReason]int64
	speechOutcomes       map[ProactiveSpeechOutcomeReason]int64
	ackOutcomes          map[ProactiveAckOutcome]int64
	digestOffers         int64
	digestHighlightsRead int64
	digestDefers         int64
}

var defaultProactiveMetrics = NewProactiveMetrics()

// DefaultProactiveMetrics returns the process-wide default content-free
// ProactiveMetrics collector.
func DefaultProactiveMetrics() *ProactiveMetrics {
	return defaultProactiveMetrics
}

// NewProactiveMetrics constructs an isolated content-free ProactiveMetrics
// collector (primarily for tests or per-server injection).
func NewProactiveMetrics() *ProactiveMetrics {
	return &ProactiveMetrics{
		holdTimeBuckets: make(map[ProactiveHoldBucket]int64),
		interruptions:   make(map[ProactiveInterruptReason]int64),
		claimRefusals:   make(map[ProactiveRefusalReason]int64),
		speechOutcomes:  make(map[ProactiveSpeechOutcomeReason]int64),
		ackOutcomes:     make(map[ProactiveAckOutcome]int64),
	}
}

// RecordHoldTime records the duration from an update's created_at to speech
// claim/start. Negative durations (e.g., clock skew) are clamped to zero.
func (m *ProactiveMetrics) RecordHoldTime(d time.Duration) {
	if m == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	bucket := classifyProactiveHoldBucket(d)
	livediag.Record(livediag.SignalDownstream, string(bucket))
	m.mu.Lock()
	m.holdTimeCount++
	m.holdTimeTotalMs += ms
	if ms > m.holdTimeMaxMs {
		m.holdTimeMaxMs = ms
	}
	if m.holdTimeBuckets == nil {
		m.holdTimeBuckets = make(map[ProactiveHoldBucket]int64)
	}
	m.holdTimeBuckets[bucket]++
	m.mu.Unlock()
}

// RecordInterruption increments the closed-set interruption reason counter.
func (m *ProactiveMetrics) RecordInterruption(reason ProactiveInterruptReason) {
	if m == nil {
		return
	}
	clean := sanitizeProactiveInterruptReason(reason)
	livediag.Record(livediag.SignalDownstream, string(clean))
	m.mu.Lock()
	if m.interruptions == nil {
		m.interruptions = make(map[ProactiveInterruptReason]int64)
	}
	m.interruptions[clean]++
	m.mu.Unlock()
}

// RecordInterruptionRaw classifies rawReason into a closed-set reason and
// increments its counter without storing rawReason.
func (m *ProactiveMetrics) RecordInterruptionRaw(rawReason string) {
	m.RecordInterruption(ClassifyProactiveInterruptReason(rawReason))
}

// RecordManualPlay increments the manual card play action counter.
func (m *ProactiveMetrics) RecordManualPlay() {
	if m == nil {
		return
	}
	livediag.Record(livediag.SignalDownstream, "manual_play")
	m.mu.Lock()
	m.manualPlays++
	m.mu.Unlock()
}

// RecordRefusal increments the closed-set claim/duplicate refusal counter.
func (m *ProactiveMetrics) RecordRefusal(reason ProactiveRefusalReason) {
	if m == nil {
		return
	}
	clean := sanitizeProactiveRefusalReason(reason)
	livediag.Record(livediag.SignalDownstream, refusalDiagnosticReason(clean))
	m.mu.Lock()
	if m.claimRefusals == nil {
		m.claimRefusals = make(map[ProactiveRefusalReason]int64)
	}
	m.claimRefusals[clean]++
	m.mu.Unlock()
}

// RecordSpeechOutcome increments a closed-set downstream proactive speech
// outcome counter. Out-of-vocabulary values are ignored so the map stays
// strictly bounded.
func (m *ProactiveMetrics) RecordSpeechOutcome(reason ProactiveSpeechOutcomeReason) {
	if m == nil || !isValidProactiveSpeechOutcome(reason) {
		return
	}
	livediag.Record(livediag.SignalDownstream, string(reason))
	m.mu.Lock()
	if m.speechOutcomes == nil {
		m.speechOutcomes = make(map[ProactiveSpeechOutcomeReason]int64)
	}
	m.speechOutcomes[reason]++
	m.mu.Unlock()
}

// RecordAckOutcome increments a closed-set terminal proactive playback ack
// outcome counter. Out-of-vocabulary values are ignored so the map stays
// strictly bounded.
func (m *ProactiveMetrics) RecordAckOutcome(outcome ProactiveAckOutcome) {
	if m == nil || !isValidProactiveAckOutcome(outcome) {
		return
	}
	livediag.Record(livediag.SignalDownstream, string(outcome))
	m.mu.Lock()
	if m.ackOutcomes == nil {
		m.ackOutcomes = make(map[ProactiveAckOutcome]int64)
	}
	m.ackOutcomes[outcome]++
	m.mu.Unlock()
}

// RecordDigestOffer increments the grouped catch-up digest offer counter.
func (m *ProactiveMetrics) RecordDigestOffer() {
	if m == nil {
		return
	}
	livediag.Record(livediag.SignalDownstream, "digest_offered")
	m.mu.Lock()
	m.digestOffers++
	m.mu.Unlock()
}

// RecordDigestHighlightsRead increments the counter for accepted digest
// highlight readouts.
func (m *ProactiveMetrics) RecordDigestHighlightsRead() {
	if m == nil {
		return
	}
	livediag.Record(livediag.SignalDownstream, "digest_highlights_read")
	m.mu.Lock()
	m.digestHighlightsRead++
	m.mu.Unlock()
}

// RecordDigestDefer increments the counter for deferred digest offers.
func (m *ProactiveMetrics) RecordDigestDefer() {
	if m == nil {
		return
	}
	livediag.Record(livediag.SignalDownstream, "digest_deferred")
	m.mu.Lock()
	m.digestDefers++
	m.mu.Unlock()
}

// Snapshot returns a deep-copied, content-free snapshot of all recorded
// counters and hold-time buckets.
func (m *ProactiveMetrics) Snapshot() ProactiveMetricsSnapshot {
	if m == nil {
		return ProactiveMetricsSnapshot{
			HoldTimeBuckets: make(map[ProactiveHoldBucket]int64),
			Interruptions:   make(map[ProactiveInterruptReason]int64),
			ClaimRefusals:   make(map[ProactiveRefusalReason]int64),
			SpeechOutcomes:  make(map[ProactiveSpeechOutcomeReason]int64),
			AckOutcomes:     make(map[ProactiveAckOutcome]int64),
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := ProactiveMetricsSnapshot{
		HoldTimeCount:        m.holdTimeCount,
		HoldTimeTotalMs:      m.holdTimeTotalMs,
		HoldTimeMaxMs:        m.holdTimeMaxMs,
		HoldTimeBuckets:      make(map[ProactiveHoldBucket]int64, len(m.holdTimeBuckets)),
		Interruptions:        make(map[ProactiveInterruptReason]int64, len(m.interruptions)),
		ManualPlays:          m.manualPlays,
		ClaimRefusals:        make(map[ProactiveRefusalReason]int64, len(m.claimRefusals)),
		SpeechOutcomes:       make(map[ProactiveSpeechOutcomeReason]int64, len(m.speechOutcomes)),
		AckOutcomes:          make(map[ProactiveAckOutcome]int64, len(m.ackOutcomes)),
		DigestOffers:         m.digestOffers,
		DigestHighlightsRead: m.digestHighlightsRead,
		DigestDefers:         m.digestDefers,
	}
	for k, v := range m.holdTimeBuckets {
		snap.HoldTimeBuckets[k] = v
	}
	for k, v := range m.interruptions {
		snap.Interruptions[k] = v
	}
	for k, v := range m.claimRefusals {
		snap.ClaimRefusals[k] = v
	}
	for k, v := range m.speechOutcomes {
		snap.SpeechOutcomes[k] = v
	}
	for k, v := range m.ackOutcomes {
		snap.AckOutcomes[k] = v
	}
	return snap
}
