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

package l1

import "testing"

func TestParseATIFMarkerPath(t *testing.T) {
	hubID := "hub-1"
	tests := []struct {
		name     string
		path     string
		wantOK   bool
		wantKind string
		wantPV   string
		wantSeq  int
		wantAtt  int
		wantRun  string
	}{
		{
			name:     "sessions marker",
			path:     "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s3.json",
			wantOK:   true,
			wantKind: ATIFMarkerKindSessions,
			wantPV:   "claude-1",
			wantSeq:  3,
			wantRun:  "r1",
		},
		{
			name:     "failed marker",
			path:     "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/failed.pclaude-2.s12.json",
			wantOK:   true,
			wantKind: ATIFMarkerKindFailed,
			wantPV:   "claude-2",
			wantSeq:  12,
			wantRun:  "r1",
		},
		{
			name:     "attempt marker",
			path:     "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/attempt.pcodex-1.s4.n2.json",
			wantOK:   true,
			wantKind: ATIFMarkerKindAttempt,
			wantPV:   "codex-1",
			wantSeq:  4,
			wantAtt:  2,
			wantRun:  "r1",
		},
		{
			name:   "atif object ignored",
			path:   "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/0123456789abcdef.pclaude-1.s3.atif.json.gz",
			wantOK: false,
		},
		{
			name:   "wrong hub prefix",
			path:   "hub-2/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s3.json",
			wantOK: false,
		},
		{
			name:   "invalid parser version",
			path:   "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pBAD.s3.json",
			wantOK: false,
		},
		{
			name:   "leading zero seq rejected",
			path:   "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s03.json",
			wantOK: false,
		},
		{
			name:   "nested subdir rejected",
			path:   "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sub/sessions.pclaude-1.s3.json",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseATIFMarkerPath(hubID, tc.path)
			if ok != tc.wantOK {
				t.Fatalf("ParseATIFMarkerPath(%q) ok=%v, want %v (got=%+v)", tc.path, ok, tc.wantOK, got)
			}
			if !ok {
				return
			}
			if got.Kind != tc.wantKind || got.ParserVersion != tc.wantPV || got.InventorySeq != tc.wantSeq || got.Attempt != tc.wantAtt || got.RunID != tc.wantRun {
				t.Fatalf("ParseATIFMarkerPath(%q) = %+v", tc.path, got)
			}
		})
	}
}

func TestCompareRelease(t *testing.T) {
	tests := []struct {
		name string
		pvA  string
		seqA int
		pvB  string
		seqB int
		want int
	}{
		{"equal", "claude-1", 3, "claude-1", 3, 0},
		{"higher seq", "claude-1", 4, "claude-1", 3, 1},
		{"lower seq", "claude-1", 2, "claude-1", 3, -1},
		{"higher parser version beats higher seq", "claude-2", 1, "claude-1", 10, 1},
		{"numeric parser version 10 > 2", "claude-10", 1, "claude-2", 1, 1},
		{"hyphenated harness prefix", "gemini-cli-10", 1, "gemini-cli-2", 5, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CompareRelease(tc.pvA, tc.seqA, tc.pvB, tc.seqB); got != tc.want {
				t.Fatalf("CompareRelease(%q,%d, %q,%d) = %d, want %d", tc.pvA, tc.seqA, tc.pvB, tc.seqB, got, tc.want)
			}
		})
	}
}

func TestValidateATIFObjectPath(t *testing.T) {
	good := "hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/0123456789abcdef.pclaude-1.s3.atif.json.gz"
	base, err := ValidateATIFObjectPath("hub-1", "p1", "a1", "r1", good)
	if err != nil {
		t.Fatalf("unexpected error for valid path: %v", err)
	}
	if base != "0123456789abcdef.pclaude-1.s3.atif.json.gz" {
		t.Fatalf("unexpected basename: %q", base)
	}

	badCases := []string{
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r2/0123456789abcdef.pclaude-1.s3.atif.json.gz",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/../run=r2/0123456789abcdef.pclaude-1.s3.atif.json.gz",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sub/0123456789abcdef.pclaude-1.s3.atif.json.gz",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/sessions.pclaude-1.s3.json",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/foo\\bar.atif.json.gz",
		"hub-1/trajectories/v1/atif/project=p1/agent=a1/run=r1/foo\x00.atif.json.gz",
	}
	for _, p := range badCases {
		if _, err := ValidateATIFObjectPath("hub-1", "p1", "a1", "r1", p); err == nil {
			t.Errorf("expected error for invalid ATIF object path %q", p)
		}
	}
}
