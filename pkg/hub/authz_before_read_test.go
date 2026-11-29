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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type authzBeforeReadCountingReader struct {
	r         io.Reader
	length    int64
	bytesRead atomic.Int64
}

func newAuthzBeforeReadCountingReader(data []byte) *authzBeforeReadCountingReader {
	return &authzBeforeReadCountingReader{r: bytes.NewReader(data), length: int64(len(data))}
}

func (c *authzBeforeReadCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.bytesRead.Add(int64(n))
	}
	return n, err
}

func doAuthzBeforeReadReq(t *testing.T, srv *Server, method, path string, body io.Reader, authHeader string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if cr, ok := body.(*authzBeforeReadCountingReader); ok {
		req.ContentLength = cr.length
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func userBearerHeader(t *testing.T, srv *Server, u *store.User) string {
	t.Helper()
	tok, _, _, err := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeCLI)
	require.NoError(t, err)
	return "Bearer " + tok
}

func seedAuthzBeforeReadUser(t *testing.T, s store.Store, id, email, role string) *store.User {
	t.Helper()
	u := &store.User{
		ID:          id,
		Email:       email,
		DisplayName: id,
		Role:        role,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(context.Background(), u))
	return u
}

func assertAuthzBeforeRead413(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	var env ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
	assert.Equal(t, "payload_too_large", env.Error.Code)
}

func TestAuthzBeforeRead_WorkspaceSync(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := seedAuthzBeforeReadUser(t, s, tid("abr-ws-owner"), "abr-ws-owner@example.com", store.UserRoleMember)
	outsider := seedAuthzBeforeReadUser(t, s, tid("abr-ws-outsider"), "abr-ws-outsider@example.com", store.UserRoleMember)

	proj := &store.Project{
		ID:      tid("abr-ws-proj"),
		Name:    "ABR WS Proj",
		Slug:    "abr-ws-proj",
		OwnerID: owner.ID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	agent := &store.Agent{
		ID:        tid("abr-ws-agent"),
		Slug:      "abr-ws-agent",
		Name:      "abr-ws-agent",
		ProjectID: proj.ID,
		OwnerID:   owner.ID,
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	ownerAuth := userBearerHeader(t, srv, owner)
	outsiderAuth := userBearerHeader(t, srv, outsider)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"sync-from", "/api/v1/agents/" + agent.ID + "/workspace/sync-from"},
		{"sync-to", "/api/v1/agents/" + agent.ID + "/workspace/sync-to"},
		{"sync-to/finalize", "/api/v1/agents/" + agent.ID + "/workspace/sync-to/finalize"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, "")
				assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
				assert.Zero(t, cr.bytesRead.Load())
			})

			t.Run("unauthorized outsider with malformed body gets 403 and reads 0 bytes", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, outsiderAuth)
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.Zero(t, cr.bytesRead.Load())
			})

			t.Run("authorized owner still decodes body", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, ownerAuth)
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Greater(t, cr.bytesRead.Load(), int64(0))
			})
		})
	}
}

func TestAuthzBeforeRead_SetMessageMode(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := seedAuthzBeforeReadUser(t, s, tid("abr-smm-owner"), "abr-smm-owner@example.com", store.UserRoleMember)
	admin := seedAuthzBeforeReadUser(t, s, tid("abr-smm-admin"), "abr-smm-admin@example.com", store.UserRoleMember)
	outsider := seedAuthzBeforeReadUser(t, s, tid("abr-smm-outsider"), "abr-smm-outsider@example.com", store.UserRoleMember)

	proj := &store.Project{
		ID:      tid("abr-smm-proj"),
		Name:    "ABR SMM Proj",
		Slug:    "abr-smm-proj",
		OwnerID: owner.ID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectRole(t, s, owner.ID, proj.ID, "project-owner")
	grantProjectRole(t, s, admin.ID, proj.ID, "project-admin")

	agent := &store.Agent{
		ID:          tid("abr-smm-agent"),
		Slug:        "abr-smm-agent",
		Name:        "abr-smm-agent",
		ProjectID:   proj.ID,
		OwnerID:     owner.ID,
		Ancestry:    []string{owner.ID},
		MessageMode: store.MessageModeProject,
		Phase:       string(state.PhaseRunning),
		Created:     time.Now(),
		Updated:     time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	path := "/api/v1/agents/" + agent.ID + "/set_message_mode"
	ownerAuth := userBearerHeader(t, srv, owner)
	adminAuth := userBearerHeader(t, srv, admin)
	outsiderAuth := userBearerHeader(t, srv, outsider)

	t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("unauthorized outsider gets 403 and reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, outsiderAuth)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("project admin (non-owner) gets 403 and reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, adminAuth)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("authorized owner still validates and updates mode", func(t *testing.T) {
		crBad := newAuthzBeforeReadCountingReader([]byte(`{"mode":"invalid"}`))
		recBad := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, crBad, ownerAuth)
		assert.Equal(t, http.StatusBadRequest, recBad.Code, recBad.Body.String())
		assert.Greater(t, crBad.bytesRead.Load(), int64(0))

		crOK := newAuthzBeforeReadCountingReader([]byte(`{"mode":"direct"}`))
		recOK := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, crOK, ownerAuth)
		assert.Equal(t, http.StatusOK, recOK.Code, recOK.Body.String())
	})
}

