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

package github

import (
	"errors"
	"strings"
	"testing"
)

func TestNeedsPullRequestEnrichment(t *testing.T) {
	cases := []struct {
		name       string
		sourceKind string
		attrs      map[string]string
		want       bool
	}{
		{
			name:       "github issue_comment on PR without enriched",
			sourceKind: SourceKind,
			attrs:      map[string]string{"event": EventIssueComment, "is_pull_request": "true"},
			want:       true,
		},
		{
			name:       "already enriched true",
			sourceKind: SourceKind,
			attrs:      map[string]string{"event": EventIssueComment, "is_pull_request": "true", AttrEnriched: EnrichedTrue},
			want:       false,
		},
		{
			name:       "already enriched failed",
			sourceKind: SourceKind,
			attrs:      map[string]string{"event": EventIssueComment, "is_pull_request": "true", AttrEnriched: EnrichedFailed},
			want:       false,
		},
		{
			name:       "issue_comment on plain issue",
			sourceKind: SourceKind,
			attrs:      map[string]string{"event": EventIssueComment, "is_pull_request": "false"},
			want:       false,
		},
		{
			name:       "pull_request_review needs no enrichment",
			sourceKind: SourceKind,
			attrs:      map[string]string{"event": EventPullRequestReview, "is_pull_request": "true"},
			want:       false,
		},
		{
			name:       "non-github source",
			sourceKind: "webhook",
			attrs:      map[string]string{"event": EventIssueComment, "is_pull_request": "true"},
			want:       false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsPullRequestEnrichment(tc.sourceKind, tc.attrs); got != tc.want {
				t.Errorf("NeedsPullRequestEnrichment = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestApplyPullRequestEnrichment_SameRepoAndFork(t *testing.T) {
	baseAttrs := map[string]string{
		"provider":        "github",
		"repo":            "octo-org/octo-repo",
		"event":           "issue_comment",
		"action":          "created",
		"is_pull_request": "true",
		"number":          "42",
		"body":            "@octo-app /review",
	}
	baseLists := map[string][]string{
		"labels":    {"old-label"},
		"assignees": {"alice"},
	}

	t.Run("same repo PR", func(t *testing.T) {
		prJSON := []byte(`{
			"number": 42,
			"state": "open",
			"draft": false,
			"merged": false,
			"mergeable_state": "clean",
			"base": {"ref": "main", "sha": "base111"},
			"head": {"ref": "feat/enrich", "sha": "head222", "repo": {"full_name": "Octo-Org/octo-repo"}},
			"labels": [{"name": "needs-review"}, {"name": "area:triggers"}],
			"requested_reviewers": [{"login": "bob"}],
			"requested_teams": [{"slug": "core-reviewers"}]
		}`)
		attrs, lists, err := ApplyPullRequestEnrichment(baseAttrs, baseLists, prJSON)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		// Must not mutate input maps.
		if _, leaked := baseAttrs[AttrEnriched]; leaked {
			t.Fatal("input attrs was mutated")
		}
		wantAttrs := map[string]string{
			"base_ref":        "main",
			"base_sha":        "base111",
			"head_ref":        "feat/enrich",
			"head_sha":        "head222",
			"head_repo":       "Octo-Org/octo-repo",
			"is_fork":         "false",
			"draft":           "false",
			"merged":          "false",
			"state":           "open",
			"mergeable_state": "clean",
			AttrEnriched:      EnrichedTrue,
		}
		for k, want := range wantAttrs {
			if got := attrs[k]; got != want {
				t.Errorf("attrs[%q] = %q, want %q", k, got, want)
			}
		}
		if len(lists["labels"]) != 2 || lists["labels"][0] != "needs-review" {
			t.Errorf("labels = %v", lists["labels"])
		}
		if len(lists["requested_reviewers"]) != 1 || lists["requested_reviewers"][0] != "bob" {
			t.Errorf("requested_reviewers = %v", lists["requested_reviewers"])
		}
		if len(lists["requested_teams"]) != 1 || lists["requested_teams"][0] != "core-reviewers" {
			t.Errorf("requested_teams = %v", lists["requested_teams"])
		}
		if len(lists["assignees"]) != 1 || lists["assignees"][0] != "alice" {
			t.Errorf("assignees should be preserved, got %v", lists["assignees"])
		}
		// 10 fetched attribute keys + 3 overwritten/fetched list keys (labels, requested_reviewers, requested_teams).
		if len(lists[ListEnriched]) != 13 {
			t.Errorf("lists.enriched = %v, want 13 fetched keys", lists[ListEnriched])
		}
		enrichedSet := make(map[string]bool, len(lists[ListEnriched]))
		for _, k := range lists[ListEnriched] {
			enrichedSet[k] = true
		}
		for _, wantKey := range []string{"labels", "requested_reviewers", "requested_teams", "is_fork", "head_ref"} {
			if !enrichedSet[wantKey] {
				t.Errorf("lists.enriched missing %q: %v", wantKey, lists[ListEnriched])
			}
		}
		if enrichedSet["assignees"] {
			t.Errorf("lists.enriched must not claim untouched signed key assignees: %v", lists[ListEnriched])
		}
	})

	t.Run("fork PR and deleted fork repo", func(t *testing.T) {
		forkJSON := []byte(`{
			"state": "open",
			"draft": true,
			"merged": false,
			"base": {"ref": "main", "sha": "base111"},
			"head": {"ref": "patch-1", "sha": "head333", "repo": null}
		}`)
		attrs, lists, err := ApplyPullRequestEnrichment(baseAttrs, baseLists, forkJSON)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		if attrs["is_fork"] != "true" || attrs["head_repo"] != "" || attrs["draft"] != "true" || attrs[AttrEnriched] != EnrichedTrue {
			t.Errorf("unexpected fork attrs: %+v", attrs)
		}
		// 9 fetched attribute keys (no mergeable_state) + 2 list keys (labels, requested_reviewers; no requested_teams).
		if len(lists[ListEnriched]) != 11 {
			t.Errorf("lists.enriched = %v, want 11 keys", lists[ListEnriched])
		}
	})
}

func TestApplyPullRequestEnrichment_Ceilings(t *testing.T) {
	prJSON := []byte(`{
		"state": "open",
		"draft": false,
		"merged": false,
		"base": {"ref": "main", "sha": "0123456789abcdef0123456789abcdef01234567"},
		"head": {"ref": "feature/very-important", "sha": "fedcba9876543210fedcba9876543210fedcba98", "repo": {"full_name": "octo-org/octo-repo"}}
	}`)

	t.Run("shortens body first and preserves all enriched keys within 8 KiB", func(t *testing.T) {
		nearCeiling := map[string]string{
			"provider":        "github",
			"repo":            "octo-org/octo-repo",
			"event":           "issue_comment",
			"action":          "created",
			"is_pull_request": "true",
			"number":          "42",
			"body":            strings.Repeat("x", DefaultMaxAttributesBytes-200),
		}
		attrs, _, err := ApplyPullRequestEnrichment(nearCeiling, nil, prJSON)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		encoded, err := encodeCompactJSON(attrs)
		if err != nil {
			t.Fatalf("encodeCompactJSON: %v", err)
		}
		if len(encoded) > DefaultMaxAttributesBytes {
			t.Errorf("encoded attrs len = %d > %d", len(encoded), DefaultMaxAttributesBytes)
		}
		if len(attrs["body"]) >= len(nearCeiling["body"]) {
			t.Errorf("expected body to be shortened: before=%d after=%d", len(nearCeiling["body"]), len(attrs["body"]))
		}
		for _, k := range []string{"base_ref", "base_sha", "head_ref", "head_sha", "head_repo", "is_fork", "draft", "merged", "state", AttrEnriched} {
			if attrs[k] == "" {
				t.Errorf("enriched key %q was dropped or empty", k)
			}
		}
	})

	t.Run("protected keys alone exceeding 8 KiB returns ErrAttributesCeilingExceeded", func(t *testing.T) {
		unshrinkable := map[string]string{
			"provider":        "github",
			"repo":            "octo-org/octo-repo",
			"event":           "issue_comment",
			"is_pull_request": "true",
			"html_url":        "https://github.com/" + strings.Repeat("a", DefaultMaxAttributesBytes),
		}
		_, _, err := ApplyPullRequestEnrichment(unshrinkable, nil, prJSON)
		if !errors.Is(err, ErrAttributesCeilingExceeded) {
			t.Fatalf("err = %v, want ErrAttributesCeilingExceeded", err)
		}
		_, _, failErr := ApplyPullRequestEnrichmentFailure(unshrinkable, nil)
		if !errors.Is(failErr, ErrAttributesCeilingExceeded) {
			t.Fatalf("failure err = %v, want ErrAttributesCeilingExceeded", failErr)
		}
	})

	t.Run("lists ceiling truncates labels while preserving lists.enriched", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"state":"open","draft":false,"merged":false,"base":{"ref":"main","sha":"aaa"},"head":{"ref":"f","sha":"bbb","repo":{"full_name":"octo-org/octo-repo"}},"labels":[`)
		for i := 0; i < 400; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"name":"label-` + strings.Repeat("z", 30) + `"}`)
		}
		b.WriteString(`]}`)

		attrs, lists, err := ApplyPullRequestEnrichment(map[string]string{
			"repo":            "octo-org/octo-repo",
			"event":           "issue_comment",
			"is_pull_request": "true",
		}, nil, []byte(b.String()))
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		if attrs["lists_truncated"] != "true" {
			t.Errorf("expected lists_truncated=true, got %q", attrs["lists_truncated"])
		}
		if len(lists[ListEnriched]) != 11 {
			t.Errorf("lists.enriched was truncated: %v", lists[ListEnriched])
		}
		encodedLists, err := encodeCompactJSON(lists)
		if err != nil {
			t.Fatalf("encodeCompactJSON: %v", err)
		}
		if len(encodedLists) > DefaultMaxListsBytes {
			t.Errorf("encoded lists len = %d > %d", len(encodedLists), DefaultMaxListsBytes)
		}
	})
}

func TestApplyPullRequestEnrichment_RefEscaping(t *testing.T) {
	baseAttrs := map[string]string{
		"provider":        "github",
		"repo":            "octo-org/octo-repo",
		"event":           "issue_comment",
		"action":          "created",
		"is_pull_request": "true",
		"number":          "42",
	}

	t.Run("escapes_non_printable_unicode_and_backslashes_per_field", func(t *testing.T) {
		prJSON := []byte(`{
			"state": "open",
			"draft": false,
			"merged": false,
			"base": {"ref": "release/v1\u202e", "sha": "base111"},
			"head": {"ref": "feat/a\\b\u200b", "sha": "head222", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		attrs, lists, err := ApplyPullRequestEnrichment(baseAttrs, nil, prJSON)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		if got, want := attrs["base_ref"], `release/v1\u{202e}`; got != want {
			t.Errorf("base_ref = %q, want %q", got, want)
		}
		if attrs["base_ref_escaped"] != "true" {
			t.Errorf("base_ref_escaped = %q, want true", attrs["base_ref_escaped"])
		}
		if got, want := attrs["head_ref"], `feat/a\\b\u{200b}`; got != want {
			t.Errorf("head_ref = %q, want %q", got, want)
		}
		if attrs["head_ref_escaped"] != "true" {
			t.Errorf("head_ref_escaped = %q, want true", attrs["head_ref_escaped"])
		}
		enrichedSet := make(map[string]bool, len(lists[ListEnriched]))
		for _, k := range lists[ListEnriched] {
			enrichedSet[k] = true
		}
		for _, wantKey := range []string{"base_ref_escaped", "head_ref_escaped"} {
			if !enrichedSet[wantKey] {
				t.Errorf("lists.enriched missing %q: %v", wantKey, lists[ListEnriched])
			}
		}
	})

	t.Run("injectivity_distinct_refs_never_collide", func(t *testing.T) {
		prZWSP := []byte(`{
			"state": "open", "draft": false, "merged": false,
			"base": {"ref": "main", "sha": "b1"},
			"head": {"ref": "main\u200b", "sha": "h1", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		prLiteral := []byte(`{
			"state": "open", "draft": false, "merged": false,
			"base": {"ref": "main", "sha": "b1"},
			"head": {"ref": "main\\u{200b}", "sha": "h1", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		attrsZWSP, _, err := ApplyPullRequestEnrichment(baseAttrs, nil, prZWSP)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment(zwsp): %v", err)
		}
		attrsLit, _, err := ApplyPullRequestEnrichment(baseAttrs, nil, prLiteral)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment(literal): %v", err)
		}
		if attrsZWSP["head_ref"] == attrsLit["head_ref"] {
			t.Fatalf("head_ref collision: both mapped to %q", attrsZWSP["head_ref"])
		}
		if attrsZWSP["head_ref"] != `main\u{200b}` || attrsLit["head_ref"] != `main\\u{200b}` {
			t.Errorf("unexpected escaped values: zwsp=%q literal=%q", attrsZWSP["head_ref"], attrsLit["head_ref"])
		}
		if _, has := attrsZWSP["base_ref_escaped"]; has {
			t.Errorf("printable base_ref must not set base_ref_escaped")
		}
	})

	t.Run("printable_refs_with_slashes_and_special_chars_unchanged", func(t *testing.T) {
		prJSON := []byte(`{
			"state": "open", "draft": false, "merged": false,
			"base": {"ref": "release/v1.2+rc-1_final", "sha": "b1"},
			"head": {"ref": "users/alice/café-🚀", "sha": "h1", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		attrs, _, err := ApplyPullRequestEnrichment(baseAttrs, nil, prJSON)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment: %v", err)
		}
		if attrs["base_ref"] != "release/v1.2+rc-1_final" {
			t.Errorf("base_ref = %q", attrs["base_ref"])
		}
		if attrs["head_ref"] != "users/alice/café-🚀" {
			t.Errorf("head_ref = %q", attrs["head_ref"])
		}
		if _, has := attrs["base_ref_escaped"]; has {
			t.Errorf("unexpected base_ref_escaped")
		}
		if _, has := attrs["head_ref_escaped"]; has {
			t.Errorf("unexpected head_ref_escaped")
		}
	})

	t.Run("escaped_ref_growth_exceeding_ceiling_returns_ceiling_error", func(t *testing.T) {
		zwsp900 := "feat/" + strings.Repeat(`\u200b`, 900)
		prOverflow := []byte(`{
			"state": "open", "draft": false, "merged": false,
			"base": {"ref": "main", "sha": "b1"},
			"head": {"ref": "` + zwsp900 + `", "sha": "h1", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		_, _, err := ApplyPullRequestEnrichment(baseAttrs, nil, prOverflow)
		if !errors.Is(err, ErrAttributesCeilingExceeded) {
			t.Fatalf("err = %v, want ErrAttributesCeilingExceeded", err)
		}

		printable4500 := "feat/" + strings.Repeat("a", 4500)
		prPrintable := []byte(`{
			"state": "open", "draft": false, "merged": false,
			"base": {"ref": "main", "sha": "b1"},
			"head": {"ref": "` + printable4500 + `", "sha": "h1", "repo": {"full_name": "octo-org/octo-repo"}}
		}`)
		attrs, _, err := ApplyPullRequestEnrichment(baseAttrs, nil, prPrintable)
		if err != nil {
			t.Fatalf("ApplyPullRequestEnrichment(4.5 KiB printable): %v", err)
		}
		if attrs["head_ref"] != printable4500 {
			t.Errorf("head_ref len = %d, want %d", len(attrs["head_ref"]), len(printable4500))
		}
		if _, has := attrs["head_ref_escaped"]; has {
			t.Errorf("unexpected head_ref_escaped for printable ref")
		}
	})
}
