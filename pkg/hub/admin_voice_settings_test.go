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
	"encoding/base64"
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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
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

	// PUT rejects simulator, raw api_key, legacy gemini_credential_ref, and arbitrary endpoint_url.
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

	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "gemini",
		"gemini_credential_ref": "VOICE_GEMINI_KEY",
		"expected_revision":     got.Revision,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Valid PUT with write-only gemini_api_key succeeds and never echoes the key.
	const canaryKey = "AIzaSyHubAdminWriteOnlyCanaryKey_9999"
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_model":      "gemini-4-live",
		"gemini_api_key":    canaryKey,
		"expected_revision": got.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), canaryKey)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "gemini", got.EffectiveProvider)
	assert.Equal(t, "database", got.ProviderSource)
	assert.Equal(t, "configured", got.CredentialStatus)
	assert.True(t, got.CredentialConfigured)
	assert.True(t, got.SystemSecretConfigured)
	assert.Equal(t, "system_secret", got.GeminiCredentialSource)
	assert.Equal(t, "", got.EffectiveCredentialRef)
	assert.Contains(t, got.CredentialConfigRevision, "system_secret:cv-1")

	// /api/v1/settings/public never leaks voice provider config or secrets.
	pubRec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	require.Equal(t, http.StatusOK, pubRec.Code)
	assert.NotContains(t, pubRec.Body.String(), canaryKey)
	assert.NotContains(t, pubRec.Body.String(), "voice_mode")
	assert.NotContains(t, pubRec.Body.String(), "gemini_credential_ref")

	// DELETE resets provider/model to defaults while preserving the system-owned secret.
	rec = doRequestAsUser(t, srv, admin, http.MethodDelete, voiceAdminPath, map[string]any{
		"expected_revision": got.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "", got.Provider)
	assert.Equal(t, "", got.GeminiModel)
	assert.True(t, got.SystemSecretConfigured, "DELETE reset must leave system-owned secret intact")
}

