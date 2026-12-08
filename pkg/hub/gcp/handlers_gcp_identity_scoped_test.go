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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
)

// Coverage for the top-level /api/v1/gcp-service-accounts route (P4 item C).
//
// The validation cases carry most of the weight. Each one is a request the
// server could plausibly have repaired instead of refused, and the repair would
// have produced a plausible-looking 200 for a question the client did not ask.

func TestGCPSA_TopLevel_ListByProjectScope(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	mine, hub := seedT4aListMix(t, ctx, s, owner, project)

	emails := topLevelSAEmails(t, deps, svc, owner,
		fmt.Sprintf("scope=project&scopeId=%s", project.ID))
	require.ElementsMatch(t, []string{mine}, emails,
		"scope=project must return only that project's SAs; hub-scoped %q leaked", hub)
}

func TestGCPSA_TopLevel_ListByProjectScope_IncludeHubScoped(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	mine, hub := seedT4aListMix(t, ctx, s, owner, project)

	emails := topLevelSAEmails(t, deps, svc, owner,
		fmt.Sprintf("scope=project&scopeId=%s&includeHubScoped=true", project.ID))
	require.ElementsMatch(t, []string{mine, hub}, emails,
		"the union must add hub-scoped SAs without reaching other projects")
}

// scope=hub carries no scopeId, which is the shape P5's picker sends. The
// assertion that matters is the negative half: no project-scoped account
// appears, so hub scope is a real filter and not a synonym for "everything".
func TestGCPSA_TopLevel_ListByHubScope_NoScopeIDRequired(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	_, hub := seedT4aListMix(t, ctx, s, owner, project)

	emails := topLevelSAEmails(t, deps, svc, owner, "scope=hub")
	require.ElementsMatch(t, []string{hub}, emails,
		"scope=hub must return hub-scoped SAs and only those")
}

// An ordinary hub member, not just the project owner, can list hub-scoped
// accounts. This is the list-side counterpart of the accepted exposure pinned
// in TestGCPSA_Get_HubScoped_HubMemberCanRead: hub-member-read-all grants
// read+list at hub scope to every user. P5's picker depends on it, so a change
// that narrows it should fail here rather than surface as an empty dropdown.
func TestGCPSA_TopLevel_ListByHubScope_HubMemberCanList(t *testing.T) {
	deps, svc, s, owner, member, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	_, hub := seedT4aListMix(t, ctx, s, owner, project)

	emails := topLevelSAEmails(t, deps, svc, member, "scope=hub")
	require.ElementsMatch(t, []string{hub}, emails,
		"an ordinary hub member must be able to list hub-scoped SAs")
}

// Validation. Grouped because the shared property is what matters: each of
// these is refused rather than repaired.
func TestGCPSA_TopLevel_ScopeValidation(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	seedT4aListMix(t, ctx, s, owner, project)

	cases := []struct {
		name  string
		query string
		why   string
	}{
		{
			name:  "MissingScope",
			query: "",
			why: "no default scope: an unfiltered list would be a cross-project " +
				"enumeration of every SA on the hub, which no existing route offers",
		},
		{
			name:  "UnknownScope",
			query: "scope=global",
			why: "hub scope is spelled \"hub\". \"global\" is the template " +
				"vocabulary and is not silently translated",
		},
		{
			name:  "UserScopeNotSupported",
			query: "scope=user",
			why:   "a real store.Scope value, but not one this route serves",
		},
		{
			name:  "ProjectScopeWithoutScopeID",
			query: "scope=project",
			why:   "would otherwise select every project's SAs at once",
		},
		{
			name:  "HubScopeWithClientSuppliedScopeID",
			query: "scope=hub&scopeId=some-other-hub",
			why: "the server resolves the hub's ID; accepting one from the client " +
				"would let a request name a hub that is not this one",
		},
		{
			name:  "HubScopeWithEmptyScopeID",
			query: "scope=hub&scopeId=",
			why: "presence is what is checked, not emptiness -- otherwise " +
				"?scopeId= slips past a rule that ?scopeId=x does not",
		},
		{
			name:  "IncludeHubScopedWithHubScope",
			query: "scope=hub&includeHubScoped=true",
			why:   "already implied; accepting it would make a no-op look meaningful",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodGet,
				"/api/v1/gcp-service-accounts?"+tc.query, nil)
			require.Equal(t, http.StatusBadRequest, rec.Code,
				"%s: %s (got %s)", tc.name, tc.why, rec.Body.String())
		})
	}
}

