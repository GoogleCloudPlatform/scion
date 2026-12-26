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

package opsettings

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestParseAutoShutoffTime(t *testing.T) {
	valid := []struct {
		in      string
		wantH   int
		wantMin int
	}{
		{"00:00", 0, 0},
		{"00:01", 0, 1},
		{"09:30", 9, 30},
		{"17:00", 17, 0},
		{"23:59", 23, 59},
	}
	for _, tc := range valid {
		h, m, err := ParseAutoShutoffTime(tc.in)
		if err != nil {
			t.Errorf("ParseAutoShutoffTime(%q) returned unexpected error: %v", tc.in, err)
			continue
		}
		if h != tc.wantH || m != tc.wantMin {
			t.Errorf("ParseAutoShutoffTime(%q) = (%d, %d), want (%d, %d)", tc.in, h, m, tc.wantH, tc.wantMin)
		}
	}

	invalid := []string{
		"",
		"5:00",
		"17:0",
		"17:00:00",
		"24:00",
		"25:10",
		"17:60",
		"-1:00",
		"17:-5",
		"17.00",
		" 17:00",
		"17:00 ",
		"ab:cd",
		"5pm",
		"17:00 UTC",
	}
	for _, in := range invalid {
		if _, _, err := ParseAutoShutoffTime(in); err == nil {
			t.Errorf("ParseAutoShutoffTime(%q) succeeded, want error", in)
		}
	}
}

func TestValidateAutoShutoffTimezone(t *testing.T) {
	valid := []string{
		"UTC",
		"Etc/UTC",
		"America/Edmonton",
		"America/Los_Angeles",
		"America/Argentina/Buenos_Aires",
		"Asia/Kathmandu",
		"Europe/London",
	}
	for _, tz := range valid {
		loc, err := ValidateAutoShutoffTimezone(tz)
		if err != nil {
			t.Errorf("ValidateAutoShutoffTimezone(%q) unexpected error: %v", tz, err)
			continue
		}
		if loc == nil {
			t.Errorf("ValidateAutoShutoffTimezone(%q) returned nil location", tz)
		}
	}

	invalid := []string{
		"",
		"Local",
		"localtime",
		"posixrules",
		"Factory",
		"right/UTC",
		"right/America/Edmonton",
		"posix/UTC",
		"posix/America/Edmonton",
		" America/Edmonton",
		"America/Edmonton ",
		"Not/A_Zone",
		"MST7MDT_INVALID",
		strings.Repeat("A", 65),
	}
	for _, tz := range invalid {
		if _, err := ValidateAutoShutoffTimezone(tz); err == nil {
			t.Errorf("ValidateAutoShutoffTimezone(%q) succeeded, want error", tz)
		}
	}
}

