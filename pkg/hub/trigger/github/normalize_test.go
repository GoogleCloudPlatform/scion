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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalize_UnsupportedFamiliesNotHandled(t *testing.T) {
	for _, fam := range []string{
		"ping",
		"installation",
		"installation_repositories",
		"check_run",
		"workflow_run",
		"",
		"PULL_REQUEST",
	} {
		t.Run(fam, func(t *testing.T) {
			res, err := Normalize(fam, "deliv-1", []byte(`not-even-json`), Options{AppSlug: "scion"})
			require.NoError(t, err)
			assert.False(t, res.Handled)
		})
	}
}

func TestNormalize_UnlistedActionOnKnownFamily(t *testing.T) {
	payload := []byte(`{
		"action": "locked",
		"number": 42,
		"installation": {"id": 9901},
		"repository": {
			"id": 1001,
			"name": "octo-repo",
			"full_name": "octo-org/octo-repo",
			"private": true,
			"default_branch": "main",
			"html_url": "https://github.com/octo-org/octo-repo",
			"owner": {"login": "octo-org", "id": 500, "type": "Organization"}
		},
		"sender": {"login": "maintainer", "id": 700, "type": "User"},
		"pull_request": {
			"number": 42,
			"state": "open",
			"title": "Add widget",
			"body": "Full PR description stays in payload only",
			"html_url": "https://github.com/octo-org/octo-repo/pull/42",
			"author_association": "MEMBER",
			"draft": false,
			"merged": false,
			"created_at": "2026-05-01T10:00:00Z",
			"updated_at": "2026-05-01T11:30:00Z",
			"user": {"login": "pr-author", "id": 701, "type": "User"},
			"base": {
				"ref": "main",
				"sha": "1111111111111111111111111111111111111111",
				"repo": {"id": 1001, "full_name": "octo-org/octo-repo", "name": "octo-repo", "private": true}
			},
			"head": {
				"ref": "feat/widget",
				"sha": "2222222222222222222222222222222222222222",
				"repo": {"id": 1001, "full_name": "octo-org/octo-repo", "name": "octo-repo", "private": true}
			},
			"labels": [{"name": "area:widgets"}],
			"assignees": [],
			"requested_reviewers": [],
			"requested_teams": []
		}
	}`)

	res, err := Normalize(EventPullRequest, "deliv-locked-1", payload, Options{
		AppSlug:    "scion",
		ReceivedAt: time.Date(2026, 5, 1, 11, 31, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.True(t, res.Handled)
	assert.Equal(t, SourceKind, res.SourceKind)
	assert.Equal(t, "9901", res.SourceID)
	assert.Equal(t, "github.pull_request.locked", res.Type)
	assert.Equal(t, "github:octo-org/octo-repo#42", res.Subject)
	assert.Equal(t, time.Date(2026, 5, 1, 11, 30, 0, 0, time.UTC), res.OccurredAt)
	assert.Equal(t, "locked", res.Attributes["action"])
	assert.Equal(t, "feat/widget", res.Attributes["head_ref"])
	assert.Equal(t, "false", res.Attributes["is_fork"])
	_, hasBody := res.Attributes["body"]
	assert.False(t, hasBody, "body must be absent on pull_request actions other than opened/edited")
	_, hasBranch := res.Attributes["branch"]
	assert.False(t, hasBranch, "branch attribute must never exist")
	_, hasListsTrunc := res.Attributes["lists_truncated"]
	assert.False(t, hasListsTrunc, "lists_truncated must be absent when lists fit within 8 KiB")
	assert.Equal(t, []string{"area:widgets"}, res.Lists["labels"])
}

func TestNormalize_PullRequestForkAndDeletedFork(t *testing.T) {
	buildPR := func(headRepoJSON string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": "opened",
			"number": 17,
			"installation": {"id": 4455},
			"repository": {
				"id": 100,
				"name": "Octo-Repo",
				"full_name": "Octo-Org/Octo-Repo",
				"private": false,
				"default_branch": "main",
				"html_url": "https://github.com/Octo-Org/Octo-Repo",
				"owner": {"login": "Octo-Org", "id": 10, "type": "Organization"}
			},
			"sender": {"login": "ext-dev", "id": 20, "type": "User"},
			"pull_request": {
				"number": 17,
				"state": "open",
				"title": "External contribution",
				"body": "Fixes edge case",
				"html_url": "https://github.com/Octo-Org/Octo-Repo/pull/17",
				"author_association": "FIRST_TIME_CONTRIBUTOR",
				"draft": false,
				"merged": false,
				"mergeable_state": "clean",
				"changed_files": 2,
				"additions": 14,
				"deletions": 3,
				"commits": 1,
				"created_at": "2026-05-01T12:00:00Z",
				"updated_at": "2026-05-01T12:00:00Z",
				"user": {"login": "ext-dev", "id": 20, "type": "User"},
				"base": {
					"ref": "main",
					"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"repo": {"id": 100, "full_name": "Octo-Org/Octo-Repo", "name": "Octo-Repo", "private": false}
				},
				"head": {
					"ref": "fix-edge-case",
					"sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					"repo": %s
				},
				"labels": [],
				"assignees": [],
				"requested_reviewers": [],
				"requested_teams": []
			}
		}`, headRepoJSON))
	}

	t.Run("same repo case-insensitive", func(t *testing.T) {
		res, err := Normalize(EventPullRequest, "d-same", buildPR(`{"id": 100, "full_name": "octo-org/octo-repo", "name": "octo-repo", "private": false}`), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "false", res.Attributes["is_fork"])
		assert.Equal(t, "octo-org/octo-repo", res.Attributes["head_repo"])
		assert.Equal(t, "fix-edge-case", res.Attributes["head_ref"])
		assert.Equal(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", res.Attributes["head_sha"])
		_, hasBranch := res.Attributes["branch"]
		assert.False(t, hasBranch)
	})

	t.Run("live fork repo", func(t *testing.T) {
		res, err := Normalize(EventPullRequest, "d-fork", buildPR(`{"id": 999, "full_name": "ext-dev/Octo-Repo", "name": "Octo-Repo", "private": false}`), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "true", res.Attributes["is_fork"])
		assert.Equal(t, "ext-dev/Octo-Repo", res.Attributes["head_repo"])
		assert.Equal(t, "fix-edge-case", res.Attributes["head_ref"])
		assert.Equal(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", res.Attributes["head_sha"])
		_, hasBranch := res.Attributes["branch"]
		assert.False(t, hasBranch)
	})

	t.Run("deleted fork head.repo null", func(t *testing.T) {
		res, err := Normalize(EventPullRequest, "d-delfork", buildPR(`null`), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "true", res.Attributes["is_fork"])
		headRepo, exists := res.Attributes["head_repo"]
		assert.True(t, exists, "head_repo must be present with empty value when fork was deleted")
		assert.Equal(t, "", headRepo)
		assert.Equal(t, "fix-edge-case", res.Attributes["head_ref"])
		_, hasBranch := res.Attributes["branch"]
		assert.False(t, hasBranch)
	})
}

func TestNormalize_IssueCommentOnIssueVsPullRequest(t *testing.T) {
	buildComment := func(prField string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": "created",
			"installation": {"id": 77},
			"repository": {
				"id": 200,
				"name": "scion",
				"full_name": "acme/scion",
				"private": false,
				"default_branch": "main",
				"html_url": "https://github.com/acme/scion",
				"owner": {"login": "acme", "id": 1, "type": "Organization"}
			},
			"sender": {"login": "reviewer-alice", "id": 302, "type": "User"},
			"issue": {
				"number": 88,
				"state": "open",
				"title": "Support GitHub triggers",
				"body": "Original issue body",
				"html_url": "https://github.com/acme/scion/issues/88",
				"author_association": "OWNER",
				"created_at": "2026-05-01T09:00:00Z",
				"updated_at": "2026-05-01T10:00:00Z",
				"user": {"login": "issue-bob", "id": 301, "type": "User"},
				"labels": [{"name": "enhancement"}],
				"assignees": [{"login": "issue-bob"}]%s
			},
			"comment": {
				"id": 555001,
				"body": "Thanks! @scion /review focus on edge cases",
				"html_url": "https://github.com/acme/scion/issues/88#issuecomment-555001",
				"author_association": "COLLABORATOR",
				"created_at": "2026-05-01T10:05:00Z",
				"updated_at": "2026-05-01T10:05:00Z",
				"user": {"login": "reviewer-alice", "id": 302, "type": "User"}
			}
		}`, prField))
	}

	t.Run("plain issue comment", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-ic-issue", buildComment(""), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.Equal(t, "false", res.Attributes["is_pull_request"])
		assert.Equal(t, "COLLABORATOR", res.Attributes["author_association"], "must reflect commenter's association, not issue author's")
		assert.Equal(t, "issue-bob", res.Attributes["author"])
		assert.Equal(t, "reviewer-alice", res.Attributes["sender"])
		assert.Equal(t, "555001", res.Attributes["comment_id"])
		assert.Equal(t, "https://github.com/acme/scion/issues/88#issuecomment-555001", res.Attributes["comment_url"])
		assert.Equal(t, "https://github.com/acme/scion/issues/88#issuecomment-555001", res.Attributes["html_url"])
		assert.Equal(t, "https://github.com/acme/scion/issues/88", res.Attributes["issue_url"])
		_, hasPRURL := res.Attributes["pull_request_url"]
		assert.False(t, hasPRURL)
		assert.Equal(t, "review", res.Attributes["command"])
		assert.Equal(t, "focus on edge cases", res.Attributes["command_args"])
		assert.Equal(t, []string{"enhancement"}, res.Lists["labels"])
		assert.Equal(t, []string{"issue-bob"}, res.Lists["assignees"])
	})

	t.Run("PR conversation comment", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-ic-pr", buildComment(`,"pull_request": {"html_url": "https://github.com/acme/scion/pull/88"}`), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "true", res.Attributes["is_pull_request"])
		assert.Equal(t, "https://github.com/acme/scion/pull/88", res.Attributes["pull_request_url"])
		_, hasHeadRef := res.Attributes["head_ref"]
		assert.False(t, hasHeadRef, "PR branch facts on issue_comment arrive later via §5.5 enrichment")
		_, hasEnriched := res.Attributes[AttrEnriched]
		assert.False(t, hasEnriched)
	})
}

func TestNormalize_BodyAttributeActionRules(t *testing.T) {
	prPayload := func(action string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": %q,
			"number": 5,
			"installation": {"id": 12},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "User"}},
			"sender": {"login": "u", "id": 2, "type": "User"},
			"pull_request": {
				"number": 5, "state": "open", "title": "T", "body": "PR description",
				"html_url": "https://github.com/o/r/pull/5", "author_association": "OWNER",
				"draft": false, "merged": false,
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
				"user": {"login": "u", "id": 2, "type": "User"},
				"base": {"ref": "main", "sha": "1111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": {"ref": "dev", "sha": "2222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
			}
		}`, action))
	}

	for _, action := range []string{"opened", "edited"} {
		res, err := Normalize(EventPullRequest, "d-"+action, prPayload(action), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "PR description", res.Attributes["body"], "action %s should include body", action)
	}
	for _, action := range []string{"synchronize", "closed", "reopened", "labeled", "ready_for_review"} {
		res, err := Normalize(EventPullRequest, "d-"+action, prPayload(action), Options{AppSlug: "scion"})
		require.NoError(t, err)
		_, ok := res.Attributes["body"]
		assert.False(t, ok, "action %s must omit attributes.body", action)
		assert.Contains(t, string(res.Payload), "PR description", "projected payload still keeps body")
	}

	issuePayload := func(action string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": %q,
			"installation": {"id": 12},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "User"}},
			"sender": {"login": "u", "id": 2, "type": "User"},
			"issue": {
				"number": 9, "state": "open", "title": "Issue T", "body": "Issue description",
				"html_url": "https://github.com/o/r/issues/9", "author_association": "MEMBER",
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
				"user": {"login": "u", "id": 2, "type": "User"}
			}
		}`, action))
	}

	for _, action := range []string{"opened", "edited"} {
		res, err := Normalize(EventIssues, "di-"+action, issuePayload(action), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "Issue description", res.Attributes["body"])
	}
	for _, action := range []string{"closed", "reopened", "labeled", "assigned"} {
		res, err := Normalize(EventIssues, "di-"+action, issuePayload(action), Options{AppSlug: "scion"})
		require.NoError(t, err)
		_, ok := res.Attributes["body"]
		assert.False(t, ok, "issues.%s must omit attributes.body", action)
	}
}

