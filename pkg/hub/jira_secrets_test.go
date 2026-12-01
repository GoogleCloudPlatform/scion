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
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestIsJiraReservedSecretKey(t *testing.T) {
	reserved := []string{
		"jira.asa.123.client_secret",
		"jira.asa.123.mcp_api_key",
		"jira.asa.123.mcp_read_api_key",
		"jira.asa.x.client_secret",
		"JIRA.ASA.x",
		"JIRA.ASA.123.CLIENT_SECRET",
		"Jira.Asa.Something",
		"jira-asa-x",
		"jira-asa-123-client_secret",
		"JIRA-ASA-FOO",
		"  jira.asa.padded  ",
		"  jira-asa-padded  ",
		"jira:asa:colon", // ':' sanitizes to '-' in GCP Secret Manager IDs
	}
	for _, k := range reserved {
		assert.True(t, isJiraReservedSecretKey(k), "expected %q to be reserved", k)
	}

	allowed := []string{
		"",
		"jira-api-token",
		"JIRA_API_TOKEN",
		"jira.url",
		"jira.custom",
		"JIRA-FOO",
		"jira:colon",
		"JIRA_WEBHOOK_SECRET",
		"JIRA_WEBHOOK_SECRET_PREVIOUS",
		"JIRA_TOKEN",
		"jira_token",
		"jira_asa_token",
		"jira.asa",
		"jira-asa",
		"my_jira.asa.key",
		"xjira.asa.foo",
		"jira",
	}
	for _, k := range allowed {
		assert.False(t, isJiraReservedSecretKey(k), "expected %q not to be reserved", k)
	}
}

func TestJiraReservedSecretGuard_GenericAPIsReject(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.AgentSecrets: true,
	})

	project := &store.Project{
		ID:      tid("proj_jira_guard"),
		Name:    "Jira Guard Project",
		Slug:    "jira-guard-project",
		OwnerID: DevUserID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))

	reservedKeys := []string{
		JiraASASecretKey("asa-1", JiraASASecretFieldClientSecret),
		"jira.asa.x.client_secret",
		"JIRA.ASA.x",
		"jira-asa-x",
	}

	assertValidationReserved := func(t *testing.T, code int, body []byte) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, code, string(body))
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(body, &errResp), string(body))
		assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
		assert.Contains(t, errResp.Error.Message, "jira.asa.")
	}

	scopes := []struct {
		scope   string
		scopeID string
	}{
		{store.ScopeHub, ""},
		{store.ScopeProject, project.ID},
		{store.ScopeUser, ""},
	}

	for _, key := range reservedKeys {
		escaped := url.PathEscape(key)

		// Global PUT /api/v1/secrets/{key} across hub, project, user scopes.
		for _, sc := range scopes {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/secrets/"+escaped, map[string]any{
				"value":    "planted",
				"encoding": "raw",
				"type":     "environment",
				"scope":    sc.scope,
				"scopeId":  sc.scopeID,
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		}

		// Global PUT /api/v1/env/{key} (plain env var and secret=true).
		for _, asSecret := range []bool{false, true} {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/env/"+escaped, map[string]any{
				"value":   "planted",
				"scope":   store.ScopeProject,
				"scopeId": project.ID,
				"secret":  asSecret,
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		}
	}

	// Ordinary Jira user/project/hub keys outside "jira.asa." are accepted across
	// user, project, and hub scope via generic secret and env APIs (§3.3).
	allowedKeys := []string{
		"jira-api-token",
		"JIRA_API_TOKEN",
		"jira.url",
	}
	for _, key := range allowedKeys {
		escaped := url.PathEscape(key)
		for _, sc := range scopes {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/secrets/"+escaped, map[string]any{
				"value":    "user-value",
				"encoding": "raw",
				"type":     "environment",
				"scope":    sc.scope,
				"scopeId":  sc.scopeID,
			})
			assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, rec.Code,
				"key=%s scope=%s body=%s", key, sc.scope, rec.Body.String())
		}
		for _, asSecret := range []bool{false, true} {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/env/"+escaped, map[string]any{
				"value":   "user-value",
				"scope":   store.ScopeProject,
				"scopeId": project.ID,
				"secret":  asSecret,
			})
			assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, rec.Code,
				"env key=%s secret=%v body=%s", key, asSecret, rec.Body.String())
		}
	}

	// An already-stored internal ASA secret still answers 409 internal_secret
	// on mutation attempts (refuseInternalSecretMutation runs before prefix guard).
	asaKey := JiraASASecretKey("asa-existing", JiraASASecretFieldClientSecret)
	require.NoError(t, srv.SetJiraASASecret(ctx, "asa-existing", JiraASASecretFieldClientSecret, "top-secret", DevUserID))

	rec := doRequest(t, srv, http.MethodPut, "/api/v1/secrets/"+url.PathEscape(asaKey), map[string]any{
		"value":    "overwrite",
		"encoding": "raw",
		"type":     "environment",
		"scope":    store.ScopeHub,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// A1's JIRA_WEBHOOK_SECRET rotation continues to work through its internal path.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.JiraIntegration: true,
	})
	rotRec := doRequest(t, srv, http.MethodPost, "/api/v1/jira/webhook-secret/rotate", nil)
	require.Equal(t, http.StatusOK, rotRec.Code, rotRec.Body.String())
	assert.True(t, srv.hasStoredJiraSecret(ctx, JiraSecretWebhookSecret))
}