func TestNormalizeAutoShutoffExemptProjects(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, nil},
		{"empty", []string{}, nil},
		{"whitespace_only", []string{"", "   "}, nil},
		{"dedupe_preserve_order", []string{"proj-b", "proj-a", "proj-b", "proj-c", "proj-a"}, []string{"proj-b", "proj-a", "proj-c"}},
		{"trim_and_case_sensitive", []string{" proj-A ", "proj-a", "proj-A"}, []string{"proj-A", "proj-a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeAutoShutoffExemptProjects(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Errorf("NormalizeAutoShutoffExemptProjects(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestLifecycleAutoShutoff_Validate(t *testing.T) {
	validDocs := []struct {
		name string
		doc  string
	}{
		{"empty", `{}`},
		{"disabled_only", `{"auto_shutoff_enabled":false}`},
		{"disabled_with_time_only", `{"auto_shutoff_enabled":false,"auto_shutoff_time":"17:00"}`},
		{"disabled_with_timezone_only", `{"auto_shutoff_enabled":false,"auto_shutoff_timezone":"America/Edmonton"}`},
		{"disabled_with_exempt_projects", `{"auto_shutoff_enabled":false,"auto_shutoff_exempt_projects":["proj-1","proj-2"]}`},
		{"enabled_complete", `{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:00","auto_shutoff_timezone":"America/Edmonton","auto_shutoff_exempt_projects":["proj-1"]}`},
		{"enabled_utc_midnight", `{"auto_shutoff_enabled":true,"auto_shutoff_time":"00:00","auto_shutoff_timezone":"UTC"}`},
		{"enabled_empty_exempt_list", `{"auto_shutoff_enabled":true,"auto_shutoff_time":"23:59","auto_shutoff_timezone":"Europe/London","auto_shutoff_exempt_projects":[]}`},
	}
	for _, tc := range validDocs {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if errs := Validate("lifecycle", json.RawMessage(tc.doc)); len(errs) > 0 {
				t.Errorf("Validate(lifecycle, %s) unexpected errors: %+v", tc.doc, errs)
			}
			if errs := ValidateAutoShutoffDoc(json.RawMessage(tc.doc)); len(errs) > 0 {
				t.Errorf("ValidateAutoShutoffDoc(%s) unexpected errors: %+v", tc.doc, errs)
			}
		})
	}

	invalidDocs := []struct {
		name     string
		doc      string
		wantPath string
	}{
		{
			name:     "enabled_missing_time_and_timezone",
			doc:      `{"auto_shutoff_enabled":true}`,
			wantPath: "auto_shutoff_time",
		},
		{
			name:     "enabled_missing_time",
			doc:      `{"auto_shutoff_enabled":true,"auto_shutoff_timezone":"America/Edmonton"}`,
			wantPath: "auto_shutoff_time",
		},
		{
			name:     "enabled_missing_timezone",
			doc:      `{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:00"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "bad_time_format_while_disabled",
			doc:      `{"auto_shutoff_enabled":false,"auto_shutoff_time":"5:00"}`,
			wantPath: "auto_shutoff_time",
		},
		{
			name:     "out_of_range_hour",
			doc:      `{"auto_shutoff_enabled":true,"auto_shutoff_time":"24:00","auto_shutoff_timezone":"UTC"}`,
			wantPath: "auto_shutoff_time",
		},
		{
			name:     "out_of_range_minute",
			doc:      `{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:60","auto_shutoff_timezone":"UTC"}`,
			wantPath: "auto_shutoff_time",
		},
		{
			name:     "non_portable_local_tz",
			doc:      `{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:00","auto_shutoff_timezone":"Local"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "non_portable_right_tz_while_disabled",
			doc:      `{"auto_shutoff_timezone":"right/UTC"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "non_portable_posix_tz",
			doc:      `{"auto_shutoff_timezone":"posix/America/Edmonton"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "non_portable_factory_tz",
			doc:      `{"auto_shutoff_timezone":"Factory"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "unknown_tz",
			doc:      `{"auto_shutoff_timezone":"Mars/Olympus_Mons"}`,
			wantPath: "auto_shutoff_timezone",
		},
		{
			name:     "empty_exempt_project_id",
			doc:      `{"auto_shutoff_exempt_projects":[""]}`,
			wantPath: "auto_shutoff_exempt_projects",
		},
		{
			name:     "whitespace_only_exempt_project_id",
			doc:      `{"auto_shutoff_exempt_projects":["proj-1","   "]}`,
			wantPath: "auto_shutoff_exempt_projects",
		},
		{
			name:     "padded_exempt_project_id",
			doc:      `{"auto_shutoff_exempt_projects":[" proj-1 "]}`,
			wantPath: "auto_shutoff_exempt_projects",
		},
		{
			name:     "control_char_exempt_project_id",
			doc:      `{"auto_shutoff_exempt_projects":["proj\n1"]}`,
			wantPath: "auto_shutoff_exempt_projects",
		},
	}
	for _, tc := range invalidDocs {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			errs := ValidateAutoShutoffDoc(json.RawMessage(tc.doc))
			if len(errs) == 0 {
				t.Fatalf("ValidateAutoShutoffDoc(%s) succeeded, want error on %q", tc.doc, tc.wantPath)
			}
			matched := false
			for _, e := range errs {
				if strings.Contains(e.Path, tc.wantPath) || strings.Contains(e.Message, tc.wantPath) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("ValidateAutoShutoffDoc(%s) errors = %+v, want path/message mentioning %q", tc.doc, errs, tc.wantPath)
			}
		})
	}

	// Verify Validate("lifecycle", ...) does not reject carried-forward
	// cross-field auto_shutoff issues so unrelated lifecycle saves are not
	// blocked by Validate (ValidateAutoShutoffDoc runs when touched).
	if errs := Validate("lifecycle", json.RawMessage(`{"auto_shutoff_enabled":true,"auto_shutoff_timezone":"Not/A_Zone","stalled_threshold":"15m"}`)); len(errs) != 0 {
		t.Errorf("Validate(lifecycle) unexpectedly blocked carried-forward auto_shutoff state: %+v", errs)
	}
}