func TestNormalize_CommandDetectionBotEditedAndSlugUnavailable(t *testing.T) {
	commentPayload := func(action, senderLogin, senderType, body string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": %q,
			"installation": {"id": 55},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "Organization"}},
			"sender": {"login": %q, "id": 99, "type": %q},
			"issue": {
				"number": 3, "state": "open", "title": "T", "body": "B",
				"html_url": "https://github.com/o/r/issues/3", "author_association": "OWNER",
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
				"user": {"login": "o", "id": 1, "type": "User"}
			},
			"comment": {
				"id": 900, "body": %q,
				"html_url": "https://github.com/o/r/issues/3#issuecomment-900",
				"author_association": "CONTRIBUTOR",
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:10:00Z",
				"user": {"login": %q, "id": 99, "type": %q}
			}
		}`, action, senderLogin, senderType, body, senderLogin, senderType))
	}

	t.Run("edited skips command and mention detection", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-edit", commentPayload("edited", "alice", "User", "@scion /review now"), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "@scion /review now", res.Attributes["body"], "edited comment still populates body")
		_, hasMention := res.Attributes["mention"]
		_, hasCmd := res.Attributes["command"]
		_, hasUnavailable := res.Attributes["mention_detection"]
		assert.False(t, hasMention)
		assert.False(t, hasCmd)
		assert.False(t, hasUnavailable)
	})

	t.Run("slug unavailable sets mention_detection=unavailable on creation action only", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-noslug", commentPayload("created", "alice", "User", "@scion /review"), Options{})
		require.NoError(t, err)
		assert.Equal(t, "unavailable", res.Attributes["mention_detection"])
		_, hasCmd := res.Attributes["command"]
		assert.False(t, hasCmd)

		resEdit, err := Normalize(EventIssueComment, "d-noslug-edit", commentPayload("edited", "alice", "User", "@scion /review"), Options{})
		require.NoError(t, err)
		_, hasUnavailable := resEdit.Attributes["mention_detection"]
		assert.False(t, hasUnavailable)
	})

	t.Run("non-self Bot sender parses commands on creation action", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-bot", commentPayload("created", "helper-ci[bot]", "Bot", "@scion /validate --fast"), Options{AppSlug: "scion-app", MentionAliases: []string{"scion"}})
		require.NoError(t, err)
		assert.Equal(t, "Bot", res.SenderType)
		assert.Equal(t, "Bot", res.Attributes["sender_type"])
		assert.False(t, res.IsOwnApp("scion-app"))
		assert.Equal(t, "true", res.Attributes["mention"])
		assert.Equal(t, "validate", res.Attributes["command"])
		assert.Equal(t, "--fast", res.Attributes["command_args"])
	})

	t.Run("own-App Bot sender flagged by IsOwnApp", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-self", commentPayload("created", "Scion-App[bot]", "Bot", "Started agent"), Options{AppSlug: "scion-app"})
		require.NoError(t, err)
		assert.True(t, res.IsOwnApp("scion-app"))
	})

	t.Run("mention without command sets mention=true only", func(t *testing.T) {
		res, err := Normalize(EventIssueComment, "d-mention", commentPayload("created", "alice", "User", "Hey @scion thanks for the help!"), Options{AppSlug: "scion"})
		require.NoError(t, err)
		assert.Equal(t, "true", res.Attributes["mention"])
		_, hasCmd := res.Attributes["command"]
		_, hasArgs := res.Attributes["command_args"]
		_, hasLine := res.Attributes["command_line"]
		assert.False(t, hasCmd)
		assert.False(t, hasArgs)
		assert.False(t, hasLine)
	})
}

func TestNormalize_FieldBoundsAndCeilings(t *testing.T) {
	// Multi-byte rune '🚀' is 4 bytes; test rune-boundary truncation across title, body, diff_hunk, payload, and 8 KiB ceilings.
	longTitle := strings.Repeat("🚀", 200)                                                                              // 800 bytes > 512
	longHunk := strings.Repeat("🔍", 350)                                                                               // 1400 bytes > 1024
	longBody := "@scion /fix " + strings.Repeat("🔥", 2000) + "\n" + strings.Repeat("line of review context 🚀\n", 3000) // > 64 KiB

	var labelsJSON []string
	for i := 0; i < 400; i++ {
		labelsJSON = append(labelsJSON, fmt.Sprintf(`{"name": "very-long-label-name-%03d-padding"}`, i))
	}

	rawObj := map[string]any{
		"action":       "created",
		"installation": map[string]any{"id": 888},
		"repository": map[string]any{
			"id": 10, "name": "repo", "full_name": "org/repo", "private": false,
			"owner": map[string]any{"login": "org", "id": 1, "type": "Organization"},
		},
		"sender": map[string]any{"login": "dev", "id": 2, "type": "User"},
		"pull_request": map[string]any{
			"number": 101, "state": "open", "title": longTitle, "body": "PR desc",
			"html_url": "https://github.com/org/repo/pull/101", "author_association": "MEMBER",
			"draft": false, "merged": false,
			"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
			"user": map[string]any{"login": "dev", "id": 2, "type": "User"},
			"base": map[string]any{"ref": "main", "sha": "111", "repo": map[string]any{"id": 10, "full_name": "org/repo", "name": "repo", "private": false}},
			"head": map[string]any{"ref": "feat", "sha": "222", "repo": map[string]any{"id": 10, "full_name": "org/repo", "name": "repo", "private": false}},
		},
		"comment": map[string]any{
			"id": 777, "body": longBody, "diff_hunk": longHunk,
			"path": "pkg/foo.go", "line": 44, "side": "RIGHT", "in_reply_to_id": 776,
			"html_url":           "https://github.com/org/repo/pull/101#discussion_r777",
			"author_association": "MEMBER",
			"created_at":         "2026-05-01T12:01:00Z", "updated_at": "2026-05-01T12:01:00Z",
			"user": map[string]any{"login": "dev", "id": 2, "type": "User"},
		},
	}
	// Inject 400 labels into pull_request to exceed 8 KiB lists if uncapped.
	var parsedLabels []any
	require.NoError(t, json.Unmarshal([]byte("["+strings.Join(labelsJSON, ",")+"]"), &parsedLabels))
	rawObj["pull_request"].(map[string]any)["labels"] = parsedLabels

	payload, err := json.Marshal(rawObj)
	require.NoError(t, err)
	require.Greater(t, len(payload), DefaultMaxPayloadBytes)

	res, err := Normalize(EventPullRequestReviewComment, "d-oversize", payload, Options{AppSlug: "scion"})
	require.NoError(t, err)
	assert.True(t, res.Handled)
	assert.True(t, res.Truncated)
	assert.Equal(t, "true", res.Attributes["payload_truncated"])
	assert.LessOrEqual(t, res.PayloadBytes, DefaultMaxPayloadBytes)
	assert.Equal(t, len(res.Payload), res.PayloadBytes)
	assert.True(t, json.Valid(res.Payload))

	assert.LessOrEqual(t, len(res.Attributes["title"]), MaxTitleBytes)
	assert.True(t, utf8.ValidString(res.Attributes["title"]))
	assert.LessOrEqual(t, len(res.Attributes["body"]), MaxBodyBytes)
	assert.True(t, utf8.ValidString(res.Attributes["body"]))
	assert.LessOrEqual(t, len(res.Attributes["diff_hunk"]), MaxDiffHunkBytes)
	assert.True(t, utf8.ValidString(res.Attributes["diff_hunk"]))
	assert.LessOrEqual(t, len(res.Attributes["command_args"]), MaxCommandArgsBytes)
	assert.True(t, utf8.ValidString(res.Attributes["command_args"]))
	assert.LessOrEqual(t, len(res.Attributes["command_line"]), MaxCommandLineBytes)
	assert.True(t, utf8.ValidString(res.Attributes["command_line"]))
	assert.Equal(t, "776", res.Attributes["in_reply_to"])
	assert.Equal(t, "44", res.Attributes["line"])

	attrBytes, err := encodeCompactJSON(res.Attributes)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(attrBytes), DefaultMaxAttributesBytes)

	listBytes, err := encodeCompactJSON(res.Lists)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(listBytes), DefaultMaxListsBytes)
	assert.Equal(t, "true", res.Attributes["lists_truncated"], "dropping list entries to fit 8 KiB must flag lists_truncated=true")
}

func TestNormalize_OccurredAtStaleAndHelpers(t *testing.T) {
	payload := []byte(`{
		"action": "submitted",
		"installation": {"id": 321},
		"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "User"}},
		"sender": {"login": "rev", "id": 9, "type": "User"},
		"pull_request": {
			"number": 12, "state": "open", "title": "PR", "body": null,
			"html_url": "https://github.com/o/r/pull/12",
			"draft": false, "merged_at": null,
			"created_at": "2026-05-01T08:00:00Z", "updated_at": "2026-05-01T09:00:00Z",
			"user": {"login": "author", "id": 8, "type": "User"},
			"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
			"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
		},
		"review": {
			"id": 404,
			"body": null,
			"state": "CHANGES_REQUESTED",
			"html_url": "https://github.com/o/r/pull/12#pullrequestreview-404",
			"submitted_at": "2026-05-01T10:00:00Z"
		}
	}`)

	// Received 25 hours after submitted_at -> stale = "true".
	resStale, err := Normalize(EventPullRequestReview, "deliv-rev-1", payload, Options{
		AppSlug:    "scion",
		ReceivedAt: time.Date(2026, 5, 2, 11, 0, 1, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC), resStale.OccurredAt)
	assert.Equal(t, "true", resStale.Attributes["stale"])
	assert.Equal(t, "changes_requested", resStale.Attributes["review_state"])
	assert.Equal(t, "NONE", resStale.Attributes["author_association"], "missing author_association defaults to NONE")
	assert.Equal(t, "deliv-rev-1/proj-99", resStale.DedupKey("proj-99"))
	assert.Equal(t, "", resStale.DedupKey(""))

	// Received 1 hour after submitted_at -> stale absent.
	resFresh, err := Normalize(EventPullRequestReview, "deliv-rev-2", payload, Options{
		AppSlug:    "scion",
		ReceivedAt: time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	_, hasStale := resFresh.Attributes["stale"]
	assert.False(t, hasStale)

	// FilterHeaders allow-list check.
	hdr := make(http.Header)
	hdr.Set("X-GitHub-Event", "pull_request_review")
	hdr.Set("X-GitHub-Delivery", "deliv-rev-2")
	hdr.Set("X-Hub-Signature-256", "sha256=secret-must-not-be-copied")
	hdr.Set("User-Agent", "GitHub-Hookshot/abc")
	filtered := FilterHeaders(hdr)
	assert.Equal(t, map[string]string{
		"X-GitHub-Event":    "pull_request_review",
		"X-GitHub-Delivery": "deliv-rev-2",
		"User-Agent":        "GitHub-Hookshot/abc",
	}, filtered)
}

func TestNormalize_DiffHunkKeepsTailAfterNewline(t *testing.T) {
	buildReviewComment := func(hunk string) []byte {
		raw, err := json.Marshal(map[string]any{
			"action":       "created",
			"installation": map[string]any{"id": 10},
			"repository": map[string]any{
				"id": 1, "name": "r", "full_name": "o/r", "private": false,
				"owner": map[string]any{"login": "o", "id": 1, "type": "User"},
			},
			"sender": map[string]any{"login": "u", "id": 2, "type": "User"},
			"pull_request": map[string]any{
				"number": 7, "state": "open", "title": "PR", "body": "",
				"html_url": "https://github.com/o/r/pull/7", "author_association": "MEMBER",
				"draft": false, "merged": false,
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
				"user": map[string]any{"login": "u", "id": 2, "type": "User"},
				"base": map[string]any{"ref": "main", "sha": "111", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": map[string]any{"ref": "feat", "sha": "222", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
			},
			"comment": map[string]any{
				"id": 500, "body": "Check nil here", "diff_hunk": hunk,
				"path": "pkg/foo.go", "line": 99, "side": "RIGHT",
				"html_url":           "https://github.com/o/r/pull/7#discussion_r500",
				"author_association": "MEMBER",
				"created_at":         "2026-05-01T12:01:00Z", "updated_at": "2026-05-01T12:01:00Z",
			},
		})
		require.NoError(t, err)
		return raw
	}

	t.Run("multi-line hunk cuts cleanly after newline and preserves commented tail", func(t *testing.T) {
		var lines []string
		lines = append(lines, "@@ -10,40 +10,45 @@ func hugeContext() {")
		for i := 0; i < 30; i++ {
			lines = append(lines, fmt.Sprintf(" \tearlierContextLine(%02d, %q)", i, "🚀-padding-context"))
		}
		targetLine := "+\treturn commentedTargetLine(ctx) // <--- review comment refers to this line"
		lines = append(lines, targetLine)
		hunk := strings.Join(lines, "\n")
		require.Greater(t, len(hunk), MaxDiffHunkBytes)

		res, err := Normalize(EventPullRequestReviewComment, "d-hunk-1", buildReviewComment(hunk), Options{AppSlug: "scion"})
		require.NoError(t, err)
		got := res.Attributes["diff_hunk"]
		assert.LessOrEqual(t, len(got), MaxDiffHunkBytes)
		assert.True(t, utf8.ValidString(got))
		assert.True(t, strings.HasSuffix(got, targetLine), "tail with commented line must be preserved, got: %q", got)
		assert.True(t, strings.HasPrefix(got, " \tearlierContextLine(") || strings.HasPrefix(got, targetLine),
			"tail should start cleanly at a line boundary after newline, got: %q", got)
	})

	t.Run("single giant line with trailing newline still keeps rune-safe tail", func(t *testing.T) {
		singleLine := "+" + strings.Repeat("🚀", 300) + "END_MARKER\n"
		require.Greater(t, len(singleLine), MaxDiffHunkBytes)

		res, err := Normalize(EventPullRequestReviewComment, "d-hunk-2", buildReviewComment(singleLine), Options{AppSlug: "scion"})
		require.NoError(t, err)
		got := res.Attributes["diff_hunk"]
		assert.NotEmpty(t, got)
		assert.LessOrEqual(t, len(got), MaxDiffHunkBytes)
		assert.True(t, utf8.ValidString(got))
		assert.True(t, strings.HasSuffix(got, "END_MARKER\n"))
	})
}

func TestNormalize_LastResortAttributeCeilingDeletesInsteadOfCorrupting(t *testing.T) {
	t.Run("deletes oversize unprotected key while preserving protected refs and remaining unprotected keys", func(t *testing.T) {
		// Pathological payload with empty prose fields, a protected 4.5 KiB head_ref,
		// a 4 KiB unprotected milestone, and a 1 KiB unprotected label (> 8 KiB total).
		// Last-resort shrinking must never truncate or delete protected head_ref even
		// though it is longer than milestone; instead milestone (largest unprotected)
		// is deleted and label (which now fits) stays whole.
		bigHeadRef := "feat/" + strings.Repeat("a", 4500)
		bigMilestone := "ms-" + strings.Repeat("m", 4000)
		fitLabel := "lbl-" + strings.Repeat("b", 1000)

		raw, err := json.Marshal(map[string]any{
			"action":       "labeled",
			"installation": map[string]any{"id": 10},
			"repository": map[string]any{
				"id": 1, "name": "r", "full_name": "o/r", "private": false,
				"owner": map[string]any{"login": "o", "id": 1, "type": "User"},
			},
			"sender": map[string]any{"login": "u", "id": 2, "type": "User"},
			"label":  map[string]any{"name": fitLabel},
			"pull_request": map[string]any{
				"number": 7, "state": "open", "title": "", "body": "",
				"html_url": "https://github.com/o/r/pull/7", "author_association": "MEMBER",
				"draft": false, "merged": false,
				"milestone":  map[string]any{"title": bigMilestone},
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
				"user": map[string]any{"login": "u", "id": 2, "type": "User"},
				"base": map[string]any{"ref": "main", "sha": "1111111111111111111111111111111111111111", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": map[string]any{"ref": bigHeadRef, "sha": "2222222222222222222222222222222222222222", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
			},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPullRequest, "d-ceil-del", raw, Options{AppSlug: "scion"})
		require.NoError(t, err)

		assert.Equal(t, bigHeadRef, res.Attributes["head_ref"], "protected head_ref must neither be truncated nor deleted")
		assert.Equal(t, "2222222222222222222222222222222222222222", res.Attributes["head_sha"])
		assert.Equal(t, "main", res.Attributes["base_ref"])
		assert.Equal(t, "1111111111111111111111111111111111111111", res.Attributes["base_sha"])
		assert.Equal(t, "https://github.com/o/r/pull/7", res.Attributes["html_url"])
		_, hasMilestone := res.Attributes["milestone"]
		assert.False(t, hasMilestone, "largest unprotected key must be deleted rather than truncated")
		assert.Equal(t, fitLabel, res.Attributes["label"], "remaining unprotected key that fits must stay whole")

		attrBytes, err := encodeCompactJSON(res.Attributes)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(attrBytes), DefaultMaxAttributesBytes)
	})

	t.Run("preserves every newly protected identifier, location, and URL key over shorter unprotected keys", func(t *testing.T) {
		protectedIdentifierKeys := []string{
			"head_ref", "head_sha", "base_ref", "base_sha",
			"comment_id", "review_id", "line", "path",
			"html_url", "comment_url", "issue_url", "pull_request_url",
		}
		for _, protKey := range protectedIdentifierKeys {
			t.Run(protKey, func(t *testing.T) {
				// protKey (5 KiB) is larger than unprotected milestone (3.5 KiB);
				// together (~8.6 KiB) they exceed 8 KiB, while protKey alone fits.
				protVal := protKey + "-" + strings.Repeat("p", 5000)
				unprotVal := "ms-" + strings.Repeat("u", 3500)
				attrs := map[string]string{
					"provider":  SourceKind,
					"repo":      "octo-org/octo-repo",
					"event":     EventPullRequestReviewComment,
					"action":    "created",
					"number":    "42",
					protKey:     protVal,
					"milestone": unprotVal,
				}

				err := enforceAttributesCeiling(attrs, DefaultMaxAttributesBytes)
				require.NoError(t, err)

				assert.Equal(t, protVal, attrs[protKey], "protected key %q must neither be truncated nor deleted", protKey)
				_, hasMilestone := attrs["milestone"]
				assert.False(t, hasMilestone, "shorter unprotected milestone must be deleted instead of protected %q", protKey)

				encoded, err := encodeCompactJSON(attrs)
				require.NoError(t, err)
				assert.LessOrEqual(t, len(encoded), DefaultMaxAttributesBytes)
			})
		}
	})

	t.Run("returns ErrAttributesCeilingExceeded when protected keys alone exceed 8 KiB ceiling", func(t *testing.T) {
		// Pathological delivery where protected keys alone (5 KiB head_ref + 4 KiB path)
		// exceed the 8 KiB attributes ceiling even after prose truncation and deleting
		// every unprotected attribute.
		hugeHeadRef := "feat/" + strings.Repeat("r", 5000)
		hugePath := "dir/" + strings.Repeat("p", 4000) + ".go"

		raw, err := json.Marshal(map[string]any{
			"action":       "created",
			"installation": map[string]any{"id": 10},
			"repository": map[string]any{
				"id": 1, "name": "r", "full_name": "o/r", "private": false,
				"owner": map[string]any{"login": "o", "id": 1, "type": "User"},
			},
			"sender": map[string]any{"login": "u", "id": 2, "type": "User"},
			"pull_request": map[string]any{
				"number": 7, "state": "open", "title": "some title", "body": "some body",
				"html_url": "https://github.com/o/r/pull/7", "author_association": "MEMBER",
				"base": map[string]any{"ref": "main", "sha": "111", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": map[string]any{"ref": hugeHeadRef, "sha": "222", "repo": map[string]any{"id": 1, "full_name": "o/r", "name": "r", "private": false}},
			},
			"comment": map[string]any{
				"id": 55, "body": "inline note", "path": hugePath, "line": 12, "side": "RIGHT",
				"html_url":   "https://github.com/o/r/pull/7#discussion_r55",
				"created_at": "2026-05-01T12:00:00Z", "updated_at": "2026-05-01T12:00:00Z",
			},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPullRequestReviewComment, "d-ceil-prot", raw, Options{AppSlug: "scion"})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrAttributesCeilingExceeded)
		assert.False(t, res.Handled)
		assert.Empty(t, res.Attributes)
	})
}

func TestNormalize_CommentOccurredAtCreatedVsEdited(t *testing.T) {
	createdTS := "2026-05-01T10:00:00Z"
	updatedTS := "2026-05-01T10:09:00Z"
	wantCreated := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	wantUpdated := time.Date(2026, 5, 1, 10, 9, 0, 0, time.UTC)

	issueCommentPayload := func(action string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": %q,
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "User"}},
			"sender": {"login": "u", "id": 2, "type": "User"},
			"issue": {"number": 5, "state": "open", "title": "T", "html_url": "https://github.com/o/r/issues/5"},
			"comment": {
				"id": 99, "body": "note",
				"html_url": "https://github.com/o/r/issues/5#issuecomment-99",
				"created_at": %q,
				"updated_at": %q
			}
		}`, action, createdTS, updatedTS))
	}

	resICCreated, err := Normalize(EventIssueComment, "d-ic-c", issueCommentPayload("created"), Options{AppSlug: "scion"})
	require.NoError(t, err)
	assert.Equal(t, wantCreated, resICCreated.OccurredAt, "issue_comment.created must prefer comment.created_at over comment.updated_at")
	assert.Equal(t, createdTS, resICCreated.Attributes["created_at"])
	assert.Equal(t, updatedTS, resICCreated.Attributes["updated_at"])

	resICEdited, err := Normalize(EventIssueComment, "d-ic-e", issueCommentPayload("edited"), Options{AppSlug: "scion"})
	require.NoError(t, err)
	assert.Equal(t, wantUpdated, resICEdited.OccurredAt, "issue_comment.edited must prefer comment.updated_at over comment.created_at")

	reviewCommentPayload := func(action string) []byte {
		return []byte(fmt.Sprintf(`{
			"action": %q,
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false, "owner": {"login": "o", "id": 1, "type": "User"}},
			"sender": {"login": "u", "id": 2, "type": "User"},
			"pull_request": {
				"number": 5, "state": "open", "title": "T", "html_url": "https://github.com/o/r/pull/5",
				"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
			},
			"comment": {
				"id": 199, "body": "inline note", "path": "a.go", "line": 3, "side": "RIGHT",
				"html_url": "https://github.com/o/r/pull/5#discussion_r199",
				"created_at": %q,
				"updated_at": %q
			}
		}`, action, createdTS, updatedTS))
	}

	resPRCCreated, err := Normalize(EventPullRequestReviewComment, "d-prc-c", reviewCommentPayload("created"), Options{AppSlug: "scion"})
	require.NoError(t, err)
	assert.Equal(t, wantCreated, resPRCCreated.OccurredAt, "pull_request_review_comment.created must prefer comment.created_at over comment.updated_at")

	resPRCEdited, err := Normalize(EventPullRequestReviewComment, "d-prc-e", reviewCommentPayload("edited"), Options{AppSlug: "scion"})
	require.NoError(t, err)
	assert.Equal(t, wantUpdated, resPRCEdited.OccurredAt, "pull_request_review_comment.edited must prefer comment.updated_at over comment.created_at")
}

