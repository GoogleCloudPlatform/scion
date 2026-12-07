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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scimTestFixture struct {
	srv      *Server
	s        store.Store
	sink     *auditevent.CaptureSink
	token    string
	tokenID  string
	now      *atomic.Int64
	events   *ChannelEventPublisher
	superIDs []string
}

func newSCIMTestFixture(t *testing.T, mutCfg func(*ServerConfig)) *scimTestFixture {
	t.Helper()
	rawStore, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	return newSCIMTestFixtureWithStore(t, rawStore, mutCfg)
}

func newSCIMTestFixtureWithStore(t *testing.T, s store.Store, mutCfg func(*ServerConfig)) *scimTestFixture {
	t.Helper()
	_ = s.DeleteHubSetting(context.Background(), "migration_delegation_edge_backfill_v1")

	cfg := testServerConfig()
	cfg.HubEndpoint = "https://hub.example.com"
	cfg.HubEndpoints = &HubEndpoints{
		Operator: "https://hub.example.com",
		Public:   "https://hub.example.com",
	}
	cfg.AdminEmails = []string{"bootstrap-admin@example.com"}
	cfg.PlatformAuthSA = "platform-sa@example.iam.gserviceaccount.com"
	cfg.AuthMode = "proxy"
	cfg.ProxyDriverPrincipals = []string{"driver-sa@example.iam.gserviceaccount.com"}
	cfg.SCIMConfig = SCIMServerConfig{
		Enabled:            true,
		MaxTokens:          10,
		TokenMaxExpiryDays: 365,
		RateLimitPerMinute: 120,
		DeleteMode:         opsettings.SCIMDeleteModeSafeDelete,
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}

	srv, st := testServerWithStoreConfig(t, s, cfg)
	nowAtom := &atomic.Int64{}
	nowAtom.Store(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	srv.scimNowFn = func() time.Time { return time.Unix(0, nowAtom.Load()).UTC() }

	ev := NewChannelEventPublisher()
	t.Cleanup(func() { ev.Close() })
	srv.SetEventPublisher(ev)

	// Persist configured access lists (admin_emails, authorized_domains) in
	// hub_settings before OperationalSettings initializes/refreshes, since
	// ApplySnapshot on DB tier is strictly DB-authoritative.
	if len(cfg.AdminEmails) > 0 || len(cfg.AuthorizedDomains) > 0 {
		accessDoc, err := json.Marshal(opsettings.AccessSettings{
			AdminEmails:       cfg.AdminEmails,
			AuthorizedDomains: cfg.AuthorizedDomains,
		})
		require.NoError(t, err)
		_, err = st.UpsertHubSetting(context.Background(), "access", accessDoc, "seed", -1, "seeded")
		require.NoError(t, err)
	}
	enableSCIMExperimentOnStore(t, srv, st)
	sink := attachSCIMCaptureSink(t, srv)
	// Also persist scim enabled=true in DB settings so OperationalSettings snapshot stays enabled.
	putBody := map[string]any{
		"enabled":               cfg.SCIMConfig.Enabled,
		"rate_limit_per_minute": cfg.SCIMConfig.RateLimitPerMinute,
	}
	if cfg.SCIMConfig.DeleteMode != "" {
		putBody["delete_mode"] = cfg.SCIMConfig.DeleteMode
	}
	rec := doSCIMAdminReq(t, srv, http.MethodPut, "/api/v1/admin/scim/config", putBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Mint one active SCIM bearer token through the admin API.
	tokRec := doSCIMAdminReq(t, srv, http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{
		"name": "primary-idp",
	})
	require.Equal(t, http.StatusCreated, tokRec.Code, tokRec.Body.String())
	var created SCIMTokenCreateResponse
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &created))
	require.True(t, strings.HasPrefix(created.Token, store.SCIMTokenPrefix))

	return &scimTestFixture{
		srv:     srv,
		s:       st,
		sink:    sink,
		token:   created.Token,
		tokenID: created.ID,
		now:     nowAtom,
		events:  ev,
	}
}

func (f *scimTestFixture) advanceTime(d time.Duration) {
	f.now.Add(int64(d))
}

func doSCIMReq(t *testing.T, h http.Handler, token, method, path string, body any, extraHeaders map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		case []byte:
			buf.Write(v)
		default:
			require.NoError(t, json.NewEncoder(&buf).Encode(v))
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "198.51.100.10:4242"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/scim+json; charset=utf-8")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertSCIMContentType(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, scim.ContentType, rec.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
}

func decodeSCIMError(t *testing.T, rec *httptest.ResponseRecorder) scim.ErrorResponse {
	t.Helper()
	assertSCIMContentType(t, rec)
	var errResp scim.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), "body=%s", rec.Body.String())
	assert.Equal(t, []string{scim.SchemaError}, errResp.Schemas)
	return errResp
}

func createSuperAdminUser(t *testing.T, s store.Store, email string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          uuid.NewString(),
		Email:       email,
		DisplayName: "Admin " + email,
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, u))
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	require.NotNil(t, rd)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)
	return u
}

type capturedSCIMEnvelope struct {
	Family  string `json:"family"`
	Action  string `json:"action"`
	Payload struct {
		FailureCode auditevent.SCIMFailureCode `json:"failure_code"`
		Operation   string                     `json:"operation"`
		DeleteMode  auditevent.SCIMDeleteMode  `json:"delete_mode"`
	} `json:"payload"`
}

func capturedSCIMEvents(t *testing.T, sink *auditevent.CaptureSink) []capturedSCIMEnvelope {
	t.Helper()
	var out []capturedSCIMEnvelope
	for _, raw := range sink.Records() {
		var env capturedSCIMEnvelope
		require.NoError(t, json.Unmarshal(raw, &env))
		if env.Family == auditevent.SCIMFamily {
			out = append(out, env)
		}
	}
	return out
}

func createTestSCIMUAT(t *testing.T, s store.Store, userID string) string {
	t.Helper()
	key := store.UATPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	hash := sha256.Sum256([]byte(key))
	require.NoError(t, s.CreateUserAccessToken(context.Background(), &store.UserAccessToken{
		ID:           uuid.NewString(),
		UserID:       userID,
		Name:         "scim-test-pat",
		Prefix:       key[:len(store.UATPrefix)+UATPrefixLength],
		KeyHash:      hex.EncodeToString(hash[:]),
		BoundaryKind: string(BoundaryKindHub),
		Scopes:       []string{"user:read"},
		Created:      time.Now().UTC(),
	}))
	return key
}

