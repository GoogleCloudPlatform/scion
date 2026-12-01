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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doSCIMAdminReq(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func doSCIMUserSessionReq(t *testing.T, srv *Server, s store.Store, userID, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	user, err := s.GetUser(context.Background(), userID)
	require.NoError(t, err)
	tok, _, err := srv.GetUserTokenService().GenerateAccessToken(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
	require.NoError(t, err)
	return doRequestWithToken(t, srv, tok, method, path, body)
}

func enableSCIMExperimentOnStore(t *testing.T, srv *Server, s store.Store) {
	t.Helper()
	raw, err := json.Marshal(map[string]map[string]bool{
		"overrides": {experiments.SCIMProvisioning: true},
	})
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(context.Background(), "experiments", json.RawMessage(raw), "test", -1, "managed")
	require.NoError(t, err)
	ops := NewOperationalSettings(s, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func attachSCIMCaptureSink(t *testing.T, srv *Server) *auditevent.CaptureSink {
	t.Helper()
	// Enable RequestLogMiddleware so auditOperationMiddleware derives a real
	// correlation_id per request, matching production Hub middleware wiring.
	srv.SetRequestLogger(slog.New(slog.DiscardHandler))
	sink := auditevent.NewCaptureSink()
	logger, ok := srv.auditLogger.(*LogAuditLogger)
	require.True(t, ok, "testServer should wire *LogAuditLogger")
	require.NotNil(t, logger.scimEnvelopes, "wireSCIMAuditEnvelopes must install authenticated SCIM envelope sink on server startup")
	require.NotNil(t, logger.scimUnauthenticatedEnvelopes, "wireSCIMAuditEnvelopes must install reserved-headroom unauthenticated SCIM sink on server startup")
	logger.setSCIMEnvelopeSink(sink)
	logger.setSCIMUnauthenticatedEnvelopeSink(sink)
	return sink
}

func TestSCIMAdminAPI_ExperimentOffReturns404(t *testing.T) {
	srv, _ := testServer(t)

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/scim/config", nil},
		{http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"enabled": true}},
		{http.MethodGet, "/api/v1/admin/scim/tokens", nil},
		{http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": "okta"}},
		{http.MethodPost, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001/revoke", nil},
		{http.MethodDelete, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001", nil},
	} {
		rec := doSCIMAdminReq(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should return 404 when hub.scim_provisioning is off", tc.method, tc.path)
	}
}

func TestSCIMAdminAPI_ConfigAndRBAC(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)
	sink := attachSCIMCaptureSink(t, srv)

	// 1. GET defaults.
	rec := doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/config", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var cfgResp SCIMConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfgResp))
	assert.False(t, cfgResp.Enabled)
	assert.Equal(t, "member", cfgResp.DefaultRole)
	assert.Equal(t, 10, cfgResp.MaxTokens)
	assert.Equal(t, 365, cfgResp.TokenMaxExpiryDays)
	assert.Equal(t, 120, cfgResp.RateLimitPerMinute)
	assert.Equal(t, "safe_delete", cfgResp.DeleteMode)

	// 2. PUT valid update + verify atomic MutationAuditRecord + auditevent.
	rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"enabled":               true,
		"default_role":          "viewer",
		"max_tokens":            5,
		"token_max_expiry_days": 180,
		"rate_limit_per_minute": 300,
		"delete_mode":           "deactivate",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfgResp))
	assert.True(t, cfgResp.Enabled)
	assert.Equal(t, "viewer", cfgResp.DefaultRole)
	assert.Equal(t, 5, cfgResp.MaxTokens)
	assert.Equal(t, 180, cfgResp.TokenMaxExpiryDays)
	assert.Equal(t, 300, cfgResp.RateLimitPerMinute)
	assert.Equal(t, "deactivate", cfgResp.DeleteMode)

	audits, _, err := s.ListMutationAudits(context.Background(), store.MutationAuditFilter{
		MutationType: scimAuditTypeConfigUpdate,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Equal(t, "scim", audits[0].TargetID)
	assert.NotEmpty(t, audits[0].ActorPrincipalID)
	assert.Equal(t, gcpIAMSurfaceKind, audits[0].ExecutorKind)
	assert.Equal(t, scimConfigAuditSurface, audits[0].ExecutorID)

	require.GreaterOrEqual(t, len(sink.Records()), 1)
	var evt map[string]any
	require.NoError(t, json.Unmarshal(sink.Records()[len(sink.Records())-1], &evt))
	assert.Equal(t, "scim", evt["family"])
	assert.Equal(t, "config_update", evt["action"])

	// 3. Invalid payloads rejected by /api/v1/admin/scim/config (the generic
	// server-config routes refuse the scim section outright:
	// TestSCIMServerConfig_GenericPathRefused).
	invalid := []map[string]any{
		{"default_role": "admin"},
		{"default_role": "Member"},
		{"max_tokens": 0},
		{"max_tokens": 51},
		{"token_max_expiry_days": 0},
		{"token_max_expiry_days": 366},
		{"rate_limit_per_minute": 0},
		{"rate_limit_per_minute": 10001},
		{"delete_mode": "hard_delete"},
		// Empty strings are explicitly rejected.
		{"default_role": ""},
		{"delete_mode": ""},
	}
	for _, bad := range invalid {
		rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", bad)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "PUT /api/v1/admin/scim/config must reject %v", bad)
	}

	// 4. A partial PUT keeps the unsent fields.
	rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"max_tokens": 7})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/config", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfgResp))
	assert.Equal(t, 7, cfgResp.MaxTokens)
	assert.Equal(t, "viewer", cfgResp.DefaultRole, "unsent default_role must be preserved")
	assert.True(t, cfgResp.Enabled, "unsent enabled must be preserved")
	assert.Equal(t, 180, cfgResp.TokenMaxExpiryDays, "unsent token_max_expiry_days must be preserved")
	assert.Equal(t, 300, cfgResp.RateLimitPerMinute, "unsent rate_limit_per_minute must be preserved")
	assert.Equal(t, "deactivate", cfgResp.DeleteMode, "unsent delete_mode must be preserved")
	stored, err := s.GetHubSetting(context.Background(), "scim")
	require.NoError(t, err)
	assert.JSONEq(t, `{"enabled":true,"default_role":"viewer","max_tokens":7,"token_max_expiry_days":180,"rate_limit_per_minute":300,"delete_mode":"deactivate"}`, string(stored.Value))

	// 5. Hub-admin (NOT super-admin) is denied 403 on ALL 6 routes.
	hubAdmin := hubConfigTokenUser(t, s, "scim-rbac-hubadmin", store.SystemRoleHubAdmin)
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/scim/config", nil},
		{http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"enabled": false}},
		{http.MethodGet, "/api/v1/admin/scim/tokens", nil},
		{http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": "nope"}},
		{http.MethodPost, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001/revoke", nil},
		{http.MethodDelete, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001", nil},
	} {
		rec = doSCIMUserSessionReq(t, srv, s, hubAdmin, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "hub-admin must be denied 403 on %s %s", tc.method, tc.path)
	}

	// 6. Super-admin hub-boundary UAT with hub_scim:read: allowed on GETs, session-only denied on mutations.
	super := hubConfigTokenUser(t, s, "scim-rbac-super", store.SystemRoleSuperAdmin)
	readKey := mintHubConfigToken(t, srv, super, hubBoundary(), "hub_scim:read")

	rec = doRequestWithToken(t, srv, readKey, http.MethodGet, "/api/v1/admin/scim/config", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, readKey, http.MethodGet, "/api/v1/admin/scim/tokens", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, readKey, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"enabled": false})
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "PUT /api/v1/admin/scim/config")

	rec = doRequestWithToken(t, srv, readKey, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": "via-uat"})
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "POST /api/v1/admin/scim/tokens")

	rec = doRequestWithToken(t, srv, readKey, http.MethodPost, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001/revoke", nil)
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "POST /api/v1/admin/scim/tokens/{id}/revoke")

	rec = doRequestWithToken(t, srv, readKey, http.MethodDelete, "/api/v1/admin/scim/tokens/00000000-0000-0000-0000-000000000001", nil)
	requireSessionOnlyRefusal(t, rec, authzop.ReasonCredentialManagement, "DELETE /api/v1/admin/scim/tokens/{id}")
}

func TestSCIMAdminAPI_TokenLifecycleAndIsolation(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)
	sink := attachSCIMCaptureSink(t, srv)

	fixedNow := time.Now().UTC().Truncate(time.Second)
	srv.scimNowFn = func() time.Time { return fixedNow }

	// Configure cap=2 and token_max_expiry_days=30.
	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"max_tokens":            2,
		"token_max_expiry_days": 30,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Expiry validation failures.
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name":            "too-long",
		"expires_in_days": 31,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name":       "past",
		"expires_at": fixedNow.Add(-time.Minute),
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name":            "both",
		"expires_in_days": 10,
		"expires_at":      fixedNow.Add(24 * time.Hour),
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Mint token #1 (default expiry clamped to token_max_expiry_days=30).
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name": "okta-primary",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var tok1 SCIMTokenCreateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tok1))
	assert.True(t, strings.HasPrefix(tok1.Token, store.SCIMTokenPrefix), "token must carry scion_scim_ prefix")
	assert.True(t, strings.HasPrefix(tok1.Prefix, store.SCIMTokenPrefix))
	assert.NotEqual(t, tok1.Token, tok1.Prefix)
	require.NotNil(t, tok1.ExpiresAt)
	assert.True(t, tok1.ExpiresAt.Equal(fixedNow.Add(30*24*time.Hour)))

	// Verify stored SHA-256 hash matches plaintext token.
	sum := sha256.Sum256([]byte(tok1.Token))
	wantHash := hex.EncodeToString(sum[:])
	stored, err := s.GetSCIMToken(context.Background(), tok1.ID)
	require.NoError(t, err)
	assert.Equal(t, wantHash, stored.KeyHash)

	// CRITICAL ISOLATION CHECK: presenting scion_scim_* bearer token to Hub API routes fails closed with 401.
	assert.Equal(t, tokenTypeSCIM, detectTokenType(tok1.Token))
	for _, path := range []string{"/api/v1/users", "/api/v1/admin/scim/config", "/api/v1/admin/scim/tokens"} {
		isoRec := doRequestWithToken(t, srv, tok1.Token, http.MethodGet, path, nil)
		assert.Equal(t, http.StatusUnauthorized, isoRec.Code, "scion_scim_ token must be rejected 401 on %s", path)
	}

	// Mint token #2 with explicit expires_in_days=14.
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name":            "okta-secondary",
		"expires_in_days": 14,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tok2 SCIMTokenCreateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tok2))

	// Token #3 exceeds MaxTokens=2 -> 409 Conflict.
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name": "over-cap",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// List tokens never returns raw token or key_hash.
	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), tok1.Token)
	assert.NotContains(t, rec.Body.String(), wantHash)
	var listResp struct {
		Items []SCIMTokenResponse `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Len(t, listResp.Items, 2)

	// Invalid include_revoked query param returns 400.
	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens?include_revoked=notabool", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Revoke token #1 -> 204, hidden from default list, visible with include_revoked=true.
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens/"+tok1.ID+"/revoke", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Len(t, listResp.Items, 1)

	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens?include_revoked=true", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Len(t, listResp.Items, 2)

	// Delete token #1 -> 204, subsequent delete -> 404.
	rec = doSCIMAdminReq(t, srv, http.MethodDelete, "/api/v1/admin/scim/tokens/"+tok1.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	rec = doSCIMAdminReq(t, srv, http.MethodDelete, "/api/v1/admin/scim/tokens/"+tok1.ID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Verify atomic MutationAuditRecords for create, revoke, delete include consistent executor metadata.
	for _, mt := range []string{scimAuditTypeTokenCreate, scimAuditTypeTokenRevoke, scimAuditTypeTokenDelete} {
		items, _, err := s.ListMutationAudits(context.Background(), store.MutationAuditFilter{MutationType: mt, Limit: 10})
		require.NoError(t, err)
		require.NotEmpty(t, items, "expected MutationAuditRecord for %s", mt)
		for _, rec := range items {
			assert.Equal(t, scimTokenAuditKind, rec.ExecutorKind, "expected ExecutorKind for %s", mt)
			assert.Equal(t, scimTokenAuditSurface, rec.ExecutorID, "expected ExecutorID for %s", mt)
		}
	}

	// Verify structured auditevent records for create, revoke, delete were emitted
	// without leaking raw tokens, hashes, token names, or actor emails.
	actions := map[string]bool{}
	for _, raw := range sink.Records() {
		rawStr := string(raw)
		assert.NotContains(t, rawStr, tok1.Token)
		assert.NotContains(t, rawStr, wantHash)
		assert.NotContains(t, rawStr, "okta-primary")
		assert.NotContains(t, rawStr, "dev@localhost")
		var evt map[string]any
		require.NoError(t, json.Unmarshal(raw, &evt))
		if evt["family"] == "scim" {
			actions[evt["action"].(string)] = true
		}
	}
	assert.True(t, actions["token_create"])
	assert.True(t, actions["token_revoke"])
	assert.True(t, actions["token_delete"])
}

// scimRacingSettingsStore makes another replica save the scim section right
// after this replica's next write of it, and this replica cache that newer
// revision before the write returns.
type scimRacingSettingsStore struct {
	store.HubSettingStore
	ops   *OperationalSettings
	other json.RawMessage
}

func (r *scimRacingSettingsStore) UpsertHubSetting(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
	row, err := r.HubSettingStore.UpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, origin)
	if err != nil || section != opsettings.SCIMSectionName || r.other == nil {
		return row, err
	}
	other := r.other
	r.other = nil
	if _, err := r.HubSettingStore.UpsertHubSetting(ctx, section, other, "other-replica", row.Revision, "managed"); err != nil {
		return nil, err
	}
	if _, err := r.ops.Refresh(ctx); err != nil {
		return nil, err
	}
	return row, nil
}

// scimEnvelopeResourceIDs returns the resource ID of every scim family event
// with the given action, in emission order.
func scimEnvelopeResourceIDs(t *testing.T, sink *auditevent.CaptureSink, action string) []string {
	t.Helper()
	var ids []string
	for _, raw := range sink.Records() {
		var evt struct {
			Family   string `json:"family"`
			Action   string `json:"action"`
			Resource *struct {
				ID string `json:"id"`
			} `json:"resource"`
		}
		require.NoError(t, json.Unmarshal(raw, &evt))
		if evt.Family == "scim" && evt.Action == action {
			id := ""
			if evt.Resource != nil {
				id = evt.Resource.ID
			}
			ids = append(ids, id)
		}
	}
	return ids
}

// The generic server-config routes never read or write the scim section: a
// hub-admin or super-admin session sending it (PUT or PATCH, a null, a
// case-folded or dotted key) is refused and the stored section is unchanged,
// the section reset is refused, and GET shows no scim data, neither from the
// stored section nor from settings.yaml.
func TestSCIMServerConfig_GenericPathRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".scion", "settings.yaml"),
		[]byte("schema_version: \"1\"\nserver:\n  scim:\n    enabled: true\n    max_tokens: 9\n"), 0o600))
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)
	ctx := context.Background()

	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"enabled": true, "default_role": "viewer", "max_tokens": 7,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)

	hubAdmin := hubConfigTokenUser(t, s, "scim-cfg-hubadmin", store.SystemRoleHubAdmin)
	requireRefused := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", what, rec.Body.String())
		code, _ := errorBody(t, rec)
		assert.Equal(t, "validation_failed", code, what)
		assert.Contains(t, rec.Body.String(), "PUT /api/v1/admin/scim/config", what)
	}
	for _, body := range []string{
		`{"server":{"scim":{"max_tokens":50,"default_role":"member"}}}`,
		`{"server":{"scim":null}}`,
		`{"Server":{"SCIM":{"enabled":false}}}`,
		`{"server.scim.enabled":false}`,
		`{"default_max_turns":7,"server":{"scim":{"enabled":false}}}`,
	} {
		for _, method := range []string{http.MethodPut, http.MethodPatch} {
			requireRefused(doSCIMUserSessionReq(t, srv, s, hubAdmin, method, "/api/v1/admin/server-config", json.RawMessage(body)),
				"hub-admin "+method+" "+body)
		}
		// The dedicated endpoint is the only write path, for a
		// super-admin too.
		requireRefused(doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/server-config", json.RawMessage(body)),
			"super-admin PUT "+body)
	}
	requireRefused(doSCIMUserSessionReq(t, srv, s, hubAdmin, http.MethodDelete, "/api/v1/admin/server-config/sections/scim", nil),
		"hub-admin section reset")
	requireRefused(doSCIMAdminReq(t, srv, http.MethodDelete, "/api/v1/admin/server-config/sections/scim", nil),
		"super-admin section reset")

	after, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.Equal(t, stored.Revision, after.Revision, "a refused write must not touch the scim section")
	assert.JSONEq(t, string(stored.Value), string(after.Value))
	if row, err := s.GetHubSetting(ctx, "agent_defaults"); err == nil {
		assert.NotContains(t, string(row.Value), `"default_max_turns":7`, "a refused body writes none of its other keys")
	} else {
		assert.ErrorIs(t, err, store.ErrNotFound)
	}

	for who, rec := range map[string]*httptest.ResponseRecorder{
		"hub-admin":   doSCIMUserSessionReq(t, srv, s, hubAdmin, http.MethodGet, "/api/v1/admin/server-config", nil),
		"super-admin": doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/server-config", nil),
	} {
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", who, rec.Body.String())
		var resp struct {
			Server map[string]json.RawMessage `json:"server"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.NotContains(t, resp.Server, "scim", "%s: GET server-config must not show server.scim", who)
	}
}

