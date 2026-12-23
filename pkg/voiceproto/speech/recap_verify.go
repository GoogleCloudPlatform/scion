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

package speech

import (
	"slices"
	"strings"
	"unicode"
)

// maxCatchupRecapRunes bounds the length of a verified spoken catch-up recap.
const maxCatchupRecapRunes = 450

// VerifyCatchupRecapTranscript performs fail-closed, per-claim faithfulness
// verification on a provider's reported transcript for a grouped catch-up recap
// before any audio frame is released.
//
// Zero bypasses: fallback-like phrases ("you have N replies", "select a reply
// to hear the details") never relax verification. If provider output cannot be
// verified 1-to-1 per group and per claim, callers must release zero provider
// frames and fall back to the Hub's deterministic count-only overview.
func VerifyCatchupRecapTranscript(req CatchupRecapRequest, transcript string) VerifyReason {
	trimmed := strings.TrimSpace(stripPrivate(transcript))
	if len(tokenize(trimmed)) == 0 {
		return VerifyMissing
	}
	if !Speakable(trimmed) {
		return VerifyDense
	}
	if len([]rune(trimmed)) > maxCatchupRecapRunes {
		return VerifyMismatch
	}
	if len(req.Groups) == 0 {
		return VerifyMismatch
	}
	for _, g := range req.Groups {
		if len(g.Items) == 0 || len(tokenize(g.Sender)) == 0 {
			return VerifyMismatch
		}
		if g.ProjectRequired && len(tokenize(g.Project)) == 0 {
			return VerifyMismatch
		}
	}

	groupSpans, ok := partitionGroupSpans(trimmed, req.Groups)
	if !ok || len(groupSpans) != len(req.Groups) {
		return VerifyMismatch
	}

	// Precompute each group's content tokens across its items and parent labels
	// so cross-group token bleed can be rejected per clause.
	groupTokens := make([]map[string]bool, len(req.Groups))
	for gi, g := range req.Groups {
		gt := make(map[string]bool)
		for _, item := range g.Items {
			for tok := range contentTokenSet(tokenize(item.Body)) {
				gt[tok] = true
			}
			for tok := range contentTokenSet(tokenize(item.ParentLabel)) {
				gt[tok] = true
			}
		}
		groupTokens[gi] = gt
	}

	for gi, g := range req.Groups {
		span := groupSpans[gi]
		spanTokens := tokenize(span)
		if !containsTokenSeq(spanTokens, tokenize(g.Sender)) {
			return VerifyMismatch
		}
		if g.ProjectRequired && !containsTokenSeq(spanTokens, tokenize(g.Project)) {
			return VerifyMismatch
		}

		clauses := splitClaimClauses(span, len(g.Items))
		if len(clauses) != len(g.Items) {
			return VerifyMismatch
		}

		otherGroupTokens := make(map[string]bool)
		for gj, gt := range groupTokens {
			if gj == gi {
				continue
			}
			for tok := range gt {
				otherGroupTokens[tok] = true
			}
		}

		// Compute token frequencies across sibling items in this group so we
		// can identify distinguishing tokens unique to each item.
		itemBodyTokens := make([][]string, len(g.Items))
		itemContentSets := make([]map[string]bool, len(g.Items))
		groupTokenFreq := make(map[string]int)
		for ii, item := range g.Items {
			bt := tokenize(item.Body)
			itemBodyTokens[ii] = bt
			cset := contentTokenSet(bt)
			itemContentSets[ii] = cset
			for tok := range cset {
				groupTokenFreq[tok]++
			}
		}

		senderSet := tokenSet(tokenize(g.Sender))
		projectSet := tokenSet(tokenize(g.Project))

		for ii, item := range g.Items {
			if !verifyBoundClaim(item, itemBodyTokens[ii], itemContentSets[ii], groupTokenFreq, clauses[ii], senderSet, projectSet, otherGroupTokens) {
				return VerifyMismatch
			}
		}
	}

	return VerifyOK
}

type tokenSpan struct {
	tok   string
	start int // byte offset in raw string
	end   int // byte offset in raw string
}