func TestAdminVoiceSettings_CredentialRefAndHubScopeOnly(t *testing.T) {
	t.Setenv(gemini.DefaultCredentialEnvVar, "env-fallback-key-value")
	ctx := context.Background()
	srv, s, admin, _ := voiceAdminTestServer(t)

	const legacyVal = "legacy-shared-hub-secret-value-12345"
	const systemVal = "system-owned-voice-secret-value-67890"
	const rotatedVal = "system-owned-voice-secret-rotated-999"

	setSec := func(name, val, secType, scope, scopeID string) {
		t.Helper()
		if srv.secretBackend != nil {
			_, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
				Name:          name,
				Value:         val,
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
			EncryptedValue: val,
			SecretType:     secType,
			Scope:          scope,
			ScopeID:        scopeID,
		}))
	}

	// Put a secret ONLY in ScopeProject: must NOT resolve for Hub Voice.
	setSec("VOICE_PROJECT_ONLY_KEY", legacyVal, store.SecretTypeEnvironment, store.ScopeProject, "proj-1")
	_, err := resolveVoiceHubSecret(ctx, srv, "VOICE_PROJECT_ONLY_KEY")
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Put a SecretTypeInternal secret in ScopeHub: must be rejected by legacy resolveVoiceHubSecret.
	setSec("VOICE_INTERNAL_SECRET", legacyVal, store.SecretTypeInternal, store.ScopeHub, srv.hubID)
	_, err = resolveVoiceHubSecret(ctx, srv, "VOICE_INTERNAL_SECRET")
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Infrastructure key must be rejected by legacy resolveVoiceHubSecret.
	_, err = resolveVoiceHubSecret(ctx, srv, SecretKeyAgentSigningKey)
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)

	// Non-internal row squatting voice.provider.gemini.api_key fails closed on resolveVoiceSystemSecret.
	setSec(voiceGeminiAPIKeySecret, "squatted-non-internal-key", store.SecretTypeEnvironment, store.ScopeHub, srv.hubID)
	assert.False(t, hasVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini), "non-internal row must not count as system secret")
	_, err = resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini)
	assert.ErrorIs(t, err, gemini.ErrMissingCredentials)
	// Clean up squatted test row before proceeding.
	if srv.secretBackend != nil {
		_ = srv.secretBackend.Delete(ctx, voiceGeminiAPIKeySecret, store.ScopeHub, srv.hubID)
	} else {
		_ = s.DeleteSecret(ctx, voiceGeminiAPIKeySecret, store.ScopeHub, srv.hubID)
	}

	// 1. Env-only fallback when neither system secret nor legacy ref is configured.
	rec := doRequestAsUser(t, srv, admin, http.MethodGet, voiceAdminPath, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp hubvoice.AdminVoiceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "environment", resp.GeminiCredentialSource)
	assert.Equal(t, "configured", resp.CredentialStatus)
	assert.False(t, resp.SystemSecretConfigured)

	// 2. Legacy Hub-scoped secret ref seeded in operational_settings takes precedence over env.
	setSec("VOICE_HUB_KEY", legacyVal, store.SecretTypeEnvironment, store.ScopeHub, srv.hubID)
	legacyDoc, err := json.Marshal(opsettings.VoiceSettings{
		Provider:            "gemini",
		GeminiCredentialRef: "VOICE_HUB_KEY",
	})
	require.NoError(t, err)
	rev, err := srv.GetOperationalSettings().Update(ctx, opsettings.VoiceSectionName, legacyDoc, admin.Email, 0, "managed")
	require.NoError(t, err)

	rec = doRequestAsUser(t, srv, admin, http.MethodGet, voiceAdminPath, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "hub_secret", resp.GeminiCredentialSource)
	assert.Equal(t, "VOICE_HUB_KEY", resp.EffectiveCredentialRef)
	assert.Equal(t, "configured", resp.CredentialStatus)
	assert.False(t, resp.SystemSecretConfigured)

	sel := resolveLiveHubVoiceProvider(srv)
	require.NotNil(t, sel.Gemini.CredentialLookup)
	resolved, err := sel.Gemini.CredentialLookup(ctx)
	require.NoError(t, err)
	assert.Equal(t, legacyVal, resolved)

	// 3. Saving dedicated system-owned key overrides legacy ref without modifying/deleting VOICE_HUB_KEY.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"gemini_api_key":    systemVal,
		"expected_revision": rev,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), systemVal)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "system_secret", resp.GeminiCredentialSource)
	assert.True(t, resp.SystemSecretConfigured)
	assert.Equal(t, "VOICE_HUB_KEY", resp.GeminiCredentialRef, "legacy ref preserved read-only")

	sel = resolveLiveHubVoiceProvider(srv)
	resolved, err = sel.Gemini.CredentialLookup(ctx)
	require.NoError(t, err)
	assert.Equal(t, systemVal, resolved)

	// 4. Confirmed replace updates live resolved key.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"gemini_api_key":        rotatedVal,
		"confirm_secret_change": true,
		"expected_revision":     resp.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), rotatedVal)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	sel = resolveLiveHubVoiceProvider(srv)
	resolved, err = sel.Gemini.CredentialLookup(ctx)
	require.NoError(t, err)
	assert.Equal(t, rotatedVal, resolved)

	// 5. Confirmed clear removes system key and falls back to untouched legacy shared secret.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"clear_gemini_api_key":  true,
		"confirm_secret_change": true,
		"expected_revision":     resp.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.SystemSecretConfigured)
	assert.Equal(t, "hub_secret", resp.GeminiCredentialSource)
	assert.Equal(t, "VOICE_HUB_KEY", resp.EffectiveCredentialRef)

	legacyAfter, err := resolveVoiceHubSecret(ctx, srv, "VOICE_HUB_KEY")
	require.NoError(t, err)
	assert.Equal(t, legacyVal, legacyAfter, "legacy shared secret must never be modified or deleted")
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

	// 1. PUT /api/v1/admin/voice writes durable value-free audit record.
	const auditCanaryKey = "AIzaSyAuditCanarySecretValue_5555"
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_api_key":    auditCanaryKey,
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: opsettings.VoiceSectionName, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	assert.Equal(t, hubvoice.AdminVoiceAuditMutation, audits[0].MutationType)
	assert.Contains(t, audits[0].AfterSummary, `action="set"`)
	assert.Contains(t, audits[0].AfterSummary, `credential_source="system_secret"`)
	assert.NotContains(t, audits[0].BeforeSummary, auditCanaryKey)
	assert.NotContains(t, audits[0].AfterSummary, auditCanaryKey)
	assert.NotContains(t, audits[0].AfterSummary, auditCanaryKey[:8])
	assert.NotContains(t, audits[0].AfterSummary, auditCanaryKey[len(auditCanaryKey)-4:])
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

	// 3. Fail-closed when CreateMutationAudit fails (both DB and existing secret remain intact).
	fault.Arm()

	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":              "",
		"gemini_api_key":        "AIzaSyReplacementShouldNotLand_7777",
		"confirm_secret_change": true,
		"expected_revision":     1,
	})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "gemini", srv.GetOperationalSettings().Voice().Provider, "failed audit must leave settings unchanged")
	resolved, err := resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, auditCanaryKey, resolved, "failed audit must leave existing system secret intact")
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

	// Turn detection persists, is preserved across mode changes, and clears on "".
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceTurnDetection": " auto "},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceTurnDetectionAuto, u.Preferences.VoiceTurnDetection)
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceMode": "push_to_talk"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Equal(t, store.VoiceTurnDetectionAuto, u.Preferences.VoiceTurnDetection)
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceTurnDetection": ""},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Empty(t, u.Preferences.VoiceTurnDetection)
	// Cross-user writes are refused like the other voice preferences.
	rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voiceTurnDetection": "auto"},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Validation rejects invalid mode, empty/duplicate/control/overlong/excess phrases.
	badPayloads := []map[string]any{
		{"voiceMode": "always_on"},
		{"voiceTurnDetection": "continuous"},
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
		req.Header.Set("Origin", "http://example.com")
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

	// 1. PUT /api/v1/admin/voice immediately evicts active WS session, updates live provider config, and invokes config-changed hooks.
	hookCalls := 0
	RegisterVoiceConfigChangedHook(srv, func() { hookCalls++ })

	conn1 := dialAndHello()
	defer func() { _ = conn1.Close() }()

	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_model":      "gemini-live-reloaded",
		"gemini_api_key":    "AIzaSyLiveReloadSecret_1111",
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	assert.Equal(t, 1, hookCalls, "config-changed invalidation hook must fire on secret set")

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
	sel := resolveLiveHubVoiceProvider(srv)
	assert.Equal(t, hubvoice.ProviderModeGemini, sel.Mode)
	assert.Equal(t, "gemini-live-reloaded", sel.Gemini.Model)
	assert.NotNil(t, sel.Gemini.CredentialLookup)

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

func TestAdminVoiceSettings_AllAuthModesCSRFAndContentType(t *testing.T) {
	for _, authMode := range []string{"local", "proxy"} {
		t.Run("auth_mode="+authMode, func(t *testing.T) {
			srv, _, admin, _ := voiceAdminTestServer(t)
			srv.authConfig.AuthMode = authMode

			token, _, _, err := srv.userTokenService.GenerateTokenPair(
				admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
			)
			require.NoError(t, err)

			doReq := func(method string, ct string, headers map[string]string, cookieBridged bool) *httptest.ResponseRecorder {
				body := `{"provider":"gemini","expected_revision":0}`
				if method == http.MethodDelete {
					body = `{"expected_revision":0}`
				}
				req := httptest.NewRequest(method, "https://hub.example.com"+voiceAdminPath, bytes.NewBufferString(body))
				req.Host = "hub.example.com"
				if ct != "" {
					req.Header.Set("Content-Type", ct)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				for k, v := range headers {
					req.Header.Set(k, v)
				}
				if cookieBridged {
					req = req.WithContext(authctx.WithCookieBridged(req.Context()))
				}
				rr := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rr, req)
				return rr
			}

			for _, method := range []string{http.MethodPut, http.MethodDelete} {
				// Non-application/json Content-Type -> 415.
				for _, badCT := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
					rr := doReq(method, badCT, map[string]string{"Origin": "https://hub.example.com"}, false)
					assert.Equal(t, http.StatusUnsupportedMediaType, rr.Code, "%s bad CT %q must be 415", method, badCT)
				}

				// Cross-site / mismatched / null / missing Origin checks -> 403.
				badHeaderSets := []struct {
					name          string
					headers       map[string]string
					cookieBridged bool
				}{
					{"cross-site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, false},
					{"mismatched-origin", map[string]string{"Origin": "https://evil.example"}, false},
					{"null-origin", map[string]string{"Origin": "null"}, false},
					{"same-origin-fetch-mismatched-origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://evil.example"}, false},
					{"same-origin-fetch-missing-origin", map[string]string{"Sec-Fetch-Site": "same-origin"}, false},
					{"cookie-bridged-missing-origin", map[string]string{}, true},
				}
				for _, tc := range badHeaderSets {
					rr := doReq(method, "application/json", tc.headers, tc.cookieBridged)
					assert.Equal(t, http.StatusForbidden, rr.Code, "%s %s must be 403 (body: %s)", method, tc.name, rr.Body.String())
				}
			}

			// Valid same-origin Origin + application/json succeeds.
			rr := doReq(http.MethodPut, "application/json", map[string]string{
				"Origin":         "https://hub.example.com",
				"Sec-Fetch-Site": "same-origin",
			}, true)
			require.Equal(t, http.StatusOK, rr.Code, "same-origin PUT must succeed: %s", rr.Body.String())
		})
	}
}

