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
)

// ProactiveInterruptReason is a closed-set, content-free reason category for
// proactive speech interruptions (ptone/scion#12549).
type ProactiveInterruptReason string

const (
	ProactiveInterruptBargeIn      ProactiveInterruptReason = "barge_in"
	ProactiveInterruptMute         ProactiveInterruptReason = "mute"
	ProactiveInterruptLeaseLoss    ProactiveInterruptReason = "lease_loss"
	ProactiveInterruptVisibility   ProactiveInterruptReason = "visibility"
	ProactiveInterruptPrefsChanged ProactiveInterruptReason = "prefs_changed"
	ProactiveInterruptTopicClosed  ProactiveInterruptReason = "topic_closed"
	ProactiveInterruptClientClose  ProactiveInterruptReason = "client_close"
	ProactiveInterruptOther        ProactiveInterruptReason = "other"
)

// ClassifyProactiveInterruptReason maps an internal playback stop reason to a
// closed-set ProactiveInterruptReason. Raw strings are never stored.
func ClassifyProactiveInterruptReason(raw string) ProactiveInterruptReason {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch {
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
		ProactiveInterruptOther:
		return r
	default:
		return ProactiveInterruptOther
	}
}

// ProactiveRefusalReason is a closed-set, content-free reason category for
// duplicate-attempt or claim refusals.
type ProactiveRefusalReason string

const (
	ProactiveRefusalAlreadyClaimed      ProactiveRefusalReason = "already_claimed"
	ProactiveRefusalRateLimited         ProactiveRefusalReason = "rate_limited"
	ProactiveRefusalLeaseLost           ProactiveRefusalReason = "lease_lost"
	ProactiveRefusalDuplicateSubmission ProactiveRefusalReason = "duplicate_submission"
)

func sanitizeProactiveRefusalReason(r ProactiveRefusalReason) ProactiveRefusalReason {
	switch r {
	case ProactiveRefusalAlreadyClaimed,
		ProactiveRefusalRateLimited,
		ProactiveRefusalLeaseLost,
		ProactiveRefusalDuplicateSubmission:
		return r
	default:
		return ProactiveRefusalAlreadyClaimed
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
	HoldTimeCount        int64                              `json:"hold_time_count"`
	HoldTimeTotalMs      int64                              `json:"hold_time_total_ms"`
	HoldTimeMaxMs        int64                              `json:"hold_time_max_ms"`
	HoldTimeBuckets      map[ProactiveHoldBucket]int64      `json:"hold_time_buckets"`
	Interruptions        map[ProactiveInterruptReason]int64 `json:"interruptions"`
	ManualPlays          int64                              `json:"manual_plays"`
	ClaimRefusals        map[ProactiveRefusalReason]int64   `json:"claim_refusals"`
	DigestOffers         int64                              `json:"digest_offers"`
	DigestHighlightsRead int64                              `json:"digest_highlights_read"`
	DigestDefers         int64                              `json:"digest_defers"`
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
	m.mu.Lock()
	if m.claimRefusals == nil {
		m.claimRefusals = make(map[ProactiveRefusalReason]int64)
	}
	m.claimRefusals[clean]++
	m.mu.Unlock()
}

// RecordDigestOffer increments the grouped catch-up digest offer counter.
func (m *ProactiveMetrics) RecordDigestOffer() {
	if m == nil {
		return
	}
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
	m.mu.Lock()
	m.digestHighlightsRead++
	m.mu.Unlock()
}

// RecordDigestDefer increments the counter for deferred digest offers.
func (m *ProactiveMetrics) RecordDigestDefer() {
	if m == nil {
		return
	}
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
	return snap
}
