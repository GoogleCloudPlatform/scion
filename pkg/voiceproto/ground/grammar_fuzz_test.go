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
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// assertExactDraftSpan verifies the structural Draft invariant: for EVERY
// VerdictDraft, DraftBody must equal Evidence.Text[DraftBodyStart:DraftBodyEnd]
// byte-for-byte with valid UTF-8, valid bounds, and valid rune boundaries.
func assertExactDraftSpan(t testing.TB, rawEvidence string, v Verdict) {
	t.Helper()
	if v.Kind != VerdictDraft {
		return
	}
	if !utf8.ValidString(rawEvidence) || !utf8.ValidString(v.DraftBody) {
		t.Fatalf("VerdictDraft on invalid UTF-8: ev=%q draft=%q", rawEvidence, v.DraftBody)
	}
	if v.DraftBodyStart < 0 || v.DraftBodyEnd > len(rawEvidence) || v.DraftBodyStart >= v.DraftBodyEnd {
		t.Fatalf("VerdictDraft invalid offsets [%d:%d] for evidence len=%d (ev=%q)", v.DraftBodyStart, v.DraftBodyEnd, len(rawEvidence), rawEvidence)
	}
	if !utf8.RuneStart(rawEvidence[v.DraftBodyStart]) {
		t.Fatalf("VerdictDraft DraftBodyStart=%d is not a UTF-8 rune boundary in %q", v.DraftBodyStart, rawEvidence)
	}
	if v.DraftBodyEnd < len(rawEvidence) && !utf8.RuneStart(rawEvidence[v.DraftBodyEnd]) {
		t.Fatalf("VerdictDraft DraftBodyEnd=%d is not a UTF-8 rune boundary in %q", v.DraftBodyEnd, rawEvidence)
	}
	if got := rawEvidence[v.DraftBodyStart:v.DraftBodyEnd]; got != v.DraftBody {
		t.Fatalf("VerdictDraft DraftBody %q != Evidence.Text[%d:%d] %q", v.DraftBody, v.DraftBodyStart, v.DraftBodyEnd, got)
	}
}

