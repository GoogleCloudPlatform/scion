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

package api

import (
	"strings"
	"testing"
)

func TestNormalizeBrokerHostOS(t *testing.T) {
	maxLenToken := strings.Repeat("a", MaxBrokerHostOSLen)
	overLenToken := strings.Repeat("a", MaxBrokerHostOSLen+1)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "linux", in: "linux", want: "linux"},
		{name: "darwin", in: "darwin", want: "darwin"},
		{name: "windows", in: "windows", want: "windows"},
		{name: "plan9", in: "plan9", want: "plan9"},
		{name: "wasip1", in: "wasip1", want: "wasip1"},
		{name: "uppercase", in: "LINUX", want: "linux"},
		{name: "mixed_case_and_whitespace", in: "  Darwin \t\r\n", want: "darwin"},
		{name: "hyphen_underscore_digit", in: "Custom-OS_2", want: "custom-os_2"},
		{name: "min_length", in: "a", want: "a"},
		{name: "max_length", in: maxLenToken, want: maxLenToken},
		{name: "empty", in: "", want: ""},
		{name: "whitespace_only", in: "   \t\n", want: ""},
		{name: "unknown_literal", in: "unknown", want: ""},
		{name: "unknown_uppercase", in: "UNKNOWN", want: ""},
		{name: "oversized_rejected", in: overLenToken, want: ""},
		{name: "oversized_prefix_not_truncated", in: "linux" + strings.Repeat("x", MaxBrokerHostOSLen), want: ""},
		{name: "leading_digit_rejected", in: "9plan", want: ""},
		{name: "leading_hyphen_rejected", in: "-linux", want: ""},
		{name: "leading_underscore_rejected", in: "_linux", want: ""},
		{name: "non_ascii_letter", in: "lin\u00fcx", want: ""},
		{name: "non_ascii_whitespace", in: "\u00a0linux", want: ""},
		{name: "emoji", in: "linux🐧", want: ""},
		{name: "null_byte", in: "linux\x00", want: ""},
		{name: "internal_newline", in: "lin\nux", want: ""},
		{name: "internal_space", in: "linux amd64", want: ""},
		{name: "slash", in: "linux/amd64", want: ""},
		{name: "dot", in: "linux.1", want: ""},
		{name: "semicolon", in: "linux;id", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeBrokerHostOS(tc.in); got != tc.want {
				t.Errorf("NormalizeBrokerHostOS(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBrokerHostOSCompatible(t *testing.T) {
	cases := []struct {
		name     string
		reported string
		allowed  []string
		want     bool
	}{
		{name: "exact_match", reported: "linux", allowed: []string{"linux"}, want: true},
		{name: "case_folded_match", reported: "  LINUX ", allowed: []string{"linux"}, want: true},
		{name: "multiple_allowed", reported: "darwin", allowed: []string{"linux", "darwin"}, want: true},
		{name: "mismatch", reported: "darwin", allowed: []string{"linux"}, want: false},
		{name: "empty_fails_closed", reported: "", allowed: []string{"linux"}, want: false},
		{name: "empty_with_empty_allowed_fails_closed", reported: "", allowed: []string{""}, want: false},
		{name: "unknown_fails_closed", reported: "unknown", allowed: []string{"linux"}, want: false},
		{name: "unknown_even_if_in_allowed_fails_closed", reported: "unknown", allowed: []string{"unknown"}, want: false},
		{name: "malformed_fails_closed", reported: "linux/amd64", allowed: []string{"linux"}, want: false},
		{name: "oversized_fails_closed", reported: strings.Repeat("a", MaxBrokerHostOSLen+1), allowed: []string{strings.Repeat("a", MaxBrokerHostOSLen)}, want: false},
		{name: "no_allowed_fails_closed", reported: "linux", allowed: nil, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BrokerHostOSCompatible(tc.reported, tc.allowed...); got != tc.want {
				t.Errorf("BrokerHostOSCompatible(%q, %v) = %v, want %v", tc.reported, tc.allowed, got, tc.want)
			}
		})
	}
}
