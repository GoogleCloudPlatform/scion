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
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type c3CountingReader struct {
	r         *bytes.Reader
	bytesRead atomic.Int64
}

func newC3CountingReader(b []byte) *c3CountingReader {
	return &c3CountingReader{r: bytes.NewReader(b)}
}

func (c *c3CountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func (c *c3CountingReader) Close() error { return nil }

func c3SessionToken(t *testing.T, srv *Server, u *store.User) string {
	t.Helper()
	tok, _, _, err := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
	require.NoError(t, err)
	return tok
}

func c3DoRaw(t *testing.T, srv *Server, method, path, bearer string, body *c3CountingReader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func c3AssertPayloadTooLarge(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), rec.Body.String())
	assert.Equal(t, "payload_too_large", errResp.Error.Code)
}

func c3BindHubAdmin(t *testing.T, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, "hub-admin", "system")
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: rd.ID,
		PrincipalType:    "user",
		PrincipalID:      userID,
		ScopeType:        "system",
	})
	require.NoError(t, err)
}

func c3OversizedJSON(key string) []byte {
	pad := strings.Repeat("a", int(apierr.DefaultMaxJSONBodyBytes)+1024)
	return []byte(`{"` + key + `":"` + pad + `"}`)
}

type c3StubGCPIAMAdmin struct{}

func (c3StubGCPIAMAdmin) CreateServiceAccount(context.Context, string, string, string, string) (string, string, error) {
	return "minted@test-proj.iam.gserviceaccount.com", "1234567890", nil
}
func (c3StubGCPIAMAdmin) DeleteServiceAccount(context.Context, string) error             { return nil }
func (c3StubGCPIAMAdmin) SetIAMPolicy(context.Context, string, string, string) error     { return nil }
func (c3StubGCPIAMAdmin) AddRoleMembers(context.Context, string, string, []string) error { return nil }
func (c3StubGCPIAMAdmin) RoleMembers(context.Context, string, string) ([]string, error) {
	return nil, nil
}

type c3StubGCPTokenGen struct{}

func (c3StubGCPTokenGen) GenerateAccessToken(context.Context, string, []string) (*GCPAccessToken, error) {
	return &GCPAccessToken{AccessToken: "ya29.c3-test", ExpiresIn: 3600, TokenType: "Bearer"}, nil
}
func (c3StubGCPTokenGen) GenerateIDToken(context.Context, string, string) (*GCPIDToken, error) {
	return &GCPIDToken{Token: "id.c3-test"}, nil
}
func (c3StubGCPTokenGen) VerifyImpersonation(context.Context, string) error { return nil }
func (c3StubGCPTokenGen) ServiceAccountEmail() string                       { return "hub@test-proj.iam.gserviceaccount.com" }

func TestAuthzBeforeReadC3_GCPServiceAccounts(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	srv.SetGCPServiceAccountAdmin(c3StubGCPIAMAdmin{})
	srv.SetGCPProjectID("test-hub-gcp-proj")

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-gcp-owner@example.com",
		DisplayName: "GCP Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	outsider := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-gcp-outsider@example.com",
		DisplayName: "GCP Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	hubMember := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-gcp-hubmember@example.com",
		DisplayName: "GCP Hub Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	require.NoError(t, st.CreateUser(ctx, outsider))
	require.NoError(t, st.CreateUser(ctx, hubMember))

	// Put hubMember in hub-members group, leave outsider out of hub-members.
	hubMembersGroup, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    hubMembersGroup.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   hubMember.ID,
		Role:       store.GroupMemberRoleMember,
	}))

	project := &store.Project{
		ID:      uuid.NewString(),
		Name:    "c3-gcp-project",
		Slug:    "c3-gcp-project",
		OwnerID: owner.ID,
	}
	require.NoError(t, st.CreateProject(ctx, project))

	outsiderTok := c3SessionToken(t, srv, outsider)
	hubMemberTok := c3SessionToken(t, srv, hubMember)

	t.Run("A1 createGCPServiceAccount unauthorized reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/gcp-service-accounts", outsiderTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A1 createGCPServiceAccount nonexistent project reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+uuid.NewString()+"/gcp-service-accounts", outsiderTok, body)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A2 mintGCPServiceAccount unauthorized reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/gcp-service-accounts/mint", outsiderTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A2 mintGCPServiceAccount nonexistent project reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+uuid.NewString()+"/gcp-service-accounts/mint", outsiderTok, body)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A3 createHubScopedGCPServiceAccount non-hub-member reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/gcp-service-accounts?scope=hub", outsiderTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A4 mintHubScopedGCPServiceAccount non-admin hub member reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/gcp-service-accounts/mint?scope=hub", hubMemberTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})
}

