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

package hub

import (
	"context"
	"sync"
)

// ---------------------------------------------------------------------------
// Project Git SSH known_hosts scan rate limiter & concurrency cap — guards
// POST /api/v1/projects/{id}/git/ssh-known-hosts/scan (handlers_git_ssh_key.go).
//
// Each scan opens up to 5 outbound TCP connections to a user-specified
// host:port for up to 10s. To prevent the Hub from being abused as a public
// port prober or connection amplifier, this limiter enforces:
//   - a per-user in-flight concurrency cap (prevents one user from holding all
//     global scan slots),
//   - a global in-flight concurrency cap,
//   - a per-user token bucket (checked before the project bucket so a denied
//     user does not consume the project's quota),
//   - a per-project token bucket (reusing geExchangeRateLimiter's bounded map).
// ---------------------------------------------------------------------------

const (
	// sshKeyScanProjectRatePerSecond is the sustained per-project scan budget:
	// 1 request every 2 seconds (30 req/min).
	sshKeyScanProjectRatePerSecond = 0.5

	// sshKeyScanProjectBurst is the maximum per-project burst before the
	// sustained rate applies.
	sshKeyScanProjectBurst = 3

	// sshKeyScanUserRatePerSecond is the sustained per-user scan budget across
	// all projects: 1 request/second (60 req/min).
	sshKeyScanUserRatePerSecond = 1.0

	// sshKeyScanUserBurst is the maximum per-user burst across all projects.
	sshKeyScanUserBurst = 5

	// sshKeyScanMaxConcurrent is the global cap on concurrent in-flight SSH
	// host-key scans across the Hub.
	sshKeyScanMaxConcurrent = 4

	// sshKeyScanMaxUserConcurrent is the per-user cap on concurrent in-flight
	// SSH host-key scans so a single user cannot saturate the global cap.
	sshKeyScanMaxUserConcurrent = 2

	// sshKeyScanConcurrencyRetryAfter is the Retry-After value (in seconds)
	// returned when a concurrency cap is saturated.
	sshKeyScanConcurrencyRetryAfter = 2
)

// sshKeyScanRateLimiter enforces per-project and per-user token buckets plus
// per-user and global concurrency caps for
// POST /api/v1/projects/{id}/git/ssh-known-hosts/scan.
type sshKeyScanRateLimiter struct {
	projectBuckets *geExchangeRateLimiter
	userBuckets    *geExchangeRateLimiter
	sem            chan struct{}

	mu           sync.Mutex
	userInFlight map[string]int
}

// newSSHKeyScanRateLimiter constructs a scan limiter with production defaults.
func newSSHKeyScanRateLimiter() *sshKeyScanRateLimiter {
	proj := newGEExchangeRateLimiter()
	proj.rate = sshKeyScanProjectRatePerSecond
	proj.burst = sshKeyScanProjectBurst

	user := newGEExchangeRateLimiter()
	user.rate = sshKeyScanUserRatePerSecond
	user.burst = sshKeyScanUserBurst

	return &sshKeyScanRateLimiter{
		projectBuckets: proj,
		userBuckets:    user,
		sem:            make(chan struct{}, sshKeyScanMaxConcurrent),
		userInFlight:   make(map[string]int),
	}
}

// Acquire checks the per-user and global concurrency caps, then the per-user
// token bucket (when userID is non-empty), then the per-project token bucket.
// Checking the user bucket before the project bucket ensures a rate-limited
// user does not consume a project token.
//
// When allowed is true, the caller MUST invoke release() when the scan
// finishes (idempotent via sync.Once). When allowed is false, release is nil
// and retryAfterSeconds >= 1 is suitable for a Retry-After header.
func (l *sshKeyScanRateLimiter) Acquire(projectID, userID string) (release func(), allowed bool, retryAfterSeconds int) {
	// Check per-user in-flight cap first so one user cannot hold all global slots.
	if userID != "" {
		l.mu.Lock()
		if l.userInFlight[userID] >= sshKeyScanMaxUserConcurrent {
			l.mu.Unlock()
			return nil, false, sshKeyScanConcurrencyRetryAfter
		}
		l.userInFlight[userID]++
		l.mu.Unlock()
	}

	releaseUserSlot := func() {
		if userID == "" {
			return
		}
		l.mu.Lock()
		if n := l.userInFlight[userID] - 1; n <= 0 {
			delete(l.userInFlight, userID)
		} else {
			l.userInFlight[userID] = n
		}
		l.mu.Unlock()
	}

	// Check global concurrency cap before consuming any token bucket budget.
	select {
	case l.sem <- struct{}{}:
	default:
		releaseUserSlot()
		return nil, false, sshKeyScanConcurrencyRetryAfter
	}

	releaseSlots := func() {
		<-l.sem
		releaseUserSlot()
	}

	if userID != "" {
		if ok, retryAfter := l.userBuckets.Allow(userID); !ok {
			releaseSlots()
			if retryAfter < 1 {
				retryAfter = 1
			}
			return nil, false, retryAfter
		}
	}

	if ok, retryAfter := l.projectBuckets.Allow(projectID); !ok {
		releaseSlots()
		if retryAfter < 1 {
			retryAfter = 1
		}
		return nil, false, retryAfter
	}

	var once sync.Once
	return func() {
		once.Do(releaseSlots)
	}, true, 0
}

// StartCleanup runs the background goroutines that evict stale per-project and
// per-user buckets, exiting when ctx is cancelled.
func (l *sshKeyScanRateLimiter) StartCleanup(ctx context.Context) {
	l.projectBuckets.StartCleanup(ctx)
	l.userBuckets.StartCleanup(ctx)
}
