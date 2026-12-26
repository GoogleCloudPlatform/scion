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

package multiidentity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedMergeUser(t *testing.T, deps *fakeDeps, email, role, sub string) (*store.User, *store.ExternalIdentityBinding) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          uuid.NewString(),
		Email:       email,
		DisplayName: email,
		Role:        role,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, deps.st.CreateUser(ctx, u))
	var binding *store.ExternalIdentityBinding
	if sub != "" {
		binding = &store.ExternalIdentityBinding{
			Provider:      ProviderGoogle,
			Issuer:        googleid.GoogleCanonicalIssuer,
			Subject:       sub,
			UserID:        u.ID,
			Email:         email,
			EmailVerified: true,
			IsPrimary:     true,
		}
		require.NoError(t, deps.st.CreateExternalIdentity(ctx, binding))
	}
	return u, binding
}

func TestAdminMerge_PreviewCommitAndPQ4AdminPromotion(t *testing.T) {
	deps := newFakeDeps(t)
	svc := New(deps, nil)

	admin, adminID := seedMergeUser(t, deps, "ops@corp.example", store.UserRoleAdmin, "sub-admin")
	src, _ := seedMergeUser(t, deps, "alice-work@corp.example", store.UserRoleMember, "sub-src")
	tgt, _ := seedMergeUser(t, deps, "alice@gmail.com", store.UserRoleMember, "sub-tgt")
	deps.adminEmails["alice-work@corp.example"] = true
	deps.syncAdminFn = func(ctx context.Context, tx store.Store, u *store.User) (bool, error) {
		// Simulate SyncUserAdminRoleTx promoting target to admin when admin_emails identity moved.
		u.Role = store.UserRoleAdmin
		return false, tx.UpdateUser(ctx, u)
	}
	deps.caller = principal.NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, "web").
		WithLoginIdentity(adminID.ID, admin.Email, "", deps.now)

	// 1. Preview surfaces PQ4 adminPromotionExpected=true and no-store/no-referrer headers.
	prevReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/preview",
		bytes.NewBufferString(`{"sourceUserId":"`+src.ID+`","targetUserId":"`+tgt.ID+`"}`))
	prevRec := httptest.NewRecorder()
	svc.HandleAdminMergePreview(prevRec, prevReq)
	require.Equal(t, http.StatusOK, prevRec.Code)
	assert.Equal(t, "no-store", prevRec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", prevRec.Header().Get("Referrer-Policy"))

	var preview MergePreviewResponse
	require.NoError(t, json.Unmarshal(prevRec.Body.Bytes(), &preview))
	assert.True(t, preview.AdminPromotionExpected)
	assert.NotEmpty(t, preview.PreviewHash)

	// 2. Stale previewHash returns 409 stale_merge_preview.
	staleReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/commit",
		bytes.NewBufferString(`{"sourceUserId":"`+src.ID+`","targetUserId":"`+tgt.ID+`","previewHash":"wrong-hash"}`))
	staleRec := httptest.NewRecorder()
	svc.HandleAdminMergeCommit(staleRec, staleReq)
	assert.Equal(t, http.StatusConflict, staleRec.Code)
	assert.Contains(t, staleRec.Body.String(), ErrCodeStaleMergePreview)

	// 3. Valid commit succeeds, promotes target, tombstones source, emits post-commit events.
	commitBody, _ := json.Marshal(AdminMergeCommitRequest{
		SourceUserID: src.ID,
		TargetUserID: tgt.ID,
		PreviewHash:  preview.PreviewHash,
	})
	commitReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/commit", bytes.NewReader(commitBody))
	commitRec := httptest.NewRecorder()
	svc.HandleAdminMergeCommit(commitRec, commitReq)
	require.Equal(t, http.StatusOK, commitRec.Code)

	var commitResp MergeCommitResponse
	require.NoError(t, json.Unmarshal(commitRec.Body.Bytes(), &commitResp))
	assert.True(t, commitResp.AdminPromoted)
	assert.Equal(t, store.UserMergeModeAdmin, commitResp.Mode)
	assert.Contains(t, deps.mergedUserEvents, src.ID)
	assert.Contains(t, deps.conduitAuthzEvents, src.ID)
	assert.Contains(t, deps.cleanedUpSources, src.ID)

	// 4. List merges returns the audit record.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/users/merges", nil)
	listRec := httptest.NewRecorder()
	svc.HandleAdminListMerges(listRec, listReq)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp ListUserMergesResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Merges, 1)
	assert.Equal(t, commitResp.MergeID, listResp.Merges[0].ID)
}

