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
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxClarificationRunes = 200

var (
	multiSpaceRe = regexp.MustCompile(`\s+`)
	roleWordRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

	// clarificationActionClaimRe blocks any phrasing in a clarification that
	// claims or implies a message was sent, is being sent, was queued, or was
	// received/answered. Future/conditional intent ("should i ask", "would you
	// like me to message") is not matched.
	clarificationActionClaimRe = regexp.MustCompile(
		`\b(?:` +
			`i(?:'ve| have)? (?:already )?(?:sent|messaged|asked|contacted|reached out|notified|told|passed|forwarded|relayed|routed|dispatched|delivered|queued)` +
			`|i(?:'m| am) (?:already )?(?:sending|messaging|contacting|dispatching|delivering)` +
			`|(?:already|was|were|been|is) (?:sent|messaged|dispatched|delivered|queued|received)` +
			`|(?:sent|sending) (?:it|that|this|your|the|to)\b` +
			`|message (?:sent|dispatched|delivered|queued)` +
			`|on its way` +
			`|dispatched|delivered` +
			`|they (?:replied|answered|responded|read|saw)` +
			`|queued (?:it|that|this)` +
			`)\b`,
	)

	// opaqueUUIDRe and opaqueHexRe detect dense opaque identifiers (UUIDs or
	// long hex/hash tokens) that must never be read aloud in spoken fallbacks.
	opaqueUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	opaqueHexRe  = regexp.MustCompile(`^[0-9a-f]{12,}$`)

	// withdrawalTranscriptRe detects explicit user cancellation/withdrawal in a
	// verified text turn so withdrawal (#12459) is never converted into an
	// ambiguity clarification fallback (#12460).
	withdrawalTranscriptRe = regexp.MustCompile(`\b(?:never\s*mind|cancel|forget it|stop|scratch that|don't send|do not send|abort|withdraw)\b`)
)

// IsAllowedDirectClarification reports whether a no-tool DirectReply is a
// bounded whole-question routing clarification grounded in known directory
// choices (or a bounded standalone routing question).
//
// Any multi-sentence input, internal '?', action/send/delivery claim,
// unpaired (agent, project) choice, or invented target is rejected.
func IsAllowedDirectClarification(text string, directory []DirectoryAgent) bool {
	return IsAllowedClarification(text, directory, nil)
}

// IsAllowedClarification is the shared provider-neutral structural
// whole-question allowlist used by both no-tool DirectReply gating
// (candidates == nil) and ToolOutcomeAmbiguous receipts (candidates != nil,
// requiring all candidates to be covered).
func IsAllowedClarification(text string, directory []DirectoryAgent, candidates []RecipientCandidate) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxClarificationRunes {
		return false
	}
	if !strings.HasSuffix(trimmed, "?") {
		return false
	}

	// Single-question structural gate: reject any internal sentence or clause
	// delimiter (including em/en dashes) that could smuggle a claim before or
	// after a question.
	body := trimmed[:len(trimmed)-1]
	if strings.ContainsAny(body, "?.!;\r\n—–") {
		return false
	}
	norm := normalizeQuestionBody(body)
	if norm == "" {
		return false
	}

	// Hard block on action, send, or delivery claims.
	if clarificationActionClaimRe.MatchString(norm) {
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

	// Form D: provider-neutral grounded complete-alternative paraphrase form
	// enforcing (agent, project) pairing and rejecting invented targets.
	entries := buildAuthEntries(directory, candidates)
	if len(entries) >= 2 && matchesGroundedParaphrase(norm, entries, requireCandidates) {
		return true
	}

	return false
}

