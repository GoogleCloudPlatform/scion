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

package ground

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaterialFact represents a single subject-paired material claim extracted from
// an intended message span or proposed body.
type MaterialFact struct {
	Subject    string
	Polarity   string
	Outcome    string
	Amount     string
	Time       string
	Identifier string
}

// Decide evaluates a proposed send against sealed user-input evidence and
// read-only directory resolution. It is pure, deterministic, and fails closed.
func Decide(in Input) Verdict {
	switch in.Origin {
	case OriginUIGesture:
		return decideNonSpeech(in, ReasonUIGesture)
	case OriginDraftConfirmed:
		return decideNonSpeech(in, ReasonDraftConfirmed)
	case OriginSpeech:
		return decideSpeech(in)
	default:
		return Verdict{Kind: VerdictQuiet, Reason: ReasonUnknownOrigin}
	}
}

func decideNonSpeech(in Input, okReason Reason) Verdict {
	switch in.Resolved.Status {
	case ResolutionAmbiguous:
		return Verdict{
			Kind:       VerdictAskRecipient,
			Reason:     ReasonRecipientAmbiguous,
			Candidates: slices.Clone(in.Resolved.Candidates),
		}
	case ResolutionDenied, ResolutionNone:
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientDenied}
	case ResolutionResolved:
		if strings.TrimSpace(in.Call.Body) == "" {
			return Verdict{Kind: VerdictAskBody, Reason: ReasonEmptyBody}
		}
		return Verdict{Kind: VerdictSend, Reason: okReason}
	default:
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientDenied}
	}
}

// interrogativeBodyWords open a clause that reads as a question rather than a
// message to deliver; a terminal "?" never turns such a body into a draft.
var interrogativeBodyWords = map[string]bool{
	"who": true, "what": true, "when": true, "where": true, "why": true,
	"how": true, "which": true, "is": true, "are": true, "was": true,
	"were": true, "do": true, "does": true, "did": true, "can": true,
	"could": true, "will": true, "would": true, "should": true,
	"has": true, "have": true, "had": true,
}

// decideTerminalQuestion handles evidence that ends in "?". The question mark
// is evidence of neither intent nor its absence: the utterance is re-decided
// with the mark removed through the same closed grammar, polite-prefix
// accounting, recipient grounding and verbatim body checks as an unpunctuated
// request, and only an outcome of Draft is accepted. Every other outcome (and
// any interrogative body) collapses to the no-intent verdict a question has
// always produced, so a "?" can never add a prompt, a draft or a send.
func decideTerminalQuestion(in Input) Verdict {
	noIntent := quietOrNotice(in.DeliberateCommit, ReasonNoIntent)

	text := strings.TrimRight(in.Evidence.Text, " \t\r\n")
	text = strings.TrimRight(strings.TrimSuffix(text, "?"), " \t\r\n")
	if strings.Contains(text, "?") {
		return noIntent
	}

	ev := *in.Evidence
	ev.Text = text
	stripped := in
	stripped.Evidence = &ev
	v := decideSpeech(stripped)
	if v.Kind != VerdictDraft {
		return noIntent
	}
	if v.DraftBodyStart < 0 || v.DraftBodyEnd > len(text) || v.DraftBodyStart >= v.DraftBodyEnd {
		return noIntent
	}
	body := tokenize(text[v.DraftBodyStart:v.DraftBodyEnd])
	if len(body) > 0 && interrogativeBodyWords[body[0]] {
		return noIntent
	}
	return v
}

