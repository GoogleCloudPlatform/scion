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
	"fmt"
	"strings"
)

// ActivityCompletedWording is the canonical Hub wording required whenever a
// lifecycle observation has activity == "completed". Lifecycle status never
// implies that a user report or task is finished.
const ActivityCompletedWording = "marked completed in the hub"

const (
	stalePrefixFolded       = "as of the last check, "
	completedCaveatFolded   = " this says nothing about whether any report or task is finished."
	noConfirmationMidFolded = " but never got confirmation, so i can't say it was sent."
	noConfirmationMidCurly  = " but never got confirmation, so i can\u2019t say it was sent."
)

var (
	sentAttributionVerbs = []string{"asked", "sent", "told", "messaged"}

	// lifecycleForbiddenCompletionWords are task/report completion claims that
	// Hub lifecycle status can never support. Checked first to report explicit
	// V3/V4 violation codes before structural frame matching.
	lifecycleForbiddenCompletionWords = []string{
		"finished", "done", "ready", "delivered", "complete",
	}
)

func hasNonReplyFacts(facts Facts) bool {
	for _, f := range facts.Facts {
		if f.Kind == FactSent || f.Kind == FactLifecycle {
			return true
		}
	}
	return false
}

// validateS3Grounded enforces structural, positive-frame acceptance across
// sent, lifecycle, and mixed fact sets (including replies+sent+lifecycle).
//
// Every word in the folded answer must be consumed by one or more closed
// segments matching a cited fact, optionally followed by offerFrame:
//   - FactReply: exact Addendum A2 attributed whole-reply quote (consumeSegment).
//   - FactSent (sent/failed/pending): exact attributed whole-message quote with
//     delivery-appropriate suffix, or exact concise failed/pending status frame.
//   - FactSent (unknown_no_receipt): ONLY the fixed no-confirmation frame; in
//     mixed sets every unknown_no_receipt fact must be covered by that frame.
//   - FactLifecycle: ONLY the deterministic Hub lifecycle frame (required stale
//     prefix "as of the last check, " when Stale; "<speaker> is <phase>[ (<activity>)].";
//     "marked completed in the hub." when activity == "completed").
//
// Anything outside these closed frames is rejected so the Session falls back
// to deterministic Hub-built text.
func validateS3Grounded(answer string, facts Facts) []Violation {
	body := strings.TrimSpace(answer)
	if body == "" {
		return []Violation{{"V1", "empty grounded answer"}}
	}

	// Parse the entire answer as a strict left-to-right composition of valid
	// fact segments, tracking which unknown_no_receipt facts were covered.
	rest := body
	segments := 0
	coveredUnknown := make(map[int]bool)

	for rest != "" {
		if rest == offerFrame {
			rest = ""
			break
		}
		if next, ok := consumeSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			segments++
			continue
		}
		if next, idx, ok := consumeUnknownSentSegment(rest, facts, coveredUnknown); ok {
			coveredUnknown[idx] = true
			rest = strings.TrimPrefix(next, " ")
			segments++
			continue
		}
		if next, ok := consumeSentSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			segments++
			continue
		}
		if next, ok := consumeLifecycleSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			segments++
			continue
		}
		break
	}

	if segments > 0 && rest == "" {
		// Every unknown_no_receipt fact in the cited set must be explicitly
		// covered by the fixed no-confirmation frame (never silently omitted or
		// spoken as confirmed).
		for i, f := range facts.Facts {
			if f.Kind == FactSent && f.Delivery == DeliveryUnknownNoReceipt && !coveredUnknown[i] {
				return []Violation{{"V1", "unknown_no_receipt send must be covered by the no-confirmation frame"}}
			}
		}
		return nil
	}

	// Structural match failed. Classify the failure into specific V3/V4/V1
	// violation codes for diagnostics and tests.
	return classifyS3Rejection(body, facts)
}

func classifyS3Rejection(body string, facts Facts) []Violation {
	hasLifecycle := false
	for _, f := range facts.Facts {
		if f.Kind == FactLifecycle {
			hasLifecycle = true
			break
		}
	}
	if hasLifecycle {
		scrubbed := strings.ReplaceAll(body, ActivityCompletedWording, " ")
		scrubbed = strings.ReplaceAll(scrubbed, strings.TrimSpace(completedCaveatFolded), " ")
		for _, w := range lifecycleForbiddenCompletionWords {
			if containsWord(scrubbed, w) {
				return []Violation{{"V3", fmt.Sprintf("lifecycle answer must not claim completion word %q", w)}}
			}
		}
		if containsWord(scrubbed, "completed") {
			return []Violation{{"V4", `activity=completed must be worded as "marked completed in the Hub"`}}
		}
		return []Violation{{"V4", "answer does not match deterministic Hub lifecycle frame"}}
	}
	return []Violation{{"V1", "answer does not match verified recall frame"}}
}