func normalizeQuestionBody(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("’", "'", "‘", "'").Replace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

type authEntry struct {
	agentID     string
	agentFold   string
	project     string
	projectFold string
	display     string
	displayFold string
	role        string
	roleFold    string
}

func buildAuthEntries(directory []DirectoryAgent, candidates []RecipientCandidate) []authEntry {
	dirRoles := make(map[string]string, len(directory))
	for _, a := range directory {
		key := strings.ToLower(strings.TrimSpace(a.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(a.Project))
		if r := strings.ToLower(strings.TrimSpace(a.Role)); r != "" {
			dirRoles[key] = r
		}
	}
	mk := func(id, proj, disp, role string) authEntry {
		id = strings.ToLower(strings.TrimSpace(id))
		proj = strings.ToLower(strings.TrimSpace(proj))
		disp = strings.ToLower(strings.TrimSpace(disp))
		role = strings.ToLower(strings.TrimSpace(role))
		return authEntry{
			agentID:     id,
			agentFold:   foldLabelSeparators(id),
			project:     proj,
			projectFold: foldLabelSeparators(proj),
			display:     disp,
			displayFold: foldLabelSeparators(disp),
			role:        role,
			roleFold:    foldLabelSeparators(role),
		}
	}
	if len(candidates) > 0 {
		out := make([]authEntry, 0, len(candidates))
		for _, c := range candidates {
			key := strings.ToLower(strings.TrimSpace(c.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(c.Project))
			out = append(out, mk(c.AgentID, c.Project, c.DisplayName, dirRoles[key]))
		}
		return out
	}
	out := make([]authEntry, 0, len(directory))
	for _, a := range directory {
		out = append(out, mk(a.AgentID, a.Project, a.DisplayName, a.Role))
	}
	return out
}

func cleanRef(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "the ")
	s = strings.TrimSpace(s)
	return s
}

func entryMatchesProject(e authEntry, raw string) bool {
	if e.project == "" {
		return false
	}
	p := cleanRef(raw)
	p = strings.TrimPrefix(p, "project ")
	p = strings.TrimSuffix(p, " project")
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	pf := foldLabelSeparators(p)
	return p == e.project || pf == e.projectFold
}

func entryMatchesAgent(e authEntry, raw string) bool {
	a := cleanRef(raw)
	if a == "" {
		return false
	}
	aNoAgent := strings.TrimSpace(strings.TrimSuffix(a, " agent"))
	af := foldLabelSeparators(a)
	afNoAgent := foldLabelSeparators(aNoAgent)

	match := func(val, valFold string) bool {
		if val == "" {
			return false
		}
		return a == val || af == valFold || (aNoAgent != "" && (aNoAgent == val || afNoAgent == valFold))
	}
	return match(e.agentID, e.agentFold) || match(e.display, e.displayFold) || match(e.role, e.roleFold)
}

func parsePairedAlternative(item string) (agentRef, projRef string, ok bool) {
	// Check parenthesized project: "reporter (alpha)"
	if openIdx := strings.LastIndex(item, "("); openIdx > 0 && strings.HasSuffix(item, ")") {
		left := strings.TrimSpace(item[:openIdx])
		right := strings.TrimSpace(item[openIdx+1 : len(item)-1])
		if left != "" && right != "" {
			return left, right, true
		}
	}
	for _, sep := range []string{" in project ", " in the ", " in ", " from project ", " from the ", " from ", " on project ", " on "} {
		if idx := strings.Index(item, sep); idx > 0 {
			left := strings.TrimSpace(item[:idx])
			right := strings.TrimSpace(item[idx+len(sep):])
			if left != "" && right != "" {
				return left, right, true
			}
		}
	}
	return "", "", false
}

// extractParaphrasePrefix splits an approved question stem from the choice list
// and returns any shared agent/role noun named in the stem (for example
// "reporter" from "which reporter should i ask, alpha or beta").
func extractParaphrasePrefix(norm string) (choicePart string, sharedNoun string, ok bool) {
	// Fixed stems with no embedded agent noun.
	fixedStems := []string{
		"would you like me to send that to",
		"would you like me to send this to",
		"would you like me to send it to",
		"would you like me to reach out to",
		"would you like me to message",
		"would you like me to contact",
		"would you like me to notify",
		"would you like me to ask",
		"would you like me to tell",
		"do you want me to send that to",
		"do you want me to send this to",
		"do you want me to send it to",
		"do you want me to reach out to",
		"do you want me to message",
		"do you want me to contact",
		"do you want me to notify",
		"do you want me to ask",
		"do you want me to tell",
		"should i send that to",
		"should i send this to",
		"should i send it to",
		"should i reach out to",
		"should i message",
		"should i contact",
		"should i notify",
		"should i ask",
		"should i tell",
		"which project should i send that to",
		"which project should i send it to",
		"which project should i message",
		"which project should i contact",
		"which project should i ask",
		"which project did you mean",
		"which project do you mean",
		"which project",
		"which agent should i send that to",
		"which agent should i send it to",
		"which agent should i message",
		"which agent should i contact",
		"which agent should i ask",
		"which agent did you mean",
		"which agent do you mean",
		"which agent",
		"which one should i send that to",
		"which one should i send it to",
		"which one should i message",
		"which one should i contact",
		"which one should i ask",
		"which one did you mean",
		"which one do you mean",
		"which one",
		"who should i send that to",
		"who should i send it to",
		"who should i message",
		"who should i contact",
		"who should i ask",
		"who did you mean",
		"who do you mean",
		"would you like",
		"do you want",
		"did you mean",
		"do you mean",
	}
	for _, stem := range fixedStems {
		if rest, matched := trimParaphraseSep(norm, stem); matched {
			return rest, "", true
		}
	}

	// Dynamic "which <noun> [should i ...|did you mean|do you mean|...]" stem.
	if strings.HasPrefix(norm, "which ") {
		afterWhich := strings.TrimSpace(norm[len("which "):])
		verbMarkers := []string{
			" should i send that to",
			" should i send this to",
			" should i send it to",
			" should i reach out to",
			" should i message",
			" should i contact",
			" should i notify",
			" should i ask",
			" should i tell",
			" would you like me to message",
			" would you like me to contact",
			" would you like me to ask",
			" would you like me to send it to",
			" would you like me to send that to",
			" do you want me to message",
			" do you want me to contact",
			" do you want me to ask",
			" do you want me to send it to",
			" do you want me to send that to",
			" did you mean",
			" do you mean",
		}
		for _, vm := range verbMarkers {
			if idx := strings.Index(afterWhich, vm); idx > 0 {
				noun := strings.TrimSpace(afterWhich[:idx])
				afterVerb := afterWhich[idx+len(vm):]
				if rest, matched := trimLeadingSep(afterVerb); matched && noun != "" && len(strings.Fields(noun)) <= 3 {
					if noun == "project" || noun == "agent" || noun == "one" {
						return rest, "", true
					}
					return rest, noun, true
				}
			}
		}
		// "which <noun>: A or B" or "which <noun>, A or B"
		for _, sep := range []string{":", ","} {
			if idx := strings.Index(afterWhich, sep); idx > 0 {
				noun := strings.TrimSpace(afterWhich[:idx])
				rest := strings.TrimSpace(afterWhich[idx+1:])
				if noun != "" && rest != "" && len(strings.Fields(noun)) <= 3 {
					if noun == "project" || noun == "agent" || noun == "one" {
						return rest, "", true
					}
					return rest, noun, true
				}
			}
		}
	}

	return norm, "", false
}

func trimParaphraseSep(norm, stem string) (string, bool) {
	if !strings.HasPrefix(norm, stem) {
		return "", false
	}
	return trimLeadingSep(norm[len(stem):])
}

func trimLeadingSep(rest string) (string, bool) {
	if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, ",") {
		rest = strings.TrimSpace(rest[1:])
		return rest, rest != ""
	}
	if strings.HasPrefix(rest, " ") {
		rest = strings.TrimSpace(rest)
		return rest, rest != ""
	}
	return "", false
}

func splitDisjunctiveItems(s string) ([]string, bool) {
	idx := strings.LastIndex(s, " or ")
	if idx <= 0 || idx+4 >= len(s) {
		return nil, false
	}
	left := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[:idx]), ","))
	last := strings.TrimSpace(s[idx+4:])
	if left == "" || last == "" {
		return nil, false
	}
	parts := strings.Split(left, ",")
	items := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, false
		}
		items = append(items, p)
	}
	items = append(items, last)
	if len(items) < 2 {
		return nil, false
	}
	return items, true
}

