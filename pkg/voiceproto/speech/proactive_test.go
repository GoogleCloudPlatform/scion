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
	"strings"
	"testing"
)

func TestProactiveUpdate_CleanAndSensitive(t *testing.T) {
	t.Run("clean summary preserves attributed notice and Caption==Spoken", func(t *testing.T) {
		r := ProactiveUpdate("Build", "Atlas", "blocker", "The release is blocked on a failing test")
		want := "Quick heads-up from Build. The release is blocked on a failing test."
		if r.Spoken != want {
			t.Fatalf("Spoken = %q, want %q", r.Spoken, want)
		}
		if r.Caption != r.Spoken {
			t.Fatalf("Caption = %q != Spoken = %q", r.Caption, r.Spoken)
		}
		if r.Redacted {
			t.Fatal("Redacted = true, want false")
		}
	})

	t.Run("empty or sensitive summary renders generic notice without sensitive text", func(t *testing.T) {
		cases := []struct {
			name    string
			summary string
			leak    string
		}{
			{"empty", "", ""},
			{"whitespace_and_control", "  \uE000\x07  ", ""},
			{"uuid", "Failed for 550e8400-e29b-41d4-a716-446655440000", "550e8400"},
			{"url", "See https://secret.internal.example/token/abc for details", "secret.internal"},
			{"code_block", "```secret_key = 'xyz'```", "secret_key"},
			{"json_payload", `{"api_key":"top-secret"}`, "top-secret"},
			{"file_path", "Leak at /etc/secrets/prod.env", "prod.env"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := ProactiveUpdate("Build", "Atlas", "blocker", tc.summary)
				want := "Quick heads-up from Build. There is a new update to review."
				if r.Spoken != want {
					t.Fatalf("Spoken = %q, want %q", r.Spoken, want)
				}
				if r.Caption != r.Spoken {
					t.Fatalf("Caption = %q != Spoken = %q", r.Caption, r.Spoken)
				}
				if !r.Redacted {
					t.Fatal("Redacted = false, want true")
				}
				if tc.leak != "" && strings.Contains(r.Spoken, tc.leak) {
					t.Fatalf("Spoken leaked sensitive token %q: %q", tc.leak, r.Spoken)
				}
			})
		}
	})

	t.Run("unspeakable sender falls back to GenericSender", func(t *testing.T) {
		r := ProactiveUpdate("550e8400-e29b-41d4-a716-446655440000", "Atlas", "completion", "Build passed.")
		want := "Quick heads-up from an agent. Build passed."
		if r.Spoken != want {
			t.Fatalf("Spoken = %q, want %q", r.Spoken, want)
		}
	})
}

func TestProactiveDigestOffer(t *testing.T) {
	cases := []struct {
		count    int
		projects int
		want     string
	}{
		{1, 1, "You have 1 update from 1 project. Want the highlights?"},
		{3, 2, "You have 3 updates from 2 projects. Want the highlights?"},
		{4, 0, "You have 4 updates. Want the highlights?"},
	}
	for _, tc := range cases {
		r := ProactiveDigestOffer(tc.count, tc.projects)
		if r.Spoken != tc.want {
			t.Errorf("ProactiveDigestOffer(%d,%d) Spoken = %q, want %q", tc.count, tc.projects, r.Spoken, tc.want)
		}
		if r.Caption != r.Spoken {
			t.Errorf("ProactiveDigestOffer(%d,%d) Caption = %q != Spoken = %q", tc.count, tc.projects, r.Caption, r.Spoken)
		}
	}
}

func TestProactiveDigestHighlights(t *testing.T) {
	t.Run("empty returns safe fallback", func(t *testing.T) {
		r := ProactiveDigestHighlights(nil)
		if r.Spoken != "There are no current updates to read." || r.Caption != r.Spoken {
			t.Fatalf("unexpected empty highlights rendition: %+v", r)
		}
	})

	t.Run("attributed blocker, decision review notice, and sensitive generic fallback", func(t *testing.T) {
		r := ProactiveDigestHighlights([]DigestHighlightItem{
			{Sender: "Build", Project: "Atlas", Category: "blocker", Summary: "Checkout test failed"},
			{Sender: "Design", Project: "Atlas", Category: "decision", Summary: "Approve new scale?"},
			{Sender: "Security", Project: "Orion", Category: "blocker", Summary: "SECRET_TOKEN_XYZ", Sensitive: true},
			{Sender: "Ops", Project: "Orion", Category: "completion", Summary: "Leak at /etc/secrets/prod.env"},
		})
		if r.Caption != r.Spoken {
			t.Fatalf("Caption != Spoken: %q vs %q", r.Caption, r.Spoken)
		}
		if !r.Redacted {
			t.Fatal("expected Redacted=true when sensitive/redacted items present")
		}
		for _, want := range []string{
			"Build in Atlas: Checkout test failed.",
			"Design in Atlas has a decision: Approve new scale? Review decision is available on screen.",
			"Security in Orion has a new update to review.",
			"Ops in Orion has a new update to review.",
		} {
			if !strings.Contains(r.Spoken, want) {
				t.Errorf("missing %q in %q", want, r.Spoken)
			}
		}
		for _, forbidden := range []string{"SECRET_TOKEN_XYZ", "prod.env"} {
			if strings.Contains(r.Spoken, forbidden) {
				t.Errorf("leaked forbidden token %q in %q", forbidden, r.Spoken)
			}
		}
	})
}