func decideSpeech(in Input) Verdict {
	// Step 0: Evidence availability and sealing invariants (fail closed).
	if in.Evidence == nil {
		return quietOrNotice(in.DeliberateCommit, ReasonMissingEvidence)
	}
	if in.Evidence.Canceled {
		return Verdict{Kind: VerdictQuiet, Reason: ReasonCanceledEvidence}
	}
	if in.Evidence.Conflicting {
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonConflictingEvidence}
	}
	if !in.Evidence.Final {
		if in.Evidence.PartialOnly {
			// Partial transcript at deadline never authorizes a send and never
			// populates a named draft; ask open clarification with zero names.
			return Verdict{Kind: VerdictAskRecipient, Reason: ReasonPartialEvidence}
		}
		return quietOrNotice(in.DeliberateCommit, ReasonMissingEvidence)
	}

	if len(in.Evidence.Text) > MaxEvidenceBytes || len(in.Call.Body) > MaxEvidenceBytes {
		return Verdict{Kind: VerdictAskBody, Reason: ReasonInputTooLong}
	}

	if !utf8.ValidString(in.Evidence.Text) || strings.ContainsRune(in.Evidence.Text, utf8.RuneError) {
		return quietOrNotice(in.DeliberateCommit, ReasonNoIntent)
	}

	raw := strings.TrimSpace(in.Evidence.Text)
	if raw == "" {
		return quietOrNotice(in.DeliberateCommit, ReasonNoIntent)
	}

	// Terminal "?" utterances are questions unless they are a complete,
	// verified send request that speech-to-text punctuated with a rising tone.
	if strings.HasSuffix(raw, "?") {
		return decideTerminalQuestion(in)
	}

	// Step 1: Withdrawal and send-intent detection (takes precedence over any
	// ambiguous-directory suggestions).
	if IsWithdrawal(raw) {
		return Verdict{Kind: VerdictQuiet, Reason: ReasonWithdrawn}
	}

	unquoted, quotedSpans := splitQuotedSpans(raw)
	unquotedActive, reportedSpans := splitReportedSpeech(unquoted)
	allQuoted := append(quotedSpans, reportedSpans...)

	intent, ok := parseSendIntent(unquotedActive)
	if !ok {
		if len(allQuoted) > 0 || hasExampleOrHypotheticalMarker(tokenize(unquoted)) {
			return Verdict{Kind: VerdictQuiet, Reason: ReasonQuotedOrExample}
		}
		return quietOrNotice(in.DeliberateCommit, ReasonNoIntent)
	}

	// Whole-utterance prefix accounting: any negated, modal, or interrogative
	// prefix before the send verb means there is no active send intent (takes
	// precedence over ambiguous-directory suggestions).
	prefixStatus := classifyPrefix(intent.prefixTokens, in.Resolved)
	if prefixStatus == prefixNonIntent {
		return quietOrNotice(in.DeliberateCommit, ReasonNoIntent)
	}

	// Step 2: Recipient grounding against the unquoted addressing clause.
	switch in.Resolved.Status {
	case ResolutionAmbiguous:
		// Only surface candidates when at least one candidate name is grounded
		// in the unquoted addressing span; never surface model-only guesses.
		if anyCandidateGrounded(intent.addressTokens, in.Resolved.Candidates) {
			return Verdict{
				Kind:       VerdictAskRecipient,
				Reason:     ReasonRecipientAmbiguous,
				Candidates: slices.Clone(in.Resolved.Candidates),
			}
		}
		if anyCandidateInQuoted(allQuoted, in.Resolved.Candidates) {
			return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientInQuote}
		}
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientNotGrounded}

	case ResolutionDenied, ResolutionNone:
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientDenied}

	case ResolutionResolved:
		// Proceed to recipient grounding below.
	default:
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientDenied}
	}

	// Step 2 & 3: Strict closed-grammar parse + recipient grounding + verbatim
	// body verification.
	if !utf8.ValidString(in.Call.Body) || strings.ContainsRune(in.Call.Body, utf8.RuneError) {
		return Verdict{Kind: VerdictAskBody, Reason: ReasonMaterialMismatch}
	}
	body := strings.TrimSpace(in.Call.Body)
	if body == "" {
		return Verdict{Kind: VerdictAskBody, Reason: ReasonEmptyBody}
	}

	parsed, fail := parseClosedGrammar(in.Evidence.Text, in.Resolved, in.Call.ProjectHint, in.Directory)
	switch fail {
	case grammarOK:
		// Continue to defense-in-depth collision check and body comparison.
	case grammarFailNonIntent:
		return quietOrNotice(in.DeliberateCommit, ReasonNoIntent)
	case grammarFailMaterialPrefix, grammarFailMultiSentence, grammarFailTrailingText, grammarFailEmptyBody:
		return Verdict{Kind: VerdictAskBody, Reason: ReasonMaterialMismatch}
	case grammarFailRecipientMismatch, grammarFailMultiRecipient:
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientMismatch}
	case grammarFailRecipientNotGrounded:
		if otherDirectoryAgentNamed(intent.addressTokens, in.Directory, in.Resolved.AgentID) {
			return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientMismatch}
		}
		if resolvedInQuoted(allQuoted, in.Resolved) {
			return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientInQuote}
		}
		return Verdict{Kind: VerdictAskRecipient, Reason: ReasonRecipientNotGrounded}
	}

	// Defense in depth: if no project was spoken in the addressing clause,
	// check whether another Allowed directory entry shares the same spoken name.
	if !parsed.projectMatched {
		if colliding := collidingDirectoryCandidates(in.Directory, in.Resolved); len(colliding) >= 2 {
			return Verdict{
				Kind:       VerdictAskRecipient,
				Reason:     ReasonRecipientAmbiguous,
				Candidates: colliding,
			}
		}
	}

	// DraftBody is always the complete extracted body span from Evidence.Text.
	// Correction/self-repair markers never silently slice or discard leading
	// speech; if Call.Body drops leading material, the comparison below rejects
	// it with AskBody.
	draftStart, draftEnd := parsed.bodyStart, parsed.bodyEnd
	draftBody := in.Evidence.Text[draftStart:draftEnd]

	spanFacts, spanConfident := ExtractFacts(draftBody)
	bodyFacts, bodyConfident := ExtractFacts(body)

	if !spanConfident || !bodyConfident {
		return Verdict{Kind: VerdictAskBody, Reason: ReasonMaterialUncertain}
	}

	if !FactsMatchBidirectional(spanFacts, bodyFacts) {
		return Verdict{Kind: VerdictAskBody, Reason: ReasonMaterialMismatch}
	}

	mkDraft := func(reason Reason) Verdict {
		return Verdict{
			Kind:           VerdictDraft,
			Reason:         reason,
			DraftBody:      draftBody,
			DraftBodyStart: draftStart,
			DraftBodyEnd:   draftEnd,
		}
	}

	hasCorrection := hasCorrectionMarker(tokenize(unquotedActive))

	// Strict verbatim equality is required for ReasonVerbatimMatch. Non-strict
	// surface equivalences (number words, thousands grouping, contractions,
	// closed-set am/pm, sentence-initial Title-Case) may only produce
	// Draft/wording_uncertain — and DraftBody always remains the exact
	// byte-for-byte slice of Evidence.Text.
	exactVerbatim := strictVerbatimEqual(draftBody, body)
	if !exactVerbatim {
		if !nearVerbatimEquivalent(stripHedgePhrases(draftBody), body) {
			return Verdict{Kind: VerdictAskBody, Reason: ReasonMaterialMismatch}
		}
		if hasCorrection {
			return mkDraft(ReasonSelfCorrection)
		}
		return mkDraft(ReasonWordingUncertain)
	}

	// Step 4: Wording certainty, embedded send-verb, and match kind.
	if hasCorrection {
		return mkDraft(ReasonSelfCorrection)
	}
	if parsed.hasEmbeddedSendVerb || hasHedgeMarker(tokenize(unquotedActive)) {
		return mkDraft(ReasonWordingUncertain)
	}
	if in.Resolved.MatchKind == MatchSubstring {
		return mkDraft(ReasonSubstringMatchOnly)
	}

	// Speech auto-send is disabled: clear verbatim matches produce Draft with
	// ReasonVerbatimMatch so measurement harnesses and future policy decisions
	// can distinguish them without auto-dispatching.
	return mkDraft(ReasonVerbatimMatch)
}

