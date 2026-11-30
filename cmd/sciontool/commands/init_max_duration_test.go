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

package commands

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMaxDurationLimit pins how init reads SCION_MAX_DURATION: "" (unset) and
// "0"/"0s" (explicit unlimited) set no timer and return no error; positive
// durations arm a timer; negative, whitespace-padded, whitespace-only, and
// malformed values return an error rather than silently disabling the limit.
func TestMaxDurationLimit(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    time.Duration
		limit   bool
		wantErr bool
	}{
		{in: "", limit: false},
		{in: "0", limit: false},
		{in: "0s", limit: false},
		{in: "90s", want: 90 * time.Second, limit: true},
		{in: "1h30m", want: 90 * time.Minute, limit: true},
		{in: "bad", wantErr: true},
		{in: "-5m", wantErr: true},
		{in: " 90s", wantErr: true},
		{in: "90s ", wantErr: true},
		{in: "90s\t", wantErr: true},
		{in: " 0", wantErr: true},
		{in: "   ", wantErr: true},
	} {
		got, limit, err := maxDurationLimit(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("maxDurationLimit(%q) = (%v, %v, nil), want error", tc.in, got, limit)
			}
			if limit {
				t.Errorf("maxDurationLimit(%q) sets a limit on error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("maxDurationLimit(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if limit != tc.limit {
			t.Errorf("maxDurationLimit(%q) sets a limit = %v, want %v", tc.in, limit, tc.limit)
		}
		if tc.limit && got != tc.want {
			t.Errorf("maxDurationLimit(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestRunInit_InvalidMaxDurationExitsBeforeChild verifies the defence-in-depth
// backstop in RunInit: when SCION_MAX_DURATION fails strict parsing, RunInit
// exits with code 1 before launching the supervised child process.
func TestRunInit_InvalidMaxDurationExitsBeforeChild(t *testing.T) {
	for _, bad := range []string{"1d", "90", "bogus", " 5m", "   ", "-5m"} {
		t.Run(bad, func(t *testing.T) {
			agentHome := t.TempDir()
			setupRunInitAsRootlessScion(t, agentHome)
			t.Setenv("SCION_MAX_DURATION", bad)

			marker := filepath.Join(t.TempDir(), "child-ran")
			got := RunInit([]string{"sh", "-c", "touch " + marker}, InitRunOptions{
				DisableTermSignalForwarding: true,
				DisableReExec:               true,
				DisablePortForwarding:       true,
			})
			if got != 1 {
				t.Fatalf("RunInit() with SCION_MAX_DURATION=%q = %d, want 1", bad, got)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("child process must not start when SCION_MAX_DURATION=%q is invalid", bad)
			}
		})
	}
}
