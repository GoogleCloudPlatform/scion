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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reservedTestTokenGenerator struct {
	email       string
	accessCalls atomic.Int32
	idCalls     atomic.Int32
	verifyCalls atomic.Int32
}

var _ gcpclient.GCPTokenGenerator = (*reservedTestTokenGenerator)(nil)

func (g *reservedTestTokenGenerator) GenerateAccessToken(_ context.Context, _ string, _ []string) (*gcpclient.GCPAccessToken, error) {
	g.accessCalls.Add(1)
	return &gcpclient.GCPAccessToken{AccessToken: "ya29.test", ExpiresIn: 3600, TokenType: "Bearer"}, nil
}

func (g *reservedTestTokenGenerator) GenerateIDToken(_ context.Context, _, _ string) (*gcpclient.GCPIDToken, error) {
	g.idCalls.Add(1)
	return &gcpclient.GCPIDToken{Token: "eyJ.test"}, nil
}

func (g *reservedTestTokenGenerator) VerifyImpersonation(_ context.Context, _ string) error {
	g.verifyCalls.Add(1)
	return nil
}

func (g *reservedTestTokenGenerator) ServiceAccountEmail() string {
	return g.email
}

func seedReservedProjectOwner(t *testing.T, s store.Store, userID, email string, proj *store.Project) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          userID,
		Email:       email,
		DisplayName: "Project Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, u))
	ensureGCPHubMember(t, s, userID)
	hubtestutil.AddProjectMemberWithRole(t, s, proj, userID, store.GroupMemberRoleOwner)
	return u
}

func seedBrokerWithHostSAs(t *testing.T, s store.Store, id, configuredEmail, observedEmail string) *store.RuntimeBroker {
	t.Helper()
	ctx := context.Background()
	b := &store.RuntimeBroker{
		ID:                         id,
		Name:                       id,
		Slug:                       id,
		AdminManaged:               configuredEmail != "",
		GCPHostServiceAccountEmail: configuredEmail,
		Status:                     store.BrokerStatusOnline,
		Created:                    time.Now(),
		Updated:                    time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	if observedEmail != "" {
		require.NoError(t, s.RecordRuntimeBrokerHostObservation(ctx, b.ID, store.HostIdentityObservation{
			Outcome:    store.HostObservationPresent,
			Email:      observedEmail,
			ObservedAt: time.Now().UTC(),
		}))
	}
	return b
}

func TestGCPServiceAccount_RefuseHubOwnIdentityOnRegistration(t *testing.T) {
	const hubEmail = "hub-runner@hub-proj.iam.gserviceaccount.com"

	deps := newTestDeps(t)
	s := deps.Store()
	gen := &reservedTestTokenGenerator{email: hubEmail}
	deps.tokenGenerator = gen
	svc := New(deps)
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("proj-refuse-hub"), "Refuse Hub", "refuse-hub", adminUser.ID)
	projectID := proj.ID

	ownerUser := seedReservedProjectOwner(t, s, hubtestutil.TID("user-proj-owner"), "owner@test.com", proj)
	ownerIdent := userIdentityFor(ownerUser)

	variants := []struct {
		name  string
		email string
	}{
		{"exact", hubEmail},
		{"mixed_case", "Hub-Runner@Hub-Proj.IAM.GServiceAccount.COM"},
		{"trimmed_mixed_case", "  HUB-RUNNER@hub-proj.iam.gserviceaccount.com  "},
	}

	routes := []struct {
		name     string
		path     string
		useOwner bool
	}{
		{"project_nested_admin", fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID), false},
		{"project_nested_owner", fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID), true},
		{"project_flat_admin", fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID), false},
		{"project_flat_owner", fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID), true},
		{"hub_scope_admin", "/api/v1/gcp-service-accounts?scope=hub", false},
		{"hub_scope_member", "/api/v1/gcp-service-accounts?scope=hub", true},
	}

	for _, rt := range routes {
		for _, v := range variants {
			t.Run(rt.name+"/"+v.name, func(t *testing.T) {
				body := map[string]string{
					"email":     v.email,
					"projectId": "hub-proj",
				}
				as := adminIdent
				if rt.useOwner {
					as = ownerIdent
				}
				rec := doGCPRequest(t, deps, &svc, as, http.MethodPost, rt.path, body)

				require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
				var errResp apierr.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeIdentityReserved, errResp.Error.Code)
				assert.Contains(t, errResp.Error.Message, "Hub's own GCP service account")
			})
		}
	}

	// No rows should have been created and VerifyImpersonation must never have been called.
	rows, err := s.ListGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Zero(t, gen.verifyCalls.Load())
}

