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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
)

const voiceAdminPath = "/api/v1/admin/voice"

func voiceAdminTestServer(t *testing.T) (*Server, store.Store, *store.User, *store.User) {
	t.Helper()
	srv, s := testServerWithOps(t, nil)
	ctx := context.Background()
	admin, err := s.GetUser(ctx, hubConfigTokenUser(t, s, "voice-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	member, err := s.GetUser(ctx, hubConfigTokenUser(t, s, "voice-member", store.SystemRoleHubMember))
	require.NoError(t, err)
	return srv, s, admin, member
}

func TestAdminVoiceSettings_AuthorizationAndSecurity(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	srv, _, admin, member := voiceAdminTestServer(t)
	srv.dbDriver = "postgres" // unlock generic-reset route for section-reset refusal check

	// Unauthenticated caller denied.
	rec := doRequestNoAuth(t, srv, http.MethodGet, voiceAdminPath, nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Non-admin member denied (403) on GET, PUT, DELETE.
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec = doRequestAsUser(t, srv, member, method, voiceAdminPath, map[string]any{"expected_revision": 0})
		assert.Equal(t, http.StatusForbidden, rec.Code, "member %s should be 403", method)
	}

	// Scoped UAT with hub_config:update is refused on PUT and DELETE (session only).
	uatToken := mintHubConfigToken(t, srv, admin.ID, hubBoundary(), "hub_config:read", "hub_config:update")
	rec = doRequestWithToken(t, srv, uatToken, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"expected_revision": 0,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "UAT PUT must be refused (session only): %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, uatToken, http.MethodDelete, voiceAdminPath, map[string]any{
		"expected_revision": 0,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "UAT DELETE must be refused (session only): %s", rec.Body.String())

	// Generic section reset route rejects "voice".
	rec = doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/admin/server-config/sections/voice", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Hub admin interactive session can GET, PUT, and DELETE.
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, voiceAdminPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got hubvoice.AdminVoiceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "", got.EffectiveProvider)
	assert.Equal(t, "default", got.ProviderSource)
	assert.Equal(t, gemini.DefaultModel, got.EffectiveGeminiModel)
	assert.Equal(t, gemini.DefaultEndpointURL, got.EffectiveGeminiEndpoint)
	assert.False(t, got.CredentialConfigured)
	assert.True(t, got.CustomEndpointOperatorOnly)

	// PUT rejects simulator, raw api_key, and arbitrary endpoint_url.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "simulator",
		"expected_revision": got.Revision,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"api_key":           "AIza-raw-key",
		"expected_revision": got.Revision,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Valid PUT succeeds.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_model":          "gemini-4-live",
		"gemini_credential_ref": "VOICE_GEMINI_KEY",
		"expected_revision":     got.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "gemini", got.EffectiveProvider)
	assert.Equal(t, "database", got.ProviderSource)
	assert.Equal(t, "VOICE_GEMINI_KEY", got.EffectiveCredentialRef)
	assert.Equal(t, "hub_secret", got.GeminiCredentialSource)

	// /api/v1/settings/public never leaks voice provider config or credential refs.
	pubRec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	require.Equal(t, http.StatusOK, pubRec.Code)
	assert.NotContains(t, pubRec.Body.String(), "VOICE_GEMINI_KEY")
	assert.NotContains(t, pubRec.Body.String(), "voice_mode")
	assert.NotContains(t, pubRec.Body.String(), "gemini_credential_ref")

	// DELETE resets to defaults.
	rec = doRequestAsUser(t, srv, admin, http.MethodDelete, voiceAdminPath, map[string]any{
		"expected_revision": got.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "", got.Provider)
	assert.Equal(t, "", got.GeminiCredentialRef)
}

func TestAdminVoiceSettings_CredentialRefAndHubScopeOnly(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, _ := voiceAdminTestServer(t)

	const secretVal = "super-secret-gemini-api-key-value-12345"

	setSec := func(name, secType, scope, scopeID string) {
		t.Helper()
		if srv.secretBackend != nil {
			_, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
				Name:          name,
				Value:         secretVal,
				SecretType:    secType,
				Scope:         scope,
				ScopeID:       scopeID,
				InjectionMode: "as_needed",
				CreatedBy:     admin.ID,
				UpdatedBy:     admin.ID,
			})
			require.NoError(t, err)
			return
		}
		require.NoError(t, s.CreateSecret(ctx, &store.Secret{
			ID:             uuid.NewString(),
			Key:            name,
			EncryptedValue: secretVal,
			SecretType:     secType,
			Scope:          scope,
			ScopeID:        scopeID,
		}))
	}

	// Put a secret ONLY in ScopeProject: must NOT resolve for Hub Voice.
	setSec("VOICE_PROJECT_ONLY_KEY", store.SecretTypeEnvironment, store.ScopeProject, "proj-1")
	_, err := resolveVoiceHubSecret(ctx, srv, "VOICE_PROJECT_ONLY_KEY")
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Put a SecretTypeInternal secret in ScopeHub: must be rejected on PUT and resolution.
	setSec("VOICE_INTERNAL_SECRET", store.SecretTypeInternal, store.ScopeHub, srv.hubID)
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": "VOICE_INTERNAL_SECRET",
		"expected_revision":     0,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "SecretTypeInternal must be rejected")
	_, err = resolveVoiceHubSecret(ctx, srv, "VOICE_INTERNAL_SECRET")
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Infrastructure key must be rejected on PUT and resolution.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": SecretKeyAgentSigningKey,
		"expected_revision":     0,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "Hub infrastructure secret key must be rejected")
	_, err = resolveVoiceHubSecret(ctx, srv, SecretKeyAgentSigningKey)
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Valid Hub-scoped environment secret resolves and never echoes raw value in API responses.
	setSec("VOICE_HUB_KEY", store.SecretTypeEnvironment, store.ScopeHub, srv.hubID)
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": "VOICE_HUB_KEY",
		"expected_revision":     0,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), secretVal, "raw secret value must never appear in response")

	var resp hubvoice.AdminVoiceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.CredentialConfigured)

	resolved, err := resolveVoiceHubSecret(ctx, srv, "VOICE_HUB_KEY")
	require.NoError(t, err)
	assert.Equal(t, secretVal, resolved)
}

