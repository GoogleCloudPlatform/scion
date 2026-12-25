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

type wsToken struct {
	text  string
	start int
	end   int
}

// splitWSTokens splits s strictly on ASCII space and tab, recording exact byte
// offsets into s. It never splits on punctuation so glued punctuation (e.g.
// "Build,not") stays a single token and is rejected by the closed frame grammar.
func splitWSTokens(s string) []wsToken {
	var out []wsToken
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		out = append(out, wsToken{text: s[start:i], start: start, end: i})
	}
	return out
}

// frameWord validates a whitespace-delimited frame token (prefix, verb,
// addressee, project, connector). Only pure ASCII letters/digits (and internal
// hyphens for slugs like "build-red") are accepted; when allowTrailingSep is
// true, a single trailing ',' or ':' is allowed. Any glued punctuation (such as
// "Build,not", "Build:don't", "Build;deploy", "Build—not", "Build،not") fails.
func frameWord(raw string, allowTrailingSep bool) (string, bool) {
	w := raw
	if allowTrailingSep && len(w) > 0 {
		last := w[len(w)-1]
		if last == ',' || last == ':' {
			w = w[:len(w)-1]
		}
	}
	if w == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(w))
	rs := []rune(w)
	for i, r := range rs {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r == '-' && i > 0 && i+1 < len(rs):
			b.WriteRune('-')
		default:
			return "", false
		}
	}
	return b.String(), true
}

// frameWordWithTerminal is like frameWord but also permits a single trailing
// '.' or '!' on the final token of a TailForm utterance.
func frameWordWithTerminal(raw string) (string, bool) {
	w := raw
	if len(w) > 0 && (w[len(w)-1] == '.' || w[len(w)-1] == '!') {
		w = w[:len(w)-1]
	}
	return frameWord(w, false)
}

type grammarFail int

const (
	grammarOK grammarFail = iota
	grammarFailNonIntent
	grammarFailMaterialPrefix
	grammarFailRecipientNotGrounded
	grammarFailRecipientMismatch
	grammarFailMultiRecipient
	grammarFailMultiSentence
	grammarFailTrailingText
	grammarFailEmptyBody
)

type parsedGrammar struct {
	body                string
	bodyStart           int // byte start offset in the original raw Evidence.Text
	bodyEnd             int // byte end offset in the original raw Evidence.Text
	projectMatched      bool
	isQuotedBody        bool
	hasEmbeddedSendVerb bool
}

