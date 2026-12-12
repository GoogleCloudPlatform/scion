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

func TestParseSubstrateTagRef(t *testing.T) {
	tests := []struct {
		name            string
		raw             string
		defaultAtespace string
		wantAtespace    string
		wantTag         string
		wantErr         bool
	}{
		{
			name:            "bare tag uses default atespace",
			raw:             "warm-main",
			defaultAtespace: "proj-abc",
			wantAtespace:    "proj-abc",
			wantTag:         "warm-main",
		},
		{
			name:            "single char tag",
			raw:             "a",
			defaultAtespace: "proj-abc",
			wantAtespace:    "proj-abc",
			wantTag:         "a",
		},
		{
			name:            "cross atespace tag",
			raw:             "shared-pool/warm-main-v2",
			defaultAtespace: "proj-abc",
			wantAtespace:    "shared-pool",
			wantTag:         "warm-main-v2",
		},
		{
			name:            "max length 63",
			raw:             strings.Repeat("a", 63),
			defaultAtespace: "proj-abc",
			wantAtespace:    "proj-abc",
			wantTag:         strings.Repeat("a", 63),
		},
		{
			name:            "over max length 64",
			raw:             strings.Repeat("a", 64),
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "empty",
			raw:             "",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "leading whitespace",
			raw:             " warm-main",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "uppercase rejected",
			raw:             "Warm-Main",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "leading hyphen rejected",
			raw:             "-warm",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "multiple slashes rejected",
			raw:             "a/b/c",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "path traversal rejected",
			raw:             "../escape",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "empty atespace prefix rejected",
			raw:             "/warm-main",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "empty tag suffix rejected",
			raw:             "shared-pool/",
			defaultAtespace: "proj-abc",
			wantErr:         true,
		},
		{
			name:            "bare tag with empty default atespace",
			raw:             "warm-main",
			defaultAtespace: "",
			wantErr:         true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			atespace, tag, err := ParseSubstrateTagRef(tc.raw, tc.defaultAtespace)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseSubstrateTagRef(%q, %q) = (%q, %q, nil), want error", tc.raw, tc.defaultAtespace, atespace, tag)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSubstrateTagRef(%q, %q) unexpected error: %v", tc.raw, tc.defaultAtespace, err)
			}
			if atespace != tc.wantAtespace || tag != tc.wantTag {
				t.Fatalf("ParseSubstrateTagRef(%q, %q) = (%q, %q), want (%q, %q)", tc.raw, tc.defaultAtespace, atespace, tag, tc.wantAtespace, tc.wantTag)
			}
		})
	}
}