func TestSCIMEndpoints_DiscoveryAndAuth(t *testing.T) {
	t.Run("flag off returns RFC 7644 404 (including with workload delegation header)", func(t *testing.T) {
		srv, _ := testServer(t)
		rec := doSCIMReq(t, srv.Handler(), testDevToken, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		errResp := decodeSCIMError(t, rec)
		assert.Equal(t, "404", errResp.Status)

		// ADV-06: X-Scion-Issuer-Delegation must NEVER bypass SCIM 404 gating.
		recDel := doSCIMReq(t, srv.Handler(), "", http.MethodGet, "/scim/v2/Users", nil, map[string]string{
			testIssuerDelegationHeader: "delegation-probe",
		})
		assert.Equal(t, http.StatusNotFound, recDel.Code, recDel.Body.String())
		errDel := decodeSCIMError(t, recDel)
		assert.Equal(t, "404", errDel.Status)
	})

	t.Run("config disabled returns RFC 7644 404 and rate-limits disabled audit emissions", func(t *testing.T) {
		f := newSCIMTestFixture(t, func(cfg *ServerConfig) {
			cfg.SCIMConfig.Enabled = false
		})
		// ADV-10: flood more than scimAuthFailureBurst requests from one IP while
		// SCIMConfig.Enabled=false; every request returns RFC 7644 404, while
		// SCIMFailureDisabled audit emissions are strictly capped by the per-IP limiter.
		for i := 0; i < scimAuthFailureBurst+5; i++ {
			rec := doSCIMReq(t, f.srv.Handler(), f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			decodeSCIMError(t, rec)
		}

		disabledAuditCount := 0
		for _, env := range capturedSCIMEvents(t, f.sink) {
			if env.Action == string(auditevent.SCIMActionAuthFailure) && env.Payload.FailureCode == auditevent.SCIMFailureDisabled {
				disabledAuditCount++
			}
		}
		assert.Equal(t, scimAuthFailureBurst, disabledAuditCount, "SCIMFailureDisabled audit emissions must be rate-limited per IP")
	})

	t.Run("discovery endpoints, PublicURL meta.location, and strict auth isolation", func(t *testing.T) {
		f := newSCIMTestFixture(t, nil)
		h := f.srv.Handler()
		ctx := context.Background()

		// Spoofed Host / X-Forwarded-Host must NEVER poison meta.location.
		rec := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, map[string]string{
			"Host":             "evil.attacker.invalid",
			"X-Forwarded-Host": "evil.attacker.invalid",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertSCIMContentType(t, rec)
		var spc scim.ServiceProviderConfig
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &spc))
		assert.True(t, spc.Patch.Supported)
		assert.False(t, spc.Bulk.Supported)
		assert.False(t, spc.ETag.Supported)
		assert.True(t, spc.Filter.Supported)
		assert.Equal(t, 200, spc.Filter.MaxResults)
		assert.False(t, spc.ChangePassword.Supported)
		assert.False(t, spc.Sort.Supported)
		require.NotEmpty(t, spc.AuthenticationSchemes)
		assert.Equal(t, "oauthbearertoken", spc.AuthenticationSchemes[0].Type)
		require.NotNil(t, spc.Meta)
		assert.Equal(t, "https://hub.example.com/scim/v2/ServiceProviderConfig", spc.Meta.Location)

		// ResourceTypes list & by ID.
		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ResourceTypes", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var rtList scim.ListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rtList))
		assert.Equal(t, 2, rtList.TotalResults)

		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ResourceTypes/User", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var rt scim.ResourceType
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rt))
		assert.Equal(t, "https://hub.example.com/scim/v2/ResourceTypes/User", rt.Meta.Location)

		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ResourceTypes/Unknown", nil, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		decodeSCIMError(t, rec)

		// Schemas list & by URN.
		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Schemas", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var sList scim.ListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sList))
		assert.Equal(t, 2, sList.TotalResults)

		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Schemas/"+scim.SchemaCoreUser, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var schemaDef scim.SchemaDefinition
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &schemaDef))
		assert.Equal(t, scim.SchemaCoreUser, schemaDef.ID)

		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Schemas/urn:unknown", nil, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		decodeSCIMError(t, rec)

		// Strict credential isolation: ALL non-SCIM creds rejected with RFC 7644 401.
		userJWT, _, err := f.srv.GetUserTokenService().GenerateAccessToken(DevUserID, "dev@localhost", "Dev", "admin", ClientTypeWeb)
		require.NoError(t, err)
		agentTok, err := f.srv.GenerateAgentToken("agent-1", "proj-1", nil, AgentRoleFull, nil)
		require.NoError(t, err)
		patRaw := createTestSCIMUAT(t, f.s, DevUserID)

		for _, tc := range []struct {
			name    string
			token   string
			headers map[string]string
			ip      string
		}{
			{name: "missing header", ip: "198.51.100.20:1"},
			{name: "dev token", token: testDevToken, ip: "198.51.100.21:1"},
			{name: "user JWT", token: userJWT, ip: "198.51.100.22:1"},
			{name: "user PAT", token: patRaw, ip: "198.51.100.23:1"},
			{name: "agent JWT in Authorization", token: agentTok, ip: "198.51.100.24:1"},
			{name: "agent token header only", headers: map[string]string{"X-Scion-Agent-Token": agentTok}, ip: "198.51.100.25:1"},
			{name: "broker HMAC header only", headers: map[string]string{HeaderBrokerID: "broker-1"}, ip: "198.51.100.26:1"},
			{name: "proxy auth header only", headers: map[string]string{"X-Goog-Authenticated-User-Email": "accounts.google.com:admin@example.com"}, ip: "198.51.100.27:1"},
			{name: "workload delegation header only", headers: map[string]string{testIssuerDelegationHeader: "delegation-probe"}, ip: "198.51.100.32:1"},
			{name: "malformed auth scheme", headers: map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, ip: "198.51.100.28:1"},
			{name: "unknown scim token", token: store.SCIMTokenPrefix + "nonexistent000000000000", ip: "198.51.100.29:1"},
		} {
			t.Run("reject_"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/scim/v2/ServiceProviderConfig", nil)
				req.RemoteAddr = tc.ip
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				assert.Equal(t, http.StatusUnauthorized, rr.Code, "body=%s", rr.Body.String())
				assert.NotEmpty(t, rr.Header().Get("WWW-Authenticate"))
				errResp := decodeSCIMError(t, rr)
				assert.Equal(t, "401", errResp.Status)
			})
		}

		// Cross-surface isolation: valid SCIM token MUST fail closed with 401 on non-SCIM Hub routes.
		for _, apiPath := range []string{"/api/v1/auth/me", "/api/v1/users", "/api/v1/admin/scim/tokens"} {
			rr := doRequestWithToken(t, f.srv, f.token, http.MethodGet, apiPath, nil)
			assert.Equal(t, http.StatusUnauthorized, rr.Code, "SCIM token must be rejected on %s", apiPath)
		}

		// TouchSCIMTokenLastUsed throttled to 60s.
		tokRow, err := f.s.GetSCIMToken(ctx, f.tokenID)
		require.NoError(t, err)
		require.NotNil(t, tokRow.LastUsed)
		firstUsed := *tokRow.LastUsed

		f.advanceTime(10 * time.Second)
		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		tokRow, err = f.s.GetSCIMToken(ctx, f.tokenID)
		require.NoError(t, err)
		assert.True(t, tokRow.LastUsed.Equal(firstUsed), "last_used should not be rewritten within 60s throttle window")

		f.advanceTime(61 * time.Second)
		rec = doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		tokRow, err = f.s.GetSCIMToken(ctx, f.tokenID)
		require.NoError(t, err)
		assert.True(t, tokRow.LastUsed.After(firstUsed), "last_used should advance after 60s throttle window")

		// Expired and revoked tokens return 401 + classified auth_failure audit events.
		expiredRaw := store.SCIMTokenPrefix + "expiredtokenvalue1234567890"
		expHash := sha256.Sum256([]byte(expiredRaw))
		past := f.srv.scimNow().Add(-time.Minute)
		expiredID := uuid.NewString()
		require.NoError(t, f.s.CreateSCIMToken(ctx, &store.SCIMToken{
			ID:        expiredID,
			Name:      "expired-tok",
			Prefix:    expiredRaw[:len(store.SCIMTokenPrefix)+8],
			KeyHash:   hex.EncodeToString(expHash[:]),
			CreatedBy: DevUserID,
			Created:   past.Add(-time.Hour),
			ExpiresAt: &past,
		}))
		reqExp := httptest.NewRequest(http.MethodGet, "/scim/v2/Users", nil)
		reqExp.RemoteAddr = "198.51.100.30:1"
		reqExp.Header.Set("Authorization", "Bearer "+expiredRaw)
		rrExp := httptest.NewRecorder()
		h.ServeHTTP(rrExp, reqExp)
		assert.Equal(t, http.StatusUnauthorized, rrExp.Code)
		decodeSCIMError(t, rrExp)

		// Revoke primary token and confirm immediate 401.
		revRec := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/admin/scim/tokens/"+f.tokenID+"/revoke", nil)
		require.Equal(t, http.StatusNoContent, revRec.Code)
		reqRev := httptest.NewRequest(http.MethodGet, "/scim/v2/Users", nil)
		reqRev.RemoteAddr = "198.51.100.31:1"
		reqRev.Header.Set("Authorization", "Bearer "+f.token)
		rrRev := httptest.NewRecorder()
		h.ServeHTTP(rrRev, reqRev)
		assert.Equal(t, http.StatusUnauthorized, rrRev.Code)
		decodeSCIMError(t, rrRev)

		// Verify classified failure codes in CaptureSink.
		codes := map[auditevent.SCIMFailureCode]bool{}
		for _, env := range capturedSCIMEvents(t, f.sink) {
			if env.Action == string(auditevent.SCIMActionAuthFailure) {
				codes[env.Payload.FailureCode] = true
			}
		}
		assert.True(t, codes[auditevent.SCIMFailureMissingCredentials])
		assert.True(t, codes[auditevent.SCIMFailureMalformed])
		assert.True(t, codes[auditevent.SCIMFailureInvalidToken])
		assert.True(t, codes[auditevent.SCIMFailureExpired])
		assert.True(t, codes[auditevent.SCIMFailureRevoked])
	})

	t.Run("rate limiting, maintenance 503, shutdown 503, body cap 413, content-type 415, and combo WebServer mount", func(t *testing.T) {
		f := newSCIMTestFixture(t, func(cfg *ServerConfig) {
			cfg.SCIMConfig.RateLimitPerMinute = 3
		})
		h := f.srv.Handler()

		// 1. Per-token rate limit (burst=3 -> 4th returns RFC 7644 429 + Retry-After).
		for i := 0; i < 3; i++ {
			rec := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
			require.Equal(t, http.StatusOK, rec.Code, "req %d", i)
		}
		rec429 := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, nil)
		assert.Equal(t, http.StatusTooManyRequests, rec429.Code)
		assert.NotEmpty(t, rec429.Header().Get("Retry-After"))
		decodeSCIMError(t, rec429)

		// Advance 61s so token refills and increase RPM for remaining assertions.
		f.advanceTime(61 * time.Second)
		upd := doSCIMAdminReq(t, f.srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
			"rate_limit_per_minute": 120,
		})
		require.Equal(t, http.StatusOK, upd.Code)

		// 2. Per-IP auth-failure rate limit (10 failures -> 11th returns 429 + Retry-After).
		for i := 0; i < scimAuthFailureBurst; i++ {
			req := httptest.NewRequest(http.MethodGet, "/scim/v2/Users", nil)
			req.RemoteAddr = "203.0.113.77:9999"
			req.Header.Set("Authorization", "Bearer scion_scim_badtoken")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			require.Equal(t, http.StatusUnauthorized, rr.Code, "failure %d", i)
		}
		reqFlood := httptest.NewRequest(http.MethodGet, "/scim/v2/Users", nil)
		reqFlood.RemoteAddr = "203.0.113.77:9999"
		reqFlood.Header.Set("Authorization", "Bearer scion_scim_badtoken")
		rrFlood := httptest.NewRecorder()
		h.ServeHTTP(rrFlood, reqFlood)
		assert.Equal(t, http.StatusTooManyRequests, rrFlood.Code)
		assert.NotEmpty(t, rrFlood.Header().Get("Retry-After"))
		decodeSCIMError(t, rrFlood)

		// 3. Content-Type 415 & body size cap 413 (> 256 KiB).
		rec415 := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", `{"userName":"a@example.com"}`, map[string]string{
			"Content-Type": "text/plain",
		})
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)
		decodeSCIMError(t, rec415)

		oversized := `{"userName":"big@example.com","displayName":"` + strings.Repeat("A", scim.MaxBodyBytes+1024) + `"}`
		rec413 := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", oversized, nil)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)
		decodeSCIMError(t, rec413)

		// 4. Combo-mode WebServer mount: public/maintenance bypass, bare /scim/v2
		// parity, devAuthMiddleware bypass, no session bridging, no gzip compression.
		ws := newTestWebServer(t, WebServerConfig{Host: "127.0.0.1", DevAuthToken: testDevToken})
		ws.store = f.s
		ws.SetMaintenanceState(f.srv.GetMaintenanceState())
		ws.MountHubAPI(h, func(context.Context) error { return nil })

		assert.True(t, isPublicRoute("/scim/v2"))
		assert.True(t, isPublicRoute("/scim/v2/Users"))
		assert.True(t, isMaintenanceBypassRoute("/scim/v2"))
		assert.True(t, isMaintenanceBypassRoute("/scim/v2/Users"))

		// ADV-08: bare /scim/v2 is mounted to Hub and refuses unauthenticated callers with RFC 7644 401.
		wsBareReq := httptest.NewRequest(http.MethodGet, "/scim/v2", nil)
		assert.True(t, ws.isMountedHubRequest(wsBareReq))
		wsBareRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(wsBareRec, wsBareReq)
		assert.Equal(t, http.StatusUnauthorized, wsBareRec.Code)
		decodeSCIMError(t, wsBareRec)

		// ADV-08: devAuthMiddleware MUST bypass /scim/v2 and /scim/v2/* even when
		// DevAuthToken is configured and a stale/mismatched web session cookie is present.
		reqSetup := httptest.NewRequest(http.MethodGet, "/", nil)
		recSetup := httptest.NewRecorder()
		sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
		require.NoError(t, err)
		sess.Values[sessKeyUserID] = DevUserID
		sess.Values[sessKeySessionGeneration] = int64(99999)
		require.NoError(t, sess.Save(reqSetup, recSetup))
		devCookies := recSetup.Result().Cookies()
		require.NotEmpty(t, devCookies)

		// Authenticated SCIM call through WebServer with Accept-Encoding: gzip and
		// stale dev cookie must NOT be gzipped and must NOT emit Set-Cookie from devAuthMiddleware.
		wsReq := httptest.NewRequest(http.MethodGet, "/scim/v2/ServiceProviderConfig", nil)
		wsReq.Header.Set("Authorization", "Bearer "+f.token)
		wsReq.Header.Set("Accept-Encoding", "gzip")
		for _, c := range devCookies {
			wsReq.AddCookie(c)
		}
		assert.True(t, ws.isMountedHubRequest(wsReq))
		wsRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(wsRec, wsReq)
		require.Equal(t, http.StatusOK, wsRec.Code, wsRec.Body.String())
		assert.Empty(t, wsRec.Header().Get("Content-Encoding"), "SCIM responses must not be gzip-compressed by WebServer")
		assert.Empty(t, wsRec.Header().Values("Set-Cookie"), "devAuthMiddleware must bypass /scim/v2/* without mutating session cookies")
		assertSCIMContentType(t, wsRec)

		// Unauthenticated SCIM call with stale dev cookie still gets RFC 7644 401 (no Set-Cookie, no HTML).
		wsUnauth := httptest.NewRequest(http.MethodGet, "/scim/v2/Users", nil)
		for _, c := range devCookies {
			wsUnauth.AddCookie(c)
		}
		wsUnauthRec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(wsUnauthRec, wsUnauth)
		assert.Equal(t, http.StatusUnauthorized, wsUnauthRec.Code)
		assert.Empty(t, wsUnauthRec.Header().Values("Set-Cookie"), "devAuthMiddleware must bypass /scim/v2/Users")
		decodeSCIMError(t, wsUnauthRec)

		// 5. Maintenance mode returns RFC 7644 503 + Retry-After (both directly and through combo WebServer).
		f.srv.maintenance.Set(true, "scheduled upgrade")
		recMaint := doSCIMReq(t, ws.Handler(), f.token, http.MethodGet, "/scim/v2/Users", nil, nil)
		assert.Equal(t, http.StatusServiceUnavailable, recMaint.Code)
		assert.Equal(t, strconv.Itoa(shutdownRetryAfterSeconds), recMaint.Header().Get("Retry-After"))
		errMaint := decodeSCIMError(t, recMaint)
		assert.Equal(t, "503", errMaint.Status)
		f.srv.maintenance.Set(false, "")

		// 6. Graceful shutdown returns RFC 7644 503 + Retry-After (both direct and via WebServer).
		f.srv.BeginShutdown()
		recShut := doSCIMReq(t, ws.Handler(), f.token, http.MethodGet, "/scim/v2/Users", nil, nil)
		assert.Equal(t, http.StatusServiceUnavailable, recShut.Code)
		assert.NotEmpty(t, recShut.Header().Get("Retry-After"))
		errShut := decodeSCIMError(t, recShut)
		assert.Equal(t, "503", errShut.Status)
	})

	t.Run("ADV-10 overflow saturation blocks spoofed IPs before DB lookup", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		lim := newSCIMRateLimiter(nil, func() time.Time { return now })
		lim.authFail.maxEntries = 2
		lim.authFail.burst = 2
		lim.authFail.overflowBurst = 2
		lim.authFail.overflowRate = 1.0 / 60.0

		// Saturate both per-IP table slots with active (non-refilled) entries.
		ok, _ := lim.AllowAuthFailure("198.51.100.1")
		require.True(t, ok)
		ok, _ = lim.AllowAuthFailure("198.51.100.2")
		require.True(t, ok)

		// Exhaust shared overflow bucket using distinct spoofed IPs.
		ok, _ = lim.AllowAuthFailure("198.51.100.3")
		require.True(t, ok)
		ok, _ = lim.AllowAuthFailure("198.51.100.4")
		require.True(t, ok)
		ok, retry := lim.AllowAuthFailure("198.51.100.5")
		assert.False(t, ok)
		assert.GreaterOrEqual(t, retry, 1)

		// Pre-DB CheckAuthFailureBlocked for a brand-new unseen spoofed IP MUST
		// now report blocked=true without mutating or hitting the database!
		blocked, preRetry := lim.CheckAuthFailureBlocked("198.51.100.99")
		assert.True(t, blocked, "saturated overflow bucket must block unseen spoofed IPs before DB lookup")
		assert.GreaterOrEqual(t, preRetry, 1)

		// Advancing time enough to refill 1 overflow token unblocks cleanly.
		now = now.Add(2 * time.Minute)
		blockedAfter, _ := lim.CheckAuthFailureBlocked("198.51.100.99")
		assert.False(t, blockedAfter)
	})

	t.Run("unsupported methods return 405 and undeclared suffixes return 404", func(t *testing.T) {
		mf := newSCIMTestFixture(t, nil)
		mh := mf.srv.Handler()
		paths := []string{
			"/scim/v2/ServiceProviderConfig",
			"/scim/v2/ResourceTypes",
			"/scim/v2/ResourceTypes/User",
			"/scim/v2/Schemas",
			"/scim/v2/Schemas/urn:ietf:params:scim:schemas:core:2.0:User",
			"/scim/v2/Users",
			"/scim/v2/Users/some-user-id",
			"/scim/v2/Groups",
			"/scim/v2/Groups/some-group-id",
		}
		for _, p := range paths {
			rec := doSCIMReq(t, mh, mf.token, "PROPFIND", p, nil, nil)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "PROPFIND %s must return 405", p)
			suf := doSCIMReq(t, mh, mf.token, http.MethodGet, p+"/live-inventory-bogus-suffix", nil, nil)
			assert.Equal(t, http.StatusNotFound, suf.Code, "GET %s/live-inventory-bogus-suffix must return 404", p)
		}
	})
}