// parseClosedGrammar parses raw (the original, unmodified Evidence.Text)
// against the strict closed EBNF grammar:
//
//	LeadForm = [ Prefix ] LeadVerb Addressee [ ProjectPhrase ] [ Connector ] Body [ TerminalPunct ]
//	TailForm = [ Prefix ] "send" Body "to" Addressee [ ProjectPhrase ] [ TerminalPunct ]
//
// Byte offsets [bodyStart, bodyEnd) refer directly to raw so DraftBody is
// always an exact byte-for-byte slice of Evidence.Text.
func parseClosedGrammar(raw string, resolved ResolvedTarget, projectHint string, directory []DirectoryEntry) (parsedGrammar, grammarFail) {
	if strings.ContainsAny(raw, "\r\n") {
		if hasSecondRecipientSentence(raw, directory, resolved.AgentID) {
			return parsedGrammar{}, grammarFailMultiRecipient
		}
		return parsedGrammar{}, grammarFailMultiSentence
	}

	ws := splitWSTokens(raw)
	if len(ws) == 0 {
		return parsedGrammar{}, grammarFailNonIntent
	}

	projVariants := projectNameVariants(resolved.ProjectName, resolved.ProjectID, "")
	pos := 0
	prefixProjectMatched := false

	// 1. Match optional closed-set Prefix (PolitePrefix or ProjectPrefix).
	if next, ok := matchPolitePrefixWS(ws, pos); ok {
		pos = next
	} else if next, ok := matchProjectPhraseWS(ws, pos, projVariants, true, false); ok {
		pos = next
		prefixProjectMatched = true
	}

	// 2. Match LeadVerb (or "send") right at pos.
	verb, verbEnd, ok := matchVerbWS(ws, pos)
	if !ok {
		// No verb right after allow-listed prefix: check if there is an
		// unaccounted prefix before a verb further in the utterance.
		for i := pos + 1; i < len(ws); i++ {
			if _, _, vok := matchVerbWS(ws, i); vok {
				prefixWords := tokenize(raw[:ws[i].start])
				if classifyPrefix(prefixWords, resolved) == prefixNonIntent {
					return parsedGrammar{}, grammarFailNonIntent
				}
				return parsedGrammar{}, grammarFailMaterialPrefix
			}
		}
		return parsedGrammar{}, grammarFailNonIntent
	}

	requireKnow := len(verb) == 1 && verb[0] == "let"
	isBareSend := len(verb) == 1 && verb[0] == "send"

	// 3. Try LeadForm: Addressee [ProjectPhrase] [Connector] Body.
	if addrEnd, addrProjMatched, otherProjConflict, ok := matchAddresseeAndProjectWS(ws, verbEnd, resolved, projVariants, directory, false); ok {
		if otherProjConflict {
			return parsedGrammar{}, grammarFailRecipientMismatch
		}
		projectMatched := prefixProjectMatched || addrProjMatched
		if hintNeedsSpokenProject(projectHint, projectMatched, resolved, projVariants, directory) {
			return parsedGrammar{}, grammarFailRecipientNotGrounded
		}
		bodyPos := addrEnd
		if requireKnow {
			if bodyPos >= len(ws) {
				return parsedGrammar{}, grammarFailEmptyBody
			}
			w, wok := frameWord(ws[bodyPos].text, true)
			if !wok || w != "know" {
				return parsedGrammar{}, grammarFailRecipientNotGrounded
			}
			bodyPos++
			if bodyPos < len(ws) {
				if w2, ok2 := frameWord(ws[bodyPos].text, false); ok2 && w2 == "that" {
					bodyPos++
				}
			}
		} else if bodyPos < len(ws) {
			if w, wok := frameWord(ws[bodyPos].text, false); wok && (w == "that" || w == "to") {
				bodyPos++
			} else if w, wok := frameWord(ws[bodyPos].text, true); wok && w == "saying" {
				bodyPos++
			}
		}
		if bodyPos >= len(ws) {
			return parsedGrammar{}, grammarFailEmptyBody
		}
		return validateGrammarBody(raw, ws[bodyPos].start, ws[len(ws)-1].end, projectMatched, resolved, directory)
	}

	// 4. Try TailForm ("send" Body "to" Addressee [ProjectPhrase] [TerminalPunct]).
	if isBareSend {
		for i := verbEnd + 1; i < len(ws); i++ {
			w, wok := frameWord(ws[i].text, false)
			if !wok || w != "to" {
				continue
			}
			addrEnd, tailProjMatched, otherProjConflict, aok := matchAddresseeAndProjectWS(ws, i+1, resolved, projVariants, directory, true)
			if !aok {
				continue
			}
			if otherProjConflict {
				return parsedGrammar{}, grammarFailRecipientMismatch
			}
			if addrEnd != len(ws) {
				// Trailing tokens after "to <recipient> [in <project>]" are rejected.
				return parsedGrammar{}, grammarFailTrailingText
			}
			projectMatched := prefixProjectMatched || tailProjMatched
			if hintNeedsSpokenProject(projectHint, projectMatched, resolved, projVariants, directory) {
				return parsedGrammar{}, grammarFailRecipientNotGrounded
			}
			return validateGrammarBody(raw, ws[verbEnd].start, ws[i-1].end, projectMatched, resolved, directory)
		}
	}

	// Check if another Allowed directory agent was named cleanly at the
	// addressing slot (e.g. "Tell Deploy..." or "Tell Build Red...").
	if otherAgentAtSlotWS(ws, verbEnd, directory, resolved.AgentID) {
		return parsedGrammar{}, grammarFailRecipientMismatch
	}
	return parsedGrammar{}, grammarFailRecipientNotGrounded
}

// hintNeedsSpokenProject reports whether a model-supplied project hint must be
// rejected because the user never spoke the project. An unspoken hint is
// tolerated only when the target is an exact match, the hint names the
// resolved target's own project, and no other allowed directory agent shares
// the target's name. Wrong-project hints and name collisions still fail.
func hintNeedsSpokenProject(projectHint string, projectMatched bool, resolved ResolvedTarget, projVariants [][]string, directory []DirectoryEntry) bool {
	if strings.TrimSpace(projectHint) == "" || projectMatched {
		return false
	}
	if resolved.MatchKind != MatchExact {
		return true
	}
	if len(collidingDirectoryCandidates(directory, resolved)) >= 2 {
		return true
	}
	hint := strings.Join(tokenize(projectHint), " ")
	if hint == "" {
		return true
	}
	for _, v := range projVariants {
		if strings.Join(v, " ") == hint {
			return false
		}
	}
	return true
}