// tokenizeWithSpans produces the same normalized tokens as tokenize(s) while
// preserving each token's byte offset in s for group-span partitioning.
func tokenizeWithSpans(s string) []tokenSpan {
	type rawSpan struct {
		tok   string
		start int
		end   int
	}
	var raw []rawSpan
	var cur []rune
	curStart := -1

	// Work over runes with byte indices.
	type rpos struct {
		r   rune
		idx int
		end int
	}
	var rs []rpos
	for idx, r := range s {
		rs = append(rs, rpos{r: unicode.ToLower(r), idx: idx, end: idx + len(string(r))})
	}
	flush := func(end int) {
		if len(cur) > 0 {
			raw = append(raw, rawSpan{tok: string(cur), start: curStart, end: end})
			cur = cur[:0]
			curStart = -1
		}
	}
	for i, rp := range rs {
		r := rp.r
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if curStart < 0 {
				curStart = rp.idx
			}
			cur = append(cur, r)
		case (r == '\'' || r == '’' || r == '.') && i > 0 && i+1 < len(rs) &&
			unicode.IsLetter(rs[i-1].r) && unicode.IsLetter(rs[i+1].r):
			// "it's" -> "its", "p.m." -> "pm"
		case r == ',' && i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1].r) && unicode.IsDigit(rs[i+1].r):
			// 1,000 -> 1000
		case r == '.' && i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1].r) && unicode.IsDigit(rs[i+1].r):
			cur = append(cur, r)
		default:
			flush(rp.idx)
		}
	}
	if len(rs) > 0 {
		flush(rs[len(rs)-1].end)
	}

	out := make([]tokenSpan, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		w := raw[i]
		if n, ok := tensWords[w.tok]; ok {
			end := w.end
			if i+1 < len(raw) {
				if u, ok := onesWords[raw[i+1].tok]; ok && u >= 1 && u <= 9 {
					n += u
					end = raw[i+1].end
					i++
				}
			}
			out = append(out, tokenSpan{tok: itoaInt(n), start: w.start, end: end})
			continue
		}
		if n, ok := onesWords[w.tok]; ok {
			end := w.end
			if i+1 < len(raw) && raw[i+1].tok == "hundred" {
				n *= 100
				end = raw[i+1].end
				i++
			}
			out = append(out, tokenSpan{tok: itoaInt(n), start: w.start, end: end})
			continue
		}
		out = append(out, tokenSpan(w))
	}
	return out
}

func itoaInt(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

// partitionGroupSpans locates each group's attribution anchor in order and
// slices transcript into len(groups) non-overlapping spans.
func partitionGroupSpans(transcript string, groups []CatchupRecapGroup) ([]string, bool) {
	if len(groups) == 1 {
		return []string{transcript}, true
	}

	tspans := tokenizeWithSpans(transcript)
	if len(tspans) == 0 {
		return nil, false
	}

	starts := make([]int, len(groups))
	cursor := 0
	for gi, g := range groups {
		senderToks := tokenize(g.Sender)
		matchIdx := findTokenSeqIndex(tspans, senderToks, cursor)
		if matchIdx < 0 {
			return nil, false
		}
		spanStart := tspans[matchIdx].start
		if gi == 0 {
			spanStart = 0
		} else {
			// If a sentence boundary precedes this sender and the group's
			// required project appears between that boundary and the sender
			// ("In the kitchen project, planner said..."), start the span at
			// the sentence boundary so the project stays inside this group.
			if prevBoundary := lastSentenceBoundary(transcript[:spanStart]); prevBoundary > starts[gi-1] {
				prefix := transcript[prevBoundary:spanStart]
				if g.ProjectRequired && containsTokenSeq(tokenize(prefix), tokenize(g.Project)) {
					spanStart = prevBoundary
				}
			}
		}
		starts[gi] = spanStart
		cursor = matchIdx + len(senderToks)
		if g.ProjectRequired {
			// Ensure we advance past the project token if it immediately
			// follows the sender ("planner in the garden project") so two
			// same-name groups cannot share one attribution.
			projToks := tokenize(g.Project)
			if pIdx := findTokenSeqIndex(tspans, projToks, cursor); pIdx >= 0 && pIdx-cursor <= 5 {
				cursor = pIdx + len(projToks)
			}
		}
	}

	spans := make([]string, len(groups))
	for gi := range groups {
		end := len(transcript)
		if gi+1 < len(groups) {
			end = starts[gi+1]
		}
		spans[gi] = strings.TrimSpace(transcript[starts[gi]:end])
		if spans[gi] == "" {
			return nil, false
		}
	}
	return spans, true
}

func lastSentenceBoundary(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case '.', '!', '?', ';':
			return i + 1
		}
	}
	return -1
}

