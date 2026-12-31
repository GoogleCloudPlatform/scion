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
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// VerifyReason says why a synthesis transcript was rejected. It is a fixed
// vocabulary so it is safe to log; the transcript text itself is never
// returned or logged by this package.
type VerifyReason string

const (
	VerifyOK       VerifyReason = ""
	VerifyMissing  VerifyReason = "transcript_missing"
	VerifyPartial  VerifyReason = "transcript_partial"
	VerifyDense    VerifyReason = "transcript_dense"
	VerifyMismatch VerifyReason = "transcript_mismatch"
)

// minMatchPercent is the minimum share of tokens (in both directions) that
// must line up, in order, between approved text and transcript. Numbers are
// held to an exact match regardless.
const minMatchPercent = 90

// VerifyTranscript checks the transcript a synthesis provider reported for
// buffered audio against the approved spoken text, before the audio is
// released. It fails closed: any reason other than VerifyOK means the audio
// must be withheld.
//
// A transcript is evidence, not proof, of audio fidelity: it is produced by
// the provider (usually a recognizer over its own output) and a matching
// transcript does not establish that the audio says the same thing. This
// check only narrows the unchecked cases.
//
// Harmless normalization is tolerated: casing, punctuation, whitespace,
// "p.m." versus "PM", digit grouping, and spoken number wording ("forty
// seven" versus "47", "three fifteen" versus "3:15"). Numbers must match
// exactly, so meaningful figures are neither dropped nor altered.
func VerifyTranscript(approved, transcript string) VerifyReason {
	wantText := tokenizeWithKeys(approved)
	gotText := tokenizeWithKeys(transcript)
	want := wantText.tokens
	got := gotText.tokens
	if len(got) == 0 {
		return VerifyMissing
	}
	if !Speakable(transcript) {
		return VerifyDense
	}
	if len(want) == 0 {
		return VerifyMismatch
	}
	exactWant, exactGot := wantText.exactTokens(approved), gotText.exactTokens(transcript)
	if !numbersEqual(want, got) ||
		!numericSignsMatch(want, got, wantText.signKeys, gotText.signKeys) ||
		!slices.Equal(valueUnitsOf(exactWant), valueUnitsOf(exactGot)) ||
		!slices.Equal(polarityOf(want), polarityOf(got)) {
		return VerifyMismatch
	}
	endsDiffer := got[0] != want[0] || got[len(got)-1] != want[len(want)-1]
	for _, f := range []func([]string) []string{outcomeOf, meridiemOf, magnitudeOf} {
		w, g := f(want), f(got)
		if slices.Equal(w, g) {
			continue
		}
		// A marker lost to truncation at an end is left to the partial
		// checks below, which never accept a transcript whose ends differ.
		if endsDiffer && len(g) < len(w) &&
			(slices.Equal(g, w[:len(g)]) || slices.Equal(g, w[len(w)-len(g):])) {
			continue
		}
		return VerifyMismatch
	}
	if wz, gz := timezoneOf(exactWant), timezoneOf(exactGot); !slices.Equal(wz, gz) {
		if !endsDiffer || len(gz) >= len(wz) ||
			(!slices.Equal(gz, wz[:len(gz)]) && !slices.Equal(gz, wz[len(wz)-len(gz):])) {
			return VerifyMismatch
		}
	}
	if wz, gz := valueZonesOf(exactWant), valueZonesOf(exactGot); !slices.Equal(wz, gz) {
		if !endsDiffer || !trailingZoneTruncated(exactWant, wz, gz) {
			return VerifyMismatch
		}
	}
	lcs := lcsLen(want, got)
	if lcs*100 < minMatchPercent*len(want) {
		if len(got) < len(want) && lcs*100 >= minMatchPercent*len(got) {
			return VerifyPartial
		}
		return VerifyMismatch
	}
	if lcs*100 < minMatchPercent*len(got) {
		return VerifyMismatch
	}
	// Truncation at either end can hide inside the tolerance on long text.
	if endsDiffer {
		return VerifyPartial
	}
	if !ownerRepoBindingsMatchText(wantText, gotText) ||
		!editsAllowedWithAllKeysAndTexts(
			wantText, gotText,
			want, got,
			wantText.spanKeys, gotText.spanKeys,
			wantText.homographKeys, gotText.homographKeys,
			wantText.signKeys, gotText.signKeys,
			wantText.negKeys, gotText.negKeys,
			wantText.meridiemKeys, gotText.meridiemKeys,
			wantText.wholeKeys, gotText.wholeKeys,
			wantText.decimalKeys, gotText.decimalKeys,
			wantText.issueKeys, gotText.issueKeys,
			wantText.singleHashKeys, gotText.singleHashKeys,
		) {
		return VerifyMismatch
	}
	return VerifyOK
}

var (
	onesWords = map[string]int{
		"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
		"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10, "eleven": 11,
		"twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
		"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19,
	}
	tensWords = map[string]int{
		"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
		"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90,
	}
)

// tokenizedText holds normalized tokens and every parallel per-token key slice
// produced by a single shared tokenization and number-folding pass. All key
// slices have the exact same length as tokens by construction.
type tokenizedText struct {
	tokens         []string
	spanKeys       []string
	homographKeys  []string
	signKeys       []string
	negKeys        []string
	meridiemKeys   []string
	wholeKeys      []string
	decimalKeys    []string
	issueKeys      []string
	singleHashKeys []string
	rs             []rune
	tokStarts      []int
	tokEnds        []int
	spans          []ownerRepoSpan
	exactText      string
}

func (t tokenizedText) exactTokens(orig string) []string {
	if t.exactText != "" {
		return exactTokens(t.exactText)
	}
	return exactTokens(orig)
}

// tokenizeWithKeys runs one unified raw-token, key-extraction, and number-
// folding pass over s so tokens, owner/repo span keys, homograph keys, and raw
// unary numeric sign keys stay 1:1 aligned by construction.
func tokenizeWithKeys(s string) tokenizedText {
	clean := stripPrivate(s)
	type fieldRange struct {
		start, end       int
		spanKey          string
		isSpan           bool
		singleHashKey    string
		isSingleHash     bool
		splitCommaBefore int
	}
	var rs []rune
	var fields []fieldRange
	for i := 0; i < len(clean); {
		r, size := utf8.DecodeRuneInString(clean[i:])
		if unicode.IsSpace(r) {
			j := i + size
			for j < len(clean) {
				r2, sz2 := utf8.DecodeRuneInString(clean[j:])
				if !unicode.IsSpace(r2) {
					break
				}
				j += sz2
			}
			rs = append(rs, []rune(strings.ToLower(clean[i:j]))...)
			i = j
			continue
		}
		j := i + size
		for j < len(clean) {
			r2, sz2 := utf8.DecodeRuneInString(clean[j:])
			if unicode.IsSpace(r2) {
				break
			}
			j += sz2
		}
		field := clean[i:j]
		start := len(rs)
		rs = append(rs, []rune(strings.ToLower(field))...)
		end := len(rs)
		key, ok := parseOwnerRepoField(field)
		if ok {
			fields = append(fields, fieldRange{
				start:            start,
				end:              end,
				spanKey:          key,
				isSpan:           true,
				splitCommaBefore: -1,
			})
		} else if singleHashKey, isSingleHash := parseSingleSegmentHashField(field); isSingleHash {
			fields = append(fields, fieldRange{
				start:            start,
				end:              end,
				singleHashKey:    singleHashKey,
				isSingleHash:     true,
				splitCommaBefore: -1,
			})
		} else if strings.ContainsRune(field, '#') && strings.ContainsRune(field, ',') {
			if subFields, hasSingleHash := splitSingleHashCommaField(rs, start, end); hasSingleHash {
				for _, sf := range subFields {
					fields = append(fields, fieldRange{
						start:            sf.start,
						end:              sf.end,
						singleHashKey:    sf.singleHashKey,
						isSingleHash:     sf.isSingleHash,
						splitCommaBefore: sf.splitCommaBefore,
					})
				}
			} else {
				fields = append(fields, fieldRange{start: start, end: end, splitCommaBefore: -1})
			}
		} else {
			fields = append(fields, fieldRange{start: start, end: end, splitCommaBefore: -1})
		}
		i = j
	}

	var toks []string
	var spanKeys []string
	var homKeys []string
	var signKeys []string
	var negKeys []string
	var meridiemKeys []string
	var wholeKeys []string
	var decimalKeys []string
	var issueKeys []string
	var singleHashKeys []string
	var tokStarts []int
	var tokEnds []int
	var exactEdits []exactRuneEdit
	var spans []ownerRepoSpan

	var pendingRaw []string
	var pendingHom []string
	var pendingSign []string
	var pendingNeg []string
	var pendingStart []int
	var pendingEnd []int
	flushPending := func() {
		if len(pendingRaw) == 0 {
			return
		}
		pendingSpan := make([]string, len(pendingRaw))
		fToks, fSpan, fHom, fSign, fNeg, fMerid, fWhole, fDec, fIssue, fStarts, fEnds, fEdits := foldTokensWithKeysInternal(pendingRaw, pendingSpan, pendingHom, pendingSign, pendingNeg, rs, pendingStart, pendingEnd, true)
		toks = append(toks, fToks...)
		spanKeys = append(spanKeys, fSpan...)
		homKeys = append(homKeys, fHom...)
		signKeys = append(signKeys, fSign...)
		negKeys = append(negKeys, fNeg...)
		meridiemKeys = append(meridiemKeys, fMerid...)
		wholeKeys = append(wholeKeys, fWhole...)
		decimalKeys = append(decimalKeys, fDec...)
		issueKeys = append(issueKeys, fIssue...)
		singleHashKeys = append(singleHashKeys, make([]string, len(fToks))...)
		tokStarts = append(tokStarts, fStarts...)
		tokEnds = append(tokEnds, fEnds...)
		exactEdits = append(exactEdits, fEdits...)
		pendingRaw = pendingRaw[:0]
		pendingHom = pendingHom[:0]
		pendingSign = pendingSign[:0]
		pendingNeg = pendingNeg[:0]
		pendingStart = pendingStart[:0]
		pendingEnd = pendingEnd[:0]
	}

	var prevMeta standaloneFieldMeta
	prevPendingIdx := -1
	for idx, f := range fields {
		if f.splitCommaBefore >= 0 {
			flushPending()
			prevMeta = standaloneFieldMeta{}
			prevPendingIdx = -1
			exactEdits = append(exactEdits, exactRuneEdit{
				start:       f.splitCommaBefore,
				end:         f.splitCommaBefore + 1,
				replacement: ", ",
			})
		}
		fieldRaw, fieldHom, fieldSign, fieldNeg, fieldMeta, fieldStart, fieldEnd := rawTokensInRange(rs, f.start, f.end)
		if f.isSpan {
			flushPending()
			prevMeta = standaloneFieldMeta{}
			prevPendingIdx = -1
			fieldSpan := make([]string, len(fieldRaw))
			for i := range fieldSpan {
				fieldSpan[i] = f.spanKey
			}
			fToks, fSpan, fHom, fSign, fNeg := foldTokensWithNegKeys(fieldRaw, fieldSpan, fieldHom, fieldSign, fieldNeg)
			spanStartIdx := len(toks)
			toks = append(toks, fToks...)
			spanKeys = append(spanKeys, fSpan...)
			homKeys = append(homKeys, fHom...)
			signKeys = append(signKeys, fSign...)
			negKeys = append(negKeys, fNeg...)
			meridiemKeys = append(meridiemKeys, make([]string, len(fToks))...)
			wholeKeys = append(wholeKeys, make([]string, len(fToks))...)
			decimalKeys = append(decimalKeys, make([]string, len(fToks))...)
			for range fToks {
				tokStarts = append(tokStarts, -1)
				tokEnds = append(tokEnds, -1)
			}
			fieldIssue := make([]string, len(fToks))
			hasHash := strings.Contains(f.spanKey, "#")
			if len(fToks) > 0 && hasHash {
				if isCanonicalPositiveASCIIDigits(fToks[len(fToks)-1]) {
					fieldIssue[len(fToks)-1] = issueKeyRepoHash
				} else {
					fieldIssue[len(fToks)-1] = issueKeyRepoHashZero
				}
			}
			issueKeys = append(issueKeys, fieldIssue...)
			singleHashKeys = append(singleHashKeys, make([]string, len(fToks))...)
			if len(fToks) > 0 {
				slashIdx := -1
				for ri := f.start; ri < f.end; ri++ {
					if rs[ri] == '/' {
						slashIdx = ri
						break
					}
				}
				ownerTokCount := 0
				if slashIdx > f.start {
					ownerRaw, ownerHom, ownerSign, ownerNeg, _, _, _ := rawTokensInRange(rs, f.start, slashIdx)
					ownerSpan := make([]string, len(ownerRaw))
					for i := range ownerSpan {
						ownerSpan[i] = f.spanKey
					}
					oToks, _, _, _, _ := foldTokensWithNegKeys(ownerRaw, ownerSpan, ownerHom, ownerSign, ownerNeg)
					ownerTokCount = len(oToks)
				}
				spans = append(spans, ownerRepoSpan{
					key:         f.spanKey,
					tokens:      fToks,
					startIdx:    spanStartIdx,
					ownerTokens: ownerTokCount,
					hasHash:     hasHash,
				})
			}
			continue
		}
		if f.isSingleHash {
			flushPending()
			prevMeta = standaloneFieldMeta{}
			prevPendingIdx = -1
			fieldSpan := make([]string, len(fieldRaw))
			fToks, fSpan, fHom, fSign, fNeg := foldTokensWithNegKeys(fieldRaw, fieldSpan, fieldHom, fieldSign, fieldNeg)
			toks = append(toks, fToks...)
			spanKeys = append(spanKeys, fSpan...)
			homKeys = append(homKeys, fHom...)
			signKeys = append(signKeys, fSign...)
			negKeys = append(negKeys, fNeg...)
			meridiemKeys = append(meridiemKeys, make([]string, len(fToks))...)
			wholeKeys = append(wholeKeys, make([]string, len(fToks))...)
			decimalKeys = append(decimalKeys, make([]string, len(fToks))...)
			issueKeys = append(issueKeys, make([]string, len(fToks))...)
			fieldSingleHash := make([]string, len(fToks))
			for i := range fieldSingleHash {
				fieldSingleHash[i] = f.singleHashKey
			}
			singleHashKeys = append(singleHashKeys, fieldSingleHash...)
			for range fToks {
				tokStarts = append(tokStarts, -1)
				tokEnds = append(tokEnds, -1)
			}
			continue
		}
		if fieldMeta.word == "cannot" && fieldMeta.leadingProseOK && fieldMeta.trailingProseOK {
			fieldNeg[0] = negKeyExpanded
		} else if fieldMeta.word == "not" && fieldMeta.noLeading && fieldMeta.trailingProseOK &&
			idx > 0 && !fields[idx-1].isSpan && prevPendingIdx >= 0 &&
			negativeExpandedAuxiliaries[prevMeta.word] &&
			prevMeta.leadingProseOK && prevMeta.noTrailing &&
			isHorizontalSpaceRange(rs, fields[idx-1].end, f.start) {
			pendingNeg[prevPendingIdx] = negKeyExpanded
			fieldNeg[0] = negKeyExpanded
		}
		pendingRaw = append(pendingRaw, fieldRaw...)
		pendingHom = append(pendingHom, fieldHom...)
		pendingSign = append(pendingSign, fieldSign...)
		pendingNeg = append(pendingNeg, fieldNeg...)
		pendingStart = append(pendingStart, fieldStart...)
		pendingEnd = append(pendingEnd, fieldEnd...)
		if len(fieldNeg) == 1 && fieldMeta.word != "" {
			prevMeta = fieldMeta
			prevPendingIdx = len(pendingNeg) - 1
		} else {
			prevMeta = standaloneFieldMeta{}
			prevPendingIdx = -1
		}
	}
	flushPending()

	exactText := ""
	if len(exactEdits) > 0 {
		exactText = applyExactRuneEdits(rs, exactEdits)
	}

	return tokenizedText{
		tokens:         toks,
		spanKeys:       spanKeys,
		homographKeys:  homKeys,
		signKeys:       signKeys,
		negKeys:        negKeys,
		meridiemKeys:   meridiemKeys,
		wholeKeys:      wholeKeys,
		decimalKeys:    decimalKeys,
		issueKeys:      issueKeys,
		singleHashKeys: singleHashKeys,
		rs:             rs,
		tokStarts:      tokStarts,
		tokEnds:        tokEnds,
		spans:          spans,
		exactText:      exactText,
	}
}

// tokenize lowercases text, drops punctuation, splits clock times and
// numbers apart from words, and folds spoken number words into digits.
func tokenize(s string) []string {
	return tokenizeWithKeys(s).tokens
}

// apostropheHomographWords lists folded (apostrophe-stripped) tokens whose
// plain and apostrophe-bearing English forms are distinct words with different
// meanings. VerifyTranscript guards these per occurrence before apostrophe
// stripping collapses them.
var apostropheHomographWords = map[string]bool{
	"its":   true, // its vs it's
	"well":  true, // well vs we'll
	"were":  true, // were vs we're
	"shell": true, // shell vs she'll
	"lets":  true, // lets vs let's
	"id":    true, // ID vs I'd
	"ill":   true, // ill vs I'll
	"cant":  true, // cant vs can't
	"wont":  true, // wont vs won't
}

// negativeContractionExpansions is the closed 17-form table of whole-word
// English negative contractions expanded in VerifyTranscript before apostrophe
// stripping. "can't" maps to the single token ["cannot"] so it pairs strictly
// with "cannot" and preserves the hold on spaced "can not" (which can affirm
// ability in "can not only X but also Y"). Every entry requires a real ASCII
// (') or Unicode right single quotation (’, U+2019) apostrophe.
var negativeContractionExpansions = map[string][]string{
	"didn't":    {"did", "not"},
	"don't":     {"do", "not"},
	"doesn't":   {"does", "not"},
	"isn't":     {"is", "not"},
	"aren't":    {"are", "not"},
	"wasn't":    {"was", "not"},
	"weren't":   {"were", "not"},
	"hasn't":    {"has", "not"},
	"haven't":   {"have", "not"},
	"hadn't":    {"had", "not"},
	"won't":     {"will", "not"},
	"can't":     {"cannot"},
	"wouldn't":  {"would", "not"},
	"couldn't":  {"could", "not"},
	"shouldn't": {"should", "not"},
	"mustn't":   {"must", "not"},
	"needn't":   {"need", "not"},
}

const (
	negKeyContracted = "c"
	negKeyExpanded   = "e"
)

// negativeExpandedAuxiliaries lists the 16 auxiliary words that pair with a
// horizontally-separated standalone prose "not" to form the expanded side of
// the two-token entries in negativeContractionExpansions. "can" is deliberately
// omitted to preserve the spaced "can not" hold.
var negativeExpandedAuxiliaries = map[string]bool{
	"did":    true,
	"do":     true,
	"does":   true,
	"is":     true,
	"are":    true,
	"was":    true,
	"were":   true,
	"has":    true,
	"have":   true,
	"had":    true,
	"will":   true,
	"would":  true,
	"could":  true,
	"should": true,
	"must":   true,
	"need":   true,
}

type standaloneFieldMeta struct {
	word            string
	leadingProseOK  bool
	trailingProseOK bool
	noLeading       bool
	noTrailing      bool
}

func isContractionLeadingProsePunct(r rune) bool {
	switch r {
	case '"', '\'', '\u201c', '\u2018', '(', '[':
		return true
	}
	return false
}

func isContractionTrailingProsePunct(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', '\u2026', '"', '\'', '\u201d', '\u2019', ')', ']':
		return true
	}
	return false
}

func allLeadingProsePunct(rs []rune, start, curStart int) bool {
	for i := start; i < curStart; i++ {
		if !isContractionLeadingProsePunct(rs[i]) {
			return false
		}
	}
	return true
}

func allTrailingProsePunct(rs []rune, curEnd, end int) bool {
	for i := curEnd; i < end; i++ {
		if !isContractionTrailingProsePunct(rs[i]) {
			return false
		}
	}
	return true
}

func isHorizontalSpaceRange(rs []rune, start, end int) bool {
	if start >= end {
		return false
	}
	for i := start; i < end; i++ {
		if !isHorizontalSpace(rs[i]) {
			return false
		}
	}
	return true
}

// isStandaloneProseContraction reports whether rs[curStart:curEnd] within the
// whitespace-delimited field rs[start:end] is an uncorrupted contiguous whole
// word (no internal punctuation was stripped, e.g. "do.n't") surrounded only
// by ordinary prose punctuation (protecting identifier/code contexts such as
// @can't, #can't, can't#123, can't@host, can’t:job, can't+build, can't.1,
// can't=1, won't/ship, don't-merge, don't_retry, ptone/can't).
func isStandaloneProseContraction(rs []rune, start, end, curStart, curEnd, aposLen int) bool {
	if curStart < start || curEnd-curStart != aposLen {
		return false
	}
	return allLeadingProsePunct(rs, start, curStart) && allTrailingProsePunct(rs, curEnd, end)
}

func isNumberWord(t string) bool {
	if _, ok := onesWords[t]; ok {
		return true
	}
	_, ok := tensWords[t]
	return ok
}

func isOpeningDelimiter(r rune) bool {
	switch r {
	case '(', '[', '{', '"', '\'', '\u201c', '\u2018', '`':
		return true
	}
	return false
}

