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
	"testing"
)

func TestEditsAllowed_FailClosedLengthMismatch(t *testing.T) {
	want := []string{"check", "acme", "api", "5"}
	got := []string{"check", "acme", "api", "5"}
	okSpan := []string{"", "acme/api", "acme/api", ""}
	okHom := []string{"", "", "", ""}
	okSign := []string{"", "", "", "-"}

	if !editsAllowed(want, got, okSpan, okSpan, okHom, okHom, okSign, okSign) {
		t.Fatal("baseline aligned editsAllowed() = false, want true")
	}
	if editsAllowed(want, got, okSpan, okSpan, okHom, okHom, okSign, []string{"", "", "", "+"}) {
		t.Fatal("editsAllowed() with mismatched sign key = true, want false")
	}

	cases := []struct {
		name  string
		want  []string
		got   []string
		wSpan []string
		gSpan []string
		wHom  []string
		gHom  []string
		wSign []string
		gSign []string
	}{
		// Span keys
		{"wantSpanKeys shorter", want, got, okSpan[:3], okSpan, okHom, okHom, okSign, okSign},
		{"gotSpanKeys shorter", want, got, okSpan, okSpan[:3], okHom, okHom, okSign, okSign},
		{"wantSpanKeys longer", want, got, append([]string{""}, okSpan...), okSpan, okHom, okHom, okSign, okSign},
		{"gotSpanKeys longer", want, got, okSpan, append([]string{""}, okSpan...), okHom, okHom, okSign, okSign},
		{"wantSpanKeys nil on non-empty want", want, got, nil, okSpan, okHom, okHom, okSign, okSign},
		{"gotSpanKeys nil on non-empty got", want, got, okSpan, nil, okHom, okHom, okSign, okSign},
		{"empty want with non-empty wantSpanKeys", nil, nil, []string{""}, nil, nil, nil, nil, nil},
		{"empty got with non-empty gotSpanKeys", nil, nil, nil, []string{""}, nil, nil, nil, nil},
		// Homograph keys
		{"wantHomographKeys shorter", want, got, okSpan, okSpan, okHom[:3], okHom, okSign, okSign},
		{"gotHomographKeys shorter", want, got, okSpan, okSpan, okHom, okHom[:3], okSign, okSign},
		{"wantHomographKeys longer", want, got, okSpan, okSpan, append([]string{""}, okHom...), okHom, okSign, okSign},
		{"gotHomographKeys longer", want, got, okSpan, okSpan, okHom, append([]string{""}, okHom...), okSign, okSign},
		{"wantHomographKeys nil on non-empty want", want, got, okSpan, okSpan, nil, okHom, okSign, okSign},
		{"gotHomographKeys nil on non-empty got", want, got, okSpan, okSpan, okHom, nil, okSign, okSign},
		{"empty want with non-empty wantHomographKeys", nil, nil, nil, nil, []string{""}, nil, nil, nil},
		{"empty got with non-empty gotHomographKeys", nil, nil, nil, nil, nil, []string{""}, nil, nil},
		// Sign keys
		{"wantSignKeys shorter", want, got, okSpan, okSpan, okHom, okHom, okSign[:3], okSign},
		{"gotSignKeys shorter", want, got, okSpan, okSpan, okHom, okHom, okSign, okSign[:3]},
		{"wantSignKeys longer", want, got, okSpan, okSpan, okHom, okHom, append([]string{""}, okSign...), okSign},
		{"gotSignKeys longer", want, got, okSpan, okSpan, okHom, okHom, okSign, append([]string{""}, okSign...)},
		{"wantSignKeys nil on non-empty want", want, got, okSpan, okSpan, okHom, okHom, nil, okSign},
		{"gotSignKeys nil on non-empty got", want, got, okSpan, okSpan, okHom, okHom, okSign, nil},
		{"empty want with non-empty wantSignKeys", nil, nil, nil, nil, nil, nil, []string{""}, nil},
		{"empty got with non-empty gotSignKeys", nil, nil, nil, nil, nil, nil, nil, []string{""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if editsAllowed(tc.want, tc.got, tc.wSpan, tc.gSpan, tc.wHom, tc.gHom, tc.wSign, tc.gSign) {
				t.Fatalf("editsAllowed(%s) = true, want false (fail-closed)", tc.name)
			}
		})
	}
}

