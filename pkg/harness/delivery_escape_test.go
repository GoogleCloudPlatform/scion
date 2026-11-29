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

package harness

import (
	"encoding/json"
	"strings"
	"testing"
)

func wrapEnvelope(t *testing.T, v any) (envelope string, rawJSON string) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("json.MarshalIndent: %v", err)
	}
	rawJSON = string(b)
	envelope = "You are receiving a message from the orchestration system:\n\n" +
		"---BEGIN SCION MESSAGE---\n" + rawJSON + "\n---END SCION MESSAGE---"
	return envelope, rawJSON
}

func extractEnvelopeJSON(t *testing.T, envelope string) string {
	t.Helper()
	start := strings.Index(envelope, "---BEGIN SCION MESSAGE---\n")
	if start < 0 {
		t.Fatalf("missing begin delimiter in %q", envelope)
	}
	start += len("---BEGIN SCION MESSAGE---\n")
	end := strings.Index(envelope[start:], "\n---END SCION MESSAGE---")
	if end < 0 {
		t.Fatalf("missing end delimiter in %q", envelope)
	}
	return envelope[start : start+end]
}

func TestEscapeJSONEnvelopeSlashCommands_InlineTokens(t *testing.T) {
	type payload struct {
		From        string   `json:"from"`
		Type        string   `json:"type"`
		Msg         string   `json:"msg"`
		Attachments []string `json:"attachments,omitempty"`
	}

	tests := []struct {
		name        string
		in          payload
		wantSubstrs []string
		denySubstrs []string
		wantUnchg   bool
	}{
		{
			name: "space preceded slash command",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Just testing inline /plan token inside JSON.",
			},
			wantSubstrs: []string{`inline \/plan token`},
			denySubstrs: []string{`inline /plan`},
		},
		{
			name: "newline and tab and cr preceded slash commands",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Line 1\n/compact\t/goal\r/boost",
			},
			wantSubstrs: []string{`Line 1\n\/compact\t\/goal\r\/boost`},
			denySubstrs: []string{`\n/compact`, `\t/goal`, `\r/boost`},
		},
		{
			name: "leading space at start of string value",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  " /plan is leading space",
			},
			wantSubstrs: []string{`" \/plan is leading space"`},
		},
		{
			name: "start of string value without leading whitespace left untouched",
			in: payload{
				From:        "user:alice",
				Type:        "message",
				Msg:         "/plan is at start of msg",
				Attachments: []string{"/workspace/foo.md"},
			},
			wantUnchg: true,
		},
		{
			name: "urls and mid-path slashes untouched",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "See https://example.com/foo/plan and foo/bar/plan.",
			},
			wantUnchg: true,
		},
		{
			name: "whitespace-preceded unix path escapes only leading slash",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Read /workspace/foo/bar.go and https://example.com/plan",
			},
			wantSubstrs: []string{`Read \/workspace/foo/bar.go and https://example.com/plan`},
			denySubstrs: []string{`Read /workspace`, `https:\/\/`, `foo\/bar`},
		},
		{
			name: "punctuation-preceded tokens untouched",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Use `/plan` or (/compact) or \"/goal\" here.",
			},
			wantUnchg: true,
		},
		{
			name: "non-letter after slash untouched",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Ratio 1 / 2 or /123 or /-flag",
			},
			wantUnchg: true,
		},
		{
			name: "literal backslash-n before slash untouched",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  `Literal \n/plan is not a newline`,
			},
			wantUnchg: true,
		},
		{
			name: "uppercase slash command escaped",
			in: payload{
				From: "user:alice",
				Type: "message",
				Msg:  "Try /PLAN now",
			},
			wantSubstrs: []string{`Try \/PLAN now`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := wrapEnvelope(t, tc.in)
			got := EscapeJSONEnvelopeSlashCommands(env)

			if tc.wantUnchg && got != env {
				t.Fatalf("expected unchanged output:\n got: %s\nwant: %s", got, env)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(got, sub) {
					t.Errorf("output missing %q:\n%s", sub, got)
				}
			}
			for _, sub := range tc.denySubstrs {
				if strings.Contains(got, sub) {
					t.Errorf("output should not contain %q:\n%s", sub, got)
				}
			}

			// Escaped JSON must remain valid and decode back to the exact original struct.
			jsonBody := extractEnvelopeJSON(t, got)
			if !json.Valid([]byte(jsonBody)) {
				t.Fatalf("escaped JSON is invalid:\n%s", jsonBody)
			}
			var decoded payload
			if err := json.Unmarshal([]byte(jsonBody), &decoded); err != nil {
				t.Fatalf("json.Unmarshal escaped JSON: %v\n%s", err, jsonBody)
			}
			if decoded.Msg != tc.in.Msg || decoded.From != tc.in.From || decoded.Type != tc.in.Type {
				t.Errorf("decoded mismatch:\n got: %+v\nwant: %+v", decoded, tc.in)
			}

			// Transform must be idempotent.
			if again := EscapeJSONEnvelopeSlashCommands(got); again != got {
				t.Errorf("not idempotent:\nfirst:  %s\nsecond: %s", got, again)
			}
		})
	}
}

