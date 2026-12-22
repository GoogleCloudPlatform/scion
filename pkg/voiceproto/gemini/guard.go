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

package gemini

import (
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const maxClarificationRunes = 200

var (
	multiSpaceRe = regexp.MustCompile(`\s+`)
	roleWordRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// IsAllowedDirectClarification reports whether a no-tool DirectReply is a
// bounded whole-question routing clarification grounded in known directory
// choices (or a bounded standalone routing question).
//
// Any multi-sentence input, internal '?', unsupported preamble, or routing/
// action claim is rejected structurally without relying on a verb denylist.
func IsAllowedDirectClarification(text string, directory []voiceproto.DirectoryAgent) bool {
	return isAllowedClarification(text, directory, nil)
}

// isAllowedClarification is the shared structural whole-question allowlist used
// by both no-tool DirectReply gating (candidates == nil) and ToolOutcomeAmbiguous
// receipts (candidates != nil, requiring all candidates to be named).
func isAllowedClarification(text string, directory []voiceproto.DirectoryAgent, candidates []voiceproto.RecipientCandidate) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxClarificationRunes {
		return false
	}
	if !strings.HasSuffix(trimmed, "?") {
		return false
	}

	// Single-question structural gate: reject any internal sentence or clause
	// delimiter that could smuggle a claim before or after a question.
	body := trimmed[:len(trimmed)-1]
	if strings.ContainsAny(body, "?.!;\r\n") {
		return false
	}
	norm := normalizeQuestionBody(body)
	if norm == "" {
		return false
	}

	requireCandidates := len(candidates) > 0
	agentChoices, projectChoices, roleWords := buildClarificationVocab(directory, candidates)

	// Form A: standalone choice list from known directory/candidate tokens
	// (e.g., "Red or blue?", "build-red or build-blue?").
	if !requireCandidates && matchesChoiceList(norm, projectChoices, nil) {
		return true
	}
	if matchesChoiceList(norm, agentChoices, candidateIDs(candidates)) {
		return true
	}

	// Form B: bounded clarification prefix followed by a known choice list
	// (e.g., "Did you mean build-red in red or build-blue in blue?",
	// "Which build agent should I ask: build-red or build-blue?").
	if rest, ok := stripClarificationPrefix(norm, roleWords); ok {
		if !requireCandidates && matchesChoiceList(rest, projectChoices, nil) {
			return true
		}
		if matchesChoiceList(rest, agentChoices, candidateIDs(candidates)) {
			return true
		}
	}

	// Form C: bounded standalone routing clarification question (no-tool
	// DirectReply only; Ambiguous receipts must name their candidates).
	if !requireCandidates && matchesStandaloneRoutingQuestion(norm, roleWords) {
		return true
	}

	return false
}

func normalizeQuestionBody(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return multiSpaceRe.ReplaceAllString(s, " ")
}

func buildClarificationVocab(directory []voiceproto.DirectoryAgent, candidates []voiceproto.RecipientCandidate) (agentChoices []string, projectChoices []string, roleWords map[string]bool) {
	agentSet := make(map[string]bool)
	projSet := make(map[string]bool)
	roleWords = make(map[string]bool)

	addAgent := func(agentID, project, displayName, role string) {
		id := strings.ToLower(strings.TrimSpace(agentID))
		proj := strings.ToLower(strings.TrimSpace(project))
		disp := strings.ToLower(strings.TrimSpace(displayName))
		r := strings.ToLower(strings.TrimSpace(role))

		if id != "" {
			agentSet[id] = true
			if proj != "" {
				agentSet[fmt.Sprintf("%s in %s", id, proj)] = true
				agentSet[fmt.Sprintf("%s in project %s", id, proj)] = true
				agentSet[fmt.Sprintf("%s (%s)", id, proj)] = true
			}
		}
		if disp != "" {
			agentSet[disp] = true
			if proj != "" {
				agentSet[fmt.Sprintf("%s in %s", disp, proj)] = true
				agentSet[fmt.Sprintf("%s in project %s", disp, proj)] = true
				agentSet[fmt.Sprintf("%s (%s)", disp, proj)] = true
			}
		}
		if proj != "" {
			projSet[proj] = true
			projSet["project "+proj] = true
			projSet["the "+proj+" project"] = true
		}
		if r != "" && roleWordRe.MatchString(r) {
			roleWords[r] = true
		}
	}

	if len(candidates) > 0 {
		for _, c := range candidates {
			addAgent(c.AgentID, c.Project, c.DisplayName, "")
		}
		for _, a := range directory {
			r := strings.ToLower(strings.TrimSpace(a.Role))
			if r != "" && roleWordRe.MatchString(r) {
				roleWords[r] = true
			}
		}
	} else {
		for _, a := range directory {
			addAgent(a.AgentID, a.Project, a.DisplayName, a.Role)
		}
	}

	for k := range agentSet {
		agentChoices = append(agentChoices, k)
	}
	for k := range projSet {
		projectChoices = append(projectChoices, k)
	}
	return agentChoices, projectChoices, roleWords
}

func candidateIDs(candidates []voiceproto.RecipientCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if id := strings.ToLower(strings.TrimSpace(c.AgentID)); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// matchesChoiceList checks whether s is an "A or B" (or "A, B, or C") list of
// at least 2 distinct items where every item exactly matches a known choice.
// When requiredIDs is non-empty, every required ID must appear in the matched items.
func matchesChoiceList(s string, knownChoices []string, requiredIDs []string) bool {
	if len(knownChoices) < 2 || !strings.Contains(s, " or ") {
		return false
	}
	choiceSet := make(map[string]bool, len(knownChoices))
	for _, c := range knownChoices {
		choiceSet[c] = true
	}

	// Split the final " or " separator, then allow comma-separated leading items
	// for 3+ choices ("a, b, or c" / "a, b or c").
	idx := strings.LastIndex(s, " or ")
	if idx <= 0 || idx+4 >= len(s) {
		return false
	}
	left := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[:idx]), ","))
	last := strings.TrimSpace(s[idx+4:])
	if left == "" || last == "" {
		return false
	}

	parts := strings.Split(left, ",")
	items := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return false
		}
		items = append(items, p)
	}
	items = append(items, last)
	if len(items) < 2 {
		return false
	}

	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if !choiceSet[item] {
			return false
		}
		seen[item] = true
	}
	if len(seen) < 2 {
		return false
	}

	for _, reqID := range requiredIDs {
		found := false
		for _, item := range items {
			if item == reqID || strings.HasPrefix(item, reqID+" ") {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func stripClarificationPrefix(norm string, roleWords map[string]bool) (string, bool) {
	prefixes := []string{
		"did you mean",
		"do you mean",
		"which agent should i ask",
		"which agent should i contact",
		"which agent should i message",
		"which agent should i send it to",
		"which agent should i send that to",
		"which agent did you mean",
		"which agent",
		"which project should i ask",
		"which project should i contact",
		"which project should i send it to",
		"which project should i send that to",
		"which project did you mean",
		"which project",
		"should i ask",
		"should i contact",
		"should i message",
		"should i send it to",
		"should i send that to",
	}
	for _, p := range prefixes {
		if rest, ok := trimPrefixWithSep(norm, p); ok {
			return rest, true
		}
	}
	// Also support "which <role> agent ..." for roles present in the directory
	// (or single alphabetic role token like "build").
	if strings.HasPrefix(norm, "which ") {
		tokens := strings.Fields(norm)
		if len(tokens) >= 3 && tokens[2] == "agent" && isKnownOrSimpleRole(tokens[1], roleWords) {
			roleBase := "which " + tokens[1] + " agent"
			roleSuffixes := []string{
				roleBase + " should i ask",
				roleBase + " should i contact",
				roleBase + " should i message",
				roleBase + " should i send it to",
				roleBase + " should i send that to",
				roleBase + " did you mean",
				roleBase,
			}
			for _, p := range roleSuffixes {
				if rest, ok := trimPrefixWithSep(norm, p); ok {
					return rest, true
				}
			}
		}
	}
	return "", false
}

func trimPrefixWithSep(norm, prefix string) (string, bool) {
	if !strings.HasPrefix(norm, prefix) {
		return "", false
	}
	rest := norm[len(prefix):]
	if strings.HasPrefix(rest, ":") {
		rest = strings.TrimSpace(rest[1:])
		return rest, rest != ""
	}
	if strings.HasPrefix(rest, " ") {
		rest = strings.TrimSpace(rest)
		return rest, rest != ""
	}
	return "", false
}

func matchesStandaloneRoutingQuestion(norm string, roleWords map[string]bool) bool {
	exact := []string{
		"which project",
		"which project did you mean",
		"which project should i ask",
		"which project should i contact",
		"which project should i send it to",
		"which project should i send that to",
		"which agent",
		"which agent did you mean",
		"which agent should i ask",
		"which agent should i contact",
		"which agent should i message",
		"which agent should i send it to",
		"which agent should i send that to",
		"who should i ask",
		"who should i contact",
		"who should i message",
		"who should i send it to",
		"who should i send that to",
		"which one",
		"which one did you mean",
		"which one should i ask",
		"which one should i contact",
	}
	for _, cand := range exact {
		if norm == cand {
			return true
		}
	}
	if strings.HasPrefix(norm, "which ") {
		tokens := strings.Fields(norm)
		if len(tokens) >= 3 && tokens[2] == "agent" && isKnownOrSimpleRole(tokens[1], roleWords) {
			roleBase := "which " + tokens[1] + " agent"
			roleExact := []string{
				roleBase,
				roleBase + " did you mean",
				roleBase + " should i ask",
				roleBase + " should i contact",
				roleBase + " should i message",
				roleBase + " should i send it to",
				roleBase + " should i send that to",
			}
			for _, cand := range roleExact {
				if norm == cand {
					return true
				}
			}
		}
	}
	return false
}

func isKnownOrSimpleRole(word string, roleWords map[string]bool) bool {
	if roleWords[word] {
		return true
	}
	if len(roleWords) == 0 && roleWordRe.MatchString(word) {
		return true
	}
	return false
}

// EnforceReceiptInvariant validates provider-generated spoken text against the
// Hub's authoritative ToolResultMessage using constrained canonical responses
// derived strictly from the Hub receipt (rather than an open-ended denylist).
//
// Hard invariants enforced:
//   - ToolOutcomeAccepted: permits short conversational send confirmations. Any
//     named target here must match the exact recipient and project. NEVER permits wrong
//     recipients, "read"/"saw" claims, or arbitrary appended clauses/questions.
//   - ToolOutcomeDenied: permits only constrained canonical refusal forms bound
//     to receipt.Recipient; rejects all paraphrases and false-success claims.
//   - ToolOutcomeUnknown: permits only constrained canonical unknown-status forms
//     bound to receipt.Recipient; rejects all false-success or confirmation claims.
//   - ToolOutcomeAmbiguous: permits only a bounded whole-question clarification
//     naming all receipt.Candidates with zero send/action claims.
//
// When providerText matches the constrained canonical allowlist for receipt,
// EnforceReceiptInvariant returns (trimmedText, false). Otherwise it returns
// (canonicalReceiptText(receipt), true) so callers discard non-compliant
// provider audio.
func EnforceReceiptInvariant(receipt voiceproto.ToolResultMessage, providerText string) (text string, overridden bool) {
	text, reason := EnforceReceiptInvariantReason(receipt, providerText)
	return text, reason != ""
}

// EnforceReceiptInvariantReason behaves like EnforceReceiptInvariant but
// reports a closed, content-free InvariantReason instead of a boolean. The
// reason is empty when providerText is accepted.
func EnforceReceiptInvariantReason(receipt voiceproto.ToolResultMessage, providerText string) (text string, reason InvariantReason) {
	return enforceReceiptWithDirectory(receipt, providerText, nil)
}

func enforceReceiptWithDirectory(receipt voiceproto.ToolResultMessage, providerText string, directory []voiceproto.DirectoryAgent) (string, InvariantReason) {
	trimmed := strings.TrimSpace(providerText)
	canonical := canonicalReceiptText(receipt)
	if trimmed == "" {
		return canonical, InvariantReasonEmptyTranscript
	}

	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		if matchesAcceptedCanonical(receipt, trimmed) || matchSpokenRecipient(receipt, trimmed, directory) {
			return trimmed, ""
		}
		return canonical, acceptedMismatchReason(receipt, trimmed)

	case voiceproto.ToolOutcomeDenied:
		if matchesDeniedCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	case voiceproto.ToolOutcomeUnknown:
		if matchesUnknownCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	case voiceproto.ToolOutcomeAmbiguous:
		if matchesAmbiguousCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	default:
		return canonical, InvariantReasonUnsupportedOutcome
	}
}

// InvariantReason is a closed, content-free category describing why
// EnforceReceiptInvariantReason rejected provider text. Values never carry
// transcript text, labels or identifiers and are safe to log.
type InvariantReason string

const (
	// InvariantReasonEmptyTranscript: the provider transcript was empty.
	InvariantReasonEmptyTranscript InvariantReason = "empty_transcript"
	// InvariantReasonRecipientMismatch: an accepted-receipt sentence named a
	// recipient other than the receipt recipient.
	InvariantReasonRecipientMismatch InvariantReason = "recipient_mismatch"
	// InvariantReasonProjectMismatch: the recipient matched but the project
	// clause was wrong, missing or unexpected.
	InvariantReasonProjectMismatch InvariantReason = "project_mismatch"
	// InvariantReasonLabelSeparatorMismatch: the transcript matches an
	// accepted template only when hyphen/underscore separators in the labels
	// are read as spaces. It is rejected (strict matching) because the
	// receipt does not carry the roster needed to prove the spaced form is
	// unambiguous.
	InvariantReasonLabelSeparatorMismatch InvariantReason = "label_separator_mismatch"
	// InvariantReasonNonCanonicalText: the text is not one of the allowed
	// sentences (preamble, extra claims, paraphrase, other outcomes).
	InvariantReasonNonCanonicalText InvariantReason = "non_canonical_text"
	// InvariantReasonUnsupportedOutcome: the receipt outcome has no
	// allowlist.
	InvariantReasonUnsupportedOutcome InvariantReason = "unsupported_outcome"
)

var (
	acknowledgmentPrefix = regexp.MustCompile(`^(okay|ok|sure|got it|all right|alright)( *[,.!])? +`)
	splitContraction     = regexp.MustCompile(`^i *['’] *ve `)
)

var acceptedLeads = []string{
	"sent to ",
	"message sent to ",
	"your message was sent to ",
	"i sent your message to ",
}

// foldLabelSeparators maps label separators to spaces. It is used only to
// classify rejections, never to accept text.
func foldLabelSeparators(s string) string {
	s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
	return multiSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
}

// acceptedMismatchReason classifies why norm-able text failed the accepted
// canonical allowlist. It returns only closed enum values.
func acceptedMismatchReason(receipt voiceproto.ToolResultMessage, providerText string) InvariantReason {
	norm := normalizeSentence(providerText)
	recip := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	proj := strings.ToLower(strings.TrimSpace(receipt.Project))
	if recip == "" {
		return InvariantReasonNonCanonicalText
	}
	// Separator-only difference (only meaningful when a label has one).
	if foldLabelSeparators(recip) != recip || foldLabelSeparators(proj) != proj {
		probe := receipt
		probe.Recipient = foldLabelSeparators(recip)
		probe.Project = foldLabelSeparators(proj)
		if matchesAcceptedCanonical(probe, foldLabelSeparators(norm)) {
			return InvariantReasonLabelSeparatorMismatch
		}
	}
	for _, lead := range acceptedLeads {
		if !strings.HasPrefix(norm, lead) {
			continue
		}
		rest := strings.TrimPrefix(norm, lead)
		if !strings.HasPrefix(rest, recip) {
			return InvariantReasonRecipientMismatch
		}
		tail := strings.TrimPrefix(rest, recip)
		if proj != "" && (strings.HasPrefix(tail, " in project "+proj) || strings.HasPrefix(tail, " in "+proj)) {
			// Recipient and project are right; something else was added.
			return InvariantReasonNonCanonicalText
		}
		if tail == "" || strings.HasPrefix(tail, " in ") {
			// Recipient is right; the project clause is missing, extra or wrong.
			return InvariantReasonProjectMismatch
		}
		return InvariantReasonNonCanonicalText
	}
	return InvariantReasonNonCanonicalText
}

func normalizeSentence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".!")
	s = strings.TrimSpace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

// matchSpokenRecipient allows a project-free acknowledgment only when the
// authorized directory uniquely identifies the exact Hub receipt target.
// This is a speech check only. It never resolves or redirects a dispatch.
func matchSpokenRecipient(receipt voiceproto.ToolResultMessage, text string, directory []voiceproto.DirectoryAgent) bool {
	if receipt.Outcome != voiceproto.ToolOutcomeAccepted || receipt.Project == "" || !spokenSlug.MatchString(receipt.Recipient) {
		return false
	}
	norm := acknowledgmentPrefix.ReplaceAllString(normalizeSentence(text), "")
	norm = splitContraction.ReplaceAllString(norm, "i've ")
	for _, lead := range []string{"sent to ", "message sent to ", "your message was sent to ", "i sent your message to ", "i sent it to ", "i've sent your message to ", "i've sent it to "} {
		if name, ok := strings.CutPrefix(norm, lead); ok {
			return uniqueSpokenTarget(receipt, name, directory)
		}
	}
	return false
}

var spokenSlug = regexp.MustCompile(`^[a-zA-Z]+([-_][a-zA-Z]+)*$`)

func uniqueSpokenTarget(receipt voiceproto.ToolResultMessage, name string, directory []voiceproto.DirectoryAgent) bool {
	spoken := func(s string) string { return foldLabelSeparators(strings.ToLower(strings.TrimSpace(s))) }
	target := spoken(receipt.Recipient)
	if name != target && name != "the "+target && name != strings.ToLower(receipt.Recipient) &&
		name != target+" agent" && name != "the "+target+" agent" {
		return false
	}
	// The article and the word "agent" can also be part of a different name.
	key := func(s string) string { return strings.TrimSuffix(strings.TrimPrefix(spoken(s), "the "), " agent") }
	targetKey := key(target)
	found := false
	for _, a := range directory {
		if key(a.AgentID) != targetKey && key(a.DisplayName) != targetKey {
			continue
		}
		if found || !a.Allowed || a.AgentID != receipt.Recipient || a.Project != receipt.Project {
			return false
		}
		found = true
	}
	return found
}

func matchesAcceptedCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	recip := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	proj := strings.ToLower(strings.TrimSpace(receipt.Project))
	if recip == "" {
		return false
	}
	// The card identifies the destination. A brief acknowledgment may omit
	// both labels, but never infer a recipient from part of a name.
	norm = acknowledgmentPrefix.ReplaceAllString(norm, "")
	// Transcription fragments may split at punctuation, including the
	// apostrophe in "I've". Normalize only this known opening contraction.
	switch splitContraction.ReplaceAllString(norm, "i've ") {
	case "sent", "sent it", "message sent", "your message is sent", "your message was sent",
		"i sent it", "i sent your message", "i've sent it", "i've sent your message",
		"i just sent it", "i just sent your message", "i've sent it along", "i sent it along":
		return true
	}
	var allowed []string
	if proj != "" {
		allowed = []string{
			fmt.Sprintf("sent to %s in project %s", recip, proj),
			fmt.Sprintf("message sent to %s in project %s", recip, proj),
			fmt.Sprintf("your message was sent to %s in project %s", recip, proj),
			fmt.Sprintf("i sent your message to %s in project %s", recip, proj),
			fmt.Sprintf("sent to %s in %s", recip, proj),
		}
	} else {
		allowed = []string{
			fmt.Sprintf("sent to %s", recip),
			fmt.Sprintf("message sent to %s", recip),
			fmt.Sprintf("your message was sent to %s", recip),
			fmt.Sprintf("i sent your message to %s", recip),
		}
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesDeniedCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that agent"
	}
	reason := normalizeSentence(receipt.Reason)
	allowed := []string{
		fmt.Sprintf("cannot send to %s: permission denied", target),
		fmt.Sprintf("cannot send to %s", target),
		fmt.Sprintf("i cannot send to %s: permission denied", target),
		fmt.Sprintf("i cannot send that to %s because permission was denied", target),
		fmt.Sprintf("permission denied for %s", target),
	}
	if reason != "" {
		allowed = append(allowed, fmt.Sprintf("cannot send to %s: %s", target, reason))
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesUnknownCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that request"
	}
	allowed := []string{
		fmt.Sprintf("delivery status for %s is unknown; checking with the hub", target),
		fmt.Sprintf("delivery status for %s is unknown", target),
		"delivery status is unknown; checking with the hub",
		"delivery status is unknown right now; checking with the hub",
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesAmbiguousCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	if len(receipt.Candidates) < 2 {
		return false
	}
	return isAllowedClarification(providerText, nil, receipt.Candidates)
}

func canonicalReceiptText(receipt voiceproto.ToolResultMessage) string {
	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		if receipt.Project != "" {
			return fmt.Sprintf("Sent to %s in project %s.", receipt.Recipient, receipt.Project)
		}
		return fmt.Sprintf("Sent to %s.", receipt.Recipient)

	case voiceproto.ToolOutcomeAmbiguous:
		names := make([]string, 0, len(receipt.Candidates))
		for _, c := range receipt.Candidates {
			if c.Project != "" {
				names = append(names, fmt.Sprintf("%s (%s)", c.AgentID, c.Project))
			} else {
				names = append(names, c.AgentID)
			}
		}
		return fmt.Sprintf("Which agent should I contact: %s?", strings.Join(names, " or "))

	case voiceproto.ToolOutcomeDenied:
		target := receipt.Recipient
		if target == "" {
			target = "that agent"
		}
		if receipt.Reason != "" {
			return fmt.Sprintf("Cannot send to %s: %s.", target, receipt.Reason)
		}
		return fmt.Sprintf("Cannot send to %s: permission denied.", target)

	case voiceproto.ToolOutcomeUnknown:
		target := receipt.Recipient
		if target == "" {
			target = "that request"
		}
		return fmt.Sprintf("Delivery status for %s is unknown; checking with the hub.", target)

	default:
		return "Unable to confirm delivery status with the hub."
	}
}