// consumeLifecycleSegment removes one exact deterministic Hub lifecycle frame
// from the front of s.
//
// Accepted folded forms:
//   - Fresh (Stale == false):
//     [the ]<speaker>[ agent] is <phase>.
//     [the ]<speaker>[ agent] is <phase> (<activity>).            (activity != "" && activity != "completed")
//     [the ]<speaker>[ agent] is <phase> and <activity>.          (activity != "" && activity != "completed")
//     [the ]<speaker>[ agent] is marked completed in the hub.[ this says nothing about whether any report or task is finished.]
//   - Stale (Stale == true):
//     the exact same forms prefixed by "as of the last check, ".
func consumeLifecycleSegment(s string, facts Facts) (string, bool) {
	for _, f := range facts.Facts {
		if f.Kind != FactLifecycle || f.Lifecycle == nil {
			continue
		}
		speaker := foldExact(f.Speaker)
		phase := foldExact(f.Lifecycle.Phase)
		activity := foldExact(f.Lifecycle.Activity)
		if speaker == "" || phase == "" {
			continue
		}
		rest := s
		if f.Lifecycle.Stale {
			if !strings.HasPrefix(rest, stalePrefixFolded) {
				continue
			}
			rest = rest[len(stalePrefixFolded):]
		}
		rest = strings.TrimPrefix(rest, "the ")
		if !strings.HasPrefix(rest, speaker) {
			continue
		}
		rest = rest[len(speaker):]
		rest = strings.TrimPrefix(rest, " agent")
		if !strings.HasPrefix(rest, " is ") {
			continue
		}
		rest = rest[len(" is "):]

		var allowedBodies []string
		if activity == "completed" {
			allowedBodies = []string{
				ActivityCompletedWording + "." + completedCaveatFolded,
				ActivityCompletedWording + ".",
			}
		} else {
			if activity != "" {
				allowedBodies = append(allowedBodies,
					phase+" and "+activity+".",
				)
			}
			allowedBodies = append(allowedBodies, phase+".")
		}
		for _, want := range allowedBodies {
			if rest == want || strings.HasPrefix(rest, want+" ") {
				return rest[len(want):], true
			}
		}
	}
	return "", false
}

// consumeUnknownSentSegment removes one exact no-confirmation frame for an
// uncovered DeliveryUnknownNoReceipt sent fact from the front of s and returns
// the remaining string and matched fact index.
func consumeUnknownSentSegment(s string, facts Facts, covered map[int]bool) (string, int, bool) {
	const prefix = "i tried to message "
	if !strings.HasPrefix(s, prefix) {
		return "", -1, false
	}
	afterPrefix := s[len(prefix):]
	for i, f := range facts.Facts {
		if covered[i] {
			continue
		}
		if f.Kind != FactSent || f.Delivery != DeliveryUnknownNoReceipt {
			continue
		}
		recipient := foldExact(f.Recipient)
		if recipient == "" {
			continue
		}
		rest := strings.TrimPrefix(afterPrefix, "the ")
		if !strings.HasPrefix(rest, recipient) {
			continue
		}
		rest = rest[len(recipient):]
		rest = strings.TrimPrefix(rest, " agent")
		for _, tail := range []string{noConfirmationMidFolded, noConfirmationMidCurly} {
			if rest == tail || strings.HasPrefix(rest, tail+" ") {
				return rest[len(tail):], i, true
			}
		}
	}
	return "", -1, false
}