// A project that does not exist is a 404, not an empty list. The distinction is
// invisible to the caller otherwise, and a typo'd project ID reading as "this
// project has no service accounts" is the kind of answer that gets believed.
func TestGCPSA_TopLevel_UnknownProjectIs404(t *testing.T) {
	deps, svc, _, owner, _, _, _ := newT4aAuthzTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodGet,
		"/api/v1/gcp-service-accounts?scope=project&scopeId="+hubtestutil.TID("project-does-not-exist"), nil)
	require.Equal(t, http.StatusNotFound, rec.Code,
		"unknown project should 404, not return an empty list; got: %s", rec.Body.String())
}

// The top-level create for project scope must be the same operation as the
// nested one, not a parallel implementation of it. Asserted through
// authorization, since that is where a second implementation would most likely
// have diverged: the nested route requires project ActionManage, so this one
// must deny an ordinary member too.
func TestGCPSA_TopLevel_CreateProjectScope_MatchesNestedAuthz(t *testing.T) {
	deps, svc, _, owner, member, _, project := newT4aAuthzTest(t)

	body := map[string]any{
		"email":     "new-sa@p.iam.gserviceaccount.com",
		"projectId": "gcp-proj",
	}

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodPost,
		fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", project.ID), body)
	require.Equal(t, http.StatusForbidden, rec.Code,
		"a project member must not create a project-scoped SA here, same as the nested route; got: %s",
		rec.Body.String())

	rec = doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodPost,
		fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code,
		"a project owner should be able to create through the top-level route; got: %s",
		rec.Body.String())

	// And it lands at project scope, not somewhere the scope parameter implied
	// but the handler ignored.
	emails := topLevelSAEmails(t, deps, svc, owner, fmt.Sprintf("scope=project&scopeId=%s", project.ID))
	require.Contains(t, emails, "new-sa@p.iam.gserviceaccount.com")
}

// P9: TestGCPSA_TopLevel_CreateHubScope_NotEnabled removed.
// The tripwire was a deliberate hold until hub-scoped BYO registration could
// safely open. P9 completes that: hub-scoped creation is now enabled for hub
// members (BYO registration), guarded at assignment by mode coupling + actAs.

func TestGCPSA_TopLevel_MethodNotAllowed(t *testing.T) {
	deps, svc, _, owner, _, _, _ := newT4aAuthzTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodDelete, "/api/v1/gcp-service-accounts?scope=hub", nil)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
}

// ============================================================================
// Hub-scope mint tests
// ============================================================================

// setupHubMintTest creates a D5=C test service with minting configured, an admin
// user (super-admin role binding, so gcp_service_account.create is granted), and
// a regular hub member who should be denied.
func setupHubMintTest(t *testing.T) (*fakeDeps, *Service, store.Store, *t4aMockGCPAdmin, *store.User, *store.User) {
	t.Helper()

	deps, svc, s, mock, _ := newT4aTestWithMinting(t)
	ctx := context.Background()

	admin := &store.User{
		ID:          hubtestutil.TID("user-hub-admin"),
		Email:       "hub-admin@test.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	member := &store.User{
		ID:          hubtestutil.TID("user-hub-member"),
		Email:       "hub-member@test.com",
		DisplayName: "Hub Member",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	for _, u := range []*store.User{admin, member} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureGCPHubMember(t, s, u.ID)
	}

	// Grant super-admin to the admin user so gcp_service_account.create is available.
	grantT4aSuperAdmin(t, s, admin.ID)

	return deps, svc, s, mock, admin, member
}

func TestGCPSA_HubMint_Success(t *testing.T) {
	deps, svc, _, mock, admin, _ := setupHubMintTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.True(t, sa.Managed, "minted SA must be managed")
	assert.True(t, sa.Verified, "minted SA must be verified")
	assert.Equal(t, store.ScopeHub, sa.Scope, "minted SA scope must be hub")
	assert.Contains(t, sa.Email, "@test-hub-project.iam.gserviceaccount.com")
	assert.Contains(t, sa.Email, "scion-")
	assert.Equal(t, "test-hub-project", sa.ProjectID)
	assert.Equal(t, "Scion hub agent", sa.DisplayName)
	assert.Len(t, mock.createdSAs, 1)
}

