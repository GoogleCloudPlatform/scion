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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func newLabelPatchTestProject(t *testing.T, s store.Store, projectLabels map[string]string) *store.Project {
	t.Helper()
	p := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Label Patch Test",
		Slug:      "label-patch-" + api.NewShortID(),
		GitRemote: "github.com/org/repo",
		Labels:    projectLabels,
	}
	require.NoError(t, s.CreateProject(context.Background(), p))
	return p
}

func TestUpdateProject_LabelsMergeSemantics(t *testing.T) {
	ctx := context.Background()

	t.Run("partial PATCH preserves existing user, git-source, and system labels", func(t *testing.T) {
		srv, s := testServer(t)
		longCloneURL := "https://github.com/very-long-organization-name-exceeding-63-chars/repository-name-with-extra-segments.git"
		longSourceURL := "https://github.com/very-long-organization-name-exceeding-63-chars/repository-name-with-extra-segments"
		require.Greater(t, len(longCloneURL), labels.MaxValueLen)
		require.Greater(t, len(longSourceURL), labels.MaxValueLen)

		p := newLabelPatchTestProject(t, s, map[string]string{
			"team":                   "core",
			"env":                    "staging",
			store.LabelCloneURL:      longCloneURL,
			store.LabelSourceURL:     longSourceURL,
			store.LabelDefaultBranch: "main",
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelTemplate:      "true",
		})

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{
				"env":                    "prod",
				"added":                  "yes",
				store.LabelDefaultBranch: "develop",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "core", got.Labels["team"], "omitted user label must be preserved")
		assert.Equal(t, "prod", got.Labels["env"], "patched user label must be updated")
		assert.Equal(t, "yes", got.Labels["added"], "new user label must be added")
		assert.Equal(t, longCloneURL, got.Labels[store.LabelCloneURL], "long clone-url must be preserved")
		assert.Equal(t, longSourceURL, got.Labels[store.LabelSourceURL], "long source-url must be preserved")
		assert.Equal(t, "develop", got.Labels[store.LabelDefaultBranch], "default-branch must be updated")
		assert.Equal(t, store.WorkspaceModePerAgent, got.Labels[store.LabelWorkspaceMode])
		assert.Equal(t, store.ProjectOriginHub, got.Labels[store.LabelProjectOrigin])
		assert.Equal(t, "true", got.Labels[store.LabelTemplate])
	})

	t.Run("JSON null deletes user key while keeping others", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, map[string]string{
			"team": "core",
			"env":  "staging",
		})

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{
				"env":     nil,
				"unknown": nil, // deleting unknown key is a no-op
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "core", got.Labels["team"])
		_, hasEnv := got.Labels["env"]
		assert.False(t, hasEnv, "null value must delete key")
	})

	t.Run("empty string preserves marker label for user keys", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, map[string]string{"team": "core"})

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"marker": ""},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		val, ok := got.Labels["marker"]
		assert.True(t, ok, "empty string marker label must be stored, not deleted")
		assert.Equal(t, "", val)
		assert.Equal(t, "core", got.Labels["team"])
	})

	t.Run("default-branch cleared by JSON null, empty string, and whitespace", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  any
		}{
			{"json null", nil},
			{"empty string", ""},
			{"whitespace only", "   "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{
					store.LabelDefaultBranch: "develop",
					"team":                   "core",
				})

				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{store.LabelDefaultBranch: tc.val},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				_, hasBranch := got.Labels[store.LabelDefaultBranch]
				assert.False(t, hasBranch, "default-branch should be deleted")
				assert.Equal(t, "core", got.Labels["team"])
			})
		}
	})

	t.Run("omitted labels, top-level null, and empty object leave stored labels untouched", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body map[string]any
		}{
			{"omitted labels", map[string]any{"name": "Renamed"}},
			{"top-level labels null", map[string]any{"labels": nil}},
			{"empty labels object", map[string]any{"labels": map[string]any{}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{
					"team":                   "core",
					store.LabelDefaultBranch: "develop",
				})

				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, tc.body)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				assert.Equal(t, "core", got.Labels["team"])
				assert.Equal(t, "develop", got.Labels[store.LabelDefaultBranch])
			})
		}
	})

	t.Run("deleting last remaining label clears labels cleanly", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, map[string]string{"only": "one"})

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"only": nil},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Empty(t, got.Labels)
	})
}

