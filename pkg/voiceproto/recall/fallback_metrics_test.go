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

package recall

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func TestFallbackCounters_ClosedSetAndContentFree(t *testing.T) {
	var c FallbackCounters

	required := []FallbackReason{
		FallbackOriginalUnavailable,
		FallbackOriginalTooLong,
		FallbackSourceExpired,
		FallbackMissingParent,
		FallbackAccessDenied,
		FallbackRevoked,
		FallbackAmbiguous,
		FallbackNeedsTarget,
		FallbackGroundingFailed,
		FallbackSummaryVerificationFailed,
		FallbackWindowLimited,
		FallbackLookupTimeout,
		FallbackLookupFailed,
		FallbackRateLimited,
		FallbackProviderError,
	}

	// Verify all S5 aliases resolve to valid canonical closed-set labels and
	// FallbackReasonNone is not valid.
	if FallbackReasonNone.Valid() {
		t.Fatalf("FallbackReasonNone must not be Valid()")
	}
	for _, alias := range []FallbackReason{
		FallbackReasonGroundingFailed,
		FallbackReasonSummaryVerifyFailed,
		FallbackReasonOriginalUnavailable,
		FallbackReasonOriginalTooLong,
		FallbackReasonAccessRevoked,
		FallbackReasonMissingParent,
		FallbackReasonAmbiguousSource,
		FallbackReasonLookupTimeout,
		FallbackReasonLookupUnavailable,
		FallbackReasonProviderError,
	} {
		if !alias.Valid() {
			t.Fatalf("alias %q must be Valid()", alias)
		}
	}

	validSet := make(map[FallbackReason]bool)
	for _, r := range ValidFallbackReasons() {
		validSet[r] = true
		if !r.Valid() {
			t.Fatalf("ValidFallbackReasons entry %q reported Valid()=false", r)
		}
	}
	for _, r := range required {
		if !validSet[r] {
			t.Fatalf("required fallback reason %q missing from ValidFallbackReasons()", r)
		}
		c.Inc(r)
	}

	// Attempt to inject arbitrary message content, UUIDs, and user text as labels.
	sentinels := []string{
		"SECRET-MESSAGE-BODY-DO-NOT-LEAK",
		"11111111-1111-4111-8111-111111111111",
		"alice@example.com",
		"tell me what the designer said about teal",
		"",
		"unknown_reason",
	}
	for _, s := range sentinels {
		r := FallbackReason(s)
		if r.Valid() {
			t.Fatalf("arbitrary label %q must not be Valid()", s)
		}
		c.Inc(r)
		if got := c.Count(r); got != 0 {
			t.Fatalf("arbitrary label %q produced non-zero count %d", s, got)
		}
	}

	snap := c.Snapshot()
	if len(snap) != len(required) {
		t.Fatalf("Snapshot len = %d, want %d: %+v", len(snap), len(required), snap)
	}
	if c.Total() != int64(len(required)) {
		t.Fatalf("Total() = %d, want %d", c.Total(), len(required))
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal(Snapshot): %v", err)
	}
	encoded := string(raw)
	for _, s := range sentinels {
		if s != "" && strings.Contains(encoded, s) {
			t.Fatalf("counter snapshot leaked sentinel %q: %s", s, encoded)
		}
	}
	for k := range snap {
		if !validSet[k] {
			t.Fatalf("unexpected non-enum key %q in Snapshot()", k)
		}
	}
}

func TestFallbackCounters_ConcurrentSafety(t *testing.T) {
	var c FallbackCounters
	reasons := ValidFallbackReasons()
	var wg sync.WaitGroup
	const goroutines = 8
	const perG = 50
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				for _, r := range reasons {
					c.Inc(r)
				}
				_ = c.Snapshot()
			}
		}()
	}
	wg.Wait()

	wantPerReason := int64(goroutines * perG)
	for _, r := range reasons {
		if got := c.Count(r); got != wantPerReason {
			t.Fatalf("Count(%q) = %d, want %d", r, got, wantPerReason)
		}
	}
	if got, want := c.Total(), wantPerReason*int64(len(reasons)); got != want {
		t.Fatalf("Total() = %d, want %d", got, want)
	}
}