// GenerateWaitingCuePCM produces a short, deterministic, non-verbal PCM16
// waiting/arrival cue frame for the requested AudioFormat (440 Hz soft chime
// with linear fade-in/fade-out). Zero verbal claims, zero network calls.
func GenerateWaitingCuePCM(format voiceproto.AudioFormat) []byte {
	if err := format.Validate(); err != nil {
		format = voiceproto.DefaultAudioFormat()
	}
	samples := format.SamplesPerFrame()
	if samples <= 0 {
		samples = voiceproto.DefaultAudioFormat().SamplesPerFrame()
	}
	buf := make([]byte, samples*2)
	const freqHz = 440.0
	const peakAmp = 4000.0 // ~-18 dBFS subtle non-verbal chime
	sr := float64(format.SampleRateHz)
	for i := range samples {
		env := 1.0
		fadeLen := samples / 6
		if fadeLen > 0 {
			if i < fadeLen {
				env = float64(i) / float64(fadeLen)
			} else if i >= samples-fadeLen {
				env = float64(samples-1-i) / float64(fadeLen)
			}
		}
		sample := int16(peakAmp * env * math.Sin(2*math.Pi*freqHz*float64(i)/sr))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(sample))
	}
	return buf
}

// framePCM16 slices raw PCM16 bytes into exact format.BytesPerFrame() frames,
// zero-padding the final frame if partial and clamping each frame within
// voiceproto.MaxAudioFramePayloadBytes. Fails closed with ErrSpeechUnavailable
// when raw is empty rather than fabricating synthetic counter frames.
func framePCM16(raw []byte, format voiceproto.AudioFormat) ([][]byte, error) {
	if len(raw) == 0 {
		return nil, ErrSpeechUnavailable
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("gemini live: invalid audio format: %w", err)
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 || frameBytes > voiceproto.MaxAudioFramePayloadBytes {
		return nil, fmt.Errorf("gemini live: unsupported frame byte size %d", frameBytes)
	}

	numFrames := (len(raw) + frameBytes - 1) / frameBytes
	frames := make([][]byte, 0, numFrames)
	for off := 0; off < len(raw); off += frameBytes {
		end := off + frameBytes
		chunk := make([]byte, frameBytes)
		if end > len(raw) {
			copy(chunk, raw[off:])
		} else {
			copy(chunk, raw[off:end])
		}
		frames = append(frames, chunk)
	}
	return frames, nil
}