func TestAdminVoiceSettings_ReservedSecretIsolation(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, _ := voiceAdminTestServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, srv.hubID, "test-voice-secret-key"))

	// 1. Predicate & sanitization parity: voice.provider.* and sanitized forms are reserved,
	// while ordinary VOICE_GEMINI_API_KEY / voice_token keys are NOT reserved.
	for _, reserved := range []string{
		voiceGeminiAPIKeySecret,
		"VOICE.PROVIDER.GEMINI.API_KEY",
		"voice-provider-gemini-api-key",
		"  voice.provider.custom.api_key  ",
	} {
		assert.True(t, isVoiceReservedSecretKey(reserved), "expected %q to be reserved", reserved)
		assert.True(t, isHubInfrastructureSecretKey(reserved), "expected %q to be hub infrastructure key", reserved)
	}
	for _, allowed := range []string{"VOICE_GEMINI_API_KEY", "voice_token", "voice-api-key"} {
		assert.False(t, isVoiceReservedSecretKey(allowed), "expected %q NOT to be reserved", allowed)
	}

	// 2. Squatting blocked before system key exists across generic secrets/env APIs.
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, key := range []string{voiceGeminiAPIKeySecret, "VOICE.PROVIDER.GEMINI.API_KEY", "voice-provider-gemini-api-key"} {
		rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/secrets/"+key+"?scope=hub", map[string]any{
			"scope": "hub",
			"value": b64("squat-attempt"),
			"type":  "environment",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "PUT /api/v1/secrets/%s must be blocked before creation: %s", key, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "reserved", "PUT /api/v1/secrets/%s must hit reserved-prefix guard", key)

		rec = doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/env/"+key+"?scope=hub", map[string]any{
			"value": "squat-attempt",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "PUT /api/v1/env/%s must be blocked before creation: %s", key, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "reserved", "PUT /api/v1/env/%s must hit reserved-prefix guard", key)
	}

	// 3. Ordinary legacy secret VOICE_GEMINI_API_KEY remains writable/readable via generic secrets API.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/secrets/VOICE_GEMINI_API_KEY?scope=hub", map[string]any{
		"scope": "hub",
		"value": b64("ordinary-legacy-secret"),
		"type":  "environment",
	})
	require.Equal(t, http.StatusOK, rec.Code, "ordinary VOICE_GEMINI_API_KEY must remain allowed: %s", rec.Body.String())

	// 4. Create the real system secret via PUT /api/v1/admin/voice, then verify generic list/get/put/patch/delete cannot see or mutate it.
	const realKey = "AIzaSyIsolatedVoiceSystemKey_4242"
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_api_key":    realKey,
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// List must hide voice.provider.gemini.api_key.
	listRec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/secrets?scope=hub", nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	assert.NotContains(t, listRec.Body.String(), voiceGeminiAPIKeySecret)
	assert.NotContains(t, listRec.Body.String(), realKey)

	// Get must return 404.
	getRec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/secrets/"+voiceGeminiAPIKeySecret+"?scope=hub", nil)
	assert.Equal(t, http.StatusNotFound, getRec.Code)

	// Put / Patch / Delete on existing SecretTypeInternal row must be refused (409 internal_secret or 400/404, never 2xx).
	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/secrets/"+voiceGeminiAPIKeySecret+"?scope=hub", map[string]any{
		"scope": "hub",
		"value": b64("overwrite-attempt"),
		"type":  "environment",
	})
	assert.Equal(t, http.StatusConflict, putRec.Code, "PUT on existing internal voice secret must be 409: %s", putRec.Body.String())

	delRec := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/secrets/"+voiceGeminiAPIKeySecret+"?scope=hub", nil)
	assert.Equal(t, http.StatusConflict, delRec.Code, "DELETE on existing internal voice secret must be 409: %s", delRec.Body.String())

	// System secret value remains intact!
	resolved, err := resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, realKey, resolved)

	// 5. Project transfer env/secret key validator rejects voice.provider.* and sanitized form.
	assert.NotEmpty(t, validateImportedEnvVarKey(voiceGeminiAPIKeySecret))
	assert.NotEmpty(t, validateImportedEnvVarKey("voice-provider-gemini-api-key"))
	assert.Empty(t, validateImportedEnvVarKey("VOICE_GEMINI_API_KEY"))
}

type testHubVoiceFetcher struct {
	voices []hubvoice.PresetVoice
	err    error
	calls  int
}

func (f *testHubVoiceFetcher) FetchVoices(_ context.Context, _ hubvoice.ProviderMode, _ string) ([]hubvoice.PresetVoice, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := make([]hubvoice.PresetVoice, len(f.voices))
	copy(out, f.voices)
	return out, nil
}