func TestGCPServiceAccount_RejectsNonEmailRegistration(t *testing.T) {
	deps := newTestDeps(t)
	s := deps.Store()
	deps.tokenGenerator = &reservedTestTokenGenerator{email: "hub-runner@hub-proj.iam.gserviceaccount.com"}
	svc := New(deps)
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("proj-non-email"), "Non Email", "non-email", adminUser.ID)
	projectID := proj.ID

	invalidValues := []struct {
		name  string
		value string
	}{
		{"numeric_id", "109876543210987654321"},
		{"resource_path", "projects/-/serviceAccounts/hub-runner@hub-proj.iam.gserviceaccount.com"},
		{"multiple_at", "a@b@c.com"},
		{"missing_domain", "worker@"},
		{"internal_space", "worker @hub-proj.iam.gserviceaccount.com"},
	}

	routes := []struct {
		name string
		path string
	}{
		{"project_nested", fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID)},
		{"project_flat", fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID)},
		{"hub_scope", "/api/v1/gcp-service-accounts?scope=hub"},
	}

	for _, rt := range routes {
		for _, iv := range invalidValues {
			t.Run(rt.name+"/"+iv.name, func(t *testing.T) {
				rec := doGCPRequest(t, deps, &svc, adminIdent, http.MethodPost, rt.path, map[string]string{
					"email":     iv.value,
					"projectId": "hub-proj",
				})
				require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
				var errResp apierr.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, apierr.ErrCodeValidationError, errResp.Error.Code)
			})
		}
	}

	rows, err := s.ListGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

func TestGCPServiceAccount_UnknownHubIdentityAllowsRegistration(t *testing.T) {
	// Documented behaviour when Hub identity is unknown (not running on GCP):
	// both nil token generator and a generator with an empty ServiceAccountEmail
	// must allow normal registration without erroring.
	cases := []struct {
		name string
		gen  gcpclient.GCPTokenGenerator
	}{
		{"nil_generator", nil},
		{"empty_hub_email", &reservedTestTokenGenerator{email: ""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newTestDeps(t)
			s := deps.Store()
			deps.tokenGenerator = tc.gen
			svc := New(deps)
			adminUser, adminIdent := seedGCPAdminUser(t, s)
			proj := seedGCPProject(t, s, hubtestutil.TID("proj-unknown-hub-"+tc.name), "Unknown Hub", "unknown-hub-"+tc.name, adminUser.ID)

			rec := doGCPRequest(t, deps, &svc, adminIdent, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", proj.ID),
				map[string]string{
					"email":     "worker@my-proj.iam.gserviceaccount.com",
					"projectId": "my-proj",
				})
			require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
		})
	}
}

