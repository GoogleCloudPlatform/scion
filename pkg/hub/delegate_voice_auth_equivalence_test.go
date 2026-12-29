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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// ---------------------------------------------------------------------------
// Self-contained test harness helpers (shard-independent).
// ---------------------------------------------------------------------------

type authEquivSpyDispatcher struct {
	AgentDispatcher
	mu    sync.Mutex
	count int
}

func (d *authEquivSpyDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, _ *messages.StructuredMessage) error {
	d.mu.Lock()
	d.count++
	d.mu.Unlock()
	return nil
}

func (d *authEquivSpyDispatcher) dispatchedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.count
}

// authEquivToolProvider is a minimal offline voiceproto.Provider used only to
// drive a real voiceproto.Session so it mints a genuine, unforgeable
// *voiceproto.DispatchAuthorization token for Voice Mode dispatch checks.
type authEquivToolProvider struct {
	call voiceproto.ProviderToolCall
}

func (p *authEquivToolProvider) PlanUtterance(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	cp := p.call
	return voiceproto.ProviderPlan{ToolCall: &cp}, nil
}

func (p *authEquivToolProvider) RespondToReceipt(_ context.Context, _ string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Sent to " + receipt.Recipient, FrameCount: 1}, nil
}

func (p *authEquivToolProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount < 1 {
		frameCount = 1
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

type authEquivCapturingDispatcher struct {
	mu   sync.Mutex
	auth *voiceproto.DispatchAuthorization
}

func (d *authEquivCapturingDispatcher) ResolveTarget(_ context.Context, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied}, nil
}

func (d *authEquivCapturingDispatcher) Dispatch(_ context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.auth = req.Authorization
	d.mu.Unlock()
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg-captured",
		Recipient: req.TargetHint,
		Project:   req.ProjectHint,
	}, nil
}

func (d *authEquivCapturingDispatcher) Reconcile(_ context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
}

func mintAuthEquivDispatchAuth(t *testing.T, reqID string) *voiceproto.DispatchAuthorization {
	t.Helper()
	ctx := context.Background()
	capDisp := &authEquivCapturingDispatcher{}
	prov := &authEquivToolProvider{
		call: voiceproto.ProviderToolCall{
			ProviderToolCallID: "call-" + reqID,
			RequestID:          reqID,
			TargetHint:         "agent",
			ProjectHint:        "proj",
			Body:               "check",
		},
	}
	sess := voiceproto.NewSession(prov, capDisp, voiceproto.SessionConfig{SessionID: "sess-" + reqID})
	defer sess.Close()
	_, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  "sess-" + reqID,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)
	require.NoError(t, sess.HandleInputStart(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       1,
		UtteranceID: "utt-" + reqID,
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}, reqID, "check"))
	require.NoError(t, sess.HandleInputEnd(ctx, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       1,
		UtteranceID: "utt-" + reqID,
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndStop,
	}))
	capDisp.mu.Lock()
	auth := capDisp.auth
	capDisp.mu.Unlock()
	require.NotNil(t, auth)
	require.True(t, auth.Valid())
	return auth
}

func authEquivBindSystemRole(t *testing.T, s store.Store, userID, roleName string) string {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	rb, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	return rb.ID
}

func authEquivBindProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) string {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	rb, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	return rb.ID
}

func authEquivMintWebJWT(t *testing.T, srv *Server, u *store.User, viewAsMember bool) string {
	t.Helper()
	tok, _, err := srv.userTokenService.MintAccessToken(UserTokenSubject{
		UserID:            u.ID,
		Email:             u.Email,
		DisplayName:       u.DisplayName,
		Role:              u.Role,
		SessionGeneration: u.SessionGeneration,
		ClientType:        ClientTypeWeb,
		ViewAsMember:      viewAsMember,
	})
	require.NoError(t, err)
	return tok
}

func authEquivMintUAT(t *testing.T, s store.Store, userID, projectID string, scopes []string) string {
	t.Helper()
	raw := "scion_pat_" + uuid.NewString()
	sum := sha256.Sum256([]byte(raw))
	exp := time.Now().Add(time.Hour)
	require.NoError(t, s.CreateUserAccessToken(context.Background(), &store.UserAccessToken{
		ID:        uuid.NewString(),
		UserID:    userID,
		Name:      "auth-equiv-uat",
		Prefix:    raw[:14],
		KeyHash:   hex.EncodeToString(sum[:]),
		ProjectID: projectID,
		Scopes:    scopes,
		ExpiresAt: &exp,
		Created:   time.Now(),
	}))
	return raw
}

func authEquivDoHTTP(t *testing.T, srv *Server, method, path, bearer, agentTok string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if agentTok != "" {
		req.Header.Set("X-Scion-Agent-Token", agentTok)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// authEquivAdmitVoice runs the real Hub middleware chain on an HTTP request and
// invokes voiceDeps.AdmitRequest so both the returned request context and
// AuthSnapshot match a real Voice Mode WebSocket session (where ServeHTTP
// passes r.Context() and admit.Snapshot into serveConn — including
// contextWithViewAsMember, SessionGeneration, TokenExpiry, and CredentialKind).
func authEquivAdmitVoice(t *testing.T, srv *Server, bearer, agentTok string) (context.Context, hubvoice.AdmitResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if agentTok != "" {
		req.Header.Set("X-Scion-Agent-Token", agentTok)
	}
	var (
		voiceCtx context.Context
		admit    hubvoice.AdmitResult
		reached  bool
	)
	rec := httptest.NewRecorder()
	srv.applyMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = true
		voiceCtx = r.Context()
		admit = voiceDeps{s: srv}.AdmitRequest(r)
	})).ServeHTTP(rec, req)
	if !reached {
		return context.Background(), hubvoice.AdmitResult{Status: rec.Code}
	}
	return voiceCtx, admit
}