func TestAdminVoiceCatalog_AuthorizationAndBehavior(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	ctx := context.Background()
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &testHubVoiceFetcher{
		voices: []hubvoice.PresetVoice{
			{ID: "Aoede", DisplayName: "Aoede", Description: "Breezy", Locale: "en-US", Gender: "FEMALE"},
			{ID: "Puck", DisplayName: "Puck", Description: "Upbeat", Locale: "en-US", Gender: "MALE"},
		},
	}
	cat := hubvoice.NewVoiceCatalog(hubvoice.VoiceCatalogConfig{
		Fetchers: map[hubvoice.ProviderMode]hubvoice.CatalogFetcher{
			hubvoice.ProviderModeGemini: fetcher,
		},
		Clock: func() time.Time { return now },
	})

	srv, s, admin, member := voiceAdminTestServer(t)
	srv.config.VoiceCatalog = cat
	srv.SetSecretBackend(secret.NewLocalBackend(s, srv.hubID, "test-voice-catalog-key"))

	// Configure Hub voice settings with a write-only system-managed API key.
	const initialAPIKey = "AIzaSyVoiceCatalogInitialKey_0001"
	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_model":      "gemini-4-live",
		"gemini_voice":      "Aoede",
		"gemini_api_key":    initialAPIKey,
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	const adminCatalogPath = "/api/v1/admin/voice/voices"
	const adminRefreshPath = "/api/v1/admin/voice/voices/refresh"

	// 1. Unauthenticated denied (401).
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodGet, adminCatalogPath, nil).Code)
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodPost, adminRefreshPath, nil).Code)

	// 2. Non-admin member & project owner denied (403).
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      uuid.NewString(),
		Name:    "voice-cat-owner-proj",
		Slug:    "voice-cat-owner-proj",
		OwnerID: member.ID,
	}))
	assert.Equal(t, http.StatusForbidden, doRequestAsUser(t, srv, member, http.MethodGet, adminCatalogPath, nil).Code)
	assert.Equal(t, http.StatusForbidden, doRequestAsUser(t, srv, member, http.MethodPost, adminRefreshPath, nil).Code)

	// 3. Scoped UAT denied on refresh (session only).
	uatToken := mintHubConfigToken(t, srv, admin.ID, hubBoundary(), "hub_config:read", "hub_config:update")
	assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, uatToken, http.MethodPost, adminRefreshPath, map[string]any{}).Code)

	// 4. Test admin denied on refresh (403 test_admin_policy).
	testAdminExp := time.Now().Add(time.Hour)
	testAdminIssuer := admin.ID
	testAdminIssuanceID := uuid.NewString()
	testAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "voice-cat-test-admin@" + store.TestSuperAdminEmailDomain,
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
	taReq := httptest.NewRequest(http.MethodPost, "http://hub.local"+adminRefreshPath, bytes.NewBufferString(`{}`))
	taReq.Host = "hub.local"
	taReq.Header.Set("Content-Type", "application/json")
	taReq.Header.Set("Origin", "http://hub.local")
	taReq.Header.Set("Sec-Fetch-Site", "same-origin")
	taCtx := contextWithIdentity(taReq.Context(), testAdminIdent)
	taCtx = contextWithCredentialContext(taCtx, credentialContextForIdentity(testAdminIdent))
	taRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(taRR, taReq.WithContext(taCtx))
	assert.Equal(t, http.StatusForbidden, taRR.Code)

	// 5. view_as_member clamps Hub admin and denies both GET and POST refresh.
	vamIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, string(ClientTypeWeb)).WithViewAsMember()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, adminCatalogPath},
		{http.MethodPost, adminRefreshPath},
	} {
		vReq := httptest.NewRequest(tc.method, "http://hub.local"+tc.path, nil)
		vReq.Host = "hub.local"
		vReq.Header.Set("Origin", "http://hub.local")
		vReq.Header.Set("Sec-Fetch-Site", "same-origin")
		vCtx := contextWithIdentity(vReq.Context(), vamIdent)
		vCtx = contextWithCredentialContext(vCtx, credentialContextForIdentity(vamIdent))
		vCtx = contextWithViewAsMember(vCtx, admin.ID)
		vRR := httptest.NewRecorder()
		srv.mux.ServeHTTP(vRR, vReq.WithContext(vCtx))
		assert.Equal(t, http.StatusForbidden, vRR.Code, "view_as_member %s %s must be 403", tc.method, tc.path)
	}

	// 6. Hub admin GET succeeds and populates cache.
	rec := doRequestAsUser(t, srv, admin, http.MethodGet, adminCatalogPath+"?q=Aoede", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var adminResp hubvoice.AdminVoiceCatalogResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adminResp))
	assert.Equal(t, hubvoice.CatalogStatusReady, adminResp.Status)
	assert.Equal(t, 2, adminResp.TotalCount)
	assert.Len(t, adminResp.Voices, 1)
	assert.Equal(t, "Aoede", adminResp.HubDefaultVoice)
	assert.True(t, adminResp.HubVoiceCompatible)
	assert.Equal(t, 1, fetcher.calls)

	// 7. Cross-origin POST refresh is denied with 403 origin_forbidden.
	adminIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, string(ClientTypeWeb))
	badOriginReq := httptest.NewRequest(http.MethodPost, "http://hub.local"+adminRefreshPath, nil)
	badOriginReq.Host = "hub.local"
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginReq.Header.Set("Sec-Fetch-Site", "cross-site")
	boCtx := contextWithIdentity(badOriginReq.Context(), adminIdent)
	boCtx = contextWithCredentialContext(boCtx, credentialContextForIdentity(adminIdent))
	boRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(boRR, badOriginReq.WithContext(boCtx))
	assert.Equal(t, http.StatusForbidden, boRR.Code)

	// 8. Same-origin POST refresh hits cooldown (429 + Retry-After) right after initial fetch.
	doSameOriginRefresh := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://hub.local"+adminRefreshPath, bytes.NewBufferString(`{}`))
		r.Host = "hub.local"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://hub.local")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		rCtx := contextWithIdentity(r.Context(), adminIdent)
		rCtx = contextWithCredentialContext(rCtx, credentialContextForIdentity(adminIdent))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, r.WithContext(rCtx))
		return rr
	}
	coolRR := doSameOriginRefresh()
	assert.Equal(t, http.StatusTooManyRequests, coolRR.Code, coolRR.Body.String())
	assert.NotEmpty(t, coolRR.Header().Get("Retry-After"))

	// 9. Advance past cooldown, simulate upstream outage -> 200 stale_cached with retained voices + durable audit.
	now = now.Add(35 * time.Second)
	fetcher.err = errors.New("upstream 503")
	staleRR := doSameOriginRefresh()
	require.Equal(t, http.StatusOK, staleRR.Code, staleRR.Body.String())
	var staleResp hubvoice.AdminVoiceCatalogResponse
	require.NoError(t, json.Unmarshal(staleRR.Body.Bytes(), &staleResp))
	assert.Equal(t, hubvoice.CatalogStatusStaleCached, staleResp.Status)
	assert.True(t, staleResp.Stale)
	assert.Equal(t, hubvoice.CatalogErrProviderFetchFailed, staleResp.ErrorCode)
	assert.Len(t, staleResp.Voices, 2)

	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: opsettings.VoiceSectionName, Limit: 50})
	require.NoError(t, err)
	var sawRefreshAudit bool
	for _, a := range audits {
		if a.MutationType == hubvoice.AdminVoiceCatalogRefreshAuditMutation {
			sawRefreshAudit = true
			break
		}
	}
	assert.True(t, sawRefreshAudit, "expected durable audit record for catalog refresh")

	// 10. Voice-only PUT does NOT invalidate catalog; model change DOES invalidate catalog.
	assert.Equal(t, 1, cat.CacheLen())
	putVoiceOnly := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"gemini_voice":      "Puck",
		"expected_revision": 1,
	})
	require.Equal(t, http.StatusOK, putVoiceOnly.Code, putVoiceOnly.Body.String())
	assert.Equal(t, 1, cat.CacheLen(), "voice-only PUT must not evict voice catalog")

	putModelChange := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"gemini_model":      "gemini-5-live",
		"expected_revision": 2,
	})
	require.Equal(t, http.StatusOK, putModelChange.Code, putModelChange.Body.String())
	assert.Equal(t, 0, cat.CacheLen(), "model change PUT must invalidate voice catalog")

	// 10b. Replacing or clearing the system-managed API key updates CredentialRevision
	// and invalidates VoiceCatalog immediately.
	fetcher.err = nil
	now = now.Add(2 * time.Minute)
	refillRec := doRequestAsUser(t, srv, admin, http.MethodGet, adminCatalogPath, nil)
	require.Equal(t, http.StatusOK, refillRec.Code, refillRec.Body.String())
	assert.Equal(t, 1, cat.CacheLen(), "expected catalog to repopulate after model change")
	snapBeforeReplace, revBeforeReplace, _ := (voiceCatalogDeps{s: srv}).ReadEffectiveSnapshot(ctx)
	metaBeforeReplace := resolveVoiceCredentialMeta(ctx, srv, snapBeforeReplace, revBeforeReplace)
	assert.True(t, metaBeforeReplace.Configured)
	assert.Equal(t, "system_secret", metaBeforeReplace.Source)

	putReplaceKey := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"gemini_api_key":        "AIzaSyVoiceCatalogReplacedKey_0002",
		"confirm_secret_change": true,
		"expected_revision":     3,
	})
	require.Equal(t, http.StatusOK, putReplaceKey.Code, putReplaceKey.Body.String())
	assert.Equal(t, 0, cat.CacheLen(), "replacing system secret must invalidate voice catalog immediately")
	snapAfterReplace, revAfterReplace, _ := (voiceCatalogDeps{s: srv}).ReadEffectiveSnapshot(ctx)
	metaAfterReplace := resolveVoiceCredentialMeta(ctx, srv, snapAfterReplace, revAfterReplace)
	assert.True(t, metaAfterReplace.Configured)
	assert.Equal(t, "system_secret", metaAfterReplace.Source)
	assert.NotEqual(t, metaBeforeReplace.Revision.String(), metaAfterReplace.Revision.String(),
		"replacing system secret must change CredentialRevision")

	now = now.Add(2 * time.Minute)
	refillRec2 := doRequestAsUser(t, srv, admin, http.MethodGet, adminCatalogPath, nil)
	require.Equal(t, http.StatusOK, refillRec2.Code, refillRec2.Body.String())
	assert.Equal(t, 1, cat.CacheLen())
	callsBeforeClear := fetcher.calls

	putClearKey := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"clear_gemini_api_key":  true,
		"confirm_secret_change": true,
		"expected_revision":     4,
	})
	require.Equal(t, http.StatusOK, putClearKey.Code, putClearKey.Body.String())
	assert.Equal(t, 0, cat.CacheLen(), "clearing system secret must invalidate voice catalog immediately")
	afterClearRec := doRequestAsUser(t, srv, admin, http.MethodGet, adminCatalogPath, nil)
	require.Equal(t, http.StatusOK, afterClearRec.Code, afterClearRec.Body.String())
	var afterClearResp hubvoice.AdminVoiceCatalogResponse
	require.NoError(t, json.Unmarshal(afterClearRec.Body.Bytes(), &afterClearResp))
	assert.Equal(t, hubvoice.CatalogStatusMissingCredentials, afterClearResp.Status)
	assert.Equal(t, callsBeforeClear, fetcher.calls, "cleared system secret must not call upstream fetcher")

	// 11. /api/v1/settings/public never exposes voice default, provider, or secret fields.
	pubRec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	require.Equal(t, http.StatusOK, pubRec.Code)
	assert.NotContains(t, pubRec.Body.String(), "gemini_voice")
	assert.NotContains(t, pubRec.Body.String(), initialAPIKey)
}