func TestScanReservedGCPServiceAccounts(t *testing.T) {
	const hubEmail = "hub-runner@hub-proj.iam.gserviceaccount.com"

	t.Run("flags_matching_rows_and_surfaces_status_and_warns", func(t *testing.T) {
		deps := newTestDeps(t)
		s := deps.Store()
		deps.tokenGenerator = &reservedTestTokenGenerator{email: hubEmail}
		svc := New(deps)
		adminUser, adminIdent := seedGCPAdminUser(t, s)
		proj := seedGCPProject(t, s, hubtestutil.TID("proj-scan-hub"), "Scan Hub", "scan-hub", adminUser.ID)
		projectID := proj.ID
		ctx := context.Background()

		// 1. Matching project-scoped row (mixed case + whitespace).
		matchProj := &store.GCPServiceAccount{
			ID:                 hubtestutil.TID("sa-scan-match-proj"),
			Scope:              store.ScopeProject,
			ScopeID:            projectID,
			Email:              " Hub-Runner@Hub-Proj.IAM.GServiceAccount.COM ",
			ProjectID:          "hub-proj",
			Verified:           true,
			VerifiedAt:         time.Now(),
			VerificationStatus: store.GCPVerificationVerified,
			CreatedBy:          "dev-user",
			CreatedAt:          time.Now(),
		}
		// 2. Matching hub-scoped row (exact).
		matchHub := &store.GCPServiceAccount{
			ID:                 hubtestutil.TID("sa-scan-match-hub"),
			Scope:              store.ScopeHub,
			ScopeID:            deps.HubID(),
			Email:              hubEmail,
			ProjectID:          "hub-proj",
			Verified:           true,
			VerifiedAt:         time.Now(),
			VerificationStatus: store.GCPVerificationVerified,
			CreatedBy:          "dev-user",
			CreatedAt:          time.Now(),
		}
		// 3. Non-matching verified row — must remain untouched.
		normalSA := &store.GCPServiceAccount{
			ID:                 hubtestutil.TID("sa-scan-normal"),
			Scope:              store.ScopeProject,
			ScopeID:            projectID,
			Email:              "worker@hub-proj.iam.gserviceaccount.com",
			ProjectID:          "hub-proj",
			Verified:           true,
			VerifiedAt:         time.Now(),
			VerificationStatus: store.GCPVerificationVerified,
			CreatedBy:          "dev-user",
			CreatedAt:          time.Now(),
		}
		require.NoError(t, s.CreateGCPServiceAccount(ctx, matchProj))
		require.NoError(t, s.CreateGCPServiceAccount(ctx, matchHub))
		require.NoError(t, s.CreateGCPServiceAccount(ctx, normalSA))

		// Capture warn logs during the scan.
		var logBuf bytes.Buffer
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		flagged, err := svc.ScanReservedGCPServiceAccounts(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, flagged)

		// Verify warn logs were emitted for both matching rows.
		logs := logBuf.String()
		assert.Contains(t, logs, "level=WARN")
		assert.Contains(t, logs, matchProj.ID)
		assert.Contains(t, logs, matchHub.ID)
		assert.NotContains(t, logs, normalSA.ID)

		// Verify persisted state of both flagged rows.
		gotProj, err := s.GetGCPServiceAccount(ctx, matchProj.ID)
		require.NoError(t, err)
		assert.False(t, gotProj.Verified)
		assert.Equal(t, store.GCPVerificationFailed, gotProj.VerificationStatus)
		assert.Equal(t, GcpSAHubIdentityFlagError, gotProj.VerificationError)

		gotHub, err := s.GetGCPServiceAccount(ctx, matchHub.ID)
		require.NoError(t, err)
		assert.False(t, gotHub.Verified)
		assert.Equal(t, store.GCPVerificationFailed, gotHub.VerificationStatus)
		assert.Equal(t, GcpSAHubIdentityFlagError, gotHub.VerificationError)

		// Verify normal row was untouched.
		gotNormal, err := s.GetGCPServiceAccount(ctx, normalSA.ID)
		require.NoError(t, err)
		assert.True(t, gotNormal.Verified)
		assert.Equal(t, store.GCPVerificationVerified, gotNormal.VerificationStatus)
		assert.Empty(t, gotNormal.VerificationError)

		// Verify existing admin-visible status endpoint reflects the flagged state
		// and does not advise granting tokenCreator.
		st := getSAStatus(t, deps, &svc, adminIdent, projectID, matchProj.ID)
		assert.False(t, st.Verification.Verified)
		assert.Equal(t, store.GCPVerificationFailed, st.Verification.Status)
		assert.Equal(t, GcpSAHubIdentityFlagError, st.Verification.Error)
		assert.Contains(t, st.NextStep.Message, "Remove this service account registration")
		assert.NotContains(t, st.NextStep.Message, "token-creator")

		// Re-running the scan is idempotent.
		flagged2, err := svc.ScanReservedGCPServiceAccounts(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, flagged2)
	})

	t.Run("unknown_hub_identity_is_noop", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			gen  gcpclient.GCPTokenGenerator
		}{
			{"nil_generator", nil},
			{"empty_hub_email", &reservedTestTokenGenerator{email: ""}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deps := newTestDeps(t)
				s := deps.Store()
				deps.tokenGenerator = tc.gen
				svc := New(deps)
				adminUser, _ := seedGCPAdminUser(t, s)
				proj := seedGCPProject(t, s, hubtestutil.TID("proj-unknown-scan-"+tc.name), "Unknown Scan", "unknown-scan-"+tc.name, adminUser.ID)
				ctx := context.Background()

				sa := &store.GCPServiceAccount{
					ID:                 hubtestutil.TID("sa-unknown-hub-" + tc.name),
					Scope:              store.ScopeProject,
					ScopeID:            proj.ID,
					Email:              "worker@hub-proj.iam.gserviceaccount.com",
					ProjectID:          "hub-proj",
					Verified:           true,
					VerifiedAt:         time.Now(),
					VerificationStatus: store.GCPVerificationVerified,
					CreatedBy:          "dev-user",
					CreatedAt:          time.Now(),
				}
				require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))

				flagged, err := svc.ScanReservedGCPServiceAccounts(ctx)
				require.NoError(t, err)
				assert.Zero(t, flagged)

				got, err := s.GetGCPServiceAccount(ctx, sa.ID)
				require.NoError(t, err)
				assert.True(t, got.Verified)
				assert.Equal(t, store.GCPVerificationVerified, got.VerificationStatus)
			})
		}
	})
}