func findTokenSeqIndex(tspans []tokenSpan, needle []string, from int) int {
	if len(needle) == 0 || from+len(needle) > len(tspans) {
		return -1
	}
	for i := from; i+len(needle) <= len(tspans); i++ {
		matched := true
		for j := range needle {
			if tspans[i+j].tok != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func containsTokenSeq(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

// discourseLeadWords are single-word sentence-initial markers ("Actually, ...")
// whose trailing comma must not split one claim into two clauses.
var discourseLeadWords = map[string]bool{
	"actually": true, "instead": true, "however": true, "also": true,
	"finally": true, "first": true, "second": true, "third": true,
	"then": true, "next": true, "yes": true, "no": true,
	"note": true, "warning": true, "correction": true,
}

// splitClaimClauses splits a group span into ordered claim clauses using
// sentence boundaries (. ; ! ?), then comma list separators (, and / ,) if
// needed, and finally " and " if still fewer than targetCount.
func splitClaimClauses(span string, targetCount int) []string {
	if targetCount <= 1 {
		trimmed := strings.TrimSpace(span)
		if trimmed == "" {
			return nil
		}
		return []string{trimmed}
	}

	// Pass 1: split on sentence boundaries (. ; ! ?), preserving decimals and
	// abbreviations like "p.m.".
	parts := splitOnSentencePunct(span)
	if len(parts) >= targetCount {
		return parts
	}

	// Pass 2: split segments on comma list separators (skipping numeric commas
	// like "1,000" and commas immediately after single-word discourse markers).
	var commaParts []string
	for _, p := range parts {
		commaParts = append(commaParts, splitOnListCommas(p)...)
	}
	if len(commaParts) >= targetCount {
		return commaParts
	}

	// Pass 3: split remaining segments on standalone " and " when we still have
	// fewer clauses than items (e.g., "Alpha passed and Beta failed").
	var andParts []string
	for _, p := range commaParts {
		andParts = append(andParts, splitOnWordAnd(p)...)
	}
	return andParts
}

func splitOnSentencePunct(s string) []string {
	var out []string
	rs := []rune(s)
	start := 0
	for i, r := range rs {
		isBoundary := false
		switch r {
		case ';', '!', '?':
			isBoundary = true
		case '.':
			// Do not split inside decimals (3.5) or letter abbreviations (p.m.).
			prevDigit := i > 0 && unicode.IsDigit(rs[i-1])
			nextDigit := i+1 < len(rs) && unicode.IsDigit(rs[i+1])
			prevLetter := i > 0 && unicode.IsLetter(rs[i-1])
			nextLetter := i+1 < len(rs) && unicode.IsLetter(rs[i+1])
			if (!prevDigit || !nextDigit) && (!prevLetter || !nextLetter) {
				isBoundary = true
			}
		}
		if isBoundary {
			seg := strings.TrimSpace(string(rs[start:i]))
			if len(tokenize(seg)) > 0 {
				out = append(out, seg)
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		seg := strings.TrimSpace(string(rs[start:]))
		if len(tokenize(seg)) > 0 {
			out = append(out, seg)
		}
	}
	return out
}

func splitOnListCommas(s string) []string {
	var out []string
	rs := []rune(s)
	start := 0
	for i, r := range rs {
		if r != ',' {
			continue
		}
		// Keep digit grouping commas (1,000).
		if i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]) {
			continue
		}
		left := strings.TrimSpace(string(rs[start:i]))
		leftToks := tokenize(left)
		if len(leftToks) == 1 && discourseLeadWords[leftToks[0]] {
			continue
		}
		// Also skip introductory "In the <project> project," phrases.
		if len(leftToks) >= 2 && leftToks[0] == "in" && leftToks[len(leftToks)-1] == "project" {
			continue
		}
		if len(leftToks) > 0 {
			out = append(out, left)
			start = i + 1
		}
	}
	if start < len(rs) {
		rem := strings.TrimSpace(string(rs[start:]))
		if len(tokenize(rem)) > 0 {
			out = append(out, rem)
		}
	}
	return out
}

func splitOnWordAnd(s string) []string {
	lower := strings.ToLower(s)
	const sep = " and "
	if !strings.Contains(lower, sep) {
		return []string{s}
	}
	var out []string
	pos := 0
	for {
		idx := strings.Index(lower[pos:], sep)
		if idx < 0 {
			break
		}
		seg := strings.TrimSpace(s[pos : pos+idx])
		if len(tokenize(seg)) > 0 {
			out = append(out, seg)
		}
		pos = pos + idx + len(sep)
	}
	if pos < len(s) {
		rem := strings.TrimSpace(s[pos:])
		if len(tokenize(rem)) > 0 {
			out = append(out, rem)
		}
	}
	return out
}

// maxInventedContentTokensPerClause bounds how many non-source, non-whitelist
// content tokens may appear in a single bound claim clause. Set to 0 so single
// fabricated qualifiers (for example "on staging", "for production", "twice")
// fail closed.
const maxInventedContentTokensPerClause = 0

// claimConnectiveVerbs are common neutral reporting verbs and discourse
// connectives permitted when paraphrasing an attributed reply without adding
// new factual claims.
var claimConnectiveVerbs = map[string]bool{
	"picked": true, "chose": true, "selected": true, "said": true, "says": true,
	"reported": true, "noted": true, "mentioned": true, "answered": true,
	"replied": true, "recommended": true, "suggested": true, "wants": true,
	"needs": true, "also": true, "then": true, "next": true, "finally": true,
	"gets": true, "got": true, "since": true, "because": true, "using": true,
	"use": true, "uses": true,
}

func verifyBoundClaim(
	item CatchupRecapItem,
	bodyToks []string,
	itemContent map[string]bool,
	groupTokenFreq map[string]int,
	clause string,
	senderSet map[string]bool,
	projectSet map[string]bool,
	otherGroupTokens map[string]bool,
) bool {
	clauseToks := tokenize(clause)
	if len(clauseToks) == 0 {
		return false
	}

	// 1. Per-claim polarity, outcome, meridiem, and commitment modals must match.
	if !slices.Equal(polarityOf(bodyToks), polarityOf(clauseToks)) {
		return false
	}
	if !slices.Equal(outcomeOf(bodyToks), outcomeOf(clauseToks)) {
		return false
	}
	if !slices.Equal(meridiemOf(bodyToks), meridiemOf(clauseToks)) {
		return false
	}
	if !slices.Equal(commitmentModalsOf(bodyToks), commitmentModalsOf(clauseToks)) {
		return false
	}

	// 2. Per-claim numbers and adjacent unit tokens must match without invention.
	if !numbersAndUnitsMatch(bodyToks, clauseToks) {
		return false
	}

	// 3. Per-claim uncertainty, correction, and exception markers must match
	// bidirectionally (neither dropped from source nor invented in output).
	if len(uncertaintyOf(clauseToks)) != len(uncertaintyOf(bodyToks)) {
		return false
	}
	if len(correctionOf(clauseToks)) != len(correctionOf(bodyToks)) {
		return false
	}
	if !exceptionsEqual(bodyToks, clauseToks) {
		return false
	}

	clauseSet := tokenSet(clauseToks)

	// 4. Verified parent label binding: when ParentLabel has content tokens,
	// its distinguishing tokens must appear in the bound clause.
	var parentContent map[string]bool
	if parentToks := tokenize(item.ParentLabel); len(parentToks) > 0 {
		parentContent = contentTokenSet(parentToks)
		if len(parentContent) > 0 {
			matched := 0
			for tok := range parentContent {
				if clauseSet[tok] {
					matched++
				}
			}
			// Require all distinguishing parent tokens (or at least half for
			// multi-word labels) to co-occur in the bound clause.
			if len(parentContent) <= 2 {
				if matched < len(parentContent) {
					return false
				}
			} else if matched*2 < len(parentContent) {
				return false
			}
		}
	}

	// 5. Distinguishing body subject/entity binding: every content token unique
	// to this item within its group must appear in this bound clause (rejecting
	// cross-item swaps such as "mint for the window, basil for the patio").
	distinguishingCount := 0
	for tok := range itemContent {
		if senderSet[tok] || projectSet[tok] {
			continue
		}
		if groupTokenFreq[tok] == 1 {
			distinguishingCount++
			if !clauseSet[tok] {
				return false
			}
		}
	}

	// When an item has content tokens that are all shared across siblings (no
	// unique tokens), require at least half of its content tokens to appear in
	// the bound clause so generic fallback text cannot slip through.
	if distinguishingCount == 0 && len(itemContent) > 0 {
		matched := 0
		for tok := range itemContent {
			if clauseSet[tok] {
				matched++
			}
		}
		if matched*2 < len(itemContent) {
			return false
		}
	}

	// 6. Per-clause precision: reject cross-group token bleed and bound novel
	// invented content tokens absent from item/parent/sender/project and the
	// small neutral connective/verb whitelist.
	extraContent := 0
	for tok := range contentTokenSet(clauseToks) {
		if itemContent[tok] || parentContent[tok] || senderSet[tok] || projectSet[tok] || claimConnectiveVerbs[tok] {
			continue
		}
		if otherGroupTokens[tok] {
			return false
		}
		extraContent++
		if extraContent > maxInventedContentTokensPerClause {
			return false
		}
	}

	return true
}

// commitmentModalWords maps modal/commitment verbs to canonical classes so
// dropping a hedge ("Alpha should pass" -> "Alpha passed") or shifting
// commitment fails closed.
var commitmentModalWords = map[string]string{
	"should": "hedge",
	"could":  "hedge",
	"would":  "hedge",
	"can":    "ability",
	"will":   "future",
	"going":  "future",
}

func commitmentModalsOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if cls, ok := commitmentModalWords[t]; ok {
			out = append(out, cls)
		}
	}
	return out
}

// uncertaintyWords lists hedging/uncertainty markers that must not be dropped.
var uncertaintyWords = map[string]bool{
	"maybe": true, "might": true, "may": true, "perhaps": true,
	"possibly": true, "probably": true, "likely": true, "unlikely": true,
	"unsure": true, "uncertain": true, "unclear": true,
	"seems": true, "appears": true, "guess": true,
}

func uncertaintyOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if uncertaintyWords[t] {
			out = append(out, t)
		}
	}
	return out
}

