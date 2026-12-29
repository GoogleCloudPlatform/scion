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

// MismatchSubreason explains, from a fixed content-free vocabulary, why
// VerifyTranscript reported VerifyMismatch. It is purely diagnostic: it never
// influences acceptance, and the returned values carry no text from either
// input, so they are safe to log.
type MismatchSubreason string

const (
	// MismatchNone is returned when the pair was not rejected as a mismatch.
	MismatchNone MismatchSubreason = ""
	// MismatchApprovedEmpty: the approved text has no comparable tokens.
	MismatchApprovedEmpty MismatchSubreason = "approved_empty"
	// MismatchNumbers: the numbers differ.
	MismatchNumbers MismatchSubreason = "numbers"
	// MismatchPolarity: negation words differ.
	MismatchPolarity MismatchSubreason = "polarity"
	// MismatchMarker: outcome words or AM/PM and day-part markers differ.
	MismatchMarker MismatchSubreason = "marker"
	// MismatchAttributionPrefix: the transcript carries extra leading words
	// ahead of the full approved text (a spoken preamble or speaker label).
	MismatchAttributionPrefix MismatchSubreason = "attribution_prefix"
	// MismatchExtraTrailing: extra trailing words follow the full approved text.
	MismatchExtraTrailing MismatchSubreason = "extra_trailing"
	// MismatchSymbols: the approved text contains symbols that the transcript
	// spoke aloud as words (for example a percent sign read as "percent").
	MismatchSymbols MismatchSubreason = "spoken_symbols"
	// MismatchSegmentation: the same letters and digits appear but word
	// boundaries differ (split or joined words).
	MismatchSegmentation MismatchSubreason = "segmentation"
	// MismatchLength: the token counts differ by more than a factor of two.
	MismatchLength MismatchSubreason = "length_ratio"
	// MismatchDivergent: low in-order overlap with comparable lengths.
	MismatchDivergent MismatchSubreason = "divergent"
	// PartialTailMissing: the transcript starts like the approved text but
	// stops early (the body after the opening words was not spoken).
	PartialTailMissing MismatchSubreason = "partial_tail_missing"
	// PartialHeadMissing: the transcript ends like the approved text but
	// lacks its opening words.
	PartialHeadMissing MismatchSubreason = "partial_head_missing"
	// PartialLeadingExtra: the transcript is shorter overall but opens with
	// words that are not in the approved text (an attribution-like preamble
	// standing in for part of the body).
	PartialLeadingExtra MismatchSubreason = "partial_leading_extra"
	// PartialEndsDiffer: both ends differ from the approved text.
	PartialEndsDiffer MismatchSubreason = "partial_ends_differ"
	// MismatchOther: rejected for a reason not covered above (for example
	// near-threshold overlap or interior insertions).
	MismatchOther MismatchSubreason = "other"
)

// spokenSymbolWords are the words a recognizer commonly writes for symbols.
var spokenSymbolWords = map[string]bool{
	"percent": true, "dollar": true, "dollars": true, "hash": true,
	"pound": true, "slash": true, "backslash": true, "underscore": true,
	"equals": true, "plus": true, "minus": true, "ampersand": true,
	"asterisk": true, "star": true, "at": true, "dot": true, "colon": true,
	"semicolon": true, "dash": true, "hyphen": true, "tilde": true,
	"caret": true, "bracket": true, "brace": true, "parenthesis": true,
	"quote": true, "comma": true,
}

// ClassifyRejection returns the content-free subreason for any pair that
// VerifyTranscript rejects as transcript_mismatch or transcript_partial, and
// MismatchNone otherwise. It only observes.
func ClassifyRejection(approved, transcript string) MismatchSubreason {
	switch VerifyTranscript(approved, transcript) {
	case VerifyMismatch:
		return ClassifyMismatch(approved, transcript)
	case VerifyPartial:
		want, got := tokenize(approved), tokenize(transcript)
		if len(want) == 0 || len(got) == 0 {
			// Unreachable today (VerifyPartial needs both non-empty); kept so
			// a future verifier change cannot turn a diagnostic into a panic.
			return MismatchOther
		}
		headSame, tailSame := got[0] == want[0], got[len(got)-1] == want[len(want)-1]
		switch {
		case !headSame && !slices.Contains(want, got[0]):
			return PartialLeadingExtra
		case headSame && !tailSame:
			return PartialTailMissing
		case !headSame && tailSame:
			return PartialHeadMissing
		default:
			return PartialEndsDiffer
		}
	}
	return MismatchNone
}

// ClassifyMismatch returns the content-free subreason for a pair that
// VerifyTranscript rejects as VerifyMismatch. It returns MismatchNone for any
// pair VerifyTranscript does not reject with VerifyMismatch. It only
// observes; callers must keep using VerifyTranscript for the decision.
func ClassifyMismatch(approved, transcript string) MismatchSubreason {
	if VerifyTranscript(approved, transcript) != VerifyMismatch {
		return MismatchNone
	}
	wantText, gotText := tokenizeWithKeys(approved), tokenizeWithKeys(transcript)
	want, got := wantText.tokens, gotText.tokens
	if len(want) == 0 {
		return MismatchApprovedEmpty
	}
	exactWant, exactGot := exactTokens(approved), exactTokens(transcript)
	if !numbersEqual(want, got) || !numericSignsMatch(want, got, wantText.signKeys, gotText.signKeys) || !slices.Equal(valueUnitsOf(exactWant), valueUnitsOf(exactGot)) || !slices.Equal(magnitudeOf(want), magnitudeOf(got)) {
		// Spoken symbols such as "percent" never add numbers, so a number,
		// unit, or magnitude difference is its own class.
		return MismatchNumbers
	}
	if !slices.Equal(polarityOf(want), polarityOf(got)) {
		return MismatchPolarity
	}
	if !slices.Equal(outcomeOf(want), outcomeOf(got)) || !slices.Equal(meridiemOf(want), meridiemOf(got)) ||
		!slices.Equal(timezoneOf(exactWant), timezoneOf(exactGot)) || !slices.Equal(valueZonesOf(exactWant), valueZonesOf(exactGot)) {
		return MismatchMarker
	}
	if strings.Join(want, "") == strings.Join(got, "") {
		return MismatchSegmentation
	}
	if hasSymbol(approved) {
		stripped := withoutSymbolWords(got)
		if len(stripped) < len(got) && lcsLen(want, stripped)*100 >= minMatchPercent*len(want) &&
			lcsLen(want, stripped)*100 >= minMatchPercent*len(stripped) {
			return MismatchSymbols
		}
	}
	if len(got) > 2*len(want) || len(want) > 2*len(got) {
		return MismatchLength
	}
	lcs := lcsLen(want, got)
	if lcs*100 >= minMatchPercent*len(want) && len(got) > len(want) {
		// The approved text is fully covered; locate the extra words.
		if slices.Equal(got[len(got)-len(want):], want) {
			return MismatchAttributionPrefix
		}
		if slices.Equal(got[:len(want)], want) {
			return MismatchExtraTrailing
		}
		return MismatchOther
	}
	if lcs*100 < 50*len(want) {
		return MismatchDivergent
	}
	return MismatchOther
}

func hasSymbol(s string) bool {
	for _, r := range s {
		if unicode.IsSymbol(r) || (unicode.IsPunct(r) && !strings.ContainsRune(".,;:!?'’\"“”()-—…", r)) {
			return true
		}
	}
	return false
}

func withoutSymbolWords(ts []string) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		if !spokenSymbolWords[t] {
			out = append(out, t)
		}
	}
	return out
}