func matchPolitePrefixWS(ws []wsToken, pos int) (int, bool) {
	// Prefer longer polite prefixes first.
	bestEnd := -1
	for _, pref := range allowedPolitePrefixes {
		if pos+len(pref) > len(ws) {
			continue
		}
		matched := true
		for i, want := range pref {
			w, ok := frameWord(ws[pos+i].text, i == len(pref)-1)
			if !ok || w != want {
				matched = false
				break
			}
		}
		if matched && pos+len(pref) > bestEnd {
			bestEnd = pos + len(pref)
		}
	}
	if bestEnd > pos {
		return bestEnd, true
	}
	return pos, false
}

func matchVerbWS(ws []wsToken, pos int) ([]string, int, bool) {
	for _, mv := range multiWordIntentVerbs {
		if pos+len(mv) > len(ws) {
			continue
		}
		matched := true
		for i, want := range mv {
			w, ok := frameWord(ws[pos+i].text, false)
			if !ok || w != want {
				matched = false
				break
			}
		}
		if matched {
			return mv, pos + len(mv), true
		}
	}
	if pos < len(ws) {
		if w, ok := frameWord(ws[pos].text, false); ok && (singleWordIntentVerbs[w] || w == "let") {
			return []string{w}, pos + 1, true
		}
	}
	return nil, pos, false
}

// targetWSVariants returns lowercase whitespace-token variants for an agent
// (preserving hyphenated slugs as single tokens, plus space-split variants).
func targetWSVariants(displayName, slug, agentID string) [][]string {
	var out [][]string
	seen := make(map[string]bool)
	add := func(parts []string) {
		if len(parts) == 0 {
			return
		}
		key := strings.Join(parts, " ")
		if !seen[key] {
			seen[key] = true
			out = append(out, parts)
		}
	}
	for _, raw := range []string{displayName, slug, agentID} {
		trimmed := strings.ToLower(strings.TrimSpace(raw))
		if trimmed == "" {
			continue
		}
		add(strings.Fields(trimmed))
		add(tokenize(trimmed))
	}
	slices.SortFunc(out, func(a, b []string) int {
		return len(b) - len(a)
	})
	return out
}

func matchTargetVariantWS(ws []wsToken, pos int, variant []string, allowTrailingSep, allowTerminal bool) (int, bool) {
	if len(variant) == 0 || pos+len(variant) > len(ws) {
		return pos, false
	}
	for i, want := range variant {
		isLast := i == len(variant)-1
		var (
			w  string
			ok bool
		)
		if isLast && allowTerminal {
			w, ok = frameWordWithTerminal(ws[pos+i].text)
		} else {
			w, ok = frameWord(ws[pos+i].text, isLast && allowTrailingSep)
		}
		if !ok || w != want {
			return pos, false
		}
	}
	return pos + len(variant), true
}

func matchAddresseeAndProjectWS(
	ws []wsToken,
	pos int,
	resolved ResolvedTarget,
	projVariants [][]string,
	directory []DirectoryEntry,
	allowTerminal bool,
) (end int, projectMatched bool, otherProjectConflict bool, ok bool) {
	p := pos
	for p < len(ws) {
		w, wok := frameWord(ws[p].text, false)
		if !wok || (w != "the" && w != "agent") {
			break
		}
		p++
	}

	variants := targetWSVariants(resolved.DisplayName, resolved.Slug, resolved.AgentID)
	matchedEnd := -1
	matchedLen := 0
	for _, v := range variants {
		if next, vok := matchTargetVariantWS(ws, p, v, true, allowTerminal); vok {
			matchedEnd = next
			matchedLen = len(v)
			break
		}
	}
	if matchedEnd < 0 {
		return pos, false, false, false
	}

	// Reject shorter prefix match if a longer Allowed directory agent matches
	// cleanly at the same slot (e.g. "Build" vs "Build Red").
	for _, d := range directory {
		if !d.Allowed || d.AgentID == resolved.AgentID {
			continue
		}
		for _, dv := range targetWSVariants(d.DisplayName, d.Slug, d.AgentID) {
			if len(dv) > matchedLen {
				if _, dok := matchTargetVariantWS(ws, p, dv, true, allowTerminal); dok {
					return pos, false, false, false
				}
			}
		}
	}

	cur := matchedEnd
	// Optional trailing "agent".
	if cur < len(ws) {
		var (
			w   string
			wok bool
		)
		if allowTerminal {
			w, wok = frameWordWithTerminal(ws[cur].text)
		} else {
			w, wok = frameWord(ws[cur].text, true)
		}
		if wok && w == "agent" {
			cur++
		}
	}

	// Optional ProjectPhrase ("in [the] [project] <project> [project]").
	if next, pok := matchProjectPhraseWS(ws, cur, projVariants, true, allowTerminal); pok {
		cur = next
		projectMatched = true
	} else if otherDirectoryProjectAtWS(ws, cur, directory, resolved.ProjectID, allowTerminal) {
		return pos, false, true, true
	}
	return cur, projectMatched, false, true
}