func TestNormalize_PerformedViaAppIDAndIsOwnAppActor(t *testing.T) {
	const appID int64 = 778899

	t.Run("issue_comment_extracts_from_comment_not_parent_issue", func(t *testing.T) {
		appComment := []byte(`{
			"action": "created",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "unknown-slug[bot]", "id": 2, "type": "Bot"},
			"issue": {"number": 5, "state": "open", "title": "T", "performed_via_github_app": null},
			"comment": {
				"id": 99, "body": "automated reply",
				"created_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899, "slug": "unknown-slug"}
			}
		}`)
		res, err := Normalize(EventIssueComment, "d-app-comment", appComment, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, res.PerformedViaAppID)
		assert.True(t, res.IsOwnAppActor("", appID))
		assert.False(t, res.IsOwnAppActor("", 999999))
		assert.False(t, res.IsOwnAppActor("", 0))

		// Human commenting on an issue originally opened by the App:
		// comment.performed_via_github_app is null, so it must NOT match own-App.
		humanOnAppIssue := []byte(`{
			"action": "created",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"issue": {"number": 5, "state": "open", "title": "T", "performed_via_github_app": {"id": 778899}},
			"comment": {
				"id": 100, "body": "@scion /fix",
				"created_at": "2026-05-01T10:05:00Z",
				"performed_via_github_app": null
			}
		}`)
		resHuman, err := Normalize(EventIssueComment, "d-human-comment", humanOnAppIssue, Options{})
		require.NoError(t, err)
		assert.Equal(t, int64(0), resHuman.PerformedViaAppID)
		assert.False(t, resHuman.IsOwnAppActor("scion", appID))

		// Root-level performed_via_github_app is ignored; only the created primary
		// object's performed_via_github_app is consulted.
		rootOnlyApp := []byte(`{
			"action": "created",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"performed_via_github_app": {"id": 778899},
			"issue": {"number": 5, "state": "open", "title": "T"},
			"comment": {
				"id": 101, "body": "hello",
				"created_at": "2026-05-01T10:05:00Z"
			}
		}`)
		resRootOnly, err := Normalize(EventIssueComment, "d-root-only", rootOnlyApp, Options{})
		require.NoError(t, err)
		assert.Zero(t, resRootOnly.PerformedViaAppID)
		assert.False(t, resRootOnly.IsOwnAppActor("scion", appID))
	})

	t.Run("issues_pull_request_review_and_review_comment", func(t *testing.T) {
		issuePayload := []byte(`{
			"action": "opened",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "scion-bot[bot]", "id": 2, "type": "Bot"},
			"issue": {
				"number": 7, "state": "open", "title": "T",
				"created_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899}
			}
		}`)
		resIssue, err := Normalize(EventIssues, "d-iss", issuePayload, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, resIssue.PerformedViaAppID)

		prPayload := []byte(`{
			"action": "opened",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "scion-bot[bot]", "id": 2, "type": "Bot"},
			"pull_request": {
				"number": 8, "state": "open", "title": "T",
				"created_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899},
				"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
			}
		}`)
		resPR, err := Normalize(EventPullRequest, "d-pr", prPayload, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, resPR.PerformedViaAppID)

		revPayload := []byte(`{
			"action": "submitted",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "scion-bot[bot]", "id": 2, "type": "Bot"},
			"pull_request": {
				"number": 8, "state": "open", "title": "T",
				"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
			},
			"review": {
				"id": 50, "state": "commented", "body": "LGTM",
				"submitted_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899}
			}
		}`)
		resRev, err := Normalize(EventPullRequestReview, "d-rev", revPayload, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, resRev.PerformedViaAppID)

		revCommentPayload := []byte(`{
			"action": "created",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "scion-bot[bot]", "id": 2, "type": "Bot"},
			"pull_request": {
				"number": 8, "state": "open", "title": "T",
				"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
				"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
			},
			"comment": {
				"id": 199, "body": "inline", "path": "a.go", "line": 3, "side": "RIGHT",
				"created_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899}
			}
		}`)
		resRC, err := Normalize(EventPullRequestReviewComment, "d-rc", revCommentPayload, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, resRC.PerformedViaAppID)

		// Sender match still works when performed_via_github_app is absent.
		assert.True(t, IsOwnAppActor("Bot", "scion-bot[bot]", "scion-bot", 0, appID))
		assert.False(t, IsOwnAppActor("Bot", "renovate[bot]", "scion-bot", 999999, appID))
	})

	t.Run("non_creation_actions_ignore_object_creator_performed_via_github_app", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			eventName string
			payload   string
		}{
			{
				name:      "human_labeling_app_created_issue",
				eventName: EventIssues,
				payload: `{
					"action": "labeled",
					"installation": {"id": 10},
					"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
					"sender": {"login": "alice", "id": 3, "type": "User"},
					"label": {"name": "agent"},
					"issue": {
						"number": 7, "state": "open", "title": "App issue",
						"created_at": "2026-05-01T10:00:00Z",
						"performed_via_github_app": {"id": 778899}
					}
				}`,
			},
			{
				name:      "human_closing_app_created_issue",
				eventName: EventIssues,
				payload: `{
					"action": "closed",
					"installation": {"id": 10},
					"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
					"sender": {"login": "alice", "id": 3, "type": "User"},
					"issue": {
						"number": 7, "state": "closed", "title": "App issue",
						"created_at": "2026-05-01T10:00:00Z",
						"performed_via_github_app": {"id": 778899}
					}
				}`,
			},
			{
				name:      "human_labeling_app_created_pr",
				eventName: EventPullRequest,
				payload: `{
					"action": "labeled",
					"installation": {"id": 10},
					"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
					"sender": {"login": "alice", "id": 3, "type": "User"},
					"label": {"name": "needs-review"},
					"pull_request": {
						"number": 8, "state": "open", "title": "App PR",
						"created_at": "2026-05-01T10:00:00Z",
						"performed_via_github_app": {"id": 778899},
						"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
						"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
					}
				}`,
			},
			{
				name:      "human_dismissing_app_review",
				eventName: EventPullRequestReview,
				payload: `{
					"action": "dismissed",
					"installation": {"id": 10},
					"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
					"sender": {"login": "alice", "id": 3, "type": "User"},
					"pull_request": {
						"number": 8, "state": "open", "title": "PR",
						"base": {"ref": "main", "sha": "111", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}},
						"head": {"ref": "feat", "sha": "222", "repo": {"id": 1, "full_name": "o/r", "name": "r", "private": false}}
					},
					"review": {
						"id": 50, "state": "dismissed", "body": "old review",
						"submitted_at": "2026-05-01T10:00:00Z",
						"performed_via_github_app": {"id": 778899}
					}
				}`,
			},
			{
				name:      "edited_comment_relies_on_sender_only",
				eventName: EventIssueComment,
				payload: `{
					"action": "edited",
					"installation": {"id": 10},
					"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
					"sender": {"login": "alice", "id": 3, "type": "User"},
					"issue": {"number": 7, "state": "open", "title": "T"},
					"comment": {
						"id": 101, "body": "updated",
						"created_at": "2026-05-01T10:00:00Z",
						"performed_via_github_app": {"id": 778899}
					}
				}`,
			},
		} {
			res, err := Normalize(tc.eventName, "d-"+tc.name, []byte(tc.payload), Options{})
			require.NoError(t, err, tc.name)
			assert.Zero(t, res.PerformedViaAppID, tc.name)
			assert.False(t, res.IsOwnAppActor("scion-bot", appID), tc.name)
		}

		// User-to-server App opening an issue (sender is User, action is opened,
		// issue.performed_via_github_app.id == appID) IS treated as own-App.
		userToServerOpen := []byte(`{
			"action": "opened",
			"installation": {"id": 10},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "private": false},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"issue": {
				"number": 9, "state": "open", "title": "Opened via user-to-server App",
				"created_at": "2026-05-01T10:00:00Z",
				"performed_via_github_app": {"id": 778899}
			}
		}`)
		resOpen, err := Normalize(EventIssues, "d-u2s-open", userToServerOpen, Options{})
		require.NoError(t, err)
		assert.Equal(t, appID, resOpen.PerformedViaAppID)
		assert.True(t, resOpen.IsOwnAppActor("scion-bot", appID))
	})

	t.Run("partial_envelope_returned_on_family_error_and_apply_app_slug", func(t *testing.T) {
		missingComment := []byte(`{
			"action": "created",
			"installation": {"id": 42},
			"repository": {"id": 1, "name": "widgets", "full_name": "acme/widgets", "private": false},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"issue": {"number": 1, "state": "open", "title": "t"}
		}`)
		partial, err := Normalize(EventIssueComment, "d-partial", missingComment, Options{})
		require.Error(t, err)
		assert.False(t, partial.Handled)
		assert.Equal(t, int64(42), partial.InstallationID)
		assert.Equal(t, "created", partial.Action)
		assert.Equal(t, "acme/widgets", partial.RepoFullName)
		assert.Equal(t, "alice", partial.SenderLogin)

		coldSlugBody := []byte(`{
			"action": "created",
			"installation": {"id": 42},
			"repository": {"id": 1, "name": "widgets", "full_name": "acme/widgets", "private": false},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"issue": {"number": 1, "state": "open", "title": "t"},
			"comment": {"id": 5, "body": "@lazy-scion /ping now", "created_at": "2026-05-01T10:00:00Z"}
		}`)
		res, err := Normalize(EventIssueComment, "d-cold", coldSlugBody, Options{})
		require.NoError(t, err)
		assert.Equal(t, "unavailable", res.Attributes["mention_detection"])
		require.NoError(t, res.ApplyAppSlug("lazy-scion", nil))
		assert.NotContains(t, res.Attributes, "mention_detection")
		assert.Equal(t, "ping", res.Attributes["command"])
		assert.Equal(t, "now", res.Attributes["command_args"])
	})
}

