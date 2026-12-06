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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetProject_ByUUIDAndSlug_AccessControl verifies that
// GET /api/v1/projects/<id-or-slug> resolves both project UUIDs and slugs
// (as well as {uuid}__{slug} composite IDs) with identical access control and
// status/error behavior for authorized, unauthorized, unauthenticated, and
// nonexistent-target callers.
func TestGetProject_ByUUIDAndSlug_AccessControl(t *testing.T) {
	srv, s, alice, bob, project := setupDemoPolicyTest(t)
	ctx := context.Background()

	admin := &store.User{
		ID:          tid("slug-get-admin"),
		Email:       "slug-get-admin@test.com",
		DisplayName: "Slug Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now(),
	}
	createTestUserWithRole(t, s, admin.ID, admin.Email, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureHubMembership(ctx, s, admin.ID)

	refs := []struct {
		name string
		ref  string
	}{
		{name: "uuid", ref: project.ID},
		{name: "slug", ref: project.Slug},
		{name: "composite", ref: project.ID + "__" + project.Slug},
	}

	for _, tc := range refs {
		t.Run("member_authorized_"+tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/projects/"+tc.ref, nil)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			var resp ProjectWithCapabilities
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			assert.Equal(t, project.ID, resp.ID)
			assert.Equal(t, project.Slug, resp.Slug)
		})

		t.Run("admin_authorized_"+tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/projects/"+tc.ref, nil)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

			var resp ProjectWithCapabilities
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			assert.Equal(t, project.ID, resp.ID)
			assert.Equal(t, project.Slug, resp.Slug)
		})

		t.Run("non_member_unauthorized_"+tc.name, func(t *testing.T) {
			rec := doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/projects/"+tc.ref, nil)
			assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
		})

		t.Run("unauthenticated_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+tc.ref, nil)
			rec := httptest.NewRecorder()
			srv.getProject(rec, req, tc.ref)
			assert.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
		})
	}

	t.Run("nonexistent_uuid_and_slug_return_404", func(t *testing.T) {
		for _, ref := range []string{uuid.NewString(), "no-such-project-slug"} {
			rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/projects/"+ref, nil)
			assert.Equal(t, http.StatusNotFound, rec.Code, "ref=%s body=%s", ref, rec.Body.String())
		}
	})
}

// TestGetProject_ByUUIDAndSlug_ProjectBoundaryToken verifies that
// project-boundary user access tokens enforce the same boundary and scope
// rules whether GET /api/v1/projects/<ref> is called with a UUID or a slug.
func TestGetProject_ByUUIDAndSlug_ProjectBoundaryToken(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projA := &store.Project{ID: uuid.NewString(), Name: "Slug Token A", Slug: "slug-token-a-" + uuid.NewString()[:8]}
	projB := &store.Project{ID: uuid.NewString(), Name: "Slug Token B", Slug: "slug-token-b-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))

	adminID := uuid.NewString()
	createTestUserWithRole(t, s, adminID, adminID+"@test.com", "admin", store.SystemRoleSuperAdmin)
	ensureHubMembership(ctx, s, adminID)
	createTestUserWithProjectRole(t, s, adminID, adminID+"@test.com", projA.ID, store.ProjectRoleOwner)
	createTestUserWithProjectRole(t, s, adminID, adminID+"@test.com", projB.ID, store.ProjectRoleOwner)

	memberID := uuid.NewString()
	createTestUserWithProjectRole(t, s, memberID, memberID+"@test.com", projA.ID, store.ProjectRoleMember)
	ensureHubMembership(ctx, s, memberID)

	fetchProjectWithToken := func(t *testing.T, key, ref string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+ref, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return rec.Code, ""
		}
		var body struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
		return rec.Code, body.ID
	}

	t.Run("member token reads own project by UUID and slug", func(t *testing.T) {
		key := mintHubConfigToken(t, srv, memberID, projectBoundary(projA.ID), "project:read")
		for _, ref := range []string{projA.ID, projA.Slug} {
			code, id := fetchProjectWithToken(t, key, ref)
			assert.Equal(t, http.StatusOK, code, "ref=%s", ref)
			assert.Equal(t, projA.ID, id, "ref=%s", ref)
		}
	})

	t.Run("token for A gets 404 on B by UUID and slug", func(t *testing.T) {
		// adminID owns both projects, so only the token boundary denies B.
		adminKey := mintHubConfigToken(t, srv, adminID, projectBoundary(projA.ID), "project:read")
		memberKey := mintHubConfigToken(t, srv, memberID, projectBoundary(projA.ID), "project:read")
		for _, ref := range []string{projB.ID, projB.Slug} {
			code, _ := fetchProjectWithToken(t, adminKey, ref)
			assert.Equal(t, http.StatusNotFound, code, "admin token ref=%s", ref)
			code, _ = fetchProjectWithToken(t, memberKey, ref)
			assert.Equal(t, http.StatusNotFound, code, "member token ref=%s", ref)
		}
	})

	t.Run("token without project:read gets 404 by UUID and slug", func(t *testing.T) {
		key := mintHubConfigToken(t, srv, adminID, projectBoundary(projA.ID), "agent:read", "agent:list")
		for _, ref := range []string{projA.ID, projA.Slug} {
			code, _ := fetchProjectWithToken(t, key, ref)
			assert.Equal(t, http.StatusNotFound, code, "ref=%s", ref)
		}
	})
}