func TestNumericSignsFromKeys_FailClosedLengthMismatch(t *testing.T) {
	toks := []string{"delta", "5", "and", "10"}
	okSigns := []string{"", "-", "", "+"}

	got, ok := numericSignsFromKeys(toks, okSigns)
	if !ok || !slices.Equal(got, []string{"-", "+"}) {
		t.Fatalf("numericSignsFromKeys(aligned) = (%v, %v), want ([- +], true)", got, ok)
	}
	if !numericSignsMatch(toks, toks, okSigns, okSigns) {
		t.Fatal("numericSignsMatch(aligned) = false, want true")
	}

	mismatches := []struct {
		name  string
		toks  []string
		signs []string
	}{
		{"signKeys shorter", toks, okSigns[:3]},
		{"signKeys longer", toks, append([]string{""}, okSigns...)},
		{"signKeys nil on non-empty tokens", toks, nil},
		{"empty tokens with non-empty signKeys", nil, []string{"-"}},
	}
	for _, tc := range mismatches {
		t.Run(tc.name, func(t *testing.T) {
			if s, ok := numericSignsFromKeys(tc.toks, tc.signs); ok || s != nil {
				t.Fatalf("numericSignsFromKeys(%s) = (%v, %v), want (nil, false)", tc.name, s, ok)
			}
			if numericSignsMatch(tc.toks, toks, tc.signs, okSigns) {
				t.Fatalf("numericSignsMatch(want %s) = true, want false", tc.name)
			}
			if numericSignsMatch(toks, tc.toks, okSigns, tc.signs) {
				t.Fatalf("numericSignsMatch(got %s) = true, want false", tc.name)
			}
		})
	}
}

func TestFoldTokensWithKeys_FailClosedLengthMismatch(t *testing.T) {
	raw := []string{"forty", "seven", "items"}
	ok := []string{"", "", ""}

	toks, sKeys, hKeys, sgKeys := foldTokensWithKeys(raw, ok, ok, ok)
	if !slices.Equal(toks, []string{"47", "items"}) || len(sKeys) != 2 || len(hKeys) != 2 || len(sgKeys) != 2 {
		t.Fatalf("foldTokensWithKeys(aligned) = (%v, %v, %v, %v)", toks, sKeys, hKeys, sgKeys)
	}

	cases := []struct {
		name string
		span []string
		hom  []string
		sign []string
	}{
		{"spanKeys shorter", ok[:2], ok, ok},
		{"spanKeys longer", append([]string{""}, ok...), ok, ok},
		{"homKeys shorter", ok, ok[:2], ok},
		{"homKeys longer", ok, append([]string{""}, ok...), ok},
		{"signKeys shorter", ok, ok, ok[:2]},
		{"signKeys longer", ok, ok, append([]string{""}, ok...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tk, sk, hk, sgk := foldTokensWithKeys(raw, tc.span, tc.hom, tc.sign)
			if tk != nil || sk != nil || hk != nil || sgk != nil {
				t.Fatalf("foldTokensWithKeys(%s) = (%v, %v, %v, %v), want all nil", tc.name, tk, sk, hk, sgk)
			}
		})
	}
}

