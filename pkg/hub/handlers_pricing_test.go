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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func doPricingAdminRequest(t *testing.T, srv *Server, method, path string, user *store.User, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if user != nil {
		tok, _, err := srv.userTokenService.GenerateAccessToken(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func bindPricingTestSystemRole(t *testing.T, s store.Store, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func TestPricingAdminAPI_AuthzExperimentAndEndToEndFlow(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	admin := &store.User{ID: uuid.NewString(), Email: "pricing-admin@example.com", DisplayName: "Admin", Role: "admin", Status: "active"}
	member := &store.User{ID: uuid.NewString(), Email: "pricing-member@example.com", DisplayName: "Member", Role: "member", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, admin))
	require.NoError(t, s.CreateUser(ctx, member))
	bindPricingTestSystemRole(t, s, admin.ID, store.SystemRoleHubAdmin)
	bindPricingTestSystemRole(t, s, member.ID, store.SystemRoleHubMember)

	// 1. Experiment OFF (default) => admin gets 404 on every route.
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, false)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/admin/pricing/overrides"},
		{http.MethodGet, "/api/v1/admin/pricing/aliases"},
		{http.MethodGet, "/api/v1/admin/pricing/catalog"},
		{http.MethodPost, "/api/v1/admin/pricing/quote"},
		{http.MethodGet, "/api/v1/admin/pricing/export"},
		{http.MethodPost, "/api/v1/admin/pricing/import"},
	} {
		rec := doPricingAdminRequest(t, srv, tc.method, tc.path, admin, map[string]any{"model": "claude-sonnet-4-6"}, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s must 404 when experiment off", tc.method, tc.path)
	}

	// 2. Enable experiment => unauthenticated 401, non-admin member 403.
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	assert.Equal(t, http.StatusUnauthorized, doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/overrides", nil, nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/overrides", member, nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/overrides", member, map[string]any{}, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/aliases", member, nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/catalog", member, nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/quote", member, map[string]any{"model": "claude-sonnet-4-6"}, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/export", member, nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/import", member, map[string]any{"format": "scion.pricing-config", "version": 1}, map[string]string{"If-Match": `"rev-0"`}).Code)

	// 3. Admin end-to-end CRUD + quote + CAS through s.mux.
	createRec := doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/overrides", admin, map[string]any{
		"model_key":      "claude-sonnet-4-6",
		"provider":       "anthropic",
		"effective_from": "2026-12-01T00:00:00Z",
		"input_per_1m":   "2.25",
		"output_per_1m":  "11.25",
	}, nil)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	etag := createRec.Header().Get("ETag")
	require.NotEmpty(t, etag)
	var created store.PricingOverride
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// Provider on *Server sees the override immediately.
	res, rev, err := srv.PricingProvider().Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, int64(1), rev)

	// Quote via HTTP reflects the override.
	quoteRec := doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/quote", admin, map[string]any{
		"model":        "claude-sonnet-4-6",
		"at":           "2026-12-03T12:00:00Z",
		"input_tokens": 1_000_000,
	}, nil)
	require.Equal(t, http.StatusOK, quoteRec.Code, quoteRec.Body.String())
	var qResp hubpricing.QuoteResponse
	require.NoError(t, json.Unmarshal(quoteRec.Body.Bytes(), &qResp))
	assert.Equal(t, "override", qResp.CostSource)
	assert.Equal(t, "2.25", qResp.TotalCostUSD)

	// Delete without If-Match => 428; with ETag => 204.
	assert.Equal(t, http.StatusPreconditionRequired, doPricingAdminRequest(t, srv, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+created.ID, admin, nil, nil).Code)
	assert.Equal(t, http.StatusNoContent, doPricingAdminRequest(t, srv, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+created.ID, admin, nil, map[string]string{"If-Match": etag}).Code)

	// 4. Export + Import round-trip through s.mux.
	expRec := doPricingAdminRequest(t, srv, http.MethodGet, "/api/v1/admin/pricing/export", admin, nil, nil)
	require.Equal(t, http.StatusOK, expRec.Code, expRec.Body.String())
	expETag := expRec.Header().Get("ETag")
	require.NotEmpty(t, expETag)
	assert.Equal(t, "true", expRec.Header().Get(hubpricing.HeaderPricingConfigValid))

	impRec := doPricingAdminRequest(t, srv, http.MethodPost, "/api/v1/admin/pricing/import", admin, map[string]any{
		"format":    "scion.pricing-config",
		"version":   1,
		"overrides": []any{},
		"aliases": []any{
			map[string]any{"alias": "e2e-sonnet", "model_key": "claude-sonnet-4-6"},
		},
	}, map[string]string{"If-Match": expETag})
	require.Equal(t, http.StatusOK, impRec.Code, impRec.Body.String())
}