// Without operational settings (file mode) the server-config PUT refuses the
// scim section without touching settings.yaml, and GET shows none of it.
func TestSCIMServerConfig_FileModeRefusedAndHidden(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0o700))
	settingsPath := filepath.Join(home, ".scion", "settings.yaml")
	const settings = "schema_version: \"1\"\nserver:\n  scim:\n    enabled: true\n    max_tokens: 7\n"
	require.NoError(t, os.WriteFile(settingsPath, []byte(settings), 0o600))
	srv, _ := testServer(t)
	require.Nil(t, srv.GetOperationalSettings(), "file mode")

	for _, body := range []string{`{"server":{"scim":{"max_tokens":3}}}`, `{"server":{"scim":null}}`} {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", body, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "PUT /api/v1/admin/scim/config")
	}
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Equal(t, settings, string(data), "settings.yaml must be unchanged")

	rr := httptest.NewRecorder()
	srv.handleGetServerConfig(rr)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp struct {
		Server map[string]json.RawMessage `json:"server"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.NotContains(t, resp.Server, "scim", "GET server-config must not show server.scim")
}

// PUT /api/v1/admin/scim/config decodes strictly (a misspelled key is a 400
// that writes nothing), compare-and-sets the revision it read (a write
// another replica made since, including a first-write create race, is a 409
// recorded as not applied, and the other write stands), and records a change
// before writing it, refusing a save that cannot be audited.
func TestSCIMAdminAPI_ConfigStrictCASAndAuditFirst(t *testing.T) {
	srv, s, _, auditFault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnCreateMutationAudit: func(ctx context.Context, rec *store.MutationAuditRecord) error {
				if rec.MutationType == scimAuditTypeConfigUpdate {
					return errors.New("audit store unavailable")
				}
				return inner.CreateMutationAudit(ctx, rec)
			},
		}
	})
	enableSCIMExperimentOnStore(t, srv, s)
	ctx := context.Background()
	ops := srv.GetOperationalSettings()
	audits := func(mutation string) []*store.MutationAuditRecord {
		t.Helper()
		recs, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutation, Limit: 10})
		require.NoError(t, err)
		return recs
	}
	putConfig := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		return doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", body)
	}
	hasRecord := func(recs []*store.MutationAuditRecord, before, after string) bool {
		for _, r := range recs {
			if strings.Contains(r.BeforeSummary, before) && strings.Contains(r.AfterSummary, after) {
				return true
			}
		}
		return false
	}

	// Strict decode.
	rec := putConfig(map[string]any{"maxTokens": 5})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	_, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.ErrorIs(t, err, store.ErrNotFound, "a refused body writes nothing")
	assert.Empty(t, audits(scimAuditTypeConfigUpdate))

	// First-write create race: another replica created the row after this
	// replica's cache last saw the section absent.
	_, err = s.UpsertHubSetting(ctx, opsettings.SCIMSectionName, json.RawMessage(`{"max_tokens":2}`), "other-replica", 0, "managed")
	require.NoError(t, err)
	rec = putConfig(map[string]any{"max_tokens": 5})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _ := errorBody(t, rec)
	assert.Equal(t, "revision_conflict", code)
	row, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.JSONEq(t, `{"max_tokens":2}`, string(row.Value), "the other replica's row stands")
	require.Len(t, audits(scimAuditTypeConfigNotApplied), 1)

	// Once this replica has read the row, a save goes through.
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	rec = putConfig(map[string]any{"max_tokens": 5})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	row, err = s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.True(t, hasRecord(audits(scimAuditTypeConfigUpdate), `"max_tokens":2`, `"max_tokens":5`),
		"before is the stored document the save was made against")

	// Stale revision: another replica updated the row since.
	other, err := s.UpsertHubSetting(ctx, opsettings.SCIMSectionName, json.RawMessage(`{"max_tokens":3}`), "other-replica", row.Revision, "managed")
	require.NoError(t, err)
	rec = putConfig(map[string]any{"max_tokens": 9})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	after, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.Equal(t, other.Revision, after.Revision)
	assert.JSONEq(t, `{"max_tokens":3}`, string(after.Value), "the stale save must not overwrite the other write")
	notApplied := audits(scimAuditTypeConfigNotApplied)
	require.Len(t, notApplied, 2)
	assert.True(t, hasRecord(notApplied, `"max_tokens":5`, `"max_tokens":9`), "the refused save is recorded as not applied")
	for _, r := range notApplied {
		assert.Equal(t, opsettings.SCIMSectionName, r.TargetID)
	}

	// A save whose audit record cannot be written is refused and writes
	// nothing.
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	auditFault.Arm()
	rec = putConfig(map[string]any{"max_tokens": 4})
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	unaudited, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.Equal(t, after.Revision, unaudited.Revision, "an unaudited save must not be written")
}

// An unvalidated bootstrap (settings.yaml) or snapshot value never reaches
// the effective SCIM configuration: admin and unknown values resolve to the
// defaults and numbers are clamped to their bounds, both in GET and in the
// before state a PUT records and builds on.
func TestSCIMAdminAPI_EffectiveConfigFailSafe(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	raw, err := json.Marshal(map[string]map[string]bool{"overrides": {experiments.SCIMProvisioning: true}})
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, "experiments", json.RawMessage(raw), "test", -1, "managed")
	require.NoError(t, err)
	bootK := koanf.New(".")
	require.NoError(t, bootK.Load(confmap.Provider(map[string]any{
		"server.scim.enabled":               true,
		"server.scim.default_role":          "admin",
		"server.scim.max_tokens":            500,
		"server.scim.token_max_expiry_days": -1,
		"server.scim.rate_limit_per_minute": 99999,
		"server.scim.delete_mode":           "purge",
	}, "."), nil))
	ops := NewOperationalSettings(s, bootK, emptyKoanf())
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	ApplySnapshot(srv, ops.Snapshot())

	rec := doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/config", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got SCIMConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, SCIMConfigResponse{
		Enabled: true, DefaultRole: "member", MaxTokens: 50, TokenMaxExpiryDays: 1, RateLimitPerMinute: 10000, DeleteMode: "safe_delete",
	}, got)

	rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"enabled": false})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.JSONEq(t, `{"enabled":false,"default_role":"member","max_tokens":50,"token_max_expiry_days":1,"rate_limit_per_minute":10000,"delete_mode":"safe_delete"}`,
		string(stored.Value), "the save builds on the fail-safe values: admin is never stored")
	recs, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: scimAuditTypeConfigUpdate, Limit: 10})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Contains(t, recs[0].BeforeSummary, `"default_role":"member"`)
	assert.NotContains(t, recs[0].BeforeSummary, "admin")

	t.Run("explicit_zero_bootstrap_consistent_between_get_and_put", func(t *testing.T) {
		zSrv, zStore := testServer(t)
		_, err := zStore.UpsertHubSetting(ctx, "experiments", json.RawMessage(raw), "test", -1, "managed")
		require.NoError(t, err)
		zeroBootK := koanf.New(".")
		require.NoError(t, zeroBootK.Load(confmap.Provider(map[string]any{
			"server.scim.enabled":               false,
			"server.scim.max_tokens":            0,
			"server.scim.token_max_expiry_days": 0,
			"server.scim.rate_limit_per_minute": 0,
		}, "."), nil))
		zOps := NewOperationalSettings(zStore, zeroBootK, emptyKoanf())
		_, err = zOps.Refresh(ctx)
		require.NoError(t, err)
		zSrv.SetOperationalSettings(zOps)
		ApplySnapshot(zSrv, zOps.Snapshot())

		wantBefore := SCIMConfigResponse{
			Enabled:            false,
			DefaultRole:        "member",
			MaxTokens:          1,
			TokenMaxExpiryDays: 1,
			RateLimitPerMinute: 1,
			DeleteMode:         "safe_delete",
		}
		getRec := doSCIMAdminReq(t, zSrv, http.MethodGet, "/api/v1/admin/scim/config", nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var gotBefore SCIMConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &gotBefore))
		assert.Equal(t, wantBefore, gotBefore, "GET must clamp explicit 0 bootstrap values identically to scimStoredConfig")

		putRec := doSCIMAdminReq(t, zSrv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"enabled": true})
		require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
		var gotAfter SCIMConfigResponse
		require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &gotAfter))
		wantAfter := wantBefore
		wantAfter.Enabled = true
		assert.Equal(t, wantAfter, gotAfter, "partial PUT must preserve clamped explicit-0 bootstrap values")

		zStored, err := zStore.GetHubSetting(ctx, opsettings.SCIMSectionName)
		require.NoError(t, err)
		assert.JSONEq(t, `{"enabled":true,"default_role":"member","max_tokens":1,"token_max_expiry_days":1,"rate_limit_per_minute":1,"delete_mode":"safe_delete"}`,
			string(zStored.Value))

		zAudits, _, err := zStore.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: scimAuditTypeConfigUpdate, Limit: 10})
		require.NoError(t, err)
		require.Len(t, zAudits, 1)
		assert.JSONEq(t, `{"enabled":false,"default_role":"member","max_tokens":1,"token_max_expiry_days":1,"rate_limit_per_minute":1,"delete_mode":"safe_delete"}`,
			zAudits[0].BeforeSummary)
	})
}

// POST /api/v1/admin/scim/tokens decodes strictly, and a token name that
// resembles credential material or carries a control or format character is
// refused without being echoed back; nothing is minted.
func TestSCIMAdminAPI_TokenCreateStrictAndNameRules(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)
	ctx := context.Background()

	rec := doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": "okta", "expiresInDays": 5})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	for name, bad := range map[string]string{
		"scim token":   "scion_scim_abcdef",
		"bearer":       "Bearer abc123",
		"zero width":   "okta\u200bprod",
		"bidi control": "okta\u202eprod",
	} {
		rec := doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": bad})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), bad, "%s: the rejected name must not be echoed", name)
	}
	tokens, err := s.ListSCIMTokens(ctx, true, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, tokens.Items, "no refused request mints a token")
}

func TestValidateSCIMTokenName(t *testing.T) {
	got, err := validateSCIMTokenName("  okta production  ")
	require.NoError(t, err)
	assert.Equal(t, "okta production", got)
	for _, bad := range []string{"", "   ", "scion_scim_abc", "SCION_SCIM_ABC", "scion_pat_abc", "Bearer abc", "a\u200bb", "a\u202eb", "a\x00b", "a\u2028b", strings.Repeat("n", scimTokenMaxNameBytes+1)} {
		_, err := validateSCIMTokenName(bad)
		assert.Error(t, err, "%q must be refused", bad)
	}
}

// Revoking an already-revoked token answers 204 without touching the row or
// writing a second audit record or event, and revoke and delete record the
// stored, canonical token ID when the path names it in another form.
func TestSCIMAdminAPI_RevokeIdempotentCanonicalID(t *testing.T) {
	var staleRead atomic.Bool
	srv, s, _, revokeFault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
				return inner.WithTx(ctx, func(tx store.Store) error {
					if !staleRead.Load() {
						return fn(tx)
					}
					return fn(&hubstorefakes.HookStore{
						Store: tx,
						OnGetSCIMToken: func(ctx context.Context, id string) (*store.SCIMToken, error) {
							tok, err := tx.GetSCIMToken(ctx, id)
							if err != nil {
								return nil, err
							}
							stale := *tok
							stale.Revoked, stale.RevokedAt, stale.RevokedBy = false, nil, ""
							return &stale, nil
						},
					})
				})
			},
		}
	})
	enableSCIMExperimentOnStore(t, srv, s)
	sink := attachSCIMCaptureSink(t, srv)
	ctx := context.Background()

	rec := doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"name": "okta"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tok SCIMTokenCreateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tok))
	upper := strings.ToUpper(tok.ID)
	require.NotEqual(t, tok.ID, upper)

	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens/"+upper+"/revoke", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	revoked, err := s.GetSCIMToken(ctx, tok.ID)
	require.NoError(t, err)
	require.True(t, revoked.Revoked)
	require.NotNil(t, revoked.RevokedAt)

	srv.scimNowFn = func() time.Time { return revoked.RevokedAt.Add(time.Hour) }
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens/"+tok.ID+"/revoke", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	// A revocation that read the token before a concurrent one committed
	// loses the conditional revoke and is a no-op too.
	staleRead.Store(true)
	revokeFault.Arm()
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens/"+tok.ID+"/revoke", nil)
	staleRead.Store(false)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	again, err := s.GetSCIMToken(ctx, tok.ID)
	require.NoError(t, err)
	require.NotNil(t, again.RevokedAt)
	assert.True(t, again.RevokedAt.Equal(*revoked.RevokedAt), "a second revoke must not touch the row")
	assert.Equal(t, revoked.RevokedBy, again.RevokedBy)

	revokes, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: scimAuditTypeTokenRevoke, Limit: 10})
	require.NoError(t, err)
	require.Len(t, revokes, 1, "a repeated or losing revoke writes no audit record")
	assert.Equal(t, tok.ID, revokes[0].TargetID)
	assert.Equal(t, []string{tok.ID}, scimEnvelopeResourceIDs(t, sink, "token_revoke"), "one event, with the canonical ID")

	rec = doSCIMAdminReq(t, srv, http.MethodDelete, "/api/v1/admin/scim/tokens/"+upper, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	deletes, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: scimAuditTypeTokenDelete, Limit: 10})
	require.NoError(t, err)
	require.Len(t, deletes, 1)
	assert.Equal(t, tok.ID, deletes[0].TargetID)
	assert.Equal(t, []string{tok.ID}, scimEnvelopeResourceIDs(t, sink, "token_delete"))
}

// A PUT that changes nothing writes nothing: the section revision does not
// move, and no audit record or scim/config_update event is written; the
// current config is answered.
func TestSCIMAdminAPI_ConfigNoOpSaveWritesNothing(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)
	sink := attachSCIMCaptureSink(t, srv)
	ctx := context.Background()
	body := map[string]any{"enabled": true, "max_tokens": 6}

	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first := rec.Body.String()
	row, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)

	rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, first, rec.Body.String(), "a no-op save answers the current config")
	after, err := s.GetHubSetting(ctx, opsettings.SCIMSectionName)
	require.NoError(t, err)
	assert.Equal(t, row.Revision, after.Revision, "a no-op save must not write the section")
	recs, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: scimAuditTypeConfigUpdate, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, recs, 1, "a no-op save writes no audit record")
	assert.Len(t, scimEnvelopeResourceIDs(t, sink, "config_update"), 1, "a no-op save emits no event")
}

// A save whose revision is no longer the section's latest cached one when it
// returns leaves the running config to the newer snapshot instead of
// overwriting it with its own, older values.
func TestSCIMAdminAPI_ConfigSaveKeepsNewerRevision(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	raw, err := json.Marshal(map[string]map[string]bool{"overrides": {experiments.SCIMProvisioning: true}})
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, "experiments", json.RawMessage(raw), "test", -1, "managed")
	require.NoError(t, err)
	racing := &scimRacingSettingsStore{HubSettingStore: s}
	ops := NewOperationalSettings(racing, emptyKoanf(), emptyKoanf())
	racing.ops = ops
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	runningMaxTokens := func() int {
		t.Helper()
		rec := doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/config", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var cfg SCIMConfigResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfg))
		return cfg.MaxTokens
	}

	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"max_tokens": 5})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 5, runningMaxTokens(), "a save that is still the latest revision is applied at once")
	olderSnap := ops.Snapshot()

	// Another replica saves max_tokens 3 right after this save writes 9.
	// PUT applies via ApplySnapshot(s, ops.Snapshot()), so the newer revision
	// (3) is applied immediately, returned in the response, and never
	// overwritten by 9 or by a stale snapshot applied later.
	racing.other = json.RawMessage(`{"max_tokens":3}`)
	rec = doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"max_tokens": 9})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var putResp SCIMConfigResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
	assert.Equal(t, 3, putResp.MaxTokens, "PUT response must reflect the effective running config (newer revision 3)")
	assert.Equal(t, 3, runningMaxTokens(), "the newer revision must be applied and never clobbered with 9")

	// Applying an older snapshot afterward must be skipped by s.settingsApply.
	res := ApplySnapshot(srv, olderSnap)
	assert.Equal(t, true, res["skipped_stale"])
	assert.Equal(t, 3, runningMaxTokens(), "stale snapshot must not regress the newer revision")
}

// Minting tokens up to max_tokens blocks additional creation until the server
// clock advances past token expiry, proving handleCreateSCIMToken and
// CountActiveSCIMTokens share the same clock source (s.scimNow()).
func TestSCIMAdminAPI_TokenCapRecoveryAfterExpiry(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	srv.scimNowFn = func() time.Time { return now }

	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"max_tokens":            2,
		"token_max_expiry_days": 30,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	for _, name := range []string{"short-lived-1", "short-lived-2"} {
		rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
			"name":            name,
			"expires_in_days": 1,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	}

	// At cap -> 409 Conflict.
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name": "blocked-at-cap",
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Advance server clock past the 1-day expiry -> cap recovers deterministically.
	now = now.Add(24*time.Hour + time.Second)
	rec = doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name":            "minted-after-expiry",
		"expires_in_days": 7,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// GET /api/v1/admin/scim/tokens validates limit and cursor parameters and
// paginates newest-first with totalCount and nextCursor metadata.
func TestSCIMAdminAPI_ListTokensPaginationAndValidation(t *testing.T) {
	srv, s := testServer(t)
	enableSCIMExperimentOnStore(t, srv, s)

	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	srv.scimNowFn = func() time.Time { return now }

	createdIDs := make([]string, 3)
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		rec := doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
			"name": "page-token-" + string(rune('a'+i)),
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created SCIMTokenCreateResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		createdIDs[i] = created.ID
	}

	// Invalid limit and cursor parameters return 400.
	for _, query := range []string{
		"limit=0",
		"limit=-5",
		"limit=501",
		"limit=notanint",
		"cursor=not-a-uuid",
		"cursor=00000000-0000-0000-0000-000000000099",
	} {
		rec := doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens?"+query, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "GET /api/v1/admin/scim/tokens?%s must return 400", query)
	}

	// Page 1: limit=2 returns the 2 newest tokens plus nextCursor and totalCount=3.
	rec := doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens?limit=2", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page1 SCIMTokenListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page1))
	assert.Equal(t, 3, page1.TotalCount)
	require.Len(t, page1.Items, 2)
	assert.Equal(t, createdIDs[2], page1.Items[0].ID)
	assert.Equal(t, createdIDs[1], page1.Items[1].ID)
	require.NotEmpty(t, page1.NextCursor)

	// Page 2: resume from nextCursor returns the oldest token and empty nextCursor.
	rec = doSCIMAdminReq(t, srv, http.MethodGet, "/api/v1/admin/scim/tokens?limit=2&cursor="+page1.NextCursor, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page2 SCIMTokenListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page2))
	assert.Equal(t, 3, page2.TotalCount)
	require.Len(t, page2.Items, 1)
	assert.Equal(t, createdIDs[0], page2.Items[0].ID)
	assert.Empty(t, page2.NextCursor)
}