func TestUpdateProject_ProtectedLabels(t *testing.T) {
	ctx := context.Background()

	protectedCases := []struct {
		key      string
		stored   string
		newValue string
	}{
		{store.LabelWorkspaceMode, store.WorkspaceModePerAgent, store.WorkspaceModeShared},
		{store.LabelProjectOrigin, store.ProjectOriginHub, store.ProjectOriginLinked},
		{store.LabelTemplate, "true", "false"},
		{store.LabelSystemProject, "true", "false"},
		{store.LabelGlobalProject, "true", "false"},
		{"scion.io/custom-marker", "v1", "v2"},
	}

	for _, tc := range protectedCases {
		t.Run(tc.key, func(t *testing.T) {
			t.Run("change rejected", func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{tc.key: tc.stored, "team": "a"})
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{tc.key: tc.newValue},
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				assert.Equal(t, tc.stored, got.Labels[tc.key])
			})

			t.Run("delete via null rejected", func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{tc.key: tc.stored, "team": "a"})
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{tc.key: nil},
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				assert.Equal(t, tc.stored, got.Labels[tc.key])
			})

			t.Run("add when absent rejected", func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{"team": "a"})
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{tc.key: tc.stored},
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				_, has := got.Labels[tc.key]
				assert.False(t, has)
			})

			t.Run("delete when absent rejected", func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{"team": "a"})
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{tc.key: nil},
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			})

			t.Run("echo unchanged allowed", func(t *testing.T) {
				srv, s := testServer(t)
				p := newLabelPatchTestProject(t, s, map[string]string{tc.key: tc.stored, "team": "a"})
				rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
					"labels": map[string]any{tc.key: tc.stored, "team": "b"},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				got, err := s.GetProject(ctx, p.ID)
				require.NoError(t, err)
				assert.Equal(t, tc.stored, got.Labels[tc.key])
				assert.Equal(t, "b", got.Labels["team"])
			})
		})
	}
}

func TestUpdateProject_LabelsValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("empty key rejected", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"": "val"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("key exceeding MaxKeyLen rejected", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)
		longKey := strings.Repeat("k", labels.MaxKeyLen+1)
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{longKey: "val"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("value exceeding MaxValueLen rejected for user key", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)
		longVal := strings.Repeat("v", labels.MaxValueLen+1)
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"team": longVal},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("non-printable ASCII in key or value rejected", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"bad\nkey": "ok"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"team": "bad\x00val"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("user label count cap enforced without counting system or git-source labels", func(t *testing.T) {
		srv, s := testServer(t)
		initial := map[string]string{
			store.LabelCloneURL:      "https://github.com/very-long-organization-name-exceeding-63-chars/repository.git",
			store.LabelSourceURL:     "https://github.com/very-long-organization-name-exceeding-63-chars/repository",
			store.LabelDefaultBranch: "main",
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelProjectOrigin: store.ProjectOriginHub,
			store.LabelTemplate:      "true",
		}
		for i := 0; i < labels.MaxLabels; i++ {
			initial[fmt.Sprintf("k%02d", i)] = "v"
		}
		p := newLabelPatchTestProject(t, s, initial)

		// Updating an existing user label at the cap succeeds.
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"k00": "updated"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Adding a 17th user label is rejected.
		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"k_over_cap": "v"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		_, hasOver := got.Labels["k_over_cap"]
		assert.False(t, hasOver)
	})

	t.Run("oversized clone-url and source-url rejected", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)
		huge := "https://github.com/org/" + strings.Repeat("a", 2048) + ".git"

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{store.LabelCloneURL: huge},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{store.LabelSourceURL: huge},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("non-printable ASCII in source-url rejected", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, nil)
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{store.LabelSourceURL: "https://github.com/org/repo\x00evil"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})
}