func TestGCPServiceAccount_RefuseBrokerHostIdentityOnRegistration(t *testing.T) {
	const (
		configuredEmail = "broker-configured@host-proj.iam.gserviceaccount.com"
		observedEmail   = "broker-observed@host-proj.iam.gserviceaccount.com"
	)

	deps := newTestDeps(t)
	s := deps.Store()
	gen := &reservedTestTokenGenerator{email: "hub-runner@hub-proj.iam.gserviceaccount.com"}
	deps.tokenGenerator = gen
	svc := New(deps)

	seedBrokerWithHostSAs(t, s, hubtestutil.TID("broker-configured"), configuredEmail, "")
	seedBrokerWithHostSAs(t, s, hubtestutil.TID("broker-observed"), "", observedEmail)

	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("proj-broker-reg"), "Broker Reg", "broker-reg", adminUser.ID)
	projectID := proj.ID

	ownerUser := seedReservedProjectOwner(t, s, hubtestutil.TID("user-broker-sa-owner"), "broker-sa-owner@test.com", proj)
	ownerIdent := userIdentityFor(ownerUser)

	variants := []struct {
		name  string
		email string
	}{
		{"configured_exact", configuredEmail},
		{"configured_mixed_case", "Broker-Configured@Host-Proj.IAM.GServiceAccount.COM"},
		{"configured_trimmed", "  BROKER-CONFIGURED@host-proj.iam.gserviceaccount.com  "},
		{"observed_exact", observedEmail},
		{"observed_mixed_case", "Broker-Observed@Host-Proj.IAM.GServiceAccount.COM"},
		{"observed_trimmed", "  BROKER-OBSERVED@host-proj.iam.gserviceaccount.com  "},
	}

	routes := []struct {
		name     string
		path     string
		useOwner bool
	}{
		{"project_nested_admin", fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID), false},
		{"project_nested_owner", fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID), true},
		{"project_flat_admin", fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID), false},
		{"project_flat_owner", fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", projectID), true},
		{"hub_scope_admin", "/api/v1/gcp-service-accounts?scope=hub", false},
		{"hub_scope_member", "/api/v1/gcp-service-accounts?scope=hub", true},
	}

	for _, rt := range routes {
		for _, v := range variants {
			t.Run(rt.name+"/"+v.name, func(t *testing.T) {
				body := map[string]string{
					"email":     v.email,
					"projectId": "host-proj",
				}
				as := adminIdent
				if rt.useOwner {
					as = ownerIdent
				}
				rec := doGCPRequest(t, deps, &svc, as, http.MethodPost, rt.path, body)

				require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
				var errResp apierr.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeIdentityReserved, errResp.Error.Code)
				assert.Contains(t, errResp.Error.Message, "Runtime Broker's host GCP service account")
			})
		}
	}

	rows, err := s.ListGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Zero(t, gen.verifyCalls.Load())
}

