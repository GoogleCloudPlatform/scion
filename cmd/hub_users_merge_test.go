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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAdminUsersMergeService struct {
	hubclient.UserService
	usersList    []hubclient.User
	identities   map[string][]hubclient.LinkedIdentity
	previewResp  *hubclient.UserMergePreviewResponse
	previewErr   error
	commitResp   *hubclient.UserMergeCommitResponse
	commitErr    error
	mergesResp   *hubclient.ListUserMergesResponse
	previewCalls int
	commitCalls  int
	lastCommit   *hubclient.AdminUserMergeCommitRequest
}

func (f *fakeAdminUsersMergeService) List(_ context.Context, _ *hubclient.ListUsersOptions) (*hubclient.ListUsersResponse, error) {
	return &hubclient.ListUsersResponse{Users: f.usersList}, nil
}

func (f *fakeAdminUsersMergeService) AdminListUserIdentities(_ context.Context, userID string) (*hubclient.ListIdentitiesResponse, error) {
	return &hubclient.ListIdentitiesResponse{Identities: f.identities[userID]}, nil
}

func (f *fakeAdminUsersMergeService) AdminPreviewUserMerge(_ context.Context, _ *hubclient.AdminUserMergePreviewRequest) (*hubclient.UserMergePreviewResponse, error) {
	f.previewCalls++
	if f.previewErr != nil {
		return nil, f.previewErr
	}
	return f.previewResp, nil
}

func (f *fakeAdminUsersMergeService) AdminCommitUserMerge(_ context.Context, req *hubclient.AdminUserMergeCommitRequest) (*hubclient.UserMergeCommitResponse, error) {
	f.commitCalls++
	f.lastCommit = req
	if f.commitErr != nil {
		return nil, f.commitErr
	}
	return f.commitResp, nil
}

func (f *fakeAdminUsersMergeService) AdminListUserMerges(_ context.Context, _ *hubclient.ListUserMergesOptions) (*hubclient.ListUserMergesResponse, error) {
	return f.mergesResp, nil
}

func TestHubUsersMerge_CLIModeAndWindowsGate(t *testing.T) {
	paths := []string{
		"hub.users.identities",
		"hub.users.merge",
		"hub.users.merges",
	}
	for _, p := range paths {
		require.NotNil(t, resolveCommandPath(rootCmd, p), "%s must be registered", p)
		assert.False(t, agentAllowed[p], "%s must be human-only (absent from agentAllowed)", p)
		assert.False(t, hubProfileAllowed[p], "%s must be absent from hubProfileAllowed", p)
		assert.True(t, windowsAllowed[p], "%s must be allowed on Windows", p)
	}

	hubReal := resolveCommandPath(rootCmd, "hub")
	require.NotNil(t, hubReal)

	humanRoot := &cobra.Command{Use: "scion"}
	humanRoot.AddCommand(cloneCommandShape(hubReal))
	applyModeRestrictions(humanRoot, ModeHuman)
	for _, p := range paths {
		assert.NotNil(t, resolveCommandPath(humanRoot, p), "human mode keeps %s", p)
	}

	agentRoot := &cobra.Command{Use: "scion"}
	agentRoot.AddCommand(cloneCommandShape(hubReal))
	applyModeRestrictions(agentRoot, ModeAgent)
	for _, p := range paths {
		assert.Nil(t, resolveCommandPath(agentRoot, p), "agent mode removes %s", p)
	}
}