// consumeSentSegment removes one attributed whole-message quote or concise
// delivery-status frame for a non-unknown FactSent (sent, failed, pending).
// DeliveryUnknownNoReceipt facts are NEVER matched here.
func consumeSentSegment(s string, facts Facts) (string, bool) {
	for _, f := range facts.Facts {
		if f.Kind != FactSent || f.Delivery == DeliveryUnknownNoReceipt {
			continue
		}
		recipient := foldExact(f.Recipient)
		if recipient == "" {
			continue
		}

		// Concise delivery-status frame for failed or pending sends.
		if f.Delivery == DeliveryFailed || f.Delivery == DeliveryPending {
			if next, ok := consumeConciseSentStatus(s, recipient, f.Delivery); ok {
				return next, true
			}
		}

		// Attributed whole-message verbatim quote (requires non-truncated body).
		quote := foldExact(f.QuotedText)
		if f.Truncated || quote == "" {
			continue
		}
		rest := strings.TrimPrefix(s, "you ")
		if rest == s {
			continue
		}
		verb := ""
		for _, v := range sentAttributionVerbs {
			if strings.HasPrefix(rest, v+" ") {
				verb = v
				break
			}
		}
		if verb == "" {
			continue
		}
		rest = strings.TrimPrefix(rest[len(verb)+1:], "to ")
		rest = strings.TrimPrefix(rest, "the ")
		if !strings.HasPrefix(rest, recipient) {
			continue
		}
		rest = strings.TrimPrefix(rest[len(recipient):], " agent")
		rest = strings.TrimPrefix(rest, ":")
		rest = strings.TrimPrefix(rest, ",")
		rest = strings.TrimPrefix(rest, " ")
		if rest != quote && !strings.HasPrefix(rest, quote+" ") {
			continue
		}
		afterQuote := rest[len(quote):]

		switch f.Delivery {
		case DeliverySent:
			for _, suffix := range []string{" it was sent.", " it was sent"} {
				if afterQuote == suffix || strings.HasPrefix(afterQuote, suffix+" ") {
					return afterQuote[len(suffix):], true
				}
			}
			return afterQuote, true
		case DeliveryFailed:
			for _, suffix := range []string{" it failed.", " it failed", " (failed)", " which failed.", " which failed"} {
				if afterQuote == suffix || strings.HasPrefix(afterQuote, suffix+" ") {
					return afterQuote[len(suffix):], true
				}
			}
		case DeliveryPending:
			for _, suffix := range []string{" it is pending.", " it is pending", " (pending)", " which is pending.", " which is pending"} {
				if afterQuote == suffix || strings.HasPrefix(afterQuote, suffix+" ") {
					return afterQuote[len(suffix):], true
				}
			}
		}
	}
	return "", false
}

func consumeConciseSentStatus(s, recipient string, delivery DeliveryState) (string, bool) {
	const prefix = "your message to "
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(s[len(prefix):], "the ")
	if !strings.HasPrefix(rest, recipient) {
		return "", false
	}
	rest = strings.TrimPrefix(rest[len(recipient):], " agent")
	var tails []string
	switch delivery {
	case DeliveryFailed:
		tails = []string{" failed."}
	case DeliveryPending:
		tails = []string{" is pending."}
	default:
		return "", false
	}
	for _, tail := range tails {
		if rest == tail || strings.HasPrefix(rest, tail+" ") {
			return rest[len(tail):], true
		}
	}
	return "", false
}

// validateMixedProjectsAndFacts enforces composition when both a ProjectSummary
// and Fact rows are returned in the same read: every non-project part must be
// consumed by valid fact segments, and the remaining part must satisfy
// isGroundedProjectSummary. Neither guard is ever skipped.
func validateMixedProjectsAndFacts(answer string, facts Facts) []Violation {
	// Strip valid fact segments from the front; whatever remains (minus
	// optional offerFrame) must satisfy isGroundedProjectSummary.
	rest := strings.TrimSpace(answer)
	coveredUnknown := make(map[int]bool)
	for rest != "" {
		if next, ok := consumeSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			continue
		}
		if next, idx, ok := consumeUnknownSentSegment(rest, facts, coveredUnknown); ok {
			coveredUnknown[idx] = true
			rest = strings.TrimPrefix(next, " ")
			continue
		}
		if next, ok := consumeSentSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			continue
		}
		if next, ok := consumeLifecycleSegment(rest, facts); ok {
			rest = strings.TrimPrefix(next, " ")
			continue
		}
		break
	}
	rest = strings.TrimSpace(strings.TrimSuffix(rest, offerFrame))
	for i, f := range facts.Facts {
		if f.Kind == FactSent && f.Delivery == DeliveryUnknownNoReceipt && !coveredUnknown[i] {
			return []Violation{{"V1", "unknown_no_receipt send must be covered by the no-confirmation frame"}}
		}
	}
	wantProj := fmt.Sprintf("you have %d projects.", facts.Projects.TotalCount)
	if facts.Projects.TotalCount == 1 {
		wantProj = "you have 1 project."
	}
	if rest != wantProj {
		return []Violation{{"V1", "mixed projects and facts answer must satisfy both guards"}}
	}
	return nil
}
