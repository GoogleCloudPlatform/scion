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
	"testing"
	"time"
)

func TestChatDMsLimiter_RateBurstAndRefill(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	lim := newChatDMsLimiterWithParams(60, 3, 2, func() time.Time { return now })

	// First 3 requests consume the burst cleanly.
	for i := 0; i < 3; i++ {
		rel, dec := lim.Acquire("user-a")
		if !dec.Allowed {
			t.Fatalf("request %d unexpectedly denied: %+v", i+1, dec)
		}
		rel()
	}

	// 4th request in the same instant is rate-limited with Retry-After >= 1s.
	_, dec := lim.Acquire("user-a")
	if dec.Allowed {
		t.Fatal("expected 4th request to be rate-limited")
	}
	if dec.Reason != "rate" {
		t.Fatalf("reason = %q, want %q", dec.Reason, "rate")
	}
	if dec.RetryAfter < time.Second {
		t.Fatalf("RetryAfter = %v, want >= 1s", dec.RetryAfter)
	}

	// Another user has an independent bucket.
	relB, decB := lim.Acquire("user-b")
	if !decB.Allowed {
		t.Fatalf("user-b unexpectedly denied: %+v", decB)
	}
	relB()

	// Advancing 1 second refills 1 token at 60/min.
	now = now.Add(time.Second)
	relA, decA := lim.Acquire("user-a")
	if !decA.Allowed {
		t.Fatalf("user-a unexpectedly denied after refill: %+v", decA)
	}
	relA()
}

func TestChatDMsLimiter_InFlightCap(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	lim := newChatDMsLimiterWithParams(60, 10, 2, func() time.Time { return now })

	rel1, dec1 := lim.Acquire("user-a")
	if !dec1.Allowed {
		t.Fatalf("first concurrent request denied: %+v", dec1)
	}
	rel2, dec2 := lim.Acquire("user-a")
	if !dec2.Allowed {
		t.Fatalf("second concurrent request denied: %+v", dec2)
	}

	// Third concurrent request is rejected by the concurrency cap even though
	// 8 burst tokens remain.
	_, dec3 := lim.Acquire("user-a")
	if dec3.Allowed {
		t.Fatal("expected 3rd concurrent request to be denied")
	}
	if dec3.Reason != "concurrency" {
		t.Fatalf("reason = %q, want %q", dec3.Reason, "concurrency")
	}
	if dec3.RetryAfter < time.Second {
		t.Fatalf("RetryAfter = %v, want >= 1s", dec3.RetryAfter)
	}

	// Idle sweep must not evict an active bucket with in-flight requests.
	now = now.Add(chatDMsLimiterIdleTTL + time.Minute)
	_, decStillCapped := lim.Acquire("user-a")
	if decStillCapped.Allowed || decStillCapped.Reason != "concurrency" {
		t.Fatalf("expected active bucket to remain capped across sweep, got %+v", decStillCapped)
	}

	// Double-releasing rel1 must only free one slot, not both.
	rel1()
	rel1()

	rel4, dec4 := lim.Acquire("user-a")
	if !dec4.Allowed {
		t.Fatalf("expected slot after releasing one request, got %+v", dec4)
	}
	// Still at cap (rel2 + rel4).
	_, dec5 := lim.Acquire("user-a")
	if dec5.Allowed || dec5.Reason != "concurrency" {
		t.Fatalf("expected concurrency cap with rel2+rel4 active, got %+v", dec5)
	}
	rel2()
	rel4()
}

func TestChatDMsLimiter_ReleaseKeepsAccruedTokens(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	lim := newChatDMsLimiterWithParams(60, 1, 2, func() time.Time { return now })

	rel, dec := lim.Acquire("user-a")
	if !dec.Allowed {
		t.Fatalf("initial Acquire denied: %+v", dec)
	}

	// Simulate a slow 5s request: tokens accrue while in flight and must not
	// be discarded when release updates the idle timestamp.
	now = now.Add(5 * time.Second)
	rel()

	rel2, dec2 := lim.Acquire("user-a")
	if !dec2.Allowed {
		t.Fatalf("second Acquire after 5s in-flight request denied: %+v", dec2)
	}
	rel2()
}

func TestChatDMsLimiter_DefaultAllowsMultiTabFanOut(t *testing.T) {
	lim := newChatDMsLimiter()
	releases := make([]func(), 0, chatDMsMaxInFlightPerUser)
	for i := 0; i < chatDMsMaxInFlightPerUser; i++ {
		rel, dec := lim.Acquire("user-multi-tab")
		if !dec.Allowed {
			t.Fatalf("concurrent request %d/%d denied: %+v", i+1, chatDMsMaxInFlightPerUser, dec)
		}
		releases = append(releases, rel)
	}
	if _, dec := lim.Acquire("user-multi-tab"); dec.Allowed || dec.Reason != "concurrency" {
		t.Fatalf("expected request %d to hit concurrency cap, got %+v", chatDMsMaxInFlightPerUser+1, dec)
	}
	for _, rel := range releases {
		rel()
	}
}

func TestChatDMsLimiter_NilSafe(t *testing.T) {
	var lim *chatDMsLimiter
	rel, dec := lim.Acquire("user-a")
	if !dec.Allowed {
		t.Fatalf("nil limiter should fail open, got %+v", dec)
	}
	rel()
}
