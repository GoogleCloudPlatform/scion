// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
// Package spoken holds the pure, transport-free rules for spoken send
// confirmation (ptone/scion#12763): the confirmation phrase matcher, the
// effective-mode triple, the playback fence and the single-use confirmation
// window. Nothing here dispatches a message or touches a provider; the
// voiceproto Session wires these rules to the single guarded send boundary.
package spoken

import (
	"strings"
	"unicode"
)

// Decision is the outcome of matching one independently verified final answer
// against the pending request.
type Decision int

const (
	// DecisionNone means the answer is not usable (empty): it neither
	// confirms nor invalidates anything.
	DecisionNone Decision = iota
	// DecisionConfirm is the whole answer "send it" or "confirm send".
	DecisionConfirm
	// DecisionCancel is a withdrawal: the whole answer "cancel" or "stop", or
	// any answer that carries a withdrawal word.
	DecisionCancel
	// DecisionOther is anything else (bare "yes", questions, corrections,
	// additional words, quotes). It never sends and invalidates the pending
	// request so a stale answer cannot revive it.
	DecisionOther
)

func (d Decision) String() string {
	switch d {
	case DecisionConfirm:
		return "confirm"
	case DecisionCancel:
		return "cancel"
	case DecisionOther:
		return "other"
	default:
		return "none"
	}
}

var withdrawalWords = map[string]struct{}{
	"cancel": {}, "stop": {}, "no": {}, "don't": {}, "dont": {}, "not": {},
	"wait": {}, "never": {}, "nevermind": {}, "abort": {}, "halt": {},
}

// IsWithdrawalWord reports whether w (one word, any case) is a withdrawal word.
func IsWithdrawalWord(w string) bool {
	_, ok := withdrawalWords[strings.ToLower(strings.Trim(w, ".,!;:\"'?"))]
	return ok
}

// Match classifies the entire final answer. It never extracts a matching
// substring: only the complete answer, after case folding, whitespace
// collapsing and removal of terminal . ! , ; punctuation, may confirm.
// Withdrawal words anywhere in the answer are honoured before any positive
// match, so "send it, no cancel" can never confirm.
func Match(final string) Decision {
	s := strings.TrimSpace(final)
	if s == "" {
		return DecisionNone
	}
	norm := normalize(s)
	if norm == "" {
		return DecisionOther
	}
	words := strings.Fields(norm)
	for _, w := range words {
		if _, ok := withdrawalWords[strings.Trim(w, ".,!;:\"'?")]; ok {
			return DecisionCancel
		}
	}
	switch norm {
	case "send it", "confirm send":
		return DecisionConfirm
	}
	return DecisionOther
}

func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
	s = strings.TrimRight(s, ".!,; ")
	return s
}