func TestSCIMEndpoints_UsersLifecycleAndOffboarding(t *testing.T) {
	f := newSCIMTestFixture(t, nil)
	h := f.srv.Handler()
	ctx := context.Background()

	// Seed a second replica's ProxyUserCache subscribed to f.events so we prove
	// cross-replica invalidation on suspend, email rename, and delete.
	peerHub := &Server{proxyUserCache: NewProxyUserCache()}
	peerHub.SetEventPublisher(f.events)
	defer peerHub.unbindProxyUserCacheInvalidationEvents()

	// --- 1. Entra ID flow: filter miss -> POST (omitted active defaults true) -> GET -> PATCH "False" (hardened offboarding) -> PATCH "True" ---
	rec := doSCIMReq(t, h, f.token, http.MethodGet, `/scim/v2/Users?filter=userName+eq+%22alice%40example.com%22`, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp scim.ListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Equal(t, 0, listResp.TotalResults)
	assert.Empty(t, listResp.Resources)

	// POST without active field -> defaults true, displayName derived from name.givenName + familyName.
	rec = doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":    []string{scim.SchemaCoreUser},
		"externalId": "entra-alice-001",
		"userName":   "Alice@Example.COM",
		"name":       map[string]any{"givenName": "Alice", "familyName": "Smith"},
		"emails": []map[string]any{
			{"value": "alice@example.com", "type": "work", "primary": true},
		},
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assertSCIMContentType(t, rec)
	var aliceResp scim.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &aliceResp))
	assert.NotEmpty(t, aliceResp.ID)
	assert.Equal(t, "alice@example.com", aliceResp.UserName)
	assert.Equal(t, "Alice Smith", aliceResp.DisplayName)
	assert.Equal(t, "entra-alice-001", aliceResp.ExternalID)
	require.NotNil(t, aliceResp.Active)
	assert.True(t, *aliceResp.Active)
	assert.Equal(t, "https://hub.example.com/scim/v2/Users/"+aliceResp.ID, rec.Header().Get("Location"))

	// Verify DB state: human, member, active, scim_managed=true, hub-members grant applied.
	aliceRow, err := f.s.GetUser(ctx, aliceResp.ID)
	require.NoError(t, err)
	assert.True(t, aliceRow.SCIMManaged)
	assert.Equal(t, "entra-alice-001", aliceRow.SCIMExternalID)
	assert.Equal(t, store.UserRoleMember, aliceRow.Role)
	assert.Equal(t, store.UserStatusActive, aliceRow.Status)
	aliceGroups, err := f.s.GetUserGroups(ctx, aliceRow.ID)
	require.NoError(t, err)
	hasHubMembers := false
	for _, gm := range aliceGroups {
		g, gErr := f.s.GetGroup(ctx, gm.GroupID)
		if gErr == nil && g.Slug == "hub-members" {
			hasHubMembers = true
		}
	}
	assert.True(t, hasHubMembers, "POST /scim/v2/Users must apply default hub-members grant")

	// Duplicate email or externalId -> 409 uniqueness.
	recDup := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":  []string{scim.SchemaCoreUser},
		"userName": "ALICE@example.com",
	}, nil)
	assert.Equal(t, http.StatusConflict, recDup.Code)
	assert.Equal(t, scim.ScimTypeUniqueness, decodeSCIMError(t, recDup).ScimType)

	recDupExt := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":    []string{scim.SchemaCoreUser},
		"userName":   "other@example.com",
		"externalId": "entra-alice-001",
	}, nil)
	assert.Equal(t, http.StatusConflict, recDupExt.Code)
	assert.Equal(t, scim.ScimTypeUniqueness, decodeSCIMError(t, recDupExt).ScimType)

	// Interactive Hub preferences update (PATCH /api/v1/users/{id}) is allowed on
	// SCIM-managed users and preserves SCIM linkage columns (displayName is locked).
	aliceJWT, _, err := f.srv.GetUserTokenService().MintAccessToken(UserTokenSubject{
		UserID:            aliceRow.ID,
		Email:             aliceRow.Email,
		DisplayName:       aliceRow.DisplayName,
		Role:              aliceRow.Role,
		SessionGeneration: aliceRow.SessionGeneration,
		ClientType:        ClientTypeWeb,
	})
	require.NoError(t, err)
	hubPatch := doRequestWithToken(t, f.srv, aliceJWT, http.MethodPatch, "/api/v1/users/"+aliceRow.ID, map[string]any{
		"preferences": map[string]any{"theme": "dark"},
	})
	require.Equal(t, http.StatusOK, hubPatch.Code, hubPatch.Body.String())
	aliceRow, err = f.s.GetUser(ctx, aliceRow.ID)
	require.NoError(t, err)
	assert.Equal(t, "entra-alice-001", aliceRow.SCIMExternalID, "non-SCIM profile update must preserve scim_external_id")
	assert.True(t, aliceRow.SCIMManaged, "non-SCIM profile update must preserve scim_managed")

	// Mint a PAT for Alice, add Alice to an explicit group, populate ProxyUserCache on both replicas,
	// and subscribe to conduit authz events before deactivating via Entra stringified "False".
	alicePAT := createTestSCIMUAT(t, f.s, aliceRow.ID)
	engGroup := &store.Group{
		ID:        uuid.NewString(),
		Name:      "Eng Team",
		Slug:      "eng-team",
		GroupType: store.GroupTypeExplicit,
	}
	require.NoError(t, f.s.CreateGroup(ctx, engGroup))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    engGroup.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   aliceRow.ID,
		Role:       store.GroupMemberRoleMember,
	}))
	f.srv.proxyUserCache.Set(aliceRow.Email, NewAuthenticatedUser(aliceRow.ID, aliceRow.Email, aliceRow.DisplayName, aliceRow.Role, string(ClientTypeWeb)))
	peerHub.proxyUserCache.Set(aliceRow.Email, NewAuthenticatedUser(aliceRow.ID, aliceRow.Email, aliceRow.DisplayName, aliceRow.Role, string(ClientTypeWeb)))
	conduitCh, conduitUnsub := f.events.Subscribe(conduitAuthzChangedSubject)
	defer conduitUnsub()

	// Entra ID deactivation with stringified boolean "False".
	rec = doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+aliceRow.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "Replace", "path": "active", "value": "False"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var deactivatedResp scim.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deactivatedResp))
	require.NotNil(t, deactivatedResp.Active)
	assert.False(t, *deactivatedResp.Active)

	// Verify hardened offboarding invariants:
	aliceAfter, err := f.s.GetUser(ctx, aliceRow.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusSuspended, aliceAfter.Status)
	assert.Greater(t, aliceAfter.SessionGeneration, aliceRow.SessionGeneration, "SessionGeneration must increment on deactivation")

	// Existing JWT (403 while suspended, 401 even after reactivation due to sg bump) and PAT (401) are rejected.
	meJWT := doRequestWithToken(t, f.srv, aliceJWT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusForbidden, meJWT.Code, "existing JWT must fail with 403 while suspended")
	mePAT := doRequestWithToken(t, f.srv, alicePAT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusUnauthorized, mePAT.Code, "existing PAT must fail after deactivation")
	// PAT row itself is permanently revoked in DB (remains revoked even if user is later reactivated).
	pats, err := f.s.ListUserAccessTokens(ctx, aliceRow.ID)
	require.NoError(t, err)
	require.Len(t, pats, 1)
	assert.True(t, pats[0].Revoked, "PAT must be permanently revoked in DB")

	// Group memberships are PRESERVED on deactivation.
	membershipsAfter, err := f.s.GetUserGroups(ctx, aliceRow.ID)
	require.NoError(t, err)
	foundEng := false
	for _, m := range membershipsAfter {
		if m.GroupID == engGroup.ID {
			foundEng = true
		}
	}
	assert.True(t, foundEng, "group memberships must be preserved on deactivation")

	// Conduit authz invalidation published & ProxyUserCache invalidated on BOTH replicas.
	select {
	case <-conduitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected conduit authz changed event on SCIM deactivation")
	}
	_, cachedLocal := f.srv.proxyUserCache.Get(aliceRow.Email)
	assert.False(t, cachedLocal)
	require.Eventually(t, func() bool {
		_, ok := peerHub.proxyUserCache.Get(aliceRow.Email)
		return !ok
	}, 2*time.Second, 10*time.Millisecond, "peer replica ProxyUserCache must be invalidated on deactivation")

	// Non-privileged reactivation via Entra stringified "True" succeeds, and previously revoked PAT stays revoked!
	rec = doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+aliceRow.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": "True"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	meJWTAfterReactivate := doRequestWithToken(t, f.srv, aliceJWT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusUnauthorized, meJWTAfterReactivate.Code, "pre-deactivation JWT must remain invalid after reactivation due to SessionGeneration increment")
	mePATAfterReactivate := doRequestWithToken(t, f.srv, alicePAT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusUnauthorized, mePATAfterReactivate.Code, "permanently revoked PAT must remain revoked after reactivation")

	// --- 2. Okta PUT full replace + email rename (bumps SessionGeneration & invalidates BOTH old and new emails) ---
	oldEmail := "alice@example.com"
	newEmail := "alice.renamed@example.com"
	f.srv.proxyUserCache.Set(oldEmail, NewAuthenticatedUser(aliceRow.ID, oldEmail, "Alice", "member", string(ClientTypeWeb)))
	peerHub.proxyUserCache.Set(oldEmail, NewAuthenticatedUser(aliceRow.ID, oldEmail, "Alice", "member", string(ClientTypeWeb)))
	peerHub.proxyUserCache.Set(newEmail, NewAuthenticatedUser(aliceRow.ID, newEmail, "Alice", "member", string(ClientTypeWeb)))
	beforeRenameGen := aliceAfter.SessionGeneration

	rec = doSCIMReq(t, h, f.token, http.MethodPut, "/scim/v2/Users/"+aliceRow.ID, map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"externalId":  "okta-alice-002",
		"userName":    newEmail,
		"displayName": "Alice Renamed",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	renamedRow, err := f.s.GetUser(ctx, aliceRow.ID)
	require.NoError(t, err)
	assert.Equal(t, newEmail, renamedRow.Email)
	assert.Equal(t, "okta-alice-002", renamedRow.SCIMExternalID)
	assert.Greater(t, renamedRow.SessionGeneration, beforeRenameGen, "email rename must increment SessionGeneration")
	require.Eventually(t, func() bool {
		_, ok1 := peerHub.proxyUserCache.Get(oldEmail)
		_, ok2 := peerHub.proxyUserCache.Get(newEmail)
		return !ok1 && !ok2
	}, 2*time.Second, 10*time.Millisecond, "email rename must invalidate ProxyUserCache for both old and new emails")

	// --- 3. Google Cloud Identity: POST active:false + connectivity probe count=0 + invited transition + deleting 409 ---
	rec = doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":  []string{scim.SchemaCoreUser},
		"userName": "google-user@example.com",
		"active":   false,
		"emails":   []map[string]any{{"value": "google-user@example.com", "type": "work", "primary": true}},
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var gUser scim.User
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gUser))
	require.NotNil(t, gUser.Active)
	assert.False(t, *gUser.Active)

	// Connectivity probe: startIndex=1&count=0 returns totalResults with empty Resources.
	recProbe := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Users?startIndex=1&count=0", nil, nil)
	require.Equal(t, http.StatusOK, recProbe.Code)
	var probeResp scim.ListResponse
	require.NoError(t, json.Unmarshal(recProbe.Body.Bytes(), &probeResp))
	assert.GreaterOrEqual(t, probeResp.TotalResults, 2)
	assert.Equal(t, 0, probeResp.ItemsPerPage)
	assert.Empty(t, probeResp.Resources)

	// Pre-existing invited human user transitions cleanly to active with default grants.
	invitedUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "invited@example.com",
		DisplayName: "Invited Person",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusInvited,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, invitedUser))
	recInv := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+invitedUser.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "add", "path": "externalId", "value": "ext-invited-1"},
			{"op": "replace", "path": "active", "value": true},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recInv.Code, recInv.Body.String())
	invAfter, err := f.s.GetUser(ctx, invitedUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, invAfter.Status)
	assert.Equal(t, "ext-invited-1", invAfter.SCIMExternalID)

	// User in status="deleting" returns 409 mutability.
	deletingUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "deleting@example.com",
		DisplayName: "Deleting",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, deletingUser))
	require.NoError(t, f.s.MarkUserDeleting(ctx, deletingUser.ID))
	recDelStatus := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+deletingUser.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "displayName", "value": "Nope"}},
	}, nil)
	assert.Equal(t, http.StatusConflict, recDelStatus.Code)
	assert.Equal(t, scim.ScimTypeMutability, decodeSCIMError(t, recDelStatus).ScimType)

	// --- 4. Non-human visibility boundary (DevUserID, test_fixture, federated) ---
	exp := time.Now().UTC().Add(time.Hour)
	issuer := DevUserID
	fixtureUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "fx@" + store.TestFixtureEmailDomain,
		DisplayName: "Fixture",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestFixture,
		ExpiresAt:   &exp,
		IssuedBy:    &issuer,
	}
	require.NoError(t, f.s.CreateTestFixtureUser(ctx, fixtureUser))
	fedEmail := "visitor@partner.example"
	homeIssuer := "https://partner.example"
	fedUser := &store.User{
		ID:             uuid.NewString(),
		DisplayName:    "Visitor",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusActive,
		Kind:           store.UserKindFederated,
		FederatedEmail: &fedEmail,
		HomeIssuer:     &homeIssuer,
	}
	require.NoError(t, f.s.CreateFederatedUser(ctx, fedUser))

	for _, hiddenID := range []string{DevUserID, fixtureUser.ID, fedUser.ID} {
		rr := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Users/"+hiddenID, nil, nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, "hidden user %s must return 404", hiddenID)
	}
	recAll := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Users?count=200", nil, nil)
	require.Equal(t, http.StatusOK, recAll.Code)
	assert.NotContains(t, recAll.Body.String(), DevUserID)
	assert.NotContains(t, recAll.Body.String(), fixtureUser.ID)
	assert.NotContains(t, recAll.Body.String(), fedUser.ID)

	// --- 5. Reserved & privileged email protection ---
	for _, reserved := range []string{
		"bootstrap-admin@example.com",
		"platform-sa@example.iam.gserviceaccount.com",
		"driver-sa@example.iam.gserviceaccount.com",
		"evil@" + store.TestFixtureEmailDomain,
	} {
		rr := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
			"schemas":  []string{scim.SchemaCoreUser},
			"userName": reserved,
		}, nil)
		assert.Equal(t, http.StatusForbidden, rr.Code, "POST reserved email %s must be refused", reserved)
		decodeSCIMError(t, rr)

		// Renaming a regular user onto a reserved email must also be refused.
		rrRen := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+gUser.ID, map[string]any{
			"schemas":    []string{scim.SchemaPatchOp},
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": reserved}},
		}, nil)
		assert.Equal(t, http.StatusForbidden, rrRen.Code, "PATCH rename to reserved email %s must be refused", reserved)
	}

	// --- 6. Privileged user protections & break-glass admin deactivation ---
	// First ensure there is only 1 active human super-admin (admin1) by suspending DevUserID?
	// Note DevUserID is human by kind unless excluded; checkLastSuperAdminTx counts active human super-admins.
	// Create admin1; check if DevUserID holds super-admin binding and remove DevUserID's binding for deterministic last-admin test.
	devBindings, err := f.s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, DevUserID)
	require.NoError(t, err)
	for _, b := range devBindings {
		_ = f.s.DeleteRoleBinding(ctx, b.ID)
	}

	admin1 := createSuperAdminUser(t, f.s, "admin1@example.com")

	// Refusal 1: email change on admin -> 403.
	recAdmEmail := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin1.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": "hijack@example.com"}},
	}, nil)
	assert.Equal(t, http.StatusForbidden, recAdmEmail.Code)

	// Refusal 2: DELETE admin in safe_delete mode -> 403 WITHOUT modifying admin1!
	recAdmDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+admin1.ID, nil, nil)
	assert.Equal(t, http.StatusForbidden, recAdmDel.Code)
	admin1Check, err := f.s.GetUser(ctx, admin1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, admin1Check.Status, "refused admin DELETE must not suspend or modify the admin")

	// Refusal 3: Break-glass deactivation of LAST active super-admin -> 409 mutability!
	recLastAdm := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin1.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	assert.Equal(t, http.StatusConflict, recLastAdm.Code, recLastAdm.Body.String())
	assert.Equal(t, scim.ScimTypeMutability, decodeSCIMError(t, recLastAdm).ScimType)

	// Add a 2nd active super-admin who is restricted by an AccessConstraint:
	// deactivating admin1 passes last-super-admin but MUST trip CheckUserRemovalAdminLockout!
	admin2 := createSuperAdminUser(t, f.s, "admin2@example.com")
	pType := store.RoleBindingPrincipalUser
	admin2ID := admin2.ID
	admin2Constraint, err := f.s.CreateAccessConstraint(ctx, &store.AccessConstraint{
		Name:                 "restrict-admin2",
		SubjectKind:          store.ConstraintSubjectPrincipal,
		SubjectPrincipalType: &pType,
		SubjectPrincipalID:   &admin2ID,
		ScopeType:            store.RoleScopeSystem,
		MaximumPermissions:   []string{"project.read"},
		Purpose:              "limit admin2 so admin1 is sole unconstrained constraint admin",
		CreatedBy:            admin1.ID,
	})
	require.NoError(t, err)

	recConstraintLockout := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin1.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	assert.Equal(t, http.StatusConflict, recConstraintLockout.Code, recConstraintLockout.Body.String())
	assert.Equal(t, scim.ScimTypeMutability, decodeSCIMError(t, recConstraintLockout).ScimType)

	// Remove the constraint on admin2 -> break-glass deactivation of admin1 now SUCCEEDS!
	_, err = f.s.DeleteAccessConstraint(ctx, admin2Constraint.ID, admin2Constraint.Revision)
	require.NoError(t, err)
	recBreakGlass := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin1.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recBreakGlass.Code, recBreakGlass.Body.String())
	admin1Susp, err := f.s.GetUser(ctx, admin1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusSuspended, admin1Susp.Status)

	// Restore DevUserID super-admin binding so subsequent admin API calls with testDevToken succeed.
	superRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      DevUserID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	// Refusal 4: SCIM reactivation of suspended admin1 -> ALWAYS 403!
	recAdmReact := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin1.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": true}},
	}, nil)
	assert.Equal(t, http.StatusForbidden, recAdmReact.Code)

	// User holding a direct system-scope role binding (non-viewer) -> refused on DELETE without modification.
	sysBoundUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "sysbound@example.com",
		DisplayName: "System Bound",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, sysBoundUser))
	hubAdminRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      sysBoundUser.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)
	recSysDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+sysBoundUser.ID, nil, nil)
	assert.Equal(t, http.StatusForbidden, recSysDel.Code)
	sysCheck, err := f.s.GetUser(ctx, sysBoundUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, sysCheck.Status)

	// --- 7. Fail-safe offboarding on blocked DELETE (ADV-06) + sanitized 409 (zero internal IDs leaked) ---
	ownerUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "sole-owner@example.com",
		DisplayName: "Sole Project Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, ownerUser))
	ownerPAT := createTestSCIMUAT(t, f.s, ownerUser.ID)
	secretProject := &store.Project{
		ID:   uuid.NewString(),
		Name: "TopSecretProjectAlpha",
		Slug: "top-secret-project-alpha",
	}
	require.NoError(t, f.s.CreateProject(ctx, secretProject))
	projOwnerRD, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: projOwnerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      ownerUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          secretProject.ID,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)
	f.srv.proxyUserCache.Set(ownerUser.Email, NewAuthenticatedUser(ownerUser.ID, ownerUser.Email, ownerUser.DisplayName, ownerUser.Role, string(ClientTypeWeb)))

	recBlocked := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+ownerUser.ID, nil, nil)
	require.Equal(t, http.StatusConflict, recBlocked.Code, recBlocked.Body.String())
	errBlocked := decodeSCIMError(t, recBlocked)
	assert.Equal(t, scim.ScimTypeMutability, errBlocked.ScimType)
	// Must NOT leak internal project ID, name, or slug!
	assert.NotContains(t, recBlocked.Body.String(), secretProject.ID)
	assert.NotContains(t, recBlocked.Body.String(), secretProject.Name)
	assert.NotContains(t, recBlocked.Body.String(), secretProject.Slug)

	// Fail-safe offboarding MUST have atomically suspended the user, bumped SessionGeneration,
	// revoked PATs, and invalidated ProxyUserCache!
	ownerAfter, err := f.s.GetUser(ctx, ownerUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusSuspended, ownerAfter.Status)
	assert.Greater(t, ownerAfter.SessionGeneration, ownerUser.SessionGeneration)
	ownerPATResp := doRequestWithToken(t, f.srv, ownerPAT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusUnauthorized, ownerPATResp.Code)
	_, ownerCached := f.srv.proxyUserCache.Get(ownerUser.Email)
	assert.False(t, ownerCached)

	// Also test fail-safe offboarding blocked by an active/running agent (must not leak agent ID/slug/name).
	agentOwner := &store.User{
		ID:          uuid.NewString(),
		Email:       "agent-owner@example.com",
		DisplayName: "Active Agent Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, agentOwner))
	agentOwnerPAT := createTestSCIMUAT(t, f.s, agentOwner.ID)
	secretAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "top-secret-agent-slug",
		Name:      "TopSecretAgentName",
		ProjectID: secretProject.ID,
		OwnerID:   agentOwner.ID,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, f.s.CreateAgent(ctx, secretAgent))
	f.srv.proxyUserCache.Set(agentOwner.Email, NewAuthenticatedUser(agentOwner.ID, agentOwner.Email, agentOwner.DisplayName, agentOwner.Role, string(ClientTypeWeb)))

	recAgentBlocked := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+agentOwner.ID, nil, nil)
	require.Equal(t, http.StatusConflict, recAgentBlocked.Code, recAgentBlocked.Body.String())
	errAgentBlocked := decodeSCIMError(t, recAgentBlocked)
	assert.Equal(t, scim.ScimTypeMutability, errAgentBlocked.ScimType)
	assert.NotContains(t, recAgentBlocked.Body.String(), secretAgent.ID)
	assert.NotContains(t, recAgentBlocked.Body.String(), secretAgent.Slug)
	assert.NotContains(t, recAgentBlocked.Body.String(), secretAgent.Name)

	agentOwnerAfter, err := f.s.GetUser(ctx, agentOwner.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusSuspended, agentOwnerAfter.Status)
	assert.Greater(t, agentOwnerAfter.SessionGeneration, agentOwner.SessionGeneration)
	agentOwnerPATResp := doRequestWithToken(t, f.srv, agentOwnerPAT, http.MethodGet, "/api/v1/auth/me", nil)
	assert.Equal(t, http.StatusUnauthorized, agentOwnerPATResp.Code)
	_, agentOwnerCached := f.srv.proxyUserCache.Get(agentOwner.Email)
	assert.False(t, agentOwnerCached)

	// --- 8. Clean DELETE in safe_delete mode (204 + row removed) vs deactivate mode (204 + suspended) ---
	recDelOK := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+gUser.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, recDelOK.Code, recDelOK.Body.String())
	_, err = f.s.GetUser(ctx, gUser.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Switch delete_mode to deactivate and DELETE alice -> 204, row stays suspended.
	updMode := doSCIMAdminReq(t, f.srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"delete_mode": opsettings.SCIMDeleteModeDeactivate,
	})
	require.Equal(t, http.StatusOK, updMode.Code)
	recDeactDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+aliceRow.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, recDeactDel.Code, recDeactDel.Body.String())
	aliceStillThere, err := f.s.GetUser(ctx, aliceRow.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusSuspended, aliceStillThere.Status)

	// --- 9. ADV-02: DELETE in deactivate mode unconditionally refuses privileged users (403) ---
	// (a) Non-last admin (admin2, while DevUserID is also active super-admin),
	// (b) user whose email is in server.admin_emails,
	// (c) member holding a direct system-scope role binding (sysBoundUser).
	adminEmailUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "bootstrap-admin@example.com",
		DisplayName: "Bootstrap Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, adminEmailUser))

	for _, tc := range []struct {
		name string
		uid  string
	}{
		{name: "non-last admin role", uid: admin2.ID},
		{name: "server.admin_emails user", uid: adminEmailUser.ID},
		{name: "direct system-scope role binding", uid: sysBoundUser.ID},
	} {
		rrPrivDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+tc.uid, nil, nil)
		assert.Equal(t, http.StatusForbidden, rrPrivDel.Code, "deactivate-mode DELETE must refuse %s: %s", tc.name, rrPrivDel.Body.String())
		decodeSCIMError(t, rrPrivDel)
		uAfter, err := f.s.GetUser(ctx, tc.uid)
		require.NoError(t, err)
		assert.Equal(t, store.UserStatusActive, uAfter.Status, "refused deactivate-mode DELETE must leave %s active", tc.name)
	}

	// --- 10. ADV-09: invited -> PATCH active=false -> PATCH active=true applies default role grants ---
	invSuspUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "invited-to-suspended@example.com",
		DisplayName: "Invited Then Suspended",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusInvited,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, invSuspUser))
	recInvSusp := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+invSuspUser.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recInvSusp.Code, recInvSusp.Body.String())
	recInvReact := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+invSuspUser.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": true}},
	}, nil)
	require.Equal(t, http.StatusOK, recInvReact.Code, recInvReact.Body.String())
	hubMembersGrp, err := f.s.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	invGroups, err := f.s.GetUserGroups(ctx, invSuspUser.ID)
	require.NoError(t, err)
	hasDefaultHubMembers := false
	for _, gm := range invGroups {
		if gm.GroupID == hubMembersGrp.ID {
			hasDefaultHubMembers = true
		}
	}
	assert.True(t, hasDefaultHubMembers, "invited -> suspended -> active must apply default hub-members grant")
}