func isSignRune(r rune) bool {
	return r == '-' || r == '+' || r == '\u2212'
}

// hasOnlyOpeningDelimitersBefore reports whether the leading prefix of the
// whitespace-delimited field before rs[pos] consists exclusively of opening
// delimiters (rejecting identifier prefixes hidden behind delimiters such as
// "#(5%)" or "foo(5%)").
func hasOnlyOpeningDelimitersBefore(rs []rune, pos int) bool {
	for i := pos - 1; i >= 0; i-- {
		if unicode.IsSpace(rs[i]) {
			return true
		}
		if !isOpeningDelimiter(rs[i]) {
			return false
		}
	}
	return true
}

// hasAmbiguousWrapperBefore reports whether looking backwards from rs[pos]
// across any sequence of opening delimiters and horizontal whitespace (without
// crossing line breaks) encounters at least one opening delimiter preceded by
// a sign ('-', '+', U+2212) or by a non-delimiter prefix attached directly to
// an opening delimiter (such as "#( 5%)" or "-( (5%) )").
func hasAmbiguousWrapperBefore(rs []rune, pos int) bool {
	k := pos - 1
	sawDelim := false
	for k >= 0 && (isOpeningDelimiter(rs[k]) || isHorizontalSpace(rs[k])) {
		if isOpeningDelimiter(rs[k]) {
			sawDelim = true
		}
		k--
	}
	if !sawDelim || k < 0 {
		return false
	}
	if isSignRune(rs[k]) {
		return true
	}
	return !unicode.IsSpace(rs[k]) && k+1 < pos && isOpeningDelimiter(rs[k+1])
}

// hasStandaloneLeftBoundary reports whether a numeric token starting at
// rs[start] has a standalone left boundary (start of text, whitespace, or an
// unsigned opening delimiter prefix), allowing an optional unary sign (-, +,
// U+2212) with optional horizontal whitespace between the sign and the number.
// Identifier prefixes (#5, @5, #(5), build-5, foo_5, org/75, item:5), signed
// opening wrappers (- (five percent), + (5 percent), − ((5%)), -( (5%) )),
// currency prefixes ($5), leading dots/commas (.5, ,100), and compact hyphen
// ranges (5-10) return false.
func hasStandaloneLeftBoundary(rs []rune, start int) bool {
	if start <= 0 {
		return true
	}
	prev := rs[start-1]
	if unicode.IsSpace(prev) || isOpeningDelimiter(prev) {
		if isOpeningDelimiter(prev) && !hasOnlyOpeningDelimitersBefore(rs, start) {
			return false
		}
		if hasAmbiguousWrapperBefore(rs, start) {
			return false
		}
		if isHorizontalSpace(prev) {
			k := start - 1
			for k >= 0 && isHorizontalSpace(rs[k]) {
				k--
			}
			if k >= 0 && isSignRune(rs[k]) && hasAmbiguousWrapperBefore(rs, k) {
				return false
			}
		}
		return true
	}
	k := start - 1
	for k >= 0 && isHorizontalSpace(rs[k]) {
		k--
	}
	if k < 0 {
		return false
	}
	switch rs[k] {
	case '-', '+', '\u2212':
		if unarySignBefore(rs, start) == "" {
			return false
		}
		if !hasOnlyOpeningDelimitersBefore(rs, k) {
			return false
		}
		return !hasAmbiguousWrapperBefore(rs, k)
	default:
		return false
	}
}

// hasValidRawNumericSpan reports whether rs[start:end] is a valid raw numeric
// literal for standalone percentage folding before comma stripping: either a
// plain ASCII integer/decimal (^\d+(\.\d+)?$) or a properly thousands-grouped
// ASCII integer/decimal without leading-zero groups (^[1-9]\d{0,2}(,\d{3})+(\.\d+)?$).
// Rejects comma fractions ("7,5", "0,5", "10,25"), leading-zero thousands
// groups ("0,125", "00,125", "0,000", "0,125.5"), malformed groups ("1,00",
// "12,34", "1234,567", "1,23.4"), mixed decimal/grouping errors ("1.000,5"),
// and version/unit tokens.
func hasValidRawNumericSpan(rs []rune, start, end int) bool {
	if start < 0 || end <= start || end > len(rs) {
		return false
	}
	span := rs[start:end]
	dotIdx := -1
	hasComma := false
	for i, r := range span {
		switch {
		case r >= '0' && r <= '9':
		case r == '.':
			if dotIdx >= 0 {
				return false
			}
			dotIdx = i
		case r == ',':
			if dotIdx >= 0 {
				return false
			}
			hasComma = true
		default:
			return false
		}
	}
	intPart := span
	if dotIdx >= 0 {
		intPart = span[:dotIdx]
		fracPart := span[dotIdx+1:]
		if len(intPart) == 0 || len(fracPart) == 0 {
			return false
		}
	}
	if !hasComma {
		return len(intPart) > 0
	}
	if intPart[0] < '1' || intPart[0] > '9' {
		return false
	}
	groupLen := 0
	firstGroup := true
	for _, r := range intPart {
		if r == ',' {
			if firstGroup {
				if groupLen < 1 || groupLen > 3 {
					return false
				}
				firstGroup = false
			} else {
				if groupLen != 3 {
					return false
				}
			}
			groupLen = 0
		} else {
			groupLen++
		}
	}
	return !firstGroup && groupLen == 3
}

// hasContiguousRawSpelling reports whether rs[start:end] matches want rune-for-
// rune with zero stripped internal punctuation (such as '.' or '\” inside
// "fi.ve", "per.cent", "per'cent", "se.venty", or "hun.dred").
func hasContiguousRawSpelling(rs []rune, start, end int, want string) bool {
	if start < 0 || end < start || end > len(rs) {
		return false
	}
	if end-start != len(want) {
		return false
	}
	for i := 0; i < len(want); i++ {
		if rs[start+i] != rune(want[i]) {
			return false
		}
	}
	return true
}

// isValidCompoundNumberGap reports whether the raw runes between two folded
// number words (e.g. "seventy-five", "seventy five", "one hundred") are a
// single hyphen or one or more horizontal spaces (never newlines or other
// punctuation).
func isValidCompoundNumberGap(rs []rune, endA, startB int) bool {
	if endA > startB || startB > len(rs) {
		return false
	}
	gap := rs[endA:startB]
	if len(gap) == 0 {
		return false
	}
	if len(gap) == 1 && gap[0] == '-' {
		return true
	}
	for _, r := range gap {
		if !isHorizontalSpace(r) {
			return false
		}
	}
	return true
}

// isStandalonePercentGap reports whether the raw runes between the end of a
// standalone numeric token and the start of "%" or "percent" consist solely of
// horizontal whitespace (0+ for "%", 1+ for "percent"), blocking newlines and
// any intervening punctuation.
func isStandalonePercentGap(rs []rune, prevEnd, curStart int, requireSpace bool) bool {
	if prevEnd < 0 || prevEnd > curStart || curStart > len(rs) {
		return false
	}
	if requireSpace && curStart == prevEnd {
		return false
	}
	for _, r := range rs[prevEnd:curStart] {
		if !isHorizontalSpace(r) {
			return false
		}
	}
	return true
}

func isTrailingPercentPunctuation(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', ')', ']', '}', '"', '\'', '\u201d', '\u2019', '\u2014', '\u2013', '\u2026':
		return true
	}
	return false
}

// hasStandalonePercentRightBoundary reports whether the entire trailing suffix
// of the whitespace-delimited field after "%" or "percent" (rs[end:] up to the
// next whitespace or end-of-text) consists exclusively of ordinary sentence or
// closing punctuation. Rejects double "%%", direct identifier attachments
// ("5%foo", "5%/sec", "5%_rate", "5%#", "5%@x"), and punctuation hiding
// identifier attachment in the same field ("5 percent:#", "5 percent.com",
// "5 percent.1", "5 percent,1", "5 percent:job", "5 percent./foo").
func hasStandalonePercentRightBoundary(rs []rune, end int) bool {
	for i := end; i < len(rs); i++ {
		r := rs[i]
		if unicode.IsSpace(r) {
			return true
		}
		if !isTrailingPercentPunctuation(r) {
			return false
		}
	}
	return true
}

// numericCommaSpanStrip validates the entire contiguous numeric/alphanumeric
// span enclosing a digit-adjacent comma at rs[commaIdx] within rs[start:end].
// It returns the exclusive end index of the span and whether commas inside
// that span may be stripped as valid thousands grouping. Trailing sentence
// punctuation (e.g. "1,000.", "1,000,") and leading prose punctuation (including
// multi-dot ellipses such as "Wait...1,000") are excluded from the span; a
// single leading decimal point (e.g. ".1,000", "-.1,000"), internal
// repeated/mixed separators (e.g. "1,,2", "1,000,,000", "1,234,56",
// "1.000,5", "1,000.5.6"), and attached letters (e.g. "v1,000", "1,000a")
// are included so the entire span is validated once without stripping a
// valid-looking prefix or fractional digits.
func numericCommaSpanStrip(rs []rune, start, end, commaIdx int) (int, bool) {
	spanStart := commaIdx
	for spanStart > start {
		prev := rs[spanStart-1]
		if unicode.IsLetter(prev) || unicode.IsDigit(prev) {
			spanStart--
			continue
		}
		if prev == ',' || prev == '.' {
			k := spanStart - 1
			for k > start && (rs[k-1] == ',' || rs[k-1] == '.') {
				k--
			}
			if k > start && (unicode.IsDigit(rs[k-1]) || (unicode.IsLetter(rs[k-1]) && spanStart-k == 1)) {
				spanStart = k - 1
				continue
			}
			if prev == '.' && (spanStart-1 == start || rs[spanStart-2] != '.') {
				spanStart--
				break
			}
		}
		break
	}
	spanEnd := commaIdx + 1
	for spanEnd < end {
		next := rs[spanEnd]
		if unicode.IsLetter(next) || unicode.IsDigit(next) {
			spanEnd++
			continue
		}
		if next == ',' || next == '.' {
			k := spanEnd + 1
			for k < end && (rs[k] == ',' || rs[k] == '.') {
				k++
			}
			if k < end && (unicode.IsDigit(rs[k]) || (unicode.IsLetter(rs[k]) && k-spanEnd == 1)) {
				spanEnd = k + 1
				continue
			}
		}
		break
	}
	return spanEnd, hasValidRawNumericSpan(rs, spanStart, spanEnd)
}

func rawTokensInRange(rs []rune, start, end int) ([]string, []string, []string, []string, standaloneFieldMeta, []int, []int) {
	var raw []string
	var homographKeys []string
	var signKeys []string
	var negKeys []string
	var meta standaloneFieldMeta
	var tokStart []int
	var tokEnd []int
	tokenCount := 0
	var cur []rune
	var curApos []rune
	curStart := -1
	curEnd := -1
	flush := func() {
		if len(cur) > 0 {
			tok := string(cur)
			aposTok := string(curApos)
			if expanded, ok := negativeContractionExpansions[aposTok]; ok &&
				isStandaloneProseContraction(rs, start, end, curStart, curEnd, len(curApos)) {
				for _, et := range expanded {
					raw = append(raw, et)
					tokStart = append(tokStart, curStart)
					tokEnd = append(tokEnd, curEnd)
					if apostropheHomographWords[et] {
						homographKeys = append(homographKeys, et)
					} else {
						homographKeys = append(homographKeys, "")
					}
					signKeys = append(signKeys, "")
					negKeys = append(negKeys, negKeyContracted)
				}
				meta = standaloneFieldMeta{}
			} else {
				raw = append(raw, tok)
				tokStart = append(tokStart, curStart)
				tokEnd = append(tokEnd, curEnd)
				if apostropheHomographWords[tok] {
					homographKeys = append(homographKeys, aposTok)
				} else {
					homographKeys = append(homographKeys, "")
				}
				if (isNumberToken(tok) || isNumberWord(tok)) && curStart >= 0 {
					signKeys = append(signKeys, unarySignBefore(rs, curStart))
				} else {
					signKeys = append(signKeys, "")
				}
				negKeys = append(negKeys, "")
				if tokenCount == 0 && aposTok == tok && curStart >= start && curEnd-curStart == len(cur) {
					meta = standaloneFieldMeta{
						word:            tok,
						leadingProseOK:  allLeadingProsePunct(rs, start, curStart),
						trailingProseOK: allTrailingProsePunct(rs, curEnd, end),
						noLeading:       curStart == start,
						noTrailing:      curEnd == end,
					}
				} else {
					meta = standaloneFieldMeta{}
				}
			}
			tokenCount++
			cur = cur[:0]
			curApos = curApos[:0]
			curStart = -1
			curEnd = -1
		}
	}
	const (
		commaSpanFlush = iota
		commaSpanStrip
		commaSpanKeep
	)
	commaSpanEnd := -1
	commaSpanMode := commaSpanFlush
	for i := start; i < end; i++ {
		r := rs[i]
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if len(cur) == 0 {
				curStart = i
			}
			cur = append(cur, r)
			curApos = append(curApos, r)
			curEnd = i + 1
		case (r == '\'' || r == '’') && i > start && i+1 < end &&
			unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1]):
			// Folded token strips the apostrophe ("it's" -> "its"), while
			// curApos keeps a normalized ASCII apostrophe so homograph pairs
			// remain distinguishable per occurrence.
			curApos = append(curApos, '\'')
		case r == '.' && i > start && i+1 < end &&
			unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1]):
			// "p.m." -> "pm", "i.d." -> "id"
		case r == ',' && i > start && i+1 < end &&
			(unicode.IsDigit(rs[i-1]) || rs[i-1] == ',') &&
			(unicode.IsDigit(rs[i+1]) || rs[i+1] == ','):
			// 1,000 -> 1000 only when the entire enclosing numeric span has
			// valid thousands grouping; malformed commas (including repeated
			// commas between digits such as "1,,2" or "1,,234") stay intact
			// inside the token instead of being stripped or treated as
			// whitespace.
			if i >= commaSpanEnd {
				k := i + 1
				for k < end && rs[k] == ',' {
					k++
				}
				if len(cur) > 0 && unicode.IsDigit(rs[i-1]) && k < end && unicode.IsDigit(rs[k]) {
					var strip bool
					commaSpanEnd, strip = numericCommaSpanStrip(rs, start, end, i)
					if strip {
						commaSpanMode = commaSpanStrip
					} else {
						commaSpanMode = commaSpanKeep
					}
				} else {
					commaSpanEnd = k
					commaSpanMode = commaSpanFlush
				}
			}
			switch commaSpanMode {
			case commaSpanKeep:
				cur = append(cur, r)
				curApos = append(curApos, r)
				curEnd = i + 1
			case commaSpanFlush:
				flush()
			}
		case r == '.' && i > start && i+1 < end && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]):
			cur = append(cur, r) // decimals stay whole
			curApos = append(curApos, r)
			curEnd = i + 1
		case r == '%':
			flush()
			raw = append(raw, "%")
			homographKeys = append(homographKeys, "")
			signKeys = append(signKeys, "")
			negKeys = append(negKeys, "")
			tokStart = append(tokStart, i)
			tokEnd = append(tokEnd, i+1)
			meta = standaloneFieldMeta{}
			tokenCount++
		default:
			flush()
		}
	}
	flush()
	return raw, homographKeys, signKeys, negKeys, meta, tokStart, tokEnd
}

func isSignPrefixCurrency(r rune) bool {
	switch r {
	case '$', '€', '£', '¥':
		return true
	}
	return false
}

func isHorizontalSpace(r rune) bool {
	if !unicode.IsSpace(r) {
		return false
	}
	switch r {
	case '\n', '\r', '\v', '\f', '\u0085', '\u2028', '\u2029':
		return false
	}
	return true
}

// unarySignBefore inspects raw runes immediately preceding a numeric token at
// rs[start] and returns its canonical unary sign ("-", "+", or ""). Unicode
// minus (U+2212) is normalized to "-". Horizontal whitespace (including NBSP
// U+00A0 and narrow NBSP U+202F) between the sign, any supported currency
// prefix, and the number (or its leading decimal point) is tolerated without
// crossing line breaks. Infix signs preceded by a letter or digit (ranges like
// 5-10, ISO dates like 2026-12-29, hyphenated IDs like
// build-team-1/pr-1234/owner/repo-2, UTC/GMT offsets guarded by signedZoneAt)
// and spaced ASCII hyphen ranges between standalone numbers (5 - 10) return "".
func unarySignBefore(rs []rune, start int) string {
	k := start - 1
	if k >= 0 && rs[k] == '.' {
		k--
	}
	hadSpace := false
	for k >= 0 && isHorizontalSpace(rs[k]) {
		hadSpace = true
		k--
	}
	if k >= 0 && isSignPrefixCurrency(rs[k]) {
		k--
		for k >= 0 && isHorizontalSpace(rs[k]) {
			hadSpace = true
			k--
		}
	}
	if k < 0 {
		return ""
	}
	var sign string
	switch rs[k] {
	case '-', '\u2212':
		sign = "-"
	case '+':
		sign = "+"
	default:
		return ""
	}
	if k > 0 && (unicode.IsLetter(rs[k-1]) || unicode.IsDigit(rs[k-1])) {
		return ""
	}
	if hadSpace && rs[k] == '-' {
		p := k - 1
		for p >= 0 && isHorizontalSpace(rs[p]) {
			p--
		}
		if p >= 0 && unicode.IsDigit(rs[p]) {
			// Only treat "N - M" as a spaced range when the left operand is a
			// standalone number rather than an alphanumeric label like "Q1".
			q := p
			for q >= 0 && (unicode.IsDigit(rs[q]) ||
				((rs[q] == '.' || rs[q] == ',') && q > 0 && unicode.IsDigit(rs[q-1]))) {
				q--
			}
			if q < 0 || !unicode.IsLetter(rs[q]) {
				return ""
			}
		}
	}
	return sign
}

// numericSignsFromKeys extracts the canonical unary sign ("", "-", or "+") for
// each numeric occurrence in tokens, aligned 1:1 with numbersOf(tokens). It
// fails closed (ok=false) when len(signKeys) != len(tokens).
func numericSignsFromKeys(tokens, signKeys []string) ([]string, bool) {
	if len(signKeys) != len(tokens) {
		return nil, false
	}
	var signs []string
	for i, tok := range tokens {
		if isNumberToken(tok) {
			signs = append(signs, signKeys[i])
		}
	}
	return signs, true
}

func numericSignsMatch(want, got, wantSignKeys, gotSignKeys []string) bool {
	ws, wok := numericSignsFromKeys(want, wantSignKeys)
	gs, gok := numericSignsFromKeys(got, gotSignKeys)
	return wok && gok && slices.Equal(ws, gs)
}

// numericSignsOf returns the canonical unary sign ("", "-", or "+") for each
// numeric occurrence in s, aligned 1:1 with numbersOf(tokenize(s)).
func numericSignsOf(s string) []string {
	t := tokenizeWithKeys(s)
	signs, ok := numericSignsFromKeys(t.tokens, t.signKeys)
	if !ok {
		return nil
	}
	return signs
}

// foldNumbers turns runs of number words into digit tokens: tens followed by
// ones combine ("forty","seven" -> "47"); "hundred" multiplies. Anything else
// stays a separate number ("three","fifteen" -> "3","15").
func foldNumbers(in []string) []string {
	toks, _, _, _ := foldTokensWithKeys(in, nil, nil, nil)
	return toks
}

const (
	// Hour-only standalone 12-hour clock time ("3pm", "3 PM", "three p m"):
	meridiemKeyHourOnly       = "h"
	meridiemKeyHourOnlyPeriod = "m"
	// Hour+minutes standalone 12-hour clock time ("3:10pm", "3:10 PM", "three ten p m"):
	meridiemKeyHourMinHour   = "hm_h"
	meridiemKeyHourMinMin    = "hm_m"
	meridiemKeyHourMinPeriod = "hm_p"
	// Hour-only standalone 12-hour clock time expressed with a day-part phrase
	// ("9 in the morning", "3 in the afternoon", "8 in the evening"):
	meridiemKeyDayPartMorning   = "dp_morning"
	meridiemKeyDayPartAfternoon = "dp_afternoon"
	meridiemKeyDayPartEvening   = "dp_evening"
	// Standalone whole-number token keys with symmetric raw boundaries before
	// punctuation loss: folded spoken compounds ("f") may match only another
	// valid fold ("f") or standalone digits ("s"), never non-standalone
	// identifier/malformed digits ("").
	wholeKeyFolded         = "f"
	wholeKeyStandalone     = "s"
	wholeKeyStandaloneYear = "y4"
	wholeKeyPairedYear     = "py"
	wholeKeyClockColon     = "cc"
	// wholeKeyAmbiguous marks every token of a spoken cross-scale "and" chain
	// ("two hundred and three thousand", "one thousand and one hundred") that
	// could be read either as one number or as separate numbers. Such tokens
	// are left unfolded and match only another identically ambiguous token.
	wholeKeyAmbiguous = "a"
	// Standalone decimal boundary keys (symmetric between folded spoken
	// decimals and standalone written decimal literals):
	decimalKeyFolded     = "f"
	decimalKeyStandalone = "s"
	// decimalKeyHalfSpoken marks the spoken integer token of a half-spoken
	// decimal (spoken integer, "point", digit-literal fraction: "three point
	// 5", "one hundred point 5"). It matches only another half-spoken token.
	decimalKeyHalfSpoken = "h"
	// Explicit-marker issue-number keys (ordinary VerifyTranscript only).
	// Spoken markers ("number", "hash", "issue") match only opposite an actual
	// "#" followed by canonical positive ASCII digits, never bare digits,
	// changed symbols, leading-zero IDs, or each other.
	issueKeyHash          = "#"
	issueKeyIssueHash     = "issue#"
	issueKeyRepoHash      = "repo#"
	issueKeyRepoHashZero  = "repo#0"
	issueKeyBareDigits    = "bare_digits"
	issueKeyNumber        = "number"
	issueKeyHashWord      = "hash"
	issueKeyIssue         = "issue"
	issueKeyIssueNumber   = "issue_number"
	issueKeyNumberDigits  = "number_digits"
	issueKeyNumberChunked = "number_212"
)