func TestScanReservedGCPServiceAccounts_BrokerHostIdentities(t *testing.T) {
	const (
		configuredEmail = "broker-scan-cfg@host-proj.iam.gserviceaccount.com"
		observedEmail   = "broker-scan-obs@host-proj.iam.gserviceaccount.com"
	)

	deps := newTestDeps(t)
	s := deps.Store()
	// Intentionally leave Hub token generator nil to verify broker host SAs are
	// still scanned even when Hub's own identity is unknown.
	deps.tokenGenerator = nil
	svc := New(deps)
	ctx := context.Background()

	broker := seedBrokerWithHostSAs(t, s, hubtestutil.TID("broker-scan-1"), configuredEmail, observedEmail)
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("proj-scan-broker"), "Scan Broker", "scan-broker", adminUser.ID)
	projectID := proj.ID

	matchCfg := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-scan-br-cfg"), Scope: store.ScopeProject, ScopeID: projectID,
		Email: " Broker-Scan-Cfg@Host-Proj.IAM.GServiceAccount.COM ", ProjectID: "host-proj",
		Verified: true, VerifiedAt: time.Now(), VerificationStatus: store.GCPVerificationVerified,
		CreatedBy: "dev-user", CreatedAt: time.Now(),
	}
	matchObs := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-scan-br-obs"), Scope: store.ScopeHub, ScopeID: deps.HubID(),
		Email: observedEmail, ProjectID: "host-proj",
		Verified: true, VerifiedAt: time.Now(), VerificationStatus: store.GCPVerificationVerified,
		CreatedBy: "dev-user", CreatedAt: time.Now(),
	}
	// Legitimate passthrough translation record must NOT be flagged.
	translationRec := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-scan-br-trans"), Scope: store.ScopeHub, ScopeID: broker.ID,
		Email: configuredEmail, ProjectID: "host-proj",
		Verified: true, VerifiedAt: time.Now(), VerificationStatus: store.GCPVerificationVerified,
		CreatedBy: store.HostSATranslationCreator, CreatedAt: time.Now(),
	}
	normalSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-scan-br-normal"), Scope: store.ScopeProject, ScopeID: projectID,
		Email: "worker@host-proj.iam.gserviceaccount.com", ProjectID: "host-proj",
		Verified: true, VerifiedAt: time.Now(), VerificationStatus: store.GCPVerificationVerified,
		CreatedBy: "dev-user", CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, matchCfg))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, matchObs))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, translationRec))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, normalSA))

	flagged, err := svc.ScanReservedGCPServiceAccounts(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, flagged)

	for _, id := range []string{matchCfg.ID, matchObs.ID} {
		got, err := s.GetGCPServiceAccount(ctx, id)
		require.NoError(t, err)
		assert.False(t, got.Verified)
		assert.Equal(t, store.GCPVerificationFailed, got.VerificationStatus)
		assert.Equal(t, GcpSABrokerHostIdentityFlagError, got.VerificationError)
	}

	// Translation record and normal SA remain untouched.
	for _, id := range []string{translationRec.ID, normalSA.ID} {
		got, err := s.GetGCPServiceAccount(ctx, id)
		require.NoError(t, err)
		assert.True(t, got.Verified)
		assert.Equal(t, store.GCPVerificationVerified, got.VerificationStatus)
		assert.Empty(t, got.VerificationError)
	}

	// Status endpoint surfaces the flagged state for broker host SA.
	st := getSAStatus(t, deps, &svc, adminIdent, projectID, matchCfg.ID)
	assert.False(t, st.Verification.Verified)
	assert.Equal(t, store.GCPVerificationFailed, st.Verification.Status)
	assert.Equal(t, GcpSABrokerHostIdentityFlagError, st.Verification.Error)
	assert.Contains(t, st.NextStep.Message, "Remove this service account registration")

	// Re-running is idempotent.
	flagged2, err := svc.ScanReservedGCPServiceAccounts(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, flagged2)
}

func TestGCPServiceAccount_BrokerHostCheck_NoNPlusOneAndFailsClosed(t *testing.T) {
	var listCalls atomic.Int32
	var failList atomic.Bool
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnListRuntimeBrokers = func(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
			listCalls.Add(1)
			if failList.Load() {
				return nil, errors.New("injected broker list failure")
			}
			return h.Store.ListRuntimeBrokers(ctx, filter, opts)
		}
	}))
	s := deps.Store()
	svc := New(deps)
	ctx := context.Background()

	seedBrokerWithHostSAs(t, s, hubtestutil.TID("broker-nplus1"), "broker-n1@host-proj.iam.gserviceaccount.com", "")
	adminUser, adminIdent := seedGCPAdminUser(t, s)
	proj := seedGCPProject(t, s, hubtestutil.TID("proj-nplus1"), "N Plus One", "n-plus-one", adminUser.ID)
	projectID := proj.ID

	// Seed multiple SAs and verify ScanReservedGCPServiceAccounts lists brokers once (no N+1).
	for i := 0; i < 5; i++ {
		require.NoError(t, s.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
			ID: hubtestutil.TID(fmt.Sprintf("sa-nplus1-%d", i)), Scope: store.ScopeProject, ScopeID: projectID,
			Email: fmt.Sprintf("worker-%d@host-proj.iam.gserviceaccount.com", i), ProjectID: "host-proj",
			Verified: true, VerificationStatus: store.GCPVerificationVerified,
			CreatedBy: "dev-user", CreatedAt: time.Now(),
		}))
	}

	listCalls.Store(0)
	flagged, err := svc.ScanReservedGCPServiceAccounts(ctx)
	require.NoError(t, err)
	assert.Zero(t, flagged)
	assert.Equal(t, int32(1), listCalls.Load(), "ScanReservedGCPServiceAccounts must load brokers once, not per SA")

	// Arm fault: refusal must fail closed (never silently allow on store error).
	failList.Store(true)
	_, _, refused, err := svc.GcpServiceAccountEmailRefusal(ctx, "worker@host-proj.iam.gserviceaccount.com")
	require.Error(t, err)
	assert.False(t, refused)

	rec := doGCPRequest(t, deps, &svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID),
		map[string]string{
			"email":     "worker@host-proj.iam.gserviceaccount.com",
			"projectId": "host-proj",
		})
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "registration must fail closed on broker list error")
}
