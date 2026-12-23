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

var (
	sentAttributionVerbs = []string{"asked", "sent", "told", "messaged"}

	// lifecycleStateTokens lists Hub phase/activity words governed by V4.
	lifecycleStateTokens = []string{
		"running", "stopped", "stopping", "offline", "stalled",
		"working", "idle", "crashed", "suspended", "provisioning",
		"starting", "halted", "blocked", "initializing", "error",
		"created", "completed",
	}

	// lifecycleForbiddenCompletionWords are task/report completion claims that
	// Hub lifecycle status can never support.
	lifecycleForbiddenCompletionWords = []string{
		"finished", "done", "ready", "delivered", "complete",
	}

	// staleTimeAnchors are required time/staleness qualifiers when a lifecycle
	// fact has Stale == true (V4).
	staleTimeAnchors = []string{
		"as of", "last seen", "ago", "stale", "last checked", "last reported",
	}

	// unconfirmedDeliveryPhrases are phrases expressing lack of send
	// confirmation for DeliveryUnknownNoReceipt facts.
	unconfirmedDeliveryPhrases = []string{
		"never got confirmation",
		"couldn't confirm",
		"couldn\u2019t confirm",
		"could not confirm",
		"can't confirm",
		"can\u2019t confirm",
		"cannot confirm",
		"no confirmation",
		"unconfirmed",
		"not confirmed",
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

// validateS3Grounded checks folded answers grounded on sent and/or lifecycle
// facts (and any mixed reply+sent+lifecycle set). It enforces:
//   - V4: lifecycle state words require a matching FactLifecycle; stale
//     lifecycle facts require a time anchor ("as of", "last seen", "ago", etc.).
//   - Wording rule: activity=completed must be worded as "marked completed in
//     the Hub", never "finished the report" / "done" / "ready" / "delivered".
//   - Sent facts: delivery=unknown_no_receipt must express lack of confirmation
//     and never claim it was sent; failed/pending must reflect their state;
//     quoted outbound text is matched verbatim when non-truncated.
func validateS3Grounded(answer string, facts Facts) []Violation {
	var sentFacts, lifecycleFacts, replyFacts []Fact
	for _, f := range facts.Facts {
		switch f.Kind {
		case FactSent:
			sentFacts = append(sentFacts, f)
		case FactLifecycle:
			lifecycleFacts = append(lifecycleFacts, f)
		case FactReply:
			replyFacts = append(replyFacts, f)
		}
	}

	// Pure lifecycle answer.
	if len(lifecycleFacts) > 0 && len(sentFacts) == 0 && len(replyFacts) == 0 {
		return validateLifecycleAnswer(answer, lifecycleFacts)
	}

	// Pure sent answer.
	if len(sentFacts) > 0 && len(lifecycleFacts) == 0 && len(replyFacts) == 0 {
		return validateSentAnswer(answer, sentFacts)
	}

	// Mixed facts: validate each sentence/segment against reply, sent, or
	// lifecycle rules so V4 and wording rules still hold on every claim.
	rest := answer
	rest = strings.TrimSpace(strings.TrimSuffix(rest, offerFrame))
	if rest == "" {
		return []Violation{{"V1", "empty grounded answer"}}
	}
	if len(lifecycleFacts) > 0 {
		if vs := validateLifecycleConstraints(rest, lifecycleFacts); len(vs) > 0 {
			return vs
		}
	}
	if len(sentFacts) > 0 && len(lifecycleFacts) == 0 {
		return validateSentAnswer(answer, sentFacts)
	}
	// If reply + lifecycle or sent + lifecycle: require at least one lifecycle
	// constraint match AND no ungrounded completion claims.
	if len(lifecycleFacts) > 0 && hasLifecycleMatch(rest, lifecycleFacts) {
		return nil
	}
	return []Violation{{"V1", "answer does not match cited facts"}}
}

func validateLifecycleAnswer(answer string, facts []Fact) []Violation {
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(answer), offerFrame))
	if body == "" {
		return []Violation{{"V4", "empty lifecycle answer"}}
	}
	if vs := validateLifecycleConstraints(body, facts); len(vs) > 0 {
		return vs
	}
	if !hasLifecycleMatch(body, facts) {
		return []Violation{{"V4", "lifecycle answer does not name agent and Hub status"}}
	}
	return nil
}

// validateLifecycleConstraints checks V4 and the activity=completed wording
// rule on a lifecycle answer.
func validateLifecycleConstraints(body string, facts []Fact) []Violation {
	var out []Violation

	// Strip the exact allowed phrase "marked completed in the hub" before
	// checking for forbidden completion words or standalone "completed".
	scrubbed := strings.ReplaceAll(body, ActivityCompletedWording, " ")
	for _, w := range lifecycleForbiddenCompletionWords {
		if containsWord(scrubbed, w) {
			out = append(out, Violation{"V3", fmt.Sprintf("lifecycle answer must not claim completion word %q", w)})
			break
		}
	}
	if containsWord(scrubbed, "completed") {
		out = append(out, Violation{"V4", `activity=completed must be worded as "marked completed in the Hub"`})
	}

	// Collect allowed phase/activity tokens and staleness across cited
	// lifecycle facts.
	allowedStates := map[string]bool{}
	anyStale := false
	anyCompleted := false
	for _, f := range facts {
		if f.Lifecycle == nil {
			continue
		}
		if p := foldExact(f.Lifecycle.Phase); p != "" {
			allowedStates[p] = true
		}
		if a := foldExact(f.Lifecycle.Activity); a != "" {
			allowedStates[a] = true
			if a == "completed" {
				anyCompleted = true
			}
		}
		if f.Lifecycle.Stale {
			anyStale = true
		}
	}

	if anyCompleted && strings.Contains(body, ActivityCompletedWording) {
		allowedStates["completed"] = true
	}

	// Every lifecycle state token spoken in the answer must match the cited
	// lifecycle fact's phase or activity.
	for _, tok := range lifecycleStateTokens {
		if tok == "completed" {
			if strings.Contains(body, ActivityCompletedWording) && !allowedStates["completed"] {
				out = append(out, Violation{"V4", "answer claims marked completed in the Hub without completed activity"})
			}
			continue
		}
		if containsWord(scrubbed, tok) && !allowedStates[tok] {
			out = append(out, Violation{"V4", fmt.Sprintf("lifecycle state %q not supported by cited fact", tok)})
		}
	}

	// V4: stale lifecycle observation requires an explicit time/staleness anchor.
	if anyStale && !hasStaleTimeAnchor(body) {
		out = append(out, Violation{"V4", "stale lifecycle observation requires a time anchor (e.g. 'as of', 'last seen', 'ago')"})
	}
	return out
}