func matchesGroundedParaphrase(norm string, entries []authEntry, requireAllEntries bool) bool {
	choicePart, sharedNoun, _ := extractParaphrasePrefix(norm)
	if sharedNoun != "" && !anyEntryMatchesAgent(entries, sharedNoun) {
		return false
	}
	items, ok := splitDisjunctiveItems(choicePart)
	if !ok {
		return false
	}

	// Trailing shared noun form: "the alpha or beta reporter" -> sharedNoun="reporter", items=["alpha", "beta"].
	if sharedNoun == "" {
		if peeledItems, peeledNoun, ok := peelTrailingSharedNoun(items, entries); ok {
			items = peeledItems
			sharedNoun = peeledNoun
		}
	}

	// Leading paired item with trailing project-only items:
	// "the reporter in alpha or beta" -> item 0 is (reporter, alpha), item 1 inherits sharedNoun="reporter".
	if sharedNoun == "" {
		if a0, p0, paired := parsePairedAlternative(items[0]); paired && a0 != "" && p0 != "" {
			allRestPureProjects := true
			for _, it := range items[1:] {
				if _, _, p := parsePairedAlternative(it); p {
					allRestPureProjects = false
					break
				}
				if !anyEntryMatchesProject(entries, it) || anyEntryMatchesAgent(entries, it) {
					allRestPureProjects = false
					break
				}
			}
			if allRestPureProjects {
				sharedNoun = a0
			}
		}
	}

	matchedEntryIdx := make(map[int]bool)
	distinctItems := make(map[string]bool)

	for _, rawItem := range items {
		item := strings.TrimSpace(rawItem)
		if item == "" {
			return false
		}
		var itemMatches []int
		if agentRef, projRef, paired := parsePairedAlternative(item); paired {
			// Paired (agent, project) alternative: MUST match an entry with BOTH
			// (and match sharedNoun when the question stem named one).
			for i, e := range entries {
				if entryMatchesAgent(e, agentRef) && entryMatchesProject(e, projRef) && (sharedNoun == "" || entryMatchesAgent(e, sharedNoun)) {
					itemMatches = append(itemMatches, i)
				}
			}
		} else if sharedNoun != "" {
			// Shared agent/role noun with project-only alternative (or explicit agent ID).
			for i, e := range entries {
				if entryMatchesAgent(e, sharedNoun) && entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				} else if entryMatchesAgent(e, item) && !entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				}
			}
		} else {
			// Pure project or agent-only alternative.
			for i, e := range entries {
				if entryMatchesAgent(e, item) || entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				}
			}
		}

		if len(itemMatches) == 0 {
			return false
		}
		normKey := foldLabelSeparators(cleanRef(item))
		if distinctItems[normKey] {
			return false
		}
		distinctItems[normKey] = true
		for _, idx := range itemMatches {
			matchedEntryIdx[idx] = true
		}
	}

	if len(distinctItems) < 2 || len(matchedEntryIdx) < 2 {
		return false
	}
	if requireAllEntries && len(matchedEntryIdx) < len(entries) {
		return false
	}
	return true
}