func TestSCIMEndpoints_GroupsGovernanceAndSync(t *testing.T) {
	ctx := context.Background()
	f := newSCIMTestFixture(t, nil)

	var groupMembersQueryCount atomic.Int32
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnGetGroupMembers: func(ctx context.Context, groupID string) ([]store.GroupMember, error) {
				groupMembersQueryCount.Add(1)
				return inner.GetGroupMembers(ctx, groupID)
			},
		}
	})
	h := f.srv.Handler()

	// Seed human users (active, invited, deleting) and a non-human test_fixture user.
	u1 := &store.User{ID: uuid.NewString(), Email: "u1@example.com", DisplayName: "User One", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman}
	u2 := &store.User{ID: uuid.NewString(), Email: "u2@example.com", DisplayName: "User Two", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman}
	u3 := &store.User{ID: uuid.NewString(), Email: "u3@example.com", DisplayName: "User Three", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman}
	uInvited := &store.User{ID: uuid.NewString(), Email: "inv-g@example.com", DisplayName: "Invited", Role: store.UserRoleMember, Status: store.UserStatusInvited, Kind: store.UserKindHuman}
	uDeleting := &store.User{ID: uuid.NewString(), Email: "del-g@example.com", DisplayName: "Deleting", Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman}
	for _, u := range []*store.User{u1, u2, u3, uInvited, uDeleting} {
		require.NoError(t, f.s.CreateUser(ctx, u))
	}
	require.NoError(t, f.s.MarkUserDeleting(ctx, uDeleting.ID))

	exp := time.Now().UTC().Add(time.Hour)
	issuer := DevUserID
	uFixture := &store.User{
		ID: uuid.NewString(), Email: "gfx@" + store.TestFixtureEmailDomain, DisplayName: "Fix",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindTestFixture,
		ExpiresAt: &exp, IssuedBy: &issuer,
	}
	require.NoError(t, f.s.CreateTestFixtureUser(ctx, uFixture))

	// --- 1. Eligibility boundary: hub-members, project:*:members, project_agents hidden (404) ---
	proj := &store.Project{ID: uuid.NewString(), Name: "Alpha", Slug: "alpha"}
	require.NoError(t, f.s.CreateProject(ctx, proj))
	projAgentsGrp := &store.Group{ID: uuid.NewString(), Name: "Alpha Agents", Slug: "project:alpha:agents", GroupType: store.GroupTypeProjectAgents, ProjectID: proj.ID}
	projMembersGrp := &store.Group{ID: uuid.NewString(), Name: "Alpha Members", Slug: "project:alpha:members", GroupType: store.GroupTypeExplicit, ProjectID: proj.ID}
	require.NoError(t, f.s.CreateGroup(ctx, projAgentsGrp))
	require.NoError(t, f.s.CreateGroup(ctx, projMembersGrp))

	hubMembersGrp, err := f.s.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	for _, ineligibleID := range []string{hubMembersGrp.ID, projAgentsGrp.ID, projMembersGrp.ID} {
		rr := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Groups/"+ineligibleID, nil, nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, "ineligible group %s must return 404", ineligibleID)
	}

	// --- 2. POST /scim/v2/Groups: owner_id NULL, slug collision avoidance, member validation ---
	// Reject nested Group member, non-human, invited, deleting, unknown user.
	for _, badMem := range []map[string]any{
		{"value": u1.ID, "type": "Group"},
		{"value": uFixture.ID, "type": "User"},
		{"value": uInvited.ID, "type": "User"},
		{"value": uDeleting.ID, "type": "User"},
		{"value": uuid.NewString(), "type": "User"},
	} {
		rr := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
			"schemas":     []string{scim.SchemaCoreGroup},
			"displayName": "Bad Members Group",
			"members":     []map[string]any{badMem},
		}, nil)
		assert.Equal(t, http.StatusBadRequest, rr.Code, "bad member %v must return 400", badMem)
		assert.Equal(t, scim.ScimTypeInvalidValue, decodeSCIMError(t, rr).ScimType)
	}

	// Create valid SCIM group.
	rec := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"externalId":  "ext-grp-eng",
		"displayName": "Engineering",
		"members": []map[string]any{
			{"value": u1.ID, "type": "User"},
		},
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var grpResp scim.Group
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grpResp))
	assert.Equal(t, "https://hub.example.com/scim/v2/Groups/"+grpResp.ID, rec.Header().Get("Location"))
	require.Len(t, grpResp.Members, 1)
	assert.Equal(t, u1.ID, grpResp.Members[0].Value)

	storedGrp, err := f.s.GetGroup(ctx, grpResp.ID)
	require.NoError(t, err)
	assert.Empty(t, storedGrp.OwnerID, "SCIM-created groups must have owner_id = NULL")
	assert.True(t, storedGrp.SCIMManaged)
	assert.Equal(t, "ext-grp-eng", storedGrp.SCIMExternalID)

	// Duplicate displayName generates a collision-free suffixed slug (and duplicate externalId returns 409).
	recDupExt := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"externalId":  "ext-grp-eng",
		"displayName": "Engineering Copy",
	}, nil)
	assert.Equal(t, http.StatusConflict, recDupExt.Code)
	assert.Equal(t, scim.ScimTypeUniqueness, decodeSCIMError(t, recDupExt).ScimType)

	recSlugCol := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "Engineering",
	}, nil)
	require.Equal(t, http.StatusCreated, recSlugCol.Code, recSlugCol.Body.String())
	var grp2Resp scim.Group
	require.NoError(t, json.Unmarshal(recSlugCol.Body.Bytes(), &grp2Resp))
	storedGrp2, err := f.s.GetGroup(ctx, grp2Resp.ID)
	require.NoError(t, err)
	assert.NotEqual(t, storedGrp.Slug, storedGrp2.Slug)

	// --- 3. Entra ID excludedAttributes=members skips GetGroupMembers completely! ---
	fault.Arm()
	groupMembersQueryCount.Store(0)
	recNoMem := doSCIMReq(t, h, f.token, http.MethodGet, `/scim/v2/Groups?excludedAttributes=members&filter=displayName+eq+%22engineering%22`, nil, nil)
	require.Equal(t, http.StatusOK, recNoMem.Code, recNoMem.Body.String())
	assert.Equal(t, int32(0), groupMembersQueryCount.Load(), "excludedAttributes=members must skip GetGroupMembers queries")
	var listNoMem scim.ListResponse
	require.NoError(t, json.Unmarshal(recNoMem.Body.Bytes(), &listNoMem))
	assert.Equal(t, 2, listNoMem.TotalResults)
	assert.NotContains(t, recNoMem.Body.String(), `"members"`)

	// Positive control: without excludedAttributes=members, GetGroupMembers IS queried.
	groupMembersQueryCount.Store(0)
	recWithMem := doSCIMReq(t, h, f.token, http.MethodGet, `/scim/v2/Groups?filter=displayName+eq+%22engineering%22`, nil, nil)
	require.Equal(t, http.StatusOK, recWithMem.Code, recWithMem.Body.String())
	assert.Greater(t, groupMembersQueryCount.Load(), int32(0), "positive control: default group list must query GetGroupMembers")

	// --- 4. Safe PUT /Groups/{id}: preserves agent & child-group rows, preserves retained roles, protects last owner ---
	// Promote u1 to owner, add u2 as admin, add an agent member, and add a nested child group.
	require.NoError(t, f.s.UpdateGroupMemberRole(ctx, grpResp.ID, store.GroupMemberTypeUser, u1.ID, store.GroupMemberRoleOwner))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grpResp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u2.ID, Role: store.GroupMemberRoleAdmin,
	}))
	agentRec := &store.Agent{ID: uuid.NewString(), Slug: "grp-agent", Name: "Grp Agent", ProjectID: proj.ID, Phase: string(state.PhaseRunning)}
	require.NoError(t, f.s.CreateAgent(ctx, agentRec))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grpResp.ID, MemberType: store.GroupMemberTypeAgent, MemberID: agentRec.ID, Role: store.GroupMemberRoleMember,
	}))
	childGrp := &store.Group{ID: uuid.NewString(), Name: "Sub Team", Slug: "sub-team", GroupType: store.GroupTypeExplicit}
	require.NoError(t, f.s.CreateGroup(ctx, childGrp))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grpResp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: childGrp.ID, Role: store.GroupMemberRoleMember,
	}))

	// Attempting to PUT without u1 (the sole role="owner") MUST be refused with 409 mutability!
	recLastOwner := doSCIMReq(t, h, f.token, http.MethodPut, "/scim/v2/Groups/"+grpResp.ID, map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"externalId":  "ext-grp-eng",
		"displayName": "Engineering",
		"members":     []map[string]any{{"value": u2.ID, "type": "User"}},
	}, nil)
	assert.Equal(t, http.StatusConflict, recLastOwner.Code, recLastOwner.Body.String())
	assert.Equal(t, scim.ScimTypeMutability, decodeSCIMError(t, recLastOwner).ScimType)

	// PUT keeping u1 (owner) and u2 (admin), adding u3 (member):
	recPut := doSCIMReq(t, h, f.token, http.MethodPut, "/scim/v2/Groups/"+grpResp.ID, map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"externalId":  "ext-grp-eng",
		"displayName": "Engineering Core",
		"members": []map[string]any{
			{"value": u1.ID, "type": "User"},
			{"value": u2.ID, "type": "User"},
			{"value": u3.ID, "type": "User"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recPut.Code, recPut.Body.String())

	// Verify agent & child group rows untouched, u1 still owner, u2 still admin, u3 added as member!
	allMembers, err := f.s.GetGroupMembers(ctx, grpResp.ID)
	require.NoError(t, err)
	roles := map[string]string{}
	hasAgent := false
	hasChildGroup := false
	for _, m := range allMembers {
		switch m.MemberType {
		case store.GroupMemberTypeUser:
			roles[m.MemberID] = m.Role
		case store.GroupMemberTypeAgent:
			if m.MemberID == agentRec.ID {
				hasAgent = true
			}
		case store.GroupMemberTypeGroup:
			if m.MemberID == childGrp.ID {
				hasChildGroup = true
			}
		}
	}
	assert.Equal(t, store.GroupMemberRoleOwner, roles[u1.ID], "retained owner role must be preserved")
	assert.Equal(t, store.GroupMemberRoleAdmin, roles[u2.ID], "retained admin role must be preserved")
	assert.Equal(t, store.GroupMemberRoleMember, roles[u3.ID], "new member must be added with role=member")
	assert.True(t, hasAgent, "agent membership row must be untouched by SCIM PUT")
	assert.True(t, hasChildGroup, "nested child group edge must be untouched by SCIM PUT")

	// --- 5. PATCH add/remove (Entra & Okta forms) + non-SCIM Hub group update preserving SCIM linkage ---
	recPatch := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Groups/"+grpResp.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": `members[value eq "` + u3.ID + `"]`},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recPatch.Code, recPatch.Body.String())
	var patchedGrp scim.Group
	require.NoError(t, json.Unmarshal(recPatch.Body.Bytes(), &patchedGrp))
	assert.Len(t, patchedGrp.Members, 2)

	// Non-SCIM Hub PATCH /api/v1/groups/{id} (labels) preserves scim_external_id & scim_managed.
	hubGrpPatch := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+grpResp.ID, map[string]any{
		"labels": map[string]string{"team": "platform"},
	})
	require.Equal(t, http.StatusOK, hubGrpPatch.Code, hubGrpPatch.Body.String())
	afterHubPatch, err := f.s.GetGroup(ctx, grpResp.ID)
	require.NoError(t, err)
	assert.Equal(t, "ext-grp-eng", afterHubPatch.SCIMExternalID)
	assert.True(t, afterHubPatch.SCIMManaged)

	// --- 6. Ancestor-aware non-amplification closure + AccessConstraint guard ---
	// Bind a system-scope role to grpResp.ID (parent of childGrp): BOTH parent and childGrp MUST be refused!
	hubAdminRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      grpResp.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	for _, targetID := range []string{grpResp.ID, childGrp.ID} {
		rrPatch := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Groups/"+targetID, map[string]any{
			"schemas": []string{scim.SchemaPatchOp},
			"Operations": []map[string]any{
				{"op": "add", "path": "members", "value": []map[string]any{{"value": u3.ID}}},
			},
		}, nil)
		assert.Equal(t, http.StatusForbidden, rrPatch.Code, "group %s in system-role closure must refuse PATCH", targetID)

		rrDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Groups/"+targetID, nil, nil)
		assert.Equal(t, http.StatusForbidden, rrDel.Code, "group %s in system-role closure must refuse DELETE", targetID)
	}

	// ConstraintSubjectGroupClosure on a parent group refuses mutations on both parent and child group!
	constrainedParent := &store.Group{ID: uuid.NewString(), Name: "Constrained Parent", Slug: "constrained-parent", GroupType: store.GroupTypeExplicit}
	constrainedChild := &store.Group{ID: uuid.NewString(), Name: "Constrained Child", Slug: "constrained-child", GroupType: store.GroupTypeExplicit}
	require.NoError(t, f.s.CreateGroup(ctx, constrainedParent))
	require.NoError(t, f.s.CreateGroup(ctx, constrainedChild))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: constrainedParent.ID, MemberType: store.GroupMemberTypeGroup, MemberID: constrainedChild.ID, Role: store.GroupMemberRoleMember,
	}))
	parentID := constrainedParent.ID
	_, err = f.s.CreateAccessConstraint(ctx, &store.AccessConstraint{
		Name:               "deny-prod-deploy",
		ScopeType:          store.RoleScopeSystem,
		SubjectKind:        store.ConstraintSubjectGroupClosure,
		SubjectGroupID:     &parentID,
		MaximumPermissions: []string{"project.read"},
		Purpose:            "SCIM closure guard test",
		CreatedBy:          DevUserID,
	})
	require.NoError(t, err)

	for _, targetID := range []string{constrainedParent.ID, constrainedChild.ID} {
		rrPatch := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Groups/"+targetID, map[string]any{
			"schemas":    []string{scim.SchemaPatchOp},
			"Operations": []map[string]any{{"op": "add", "path": "members", "value": []map[string]any{{"value": u3.ID}}}},
		}, nil)
		assert.Equal(t, http.StatusForbidden, rrPatch.Code, "group %s under AccessConstraint closure must refuse PATCH", targetID)

		rrDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Groups/"+targetID, nil, nil)
		assert.Equal(t, http.StatusForbidden, rrDel.Code, "group %s under AccessConstraint closure must refuse DELETE", targetID)
	}

	// --- 7. ADV-04: invisible users (test_fixture & DevUserID) in a group are preserved across GET/PUT/PATCH remove/ClearMembers ---
	// Add invisible users (test_fixture + DevUserID) and human u1 into grp2Resp.
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp2Resp.ID, MemberType: store.GroupMemberTypeUser, MemberID: u1.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp2Resp.ID, MemberType: store.GroupMemberTypeUser, MemberID: uFixture.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp2Resp.ID, MemberType: store.GroupMemberTypeUser, MemberID: DevUserID, Role: store.GroupMemberRoleMember,
	}))

	// GET hides invisible users (shows only u1).
	recGetVis := doSCIMReq(t, h, f.token, http.MethodGet, "/scim/v2/Groups/"+grp2Resp.ID, nil, nil)
	require.Equal(t, http.StatusOK, recGetVis.Code, recGetVis.Body.String())
	var visGrp scim.Group
	require.NoError(t, json.Unmarshal(recGetVis.Body.Bytes(), &visGrp))
	require.Len(t, visGrp.Members, 1)
	assert.Equal(t, u1.ID, visGrp.Members[0].Value)

	// PUT with only u2 removes u1 but MUST preserve uFixture and DevUserID untouched.
	recPutPres := doSCIMReq(t, h, f.token, http.MethodPut, "/scim/v2/Groups/"+grp2Resp.ID, map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "Engineering Two",
		"members":     []map[string]any{{"value": u2.ID, "type": "User"}},
	}, nil)
	require.Equal(t, http.StatusOK, recPutPres.Code, recPutPres.Body.String())

	// Targeted PATCH remove of uFixture AND ClearMembers (remove path="members")
	// must NOT delete uFixture or DevUserID!
	recPatchRemInv := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Groups/"+grp2Resp.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": `members[value eq "` + uFixture.ID + `"]`},
			{"op": "remove", "path": "members"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recPatchRemInv.Code, recPatchRemInv.Body.String())

	afterClearMembers, err := f.s.GetGroupMembers(ctx, grp2Resp.ID)
	require.NoError(t, err)
	remainingIDs := make([]string, 0, len(afterClearMembers))
	for _, m := range afterClearMembers {
		remainingIDs = append(remainingIDs, m.MemberID)
	}
	assert.ElementsMatch(t, []string{uFixture.ID, DevUserID}, remainingIDs, "SCIM PUT, targeted PATCH remove, and ClearMembers must preserve invisible users while removing human u2")

	// --- 8. Eligible group DELETE (with nested child group & agent member) returns 204 and removes row ---
	nestedChild := &store.Group{ID: uuid.NewString(), Name: "Nested Child", Slug: "nested-child", GroupType: store.GroupTypeExplicit}
	require.NoError(t, f.s.CreateGroup(ctx, nestedChild))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: nestedChild.ID, MemberType: store.GroupMemberTypeUser, MemberID: u3.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp2Resp.ID, MemberType: store.GroupMemberTypeGroup, MemberID: nestedChild.ID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grp2Resp.ID, MemberType: store.GroupMemberTypeAgent, MemberID: agentRec.ID, Role: store.GroupMemberRoleMember,
	}))

	recDelGrp := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Groups/"+grp2Resp.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, recDelGrp.Code, recDelGrp.Body.String())
	_, err = f.s.GetGroup(ctx, grp2Resp.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestInteractiveUserLifecycle_InvalidatesProxyUserCache covers ADV-11:
// interactive PATCH suspend, POST revoke-sessions, and DELETE /api/v1/users/{id}
// invalidate ProxyUserCache locally and broadcast to peer HA replicas.
func TestInteractiveUserLifecycle_InvalidatesProxyUserCache(t *testing.T) {
	ctx := context.Background()
	f := newSCIMTestFixture(t, nil)

	peerHub := &Server{proxyUserCache: NewProxyUserCache()}
	peerHub.SetEventPublisher(f.events)
	defer peerHub.unbindProxyUserCacheInvalidationEvents()

	target := &store.User{
		ID:          uuid.NewString(),
		Email:       "interactive-cache@example.com",
		DisplayName: "Interactive Cache Target",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, target))
	seedCache := func() {
		id := NewAuthenticatedUser(target.ID, target.Email, target.DisplayName, target.Role, string(ClientTypeWeb))
		f.srv.proxyUserCache.Set(target.Email, id)
		peerHub.proxyUserCache.Set(target.Email, id)
	}
	assertEvicted := func(action string) {
		t.Helper()
		_, okLocal := f.srv.proxyUserCache.Get(target.Email)
		assert.False(t, okLocal, "%s must evict local ProxyUserCache", action)
		require.Eventually(t, func() bool {
			_, okPeer := peerHub.proxyUserCache.Get(target.Email)
			return !okPeer
		}, 2*time.Second, 10*time.Millisecond, "%s must propagate ProxyUserCache invalidation to peer replica", action)
	}

	// 1. Interactive POST /api/v1/users/{id}/revoke-sessions
	seedCache()
	recRev := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/users/"+target.ID+"/revoke-sessions", nil)
	require.Equal(t, http.StatusOK, recRev.Code, recRev.Body.String())
	assertEvicted("interactive revoke-sessions")

	// 2. Interactive PATCH /api/v1/users/{id} (suspend)
	seedCache()
	recSusp := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+target.ID, map[string]any{
		"status": store.UserStatusSuspended,
	})
	require.Equal(t, http.StatusOK, recSusp.Code, recSusp.Body.String())
	assertEvicted("interactive suspend")

	// 3. Interactive DELETE /api/v1/users/{id}
	seedCache()
	recDel := doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/users/"+target.ID, nil)
	require.Equal(t, http.StatusNoContent, recDel.Code, recDel.Body.String())
	assertEvicted("interactive delete")
}