func TestAuthzBeforeReadC3_AddGroupMember(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-grp-owner@example.com",
		DisplayName: "Grp Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	plainMember := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-grp-member@example.com",
		DisplayName: "Grp Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	grpAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-grp-admin@example.com",
		DisplayName: "Grp Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	target := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-grp-target@example.com",
		DisplayName: "Grp Target",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	for _, u := range []*store.User{owner, plainMember, grpAdmin, target} {
		require.NoError(t, st.CreateUser(ctx, u))
	}

	grp := &store.Group{
		ID:        uuid.NewString(),
		Name:      "c3-test-group",
		Slug:      "c3-test-group",
		GroupType: store.GroupTypeExplicit,
		OwnerID:   owner.ID,
	}
	require.NoError(t, st.CreateGroup(ctx, grp))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    grp.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   plainMember.ID,
		Role:       store.GroupMemberRoleMember,
	}))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    grp.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   grpAdmin.ID,
		Role:       store.GroupMemberRoleAdmin,
	}))
	// Grant grpAdmin group.addMember so it passes ActionAddMember and reaches the
	// post-decode role-hierarchy check (only owners may add owners/admins).
	addMemberRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "c3-group-add-member",
		ScopeType:   "system",
		Permissions: []string{"group.addMember"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: addMemberRole.ID,
		PrincipalType:    "user",
		PrincipalID:      grpAdmin.ID,
		ScopeType:        "system",
	})
	require.NoError(t, err)

	memberTok := c3SessionToken(t, srv, plainMember)
	adminTok := c3SessionToken(t, srv, grpAdmin)

	t.Run("A5 plain member lacking ActionAddMember reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/groups/"+grp.ID+"/members", memberTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A5 group admin role hierarchy check still runs after decode", func(t *testing.T) {
		payload, err := json.Marshal(AddGroupMemberRequest{
			MemberType: store.GroupMemberTypeUser,
			MemberID:   target.ID,
			Role:       store.GroupMemberRoleOwner,
		})
		require.NoError(t, err)
		body := newC3CountingReader(payload)
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/groups/"+grp.ID+"/members", adminTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Only group owners can add owners or admins")
		assert.Greater(t, body.bytesRead.Load(), int64(0))
	})
}

func TestAuthzBeforeReadC3_ApprovePendingSecret(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	srv.SetSecretBackend(secret.NewLocalBackend(st, "test-hub", "test-secret"))

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-ps-owner@example.com",
		DisplayName: "PS Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	other := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-ps-other@example.com",
		DisplayName: "PS Other",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	require.NoError(t, st.CreateUser(ctx, other))

	ps := &store.PendingSecret{
		ID:          uuid.NewString(),
		Key:         "C3_TEST_SECRET",
		Scope:       store.ScopeUser,
		ScopeID:     owner.ID,
		AgentID:     uuid.NewString(),
		AgentSlug:   "c3-agent",
		ProjectID:   uuid.NewString(),
		ProjectName: "c3-proj",
		SecretType:  store.SecretTypeEnvironment,
		ValueRef:    "pending/ref",
		ValueLen:    5,
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
	_, err := st.CreateOrReplacePendingSecret(ctx, ps, time.Now().UTC())
	require.NoError(t, err)

	otherTok := c3SessionToken(t, srv, other)
	ownerTok := c3SessionToken(t, srv, owner)

	t.Run("A6 other user approving owner pending secret reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/pending-secrets/"+ps.ID+"/approve", otherTok, body)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A6 nonexistent pending secret reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/pending-secrets/"+uuid.NewString()+"/approve", ownerTok, body)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})
}

func TestAuthzBeforeReadC3_BrokerAgentDeliver(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	setHubExperiments(t, srv, map[string]bool{
		conduitExperiment:          true,
		experiments.ConduitDeliver: true,
	})
	srv.conduit.Store(&conduitRuntime{router: &router.Router{}})
	t.Cleanup(func() { srv.conduit.Store(nil) })

	brokerA := uuid.NewString()
	brokerB := uuid.NewString()
	proj := &store.Project{ID: uuid.NewString(), Name: "c3-deliv-proj", Slug: "c3-deliv-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))
	agentOnB := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "c3-agent-b",
		Name:            "c3-agent-b",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerB,
	}
	require.NoError(t, st.CreateAgent(ctx, agentOnB))

	t.Run("A7 broker A delivering to agent on broker B reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerA+"/agents/"+agentOnB.ID+"/deliver", body)
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerA)))
		rec := httptest.NewRecorder()
		srv.handleRuntimeBrokerRoutes(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})

	t.Run("A7 broker A delivering to nonexistent agent reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/"+brokerA+"/agents/"+uuid.NewString()+"/deliver", body)
		req = req.WithContext(contextWithBrokerIdentity(req.Context(), NewBrokerIdentity(brokerA)))
		rec := httptest.NewRecorder()
		srv.handleRuntimeBrokerRoutes(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})
}