func peelTrailingSharedNoun(items []string, entries []authEntry) ([]string, string, bool) {
	if len(items) < 2 {
		return nil, "", false
	}
	// Earlier items must all be pure projects.
	for _, it := range items[:len(items)-1] {
		if !anyEntryMatchesProject(entries, it) {
			return nil, "", false
		}
	}
	lastTokens := strings.Fields(cleanRef(items[len(items)-1]))
	if len(lastTokens) < 2 {
		return nil, "", false
	}
	// Try splitting last item into "<project> <noun>" (project prefix of 1..len-1 tokens).
	for split := 1; split < len(lastTokens); split++ {
		projPart := strings.Join(lastTokens[:split], " ")
		nounPart := strings.Join(lastTokens[split:], " ")
		if anyEntryMatchesProject(entries, projPart) && anyEntryMatchesAgent(entries, nounPart) {
			out := make([]string, len(items))
			copy(out, items[:len(items)-1])
			out[len(items)-1] = projPart
			return out, nounPart, true
		}
	}
	return nil, "", false
}

func anyEntryMatchesProject(entries []authEntry, raw string) bool {
	for _, e := range entries {
		if entryMatchesProject(e, raw) {
			return true
		}
	}
	return false
}

func anyEntryMatchesAgent(entries []authEntry, raw string) bool {
	for _, e := range entries {
		if entryMatchesAgent(e, raw) {
			return true
		}
	}
	return false
}