// TestSCIMProductContract_AllOrNothingAndManagedGuards pins the SCIM 2.0
// product contract:
//  1. Provisioned users inherit the Hub's DefaultUserRole (never a separate
//     scim.default_role knob), start active even under invite_only, and
//     enforce authorized_domains on both create and email rename.
//  2. All-or-nothing opt-in: when SCIM is enabled, manual user provisioning
//     and invite endpoints return 409 Conflict, and IdP-owned fields on
//     scim_managed users and groups are read-only locally while Scion RBAC
//     bindings, user preferences, and break-glass admin suspend stay allowed.
//  3. Existing human users and explicit groups can be discovered via SCIM
//     GET filter and adopted on PUT/PATCH while duplicate POST stays 409.
//  4. Compiled default delete_mode is "deactivate" (suspend + revoke, history
//     preserved).
func TestSCIMProductContract_AllOrNothingAndManagedGuards(t *testing.T) {
	ctx := context.Background()
	f := newSCIMTestFixture(t, func(cfg *ServerConfig) {
		cfg.AuthorizedDomains = []string{"acme.example.com"}
		cfg.SCIMConfig.DeleteMode = "" // use compiled default ("deactivate")
	})
	f.srv.mu.Lock()
	f.srv.config.DefaultUserRole = store.UserRoleViewer
	f.srv.config.UserAccessMode = "invite_only"
	f.srv.mu.Unlock()
	h := f.srv.Handler()

	// Verify compiled default delete_mode is "deactivate".
	assert.Equal(t, opsettings.SCIMDeleteModeDeactivate, f.srv.effectiveSCIMConfig().DeleteMode)

	// --- 1. Hub DefaultUserRole + authorized_domains + invite_only bypass ---
	// Unauthorized domain rejected on POST /scim/v2/Users with 400 invalidValue.
	recBadDom := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "outsider@other.example.org",
		"displayName": "Outsider",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusBadRequest, recBadDom.Code, recBadDom.Body.String())
	errBadDom := decodeSCIMError(t, recBadDom)
	assert.Equal(t, scim.ScimTypeInvalidValue, errBadDom.ScimType)

	// Authorized domain succeeds even under invite_only, starts active, and
	// inherits Hub DefaultUserRole ("viewer").
	recCreate := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "alice@acme.example.com",
		"externalId":  "ext-alice-contract",
		"displayName": "Alice Contract",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recCreate.Code, recCreate.Body.String())
	var createdUser scim.User
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &createdUser))
	aliceRow, err := f.s.GetUser(ctx, createdUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, aliceRow.Status)
	assert.Equal(t, store.UserRoleViewer, aliceRow.Role, "SCIM create must inherit Hub DefaultUserRole")
	assert.True(t, aliceRow.SCIMManaged)

	// Email rename to unauthorized domain is rejected with 400 invalidValue.
	recBadRename := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+createdUser.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "userName", "value": "alice@evil.example.org"},
		},
	}, nil)
	require.Equal(t, http.StatusBadRequest, recBadRename.Code, recBadRename.Body.String())
	assert.Equal(t, scim.ScimTypeInvalidValue, decodeSCIMError(t, recBadRename).ScimType)

	// --- 2. All-or-nothing opt-in: manual provisioning & invite endpoints return 409 ---
	// Use a real super-admin session for POST /api/v1/users (which refuses dev auth).
	superAdmin := hubConfigTokenUser(t, f.s, "scim-contract-superadmin", store.SystemRoleSuperAdmin)
	origDevAuth := f.srv.authConfig.DevAuthEnabled
	f.srv.authConfig.DevAuthEnabled = false
	recProv := doSCIMUserSessionReq(t, f.srv, f.s, superAdmin, http.MethodPost, "/api/v1/users", map[string]any{
		"email": "manual@acme.example.com",
	})
	f.srv.authConfig.DevAuthEnabled = origDevAuth
	assert.Equal(t, http.StatusConflict, recProv.Code, "POST /api/v1/users must return 409 when SCIM is enabled: %s", recProv.Body.String())

	recUserInv := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/admin/users/invite", map[string]any{
		"email": "invited@acme.example.com",
	})
	assert.Equal(t, http.StatusConflict, recUserInv.Code, "POST /api/v1/admin/users/invite must return 409 when SCIM is enabled: %s", recUserInv.Body.String())

	recBulkInv := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/admin/users/invite/bulk", map[string]any{
		"emails": []string{"bulk1@acme.example.com"},
	})
	assert.Equal(t, http.StatusConflict, recBulkInv.Code, "POST /api/v1/admin/users/invite/bulk must return 409 when SCIM is enabled: %s", recBulkInv.Body.String())

	recInvCode := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/admin/invites", map[string]any{
		"expiresIn": "24h",
	})
	assert.Equal(t, http.StatusConflict, recInvCode.Code, "POST /api/v1/admin/invites must return 409 when SCIM is enabled: %s", recInvCode.Body.String())

	// --- 3. scim_managed user local edit locks vs. break-glass/RBAC/prefs ---
	// Local displayName edit blocked with 409.
	recNameEdit := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+createdUser.ID, map[string]any{
		"displayName": "Locally Renamed",
	})
	assert.Equal(t, http.StatusConflict, recNameEdit.Code, "local displayName edit on scim_managed user must return 409: %s", recNameEdit.Body.String())

	// Local preferences edit is allowed (not IdP-owned).
	recPrefs := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+createdUser.ID, map[string]any{
		"preferences": map[string]any{"theme": "dark"},
	})
	assert.Equal(t, http.StatusOK, recPrefs.Code, "preferences edit on scim_managed user must succeed: %s", recPrefs.Body.String())

	// Scion-local RBAC role promotion is allowed.
	recRole := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+createdUser.ID, map[string]any{
		"role": store.UserRoleMember,
	})
	assert.Equal(t, http.StatusOK, recRole.Code, "local RBAC role update on scim_managed user must succeed: %s", recRole.Body.String())

	// Break-glass admin suspend is allowed, while local reactivation is blocked (409).
	recSusp := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+createdUser.ID, map[string]any{
		"status": store.UserStatusSuspended,
	})
	require.Equal(t, http.StatusOK, recSusp.Code, "break-glass suspend on scim_managed user must succeed: %s", recSusp.Body.String())

	recReact := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+createdUser.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	assert.Equal(t, http.StatusConflict, recReact.Code, "local reactivation of scim_managed user must return 409: %s", recReact.Body.String())

	// SCIM itself can reactivate a non-privileged user.
	recSCIMReact := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+createdUser.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": true},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recSCIMReact.Code, recSCIMReact.Body.String())

	// --- 4. scim_managed group local edit/delete/human-member locks ---
	recGrp := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "SCIM Locked Eng",
		"externalId":  "ext-grp-locked",
		"members":     []map[string]any{{"value": createdUser.ID}},
	}, nil)
	require.Equal(t, http.StatusCreated, recGrp.Code, recGrp.Body.String())
	var grp scim.Group
	require.NoError(t, json.Unmarshal(recGrp.Body.Bytes(), &grp))

	recGrpRename := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+grp.ID, map[string]any{
		"name": "Locally Renamed Group",
	})
	assert.Equal(t, http.StatusConflict, recGrpRename.Code, "local rename of scim_managed group must return 409: %s", recGrpRename.Body.String())

	recGrpDel := doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grp.ID, nil)
	assert.Equal(t, http.StatusConflict, recGrpDel.Code, "local delete of scim_managed group must return 409: %s", recGrpDel.Body.String())

	otherUser := &store.User{
		ID: uuid.NewString(), Email: "other@acme.example.com", DisplayName: "Other",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Kind: store.UserKindHuman,
	}
	require.NoError(t, f.s.CreateUser(ctx, otherUser))

	recAddMem := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/groups/"+grp.ID+"/members", map[string]any{
		"memberType": store.GroupMemberTypeUser,
		"memberId":   otherUser.ID,
		"role":       store.GroupMemberRoleMember,
	})
	assert.Equal(t, http.StatusConflict, recAddMem.Code, "local human member add on scim_managed group must return 409: %s", recAddMem.Body.String())

	recRemMem := doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grp.ID+"/members/user/"+createdUser.ID, nil)
	assert.Equal(t, http.StatusConflict, recRemMem.Code, "local human member remove on scim_managed group must return 409: %s", recRemMem.Body.String())

	// --- 5. Adoption of pre-existing non-SCIM user and group via GET filter -> PATCH ---
	// Duplicate POST on existing email stays RFC 7644 409 uniqueness.
	recDupPost := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":  []string{scim.SchemaCoreUser},
		"userName": otherUser.Email,
		"active":   true,
	}, nil)
	require.Equal(t, http.StatusConflict, recDupPost.Code)
	assert.Equal(t, scim.ScimTypeUniqueness, decodeSCIMError(t, recDupPost).ScimType)

	// GET filter finds pre-existing non-SCIM user and PATCH adopts it.
	recFind := doSCIMReq(t, h, f.token, http.MethodGet, `/scim/v2/Users?filter=userName+eq+%22other%40acme.example.com%22`, nil, nil)
	require.Equal(t, http.StatusOK, recFind.Code, recFind.Body.String())
	assert.Contains(t, recFind.Body.String(), otherUser.ID)

	recAdoptUser := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+otherUser.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "externalId", "value": "ext-adopted-other"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recAdoptUser.Code, recAdoptUser.Body.String())
	adoptedRow, err := f.s.GetUser(ctx, otherUser.ID)
	require.NoError(t, err)
	assert.True(t, adoptedRow.SCIMManaged)
	assert.Equal(t, "ext-adopted-other", adoptedRow.SCIMExternalID)

	// Pre-existing explicit group adopted via GET filter -> PATCH.
	preGrp := &store.Group{ID: uuid.NewString(), Name: "PreExisting Team", Slug: "preexisting-team", GroupType: store.GroupTypeExplicit}
	require.NoError(t, f.s.CreateGroup(ctx, preGrp))
	recFindGrp := doSCIMReq(t, h, f.token, http.MethodGet, `/scim/v2/Groups?filter=displayName+eq+%22PreExisting+Team%22`, nil, nil)
	require.Equal(t, http.StatusOK, recFindGrp.Code, recFindGrp.Body.String())
	assert.Contains(t, recFindGrp.Body.String(), preGrp.ID)

	recAdoptGrp := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Groups/"+preGrp.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "externalId", "value": "ext-adopted-grp"},
		},
	}, nil)
	require.Equal(t, http.StatusOK, recAdoptGrp.Code, recAdoptGrp.Body.String())
	adoptedGrp, err := f.s.GetGroup(ctx, preGrp.ID)
	require.NoError(t, err)
	assert.True(t, adoptedGrp.SCIMManaged)
	assert.Equal(t, "ext-adopted-grp", adoptedGrp.SCIMExternalID)

	// --- 6. Default delete_mode ("deactivate") suspends and preserves user record ---
	recDefaultDel := doSCIMReq(t, h, f.token, http.MethodDelete, "/scim/v2/Users/"+createdUser.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, recDefaultDel.Code, recDefaultDel.Body.String())
	aliceAfterDel, err := f.s.GetUser(ctx, createdUser.ID)
	require.NoError(t, err, "default delete_mode=deactivate must preserve user row")
	assert.Equal(t, store.UserStatusSuspended, aliceAfterDel.Status)
}