func TestUserVoiceCatalog_AuthorizationAndSanitization(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "test-env-voice-key")

	ctx := context.Background()
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &testHubVoiceFetcher{
		voices: []hubvoice.PresetVoice{
			{ID: "Aoede", DisplayName: "Aoede", Description: "Breezy"},
			{ID: "Puck", DisplayName: "Puck", Description: "Upbeat"},
		},
	}
	cat := hubvoice.NewVoiceCatalog(hubvoice.VoiceCatalogConfig{
		Fetchers: map[hubvoice.ProviderMode]hubvoice.CatalogFetcher{
			hubvoice.ProviderModeGemini: fetcher,
		},
		Clock: func() time.Time { return now },
	})

	srv, s, admin, member := voiceAdminTestServer(t)
	srv.config.VoiceCatalog = cat

	// Configure Hub provider + default voice.
	putRec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_model":      "gemini-4-live",
		"gemini_voice":      "Aoede",
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	const userCatalogPath = "/api/v1/voice/voices"

	// 1. hub.voice_mode off -> 404.
	assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, member, http.MethodGet, userCatalogPath, nil).Code)

	// Enable hub.voice_mode.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Unauthenticated -> 401.
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodGet, userCatalogPath, nil).Code)

	// 3. Scoped UAT -> 403.
	memberUAT := mintHubConfigToken(t, srv, member.ID, hubBoundary(), "user:read")
	assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, memberUAT, http.MethodGet, userCatalogPath, nil).Code)

	// 4. Agent, Broker, Visitor, Federated -> 403.
	nonHumanIdents := []Identity{
		NewFederatedAgentIdentity("https://issuer.example", "agent-1", "proj-1", "agent-1", "", nil, nil),
		NewBrokerIdentity("broker-1"),
		NewVisitorIdentity("visitor-1", "https://issuer.example", "sub-vis", "vis@example.com", "Visitor"),
		NewFederatedUserIdentity("https://issuer.example", "sub-1", "fed@example.com", "Fed", store.UserRoleMember, nil),
	}
	for _, ident := range nonHumanIdents {
		r := httptest.NewRequest(http.MethodGet, userCatalogPath, nil)
		rCtx := contextWithIdentity(r.Context(), ident)
		rCtx = contextWithCredentialContext(rCtx, credentialContextForIdentity(ident))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, r.WithContext(rCtx))
		assert.Equal(t, http.StatusForbidden, rr.Code, "identity %T must be 403", ident)
	}

	// 5. Non-human test fixture user -> 403.
	exp := time.Now().Add(time.Hour)
	issuer := admin.ID
	nonHuman := &store.User{
		ID:          uuid.NewString(),
		Email:       "voice-user-cat-nh@" + store.TestFixtureEmailDomain,
		DisplayName: "Non-Human",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestFixture,
		ExpiresAt:   &exp,
		IssuedBy:    &issuer,
	}
	require.NoError(t, s.CreateTestFixtureUser(ctx, nonHuman))
	nhIdent := NewAuthenticatedUser(nonHuman.ID, nonHuman.Email, nonHuman.DisplayName, nonHuman.Role, string(ClientTypeWeb))
	nhReq := httptest.NewRequest(http.MethodGet, userCatalogPath, nil)
	nhCtx := contextWithIdentity(nhReq.Context(), nhIdent)
	nhCtx = contextWithCredentialContext(nhCtx, credentialContextForIdentity(nhIdent))
	nhRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(nhRR, nhReq.WithContext(nhCtx))
	assert.Equal(t, http.StatusForbidden, nhRR.Code)

	// 6. Unknown/override query param -> 400.
	assert.Equal(t, http.StatusBadRequest, doRequestAsUser(t, srv, member, http.MethodGet, userCatalogPath+"?refresh=true", nil).Code)
	assert.Equal(t, http.StatusBadRequest, doRequestAsUser(t, srv, member, http.MethodGet, userCatalogPath+"?url=https://evil.example", nil).Code)

	// 7. Active human interactive session -> 200 sanitized response with Hub default fallback.
	rec := doRequestAsUser(t, srv, member, http.MethodGet, userCatalogPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, forbidden := range []string{
		"gemini_credential_source",
		"effective_gemini_credential_ref",
		"effective_gemini_endpoint",
		"provider_source",
		"revision",
		"missing_credentials",
	} {
		assert.NotContains(t, rec.Body.String(), forbidden)
	}
	var uresp hubvoice.UserVoiceCatalogResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uresp))
	assert.Equal(t, hubvoice.CatalogStatusReady, uresp.Status)
	assert.Equal(t, "Aoede", uresp.EffectiveVoice)
	assert.Equal(t, hubvoice.EffectiveVoiceSourceHub, uresp.EffectiveSource)
	assert.Equal(t, hubvoice.UserVoiceAppliesAtNextSession, uresp.AppliesAt)

	// 8. Save personal preset via PATCH /api/v1/users/{id} and confirm user precedence.
	patchRec := doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Puck"}},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	rec = doRequestAsUser(t, srv, member, http.MethodGet, userCatalogPath, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &uresp))
	assert.Equal(t, "Puck", uresp.UserVoice)
	assert.Equal(t, "Puck", uresp.EffectiveVoice)
	assert.Equal(t, hubvoice.EffectiveVoiceSourceUser, uresp.EffectiveSource)

	// 9. Multi-replica refreshAndApply invalidates catalog on voice section change.
	assert.Equal(t, 1, cat.CacheLen())
	_, err := s.UpsertHubSetting(ctx, opsettings.VoiceSectionName,
		json.RawMessage(`{"provider":"gemini","gemini_model":"gemini-5-live"}`),
		"replica-2", 1, "managed")
	require.NoError(t, err)
	srv.GetOperationalSettings().refreshAndApply(ctx, srv)
	assert.Equal(t, 0, cat.CacheLen(), "refreshAndApply must invalidate voice catalog on voice section change")
}