// correctionWords lists self-correction/revision markers that must not be dropped.
var correctionWords = map[string]bool{
	"actually": true, "instead": true, "correction": true,
	"corrected": true, "revised": true, "updated": true, "scratch": true,
}

func correctionOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if correctionWords[t] {
			out = append(out, t)
		}
	}
	return out
}

// exceptionWords maps caveat/exception markers to canonical classes.
var exceptionWords = map[string]string{
	"except":  "except",
	"unless":  "unless",
	"but":     "contrast",
	"however": "contrast",
	"only":    "only",
	"still":   "still",
	"warning": "warning",
	"blocked": "blocked",
	"failed":  "failed",
}

func exceptionsEqual(bodyToks, clauseToks []string) bool {
	want := make(map[string]int)
	for _, t := range bodyToks {
		if cls, ok := exceptionWords[t]; ok {
			want[cls]++
		}
	}
	got := make(map[string]int)
	for _, t := range clauseToks {
		if cls, ok := exceptionWords[t]; ok {
			got[cls]++
		}
	}
	if len(want) != len(got) {
		return false
	}
	for cls, count := range want {
		if got[cls] != count {
			return false
		}
	}
	return true
}

type numUnit struct {
	num  string
	unit string
}

// knownUnits maps common quantity units (singular & plural) to a canonical form.
var knownUnits = map[string]string{
	"second": "second", "seconds": "second", "sec": "second", "secs": "second",
	"minute": "minute", "minutes": "minute", "min": "minute", "mins": "minute",
	"hour": "hour", "hours": "hour", "hr": "hour", "hrs": "hour",
	"day": "day", "days": "day",
	"week": "week", "weeks": "week",
	"month": "month", "months": "month",
	"file": "file", "files": "file",
	"test": "test", "tests": "test",
	"error": "error", "errors": "error",
	"warning": "warning", "warnings": "warning",
	"percent": "percent",
	"am":      "am", "pm": "pm",
	"byte": "byte", "bytes": "byte", "kb": "kb", "mb": "mb", "gb": "gb",
	"item": "item", "items": "item",
	"reply": "reply", "replies": "reply",
	"agent": "agent", "agents": "agent",
	"commit": "commit", "commits": "commit",
	"line": "line", "lines": "line",
	"step": "step", "steps": "step",
	"check": "check", "checks": "check",
	"retry": "retry", "retries": "retry",
	"attempt": "attempt", "attempts": "attempt",
	"ms": "ms",
}