func assertSCIMManagedConflict(t *testing.T, rec *httptest.ResponseRecorder, msg string) {
	t.Helper()
	require.Equal(t, http.StatusConflict, rec.Code, "%s: body=%s", msg, rec.Body.String())
	var body struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "%s: body=%s", msg, rec.Body.String())
	assert.Equal(t, "scim_managed", body.Error.Details["reason"], "%s: body=%s", msg, rec.Body.String())
}

// TestSCIMPrivilegedUserReactivationDeadlockFix verifies that privileged
// scim_managed users (for whom SCIM reactivation is unconditionally refused
// with 403 Forbidden) can be reactivated locally via interactive
// PATCH /api/v1/users/{id} {"status":"active"}, while local displayName edits
// remain locked and non-privileged scim_managed reactivation still returns
// 409 Conflict (reason: scim_managed).
func TestSCIMPrivilegedUserReactivationDeadlockFix(t *testing.T) {
	ctx := context.Background()
	f := newSCIMTestFixture(t, func(cfg *ServerConfig) {
		cfg.AdminEmails = []string{"bootstrap-admin@example.com", "cfg-admin@example.com"}
	})
	h := f.srv.Handler()

	// Seed a backup super-admin so non-last admin deactivation is allowed.
	_ = createSuperAdminUser(t, f.s, "backup-super@example.com")

	// (a) Non-last admin suspended via SCIM PATCH active=false (sets SCIMManaged=true),
	// then reactivated via interactive PATCH /api/v1/users/{id} {"status":"active"}.
	admin2 := createSuperAdminUser(t, f.s, "admin2@example.com")
	recSCIMSusp := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin2.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recSCIMSusp.Code, recSCIMSusp.Body.String())
	admin2Row, err := f.s.GetUser(ctx, admin2.ID)
	require.NoError(t, err)
	require.True(t, admin2Row.SCIMManaged)
	require.Equal(t, store.UserStatusSuspended, admin2Row.Status)

	// SCIM cannot reactivate a privileged user (403 Forbidden).
	recSCIMReact := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+admin2.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": true}},
	}, nil)
	assert.Equal(t, http.StatusForbidden, recSCIMReact.Code, recSCIMReact.Body.String())

	// Local displayName edit on scim_managed privileged user is still blocked (409 scim_managed).
	recAdminName := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+admin2.ID, map[string]any{
		"displayName": "Blocked Local Rename",
	})
	assertSCIMManagedConflict(t, recAdminName, "displayName edit on scim_managed admin must stay locked")

	// Interactive local reactivation succeeds (200 OK).
	recAdminReact := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+admin2.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, recAdminReact.Code, "interactive reactivation of suspended scim_managed admin must succeed: %s", recAdminReact.Body.String())
	admin2Row, err = f.s.GetUser(ctx, admin2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, admin2Row.Status)

	// (b1) SCIM-provisioned user promoted locally to admin, suspended via SCIM,
	// then reactivated locally via interactive PATCH /api/v1/users/{id}.
	recProvAdmin := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "promoted-scim@example.com",
		"displayName": "Promoted SCIM User",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recProvAdmin.Code, recProvAdmin.Body.String())
	var promotedSCIM scim.User
	require.NoError(t, json.Unmarshal(recProvAdmin.Body.Bytes(), &promotedSCIM))

	recPromote := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+promotedSCIM.ID, map[string]any{
		"role": store.UserRoleAdmin,
	})
	require.Equal(t, http.StatusOK, recPromote.Code, recPromote.Body.String())

	recSuspPromoted := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+promotedSCIM.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recSuspPromoted.Code, recSuspPromoted.Body.String())

	recReactPromoted := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+promotedSCIM.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, recReactPromoted.Code, "interactive reactivation of promoted scim_managed user must succeed: %s", recReactPromoted.Body.String())
	promotedRow, err := f.s.GetUser(ctx, promotedSCIM.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, promotedRow.Status)

	// (b2) SCIM-provisioned user granted a direct system-scope role binding (hub-admin),
	// suspended, then reactivated locally via interactive PATCH /api/v1/users/{id}.
	recProvSys := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "sysbound-scim@example.com",
		"displayName": "SysBound SCIM User",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recProvSys.Code, recProvSys.Body.String())
	var sysBoundSCIM scim.User
	require.NoError(t, json.Unmarshal(recProvSys.Body.Bytes(), &sysBoundSCIM))

	hubAdminRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      sysBoundSCIM.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	recSuspSys := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+sysBoundSCIM.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recSuspSys.Code, recSuspSys.Body.String())

	// SCIM reactivation refused with 403 because of direct system-scope binding.
	recSCIMReactSys := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+sysBoundSCIM.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": true}},
	}, nil)
	assert.Equal(t, http.StatusForbidden, recSCIMReactSys.Code, recSCIMReactSys.Body.String())

	// Interactive local reactivation succeeds.
	recReactSys := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+sysBoundSCIM.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, recReactSys.Code, "interactive reactivation of system-binding scim_managed user must succeed: %s", recReactSys.Body.String())
	sysRow, err := f.s.GetUser(ctx, sysBoundSCIM.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, sysRow.Status)

	// (b3) SCIM-managed user matching server.admin_emails (even with Role=="member")
	// can also be reactivated locally.
	cfgAdminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "cfg-admin@example.com",
		DisplayName: "Config Admin Email",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusSuspended,
		Kind:        store.UserKindHuman,
		SCIMManaged: true,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateUser(ctx, cfgAdminUser))
	recReactCfgAdmin := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+cfgAdminUser.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, recReactCfgAdmin.Code, "interactive reactivation of admin_emails scim_managed user must succeed: %s", recReactCfgAdmin.Body.String())

	// (c) Non-privileged scim_managed user local reactivation still returns 409 (reason: scim_managed).
	recProvMember := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "regular-scim@example.com",
		"displayName": "Regular SCIM User",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recProvMember.Code, recProvMember.Body.String())
	var regularSCIM scim.User
	require.NoError(t, json.Unmarshal(recProvMember.Body.Bytes(), &regularSCIM))

	recSuspRegular := doSCIMReq(t, h, f.token, http.MethodPatch, "/scim/v2/Users/"+regularSCIM.ID, map[string]any{
		"schemas":    []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
	}, nil)
	require.Equal(t, http.StatusOK, recSuspRegular.Code, recSuspRegular.Body.String())

	recReactRegular := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+regularSCIM.ID, map[string]any{
		"status": store.UserStatusActive,
	})
	assertSCIMManagedConflict(t, recReactRegular, "non-privileged scim_managed local reactivation must still return 409 scim_managed")
}

