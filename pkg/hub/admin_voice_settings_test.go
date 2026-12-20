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
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
}