func TestAuthzBeforeRead_ProjectLeave(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.ProjectSelfLeave: true})

	owner := seedAuthzBeforeReadUser(t, s, tid("abr-leave-owner"), "abr-leave-owner@example.com", store.UserRoleMember)
	member := seedAuthzBeforeReadUser(t, s, tid("abr-leave-member"), "abr-leave-member@example.com", store.UserRoleMember)
	outsider := seedAuthzBeforeReadUser(t, s, tid("abr-leave-outsider"), "abr-leave-outsider@example.com", store.UserRoleMember)

	proj := &store.Project{
		ID:      tid("abr-leave-proj"),
		Name:    "ABR Leave Proj",
		Slug:    "abr-leave-proj",
		OwnerID: owner.ID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	grantProjectRole(t, s, owner.ID, proj.ID, "project-owner")
	grantProjectRole(t, s, member.ID, proj.ID, "project-member")

	path := "/api/v1/projects/" + proj.ID + "/leave"
	memberAuth := userBearerHeader(t, srv, member)
	outsiderAuth := userBearerHeader(t, srv, outsider)

	t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("unauthorized outsider gets 404 (not-found hiding) and reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, outsiderAuth)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("authorized member over 4 KiB bound returns 413 payload_too_large and stops reading", func(t *testing.T) {
		oversized := append(bytes.Repeat([]byte(" "), int(maxLeaveProjectBodyBytes)+1), []byte(`{"dryRun":true}`)...)
		cr := newAuthzBeforeReadCountingReader(oversized)
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, memberAuth)
		assertAuthzBeforeRead413(t, rec)
		assert.LessOrEqual(t, cr.bytesRead.Load(), maxLeaveProjectBodyBytes+1)
	})

	t.Run("authorized member dryRun works", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{"dryRun":true}`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, memberAuth)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestAuthzBeforeRead_Reimports(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	admin := seedAuthzBeforeReadUser(t, s, tid("abr-reimp-admin"), "abr-reimp-admin@example.com", store.UserRoleAdmin)
	grantSuperAdminRole(t, s, admin.ID)
	member := seedAuthzBeforeReadUser(t, s, tid("abr-reimp-member"), "abr-reimp-member@example.com", store.UserRoleMember)
	grantSystemRole(t, s, member.ID, "hub-member")

	hc := &store.HarnessConfig{
		ID:        tid("abr-reimp-hc"),
		Name:      "abr-reimp-hc",
		Slug:      "abr-reimp-hc",
		Harness:   "claude",
		Scope:     store.HarnessConfigScopeGlobal,
		SourceURL: "https://github.com/example/repo/tree/main/hc",
		Status:    store.HarnessConfigStatusActive,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, hc))

	tmpl := &store.Template{
		ID:        tid("abr-reimp-tmpl"),
		Name:      "abr-reimp-tmpl",
		Slug:      "abr-reimp-tmpl",
		Harness:   "claude",
		Scope:     store.TemplateScopeGlobal,
		SourceURL: "https://github.com/example/repo/tree/main/tmpl",
		Status:    store.TemplateStatusActive,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))

	adminAuth := userBearerHeader(t, srv, admin)
	memberAuth := userBearerHeader(t, srv, member)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"harness-config reimport", "/api/v1/harness-configs/" + hc.ID + "/reimport"},
		{"template reimport", "/api/v1/templates/" + tmpl.ID + "/reimport"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, "")
				assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
				assert.Zero(t, cr.bytesRead.Load())
			})

			t.Run("non-admin member gets 403 and reads 0 bytes", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, memberAuth)
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.Zero(t, cr.bytesRead.Load())
			})

			t.Run("authorized admin still decodes body", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, adminAuth)
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Greater(t, cr.bytesRead.Load(), int64(0))
			})

			t.Run("authorized admin accepts empty non-NoBody request body", func(t *testing.T) {
				cr := newAuthzBeforeReadCountingReader([]byte{})
				rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, tc.path, cr, adminAuth)
				assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			})
		})
	}
}

func TestAuthzBeforeRead_CreateGroup(t *testing.T) {
	srv, s := testServer(t)

	admin := seedAuthzBeforeReadUser(t, s, tid("abr-grp-admin"), "abr-grp-admin@example.com", store.UserRoleAdmin)
	grantSuperAdminRole(t, s, admin.ID)
	viewer := seedAuthzBeforeReadUser(t, s, tid("abr-grp-viewer"), "abr-grp-viewer@example.com", store.UserRoleViewer)

	adminAuth := userBearerHeader(t, srv, admin)
	viewerAuth := userBearerHeader(t, srv, viewer)

	const path = "/api/v1/groups"

	t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("unauthorized viewer gets 403 and reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, viewerAuth)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("authorized admin still decodes body", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, adminAuth)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Greater(t, cr.bytesRead.Load(), int64(0))
	})
}

func TestAuthzBeforeRead_Roles(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	superAdmin := seedAuthzBeforeReadUser(t, s, tid("abr-role-sa"), "abr-role-sa@example.com", store.UserRoleAdmin)
	grantSuperAdminRole(t, s, superAdmin.ID)

	// Limited role creator: holds role.read and role.create, but NOT hub.settings.update.
	limitedUser := seedAuthzBeforeReadUser(t, s, tid("abr-role-lim"), "abr-role-lim@example.com", store.UserRoleMember)
	limitedRoleDef, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("abr-role-lim-rd"),
		Name:        "abr-limited-role-creator",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"role.read", "role.create"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("abr-role-lim-rb"),
		RoleDefinitionID: limitedRoleDef.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      limitedUser.ID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)

	// Source role containing a permission the limited creator does not hold.
	highRoleDef, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("abr-role-high-rd"),
		Name:        "abr-high-role",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"hub.settings.update"},
	})
	require.NoError(t, err)

	superAuth := userBearerHeader(t, srv, superAdmin)
	limitedAuth := userBearerHeader(t, srv, limitedUser)

	t.Run("duplicateRoleDefinition", func(t *testing.T) {
		path := "/api/v1/admin/roles/" + highRoleDef.ID + "/duplicate"

		t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
			cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, cr.bytesRead.Load())
		})

		t.Run("limited actor failing CanDelegate gets 403 and reads 0 bytes", func(t *testing.T) {
			cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, limitedAuth)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Zero(t, cr.bytesRead.Load())
		})

		t.Run("authorized super-admin still decodes body", func(t *testing.T) {
			cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, superAuth)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Greater(t, cr.bytesRead.Load(), int64(0))
		})
	})

	t.Run("createRoleBindingScopeAware", func(t *testing.T) {
		const path = "/api/v1/admin/role-bindings"

		t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
			cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Zero(t, cr.bytesRead.Load())
		})

		t.Run("non-user agent caller gets 403 and reads 0 bytes", func(t *testing.T) {
			projID := tid("abr-rb-proj")
			createTestProject(t, s, projID)
			ag := &store.Agent{
				ID:        tid("abr-rb-agent"),
				Slug:      "abr-rb-agent",
				Name:      "abr-rb-agent",
				ProjectID: projID,
				Phase:     string(state.PhaseRunning),
				Created:   time.Now(),
				Updated:   time.Now(),
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			agTok := generateRecordedAgentToken(t, srv.agentTokenService, s, ag.ID, projID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

			cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "Bearer "+agTok)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Zero(t, cr.bytesRead.Load())
		})

		t.Run("oversized body over 1 MiB returns 413 payload_too_large and stops reading", func(t *testing.T) {
			oversized := make([]byte, int(apierr.DefaultMaxJSONBodyBytes)+1024)
			for i := range oversized {
				oversized[i] = ' '
			}
			cr := newAuthzBeforeReadCountingReader(oversized)
			rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, superAuth)
			assertAuthzBeforeRead413(t, rec)
			assert.LessOrEqual(t, cr.bytesRead.Load(), apierr.DefaultMaxJSONBodyBytes+1)
		})
	})
}

func TestAuthzBeforeRead_AgentSecretFetch(t *testing.T) {
	srv, s := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	ctx := context.Background()

	projID := tid("abr-sf-proj")
	createTestProject(t, s, projID)
	owner := seedAuthzBeforeReadUser(t, s, tid("abr-sf-owner"), "abr-sf-owner@example.com", store.UserRoleMember)
	grantProjectRole(t, s, owner.ID, projID, "project-owner")
	ag := &store.Agent{
		ID:        tid("abr-sf-agent"),
		Slug:      "abr-sf-agent",
		Name:      "abr-sf-agent",
		ProjectID: projID,
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Ancestry:  []string{owner.ID},
		Phase:     string(state.PhaseRunning),
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))

	agTok := generateRecordedAgentToken(t, srv.agentTokenService, s, ag.ID, projID, []AgentTokenScope{ScopeAgentStatusUpdate}, []string{owner.ID})
	const path = "/api/v1/agent/secrets"

	t.Run("unauthenticated reads 0 bytes", func(t *testing.T) {
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("unauthorized agent failing precheck gets 403 and reads 0 bytes", func(t *testing.T) {
		setExperimentOverrides(t, srv, map[string]bool{experiments.AgentSecrets: false})
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "Bearer "+agTok)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, cr.bytesRead.Load())
	})

	t.Run("authorized agent with experiment on still decodes body", func(t *testing.T) {
		setExperimentOverrides(t, srv, map[string]bool{experiments.AgentSecrets: true})
		cr := newAuthzBeforeReadCountingReader([]byte(`{malformed`))
		rec := doAuthzBeforeReadReq(t, srv, http.MethodPost, path, cr, "Bearer "+agTok)
		if rec.Code == http.StatusBadRequest {
			assert.Greater(t, cr.bytesRead.Load(), int64(0))
		} else {
			t.Fatalf("expected 400 for authorized agent with malformed body, got %d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	})
}
