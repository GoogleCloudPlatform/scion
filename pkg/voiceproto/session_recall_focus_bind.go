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
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// reFocusOrdinal matches a positional reference to one item of the last
// spoken multi-item answer, e.g. "the second one" or "the last message".
var reFocusOrdinal = regexp.MustCompile(
	`\b(first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth|eleventh|twelfth|last)\s+(?:one|item|message|reply|update|card|thing)\b`,
)

// reDetailFollowUp matches a conversational request for more depth about
// whatever was just discussed. It never matches a request for the original
// wording (that is the exact path) or an unrelated question.
var reDetailFollowUp = regexp.MustCompile(
	`\b(?:tell\s+me\s+more|more\s+(?:detail|details|about|on)|go\s+into\s+(?:more\s+)?detail|elaborate|expand\s+on|what\s+else\s+(?:did|does|do)\s+(?:he|she|they)\s+say)\b`,
)

var focusOrdinalIndex = map[string]int{
	"first": 0, "second": 1, "third": 2, "fourth": 3, "fifth": 4,
	"sixth": 5, "seventh": 6, "eighth": 7, "ninth": 8, "tenth": 9,
	"eleventh": 10, "twelfth": 11, // maxCatchupRecapItems bounds the ledger
}

// focusOrdinal resolves a positional reference in the utterance against n
// ordered focused sources. found reports whether any positional reference was
// spoken; idx is -1 when the reference is outside the ordered list.
func focusOrdinal(utterance string, n int) (idx int, found bool) {
	m := reFocusOrdinal.FindStringSubmatch(strings.ToLower(utterance))
	if m == nil {
		return -1, false
	}
	if m[1] == "last" {
		return n - 1, true
	}
	i := focusOrdinalIndex[m[1]]
	if i >= n {
		return -1, true
	}
	return i, true
}

// isDetailFollowUp reports whether the utterance asks for more depth about the
// current focus rather than naming a new subject.
func isDetailFollowUp(utterance string) bool {
	return reDetailFollowUp.MatchString(strings.ToLower(utterance))
}

// bindFocusedFollowUp binds an un-hinted follow-up turn to the focus ledger.
// It returns handled=false when the utterance is neither positional nor a
// detail follow-up, leaving the caller on the ordinary query path. When
// handled, a positional reference selects exactly one ordered source; any
// other follow-up binds only a sole focused source and otherwise asks the
// caller to clarify. Never selects a newer unrelated card.
func bindFocusedFollowUp(q recall.Query, focus *focusedAnswer, utterance string, now time.Time) (out recall.Query, pre *recall.Facts, reason recall.FallbackReason, cands []focusedSourceRef, handled bool) {
	if focus == nil || len(focus.Sources) == 0 {
		return q, nil, recall.FallbackReasonNone, nil, false
	}
	idx, ordinal := focusOrdinal(utterance, len(focus.Sources))
	if !ordinal && !isDetailFollowUp(utterance) {
		return q, nil, recall.FallbackReasonNone, nil, false
	}
	switch {
	case ordinal && idx >= 0:
		bq, pr, r := bindSingleFocusedSource(q, focus.Sources[idx], now)
		return bq, pr, r, nil, true
	case len(focus.Sources) == 1 && !ordinal:
		bq, pr, r := bindSingleFocusedSource(q, focus.Sources[0], now)
		return bq, pr, r, nil, true
	case len(focus.Sources) == 1:
		f := recall.Facts{Status: recall.StatusNeedsTarget, AsOf: now}
		return q, &f, recall.FallbackReasonAmbiguousSource, nil, true
	default:
		// Out-of-range ordinal or several candidates without a position:
		// clarify aloud among the focused sources.
		return q, nil, recall.FallbackReasonAmbiguousSource, append([]focusedSourceRef(nil), focus.Sources...), true
	}
}