func TestTokenizeWithKeys_LengthParity(t *testing.T) {
	inputs := []string{
		"",
		"   \t\r\n  ",
		"--- ... !!! () []",
		"It's well, we're in the shell; let's check I.D. and can't/won't.",
		"Latency changed by -5% and +12.5% (\u22120.5, - $ 5, \u2212\u00a0\u20ac\u00a05, Q1 - 5%).",
		"Range 5-10, spaced 5 - 10, ISO 2026-12-29, UTC-07:00, UTC+5, GMT\u22124.",
		"Check ptone/scion#12722 and acme/api/v2 and 47/48 and org/shell#12.",
		"Forty seven builds in acme/router#4102 passed after one hundred checks.",
		"Mixed PtOnE/ScIoN#0042 FoRtY SeVeN I.D. \u0130stanbul.",
		"-\n5 and -\r\n$ 5 and - $\n5",
		"org/forty seven",
		"forty seven/org",
		"org/one hundred",
		"twenty one/repo",
	}

	prefixes := []string{"", "Check ", "Forty seven ", "It's -5% in ", "Q1 - 5% on ", "UTC-07:00 "}
	spans := []string{"acme/api", "ptone/scion#12722", "org/shell#12", "acme/api/v2", "47/48", "build-team-1"}
	suffixes := []string{"", " now", " - 10%", " twenty one", " we'll check", " -$ 5"}

	for _, p := range prefixes {
		for _, sp := range spans {
			for _, sf := range suffixes {
				inputs = append(inputs, p+sp+sf)
			}
		}
	}

	for _, s := range inputs {
		tt := tokenizeWithKeys(s)
		n := len(tt.tokens)
		if len(tt.spanKeys) != n || len(tt.homographKeys) != n || len(tt.signKeys) != n {
			t.Fatalf("tokenizeWithKeys(%q) length mismatch: tokens=%d span=%d hom=%d sign=%d",
				s, n, len(tt.spanKeys), len(tt.homographKeys), len(tt.signKeys))
		}
		if !slices.Equal(tokenize(s), tt.tokens) {
			t.Fatalf("tokenize(%q) diverged from tokenizeWithKeys", s)
		}
		sk, _ := ownerRepoTokenKeys(s)
		if !slices.Equal(sk, tt.spanKeys) {
			t.Fatalf("ownerRepoTokenKeys(%q) diverged from tokenizeWithKeys", s)
		}
		if !slices.Equal(homographTokenKeys(s), tt.homographKeys) {
			t.Fatalf("homographTokenKeys(%q) diverged from tokenizeWithKeys", s)
		}
		if gotSigns, wantNums := numericSignsOf(s), numbersOf(tt.tokens); len(gotSigns) != len(wantNums) {
			t.Fatalf("numericSignsOf(%q) len=%d != numbersOf len=%d", s, len(gotSigns), len(wantNums))
		}
	}
}

func assertTokenizeKeyParity(t *testing.T, s string) {
	t.Helper()
	tt := tokenizeWithKeys(s)
	n := len(tt.tokens)
	if len(tt.spanKeys) != n || len(tt.homographKeys) != n || len(tt.signKeys) != n {
		t.Fatalf("tokenizeWithKeys(%q) length mismatch: tokens=%d span=%d hom=%d sign=%d",
			s, n, len(tt.spanKeys), len(tt.homographKeys), len(tt.signKeys))
	}
	if len(numericSignsOf(s)) != len(numbersOf(tt.tokens)) {
		t.Fatalf("numericSignsOf(%q) len=%d != numbersOf len=%d",
			s, len(numericSignsOf(s)), len(numbersOf(tt.tokens)))
	}
}