func TestUpdateUser_Preferences_VoicePresets(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)

	// 1. hub.voice_mode off -> 404 experiment_disabled.
	rec := doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Aoede"}},
	})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	// Enable hub.voice_mode.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Self-service PATCH succeeds and persists.
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Aoede"}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err := s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	require.NotNil(t, u.Preferences)
	assert.Equal(t, map[string]string{"gemini": "Aoede"}, u.Preferences.VoicePresets)

	// 3. Per-provider merge preserves other existing keys in stored map; empty string deletes only "gemini".
	u.Preferences.VoicePresets["other_legacy"] = "KeepMe"
	require.NoError(t, s.UpdateUser(ctx, u))
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Puck"}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Equal(t, "Puck", u.Preferences.VoicePresets["gemini"])
	assert.Equal(t, "KeepMe", u.Preferences.VoicePresets["other_legacy"])

	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": ""}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	_, hasGemini := u.Preferences.VoicePresets["gemini"]
	assert.False(t, hasGemini)
	assert.Equal(t, "KeepMe", u.Preferences.VoicePresets["other_legacy"])

	// 4. Top-level null clears entire voicePresets map.
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": nil},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Empty(t, u.Preferences.VoicePresets)

	// 5. OpenAI preset voice is allowed alongside Gemini; rejects unknown provider, > 8 keys, and invalid voice IDs.
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"openai": "coral", "gemini": "Aoede"}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	assert.Equal(t, "coral", u.Preferences.VoicePresets["openai"])
	assert.Equal(t, "Aoede", u.Preferences.VoicePresets["gemini"])

	tooMany := map[string]any{}
	for i := 0; i < store.VoiceMaxPresetProviders+1; i++ {
		tooMany["p"+string(rune('a'+i))] = "Aoede"
	}
	for _, bad := range []any{
		map[string]any{"unknown_vendor": "Alloy"},
		map[string]any{"openai": "bad voice"},
		map[string]any{"openai": "<script>"},
		map[string]any{"gemini": "bad voice"},
		map[string]any{"gemini": "bad\nvoice"},
		map[string]any{"gemini": "<script>"},
		map[string]any{"gemini": strings.Repeat("a", opsettings.VoiceMaxVoiceIDLength+1)},
		tooMany,
		"not-an-object",
	} {
		rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
			"preferences": map[string]any{"voicePresets": bad},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "payload %#v should be 400", bad)
	}

	// 6. Cross-user PATCH forbidden even for Hub admin.
	rec = doRequestAsUser(t, srv, admin, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Aoede"}},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 7. Scoped UAT self-PATCH forbidden.
	memberUAT := mintHubConfigToken(t, srv, member.ID, hubBoundary(), "user:read")
	rec = doRequestWithToken(t, srv, memberUAT, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Aoede"}},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 8. Suspended user cannot PATCH voicePresets.
	u, err = s.GetUser(ctx, member.ID)
	require.NoError(t, err)
	u.Status = store.UserStatusSuspended
	require.NoError(t, s.UpdateUser(ctx, u))
	rec = doRequestAsUser(t, srv, member, http.MethodPatch, "/api/v1/users/"+member.ID, map[string]any{
		"preferences": map[string]any{"voicePresets": map[string]any{"gemini": "Aoede"}},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAdminVoiceSettings_OpenAIIsolationReservedSecretAndEviction(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_OPENAI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_OPENAI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")
	t.Setenv(openai.DefaultCredentialEnvVar, "")

	ctx := context.Background()
	srv, _, admin, _ := voiceAdminTestServer(t)

	// 1. Generic secret write API rejects reserved voice.provider.openai.api_key and sanitized variants.
	for _, key := range []string{voiceOpenAIAPIKeySecret, "VOICE.PROVIDER.OPENAI.API_KEY", "voice-provider-openai-api-key"} {
		rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/secrets/"+key, map[string]any{
			"value": "sk-proj-squat-attempt",
			"scope": "hub",
			"type":  "environment",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "generic secret write to %q must be rejected", key)
	}

	// 2. Configure Gemini system secret, then switch provider to OpenAI WITHOUT OpenAI key -> fail closed, zero fallback.
	const geminiKey = "AIzaSyIsolatedGeminiKey_1111"
	const openaiKey = "sk-proj-IsolatedOpenAIKey_2222"

	rec := doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "gemini",
		"gemini_api_key":    geminiKey,
		"expected_revision": 0,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp hubvoice.AdminVoiceResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"provider":          "openai",
		"openai_model":      "gpt-realtime-2.1",
		"openai_voice":      "coral",
		"expected_revision": resp.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "openai", resp.EffectiveProvider)
	assert.Equal(t, "missing", resp.OpenAICredentialStatus)
	assert.False(t, resp.OpenAICredentialConfigured)
	assert.Equal(t, "unconfigured", resp.OpenAICredentialSource)

	sel := resolveLiveHubVoiceProvider(srv)
	assert.Equal(t, hubvoice.ProviderModeOpenAI, sel.Mode)
	assert.Nil(t, sel.OpenAI.CredentialLookup, "OpenAI must fail closed when only Gemini key is configured")

	// 3. Save OpenAI system secret via PUT /api/v1/admin/voice -> isolated key resolves, never echoed.
	rec = doRequestAsUser(t, srv, admin, http.MethodPut, voiceAdminPath, map[string]any{
		"openai_api_key":    openaiKey,
		"expected_revision": resp.Revision,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), openaiKey)
	assert.NotContains(t, rec.Body.String(), geminiKey)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.OpenAISystemSecretConfigured)
	assert.True(t, resp.OpenAICredentialConfigured)
	assert.Equal(t, "configured", resp.OpenAICredentialStatus)
	assert.Equal(t, "system_secret", resp.OpenAICredentialSource)

	sel = resolveLiveHubVoiceProvider(srv)
	require.NotNil(t, sel.OpenAI.CredentialLookup)
	gotOA, err := sel.OpenAI.CredentialLookup(ctx)
	require.NoError(t, err)
	assert.Equal(t, openaiKey, gotOA)

	// Gemini key remains completely intact and isolated.
	gotGem, err := resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, geminiKey, gotGem)

	// 4. GET /api/v1/admin/voice/voices?provider=openai returns the 10 static curated OpenAI voices.
	catRec := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/admin/voice/voices?provider=openai", nil)
	require.Equal(t, http.StatusOK, catRec.Code, catRec.Body.String())
	var catResp hubvoice.AdminVoiceCatalogResponse
	require.NoError(t, json.Unmarshal(catRec.Body.Bytes(), &catResp))
	assert.Equal(t, "openai", catResp.Provider)
	assert.Equal(t, "gpt-realtime-2.1", catResp.Model)
	assert.Equal(t, hubvoice.CatalogStatusReady, catResp.Status)
	assert.Equal(t, 10, catResp.TotalCount)
	assert.Equal(t, "coral", catResp.HubDefaultVoice)
	assert.True(t, catResp.HubVoiceCompatible)
}