func TestJiraASASecrets_Lifecycle(t *testing.T) {
	srv, _ := testServer(t)
	ctx := context.Background()
	asaID := "11111111-2222-3333-4444-555555555555"

	// Validation errors.
	assert.ErrorIs(t, srv.SetJiraASASecret(ctx, "", JiraASASecretFieldClientSecret, "v", DevUserID), store.ErrInvalidInput)
	assert.ErrorIs(t, srv.SetJiraASASecret(ctx, asaID, "unknown_field", "v", DevUserID), store.ErrInvalidInput)
	assert.ErrorIs(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret, "", DevUserID), store.ErrInvalidInput)
	assert.ErrorIs(t, srv.DeleteJiraASASecret(ctx, "", JiraASASecretFieldClientSecret), store.ErrInvalidInput)
	assert.ErrorIs(t, srv.DeleteJiraASASecret(ctx, asaID, "unknown_field"), store.ErrInvalidInput)
	assert.ErrorIs(t, srv.DeleteAllJiraASASecrets(ctx, ""), store.ErrInvalidInput)

	// Initially absent.
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))
	_, err := srv.loadJiraASAClientSecret(ctx, asaID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Set all three secrets.
	require.NoError(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret, "sec-oauth", DevUserID))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey, "sec-mcp-rw", DevUserID))
	require.NoError(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey, "sec-mcp-ro", DevUserID))

	assert.True(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret))
	assert.True(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey))
	assert.True(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))

	// Stored metadata must be ScopeHub + SecretTypeInternal.
	if srv.secretBackend != nil {
		meta, err := srv.secretBackend.GetMeta(ctx, JiraASASecretKey(asaID, JiraASASecretFieldClientSecret), store.ScopeHub, srv.hubID)
		require.NoError(t, err)
		assert.Equal(t, store.ScopeHub, meta.Scope)
		assert.Equal(t, store.SecretTypeInternal, meta.SecretType)
	} else {
		sec, err := srv.store.GetSecret(ctx, JiraASASecretKey(asaID, JiraASASecretFieldClientSecret), store.ScopeHub, srv.hubID)
		require.NoError(t, err)
		assert.Equal(t, store.ScopeHub, sec.Scope)
		assert.Equal(t, store.SecretTypeInternal, sec.SecretType)
	}

	// Hub-internal loaders return the values.
	gotCS, err := srv.loadJiraASAClientSecret(ctx, asaID)
	require.NoError(t, err)
	assert.Equal(t, "sec-oauth", gotCS)

	gotRW, err := srv.loadJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPAPIKey)
	require.NoError(t, err)
	assert.Equal(t, "sec-mcp-rw", gotRW)

	gotRO, err := srv.loadJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPReadAPIKey)
	require.NoError(t, err)
	assert.Equal(t, "sec-mcp-ro", gotRO)

	// loadJiraASAMCPKey refuses client_secret.
	_, err = srv.loadJiraASAMCPKey(ctx, asaID, JiraASASecretFieldClientSecret)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Delete a single field (idempotent).
	require.NoError(t, srv.DeleteJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))
	require.NoError(t, srv.DeleteJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))
	assert.True(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret))
	assert.True(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey))

	// DeleteAllJiraASASecrets cleans up the remaining secrets.
	require.NoError(t, srv.DeleteAllJiraASASecrets(ctx, asaID))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey))
	assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPReadAPIKey))
}