// spokenScaleRank orders magnitude words for cross-scale "and" ambiguity
// detection.
var spokenScaleRank = map[string]int{
	"hundred":  1,
	"thousand": 2,
	"million":  3,
	"billion":  4,
	"trillion": 5,
}

type standaloneTimeKind uint8

const (
	timeNone standaloneTimeKind = iota
	timeHourNumeric
	timeHourSpoken
	timeHourMinNumeric
	timeHourMinSpoken
)

type exactRuneEdit struct {
	start       int
	end         int
	replacement string
}

func applyExactRuneEdits(rs []rune, edits []exactRuneEdit) string {
	var b strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end < e.start || e.end > len(rs) {
			continue
		}
		b.WriteString(string(rs[pos:e.start]))
		b.WriteString(e.replacement)
		pos = e.end
	}
	b.WriteString(string(rs[pos:]))
	return b.String()
}

func isPureIntToken(t string) bool {
	if t == "" {
		return false
	}
	for i := 0; i < len(t); i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return true
}

// hasStandaloneWholeLeftBoundary reports whether a whole-number token starting
// at rs[start] has a standalone left boundary (start of text, whitespace,
// opening delimiter, optional unary sign, or a standalone prefix currency
// symbol such as "$150" / "-$150").
func hasStandaloneWholeLeftBoundary(rs []rune, start int) bool {
	if hasStandaloneLeftBoundary(rs, start) {
		return true
	}
	if start > 0 && isSignPrefixCurrency(rs[start-1]) && hasStandaloneLeftBoundary(rs, start-1) {
		return true
	}
	return false
}

// hasStandaloneWholeRightBoundary reports whether the trailing suffix of the
// whitespace-delimited field after a whole-number token consists exclusively
// of ordinary sentence/closing punctuation or a standalone "%" suffix.
func hasStandaloneWholeRightBoundary(rs []rune, end int) bool {
	if hasStandalonePercentRightBoundary(rs, end) {
		return true
	}
	return end < len(rs) && rs[end] == '%' && hasStandalonePercentRightBoundary(rs, end+1)
}

// isStandaloneClockColonPair reports whether rs[hStart:hEnd] ":" rs[mStart:mEnd]
// is a standalone HH:MM clock pair (hour 0..23, 2-digit minute 00..59) with
// standalone outer boundaries, distinguishing clock times ("3:15 PM", "14:30")
// from identifier colons ("node:2000", "8080:2000").
func isStandaloneClockColonPair(rs []rune, hStart, hEnd, mStart, mEnd int) bool {
	if hEnd+1 != mStart || hEnd < 0 || hEnd >= len(rs) || rs[hEnd] != ':' {
		return false
	}
	if _, ok := parseASCIIBoundedInt(rs, hStart, hEnd, 1, 2, 0, 23); !ok {
		return false
	}
	if _, ok := parseASCIIBoundedInt(rs, mStart, mEnd, 2, 2, 0, 59); !ok {
		return false
	}
	return hasStandaloneTimeLeftBoundary(rs, hStart) && hasStandaloneWholeRightBoundary(rs, mEnd)
}

// parseSpokenCompoundWhole parses a verified standalone spoken whole-number
// compound involving "hundred" or "thousand" starting at raw[i] (for example
// "three hundred", "twelve hundred", "one hundred [and] fifty", "two thousand",
// "one thousand two hundred", "two thousand [and] twenty-six", and standalone
// "<1..999> thousand" for "2 thousand" <-> "two thousand"). It enforces
// contiguous raw spellings, horizontal-space-only gaps (allowing a single
// hyphen only inside "<tens>-<ones>"), exact standalone left and right
// boundaries, and no partial folds across mixed scales or malformed repeats.
func parseSpokenCompoundWhole(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, i int) (val int, endIdx int, ok bool) {
	canCross := func(idx int) bool {
		return spanKeys == nil || spanKeys[idx] == spanKeys[idx+1]
	}
	parseUnder100 := func(idx int) (int, int, bool) {
		if idx >= len(raw) {
			return 0, 0, false
		}
		w := raw[idx]
		if n, isTens := tensWords[w]; isTens {
			if !hasContiguousRawSpelling(rs, tokStart[idx], tokEnd[idx], w) {
				return 0, 0, false
			}
			if idx+1 < len(raw) && canCross(idx) {
				if u, isOnes := onesWords[raw[idx+1]]; isOnes && u >= 1 && u <= 9 &&
					isValidCompoundNumberGap(rs, tokEnd[idx], tokStart[idx+1]) &&
					hasContiguousRawSpelling(rs, tokStart[idx+1], tokEnd[idx+1], raw[idx+1]) {
					return n + u, idx + 1, true
				}
			}
			return n, idx, true
		}
		if n, isOnes := onesWords[w]; isOnes && n >= 1 && n <= 19 {
			if !hasContiguousRawSpelling(rs, tokStart[idx], tokEnd[idx], w) {
				return 0, 0, false
			}
			return n, idx, true
		}
		return 0, 0, false
	}
	parseHundredPart := func(idx int) (int, int, bool) {
		if idx+1 >= len(raw) || !canCross(idx) {
			return 0, 0, false
		}
		n, isOnes := onesWords[raw[idx]]
		if !isOnes || n < 1 || n > 9 || !hasContiguousRawSpelling(rs, tokStart[idx], tokEnd[idx], raw[idx]) {
			return 0, 0, false
		}
		if raw[idx+1] != "hundred" ||
			!hasContiguousRawSpelling(rs, tokStart[idx+1], tokEnd[idx+1], "hundred") ||
			!isHorizontalSpaceRange(rs, tokEnd[idx], tokStart[idx+1]) {
			return 0, 0, false
		}
		curVal := n * 100
		curEnd := idx + 1
		next := curEnd + 1
		if next < len(raw) && canCross(curEnd) && isHorizontalSpaceRange(rs, tokEnd[curEnd], tokStart[next]) {
			if raw[next] == "and" && hasContiguousRawSpelling(rs, tokStart[next], tokEnd[next], "and") {
				afterAnd := next + 1
				if afterAnd < len(raw) && canCross(next) && isHorizontalSpaceRange(rs, tokEnd[next], tokStart[afterAnd]) {
					if rem, rEnd, rok := parseUnder100(afterAnd); rok {
						if rEnd+1 < len(raw) && canCross(rEnd) &&
							isHorizontalSpaceRange(rs, tokEnd[rEnd], tokStart[rEnd+1]) &&
							(raw[rEnd+1] == "hundred" || raw[rEnd+1] == "thousand") {
							return curVal, curEnd, true
						}
						return curVal + rem, rEnd, true
					}
					if raw[afterAnd] == "zero" {
						return 0, 0, false
					}
				}
			} else if rem, rEnd, rok := parseUnder100(next); rok {
				if rEnd+1 < len(raw) && canCross(rEnd) &&
					isHorizontalSpaceRange(rs, tokEnd[rEnd], tokStart[rEnd+1]) &&
					raw[rEnd+1] == "hundred" {
					return 0, 0, false
				}
				return curVal + rem, rEnd, true
			}
		}
		return curVal, curEnd, true
	}
	parseUnder1000 := func(idx int) (int, int, bool) {
		if v, e, ok := parseHundredPart(idx); ok {
			return v, e, true
		}
		return parseUnder100(idx)
	}
	hasBadTrailingScaleOrDigit := func(end int) bool {
		if end+1 >= len(raw) || !canCross(end) || !isHorizontalSpaceRange(rs, tokEnd[end], tokStart[end+1]) {
			return false
		}
		nxt := raw[end+1]
		_, isMag := magnitudeWords[nxt]
		return isMag || isNumberToken(nxt)
	}
	finalize := func(v, end int) (int, int, bool) {
		if !hasStandaloneWholeLeftBoundary(rs, tokStart[i]) || !hasStandaloneWholeRightBoundary(rs, tokEnd[end]) {
			return 0, 0, false
		}
		if signKeys != nil {
			for k := i + 1; k <= end; k++ {
				if signKeys[k] != "" {
					return 0, 0, false
				}
			}
		}
		return v, end, true
	}

	// Branch 1: <under1000> thousand [ <hundred_part> | [and] <under100> ]
	if mult, mEnd, mok := parseUnder1000(i); mok &&
		mEnd+1 < len(raw) && canCross(mEnd) &&
		raw[mEnd+1] == "thousand" &&
		hasContiguousRawSpelling(rs, tokStart[mEnd+1], tokEnd[mEnd+1], "thousand") &&
		isHorizontalSpaceRange(rs, tokEnd[mEnd], tokStart[mEnd+1]) {
		curVal := mult * 1000
		curEnd := mEnd + 1
		next := curEnd + 1
		if next < len(raw) && canCross(curEnd) && isHorizontalSpaceRange(rs, tokEnd[curEnd], tokStart[next]) {
			if raw[next] == "and" && hasContiguousRawSpelling(rs, tokStart[next], tokEnd[next], "and") {
				afterAnd := next + 1
				if afterAnd < len(raw) && canCross(next) && isHorizontalSpaceRange(rs, tokEnd[next], tokStart[afterAnd]) {
					if rem, rEnd, rok := parseUnder100(afterAnd); rok {
						if rEnd+1 < len(raw) && canCross(rEnd) &&
							isHorizontalSpaceRange(rs, tokEnd[rEnd], tokStart[rEnd+1]) &&
							(raw[rEnd+1] == "thousand" || raw[rEnd+1] == "hundred") {
							// "two thousand and two thousand" / "between two thousand and three hundred":
							// leave "and <next compound>" as a separate number.
						} else {
							curVal += rem
							curEnd = rEnd
						}
					} else if raw[afterAnd] == "zero" {
						return 0, 0, false
					}
				}
			} else if rem, rEnd, rok := parseHundredPart(next); rok {
				curVal += rem
				curEnd = rEnd
			} else if rem, rEnd, rok := parseUnder100(next); rok {
				curVal += rem
				curEnd = rEnd
			}
		}
		if hasBadTrailingScaleOrDigit(curEnd) {
			return 0, 0, false
		}
		return finalize(curVal, curEnd)
	}

	// Branch 2: <ones1_9> hundred [ [and] <under100> ]
	if hVal, hEnd, hok := parseHundredPart(i); hok {
		if hasBadTrailingScaleOrDigit(hEnd) {
			return 0, 0, false
		}
		return finalize(hVal, hEnd)
	}

	// Branch 3: <ones10_19> hundred (e.g. "twelve hundred" -> "1200")
	if n, isOnes := onesWords[raw[i]]; isOnes && n >= 10 && n <= 19 &&
		hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], raw[i]) &&
		i+1 < len(raw) && canCross(i) &&
		raw[i+1] == "hundred" &&
		hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], "hundred") &&
		isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) {
		if hasBadTrailingScaleOrDigit(i + 1) {
			return 0, 0, false
		}
		return finalize(n*100, i+1)
	}

	// Branch 4: standalone canonical <1..999 ASCII int> thousand without zero
	// padding (preserves SN-09 "2 thousand" <-> "two thousand" while rejecting
	// "02 thousand" and mixed scales such as "1 thousand 200",
	// "2 thousand 50", "2 thousand fifty").
	if isPureIntToken(raw[i]) && hasValidRawNumericSpan(rs, tokStart[i], tokEnd[i]) {
		if n, nok := parseASCIIBoundedInt(rs, tokStart[i], tokEnd[i], 1, 3, 1, 999); nok &&
			rs[tokStart[i]] != '0' &&
			i+1 < len(raw) && canCross(i) &&
			raw[i+1] == "thousand" &&
			hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], "thousand") &&
			isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) {
			if i+2 < len(raw) && canCross(i+1) && isHorizontalSpaceRange(rs, tokEnd[i+1], tokStart[i+2]) {
				nxt := raw[i+2]
				_, isMag := magnitudeWords[nxt]
				if isNumberToken(nxt) || isNumberWord(nxt) || isMag {
					return 0, 0, false
				}
				if nxt == "and" && i+3 < len(raw) && canCross(i+2) &&
					isHorizontalSpaceRange(rs, tokEnd[i+2], tokStart[i+3]) &&
					(isNumberToken(raw[i+3]) || isNumberWord(raw[i+3])) {
					return 0, 0, false
				}
			}
			return finalize(n*1000, i+1)
		}
	}

	return 0, 0, false
}

// suffixCurrencyWords lists the existing currency vocabulary in this package
// (canonicalUnitWords + exactTokens dollar/dollars) that excludes an
// immediately preceding four-digit year or spoken paired year from paired-year
// conversion.
var suffixCurrencyWords = map[string]bool{
	"dollar":  true,
	"dollars": true,
	"euro":    true,
	"euros":   true,
	"pound":   true,
	"pounds":  true,
	"yen":     true,
	"cent":    true,
	"cents":   true,
}

// hasPrefixCurrencyBefore reports whether rs[start] is immediately preceded by
// a supported prefix currency symbol ($, €, £, ¥) with zero or more horizontal
// whitespace runes between the symbol and the token.
func hasPrefixCurrencyBefore(rs []rune, start int) bool {
	k := start - 1
	for k >= 0 && isHorizontalSpace(rs[k]) {
		k--
	}
	return k >= 0 && isSignPrefixCurrency(rs[k])
}

// hasSuffixCurrencyAfter reports whether the token ending at raw[endIdx] is
// immediately followed on the same line by a currency word from
// suffixCurrencyWords or a standalone trailing currency symbol (e.g. "2026 $").
func hasSuffixCurrencyAfter(raw, spanKeys []string, rs []rune, tokStart, tokEnd []int, endIdx int) bool {
	if endIdx+1 < len(raw) &&
		(spanKeys == nil || spanKeys[endIdx] == spanKeys[endIdx+1]) &&
		isHorizontalSpaceRange(rs, tokEnd[endIdx], tokStart[endIdx+1]) &&
		suffixCurrencyWords[raw[endIdx+1]] {
		return true
	}
	k := tokEnd[endIdx]
	for k < len(rs) && isHorizontalSpace(rs[k]) {
		k++
	}
	return k < len(rs) && isSignPrefixCurrency(rs[k]) && hasStandaloneTimeRightBoundary(rs, k+1)
}

// isStandalonePairedYearDigits reports whether rs[start:end] is an ungrouped
// standalone four-digit ASCII year in 1910..1999 or 2010..2099 with unsigned,
// non-currency standalone boundaries (excluding grouped "2,026", zero-padded
// "02026", currency "$2026"/"$ 2026"/"2026 dollars", signed "-2026", percent
// "2026%", and attached identifiers/ranges).
func isStandalonePairedYearDigits(rs []rune, start, end int) bool {
	val, ok := parseASCIIBoundedInt(rs, start, end, 4, 4, 1910, 2099)
	if !ok || (val >= 2000 && val <= 2009) {
		return false
	}
	return hasStandaloneTimeLeftBoundary(rs, start) &&
		hasStandaloneTimeRightBoundary(rs, end) &&
		!hasPrefixCurrencyBefore(rs, start)
}

// parsePairedYearClockColon parses a standalone 24-hour HH:MM clock pair whose
// spoken form overlaps paired-digit years (hour 19 or 20, 2-digit minute
// 10..59) with an actual ':' directly between the two digit tokens. Preserves
// baseline acceptance for "19:30" <-> "nineteen thirty" and "20:15" <->
// "twenty fifteen" while keeping "20:15" incompatible with standalone "2015"
// and keeping non-colon "20 15" rejected.
func parsePairedYearClockColon(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, i int) (val int, ok bool) {
	if i+1 >= len(raw) {
		return 0, false
	}
	if spanKeys != nil && spanKeys[i] != spanKeys[i+1] {
		return 0, false
	}
	if !isPureIntToken(raw[i]) || !isPureIntToken(raw[i+1]) {
		return 0, false
	}
	if tokEnd[i]+1 != tokStart[i+1] || tokEnd[i] < 0 || tokEnd[i] >= len(rs) || rs[tokEnd[i]] != ':' {
		return 0, false
	}
	h, hOK := parseASCIIBoundedInt(rs, tokStart[i], tokEnd[i], 2, 2, 19, 20)
	if !hOK {
		return 0, false
	}
	m, mOK := parseASCIIBoundedInt(rs, tokStart[i+1], tokEnd[i+1], 2, 2, 10, 59)
	if !mOK {
		return 0, false
	}
	if !hasStandaloneTimeLeftBoundary(rs, tokStart[i]) ||
		!hasStandaloneTimeRightBoundary(rs, tokEnd[i+1]) ||
		hasPrefixCurrencyBefore(rs, tokStart[i]) ||
		hasSuffixCurrencyAfter(raw, spanKeys, rs, tokStart, tokEnd, i+1) {
		return 0, false
	}
	if signKeys != nil && (signKeys[i] != "" || signKeys[i+1] != "") {
		return 0, false
	}
	if i+2 < len(raw) &&
		(spanKeys == nil || spanKeys[i+1] == spanKeys[i+2]) &&
		isHorizontalSpaceRange(rs, tokEnd[i+1], tokStart[i+2]) {
		nxt := raw[i+2]
		if _, isMag := magnitudeWords[nxt]; isMag || nxt == "point" || nxt == "percent" {
			return 0, false
		}
	}
	return h*100 + m, true
}

// parseSpokenPairedYear parses a verified standalone fully spoken paired-digit
// year in 1910..1999 or 2010..2099 starting at raw[i] ("nineteen"/"twenty"
// followed by horizontal whitespace and a spoken 10..99, hyphenated or
// spaced). Rejects mixed digit/spoken forms, "oh"/"o" years, "twenty hundred",
// centuries outside 19..20, line breaks, corrupted raw spellings, non-standalone
// boundaries, prefix/suffix currency, and trailing scale/decimal/percent tokens.
func parseSpokenPairedYear(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, i int) (val int, endIdx int, ok bool) {
	if i+1 >= len(raw) {
		return 0, 0, false
	}
	canCross := func(idx int) bool {
		return spanKeys == nil || spanKeys[idx] == spanKeys[idx+1]
	}
	var century int
	switch raw[i] {
	case "nineteen":
		century = 19
	case "twenty":
		century = 20
	default:
		return 0, 0, false
	}
	if !hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], raw[i]) ||
		!hasStandaloneTimeLeftBoundary(rs, tokStart[i]) ||
		hasPrefixCurrencyBefore(rs, tokStart[i]) ||
		!canCross(i) ||
		!isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) {
		return 0, 0, false
	}
	var yearPart, end int
	w1 := raw[i+1]
	if n, isOnes := onesWords[w1]; isOnes && n >= 10 && n <= 19 {
		if !hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], w1) {
			return 0, 0, false
		}
		yearPart = n
		end = i + 1
	} else if n, isTens := tensWords[w1]; isTens {
		if !hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], w1) {
			return 0, 0, false
		}
		yearPart = n
		end = i + 1
		if i+2 < len(raw) && canCross(i+1) {
			if u, isOnes := onesWords[raw[i+2]]; isOnes && u >= 1 && u <= 9 &&
				isValidCompoundNumberGap(rs, tokEnd[i+1], tokStart[i+2]) &&
				hasContiguousRawSpelling(rs, tokStart[i+2], tokEnd[i+2], raw[i+2]) {
				yearPart += u
				end = i + 2
			}
		}
	} else {
		return 0, 0, false
	}
	if !hasStandaloneTimeRightBoundary(rs, tokEnd[end]) ||
		hasSuffixCurrencyAfter(raw, spanKeys, rs, tokStart, tokEnd, end) {
		return 0, 0, false
	}
	if signKeys != nil {
		for k := i; k <= end; k++ {
			if signKeys[k] != "" {
				return 0, 0, false
			}
		}
	}
	if end+1 < len(raw) && canCross(end) && isHorizontalSpaceRange(rs, tokEnd[end], tokStart[end+1]) {
		nxt := raw[end+1]
		if _, isMag := magnitudeWords[nxt]; isMag || nxt == "point" || nxt == "percent" {
			return 0, 0, false
		}
	}
	return century*100 + yearPart, end, true
}

// isPureDecimalToken reports whether t is a plain ASCII decimal literal with
// digits on both sides of a single '.' (e.g. "0.5", "2.5", "3.14", "12.50").
func isPureDecimalToken(t string) bool {
	dotIdx := -1
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if c == '.' && dotIdx < 0 && i > 0 && i+1 < len(t) {
			dotIdx = i
			continue
		}
		return false
	}
	return dotIdx > 0
}