func TestVerifyTranscript_CrossFieldNumberFoldBoundary(t *testing.T) {
	cases := []struct {
		id string
		a  string
		b  string
	}{
		// 4 core cross-field cases
		{"XFD-01", "org/forty seven", "org/forty seven"},
		{"XFD-02", "forty seven/org", "forty seven/org"},
		{"XFD-03", "org/one hundred", "org/one hundred"},
		{"XFD-04", "twenty one/repo", "twenty one/repo"},
		// 7 extended faithful cases (sentence-wrapped + distinct and identical adjacent spans)
		{"XFD-05", "Check org/forty seven today.", "check org/forty seven today"},
		{"XFD-06", "Opened forty seven/org yesterday.", "opened forty seven/org yesterday"},
		{"XFD-07", "Deploy org/one hundred now.", "deploy org/one hundred now"},
		{"XFD-08", "Review twenty one/repo today.", "review twenty one/repo today"},
		{"XFD-09", "org/forty seven/repo", "org/forty seven/repo"},
		{"XFD-10", "seven/forty seven/forty", "seven/forty seven/forty"},
		{"XFD-11", "hundred/one hundred/one", "hundred/one hundred/one"},
		// Intra-span folding control
		{"CTRL-INTRA-01", "org/forty-seven", "org/forty-seven"},
	}

	for _, tc := range cases {
		assertTokenizeKeyParity(t, tc.a)
		assertTokenizeKeyParity(t, tc.b)
		t.Run(tc.id+"/fwd", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got != VerifyOK {
				t.Fatalf("VerifyTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyOK)
			}
		})
		t.Run(tc.id+"/rev", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got != VerifyOK {
				t.Fatalf("VerifyTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyOK)
			}
		})
	}
}

func TestVerifyTranscript_CrossFieldNumberFoldNegativeControls(t *testing.T) {
	cases := []struct {
		id string
		a  string
		b  string
	}{
		// Category A: Changed repository boundaries (16 pairs / 32 directed)
		{"BND-01", "org/forty seven", "org forty/seven"},
		{"BND-02", "forty seven/org", "forty/seven org"},
		{"BND-03", "org/one hundred", "org one/hundred"},
		{"BND-04", "twenty one/repo", "twenty/one repo"},
		{"BND-05", "a/b/c", "a/bc"},
		{"BND-06", "org/forty/seven", "org/forty seven"},
		{"BND-07", "org/forty seven", "other/forty seven"},
		{"BND-08", "forty seven/org", "forty seven/other"},
		{"BND-09", "org/one hundred", "acme/one hundred"},
		{"BND-10", "twenty one/repo", "twenty one/api"},
		{"BND-11", "org/forty seven", "org forty seven"},
		{"BND-12", "forty seven/org", "forty seven org"},
		{"BND-13", "org/one hundred", "org 100"},
		{"BND-14", "twenty one/repo", "21 repo"},
		{"BND-15", "org/forty seven", "forty/org seven"},
		{"BND-16", "org/forty#7", "org/forty seven"},

		// Category B: Unary signs (16 pairs / 32 directed)
		{"SGN-01", "org/forty -7", "org/forty 7"},
		{"SGN-02", "org/forty -7", "org/forty +7"},
		{"SGN-03", "org/forty +7", "org/forty 7"},
		{"SGN-04", "org/forty \u22127", "org/forty 7"},
		{"SGN-05", "org/forty \u22127", "org/forty +7"},
		{"SGN-06", "-40 seven/org", "40 seven/org"},
		{"SGN-07", "-40 seven/org", "+40 seven/org"},
		{"SGN-08", "\u221220 one/repo", "20 one/repo"},
		{"SGN-09", "forty - 7/org", "forty 7/org"},
		{"SGN-10", "forty - 7/org", "forty + 7/org"},
		{"SGN-11", "forty \u2212 7/org", "forty 7/org"},
		{"SGN-12", "-40 org/1 7", "40 org/1 -7"},
		{"SGN-13", "+20 org/repo 1", "20 org/repo +1"},
		{"SGN-14", "\u221210 org/one 5", "10 org/one \u22125"},
		{"SGN-15", "org/forty -$7", "org/forty $7"},
		{"SGN-16", "org/forty -$7", "org/forty +$7"},

		// Category C: Moved numbers (18 pairs / 36 directed)
		{"NUM-01", "org/forty seven", "org/40 seven"},
		{"NUM-02", "forty seven/org", "forty 7/org"},
		{"NUM-03", "org/one hundred", "org/1 hundred"},
		{"NUM-04", "twenty one/repo", "twenty 1/repo"},
		{"NUM-05", "org/forty seven", "org/47"},
		{"NUM-06", "forty seven/org", "47/org"},
		{"NUM-07", "org/one hundred", "org/100"},
		{"NUM-08", "twenty one/repo", "21/repo"},
		{"NUM-09", "org/forty 7", "7 org/forty"},
		{"NUM-10", "40 seven/org", "seven/org 40"},
		{"NUM-11", "org/40 7", "40/org 7"},
		{"NUM-12", "10 org/repo 20", "20 org/repo 10"},
		{"NUM-13", "org/forty seven org/forty seven", "org/forty seven org/forty eight"},
		{"NUM-14", "seven/forty seven/forty", "seven/forty"},
		{"NUM-15", "seven/forty seven/forty", "seven/47 forty"},
		{"NUM-16", "org/repo#47", "org/repo 47"},
		{"NUM-17", "org/forty-seven", "org/forty seven"},
		{"NUM-18", "org/v40 seven", "org/v47"},
	}

	for _, tc := range cases {
		assertTokenizeKeyParity(t, tc.a)
		assertTokenizeKeyParity(t, tc.b)
		t.Run(tc.id+"/fwd", func(t *testing.T) {
			if got := VerifyTranscript(tc.a, tc.b); got == VerifyOK {
				t.Fatalf("VerifyTranscript(%q, %q) = %q, want rejection", tc.a, tc.b, got)
			}
		})
		t.Run(tc.id+"/rev", func(t *testing.T) {
			if got := VerifyTranscript(tc.b, tc.a); got == VerifyOK {
				t.Fatalf("VerifyTranscript(%q, %q) = %q, want rejection", tc.b, tc.a, got)
			}
		})
	}
}