func TestJiraReservedSecretGuard_AllEntryPoints(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.AgentSecrets: true,
	})

	project := &store.Project{
		ID:      tid("proj_jira_guard_all"),
		Name:    "Jira Guard All Project",
		Slug:    "jira-guard-all-project",
		OwnerID: DevUserID,
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))

	agent := &store.Agent{
		ID:           tid("agent_jira_guard_all"),
		Slug:         "jira-guard-agent",
		Name:         "Jira Guard Agent",
		ProjectID:    project.ID,
		OwnerID:      DevUserID,
		Phase:        string(state.PhaseRunning),
		StateVersion: 1,
		Created:      time.Now(),
		Updated:      time.Now(),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	agentToken := srv.generateRecordedAgentToken(
		t,
		agent.ID,
		project.ID,
		[]AgentTokenScope{ScopeProjectSecretRead},
		[]string{DevUserID},
	)

	assertValidationReserved := func(t *testing.T, code int, body []byte) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, code, string(body))
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(body, &errResp), string(body))
		assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
		assert.Contains(t, errResp.Error.Message, "jira.asa.")
	}

	reservedKeys := []string{
		"jira.asa.x.client_secret",
		"JIRA.ASA.x",
		"jira-asa-x",
	}

	for _, key := range reservedKeys {
		escaped := url.PathEscape(key)

		t.Run("scoped_secret_put/"+key, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/secrets/"+escaped, map[string]any{
				"value":    "planted",
				"encoding": "raw",
				"type":     "environment",
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("scoped_env_put_plain/"+key, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/env/"+escaped, map[string]any{
				"value":  "planted",
				"secret": false,
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("scoped_env_put_secret/"+key, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+project.ID+"/env/"+escaped, map[string]any{
				"value":  "planted",
				"secret": true,
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("secret_patch/"+key, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPatch, "/api/v1/secrets/"+escaped+"?scope=project&scopeId="+project.ID, map[string]any{
				"description": "updated",
			})
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("agent_secret_put_project/"+key, func(t *testing.T) {
			rec := doRequestWithAgentToken(t, srv, http.MethodPut, "/api/v1/agents/"+agent.ID+"/secrets/"+escaped, map[string]any{
				"value":    "planted",
				"encoding": "raw",
				"type":     "environment",
				"scope":    store.ScopeProject,
			}, agentToken)
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("pending_secret_write/"+key, func(t *testing.T) {
			rec := doRequestWithAgentToken(t, srv, http.MethodPut, "/api/v1/agents/"+agent.ID+"/secrets/"+escaped, map[string]any{
				"value":    "planted",
				"encoding": "raw",
				"type":     "environment",
				"scope":    store.ScopeUser,
			}, agentToken)
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("agent_create_secrets/"+key, func(t *testing.T) {
			_, valErr := srv.validateCreateAgentSecrets([]AgentSecretInput{
				{Key: key, Value: "planted"},
			})
			require.NotNil(t, valErr)
			assert.Equal(t, http.StatusBadRequest, valErr.status)
			assert.Equal(t, ErrCodeValidationError, valErr.code)
			assert.Contains(t, valErr.message, "jira.asa.")
		})

		t.Run("agent_secret_request_send/"+key, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ok := srv.validateAgentSecretWriteConstraints(rec, ctx, agent.ID, key, store.SecretTypeEnvironment, key)
			assert.False(t, ok)
			assertValidationReserved(t, rec.Code, rec.Body.Bytes())
		})

		t.Run("system_one_infra_key/"+key, func(t *testing.T) {
			assert.True(t, isHubInfrastructureSecretKey(key))
		})
	}

	for _, allowed := range []string{"jira-api-token", "JIRA_API_TOKEN", "jira.url"} {
		assert.False(t, isHubInfrastructureSecretKey(allowed), "expected %q not to be hub infrastructure key", allowed)
	}

	// Pending-secret approve refuses a pre-existing pending row under jira.asa.*.
	t.Run("pending_secret_approve", func(t *testing.T) {
		key := "jira.asa.pending.approval.key"
		res, err := s.CreateOrReplacePendingSecret(ctx, &store.PendingSecret{
			ID:          tid("ps_jira_approve"),
			Key:         key,
			SecretType:  store.SecretTypeEnvironment,
			Scope:       store.ScopeUser,
			ScopeID:     DevUserID,
			ValueRef:    "ref-1",
			ValueLen:    7,
			AgentID:     agent.ID,
			AgentSlug:   agent.Slug,
			ProjectID:   project.ID,
			ProjectName: project.Name,
		}, time.Now())
		require.NoError(t, err)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/pending-secrets/"+res.Secret.ID+"/approve", map[string]any{})
		assertValidationReserved(t, rec.Code, rec.Body.Bytes())

		_, getErr := s.GetSecret(ctx, key, store.ScopeUser, DevUserID)
		assert.ErrorIs(t, getErr, store.ErrNotFound)
	})
}

func TestJiraASASecrets_FailClosedOnNonInternalRow(t *testing.T) {
	ctx := context.Background()

	for _, withBackend := range []bool{false, true} {
		mode := "direct_store"
		if withBackend {
			mode = "secret_backend"
		}
		t.Run(mode, func(t *testing.T) {
			srv, s := testServer(t)
			if withBackend {
				srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
			} else {
				srv.SetSecretBackend(nil)
			}

			asaID := "22222222-3333-4444-5555-666666666666"

			// Missing rows still report store.ErrNotFound (not type mismatch).
			_, err := srv.loadJiraASAClientSecret(ctx, asaID)
			require.ErrorIs(t, err, store.ErrNotFound)
			assert.NotErrorIs(t, err, errJiraASASecretTypeMismatch)
			_, err = srv.loadJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPAPIKey)
			require.ErrorIs(t, err, store.ErrNotFound)
			assert.NotErrorIs(t, err, errJiraASASecretTypeMismatch)

			// Create valid internal rows first, then overwrite their SecretType with
			// non-internal types directly in the store to simulate corrupted/planted rows.
			require.NoError(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret, "real-oauth", DevUserID))
			require.NoError(t, srv.SetJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey, "real-mcp", DevUserID))

			csKey := JiraASASecretKey(asaID, JiraASASecretFieldClientSecret)
			mcpKey := JiraASASecretKey(asaID, JiraASASecretFieldMCPAPIKey)

			for _, tc := range []struct {
				secretType string
				target     string
			}{
				{secretType: store.SecretTypeEnvironment},
				{secretType: store.SecretTypeOnDemand},
				{secretType: store.SecretTypeFile, target: "/tmp/planted-secret"},
			} {
				require.NoError(t, s.UpdateSecret(ctx, &store.Secret{
					Key:            csKey,
					EncryptedValue: "planted-secret",
					SecretType:     tc.secretType,
					Target:         tc.target,
					Scope:          store.ScopeHub,
					ScopeID:        srv.hubID,
				}))
				require.NoError(t, s.UpdateSecret(ctx, &store.Secret{
					Key:            mcpKey,
					EncryptedValue: "planted-mcp",
					SecretType:     tc.secretType,
					Target:         tc.target,
					Scope:          store.ScopeHub,
					ScopeID:        srv.hubID,
				}))

				// HasJiraASASecret must treat non-internal rows as absent.
				assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldClientSecret), "type=%q", tc.secretType)
				assert.False(t, srv.HasJiraASASecret(ctx, asaID, JiraASASecretFieldMCPAPIKey), "type=%q", tc.secretType)

				// Loaders must fail closed with errJiraASASecretTypeMismatch (distinct from store.ErrNotFound).
				val, loadErr := srv.loadJiraASAClientSecret(ctx, asaID)
				assert.Empty(t, val)
				require.ErrorIs(t, loadErr, errJiraASASecretTypeMismatch, "type=%q", tc.secretType)
				assert.NotErrorIs(t, loadErr, store.ErrNotFound, "type=%q", tc.secretType)

				mcpVal, mcpErr := srv.loadJiraASAMCPKey(ctx, asaID, JiraASASecretFieldMCPAPIKey)
				assert.Empty(t, mcpVal)
				require.ErrorIs(t, mcpErr, errJiraASASecretTypeMismatch, "type=%q", tc.secretType)
				assert.NotErrorIs(t, mcpErr, store.ErrNotFound, "type=%q", tc.secretType)
			}
		})
	}
}