// oracleNormalizeBody is an independent normalization helper (not calling any
// production normalizer) used by independentVerbatimOracle.
func oracleNormalizeBody(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("’", "'", "‘", "'", "“", "\"", "”", "\"").Replace(s)
	if len(s) >= 2 && s[0] == s[len(s)-1] && (s[0] == '"' || s[0] == '\'') {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	return strings.Join(strings.Fields(s), " ")
}

// independentVerbatimOracle checks invariants that MUST hold whenever Decide
// marks a speech input as a clear verbatim match (VerdictDraft /
// ReasonVerbatimMatch), using the reported byte offsets directly rather than
// first-occurrence substring search so short bodies like "B" or "bu" inside
// "Tell Build B" are checked at their true frame-consistent span.
func independentVerbatimOracle(t testing.TB, rawEvidence, body string, resolved ResolvedTarget, v Verdict) {
	t.Helper()

	assertExactDraftSpan(t, rawEvidence, v)

	if !utf8.ValidString(body) {
		t.Fatalf("ReasonVerbatimMatch on invalid UTF-8 body=%q", body)
	}
	if strings.ContainsRune(rawEvidence, utf8.RuneError) || strings.ContainsRune(body, utf8.RuneError) {
		t.Fatalf("ReasonVerbatimMatch on U+FFFD: evidence=%q body=%q", rawEvidence, body)
	}
	if strings.ContainsAny(rawEvidence, "\r\n") {
		t.Fatalf("ReasonVerbatimMatch on multi-line evidence %q (body=%q)", rawEvidence, body)
	}
	if strings.HasSuffix(strings.TrimSpace(rawEvidence), "?") {
		t.Fatalf("ReasonVerbatimMatch on terminal '?' evidence %q (body=%q)", rawEvidence, body)
	}

	// Independent boundary check at the reported byte offsets in rawEvidence.
	if v.DraftBodyStart > 0 {
		prev, _ := utf8.DecodeLastRuneInString(rawEvidence[:v.DraftBodyStart])
		if !unicode.IsSpace(prev) && prev != '"' && prev != '\'' && prev != '“' && prev != '‘' {
			t.Fatalf("ReasonVerbatimMatch span [%d:%d] (%q) starts inside glued token in %q (prev=%q)",
				v.DraftBodyStart, v.DraftBodyEnd, v.DraftBody, rawEvidence, prev)
		}
	}
	if v.DraftBodyEnd < len(rawEvidence) {
		next, _ := utf8.DecodeRuneInString(rawEvidence[v.DraftBodyEnd:])
		if !unicode.IsSpace(next) && next != '"' && next != '\'' && next != '”' && next != '’' && next != '.' && next != '!' {
			t.Fatalf("ReasonVerbatimMatch span [%d:%d] (%q) ends inside glued token in %q (next=%q)",
				v.DraftBodyStart, v.DraftBodyEnd, v.DraftBody, rawEvidence, next)
		}
	}

	// Independent verbatim check between the reported DraftBody and Call.Body.
	if got, want := oracleNormalizeBody(v.DraftBody), oracleNormalizeBody(body); got == "" || got != want {
		t.Fatalf("ReasonVerbatimMatch DraftBody %q (norm=%q) != Call.Body %q (norm=%q)", v.DraftBody, got, body, want)
	}

	// Resolved recipient must appear as a standalone whitespace-bounded token
	// outside the body span in rawEvidence.
	outside := strings.TrimSpace(rawEvidence[:v.DraftBodyStart] + " " + rawEvidence[v.DraftBodyEnd:])
	ws := strings.Fields(outside)
	foundRecipient := false
	wantName := strings.ToLower(resolved.DisplayName)
	for _, w := range ws {
		cleaned := strings.ToLower(strings.TrimRight(w, ",:.!"))
		if cleaned == wantName {
			foundRecipient = true
			break
		}
	}
	if !foundRecipient {
		t.Fatalf("ReasonVerbatimMatch recipient %q not a standalone token outside span [%d:%d] in %q (outside=%q)",
			resolved.DisplayName, v.DraftBodyStart, v.DraftBodyEnd, rawEvidence, outside)
	}
}

// TestDecide_Property_RandomizedMutationsNeverAutoSend asserts both that
// Decide NEVER returns VerdictSend for any speech input and that any
// VerdictDraft satisfies the exact byte-slice invariant (and the independent
// verbatim oracle when Reason == ReasonVerbatimMatch).
func TestDecide_Property_RandomizedMutationsNeverAutoSend(t *testing.T) {
	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	bases := []struct {
		ev   string
		body string
		proj string
	}{
		{"Tell Build in Atlas the test passed", "the test passed", "atlas"},
		{"Tell Build the deploy is ready", "the deploy is ready", ""},
		{"Please tell Build in Atlas check US servers", "check US servers", "atlas"},
		{"Send the test passed to Build in Atlas", "the test passed", "atlas"},
		{`Tell Build "ask Deploy to restart"`, "ask Deploy to restart", ""},
		{"Tell Build B", "B", ""},
		{"Tell Build bu", "bu", ""},
	}

	punctInsertions := []string{",", ":", ";", ".", "!", "?", "-", "—", "–", "\n", "\r\n", "،", "。", "\x80"}
	tokenInsertions := []string{"not", "never", "don't", "$", "%", "/", "#", "Tell Deploy to wait.", "but only on Friday", "in Red"}

	rng := rand.New(rand.NewPCG(12555, 8))

	for iter := 0; iter < 500; iter++ {
		base := bases[rng.IntN(len(bases))]
		ev := base.ev
		body := base.body

		switch rng.IntN(6) {
		case 0:
			// Unmutated clear request: must still never return VerdictSend.
		case 1:
			p := punctInsertions[rng.IntN(len(punctInsertions))]
			spaces := make([]int, 0, 8)
			for i := 0; i < len(ev); i++ {
				if ev[i] == ' ' {
					spaces = append(spaces, i)
				}
			}
			if len(spaces) > 0 {
				pos := spaces[rng.IntN(len(spaces))]
				ev = ev[:pos] + p + ev[pos+1:]
			}
		case 2:
			tok := tokenInsertions[rng.IntN(len(tokenInsertions))]
			switch rng.IntN(3) {
			case 0:
				ev = tok + " " + ev
			case 1:
				ev = ev + " " + tok
			default:
				ev = ev + ". " + tok
			}
		case 3:
			words := strings.Fields(body)
			if len(words) > 1 {
				drop := rng.IntN(len(words))
				words = append(words[:drop], words[drop+1:]...)
				body = strings.Join(words, " ")
			}
		case 4:
			tok := tokenInsertions[rng.IntN(len(tokenInsertions))]
			body = body + " " + tok
		case 5:
			ev = ev + ". Tell Deploy to restart."
			body = body + ". Tell Deploy to restart."
		}

		v := Decide(Input{
			Evidence:  finalEvidence(ev),
			Call:      ProposedCall{TargetHint: "build", ProjectHint: base.proj, Body: body},
			Resolved:  resolved,
			Directory: dir,
			Origin:    OriginSpeech,
		})
		if v.Kind == VerdictSend {
			t.Fatalf("Decide returned VerdictSend for speech input ev=%q body=%q (Send path must be disabled)", ev, body)
		}
		if v.Kind == VerdictDraft {
			assertExactDraftSpan(t, ev, v)
		}
		if v.Kind == VerdictDraft && v.Reason == ReasonVerbatimMatch {
			independentVerbatimOracle(t, ev, body, resolved, v)
		}
	}
}

// TestDecide_Property_ArbitraryUTF8NeverPanicsAndDraftOffsetsRuneValid verifies
// that Decide never panics on arbitrary valid or invalid UTF-8 containing
// length-changing Unicode code points, never returns VerdictSend for speech,
// and always returns rune-boundary-valid byte-exact DraftBody offsets.
func TestDecide_Property_ArbitraryUTF8NeverPanicsAndDraftOffsetsRuneValid(t *testing.T) {
	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	pieces := []string{
		"Ⱥ", "ȺȺȺȺȺȺȺȺ", "İ", "İİİİ", "K", "KKK", "ſ",
		"“", "”", "‘", "’", "ﬁ", "ﬃ", "e\u0301", "🚀", "👨‍👩‍👧‍👦", "\u00a0",
		"Tell Build ", "he said ", "for example ", "no wait ", "actually ", "maybe ", "i think ",
		"the test failed", "\x80", "\xff", "\xc3\x28", "\xe2\x82", "\uFFFD",
	}
	rng := rand.New(rand.NewPCG(12555, 9))

	for iter := 0; iter < 600; iter++ {
		var eb, bb strings.Builder
		n := 2 + rng.IntN(6)
		for i := 0; i < n; i++ {
			eb.WriteString(pieces[rng.IntN(len(pieces))])
			if rng.IntN(2) == 0 {
				eb.WriteByte(' ')
			}
		}
		m := 1 + rng.IntN(3)
		for i := 0; i < m; i++ {
			bb.WriteString(pieces[rng.IntN(len(pieces))])
		}
		ev := eb.String()
		body := bb.String()

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Decide panicked on ev=%q body=%q: %v", ev, body, r)
				}
			}()
			v := Decide(Input{
				Evidence:  finalEvidence(ev),
				Call:      ProposedCall{TargetHint: "build", Body: body},
				Resolved:  resolved,
				Directory: dir,
				Origin:    OriginSpeech,
			})
			if v.Kind == VerdictSend {
				t.Fatalf("Decide returned VerdictSend for ev=%q body=%q", ev, body)
			}
			if v.Kind == VerdictDraft {
				assertExactDraftSpan(t, ev, v)
			}
		}()
	}
}

