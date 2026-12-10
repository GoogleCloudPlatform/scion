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

package substrate

import (
	"fmt"
	"net/url"
	"testing"
	"unicode/utf8"
)

func TestParseLogsLines(t *testing.T) {
	valid := []struct {
		query string
		want  int
	}{
		{"", 0},
		{"lines=", 0},
		{"lines=0", 0},
		{"lines=1", 1},
		{"lines=100", 100},
		{fmt.Sprintf("lines=%d", MaxLogsLines), MaxLogsLines},
		{"unrelated=foo", 0},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.query, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatalf("ParseQuery(%q): %v", tc.query, err)
			}
			got, err := parseLogsLines(q)
			if err != nil {
				t.Fatalf("parseLogsLines(%q) error = %v, want nil", tc.query, err)
			}
			if got != tc.want {
				t.Errorf("parseLogsLines(%q) = %d, want %d", tc.query, got, tc.want)
			}
		})
	}

	invalid := []string{
		"lines=-1",
		"lines=-100",
		"lines=abc",
		"lines=1.5",
		"lines=10lines",
		"lines=%2010%20",
		"lines=999999999999999999999",
		fmt.Sprintf("lines=%d", MaxLogsLines+1),
		"lines=5&lines=10",
	}
	for _, raw := range invalid {
		t.Run("invalid_"+raw, func(t *testing.T) {
			q, err := url.ParseQuery(raw)
			if err != nil {
				t.Fatalf("ParseQuery(%q): %v", raw, err)
			}
			if _, err := parseLogsLines(q); err == nil {
				t.Errorf("parseLogsLines(%q) = nil error, want rejection", raw)
			}
		})
	}
}

func TestTrimTailAfterSeek(t *testing.T) {
	cases := []struct {
		name         string
		buf          []byte
		want         string
		wantBoundary bool
	}{
		{
			name:         "exact line boundary",
			buf:          []byte("\nline2\nline3\n"),
			want:         "line2\nline3\n",
			wantBoundary: true,
		},
		{
			name:         "mid-line drops partial prefix",
			buf:          []byte("67\nabcdefgh"),
			want:         "abcdefgh",
			wantBoundary: true,
		},
		{
			name:         "probe byte was last char before newline",
			buf:          []byte("6\nabcdefghi"),
			want:         "abcdefghi",
			wantBoundary: true,
		},
		{
			name:         "single huge line with only trailing newline keeps tail",
			buf:          []byte("0123456789\n"),
			want:         "123456789\n",
			wantBoundary: false,
		},
		{
			name:         "single huge line no newline keeps tail",
			buf:          []byte("0123456789"),
			want:         "123456789",
			wantBoundary: false,
		},
		{
			name:         "mid-UTF8 rune with no newline trims continuation bytes",
			buf:          append([]byte{0xF0, 0x9F, 0x98, 0x80}, []byte("😀")...)[1:], // starts mid-emoji
			want:         "😀",
			wantBoundary: false,
		},
		{
			name:         "empty or single byte",
			buf:          []byte("x"),
			want:         "",
			wantBoundary: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, boundary := trimTailAfterSeek(tc.buf)
			if string(got) != tc.want {
				t.Errorf("tail = %q, want %q", got, tc.want)
			}
			if boundary != tc.wantBoundary {
				t.Errorf("startedOnLineBoundary = %v, want %v", boundary, tc.wantBoundary)
			}
			if !utf8.Valid(got) {
				t.Errorf("tail is not valid UTF-8: %x", got)
			}
		})
	}
}

func TestApplyLineTail(t *testing.T) {
	cases := []struct {
		name          string
		data          string
		lines         int
		byteCapped    bool
		lineBoundary  bool
		truncatedEnd  bool
		want          string
		wantTruncated bool
	}{
		{
			name:          "no line limit untruncated",
			data:          "a\nb\nc\n",
			lines:         0,
			want:          "a\nb\nc\n",
			wantTruncated: false,
		},
		{
			name:          "no line limit byte capped",
			data:          "b\nc\n",
			lines:         0,
			byteCapped:    true,
			lineBoundary:  true,
			want:          "b\nc\n",
			wantTruncated: true,
		},
		{
			name:          "lines satisfied inside byte cap clears truncated",
			data:          "b\nc\nd\n",
			lines:         2,
			byteCapped:    true,
			lineBoundary:  true,
			want:          "c\nd\n",
			wantTruncated: false,
		},
		{
			name:          "exact lines on clean boundary clears truncated",
			data:          "b\nc\n",
			lines:         2,
			byteCapped:    true,
			lineBoundary:  true,
			want:          "b\nc\n",
			wantTruncated: false,
		},
		{
			name:          "fewer lines than requested under byte cap stays truncated",
			data:          "b\nc\n",
			lines:         5,
			byteCapped:    true,
			lineBoundary:  true,
			want:          "b\nc\n",
			wantTruncated: true,
		},
		{
			name:          "single partial line under byte cap stays truncated",
			data:          "partial-tail\n",
			lines:         1,
			byteCapped:    true,
			lineBoundary:  false,
			want:          "partial-tail\n",
			wantTruncated: true,
		},
		{
			name:          "truncated at end stays truncated even with lines",
			data:          "a\nb\nc\n",
			lines:         1,
			truncatedEnd:  true,
			want:          "c\n",
			wantTruncated: true,
		},
		{
			name:          "empty lines preserved",
			data:          "a\n\nb\n",
			lines:         2,
			want:          "\nb\n",
			wantTruncated: false,
		},
		{
			name:          "no trailing newline",
			data:          "a\nb\nc",
			lines:         2,
			want:          "b\nc",
			wantTruncated: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, trunc := applyLineTail([]byte(tc.data), tc.lines, tc.byteCapped, tc.lineBoundary, tc.truncatedEnd)
			if got != tc.want {
				t.Errorf("content = %q, want %q", got, tc.want)
			}
			if trunc != tc.wantTruncated {
				t.Errorf("truncated = %v, want %v", trunc, tc.wantTruncated)
			}
		})
	}
}

func TestTrimTrailingIncompleteUTF8(t *testing.T) {
	emoji := []byte("hello😀")
	if got := string(trimTrailingIncompleteUTF8(emoji[:len("hello")+2])); got != "hello" {
		t.Errorf("truncated emoji -> %q, want %q", got, "hello")
	}
	if got := string(trimTrailingIncompleteUTF8(emoji)); got != "hello😀" {
		t.Errorf("complete emoji -> %q, want %q", got, "hello😀")
	}
	if got := string(trimTrailingIncompleteUTF8([]byte("ascii"))); got != "ascii" {
		t.Errorf("ascii -> %q, want %q", got, "ascii")
	}
	if got := trimTrailingIncompleteUTF8(nil); len(got) != 0 {
		t.Errorf("nil -> %q, want empty", got)
	}
}