// TestGetProject_BySlug_StoreErrorPropagates verifies that non-ErrNotFound
// store errors return 500 rather than falling through to slug lookup or
// masking as 404.
func TestGetProject_BySlug_StoreErrorPropagates(t *testing.T) {
	var failGetProject, failGetBySlug bool
	var slugLookupCount int

	srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetProject: func(ctx context.Context, id string) (*store.Project, error) {
				if failGetProject {
					return nil, errors.New("injected GetProject store failure")
				}
				return inner.GetProject(ctx, id)
			},
			OnGetProjectBySlug: func(ctx context.Context, slug string) (*store.Project, error) {
				slugLookupCount++
				if failGetBySlug {
					return nil, errors.New("injected GetProjectBySlug store failure")
				}
				return inner.GetProjectBySlug(ctx, slug)
			},
		}
	})
	ctx := context.Background()

	user := &store.User{
		ID:          tid("slug-err-user"),
		Email:       "slug-err-user@test.com",
		DisplayName: "Slug Err User",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, user))
	ensureHubMembership(ctx, st, user.ID)

	proj := &store.Project{
		ID:      tid("slug-err-proj"),
		Name:    "Slug Error Project",
		Slug:    "slug-err-proj",
		OwnerID: user.ID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	fault.Arm()

	t.Run("GetProject store error does not fall back to slug lookup", func(t *testing.T) {
		failGetProject = true
		failGetBySlug = false
		slugLookupCount = 0

		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+proj.Slug, nil)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "body: %s", rec.Body.String())
		assert.Zero(t, slugLookupCount, "GetProjectBySlug must not be called after a non-ErrNotFound GetProject error")
	})

	t.Run("GetProjectBySlug store error returns 500", func(t *testing.T) {
		failGetProject = false
		failGetBySlug = true
		slugLookupCount = 0

		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/projects/"+proj.Slug, nil)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "body: %s", rec.Body.String())
		assert.Equal(t, 1, slugLookupCount)
	})
}