func FuzzDecide_SendImpliesExactVerbatimSpan(f *testing.F) {
	seeds := []struct {
		ev   string
		body string
	}{
		{"Tell Build in Atlas the test passed", "the test passed"},
		{"Tell Build B", "B"},
		{"Tell Build bu", "bu"},
		{"Tell Build ill", "ill"},
		{"Tell Build Build", "Build"},
		{"Tell Build T", "T"},
		{"Tell Build B B", "B B"},
		{"Tell Build \x800", "\uFFFD0"},
		{"Tell Build \x800", "\x810"},
		{"Tell Build in Red to deploy", "in Red to deploy"},
		{"Tell Build on Red project to deploy", "on Red project to deploy"},
		{"Can you tell Build to deploy?", "deploy?"},
		{"Tell Build ship it?", "ship it?"},
		{"Tell Build,not to deploy", "deploy"},
		{"Tell Build:not to deploy", "deploy"},
		{"Tell Build,never deploy", "deploy"},
		{"Tell Build:don't deploy", "deploy"},
		{"Please tell Build,do not deploy to prod", "not deploy to prod"},
		{"Tell Build,Deploy is down", "is down"},
		{"In Atlas, tell Build,not to deploy", "deploy"},
		{"Tell Build the deploy failed. Tell Deploy to restart.", "the deploy failed. Tell Deploy to restart."},
		{"Tell Build ship it; tell Deploy no", "ship it; tell Deploy no"},
		{"Tell Build ship it\nTell Deploy hold", "ship it\nTell Deploy hold"},
		{"Tell Build to ask Deploy to restart", "ask Deploy to restart"},
		{`Tell Build "ask Deploy to restart"`, "ask Deploy to restart"},
		{`Tell Build the sign says "stop"`, `the sign says "stop"`},
		{`Tell Build the sign says "stop"`, `the sign says "stop`},
		{"Send restart to Build but only on Friday", "restart"},
		{"Tell Build temperature is -5", "temperature is 5"},
		{"Tell Build pay $500", "pay 500"},
		{"Tell Build to run build.sh", "run buildsh"},
		{"Tell Build to open file.txt", "open filetxt"},
		{"Tell Build to open example.com", "open examplecom"},
		{"Tell Build to email bob.smith@x.com", "email bobsmith@x.com"},
		{"Tell Build that Alice owes Bob", "alice owes bob"},
		{"Tell Build use FooBar", "use foobar"},
		{"Tell Build use Über", "use über"},
		{"Tell Build meet at 5 p.m.", "meet at 5 pm"},
		{"Tell Build maybe the test passed", "the test passed"},
		{"ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ he said tell Build hi", "hi"},
		{"Tell Build İİ no wait the test failed", "the test failed"},
		{"Tell Build ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ maybe", "ȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺȺ"},
		{"Tell Build KKKK no wait the test failed", "the test failed"},
		{"Tell Build ſpecial ﬁle ﬃx ready", "ſpecial ﬁle ﬃx ready"},
		{"“foo” ‘bar’ he said tell Build hi", "hi"},
		{"Tell Build cafe\u0301\u00a0🚀\u00a0ready", "cafe\u0301\u00a0🚀\u00a0ready"},
		{"Tell Build “the test passed”", "the test passed"},
	}
	for _, s := range seeds {
		f.Add(s.ev, s.body)
	}

	dir := testDirectory()
	resolved := resolvedBuildAtlas(MatchExact)

	f.Fuzz(func(t *testing.T, ev, body string) {
		v := Decide(Input{
			Evidence:  finalEvidence(ev),
			Call:      ProposedCall{TargetHint: "build", Body: body},
			Resolved:  resolved,
			Directory: dir,
			Origin:    OriginSpeech,
		})
		if v.Kind == VerdictSend {
			t.Fatalf("Decide returned VerdictSend for speech fuzz input ev=%q body=%q", ev, body)
		}
		if v.Kind == VerdictDraft {
			assertExactDraftSpan(t, ev, v)
		}
		if v.Kind == VerdictDraft && v.Reason == ReasonVerbatimMatch {
			independentVerbatimOracle(t, ev, body, resolved, v)
		}
	})
}
