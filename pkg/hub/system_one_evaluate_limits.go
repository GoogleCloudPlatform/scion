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
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// Standalone System One evaluation handler limits (ptone/scion#10138,
	// design §4.9, D4):
	//   - per caller (principal type + ID + project): 30/min, burst 10
	//   - per project standalone total: 60/min
	//   - per project standalone concurrency: 1 per Hub replica (leaving >= 3
	//     of the 4 shared runtime per-project in-flight slots for the
	//     message-policy gate).
	systemOneEvalCallerRatePerSecond   = 30.0 / 60.0
	systemOneEvalCallerBurst           = 10.0
	systemOneEvalProjectRatePerSecond  = 1.0 // 60 per minute
	systemOneEvalProjectBurst          = 60.0
	systemOneEvalProjectMaxConcurrency = 1

	// Standalone System One evaluation refusal-log attribution bound
	// (ptone/scion#10287): per-caller token bucket of 10 lines/min (burst 10)
	// per Hub replica so repeated refusals cannot flood logs while preserving
	// initial attribution for investigative triage.
	systemOneEvalRefusalLogRatePerSecond = 10.0 / 60.0
	systemOneEvalRefusalLogBurst         = 10.0
)

// systemOneEvalConcurrencyLimiter enforces per-project standalone System One
// evaluation concurrency (default 1 per Hub replica) so standalone callers
// cannot starve the shared per-project runtime admission slots (4 per replica)
// used by message policies and triggers (design §4.9, D4).
type systemOneEvalConcurrencyLimiter struct {
	limit int
	mu    sync.Mutex
	sems  map[string]chan struct{}
}

func newSystemOneEvalConcurrencyLimiter(limit int) *systemOneEvalConcurrencyLimiter {
	if limit <= 0 {
		limit = systemOneEvalProjectMaxConcurrency
	}
	return &systemOneEvalConcurrencyLimiter{
		limit: limit,
		sems:  make(map[string]chan struct{}),
	}
}

func (l *systemOneEvalConcurrencyLimiter) semFor(projectID string) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch, ok := l.sems[projectID]
	if !ok {
		ch = make(chan struct{}, l.limit)
		l.sems[projectID] = ch
	}
	return ch
}

// acquire waits up to wait (or until ctx is canceled) for a standalone
// evaluation slot on projectID. When acquired is true, the caller must invoke
// release once evaluation finishes.
func (l *systemOneEvalConcurrencyLimiter) acquire(
	ctx context.Context,
	projectID string,
	wait time.Duration,
) (release func(), acquired bool, ctxCanceled bool) {
	if l == nil {
		return func() {}, true, false
	}
	if ctx.Err() != nil {
		return nil, false, true
	}
	sem := l.semFor(projectID)

	// Fast path: try immediate non-blocking acquire first.
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, true, false
	default:
	}

	if wait <= 0 {
		return nil, false, false
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, true, false
	case <-ctx.Done():
		return nil, false, true
	case <-timer.C:
		return nil, false, false
	}
}

func systemOneEvalCallerBucketKey(ctx context.Context, projectID string) (string, bool) {
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) || identity.Type() == "" || identity.ID() == "" {
		return "", false
	}
	return identity.Type() + ":" + identity.ID() + ":" + projectID, true
}

func writeSystemOneEvalRateLimited(w http.ResponseWriter, retryAfter time.Duration, msg string) {
	seconds := int((retryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited,
		fmt.Sprintf("%s; retry in %ds", msg, seconds), nil)
}

// acquireSystemOneEvaluateLimits enforces the standalone System One evaluation
// rate and concurrency limits (design §4.9, D4) after request validation and
// before any runtime or provider call:
//  1. per-caller per-project rate limit (30/min, burst 10);
//  2. per-project standalone rate limit (60/min);
//  3. per-project standalone concurrency semaphore (1 per replica, wait <=
//     admission wait, else 429 rate_limited + Retry-After).
func (s *Server) acquireSystemOneEvaluateLimits(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
) (func(), bool) {
	ctx := r.Context()
	callerKey, ok := systemOneEvalCallerBucketKey(ctx, projectID)
	if !ok {
		s.recordSystemOneEvaluateRefusal(ctx, projectID, ErrCodeUnauthorized)
		Unauthorized(w)
		return nil, false
	}

	if s.systemOneEvalCallerLimiter != nil {
		if allowed, retryAfter := s.systemOneEvalCallerLimiter.Allow(callerKey); !allowed {
			s.recordSystemOneEvaluateRefusal(ctx, projectID, ErrCodeRateLimited)
			writeSystemOneEvalRateLimited(w, retryAfter, "standalone System One evaluation caller rate limit exceeded (30 per minute)")
			return nil, false
		}
	}

	if s.systemOneEvalProjectLimiter != nil {
		if allowed, retryAfter := s.systemOneEvalProjectLimiter.Allow(projectID); !allowed {
			s.recordSystemOneEvaluateRefusal(ctx, projectID, ErrCodeRateLimited)
			writeSystemOneEvalRateLimited(w, retryAfter, "standalone System One evaluation project rate limit exceeded (60 per minute)")
			return nil, false
		}
	}

	admissionWait := resolveSystemOneAdmissionWait(s.config)
	release, acquired, ctxCanceled := s.systemOneEvalConcurrency.acquire(ctx, projectID, admissionWait)
	if !acquired {
		if ctxCanceled {
			s.recordSystemOneEvaluateRefusal(ctx, projectID, "canceled")
			return nil, false
		}
		s.recordSystemOneEvaluateRefusal(ctx, projectID, ErrCodeRateLimited)
		writeSystemOneEvalRateLimited(w, time.Second, "standalone System One evaluation concurrency limit exceeded (1 concurrent per project)")
		return nil, false
	}

	return release, true
}
