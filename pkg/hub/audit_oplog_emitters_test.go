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
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type oplogLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *oplogLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *oplogLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureOplogTestLogs replaces slog.Default for the duration of the test and
// restores both slog.Default and log.Default writer/flags on cleanup.
func captureOplogTestLogs(t *testing.T) *oplogLockedBuffer {
	t.Helper()
	buf := &oplogLockedBuffer{}
	prevSlog := slog.Default()
	prevLogWriter := log.Writer()
	prevLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevLogWriter)
		log.SetFlags(prevLogFlags)
	})
	return buf
}

func findLogLineContaining(logs, substr string) string {
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	return ""
}

func TestRevokeUserSessions_EmitsMutationAuditAndOmitsAdminEmail(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	target := &store.User{
		ID:          tid("user-revoke-audit"),
		Email:       "target-revoke@example.com",
		DisplayName: "Target User",
		Role:        "member",
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, target))

	logs := captureOplogTestLogs(t)
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/users/"+target.ID+"/revoke-sessions", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	audits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "user.sessions.revoke",
		TargetType:   "user",
		TargetID:     target.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, audits, 1)
	assert.Equal(t, DevUserID, audits[0].ActorPrincipalID)
	assert.Equal(t, target.ID, audits[0].TargetID)
	assert.Contains(t, audits[0].AfterSummary, target.ID)

	line := findLogLineContaining(logs.String(), "Admin revoked all sessions for user")
	require.NotEmpty(t, line, "expected session revocation operational log")
	assert.Contains(t, line, "user_id="+target.ID)
	assert.Contains(t, line, "admin_id="+DevUserID)
	assert.NotContains(t, line, "admin_email")
	assert.NotContains(t, line, NewDevUser(DevUserConfig{}).Email())
}

func TestRoleDefinitionsCRUD_EmitsMutationAuditsAndLogsActorID(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	logs := captureOplogTestLogs(t)

	// 1. Create
	created := createRoleViaAPI(t, srv, createRoleDefinitionRequest{
		Name:        "audit-custom-role",
		Description: "Initial description",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"agent.read"},
	})

	// 2. Update
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+created.ID, updateRoleDefinitionRequest{
		Name:        "audit-custom-role-v2",
		Description: "Updated description",
		Permissions: []string{"agent.read", "project.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 3. Duplicate
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles/"+created.ID+"/duplicate", duplicateRoleDefinitionRequest{
		Name: "audit-custom-role-copy",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var duplicated store.RoleDefinition
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &duplicated))

	// 4. Import
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles/import", map[string]any{
		"version": "1",
		"roles": []map[string]any{
			{
				"name":        "audit-imported-role",
				"description": "Imported",
				"scopeType":   store.RoleScopeSystem,
				"permissions": []string{"agent.read"},
			},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var importResp struct {
		Created int `json:"created"`
		Items   []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &importResp))
	require.Equal(t, 1, importResp.Created)
	require.Len(t, importResp.Items, 1)
	importedID := importResp.Items[0].ID

	// 5. Delete
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/admin/roles/"+created.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Verify all 5 MutationAuditRecord rows.
	cases := []struct {
		mutationType string
		targetID     string
		wantBefore   string
		wantAfter    string
	}{
		{
			mutationType: "role_definition_create",
			targetID:     created.ID,
			wantAfter:    "audit-custom-role",
		},
		{
			mutationType: "role_definition_update",
			targetID:     created.ID,
			wantBefore:   "audit-custom-role",
			wantAfter:    "audit-custom-role-v2",
		},
		{
			mutationType: "role_definition_duplicate",
			targetID:     duplicated.ID,
			wantBefore:   created.ID,
			wantAfter:    "audit-custom-role-copy",
		},
		{
			mutationType: "role_definition_import",
			targetID:     importedID,
			wantAfter:    "audit-imported-role",
		},
		{
			mutationType: "role_definition_delete",
			targetID:     created.ID,
			wantBefore:   "audit-custom-role-v2",
			wantAfter:    `"deleted":true`,
		},
	}

	for _, tc := range cases {
		audits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: tc.mutationType,
			TargetType:   "role_definition",
			TargetID:     tc.targetID,
			Limit:        10,
		})
		require.NoError(t, err, tc.mutationType)
		require.Equal(t, 1, total, tc.mutationType)
		require.Len(t, audits, 1, tc.mutationType)
		assert.Equal(t, DevUserID, audits[0].ActorPrincipalID, tc.mutationType)
		if tc.wantBefore != "" {
			assert.Contains(t, audits[0].BeforeSummary, tc.wantBefore, tc.mutationType)
		}
		if tc.wantAfter != "" {
			assert.Contains(t, audits[0].AfterSummary, tc.wantAfter, tc.mutationType)
		}
	}

	// Verify all 5 operational log lines use actor_id and omit actor email.
	logText := logs.String()
	for _, msg := range []string{
		"role definition created",
		"role definition updated",
		"role definition duplicated",
		"role definition imported",
		"role definition deleted",
	} {
		line := findLogLineContaining(logText, msg)
		require.NotEmpty(t, line, "expected log line for %q", msg)
		assert.Contains(t, line, "actor_id="+DevUserID, msg)
		assert.NotContains(t, line, NewDevUser(DevUserConfig{}).Email(), msg)
	}
}