// TestGetProject_ByUUIDAndSlug_DelegatedCredential verifies that agent
// delegated credentials calling GET /api/v1/projects/<id-or-slug> succeed on
// authorized UUID, slug, and composite lookups with matching _capabilities,
// and return 404 (never a 403 existence oracle) on unauthorized or nonexistent
// UUID and slug lookups.
func TestGetProject_ByUUIDAndSlug_DelegatedCredential(t *testing.T) {
	f := newADTFixture(t, "slug-adt")
	ctx := context.Background()

	// Create a third project Alice is not a member of.
	projC := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Slug ADT Unrelated",
		Slug:    "slug-adt-unrelated-" + uuid.NewString()[:8],
		OwnerID: f.bob.ID,
	}
	require.NoError(t, f.store.CreateProject(ctx, projC))

	issueDelegated := func(t *testing.T, name string, boundary map[string]string, perms ...string) string {
		t.Helper()
		rec := f.issue(t, f.session(t, f.alice), f.agentA.ID, map[string]interface{}{
			"boundary":    boundary,
			"permissions": perms,
			"name":        name,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var grant AgentDelegationGrantResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grant))
		return f.delegated(t, grant.ID).Token
	}

	getProject := func(t *testing.T, token, ref string) *httptest.ResponseRecorder {
		t.Helper()
		return f.do(t, http.MethodGet, "/api/v1/projects/"+ref, nil, adtBearer(token))
	}

	projReadToken := issueDelegated(t, "proj-read", map[string]string{"kind": "project", "projectId": f.proj.ID}, "project:read")
	hubReadToken := issueDelegated(t, "hub-read", map[string]string{"kind": "hub"}, "project:read")
	noProjReadToken := issueDelegated(t, "no-proj-read", map[string]string{"kind": "project", "projectId": f.proj.ID}, "agent:read")

	t.Run("authorized delegated credential reads project by UUID, slug, and composite ID with matching capabilities", func(t *testing.T) {
		refs := []struct {
			name string
			ref  string
		}{
			{name: "uuid", ref: f.proj.ID},
			{name: "slug", ref: f.proj.Slug},
			{name: "composite", ref: f.proj.ID + "__" + f.proj.Slug},
		}
		for _, tc := range refs {
			t.Run(tc.name, func(t *testing.T) {
				rec := getProject(t, projReadToken, tc.ref)
				require.Equal(t, http.StatusOK, rec.Code, "ref=%s body=%s", tc.ref, rec.Body.String())

				var resp ProjectWithCapabilities
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Equal(t, f.proj.ID, resp.ID)
				assert.Equal(t, f.proj.Slug, resp.Slug)
				require.NotNil(t, resp.Cap)
				assert.Equal(t, []string{string(ActionRead)}, resp.Cap.Actions)
			})
		}
	})

	t.Run("unauthorized project outside grant boundary returns 404 for UUID and slug", func(t *testing.T) {
		for _, ref := range []string{f.other.ID, f.other.Slug} {
			rec := getProject(t, projReadToken, ref)
			assert.Equal(t, http.StatusNotFound, rec.Code, "ref=%s body=%s", ref, rec.Body.String())
		}
	})

	t.Run("unauthorized project without membership returns 404 for UUID and slug", func(t *testing.T) {
		for _, ref := range []string{projC.ID, projC.Slug} {
			rec := getProject(t, hubReadToken, ref)
			assert.Equal(t, http.StatusNotFound, rec.Code, "ref=%s body=%s", ref, rec.Body.String())
		}
	})

	t.Run("delegated credential without project:read returns 404 for UUID and slug", func(t *testing.T) {
		for _, ref := range []string{f.proj.ID, f.proj.Slug} {
			rec := getProject(t, noProjReadToken, ref)
			assert.Equal(t, http.StatusNotFound, rec.Code, "ref=%s body=%s", ref, rec.Body.String())
		}
	})

	t.Run("nonexistent UUID and slug return 404", func(t *testing.T) {
		for _, ref := range []string{uuid.NewString(), "no-such-project-slug"} {
			rec := getProject(t, projReadToken, ref)
			assert.Equal(t, http.StatusNotFound, rec.Code, "ref=%s body=%s", ref, rec.Body.String())
		}
	})
}