// hasStandaloneDecimalRightBoundary reports whether the trailing suffix of the
// whitespace-delimited field after a decimal (rs[end:] up to the next
// whitespace or end of text) consists exclusively of ordinary sentence or
// closing punctuation, or a standalone "%" followed by such punctuation.
func hasStandaloneDecimalRightBoundary(rs []rune, end int) bool {
	if end < len(rs) && rs[end] == '%' {
		return hasStandalonePercentRightBoundary(rs, end+1)
	}
	return hasStandalonePercentRightBoundary(rs, end)
}

// parseSpokenDecimalAt checks whether raw[i:] starts a verified standalone
// single-digit spoken decimal (<int> point <digit>+) without crossing span
// boundaries, line breaks, or punctuation. It rejects chained multi-dot forms
// ("one point two point three", "two point five point one"), multi-digit
// post-decimal words ("three point fourteen", "two point thirty"), corrupted
// spellings ("po.int"), and non-standalone boundaries ("two point five/sec",
// "-(two point five)").
func parseSpokenDecimalAt(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, i int) (canonical string, lastIdx int, ok bool) {
	if i < 0 || i >= len(raw) {
		return "", 0, false
	}
	if i > 0 && raw[i-1] == "point" && isHorizontalSpaceRange(rs, tokEnd[i-1], tokStart[i]) {
		return "", 0, false
	}
	canFoldAcross := func(idx int) bool {
		return spanKeys == nil || spanKeys[idx] == spanKeys[idx+1]
	}
	w := raw[i]
	intLastIdx := i
	var intStr string
	if n, isTens := tensWords[w]; isTens {
		if !hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], w) {
			return "", 0, false
		}
		if i+1 < len(raw) && canFoldAcross(i) {
			if u, isOnes := onesWords[raw[i+1]]; isOnes && u >= 1 && u <= 9 {
				if !isValidCompoundNumberGap(rs, tokEnd[i], tokStart[i+1]) ||
					!hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], raw[i+1]) {
					return "", 0, false
				}
				if signKeys != nil && signKeys[i+1] != "" {
					return "", 0, false
				}
				n += u
				intLastIdx = i + 1
			}
		}
		intStr = strconv.Itoa(n)
	} else if n, isOnes := onesWords[w]; isOnes {
		if !hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], w) {
			return "", 0, false
		}
		intStr = strconv.Itoa(n)
	} else if isASCIIAllDigits(w) && (len(w) == 1 || w[0] != '0') {
		if !hasValidRawNumericSpan(rs, tokStart[i], tokEnd[i]) {
			return "", 0, false
		}
		intStr = w
	} else {
		return "", 0, false
	}

	if !hasStandaloneLeftBoundary(rs, tokStart[i]) {
		return "", 0, false
	}

	frac, lastIdx, ok := parseSpokenDecimalFraction(raw, spanKeys, signKeys, rs, tokStart, tokEnd, intLastIdx)
	if !ok {
		return "", 0, false
	}
	return intStr + "." + frac, lastIdx, true
}

// spokenPointAfter reports whether raw[intLastIdx+1] is a contiguous "point"
// joined to raw[intLastIdx] by horizontal space only within one span.
func spokenPointAfter(raw, spanKeys []string, rs []rune, tokStart, tokEnd []int, intLastIdx int) bool {
	ptIdx := intLastIdx + 1
	if ptIdx >= len(raw) || raw[ptIdx] != "point" {
		return false
	}
	if spanKeys != nil && spanKeys[intLastIdx] != spanKeys[ptIdx] {
		return false
	}
	return hasContiguousRawSpelling(rs, tokStart[ptIdx], tokEnd[ptIdx], "point") &&
		isHorizontalSpaceRange(rs, tokEnd[intLastIdx], tokStart[ptIdx])
}

// isHalfSpokenDecimalAt reports whether a spoken integer part ending at
// raw[intLastIdx] is followed by "point" and a digit-literal fraction
// ("three point 5", "one hundred point 5"). Such a half-spoken decimal is
// never folded; its integer token is keyed decimalKeyHalfSpoken so it matches
// only an identical half-spoken form, never the all-digit mixed form
// ("3 point 5") or a written decimal ("3.5").
func isHalfSpokenDecimalAt(raw, spanKeys []string, rs []rune, tokStart, tokEnd []int, intLastIdx int) bool {
	if !spokenPointAfter(raw, spanKeys, rs, tokStart, tokEnd, intLastIdx) {
		return false
	}
	dIdx := intLastIdx + 2
	if dIdx >= len(raw) || !isASCIIAllDigits(raw[dIdx]) {
		return false
	}
	if spanKeys != nil && spanKeys[intLastIdx+1] != spanKeys[dIdx] {
		return false
	}
	return isHorizontalSpaceRange(rs, tokEnd[intLastIdx+1], tokStart[dIdx])
}

// parseSpokenDecimalFraction parses the "point <digit>+" tail of a spoken
// decimal whose integer part ends at raw[intLastIdx]. Every fraction digit is
// kept, including final zeros. It enforces contiguous spellings,
// horizontal-space-only gaps within one span, no unary sign inside the
// fraction, no chained "point", and a standalone right boundary.
func parseSpokenDecimalFraction(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, intLastIdx int) (fraction string, lastIdx int, ok bool) {
	canFoldAcross := func(idx int) bool {
		return spanKeys == nil || spanKeys[idx] == spanKeys[idx+1]
	}
	if !spokenPointAfter(raw, spanKeys, rs, tokStart, tokEnd, intLastIdx) {
		return "", 0, false
	}
	ptIdx := intLastIdx + 1

	dStart := ptIdx + 1
	if dStart >= len(raw) || !canFoldAcross(ptIdx) ||
		!isHorizontalSpaceRange(rs, tokEnd[ptIdx], tokStart[dStart]) {
		return "", 0, false
	}
	var frac strings.Builder
	j := dStart
	for j < len(raw) {
		if j > dStart && (!canFoldAcross(j-1) || !isHorizontalSpaceRange(rs, tokEnd[j-1], tokStart[j])) {
			break
		}
		dw := raw[j]
		d, isOnes := onesWords[dw]
		if !isOnes || d < 0 || d > 9 {
			break
		}
		if !hasContiguousRawSpelling(rs, tokStart[j], tokEnd[j], dw) {
			break
		}
		if signKeys != nil && signKeys[j] != "" {
			break
		}
		frac.WriteByte(byte('0' + d))
		j++
	}
	if frac.Len() == 0 {
		return "", 0, false
	}
	lastIdx = j - 1

	if lastIdx+1 < len(raw) && raw[lastIdx+1] == "point" &&
		isHorizontalSpaceRange(rs, tokEnd[lastIdx], tokStart[lastIdx+1]) {
		return "", 0, false
	}
	if !hasStandaloneDecimalRightBoundary(rs, tokEnd[lastIdx]) {
		return "", 0, false
	}
	return frac.String(), lastIdx, true
}

// hasStandaloneTimeLeftBoundary reports whether a clock time starting at
// rs[start] has a standalone left boundary before punctuation loss: start of
// text, whitespace, or an unsigned opening delimiter prefix (rejecting unary
// signs like -3pm/+3pm/−3pm, signed wrappers like -(3pm), and identifier
// prefixes like req-3pm, #3pm, @3pm, org/3pm, v1.3pm, 8080:3pm).
func hasStandaloneTimeLeftBoundary(rs []rune, start int) bool {
	if start <= 0 {
		return true
	}
	prev := rs[start-1]
	if unicode.IsSpace(prev) {
		return true
	}
	if isOpeningDelimiter(prev) {
		return hasOnlyOpeningDelimitersBefore(rs, start) && !hasAmbiguousWrapperBefore(rs, start)
	}
	return false
}

// hasStandaloneTimeRightBoundary reports whether the trailing suffix of the
// whitespace-delimited field after a meridiem (rs[end:] up to the next
// whitespace or end of text) consists exclusively of ordinary sentence or
// closing punctuation (rejecting 3pm_v2, 3pm:8080, 3pm.com, 3pm-4pm, 3pm/4pm,
// 3pm%, 3pm$).
func hasStandaloneTimeRightBoundary(rs []rune, end int) bool {
	return hasStandalonePercentRightBoundary(rs, end)
}

func parseASCIIBoundedInt(rs []rune, start, end, minLen, maxLen, minVal, maxVal int) (int, bool) {
	n := end - start
	if start < 0 || end > len(rs) || n < minLen || n > maxLen {
		return 0, false
	}
	val := 0
	for i := start; i < end; i++ {
		r := rs[i]
		if r < '0' || r > '9' {
			return 0, false
		}
		val = val*10 + int(r-'0')
	}
	return val, val >= minVal && val <= maxVal
}

func isValidClockHourSpan(rs []rune, start, end int) bool {
	_, ok := parseASCIIBoundedInt(rs, start, end, 1, 2, 1, 12)
	return ok
}

func isValidClockMinuteSpan(rs []rune, start, end int) bool {
	_, ok := parseASCIIBoundedInt(rs, start, end, 2, 2, 0, 59)
	return ok
}

// parseStandaloneMeridiemSuffix checks whether rs[start:end] (with an optional
// required trailing '.' at rs[end] for "a.m." / "p.m.") is a clean, uncorrupted
// meridiem spelling ("am", "pm", "a.m.", "p.m.") followed by a standalone right
// boundary.
func parseStandaloneMeridiemSuffix(rs []rune, start, end int) (period string, meridiemEnd int, ok bool) {
	if start < 0 || end <= start || end > len(rs) {
		return "", 0, false
	}
	switch end - start {
	case 2:
		if rs[start] == 'a' && rs[start+1] == 'm' {
			period = "am"
			meridiemEnd = end
		} else if rs[start] == 'p' && rs[start+1] == 'm' {
			period = "pm"
			meridiemEnd = end
		} else {
			return "", 0, false
		}
	case 3:
		if rs[start+1] != '.' || rs[start+2] != 'm' || end >= len(rs) || rs[end] != '.' {
			return "", 0, false
		}
		switch rs[start] {
		case 'a':
			period = "am"
		case 'p':
			period = "pm"
		default:
			return "", 0, false
		}
		meridiemEnd = end + 1
	default:
		return "", 0, false
	}
	if !hasStandaloneTimeRightBoundary(rs, meridiemEnd) {
		return "", 0, false
	}
	return period, meridiemEnd, true
}

// parseJoinedMeridiemToken splits a raw joined token such as "3pm", "09am",
// "15pm", "3p.m.", or "15a.m." into its leading 1-2 ASCII digits and canonical
// period ("am" or "pm") when the meridiem suffix and right boundary are valid.
func parseJoinedMeridiemToken(rs []rune, start, end int) (digits, period string, digitEnd, meridiemEnd int, ok bool) {
	if start < 0 || end <= start || end > len(rs) {
		return "", "", 0, 0, false
	}
	dEnd := start
	for dEnd < end && rs[dEnd] >= '0' && rs[dEnd] <= '9' {
		dEnd++
	}
	dLen := dEnd - start
	if dLen < 1 || dLen > 2 || dEnd >= end {
		return "", "", 0, 0, false
	}
	period, meridiemEnd, ok = parseStandaloneMeridiemSuffix(rs, dEnd, end)
	if !ok {
		return "", "", 0, 0, false
	}
	return string(rs[start:dEnd]), period, dEnd, meridiemEnd, true
}

// parseSpacedMeridiemPair checks whether two consecutive raw tokens form a
// standalone spaced-letter meridiem ("a m", "p m", "a. m.", "p. m.") separated
// by horizontal whitespace only (no line breaks or other punctuation) and
// followed by a standalone right boundary.
func parseSpacedMeridiemPair(rs []rune, startA, endA, startB, endB int, tokA, tokB string) (period string, meridiemEnd int, ok bool) {
	if (tokA != "a" && tokA != "p") || tokB != "m" {
		return "", 0, false
	}
	if !hasContiguousRawSpelling(rs, startA, endA, tokA) || !hasContiguousRawSpelling(rs, startB, endB, "m") {
		return "", 0, false
	}
	if isHorizontalSpaceRange(rs, endA, startB) {
		meridiemEnd = endB
	} else if endA < startB && rs[endA] == '.' &&
		isHorizontalSpaceRange(rs, endA+1, startB) &&
		endB < len(rs) && rs[endB] == '.' {
		meridiemEnd = endB + 1
	} else {
		return "", 0, false
	}
	if !hasStandaloneTimeRightBoundary(rs, meridiemEnd) {
		return "", 0, false
	}
	return tokA + "m", meridiemEnd, true
}

// parseStandaloneDayPartTime maps a standalone whole hour token (1..11, no
// leading zero, excluding 12) and day-part word ("morning", "afternoon",
// "evening") to its canonical meridiem ("am"/"pm") and day-part key:
//   - morning:   1..11 -> "am"
//   - afternoon: 1..5  -> "pm"
//   - evening:   5..11 -> "pm"
func parseStandaloneDayPartTime(hourTok, dayPart string) (period, key string, ok bool) {
	if len(hourTok) == 0 || hourTok[0] == '0' {
		return "", "", false
	}
	h, err := strconv.Atoi(hourTok)
	if err != nil {
		return "", "", false
	}
	switch dayPart {
	case "morning":
		if h >= 1 && h <= 11 {
			return "am", meridiemKeyDayPartMorning, true
		}
	case "afternoon":
		if h >= 1 && h <= 5 {
			return "pm", meridiemKeyDayPartAfternoon, true
		}
	case "evening":
		if h >= 5 && h <= 11 {
			return "pm", meridiemKeyDayPartEvening, true
		}
	}
	return "", "", false
}

// isCanonicalPositiveASCIIDigits reports whether s is a non-empty canonical
// positive ASCII integer with no leading zero ("1".."9" followed by ASCII
// digits).
func isCanonicalPositiveASCIIDigits(s string) bool {
	return len(s) > 0 && s[0] >= '1' && s[0] <= '9' && isASCIIAllDigits(s)
}

// isStandaloneHashIssueAt reports whether rs[start:end] is a standalone
// #<digits> issue reference with canonical positive ASCII digits, no internal
// commas/punctuation, standalone left boundary before '#', and ordinary
// sentence/closing punctuation on the right.
func isStandaloneHashIssueAt(rs []rune, start, end int, tok string) bool {
	if !isCanonicalPositiveASCIIDigits(tok) || end-start != len(tok) {
		return false
	}
	if start <= 0 || rs[start-1] != '#' {
		return false
	}
	return hasStandaloneTimeLeftBoundary(rs, start-1) && hasStandalonePercentRightBoundary(rs, end)
}

func isStandaloneSpokenIssueDigitsToken(rs []rune, start, end int, tok, signKey string) bool {
	if signKey != "" || !isCanonicalPositiveASCIIDigits(tok) || end-start != len(tok) {
		return false
	}
	return hasStandalonePercentRightBoundary(rs, end)
}

// isStandaloneBareIssueDigitsAt reports whether rs[start:end] is a standalone
// contiguous canonical positive ASCII integer immediately following a
// preceding token via horizontal space only (no leading symbol, sign, comma,
// or newline, and ordinary trailing punctuation on the right). Used solely to
// preserve the narrow owner/repo#N <-> owner repo N exception (PC-R4/PC-R5/AM-25).
func isStandaloneBareIssueDigitsAt(rs []rune, prevEnd, start, end int, tok, signKey string) bool {
	if signKey != "" || !isCanonicalPositiveASCIIDigits(tok) || end-start != len(tok) {
		return false
	}
	if prevEnd < 0 || !isHorizontalSpaceRange(rs, prevEnd, start) {
		return false
	}
	return hasStandalonePercentRightBoundary(rs, end)
}

// hasTrailingIssueConflict reports whether the token immediately following a
// spoken issue readout (separated by horizontal space within the same span) is
// numeric, a scale word, "point", or "oh", preventing partial folds of split
// written digits, mixed digits, decimals, or cardinals.
func hasTrailingIssueConflict(raw, spanKeys []string, rs []rune, tokEnd, tokStart []int, lastIdx int) bool {
	if lastIdx+1 >= len(raw) {
		return false
	}
	if spanKeys != nil && spanKeys[lastIdx] != spanKeys[lastIdx+1] {
		return false
	}
	if !isHorizontalSpaceRange(rs, tokEnd[lastIdx], tokStart[lastIdx+1]) {
		return false
	}
	nxt := raw[lastIdx+1]
	_, isMag := magnitudeWords[nxt]
	return isNumberToken(nxt) || isNumberWord(nxt) || isMag || nxt == "point" || nxt == "oh"
}

// parseSpokenIssueDigits parses two or more contiguous individual spoken
// digits ("one".."nine", plus interior/trailing "zero"; never "oh" or leading
// "zero") separated by horizontal space only within one span.
func parseSpokenIssueDigits(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, startIdx int) (digits string, lastIdx int, ok bool) {
	if startIdx < 0 || startIdx >= len(raw) {
		return "", 0, false
	}
	var b strings.Builder
	j := startIdx
	for j < len(raw) {
		if j > startIdx {
			if spanKeys != nil && spanKeys[j-1] != spanKeys[j] {
				break
			}
			if !isHorizontalSpaceRange(rs, tokEnd[j-1], tokStart[j]) {
				break
			}
		}
		w := raw[j]
		d, isOnes := onesWords[w]
		if !isOnes || d < 0 || d > 9 {
			break
		}
		if j == startIdx && d == 0 {
			return "", 0, false
		}
		if !hasContiguousRawSpelling(rs, tokStart[j], tokEnd[j], w) {
			break
		}
		if signKeys != nil && signKeys[j] != "" {
			break
		}
		b.WriteByte(byte('0' + d))
		j++
	}
	if b.Len() < 2 {
		return "", 0, false
	}
	lastIdx = j - 1
	if !hasStandalonePercentRightBoundary(rs, tokEnd[lastIdx]) {
		return "", 0, false
	}
	if hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, lastIdx) {
		return "", 0, false
	}
	return b.String(), lastIdx, true
}

// parseSpokenTwoDigitGroup parses a spoken 2-digit group (10..99) starting at
// raw[idx]: a teen ("ten".."nineteen") or a tens word ("twenty".."ninety")
// optionally followed by a hyphen- or space-joined ones word ("one".."nine").
// Greedy consumption of "<tens> <ones>" ensures ambiguous bare-tens + single-
// digit sequences such as "twenty six ninety-eight" (20-6-98 vs 26-98) are
// rejected by parseSpokenIssue212.
func parseSpokenTwoDigitGroup(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, idx int) (string, int, bool) {
	if idx < 0 || idx >= len(raw) {
		return "", 0, false
	}
	w := raw[idx]
	if signKeys != nil && signKeys[idx] != "" {
		return "", 0, false
	}
	if n, isOnes := onesWords[w]; isOnes && n >= 10 && n <= 19 {
		if !hasContiguousRawSpelling(rs, tokStart[idx], tokEnd[idx], w) {
			return "", 0, false
		}
		return strconv.Itoa(n), idx, true
	}
	if n, isTens := tensWords[w]; isTens {
		if !hasContiguousRawSpelling(rs, tokStart[idx], tokEnd[idx], w) {
			return "", 0, false
		}
		if idx+1 < len(raw) && (spanKeys == nil || spanKeys[idx] == spanKeys[idx+1]) {
			if u, isOnes := onesWords[raw[idx+1]]; isOnes && u >= 1 && u <= 9 &&
				isValidCompoundNumberGap(rs, tokEnd[idx], tokStart[idx+1]) &&
				hasContiguousRawSpelling(rs, tokStart[idx+1], tokEnd[idx+1], raw[idx+1]) &&
				(signKeys == nil || signKeys[idx+1] == "") {
				return strconv.Itoa(n + u), idx + 1, true
			}
		}
		return strconv.Itoa(n), idx, true
	}
	return "", 0, false
}

// parseSpokenIssue212 parses an unambiguous 5-digit 2-1-2 spoken issue readout
// ("twelve six ninety-eight" -> "12698") after explicit "number": a 2-digit
// group (10..99), a single digit (0..9, never "oh"), and a 2-digit group
// (10..99), separated by horizontal space only within one span.
func parseSpokenIssue212(raw, spanKeys, signKeys []string, rs []rune, tokStart, tokEnd []int, startIdx int) (digits string, lastIdx int, ok bool) {
	g1, g1End, ok := parseSpokenTwoDigitGroup(raw, spanKeys, signKeys, rs, tokStart, tokEnd, startIdx)
	if !ok {
		return "", 0, false
	}
	midIdx := g1End + 1
	if midIdx >= len(raw) || (spanKeys != nil && spanKeys[g1End] != spanKeys[midIdx]) ||
		!isHorizontalSpaceRange(rs, tokEnd[g1End], tokStart[midIdx]) {
		return "", 0, false
	}
	midWord := raw[midIdx]
	d, isOnes := onesWords[midWord]
	if !isOnes || d < 0 || d > 9 ||
		!hasContiguousRawSpelling(rs, tokStart[midIdx], tokEnd[midIdx], midWord) ||
		(signKeys != nil && signKeys[midIdx] != "") {
		return "", 0, false
	}
	g3Start := midIdx + 1
	if g3Start >= len(raw) || (spanKeys != nil && spanKeys[midIdx] != spanKeys[g3Start]) ||
		!isHorizontalSpaceRange(rs, tokEnd[midIdx], tokStart[g3Start]) {
		return "", 0, false
	}
	g3, g3End, ok := parseSpokenTwoDigitGroup(raw, spanKeys, signKeys, rs, tokStart, tokEnd, g3Start)
	if !ok {
		return "", 0, false
	}
	if !hasStandalonePercentRightBoundary(rs, tokEnd[g3End]) {
		return "", 0, false
	}
	if hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, g3End) {
		return "", 0, false
	}
	return g1 + strconv.Itoa(d) + g3, g3End, true
}