func numbersWithUnitsOf(ts []string) []numUnit {
	var out []numUnit
	for i, t := range ts {
		if !isNumberToken(t) {
			continue
		}
		norm := t
		if t2 := strings.TrimLeft(t, "0"); t2 != "" && t2[0] != '.' {
			norm = t2
		} else if t2 == "" {
			norm = "0"
		}
		unit := ""
		if i+1 < len(ts) {
			if u, ok := knownUnits[ts[i+1]]; ok {
				unit = u
			}
		}
		out = append(out, numUnit{num: norm, unit: unit})
	}
	return out
}

func numbersAndUnitsMatch(bodyToks, clauseToks []string) bool {
	want := numbersWithUnitsOf(bodyToks)
	got := numbersWithUnitsOf(clauseToks)
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i].num != got[i].num {
			return false
		}
		if want[i].unit != "" && want[i].unit != got[i].unit {
			return false
		}
	}
	return true
}

// stopWords are function/attribution words excluded from distinguishing entity
// matching so natural phrasing ("The garden planner picked basil for the
// window") verifies cleanly.
var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "for": true, "to": true, "of": true,
	"in": true, "on": true, "at": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "it": true,
	"its": true, "that": true, "this": true, "these": true, "those": true,
	"with": true, "from": true, "by": true, "as": true, "we": true,
	"you": true, "they": true, "i": true, "my": true, "your": true,
	"our": true, "their": true, "he": true, "she": true, "his": true,
	"her": true, "said": true, "says": true, "say": true, "picked": true,
	"chose": true, "answered": true, "replied": true, "about": true,
	"regarding": true, "here": true, "there": true, "have": true, "has": true,
	"had": true, "do": true, "does": true, "did": true, "and": true,
	"or": true, "project": true, "request": true, "reply": true, "replies": true,
}

func contentTokenSet(ts []string) map[string]bool {
	out := make(map[string]bool)
	for _, t := range ts {
		if len(t) <= 1 || isNumberToken(t) || stopWords[t] {
			continue
		}
		if _, isPol := polarityWords[t]; isPol || negContractions[t] {
			continue
		}
		if _, isOut := outcomeWords[t]; isOut {
			continue
		}
		if _, isMod := commitmentModalWords[t]; isMod {
			continue
		}
		if uncertaintyWords[t] || correctionWords[t] {
			continue
		}
		if _, isExc := exceptionWords[t]; isExc {
			continue
		}
		out[t] = true
	}
	return out
}

func tokenSet(ts []string) map[string]bool {
	out := make(map[string]bool, len(ts))
	for _, t := range ts {
		out[t] = true
	}
	return out
}