func TestGCPSA_HubMint_AuthorizationDenied(t *testing.T) {
	deps, svc, _, _, _, member := setupHubMintTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusForbidden, rec.Code,
		"non-admin hub member must be denied; got: %s", rec.Body.String())
}

func TestGCPSA_HubMint_PerHubQuota(t *testing.T) {
	deps, svc, _, _, admin, _ := setupHubMintTest(t)
	deps.config.GCPMintCapPerHub = 2

	// Mint first two — should succeed
	for i := 0; i < 2; i++ {
		rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
			"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
		require.Equal(t, http.StatusCreated, rec.Code, "mint %d: %s", i+1, rec.Body.String())
	}

	// Third mint should be rejected
	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusConflict, rec.Code, "expected per-hub cap enforcement: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "per-hub mint limit")
}

func TestGCPSA_HubMint_GlobalQuota(t *testing.T) {
	deps, svc, _, _, admin, _ := setupHubMintTest(t)
	deps.config.GCPMintCapGlobal = 2

	// Mint two at hub scope — should succeed
	for i := 0; i < 2; i++ {
		rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
			"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
		require.Equal(t, http.StatusCreated, rec.Code, "mint %d: %s", i+1, rec.Body.String())
	}

	// Third mint should hit global cap
	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusConflict, rec.Code, "expected global cap enforcement: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "global mint limit")
}

func TestGCPSA_HubMint_NotConfigured(t *testing.T) {
	deps, svc, s, _, _, _ := setupHubMintTest(t)
	// Remove the IAM admin to simulate minting not configured
	deps.iamAdmin = nil

	ctx := context.Background()
	admin := &store.User{
		ID:          hubtestutil.TID("user-hub-admin-noconfig"),
		Email:       "admin-noconfig@test.com",
		DisplayName: "Admin NoConfig",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	ensureGCPHubMember(t, s, admin.ID)
	grantT4aSuperAdmin(t, s, admin.ID)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code,
		"minting not configured should return 503: %s", rec.Body.String())
}

func TestGCPSA_HubMint_ProjectScopeViaFlatRoute(t *testing.T) {
	deps, svc, _, _, admin, _ := setupHubMintTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=project&scopeId=some-project", map[string]string{})
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"project-scope via flat mint route should be refused: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "use /api/v1/projects/{id}/gcp-service-accounts/mint")
}

func TestGCPSA_HubMint_MethodNotAllowed(t *testing.T) {
	deps, svc, _, _, admin, _ := setupHubMintTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodGet,
		"/api/v1/gcp-service-accounts/mint?scope=hub", nil)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
}

func TestGCPSA_HubScopeList_IncludesMintQuota(t *testing.T) {
	deps, svc, s, _, admin, _ := setupHubMintTest(t)
	ctx := context.Background()

	// Seed a managed hub-scoped SA to see non-zero quota
	require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
		ID:        hubtestutil.TID("sa-hub-managed"),
		Scope:     store.ScopeHub,
		ScopeID:   "test-hub-id",
		Email:     "managed@test-hub-project.iam.gserviceaccount.com",
		ProjectID: "test-hub-project",
		CreatedBy: admin.ID,
		CreatedAt: time.Now(),
		Managed:   true,
	}))

	deps.config.GCPMintCapPerHub = 5
	deps.config.GCPMintCapGlobal = 10

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodGet,
		"/api/v1/gcp-service-accounts?scope=hub", nil)
	require.Equal(t, http.StatusOK, rec.Code, "list failed: %s", rec.Body.String())

	var resp ListGCPServiceAccountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.MintQuota, "hub-scope list should include mint_quota when minting is configured")
	assert.Equal(t, 1, resp.MintQuota.HubMinted, "hub_minted should count managed hub-scoped SAs")
	assert.Equal(t, 5, resp.MintQuota.HubCap, "hub_cap should reflect GCPMintCapPerHub")
	assert.Equal(t, 1, resp.MintQuota.GlobalMinted, "global_minted should count all managed SAs")
	assert.Equal(t, 10, resp.MintQuota.GlobalCap, "global_cap should reflect GCPMintCapGlobal")
	// Project fields should be zero-omitted
	assert.Equal(t, 0, resp.MintQuota.ProjectMinted, "project_minted should be zero at hub scope")
	assert.Equal(t, 0, resp.MintQuota.ProjectCap, "project_cap should be zero at hub scope")
}