func otherDirectoryProjectAtWS(ws []wsToken, pos int, directory []DirectoryEntry, resolvedProjectID string, allowTerminal bool) bool {
	for _, d := range directory {
		if d.ProjectID == resolvedProjectID {
			continue
		}
		otherProjVariants := projectNameVariants(d.ProjectName, d.ProjectID, "")
		if _, ok := matchProjectPhraseWS(ws, pos, otherProjVariants, true, allowTerminal); ok {
			return true
		}
	}
	return false
}

func matchProjectPhraseWS(ws []wsToken, pos int, projVariants [][]string, allowTrailingSep, allowTerminal bool) (int, bool) {
	if pos >= len(ws) {
		return pos, false
	}
	prep, ok := frameWord(ws[pos].text, false)
	if !ok || (prep != "in" && prep != "on" && prep != "from" && prep != "at") {
		return pos, false
	}
	p := pos + 1
	if p < len(ws) {
		if w, wok := frameWord(ws[p].text, false); wok && w == "the" {
			p++
		}
	}
	if p < len(ws) {
		if w, wok := frameWord(ws[p].text, false); wok && w == "project" {
			p++
		}
	}
	for _, pv := range projVariants {
		if next, pok := matchTargetVariantWS(ws, p, pv, allowTrailingSep, allowTerminal); pok {
			end := next
			if end < len(ws) {
				var (
					w   string
					wok bool
				)
				if allowTerminal {
					w, wok = frameWordWithTerminal(ws[end].text)
				} else {
					w, wok = frameWord(ws[end].text, allowTrailingSep)
				}
				if wok && w == "project" {
					end++
				}
			}
			return end, true
		}
	}
	return pos, false
}

func otherAgentAtSlotWS(ws []wsToken, pos int, directory []DirectoryEntry, resolvedAgentID string) bool {
	p := pos
	for p < len(ws) {
		w, wok := frameWord(ws[p].text, false)
		if !wok || (w != "the" && w != "agent") {
			break
		}
		p++
	}
	for _, d := range directory {
		if d.AgentID == resolvedAgentID {
			continue
		}
		for _, dv := range targetWSVariants(d.DisplayName, d.Slug, d.AgentID) {
			if _, ok := matchTargetVariantWS(ws, p, dv, true, false); ok {
				return true
			}
		}
	}
	return false
}