func quietOrNotice(deliberate bool, reason Reason) Verdict {
	if deliberate {
		return Verdict{Kind: VerdictNoticeNothingSent, Reason: reason}
	}
	return Verdict{Kind: VerdictQuiet, Reason: reason}
}

// IsWithdrawal reports whether text contains an explicit user withdrawal or
// cancellation phrase. Used both during speech grounding and to cancel an
// active draft on speech withdrawal (fail-safe direction).
func IsWithdrawal(text string) bool {
	toks := tokenize(text)
	if len(toks) == 0 {
		return false
	}
	for _, phrase := range withdrawalPhrases {
		if _, ok := containsContiguous(toks, phrase); ok {
			return true
		}
	}
	return false
}

var withdrawalPhrases = [][]string{
	{"never", "mind"},
	{"nevermind"},
	{"dont", "send"},
	{"do", "not", "send"},
	{"dont", "message"},
	{"do", "not", "message"},
	{"cancel"},
	{"scratch", "that"},
	{"forget", "it"},
	{"forget", "that"},
	{"abort"},
	{"withdraw"},
	{"just", "kidding"},
	{"stop", "sending"},
}

var exampleOrHypotheticalPhrases = [][]string{
	{"for", "example"},
	{"for", "instance"},
	{"e", "g"},
	{"say", "something", "like"},
	{"something", "like"},
	{"what", "if"},
	{"imagine"},
	{"suppose"},
	{"if", "i", "said"},
	{"if", "we", "said"},
	{"if", "you", "said"},
	{"if", "someone", "said"},
	{"he", "said"},
	{"she", "said"},
	{"they", "said"},
	{"someone", "said"},
	{"you", "said"},
	{"he", "told", "me"},
	{"she", "told", "me"},
	{"they", "told", "me"},
}

func hasExampleOrHypotheticalMarker(toks []string) bool {
	for _, phrase := range exampleOrHypotheticalPhrases {
		if _, ok := containsContiguous(toks, phrase); ok {
			return true
		}
	}
	return false
}