func TestMerge_RunningAgentsRefused(t *testing.T) {
	deps := newFakeDeps(t)
	svc := New(deps, nil)

	admin, _ := seedMergeUser(t, deps, "admin@corp.example", store.UserRoleAdmin, "sub-a")
	src, _ := seedMergeUser(t, deps, "src@corp.example", store.UserRoleMember, "sub-s")
	tgt, _ := seedMergeUser(t, deps, "tgt@corp.example", store.UserRoleMember, "sub-t")
	deps.caller = principal.NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, "web").
		WithLoginIdentity("", admin.Email, "", deps.now)

	proj := &store.Project{ID: uuid.NewString(), Name: "P", Slug: "p", OwnerID: src.ID}
	require.NoError(t, deps.st.CreateProject(context.Background(), proj))
	require.NoError(t, deps.st.CreateAgent(context.Background(), &store.Agent{
		ID: uuid.NewString(), Slug: "live-ag", Name: "Live", ProjectID: proj.ID,
		OwnerID: src.ID, CreatedBy: src.ID, Phase: "running",
	}))

	prevReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/preview",
		bytes.NewBufferString(`{"sourceUserId":"`+src.ID+`","targetUserId":"`+tgt.ID+`"}`))
	prevRec := httptest.NewRecorder()
	svc.HandleAdminMergePreview(prevRec, prevReq)
	require.Equal(t, http.StatusOK, prevRec.Code)
	var preview MergePreviewResponse
	require.NoError(t, json.Unmarshal(prevRec.Body.Bytes(), &preview))
	require.Len(t, preview.RunningAgentIDs, 1)

	commitBody, _ := json.Marshal(AdminMergeCommitRequest{
		SourceUserID: src.ID, TargetUserID: tgt.ID, PreviewHash: preview.PreviewHash,
	})
	commitRec := httptest.NewRecorder()
	svc.HandleAdminMergeCommit(commitRec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/users/merge/commit", bytes.NewReader(commitBody)))
	assert.Equal(t, http.StatusConflict, commitRec.Code)
	assert.Contains(t, commitRec.Body.String(), ErrCodeMergeBlockedRunningAgents)
}

func TestMerge_PQ5PreferencesDisplayAllowlistOnly(t *testing.T) {
	tgt := &store.UserPreferences{
		Theme:                       "",
		Timezone:                    "America/Los_Angeles",
		PreselectRecommendedChoices: false,
		VoiceMode:                   "",
	}
	src := &store.UserPreferences{
		Theme:                       "dark",
		Timezone:                    "UTC",
		DefaultTemplate:             "go-dev",
		PreselectRecommendedChoices: true,
		VoiceMode:                   "hotword",
		VoiceHotwordPhrases:         []string{"hey scion"},
		VoiceTurnDetection:          "auto",
		VoicePresets:                map[string]string{"gemini": "p1"},
	}
	merged := mergePreferencesDisplayAllowlist(tgt, src)
	require.NotNil(t, merged)
	// Allowlisted display fields backfilled only when empty on target.
	assert.Equal(t, "dark", merged.Theme)
	assert.Equal(t, "America/Los_Angeles", merged.Timezone) // target preserved
	assert.Equal(t, "go-dev", merged.DefaultTemplate)
	// Safety/privacy/voice preferences NEVER backfilled from source.
	assert.False(t, merged.PreselectRecommendedChoices)
	assert.Empty(t, merged.VoiceMode)
	assert.Empty(t, merged.VoiceHotwordPhrases)
	assert.Empty(t, merged.VoiceTurnDetection)
	assert.Nil(t, merged.VoicePresets)
}