func TestAdminVoiceSettings_DurableAuditAndExperimentToggle(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, _ := voiceAdminTestServer(t)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		h := &hubstorefakes.HookStore{Store: inner}
		h.OnCreateMutationAudit = func(ctx context.Context, rec *store.MutationAuditRecord) error {
			if f.Active() {
				return errors.New("audit disk full")
			}
			return inner.CreateMutationAudit(ctx, rec)
		}
		return h
	})

	// 1. PUT /api/v1/admin/voice writes durable audit record.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": "VOICE_AUDIT_KEY",
		"expected_revision":     0,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: opsettings.VoiceSectionName, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	assert.Equal(t, hubvoice.AdminVoiceAuditMutation, audits[0].MutationType)
	assert.Contains(t, audits[0].AfterSummary, "VOICE_AUDIT_KEY")
	assert.Equal(t, admin.ID, audits[0].ActorPrincipalID)

	// 2. PUT /api/v1/admin/experiments toggling hub.voice_mode writes durable audit record.
	expGet := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/experiments", nil)
	require.Equal(t, http.StatusOK, expGet.Code)
	var expBody struct {
		Revision int64 `json:"revision"`
	}
	require.NoError(t, json.Unmarshal(expGet.Body.Bytes(), &expBody))

	expPut := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/experiments", map[string]any{
		"expected_revision": expBody.Revision,
		"overrides":         map[string]any{experiments.VoiceMode: true},
	})
	require.Equal(t, http.StatusOK, expPut.Code, expPut.Body.String())

	expAudits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: experiments.VoiceMode, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, expAudits)
	assert.Contains(t, expAudits[0].BeforeSummary, "hub.voice_mode=false")
	assert.Contains(t, expAudits[0].AfterSummary, "hub.voice_mode=true")

	// 3. Fail-closed when CreateMutationAudit fails.
	fault.Arm()

	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "",
		"expected_revision": 1,
	})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "gemini", srv.GetOperationalSettings().Voice().Provider, "failed audit must leave settings unchanged")
}