func TestVoiceContinuityHTTP_AuthorizationAndIsolation(t *testing.T) {
	ctx := context.Background()
	srv, s, admin, member := voiceAdminTestServer(t)

	const continuityPath = "/api/v1/voice/continuity"

	// 1. hub.voice_mode off -> 404.
	assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, member, http.MethodGet, continuityPath, nil).Code)

	// Enable hub.voice_mode.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Unauthenticated -> 401.
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodGet, continuityPath, nil).Code)

	// 3. Scoped UAT -> 403.
	memberUAT := mintHubConfigToken(t, srv, member.ID, hubBoundary(), "user:read")
	assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, memberUAT, http.MethodGet, continuityPath, nil).Code)

	// 4. Agent, Broker, Visitor, Federated -> 403.
	nonHumanIdents := []Identity{
		NewFederatedAgentIdentity("https://issuer.example", "agent-1", "proj-1", "agent-1", "", nil, nil),
		NewBrokerIdentity("broker-1"),
		NewVisitorIdentity("visitor-1", "https://issuer.example", "sub-vis", "vis@example.com", "Visitor"),
		NewFederatedUserIdentity("https://issuer.example", "sub-1", "fed@example.com", "Fed", store.UserRoleMember, nil),
	}
	for _, ident := range nonHumanIdents {
		r := httptest.NewRequest(http.MethodGet, continuityPath, nil)
		rCtx := contextWithIdentity(r.Context(), ident)
		rCtx = contextWithCredentialContext(rCtx, credentialContextForIdentity(ident))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, r.WithContext(rCtx))
		assert.Equal(t, http.StatusForbidden, rr.Code, "identity %T must be 403", ident)
	}

	doUserReq := func(user *store.User, req *http.Request) *httptest.ResponseRecorder {
		t.Helper()
		token, _, _, err := srv.userTokenService.GenerateTokenPair(
			user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
		)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	// 5. Query parameters rejected with 400.
	qReq := httptest.NewRequest(http.MethodGet, continuityPath+"?user_id="+admin.ID, nil)
	assert.Equal(t, http.StatusBadRequest, doUserReq(member, qReq).Code)

	// 6. Cross-origin rejected with 403.
	xOriginReq := httptest.NewRequest(http.MethodGet, "http://hub.example"+continuityPath, nil)
	xOriginReq.Header.Set("Origin", "https://evil.example")
	assert.Equal(t, http.StatusForbidden, doUserReq(member, xOriginReq).Code)

	// 7. Seed continuity state for admin; verify admin sees it and member cannot probe it.
	contStore := voiceContinuityStoreFromServer(srv)
	require.NotNil(t, contStore)
	adminCont, err := contStore.AttachOrCreateContinuation(ctx, admin.ID, "", "vd_admin", srv.InstanceID(), time.Hour)
	require.NoError(t, err)
	_, err = contStore.ClaimPlaybackLease(ctx, admin.ID, "vd_admin", adminCont.Continuation.ID, srv.InstanceID(), 15*time.Second, true)
	require.NoError(t, err)

	// Admin reads own continuity -> 200, continuation_verified == true, playback_lease.owner == true.
	adminReq := httptest.NewRequest(http.MethodGet, continuityPath, nil)
	adminReq.Header.Set(hubvoice.HeaderVoiceContinuation, adminCont.Continuation.ContinuationToken)
	adminReq.Header.Set(hubvoice.HeaderVoiceDeviceID, "vd_admin")
	adminRec := doUserReq(admin, adminReq)
	require.Equal(t, http.StatusOK, adminRec.Code, adminRec.Body.String())
	var adminResp hubvoice.ContinuityStatusResponse
	require.NoError(t, json.Unmarshal(adminRec.Body.Bytes(), &adminResp))
	assert.False(t, adminResp.Degraded)
	assert.True(t, adminResp.ContinuationVerified)
	assert.True(t, adminResp.PlaybackLease.Owner)
	assert.Equal(t, int64(1), adminResp.PlaybackLease.Generation)

	// Member presenting admin's continuation token -> 200, continuation_verified == false (non-oracle), zero admin lease.
	memberReq := httptest.NewRequest(http.MethodGet, continuityPath, nil)
	memberReq.Header.Set(hubvoice.HeaderVoiceContinuation, adminCont.Continuation.ContinuationToken)
	memberReq.Header.Set(hubvoice.HeaderVoiceDeviceID, "vd_member")
	memberRec := doUserReq(member, memberReq)
	require.Equal(t, http.StatusOK, memberRec.Code, memberRec.Body.String())
	var memberResp hubvoice.ContinuityStatusResponse
	require.NoError(t, json.Unmarshal(memberRec.Body.Bytes(), &memberResp))
	assert.False(t, memberResp.Degraded)
	assert.False(t, memberResp.ContinuationVerified)
	assert.False(t, memberResp.PlaybackLease.Owner)
	assert.False(t, memberResp.PlaybackLease.ActiveElsewhere)
	assert.Equal(t, int64(0), memberResp.PlaybackLease.Generation)

	// 8. ClearOwnerVoiceContinuity clears admin's continuation and expires lease while preserving generation.
	clearOwnerVoiceContinuity(ctx, srv, admin.ID)
	adminAfter := doUserReq(admin, adminReq)
	require.Equal(t, http.StatusOK, adminAfter.Code)
	var adminAfterResp hubvoice.ContinuityStatusResponse
	require.NoError(t, json.Unmarshal(adminAfter.Body.Bytes(), &adminAfterResp))
	assert.False(t, adminAfterResp.ContinuationVerified)
	assert.False(t, adminAfterResp.PlaybackLease.Owner)
	assert.Equal(t, int64(1), adminAfterResp.PlaybackLease.Generation)
	_ = s
}
