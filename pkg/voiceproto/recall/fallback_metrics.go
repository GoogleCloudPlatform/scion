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

import "sync/atomic"

// FallbackReason is a closed-set, content-free category label for recall and
// exact-read fallbacks. Labels are fixed enum constants only: message content,
// message/agent/user IDs, and user text can never be stored or emitted.
type FallbackReason string

const (
	// FallbackReasonNone is the zero value representing no fallback. It is not
	// a counted category (Valid() == false).
	FallbackReasonNone FallbackReason = ""

	// Canonical closed-set fallback category labels.
	FallbackOriginalUnavailable       FallbackReason = "original_unavailable"
	FallbackOriginalTooLong           FallbackReason = "original_too_long"
	FallbackSourceExpired             FallbackReason = "source_expired"
	FallbackMissingParent             FallbackReason = "missing_parent"
	FallbackAccessDenied              FallbackReason = "access_denied"
	FallbackRevoked                   FallbackReason = "revoked"
	FallbackAmbiguous                 FallbackReason = "ambiguous"
	FallbackNeedsTarget               FallbackReason = "needs_target"
	FallbackGroundingFailed           FallbackReason = "grounding_failed"
	FallbackSummaryVerificationFailed FallbackReason = "summary_verification_failed"
	FallbackWindowLimited             FallbackReason = "window_limited"
	FallbackLookupTimeout             FallbackReason = "lookup_timeout"
	FallbackLookupFailed              FallbackReason = "lookup_failed"
	FallbackRateLimited               FallbackReason = "rate_limited"
	FallbackProviderError             FallbackReason = "provider_error"

	// Aliases preserving the S5 observer constant names onto the unified
	// canonical labels without duplicating string values.
	FallbackReasonGroundingFailed     = FallbackGroundingFailed
	FallbackReasonSummaryVerifyFailed = FallbackSummaryVerificationFailed
	FallbackReasonOriginalUnavailable = FallbackOriginalUnavailable
	FallbackReasonOriginalTooLong     = FallbackOriginalTooLong
	FallbackReasonAccessRevoked       = FallbackAccessDenied
	FallbackReasonMissingParent       = FallbackMissingParent
	FallbackReasonAmbiguousSource     = FallbackAmbiguous
	FallbackReasonLookupTimeout       = FallbackLookupTimeout
	FallbackReasonLookupUnavailable   = FallbackLookupFailed
	FallbackReasonProviderError       = FallbackProviderError
)

// allFallbackReasons is the canonical structural allow-list of fallback
// category labels. The index of each entry is its fixed slot in
// FallbackCounters.
var allFallbackReasons = [...]FallbackReason{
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

func fallbackReasonSlot(r FallbackReason) (int, bool) {
	switch r {
	case FallbackOriginalUnavailable:
		return 0, true
	case FallbackOriginalTooLong:
		return 1, true
	case FallbackSourceExpired:
		return 2, true
	case FallbackMissingParent:
		return 3, true
	case FallbackAccessDenied:
		return 4, true
	case FallbackRevoked:
		return 5, true
	case FallbackAmbiguous:
		return 6, true
	case FallbackNeedsTarget:
		return 7, true
	case FallbackGroundingFailed:
		return 8, true
	case FallbackSummaryVerificationFailed:
		return 9, true
	case FallbackWindowLimited:
		return 10, true
	case FallbackLookupTimeout:
		return 11, true
	case FallbackLookupFailed:
		return 12, true
	case FallbackRateLimited:
		return 13, true
	case FallbackProviderError:
		return 14, true
	default:
		return -1, false
	}
}

// ValidFallbackReasons returns a fresh copy of the closed-set fallback
// category labels.
func ValidFallbackReasons() []FallbackReason {
	out := make([]FallbackReason, len(allFallbackReasons))
	copy(out, allFallbackReasons[:])
	return out
}

// Valid reports whether r is one of the fixed content-free fallback categories.
func (r FallbackReason) Valid() bool {
	_, ok := fallbackReasonSlot(r)
	return ok
}

// FallbackCounters tracks thread-safe, content-free counts for each fixed
// FallbackReason category. Because storage is a fixed-size array indexed only
// by the closed enum, arbitrary strings, IDs, or message content are
// structurally impossible to store.
type FallbackCounters struct {
	slots [len(allFallbackReasons)]atomic.Int64
}

// Inc increments the counter for r when r is a valid closed-set category.
// Invalid or arbitrary labels are ignored and never recorded.
func (c *FallbackCounters) Inc(r FallbackReason) {
	if c == nil {
		return
	}
	if idx, ok := fallbackReasonSlot(r); ok {
		c.slots[idx].Add(1)
	}
}

// Count returns the current count for a single fixed category.
func (c *FallbackCounters) Count(r FallbackReason) int64 {
	if c == nil {
		return 0
	}
	if idx, ok := fallbackReasonSlot(r); ok {
		return c.slots[idx].Load()
	}
	return 0
}

// Snapshot returns a point-in-time map containing only the fixed enum keys
// whose counts are non-zero (or all fixed keys via SnapshotAll). Keys are
// guaranteed to be members of ValidFallbackReasons.
func (c *FallbackCounters) Snapshot() map[FallbackReason]int64 {
	out := make(map[FallbackReason]int64)
	if c == nil {
		return out
	}
	for i, reason := range allFallbackReasons {
		if n := c.slots[i].Load(); n > 0 {
			out[reason] = n
		}
	}
	return out
}

// SnapshotAll returns a point-in-time map containing every fixed enum key.
func (c *FallbackCounters) SnapshotAll() map[FallbackReason]int64 {
	out := make(map[FallbackReason]int64, len(allFallbackReasons))
	for i, reason := range allFallbackReasons {
		if c == nil {
			out[reason] = 0
		} else {
			out[reason] = c.slots[i].Load()
		}
	}
	return out
}

// Total returns the sum of all recorded fallback category counts.
func (c *FallbackCounters) Total() int64 {
	if c == nil {
		return 0
	}
	var total int64
	for i := range c.slots {
		total += c.slots[i].Load()
	}
	return total
}
