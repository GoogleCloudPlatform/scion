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

func TestCompactBody_UnwrapsSpeakableNamesAndDisclosesOnce(t *testing.T) {
	in := "No agents are pending cleanup. Historical agents from earlier runs: " +
		"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
		"`patio-scheduler` (commit a8b4c9d), and `border-helper`. " +
		"Note: `patio-scheduler` still needs a manual log check before Friday."

	got, redacted := CompactBody(in)
	if !redacted {
		t.Fatalf("CompactBody() redacted = false, want true (got %q)", got)
	}
	if strings.Contains(got, "a technical detail") {
		t.Errorf("CompactBody() must not contain repeated placeholder %q: %q", "a technical detail", got)
	}
	if count := strings.Count(got, TechnicalDetailsDisclosure); count != 1 {
		t.Errorf("disclosure count = %d, want 1 in %q", count, got)
	}
	for _, want := range []string{"garden planner", "patio scheduler", "border helper", "manual log check before Friday"} {
		if !strings.Contains(got, want) {
			t.Errorf("CompactBody() missing %q in %q", want, got)
		}
	}
	for _, banned := range []string{"37a7a707", "2026-12-20", "/workspace", "a8b4c9d", "`"} {
		if strings.Contains(got, banned) {
			t.Errorf("CompactBody() leaked %q in %q", banned, got)
		}
	}
	if !Speakable(got) {
		t.Errorf("CompactBody() output is not Speakable: %q", got)
	}
}

func TestCompactBody_RepeatedInlineCodeNeverRepeatsPlaceholder(t *testing.T) {
	in := "Before deploying, run `rm -rf build`, `go test ./...`, and `git push origin main` on the host."
	got, redacted := CompactBody(in)
	if !redacted {
		t.Fatalf("expected redacted=true, got %q", got)
	}
	if strings.Contains(got, "a technical detail") {
		t.Errorf("CompactBody() repeated placeholder in %q", got)
	}
	if count := strings.Count(got, TechnicalDetailsDisclosure); count != 1 {
		t.Errorf("disclosure count = %d, want 1 in %q", count, got)
	}
	if !Speakable(got) {
		t.Errorf("output not Speakable: %q", got)
	}
}

func TestCompactBody_PlainProseAndSpeakableNamesOnly(t *testing.T) {
	plain := "No agents are pending cleanup."
	if got, red := CompactBody(plain); red || got != plain {
		t.Errorf("CompactBody(%q) = (%q, %v), want (%q, false)", plain, got, red, plain)
	}

	namesOnly := "Check `garden-planner` and `border-helper`."
	got, red := CompactBody(namesOnly)
	if red {
		t.Errorf("CompactBody(%q) redacted = true, want false (got %q)", namesOnly, got)
	}
	if got != "Check garden planner and border helper." {
		t.Errorf("CompactBody(%q) = %q", namesOnly, got)
	}
}

func TestCompactBody_OpaqueAndHexBackticksRemainRedacted(t *testing.T) {
	in := "Check `req_8f3a9c2b1d`, `a8b4c9d`, and `designer-3f9a1c` before continuing the review."
	got, red := CompactBody(in)
	if !red {
		t.Fatalf("expected redacted=true, got %q", got)
	}
	for _, banned := range []string{"req_8f3a9c2b1d", "a8b4c9d", "3f9a1c"} {
		if strings.Contains(got, banned) {
			t.Errorf("CompactBody() leaked %q in %q", banned, got)
		}
	}
	if !Speakable(got) {
		t.Errorf("output not Speakable: %q", got)
	}
}

func TestCompactBody_FallbacksMatchBody(t *testing.T) {
	cases := []struct{ in, want string }{
		{testUUID, FallbackID},
		{"2026-12-22T03:06:35Z", FallbackTime},
		{"https://example.com/x", FallbackTechnical},
		{"", FallbackEmpty},
	}
	for _, tc := range cases {
		if got, _ := CompactBody(tc.in); got != tc.want {
			t.Errorf("CompactBody(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
