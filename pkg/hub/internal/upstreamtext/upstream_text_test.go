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

package upstreamtext

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestUpstreamText(t *testing.T) {
	const ellipsis = "…"
	long := strings.Repeat("x", 10*UpstreamTextMaxBytes)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain text unchanged", in: `{"error":"invalid_grant"}`, want: `{"error":"invalid_grant"}`},
		{name: "at cap unchanged", in: long[:UpstreamTextMaxBytes], want: long[:UpstreamTextMaxBytes]},
		{name: "over cap cut and marked", in: long[:UpstreamTextMaxBytes+1], want: long[:UpstreamTextMaxBytes] + ellipsis},
		{name: "large body cut and marked", in: long, want: long[:UpstreamTextMaxBytes] + ellipsis},
		{name: "control chars replaced", in: "a\x1b[31mb\x00c\x07d", want: "a�[31mb�c�d"},
		{name: "line breaks replaced", in: "a\r\nb\u2028c", want: "a��b�c"},
		{name: "bidi override replaced", in: "a\u202eb", want: "a�b"},
		{name: "invalid UTF-8 replaced", in: "a\xffb\xc3", want: "a�b�"},
		{name: "multibyte kept", in: "café ✓", want: "café ✓"},
		{
			// A rune straddling the cap is dropped whole, never split.
			name: "rune at cap not split",
			in:   long[:UpstreamTextMaxBytes-1] + "é" + long,
			want: long[:UpstreamTextMaxBytes-1] + ellipsis,
		},
		{
			// The cap applies to the rendered output, not the input: each
			// replaced byte grows to the three bytes of U+FFFD, and the cut
			// lands on a rune boundary at or before the cap.
			name: "replaced runes capped on output",
			in:   strings.Repeat("\x00", 600),
			want: strings.Repeat("�", UpstreamTextMaxBytes/utf8.RuneLen(utf8.RuneError)) + ellipsis,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := UpstreamText(tc.in)
			if got != tc.want {
				t.Errorf("upstreamText(%q) = %q, want %q", truncateForMessage(tc.in), truncateForMessage(got), truncateForMessage(tc.want))
			}
			if !utf8.ValidString(got) {
				t.Errorf("upstreamText output is not valid UTF-8: %q", got)
			}
			if len(got) > UpstreamTextMaxBytes+len(ellipsis) {
				t.Errorf("upstreamText output is %d bytes, want at most %d", len(got), UpstreamTextMaxBytes+len(ellipsis))
			}
		})
	}
}

// truncateForMessage shortens s for a test failure message.
func truncateForMessage(s string) string {
	if len(s) > 80 {
		return s[:40] + "..." + s[len(s)-20:]
	}
	return s
}