// foldTokensWithKeys folds spoken number words into digit tokens and folds
// parallel per-token key slices in lockstep so every returned slice matches
// len(tokens) by construction. Any nil key slice is skipped; any non-nil key
// slice whose length differs from len(raw) fails closed by returning nil.
func foldTokensWithKeys(raw, spanKeys, homKeys, signKeys []string) (tokens, outSpanKeys, outHomKeys, outSignKeys []string) {
	tokens, outSpanKeys, outHomKeys, outSignKeys, _, _, _, _, _, _, _, _ = foldTokensWithKeysInternal(raw, spanKeys, homKeys, signKeys, nil, nil, nil, nil, false)
	return tokens, outSpanKeys, outHomKeys, outSignKeys
}

func foldTokensWithNegKeys(raw, spanKeys, homKeys, signKeys, negKeys []string) (tokens, outSpanKeys, outHomKeys, outSignKeys, outNegKeys []string) {
	tokens, outSpanKeys, outHomKeys, outSignKeys, outNegKeys, _, _, _, _, _, _, _ = foldTokensWithKeysInternal(raw, spanKeys, homKeys, signKeys, negKeys, nil, nil, nil, false)
	return tokens, outSpanKeys, outHomKeys, outSignKeys, outNegKeys
}

// foldTokensWithKeysInternal implements foldTokensWithKeys/foldTokensWithNegKeys
// and, when foldPercent is true (used only for non-span runs inside
// tokenizeWithKeys), binds standalone percentage eligibility on BOTH symbol
// ("%") and spoken ("percent") sides, standalone 12-hour meridiem spacing/
// joining ("3pm" <-> "3 PM" <-> "three p m", "9am" <-> "9 AM" <-> "nine a m",
// "3:15pm" <-> "3:15 PM" <-> "three fifteen p m"), symmetric whole-number
// boundaries & spoken compounds ("hundred"/"thousand"), and standalone
// single-digit spoken decimals ("2.5" <-> "two point five", "3.14" <-> "three
// point one four", "0.5%" <-> "zero point five percent") against the raw rune
// slice before punctuation loss while preserving 1:1 key-slice alignment across
// span, homograph, sign, negative-form, meridiem, whole-number, and decimal
// keys. Non-standalone symbol "%" is emitted as "%raw" so it never collides
// with standalone "%" or spoken "percent".
func foldTokensWithKeysInternal(raw, spanKeys, homKeys, signKeys, negKeys []string, rs []rune, tokStart, tokEnd []int, foldPercent bool) (tokens, outSpanKeys, outHomKeys, outSignKeys, outNegKeys, outMeridKeys, outWholeKeys, outDecKeys, outIssueKeys []string, outStart, outEnd []int, exactEdits []exactRuneEdit) {
	if (spanKeys != nil && len(spanKeys) != len(raw)) ||
		(homKeys != nil && len(homKeys) != len(raw)) ||
		(signKeys != nil && len(signKeys) != len(raw)) ||
		(negKeys != nil && len(negKeys) != len(raw)) ||
		(tokStart != nil && len(tokStart) != len(raw)) ||
		(tokEnd != nil && len(tokEnd) != len(raw)) {
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil
	}
	if foldPercent && (rs == nil || tokStart == nil || tokEnd == nil) {
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil
	}
	tokens = make([]string, 0, len(raw))
	if spanKeys != nil {
		outSpanKeys = make([]string, 0, len(raw))
	}
	if homKeys != nil {
		outHomKeys = make([]string, 0, len(raw))
	}
	if signKeys != nil {
		outSignKeys = make([]string, 0, len(raw))
	}
	if negKeys != nil {
		outNegKeys = make([]string, 0, len(raw))
	}
	if foldPercent {
		outMeridKeys = make([]string, 0, len(raw))
		outWholeKeys = make([]string, 0, len(raw))
		outDecKeys = make([]string, 0, len(raw))
		outIssueKeys = make([]string, 0, len(raw))
		outStart = make([]int, 0, len(raw))
		outEnd = make([]int, 0, len(raw))
	}
	keyAt := func(ks []string, i int) string {
		if ks == nil {
			return ""
		}
		return ks[i]
	}
	appendKeys := func(kSpan, kHom, kSign, kNeg, kMerid, kWhole, kDec, kIssue string, rStart, rEnd int) {
		if spanKeys != nil {
			outSpanKeys = append(outSpanKeys, kSpan)
		}
		if homKeys != nil {
			outHomKeys = append(outHomKeys, kHom)
		}
		if signKeys != nil {
			outSignKeys = append(outSignKeys, kSign)
		}
		if negKeys != nil {
			outNegKeys = append(outNegKeys, kNeg)
		}
		if foldPercent {
			outMeridKeys = append(outMeridKeys, kMerid)
			outWholeKeys = append(outWholeKeys, kWhole)
			outDecKeys = append(outDecKeys, kDec)
			outIssueKeys = append(outIssueKeys, kIssue)
			outStart = append(outStart, rStart)
			outEnd = append(outEnd, rEnd)
		}
	}
	canFoldAcross := func(i int) bool {
		return spanKeys == nil || spanKeys[i] == spanKeys[i+1]
	}
	// Cross-scale "and" ambiguity: a spoken compound joined by a single
	// horizontal-space "and" to a number run of a different top scale
	// ("two hundred and three thousand" = 203000 or 200 and 3000,
	// "one thousand and one hundred" = 1100 or 1000 and 100) is never folded.
	// Every raw token in the chain stays unfolded and keyed wholeKeyAmbiguous.
	// Scale runs include spoken and written decimal parts ("three point five
	// thousand", "3.5 thousand") so a decimal multiplier never hides a
	// following scale word.
	isScaleRunToken := func(k int) bool {
		w := raw[k]
		if _, ok := magnitudeWords[w]; ok {
			return true
		}
		return w == "point" || isNumberWord(w) || isPureNumberToken(w)
	}
	isScaleRunGap := func(a int) bool {
		return canFoldAcross(a) &&
			(isHorizontalSpaceRange(rs, tokEnd[a], tokStart[a+1]) || isValidCompoundNumberGap(rs, tokEnd[a], tokStart[a+1]))
	}
	scaleRankOf := func(start, end int) int {
		r := 0
		for k := start; k <= end; k++ {
			if m, ok := magnitudeWords[raw[k]]; ok && spokenScaleRank[m] > r {
				r = spokenScaleRank[m]
			}
		}
		return r
	}
	scaleRunForward := func(start int) int {
		e := start
		for e+1 < len(raw) && isScaleRunToken(e+1) && isScaleRunGap(e) {
			e++
		}
		return e
	}
	scaleRunBackward := func(end int) int {
		s := end
		for s-1 >= 0 && isScaleRunToken(s-1) && isScaleRunGap(s-1) {
			s--
		}
		return s
	}
	// isAndJoinAfter reports whether raw[left+1] is a contiguous "and" joined
	// to raw[left] and raw[left+2] by horizontal space only.
	isAndJoinAfter := func(left int) bool {
		a := left + 1
		return left >= 0 && a+1 < len(raw) && raw[a] == "and" &&
			hasContiguousRawSpelling(rs, tokStart[a], tokEnd[a], "and") &&
			canFoldAcross(left) && canFoldAcross(a) &&
			isHorizontalSpaceRange(rs, tokEnd[left], tokStart[a]) &&
			isHorizontalSpaceRange(rs, tokEnd[a], tokStart[a+1])
	}
	// crossScaleAndChainEnd extends from a run ending at end with top scale
	// rank through every following "and"-joined number run whose top scale
	// differs from its predecessor's.
	crossScaleAndChainEnd := func(end, rank int) (int, bool) {
		found := false
		for isAndJoinAfter(end) && isScaleRunToken(end+2) {
			rEnd := scaleRunForward(end + 2)
			r := scaleRankOf(end+2, rEnd)
			if r == 0 || r == rank {
				break
			}
			end, rank, found = rEnd, r, true
		}
		return end, found
	}
	ambiguousUntil := -1
	ambiguousOutStart := -1
	lastStandaloneNum := false
	lastNumEnd := -1
	lastSpanKey := ""
	prevTimeKind := timeNone
	prevTimeHourIdx := -1
	prevTimeMinIdx := -1
	prevTimeEnd := -1
	prevTimeSpanKey := ""
	prevTimeMinStart := -1
	resetTime := func() {
		prevTimeKind = timeNone
		prevTimeHourIdx = -1
		prevTimeMinIdx = -1
		prevTimeEnd = -1
		prevTimeSpanKey = ""
		prevTimeMinStart = -1
	}
	confirmPrevTime := func() string {
		switch prevTimeKind {
		case timeHourNumeric, timeHourSpoken:
			if prevTimeHourIdx >= 0 && prevTimeHourIdx < len(outMeridKeys) {
				outMeridKeys[prevTimeHourIdx] = meridiemKeyHourOnly
			}
			return meridiemKeyHourOnlyPeriod
		case timeHourMinNumeric, timeHourMinSpoken:
			if prevTimeHourIdx >= 0 && prevTimeHourIdx < len(outMeridKeys) {
				outMeridKeys[prevTimeHourIdx] = meridiemKeyHourMinHour
			}
			if prevTimeMinIdx >= 0 && prevTimeMinIdx < len(outMeridKeys) {
				outMeridKeys[prevTimeMinIdx] = meridiemKeyHourMinMin
			}
			return meridiemKeyHourMinPeriod
		default:
			return ""
		}
	}
	// dropZeroMinute turns a pending numeric "H:00" time into hour-only "H"
	// just before a confirming standalone meridiem ("3:00 PM" -> "3 PM"), so
	// it matches "3 PM", "3pm", and "three p.m.". It drops the "00" token and
	// its keys and removes ":00" from the exact text. Nonzero minutes keep
	// their hour+minute grouping.
	dropZeroMinute := func() {
		if prevTimeKind != timeHourMinNumeric || prevTimeMinIdx != len(tokens)-1 ||
			prevTimeMinStart < 1 || prevTimeEnd != prevTimeMinStart+2 ||
			rs[prevTimeMinStart-1] != ':' || rs[prevTimeMinStart] != '0' || rs[prevTimeMinStart+1] != '0' {
			return
		}
		tokens = tokens[:prevTimeMinIdx]
		if spanKeys != nil {
			outSpanKeys = outSpanKeys[:prevTimeMinIdx]
		}
		if homKeys != nil {
			outHomKeys = outHomKeys[:prevTimeMinIdx]
		}
		if signKeys != nil {
			outSignKeys = outSignKeys[:prevTimeMinIdx]
		}
		if negKeys != nil {
			outNegKeys = outNegKeys[:prevTimeMinIdx]
		}
		outMeridKeys = outMeridKeys[:prevTimeMinIdx]
		outWholeKeys = outWholeKeys[:prevTimeMinIdx]
		outDecKeys = outDecKeys[:prevTimeMinIdx]
		outIssueKeys = outIssueKeys[:prevTimeMinIdx]
		outStart = outStart[:prevTimeMinIdx]
		outEnd = outEnd[:prevTimeMinIdx]
		exactEdits = append(exactEdits, exactRuneEdit{start: prevTimeMinStart - 1, end: prevTimeEnd})
		prevTimeKind = timeHourNumeric
		prevTimeMinIdx = -1
		prevTimeMinStart = -1
	}
	// meridiemAhead reports whether raw[j] starts a standalone meridiem
	// ("am", "pm", "a.m.", "p.m.", "a m", "p m") that the time-confirm paths
	// below would accept, separated from rs[gapStart] by horizontal space only.
	meridiemAhead := func(j, gapStart int) bool {
		if j <= 0 || j >= len(raw) || !canFoldAcross(j-1) || !isHorizontalSpaceRange(rs, gapStart, tokStart[j]) {
			return false
		}
		switch raw[j] {
		case "am", "pm":
			period, _, ok := parseStandaloneMeridiemSuffix(rs, tokStart[j], tokEnd[j])
			return ok && period == raw[j]
		case "a", "p":
			if j+1 >= len(raw) || raw[j+1] != "m" || !canFoldAcross(j) {
				return false
			}
			_, _, ok := parseSpacedMeridiemPair(rs, tokStart[j], tokEnd[j], tokStart[j+1], tokEnd[j+1], raw[j], raw[j+1])
			return ok
		}
		return false
	}
	flushAmbiguous := func() {
		if ambiguousOutStart < 0 {
			return
		}
		for k := ambiguousOutStart; k < len(outWholeKeys); k++ {
			outWholeKeys[k] = wholeKeyAmbiguous
		}
		ambiguousOutStart = -1
		resetTime()
	}
	for i := 0; i < len(raw); i++ {
		if ambiguousOutStart >= 0 && i > ambiguousUntil {
			flushAmbiguous()
		}
		w := raw[i]
		kSpan := keyAt(spanKeys, i)
		kHom := keyAt(homKeys, i)
		kSign := keyAt(signKeys, i)
		kNeg := keyAt(negKeys, i)
		if foldPercent && i > ambiguousUntil {
			if w == "issue" &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "issue") &&
				hasStandaloneTimeLeftBoundary(rs, tokStart[i]) {
				if i+1 < len(raw) && canFoldAcross(i) &&
					tokStart[i+1] > 0 && rs[tokStart[i+1]-1] == '#' &&
					isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]-1) &&
					isStandaloneHashIssueAt(rs, tokStart[i+1], tokEnd[i+1], raw[i+1]) &&
					keyAt(signKeys, i+1) == "" {
					tokens = append(tokens, raw[i+1])
					appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyIssueHash, tokStart[i], tokEnd[i+1])
					i++
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
				if i+2 < len(raw) && canFoldAcross(i) && canFoldAcross(i+1) &&
					raw[i+1] == "number" &&
					hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], "number") &&
					isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) &&
					isHorizontalSpaceRange(rs, tokEnd[i+1], tokStart[i+2]) {
					if isStandaloneSpokenIssueDigitsToken(rs, tokStart[i+2], tokEnd[i+2], raw[i+2], keyAt(signKeys, i+2)) &&
						!hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, i+2) {
						tokens = append(tokens, raw[i+2])
						appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyIssueNumber, tokStart[i], tokEnd[i+2])
						i += 2
						lastStandaloneNum = false
						lastNumEnd = -1
						lastSpanKey = kSpan
						resetTime()
						continue
					}
					if digits, lastIdx, ok := parseSpokenIssueDigits(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i+2); ok {
						tokens = append(tokens, digits)
						appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyIssueNumber, tokStart[i], tokEnd[lastIdx])
						exactEdits = append(exactEdits, exactRuneEdit{
							start:       tokStart[i],
							end:         tokEnd[lastIdx],
							replacement: digits,
						})
						i = lastIdx
						lastStandaloneNum = false
						lastNumEnd = -1
						lastSpanKey = kSpan
						resetTime()
						continue
					}
					if digits, lastIdx, ok := parseSpokenIssue212(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i+2); ok {
						tokens = append(tokens, digits)
						appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyIssueNumber, tokStart[i], tokEnd[lastIdx])
						exactEdits = append(exactEdits, exactRuneEdit{
							start:       tokStart[i],
							end:         tokEnd[lastIdx],
							replacement: digits,
						})
						i = lastIdx
						lastStandaloneNum = false
						lastNumEnd = -1
						lastSpanKey = kSpan
						resetTime()
						continue
					}
				}
				if i+1 < len(raw) && canFoldAcross(i) &&
					isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) &&
					isStandaloneSpokenIssueDigitsToken(rs, tokStart[i+1], tokEnd[i+1], raw[i+1], keyAt(signKeys, i+1)) &&
					!hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, i+1) {
					tokens = append(tokens, raw[i+1])
					appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyIssue, tokStart[i], tokEnd[i+1])
					i++
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
			if w == "number" &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "number") &&
				hasStandaloneTimeLeftBoundary(rs, tokStart[i]) &&
				i+1 < len(raw) && canFoldAcross(i) &&
				isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) {
				if isStandaloneSpokenIssueDigitsToken(rs, tokStart[i+1], tokEnd[i+1], raw[i+1], keyAt(signKeys, i+1)) &&
					!hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, i+1) {
					tokens = append(tokens, raw[i+1])
					appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyNumber, tokStart[i], tokEnd[i+1])
					i++
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
				if digits, lastIdx, ok := parseSpokenIssueDigits(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i+1); ok {
					tokens = append(tokens, digits)
					appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyNumberDigits, tokStart[i], tokEnd[lastIdx])
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         tokEnd[lastIdx],
						replacement: digits,
					})
					i = lastIdx
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
				if digits, lastIdx, ok := parseSpokenIssue212(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i+1); ok {
					tokens = append(tokens, digits)
					appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyNumberChunked, tokStart[i], tokEnd[lastIdx])
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         tokEnd[lastIdx],
						replacement: digits,
					})
					i = lastIdx
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
			if w == "hash" &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "hash") &&
				hasStandaloneTimeLeftBoundary(rs, tokStart[i]) &&
				i+1 < len(raw) && canFoldAcross(i) &&
				isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) &&
				isStandaloneSpokenIssueDigitsToken(rs, tokStart[i+1], tokEnd[i+1], raw[i+1], keyAt(signKeys, i+1)) &&
				!hasTrailingIssueConflict(raw, spanKeys, rs, tokEnd, tokStart, i+1) {
				tokens = append(tokens, raw[i+1])
				appendKeys(kSpan, "", "", kNeg, "", "", "", issueKeyHashWord, tokStart[i], tokEnd[i+1])
				i++
				lastStandaloneNum = false
				lastNumEnd = -1
				lastSpanKey = kSpan
				resetTime()
				continue
			}
		}
		if foldPercent && i > ambiguousUntil {
			cVal, cEnd, ok := parseSpokenCompoundWhole(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i)
			if ok {
				cRank := scaleRankOf(i, cEnd)
				ambiguous := false
				if i >= 2 && isAndJoinAfter(i-2) && isScaleRunToken(i-2) {
					if lr := scaleRankOf(scaleRunBackward(i-2), i-2); lr != 0 && lr != cRank {
						ambiguous = true
					}
				}
				chainEnd, chained := crossScaleAndChainEnd(cEnd, cRank)
				if !ambiguous && !chained && spokenPointAfter(raw, spanKeys, rs, tokStart, tokEnd, cEnd) &&
					slices.Contains(raw[i:cEnd+1], "and") {
					// "two hundred and three point five" reads as 203.5 or as
					// 200 and 3.5: never folded, matches only itself.
					chainEnd = cEnd + 1
					if _, fLast, fok := parseSpokenDecimalFraction(raw, spanKeys, signKeys, rs, tokStart, tokEnd, cEnd); fok {
						chainEnd = fLast
					} else if isHalfSpokenDecimalAt(raw, spanKeys, rs, tokStart, tokEnd, cEnd) {
						chainEnd = cEnd + 2
					}
					ambiguous = true
				}
				if ambiguous || chained {
					ambiguousUntil = chainEnd
					if ambiguousOutStart < 0 {
						ambiguousOutStart = len(tokens)
					}
					resetTime()
					ok = false
				}
			}
			if ok && hasStandaloneLeftBoundary(rs, tokStart[i]) &&
				(i == 0 || raw[i-1] != "point" || !isHorizontalSpaceRange(rs, tokEnd[i-1], tokStart[i])) {
				// Compound integer part of a spoken decimal ("one hundred fifty
				// point five" -> "150.5").
				if frac, fLast, fok := parseSpokenDecimalFraction(raw, spanKeys, signKeys, rs, tokStart, tokEnd, cEnd); fok {
					for k := i + 1; k <= fLast; k++ {
						if kSpan == "" {
							kSpan = keyAt(spanKeys, k)
						}
						if kHom == "" {
							kHom = keyAt(homKeys, k)
						}
						if kNeg == "" {
							kNeg = keyAt(negKeys, k)
						}
					}
					decCanonical := strconv.Itoa(cVal) + "." + frac
					tokens = append(tokens, decCanonical)
					appendKeys(kSpan, kHom, kSign, kNeg, "", "", decimalKeyFolded, "", tokStart[i], tokEnd[fLast])
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         tokEnd[fLast],
						replacement: decCanonical,
					})
					lastStandaloneNum = true
					lastNumEnd = tokEnd[fLast]
					lastSpanKey = kSpan
					resetTime()
					i = fLast
					continue
				}
			}
			if ok {
				for k := i + 1; k <= cEnd; k++ {
					if kSpan == "" {
						kSpan = keyAt(spanKeys, k)
					}
					if kHom == "" {
						kHom = keyAt(homKeys, k)
					}
					if kNeg == "" {
						kNeg = keyAt(negKeys, k)
					}
				}
				digits := strconv.Itoa(cVal)
				decKey := ""
				if isHalfSpokenDecimalAt(raw, spanKeys, rs, tokStart, tokEnd, cEnd) {
					decKey = decimalKeyHalfSpoken
				}
				tokens = append(tokens, digits)
				appendKeys(kSpan, kHom, kSign, kNeg, "", wholeKeyFolded, decKey, "", tokStart[i], tokEnd[cEnd])
				exactEdits = append(exactEdits, exactRuneEdit{
					start:       tokStart[i],
					end:         tokEnd[cEnd],
					replacement: digits,
				})
				lastStandaloneNum = hasStandaloneLeftBoundary(rs, tokStart[i])
				lastNumEnd = tokEnd[cEnd]
				lastSpanKey = kSpan
				resetTime()
				i = cEnd
				continue
			}
		}
		if foldPercent && i > ambiguousUntil {
			if decCanonical, decLastIdx, ok := parseSpokenDecimalAt(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i); ok {
				tokens = append(tokens, decCanonical)
				appendKeys(kSpan, kHom, kSign, kNeg, "", "", decimalKeyFolded, "", tokStart[i], tokEnd[decLastIdx])
				exactEdits = append(exactEdits, exactRuneEdit{
					start:       tokStart[i],
					end:         tokEnd[decLastIdx],
					replacement: decCanonical,
				})
				lastStandaloneNum = true
				lastNumEnd = tokEnd[decLastIdx]
				lastSpanKey = kSpan
				resetTime()
				i = decLastIdx
				continue
			}
			if yVal, yEnd, ok := parseSpokenPairedYear(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i); ok &&
				!meridiemAhead(yEnd+1, tokEnd[yEnd]) {
				for k := i + 1; k <= yEnd; k++ {
					if kSpan == "" {
						kSpan = keyAt(spanKeys, k)
					}
					if kHom == "" {
						kHom = keyAt(homKeys, k)
					}
					if kNeg == "" {
						kNeg = keyAt(negKeys, k)
					}
				}
				digits := strconv.Itoa(yVal)
				tokens = append(tokens, digits)
				appendKeys(kSpan, kHom, kSign, kNeg, "", wholeKeyPairedYear, "", "", tokStart[i], tokEnd[yEnd])
				exactEdits = append(exactEdits, exactRuneEdit{
					start:       tokStart[i],
					end:         tokEnd[yEnd],
					replacement: digits,
				})
				lastStandaloneNum = false
				lastNumEnd = -1
				lastSpanKey = kSpan
				resetTime()
				i = yEnd
				continue
			}
			if cVal, ok := parsePairedYearClockColon(raw, spanKeys, signKeys, rs, tokStart, tokEnd, i); ok &&
				!meridiemAhead(i+2, tokEnd[i+1]) {
				if kSpan == "" {
					kSpan = keyAt(spanKeys, i+1)
				}
				if kHom == "" {
					kHom = keyAt(homKeys, i+1)
				}
				if kNeg == "" {
					kNeg = keyAt(negKeys, i+1)
				}
				digits := strconv.Itoa(cVal)
				tokens = append(tokens, digits)
				appendKeys(kSpan, kHom, kSign, kNeg, "", wholeKeyClockColon, "", "", tokStart[i], tokEnd[i+1])
				exactEdits = append(exactEdits, exactRuneEdit{
					start:       tokStart[i],
					end:         tokEnd[i+1],
					replacement: digits,
				})
				lastStandaloneNum = false
				lastNumEnd = -1
				lastSpanKey = kSpan
				resetTime()
				i = i + 1
				continue
			}
		}
		if n, ok := tensWords[w]; ok {
			numStart, numEnd := -1, -1
			rawOK := true
			if tokStart != nil {
				numStart, numEnd = tokStart[i], tokEnd[i]
				rawOK = hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], w)
			}
			if i+1 < len(raw) && canFoldAcross(i) {
				if u, ok := onesWords[raw[i+1]]; ok && u >= 1 && u <= 9 {
					n += u
					if kSpan == "" {
						kSpan = keyAt(spanKeys, i+1)
					}
					if kHom == "" {
						kHom = keyAt(homKeys, i+1)
					}
					if kSign == "" {
						kSign = keyAt(signKeys, i+1)
					}
					if kNeg == "" {
						kNeg = keyAt(negKeys, i+1)
					}
					if tokStart != nil {
						rawOK = rawOK &&
							isValidCompoundNumberGap(rs, tokEnd[i], tokStart[i+1]) &&
							hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], raw[i+1])
						numEnd = tokEnd[i+1]
					}
					i++
				}
			}
			wKey := ""
			if foldPercent && rawOK && hasStandaloneWholeLeftBoundary(rs, numStart) && hasStandaloneWholeRightBoundary(rs, numEnd) {
				wKey = wholeKeyStandalone
			}
			decKey := ""
			if foldPercent && isHalfSpokenDecimalAt(raw, spanKeys, rs, tokStart, tokEnd, i) {
				decKey = decimalKeyHalfSpoken
			}
			tokens = append(tokens, strconv.Itoa(n))
			appendKeys(kSpan, kHom, kSign, kNeg, "", wKey, decKey, "", numStart, numEnd)
			lastStandaloneNum = foldPercent && rawOK && hasStandaloneLeftBoundary(rs, numStart)
			lastNumEnd = numEnd
			lastSpanKey = kSpan
			if foldPercent && prevTimeKind == timeHourSpoken &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				rawOK && n >= 20 && n <= 59 &&
				isHorizontalSpaceRange(rs, prevTimeEnd, numStart) {
				prevTimeKind = timeHourMinSpoken
				prevTimeMinIdx = len(tokens) - 1
				prevTimeEnd = numEnd
				prevTimeSpanKey = kSpan
			} else {
				resetTime()
			}
			continue
		}
		if n, ok := onesWords[w]; ok {
			numStart, numEnd := -1, -1
			rawOK := true
			hadHundred := false
			if tokStart != nil {
				numStart, numEnd = tokStart[i], tokEnd[i]
				rawOK = hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], w)
			}
			if !foldPercent && i+1 < len(raw) && canFoldAcross(i) && raw[i+1] == "hundred" {
				n *= 100
				hadHundred = true
				if kSpan == "" {
					kSpan = keyAt(spanKeys, i+1)
				}
				if kHom == "" {
					kHom = keyAt(homKeys, i+1)
				}
				if kSign == "" {
					kSign = keyAt(signKeys, i+1)
				}
				if kNeg == "" {
					kNeg = keyAt(negKeys, i+1)
				}
				if tokStart != nil {
					rawOK = rawOK &&
						isValidCompoundNumberGap(rs, tokEnd[i], tokStart[i+1]) &&
						hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], raw[i+1])
					numEnd = tokEnd[i+1]
				}
				i++
			}
			wKey := ""
			if foldPercent && rawOK && hasStandaloneWholeLeftBoundary(rs, numStart) && hasStandaloneWholeRightBoundary(rs, numEnd) {
				wKey = wholeKeyStandalone
			}
			decKey := ""
			if foldPercent && isHalfSpokenDecimalAt(raw, spanKeys, rs, tokStart, tokEnd, i) {
				decKey = decimalKeyHalfSpoken
			}
			tokens = append(tokens, strconv.Itoa(n))
			appendKeys(kSpan, kHom, kSign, kNeg, "", wKey, decKey, "", numStart, numEnd)
			lastStandaloneNum = foldPercent && rawOK && hasStandaloneLeftBoundary(rs, numStart)
			lastNumEnd = numEnd
			lastSpanKey = kSpan
			if foldPercent && !hadHundred && rawOK {
				if prevTimeKind == timeHourSpoken &&
					(spanKeys == nil || kSpan == prevTimeSpanKey) &&
					n >= 10 && n <= 19 &&
					isHorizontalSpaceRange(rs, prevTimeEnd, numStart) {
					prevTimeKind = timeHourMinSpoken
					prevTimeMinIdx = len(tokens) - 1
					prevTimeEnd = numEnd
					prevTimeSpanKey = kSpan
				} else if n >= 1 && n <= 12 && hasStandaloneTimeLeftBoundary(rs, numStart) {
					prevTimeKind = timeHourSpoken
					prevTimeHourIdx = len(tokens) - 1
					prevTimeMinIdx = -1
					prevTimeEnd = numEnd
					prevTimeSpanKey = kSpan
				} else {
					resetTime()
				}
			} else {
				resetTime()
			}
			continue
		}
		if foldPercent && w == "%" {
			if lastStandaloneNum &&
				(spanKeys == nil || kSpan == lastSpanKey) &&
				isStandalonePercentGap(rs, lastNumEnd, tokStart[i], false) &&
				hasStandalonePercentRightBoundary(rs, tokEnd[i]) {
				tokens = append(tokens, "%")
			} else {
				tokens = append(tokens, "%raw")
			}
			appendKeys(kSpan, kHom, kSign, kNeg, "", "", "", "", tokStart[i], tokEnd[i])
			lastStandaloneNum = false
			lastNumEnd = -1
			lastSpanKey = kSpan
			resetTime()
			continue
		}
		if foldPercent && w == "percent" {
			if lastStandaloneNum &&
				(spanKeys == nil || kSpan == lastSpanKey) &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "percent") &&
				isStandalonePercentGap(rs, lastNumEnd, tokStart[i], true) &&
				hasStandalonePercentRightBoundary(rs, tokEnd[i]) {
				tokens = append(tokens, "%")
			} else {
				tokens = append(tokens, "percent")
			}
			appendKeys(kSpan, kHom, kSign, kNeg, "", "", "", "", tokStart[i], tokEnd[i])
			lastStandaloneNum = false
			lastNumEnd = -1
			lastSpanKey = kSpan
			resetTime()
			continue
		}
		if foldPercent {
			if digits, period, dEnd, mEnd, ok := parseJoinedMeridiemToken(rs, tokStart[i], tokEnd[i]); ok {
				joinedHourOK := isValidClockHourSpan(rs, tokStart[i], dEnd) && hasStandaloneTimeLeftBoundary(rs, tokStart[i])
				joinedMinOK := prevTimeKind == timeHourNumeric &&
					(spanKeys == nil || kSpan == prevTimeSpanKey) &&
					tokStart[i] == prevTimeEnd+1 && rs[prevTimeEnd] == ':' &&
					isValidClockMinuteSpan(rs, tokStart[i], dEnd)
				if joinedMinOK && digits == "00" {
					// Joined "3:00pm" folds to hour-only "3 pm".
					if prevTimeHourIdx >= 0 && prevTimeHourIdx < len(outMeridKeys) {
						outMeridKeys[prevTimeHourIdx] = meridiemKeyHourOnly
						outWholeKeys[prevTimeHourIdx] = wholeKeyStandalone
					}
					tokens = append(tokens, period)
					appendKeys(kSpan, "", "", kNeg, meridiemKeyHourOnlyPeriod, "", "", "", tokStart[i], mEnd)
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       prevTimeEnd,
						end:         mEnd,
						replacement: " " + period,
					})
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
				if joinedHourOK || joinedMinOK {
					digitKey := meridiemKeyHourOnly
					periodKey := meridiemKeyHourOnlyPeriod
					if joinedMinOK {
						if prevTimeHourIdx >= 0 && prevTimeHourIdx < len(outMeridKeys) {
							outMeridKeys[prevTimeHourIdx] = meridiemKeyHourMinHour
							outWholeKeys[prevTimeHourIdx] = wholeKeyStandalone
						}
						digitKey = meridiemKeyHourMinMin
						periodKey = meridiemKeyHourMinPeriod
					}
					tokens = append(tokens, digits)
					appendKeys(kSpan, "", "", kNeg, digitKey, wholeKeyStandalone, "", "", tokStart[i], dEnd)
					tokens = append(tokens, period)
					appendKeys(kSpan, "", "", kNeg, periodKey, "", "", "", dEnd, mEnd)
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         mEnd,
						replacement: digits + " " + period,
					})
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
			// "<hour> o'clock" before a confirming meridiem ("three o'clock
			// p.m.") drops "o'clock" and keeps the hour-only time pending.
			// The raw spelling must be exactly "o'clock" or "o’clock".
			if w == "oclock" &&
				(prevTimeKind == timeHourNumeric || prevTimeKind == timeHourSpoken) &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				isHorizontalSpaceRange(rs, prevTimeEnd, tokStart[i]) &&
				tokEnd[i]-tokStart[i] == 7 && rs[tokStart[i]] == 'o' &&
				(rs[tokStart[i]+1] == '\'' || rs[tokStart[i]+1] == '\u2019') &&
				hasContiguousRawSpelling(rs, tokStart[i]+2, tokEnd[i], "clock") &&
				meridiemAhead(i+1, tokEnd[i]) {
				exactEdits = append(exactEdits, exactRuneEdit{start: prevTimeEnd, end: tokEnd[i]})
				prevTimeEnd = tokEnd[i]
				lastStandaloneNum = false
				lastNumEnd = -1
				lastSpanKey = kSpan
				continue
			}
			// Spoken "<hour> oh <1..9>" before a confirming meridiem ("nine
			// oh five a.m.") folds the minute to "0N", so it groups like the
			// "05" of "9:05 AM".
			if w == "oh" && prevTimeKind == timeHourSpoken &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				i+1 < len(raw) && canFoldAcross(i) &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "oh") &&
				isHorizontalSpaceRange(rs, prevTimeEnd, tokStart[i]) &&
				isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) {
				if d, ok := onesWords[raw[i+1]]; ok && d >= 1 && d <= 9 &&
					hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], raw[i+1]) &&
					meridiemAhead(i+2, tokEnd[i+1]) {
					if kNeg == "" {
						kNeg = keyAt(negKeys, i+1)
					}
					minute := "0" + strconv.Itoa(d)
					tokens = append(tokens, minute)
					appendKeys(kSpan, "", keyAt(signKeys, i+1), kNeg, "", wholeKeyStandalone, "", "", tokStart[i], tokEnd[i+1])
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         tokEnd[i+1],
						replacement: minute,
					})
					prevTimeKind = timeHourMinSpoken
					prevTimeMinIdx = len(tokens) - 1
					prevTimeEnd = tokEnd[i+1]
					i++
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					continue
				}
			}
			if (w == "am" || w == "pm") && prevTimeKind != timeNone &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				isHorizontalSpaceRange(rs, prevTimeEnd, tokStart[i]) {
				if period, _, ok := parseStandaloneMeridiemSuffix(rs, tokStart[i], tokEnd[i]); ok && period == w {
					dropZeroMinute()
					periodKey := confirmPrevTime()
					tokens = append(tokens, w)
					appendKeys(kSpan, kHom, kSign, kNeg, periodKey, "", "", "", tokStart[i], tokEnd[i])
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
			if (w == "a" || w == "p") && i+1 < len(raw) && raw[i+1] == "m" && canFoldAcross(i) &&
				prevTimeKind != timeNone &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				isHorizontalSpaceRange(rs, prevTimeEnd, tokStart[i]) {
				if period, mEnd, ok := parseSpacedMeridiemPair(rs, tokStart[i], tokEnd[i], tokStart[i+1], tokEnd[i+1], w, raw[i+1]); ok {
					dropZeroMinute()
					periodKey := confirmPrevTime()
					tokens = append(tokens, period)
					appendKeys(kSpan, "", "", kNeg, periodKey, "", "", "", tokStart[i], mEnd)
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         mEnd,
						replacement: period,
					})
					i++
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
			if w == "in" && i > ambiguousUntil && i+2 < len(raw) && raw[i+1] == "the" &&
				(prevTimeKind == timeHourNumeric || prevTimeKind == timeHourSpoken) &&
				prevTimeHourIdx >= 0 && prevTimeHourIdx < len(tokens) && prevTimeHourIdx < len(outMeridKeys) &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				canFoldAcross(i) && canFoldAcross(i+1) &&
				isHorizontalSpaceRange(rs, prevTimeEnd, tokStart[i]) &&
				isHorizontalSpaceRange(rs, tokEnd[i], tokStart[i+1]) &&
				isHorizontalSpaceRange(rs, tokEnd[i+1], tokStart[i+2]) &&
				hasContiguousRawSpelling(rs, tokStart[i], tokEnd[i], "in") &&
				hasContiguousRawSpelling(rs, tokStart[i+1], tokEnd[i+1], "the") &&
				hasContiguousRawSpelling(rs, tokStart[i+2], tokEnd[i+2], raw[i+2]) &&
				hasStandaloneTimeRightBoundary(rs, tokEnd[i+2]) {
				if period, dpKey, ok := parseStandaloneDayPartTime(tokens[prevTimeHourIdx], raw[i+2]); ok {
					outMeridKeys[prevTimeHourIdx] = meridiemKeyHourOnly
					tokens = append(tokens, period)
					appendKeys(kSpan, "", "", kNeg, dpKey, "", "", "", tokStart[i], tokEnd[i+2])
					exactEdits = append(exactEdits, exactRuneEdit{
						start:       tokStart[i],
						end:         tokEnd[i+2],
						replacement: period,
					})
					i += 2
					lastStandaloneNum = false
					lastNumEnd = -1
					lastSpanKey = kSpan
					resetTime()
					continue
				}
			}
		}
		wKey := ""
		if foldPercent && isPureIntToken(w) {
			if hasValidRawNumericSpan(rs, tokStart[i], tokEnd[i]) &&
				hasStandaloneWholeLeftBoundary(rs, tokStart[i]) &&
				hasStandaloneWholeRightBoundary(rs, tokEnd[i]) {
				wKey = wholeKeyStandalone
				if kSign == "" &&
					isStandalonePairedYearDigits(rs, tokStart[i], tokEnd[i]) &&
					!hasSuffixCurrencyAfter(raw, spanKeys, rs, tokStart, tokEnd, i) {
					wKey = wholeKeyStandaloneYear
				}
			} else if i > 0 && len(outWholeKeys) > 0 && isPureIntToken(raw[i-1]) &&
				(spanKeys == nil || kSpan == lastSpanKey) &&
				isStandaloneClockColonPair(rs, tokStart[i-1], tokEnd[i-1], tokStart[i], tokEnd[i]) {
				outWholeKeys[len(outWholeKeys)-1] = wholeKeyStandalone
				wKey = wholeKeyStandalone
			}
		}
		decKey := ""
		if foldPercent && isPureDecimalToken(w) &&
			hasValidRawNumericSpan(rs, tokStart[i], tokEnd[i]) &&
			hasStandaloneLeftBoundary(rs, tokStart[i]) &&
			hasStandaloneDecimalRightBoundary(rs, tokEnd[i]) {
			decKey = decimalKeyStandalone
		}
		iKey := ""
		if foldPercent && isStandaloneHashIssueAt(rs, tokStart[i], tokEnd[i], w) && kSign == "" {
			iKey = issueKeyHash
		} else if foldPercent && i > 0 && isStandaloneBareIssueDigitsAt(rs, tokEnd[i-1], tokStart[i], tokEnd[i], w, kSign) {
			iKey = issueKeyBareDigits
		}
		rStart, rEnd := -1, -1
		if tokStart != nil {
			rStart, rEnd = tokStart[i], tokEnd[i]
		}
		tokens = append(tokens, w)
		appendKeys(kSpan, kHom, kSign, kNeg, "", wKey, decKey, iKey, rStart, rEnd)
		if foldPercent && isPureNumberToken(w) && hasValidRawNumericSpan(rs, tokStart[i], tokEnd[i]) && hasStandaloneLeftBoundary(rs, tokStart[i]) {
			lastStandaloneNum = true
			lastNumEnd = tokEnd[i]
		} else {
			lastStandaloneNum = false
			lastNumEnd = -1
		}
		if foldPercent && isPureNumberToken(w) {
			if prevTimeKind == timeHourNumeric &&
				(spanKeys == nil || kSpan == prevTimeSpanKey) &&
				tokStart[i] == prevTimeEnd+1 && rs[prevTimeEnd] == ':' &&
				isValidClockMinuteSpan(rs, tokStart[i], tokEnd[i]) {
				prevTimeKind = timeHourMinNumeric
				prevTimeMinIdx = len(tokens) - 1
				prevTimeMinStart = tokStart[i]
				prevTimeEnd = tokEnd[i]
				prevTimeSpanKey = kSpan
			} else if isValidClockHourSpan(rs, tokStart[i], tokEnd[i]) && hasStandaloneTimeLeftBoundary(rs, tokStart[i]) {
				prevTimeKind = timeHourNumeric
				prevTimeHourIdx = len(tokens) - 1
				prevTimeMinIdx = -1
				prevTimeEnd = tokEnd[i]
				prevTimeSpanKey = kSpan
			} else {
				resetTime()
			}
		} else {
			resetTime()
		}
		lastSpanKey = kSpan
	}
	flushAmbiguous()
	return tokens, outSpanKeys, outHomKeys, outSignKeys, outNegKeys, outMeridKeys, outWholeKeys, outDecKeys, outIssueKeys, outStart, outEnd, exactEdits
}