func TestNormalize_Push(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("default_branch_and_no_command_parsing", func(t *testing.T) {
		payload := []byte(`{
			"ref": "refs/heads/main",
			"before": "00112233445566778899aabbccddeeff00112233",
			"after": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"created": false,
			"deleted": false,
			"forced": false,
			"commits": [
				{"id": "1111111111111111111111111111111111111111", "message": "first"},
				{"id": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", "message": "@scion /review do not parse"}
			],
			"head_commit": {
				"id": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				"message": "@scion /review do not parse",
				"timestamp": "2026-05-01T11:30:00Z"
			},
			"pusher": {"name": "monalisa", "email": "monalisa@example.com"},
			"repository": {
				"id": 1001,
				"name": "octo-repo",
				"full_name": "octo-org/octo-repo",
				"private": true,
				"default_branch": "main",
				"owner": {"login": "octo-org", "id": 100, "type": "Organization"}
			},
			"sender": {"login": "monalisa", "id": 201, "type": "User"},
			"installation": {"id": 9901}
		}`)

		// Even with an empty AppSlug, push must never parse commands or set mention_detection.
		for _, slug := range []string{"scion", ""} {
			res, err := Normalize(EventPush, "deliv-push-1", payload, Options{
				AppSlug:    slug,
				ReceivedAt: baseNow,
			})
			require.NoError(t, err)
			assert.True(t, res.Handled)
			assert.Equal(t, "github.push", res.Type)
			assert.Equal(t, "", res.Action)
			assert.Equal(t, "github:octo-org/octo-repo@refs/heads/main", res.Subject)
			assert.Equal(t, time.Date(2026, 5, 1, 11, 30, 0, 0, time.UTC), res.OccurredAt)
			assert.Equal(t, "refs/heads/main", res.Attributes["ref"])
			assert.Equal(t, "00112233445566778899aabbccddeeff00112233", res.Attributes["before"])
			assert.Equal(t, "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", res.Attributes["after"])
			assert.Equal(t, "monalisa", res.Attributes["pusher"])
			assert.Equal(t, "true", res.Attributes["is_default_branch"])
			assert.Equal(t, "false", res.Attributes["forced"])
			assert.Equal(t, "false", res.Attributes["created"])
			assert.Equal(t, "false", res.Attributes["deleted"])
			assert.Equal(t, "2", res.Attributes["commit_count"])
			assert.Equal(t, "@scion /review do not parse", res.Attributes["head_message"])
			assert.Equal(t, "push", res.Attributes["event"])
			assert.NotContains(t, res.Attributes, "action")
			assert.NotContains(t, res.Attributes, "number")
			assert.NotContains(t, res.Attributes, "mention")
			assert.NotContains(t, res.Attributes, "command")
			assert.NotContains(t, res.Attributes, "mention_detection")
			assert.NotContains(t, res.Attributes, "stale")
			assert.Equal(t, []string{
				"1111111111111111111111111111111111111111",
				"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			}, res.Lists["commits"])
		}
	})

	t.Run("stale_when_head_commit_older_than_24h_and_fallback_on_delete", func(t *testing.T) {
		stalePayload := []byte(`{
			"ref": "refs/tags/v1.0.0",
			"before": "0000000000000000000000000000000000000000",
			"after": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"created": true,
			"deleted": false,
			"forced": false,
			"commits": [],
			"head_commit": {
				"id": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				"message": "old commit",
				"timestamp": "2026-04-30T11:59:59Z"
			},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"installation": {"id": 10}
		}`)
		res, err := Normalize(EventPush, "d-stale", stalePayload, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "false", res.Attributes["is_default_branch"])
		assert.Equal(t, "true", res.Attributes["stale"])

		delPayload := []byte(`{
			"ref": "refs/heads/old",
			"before": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"after": "0000000000000000000000000000000000000000",
			"created": false,
			"deleted": true,
			"forced": false,
			"commits": [],
			"head_commit": null,
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender": {"login": "alice", "id": 3, "type": "User"},
			"installation": {"id": 10}
		}`)
		resDel, err := Normalize(EventPush, "d-del", delPayload, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, baseNow, resDel.OccurredAt)
		assert.Equal(t, "true", resDel.Attributes["stale"], "missing occurred_at must fail closed as stale (carry #10)")
		assert.NotContains(t, resDel.Attributes, "head_message")
		assert.Equal(t, "true", resDel.Attributes["deleted"])
		assert.Equal(t, "0", resDel.Attributes["commit_count"])
		assert.Empty(t, resDel.Lists["commits"])
	})

	t.Run("over_20_commits_bounds_list_and_sets_lists_truncated", func(t *testing.T) {
		commits := make([]map[string]any, 25)
		for i := range commits {
			commits[i] = map[string]any{
				"id":        fmt.Sprintf("%040d", i+1),
				"message":   fmt.Sprintf("commit %d", i+1),
				"timestamp": "2026-05-01T11:00:00Z",
			}
		}
		raw, err := json.Marshal(map[string]any{
			"ref":          "refs/heads/main",
			"before":       fmt.Sprintf("%040d", 0),
			"after":        fmt.Sprintf("%040d", 25),
			"commits":      commits,
			"head_commit":  commits[24],
			"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-many", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "25", res.Attributes["commit_count"])
		assert.Equal(t, "true", res.Attributes["lists_truncated"])
		require.Len(t, res.Lists["commits"], MaxPushCommits)
		assert.Equal(t, fmt.Sprintf("%040d", 1), res.Lists["commits"][0])
		assert.Equal(t, fmt.Sprintf("%040d", 20), res.Lists["commits"][19])

		var proj map[string]any
		require.NoError(t, json.Unmarshal(res.Payload, &proj))
		projCommits, ok := proj["commits"].([]any)
		require.True(t, ok)
		assert.Len(t, projCommits, MaxPushCommits)
	})

	t.Run("oversize_head_message_utf8_safe_truncation", func(t *testing.T) {
		// 511 ASCII bytes + multi-byte UTF-8 rune straddling the 512-byte boundary.
		msg := strings.Repeat("a", MaxHeadMessageBytes-1) + "ééé"
		raw, err := json.Marshal(map[string]any{
			"ref":          "refs/heads/main",
			"before":       fmt.Sprintf("%040d", 1),
			"after":        fmt.Sprintf("%040d", 2),
			"commits":      []any{},
			"head_commit":  map[string]any{"id": fmt.Sprintf("%040d", 2), "message": msg, "timestamp": "2026-05-01T11:00:00Z"},
			"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-utf8", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		got := res.Attributes["head_message"]
		assert.LessOrEqual(t, len(got), MaxHeadMessageBytes)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, strings.Repeat("a", MaxHeadMessageBytes-1), got)
	})

	t.Run("own_app_sender_guard_covers_bot_pushes", func(t *testing.T) {
		botPush := []byte(`{
			"ref": "refs/heads/main",
			"before": "00112233445566778899aabbccddeeff00112233",
			"after": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"commits": [],
			"head_commit": {"id": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", "message": "bot commit", "timestamp": "2026-05-01T11:00:00Z"},
			"repository": {"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender": {"login": "scion-app[bot]", "id": 999, "type": "Bot"},
			"installation": {"id": 10}
		}`)
		res, err := Normalize(EventPush, "d-bot", botPush, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.True(t, res.IsOwnApp("scion-app"))
		assert.True(t, res.IsOwnAppActor("scion-app", 778899))
		assert.False(t, res.IsOwnAppActor("other-app", 778899))
	})

	t.Run("occurred_at_prefers_repository_pushed_at_over_old_commit_and_on_delete", func(t *testing.T) {
		recentPushedAt := baseNow.Add(-10 * time.Minute).UTC()
		// Branch created from a commit older than 24h, but pushed 10m ago: NOT stale.
		oldCommitRecentPush, err := json.Marshal(map[string]any{
			"ref":     "refs/heads/release/v2",
			"before":  strings.Repeat("0", 40),
			"after":   "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"created": true,
			"deleted": false,
			"forced":  false,
			"commits": []any{},
			"head_commit": map[string]any{
				"id":        "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				"message":   "ancient commit",
				"timestamp": "2026-04-01T00:00:00Z",
			},
			"repository": map[string]any{
				"id":             1,
				"name":           "r",
				"full_name":      "o/r",
				"default_branch": "main",
				"pushed_at":      recentPushedAt.Unix(),
			},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)
		res, err := Normalize(EventPush, "d-o1-branch", oldCommitRecentPush, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, recentPushedAt, res.OccurredAt)
		assert.NotContains(t, res.Attributes, "stale")

		// Deleted-branch push (no head_commit) uses repository.pushed_at when present.
		delWithPushedAt, err := json.Marshal(map[string]any{
			"ref":         "refs/heads/old-branch",
			"before":      "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
			"after":       strings.Repeat("0", 40),
			"created":     false,
			"deleted":     true,
			"forced":      false,
			"commits":     []any{},
			"head_commit": nil,
			"repository": map[string]any{
				"id":             1,
				"name":           "r",
				"full_name":      "o/r",
				"default_branch": "main",
				"pushed_at":      recentPushedAt.Unix(),
			},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)
		resDel, err := Normalize(EventPush, "d-o1-del", delWithPushedAt, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, recentPushedAt, resDel.OccurredAt)
		assert.NotContains(t, resDel.Attributes, "stale")
	})

	t.Run("long_ref_uses_deterministic_hashed_subject_bounded_to_256", func(t *testing.T) {
		longRef := "refs/heads/" + strings.Repeat("feature-branch-", 16) // 251 bytes; full subject > 256
		require.Greater(t, len(longRef), 240)
		raw, err := json.Marshal(map[string]any{
			"ref":          longRef,
			"before":       strings.Repeat("0", 40),
			"after":        strings.Repeat("a", 64), // also exercises 64-char SHA-256 hex (O4)
			"commits":      []any{},
			"head_commit":  nil,
			"repository":   map[string]any{"id": 1, "name": "octo-repo", "full_name": "octo-org/octo-repo", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-long-ref", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.LessOrEqual(t, len(res.Subject), MaxSubjectBytes)
		assert.True(t, utf8.ValidString(res.Subject))
		assert.Equal(t, formatPushSubject("octo-org/octo-repo", longRef), res.Subject)
		wantSum := sha256.Sum256([]byte(longRef))
		wantSuffix := "~" + hex.EncodeToString(wantSum[:pushSubjectHashBytes])
		assert.Equal(t, 1+2*pushSubjectHashBytes, len(wantSuffix))
		assert.True(t, strings.HasSuffix(res.Subject, wantSuffix))
		assert.Equal(t, longRef, res.Attributes["ref"])
		assert.Equal(t, strings.Repeat("a", 64), res.Attributes["after"])

		// Determinism on second call and UTF-8 rune-safe truncation for multi-byte refs.
		utf8Ref := "refs/heads/" + strings.Repeat("é", 130) // 271 bytes
		subj := formatPushSubject("octo-org/octo-repo", utf8Ref)
		assert.LessOrEqual(t, len(subj), MaxSubjectBytes)
		assert.True(t, utf8.ValidString(subj))
		assert.Equal(t, subj, formatPushSubject("octo-org/octo-repo", utf8Ref))
	})

	t.Run("huge_9kb_ref_caps_ref_attribute_and_preserves_full_ref_subject", func(t *testing.T) {
		hugeRef := "refs/heads/" + strings.Repeat("a", 9*1024)
		raw, err := json.Marshal(map[string]any{
			"ref":          hugeRef,
			"before":       strings.Repeat("0", 40),
			"after":        strings.Repeat("b", 40),
			"commits":      []any{},
			"head_commit":  nil,
			"repository":   map[string]any{"id": 1, "name": "octo-repo", "full_name": "octo-org/octo-repo", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-9kb-ref", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.Equal(t, "true", res.Attributes["ref_truncated"])
		assert.Equal(t, MaxPushRefBytes, len(res.Attributes["ref"]))
		assert.Equal(t, formatPushSubject("octo-org/octo-repo", hugeRef), res.Subject)
		assert.LessOrEqual(t, len(res.Subject), MaxSubjectBytes)
		assert.Equal(t, "false", res.Attributes["is_default_branch"])
	})

	t.Run("is_default_branch_rejects_nested_branch_and_tag_named_main", func(t *testing.T) {
		for _, ref := range []string{"refs/heads/feat/main", "refs/tags/main"} {
			t.Run(ref, func(t *testing.T) {
				raw, err := json.Marshal(map[string]any{
					"ref":          ref,
					"before":       strings.Repeat("0", 40),
					"after":        strings.Repeat("c", 40),
					"commits":      []any{},
					"head_commit":  nil,
					"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
					"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
					"installation": map[string]any{"id": 10},
				})
				require.NoError(t, err)

				res, err := Normalize(EventPush, "d-def-branch", raw, Options{ReceivedAt: baseNow})
				require.NoError(t, err)
				assert.Equal(t, "false", res.Attributes["is_default_branch"])
			})
		}
	})

	t.Run("lists_commits_filters_out_non_sha_ids", func(t *testing.T) {
		sha40 := strings.Repeat("1", 40)
		sha64 := strings.Repeat("2", 64)
		raw, err := json.Marshal(map[string]any{
			"ref":    "refs/heads/main",
			"before": strings.Repeat("0", 40),
			"after":  sha40,
			"commits": []map[string]any{
				{"id": sha40, "message": "valid 40"},
				{"id": "not-a-sha", "message": "bad short"},
				{"id": strings.Repeat("A", 40), "message": "bad uppercase"},
				{"id": sha64, "message": "valid 64"},
			},
			"head_commit":  nil,
			"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-sha-filter", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "4", res.Attributes["commit_count"])
		assert.Equal(t, []string{sha40, sha64}, res.Lists["commits"])
	})

	t.Run("non_printable_unicode_ref_escaped_and_never_collapsed", func(t *testing.T) {
		makePush := func(ref string) []byte {
			raw, err := json.Marshal(map[string]any{
				"ref":          ref,
				"before":       strings.Repeat("0", 40),
				"after":        strings.Repeat("a", 40),
				"commits":      []any{},
				"head_commit":  nil,
				"repository":   map[string]any{"id": 1, "name": "octo-repo", "full_name": "octo-org/octo-repo", "default_branch": "main", "pushed_at": baseNow.Add(-time.Minute).Unix()},
				"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
				"installation": map[string]any{"id": 10},
			})
			require.NoError(t, err)
			return raw
		}

		// Zero-width space look-alike for refs/heads/main must be accepted with
		// escaped attrs.ref + ref_escaped=true, never collapsed to refs/heads/main.
		zwspRef := "refs/heads/main\u200b"
		resZWSP, err := Normalize(EventPush, "d-zwsp", makePush(zwspRef), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.True(t, resZWSP.Handled)
		assert.Equal(t, `refs/heads/main\u{200b}`, resZWSP.Attributes["ref"])
		assert.NotEqual(t, "refs/heads/main", resZWSP.Attributes["ref"])
		assert.Equal(t, "true", resZWSP.Attributes["ref_escaped"])
		assert.Equal(t, "false", resZWSP.Attributes["is_default_branch"])
		assert.True(t, allPrintable(resZWSP.Subject))
		assert.LessOrEqual(t, len(resZWSP.Subject), MaxSubjectBytes)
		assert.Contains(t, resZWSP.Subject, "~")
		assert.NotEqual(t, "github:octo-org/octo-repo@refs/heads/main", resZWSP.Subject)

		// ZWJ emoji ref is accepted with escaped attrs.ref + ref_escaped=true.
		zwjRef := "refs/heads/feat/👨\u200d👩"
		resZWJ, err := Normalize(EventPush, "d-zwj", makePush(zwjRef), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.True(t, resZWJ.Handled)
		assert.Equal(t, `refs/heads/feat/👨\u{200d}👩`, resZWJ.Attributes["ref"])
		assert.Equal(t, "true", resZWJ.Attributes["ref_escaped"])
		assert.True(t, allPrintable(resZWJ.Subject))
		assert.LessOrEqual(t, len(resZWJ.Subject), MaxSubjectBytes)

		// Bidi override and C1 control are escaped and printable.
		for _, r := range []struct {
			ref  string
			want string
		}{
			{"refs/heads/a\u202eb", `refs/heads/a\u{202e}b`},
			{"refs/heads/a\u0090b", `refs/heads/a\u{0090}b`},
		} {
			res, err := Normalize(EventPush, "d-ctrl", makePush(r.ref), Options{ReceivedAt: baseNow})
			require.NoError(t, err)
			assert.Equal(t, r.want, res.Attributes["ref"])
			assert.Equal(t, "true", res.Attributes["ref_escaped"])
			assert.True(t, allPrintable(res.Attributes["ref"]))
			assert.True(t, allPrintable(res.Subject))
		}

		// Injectivity: a literal backslash sequence cannot collide with an escaped rune.
		literalBackslashRef := `refs/heads/main\u{200b}`
		resLit, err := Normalize(EventPush, "d-lit", makePush(literalBackslashRef), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, `refs/heads/main\\u{200b}`, resLit.Attributes["ref"])
		assert.NotEqual(t, resZWSP.Attributes["ref"], resLit.Attributes["ref"])
		assert.Equal(t, "true", resLit.Attributes["ref_escaped"])

		// Normal printable ref has no ref_escaped attribute.
		resNormal, err := Normalize(EventPush, "d-norm", makePush("refs/heads/main"), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "refs/heads/main", resNormal.Attributes["ref"])
		assert.NotContains(t, resNormal.Attributes, "ref_escaped")

		// ASCII whitespace and ASCII control characters are still rejected.
		for _, badRef := range []string{
			"refs/heads/bad ref",
			"refs/heads/bad\x00ref",
			"refs/heads/bad\nref",
			"refs/heads/bad\x7fref",
		} {
			res, err := Normalize(EventPush, "d-bad-ref", makePush(badRef), Options{ReceivedAt: baseNow})
			require.Error(t, err, "ref %q must be rejected", badRef)
			assert.Contains(t, err.Error(), "invalid ref")
			assert.False(t, res.Handled)
		}
	})

	t.Run("oversize_pusher_name_capped_at_256_bytes", func(t *testing.T) {
		longPusher := strings.Repeat("p", MaxPushActorNameBytes-1) + "ééé"
		raw, err := json.Marshal(map[string]any{
			"ref":          "refs/heads/main",
			"before":       strings.Repeat("0", 40),
			"after":        strings.Repeat("a", 40),
			"commits":      []any{},
			"head_commit":  nil,
			"pusher":       map[string]any{"name": longPusher, "email": "p@example.com"},
			"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-long-pusher", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(res.Attributes["pusher"]), MaxPushActorNameBytes)
		assert.True(t, utf8.ValidString(res.Attributes["pusher"]))
		assert.Equal(t, strings.Repeat("p", MaxPushActorNameBytes-1), res.Attributes["pusher"])
	})
}

func TestFormatPushSubject(t *testing.T) {
	t.Run("exact_256_byte_subject_is_not_hashed", func(t *testing.T) {
		repo := "octo-org/octo-repo"
		prefixLen := len("github:" + repo + "@")
		ref := "refs/heads/" + strings.Repeat("a", MaxSubjectBytes-prefixLen-len("refs/heads/"))
		full := "github:" + repo + "@" + ref
		require.Equal(t, MaxSubjectBytes, len(full))

		got := formatPushSubject(repo, ref)
		assert.Equal(t, full, got)
		assert.NotContains(t, got, "~")
	})

	t.Run("257_byte_subject_hashes_with_128_bit_sha256_suffix", func(t *testing.T) {
		repo := "octo-org/octo-repo"
		prefixLen := len("github:" + repo + "@")
		ref := "refs/heads/" + strings.Repeat("a", MaxSubjectBytes-prefixLen-len("refs/heads/")+1)
		require.Equal(t, MaxSubjectBytes+1, len("github:"+repo+"@"+ref))

		got := formatPushSubject(repo, ref)
		sum := sha256.Sum256([]byte(ref))
		wantSuffix := "~" + hex.EncodeToString(sum[:16])

		assert.Equal(t, MaxSubjectBytes, len(got))
		assert.True(t, utf8.ValidString(got))
		assert.True(t, allPrintable(got))
		assert.True(t, strings.HasPrefix(got, "github:"+repo+"@refs/heads/"))
		assert.True(t, strings.HasSuffix(got, wantSuffix))
		// Verify the hash suffix is strictly 32 lowercase hex characters (128 bits).
		idx := strings.LastIndexByte(got, '~')
		require.Greater(t, idx, 0)
		hashPart := got[idx+1:]
		assert.Len(t, hashPart, 32)
		assert.Equal(t, strings.ToLower(hashPart), hashPart)
	})

	t.Run("distinct_long_refs_sharing_prefix_produce_distinct_subjects", func(t *testing.T) {
		repo := "octo-org/octo-repo"
		shared := "refs/heads/" + strings.Repeat("x", 300)
		refA := shared + "-alpha"
		refB := shared + "-beta"

		subjA := formatPushSubject(repo, refA)
		subjB := formatPushSubject(repo, refB)
		assert.LessOrEqual(t, len(subjA), MaxSubjectBytes)
		assert.LessOrEqual(t, len(subjB), MaxSubjectBytes)
		assert.NotEqual(t, subjA, subjB)
		assert.Equal(t, subjA, formatPushSubject(repo, refA))
		assert.Equal(t, subjB, formatPushSubject(repo, refB))
	})

	t.Run("max_repo_full_name_with_long_ref_fits_within_256_bytes", func(t *testing.T) {
		// Maximum valid repository.full_name is maxRepoFullNameBytes (200):
		// "github:" (7) + 200 + "@" (1) = 208 bytes, leaving 48 bytes for ref prefix + "~" + 32 hex.
		maxRepo := strings.Repeat("o", 99) + "/" + strings.Repeat("r", 100)
		require.Equal(t, maxRepoFullNameBytes, len(maxRepo))
		longRef := "refs/heads/" + strings.Repeat("branch-", 20)

		got := formatPushSubject(maxRepo, longRef)
		sum := sha256.Sum256([]byte(longRef))
		wantSuffix := "~" + hex.EncodeToString(sum[:16])

		assert.Equal(t, MaxSubjectBytes, len(got))
		assert.True(t, strings.HasPrefix(got, "github:"+maxRepo+"@refs/heads/bran"))
		assert.True(t, strings.HasSuffix(got, wantSuffix))
		assert.True(t, allPrintable(got))

		// Also verify end-to-end through Normalize so the MaxSubjectBytes gate passes.
		raw, err := json.Marshal(map[string]any{
			"ref":          longRef,
			"before":       strings.Repeat("0", 40),
			"after":        strings.Repeat("a", 40),
			"commits":      []any{},
			"head_commit":  nil,
			"repository":   map[string]any{"id": 1, "name": strings.Repeat("r", 100), "full_name": maxRepo, "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		})
		require.NoError(t, err)

		res, err := Normalize(EventPush, "d-max-repo-push", raw, Options{ReceivedAt: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)})
		require.NoError(t, err)
		assert.True(t, res.Handled)
		assert.Equal(t, got, res.Subject)
	})

	t.Run("multibyte_utf8_ref_truncates_on_rune_boundary", func(t *testing.T) {
		repo := "octo-org/octo-repo"
		// Each 'é' is 2 bytes; choose a length that exceeds MaxSubjectBytes and forces a boundary cut.
		utf8Ref := "refs/heads/a" + strings.Repeat("é", 130)
		got := formatPushSubject(repo, utf8Ref)
		sum := sha256.Sum256([]byte(utf8Ref))
		wantSuffix := "~" + hex.EncodeToString(sum[:16])

		assert.LessOrEqual(t, len(got), MaxSubjectBytes)
		assert.True(t, utf8.ValidString(got))
		assert.True(t, allPrintable(got))
		assert.True(t, strings.HasSuffix(got, wantSuffix))
		assert.Equal(t, got, formatPushSubject(repo, utf8Ref))
	})
}

func TestNormalize_PerformedViaAppIDAttribute(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ts := baseNow.Add(-5 * time.Minute).Format(time.RFC3339)

	// Object-creating action records performed_via_app_id as a normalised attribute.
	commentCreated, err := json.Marshal(map[string]any{
		"action":       "created",
		"installation": map[string]any{"id": 10},
		"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r"},
		"sender":       map[string]any{"login": "alice", "id": 2, "type": "User"},
		"issue":        map[string]any{"number": 7, "title": "t", "state": "open", "html_url": "https://github.com/o/r/issues/7"},
		"comment": map[string]any{
			"id":                       55,
			"body":                     "hi",
			"created_at":               ts,
			"performed_via_github_app": map[string]any{"id": 778899},
		},
	})
	require.NoError(t, err)
	res, err := Normalize(EventIssueComment, "d-pva-1", commentCreated, Options{ReceivedAt: baseNow})
	require.NoError(t, err)
	assert.Equal(t, int64(778899), res.PerformedViaAppID)
	assert.Equal(t, "778899", res.Attributes["performed_via_app_id"])

	// Non-creating action (edited) must NOT record performed_via_app_id.
	commentEdited, err := json.Marshal(map[string]any{
		"action":       "edited",
		"installation": map[string]any{"id": 10},
		"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r"},
		"sender":       map[string]any{"login": "alice", "id": 2, "type": "User"},
		"issue":        map[string]any{"number": 7, "title": "t", "state": "open", "html_url": "https://github.com/o/r/issues/7"},
		"comment": map[string]any{
			"id":                       55,
			"body":                     "edited",
			"created_at":               ts,
			"updated_at":               ts,
			"performed_via_github_app": map[string]any{"id": 778899},
		},
	})
	require.NoError(t, err)
	resEdited, err := Normalize(EventIssueComment, "d-pva-2", commentEdited, Options{ReceivedAt: baseNow})
	require.NoError(t, err)
	assert.Zero(t, resEdited.PerformedViaAppID)
	assert.NotContains(t, resEdited.Attributes, "performed_via_app_id")
}

func TestNormalize_MissingOccurredAtFailsClosedAsStale(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	issueNoTS, err := json.Marshal(map[string]any{
		"action":       "opened",
		"installation": map[string]any{"id": 10},
		"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r"},
		"sender":       map[string]any{"login": "alice", "id": 2, "type": "User"},
		"issue":        map[string]any{"number": 9, "title": "no ts", "state": "open"},
	})
	require.NoError(t, err)

	res, err := Normalize(EventIssues, "d-nots-1", issueNoTS, Options{ReceivedAt: baseNow})
	require.NoError(t, err)
	assert.Equal(t, "true", res.Attributes["stale"], "missing occurred_at must mark event stale")
	assert.Equal(t, baseNow, res.OccurredAt)

	// Even when ReceivedAt is zero, missing occurred_at still marks stale.
	resNoRecv, err := Normalize(EventIssues, "d-nots-2", issueNoTS, Options{})
	require.NoError(t, err)
	assert.Equal(t, "true", resNoRecv.Attributes["stale"])

	// Control: with a fresh created_at timestamp, stale is not set.
	issueWithTS, err := json.Marshal(map[string]any{
		"action":       "opened",
		"installation": map[string]any{"id": 10},
		"repository":   map[string]any{"id": 1, "name": "r", "full_name": "o/r"},
		"sender":       map[string]any{"login": "alice", "id": 2, "type": "User"},
		"issue":        map[string]any{"number": 9, "title": "has ts", "state": "open", "created_at": baseNow.Add(-time.Minute).Format(time.RFC3339)},
	})
	require.NoError(t, err)
	resFresh, err := Normalize(EventIssues, "d-ts-ok", issueWithTS, Options{ReceivedAt: baseNow})
	require.NoError(t, err)
	assert.NotContains(t, resFresh.Attributes, "stale")
}

func TestNormalize_EnvelopeAttributeBoundsAllFamilies(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ts := baseNow.Add(-time.Minute).Format(time.RFC3339)

	hugeOwner := strings.Repeat("o", 9*1024)
	hugeRepo := strings.Repeat("r", 9*1024)
	hugeSenderType := strings.Repeat("T", 9*1024)

	baseEnvelope := func(extra map[string]any) []byte {
		m := map[string]any{
			"installation": map[string]any{"id": 10},
			"repository": map[string]any{
				"id":             1,
				"name":           hugeRepo,
				"full_name":      "octo/widgets",
				"default_branch": "main",
				"pushed_at":      baseNow.Add(-time.Minute).Unix(),
				"owner":          map[string]any{"login": hugeOwner, "id": 1},
			},
			"sender": map[string]any{"login": "alice", "id": 2, "type": hugeSenderType},
		}
		for k, v := range extra {
			m[k] = v
		}
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		return raw
	}

	prObj := map[string]any{
		"number": 1, "title": "t", "state": "open", "created_at": ts,
		"base": map[string]any{"ref": "main", "sha": strings.Repeat("1", 40)},
		"head": map[string]any{"ref": "feat", "sha": strings.Repeat("2", 40)},
	}

	cases := []struct {
		event string
		extra map[string]any
	}{
		{EventPullRequest, map[string]any{"action": "opened", "pull_request": prObj}},
		{EventIssues, map[string]any{"action": "opened", "issue": map[string]any{"number": 1, "title": "t", "state": "open", "created_at": ts}}},
		{EventIssueComment, map[string]any{
			"action":  "created",
			"issue":   map[string]any{"number": 1, "title": "t", "state": "open"},
			"comment": map[string]any{"id": 1, "body": "hi", "created_at": ts},
		}},
		{EventPullRequestReview, map[string]any{
			"action":       "submitted",
			"pull_request": prObj,
			"review":       map[string]any{"id": 1, "state": "approved", "submitted_at": ts},
		}},
		{EventPullRequestReviewComment, map[string]any{
			"action":       "created",
			"pull_request": prObj,
			"comment":      map[string]any{"id": 1, "body": "note", "path": "a.go", "created_at": ts},
		}},
		{EventPush, map[string]any{
			"ref":     "refs/heads/main",
			"before":  strings.Repeat("0", 40),
			"after":   strings.Repeat("a", 40),
			"commits": []any{},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.event, func(t *testing.T) {
			res, err := Normalize(tc.event, "d-env-"+tc.event, baseEnvelope(tc.extra), Options{ReceivedAt: baseNow})
			require.NoError(t, err, "oversize envelope attrs must be bounded, not fail ceiling")
			assert.True(t, res.Handled)
			assert.LessOrEqual(t, len(res.Attributes["repo_owner"]), maxLoginBytes)
			assert.LessOrEqual(t, len(res.Attributes["repo_name"]), maxRepoFullNameBytes)
			assert.LessOrEqual(t, len(res.Attributes["sender_type"]), maxSenderTypeBytes)
			assert.LessOrEqual(t, len(res.SenderType), maxSenderTypeBytes)
			assert.True(t, utf8.ValidString(res.Attributes["repo_owner"]))
			assert.True(t, utf8.ValidString(res.Attributes["repo_name"]))
			assert.True(t, utf8.ValidString(res.Attributes["sender_type"]))
		})
	}
}

func TestNormalize_PullRequestRefEscaping(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ts := baseNow.Add(-time.Minute).Format(time.RFC3339)

	makePRPayload := func(event, baseRef, headRef string, extraAttrs map[string]any) []byte {
		prObj := map[string]any{
			"number":     42,
			"title":      "PR ref escaping test",
			"state":      "open",
			"draft":      false,
			"merged":     false,
			"created_at": ts,
			"updated_at": ts,
			"user":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"base":       map[string]any{"ref": baseRef, "sha": strings.Repeat("0", 40)},
			"head": map[string]any{
				"ref":  headRef,
				"sha":  strings.Repeat("a", 40),
				"repo": map[string]any{"full_name": "octo-org/octo-repo"},
			},
		}
		for k, v := range extraAttrs {
			prObj[k] = v
		}
		root := map[string]any{
			"action":       "opened",
			"number":       42,
			"pull_request": prObj,
			"repository":   map[string]any{"id": 1, "name": "octo-repo", "full_name": "octo-org/octo-repo", "default_branch": "main"},
			"sender":       map[string]any{"login": "alice", "id": 3, "type": "User"},
			"installation": map[string]any{"id": 10},
		}
		switch event {
		case EventPullRequestReview:
			root["action"] = "submitted"
			root["review"] = map[string]any{"id": 7, "state": "approved", "submitted_at": ts}
		case EventPullRequestReviewComment:
			root["action"] = "created"
			root["comment"] = map[string]any{"id": 8, "body": "note", "path": "a.go", "created_at": ts}
		}
		raw, err := json.Marshal(root)
		require.NoError(t, err)
		return raw
	}

	t.Run("printable_refs_with_slashes_and_special_chars_unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			baseRef string
			headRef string
		}{
			{"plain", "main", "feat/widget"},
			{"nested_slashes_and_symbols", "release/v1.2+rc-1_final", "users/alice/fix@123~1:test"},
			{"printable_unicode", "main/日本語", "feat/café-🚀"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := Normalize(EventPullRequest, "d-norm-"+tc.name, makePRPayload(EventPullRequest, tc.baseRef, tc.headRef, nil), Options{ReceivedAt: baseNow})
				require.NoError(t, err)
				assert.True(t, res.Handled)
				assert.Equal(t, tc.baseRef, res.Attributes["base_ref"])
				assert.Equal(t, tc.headRef, res.Attributes["head_ref"])
				assert.NotContains(t, res.Attributes, "base_ref_escaped")
				assert.NotContains(t, res.Attributes, "head_ref_escaped")
			})
		}
	})

	t.Run("non_printable_unicode_and_backslashes_escaped_per_field", func(t *testing.T) {
		cases := []struct {
			name        string
			baseRef     string
			headRef     string
			wantBase    string
			wantBaseEsc bool
			wantHead    string
			wantHeadEsc bool
		}{
			{
				name:        "head_zwsp_only",
				baseRef:     "main",
				headRef:     "feat/main\u200b",
				wantBase:    "main",
				wantBaseEsc: false,
				wantHead:    `feat/main\u{200b}`,
				wantHeadEsc: true,
			},
			{
				name:        "base_bidi_only",
				baseRef:     "release/\u202emain",
				headRef:     "feat/clean",
				wantBase:    `release/\u{202e}main`,
				wantBaseEsc: true,
				wantHead:    "feat/clean",
				wantHeadEsc: false,
			},
			{
				name:        "both_zwj_and_c1_control",
				baseRef:     "base/a\u0090b",
				headRef:     "feat/👨\u200d👩",
				wantBase:    `base/a\u{0090}b`,
				wantBaseEsc: true,
				wantHead:    `feat/👨\u{200d}👩`,
				wantHeadEsc: true,
			},
			{
				name:        "escape_character_backslash_doubled",
				baseRef:     `base\branch`,
				headRef:     `feat/a\b\\c`,
				wantBase:    `base\\branch`,
				wantBaseEsc: true,
				wantHead:    `feat/a\\b\\\\c`,
				wantHeadEsc: true,
			},
			{
				name:        "ascii_control_escaped_without_rejection",
				baseRef:     "main\x00",
				headRef:     "feat/line\nbreak",
				wantBase:    `main\u{0000}`,
				wantBaseEsc: true,
				wantHead:    `feat/line\u{000a}break`,
				wantHeadEsc: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, ev := range []string{EventPullRequest, EventPullRequestReview, EventPullRequestReviewComment} {
					res, err := Normalize(ev, "d-"+tc.name+"-"+ev, makePRPayload(ev, tc.baseRef, tc.headRef, nil), Options{ReceivedAt: baseNow})
					require.NoError(t, err, "event=%s", ev)
					assert.True(t, res.Handled)
					assert.Equal(t, tc.wantBase, res.Attributes["base_ref"])
					assert.Equal(t, tc.wantHead, res.Attributes["head_ref"])
					assert.True(t, allPrintable(res.Attributes["base_ref"]))
					assert.True(t, allPrintable(res.Attributes["head_ref"]))
					if tc.wantBaseEsc {
						assert.Equal(t, "true", res.Attributes["base_ref_escaped"])
					} else {
						assert.NotContains(t, res.Attributes, "base_ref_escaped")
					}
					if tc.wantHeadEsc {
						assert.Equal(t, "true", res.Attributes["head_ref_escaped"])
					} else {
						assert.NotContains(t, res.Attributes, "head_ref_escaped")
					}
				}
			})
		}
	})

	t.Run("injectivity_distinct_refs_never_collide", func(t *testing.T) {
		refs := []string{
			"main",
			"main\u200b",
			`main\u{200b}`,
			`main\\u{200b}`,
			"feat/a\u202eb",
			`feat/a\u{202e}b`,
			`feat/a\b`,
			`feat/a\\b`,
		}
		seenHead := make(map[string]string, len(refs))
		seenBase := make(map[string]string, len(refs))
		for i, r := range refs {
			res, err := Normalize(EventPullRequest, fmt.Sprintf("d-inj-%d", i), makePRPayload(EventPullRequest, r, r, nil), Options{ReceivedAt: baseNow})
			require.NoError(t, err)
			gotHead := res.Attributes["head_ref"]
			gotBase := res.Attributes["base_ref"]
			assert.Equal(t, gotHead, gotBase)
			if prev, dup := seenHead[gotHead]; dup {
				t.Fatalf("head_ref collision: %q and %q both mapped to %q", prev, r, gotHead)
			}
			seenHead[gotHead] = r
			if prev, dup := seenBase[gotBase]; dup {
				t.Fatalf("base_ref collision: %q and %q both mapped to %q", prev, r, gotBase)
			}
			seenBase[gotBase] = r
		}
	})

	t.Run("escaped_flags_are_protected_under_attributes_ceiling", func(t *testing.T) {
		// Pin that head_ref_escaped and base_ref_escaped are in the protected set:
		// with no unprotected keys present and protected keys exceeding the ceiling
		// by less than the encoded size of either flag, enforceAttributesCeiling
		// must fail closed with ErrAttributesCeilingExceeded instead of deleting
		// either flag to fit under the limit.
		for _, flag := range []string{"head_ref_escaped", "base_ref_escaped"} {
			t.Run(flag, func(t *testing.T) {
				attrs := map[string]string{
					"provider": "github",
					"head_ref": strings.Repeat("a", DefaultMaxAttributesBytes-60),
					flag:       "true",
				}
				// Ensure encoded JSON exceeds DefaultMaxAttributesBytes by only a few
				// bytes so deleting the ~25-byte flag entry would otherwise bring it
				// under the ceiling.
				for {
					enc, err := encodeCompactJSON(attrs)
					require.NoError(t, err)
					if len(enc) > DefaultMaxAttributesBytes {
						require.Less(t, len(enc)-DefaultMaxAttributesBytes, len(flag)+len(`"":"true",`))
						break
					}
					attrs["head_ref"] += "a"
				}
				err := enforceAttributesCeiling(attrs, DefaultMaxAttributesBytes)
				require.ErrorIs(t, err, ErrAttributesCeilingExceeded)
				assert.Equal(t, "true", attrs[flag])
			})
		}
	})

	t.Run("escaped_ref_growth_exceeding_ceiling_fails_while_printable_4_5kib_accepted", func(t *testing.T) {
		// 900 ZWSP runes (2.7 KiB raw) expand to 7.2 KiB escaped (plus JSON
		// backslash escaping -> >8 KiB) and fail with ErrAttributesCeilingExceeded.
		zwspOverflow := "feat/" + strings.Repeat("\u200b", 900)
		_, err := Normalize(EventPullRequest, "d-zwsp-overflow", makePRPayload(EventPullRequest, "main", zwspOverflow, nil), Options{ReceivedAt: baseNow})
		require.ErrorIs(t, err, ErrAttributesCeilingExceeded)

		// Same check for base_ref.
		_, err = Normalize(EventPullRequest, "d-base-zwsp-overflow", makePRPayload(EventPullRequest, zwspOverflow, "feat/ok", nil), Options{ReceivedAt: baseNow})
		require.ErrorIs(t, err, ErrAttributesCeilingExceeded)

		// A shorter escaped ref that fits under the ceiling is accepted.
		zwspOK := "feat/" + strings.Repeat("\u200b", 200)
		resShort, err := Normalize(EventPullRequest, "d-zwsp-ok", makePRPayload(EventPullRequest, "main", zwspOK, nil), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "true", resShort.Attributes["head_ref_escaped"])

		// A 4.5 KiB printable ref is still accepted without truncation.
		printable4500 := "feat/" + strings.Repeat("a", 4500)
		resPrint, err := Normalize(EventPullRequest, "d-print-4500", makePRPayload(EventPullRequest, "main", printable4500, nil), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, printable4500, resPrint.Attributes["head_ref"])
		assert.NotContains(t, resPrint.Attributes, "head_ref_escaped")
	})
}

func makeCheckSuitePayload(action string, headBranch any, prNumbers []int64, conclusion, updatedAt string) []byte {
	prs := make([]map[string]any, 0, len(prNumbers))
	for _, n := range prNumbers {
		prs = append(prs, map[string]any{"number": n})
	}
	cs := map[string]any{
		"id":            22001100,
		"head_branch":   headBranch,
		"head_sha":      "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
		"status":        "completed",
		"conclusion":    conclusion,
		"html_url":      "https://github.com/octo-org/octo-repo/commit/a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2/checks",
		"pull_requests": prs,
		"app": map[string]any{
			"id":   15368,
			"slug": "github-actions",
			"name": "GitHub Actions",
		},
	}
	if updatedAt != "" {
		cs["updated_at"] = updatedAt
	}
	payload := map[string]any{
		"action":      action,
		"check_suite": cs,
		"repository": map[string]any{
			"id":             1296269,
			"full_name":      "octo-org/octo-repo",
			"name":           "octo-repo",
			"private":        false,
			"default_branch": "main",
			"html_url":       "https://github.com/octo-org/octo-repo",
			"owner":          map[string]any{"id": 100, "login": "octo-org", "type": "Organization"},
		},
		"sender": map[string]any{
			"id":    41898282,
			"login": "github-actions[bot]",
			"type":  "Bot",
		},
		"installation": map[string]any{"id": 987654},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return b
}

func TestNormalize_CheckSuite(t *testing.T) {
	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	freshTS := "2026-05-01T11:30:00Z"

	t.Run("supported_event_flag", func(t *testing.T) {
		assert.True(t, IsSupportedEvent(EventCheckSuite))
		assert.False(t, IsSupportedEvent("check_run"))
	})

	t.Run("completed_pr_subject_attributes_and_lists", func(t *testing.T) {
		raw := makeCheckSuitePayload("completed", "feat/ci", []int64{42, 99}, "success", freshTS)
		res, err := Normalize(EventCheckSuite, "d-cs-pr", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		require.True(t, res.Handled)
		assert.Equal(t, "github.check_suite", res.Type)
		assert.Equal(t, "completed", res.Action)
		assert.Equal(t, "github:octo-org/octo-repo#42", res.Subject)
		assert.Equal(t, "completed", res.Attributes["action"])
		assert.Equal(t, "success", res.Attributes["conclusion"])
		assert.Equal(t, "completed", res.Attributes["status"])
		assert.Equal(t, "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", res.Attributes["head_sha"])
		assert.Equal(t, "feat/ci", res.Attributes["head_branch"])
		assert.NotContains(t, res.Attributes, "head_branch_escaped")
		assert.Equal(t, "github-actions", res.Attributes["app_slug"])
		assert.Equal(t, "true", res.Attributes["is_pull_request"])
		assert.Equal(t, "42", res.Attributes["number"])
		assert.Equal(t, "Bot", res.Attributes["sender_type"])
		assert.Equal(t, []string{"42", "99"}, res.Lists["pull_request_numbers"])
		assert.NotContains(t, res.Attributes, "stale")
		assert.False(t, NeedsPullRequestEnrichment(res.SourceKind, res.Attributes))
	})

	t.Run("completed_fork_empty_pull_requests_uses_branch_subject", func(t *testing.T) {
		raw := makeCheckSuitePayload("completed", "fork-patch-1", nil, "failure", freshTS)
		res, err := Normalize(EventCheckSuite, "d-cs-fork", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		require.True(t, res.Handled)
		assert.Equal(t, "github.check_suite", res.Type)
		assert.Equal(t, "github:octo-org/octo-repo@fork-patch-1", res.Subject)
		assert.Equal(t, "false", res.Attributes["is_pull_request"])
		assert.NotContains(t, res.Attributes, "number")
		assert.Empty(t, res.Lists["pull_request_numbers"])
		assert.False(t, NeedsPullRequestEnrichment(res.SourceKind, res.Attributes))
	})

	t.Run("completed_null_head_branch_falls_back_to_head_sha_subject", func(t *testing.T) {
		raw := makeCheckSuitePayload("completed", nil, nil, "neutral", freshTS)
		res, err := Normalize(EventCheckSuite, "d-cs-detached", raw, Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		require.True(t, res.Handled)
		assert.Equal(t, "github:octo-org/octo-repo@a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", res.Subject)
		assert.Equal(t, "false", res.Attributes["is_pull_request"])
		assert.NotContains(t, res.Attributes, "head_branch")
	})

	t.Run("requested_and_rerequested_return_unhandled", func(t *testing.T) {
		for _, act := range []string{"requested", "rerequested", "REQUESTED", "REREQUESTED"} {
			raw := makeCheckSuitePayload(act, "feat/ci", []int64{42}, "", freshTS)
			res, err := Normalize(EventCheckSuite, "d-cs-"+act, raw, Options{ReceivedAt: baseNow})
			require.NoError(t, err, "action=%s", act)
			assert.False(t, res.Handled, "action=%s must be ignored", act)
			assert.Empty(t, res.Type)
		}
	})

	t.Run("head_branch_escaping_protected_flag_and_subject_hash", func(t *testing.T) {
		// Non-printable Unicode rune (ZWSP) and backslash are escaped injectively.
		zwspBranch := "feat/\u200bci"
		literalBranch := `feat/\u{200b}ci`

		resZWSP, err := Normalize(EventCheckSuite, "d-cs-zwsp", makeCheckSuitePayload("completed", zwspBranch, nil, "success", freshTS), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, `feat/\u{200b}ci`, resZWSP.Attributes["head_branch"])
		assert.Equal(t, "true", resZWSP.Attributes["head_branch_escaped"])
		assert.LessOrEqual(t, len(resZWSP.Subject), MaxSubjectBytes)
		assert.True(t, allPrintable(resZWSP.Subject))
		assert.Contains(t, resZWSP.Subject, "~")

		resLit, err := Normalize(EventCheckSuite, "d-cs-lit", makeCheckSuitePayload("completed", literalBranch, nil, "success", freshTS), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, `feat/\\u{200b}ci`, resLit.Attributes["head_branch"])
		assert.Equal(t, "true", resLit.Attributes["head_branch_escaped"])
		assert.NotEqual(t, resZWSP.Attributes["head_branch"], resLit.Attributes["head_branch"], "escaping must be injective")

		// Long printable head_branch (>256 bytes) triggers push-style subject hashing.
		longBranch := "feat/" + strings.Repeat("b", 300)
		resLong, err := Normalize(EventCheckSuite, "d-cs-long", makeCheckSuitePayload("completed", longBranch, nil, "success", freshTS), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, formatPushSubject("octo-org/octo-repo", longBranch), resLong.Subject)
		assert.LessOrEqual(t, len(resLong.Subject), MaxSubjectBytes)
		assert.Contains(t, resLong.Subject, "~")
		assert.Equal(t, longBranch, resLong.Attributes["head_branch"])
		assert.NotContains(t, resLong.Attributes, "head_branch_escaped")
	})

	t.Run("head_branch_attributes_ceiling_fails_closed_and_protects_escaped_flag", func(t *testing.T) {
		zwspOverflow := "feat/" + strings.Repeat("\u200b", 900)
		_, err := Normalize(EventCheckSuite, "d-cs-ceiling", makeCheckSuitePayload("completed", zwspOverflow, nil, "success", freshTS), Options{ReceivedAt: baseNow})
		require.ErrorIs(t, err, ErrAttributesCeilingExceeded)

		// Verify head_branch_escaped is protected and never dropped before failing.
		attrs := map[string]string{
			"provider":            "github",
			"event":               EventCheckSuite,
			"action":              "completed",
			"head_branch":         strings.Repeat("a", DefaultMaxAttributesBytes),
			"head_branch_escaped": "true",
		}
		err = enforceAttributesCeiling(attrs, DefaultMaxAttributesBytes)
		require.ErrorIs(t, err, ErrAttributesCeilingExceeded)
		assert.Equal(t, "true", attrs["head_branch_escaped"])
	})

	t.Run("freshness_stale_and_missing_timestamp_fail_closed", func(t *testing.T) {
		staleTS := baseNow.Add(-StaleThreshold - time.Minute).Format(time.RFC3339)
		resStale, err := Normalize(EventCheckSuite, "d-cs-stale", makeCheckSuitePayload("completed", "feat/ci", []int64{42}, "success", staleTS), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "true", resStale.Attributes["stale"])

		resMissingTS, err := Normalize(EventCheckSuite, "d-cs-no-ts", makeCheckSuitePayload("completed", "feat/ci", []int64{42}, "success", ""), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "true", resMissingTS.Attributes["stale"])
		assert.Equal(t, baseNow, resMissingTS.OccurredAt)
	})

	t.Run("html_url_synthesized_when_absent_or_empty_and_preserved_when_present", func(t *testing.T) {
		sha1 := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
		sha256Hex := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

		makeWithRepoAndCS := func(repoFullName string, csOverrides map[string]any) []byte {
			cs := map[string]any{
				"id":            22001100,
				"head_branch":   "feat/ci",
				"head_sha":      sha1,
				"status":        "completed",
				"conclusion":    "success",
				"pull_requests": []map[string]any{{"number": 42}},
				"app":           map[string]any{"id": 15368, "slug": "github-actions"},
				"updated_at":    freshTS,
			}
			for k, v := range csOverrides {
				cs[k] = v
			}
			b, err := json.Marshal(map[string]any{
				"action":      "completed",
				"check_suite": cs,
				"repository": map[string]any{
					"id":             1296269,
					"full_name":      repoFullName,
					"name":           "octo-repo",
					"private":        false,
					"default_branch": "main",
					"html_url":       "https://github.com/octo-org/octo-repo",
					"owner":          map[string]any{"id": 100, "login": "octo-org", "type": "Organization"},
				},
				"sender":       map[string]any{"id": 41898282, "login": "github-actions[bot]", "type": "Bot"},
				"installation": map[string]any{"id": 987654},
			})
			require.NoError(t, err)
			return b
		}
		makeWithCS := func(csOverrides map[string]any) []byte {
			return makeWithRepoAndCS("octo-org/octo-repo", csOverrides)
		}

		// Absent check_suite.html_url (real GitHub payload) synthesizes the commit checks URL.
		resAbsent, err := Normalize(EventCheckSuite, "d-cs-no-url", makeWithCS(nil), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/octo-org/octo-repo/commit/"+sha1+"/checks", resAbsent.Attributes["html_url"])

		// Empty string check_suite.html_url also triggers the fallback.
		resEmpty, err := Normalize(EventCheckSuite, "d-cs-empty-url", makeWithCS(map[string]any{"html_url": ""}), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/octo-org/octo-repo/commit/"+sha1+"/checks", resEmpty.Attributes["html_url"])

		// 64-char SHA-256 hex head_sha is also accepted by isGitSHAHex.
		resSHA256, err := Normalize(EventCheckSuite, "d-cs-sha256", makeWithCS(map[string]any{"head_sha": sha256Hex}), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/octo-org/octo-repo/commit/"+sha256Hex+"/checks", resSHA256.Attributes["html_url"])

		// Explicit check_suite.html_url wins over synthesis.
		explicit := "https://github.com/octo-org/octo-repo/runs/999"
		resExplicit, err := Normalize(EventCheckSuite, "d-cs-explicit-url", makeWithCS(map[string]any{"html_url": explicit}), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, explicit, resExplicit.Attributes["html_url"])

		// Non-hex or wrong-length head_sha suppresses synthesis (html_url stays absent).
		for _, badSHA := range []string{
			"not-a-hex-sha",
			"deadbeef",
			"A1B2C3D4E5F6A1B2C3D4E5F6A1B2C3D4E5F6A1B2",
			"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1bz",
			"../../../../etc/passwd000000000000000000",
		} {
			resBad, err := Normalize(EventCheckSuite, "d-cs-bad-sha", makeWithCS(map[string]any{"head_sha": badSHA}), Options{ReceivedAt: baseNow})
			require.NoError(t, err, "head_sha=%q", badSHA)
			assert.NotContains(t, resBad.Attributes, "html_url", "head_sha=%q must not synthesize html_url", badSHA)
		}

		// Malformed repoFullName passed to normalizeCheckSuite suppresses synthesis.
		for _, badRepo := range []string{
			"",
			"noslash",
			"a/b/c",
			"../octo-repo",
			"octo-org/..",
			"octo-org/repo with space",
		} {
			root := map[string]any{
				"check_suite": map[string]any{
					"head_sha":   sha1,
					"status":     "completed",
					"conclusion": "success",
				},
			}
			attrs := map[string]string{}
			lists := map[string][]string{}
			_, _, _, _, err := normalizeCheckSuite(root, badRepo, attrs, lists)
			require.NoError(t, err, "repo=%q", badRepo)
			assert.NotContains(t, attrs, "html_url", "repo=%q must not synthesize html_url", badRepo)
		}

		// Owner or repo segments containing characters outside [A-Za-z0-9._-]
		// (e.g. '?', '%', '#', '\') pass parseOwnerRepo but must suppress
		// html_url synthesis.
		for _, unsafeRepo := range []string{
			"octo-org/octo-repo?x=1",
			"octo-org/octo-repo%2fname",
			"octo-org/octo-repo#frag",
			`octo\org/octo-repo`,
		} {
			resUnsafe, err := Normalize(EventCheckSuite, "d-cs-unsafe-repo", makeWithRepoAndCS(unsafeRepo, nil), Options{ReceivedAt: baseNow})
			require.NoError(t, err, "repo=%q", unsafeRepo)
			assert.NotContains(t, resUnsafe.Attributes, "html_url", "repo=%q must not synthesize html_url", unsafeRepo)
		}

		// Owner and repo segments containing '.', '_' and '-' still synthesize html_url.
		validPunctRepo := "octo.org_1-a/octo.repo_2-b"
		resPunct, err := Normalize(EventCheckSuite, "d-cs-punct-repo", makeWithRepoAndCS(validPunctRepo, nil), Options{ReceivedAt: baseNow})
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/"+validPunctRepo+"/commit/"+sha1+"/checks", resPunct.Attributes["html_url"])
	})
}
