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
	want := tokenize(approved)
	if len(tokenize(transcript)) == 0 {
		return VerifyMissing
	}
	if !Speakable(transcript) {
		return VerifyDense
	}
	got := tokenize(transcript)
	if len(want) == 0 {
		return VerifyMismatch
	}
	exactWant, exactGot := exactTokens(approved), exactTokens(transcript)
	if !numbersEqual(want, got) || !slices.Equal(valueUnitsOf(exactWant), valueUnitsOf(exactGot)) || !slices.Equal(polarityOf(want), polarityOf(got)) {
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

// tokenize lowercases text, drops punctuation, splits clock times and
// numbers apart from words, and folds spoken number words into digits.
func tokenize(s string) []string {
	s = strings.ToLower(stripPrivate(s))
	var raw []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			raw = append(raw, string(cur))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur = append(cur, r)
		case (r == '\'' || r == '’' || r == '.') && i > 0 && i+1 < len(rs) &&
			unicode.IsLetter(rs[i-1]) && unicode.IsLetter(rs[i+1]):
			// "it's" -> "its", "p.m." -> "pm"
		case r == ',' && i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]):
			// 1,000 -> 1000
		case r == '.' && i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]):
			cur = append(cur, r) // decimals stay whole
		default:
			flush()
		}
	}
	flush()
	return foldNumbers(raw)
}

// foldNumbers turns runs of number words into digit tokens: tens followed by
// ones combine ("forty","seven" -> "47"); "hundred" multiplies. Anything else
// stays a separate number ("three","fifteen" -> "3","15").
func foldNumbers(in []string) []string {
	out := make([]string, 0, len(in))
	for i := 0; i < len(in); i++ {
		w := in[i]
		if n, ok := tensWords[w]; ok {
			if i+1 < len(in) {
				if u, ok := onesWords[in[i+1]]; ok && u >= 1 && u <= 9 {
					n += u
					i++
				}
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		if n, ok := onesWords[w]; ok {
			if i+1 < len(in) && in[i+1] == "hundred" {
				n *= 100
				i++
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		out = append(out, w)
	}
	return out
}

func isNumberToken(t string) bool {
	return t != "" && unicode.IsDigit([]rune(t)[0])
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
	if t2 := strings.TrimLeft(t, "0"); t2 != "" && t2[0] != '.' {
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
	"dont": true, "doesnt": true, "didnt": true, "cant": true, "wont": true,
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
