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
	"unicode/utf8"
)

// assertExactDraftSpan verifies the structural Draft invariant: for EVERY
// VerdictDraft, DraftBody must equal Evidence.Text[DraftBodyStart:DraftBodyEnd]
// byte-for-byte with valid UTF-8 and valid bounds.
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
	if got := rawEvidence[v.DraftBodyStart:v.DraftBodyEnd]; got != v.DraftBody {
		t.Fatalf("VerdictDraft DraftBody %q != Evidence.Text[%d:%d] %q", v.DraftBody, v.DraftBodyStart, v.DraftBodyEnd, got)
	}
}

// independentVerbatimOracle checks invariants that MUST hold whenever Decide
// marks a speech input as a clear verbatim match (VerdictDraft /
// ReasonVerbatimMatch), without calling internal span extractors.
func independentVerbatimOracle(t testing.TB, rawEvidence, body string, resolved ResolvedTarget) {
	t.Helper()

	if !utf8.ValidString(rawEvidence) || !utf8.ValidString(body) {
		t.Fatalf("ReasonVerbatimMatch on invalid UTF-8: evidence=%q body=%q", rawEvidence, body)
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

	normEv := collapseASCIIWhitespace(strings.TrimSpace(normalizeQuotes(rawEvidence)))
	normBody := normalizeStrictVerbatim(body)
	if normBody == "" {
		t.Fatalf("ReasonVerbatimMatch on empty body (evidence=%q)", rawEvidence)
	}

	idx := strings.Index(normEv, normBody)
	if idx < 0 {
		t.Fatalf("ReasonVerbatimMatch body %q is not a verbatim substring of evidence %q", normBody, normEv)
	}

	if idx > 0 {
		prev := normEv[idx-1]
		if prev != ' ' && prev != '"' && prev != '\'' {
			t.Fatalf("ReasonVerbatimMatch body %q starts inside glued token in evidence %q (prev=%q)", normBody, normEv, prev)
		}
	}
	end := idx + len(normBody)
	if end < len(normEv) {
		next := normEv[end]
		if next != ' ' && next != '"' && next != '\'' && next != '.' && next != '!' {
			t.Fatalf("ReasonVerbatimMatch body %q ends inside glued token in evidence %q (next=%q)", normBody, normEv, next)
		}
	}

	outside := strings.TrimSpace(normEv[:idx] + " " + normEv[end:])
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
		t.Fatalf("ReasonVerbatimMatch recipient %q not a standalone token outside body in evidence %q (outside=%q)", resolved.DisplayName, rawEvidence, outside)
	}
}

func collapseASCIIWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TestDecide_Property_RandomizedMutationsNeverAutoSend asserts both that
// Decide NEVER returns VerdictSend for any speech input and that any
// VerdictDraft/ReasonVerbatimMatch satisfies the independent verbatim oracle.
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
	}

	punctInsertions := []string{",", ":", ";", ".", "!", "?", "-", "—", "–", "\n", "\r\n", "،", "。", "\x80"}
	tokenInsertions := []string{"not", "never", "don't", "$", "%", "/", "#", "Tell Deploy to wait.", "but only on Friday", "in Red"}

	rng := rand.New(rand.NewPCG(12555, 6))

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
			independentVerbatimOracle(t, ev, body, resolved)
		}
	}
}

func FuzzDecide_SendImpliesExactVerbatimSpan(f *testing.F) {
	seeds := []struct {
		ev   string
		body string
	}{
		{"Tell Build in Atlas the test passed", "the test passed"},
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
			independentVerbatimOracle(t, ev, body, resolved)
		}
	})
}
