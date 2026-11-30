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

package source_test

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func TestIsValidHMACSHA256HexFormat(t *testing.T) {
	validHex := strings.Repeat("0123456789abcdef", 4)
	upperHex := strings.ToUpper(validHex)

	cases := []struct {
		name   string
		sig    string
		prefix string
		want   bool
	}{
		{"valid sha256", "sha256=" + validHex, "sha256=", true},
		{"valid empty prefix", validHex, "", true},
		{"valid custom prefix", "v1=" + validHex, "v1=", true},
		{"uppercase hex rejected", "sha256=" + upperHex, "sha256=", false},
		{"wrong prefix rejected", "sha1=" + validHex, "sha256=", false},
		{"missing prefix rejected", validHex, "sha256=", false},
		{"too short", "sha256=" + validHex[:63], "sha256=", false},
		{"too long", "sha256=" + validHex + "0", "sha256=", false},
		{"non hex char", "sha256=" + validHex[:63] + "g", "sha256=", false},
		{"leading space", " sha256=" + validHex, "sha256=", false},
		{"empty signature", "", "sha256=", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := source.IsValidHMACSHA256HexFormat(tc.sig, tc.prefix); got != tc.want {
				t.Errorf("IsValidHMACSHA256HexFormat(%q, %q) = %v, want %v", tc.sig, tc.prefix, got, tc.want)
			}
		})
	}
}