func TestUpdateUser_Preferences_VoiceSettings(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)

	// Self-service PATCH succeeds, trims phrases, and returns on /api/v1/auth/me.
	rec := doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{
			"voiceMode":           "hotword",
			"voiceHotwordPhrases": []string{"  Hey Scion  ", "Scion"},
			"unknownFutureKey":    "ignored",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	u, err := s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	require.NotNil(t, u.Preferences)
	assert.Equal(t, store.VoiceModeHotword, u.Preferences.VoiceMode)
	assert.Equal(t, []string{"Hey Scion", "Scion"}, u.Preferences.VoiceHotwordPhrases)

	// Preserves phrases across mode change.
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceMode": "toggle_talk"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceModeToggleTalk, u.Preferences.VoiceMode)
	assert.Equal(t, []string{"Hey Scion", "Scion"}, u.Preferences.VoiceHotwordPhrases)

	// Validation rejects invalid mode, empty/duplicate/control/overlong/excess phrases.
	badPayloads := []map[string]any{
		{"voiceMode": "always_on"},
		{"voiceHotwordPhrases": []string{"   "}},
		{"voiceHotwordPhrases": []string{"Hey Scion", "hey scion"}},
		{"voiceHotwordPhrases": []string{"bad\nphrase"}},
		{"voiceHotwordPhrases": []string{strings.Repeat("a", store.VoiceMaxHotwordPhraseRunes+1)}},
	}
	tooMany := make([]string, store.VoiceMaxHotwordPhrases+1)
	for i := range tooMany {
		tooMany[i] = "phrase-" + string(rune('a'+i))
	}
	badPayloads = append(badPayloads, map[string]any{"voiceHotwordPhrases": tooMany})

	for _, prefs := range badPayloads {
		rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
			"preferences": prefs,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "payload %+v should return 400", prefs)
	}

	// Cross-user PATCH of voice preferences is forbidden even for a Hub admin.
	rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceMode": "push_to_talk"},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "cross-user voice preference PATCH must be 403")

	// Scoped UAT self-PATCH of voice preferences is forbidden (interactive session only).
	memberUAT := mintHubConfigToken(t, srv, member.ID, hubBoundary(), "user:read")
	rec = doRequestWithToken(t, srv, memberUAT, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceMode": "push_to_talk"},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "UAT self-PATCH of voice preferences must be 403")

	// Non-human user (test fixture) cannot PATCH voice preferences.
	exp := time.Now().Add(time.Hour)
	issuer := admin.ID
	nonHuman := &store.User{
		ID:          uuid.NewString(),
		Email:       "voice-nonhuman@" + store.TestFixtureEmailDomain,
		DisplayName: "Non-Human",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestFixture,
		ExpiresAt:   &exp,
		IssuedBy:    &issuer,
	}
	require.NoError(t, s.CreateTestFixtureUser(ctx, nonHuman))
	nonHumanIdent := NewAuthenticatedUser(nonHuman.ID, nonHuman.Email, nonHuman.DisplayName, nonHuman.Role, string(ClientTypeWeb))
	nhReq := httptest.NewRequest(http.MethodPatch, "/api/v1/users/"+nonHuman.ID, bytes.NewBufferString(`{"preferences":{"voiceMode":"push_to_talk"}}`))
	nhReq.Header.Set("Content-Type", "application/json")
	nhCtx := contextWithIdentity(nhReq.Context(), nonHumanIdent)
	nhCtx = contextWithCredentialContext(nhCtx, credentialContextForIdentity(nonHumanIdent))
	nhReq = nhReq.WithContext(nhCtx)
	nhRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(nhRR, nhReq)
	assert.Equal(t, http.StatusForbidden, nhRR.Code, "non-human voice preference PATCH must be 403: %s", nhRR.Body.String())
}