func TestAuthzBeforeReadC3_InviteRedeem(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	srv.inviteService = NewInviteService(st)
	srv.config.AuthorizedDomains = []string{"allowed.example.com"}

	disallowed := &store.User{
		ID:          uuid.NewString(),
		Email:       "user@blocked.example.com",
		DisplayName: "Blocked Domain",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, disallowed))
	tok := c3SessionToken(t, srv, disallowed)

	t.Run("A8 unauthorized domain reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/auth/invite/redeem", tok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "unauthorized_domain")
		assert.Zero(t, body.bytesRead.Load())
	})
}

func TestAuthzBeforeReadC3_ProjectGitHubInstallation(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:        uuid.NewString(),
		Name:      "c3-gh-proj",
		Slug:      "c3-gh-proj",
		GitRemote: "https://github.com/example/repo.git",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	// Create an agent and grant it hub.github_app.update so it passes
	// enforceRoutePermission and reaches the UserIdentity check.
	ag := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "c3-gh-agent",
		Name:      "c3-gh-agent",
		ProjectID: proj.ID,
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	roleDef, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "c3-gh-bind-role",
		ScopeType:   "system",
		Permissions: []string{"hub.github_app.update"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: roleDef.ID,
		PrincipalType:    "agent",
		PrincipalID:      ag.ID,
		ScopeType:        "system",
	})
	require.NoError(t, err)

	agentIdent := &storedAgentIdentity{agent: ag}

	t.Run("A9 non-user identity passing route perm reads 0 bytes", func(t *testing.T) {
		body := newC3CountingReader([]byte("{not valid json"))
		req := httptest.NewRequest(http.MethodPut, "/api/v1/projects/"+proj.ID+"/github-installation", body)
		req = req.WithContext(contextWithIdentity(req.Context(), agentIdent))
		rec := httptest.NewRecorder()
		srv.handleProjectGitHubInstallation(rec, req, proj)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Zero(t, body.bytesRead.Load())
	})
}