// TestSCIMManagedLocksGatedOnSCIMEnabled verifies that local write locks on
// scim_managed users and groups only apply while SCIM provisioning is enabled:
// disabling SCIM unlocks local edits/reactivation/group management, and
// re-enabling SCIM re-applies the 409 Conflict (reason: scim_managed) locks.
func TestSCIMManagedLocksGatedOnSCIMEnabled(t *testing.T) {
	ctx := context.Background()
	f := newSCIMTestFixture(t, nil)
	h := f.srv.Handler()

	// Provision two SCIM users and two SCIM groups while SCIM is enabled.
	recAlice := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "alice-toggle@example.com",
		"displayName": "Alice Toggle",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recAlice.Code, recAlice.Body.String())
	var alice scim.User
	require.NoError(t, json.Unmarshal(recAlice.Body.Bytes(), &alice))

	recBob := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "bob-toggle@example.com",
		"displayName": "Bob Toggle",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recBob.Code, recBob.Body.String())
	var bob scim.User
	require.NoError(t, json.Unmarshal(recBob.Body.Bytes(), &bob))

	recGrp1 := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "SCIM Toggle Keep",
		"members":     []map[string]any{{"value": alice.ID}},
	}, nil)
	require.Equal(t, http.StatusCreated, recGrp1.Code, recGrp1.Body.String())
	var grpKeep scim.Group
	require.NoError(t, json.Unmarshal(recGrp1.Body.Bytes(), &grpKeep))

	recGrp2 := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "SCIM Toggle Delete",
	}, nil)
	require.Equal(t, http.StatusCreated, recGrp2.Code, recGrp2.Body.String())
	var grpDel scim.Group
	require.NoError(t, json.Unmarshal(recGrp2.Body.Bytes(), &grpDel))

	// Suspend alice while SCIM is enabled so we can test reactivation.
	recSusp := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"status": store.UserStatusSuspended,
	})
	require.Equal(t, http.StatusOK, recSusp.Code, recSusp.Body.String())

	// Disable SCIM provisioning via admin config API.
	recDisable := doSCIMAdminReq(t, f.srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"enabled": false,
	})
	require.Equal(t, http.StatusOK, recDisable.Code, recDisable.Body.String())
	require.False(t, f.srv.isSCIMProvisioningEnabled())

	// With SCIM disabled, all local user and group operations succeed.
	recUserEdit := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Alice Local Edit",
		"status":      store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, recUserEdit.Code, "user edit + reactivation must succeed when SCIM is disabled: %s", recUserEdit.Body.String())
	aliceRow, err := f.s.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	assert.Equal(t, "Alice Local Edit", aliceRow.DisplayName)
	assert.Equal(t, store.UserStatusActive, aliceRow.Status)

	recGrpUpdate := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+grpKeep.ID, map[string]any{
		"name": "Locally Renamed While Disabled",
	})
	require.Equal(t, http.StatusOK, recGrpUpdate.Code, "group update must succeed when SCIM is disabled: %s", recGrpUpdate.Body.String())

	recAddMem := doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/groups/"+grpKeep.ID+"/members", map[string]any{
		"memberType": store.GroupMemberTypeUser,
		"memberId":   bob.ID,
		"role":       store.GroupMemberRoleMember,
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, recAddMem.Code, "human member add must succeed when SCIM is disabled: %s", recAddMem.Body.String())

	recRemMem := doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grpKeep.ID+"/members/user/"+bob.ID, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, recRemMem.Code, "human member remove must succeed when SCIM is disabled: %s", recRemMem.Body.String())

	recDelGrp := doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grpDel.ID, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, recDelGrp.Code, "group delete must succeed when SCIM is disabled: %s", recDelGrp.Body.String())

	// Re-enable SCIM provisioning and confirm all scim_managed locks re-engage with 409.
	recReenable := doSCIMAdminReq(t, f.srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
		"enabled": true,
	})
	require.Equal(t, http.StatusOK, recReenable.Code, recReenable.Body.String())
	require.True(t, f.srv.isSCIMProvisioningEnabled())

	recSuspAgain := doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"status": store.UserStatusSuspended,
	})
	require.Equal(t, http.StatusOK, recSuspAgain.Code, recSuspAgain.Body.String())

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"displayName": "Blocked After Re-enable",
	}), "user displayName must re-lock after SCIM re-enable")

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+alice.ID, map[string]any{
		"status": store.UserStatusActive,
	}), "non-privileged user reactivation must re-lock after SCIM re-enable")

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+grpKeep.ID, map[string]any{
		"name": "Blocked Rename After Re-enable",
	}), "group update must re-lock after SCIM re-enable")

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodPost, "/api/v1/groups/"+grpKeep.ID+"/members", map[string]any{
		"memberType": store.GroupMemberTypeUser,
		"memberId":   bob.ID,
		"role":       store.GroupMemberRoleMember,
	}), "group add human member must re-lock after SCIM re-enable")

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grpKeep.ID+"/members/user/"+alice.ID, nil),
		"group remove human member must re-lock after SCIM re-enable")

	assertSCIMManagedConflict(t, doSCIMAdminReq(t, f.srv, http.MethodDelete, "/api/v1/groups/"+grpKeep.ID, nil),
		"group delete must re-lock after SCIM re-enable")
}