func TestAdminVoiceSettings_RawAPIKeyTestAdminViewAsMemberAndProjectOwner(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)

	// 1. Hyphen-free raw Google API key rejected with 400, never echoed, never persisted or audited.
	const rawCanary = "AIzaSyD1234567890abcdefghijklmnopqrstuv"
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": rawCanary,
		"expected_revision":     0,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), rawCanary, "error response must not echo raw API key")
	assert.Equal(t, "", srv.GetOperationalSettings().Voice().GeminiCredentialRef, "raw key must not be persisted")
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: opsettings.VoiceSectionName, Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, audits, "rejected raw key must not emit an audit record")

	// 2. Non-admin project owner is denied (403) on GET, PUT, DELETE /api/v1/admin/voice.
	projID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "voice-owner-proj",
		Slug:    "voice-owner-proj",
		OwnerID: member.ID,
	}))
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec = doRequestAsUser(t, srv, member, method, voiceAdminPath, map[string]any{"expected_revision": 0})
		assert.Equal(t, http.StatusForbidden, rec.Code, "project owner %s must be 403", method)
	}

	// 3. Test-admin identity is denied (403 test_admin_policy) on PUT and DELETE /api/v1/admin/voice.
	testAdminExp := time.Now().Add(time.Hour)
	testAdminIssuer := admin.ID
	testAdminIssuanceID := uuid.NewString()
	testAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "voice-test-admin@" + store.TestSuperAdminEmailDomain,
		DisplayName: "Test Super Admin",
		Role:        store.TestAdminRole(store.UserKindTestSuperAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestSuperAdmin,
		ExpiresAt:   &testAdminExp,
		IssuedBy:    &testAdminIssuer,
		IssuanceID:  &testAdminIssuanceID,
	}
	saRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateTestAdminUser(ctx, testAdmin, saRD.ID)
	require.NoError(t, err)
	testAdminIdent := NewAuthenticatedUser(testAdmin.ID, testAdmin.Email, testAdmin.DisplayName, testAdmin.Role, string(ClientTypeWeb))
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, voiceAdminPath, bytes.NewBufferString(`{"provider":"gemini","expected_revision":0}`))
		req.Header.Set("Content-Type", "application/json")
		reqCtx := contextWithIdentity(req.Context(), testAdminIdent)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(testAdminIdent))
		req = req.WithContext(reqCtx)
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusForbidden, rr.Code, "test-admin %s must be 403: %s", method, rr.Body.String())
	}

	// 4. view_as_member clamps Hub admin and denies GET, PUT, DELETE /api/v1/admin/voice.
	vamIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, string(ClientTypeWeb)).WithViewAsMember()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		var bodyBuf bytes.Buffer
		if method != http.MethodGet {
			bodyBuf.WriteString(`{"provider":"gemini","expected_revision":0}`)
		}
		req := httptest.NewRequest(method, voiceAdminPath, &bodyBuf)
		req.Header.Set("Content-Type", "application/json")
		reqCtx := contextWithIdentity(req.Context(), vamIdent)
		reqCtx = contextWithCredentialContext(reqCtx, credentialContextForIdentity(vamIdent))
		reqCtx = contextWithViewAsMember(reqCtx, admin.ID)
		req = req.WithContext(reqCtx)
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusForbidden, rr.Code, "view_as_member %s must be 403: %s", method, rr.Body.String())
	}
}