func TestUpdateProject_DefaultBranchValidation(t *testing.T) {
	ctx := context.Background()

	validBranches := []string{
		"main",
		"develop",
		"release/v1.2",
		"feature_foo-bar.1",
		strings.Repeat("a", 200),
	}
	for _, br := range validBranches {
		name := br
		if len(name) > 24 {
			name = "len-200"
		}
		t.Run("valid/"+name, func(t *testing.T) {
			srv, s := testServer(t)
			p := newLabelPatchTestProject(t, s, nil)
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
				"labels": map[string]any{store.LabelDefaultBranch: br},
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			got, err := s.GetProject(ctx, p.ID)
			require.NoError(t, err)
			assert.Equal(t, br, got.Labels[store.LabelDefaultBranch])
		})
	}

	invalidBranches := []struct {
		name  string
		value string
	}{
		{"git option injection upload-pack", "--upload-pack=touch /tmp/pwned"},
		{"leading dash", "-foo"},
		{"dotdot", "a..b"},
		{"reflog syntax", "main@{0}"},
		{"double slash", "a//b"},
		{"space", "my branch"},
		{"newline", "main\nevil"},
		{"trailing slash", "foo/"},
		{"trailing dot", "foo."},
		{"trailing lock", "foo.lock"},
		{"dot component", "a/.hidden"},
		{"reserved HEAD", "HEAD"},
		{"40-char hex", strings.Repeat("a", 40)},
		{"64-char hex", strings.Repeat("f", 64)},
		{"over 200 chars", strings.Repeat("b", 201)},
	}

	for _, tc := range invalidBranches {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			p := newLabelPatchTestProject(t, s, map[string]string{store.LabelDefaultBranch: "main"})

			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
				"labels": map[string]any{store.LabelDefaultBranch: tc.value},
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			if len(tc.value) > 4 && tc.value != "HEAD" {
				assert.NotContains(t, rec.Body.String(), tc.value, "error body must not echo rejected branch value")
			}

			got, err := s.GetProject(ctx, p.ID)
			require.NoError(t, err)
			assert.Equal(t, "main", got.Labels[store.LabelDefaultBranch], "rejected PATCH must not modify stored branch")
		})
	}

	t.Run("unchanged legacy invalid default-branch does not block unrelated edits", func(t *testing.T) {
		srv, s := testServer(t)
		p := newLabelPatchTestProject(t, s, map[string]string{
			store.LabelDefaultBranch: "bad..legacy",
			"team":                   "a",
		})
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"team": "b"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "b", got.Labels["team"])
		assert.Equal(t, "bad..legacy", got.Labels[store.LabelDefaultBranch])
	})

	t.Run("createProject rejects invalid default-branch", func(t *testing.T) {
		srv, _ := testServer(t)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:      "Bad Branch Create",
			GitRemote: "https://github.com/org/repo.git",
			Labels: map[string]string{
				store.LabelDefaultBranch: "--upload-pack=touch /tmp/pwned",
			},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "--upload-pack")
	})

	t.Run("registerProject rejects invalid default-branch", func(t *testing.T) {
		srv, _ := testServer(t)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
			Name:      "Bad Branch Register",
			GitRemote: "https://github.com/org/repo.git",
			Labels: map[string]string{
				store.LabelDefaultBranch: "--upload-pack=touch /tmp/pwned",
			},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "--upload-pack")
	})
}

func TestUpdateProject_LabelsAuthorization(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	p := newLabelPatchTestProject(t, s, map[string]string{
		store.LabelDefaultBranch: "main",
		"team":                   "core",
	})

	createUserWithProjectRole := func(name, roleName string) *store.User {
		t.Helper()
		u := &store.User{
			ID:          api.NewUUID(),
			Email:       name + "@example.com",
			DisplayName: name,
			Role:        store.UserRoleMember,
			Status:      "active",
		}
		require.NoError(t, s.CreateUser(ctx, u))
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          p.ID,
		})
		require.NoError(t, err)
		return u
	}

	viewer := createUserWithProjectRole("viewer", "project-viewer")
	member := createUserWithProjectRole("member", "project-member")
	admin := createUserWithProjectRole("admin", "project-admin")
	owner := createUserWithProjectRole("owner", "project-owner")

	for _, tc := range []struct {
		name     string
		user     *store.User
		wantCode int
	}{
		{"project-viewer refused", viewer, http.StatusForbidden},
		{"project-member refused", member, http.StatusForbidden},
		{"project-admin allowed", admin, http.StatusOK},
		{"project-owner allowed", owner, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetBranch := "branch-" + tc.user.DisplayName
			rec := doRequestAsUser(t, srv, tc.user, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
				"labels": map[string]any{store.LabelDefaultBranch: targetBranch},
			})
			assert.Equal(t, tc.wantCode, rec.Code, rec.Body.String())

			got, err := s.GetProject(ctx, p.ID)
			require.NoError(t, err)
			if tc.wantCode == http.StatusOK {
				assert.Equal(t, targetBranch, got.Labels[store.LabelDefaultBranch])
			} else {
				assert.NotEqual(t, targetBranch, got.Labels[store.LabelDefaultBranch])
			}
		})
	}
}

