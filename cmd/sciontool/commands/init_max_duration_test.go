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