func TestBodyLimitC3_SetTemplate(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-tmpl-admin@example.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	c3BindHubAdmin(t, st, admin.ID)
	cloneRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "c3-project-clone",
		ScopeType:   "system",
		Permissions: []string{"project.update", "project.clone"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: cloneRole.ID,
		PrincipalType:    "user",
		PrincipalID:      admin.ID,
		ScopeType:        "system",
	})
	require.NoError(t, err)
	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "c3-tmpl-proj",
		Slug:    "c3-tmpl-proj",
		OwnerID: admin.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	tok := c3SessionToken(t, srv, admin)

	t.Run("D1 oversized body returns 413", func(t *testing.T) {
		body := newC3CountingReader(c3OversizedJSON("pad"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/set-template", tok, body)
		c3AssertPayloadTooLarge(t, rec)
	})

	t.Run("D1 valid body succeeds", func(t *testing.T) {
		body := newC3CountingReader([]byte(`{"isTemplate":true}`))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/set-template", tok, body)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestBodyLimitC3_MessageEdit(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	dbProvider, ok := st.(interface{ DB() *sql.DB })
	require.True(t, ok)
	wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	sender := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-edit-sender@example.com",
		DisplayName: "Edit Sender",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, sender))

	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "c3-edit-proj",
		Slug:    "c3-edit-proj",
		OwnerID: sender.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	agentID := uuid.NewString()
	convKey, err := messages.DMConversationKey("user", sender.ID, "agent", agentID)
	require.NoError(t, err)
	convRes, err := messaging.ResolveOrCreateDMConversation(ctx, st, st, slog.Default(), "user", sender.ID, "agent", agentID)
	require.NoError(t, err)
	msg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      proj.ID,
		ThreadID:       convKey,
		ConversationID: convRes.ConversationID,
		Sender:         "user:" + sender.Email,
		SenderID:       sender.ID,
		Recipient:      "agent:a1",
		RecipientID:    agentID,
		Msg:            "original",
		Type:           "instruction",
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, st.CreateMessage(ctx, msg))

	tok := c3SessionToken(t, srv, sender)

	t.Run("D2 oversized body returns 413", func(t *testing.T) {
		body := newC3CountingReader(c3OversizedJSON("content"))
		rec := c3DoRaw(t, srv, http.MethodPut, "/api/v1/chat/conversations/"+convKey+"/messages/"+msg.ID, tok, body)
		c3AssertPayloadTooLarge(t, rec)
	})

	t.Run("D2 valid body succeeds", func(t *testing.T) {
		body := newC3CountingReader([]byte(`{"content":"updated message"}`))
		rec := c3DoRaw(t, srv, http.MethodPut, "/api/v1/chat/conversations/"+convKey+"/messages/"+msg.ID, tok, body)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestBodyLimitC3_AgentGCPToken(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	srv.SetGCPTokenGenerator(c3StubGCPTokenGen{})

	proj := &store.Project{ID: uuid.NewString(), Name: "c3-tok-proj", Slug: "c3-tok-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))

	ownerID := uuid.NewString()
	createDCUser(t, st, ownerID, "c3-tok-owner@example.com", proj.ID, store.ProjectRoleOwner)
	ensureHubMembership(ctx, st, ownerID)

	sa := &store.GCPServiceAccount{
		ID:                 uuid.NewString(),
		Scope:              store.ScopeProject,
		ScopeID:            proj.ID,
		Email:              "c3-sa@test-proj.iam.gserviceaccount.com",
		ProjectID:          "test-proj",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          ownerID,
		DisplayName:        "C3 SA",
	}
	require.NoError(t, st.CreateGCPServiceAccount(ctx, sa))

	agent := &store.Agent{
		ID:           uuid.NewString(),
		Slug:         "c3-tok-agent",
		Name:         "c3-tok-agent",
		ProjectID:    proj.ID,
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Ancestry:     []string{ownerID},
		AppliedConfig: &store.AgentAppliedConfig{
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    sa.ID,
				ServiceAccountEmail: sa.Email,
				ProjectID:           sa.ProjectID,
			},
		},
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	seedAssignment(t, st, agent, ownerID, sa.ID)

	tok := srv.generateRecordedAgentToken(t, agent.ID, proj.ID, []AgentTokenScope{
		GCPTokenScopeForSA(sa.ID),
	}, []string{ownerID})

	doAgentRaw := func(body *c3CountingReader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/gcp-token", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Scion-Agent-Token", tok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	t.Run("D3 oversized body returns 413", func(t *testing.T) {
		body := newC3CountingReader(c3OversizedJSON("pad"))
		rec := doAgentRaw(body)
		c3AssertPayloadTooLarge(t, rec)
	})

	t.Run("D3 empty body preserves default scopes tolerance", func(t *testing.T) {
		body := newC3CountingReader(nil)
		rec := doAgentRaw(body)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestBodyLimitC3_AdminMaintenance(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "c3-maint-admin@example.com",
		DisplayName: "Maint Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	c3BindHubAdmin(t, st, admin.ID)
	maintRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "c3-maint-exec",
		ScopeType:   "system",
		Permissions: []string{"hub.maintenance.execute"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: maintRole.ID,
		PrincipalType:    "user",
		PrincipalID:      admin.ID,
		ScopeType:        "system",
	})
	require.NoError(t, err)
	tok := c3SessionToken(t, srv, admin)

	ops, err := st.ListMaintenanceOperations(ctx)
	require.NoError(t, err)
	var migKey, opKey string
	for _, op := range ops {
		if op.Category == store.MaintenanceCategoryMigration && op.Status == store.MaintenanceStatusPending && migKey == "" {
			migKey = op.Key
		}
		if op.Category == store.MaintenanceCategoryOperation && opKey == "" {
			opKey = op.Key
		}
	}
	require.NotEmpty(t, migKey, "expected at least one seeded pending migration")
	require.NotEmpty(t, opKey, "expected at least one seeded routine operation")

	t.Run("D4 parseMigrationRunRequest direct call rejects >1MiB", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", bytes.NewReader(c3OversizedJSON("pad")))
		_, err := parseMigrationRunRequest(req)
		require.Error(t, err)
		assert.True(t, apierr.IsMaxBytesError(err), "expected MaxBytesError, got: %v", err)
	})

	t.Run("D4 migration run endpoint returns 413 on >1MiB", func(t *testing.T) {
		body := newC3CountingReader(c3OversizedJSON("pad"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", tok, body)
		c3AssertPayloadTooLarge(t, rec)
	})

	t.Run("D4 parseMigrationRunRequest empty body succeeds", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+migKey+"/run", bytes.NewReader(nil))
		params, err := parseMigrationRunRequest(req)
		require.NoError(t, err)
		assert.Empty(t, params)
	})

	t.Run("D5 operation run endpoint returns 413 on >1MiB", func(t *testing.T) {
		body := newC3CountingReader(c3OversizedJSON("pad"))
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/admin/maintenance/operations/"+opKey+"/run", tok, body)
		c3AssertPayloadTooLarge(t, rec)
	})

	t.Run("D5 operation run endpoint tolerates empty body (not 413/400 parse error)", func(t *testing.T) {
		body := newC3CountingReader(nil)
		rec := c3DoRaw(t, srv, http.MethodPost, "/api/v1/admin/maintenance/operations/"+opKey+"/run", tok, body)
		assert.NotEqual(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "invalid request body", rec.Body.String())
	})
}