func runConcurrentLabelPatchTest(t *testing.T, srv *Server, s store.Store) {
	t.Helper()
	ctx := context.Background()

	initialLabels := map[string]string{
		"seed":                   "keep",
		store.LabelDefaultBranch: "main",
	}
	const workers = 6
	for i := 0; i < workers; i++ {
		initialLabels[fmt.Sprintf("del-%d", i)] = fmt.Sprintf("old-%d", i)
	}
	p := newLabelPatchTestProject(t, s, initialLabels)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan string, workers*2)

	// Concurrently add disjoint keys and delete pre-existing keys; under
	// READ COMMITTED without SELECT FOR UPDATE, writers overwrite each other
	// and resurrect deleted keys.
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			<-start
			key := fmt.Sprintf("worker-%d", idx)
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
				"labels": map[string]any{key: fmt.Sprintf("val-%d", idx)},
			})
			if rec.Code != http.StatusOK {
				errs <- fmt.Sprintf("add worker %d got %d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			<-start
			key := fmt.Sprintf("del-%d", idx)
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
				"labels": map[string]any{key: nil},
			})
			if rec.Code != http.StatusOK {
				errs <- fmt.Sprintf("del worker %d got %d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	got, err := s.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "keep", got.Labels["seed"])
	assert.Equal(t, "main", got.Labels[store.LabelDefaultBranch])
	for i := 0; i < workers; i++ {
		addKey := fmt.Sprintf("worker-%d", i)
		assert.Equal(t, fmt.Sprintf("val-%d", i), got.Labels[addKey], "concurrent PATCH lost label %s", addKey)
		delKey := fmt.Sprintf("del-%d", i)
		_, stillPresent := got.Labels[delKey]
		assert.False(t, stillPresent, "concurrent PATCH resurrected deleted label %s", delKey)
	}
}

func TestUpdateProject_ConcurrentLabelPatches(t *testing.T) {
	srv, s := testServer(t)
	runConcurrentLabelPatchTest(t, srv, s)
}

func TestUpdateProject_ConcurrentLabelPatches_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}
	srv, s := testServerWithStore(t, entadapter.NewCompositeStore(enttest.NewClient(t)))
	runConcurrentLabelPatchTest(t, srv, s)
}

// projectPatchLockRecorderStore records the order of project row operations
// inside updateProject's WithTx callback so tests can verify deterministically
// that LockProjectForMembership precedes GetProject and UpdateProject.
type projectPatchLockRecorderStore struct {
	store.Store
	fault *storeFaultSwitch
	mu    *sync.Mutex
	inTx  bool
	ops   *[]string
}

func (r *projectPatchLockRecorderStore) record(op string) {
	if !r.inTx || !r.fault.Active() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.ops = append(*r.ops, op)
}

func (r *projectPatchLockRecorderStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return r.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&projectPatchLockRecorderStore{
			Store: tx,
			fault: r.fault,
			mu:    r.mu,
			inTx:  true,
			ops:   r.ops,
		})
	})
}

func (r *projectPatchLockRecorderStore) LockProjectForMembership(ctx context.Context, projectID string) error {
	r.record("LockProjectForMembership:" + projectID)
	return r.Store.LockProjectForMembership(ctx, projectID)
}

func (r *projectPatchLockRecorderStore) GetProject(ctx context.Context, id string) (*store.Project, error) {
	r.record("GetProject:" + id)
	return r.Store.GetProject(ctx, id)
}

func (r *projectPatchLockRecorderStore) UpdateProject(ctx context.Context, p *store.Project) error {
	r.record("UpdateProject:" + p.ID)
	return r.Store.UpdateProject(ctx, p)
}

func TestUpdateProject_AcquiresRowLockBeforeRead(t *testing.T) {
	srv, s := testServer(t)
	var (
		mu  sync.Mutex
		ops []string
	)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *projectPatchLockRecorderStore {
		return &projectPatchLockRecorderStore{
			Store: inner,
			fault: f,
			mu:    &mu,
			ops:   &ops,
		}
	})

	p := newLabelPatchTestProject(t, s, map[string]string{"team": "a"})
	fault.Arm()

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
		"labels": map[string]any{"team": "b"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	mu.Lock()
	recorded := append([]string(nil), ops...)
	mu.Unlock()

	wantLock := "LockProjectForMembership:" + p.ID
	wantGet := "GetProject:" + p.ID
	wantUpdate := "UpdateProject:" + p.ID

	lockIdx, getIdx, updateIdx := -1, -1, -1
	for i, op := range recorded {
		switch op {
		case wantLock:
			if lockIdx == -1 {
				lockIdx = i
			}
		case wantGet:
			if getIdx == -1 {
				getIdx = i
			}
		case wantUpdate:
			if updateIdx == -1 {
				updateIdx = i
			}
		}
	}
	require.NotEqual(t, -1, lockIdx, "updateProject must call LockProjectForMembership inside WithTx; ops=%v", recorded)
	require.NotEqual(t, -1, getIdx, "updateProject must call GetProject inside WithTx; ops=%v", recorded)
	require.NotEqual(t, -1, updateIdx, "updateProject must call UpdateProject inside WithTx; ops=%v", recorded)
	assert.Less(t, lockIdx, getIdx, "LockProjectForMembership must precede GetProject inside WithTx; ops=%v", recorded)
	assert.Less(t, getIdx, updateIdx, "GetProject must precede UpdateProject inside WithTx; ops=%v", recorded)
}