func TestSCIMEndpoints_UsersAndGroupsProjection(t *testing.T) {
	f := newSCIMTestFixture(t, nil)
	ctx := context.Background()
	h := f.srv.Handler()

	// Create a SCIM-provisioned user with an externalId and a regular local user.
	recSCIMUser := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "proj-scim@example.com",
		"externalId":  "ext-proj-user-secret-id",
		"displayName": "SCIM Projected User",
		"active":      true,
	}, nil)
	require.Equal(t, http.StatusCreated, recSCIMUser.Code, recSCIMUser.Body.String())
	var scimUser scim.User
	require.NoError(t, json.Unmarshal(recSCIMUser.Body.Bytes(), &scimUser))

	localUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "proj-local@example.com",
		DisplayName: "Local User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateUser(ctx, localUser))

	// Suspended non-privileged SCIM user -> scimReactivateBlocked: true.
	recSCIMSuspended := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Users", map[string]any{
		"schemas":     []string{scim.SchemaCoreUser},
		"userName":    "proj-scim-susp@example.com",
		"externalId":  "ext-proj-susp-secret-id",
		"displayName": "SCIM Suspended Non-Privileged",
		"active":      false,
	}, nil)
	require.Equal(t, http.StatusCreated, recSCIMSuspended.Code, recSCIMSuspended.Body.String())
	var scimSuspendedUser scim.User
	require.NoError(t, json.Unmarshal(recSCIMSuspended.Body.Bytes(), &scimSuspendedUser))

	// Suspended SCIM user with Role=="member" but a direct hub-admin system role binding
	// -> privileged under isSCIMPrivilegedUser -> scimReactivateBlocked must be false/omitted.
	hubAdminRD, err := f.s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	require.NotNil(t, hubAdminRD)
	hubAdminSCIMUser := &store.User{
		ID:             uuid.NewString(),
		Email:          "proj-scim-hubadmin@example.com",
		DisplayName:    "SCIM Suspended Hub Admin",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusSuspended,
		Kind:           store.UserKindHuman,
		SCIMManaged:    true,
		SCIMExternalID: "ext-proj-hubadmin-secret-id",
		Created:        time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateUser(ctx, hubAdminSCIMUser))
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdminSCIMUser.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	// Suspended SCIM user whose email is in server.hub.admin_emails (bootstrap-admin@example.com)
	// with Role=="member" -> privileged under isSCIMPrivilegedUser -> scimReactivateBlocked omitted.
	adminEmailSCIMUser := &store.User{
		ID:             uuid.NewString(),
		Email:          "bootstrap-admin@example.com",
		DisplayName:    "SCIM Suspended Admin Email",
		Role:           store.UserRoleMember,
		Status:         store.UserStatusSuspended,
		Kind:           store.UserKindHuman,
		SCIMManaged:    true,
		SCIMExternalID: "ext-proj-adminemail-secret-id",
		Created:        time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateUser(ctx, adminEmailSCIMUser))

	// Create a SCIM-provisioned group with an externalId and a regular local group.
	recSCIMGroup := doSCIMReq(t, h, f.token, http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaCoreGroup},
		"displayName": "SCIM Projected Group",
		"externalId":  "ext-proj-group-secret-id",
		"members":     []map[string]any{{"value": localUser.ID}},
	}, nil)
	require.Equal(t, http.StatusCreated, recSCIMGroup.Code, recSCIMGroup.Body.String())
	var scimGroup scim.Group
	require.NoError(t, json.Unmarshal(recSCIMGroup.Body.Bytes(), &scimGroup))

	localGroup := &store.Group{
		ID:        uuid.NewString(),
		Name:      "Local Projected Group",
		Slug:      "local-projected-group",
		GroupType: store.GroupTypeExplicit,
		Created:   time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateGroup(ctx, localGroup))
	require.NoError(t, f.s.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    localGroup.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   localUser.ID,
		Role:       store.GroupMemberRoleMember,
	}))

	assertNoExternalID := func(t *testing.T, body string) {
		t.Helper()
		assert.NotContains(t, body, "scimExternalId")
		assert.NotContains(t, body, "scim_external_id")
		assert.NotContains(t, body, "SCIMExternalID")
		assert.NotContains(t, body, "ext-proj-user-secret-id")
		assert.NotContains(t, body, "ext-proj-susp-secret-id")
		assert.NotContains(t, body, "ext-proj-hubadmin-secret-id")
		assert.NotContains(t, body, "ext-proj-adminemail-secret-id")
		assert.NotContains(t, body, "ext-proj-group-secret-id")
	}

	findByID := func(t *testing.T, rawList []map[string]any, id string) map[string]any {
		t.Helper()
		for _, item := range rawList {
			if item["id"] == id {
				return item
			}
		}
		t.Fatalf("item with id %q not found in list", id)
		return nil
	}

	t.Run("SCIM enabled exposes scimManaged and scimReactivateBlocked on users and groups and never externalId", func(t *testing.T) {
		// GET /api/v1/users
		rec := doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var listUsers struct {
			Users []map[string]any `json:"users"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listUsers))

		scimU := findByID(t, listUsers.Users, scimUser.ID)
		assert.Equal(t, true, scimU["scimManaged"])
		_, hasActiveBlocked := scimU["scimReactivateBlocked"]
		assert.False(t, hasActiveBlocked, "active SCIM user must omit scimReactivateBlocked")

		suspNonPrivU := findByID(t, listUsers.Users, scimSuspendedUser.ID)
		assert.Equal(t, true, suspNonPrivU["scimManaged"])
		assert.Equal(t, true, suspNonPrivU["scimReactivateBlocked"], "suspended non-privileged SCIM user must set scimReactivateBlocked=true")

		suspHubAdminU := findByID(t, listUsers.Users, hubAdminSCIMUser.ID)
		assert.Equal(t, true, suspHubAdminU["scimManaged"])
		_, hasHubAdminBlocked := suspHubAdminU["scimReactivateBlocked"]
		assert.False(t, hasHubAdminBlocked, "suspended SCIM user with hub-admin system role binding must omit scimReactivateBlocked")

		suspAdminEmailU := findByID(t, listUsers.Users, adminEmailSCIMUser.ID)
		assert.Equal(t, true, suspAdminEmailU["scimManaged"])
		_, hasAdminEmailBlocked := suspAdminEmailU["scimReactivateBlocked"]
		assert.False(t, hasAdminEmailBlocked, "suspended SCIM user in admin_emails must omit scimReactivateBlocked")

		localU := findByID(t, listUsers.Users, localUser.ID)
		_, hasLocalFlag := localU["scimManaged"]
		assert.False(t, hasLocalFlag, "non-SCIM user must omit scimManaged")
		_, hasLocalBlocked := localU["scimReactivateBlocked"]
		assert.False(t, hasLocalBlocked, "non-SCIM user must omit scimReactivateBlocked")

		// GET /api/v1/users/{id} (active SCIM user)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users/"+scimUser.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var gotUser map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		assert.Equal(t, true, gotUser["scimManaged"])
		_, hasFlag := gotUser["scimReactivateBlocked"]
		assert.False(t, hasFlag, "active SCIM user must omit scimReactivateBlocked")

		// GET /api/v1/users/{id} (suspended non-privileged SCIM user)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users/"+scimSuspendedUser.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		assert.Equal(t, true, gotUser["scimManaged"])
		assert.Equal(t, true, gotUser["scimReactivateBlocked"])

		// GET /api/v1/users/{id} (suspended hub-admin binding SCIM user)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users/"+hubAdminSCIMUser.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		assert.Equal(t, true, gotUser["scimManaged"])
		_, hasFlag = gotUser["scimReactivateBlocked"]
		assert.False(t, hasFlag)

		// GET /api/v1/users/{id} (local user)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users/"+localUser.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		_, hasFlag = gotUser["scimManaged"]
		assert.False(t, hasFlag, "non-SCIM user must omit scimManaged")

		// PATCH /api/v1/users/{id} (ADV-04: projects scimManaged & scimReactivateBlocked without _capabilities)
		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+scimUser.ID, map[string]any{
			"preferences": map[string]any{"theme": "dark"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		assert.Equal(t, true, gotUser["scimManaged"])
		_, hasFlag = gotUser["scimReactivateBlocked"]
		assert.False(t, hasFlag, "active SCIM user PATCH must omit scimReactivateBlocked")
		_, hasCap := gotUser["_capabilities"]
		assert.False(t, hasCap, "PATCH /api/v1/users/{id} must not add _capabilities")

		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+scimSuspendedUser.ID, map[string]any{
			"preferences": map[string]any{"theme": "light"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		assert.Equal(t, true, gotUser["scimManaged"])
		assert.Equal(t, true, gotUser["scimReactivateBlocked"])
		_, hasCap = gotUser["_capabilities"]
		assert.False(t, hasCap, "PATCH /api/v1/users/{id} must not add _capabilities")

		// GET /api/v1/groups
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/groups", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var listGroups struct {
			Groups []map[string]any `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listGroups))
		scimG := findByID(t, listGroups.Groups, scimGroup.ID)
		assert.Equal(t, true, scimG["scimManaged"])
		localG := findByID(t, listGroups.Groups, localGroup.ID)
		_, hasLocalGrpFlag := localG["scimManaged"]
		assert.False(t, hasLocalGrpFlag, "non-SCIM group must omit scimManaged")

		// GET /api/v1/groups/{id} (SCIM group)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/groups/"+scimGroup.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var gotGroup map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		assert.Equal(t, true, gotGroup["scimManaged"])

		// GET /api/v1/groups/{id} (local group)
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/groups/"+localGroup.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		gotGroup = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		_, hasFlag = gotGroup["scimManaged"]
		assert.False(t, hasFlag, "non-SCIM group must omit scimManaged")

		// GET /api/v1/users/me/groups (ADV-03: projects scimManaged on user's groups)
		rec = doSCIMUserSessionReq(t, f.srv, f.s, localUser.ID, http.MethodGet, "/api/v1/users/me/groups", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var myGroups struct {
			Groups []map[string]any `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &myGroups))
		mySCIMG := findByID(t, myGroups.Groups, scimGroup.ID)
		assert.Equal(t, true, mySCIMG["scimManaged"])
		_, hasMyCap := mySCIMG["_capabilities"]
		assert.False(t, hasMyCap, "GET /api/v1/users/me/groups must not add _capabilities")
		myLocalG := findByID(t, myGroups.Groups, localGroup.ID)
		_, hasMyLocalFlag := myLocalG["scimManaged"]
		assert.False(t, hasMyLocalFlag, "non-SCIM group in /users/me/groups must omit scimManaged")

		// PATCH /api/v1/groups/{id} (ADV-04: projects scimManaged without _capabilities)
		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+scimGroup.ID, map[string]any{
			"labels": map[string]string{"env": "prod"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotGroup = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		assert.Equal(t, true, gotGroup["scimManaged"])
		_, hasGrpCap := gotGroup["_capabilities"]
		assert.False(t, hasGrpCap, "PATCH /api/v1/groups/{id} must not add _capabilities")

		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+localGroup.ID, map[string]any{
			"labels": map[string]string{"env": "dev"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		gotGroup = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		_, hasFlag = gotGroup["scimManaged"]
		assert.False(t, hasFlag, "non-SCIM group PATCH must omit scimManaged")
	})

	t.Run("SCIM disabled omits scimManaged and scimReactivateBlocked on all user and group endpoints", func(t *testing.T) {
		recDisable := doSCIMAdminReq(t, f.srv, http.MethodPut, "/api/v1/admin/scim/config", map[string]any{
			"enabled": false,
		})
		require.Equal(t, http.StatusOK, recDisable.Code, recDisable.Body.String())
		require.False(t, f.srv.isSCIMProvisioningEnabled())

		// GET /api/v1/users
		rec := doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var listUsers struct {
			Users []map[string]any `json:"users"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listUsers))
		scimU := findByID(t, listUsers.Users, scimUser.ID)
		_, hasFlag := scimU["scimManaged"]
		assert.False(t, hasFlag, "scimManaged must be omitted when SCIM is disabled")
		suspU := findByID(t, listUsers.Users, scimSuspendedUser.ID)
		_, hasFlag = suspU["scimManaged"]
		assert.False(t, hasFlag, "scimManaged must be omitted when SCIM is disabled")
		_, hasBlocked := suspU["scimReactivateBlocked"]
		assert.False(t, hasBlocked, "scimReactivateBlocked must be omitted when SCIM is disabled")

		// GET /api/v1/users/{id}
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/users/"+scimSuspendedUser.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var gotUser map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		_, hasFlag = gotUser["scimManaged"]
		assert.False(t, hasFlag, "scimManaged must be omitted when SCIM is disabled")
		_, hasBlocked = gotUser["scimReactivateBlocked"]
		assert.False(t, hasBlocked, "scimReactivateBlocked must be omitted when SCIM is disabled")

		// PATCH /api/v1/users/{id}
		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/users/"+scimSuspendedUser.ID, map[string]any{
			"preferences": map[string]any{"theme": "system"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotUser = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotUser))
		_, hasFlag = gotUser["scimManaged"]
		assert.False(t, hasFlag, "PATCH /api/v1/users/{id} must omit scimManaged when SCIM is disabled")
		_, hasBlocked = gotUser["scimReactivateBlocked"]
		assert.False(t, hasBlocked, "PATCH /api/v1/users/{id} must omit scimReactivateBlocked when SCIM is disabled")

		// GET /api/v1/groups
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/groups", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var listGroups struct {
			Groups []map[string]any `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listGroups))
		scimG := findByID(t, listGroups.Groups, scimGroup.ID)
		_, hasFlag = scimG["scimManaged"]
		assert.False(t, hasFlag, "scimManaged must be omitted when SCIM is disabled")

		// GET /api/v1/groups/{id}
		rec = doSCIMAdminReq(t, f.srv, http.MethodGet, "/api/v1/groups/"+scimGroup.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var gotGroup map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		_, hasFlag = gotGroup["scimManaged"]
		assert.False(t, hasFlag, "scimManaged must be omitted when SCIM is disabled")

		// GET /api/v1/users/me/groups
		rec = doSCIMUserSessionReq(t, f.srv, f.s, localUser.ID, http.MethodGet, "/api/v1/users/me/groups", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		var myGroups struct {
			Groups []map[string]any `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &myGroups))
		mySCIMG := findByID(t, myGroups.Groups, scimGroup.ID)
		_, hasFlag = mySCIMG["scimManaged"]
		assert.False(t, hasFlag, "/users/me/groups must omit scimManaged when SCIM is disabled")

		// PATCH /api/v1/groups/{id}
		rec = doSCIMAdminReq(t, f.srv, http.MethodPatch, "/api/v1/groups/"+scimGroup.ID, map[string]any{
			"labels": map[string]string{"env": "staging"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertNoExternalID(t, rec.Body.String())
		gotGroup = nil
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotGroup))
		_, hasFlag = gotGroup["scimManaged"]
		assert.False(t, hasFlag, "PATCH /api/v1/groups/{id} must omit scimManaged when SCIM is disabled")
	})
}