func TestSelfServiceMerge_FullFlowAndTicketReplay(t *testing.T) {
	deps := newFakeDeps(t)
	svc := New(deps, nil)

	tgt, tgtID := seedMergeUser(t, deps, "tgt@gmail.com", store.UserRoleMember, "sub-tgt")
	src, _ := seedMergeUser(t, deps, "src@gmail.com", store.UserRoleMember, "sub-src")
	deps.caller = principal.NewAuthenticatedUser(tgt.ID, tgt.Email, tgt.DisplayName, tgt.Role, "web").
		WithLoginIdentity(tgtID.ID, tgt.Email, "", deps.now)
	deps.hasWebSession = true
	deps.webSession = SessionUser{UserID: tgt.ID, LoginIdentityID: tgtID.ID, LoginEmail: tgt.Email}

	// 1. Start sets dedicated scion_merge_csrf cookie scoped to /auth/merge/callback.
	startRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergeStart(startRec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/start", bytes.NewBufferString(`{}`)))
	require.Equal(t, http.StatusOK, startRec.Code)

	var csrfCookie *http.Cookie
	for _, c := range startRec.Result().Cookies() {
		if c.Name == MergeCSRFCookieName {
			csrfCookie = c
		}
	}
	require.NotNil(t, csrfCookie)
	assert.Equal(t, MergeCSRFCookiePath, csrfCookie.Path)

	var startResp SelfServiceMergeStartResponse
	require.NoError(t, json.Unmarshal(startRec.Body.Bytes(), &startResp))
	authURL, err := url.Parse(startResp.AuthorizeURL)
	require.NoError(t, err)
	state := authURL.Query().Get("state")
	nonce := authURL.Query().Get("nonce")

	// 2. Callback verifies OIDC id_token + nonce + CSRF and redirects with merge_ticket.
	deps.validatedID = &googleid.ValidatedGoogleIdentity{
		Subject:       "sub-src",
		Email:         "src@gmail.com",
		EmailVerified: true,
		Nonce:         nonce,
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/merge/callback/google?code=c1&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(csrfCookie)
	cbRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergeCallback(cbRec, cbReq)
	require.Equal(t, http.StatusFound, cbRec.Code)
	loc, err := url.Parse(cbRec.Header().Get("Location"))
	require.NoError(t, err)
	ticketID := loc.Query().Get("merge_ticket")
	require.NotEmpty(t, ticketID)

	// 3. Preview MUST be POST with JSON body {ticketId} (PR3-SEC-6); GET returns 405.
	getPrevRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergePreview(getPrevRec, httptest.NewRequest(http.MethodGet, "/api/v1/users/me/merge/preview?ticket="+ticketID, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, getPrevRec.Code)

	prevRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergePreview(prevRec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/preview",
		bytes.NewBufferString(`{"ticketId":"`+ticketID+`"}`)))
	require.Equal(t, http.StatusOK, prevRec.Code)
	var preview MergePreviewResponse
	require.NoError(t, json.Unmarshal(prevRec.Body.Bytes(), &preview))
	assert.Equal(t, src.ID, preview.Source.ID)

	// 4. Commit succeeds; replaying the same ticket fails with 400 invalid_merge_ticket.
	commitBody, _ := json.Marshal(SelfServiceMergeCommitRequest{TicketID: ticketID, PreviewHash: preview.PreviewHash})
	commitRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergeCommit(commitRec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/commit", bytes.NewReader(commitBody)))
	require.Equal(t, http.StatusOK, commitRec.Code)

	replayRec := httptest.NewRecorder()
	svc.HandleSelfServiceMergeCommit(replayRec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/commit", bytes.NewReader(commitBody)))
	assert.Equal(t, http.StatusBadRequest, replayRec.Code)
	assert.Contains(t, replayRec.Body.String(), ErrCodeInvalidMergeTicket)
}

func TestSelfServiceMerge_SEC2_PR3V2SEC1_PrivilegeEscalationAndPQ1PQ2(t *testing.T) {
	ctx := context.Background()

	t.Run("source higher Hub role refused", func(t *testing.T) {
		deps := newFakeDeps(t)
		svc := New(deps, nil)
		tgt, _ := seedMergeUser(t, deps, "tgt@example.com", store.UserRoleMember, "sub-t")
		src, _ := seedMergeUser(t, deps, "src@example.com", store.UserRoleAdmin, "sub-s")
		snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
		require.NoError(t, err)
		assert.ErrorIs(t, svc.checkSelfServicePolicy(ctx, deps.st, snap), ErrMergePrivilegeEscalation)
	})

	t.Run("unsynced admin_emails on source refused when target non-admin", func(t *testing.T) {
		deps := newFakeDeps(t)
		svc := New(deps, nil)
		tgt, _ := seedMergeUser(t, deps, "tgt@example.com", store.UserRoleMember, "sub-t")
		src, _ := seedMergeUser(t, deps, "boss@corp.example", store.UserRoleMember, "sub-s")
		deps.adminEmails["boss@corp.example"] = true
		snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
		require.NoError(t, err)
		assert.ErrorIs(t, svc.checkSelfServicePolicy(ctx, deps.st, snap), ErrMergePrivilegeEscalation)
	})

	t.Run("PR3-V2-SEC-1 group-inherited system role_binding refused", func(t *testing.T) {
		deps := newFakeDeps(t)
		svc := New(deps, nil)
		tgt, _ := seedMergeUser(t, deps, "tgt@example.com", store.UserRoleMember, "sub-t")
		src, _ := seedMergeUser(t, deps, "src@example.com", store.UserRoleMember, "sub-s")

		grp := &store.Group{ID: uuid.NewString(), Name: "sys-ops", Slug: "sys-ops", OwnerID: src.ID}
		require.NoError(t, deps.st.CreateGroup(ctx, grp))
		require.NoError(t, deps.st.AddGroupMember(ctx, &store.GroupMember{GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: src.ID, Role: store.GroupMemberRoleMember}))

		rd, err := deps.st.CreateRoleDefinition(ctx, &store.RoleDefinition{ID: uuid.NewString(), Name: "sys-auditor", ScopeType: store.RoleScopeSystem, Permissions: []string{"user.read"}})
		require.NoError(t, err)
		_, err = deps.st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: uuid.NewString(), RoleDefinitionID: rd.ID,
			PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: grp.ID,
			ScopeType: store.RoleScopeSystem, ScopeID: "",
		})
		require.NoError(t, err)

		snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
		require.NoError(t, err)
		assert.ErrorIs(t, svc.checkSelfServicePolicy(ctx, deps.st, snap), ErrMergePrivilegeEscalation)
	})

	t.Run("PQ1 higher project-scoped role allowed", func(t *testing.T) {
		deps := newFakeDeps(t)
		svc := New(deps, nil)
		tgt, _ := seedMergeUser(t, deps, "tgt@example.com", store.UserRoleMember, "sub-t")
		src, _ := seedMergeUser(t, deps, "src@example.com", store.UserRoleMember, "sub-s")
		proj := &store.Project{ID: uuid.NewString(), Name: "P", Slug: "p", OwnerID: src.ID}
		require.NoError(t, deps.st.CreateProject(ctx, proj))
		rd, err := deps.st.CreateRoleDefinition(ctx, &store.RoleDefinition{ID: uuid.NewString(), Name: "project-owner", ScopeType: store.RoleScopeProject, Permissions: []string{"*"}})
		require.NoError(t, err)
		_, err = deps.st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: uuid.NewString(), RoleDefinitionID: rd.ID,
			PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: src.ID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
		})
		require.NoError(t, err)
		snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
		require.NoError(t, err)
		assert.NoError(t, svc.checkSelfServicePolicy(ctx, deps.st, snap))
	})

	t.Run("PQ2 domain_restricted Hub refuses non-authorized source email on self-service", func(t *testing.T) {
		deps := newFakeDeps(t)
		deps.domainRestricted = true
		deps.domainPolicyFn = func(email string) string {
			if email == "src@gmail.com" {
				return "unauthorized_domain"
			}
			return ""
		}
		svc := New(deps, nil)
		tgt, _ := seedMergeUser(t, deps, "tgt@corp.example", store.UserRoleMember, "sub-t")
		src, _ := seedMergeUser(t, deps, "src@gmail.com", store.UserRoleMember, "sub-s")
		snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
		require.NoError(t, err)
		assert.ErrorIs(t, svc.checkSelfServicePolicy(ctx, deps.st, snap), ErrMergeDomainRestricted)
	})
}

