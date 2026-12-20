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
	"errors"
	"time"
)

var (
	errUtteranceDurationExceeded = errors.New("utterance duration limit exceeded")
	errUtteranceBytesExceeded    = errors.New("utterance byte limit exceeded")
)

// tokenBucket implements a deterministic, clock-driven token bucket limiter
// with zero background goroutines.
type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate, burst float64, now time.Time) *tokenBucket {
	if burst < 1 {
		burst = 1
	}
	return &tokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   now,
	}
}

func (b *tokenBucket) Allow(now time.Time) bool {
	if now.After(b.last) {
		elapsed := now.Sub(b.last).Seconds()
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens -= 1.0
	return true
}

// utteranceTracker enforces per-utterance duration and byte caps without
// retaining any audio bytes.
type utteranceTracker struct {
	maxDuration time.Duration
	maxBytes    int64
	active      bool
	startedAt   time.Time
	totalBytes  int64
}

func newUtteranceTracker(maxDuration time.Duration, maxBytes int64) *utteranceTracker {
	return &utteranceTracker{
		maxDuration: maxDuration,
		maxBytes:    maxBytes,
	}
}

func (u *utteranceTracker) Start(now time.Time) {
	u.active = true
	u.startedAt = now
	u.totalBytes = 0
}

func (u *utteranceTracker) Reset() {
	u.active = false
	u.startedAt = time.Time{}
	u.totalBytes = 0
}

func (u *utteranceTracker) Add(now time.Time, payloadBytes int64) error {
	if !u.active {
		return nil
	}
	if u.maxDuration > 0 && now.Sub(u.startedAt) > u.maxDuration {
		return errUtteranceDurationExceeded
	}
	u.totalBytes += payloadBytes
	if u.maxBytes > 0 && u.totalBytes > u.maxBytes {
		return errUtteranceBytesExceeded
	}
	return nil
}

func (u *utteranceTracker) CheckDuration(now time.Time) error {
	if !u.active {
		return nil
	}
	if u.maxDuration > 0 && now.Sub(u.startedAt) > u.maxDuration {
		return errUtteranceDurationExceeded
	}
	return nil
}
