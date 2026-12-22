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

const testUUID = "3f2a9c1e-8b4d-4e6f-9a7b-1c2d3e4f5a6b"

func TestBodyRedactsDenseTokens(t *testing.T) {
	cases := []struct {
		name, in string
		banned   []string
		want     string // exact when non-empty
	}{
		{"uuid", "Task " + testUUID + " is finished", []string{"3f2a", "8b4d", "1c2d3e"}, "Task the ID on the card is finished"},
		{"uuid fragment", "see 3f2a9c1e-8b4d for it", []string{"3f2a9c1e"}, ""},
		{"timestamp", "Done at 2026-12-22T03:06:35Z by the build", []string{"2026-12-22", "03:06", "T03"}, "Done at the time on the card by the build"},
		{"timestamp offset", "Due 2026-12-22T03:06:35+05:30 sharp", []string{"2026", "05:30"}, ""},
		{"full sha", "Merged commit 9fceb02d0ae598e95dc970b74767f19372d61af7 today", []string{"9fceb02"}, "Merged commit a hash on the card today"},
		{"short sha", "Fixed in a8b4c9d and shipped", []string{"a8b4c9d"}, "Fixed in a hash on the card and shipped"},
		{"0x", "pointer 0xdeadbeef leaked", []string{"deadbeef"}, ""},
		{"path", "Edit /home/scion/work/pkg/foo/bar.go then retry", []string{"/home", "bar.go"}, "Edit a file path on the card then retry"},
		{"relative path", "see pkg/voiceproto/session.go please", []string{"session.go"}, ""},
		{"windows path", `open C:\Users\me\file.txt now`, []string{"Users"}, ""},
		{"url", "Read https://example.com/a/b?x=1. Thanks", []string{"example.com", "https"}, "Read a link on the card. Thanks"},
		{"www", "go to www.example.com/foo today", []string{"example"}, ""},
		{"opaque id", "Your request req_8f3a9c2b1d was filed", []string{"8f3a9c2b1d"}, "Your request an ID on the card was filed"},
		{"slug suffix", "Ask designer-3f9a1c about it", []string{"3f9a1c"}, ""},
		{"long token", "token AbCdEf0123456789xyzQWERTY123 here", []string{"AbCdEf"}, ""},
		{"json", `The payload {"id": 7, "name": "x"} failed to parse cleanly here`, []string{`"id"`, "{"}, ""},
		{"json array", `Result [{"a":1}] came back and it was fine today`, []string{`"a"`}, ""},
		{"inline code", "Run `rm -rf build` before you retry the job", []string{"rm -rf"}, ""},
		{"fenced", "Here it is:\n```go\nfunc main() {}\n```\nHope that helps you out now", []string{"func main", "```"}, ""},
		{"stack", "It broke again and I am sad\ngoroutine 12 [running]:\n\tmain.go:42 +0x1f", []string{"goroutine", "main.go"}, ""},
		{"command", "Please do this now for me\n$ git push --force origin main", []string{"git push", "--force"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, red := Body(tc.in)
			if !red {
				t.Fatalf("expected redaction, got %q", got)
			}
			for _, b := range tc.banned {
				if strings.Contains(got, b) {
					t.Errorf("output %q contains %q", got, b)
				}
			}
			if tc.want != "" && got != tc.want {
				t.Errorf("got %q want %q", got, tc.want)
			}
			if Speakable(tc.in) {
				t.Errorf("Speakable true for %q", tc.in)
			}
		})
	}
}

func TestBodyKeepsOrdinaryProse(t *testing.T) {
	for _, in := range []string{
		"I finished the review and/or the tests, 3 of 12 pass.",
		"Meet at 3:15 PM on 12/22/2026, COVID-19 is irrelevant.",
		"A state-of-the-art plan, version 2.1 at 95% done.",
		"The decade ended with a defaced facade.",
	} {
		got, red := Body(in)
		if red || got != in {
			t.Errorf("Body(%q) = %q, %v; want unchanged", in, got, red)
		}
	}
}

func TestBodyFallbacks(t *testing.T) {
	cases := []struct{ in, want string }{
		{testUUID, FallbackID},
		{"req_8f3a9c2b1d", FallbackID},
		{"2026-12-22T03:06:35Z", FallbackTime},
		{"a8b4c9d", FallbackTechnical},
		{"/var/log/app/out.log", FallbackTechnical},
		{"https://example.com/x", FallbackTechnical},
		{`{"a": 1}`, FallbackTechnical},
		{"```\nboom\n```", FallbackTechnical},
		{"panic: oops\ngoroutine 1 [running]:", FallbackTechnical},
		{"", FallbackEmpty},
		{"   \n", FallbackEmpty},
	}
	for _, tc := range cases {
		if got, _ := Body(tc.in); got != tc.want {
			t.Errorf("Body(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
	for _, p := range []string{FallbackTechnical, FallbackID, FallbackTime, FallbackEmpty, DeniedGeneric} {
		if !Speakable(p) {
			t.Errorf("fallback %q is not speakable", p)
		}
	}
}

func TestBodyIgnoresPrivateUseMarkers(t *testing.T) {
	got, _ := Body("hello \uE000" + "1\uE001 world")
	if got != "hello 1 world" {
		t.Errorf("got %q", got)
	}
}

func TestLabelNeverFallsBackToUUID(t *testing.T) {
	cases := []struct{ in, generic, want string }{
		{testUUID, GenericProject, GenericProject},
		{"", GenericSender, GenericSender},
		{"  ", GenericProject, GenericProject},
		{"designer-3f9a1c", GenericSender, GenericSender},
		{"req_8f3a9c2b1d", GenericSender, GenericSender},
		{"my-project", GenericProject, "my-project"},
		{"  Voice   Mode ", GenericProject, "Voice Mode"},
	}
	for _, tc := range cases {
		if got := Label(tc.in, tc.generic); got != tc.want {
			t.Errorf("Label(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
	if got := Label(strings.Repeat("a", 200), "x"); len(got) != maxLabelRunes {
		t.Errorf("label not bounded: %d", len(got))
	}
}

func TestDeniedReason(t *testing.T) {
	cases := map[string]string{
		"voice session standing revoked or disabled": "Voice access is turned off.",
		"  Delegate Send Denied ":                    "Sending was not allowed.",
		"no accessible agent matched request":        "I couldn't find an agent you can reach for that.",
		"":                                           DeniedGeneric,
		"policy " + testUUID + " rejected":           DeniedGeneric,
	}
	for in, want := range cases {
		got := DeniedReason(in)
		if got != want {
			t.Errorf("DeniedReason(%q) = %q want %q", in, got, want)
		}
		if !Speakable(got) {
			t.Errorf("mapped phrase %q not speakable", got)
		}
	}
}

func TestReplyCaptionMatchesSpeech(t *testing.T) {
	r := Reply(testUUID, "proj-1", "Result at 2026-12-22T03:06:35Z for "+testUUID+" is ready")
	if r.Spoken != r.Caption {
		t.Fatalf("caption %q != spoken %q", r.Caption, r.Spoken)
	}
	want := "Reply from an agent in project proj-1: Result at the time on the card for the ID on the card is ready"
	if r.Spoken != want || !r.Redacted {
		t.Errorf("got %q (redacted=%v)", r.Spoken, r.Redacted)
	}
}