// validateGrammarBody checks the single-sentence and unquoted-second-send-verb
// invariants on raw[start:end] and returns exact byte offsets into raw.
func validateGrammarBody(raw string, start, end int, projectMatched bool, resolved ResolvedTarget, directory []DirectoryEntry) (parsedGrammar, grammarFail) {
	start, end = trimOuterSpaceOffsets(raw, start, end)
	if start >= end {
		return parsedGrammar{}, grammarFailEmptyBody
	}

	// Check for a single matched outer QuotedBody ("...", '...', “...”, ‘...’)
	// with no interior closing quote. Interior quotes (e.g. `the sign says
	// "stop"`) are left completely intact.
	if qs, qe, ok := unwrapMatchedOuterQuotesOffsets(raw, start, end); ok {
		qs, qe = trimOuterSpaceOffsets(raw, qs, qe)
		if qs >= qe {
			return parsedGrammar{}, grammarFailEmptyBody
		}
		return parsedGrammar{
			body:           raw[qs:qe],
			bodyStart:      qs,
			bodyEnd:        qe,
			projectMatched: projectMatched,
			isQuotedBody:   true,
		}, grammarOK
	}

	// Trim a single trailing '.' or '!' from the exact slice (never '?').
	if end > start && (raw[end-1] == '.' || raw[end-1] == '!') {
		// Keep trailing '.' when it closes "a.m." or "p.m.".
		low := asciiLowerPreserveBytes(raw[start:end])
		if !strings.HasSuffix(low, "a.m.") && !strings.HasSuffix(low, "p.m.") {
			end--
			start, end = trimOuterSpaceOffsets(raw, start, end)
		}
	}
	if start >= end {
		return parsedGrammar{}, grammarFailEmptyBody
	}

	bodyRaw := raw[start:end]

	// Unquoted body: reject any '?' outside quotes or second sentence (';' or internal '.', '!').
	if strings.Contains(bodyRaw, "?") || hasInternalSentenceBreak(bodyRaw) {
		if hasSecondRecipientSentence(bodyRaw, directory, resolved.AgentID) {
			return parsedGrammar{}, grammarFailMultiRecipient
		}
		return parsedGrammar{}, grammarFailMultiSentence
	}

	// Unquoted body: flag any second send-verb outside quotes (never Send).
	unqBody, _ := splitQuotedSpans(bodyRaw)
	_, hasEmbedded := parseSendIntent(unqBody)

	return parsedGrammar{
		body:                bodyRaw,
		bodyStart:           start,
		bodyEnd:             end,
		projectMatched:      projectMatched,
		isQuotedBody:        false,
		hasEmbeddedSendVerb: hasEmbedded,
	}, grammarOK
}

func trimOuterSpaceOffsets(s string, start, end int) (int, int) {
	for start < end {
		r, sz := utf8.DecodeRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		start += sz
	}
	for end > start {
		r, sz := utf8.DecodeLastRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= sz
	}
	return start, end
}

func unwrapMatchedOuterQuotesOffsets(s string, start, end int) (int, int, bool) {
	if end-start < 2 {
		return start, end, false
	}
	first, firstSz := utf8.DecodeRuneInString(s[start:end])
	last, lastSz := utf8.DecodeLastRuneInString(s[start:end])
	var wantClose rune
	switch first {
	case '"':
		wantClose = '"'
	case '\'':
		wantClose = '\''
	case '“':
		wantClose = '”'
	case '‘':
		wantClose = '’'
	default:
		return start, end, false
	}
	if last != wantClose || start+firstSz >= end-lastSz {
		return start, end, false
	}
	inner := s[start+firstSz : end-lastSz]
	rs := []rune(inner)
	for i, r := range rs {
		if r == wantClose || r == first {
			if (first == '\'' || first == '‘') && betweenLetters(rs, i) {
				continue // contraction apostrophe inside single-quoted body
			}
			return start, end, false
		}
	}
	return start + firstSz, end - lastSz, true
}

func hasInternalSentenceBreak(s string) bool {
	rs := []rune(strings.TrimSpace(s))
	if len(rs) == 0 {
		return false
	}
	// Strip a single terminal '.', '!', or '?' at the very end when checking
	// for *internal* sentence breaks.
	last := len(rs) - 1
	if rs[last] == '.' || rs[last] == '!' || rs[last] == '?' {
		rs = rs[:last]
	}
	for i, r := range rs {
		switch r {
		case ';', '\n', '\r', '!', '?':
			return true
		case '.':
			// Allow decimal points ("3.5") and alphanumeric-internal dots ("p.m.", "v2.1", "a.com").
			if !betweenAlnum(rs, i) {
				return true
			}
		}
	}
	return false
}

func betweenAlnum(rs []rune, i int) bool {
	if i <= 0 || i+1 >= len(rs) {
		return false
	}
	prev := unicode.IsLetter(rs[i-1]) || unicode.IsDigit(rs[i-1])
	next := unicode.IsLetter(rs[i+1]) || unicode.IsDigit(rs[i+1])
	return prev && next
}

func hasSecondRecipientSentence(s string, directory []DirectoryEntry, resolvedAgentID string) bool {
	// Split on sentence delimiters ('.', ';', '!', '?', '\n', '\r') and check if
	// any subsequent segment begins with a send-intent verb targeting a
	// different directory agent.
	parts := strings.FieldsFunc(normalizeQuotes(s), func(r rune) bool {
		return r == '.' || r == ';' || r == '!' || r == '?' || r == '\n' || r == '\r'
	})
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if intent, ok := parseSendIntent(part); ok {
			if otherDirectoryAgentNamed(intent.addressTokens, directory, resolvedAgentID) {
				return true
			}
		}
	}
	return false
}