func TestAdminVoiceSettings_LiveReloadAndActiveSessionEviction(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "simulator")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	srv, _, admin, _ := voiceAdminTestServer(t)

	// Enable hub.voice_mode via admin experiments API.
	expGet := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/experiments", nil)
	require.Equal(t, http.StatusOK, expGet.Code)
	var expState struct {
		Revision int64 `json:"revision"`
	}
	require.NoError(t, json.Unmarshal(expGet.Body.Bytes(), &expState))
	expPut := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/experiments", map[string]any{
		"expected_revision": expState.Revision,
		"overrides":         map[string]any{experiments.VoiceMode: true},
	})
	require.Equal(t, http.StatusOK, expPut.Code, expPut.Body.String())
	require.NoError(t, json.Unmarshal(expPut.Body.Bytes(), &expState))

	// Mint a real session JWT for admin to dial /api/v1/voice/ws.
	accessToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/voice/ws"

	dialAndHello := func() *websocket.Conn {
		t.Helper()
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+accessToken)
		hdr.Set("Origin", ts.URL)
		hdr.Set("Sec-Fetch-Site", "same-origin")
		dialer := websocket.Dialer{Subprotocols: []string{hubvoice.SubprotocolV1}}
		conn, resp, err := dialer.Dial(wsURL, hdr)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.NoError(t, err)

		require.NoError(t, conn.WriteJSON(voiceproto.SessionHelloMessage{
			V:                     voiceproto.ProtocolVersion,
			Type:                  voiceproto.TypeSessionHello,
			ClientKind:            voiceproto.ClientKindWeb,
			Audio:                 voiceproto.DefaultAudioFormat(),
			RequestedCreditWindow: 12,
		}))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, raw, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"type":"session.ready"`)
		return conn
	}

	// 1. PUT /api/v1/admin/voice immediately evicts active WS session and updates live provider config.
	conn1 := dialAndHello()
	defer func() { _ = conn1.Close() }()

	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_model":          "gemini-live-reloaded",
		"gemini_credential_ref": "VOICE_LIVE_KEY",
		"expected_revision":     0,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	_ = conn1.SetReadDeadline(time.Now().Add(3 * time.Second))
	var sawError1 bool
	var closeErr1 *websocket.CloseError
	for i := 0; i < 4; i++ {
		_, msg, rerr := conn1.ReadMessage()
		if rerr != nil {
			errors.As(rerr, &closeErr1)
			break
		}
		if strings.Contains(string(msg), `"type":"session.error"`) {
			sawError1 = true
		}
	}
	assert.True(t, sawError1 || closeErr1 != nil, "active session must be closed promptly on PUT /api/v1/admin/voice")

	// Live provider resolution reflects the new DB config without server restart.
	mode, gcfg := resolveLiveHubVoiceProvider(srv)
	assert.Equal(t, hubvoice.ProviderModeGemini, mode)
	assert.Equal(t, "gemini-live-reloaded", gcfg.Model)
	assert.NotNil(t, gcfg.CredentialLookup)

	// 2. Reset to env simulator, open a new WS session, and disable hub.voice_mode -> immediate 4404 close.
	delRec := doRequestAsUser(t, srv, admin, http.MethodDelete, voiceAdminPath, map[string]any{
		"expected_revision": 1,
	})
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())

	conn2 := dialAndHello()
	defer func() { _ = conn2.Close() }()

	expOff := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/experiments", map[string]any{
		"expected_revision": expState.Revision,
		"overrides":         map[string]any{experiments.VoiceMode: false},
	})
	require.Equal(t, http.StatusOK, expOff.Code, expOff.Body.String())

	_ = conn2.SetReadDeadline(time.Now().Add(3 * time.Second))
	var sawExpDisabled bool
	var closeErr2 *websocket.CloseError
	for i := 0; i < 4; i++ {
		_, msg, rerr := conn2.ReadMessage()
		if rerr != nil {
			errors.As(rerr, &closeErr2)
			break
		}
		if strings.Contains(string(msg), `"code":"experiment_disabled"`) {
			sawExpDisabled = true
		}
	}
	assert.True(t, sawExpDisabled, "expected session.error with experiment_disabled")
	require.NotNil(t, closeErr2, "expected WebSocket close error on hub.voice_mode disable")
	assert.Equal(t, hubvoice.WSCloseExperimentOff, closeErr2.Code)
}