func isNumberToken(t string) bool {
	return t != "" && unicode.IsDigit([]rune(t)[0])
}

// isPureNumberToken reports whether t is a plain ASCII integer or single-dot
// decimal token, excluding version strings ("1.2.3") and unit-suffixed or
// alphanumeric tokens ("5ms", "1st").
func isPureNumberToken(t string) bool {
	if t == "" {
		return false
	}
	dotSeen := false
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if c == '.' && !dotSeen && i > 0 && i+1 < len(t) {
			dotSeen = true
			continue
		}
		return false
	}
	return true
}

// numbersEqual reports whether both token lists carry the same numbers in the
// same order. A leading zero ("03" versus "3") is not material.
func numbersEqual(a, b []string) bool {
	na, nb := numbersOf(a), numbersOf(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}

func normalizeNumberToken(t string) string {
	if t2 := strings.TrimLeft(t, "0"); t2 != "" && t2[0] != '.' && t2[0] != ',' {
		return t2
	} else if t2 == "" {
		return "0"
	}
	return t
}

func numbersOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if isNumberToken(t) {
			out = append(out, normalizeNumberToken(t))
		}
	}
	return out
}

// canonicalUnitWords maps material unit symbols and spoken unit words to a
// canonical unit class. "%" and "$" are already normalized from "percent" and
// "dollar"/"dollars" (and prefix "$5" -> "5 $") by exactTokens.
var canonicalUnitWords = map[string]string{
	"%": "%", "$": "$",
	"€": "€", "euro": "€", "euros": "€",
	"£": "£", "pound": "£", "pounds": "£",
	"¥": "¥", "yen": "¥",
	"cent": "cent", "cents": "cent",
	"ms": "ms", "millisecond": "ms", "milliseconds": "ms",
	"sec": "second", "secs": "second", "second": "second", "seconds": "second",
	"min": "minute", "mins": "minute", "minute": "minute", "minutes": "minute",
	"hr": "hour", "hrs": "hour", "hour": "hour", "hours": "hour",
	"day": "day", "days": "day",
	"week": "week", "weeks": "week",
	"month": "month", "months": "month",
	"year": "year", "years": "year",
	"byte": "byte", "bytes": "byte",
	"kb": "kb", "kilobyte": "kb", "kilobytes": "kb",
	"mb": "mb", "megabyte": "mb", "megabytes": "mb",
	"gb": "gb", "gigabyte": "gb", "gigabytes": "gb",
	"tb": "tb", "terabyte": "tb", "terabytes": "tb",
}

