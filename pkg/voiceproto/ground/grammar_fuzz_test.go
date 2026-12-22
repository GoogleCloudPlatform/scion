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
)

// independentSendOracle checks invariants that MUST hold whenever Decide
// returns VerdictSend for OriginSpeech, without calling any internal span
// extractor from the package under test.
func independentSendOracle(t testing.TB, rawEvidence, body string, resolved ResolvedTarget) {
	t.Helper()

	if strings.ContainsAny(rawEvidence, "\r\n") {
		t.Fatalf("VerdictSend on multi-line evidence %q (body=%q)", rawEvidence, body)
	}

	normEv := collapseASCIIWhitespace(strings.TrimSpace(normalizeQuotes(rawEvidence)))
	normBody := normalizeStrictVerbatim(body)
	if normBody == "" {
		t.Fatalf("VerdictSend on empty body (evidence=%q)", rawEvidence)
	}

	// Body must appear verbatim inside the raw evidence string.
	idx := strings.Index(normEv, normBody)
	if idx < 0 {
		t.Fatalf("VerdictSend body %q is not a verbatim substring of evidence %q", normBody, normEv)
	}

	// Check token-boundary alignment around the matched body span.
	if idx > 0 {
		prev := normEv[idx-1]
		if prev != ' ' && prev != '"' && prev != '\'' {
			t.Fatalf("VerdictSend body %q starts inside glued token in evidence %q (prev=%q)", normBody, normEv, prev)
		}
	}
	end := idx + len(normBody)
	if end < len(normEv) {
		next := normEv[end]
		if next != ' ' && next != '"' && next != '\'' && next != '.' && next != '!' {
			t.Fatalf("VerdictSend body %q ends inside glued token in evidence %q (next=%q)", normBody, normEv, next)
		}
	}

	// Resolved recipient must appear as a standalone whitespace-bounded token
	// (with optional trailing ',' or ':' only) in the raw evidence outside body.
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
		t.Fatalf("VerdictSend recipient %q not a standalone token outside body in evidence %q (outside=%q)", resolved.DisplayName, rawEvidence, outside)
	}
}

func collapseASCIIWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestDecide_Property_RandomizedMutationsNeverFalseSend(t *testing.T) {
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

	punctInsertions := []string{",", ":", ";", ".", "!", "?", "-", "—", "–", "\n", "\r\n", "،", "。"}
	tokenInsertions := []string{"not", "never", "don't", "$", "%", "/", "#", "Tell Deploy to wait.", "but only on Friday"}

	rng := rand.New(rand.NewPCG(12555, 5))

	for iter := 0; iter < 500; iter++ {
		base := bases[rng.IntN(len(bases))]
		ev := base.ev
		body := base.body

		switch rng.IntN(5) {
		case 0:
			// Glue punctuation directly onto a random space boundary in evidence.
			p := punctInsertions[rng.IntN(len(punctInsertions))]
			if idx := strings.IndexByte(ev, ' '); idx > 0 {
				// Pick a random space.
				spaces := make([]int, 0, 8)
				for i := 0; i < len(ev); i++ {
					if ev[i] == ' ' {
						spaces = append(spaces, i)
					}
				}
				pos := spaces[rng.IntN(len(spaces))]
				ev = ev[:pos] + p + ev[pos+1:]
			}
		case 1:
			// Insert an extra token/clause into evidence while keeping body unchanged.
			tok := tokenInsertions[rng.IntN(len(tokenInsertions))]
			switch rng.IntN(3) {
			case 0:
				ev = tok + " " + ev
			case 1:
				ev = ev + " " + tok
			default:
				ev = ev + ". " + tok
			}
		case 2:
			// Mutate body by deleting a random word.
			words := strings.Fields(body)
			if len(words) > 1 {
				drop := rng.IntN(len(words))
				words = append(words[:drop], words[drop+1:]...)
				body = strings.Join(words, " ")
			}
		case 3:
			// Mutate body by inserting a random symbol or word.
			tok := tokenInsertions[rng.IntN(len(tokenInsertions))]
			body = body + " " + tok
		case 4:
			// Append a second sentence with another recipient.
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
			independentSendOracle(t, ev, body, resolved)
		}
	}
}

func FuzzDecide_SendImpliesExactVerbatimSpan(f *testing.F) {
	seeds := []struct {
		ev   string
		body string
	}{
		{"Tell Build in Atlas the test passed", "the test passed"},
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
			independentSendOracle(t, ev, body, resolved)
		}
	})
}