// splitReportedSpeech splits unquoted text at the first example, hypothetical,
// or reported-speech marker. Everything before the marker remains active;
// everything from the marker onward is moved into reportedSpans so names inside
// it cannot ground a recipient.
// asciiLowerPreserveBytes lowercases only ASCII 'A'..'Z' in place, keeping all
// other bytes (including multi-byte UTF-8 sequences) identical so byte offsets
// in the returned string always match s 1-to-1.
func asciiLowerPreserveBytes(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func splitReportedSpeech(unquoted string) (active string, reported []string) {
	lower := asciiLowerPreserveBytes(unquoted)
	earliest := -1
	for _, phrase := range exampleOrHypotheticalPhrases {
		pat := strings.Join(phrase, " ")
		if idx := findWholePhraseIndex(lower, pat); idx >= 0 {
			if earliest < 0 || idx < earliest {
				earliest = idx
			}
		}
	}
	if earliest < 0 {
		return unquoted, nil
	}
	before := strings.TrimSpace(unquoted[:earliest])
	after := strings.TrimSpace(unquoted[earliest:])
	if after != "" {
		reported = append(reported, after)
	}
	return before, reported
}

func findWholePhraseIndex(lower, phrase string) int {
	offset := 0
	for {
		idx := strings.Index(lower[offset:], phrase)
		if idx < 0 {
			return -1
		}
		abs := offset + idx
		leftOK := true
		if abs > 0 {
			r, _ := utf8.DecodeLastRuneInString(lower[:abs])
			leftOK = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		end := abs + len(phrase)
		rightOK := true
		if end < len(lower) {
			r, _ := utf8.DecodeRuneInString(lower[end:])
			rightOK = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		if leftOK && rightOK {
			return abs
		}
		offset = abs + 1
	}
}

type parsedIntent struct {
	prefixTokens  []string // tokens before the send-intent verb (may hold "in <project>")
	verbTokens    []string // the matched send-intent construction
	addressTokens []string // tokens after the verb in the unquoted active span
	tailRecipient bool     // true for "send <msg> to <recipient>"
}

var multiWordIntentVerbs = [][]string{
	{"send", "a", "message", "to"},
	{"send", "message", "to"},
	{"send", "an", "update", "to"},
	{"send", "a", "note", "to"},
	{"send", "to"},
	{"reach", "out", "to"},
	{"follow", "up", "with"},
	{"check", "in", "with"},
	{"check", "with"},
	{"pass", "along", "to"},
	{"forward", "to"},
}

var singleWordIntentVerbs = map[string]bool{
	"tell":    true,
	"ask":     true,
	"message": true,
	"dm":      true,
	"ping":    true,
	"remind":  true,
	"notify":  true,
	"send":    true,
}

func isNegatedBefore(toks []string, idx int) bool {
	if idx <= 0 {
		return false
	}
	prev := toks[idx-1]
	if prev == "not" || prev == "never" || prev == "no" || negContractions[prev] {
		return true
	}
	if idx >= 2 && toks[idx-2] == "not" && (prev == "to" || prev == "even") {
		return true
	}
	return false
}

// parseSendIntent finds the outer (first non-negated) send-intent construction
// in the unquoted active text so nested verbs inside the message body (e.g.
// "Tell Build to ask Deploy to restart") never re-address the recipient.
func parseSendIntent(unquotedActive string) (parsedIntent, bool) {
	toks := tokenize(unquotedActive)
	if len(toks) == 0 {
		return parsedIntent{}, false
	}

	for i := 0; i < len(toks); i++ {
		if isNegatedBefore(toks, i) {
			continue
		}
		// Check "let <recipient> know" construction.
		if toks[i] == "let" {
			if knowRel := slices.Index(toks[i+1:], "know"); knowRel > 0 && knowRel <= 6 {
				return parsedIntent{
					prefixTokens:  toks[:i],
					verbTokens:    []string{"let"},
					addressTokens: toks[i+1:],
				}, true
			}
		}
		// Check multi-word intent verbs first.
		for _, mv := range multiWordIntentVerbs {
			if hasPrefixTokens(toks[i:], mv) {
				return parsedIntent{
					prefixTokens:  toks[:i],
					verbTokens:    mv,
					addressTokens: toks[i+len(mv):],
				}, true
			}
		}
		if singleWordIntentVerbs[toks[i]] {
			return parsedIntent{
				prefixTokens:  toks[:i],
				verbTokens:    []string{toks[i]},
				addressTokens: toks[i+1:],
				tailRecipient: toks[i] == "send",
			}, true
		}
	}

	return parsedIntent{}, false
}

type prefixKind int

const (
	prefixOK prefixKind = iota
	prefixNonIntent
	prefixMaterial
)

var allowedPolitePrefixes = [][]string{
	{"please"},
	{"hey"},
	{"hi"},
	{"ok"},
	{"okay"},
	{"can", "you"},
	{"could", "you"},
	{"would", "you"},
	{"please", "can", "you"},
	{"please", "could", "you"},
}

var nonIntentPrefixWords = map[string]bool{
	"not": true, "never": true, "no": true,
	"could": true, "might": true, "should": true, "would": true, "may": true,
	"was": true, "were": true, "going": true,
	"why": true, "did": true, "do": true, "does": true,
	"have": true, "has": true, "how": true, "who": true, "what": true, "where": true,
}

func classifyPrefix(prefix []string, resolved ResolvedTarget) prefixKind {
	if len(prefix) == 0 {
		return prefixOK
	}
	for _, allowed := range allowedPolitePrefixes {
		if slices.Equal(prefix, allowed) {
			return prefixOK
		}
	}
	// Allow a pure project-scoping prefix matching the resolved project
	// (e.g. "In Atlas, tell Build...").
	projVariants := projectNameVariants(resolved.ProjectName, resolved.ProjectID, "")
	if end, ok := consumeProjectPhrase(prefix, 0, projVariants); ok && end == len(prefix) {
		return prefixOK
	}
	for _, t := range prefix {
		if nonIntentPrefixWords[t] || negContractions[t] {
			return prefixNonIntent
		}
	}
	return prefixMaterial
}

func targetNameVariants(displayName, slug, agentID string) [][]string {
	var out [][]string
	seen := make(map[string]bool)
	for _, raw := range []string{displayName, slug, agentID} {
		toks := tokenize(raw)
		if len(toks) == 0 {
			continue
		}
		key := strings.Join(toks, " ")
		if !seen[key] {
			seen[key] = true
			out = append(out, toks)
		}
	}
	// Prefer longer (more specific) variants first.
	slices.SortFunc(out, func(a, b []string) int {
		return len(b) - len(a)
	})
	return out
}

func projectNameVariants(projectName, projectID, projectHint string) [][]string {
	var out [][]string
	seen := make(map[string]bool)
	for _, raw := range []string{projectName, projectID, projectHint} {
		toks := tokenize(raw)
		if len(toks) == 0 {
			continue
		}
		key := strings.Join(toks, " ")
		if !seen[key] {
			seen[key] = true
			out = append(out, toks)
		}
	}
	slices.SortFunc(out, func(a, b []string) int {
		return len(b) - len(a)
	})
	return out
}

func collidingDirectoryCandidates(directory []DirectoryEntry, resolved ResolvedTarget) []Candidate {
	resolvedNames := make(map[string]bool)
	for _, v := range targetNameVariants(resolved.DisplayName, resolved.Slug, "") {
		resolvedNames[strings.Join(v, " ")] = true
	}
	if len(resolvedNames) == 0 {
		return nil
	}
	seenIDs := make(map[string]bool)
	var out []Candidate
	for _, d := range directory {
		if !d.Allowed || seenIDs[d.AgentID] {
			continue
		}
		matched := false
		for _, v := range targetNameVariants(d.DisplayName, d.Slug, "") {
			if resolvedNames[strings.Join(v, " ")] {
				matched = true
				break
			}
		}
		if matched {
			seenIDs[d.AgentID] = true
			out = append(out, Candidate{
				AgentID:     d.AgentID,
				ProjectID:   d.ProjectID,
				ProjectName: d.ProjectName,
				DisplayName: d.DisplayName,
				Slug:        d.Slug,
			})
		}
	}
	return out
}

func consumeProjectPhrase(addr []string, pos int, projVariants [][]string) (int, bool) {
	if pos >= len(addr) {
		return pos, false
	}
	prep := addr[pos]
	if prep != "in" && prep != "on" && prep != "from" && prep != "at" {
		return pos, false
	}
	p := pos + 1
	if p < len(addr) && addr[p] == "the" {
		p++
	}
	if p < len(addr) && addr[p] == "project" {
		p++
	}
	for _, pv := range projVariants {
		if hasPrefixTokens(addr[p:], pv) {
			end := p + len(pv)
			if end < len(addr) && addr[end] == "project" {
				end++
			}
			return end, true
		}
	}
	return pos, false
}

func anyCandidateGrounded(addrTokens []string, candidates []Candidate) bool {
	skip := 0
	for skip < len(addrTokens) && (addrTokens[skip] == "the" || addrTokens[skip] == "agent" || addrTokens[skip] == "to") {
		skip++
	}
	for _, c := range candidates {
		for _, v := range targetNameVariants(c.DisplayName, c.Slug, c.AgentID) {
			if hasPrefixTokens(addrTokens[skip:], v) {
				return true
			}
		}
	}
	return false
}

func anyCandidateInQuoted(quoted []string, candidates []Candidate) bool {
	for _, q := range quoted {
		qtoks := tokenize(q)
		for _, c := range candidates {
			for _, v := range targetNameVariants(c.DisplayName, c.Slug, c.AgentID) {
				if _, ok := containsContiguous(qtoks, v); ok {
					return true
				}
			}
		}
	}
	return false
}

func resolvedInQuoted(quoted []string, resolved ResolvedTarget) bool {
	variants := targetNameVariants(resolved.DisplayName, resolved.Slug, resolved.AgentID)
	for _, q := range quoted {
		qtoks := tokenize(q)
		for _, v := range variants {
			if _, ok := containsContiguous(qtoks, v); ok {
				return true
			}
		}
	}
	return false
}

func otherDirectoryAgentNamed(addrTokens []string, directory []DirectoryEntry, resolvedAgentID string) bool {
	skip := 0
	for skip < len(addrTokens) && (addrTokens[skip] == "the" || addrTokens[skip] == "agent" || addrTokens[skip] == "to") {
		skip++
	}
	for _, d := range directory {
		if d.AgentID == resolvedAgentID {
			continue
		}
		for _, v := range targetNameVariants(d.DisplayName, d.Slug, d.AgentID) {
			if hasPrefixTokens(addrTokens[skip:], v) {
				return true
			}
		}
	}
	return false
}

var correctionPhrases = [][]string{
	{"no", "wait"},
	{"wait", "no"},
	{"actually"},
	{"i", "mean"},
	{"or", "rather"},
	{"correction"},
	{"sorry"},
	{"well"},
}

var hedgePhrases = [][]string{
	{"maybe"},
	{"perhaps"},
	{"i", "think"},
	{"i", "guess"},
	{"probably"},
	{"or", "something"},
	{"something", "like", "that"},
	{"kind", "of"},
	{"sort", "of"},
	{"not", "sure"},
}

func hasCorrectionMarker(toks []string) bool {
	for _, p := range correctionPhrases {
		if _, ok := containsContiguous(toks, p); ok {
			return true
		}
	}
	return false
}

func hasHedgeMarker(toks []string) bool {
	for _, p := range hedgePhrases {
		if _, ok := containsContiguous(toks, p); ok {
			return true
		}
	}
	return false
}

// --- Material Fact Extraction (bidirectional, relationship-preserving) ---

var polarityWords = map[string]string{
	"no": "no", "never": "never", "none": "none", "nothing": "nothing",
	"nobody": "nobody", "nor": "nor", "neither": "neither", "without": "without",
	"not": "not", "cannot": "not",
	"yes": "yes", "yeah": "yes", "yep": "yes",
}

var negContractions = map[string]bool{
	"dont": true, "doesnt": true, "didnt": true, "cant": true, "wont": true,
	"isnt": true, "arent": true, "wasnt": true, "werent": true, "couldnt": true,
	"wouldnt": true, "shouldnt": true, "hasnt": true, "havent": true,
	"hadnt": true, "mustnt": true, "neednt": true, "aint": true,
}

// outcomeWords mirrors pkg/voiceproto/speech/verify.go (#7746) plus common
// status/readiness predicates.
var outcomeWords = map[string]string{
	"pass": "pass", "passed": "pass", "passes": "pass", "passing": "pass",
	"fail": "fail", "failed": "fail", "fails": "fail", "failing": "fail",
	"failure": "fail", "failures": "fail",
	"succeed": "success", "succeeded": "success", "succeeds": "success",
	"success": "success", "successful": "success", "successfully": "success",
	"error": "error", "errors": "error", "errored": "error",
	"accept": "accept", "accepted": "accept", "accepts": "accept",
	"deny": "deny", "denied": "deny", "denies": "deny",
	"reject": "reject", "rejected": "reject", "rejects": "reject",
	"decline": "decline", "declined": "decline", "declines": "decline",
	"sent": "sent", "unsent": "unsent",
	"complete": "complete", "completed": "complete", "completes": "complete",
	"incomplete": "incomplete",
	"online":     "online", "offline": "offline",
	"up": "up", "down": "down",
	"ready": "ready", "unready": "unready",
	"blocked": "blocked", "unblocked": "unblocked",
	"green": "green", "red": "red",
	"broken": "broken", "fixed": "fixed",
	"merged": "merged", "reverted": "reverted",
	"approved": "approved",
	"open":     "open", "opened": "open", "closed": "closed",
	"enabled": "enabled", "disabled": "disabled",
	"healthy": "healthy", "unhealthy": "unhealthy",
}

var unitNormalize = map[string]string{
	"second": "second", "seconds": "second", "sec": "second", "secs": "second",
	"minute": "minute", "minutes": "minute", "min": "minute", "mins": "minute",
	"hour": "hour", "hours": "hour", "hr": "hour", "hrs": "hour",
	"day": "day", "days": "day",
	"week": "week", "weeks": "week",
	"month": "month", "months": "month",
	"percent": "percent", "pct": "percent",
	"dollar": "dollar", "dollars": "dollar", "usd": "dollar",
	"byte": "byte", "bytes": "byte", "kb": "kb", "mb": "mb", "gb": "gb",
	"ms": "ms", "millisecond": "ms", "milliseconds": "ms",
}

var subjectSingular = map[string]string{
	"tests":    "test",
	"builds":   "build",
	"deploys":  "deploy",
	"jobs":     "job",
	"checks":   "check",
	"services": "service",
	"servers":  "server",
	"nodes":    "node",
	"pods":     "pod",
	"tasks":    "task",
	"runs":     "run",
	"issues":   "issue",
	"prs":      "pr",
}

var dayPartWords = map[string]bool{
	"morning": true, "afternoon": true, "evening": true,
	"tonight": true, "today": true, "tomorrow": true, "yesterday": true,
	"noon": true, "midnight": true,
}

var temporalOrderWords = map[string]bool{
	"before": true, "after": true, "until": true,
}

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "has": true,
	"have": true, "had": true, "do": true, "does": true, "did": true,
	"will": true, "would": true, "should": true, "could": true, "can": true,
	"may": true, "might": true, "must": true, "shall": true,
	"it": true, "its": true, "this": true, "that": true, "these": true,
	"those": true, "i": true, "we": true, "you": true, "they": true,
	"he": true, "she": true, "my": true, "our": true, "your": true,
	"their": true, "of": true, "in": true, "on": true, "at": true,
	"to": true, "for": true, "with": true, "by": true, "from": true,
	"as": true, "about": true, "just": true, "very": true, "really": true,
	"still": true, "already": true, "now": true, "please": true,
	"also": true, "too": true, "so": true, "there": true, "here": true,
	"took": true, "takes": true, "take": true, "got": true, "get": true,
	"gets": true, "all": true, "some": true, "any": true,
	"and": true, "but": true, "or": true, "while": true, "whereas": true,
	"then": true, "if": true, "when": true,
	// Hedges/fillers that shouldn't act as subjects.
	"maybe": true, "perhaps": true, "probably": true, "actually": true,
	"think": true, "guess": true, "something": true, "kind": true, "sort": true,
	"sure": true,
}

func polarityOfToken(t string) (string, bool) {
	if p, ok := polarityWords[t]; ok {
		return p, true
	}
	if negContractions[t] {
		return "not", true
	}
	return "", false
}

func hasMaterialMarker(toks []string) bool {
	for i, t := range toks {
		if _, ok := polarityOfToken(t); ok {
			return true
		}
		if _, ok := outcomeWords[t]; ok {
			return true
		}
		if isNumberToken(t) || isClockTimeToken(t) || isIdentifierToken(t) {
			return true
		}
		if dayPartWords[t] || temporalOrderWords[t] {
			return true
		}
		if (t == "am" || t == "pm") && i > 0 && (isNumberToken(toks[i-1]) || isClockTimeToken(toks[i-1])) {
			return true
		}
	}
	return false
}

func normalizeSubject(t string) string {
	if s, ok := subjectSingular[t]; ok {
		return s
	}
	return t
}

func isSubjectCandidate(t string) bool {
	if t == "" || stopWords[t] {
		return false
	}
	if _, ok := polarityOfToken(t); ok {
		return false
	}
	if _, ok := outcomeWords[t]; ok {
		return false
	}
	if _, ok := unitNormalize[t]; ok {
		return false
	}
	if isNumberToken(t) || isClockTimeToken(t) || dayPartWords[t] || temporalOrderWords[t] || t == "am" || t == "pm" {
		return false
	}
	return true
}

// findSubject finds the nearest subject candidate before idx, or after idx if
// none precedes it (e.g. "12 tests passed").
func findSubject(toks []string, idx int) string {
	limit := idx
	if limit > len(toks) {
		limit = len(toks)
	}
	for i := limit - 1; i >= 0; i-- {
		if isSubjectCandidate(toks[i]) {
			return normalizeSubject(toks[i])
		}
	}
	for i := limit; i < len(toks); i++ {
		if isSubjectCandidate(toks[i]) {
			return normalizeSubject(toks[i])
		}
	}
	return ""
}

// ExtractFacts extracts subject-paired material facts from text. It returns
// confident=false when a clause contains ambiguous/run-on multiple outcomes or
// numbers that cannot be paired confidently with distinct adjacent subjects.
func ExtractFacts(text string) (facts []MaterialFact, confident bool) {
	clauses := splitClauses(text)
	for _, clause := range clauses {
		cf, ok := extractClauseFacts(clause)
		if !ok {
			return nil, false
		}
		facts = append(facts, cf...)
	}
	return facts, true
}

func extractClauseFacts(toks []string) ([]MaterialFact, bool) {
	if len(toks) == 0 {
		return nil, true
	}

	var (
		outcomePositions  []int
		numberPositions   []int
		polarityPositions []int
		timeTokens        []string
		identTokens       []string
	)

	consumed := make([]bool, len(toks))

	// First pass: capture clock times, "<num> am/pm", temporal-order + time,
	// and identifiers so numbers belonging to times aren't double-counted as
	// bare amounts.
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if isClockTimeToken(t) {
			tm := t
			consumed[i] = true
			if i+1 < len(toks) && (toks[i+1] == "am" || toks[i+1] == "pm") {
				tm += " " + toks[i+1]
				consumed[i+1] = true
			}
			if i > 0 && temporalOrderWords[toks[i-1]] {
				tm = toks[i-1] + " " + tm
				consumed[i-1] = true
			}
			timeTokens = append(timeTokens, tm)
			continue
		}
		if isNumberToken(t) && i+1 < len(toks) && (toks[i+1] == "am" || toks[i+1] == "pm") {
			tm := t + " " + toks[i+1]
			consumed[i] = true
			consumed[i+1] = true
			if i > 0 && temporalOrderWords[toks[i-1]] {
				tm = toks[i-1] + " " + tm
				consumed[i-1] = true
			}
			timeTokens = append(timeTokens, tm)
			continue
		}
		if dayPartWords[t] {
			tm := t
			consumed[i] = true
			if i > 0 && temporalOrderWords[toks[i-1]] {
				tm = toks[i-1] + " " + tm
				consumed[i-1] = true
			}
			timeTokens = append(timeTokens, tm)
			continue
		}
		if isIdentifierToken(t) {
			identTokens = append(identTokens, t)
			consumed[i] = true
			continue
		}
	}

	// Second pass: collect remaining outcomes, polarities, numbers, and bare
	// temporal-order markers.
	for i, t := range toks {
		if consumed[i] {
			continue
		}
		if temporalOrderWords[t] {
			// e.g. "before deploy" / "after release"
			tm := t
			if i+1 < len(toks) && isSubjectCandidate(toks[i+1]) {
				tm += " " + normalizeSubject(toks[i+1])
			}
			timeTokens = append(timeTokens, tm)
			continue
		}
		if _, ok := outcomeWords[t]; ok {
			outcomePositions = append(outcomePositions, i)
			continue
		}
		if _, ok := polarityOfToken(t); ok {
			polarityPositions = append(polarityPositions, i)
			continue
		}
		if isNumberToken(t) {
			numberPositions = append(numberPositions, i)
			continue
		}
	}

	// Run-on / unextractable pairing check (§3.2 #3):
	// Multiple outcomes in a single unpunctuated clause without clear adjacent
	// subjects (e.g. "build deploy passed failed", "passed failed", or
	// "12 tests passed 3 failed") cannot be paired confidently.
	if len(outcomePositions) >= 2 {
		subjIdx := make([]int, len(outcomePositions))
		for k, pos := range outcomePositions {
			prevEnd := -1
			if k > 0 {
				prevEnd = outcomePositions[k-1]
			}
			found := -1
			for j := pos - 1; j > prevEnd; j-- {
				if isSubjectCandidate(toks[j]) {
					found = j
					break
				}
			}
			if found < 0 {
				return nil, false
			}
			subjIdx[k] = found
		}

		// Partition into one sub-clause per outcome, starting at each outcome's
		// subject so trailing modifiers (amounts, times, identifiers) stay
		// attached to the outcome they follow.
		var out []MaterialFact
		for k := range outcomePositions {
			segStart := 0
			if k > 0 {
				segStart = subjIdx[k]
			}
			segEnd := len(toks)
			if k+1 < len(outcomePositions) {
				segEnd = subjIdx[k+1]
			}
			subFacts, ok := extractClauseFacts(toks[segStart:segEnd])
			if !ok {
				return nil, false
			}
			out = append(out, subFacts...)
		}
		return out, true
	}

	// Single-clause fact assembly.
	hasAny := len(outcomePositions) > 0 || len(numberPositions) > 0 ||
		len(polarityPositions) > 0 || len(timeTokens) > 0 || len(identTokens) > 0
	if !hasAny {
		return nil, true
	}

	// Multiple bare numbers in one clause mixed with other markers or without
	// separate adjacent subjects is ambiguous run-on speech.
	if len(numberPositions) >= 2 {
		if len(outcomePositions) > 0 || len(polarityPositions) > 0 || len(timeTokens) > 0 || len(identTokens) > 0 {
			return nil, false
		}
		var out []MaterialFact
		for k, pos := range numberPositions {
			start := 0
			if k > 0 {
				start = numberPositions[k-1] + 1
			}
			amt := formatAmount(toks, pos)
			subj := findSubject(toks[start:pos+1], pos-start)
			if subj == "" && pos+1 < len(toks) && isSubjectCandidate(toks[pos+1]) {
				subj = normalizeSubject(toks[pos+1])
			}
			if subj == "" {
				return nil, false
			}
			out = append(out, MaterialFact{
				Subject: subj,
				Amount:  amt,
			})
		}
		return out, true
	}

	var fact MaterialFact
	if len(outcomePositions) == 1 {
		pos := outcomePositions[0]
		fact.Outcome = outcomeWords[toks[pos]]
		fact.Subject = findSubject(toks, pos)
	}
	if len(polarityPositions) > 0 {
		// Combine all polarity markers in order (e.g. "not" or "never").
		var pols []string
		for _, p := range polarityPositions {
			pol, _ := polarityOfToken(toks[p])
			pols = append(pols, pol)
		}
		fact.Polarity = strings.Join(pols, "+")
		if fact.Subject == "" {
			fact.Subject = findSubject(toks, polarityPositions[0])
		}
	}
	if len(numberPositions) == 1 {
		pos := numberPositions[0]
		fact.Amount = formatAmount(toks, pos)
		if fact.Subject == "" {
			fact.Subject = findSubject(toks, pos)
		}
	}
	if len(timeTokens) > 0 {
		fact.Time = strings.Join(timeTokens, " ")
		if fact.Subject == "" {
			fact.Subject = findSubject(toks, len(toks))
		}
	}
	if len(identTokens) > 0 {
		fact.Identifier = strings.Join(identTokens, " ")
		if fact.Subject == "" {
			fact.Subject = findSubject(toks, len(toks))
		}
	}

	return []MaterialFact{fact}, true
}

func formatAmount(toks []string, numPos int) string {
	amt := toks[numPos]
	if numPos+1 < len(toks) {
		if u, ok := unitNormalize[toks[numPos+1]]; ok {
			amt += " " + u
		}
	}
	return amt
}

// FactsMatchBidirectional reports whether a and b contain the exact same
// multiset of MaterialFacts (every fact in a is in b and every fact in b is in
// a, preserving subject-outcome/polarity/amount/time/identifier pairings).
func FactsMatchBidirectional(a, b []MaterialFact) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	counts := make(map[MaterialFact]int, len(a))
	for _, f := range a {
		counts[f]++
	}
	for _, f := range b {
		c := counts[f]
		if c == 0 {
			return false
		}
		if c == 1 {
			delete(counts, f)
		} else {
			counts[f] = c - 1
		}
	}
	return len(counts) == 0
}

