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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// RecallFallbackCounters returns a point-in-time, content-free snapshot of
// non-zero recall fallback category counts for this session.
func (s *Session) RecallFallbackCounters() map[recall.FallbackReason]int64 {
	return s.recall.fallbacks.Snapshot()
}

// countRecallFallback updates the session counter and live diagnostics.
func (s *Session) countRecallFallback(reason recall.FallbackReason) {
	s.recall.fallbacks.Inc(reason)
	livediag.Record(livediag.SignalRecallSession, string(reason))
}

// emitRecallFallback records a single content-free fallback category in the
// session's FallbackCounters and notifies the optional fallbackObserver seam.
func (s *Session) emitRecallFallback(observer func(recall.FallbackReason), reason recall.FallbackReason) {
	if !reason.Valid() {
		return
	}
	s.countRecallFallback(reason)
	if observer != nil {
		observer(reason)
	}
}

// recordAndObserveRecallFallback wires the recall turn outcome into both the
// session's content-free FallbackCounters and the optional fallbackObserver
// seam. Rate-limited turns increment FallbackRateLimited (never double-counting
// FallbackLookupFailed) while preserving the observer callback contract.
func (s *Session) recordAndObserveRecallFallback(
	observer func(recall.FallbackReason),
	facts recall.Facts,
	out recallOutcome,
	rateLimited bool,
) {
	if out.fallbackReason != recall.FallbackReasonNone && observer != nil {
		observer(out.fallbackReason)
	}
	switch {
	case rateLimited:
		s.countRecallFallback(recall.FallbackRateLimited)
	case out.fallbackReason.Valid():
		reason := out.fallbackReason
		switch {
		case reason == recall.FallbackOriginalUnavailable && facts.Status == recall.StatusEmpty && hasWindowLimitedNote(facts.Notes):
			reason = recall.FallbackWindowLimited
		case reason == recall.FallbackAmbiguous && facts.Status == recall.StatusNeedsTarget:
			reason = recall.FallbackNeedsTarget
		}
		s.countRecallFallback(reason)
	case facts.Status == recall.StatusEmpty && hasWindowLimitedNote(facts.Notes):
		s.countRecallFallback(recall.FallbackWindowLimited)
	}
	if out.fallbackReason != recall.FallbackMissingParent {
		for _, f := range out.cites {
			if f.Kind == recall.FactReply && !f.Verified {
				s.countRecallFallback(recall.FallbackMissingParent)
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