func hasLifecycleMatch(body string, facts []Fact) bool {
	for _, f := range facts {
		if f.Lifecycle == nil {
			continue
		}
		speaker := foldExact(f.Speaker)
		if speaker == "" || !containsWord(body, speaker) {
			continue
		}
		phase := foldExact(f.Lifecycle.Phase)
		activity := foldExact(f.Lifecycle.Activity)
		if activity == "completed" && strings.Contains(body, ActivityCompletedWording) {
			return true
		}
		if phase != "" && containsWord(body, phase) {
			return true
		}
		if activity != "" && activity != "completed" && containsWord(body, activity) {
			return true
		}
	}
	return false
}

func hasStaleTimeAnchor(body string) bool {
	for _, anchor := range staleTimeAnchors {
		if strings.Contains(body, anchor) {
			return true
		}
	}
	return false
}

func validateSentAnswer(answer string, facts []Fact) []Violation {
	body := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(answer), offerFrame))
	if body == "" {
		return []Violation{{"V1", "empty sent answer"}}
	}

	// V4: lifecycle state words are not supported by sent facts alone (unless
	// they appear verbatim inside a quoted sent body).
	quotedPool := ""
	for _, f := range facts {
		quotedPool += " " + foldExact(f.QuotedText)
	}
	for _, tok := range lifecycleStateTokens {
		if containsWord(body, tok) && !containsWord(quotedPool, tok) {
			return []Violation{{"V4", fmt.Sprintf("lifecycle state %q requires a lifecycle fact", tok)}}
		}
	}

	// Check if all/any cited sent facts are unknown_no_receipt.
	hasUnknown := false
	hasNonUnknown := false
	for _, f := range facts {
		if f.Delivery == DeliveryUnknownNoReceipt {
			hasUnknown = true
		} else {
			hasNonUnknown = true
		}
	}
	if hasUnknown && !hasNonUnknown {
		if !hasUnconfirmedPhrase(body) {
			return []Violation{{"V1", "unknown_no_receipt send must state that delivery could not be confirmed"}}
		}
		return nil
	}

	// Try attributed verbatim quote segments for sent facts.
	if isAttributedSentQuote(answer, facts) {
		// Ensure failed/pending delivery states are not silently presented as sent.
		for _, f := range facts {
			if f.Delivery == DeliveryFailed && !containsWord(body, "failed") && !strings.Contains(body, "not delivered") {
				return []Violation{{"V1", "failed send must state that it failed"}}
			}
			if f.Delivery == DeliveryPending && !containsWord(body, "pending") {
				return []Violation{{"V1", "pending send must state that it is pending"}}
			}
		}
		return nil
	}

	// Allow concise delivery-status answers for failed or pending sends naming
	// the recipient without claiming completion.
	for _, f := range facts {
		recipient := foldExact(f.Recipient)
		if recipient == "" || !containsWord(body, recipient) {
			continue
		}
		if f.Delivery == DeliveryFailed && (containsWord(body, "failed") || strings.Contains(body, "not delivered")) {
			return nil
		}
		if f.Delivery == DeliveryPending && containsWord(body, "pending") {
			return nil
		}
	}

	return []Violation{{"V1", "answer is not an attributed quote of the cited sent message"}}
}

func hasUnconfirmedPhrase(body string) bool {
	for _, p := range unconfirmedDeliveryPhrases {
		if strings.Contains(body, p) {
			return true
		}
	}
	return false
}

func isAttributedSentQuote(answer string, facts []Fact) bool {
	rest, segments := answer, 0
	for rest != "" {
		next, ok := consumeSentSegment(rest, facts)
		if !ok {
			break
		}
		rest, segments = next, segments+1
		if rest != "" {
			rest = strings.TrimPrefix(rest, " ")
		}
	}
	if segments == 0 {
		return false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == offerFrame {
		return true
	}
	// Allow a short delivery-state suffix after the quote, optionally followed
	// by the offer frame.
	for _, suffix := range []string{
		"(failed)", "it failed.", "it failed", "which failed.", "which failed",
		"(pending)", "it is pending.", "it is pending", "which is pending.", "which is pending",
		"it was sent.", "it was sent",
	} {
		if rest == suffix {
			return true
		}
		if strings.HasPrefix(rest, suffix+" ") {
			tail := strings.TrimSpace(rest[len(suffix):])
			if tail == "" || tail == offerFrame {
				return true
			}
		}
	}
	return false
}

func consumeSentSegment(s string, facts []Fact) (string, bool) {
	for _, f := range facts {
		quote, recipient := foldExact(f.QuotedText), foldExact(f.Recipient)
		if f.Kind != FactSent || f.Truncated || quote == "" || recipient == "" {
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
		if rest == quote || strings.HasPrefix(rest, quote+" ") {
			return rest[len(quote):], true
		}
	}
	return "", false
}
