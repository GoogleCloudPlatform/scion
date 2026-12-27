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

package artifacts

import (
	"strings"
	"testing"
)

func TestDecodeFindAppRequest(t *testing.T) {
	validUUID := "11111111-2222-4333-8444-555555555555"

	validCases := []struct {
		name string
		raw  string
		want FindAppRequest
	}{
		{
			name: "query_only_trimmed",
			raw:  `{"query":"  Todo  "}`,
			want: FindAppRequest{Query: "Todo"},
		},
		{
			name: "publisher_only",
			raw:  `{"publisher":"operations-lead"}`,
			want: FindAppRequest{Publisher: "operations-lead"},
		},
		{
			name: "project_id_only",
			raw:  `{"project_id":"` + validUUID + `"}`,
			want: FindAppRequest{ProjectID: validUUID},
		},
		{
			name: "combined_filters_with_latest",
			raw:  `{"query":"dashboard","publisher":"operations-lead","project_id":"` + validUUID + `","latest":true}`,
			want: FindAppRequest{Query: "dashboard", Publisher: "operations-lead", ProjectID: validUUID, Latest: true},
		},
		{
			name: "browse_only",
			raw:  `{"browse":true}`,
			want: FindAppRequest{Browse: true},
		},
		{
			name: "browse_with_project_id",
			raw:  `{"browse":true,"project_id":"` + validUUID + `"}`,
			want: FindAppRequest{Browse: true, ProjectID: validUUID},
		},
		{
			name: "literal_filter_like_punctuation",
			raw:  `{"query":"owner:alice % * (a+b)"}`,
			want: FindAppRequest{Query: "owner:alice % * (a+b)"},
		},
		{
			name: "max_128_unicode_runes",
			raw:  `{"query":"` + strings.Repeat("é", 128) + `"}`,
			want: FindAppRequest{Query: strings.Repeat("é", 128)},
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := DecodeFindAppRequest([]byte(tc.raw))
			if err != nil {
				t.Fatalf("DecodeFindAppRequest(%s) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("DecodeFindAppRequest(%s) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty_body", ``},
		{"empty_object", `{}`},
		{"latest_without_filter", `{"latest":true}`},
		{"browse_false_without_filter", `{"browse":false}`},
		{"browse_with_query", `{"browse":true,"query":"todo"}`},
		{"browse_with_publisher", `{"browse":true,"publisher":"ops"}`},
		{"browse_with_latest_true", `{"browse":true,"latest":true}`},
		{"browse_with_latest_false", `{"browse":true,"latest":false}`},
		{"unknown_key", `{"query":"todo","extra":1}`},
		{"duplicate_key", `{"query":"todo","query":"other"}`},
		{"null_query", `{"query":null,"publisher":"ops"}`},
		{"null_latest", `{"query":"todo","latest":null}`},
		{"null_browse", `{"query":"todo","browse":null}`},
		{"non_string_query", `{"query":123}`},
		{"non_bool_latest", `{"query":"todo","latest":"true"}`},
		{"empty_query", `{"query":""}`},
		{"blank_query", `{"query":"   "}`},
		{"blank_publisher", `{"publisher":"   "}`},
		{"control_char_newline", "{\"query\":\"todo\\nline\"}"},
		{"control_char_nul", "{\"publisher\":\"ops\\u0000lead\"}"},
		{"control_char_tab", "{\"query\":\"to\\tdo\"}"},
		{"overlong_query_129_runes", `{"query":"` + strings.Repeat("a", 129) + `"}`},
		{"overlong_publisher_129_runes", `{"publisher":"` + strings.Repeat("b", 129) + `"}`},
		{"no_searchable_chars_dashes", `{"query":"---"}`},
		{"no_searchable_chars_punct", `{"query":"!!! _ - ..."}`},
		{"non_canonical_uppercase_uuid", `{"project_id":"11111111-2222-4333-8444-55555555555A"}`},
		{"invalid_uuid", `{"project_id":"not-a-uuid"}`},
		{"array_body", `[]`},
		{"trailing_json", `{"query":"todo"}{}`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if got, err := DecodeFindAppRequest([]byte(tc.raw)); err == nil {
				t.Fatalf("DecodeFindAppRequest(%s) = %+v, want error", tc.raw, got)
			}
		})
	}
}

func TestFindAppNormalizeAndMatch(t *testing.T) {
	col, cmp := normalizeSearchText("Todo")
	if !matchesQueryText("Interactive To-Do List", "", col, cmp) {
		t.Fatal("expected Todo to match Interactive To-Do List")
	}

	// Combining mark vs precomposed NFKC + case folding.
	colU, cmpU := normalizeSearchText("Cafe\u0301")
	if !matchesQueryText("CAFÉ Menu", "", colU, cmpU) {
		t.Fatal("expected Cafe\\u0301 to match CAFÉ Menu")
	}

	// Punctuation treated literally, not as filter syntax or SQL LIKE wildcard.
	colP, cmpP := normalizeSearchText("owner:alice")
	if matchesQueryText("Alice Dashboard", "", colP, cmpP) {
		t.Fatal("owner:alice must not act as a filter or match unrelated title")
	}
	if !matchesQueryText("Debug owner:alice", "", colP, cmpP) {
		t.Fatal("owner:alice should match literal containment")
	}

	// Exact publisher match only, never substring.
	info := AppPublisherInfo{Name: "Operations Lead", Slug: "operations-lead"}
	if !matchesPublisherInfo(info, normalizePublisherLabel("OPERATIONS LEAD")) {
		t.Fatal("expected exact case-folded name match")
	}
	if !matchesPublisherInfo(info, normalizePublisherLabel("Operations-Lead")) {
		t.Fatal("expected exact case-folded slug match")
	}
	if matchesPublisherInfo(info, normalizePublisherLabel("operations")) {
		t.Fatal("substring of publisher name/slug must not match")
	}
}