func TestEscapeJSONEnvelopeSlashCommands_UnicodeWhitespaceAndAlreadyEscaped(t *testing.T) {
	// Raw JSON using \u0020 (space) and already-escaped \/plan.
	env := "---BEGIN SCION MESSAGE---\n" +
		`{"msg": "a\u0020/plan and already \/compact and nbsp ` + "\u00a0" + `/goal"}` +
		"\n---END SCION MESSAGE---"

	got := EscapeJSONEnvelopeSlashCommands(env)
	if !strings.Contains(got, `a\u0020\/plan`) {
		t.Errorf("expected \\u0020/plan to be escaped, got: %s", got)
	}
	if !strings.Contains(got, `already \/compact`) {
		t.Errorf("expected already-escaped \\/compact to stay single-escaped, got: %s", got)
	}
	if !strings.Contains(got, "\u00a0"+`\/goal`) {
		t.Errorf("expected NBSP /goal to be escaped, got: %s", got)
	}
	var decoded struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(extractEnvelopeJSON(t, got)), &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	want := "a /plan and already /compact and nbsp \u00a0/goal"
	if decoded.Msg != want {
		t.Errorf("decoded = %q, want %q", decoded.Msg, want)
	}
}

func TestEscapeJSONEnvelopeSlashCommands_PlainUntouched(t *testing.T) {
	cases := []string{
		"Please run /plan and\n/compact right away",
		"/plan",
		"Look at /workspace/foo and https://example.com/plan",
		"Prose mentioning ---BEGIN SCION MESSAGE---\nnot json /plan\n---END SCION MESSAGE---",
		"Unclosed ---BEGIN SCION MESSAGE---\n{\"msg\": \"hi /plan\"}",
	}
	for _, in := range cases {
		if got := EscapeJSONEnvelopeSlashCommands(in); got != in {
			t.Errorf("plain delivery modified:\n in: %q\ngot: %q", in, got)
		}
	}
}

func TestEscapeJSONEnvelopeSlashCommands_CoalescedMultipleEnvelopes(t *testing.T) {
	env1, _ := wrapEnvelope(t, map[string]string{"msg": "first /plan here"})
	env2, _ := wrapEnvelope(t, map[string]string{"msg": "second\n/compact here"})
	combined := env1 + "\n\n" + env2

	got := EscapeJSONEnvelopeSlashCommands(combined)
	if !strings.Contains(got, `first \/plan here`) {
		t.Errorf("first envelope not escaped:\n%s", got)
	}
	if !strings.Contains(got, `second\n\/compact here`) {
		t.Errorf("second envelope not escaped:\n%s", got)
	}
	if strings.Contains(got, `first /plan`) || strings.Contains(got, `\n/compact`) {
		t.Errorf("unescaped slash command remained:\n%s", got)
	}
}
