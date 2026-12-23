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

package voiceproto

import (
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// RecallFallbackCounters returns a point-in-time, content-free snapshot of
// non-zero recall fallback category counts for this session.
func (s *Session) RecallFallbackCounters() map[recall.FallbackReason]int64 {
	return s.recall.fallbacks.Snapshot()
}

// recordRecallOutcomeFallbacks records content-free category counters for any
// fallback or disclosure condition in a decided recall outcome.
func (s *Session) recordRecallOutcomeFallbacks(facts recall.Facts, out recallOutcome) {
	switch facts.Status {
	case recall.StatusTimeout:
		s.recall.fallbacks.Inc(recall.FallbackLookupTimeout)
	case recall.StatusUnavailable:
		s.recall.fallbacks.Inc(recall.FallbackLookupFailed)
	case recall.StatusAmbiguous:
		s.recall.fallbacks.Inc(recall.FallbackAmbiguous)
	case recall.StatusNeedsTarget:
		s.recall.fallbacks.Inc(recall.FallbackNeedsTarget)
	case recall.StatusEmpty:
		if hasWindowLimitedNote(facts.Notes) {
			s.recall.fallbacks.Inc(recall.FallbackWindowLimited)
		} else {
			s.recall.fallbacks.Inc(recall.FallbackOriginalUnavailable)
		}
	default:
		if out.state == AnswerSourceUnverifiedFallback {
			s.recall.fallbacks.Inc(recall.FallbackSummaryVerificationFailed)
		}
		for _, f := range out.cites {
			if f.Kind == recall.FactReply && !f.Verified {
				s.recall.fallbacks.Inc(recall.FallbackMissingParent)
			}
		}
	}
}

func hasWindowLimitedNote(notes []string) bool {
	for _, n := range notes {
		if n == recall.WindowLimitedNote || strings.HasPrefix(n, recall.WindowLimitedNote+":") {
			return true
		}
	}
	return false
}