func TestChatLinkVerification_EmitsMutationAuditAndOmitsUserEmail(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	svc := NewTelegramLinkService()
	defer svc.Close()
	srv.telegramLinkService = svc
	svc.RegisterCode("LINK-42", "tg-user-42")

	const (
		userID    = "chat-link-user-1"
		userEmail = "chat-link-user@example.com"
	)

	logs := captureOplogTestLogs(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/telegram/link/verify", strings.NewReader(`{"code":"LINK-42"}`))
	req = req.WithContext(contextWithIdentity(req.Context(), NewAuthenticatedUser(userID, userEmail, "Chat User", "member", "web")))
	rec := httptest.NewRecorder()

	srv.handleTelegramLinkVerify(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	audits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "chat_account_link",
		TargetType:   "user",
		TargetID:     userID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, audits, 1)
	assert.Equal(t, userID, audits[0].ActorPrincipalID)
	assert.Equal(t, userID, audits[0].TargetID)
	assert.Contains(t, audits[0].AfterSummary, `"provider":"telegram"`)
	assert.Contains(t, audits[0].AfterSummary, `"provider_user_id":"tg-user-42"`)
	assert.Contains(t, audits[0].AfterSummary, `"user_id":"`+userID+`"`)

	line := findLogLineContaining(logs.String(), "Telegram account linked")
	require.NotEmpty(t, line, "expected Telegram account linked log")
	assert.Contains(t, line, "telegram_user_id=tg-user-42")
	assert.Contains(t, line, "user_id="+userID)
	assert.NotContains(t, line, "user_email")
	assert.NotContains(t, line, userEmail)
}

func TestSeedAdminReconciliation_EmitsMutationAuditsAndOmitsEmail(t *testing.T) {
	_, s := testServer(t)
	ctx := context.Background()

	superAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)

	anchor := &store.User{
		ID:          tid("reconcile-anchor"),
		Email:       "anchor-admin@example.com",
		DisplayName: "Anchor Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, anchor))

	configAdmin := &store.User{
		ID:          tid("reconcile-config-admin"),
		Email:       "removed-config-admin@example.com",
		DisplayName: "Removed Config Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, configAdmin))
	configBinding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      configAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	uiAdmin := &store.User{
		ID:          tid("reconcile-ui-admin"),
		Email:       "ui-promoted-admin@example.com",
		DisplayName: "UI Promoted Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, uiAdmin))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      uiAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	logs := captureOplogTestLogs(t)
	demotionSafe, err := ReconcileSuperAdminBindings(ctx, s, []string{anchor.Email}, store.UserRoleMember)
	require.NoError(t, err)
	assert.True(t, demotionSafe)

	// Verify system-actor MutationAuditRecord for demotion.
	demoteAudits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "admin_reconcile_demote",
		TargetType:   "user",
		TargetID:     configAdmin.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, demoteAudits, 1)
	assert.Equal(t, "system", demoteAudits[0].ActorPrincipalKind)
	assert.Equal(t, store.SystemReconcileCreatedBy, demoteAudits[0].ActorPrincipalID)
	assert.Contains(t, demoteAudits[0].BeforeSummary, configAdmin.Email)
	assert.Contains(t, demoteAudits[0].AfterSummary, store.UserRoleMember)

	// Verify system-actor MutationAuditRecord for orphaned binding deletion.
	bindingAudits, total, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: "admin_reconcile_binding_delete",
		TargetType:   "role_binding",
		TargetID:     configBinding.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, bindingAudits, 1)
	assert.Equal(t, "system", bindingAudits[0].ActorPrincipalKind)
	assert.Equal(t, store.SystemReconcileCreatedBy, bindingAudits[0].ActorPrincipalID)
	assert.Contains(t, bindingAudits[0].BeforeSummary, configAdmin.Email)
	assert.Contains(t, bindingAudits[0].AfterSummary, `"deleted":true`)

	// Verify all 3 operational log lines omit email.
	logText := logs.String()
	skipLine := findLogLineContaining(logText, "skipping demotion for UI-promoted admin")
	require.NotEmpty(t, skipLine)
	assert.Contains(t, skipLine, "user_id="+uiAdmin.ID)
	assert.NotContains(t, skipLine, uiAdmin.Email)

	demoteLine := findLogLineContaining(logText, "demoting user: removed from AdminEmails")
	require.NotEmpty(t, demoteLine)
	assert.Contains(t, demoteLine, "user_id="+configAdmin.ID)
	assert.NotContains(t, demoteLine, configAdmin.Email)

	deleteLine := findLogLineContaining(logText, "deleting orphaned super-admin binding")
	require.NotEmpty(t, deleteLine)
	assert.Contains(t, deleteLine, "user_id="+configAdmin.ID)
	assert.Contains(t, deleteLine, "binding_id="+configBinding.ID)
	assert.NotContains(t, deleteLine, configAdmin.Email)
}

func TestProxyDriverCreateRefusal_EmitsInviteAuditAndOmitsEmailFromOpLog(t *testing.T) {
	logs := captureOplogTestLogs(t)
	const (
		endpoint = "invite"
		actorID  = "actor-proxy-refusal"
		email    = "driver-principal@example.com"
	)

	logProxyDriverCreateRefusal(endpoint, actorID, email)

	logText := logs.String()
	opLine := findLogLineContaining(logText, "user creation refused")
	require.NotEmpty(t, opLine, "expected operational refusal warning")
	assert.Contains(t, opLine, "endpoint="+endpoint)
	assert.Contains(t, opLine, "actor="+actorID)
	assert.Contains(t, opLine, "reason="+proxyDriverPrincipalLogReason)
	assert.NotContains(t, opLine, email, "operational warning must not contain email")

	auditLine := findLogLineContaining(logText, "authz: "+string(inviteAuditUserCreationRefused))
	require.NotEmpty(t, auditLine, "expected hub.audit refusal event")
	assert.Contains(t, auditLine, "subsystem=hub.audit")
	assert.Contains(t, auditLine, "email="+email)
	assert.Contains(t, auditLine, "actor_id="+actorID)
	assert.Contains(t, auditLine, "endpoint="+endpoint)
	assert.Contains(t, auditLine, "fail_reason="+proxyDriverPrincipalLogReason)
	assert.Contains(t, auditLine, "success=false")
}