func TestGCPSA_HubMint_CreatePermissionDenied_NamesRole(t *testing.T) {
	deps, svc, _, mock, admin, _ := setupHubMintTest(t)
	mock.createErr = fmt.Errorf("creating service account: %w", &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Permission 'iam.serviceAccounts.create' denied on resource (or it may not exist).",
	})

	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})
	require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "the hub's own GCP service account")
	assert.Contains(t, errResp.Error.Message, "roles/iam.serviceAccountAdmin on project test-hub-project")
}

// TestGCPSA_HubMint_StoreCreateFailure_CleansUpCloudSA verifies that when
// store.CreateGCPServiceAccount fails after the cloud service account has
// been created in GCP, mintHubScopedGCPServiceAccount invokes best-effort
// DeleteServiceAccount to avoid leaving an orphaned cloud account (and any
// Workload Identity bindings) behind, while preserving the original store
// error even if the cleanup itself fails.
func TestGCPSA_HubMint_StoreCreateFailure_CleansUpCloudSA(t *testing.T) {
	tests := []struct {
		name           string
		storeErr       error
		deleteErr      error
		wantStatus     int
		wantCode       string
		wantMsgContain string
	}{
		{
			name:       "generic store write failure triggers cleanup",
			storeErr:   errors.New("simulated store write failure"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   apierr.ErrCodeInternalError,
		},
		{
			name:           "already exists store failure triggers cleanup and returns conflict",
			storeErr:       store.ErrAlreadyExists,
			wantStatus:     http.StatusConflict,
			wantCode:       apierr.ErrCodeConflict,
			wantMsgContain: "already exists",
		},
		{
			name:       "cleanup failure preserves generic store error",
			storeErr:   errors.New("simulated store write failure"),
			deleteErr:  errors.New("simulated GCP delete failure"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   apierr.ErrCodeInternalError,
		},
		{
			name:           "already exists error preserved even when cleanup fails",
			storeErr:       store.ErrAlreadyExists,
			deleteErr:      errors.New("simulated GCP delete failure"),
			wantStatus:     http.StatusConflict,
			wantCode:       apierr.ErrCodeConflict,
			wantMsgContain: "already exists",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fault := &hubtestutil.StoreFaultSwitch{}
			deps, svc, s, mock, _ := newT4aTestWithMinting(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
				h.Fault = fault
				h.OnCreateGCPServiceAccount = func(_ context.Context, _ *store.GCPServiceAccount) error {
					return tc.storeErr
				}
			}))
			mock.deleteErr = tc.deleteErr

			ctx := context.Background()
			admin := &store.User{
				ID:          hubtestutil.TID("user-hub-admin-cleanup"),
				Email:       "hub-admin-cleanup@test.com",
				DisplayName: "Hub Admin Cleanup",
				Role:        store.UserRoleMember,
				Status:      "active",
				Created:     time.Now(),
			}
			require.NoError(t, s.CreateUser(ctx, admin))
			ensureGCPHubMember(t, s, admin.ID)
			grantT4aSuperAdmin(t, s, admin.ID)

			fault.Arm()

			rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
				"/api/v1/gcp-service-accounts/mint?scope=hub", map[string]string{})

			require.Equal(t, tc.wantStatus, rec.Code, "body: %s", rec.Body.String())

			var errResp apierr.ErrorResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
			assert.Equal(t, tc.wantCode, errResp.Error.Code)
			if tc.wantMsgContain != "" {
				assert.Contains(t, errResp.Error.Message, tc.wantMsgContain)
			}
			if tc.deleteErr != nil {
				assert.NotContains(t, errResp.Error.Message, tc.deleteErr.Error(),
					"cleanup error must not mask the original store error")
			}

			// The cloud SA was created and best-effort cleanup was invoked with its email.
			require.Len(t, mock.createdSAs, 1, "SA should have been created in GCP")
			require.Len(t, mock.deletedSAs, 1, "best-effort DeleteServiceAccount should have been invoked")
			assert.Equal(t, mock.lastEmail, mock.deletedSAs[0])

			// No SA record should have been stored in the hub store.
			managed := true
			count, err := s.CountGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
				Scope:   store.ScopeHub,
				Managed: &managed,
			})
			require.NoError(t, err)
			assert.Equal(t, 0, count)
		})
	}
}