func TestSelfServiceMerge_PR3V2SEC3_LiveToggleAndFailClosed(t *testing.T) {
	deps := newFakeDeps(t)
	svc := New(deps, nil)
	tgt, tgtID := seedMergeUser(t, deps, "tgt@gmail.com", store.UserRoleMember, "sub-tgt")
	deps.caller = principal.NewAuthenticatedUser(tgt.ID, tgt.Email, tgt.DisplayName, tgt.Role, "web").
		WithLoginIdentity(tgtID.ID, tgt.Email, "", deps.now)

	// Disabled -> 403 self_service_merge_disabled.
	deps.allowSelfServiceMerge = false
	rec := httptest.NewRecorder()
	svc.HandleSelfServiceMergeStart(rec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/start", bytes.NewBufferString(`{}`)))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeSelfServiceMergeDisabled)

	// DB error -> fail closed (500).
	deps.allowSelfServiceErr = errors.New("db unavailable")
	recErr := httptest.NewRecorder()
	svc.HandleSelfServiceMergeStart(recErr, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/start", bytes.NewBufferString(`{}`)))
	assert.Equal(t, http.StatusInternalServerError, recErr.Code)

	// Experiment off -> 404.
	deps.experimentEnabled = false
	recOff := httptest.NewRecorder()
	svc.HandleSelfServiceMergeStart(recOff, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/start", bytes.NewBufferString(`{}`)))
	assert.Equal(t, http.StatusNotFound, recOff.Code)
}

func TestSlidingWindowLimiter_LastPrunedThrottle(t *testing.T) {
	l := newSlidingWindowLimiter(10, time.Minute)
	base := time.Now().UTC()
	for i := 0; i < 4100; i++ {
		l.hits[uuid.NewString()] = []time.Time{base.Add(-2 * time.Minute)}
	}
	// First call triggers prune and sets lastPruned.
	assert.True(t, l.Allow("k1", base))
	assert.Equal(t, base, l.lastPruned)
	assert.LessOrEqual(t, len(l.hits), 2)

	// Refill >4096 within 10s: throttled, does not prune immediately.
	for i := 0; i < 4100; i++ {
		l.hits[uuid.NewString()] = []time.Time{base.Add(-2 * time.Minute)}
	}
	assert.True(t, l.Allow("k2", base.Add(10*time.Second)))
	assert.Greater(t, len(l.hits), 4096)
}

func TestSelfServiceMerge_ExpiredAndFutureTargetSystemRoleBindingsRefused(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, targetNotBefore, targetExpiresAt *time.Time, wantErr error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			deps := newFakeDeps(t)
			svc := New(deps, nil)
			tgt, _ := seedMergeUser(t, deps, "tgt@example.com", store.UserRoleMember, "sub-t")
			src, _ := seedMergeUser(t, deps, "src@example.com", store.UserRoleMember, "sub-s")

			grp := &store.Group{ID: uuid.NewString(), Name: "sys-grp", Slug: "sys-grp", OwnerID: src.ID}
			require.NoError(t, deps.st.CreateGroup(ctx, grp))
			require.NoError(t, deps.st.AddGroupMember(ctx, &store.GroupMember{
				GroupID: grp.ID, MemberType: store.GroupMemberTypeUser, MemberID: src.ID, Role: store.GroupMemberRoleMember,
			}))

			rd, err := deps.st.CreateRoleDefinition(ctx, &store.RoleDefinition{
				ID: uuid.NewString(), Name: "sys-auditor", ScopeType: store.RoleScopeSystem, Permissions: []string{"user.read"},
			})
			require.NoError(t, err)
			// Source inherits an active system-scoped binding via its group.
			_, err = deps.st.CreateRoleBinding(ctx, &store.RoleBinding{
				ID: uuid.NewString(), RoleDefinitionID: rd.ID,
				PrincipalType: store.RoleBindingPrincipalGroup, PrincipalID: grp.ID,
				ScopeType: store.RoleScopeSystem, ScopeID: "",
			})
			require.NoError(t, err)
			// Target holds a direct binding for the same role with the test's activation window.
			_, err = deps.st.CreateRoleBinding(ctx, &store.RoleBinding{
				ID: uuid.NewString(), RoleDefinitionID: rd.ID,
				PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: tgt.ID,
				ScopeType: store.RoleScopeSystem, ScopeID: "",
				NotBefore: targetNotBefore,
				ExpiresAt: targetExpiresAt,
			})
			require.NoError(t, err)

			snap, err := deps.st.InspectUserMergeState(ctx, src.ID, tgt.ID)
			require.NoError(t, err)
			err = svc.checkSelfServicePolicy(ctx, deps.st, snap)
			if wantErr != nil {
				assert.ErrorIs(t, err, wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	runCase(t, "expired target binding refused", nil, &past, ErrMergePrivilegeEscalation)
	runCase(t, "future not_before target binding refused", &future, nil, ErrMergePrivilegeEscalation)
	runCase(t, "active target binding allowed", &past, &future, nil)
}

func TestSelfServiceMergePreview_RateLimited(t *testing.T) {
	deps := newFakeDeps(t)
	rt := NewRuntimeWithLimits(2, 10, time.Minute)
	svc := New(deps, rt)

	tgt, tgtID := seedMergeUser(t, deps, "rl-tgt@gmail.com", store.UserRoleMember, "sub-rl-tgt")
	deps.caller = principal.NewAuthenticatedUser(tgt.ID, tgt.Email, tgt.DisplayName, tgt.Role, "web").
		WithLoginIdentity(tgtID.ID, tgt.Email, "", deps.now)

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		svc.HandleSelfServiceMergePreview(rec, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/preview",
			bytes.NewBufferString(`{"ticketId":"missing"}`)))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	}
	rec3 := httptest.NewRecorder()
	svc.HandleSelfServiceMergePreview(rec3, httptest.NewRequest(http.MethodPost, "/api/v1/users/me/merge/preview",
		bytes.NewBufferString(`{"ticketId":"missing"}`)))
	assert.Equal(t, http.StatusTooManyRequests, rec3.Code)
	assert.Contains(t, rec3.Body.String(), ErrCodeRateLimitExceeded)
}