var prefixCurrencySymbols = map[string]string{
	"€": "€", "£": "£", "¥": "¥",
}

// valueUnitsOf binds each number token in exactTokens output to its adjacent
// magnitude word and material unit in order. Reusing exactTokens preserves
// material-symbol normalization ("%"/"percent", "$"/"dollars", "$5" -> "5 $")
// without altering tokenize or broadening LCS acceptance.
func valueUnitsOf(ts []string) []string {
	var out []string
	for i, t := range ts {
		if !isNumberToken(t) {
			continue
		}
		mag, unit := "", ""
		if i+1 < len(ts) {
			if m, ok := magnitudeWords[ts[i+1]]; ok {
				mag = m
				if i+2 < len(ts) {
					if u, ok := canonicalUnitWords[ts[i+2]]; ok {
						unit = u
					}
				}
			} else if u, ok := canonicalUnitWords[ts[i+1]]; ok {
				unit = u
				// exactTokens normalizes "$2 million" to ["2", "$", "million"].
				if unit == "$" && i+2 < len(ts) {
					if m, ok := magnitudeWords[ts[i+2]]; ok {
						mag = m
					}
				}
			}
		}
		if unit == "" && i > 0 {
			if u, ok := prefixCurrencySymbols[ts[i-1]]; ok {
				unit = u
			}
		}
		out = append(out, normalizeNumberToken(t)+":"+mag+":"+unit)
	}
	return out
}

// magnitudeWords maps spoken scale words that survive foldNumbers (for
// example "thousand", "million", "billion", and plural forms) to a canonical
// class so a scale swap cannot hide inside the LCS tolerance.
var magnitudeWords = map[string]string{
	"hundred":   "hundred",
	"hundreds":  "hundred",
	"thousand":  "thousand",
	"thousands": "thousand",
	"million":   "million",
	"millions":  "million",
	"billion":   "billion",
	"billions":  "billion",
	"trillion":  "trillion",
	"trillions": "trillion",
}

func magnitudeOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if m, ok := magnitudeWords[t]; ok {
			out = append(out, m)
		}
	}
	return out
}

// timezoneWords are unambiguous timezone abbreviations guarded anywhere in text.
var timezoneWords = map[string]bool{
	"utc": true, "gmt": true,
	"pst": true, "pdt": true,
	"mst": true, "mdt": true,
	"cst": true, "cdt": true,
	"est": true, "edt": true,
	"akst": true, "akdt": true, "hst": true,
	"nst": true, "ndt": true,
	"bst": true, "cet": true, "cest": true,
	"eet": true, "eest": true,
	"ist": true, "jst": true, "kst": true,
	"sgt": true, "hkt": true,
	"aest": true, "aedt": true, "acst": true, "acdt": true, "awst": true,
	"nzst": true, "nzdt": true,
}

// timeContextTimezoneWords are shorter or dual-use timezone tokens guarded
// only when they immediately follow a numeric time or AM/PM meridiem.
var timeContextTimezoneWords = map[string]bool{
	"pt": true, "mt": true, "ct": true, "et": true,
	"ast": true, "adt": true,
	"pacific": true, "mountain": true, "central": true, "eastern": true, "atlantic": true,
}

func precededByTime(ts []string, i int) bool {
	if i <= 0 {
		return false
	}
	if isNumberToken(ts[i-1]) {
		return true
	}
	return (ts[i-1] == "am" || ts[i-1] == "pm") && i > 1 && isNumberToken(ts[i-2])
}

// signedZoneAt returns the canonical timezone token at ts[i] (from exactTokens),
// preserving "+"/"-" signs on numeric UTC/GMT offsets (e.g. "utc+", "utc-").
func signedZoneAt(ts []string, i int) (string, bool) {
	t := ts[i]
	if !timezoneWords[t] && (!timeContextTimezoneWords[t] || !precededByTime(ts, i)) {
		return "", false
	}
	if (t == "utc" || t == "gmt") && i+2 < len(ts) && isNumberToken(ts[i+2]) {
		switch ts[i+1] {
		case "+":
			return t + "+", true
		case "-", "\u2212":
			return t + "-", true
		}
	}
	return t, true
}

func timezoneOf(ts []string) []string {
	var out []string
	for i := range ts {
		if z, ok := signedZoneAt(ts, i); ok {
			out = append(out, z)
		}
	}
	return out
}

// valueZonesOf binds each number token in exactTokens output to any timezone
// token that follows it directly or after an AM/PM meridiem.
func valueZonesOf(ts []string) []string {
	var out []string
	for i, t := range ts {
		if !isNumberToken(t) {
			continue
		}
		zone := ""
		j := i + 1
		if j < len(ts) && (ts[j] == "am" || ts[j] == "pm") {
			j++
		}
		if j < len(ts) {
			if z, ok := signedZoneAt(ts, j); ok {
				zone = z
			}
		}
		out = append(out, normalizeNumberToken(t)+":"+zone)
	}
	return out
}

// trailingZoneTruncated reports whether wz and gz differ only because a
// timezone token at the very end of exactWant was cut off.
func trailingZoneTruncated(exactWant, wz, gz []string) bool {
	if len(exactWant) == 0 || len(wz) == 0 || len(wz) != len(gz) {
		return false
	}
	if _, ok := signedZoneAt(exactWant, len(exactWant)-1); !ok {
		return false
	}
	last := len(wz) - 1
	return slices.Equal(wz[:last], gz[:last]) && strings.HasSuffix(gz[last], ":")
}

func lcsLen(a, b []string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			switch {
			case a[i-1] == b[j-1]:
				cur[j] = prev[j-1] + 1
			case prev[j] >= cur[j-1]:
				cur[j] = prev[j]
			default:
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

var polarityWords = map[string]string{
	"no": "no", "never": "never", "none": "none", "nothing": "nothing",
	"nobody": "nobody", "nor": "nor", "neither": "neither", "without": "without",
	// Plain negation: "not", "cannot" and every folded "n't" contraction
	// count as the same token, so "do not" and "don't" agree.
	"not": "not", "cannot": "not",
}

// polarityOf returns the polarity words of ts in order. Contractions have had
// their apostrophes folded away ("didn't" -> "didnt").
func polarityOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if p, ok := polarityWords[t]; ok {
			out = append(out, p)
		} else if negContractions[t] {
			out = append(out, "not")
		}
	}
	return out
}

var negContractions = map[string]bool{
	"dont": true, "doesnt": true, "didnt": true,
	"isnt": true, "arent": true, "wasnt": true, "werent": true, "couldnt": true,
	"wouldnt": true, "shouldnt": true, "hasnt": true, "havent": true,
	"hadnt": true, "mustnt": true, "neednt": true, "aint": true,
}

// outcomeWords maps words that state how something turned out to a canonical
// class. A flip between classes ("passed" to "failed") changes the meaning of
// a sentence while moving one token, which the LCS tolerance cannot see on
// long text. Inflections of one word share a class so they stay harmless.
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
	"complete": "complete", "completed": "complete", "incomplete": "incomplete",
	"online": "online", "offline": "offline",
	"up": "up", "down": "down",
	"approve": "approve", "approved": "approve", "approves": "approve", "approving": "approve", "approval": "approve",
	"block": "block", "blocked": "block", "blocks": "block", "blocking": "block",
	"unblock": "unblock", "unblocked": "unblock", "unblocks": "unblock", "unblocking": "unblock",
	"enable": "enable", "enabled": "enable", "enables": "enable", "enabling": "enable",
	"disable": "disable", "disabled": "disable", "disables": "disable", "disabling": "disable",
	"true": "true", "false": "false",
}

// outcomeOf returns the outcome classes of ts in order.
func outcomeOf(ts []string) []string {
	var out []string
	for _, t := range ts {
		if c, ok := outcomeWords[t]; ok {
			out = append(out, c)
		}
	}
	return out
}

// dayPartWords are spoken parts of the day, compared like outcome words.
var dayPartWords = map[string]bool{"morning": true, "afternoon": true, "evening": true}

// meridiemOf returns, in order, the AM/PM markers that follow a number and the
// spoken parts of the day. A bare "am" is the verb and is ignored. Dropping a
// marker is a change too, so the lists must match exactly.
func meridiemOf(ts []string) []string {
	var out []string
	for i, t := range ts {
		switch {
		case (t == "am" || t == "pm") && i > 0 && isNumberToken(ts[i-1]):
			out = append(out, t)
		case dayPartWords[t]:
			out = append(out, t)
		}
	}
	return out
}

// articleWords are ordinary articles that may be inserted, deleted, or
// substituted for one another, except when "a" serves as a choice label
// immediately following a choice introducer.
var articleWords = map[string]bool{
	"a": true, "an": true, "the": true,
}

// choiceIntroducers are words after which "a" functions as a choice label
// (e.g. "Option A", "Plan A", "Tier A", "queue A", "project A") rather than an
// ignorable article.
var choiceIntroducers = map[string]bool{
	"option": true, "choice": true, "plan": true, "tier": true,
	"track": true, "step": true, "phase": true, "group": true,
	"grade": true, "type": true, "class": true, "part": true,
	"section": true, "variant": true, "candidate": true, "alternative": true,
	"level": true, "stage": true, "item": true, "case": true,
	"model": true, "mode": true, "version": true, "path": true, "route": true,
	"queue": true, "project": true, "code": true, "select": true,
	"pick": true, "choose": true, "cluster": true, "zone": true,
	"region": true, "pool": true, "bucket": true, "node": true,
	"slot": true, "branch": true, "service": true, "server": true,
	"host": true, "channel": true, "lane": true, "shard": true,
	"partition": true, "replica": true, "target": true, "profile": true,
}

// nonArticleFollowers are words that cannot start an English noun phrase
// immediately after the indefinite article "a"; when "a" appears before one of
// these (or at the end of the utterance), it is a standalone choice/identifier
// label rather than an ignorable article.
var nonArticleFollowers = map[string]bool{
	"from": true, "to": true, "for": true, "in": true, "on": true, "at": true,
	"by": true, "of": true, "with": true, "without": true, "into": true,
	"onto": true, "about": true, "over": true, "under": true, "through": true,
	"between": true, "against": true, "before": true, "after": true,
	"during": true, "until": true, "as": true, "than": true,
	"or": true, "and": true, "but": true, "nor": true, "if": true,
	"when": true, "while": true, "where": true, "because": true,
	"since": true, "unless": true, "that": true, "which": true,
	"who": true, "whom": true, "whose": true,
	"is": true, "are": true, "was": true, "were": true,
	"be": true, "been": true, "being": true,
	"has": true, "have": true, "had": true,
	"will": true, "would": true, "shall": true, "should": true,
	"can": true, "could": true, "may": true, "might": true, "must": true,
	"do": true, "does": true, "did": true, "not": true, "then": true,
	"today": true, "tomorrow": true, "yesterday": true,
}

// harmlessFillerWords are pure hesitation and politeness fillers that do not
// alter scope, assent, certainty, target, or choice labels. Words such as
// "just", "ok", "okay", "basically", "that", and "a" are deliberately excluded
// from this global set.
var harmlessFillerWords = map[string]bool{
	"um": true, "uh": true, "ah": true, "er": true, "erm": true, "hmm": true,
	"please": true, "actually": true,
}

// complementizerIntroducers are reporting and epistemic words after which
// "that" may be omitted or inserted as an optional clause complementizer.
var complementizerIntroducers = map[string]bool{
	"said": true, "say": true, "says": true,
	"confirmed": true, "confirm": true, "confirms": true,
	"noted": true, "note": true, "notes": true,
	"reported": true, "report": true, "reports": true,
	"mentioned": true, "mention": true, "mentions": true,
	"stated": true, "state": true, "states": true,
	"explained": true, "explain": true, "explains": true,
	"indicated": true, "indicate": true, "indicates": true,
	"showed": true, "show": true, "shows": true,
	"found": true, "find": true, "finds": true,
	"thought": true, "think": true, "thinks": true,
	"believed": true, "believe": true, "believes": true,
	"heard": true, "hear": true, "hears": true,
	"knew": true, "know": true, "knows": true,
	"noticed": true, "notice": true, "notices": true,
	"realized": true, "realize": true, "realizes": true,
	"remembered": true, "remember": true, "remembers": true,
	"assumed": true, "assume": true, "assumes": true,
	"suggested": true, "suggest": true, "suggests": true,
	"assured": true, "assure": true, "assures": true,
	"warned": true, "warn": true, "warns": true,
	"promised": true, "promise": true, "promises": true,
	"agreed": true, "agree": true, "agrees": true,
	"verified": true, "verify": true, "verifies": true,
	"announced": true, "announce": true, "announces": true,
	"added": true, "add": true, "adds": true,
	"replied": true, "reply": true, "replies": true,
	"told": true, "tell": true, "tells": true,
	"asked": true, "ask": true, "asks": true,
	"sure": true, "glad": true, "confident": true, "aware": true, "clear": true,
}

// nonClauseFollowers are words after "that" indicating a demonstrative pronoun
// object (e.g. "confirmed that before Friday") rather than a clause subject.
var nonClauseFollowers = map[string]bool{
	"before": true, "after": true, "during": true, "until": true,
	"when": true, "while": true, "because": true, "since": true,
	"if": true, "unless": true, "and": true, "or": true, "but": true,
	"for": true, "with": true, "without": true, "on": true, "in": true,
	"at": true, "to": true, "from": true, "by": true, "of": true,
	"as": true, "into": true, "onto": true, "about": true, "over": true,
	"under": true, "through": true, "between": true, "against": true,
	"today": true, "tomorrow": true, "yesterday": true,
}

func isSingleLetterToken(t string) bool {
	if len(t) != 1 {
		return false
	}
	return t[0] >= 'a' && t[0] <= 'z'
}

func isChoiceLabelA(ts []string, idx int) bool {
	if ts[idx] != "a" {
		return false
	}
	if idx > 0 && (choiceIntroducers[ts[idx-1]] || isSingleLetterToken(ts[idx-1])) {
		return true
	}
	if idx+1 >= len(ts) {
		return true
	}
	return nonArticleFollowers[ts[idx+1]] || isSingleLetterToken(ts[idx+1])
}

func isBoundedComplementizerThat(ts []string, idx int) bool {
	if ts[idx] != "that" || idx == 0 || idx+1 >= len(ts) {
		return false
	}
	return complementizerIntroducers[ts[idx-1]] && !nonClauseFollowers[ts[idx+1]]
}

// isApprovedSingleTokenEdit reports whether ts[idx] may be omitted or inserted
// without altering meaning.
func isApprovedSingleTokenEdit(ts []string, idx int) bool {
	t := ts[idx]
	if harmlessFillerWords[t] {
		return true
	}
	if articleWords[t] {
		return !isChoiceLabelA(ts, idx)
	}
	if t == "that" {
		return isBoundedComplementizerThat(ts, idx)
	}
	// Preserve non-meridiem "I am" -> "I" control.
	if t == "am" && idx > 0 && ts[idx-1] == "i" {
		return true
	}
	return false
}

// isApprovedSubstitution reports whether want[wi] and got[gi] may align as a
// harmless 1-to-1 token substitution.
func isApprovedSubstitution(want []string, wi int, got []string, gi int) bool {
	wt, gt := want[wi], got[gi]
	if articleWords[wt] && articleWords[gt] {
		return !isChoiceLabelA(want, wi) && !isChoiceLabelA(got, gi)
	}
	if wc, okW := outcomeWords[wt]; okW {
		if gc, okG := outcomeWords[gt]; okG && wc == gc {
			return true
		}
	}
	return false
}

func spanKeysCompatible(wantKey, gotKey string) bool {
	return wantKey == "" || gotKey == "" || wantKey == gotKey
}

// editsAllowed reports whether want can align to got using only exact token
// matches and approved harmless edits (bounded fillers, ordinary articles with
// choice labels guarded on both sides, bounded complementizer "that",
// non-meridiem "I am", and same-class outcome inflections). When both aligned
// tokens carry an explicit owner/repo span key, their canonical slash-delimited
// keys must also match at that occurrence. For apostrophe-stripping homographs
// and raw unary numeric signs, aligned tokens must carry the same key at that
// occurrence. Any key-slice length mismatch fails closed (returns false without
// panicking or shifting keys). It uses two rolling rows of O(len(got)) memory,
// matching lcsLen.
func negKeysCompatible(wantKey, gotKey string) bool {
	if wantKey == negKeyContracted {
		return gotKey == negKeyContracted || gotKey == negKeyExpanded
	}
	if gotKey == negKeyContracted {
		return wantKey == negKeyContracted || wantKey == negKeyExpanded
	}
	return true
}

func decimalKeysCompatible(wantKey, gotKey string) bool {
	if wantKey == decimalKeyHalfSpoken || gotKey == decimalKeyHalfSpoken {
		return wantKey == gotKey
	}
	if wantKey == decimalKeyFolded {
		return gotKey == decimalKeyFolded || gotKey == decimalKeyStandalone
	}
	if gotKey == decimalKeyFolded {
		return wantKey == decimalKeyFolded || wantKey == decimalKeyStandalone
	}
	return true
}

func editsAllowed(want, got, wantSpanKeys, gotSpanKeys, wantHomographKeys, gotHomographKeys, wantSignKeys, gotSignKeys []string) bool {
	return editsAllowedWithNeg(
		want, got,
		wantSpanKeys, gotSpanKeys,
		wantHomographKeys, gotHomographKeys,
		wantSignKeys, gotSignKeys,
		make([]string, len(want)), make([]string, len(got)),
	)
}

func editsAllowedWithNeg(want, got, wantSpanKeys, gotSpanKeys, wantHomographKeys, gotHomographKeys, wantSignKeys, gotSignKeys, wantNegKeys, gotNegKeys []string) bool {
	return editsAllowedWithKeys(
		want, got,
		wantSpanKeys, gotSpanKeys,
		wantHomographKeys, gotHomographKeys,
		wantSignKeys, gotSignKeys,
		wantNegKeys, gotNegKeys,
		make([]string, len(want)), make([]string, len(got)),
		make([]string, len(want)), make([]string, len(got)),
		make([]string, len(want)), make([]string, len(got)),
	)
}

func isDayPartMeridiemKey(k string) bool {
	return k == meridiemKeyDayPartMorning ||
		k == meridiemKeyDayPartAfternoon ||
		k == meridiemKeyDayPartEvening
}

func meridiemKeysCompatible(wantKey, gotKey string) bool {
	if wantKey == gotKey {
		return true
	}
	if wantKey == meridiemKeyHourOnlyPeriod && isDayPartMeridiemKey(gotKey) {
		return true
	}
	if gotKey == meridiemKeyHourOnlyPeriod && isDayPartMeridiemKey(wantKey) {
		return true
	}
	return false
}

func wholeKeysCompatible(wantKey, gotKey string) bool {
	if wantKey == wholeKeyAmbiguous || gotKey == wholeKeyAmbiguous {
		return wantKey == gotKey
	}
	if wantKey == wholeKeyClockColon {
		return gotKey == wholeKeyClockColon || gotKey == wholeKeyPairedYear
	}
	if gotKey == wholeKeyClockColon {
		return wantKey == wholeKeyClockColon || wantKey == wholeKeyPairedYear
	}
	if wantKey == wholeKeyPairedYear {
		return gotKey == wholeKeyPairedYear || gotKey == wholeKeyStandaloneYear
	}
	if gotKey == wholeKeyPairedYear {
		return wantKey == wholeKeyPairedYear || wantKey == wholeKeyStandaloneYear
	}
	if wantKey == wholeKeyFolded {
		return gotKey == wholeKeyFolded || gotKey == wholeKeyStandalone || gotKey == wholeKeyStandaloneYear
	}
	if gotKey == wholeKeyFolded {
		return wantKey == wholeKeyFolded || wantKey == wholeKeyStandalone || wantKey == wholeKeyStandaloneYear
	}
	return true
}