// AmbiguousTranscriptFallback returns a deterministic, speakable clarification
// question ONLY for verified text turns (non-empty transcript) that explicitly
// target multiple authorized agents in directory without expressing a
// withdrawal/cancellation. Audio-only turns must pass empty transcript and
// always fail closed to "" (quiet NoDispatchOutcomeText).
func AmbiguousTranscriptFallback(transcript string, directory []DirectoryAgent) string {
	trimmed := strings.TrimSpace(transcript)
	if trimmed == "" || len(directory) < 2 {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if withdrawalTranscriptRe.MatchString(lower) {
		return ""
	}
	padded := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(lower), " ")), " ") + " "

	var matched []RecipientCandidate
	seen := make(map[string]bool)
	for _, a := range directory {
		if !a.Allowed {
			continue
		}
		// If the transcript already names this agent's project, it is not
		// project-ambiguous on that token alone.
		hit := false
		for _, label := range []string{a.DisplayName, a.Role, a.AgentID} {
			tok := strings.Join(labelTokens(label), " ")
			if tok != "" && strings.Contains(padded, " "+tok+" ") {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		key := a.AgentID + "\x00" + a.Project
		if seen[key] {
			continue
		}
		seen[key] = true
		matched = append(matched, RecipientCandidate{
			AgentID:     a.AgentID,
			Project:     a.Project,
			DisplayName: a.DisplayName,
		})
	}
	if len(matched) < 2 {
		return ""
	}
	// If the transcript already specifies exactly one matched candidate's project, do not emit fallback.
	projHits := 0
	for _, c := range matched {
		p := strings.Join(labelTokens(c.Project), " ")
		if p != "" && strings.Contains(padded, " "+p+" ") {
			projHits++
		}
	}
	if projHits == 1 {
		return ""
	}
	return CanonicalReceiptText(ToolResultMessage{
		Outcome:    ToolOutcomeAmbiguous,
		Candidates: matched,
	})
}

func buildClarificationVocab(directory []DirectoryAgent, candidates []RecipientCandidate) (agentChoices []string, projectChoices []string, roleWords map[string]bool) {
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

func candidateIDs(candidates []RecipientCandidate) []string {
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

	items, ok := splitDisjunctiveItems(s)
	if !ok {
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
// derived strictly from the Hub receipt.
func EnforceReceiptInvariant(receipt ToolResultMessage, providerText string) (text string, overridden bool) {
	text, reason := EnforceReceiptInvariantReason(receipt, providerText)
	return text, reason != ""
}

// EnforceReceiptInvariantReason behaves like EnforceReceiptInvariant but
// reports a closed, content-free InvariantReason instead of a boolean. The
// reason is empty when providerText is accepted.
func EnforceReceiptInvariantReason(receipt ToolResultMessage, providerText string) (text string, reason InvariantReason) {
	return EnforceReceiptInvariantWithDirectory(receipt, providerText, nil)
}

// EnforceReceiptInvariantWithDirectory validates providerText against receipt
// using the session's authorized directory for destination-conflict checks.
func EnforceReceiptInvariantWithDirectory(receipt ToolResultMessage, providerText string, directory []DirectoryAgent) (string, InvariantReason) {
	trimmed := strings.TrimSpace(providerText)
	canonical := CanonicalReceiptText(receipt)
	if trimmed == "" {
		return canonical, InvariantReasonEmptyTranscript
	}

	switch receipt.Outcome {
	case ToolOutcomeAccepted:
		if reason := acceptedConflictReason(receipt, trimmed, directory); reason != "" {
			return canonical, reason
		}
		return trimmed, ""

	case ToolOutcomeDenied:
		if matchesDeniedCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	case ToolOutcomeUnknown:
		if matchesUnknownCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	case ToolOutcomeAmbiguous:
		if matchesAmbiguousCanonical(receipt, trimmed, directory) {
			return trimmed, ""
		}
		return canonical, InvariantReasonNonCanonicalText

	default:
		return canonical, InvariantReasonUnsupportedOutcome
	}
}

// foldLabelSeparators maps label separators to spaces so spoken labels
// ("voice mode pm") compare equal to their written form ("voice-mode-pm").
func foldLabelSeparators(s string) string {
	s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
	return multiSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
}

func normalizeSentence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".!")
	s = strings.TrimSpace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

func matchesDeniedCanonical(receipt ToolResultMessage, providerText string) bool {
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

func matchesUnknownCanonical(receipt ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that request"
	}
	allowed := []string{
		fmt.Sprintf("delivery status for %s is unconfirmed. it may or may not have been sent", target),
		fmt.Sprintf("delivery status for %s is unconfirmed", target),
		fmt.Sprintf("delivery status for %s is unknown", target),
		"delivery unconfirmed. it may or may not have been sent",
		"delivery unconfirmed",
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesAmbiguousCanonical(receipt ToolResultMessage, providerText string, directory []DirectoryAgent) bool {
	if len(receipt.Candidates) < 2 {
		return false
	}
	return IsAllowedClarification(providerText, directory, receipt.Candidates)
}

func isOpaqueLabel(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return true
	}
	if opaqueUUIDRe.MatchString(lower) || opaqueHexRe.MatchString(lower) {
		return true
	}
	return false
}

func speakableCandidateLabel(c RecipientCandidate) string {
	if disp := strings.TrimSpace(c.DisplayName); disp != "" && !isOpaqueLabel(disp) {
		return disp
	}
	if id := strings.TrimSpace(c.AgentID); id != "" && !isOpaqueLabel(id) {
		return id
	}
	return ""
}

// CanonicalReceiptText returns the deterministic, speakable fallback text for
// receipt. For ambiguous outcomes with indistinguishable or opaque labels
// across distinct projects, it asks for the project without reading opaque IDs.
func CanonicalReceiptText(receipt ToolResultMessage) string {
	switch receipt.Outcome {
	case ToolOutcomeAccepted:
		if receipt.Project != "" {
			return fmt.Sprintf("Sent to %s in project %s.", receipt.Recipient, receipt.Project)
		}
		return fmt.Sprintf("Sent to %s.", receipt.Recipient)

	case ToolOutcomeAmbiguous:
		return canonicalAmbiguousText(receipt.Candidates)

	case ToolOutcomeDenied:
		target := receipt.Recipient
		if target == "" {
			target = "that agent"
		}
		if receipt.Reason != "" {
			return fmt.Sprintf("Cannot send to %s: %s.", target, receipt.Reason)
		}
		return fmt.Sprintf("Cannot send to %s: permission denied.", target)

	case ToolOutcomeUnknown:
		target := receipt.Recipient
		if target == "" {
			target = "that request"
		}
		return fmt.Sprintf("Delivery status for %s is unconfirmed. It may or may not have been sent.", target)

	default:
		return "Unable to confirm delivery status with the hub."
	}
}

func canonicalAmbiguousText(candidates []RecipientCandidate) string {
	if len(candidates) >= 2 {
		// Check whether all candidates have distinct speakable projects.
		projSet := make(map[string]bool, len(candidates))
		projects := make([]string, 0, len(candidates))
		allDistinctProjects := true
		for _, c := range candidates {
			p := strings.TrimSpace(c.Project)
			if p == "" || isOpaqueLabel(p) || projSet[strings.ToLower(p)] {
				allDistinctProjects = false
				break
			}
			projSet[strings.ToLower(p)] = true
			projects = append(projects, p)
		}

		if allDistinctProjects {
			// Check for shared DisplayName (e.g., "Reporter" in alpha & beta).
			sharedDisp := strings.TrimSpace(candidates[0].DisplayName)
			allSameDisp := sharedDisp != "" && !isOpaqueLabel(sharedDisp)
			anyOpaque := false
			for _, c := range candidates {
				if !strings.EqualFold(strings.TrimSpace(c.DisplayName), sharedDisp) {
					allSameDisp = false
				}
				if speakableCandidateLabel(c) == "" {
					anyOpaque = true
				}
			}
			if allSameDisp {
				return fmt.Sprintf("Which %s did you mean: %s?", sharedDisp, strings.Join(projects, " or "))
			}
			if anyOpaque {
				return fmt.Sprintf("Which project did you mean: %s?", strings.Join(projects, " or "))
			}
		}
	}

	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		label := speakableCandidateLabel(c)
		if label == "" {
			label = "agent"
		}
		if c.Project != "" && !isOpaqueLabel(c.Project) {
			names = append(names, fmt.Sprintf("%s (%s)", label, c.Project))
		} else {
			names = append(names, label)
		}
	}
	return fmt.Sprintf("Which agent should I contact: %s?", strings.Join(names, " or "))
}

// IsCueRequest reports whether refID/text represents a local non-verbal cue
// that should be rendered deterministically without an upstream call.
func IsCueRequest(refID, text string) bool {
	if strings.EqualFold(strings.TrimSpace(text), "cue") {
		return true
	}
	for _, prefix := range []string{"arrival_cue_", "queued_cue_", "return_catchup_cue", "waiting_cue_"} {
		if strings.HasPrefix(refID, prefix) {
			return true
		}
	}
	return false
}

// GenerateWaitingCuePCM produces a short, deterministic, non-verbal PCM16
// waiting/arrival cue frame for the requested AudioFormat (440 Hz soft chime
// with linear fade-in/fade-out). Zero verbal claims, zero network calls.
func GenerateWaitingCuePCM(format AudioFormat) []byte {
	if err := format.Validate(); err != nil {
		format = DefaultAudioFormat()
	}
	samples := format.SamplesPerFrame()
	if samples <= 0 {
		samples = DefaultAudioFormat().SamplesPerFrame()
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

// FramePCM16 slices raw PCM16 bytes into exact format.BytesPerFrame() frames,
// zero-padding the final frame if partial and clamping each frame within
// MaxAudioFramePayloadBytes. Fails closed with ErrSpeechUnavailable when raw
// is empty rather than fabricating synthetic counter frames.
func FramePCM16(raw []byte, format AudioFormat) ([][]byte, error) {
	if len(raw) == 0 {
		return nil, ErrSpeechUnavailable
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("voice provider: invalid audio format: %w", err)
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 || frameBytes > MaxAudioFramePayloadBytes {
		return nil, fmt.Errorf("voice provider: unsupported frame byte size %d", frameBytes)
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