func TestFoldTokensWithKeys_CrossSpanBoundary(t *testing.T) {
	t.Run("tens+ones across span boundary", func(t *testing.T) {
		toks, sk, _, _ := foldTokensWithKeys(
			[]string{"org", "forty", "seven"},
			[]string{"org/forty", "org/forty", ""},
			[]string{"", "", ""},
			[]string{"", "", ""},
		)
		wantToks := []string{"org", "40", "7"}
		wantSk := []string{"org/forty", "org/forty", ""}
		if !slices.Equal(toks, wantToks) || !slices.Equal(sk, wantSk) {
			t.Fatalf("foldTokensWithKeys() = (%v, %v), want (%v, %v)", toks, sk, wantToks, wantSk)
		}
	})

	t.Run("ones+hundred across span boundary", func(t *testing.T) {
		toks, sk, _, _ := foldTokensWithKeys(
			[]string{"org", "one", "hundred"},
			[]string{"org/one", "org/one", ""},
			[]string{"", "", ""},
			[]string{"", "", ""},
		)
		wantToks := []string{"org", "1", "hundred"}
		wantSk := []string{"org/one", "org/one", ""}
		if !slices.Equal(toks, wantToks) || !slices.Equal(sk, wantSk) {
			t.Fatalf("foldTokensWithKeys() = (%v, %v), want (%v, %v)", toks, sk, wantToks, wantSk)
		}
	})

	t.Run("same span key still folds", func(t *testing.T) {
		toks, sk, _, _ := foldTokensWithKeys(
			[]string{"org", "forty", "seven"},
			[]string{"org/forty-seven", "org/forty-seven", "org/forty-seven"},
			[]string{"", "", ""},
			[]string{"", "", ""},
		)
		wantToks := []string{"org", "47"}
		wantSk := []string{"org/forty-seven", "org/forty-seven"}
		if !slices.Equal(toks, wantToks) || !slices.Equal(sk, wantSk) {
			t.Fatalf("foldTokensWithKeys() = (%v, %v), want (%v, %v)", toks, sk, wantToks, wantSk)
		}
	})
}