func isSpokenHashMarkerKey(k string) bool {
	return k == issueKeyNumber ||
		k == issueKeyHashWord ||
		k == issueKeyIssue ||
		k == issueKeyNumberDigits ||
		k == issueKeyNumberChunked
}

func isSpokenRepoHashMarkerKey(k string) bool {
	return k == issueKeyNumber ||
		k == issueKeyHashWord ||
		k == issueKeyIssue ||
		k == issueKeyNumberDigits
}

func isSpokenIssueHashMarkerKey(k string) bool {
	return k == issueKeyIssue || k == issueKeyIssueNumber
}

func issueKeysCompatible(wantKey, gotKey string) bool {
	if wantKey == gotKey {
		return true
	}
	if (wantKey == "" && gotKey == issueKeyBareDigits) || (wantKey == issueKeyBareDigits && gotKey == "") {
		return true
	}
	if (wantKey == issueKeyRepoHash && gotKey == issueKeyBareDigits) || (wantKey == issueKeyBareDigits && gotKey == issueKeyRepoHash) {
		return true
	}
	if wantKey == issueKeyHash && isSpokenHashMarkerKey(gotKey) {
		return true
	}
	if gotKey == issueKeyHash && isSpokenHashMarkerKey(wantKey) {
		return true
	}
	if wantKey == issueKeyRepoHash && isSpokenRepoHashMarkerKey(gotKey) {
		return true
	}
	if gotKey == issueKeyRepoHash && isSpokenRepoHashMarkerKey(wantKey) {
		return true
	}
	if wantKey == issueKeyIssueHash && isSpokenIssueHashMarkerKey(gotKey) {
		return true
	}
	if gotKey == issueKeyIssueHash && isSpokenIssueHashMarkerKey(wantKey) {
		return true
	}
	return false
}

const (
	adjStateNone uint8 = 1 << iota
	adjStateWantYearToPy
	adjStateWantClockToPy
	adjStateGotYearToPy
	adjStateGotClockToPy
)

// nextWholeKeyAdjState advances the alignment adjacency state for a matched
// pair of wholeKeys. It rejects directly adjacent year/clock forms (y4+cc or
// cc+y4) that lose both type cues to consecutive fully spoken paired-year
// conversions (py+py), regardless of whether the digit values are equal or
// distinct, while preserving verbatim matches, standalone conversions,
// separated forms, single-cue conversions alongside an unchanged explicit
// year or clock, and adjacent same-type pairs (y4+y4 or cc+cc).
func nextWholeKeyAdjState(prevState uint8, wantKey, gotKey string) uint8 {
	if prevState == 0 {
		return 0
	}
	switch {
	case wantKey == wholeKeyStandaloneYear && gotKey == wholeKeyPairedYear:
		if prevState&^adjStateWantClockToPy != 0 {
			return adjStateWantYearToPy
		}
		return 0
	case wantKey == wholeKeyClockColon && gotKey == wholeKeyPairedYear:
		if prevState&^adjStateWantYearToPy != 0 {
			return adjStateWantClockToPy
		}
		return 0
	case wantKey == wholeKeyPairedYear && gotKey == wholeKeyStandaloneYear:
		if prevState&^adjStateGotClockToPy != 0 {
			return adjStateGotYearToPy
		}
		return 0
	case wantKey == wholeKeyPairedYear && gotKey == wholeKeyClockColon:
		if prevState&^adjStateGotYearToPy != 0 {
			return adjStateGotClockToPy
		}
		return 0
	default:
		return adjStateNone
	}
}

func editsAllowedWithKeys(want, got, wantSpanKeys, gotSpanKeys, wantHomographKeys, gotHomographKeys, wantSignKeys, gotSignKeys, wantNegKeys, gotNegKeys, wantMeridiemKeys, gotMeridiemKeys, wantWholeKeys, gotWholeKeys, wantDecimalKeys, gotDecimalKeys []string) bool {
	return editsAllowedWithAllKeys(
		want, got,
		wantSpanKeys, gotSpanKeys,
		wantHomographKeys, gotHomographKeys,
		wantSignKeys, gotSignKeys,
		wantNegKeys, gotNegKeys,
		wantMeridiemKeys, gotMeridiemKeys,
		wantWholeKeys, gotWholeKeys,
		wantDecimalKeys, gotDecimalKeys,
		make([]string, len(want)), make([]string, len(got)),
	)
}

func editsAllowedWithAllKeys(want, got, wantSpanKeys, gotSpanKeys, wantHomographKeys, gotHomographKeys, wantSignKeys, gotSignKeys, wantNegKeys, gotNegKeys, wantMeridiemKeys, gotMeridiemKeys, wantWholeKeys, gotWholeKeys, wantDecimalKeys, gotDecimalKeys, wantIssueKeys, gotIssueKeys []string) bool {
	return editsAllowedWithAllKeysAndTexts(
		tokenizedText{}, tokenizedText{},
		want, got,
		wantSpanKeys, gotSpanKeys,
		wantHomographKeys, gotHomographKeys,
		wantSignKeys, gotSignKeys,
		wantNegKeys, gotNegKeys,
		wantMeridiemKeys, gotMeridiemKeys,
		wantWholeKeys, gotWholeKeys,
		wantDecimalKeys, gotDecimalKeys,
		wantIssueKeys, gotIssueKeys,
		make([]string, len(want)), make([]string, len(got)),
	)
}

func editsAllowedWithAllKeysAndTexts(wantText, gotText tokenizedText, want, got, wantSpanKeys, gotSpanKeys, wantHomographKeys, gotHomographKeys, wantSignKeys, gotSignKeys, wantNegKeys, gotNegKeys, wantMeridiemKeys, gotMeridiemKeys, wantWholeKeys, gotWholeKeys, wantDecimalKeys, gotDecimalKeys, wantIssueKeys, gotIssueKeys, wantSingleHashKeys, gotSingleHashKeys []string) bool {
	if len(wantSpanKeys) != len(want) || len(gotSpanKeys) != len(got) ||
		len(wantHomographKeys) != len(want) || len(gotHomographKeys) != len(got) ||
		len(wantSignKeys) != len(want) || len(gotSignKeys) != len(got) ||
		len(wantNegKeys) != len(want) || len(gotNegKeys) != len(got) ||
		len(wantMeridiemKeys) != len(want) || len(gotMeridiemKeys) != len(got) ||
		len(wantWholeKeys) != len(want) || len(gotWholeKeys) != len(got) ||
		len(wantDecimalKeys) != len(want) || len(gotDecimalKeys) != len(got) ||
		len(wantIssueKeys) != len(want) || len(gotIssueKeys) != len(got) ||
		len(wantSingleHashKeys) != len(want) || len(gotSingleHashKeys) != len(got) {
		return false
	}
	n, m := len(want), len(got)
	var wantSpanAtStart, gotSpanAtStart []int
	if len(wantText.spans) > 0 {
		wantSpanAtStart = make([]int, n)
		for idx := range wantSpanAtStart {
			wantSpanAtStart[idx] = -1
		}
		for idx, sp := range wantText.spans {
			if sp.startIdx >= 0 && sp.startIdx < n {
				wantSpanAtStart[sp.startIdx] = idx
			}
		}
	}
	if len(gotText.spans) > 0 {
		gotSpanAtStart = make([]int, m)
		for idx := range gotSpanAtStart {
			gotSpanAtStart[idx] = -1
		}
		for idx, sp := range gotText.spans {
			if sp.startIdx >= 0 && sp.startIdx < m {
				gotSpanAtStart[sp.startIdx] = idx
			}
		}
	}
	prev := make([]uint8, m+1)
	cur := make([]uint8, m+1)
	prev[0] = adjStateNone
	for j := 1; j <= m; j++ {
		if prev[j-1] != 0 && gotSingleHashKeys[j-1] == "" && isApprovedSingleTokenEdit(got, j-1) {
			prev[j] = prev[j-1]
		}
	}
	for i := 1; i <= n; i++ {
		cur[0] = 0
		if prev[0] != 0 && wantSingleHashKeys[i-1] == "" && isApprovedSingleTokenEdit(want, i-1) {
			cur[0] = prev[0]
		}
		for j := 1; j <= m; j++ {
			var state uint8
			if prev[j-1] != 0 && spanKeysCompatible(wantSpanKeys[i-1], gotSpanKeys[j-1]) &&
				wantHomographKeys[i-1] == gotHomographKeys[j-1] &&
				wantSignKeys[i-1] == gotSignKeys[j-1] &&
				negKeysCompatible(wantNegKeys[i-1], gotNegKeys[j-1]) &&
				meridiemKeysCompatible(wantMeridiemKeys[i-1], gotMeridiemKeys[j-1]) &&
				wholeKeysCompatible(wantWholeKeys[i-1], gotWholeKeys[j-1]) &&
				decimalKeysCompatible(wantDecimalKeys[i-1], gotDecimalKeys[j-1]) &&
				issueKeysCompatible(wantIssueKeys[i-1], gotIssueKeys[j-1]) &&
				wantSingleHashKeys[i-1] == gotSingleHashKeys[j-1] &&
				(want[i-1] == got[j-1] || isApprovedSubstitution(want, i-1, got, j-1)) {
				boundaryOK := true
				if wantSpanAtStart != nil && wantSpanAtStart[i-1] >= 0 && gotSpanKeys[j-1] == "" {
					boundaryOK = isIntactSpokenOwnerRepoSpan(gotText, j-1, wantText.spans[wantSpanAtStart[i-1]])
				}
				if boundaryOK && gotSpanAtStart != nil && gotSpanAtStart[j-1] >= 0 && wantSpanKeys[i-1] == "" {
					boundaryOK = isIntactSpokenOwnerRepoSpan(wantText, i-1, gotText.spans[gotSpanAtStart[j-1]])
				}
				if boundaryOK {
					state |= nextWholeKeyAdjState(prev[j-1], wantWholeKeys[i-1], gotWholeKeys[j-1])
				}
			}
			if prev[j] != 0 && wantSingleHashKeys[i-1] == "" && isApprovedSingleTokenEdit(want, i-1) {
				state |= prev[j]
			}
			if cur[j-1] != 0 && gotSingleHashKeys[j-1] == "" && isApprovedSingleTokenEdit(got, j-1) {
				state |= cur[j-1]
			}
			cur[j] = state
		}
		prev, cur = cur, prev
	}
	return prev[m] != 0
}

type ownerRepoSpan struct {
	key         string   // canonical "owner/repo" or "owner/repo#N" preserving the '/' boundary
	tokens      []string // normalized tokenize(span) sequence for unstructured transcripts
	startIdx    int      // starting token index in its tokenizedText
	ownerTokens int      // number of leading tokens belonging to owner
	hasHash     bool     // true for owner/repo#N (last token is issue ID)
}

// ownerRepoBindingsMatch verifies that every owner/repo or owner/repo#N span
// present in approved appears contiguously and in order in got, and vice versa.
func ownerRepoBindingsMatch(wantSpans, gotSpans []ownerRepoSpan, want, got []string) bool {
	if len(wantSpans) > 0 && !spansAppearInOrder(wantSpans, got) {
		return false
	}
	if len(gotSpans) > 0 && !spansAppearInOrder(gotSpans, want) {
		return false
	}
	return true
}

// ownerRepoBindingsMatchText verifies that every owner/repo or owner/repo#N
// span present in approved appears contiguously, in order, and with intact
// spoken boundaries in got, and vice versa.
func ownerRepoBindingsMatchText(wantText, gotText tokenizedText) bool {
	if len(wantText.spans) > 0 && !spansAppearInOrderText(wantText.spans, gotText) {
		return false
	}
	if len(gotText.spans) > 0 && !spansAppearInOrderText(gotText.spans, wantText) {
		return false
	}
	return true
}

// isSpokenRepoSegmentGap reports whether rs[prevEnd:curStart] is a clean gap
// between two tokens belonging to the same owner or repo segment (horizontal
// space only, or a single '-' / '_' separator).
func isSpokenRepoSegmentGap(rs []rune, prevEnd, curStart int) bool {
	if prevEnd < 0 || prevEnd >= curStart || curStart > len(rs) {
		return false
	}
	if curStart-prevEnd == 1 && (rs[prevEnd] == '-' || rs[prevEnd] == '_') {
		return true
	}
	return isHorizontalSpaceRange(rs, prevEnd, curStart)
}

// isIntactSpokenOwnerRepoSpan reports whether text.tokens[start:start+len(span.tokens)]
// matches span either as an identical structured owner/repo span or as an
// unstructured spoken sequence with intact boundaries (horizontal space only
// between owner and repo and before the issue token, rejecting inserted @, #,
// comma, slash, LF/CRLF, or other punctuation).
func isIntactSpokenOwnerRepoSpan(text tokenizedText, start int, span ownerRepoSpan) bool {
	k := len(span.tokens)
	if k == 0 || start < 0 || start+k > len(text.tokens) {
		return false
	}
	if !slices.Equal(text.tokens[start:start+k], span.tokens) {
		return false
	}
	allSameKey := true
	anyKey := false
	for m := 0; m < k; m++ {
		sk := text.spanKeys[start+m]
		if sk != span.key {
			allSameKey = false
		}
		if sk != "" {
			anyKey = true
		}
	}
	if allSameKey {
		return true
	}
	if anyKey {
		return false
	}
	if len(text.tokStarts) != len(text.tokens) || len(text.tokEnds) != len(text.tokens) {
		return false
	}
	firstStart := text.tokStarts[start]
	lastEnd := text.tokEnds[start+k-1]
	if firstStart < 0 || lastEnd < 0 {
		return false
	}
	if !hasStandaloneTimeLeftBoundary(text.rs, firstStart) ||
		!hasStandalonePercentRightBoundary(text.rs, lastEnd) {
		return false
	}
	for m := 1; m < k; m++ {
		prevEnd := text.tokEnds[start+m-1]
		curStart := text.tokStarts[start+m]
		if prevEnd < 0 || curStart < 0 {
			return false
		}
		if m == span.ownerTokens || (span.hasHash && m == k-1) {
			if !isHorizontalSpaceRange(text.rs, prevEnd, curStart) {
				return false
			}
		} else {
			if !isSpokenRepoSegmentGap(text.rs, prevEnd, curStart) {
				return false
			}
		}
	}
	return true
}

func spansAppearInOrderText(spans []ownerRepoSpan, text tokenizedText) bool {
	pos := 0
	for _, span := range spans {
		found := -1
		for i := pos; i+len(span.tokens) <= len(text.tokens); i++ {
			if isIntactSpokenOwnerRepoSpan(text, i, span) {
				found = i
				break
			}
		}
		if found < 0 {
			return false
		}
		pos = found + len(span.tokens)
	}
	return true
}

func parseOwnerRepoField(field string) (string, bool) {
	tok := strings.Trim(field, ".,;:!?\"'()[]{}\u201c\u201d\u2018\u2019`")
	if strings.Count(tok, "#") > 1 {
		return "", false
	}
	repoPart, issuePart, hasHash := strings.Cut(tok, "#")
	if hasHash && !isASCIIAllDigits(issuePart) {
		return "", false
	}
	if strings.Count(repoPart, "/") != 1 {
		return "", false
	}
	owner, repo, _ := strings.Cut(repoPart, "/")
	ownerOK, ownerHasLetter := isRepoSegment(owner)
	repoOK, repoHasLetter := isRepoSegment(repo)
	if !ownerOK || !repoOK || (!ownerHasLetter && !repoHasLetter) {
		return "", false
	}
	key := strings.ToLower(owner) + "/" + strings.ToLower(repo)
	if hasHash {
		key += "#" + normalizeNumberToken(issuePart)
	}
	return key, true
}

const singleHashOuterPunct = ".,;:!?\"'()[]{}\u201c\u201d\u2018\u2019`"

// parseSingleSegmentHashField recognizes an intact single-segment name#digits
// identifier (no '/' owner separator, at least one letter in name, ASCII digits
// — or ASCII digits with internal digit-flanked commas for ambiguous numeric
// tails such as "repo#42,1,000" or "repo#2,026" — after '#') after trimming
// outer prose punctuation. Returns its canonical lowercase literal key so
// VerifyTranscript requires exact intact single-segment name#digits literals
// in both directions with no spoken alias and without guessing comma grouping.
func parseSingleSegmentHashField(field string) (string, bool) {
	tok := strings.Trim(field, singleHashOuterPunct)
	if strings.Count(tok, "#") != 1 {
		return "", false
	}
	namePart, digitsPart, hasHash := strings.Cut(tok, "#")
	if !hasHash || !isASCIIDigitsOrCommaDigits(digitsPart) {
		return "", false
	}
	nameOK, nameHasLetter := isRepoSegment(namePart)
	if !nameOK || !nameHasLetter {
		return "", false
	}
	return strings.ToLower(namePart) + "#" + digitsPart, true
}

func isASCIIDigitsOrCommaDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if c == ',' && i > 0 && i+1 < len(s) && s[i-1] >= '0' && s[i-1] <= '9' && s[i+1] >= '0' && s[i+1] <= '9' {
			continue
		}
		return false
	}
	return true
}

type singleHashFieldRange struct {
	start, end       int
	singleHashKey    string
	isSingleHash     bool
	splitCommaBefore int
}

// isNumericGroupingComma reports whether rs[i] == ',' inside rs[start:end]
// acts as a numeric grouping separator rather than a list delimiter before a
// non-numeric item (such as a digit-leading identifier like "3d#43").
// A comma is treated as numeric grouping only when immediately flanked by
// digits AND the following comma-bounded segment (ignoring outer trailing
// prose punctuation at field end) consists solely of digits (optionally with
// a single decimal ".digits" suffix). Each rune is visited at most once across
// a field scan, keeping splitSingleHashCommaField strictly O(L).
func isNumericGroupingComma(rs []rune, start, end, i int) bool {
	if i <= start || i+1 >= end || !unicode.IsDigit(rs[i-1]) || !unicode.IsDigit(rs[i+1]) {
		return false
	}
	segEnd := i + 1
	for segEnd < end && rs[segEnd] != ',' {
		segEnd++
	}
	trimEnd := segEnd
	if segEnd == end {
		for trimEnd > i+1 && strings.ContainsRune(singleHashOuterPunct, rs[trimEnd-1]) {
			trimEnd--
		}
	}
	sawDot := false
	for k := i + 1; k < trimEnd; k++ {
		r := rs[k]
		if unicode.IsDigit(r) {
			continue
		}
		if r == '.' && !sawDot && k > i+1 && k+1 < trimEnd && unicode.IsDigit(rs[k+1]) {
			sawDot = true
			continue
		}
		return false
	}
	return trimEnd > i+1
}

// splitSingleHashCommaField splits a whitespace field containing both '#' and
// ',' at non-numeric-grouping commas so compact comma-separated lists like
// "repo#42,repo#43", "repo#42,3d#43", or "repo#42,3d@43" recognize each intact
// single-segment name#digits item without whole-input comma splitting or
// disturbing grouped numbers such as "1,000" or ambiguous numeric tails such
// as "repo#42,1,000".
func splitSingleHashCommaField(rs []rune, start, end int) ([]singleHashFieldRange, bool) {
	var parts []singleHashFieldRange
	anySingleHash := false
	segStart := start
	splitCommaBefore := -1
	for i := start; i <= end; i++ {
		if i < end {
			if rs[i] != ',' {
				continue
			}
			if isNumericGroupingComma(rs, start, end, i) {
				continue
			}
		}
		if segStart < i {
			key, ok := parseSingleSegmentHashField(string(rs[segStart:i]))
			if ok {
				anySingleHash = true
			}
			parts = append(parts, singleHashFieldRange{
				start:            segStart,
				end:              i,
				singleHashKey:    key,
				isSingleHash:     ok,
				splitCommaBefore: splitCommaBefore,
			})
		}
		splitCommaBefore = -1
		if i < end && i > start && i+1 < end && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]) {
			splitCommaBefore = i
		}
		segStart = i + 1
	}
	if !anySingleHash {
		return nil, false
	}
	return parts, true
}

// ownerRepoTokenKeys extracts per-token canonical owner/repo keys (aligned 1:1
// with tokenize(s)) and ordered ownerRepoSpan entries from raw text.
func ownerRepoTokenKeys(s string) ([]string, []ownerRepoSpan) {
	t := tokenizeWithKeys(s)
	return t.spanKeys, t.spans
}

// homographTokenKeys extracts per-token pre-apostrophe-strip homograph keys
// aligned 1:1 with tokenize(s).
func homographTokenKeys(s string) []string {
	return tokenizeWithKeys(s).homographKeys
}

func isRepoSegment(s string) (valid, hasLetter bool) {
	if s == "" {
		return false, false
	}
	for i, r := range s {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false, false
		}
	}
	return true, hasLetter
}

func isASCIIAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func spansAppearInOrder(spans []ownerRepoSpan, tokens []string) bool {
	pos := 0
	for _, span := range spans {
		found := -1
		for i := pos; i+len(span.tokens) <= len(tokens); i++ {
			if slices.Equal(tokens[i:i+len(span.tokens)], span.tokens) {
				found = i
				break
			}
		}
		if found < 0 {
			return false
		}
		pos = found + len(span.tokens)
	}
	return true
}
