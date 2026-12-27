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
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// OptOutAckToken is the fixed acknowledgment value a client sends, in the same
// PATCH, to confirm the Profile opt-out warning was shown and accepted.
const OptOutAckToken = "voice-confirm-off-v1"

// Preference write validation errors.
var (
	ErrConfirmPrefRevisionRequired = errors.New("voiceConfirmExpectedRevision is required")
	ErrConfirmPrefRevisionConflict = errors.New("voice preference revision is stale")
	ErrConfirmPrefAckRequired      = errors.New("turning off confirmation requires the opt-out acknowledgment")
	ErrConfirmPrefAckWithoutValue  = errors.New("voiceConfirmOptOutAck is only valid with voiceConfirmBeforeSending")
	ErrConfirmPrefLiveDisabled     = errors.New("voice mode is not enabled")
)

// ConfirmPrefPatch is the decoded "confirm before sending" part of a
// preferences PATCH. ValueSet distinguishes an absent key (leave unchanged)
// from an explicit null (reset, Value == nil).
type ConfirmPrefPatch struct {
	ValueSet         bool
	Value            *bool
	ExpectedRevision *int64
	OptOutAck        string
}

// Touched reports whether any confirm-preference key was present.
func (p ConfirmPrefPatch) Touched() bool {
	return p.ValueSet || p.ExpectedRevision != nil || p.OptOutAck != ""
}

// DecodeValue decodes preferences.voiceConfirmBeforeSending: strictly a JSON
// boolean or null. Anything else is rejected.
func (p *ConfirmPrefPatch) DecodeValue(raw json.RawMessage) error {
	t := bytes.TrimSpace(raw)
	switch string(t) {
	case "null":
		p.ValueSet, p.Value = true, nil
		return nil
	case "true", "false":
		v := string(t) == "true"
		p.ValueSet, p.Value = true, &v
		return nil
	}
	return errors.New("invalid preferences.voiceConfirmBeforeSending: must be true, false or null")
}

// DecodeExpectedRevision decodes preferences.voiceConfirmExpectedRevision.
func (p *ConfirmPrefPatch) DecodeExpectedRevision(raw json.RawMessage) error {
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return errors.New("invalid preferences.voiceConfirmExpectedRevision: must be a non-negative integer")
	}
	p.ExpectedRevision = &n
	return nil
}

// DecodeAck decodes preferences.voiceConfirmOptOutAck.
func (p *ConfirmPrefPatch) DecodeAck(raw json.RawMessage) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return errors.New("invalid preferences.voiceConfirmOptOutAck: must be a string")
	}
	p.OptOutAck = strings.TrimSpace(s)
	return nil
}

// Validate checks the patch against the stored preference revision and the
// Live feature state. A patch that does not touch any confirm key is valid.
// Every confirm write requires the caller's expected revision to equal the
// stored one; turning confirmation off also requires the opt-out
// acknowledgment, which is bound to that same revision check so it cannot be
// replayed against a different preference state.
func (p ConfirmPrefPatch) Validate(currentRevision int64, liveEnabled bool) error {
	if !p.Touched() {
		return nil
	}
	if !p.ValueSet {
		return ErrConfirmPrefAckWithoutValue
	}
	if !liveEnabled {
		return ErrConfirmPrefLiveDisabled
	}
	if p.ExpectedRevision == nil {
		return ErrConfirmPrefRevisionRequired
	}
	if *p.ExpectedRevision != currentRevision {
		return ErrConfirmPrefRevisionConflict
	}
	if p.Value != nil && !*p.Value && p.OptOutAck != OptOutAckToken {
		return ErrConfirmPrefAckRequired
	}
	return nil
}

// DeniedWriteAuditLimiter bounds best-effort denied-write audit events: a cap
// per (actor, target) per window, a global cap per window, and a bounded
// number of tracked pairs. Excess events are suppressed; the caller's denial
// is never delayed or changed.
type DeniedWriteAuditLimiter struct {
	mu         sync.Mutex
	perPair    int
	window     time.Duration
	global     int
	maxTracked int
	now        func() time.Time

	windowStart time.Time
	globalCount int
	pairs       map[string]int
}

// NewDeniedWriteAuditLimiter returns a limiter; non-positive arguments are
// clamped to 1.
func NewDeniedWriteAuditLimiter(perPair int, window time.Duration, global, maxTracked int) *DeniedWriteAuditLimiter {
	if perPair < 1 {
		perPair = 1
	}
	if global < 1 {
		global = 1
	}
	if maxTracked < 1 {
		maxTracked = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &DeniedWriteAuditLimiter{
		perPair: perPair, window: window, global: global, maxTracked: maxTracked,
		now: time.Now, pairs: make(map[string]int),
	}
}

// Allow reports whether one more event for the pair may be recorded.
func (l *DeniedWriteAuditLimiter) Allow(actor, target string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= l.window {
		l.windowStart = now
		l.globalCount = 0
		l.pairs = make(map[string]int)
	}
	if l.globalCount >= l.global {
		return false
	}
	key := actor + "\x00" + target
	n, seen := l.pairs[key]
	if !seen && len(l.pairs) >= l.maxTracked {
		return false
	}
	if n >= l.perPair {
		return false
	}
	l.pairs[key] = n + 1
	l.globalCount++
	return true
}

func (l *DeniedWriteAuditLimiter) tracked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.pairs)
}