// ---------------------------------------------------------------------------
// 1. Outbound Send & Target Resolution Equivalence
// ---------------------------------------------------------------------------

// TestAuthEquivalence_HTTPDelegateAndVoiceMode_SendAndTargetAccess verifies
// that POST /api/v1/delegate/messages (HTTP delegate path) and Voice Mode's
// ResolveDelegateTarget + DispatchDelegate reach identical allow/deny
// decisions across roles, view_as_member, live access changes, agent
// message_mode, user standing transitions, deleted agents, and experiment off.
func TestAuthEquivalence_HTTPDelegateAndVoiceMode_SendAndTargetAccess(t *testing.T) {
	type sendCase struct {
		name string
		// setup seeds the caller, target agent, and returns the caller's web JWT,
		// admitted Voice request context + AuthSnapshot (captured before any
		// mid-session mutation), target project, and target agent.
		setup func(t *testing.T, srv *Server, s store.Store) (bearer string, voiceCtx context.Context, snap hubvoice.AuthSnapshot, proj *store.Project, target *store.Agent)
		want  bool
	}

	seedBase := func(t *testing.T, srv *Server, s store.Store, msgMode string) (proj *store.Project, owner *store.User, ag *store.Agent) {
		t.Helper()
		ctx := context.Background()
		setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
		owner = &store.User{
			ID:          uuid.NewString(),
			Email:       "owner-" + uuid.NewString()[:8] + "@example.com",
			DisplayName: "Owner",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, s.CreateUser(ctx, owner))
		authEquivBindSystemRole(t, s, owner.ID, store.SystemRoleHubMember)

		proj = &store.Project{ID: uuid.NewString(), Name: "Equiv Project", Slug: "equiv-proj-" + uuid.NewString()[:6]}
		require.NoError(t, s.CreateProject(ctx, proj))
		authEquivBindProjectRole(t, s, owner.ID, proj.ID, store.ProjectRoleMember)

		ag = &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "worker-" + uuid.NewString()[:6],
			Name:        "Worker Agent",
			ProjectID:   proj.ID,
			OwnerID:     owner.ID,
			Ancestry:    []string{owner.ID},
			MessageMode: msgMode,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		return proj, owner, ag
	}

	newUser := func(t *testing.T, s store.Store, role, sysRole string) *store.User {
		t.Helper()
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       "u-" + uuid.NewString()[:8] + "@example.com",
			DisplayName: "User",
			Role:        role,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, s.CreateUser(context.Background(), u))
		if sysRole != "" {
			authEquivBindSystemRole(t, s, u.ID, sysRole)
		}
		return u
	}

	cases := []sendCase{
		{
			name: "super_admin_without_project_role_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				admin := newUser(t, s, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
				tok := authEquivMintWebJWT(t, srv, admin, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "project_admin_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				pAdmin := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, s, pAdmin.ID, proj.ID, store.ProjectRoleAdmin)
				tok := authEquivMintWebJWT(t, srv, pAdmin, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "project_member_with_ancestry_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "project_member_without_ancestry_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				member := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)
				tok := authEquivMintWebJWT(t, srv, member, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "project_viewer_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				viewer := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, s, viewer.ID, proj.ID, store.ProjectRoleViewer)
				tok := authEquivMintWebJWT(t, srv, viewer, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "outsider_without_project_role_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				outsider := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				tok := authEquivMintWebJWT(t, srv, outsider, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "admin_view_as_member_without_project_role_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				admin := newUser(t, s, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
				tok := authEquivMintWebJWT(t, srv, admin, true)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "admin_view_as_member_with_project_admin_role_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				admin := newUser(t, s, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
				authEquivBindProjectRole(t, s, admin.ID, proj.ID, store.ProjectRoleAdmin)
				tok := authEquivMintWebJWT(t, srv, admin, true)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "project_access_revoked_mid_session_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				pAdmin := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				bindingID := authEquivBindProjectRole(t, s, pAdmin.ID, proj.ID, store.ProjectRoleAdmin)
				tok := authEquivMintWebJWT(t, srv, pAdmin, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				// Revoke project access after admission.
				require.NoError(t, s.DeleteRoleBinding(context.Background(), bindingID))
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "project_access_revoked_then_restored_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeProject)
				pAdmin := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				bindingID := authEquivBindProjectRole(t, s, pAdmin.ID, proj.ID, store.ProjectRoleAdmin)
				tok := authEquivMintWebJWT(t, srv, pAdmin, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				require.NoError(t, s.DeleteRoleBinding(context.Background(), bindingID))
				authEquivBindProjectRole(t, s, pAdmin.ID, proj.ID, store.ProjectRoleAdmin)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "agent_message_mode_none_denied_for_owner",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeNone)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "agent_message_mode_none_denied_for_super_admin",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeNone)
				admin := newUser(t, s, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
				tok := authEquivMintWebJWT(t, srv, admin, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "agent_message_mode_owner_non_ancestor_member_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeOwner)
				otherMember := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, s, otherMember.ID, proj.ID, store.ProjectRoleMember)
				tok := authEquivMintWebJWT(t, srv, otherMember, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "agent_message_mode_owner_ancestor_with_project_access_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeOwner)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "agent_message_mode_direct_non_ancestor_member_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, _, ag := seedBase(t, srv, s, store.MessageModeDirect)
				otherMember := newUser(t, s, store.UserRoleMember, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, s, otherMember.ID, proj.ID, store.ProjectRoleMember)
				tok := authEquivMintWebJWT(t, srv, otherMember, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "agent_message_mode_direct_ancestor_with_project_access_allowed",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeDirect)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: true,
		},
		{
			name: "deleted_agent_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				require.NoError(t, s.DeleteAgent(context.Background(), ag.ID))
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "suspended_user_mid_session_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				owner.Status = store.UserStatusSuspended
				require.NoError(t, s.UpdateUser(context.Background(), owner))
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "inactive_invited_user_mid_session_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				owner.Status = store.UserStatusInvited
				require.NoError(t, s.UpdateUser(context.Background(), owner))
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "deleted_user_mid_session_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				require.NoError(t, s.DeleteUser(context.Background(), owner.ID))
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
		{
			name: "experiment_voice_mode_disabled_denied",
			setup: func(t *testing.T, srv *Server, s store.Store) (string, context.Context, hubvoice.AuthSnapshot, *store.Project, *store.Agent) {
				proj, owner, ag := seedBase(t, srv, s, store.MessageModeProject)
				tok := authEquivMintWebJWT(t, srv, owner, false)
				vCtx, admit := authEquivAdmitVoice(t, srv, tok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
				return tok, vCtx, admit.Snapshot, proj, ag
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			spy := &authEquivSpyDispatcher{}
			srv.dispatcher = spy

			bearer, voiceCtx, snap, proj, target := tc.setup(t, srv, s)
			vDeps := voiceDeps{s: srv}

			// 1. HTTP delegate send path: POST /api/v1/delegate/messages
			beforeHTTP := spy.dispatchedCount()
			httpRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/delegate/messages", bearer, "", map[string]any{
				"agentId": target.ID,
				"message": "http equiv ping",
			})
			httpAllowed := httpRec.Code == http.StatusOK
			httpDispatched := spy.dispatchedCount() - beforeHTTP

			// 2. Voice Mode target resolution path: ResolveDelegateTarget
			resolveRes, resolveErr := vDeps.ResolveDelegateTarget(voiceCtx, snap, voiceproto.ResolveTargetRequest{
				TargetHint:  target.Slug,
				ProjectHint: proj.Slug,
			})
			require.NoError(t, resolveErr)
			voiceResolveAllowed := resolveRes.Outcome == voiceproto.ResolveOutcomeResolved

			// 3. Voice Mode dispatch path: DispatchDelegate (with real session-minted auth token)
			reqID := "equiv-req-" + uuid.NewString()[:8]
			beforeVoice := spy.dispatchedCount()
			voiceRec, voiceErr := vDeps.DispatchDelegate(voiceCtx, snap, voiceproto.DispatchRequest{
				RequestID:     reqID,
				TargetHint:    target.Slug,
				ProjectHint:   proj.Slug,
				Body:          "voice equiv ping",
				Authorization: mintAuthEquivDispatchAuth(t, reqID),
			})
			require.NoError(t, voiceErr)
			voiceDispatchAllowed := voiceRec.Outcome == voiceproto.ToolOutcomeAccepted
			voiceDispatched := spy.dispatchedCount() - beforeVoice

			// Core equivalence assertions: HTTP delegate and Voice Mode must agree.
			assert.Equal(t, tc.want, httpAllowed, "HTTP POST /api/v1/delegate/messages status=%d body=%s", httpRec.Code, httpRec.Body.String())
			assert.Equal(t, tc.want, voiceResolveAllowed, "Voice ResolveDelegateTarget outcome=%s reason=%s", resolveRes.Outcome, resolveRes.Reason)
			assert.Equal(t, tc.want, voiceDispatchAllowed, "Voice DispatchDelegate outcome=%s reason=%s", voiceRec.Outcome, voiceRec.Reason)
			assert.Equal(t, httpAllowed, voiceDispatchAllowed, "HTTP delegate and Voice Mode dispatch diverged")
			assert.Equal(t, httpAllowed, voiceResolveAllowed, "HTTP delegate and Voice Mode target resolution diverged")

			if tc.want {
				assert.Equal(t, 1, httpDispatched, "allowed HTTP delegate send must dispatch once")
				assert.Equal(t, 1, voiceDispatched, "allowed Voice Mode send must dispatch once")
			} else {
				assert.Equal(t, 0, httpDispatched, "denied HTTP delegate send must not dispatch")
				assert.Equal(t, 0, voiceDispatched, "denied Voice Mode send must not dispatch")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. Reply Presentation, Recall, Source Reopen & Cross-User Isolation
// ---------------------------------------------------------------------------

// TestAuthEquivalence_HTTPDelegateAndVoiceMode_ReplyRecallAndCrossUserIsolation
// verifies that HTTP delegate reply/source reads (GET /api/v1/delegate/replies,
// GET /api/v1/delegate/sources/{id}) and Voice Mode reply/recall paths
// (ListPendingReplies, ResolvePendingReply, ReadRecall) agree across owner
// standing, role/view_as_member, project revocation, agent message_mode,
// deleted agents, cross-user isolation, and hub.voice_mode disabled.
func TestAuthEquivalence_HTTPDelegateAndVoiceMode_ReplyRecallAndCrossUserIsolation(t *testing.T) {
	const secretReplyBody = "EQUIV-CONFIDENTIAL-REPLY-BODY-42"

	type replyFixture struct {
		srv           *Server
		s             store.Store
		proj          *store.Project
		agent         *store.Agent
		owner         *store.User
		ownerBinding  string
		replyID       string
		replyMsgID    string
		ownerBearer   string
		ownerVoiceCtx context.Context
		ownerSnapshot hubvoice.AuthSnapshot
	}

	seedReplyFixture := func(t *testing.T, ownerIsSuperAdmin, bindOwnerProjectRole, ownerViewAsMember bool) replyFixture {
		t.Helper()
		ctx := context.Background()
		srv, s := testServer(t)
		srv.dispatcher = &authEquivSpyDispatcher{}
		setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

		role := store.UserRoleMember
		sysRole := store.SystemRoleHubMember
		if ownerIsSuperAdmin {
			role = store.UserRoleAdmin
			sysRole = store.SystemRoleSuperAdmin
		}
		owner := &store.User{
			ID:          uuid.NewString(),
			Email:       "rep-owner-" + uuid.NewString()[:8] + "@example.com",
			DisplayName: "Owner",
			Role:        role,
			Status:      store.UserStatusActive,
		}
		require.NoError(t, s.CreateUser(ctx, owner))
		authEquivBindSystemRole(t, s, owner.ID, sysRole)

		proj := &store.Project{ID: uuid.NewString(), Name: "Reply Proj", Slug: "reply-proj-" + uuid.NewString()[:6]}
		require.NoError(t, s.CreateProject(ctx, proj))
		var ownerBinding string
		if bindOwnerProjectRole {
			ownerBinding = authEquivBindProjectRole(t, s, owner.ID, proj.ID, store.ProjectRoleMember)
		}

		ag := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "replier-" + uuid.NewString()[:6],
			Name:        "Replier Agent",
			ProjectID:   proj.ID,
			OwnerID:     owner.ID,
			Ancestry:    []string{owner.ID},
			MessageMode: store.MessageModeProject,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))

		// Seed a real outbound delegate send + real agent reply using an
		// unrestricted token for the owner so the pending reply exists.
		seedTok := authEquivMintWebJWT(t, srv, owner, false)
		sendRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/delegate/messages", seedTok, "", map[string]any{
			"agentId": ag.ID,
			"message": "status please",
		})
		require.Equal(t, http.StatusOK, sendRec.Code, sendRec.Body.String())
		var sendResp hubdelegate.SendMessageResponse
		require.NoError(t, json.Unmarshal(sendRec.Body.Bytes(), &sendResp))

		agentTok, err := srv.GenerateAgentToken(ag.ID, proj.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)
		replyRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/agents/"+ag.ID+"/outbound-message", "", agentTok, map[string]any{
			"conversation_ref":    "conv:" + sendResp.ConversationID,
			"reply_to_message_id": sendResp.MessageID,
			"msg":                 secretReplyBody,
		})
		require.Equal(t, http.StatusOK, replyRec.Code, replyRec.Body.String())

		// Locate the persisted pending reply ID.
		listRec := authEquivDoHTTP(t, srv, http.MethodGet, "/api/v1/delegate/replies", seedTok, "", nil)
		require.Equal(t, http.StatusOK, listRec.Code)
		var listResp hubdelegate.ListRepliesResponse
		require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
		require.Len(t, listResp.Replies, 1)

		callerTok := authEquivMintWebJWT(t, srv, owner, ownerViewAsMember)
		vCtx, admit := authEquivAdmitVoice(t, srv, callerTok, "")
		require.Equal(t, http.StatusOK, admit.Status)

		return replyFixture{
			srv:           srv,
			s:             s,
			proj:          proj,
			agent:         ag,
			owner:         owner,
			ownerBinding:  ownerBinding,
			replyID:       listResp.Replies[0].ID,
			replyMsgID:    listResp.Replies[0].MessageID,
			ownerBearer:   callerTok,
			ownerVoiceCtx: vCtx,
			ownerSnapshot: admit.Snapshot,
		}
	}

	type replyCase struct {
		name  string
		setup func(t *testing.T) (f replyFixture, bearer string, voiceCtx context.Context, snap hubvoice.AuthSnapshot, expectCrossUserAckDenied bool)
		want  bool
	}

	cases := []replyCase{
		{
			name: "owner_project_member_allowed",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: true,
		},
		{
			name: "cross_user_same_project_member_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				bob := &store.User{
					ID:          uuid.NewString(),
					Email:       "bob-same-proj@example.com",
					DisplayName: "Bob",
					Role:        store.UserRoleMember,
					Status:      store.UserStatusActive,
				}
				require.NoError(t, f.s.CreateUser(context.Background(), bob))
				authEquivBindSystemRole(t, f.s, bob.ID, store.SystemRoleHubMember)
				authEquivBindProjectRole(t, f.s, bob.ID, f.proj.ID, store.ProjectRoleMember)
				bobTok := authEquivMintWebJWT(t, f.srv, bob, false)
				vCtx, admit := authEquivAdmitVoice(t, f.srv, bobTok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return f, bobTok, vCtx, admit.Snapshot, true
			},
			want: false,
		},
		{
			name: "cross_user_outsider_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				carol := &store.User{
					ID:          uuid.NewString(),
					Email:       "carol-outsider@example.com",
					DisplayName: "Carol",
					Role:        store.UserRoleMember,
					Status:      store.UserStatusActive,
				}
				require.NoError(t, f.s.CreateUser(context.Background(), carol))
				authEquivBindSystemRole(t, f.s, carol.ID, store.SystemRoleHubMember)
				carolTok := authEquivMintWebJWT(t, f.srv, carol, false)
				vCtx, admit := authEquivAdmitVoice(t, f.srv, carolTok, "")
				require.Equal(t, http.StatusOK, admit.Status)
				return f, carolTok, vCtx, admit.Snapshot, true
			},
			want: false,
		},
		{
			name: "owner_project_access_revoked_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				require.NoError(t, f.s.DeleteRoleBinding(context.Background(), f.ownerBinding))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "owner_agent_message_mode_none_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				f.agent.MessageMode = store.MessageModeNone
				require.NoError(t, f.s.UpdateAgent(context.Background(), f.agent))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "owner_deleted_agent_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				require.NoError(t, f.s.DeleteAgent(context.Background(), f.agent.ID))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "owner_suspended_mid_session_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				f.owner.Status = store.UserStatusSuspended
				require.NoError(t, f.s.UpdateUser(context.Background(), f.owner))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "owner_invited_inactive_mid_session_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				f.owner.Status = store.UserStatusInvited
				require.NoError(t, f.s.UpdateUser(context.Background(), f.owner))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "owner_deleted_mid_session_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				require.NoError(t, f.s.DeleteUser(context.Background(), f.owner.ID))
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "admin_owner_view_as_member_without_project_role_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, true, false, true)
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
		{
			name: "admin_owner_view_as_member_with_project_role_allowed",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, true, true, true)
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: true,
		},
		{
			name: "experiment_voice_mode_disabled_denied",
			setup: func(t *testing.T) (replyFixture, string, context.Context, hubvoice.AuthSnapshot, bool) {
				f := seedReplyFixture(t, false, true, false)
				setServerExperimentDefault(t, f.srv, experiments.VoiceMode, false)
				return f, f.ownerBearer, f.ownerVoiceCtx, f.ownerSnapshot, false
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, bearer, voiceCtx, snap, checkCrossUserAck := tc.setup(t)
			vDeps := voiceDeps{s: f.srv}

			// 1. HTTP GET /api/v1/delegate/replies
			httpListRec := authEquivDoHTTP(t, f.srv, http.MethodGet, "/api/v1/delegate/replies", bearer, "", nil)
			httpListHasReply := false
			if httpListRec.Code == http.StatusOK {
				var resp hubdelegate.ListRepliesResponse
				require.NoError(t, json.Unmarshal(httpListRec.Body.Bytes(), &resp))
				for _, r := range resp.Replies {
					if r.ID == f.replyID {
						httpListHasReply = true
					}
				}
			}

			// 2. HTTP GET /api/v1/delegate/sources/{replyMsgID}
			httpSrcRec := authEquivDoHTTP(t, f.srv, http.MethodGet, "/api/v1/delegate/sources/"+f.replyMsgID, bearer, "", nil)
			httpSrcAllowed := httpSrcRec.Code == http.StatusOK

			// 3. Voice Mode ListPendingReplies & ResolvePendingReply
			voiceList, err := vDeps.ListPendingReplies(voiceCtx, snap)
			require.NoError(t, err)
			voiceListHasReply := false
			for _, r := range voiceList {
				if r.ReplyID == f.replyID {
					voiceListHasReply = true
				}
			}
			_, voiceResolveAllowed, err := vDeps.ResolvePendingReply(voiceCtx, snap, f.replyID)
			require.NoError(t, err)

			// 4. Voice Mode ReadRecall (KindReplies)
			facts, recallErr := vDeps.ReadRecall(voiceCtx, snap, recall.Query{
				Requests: []recall.FactRequest{{
					Kind:        recall.KindReplies,
					TargetHint:  f.agent.Slug,
					ProjectHint: f.proj.Slug,
					Limit:       5,
				}},
			})
			voiceRecallAllowed := recallErr == nil && facts.Status == recall.StatusOK && len(facts.Facts) > 0

			// Equivalence assertions across all HTTP delegate and Voice Mode read surfaces.
			assert.Equal(t, tc.want, httpListHasReply, "HTTP GET /api/v1/delegate/replies code=%d", httpListRec.Code)
			assert.Equal(t, tc.want, httpSrcAllowed, "HTTP GET /api/v1/delegate/sources code=%d body=%s", httpSrcRec.Code, httpSrcRec.Body.String())
			assert.Equal(t, tc.want, voiceListHasReply, "Voice ListPendingReplies")
			assert.Equal(t, tc.want, voiceResolveAllowed, "Voice ResolvePendingReply")
			assert.Equal(t, tc.want, voiceRecallAllowed, "Voice ReadRecall status=%s err=%v", facts.Status, recallErr)

			if !tc.want {
				assert.NotContains(t, httpListRec.Body.String(), secretReplyBody, "denied HTTP replies list must not leak body")
				assert.NotContains(t, httpSrcRec.Body.String(), secretReplyBody, "denied HTTP source reopen must not leak body")
			}
			if checkCrossUserAck {
				ackRec := authEquivDoHTTP(t, f.srv, http.MethodPost, "/api/v1/delegate/replies/"+f.replyID+"/ack", bearer, "", map[string]any{
					"action": "acknowledged",
				})
				assert.Equal(t, http.StatusNotFound, ackRec.Code, "cross-user ack must fail with 404")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. Credential Admission (with Explicit Documented Policy Differences)
//    & Proactive Update Source Access Equivalence
// ---------------------------------------------------------------------------

// TestAuthEquivalence_HTTPDelegateAndVoiceMode_CredentialsAndProactiveSource
// verifies credential admission equivalence between HTTP delegate endpoints and
// Voice Mode (/api/v1/voice/ws + AdmitRequest), explicitly asserting documented
// intentional policy differences (such as Scoped UAT admission on
// POST /api/v1/delegate/messages vs SessionOnly on GET /api/v1/delegate and
// Voice Mode), and verifies VerifyUpdateSourceAccess parity for proactive
// updates.
func TestAuthEquivalence_HTTPDelegateAndVoiceMode_CredentialsAndProactiveSource(t *testing.T) {
	t.Run("credential_admission_matrix", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		srv.dispatcher = &authEquivSpyDispatcher{}
		setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

		alice := &store.User{
			ID:          uuid.NewString(),
			Email:       "cred-alice@example.com",
			DisplayName: "Alice",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		suspended := &store.User{
			ID:          uuid.NewString(),
			Email:       "cred-susp@example.com",
			DisplayName: "Suspended",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusSuspended,
		}
		invited := &store.User{
			ID:          uuid.NewString(),
			Email:       "cred-inv@example.com",
			DisplayName: "Invited",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusInvited,
		}
		toDelete := &store.User{
			ID:          uuid.NewString(),
			Email:       "cred-del@example.com",
			DisplayName: "Deleted",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}
		for _, u := range []*store.User{alice, suspended, invited, toDelete} {
			require.NoError(t, s.CreateUser(ctx, u))
			authEquivBindSystemRole(t, s, u.ID, store.SystemRoleHubMember)
		}

		projA := &store.Project{ID: uuid.NewString(), Name: "Cred A", Slug: "cred-a"}
		projB := &store.Project{ID: uuid.NewString(), Name: "Cred B", Slug: "cred-b"}
		require.NoError(t, s.CreateProject(ctx, projA))
		require.NoError(t, s.CreateProject(ctx, projB))
		for _, u := range []*store.User{alice, suspended, invited, toDelete} {
			authEquivBindProjectRole(t, s, u.ID, projA.ID, store.ProjectRoleMember)
		}
		authEquivBindProjectRole(t, s, alice.ID, projB.ID, store.ProjectRoleMember)

		agentA := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "cred-agent-a",
			Name:        "Cred Agent A",
			ProjectID:   projA.ID,
			OwnerID:     alice.ID,
			Ancestry:    []string{alice.ID},
			MessageMode: store.MessageModeProject,
		}
		require.NoError(t, s.CreateAgent(ctx, agentA))

		aliceWebJWT := authEquivMintWebJWT(t, srv, alice, false)
		suspWebJWT := authEquivMintWebJWT(t, srv, suspended, false)
		invWebJWT := authEquivMintWebJWT(t, srv, invited, false)
		deletedWebJWT := authEquivMintWebJWT(t, srv, toDelete, false)
		require.NoError(t, s.DeleteUser(ctx, toDelete.ID))

		agentTok, err := srv.GenerateAgentToken(agentA.ID, projA.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)

		uatAuthorized := authEquivMintUAT(t, s, alice.ID, projA.ID, []string{"project:read", "agent:message"})
		uatReadOnly := authEquivMintUAT(t, s, alice.ID, projA.ID, []string{"project:read"})
		uatWrongProject := authEquivMintUAT(t, s, alice.ID, projB.ID, []string{"project:read", "agent:message"})

		type credCase struct {
			name             string
			experimentOn     bool
			bearer           string
			agentTok         string
			wantDelegateGet  bool
			wantDelegateSend bool
			wantVoiceAdmit   bool
			policyNote       string
		}

		cases := []credCase{
			{
				name:             "interactive_web_session_jwt",
				experimentOn:     true,
				bearer:           aliceWebJWT,
				wantDelegateGet:  true,
				wantDelegateSend: true,
				wantVoiceAdmit:   true,
			},
			{
				name:             "anonymous_unauthenticated",
				experimentOn:     true,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "agent_jwt",
				experimentOn:     true,
				agentTok:         agentTok,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "scoped_uat_with_agent_message_in_project",
				experimentOn:     true,
				bearer:           uatAuthorized,
				wantDelegateGet:  false, // SessionOnly(ReasonInteractiveState)
				wantDelegateSend: true,  // authzop delegate.message.send explicitly admits CredentialScopedUAT
				wantVoiceAdmit:   false, // SessionOnly(ReasonInteractiveState)
				policyNote:       "intentional policy difference: POST /api/v1/delegate/messages admits CredentialScopedUAT while GET /api/v1/delegate and /api/v1/voice/ws are SessionOnly",
			},
			{
				name:             "scoped_uat_missing_agent_message_scope",
				experimentOn:     true,
				bearer:           uatReadOnly,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "scoped_uat_wrong_project_boundary",
				experimentOn:     true,
				bearer:           uatWrongProject,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "suspended_user_jwt",
				experimentOn:     true,
				bearer:           suspWebJWT,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "invited_inactive_user_jwt",
				experimentOn:     true,
				bearer:           invWebJWT,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "deleted_user_jwt",
				experimentOn:     true,
				bearer:           deletedWebJWT,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
			{
				name:             "hub_voice_mode_disabled",
				experimentOn:     false,
				bearer:           aliceWebJWT,
				wantDelegateGet:  false,
				wantDelegateSend: false,
				wantVoiceAdmit:   false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setServerExperimentDefault(t, srv, experiments.VoiceMode, tc.experimentOn)

				// 1. HTTP GET /api/v1/delegate (session-only)
				getRec := authEquivDoHTTP(t, srv, http.MethodGet, "/api/v1/delegate", tc.bearer, tc.agentTok, nil)
				gotDelegateGet := getRec.Code == http.StatusOK

				// 2. HTTP POST /api/v1/delegate/messages (session + scoped UAT)
				sendRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/delegate/messages", tc.bearer, tc.agentTok, map[string]any{
					"agentId": agentA.ID,
					"message": "cred matrix ping",
				})
				gotDelegateSend := sendRec.Code == http.StatusOK

				// 3. Voice Mode HTTP pre-upgrade gate on GET /api/v1/voice/ws.
				// Without Upgrade: websocket, an admitted request reaches the
				// WebSocket upgrade requirement (400 invalid_request); any
				// refusal returns 401, 403, or 404.
				wsRec := authEquivDoHTTP(t, srv, http.MethodGet, "/api/v1/voice/ws", tc.bearer, tc.agentTok, nil)
				gotVoiceWSAdmit := wsRec.Code == http.StatusBadRequest

				// 4. Voice Mode AdmitRequest + RecheckStanding via real middleware.
				vCtx, admit := authEquivAdmitVoice(t, srv, tc.bearer, tc.agentTok)
				gotVoiceDepsAdmit := admit.Status == http.StatusOK &&
					voiceDeps{s: srv}.RecheckStanding(vCtx, admit.Snapshot) == hubvoice.StandingAllowed

				assert.Equal(t, tc.wantDelegateGet, gotDelegateGet, "GET /api/v1/delegate code=%d note=%s", getRec.Code, tc.policyNote)
				assert.Equal(t, tc.wantDelegateSend, gotDelegateSend, "POST /api/v1/delegate/messages code=%d note=%s", sendRec.Code, tc.policyNote)
				assert.Equal(t, tc.wantVoiceAdmit, gotVoiceWSAdmit, "GET /api/v1/voice/ws code=%d body=%s note=%s", wsRec.Code, wsRec.Body.String(), tc.policyNote)
				assert.Equal(t, tc.wantVoiceAdmit, gotVoiceDepsAdmit, "voiceDeps.AdmitRequest+RecheckStanding status=%d note=%s", admit.Status, tc.policyNote)
			})
		}
	})

	t.Run("proactive_verify_update_source_access_matrix", func(t *testing.T) {
		ctx := context.Background()
		srv, s := testServer(t)
		pub := NewChannelEventPublisher()
		defer pub.Close()
		srv.SetEventPublisher(pub)

		cs, ok := s.(*entadapter.CompositeStore)
		require.True(t, ok, "testServer store must be *entadapter.CompositeStore")
		wcs := NewWebChatStore(cs.DB(), "sqlite")
		require.NoError(t, wcs.Init())
		srv.SetWebChatStore(wcs)

		setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

		alice := &store.User{ID: uuid.NewString(), Email: "pro-eq-alice@example.com", DisplayName: "Alice", Role: store.UserRoleMember, Status: store.UserStatusActive}
		bob := &store.User{ID: uuid.NewString(), Email: "pro-eq-bob@example.com", DisplayName: "Bob", Role: store.UserRoleMember, Status: store.UserStatusActive}
		admin := &store.User{ID: uuid.NewString(), Email: "pro-eq-admin@example.com", DisplayName: "Admin", Role: store.UserRoleAdmin, Status: store.UserStatusActive}
		for _, u := range []*store.User{alice, bob} {
			require.NoError(t, s.CreateUser(ctx, u))
			authEquivBindSystemRole(t, s, u.ID, store.SystemRoleHubMember)
		}
		require.NoError(t, s.CreateUser(ctx, admin))
		authEquivBindSystemRole(t, s, admin.ID, store.SystemRoleSuperAdmin)

		proj := &store.Project{ID: uuid.NewString(), Name: "Proactive Equiv", Slug: "proactive-equiv"}
		require.NoError(t, s.CreateProject(ctx, proj))
		aliceBinding := authEquivBindProjectRole(t, s, alice.ID, proj.ID, store.ProjectRoleMember)
		authEquivBindProjectRole(t, s, bob.ID, proj.ID, store.ProjectRoleMember)

		scout := &store.Agent{
			ID:          uuid.NewString(),
			Slug:        "pro-scout",
			Name:        "Pro Scout",
			ProjectID:   proj.ID,
			OwnerID:     alice.ID,
			MessageMode: store.MessageModeProject,
		}
		require.NoError(t, s.CreateAgent(ctx, scout))
		agentTok, err := srv.GenerateAgentToken(scout.ID, proj.ID, nil, AgentRoleFull, nil)
		require.NoError(t, err)

		optIn := func(u *store.User) *store.VoiceProactiveUpdate {
			tok := authEquivMintWebJWT(t, srv, u, false)
			putRec := authEquivDoHTTP(t, srv, http.MethodPut, "/api/v1/voice/proactive/preferences", tok, "", map[string]any{
				"enabled":             true,
				"delivery_mode":       "spoken_when_eligible",
				"project_scope":       "selected",
				"allowed_project_ids": []string{proj.ID},
				"agent_scope":         "all_in_projects",
				"allowed_categories":  []string{"blocker", "completion", "decision"},
				"quiet_hours_enabled": false,
				"quiet_timezone":      "UTC",
				"expected_revision":   0,
			})
			require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

			outRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/agents/"+scout.ID+"/outbound-message", "", agentTok, OutboundMessageRequest{
				Recipient: "voice-delegate:" + u.ID,
				Msg:       "Release needs approval before Friday.",
				Update: &hubvoice.ProactiveUpdateInput{
					Kind:    "blocker",
					State:   "open",
					Summary: "Release needs approval before Friday.",
				},
			})
			require.Equal(t, http.StatusOK, outRec.Code, outRec.Body.String())
			var outResp struct {
				UpdateOutcome struct {
					UpdateID string `json:"update_id"`
				} `json:"update_outcome"`
			}
			require.NoError(t, json.Unmarshal(outRec.Body.Bytes(), &outResp))
			upd, gErr := cs.VoiceProactive().GetUpdate(ctx, u.ID, outResp.UpdateOutcome.UpdateID)
			require.NoError(t, gErr)
			return upd
		}

		aliceUpdate := optIn(alice)
		adminUpdate := optIn(admin)

		aliceCtx, aliceAdmit := authEquivAdmitVoice(t, srv, authEquivMintWebJWT(t, srv, alice, false), "")
		bobCtx, bobAdmit := authEquivAdmitVoice(t, srv, authEquivMintWebJWT(t, srv, bob, false), "")
		adminVAMCtx, adminVAMAdmit := authEquivAdmitVoice(t, srv, authEquivMintWebJWT(t, srv, admin, true), "")
		proDeps := voiceProactiveDeps{s: srv}

		// 1. Owner with project access -> allowed.
		acc, err := proDeps.VerifyUpdateSourceAccess(aliceCtx, aliceAdmit.Snapshot, aliceUpdate)
		require.NoError(t, err)
		assert.True(t, acc.Allowed, "owner with active project access must pass VerifyUpdateSourceAccess")

		// 2. Cross-user Bob (even with project access to same project) -> denied.
		bobAcc, err := proDeps.VerifyUpdateSourceAccess(bobCtx, bobAdmit.Snapshot, aliceUpdate)
		require.NoError(t, err)
		assert.False(t, bobAcc.Allowed, "cross-user caller must be denied VerifyUpdateSourceAccess")

		// 3. Admin owner in view_as_member without project role -> denied.
		vamDenied, err := proDeps.VerifyUpdateSourceAccess(adminVAMCtx, adminVAMAdmit.Snapshot, adminUpdate)
		require.NoError(t, err)
		assert.False(t, vamDenied.Allowed, "admin in view_as_member without project role must be denied VerifyUpdateSourceAccess")

		// 4. Admin owner in view_as_member WITH project role -> allowed.
		authEquivBindProjectRole(t, s, admin.ID, proj.ID, store.ProjectRoleMember)
		vamAllowed, err := proDeps.VerifyUpdateSourceAccess(adminVAMCtx, adminVAMAdmit.Snapshot, adminUpdate)
		require.NoError(t, err)
		assert.True(t, vamAllowed.Allowed, "admin in view_as_member with project role must pass VerifyUpdateSourceAccess")

		// 5. Intentional documented difference: VerifyUpdateSourceAccess checks
		// project ActionRead + provenance for an already-delivered proactive
		// update preview (unlike delegate send/reply/recall which require live
		// AuthorizeUserToAgent / ActionMessage), so setting message_mode=none
		// denies HTTP delegate send while still allowing VerifyUpdateSourceAccess
		// for the already-delivered update preview.
		scout.MessageMode = store.MessageModeNone
		require.NoError(t, s.UpdateAgent(ctx, scout))
		noneSendRec := authEquivDoHTTP(t, srv, http.MethodPost, "/api/v1/delegate/messages", authEquivMintWebJWT(t, srv, alice, false), "", map[string]any{
			"agentId": scout.ID,
			"message": "blocked by message_mode=none",
		})
		assert.Equal(t, http.StatusForbidden, noneSendRec.Code)
		noneProAcc, err := proDeps.VerifyUpdateSourceAccess(aliceCtx, aliceAdmit.Snapshot, aliceUpdate)
		require.NoError(t, err)
		assert.True(t, noneProAcc.Allowed, "documented difference: VerifyUpdateSourceAccess checks project ActionRead on already-delivered proactive update")

		// 6. Revoking owner's project role denies VerifyUpdateSourceAccess immediately.
		require.NoError(t, s.DeleteRoleBinding(ctx, aliceBinding))
		revokedAcc, err := proDeps.VerifyUpdateSourceAccess(aliceCtx, aliceAdmit.Snapshot, aliceUpdate)
		require.NoError(t, err)
		assert.False(t, revokedAcc.Allowed, "revoked project role must immediately deny VerifyUpdateSourceAccess")
	})
}