var contractionExpansions = map[string][]string{
	"cannot":   {"can", "not"},
	"cant":     {"can", "not"},
	"dont":     {"do", "not"},
	"doesnt":   {"does", "not"},
	"didnt":    {"did", "not"},
	"wont":     {"will", "not"},
	"isnt":     {"is", "not"},
	"arent":    {"are", "not"},
	"wasnt":    {"was", "not"},
	"werent":   {"were", "not"},
	"couldnt":  {"could", "not"},
	"wouldnt":  {"would", "not"},
	"shouldnt": {"should", "not"},
	"hasnt":    {"has", "not"},
	"havent":   {"have", "not"},
	"hadnt":    {"had", "not"},
	"mustnt":   {"must", "not"},
	"neednt":   {"need", "not"},
}

// strictVerbatimEqual reports whether span and body are strictly identical
// after normalizing only whitespace, matched outer quotes, and a single
// trailing "." or "!" (never "?"). Exact case, symbols (-, +, $, €, £, %, #, /,
// &, _), numbers, articles, punctuation, words, and order are preserved.
func strictVerbatimEqual(span, body string) bool {
	ns := normalizeStrictVerbatim(span)
	nb := normalizeStrictVerbatim(body)
	return ns != "" && ns == nb
}

func normalizeStrictVerbatim(s string) string {
	s = strings.TrimSpace(normalizeQuotes(s))
	if len(s) >= 2 && s[0] == s[len(s)-1] && (s[0] == '"' || s[0] == '\'') {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

// nearVerbatimEquivalent checks whether span and body match under the narrow
// surface equivalences allowed only for Draft (never Send): spoken number
// words, valid thousands grouping, negative contractions, am/pm, and ordinary
// Title-Case folding, while still requiring identical non-separator symbols and
// exact clause/token order.
func nearVerbatimEquivalent(span, body string) bool {
	if !slices.Equal(materialSymbols(span), materialSymbols(body)) {
		return false
	}
	spanClauses := splitVerbatimClauses(span)
	bodyClauses := splitVerbatimClauses(body)
	if len(bodyClauses) == 0 || len(spanClauses) != len(bodyClauses) {
		return false
	}
	for i := range spanClauses {
		if !slices.Equal(spanClauses[i], bodyClauses[i]) {
			return false
		}
	}
	return true
}

func materialSymbols(s string) []rune {
	ns := normalizeStrictVerbatim(s)
	var out []rune
	for _, r := range ns {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '\'', '.', ',', ';', '!', ':':
			continue
		default:
			out = append(out, r)
		}
	}
	return out
}

func stripHedgePhrases(s string) string {
	out := normalizeQuotes(s)
	for _, p := range hedgePhrases {
		pat := strings.Join(p, " ")
		for {
			lower := asciiLowerPreserveBytes(out)
			idx := findWholePhraseIndex(lower, pat)
			if idx < 0 {
				break
			}
			out = strings.TrimSpace(out[:idx]) + " " + strings.TrimSpace(out[idx+len(pat):])
		}
	}
	return strings.TrimSpace(out)
}