func TestAdminListUserIdentities(t *testing.T) {
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	svc := &fakeAdminUsersMergeService{
		usersList: []hubclient.User{
			{ID: "u-alice", Email: "alice@company.com"},
		},
		identities: map[string][]hubclient.LinkedIdentity{
			"u-alice": {
				{ID: "id-1", Provider: "google", Email: "alice@company.com", HostedDomain: "company.com", IsPrimary: true, CreatedAt: now},
				{ID: "id-2", Provider: "google", Email: "alice@gmail.com", CreatedAt: now},
			},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, adminListUserIdentities(context.Background(), &buf, svc, "alice@company.com", false))
	assert.Contains(t, buf.String(), "alice@company.com")
	assert.Contains(t, buf.String(), "alice@gmail.com")

	buf.Reset()
	require.NoError(t, adminListUserIdentities(context.Background(), &buf, svc, "u-alice", true))
	var decoded hubclient.ListIdentitiesResponse
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	require.Len(t, decoded.Identities, 2)

	err := adminListUserIdentities(context.Background(), &buf, svc, "nobody@example.com", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no user found")
}

func TestRunAdminUserMerge_Validation(t *testing.T) {
	svc := &fakeAdminUsersMergeService{
		usersList: []hubclient.User{
			{ID: "u-1", Email: "a@example.com"},
			{ID: "u-2", Email: "b@example.com"},
		},
	}

	cases := []struct {
		name string
		opts hubUsersMergeOptions
		want string
	}{
		{
			name: "dry-run and commit conflict",
			opts: hubUsersMergeOptions{Source: "u-1", Target: "u-2", DryRun: true, Commit: true},
			want: "cannot be used together",
		},
		{
			name: "missing target",
			opts: hubUsersMergeOptions{Source: "u-1"},
			want: "both --source and --target",
		},
		{
			name: "mixed positional and flags",
			opts: hubUsersMergeOptions{Source: "u-1", Args: []string{"u-1", "u-2"}},
			want: "not both",
		},
		{
			name: "invalid conflict policy",
			opts: hubUsersMergeOptions{Source: "u-1", Target: "u-2", ConflictPolicy: "drop_both"},
			want: "invalid conflict policy",
		},
		{
			name: "invalid conflict override",
			opts: hubUsersMergeOptions{Source: "u-1", Target: "u-2", Conflicts: []string{"badformat"}},
			want: "invalid --conflict",
		},
		{
			name: "conflict policy with preview-hash",
			opts: hubUsersMergeOptions{Source: "u-1", Target: "u-2", Commit: true, PreviewHash: "abc", ConflictPolicy: "rename_source"},
			want: "cannot be combined with --preview-hash",
		},
		{
			name: "same user",
			opts: hubUsersMergeOptions{Source: "u-1", Target: "u-1"},
			want: "must differ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := runAdminUserMerge(context.Background(), &buf, svc, tc.opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestRunAdminUserMerge_DryRunAndCommit(t *testing.T) {
	origTerm := usersMergeIsTerminal
	origConfirm := usersMergeConfirm
	t.Cleanup(func() {
		usersMergeIsTerminal = origTerm
		usersMergeConfirm = origConfirm
	})

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	basePreview := &hubclient.UserMergePreviewResponse{
		Source: hubclient.UserMergeSummary{ID: "u-src", Email: "alice@gmail.com", Role: "member", Status: "active"},
		Target: hubclient.UserMergeSummary{ID: "u-tgt", Email: "alice@company.com", Role: "member", Status: "active"},
		CountsByCategory: hubclient.UserMergeCategoryCounts{
			Identities: 1,
			Agents:     3,
			Secrets:    2,
		},
		KeyConflicts: []hubclient.UserMergeKeyConflict{
			{Category: "secret", Key: "API_KEY", DefaultResolution: hubclient.UserMergeConflictKeepTarget},
			{Category: "env", Key: "FOO", DefaultResolution: hubclient.UserMergeConflictKeepTarget},
		},
		SingleRowConflicts: []hubclient.UserMergeSingleRowConflict{
			{Table: "user_exec_containers", SourceActive: true, Warning: "source exec container will be dropped"},
		},
		AdminPromotionExpected: true,
		PreviewHash:            "hash-123",
		ExpiresAt:              now.Add(10 * time.Minute),
	}

	t.Run("dry-run prints summary, conflicts, hash, and promotion warning", func(t *testing.T) {
		svc := &fakeAdminUsersMergeService{
			usersList: []hubclient.User{
				{ID: "u-src", Email: "alice@gmail.com"},
				{ID: "u-tgt", Email: "alice@company.com"},
			},
			previewResp: basePreview,
		}
		var buf bytes.Buffer
		require.NoError(t, runAdminUserMerge(context.Background(), &buf, svc, hubUsersMergeOptions{
			Source: "alice@gmail.com",
			Target: "alice@company.com",
			DryRun: true,
		}))
		out := buf.String()
		assert.Equal(t, 1, svc.previewCalls)
		assert.Equal(t, 0, svc.commitCalls)
		assert.Contains(t, out, "hash-123")
		assert.Contains(t, out, "WARNING: Committing this merge will promote the target user to Hub admin")
		assert.Contains(t, out, "API_KEY")
		assert.Contains(t, out, "user_exec_containers")
	})

	t.Run("commit blocks when source has running agents", func(t *testing.T) {
		blocked := *basePreview
		blocked.RunningAgentIDs = []string{"agent-1", "agent-2"}
		svc := &fakeAdminUsersMergeService{previewResp: &blocked}
		var buf bytes.Buffer
		err := runAdminUserMerge(context.Background(), &buf, svc, hubUsersMergeOptions{
			Source: "u-src",
			Target: "u-tgt",
			Commit: true,
			Yes:    true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "running agent(s)")
		assert.Equal(t, 0, svc.commitCalls)
	})

	t.Run("commit non-TTY without --yes refuses without committing", func(t *testing.T) {
		usersMergeIsTerminal = func() bool { return false }
		svc := &fakeAdminUsersMergeService{previewResp: basePreview}
		var buf bytes.Buffer
		err := runAdminUserMerge(context.Background(), &buf, svc, hubUsersMergeOptions{
			Source: "u-src",
			Target: "u-tgt",
			Commit: true,
		})
		require.ErrorIs(t, err, errMergeCommitNeedsConfirmation)
		assert.Equal(t, 0, svc.commitCalls)
	})

	t.Run("commit with --yes applies conflict policy and explicit overrides", func(t *testing.T) {
		usersMergeIsTerminal = func() bool { return false }
		svc := &fakeAdminUsersMergeService{
			previewResp: basePreview,
			commitResp: &hubclient.UserMergeCommitResponse{
				MergeID:       "merge-99",
				SourceUserID:  "u-src",
				TargetUserID:  "u-tgt",
				Mode:          "admin",
				PreviewHash:   "hash-123",
				AdminPromoted: true,
				Manifest: &hubclient.UserMergeManifest{
					Moved: map[string]int{"agents": 3},
				},
				MergedAt: now,
			},
		}
		var buf bytes.Buffer
		require.NoError(t, runAdminUserMerge(context.Background(), &buf, svc, hubUsersMergeOptions{
			Args:           []string{"u-src", "u-tgt"},
			Commit:         true,
			ConflictPolicy: "rename-source",
			Conflicts:      []string{"env:FOO=keep-target"},
			Yes:            true,
		}))
		assert.Equal(t, 1, svc.previewCalls)
		assert.Equal(t, 1, svc.commitCalls)
		require.NotNil(t, svc.lastCommit)
		assert.Equal(t, "hash-123", svc.lastCommit.PreviewHash)
		assert.Equal(t, hubclient.UserMergeConflictRenameSource, svc.lastCommit.ConflictResolutions["secret:API_KEY"])
		assert.Equal(t, hubclient.UserMergeConflictKeepTarget, svc.lastCommit.ConflictResolutions["env:FOO"])
		assert.Contains(t, buf.String(), "merge-99")
		assert.Contains(t, buf.String(), "promoted to Hub admin")
	})

	t.Run("commit with explicit --preview-hash skips preview", func(t *testing.T) {
		usersMergeIsTerminal = func() bool { return false }
		svc := &fakeAdminUsersMergeService{
			commitResp: &hubclient.UserMergeCommitResponse{
				MergeID:      "merge-100",
				SourceUserID: "u-src",
				TargetUserID: "u-tgt",
				Mode:         "admin",
				PreviewHash:  "precomputed-hash",
				MergedAt:     now,
			},
		}
		var buf bytes.Buffer
		require.NoError(t, runAdminUserMerge(context.Background(), &buf, svc, hubUsersMergeOptions{
			Source:      "u-src",
			Target:      "u-tgt",
			Commit:      true,
			PreviewHash: "precomputed-hash",
			Yes:         true,
			JSON:        true,
		}))
		assert.Equal(t, 0, svc.previewCalls)
		assert.Equal(t, 1, svc.commitCalls)
		var decoded hubclient.UserMergeCommitResponse
		require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
		assert.Equal(t, "merge-100", decoded.MergeID)
	})
}

func TestAdminListUserMerges(t *testing.T) {
	now := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	svc := &fakeAdminUsersMergeService{
		mergesResp: &hubclient.ListUserMergesResponse{
			Merges: []hubclient.UserMergeRecord{
				{
					ID:                  "m-1",
					SourceUserID:        "u-src",
					TargetUserID:        "u-tgt",
					Mode:                "admin",
					Status:              "completed",
					SourceEmailSnapshot: "alice@gmail.com",
					TargetEmailSnapshot: "alice@company.com",
					MergedAt:            now,
				},
			},
			NextCursor: "cur-2",
			TotalCount: 1,
		},
	}

	var buf bytes.Buffer
	require.NoError(t, adminListUserMerges(context.Background(), &buf, svc, &hubclient.ListUserMergesOptions{Limit: 10}, false))
	out := buf.String()
	assert.Contains(t, out, "m-1")
	assert.Contains(t, out, "alice@gmail.com")
	assert.Contains(t, out, "alice@company.com")
	assert.Contains(t, out, "Next cursor: cur-2")

	buf.Reset()
	require.NoError(t, adminListUserMerges(context.Background(), &buf, svc, nil, true))
	var decoded hubclient.ListUserMergesResponse
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	require.Len(t, decoded.Merges, 1)
	assert.Equal(t, "m-1", decoded.Merges[0].ID)
}