func TestUpdateProject_LegacyInvalidUserLabelsAllowedOnUnrelatedPatch(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	legacyLongVal := strings.Repeat("x", labels.MaxValueLen+20)
	p := newLabelPatchTestProject(t, s, map[string]string{
		"legacy-long":            legacyLongVal,
		store.LabelDefaultBranch: "main",
	})

	t.Run("unrelated default-branch PATCH succeeds and preserves legacy label", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{store.LabelDefaultBranch: "develop"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "develop", got.Labels[store.LabelDefaultBranch])
		assert.Equal(t, legacyLongVal, got.Labels["legacy-long"])
	})

	t.Run("adding a valid new user label succeeds alongside legacy invalid label", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"team": "core"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "core", got.Labels["team"])
		assert.Equal(t, legacyLongVal, got.Labels["legacy-long"])
	})

	t.Run("modifying legacy invalid label to another invalid value is rejected", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"legacy-long": strings.Repeat("y", labels.MaxValueLen+10)},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var errBody struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
		assert.Equal(t, ErrCodeValidationError, errBody.Error.Code)
	})

	t.Run("deleting legacy invalid label via null succeeds", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{
			"labels": map[string]any{"legacy-long": nil},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		_, exists := got.Labels["legacy-long"]
		assert.False(t, exists)
	})

	t.Run("legacy project with >MaxLabels allows unrelated PATCH and deletion but blocks adding more", func(t *testing.T) {
		overCap := make(map[string]string, labels.MaxLabels+2)
		for i := 0; i < labels.MaxLabels+1; i++ {
			overCap[fmt.Sprintf("k-%02d", i)] = "v"
		}
		overCap[store.LabelDefaultBranch] = "main"
		p2 := newLabelPatchTestProject(t, s, overCap)

		// Unrelated default-branch update must not fail.
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p2.ID, map[string]any{
			"labels": map[string]any{store.LabelDefaultBranch: "release/v2"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Adding another user label beyond the cap must fail.
		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p2.ID, map[string]any{
			"labels": map[string]any{"extra-user-key": "v"},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Deleting an existing user label must succeed.
		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+p2.ID, map[string]any{
			"labels": map[string]any{"k-00": nil},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestExecuteProjectImport_RejectsInvalidDefaultBranch(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	for _, badBranch := range []string{
		"--upload-pack=touch /tmp/pwned",
		"a..b",
		"HEAD",
		"bad branch",
		"foo.lock",
	} {
		t.Run(badBranch, func(t *testing.T) {
			rec := httptest.NewRecorder()
			plan := &projecttransfer.ImportPlan{
				Name: "Import Bad Branch",
				Project: &projectbundle.ProjectSpec{
					Workspace: &projectbundle.WorkspaceSpec{
						Mode:          "git",
						GitRemote:     "https://github.com/example/repo.git",
						DefaultBranch: badBranch,
					},
				},
			}
			srv.executeProjectImport(ctx, rec, "user-import-test", nil, plan, projecttransfer.ImportRequest{
				Slug: "import-bad-branch-" + api.NewShortID(),
			}, nil)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			if badBranch != "HEAD" {
				assert.NotContains(t, rec.Body.String(), badBranch, "error must not echo rejected branch")
			}
			var errBody struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
			assert.Equal(t, ErrCodeValidationError, errBody.Error.Code)

			projects, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{})
			require.NoError(t, err)
			for _, p := range projects.Items {
				assert.NotEqual(t, badBranch, p.Labels[store.LabelDefaultBranch], "invalid branch must never be persisted")
			}
		})
	}
}
