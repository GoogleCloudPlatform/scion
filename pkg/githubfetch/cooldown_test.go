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

package githubfetch

import (
	"math"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestCooldown_RecordActiveClearAndExtend(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	c := NewCooldown(func() time.Time { return now })

	if _, ok := c.Active("scope-a"); ok {
		t.Fatal("expected inactive cooldown initially")
	}

	until := c.Record("scope-a", 90*time.Second)
	if !until.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("until = %v, want %v", until, now.Add(90*time.Second))
	}
	if got, ok := c.Active("scope-a"); !ok || !got.Equal(until) {
		t.Fatalf("Active(scope-a) = %v, %v; want %v, true", got, ok, until)
	}
	if _, ok := c.Active("scope-b"); ok {
		t.Fatal("scope-b must be independent of scope-a")
	}

	// Shorter RecordUntil never shortens an active cooldown.
	if got := c.RecordUntil("scope-a", now.Add(30*time.Second)); !got.Equal(until) {
		t.Fatalf("RecordUntil shortened cooldown to %v, want %v", got, until)
	}

	// Advance past expiry and ClearIfElapsed.
	now = now.Add(2 * time.Minute)
	if _, ok := c.Active("scope-a"); ok {
		t.Fatal("expected cooldown to have elapsed")
	}
	if !c.HasEntry("scope-a") {
		t.Fatal("expected entry still present before ClearIfElapsed")
	}
	c.ClearIfElapsed("scope-a")
	if c.HasEntry("scope-a") {
		t.Fatal("expected entry removed after ClearIfElapsed")
	}
}

func TestCooldownDuration(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{"retry-after seconds", http.Header{"Retry-After": {"90"}}, 90 * time.Second},
		{"retry-after date", http.Header{"Retry-After": {now.Add(2 * time.Minute).Format(http.TimeFormat)}}, 2 * time.Minute},
		{"retry-after capped", http.Header{"Retry-After": {"3600"}}, CooldownMax},
		{"retry-after overflow capped", http.Header{"Retry-After": {"99999999999999999999999999"}}, CooldownMax},
		{"reset unix", http.Header{"X-Ratelimit-Reset": {strconv.FormatInt(now.Add(120*time.Second).Unix(), 10)}}, 120 * time.Second},
		{"reset in past uses default", http.Header{"X-Ratelimit-Reset": {strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)}}, CooldownDefault},
		{"reset capped", http.Header{"X-Ratelimit-Reset": {strconv.FormatInt(now.Add(time.Hour).Unix(), 10)}}, CooldownMax},
		{"neither header uses default", http.Header{}, CooldownDefault},
		{"nil header uses default", nil, CooldownDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CooldownDuration(tc.header, now); got != tc.want {
				t.Fatalf("CooldownDuration = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseRetryAfterSecondsAndSecondsUpTo(t *testing.T) {
	if got, ok := ParseRetryAfterSeconds("42"); !ok || got != 42 {
		t.Fatalf("ParseRetryAfterSeconds(42) = %d, %v", got, ok)
	}
	if got, ok := ParseRetryAfterSeconds("999999999999999999999999999"); !ok || got != math.MaxInt64 {
		t.Fatalf("ParseRetryAfterSeconds(huge) = %d, %v", got, ok)
	}
	if _, ok := ParseRetryAfterSeconds("not-a-number"); ok {
		t.Fatal("expected false for non-numeric Retry-After")
	}
	if got := SecondsUpTo(120, CooldownMax); got != 2*time.Minute {
		t.Fatalf("SecondsUpTo(120, Max) = %v", got)
	}
	if got := SecondsUpTo(math.MaxInt64, CooldownMax); got != CooldownMax {
		t.Fatalf("SecondsUpTo(MaxInt64, Max) = %v", got)
	}
	if got := SecondsUpTo(0, CooldownMax); got != 0 {
		t.Fatalf("SecondsUpTo(0, Max) = %v", got)
	}
}

func TestIsRateLimitStatus(t *testing.T) {
	if !IsRateLimitStatus(http.StatusTooManyRequests, nil, nil) {
		t.Fatal("429 must be rate limited")
	}
	if !IsRateLimitStatus(http.StatusForbidden, http.Header{"X-Ratelimit-Remaining": {"0"}}, nil) {
		t.Fatal("403 with X-RateLimit-Remaining: 0 must be rate limited")
	}
	if !IsRateLimitStatus(http.StatusForbidden, nil, []byte(`{"message":"You have exceeded a secondary rate limit."}`)) {
		t.Fatal("403 with secondary rate limit body must be rate limited")
	}
	if IsRateLimitStatus(http.StatusForbidden, nil, []byte(`{"message":"Resource not accessible by integration"}`)) {
		t.Fatal("plain 403 must not be rate limited")
	}
}
