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
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Federated workload linking — P7.1 service-account vertical slice (ptone/scion#10377).

const (
	workloadTestSAIssuer         = "https://sa-issuer.example.com"
	workloadTestUserIssuer       = "https://user-issuer.example.com"
	workloadTestHubIssuer        = "https://peer-hub.example.com"
	workloadTestDefaultHubIssuer = "https://peer-hub-default.example.com"
	workloadTestAudience         = "https://hub-local.example.com"
)

func newWorkloadWriteCountingHookStore(inner store.Store, f *storeFaultSwitch, writes *atomic.Int64) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store: inner,
		Fault: f,
		OnCreateFederatedUser: func(ctx context.Context, u *store.User) error {
			writes.Add(1)
			return inner.CreateFederatedUser(ctx, u)
		},
		OnLinkFederatedIdentity: func(ctx context.Context, userID, issuer, subject, email string) (*store.ExternalIdentityBinding, error) {
			writes.Add(1)
			return inner.LinkFederatedIdentity(ctx, userID, issuer, subject, email)
		},
		OnLinkPendingFederatedUser: func(ctx context.Context, userID, issuer, subject, email string) (*store.User, error) {
			writes.Add(1)
			return inner.LinkPendingFederatedUser(ctx, userID, issuer, subject, email)
		},
		OnCreateVisitorRoleBinding: func(ctx context.Context, rb *store.RoleBinding) (*store.RoleBinding, error) {
			writes.Add(1)
			return inner.CreateVisitorRoleBinding(ctx, rb)
		},
		OnCreateMutationAudit: func(ctx context.Context, r *store.MutationAuditRecord) error {
			writes.Add(1)
			return inner.CreateMutationAudit(ctx, r)
		},
		OnCreateUser: func(ctx context.Context, u *store.User) error {
			writes.Add(1)
			return inner.CreateUser(ctx, u)
		},
		OnUpdateUser: func(ctx context.Context, u *store.User) error {
			writes.Add(1)
			return inner.UpdateUser(ctx, u)
		},
		OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
			writes.Add(1)
			return inner.WithTx(ctx, fn)
		},
	}
}

func setupWorkloadIssuers(t *testing.T, srv *Server) {
	t.Helper()
	_, jwksSrv, _ := setupFederationTestServer(t)
	cfg := config.FederationConfig{
		Enabled: true,
		TrustedIssuers: []config.TrustedIssuerConfig{
			{
				IssuerURL:        workloadTestSAIssuer,
				IssuerType:       "service_account",
				JWKSURL:          jwksSrv.URL,
				ExpectedAudience: workloadTestAudience,
			},
			{
				IssuerURL:          workloadTestUserIssuer,
				IssuerType:         "user",
				JWKSURL:            jwksSrv.URL,
				ExpectedAudience:   workloadTestAudience,
				AllowVisitorGrants: true,
			},
			{
				IssuerURL:        workloadTestHubIssuer,
				IssuerType:       "hub",
				JWKSURL:          jwksSrv.URL,
				ExpectedAudience: workloadTestAudience,
			},
			{
				IssuerURL:        workloadTestDefaultHubIssuer,
				IssuerType:       "", // defaults to hub
				JWKSURL:          jwksSrv.URL,
				ExpectedAudience: workloadTestAudience,
			},
		},
	}
	fa, err := NewFederationAuthenticator(cfg, workloadTestAudience, &http.Client{Timeout: 5 * time.Second}, "dev", slog.Default())
	require.NoError(t, err)
	srv.federationAuth.Store(fa)
}

func seedLinkedWorkload(t *testing.T, st store.Store, issuer, subject, displayName, status string) *store.User {
	t.Helper()
	ctx := context.Background()
	marker, err := store.FederatedWorkloadMarkerEmail(issuer, subject)
	require.NoError(t, err)
	u := &store.User{
		DisplayName:    displayName,
		Kind:           store.UserKindFederated,
		Status:         store.UserStatusActive,
		HomeIssuer:     &issuer,
		FederatedEmail: &marker,
	}
	require.NoError(t, st.CreateFederatedUser(ctx, u))
	_, err = st.LinkFederatedIdentity(ctx, u.ID, issuer, subject, "")
	require.NoError(t, err)
	if status == store.UserStatusDeleting {
		require.NoError(t, st.MarkUserDeleting(ctx, u.ID))
	} else if status != store.UserStatusActive {
		u.Status = status
		require.NoError(t, st.UpdateUser(ctx, u))
	}
	return u
}

// Test 2: Resolver table across {service, agent} × {unlinked, linked workload
// active, suspended, deleting, linked person account, project_visitors off,
// issuer not trusted, issuer class mismatch}, asserting zero store writes on
// every row.
func TestResolveWorkloadVisitor_TableAndZeroWrites(t *testing.T) {
	type tc struct {
		name            string
		identity        FederatedIdentity
		setup           func(t *testing.T, st store.Store) (expectedID string)
		visitorsEnabled bool
		wantVisitor     bool
		wantClass       string
		wantDisplay     string
		wantErr         error
	}

	const sub = "112233445566778899001"
	const peerAgentSub = "peer-agent-1"
	svcID := NewFederatedServiceIdentity(workloadTestSAIssuer, sub, "deploy@proj.iam.gserviceaccount.com", nil)
	agentID := &FederatedAgentIdentity{
		issuerURL: workloadTestHubIssuer,
		agentID:   peerAgentSub,
	}
	defaultHubAgentID := &FederatedAgentIdentity{
		issuerURL: workloadTestDefaultHubIssuer,
		agentID:   peerAgentSub,
	}

	cases := []tc{
		{
			name:            "service/unlinked",
			identity:        svcID,
			visitorsEnabled: true,
		},
		{
			name:     "service/linked_active",
			identity: svcID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestSAIssuer, sub, "Deploy SA", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantVisitor:     true,
			wantClass:       "service",
			wantDisplay:     "Deploy SA",
		},
		{
			name:     "service/linked_suspended",
			identity: svcID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestSAIssuer, sub, "Deploy SA", store.UserStatusSuspended).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorRefused,
		},
		{
			name:     "service/linked_deleting",
			identity: svcID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestSAIssuer, sub, "Deploy SA", store.UserStatusDeleting).ID
			},
			visitorsEnabled: true,
		},
		{
			name:     "service/linked_person_account",
			identity: svcID,
			setup: func(t *testing.T, st store.Store) string {
				ctx := context.Background()
				iss, email := workloadTestSAIssuer, "alice@corp.example"
				u := &store.User{
					DisplayName: "Alice", Kind: store.UserKindFederated, Status: store.UserStatusActive,
					HomeIssuer: &iss, FederatedEmail: &email,
				}
				require.NoError(t, st.CreateFederatedUser(ctx, u))
				_, err := st.LinkFederatedIdentity(ctx, u.ID, iss, sub, email)
				require.NoError(t, err)
				return u.ID
			},
			visitorsEnabled: true,
		},
		{
			name:     "service/experiment_off",
			identity: svcID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestSAIssuer, sub, "Deploy SA", store.UserStatusActive).ID
			},
			visitorsEnabled: false,
		},
		{
			name:     "service/issuer_not_trusted",
			identity: NewFederatedServiceIdentity("https://removed-sa.example.com", sub, "deploy@proj.iam.gserviceaccount.com", nil),
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, "https://removed-sa.example.com", sub, "Removed SA", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorIssuerNotAccepted,
		},
		{
			name:     "service/issuer_class_mismatch",
			identity: NewFederatedServiceIdentity(workloadTestHubIssuer, sub, "deploy@proj.iam.gserviceaccount.com", nil),
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestHubIssuer, sub, "Mismatched SA", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorIssuerNotAccepted,
		},
		{
			name:            "agent/unlinked",
			identity:        agentID,
			visitorsEnabled: true,
		},
		{
			name:     "agent/linked_active",
			identity: agentID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestHubIssuer, peerAgentSub, "Peer Agent", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantVisitor:     true,
			wantClass:       "agent",
			wantDisplay:     "Peer Agent",
		},
		{
			name:     "agent/linked_active_default_hub_type",
			identity: defaultHubAgentID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestDefaultHubIssuer, peerAgentSub, "Default Hub Agent", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantVisitor:     true,
			wantClass:       "agent",
			wantDisplay:     "Default Hub Agent",
		},
		{
			name:     "agent/linked_suspended",
			identity: agentID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestHubIssuer, peerAgentSub, "Peer Agent", store.UserStatusSuspended).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorRefused,
		},
		{
			name:     "agent/linked_deleting",
			identity: agentID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestHubIssuer, peerAgentSub, "Peer Agent", store.UserStatusDeleting).ID
			},
			visitorsEnabled: true,
		},
		{
			name:     "agent/linked_person_account",
			identity: agentID,
			setup: func(t *testing.T, st store.Store) string {
				ctx := context.Background()
				iss, email := workloadTestHubIssuer, "bob@corp.example"
				u := &store.User{
					DisplayName: "Bob", Kind: store.UserKindFederated, Status: store.UserStatusActive,
					HomeIssuer: &iss, FederatedEmail: &email,
				}
				require.NoError(t, st.CreateFederatedUser(ctx, u))
				_, err := st.LinkFederatedIdentity(ctx, u.ID, iss, peerAgentSub, email)
				require.NoError(t, err)
				return u.ID
			},
			visitorsEnabled: true,
		},
		{
			name:     "agent/experiment_off",
			identity: agentID,
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestHubIssuer, peerAgentSub, "Peer Agent", store.UserStatusActive).ID
			},
			visitorsEnabled: false,
		},
		{
			name:     "agent/issuer_not_trusted",
			identity: &FederatedAgentIdentity{issuerURL: "https://removed-hub.example.com", agentID: peerAgentSub},
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, "https://removed-hub.example.com", peerAgentSub, "Removed Peer", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorIssuerNotAccepted,
		},
		{
			name:     "agent/issuer_class_mismatch",
			identity: &FederatedAgentIdentity{issuerURL: workloadTestSAIssuer, agentID: peerAgentSub},
			setup: func(t *testing.T, st store.Store) string {
				return seedLinkedWorkload(t, st, workloadTestSAIssuer, peerAgentSub, "Mismatched Peer", store.UserStatusActive).ID
			},
			visitorsEnabled: true,
			wantErr:         errFederatedVisitorIssuerNotAccepted,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var writes atomic.Int64
			srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return newWorkloadWriteCountingHookStore(inner, f, &writes)
			})
			setupWorkloadIssuers(t, srv)
			visitorSetExperiment(t, srv, c.visitorsEnabled)

			var expectedID string
			if c.setup != nil {
				expectedID = c.setup(t, st)
			}

			fault.Arm()
			v, err := srv.resolveFederatedVisitor(context.Background(), c.identity)
			assert.Equal(t, int64(0), writes.Load(), "workload resolution must perform zero store writes")

			if c.wantErr != nil {
				assert.ErrorIs(t, err, c.wantErr)
				assert.Nil(t, v)
				return
			}
			require.NoError(t, err)
			if !c.wantVisitor {
				assert.Nil(t, v)
				return
			}
			require.NotNil(t, v)
			assert.Equal(t, expectedID, v.ID())
			assert.Equal(t, "visitor", v.Type())
			assert.True(t, v.IsWorkload())
			assert.Equal(t, c.wantClass, v.WorkloadClass())
			assert.Empty(t, v.Email(), "workload VisitorIdentity must never expose an email")
			assert.Equal(t, c.wantDisplay, v.DisplayName())
		})
	}
}

// Test 3 (Guard G-U): a *FederatedUserIdentity whose (issuer, sub) is linked
// to a workload account is refused with errFederatedVisitorRefused, and no
// visitor rule binding is written even when an active rule matches its email.
func TestResolvePersonVisitor_GuardGU_RefusesWorkloadAccount(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	const sub = "wl-sub-gu"
	wl := seedLinkedWorkload(t, st, workloadTestUserIssuer, sub, "Reclassified SA", store.UserStatusActive)

	project := &store.Project{ID: tid("gu-proj"), Name: "GU Proj", Slug: "gu-proj"}
	require.NoError(t, st.CreateProject(ctx, project))
	require.NoError(t, st.CreateProjectVisitorRule(ctx, &store.ProjectVisitorRule{
		ProjectID: project.ID,
		Issuer:    workloadTestUserIssuer,
		Domain:    "corp.example",
		CreatedBy: DevUserID,
	}))

	verTrue := true
	fu := &FederatedUserIdentity{
		issuerURL:     workloadTestUserIssuer,
		subject:       sub,
		email:         "sa@corp.example",
		emailVerified: &verTrue,
	}
	v, err := srv.resolveFederatedVisitor(ctx, fu)
	assert.ErrorIs(t, err, errFederatedVisitorRefused)
	assert.Nil(t, v)

	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, wl.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings, "guard G-U must prevent applyVisitorRules from binding a workload account")
}

// Test 4 (No auto-link): with an active visitor rule for the SA's email domain
// and a pending person grant for that email, an unregistered
// *FederatedServiceIdentity stays unresolved and creates no row or binding.
func TestResolveWorkloadVisitor_NoAutoLink(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	project := &store.Project{ID: tid("noautolink-proj"), Name: "NoAuto", Slug: "noautolink"}
	require.NoError(t, st.CreateProject(ctx, project))
	require.NoError(t, st.CreateProjectVisitorRule(ctx, &store.ProjectVisitorRule{
		ProjectID: project.ID,
		Issuer:    workloadTestSAIssuer,
		Domain:    "proj.iam.gserviceaccount.com",
		CreatedBy: DevUserID,
	}))

	iss, email := workloadTestSAIssuer, "deploy@proj.iam.gserviceaccount.com"
	pending := &store.User{
		DisplayName: email, Kind: store.UserKindFederated, Status: store.UserStatusPending,
		HomeIssuer: &iss, FederatedEmail: &email,
	}
	require.NoError(t, st.CreateFederatedUser(ctx, pending))

	svcID := NewFederatedServiceIdentity(workloadTestSAIssuer, "998877665544332211", email, nil)
	v, err := srv.resolveFederatedVisitor(ctx, svcID)
	require.NoError(t, err)
	assert.Nil(t, v)

	// Subject remains unlinked and pending row remains pending.
	_, err = st.GetFederatedUserBySubject(ctx, workloadTestSAIssuer, svcID.Subject())
	assert.ErrorIs(t, err, store.ErrNotFound)
	got, err := st.GetUser(ctx, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusPending, got.Status)
}

// Test 5 (Guard W5): applyVisitorRules and bindVisitorRules called directly
// with a workload account are no-ops and create zero SourceRuleID bindings.
func TestVisitorRules_GuardW5_NeverBindWorkload(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	wl := seedLinkedWorkload(t, st, workloadTestUserIssuer, "wl-sub-w5", "W5 SA", store.UserStatusActive)
	project := &store.Project{ID: tid("w5-proj"), Name: "W5 Proj", Slug: "w5-proj"}
	require.NoError(t, st.CreateProject(ctx, project))
	rule := &store.ProjectVisitorRule{
		ProjectID: project.ID,
		Issuer:    workloadTestUserIssuer,
		Domain:    "corp.example",
		CreatedBy: DevUserID,
	}
	require.NoError(t, st.CreateProjectVisitorRule(ctx, rule))

	verTrue := true
	fu := &FederatedUserIdentity{
		issuerURL:     workloadTestUserIssuer,
		subject:       "wl-sub-w5",
		email:         "sa@corp.example",
		emailVerified: &verTrue,
	}
	srv.applyVisitorRules(ctx, fu, wl)

	bound, err := bindVisitorRules(ctx, st, wl, "wl-sub-w5", []*store.ProjectVisitorRule{rule})
	require.NoError(t, err)
	assert.Equal(t, 0, bound)

	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, wl.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)
}

// Test 6: Registration handler validation, credential boundaries, duplicates
// (sequential and concurrent), experiment gate, and audit record.
func TestRegisterFederatedWorkload_ValidationAndAuthz(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)

	// Unsupported method answers 405 even when experiment is off.
	visitorSetExperiment(t, srv, false)
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// 404 when federation.project_visitors is off.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer: workloadTestSAIssuer, Subject: "sub-off", DisplayName: "SA",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	visitorSetExperiment(t, srv, true)

	// Non-admin user refused (403).
	member := &store.User{ID: tid("wl-member"), Email: "member@test.com", DisplayName: "Member", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, st.CreateUser(ctx, member))
	rec = doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer: workloadTestSAIssuer, Subject: "sub-m", DisplayName: "SA",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Disallowed credential classes refused (403) even for an admin user.
	devUser := getDevUser(t, srv, st)
	for _, kind := range []CredentialKind{CredentialKindFederation, CredentialKindAgentJWT, CredentialKindBroker} {
		bodyBytes, err := json.Marshal(RegisterFederatedWorkloadRequest{
			Issuer: workloadTestSAIssuer, Subject: "sub-cred", DisplayName: "SA",
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/federated-workloads", bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		rctx := contextWithIdentity(req.Context(), NewAuthenticatedUser(devUser.ID, devUser.Email, devUser.DisplayName, devUser.Role, "web"))
		rctx = contextWithCredentialContext(rctx, CredentialContext{Kind: kind})
		w := httptest.NewRecorder()
		srv.handleAdminFederatedWorkloads(w, req.WithContext(rctx))
		assert.Equal(t, http.StatusForbidden, w.Code, "credential kind %s must be refused", kind)
	}

	// Validation errors in order.
	for _, tc := range []struct {
		name      string
		req       RegisterFederatedWorkloadRequest
		wantField string
	}{
		{"empty issuer", RegisterFederatedWorkloadRequest{Subject: "s", DisplayName: "n"}, "issuer"},
		{"untrusted issuer", RegisterFederatedWorkloadRequest{Issuer: "https://untrusted.example", Subject: "s", DisplayName: "n"}, "issuer"},
		{"user-type issuer", RegisterFederatedWorkloadRequest{Issuer: workloadTestUserIssuer, Subject: "s", DisplayName: "n"}, "issuer"},
		{"empty subject", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "   ", DisplayName: "n"}, "subject"},
		{"long subject", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: strings.Repeat("a", 513), DisplayName: "n"}, "subject"},
		{"control char subject", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "sub\n1", DisplayName: "n"}, "subject"},
		{"pull_request subject", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "repo:org/repo:pull_request", DisplayName: "n"}, "subject"},
		{"empty display_name", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "sub-1", DisplayName: "   "}, "display_name"},
		{"long display_name", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "sub-1", DisplayName: strings.Repeat("x", 101)}, "display_name"},
		{"control char display_name", RegisterFederatedWorkloadRequest{Issuer: workloadTestSAIssuer, Subject: "sub-1", DisplayName: "bad\tname"}, "display_name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", tc.req)
			assert.Equal(t, http.StatusBadRequest, r.Code, r.Body.String())
			assert.Contains(t, r.Body.String(), tc.wantField)
		})
	}

	// Happy path registration.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer + "/",
		Subject:     "  1122334455  ",
		DisplayName: "Deploy SA",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "fed+wl-", "marker must never appear in response")

	var created FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, workloadTestSAIssuer, created.Issuer)
	assert.Equal(t, "1122334455", created.Subject)
	assert.Equal(t, "Deploy SA", created.DisplayName)
	assert.Equal(t, "service", created.Class)
	assert.Equal(t, store.UserStatusActive, created.Status)

	// Audit record written with expected fields and no marker.
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeFederatedWorkloadRegistered,
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.NotContains(t, audits[0].AfterSummary, "fed+wl-")
	var summary map[string]string
	require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &summary))
	assert.Equal(t, created.ID, summary["user_id"])
	assert.Equal(t, workloadTestSAIssuer, summary["issuer"])
	assert.Equal(t, "1122334455", summary["subject"])
	assert.Equal(t, "Deploy SA", summary["display_name"])
	assert.Equal(t, "service", summary["class"])

	// Sequential duplicate answers 409 with existing workload ID.
	dupRec := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer: workloadTestSAIssuer, Subject: "1122334455", DisplayName: "Dup",
	})
	assert.Equal(t, http.StatusConflict, dupRec.Code, dupRec.Body.String())
	assert.Contains(t, dupRec.Body.String(), created.ID)

	// Concurrent duplicate pair: exactly one 201 and one 409.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
				Issuer: workloadTestSAIssuer, Subject: "concurrent-sub-1", DisplayName: "Concurrent SA",
			})
			codes[idx] = r.Code
		}(i)
	}
	wg.Wait()
	assert.ElementsMatch(t, []int{http.StatusCreated, http.StatusConflict}, codes)

	// Happy path registration for peer-hub agent workloads (explicit "hub" and
	// default empty issuer_type).
	for _, tc := range []struct {
		name   string
		issuer string
		sub    string
		disp   string
	}{
		{"explicit_hub", workloadTestHubIssuer, "peer-agent-uuid-1", "Peer Agent 1"},
		{"default_hub", workloadTestDefaultHubIssuer, "peer-agent-uuid-2", "Peer Agent 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
				Issuer:      tc.issuer,
				Subject:     tc.sub,
				DisplayName: tc.disp,
			})
			require.Equal(t, http.StatusCreated, r.Code, r.Body.String())
			assert.NotContains(t, r.Body.String(), "fed+wl-", "marker must never appear in response")

			var agentCreated FederatedWorkloadResponse
			require.NoError(t, json.Unmarshal(r.Body.Bytes(), &agentCreated))
			assert.NotEmpty(t, agentCreated.ID)
			assert.Equal(t, tc.issuer, agentCreated.Issuer)
			assert.Equal(t, tc.sub, agentCreated.Subject)
			assert.Equal(t, tc.disp, agentCreated.DisplayName)
			assert.Equal(t, "agent", agentCreated.Class)
			assert.Equal(t, store.UserStatusActive, agentCreated.Status)

			agentAudits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: mutationTypeFederatedWorkloadRegistered,
				TargetID:     agentCreated.ID,
			})
			require.NoError(t, err)
			require.Len(t, agentAudits, 1)
			var agentSummary map[string]string
			require.NoError(t, json.Unmarshal([]byte(agentAudits[0].AfterSummary), &agentSummary))
			assert.Equal(t, "agent", agentSummary["class"])
			assert.Equal(t, tc.issuer, agentSummary["issuer"])
			assert.Equal(t, tc.sub, agentSummary["subject"])

			// Registration creates no grants (no role bindings).
			bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, agentCreated.ID)
			require.NoError(t, err)
			assert.Empty(t, bindings, "registration must not grant any role bindings")
		})
	}
}

// Q1: checkFederatedAgentGroupMemberships is a guarded no-op because
// group_memberships.agent_id is a UUID FK to local agents. Verify it neither
// errors nor grants for non-UUID or UUID peer subjects.
func TestCheckFederatedAgentGroupMemberships_GuardedNoOp(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Even when a local agent row exists with a UUID that happens to match a
	// peer agent subject, the guarded no-op neither errors nor mistakes it for
	// a federated-agent membership.
	project := &store.Project{ID: tid("q1-proj"), Name: "Q1 Proj", Slug: "q1-proj"}
	require.NoError(t, st.CreateProject(ctx, project))
	localAgent := &store.Agent{ID: uuid.NewString(), Name: "local", Slug: "local", ProjectID: project.ID}
	require.NoError(t, st.CreateAgent(ctx, localAgent))

	for _, sub := range []string{"non-uuid-peer-agent", localAgent.ID} {
		has, err := srv.checkFederatedAgentGroupMemberships(ctx, workloadTestHubIssuer, sub)
		require.NoError(t, err)
		assert.False(t, has)
	}
}

// Test 7: Subject form of POST /api/v1/projects/{id}/visitors, guard W2,
// non-amplification, marker suppression in list/audit, and PATCH/DELETE by ID.
func TestProjectVisitorGrant_SubjectFormAndMarkerSuppression(t *testing.T) {
	srv, st, owner, _, project := setupProjectMembersTest(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	// Unknown subject -> 404, creates no account.
	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestSAIssuer, Subject: "unknown-sub",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), errWorkloadNotRegistered.Error())
	_, err := st.GetFederatedUserBySubject(ctx, workloadTestSAIssuer, "unknown-sub")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Both email and subject -> 400.
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestSAIssuer, Email: "a@b.example", Subject: "sub-1",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Person account subject -> 404.
	iss, personEmail := workloadTestUserIssuer, "person@corp.example"
	person := &store.User{
		DisplayName: "Person", Kind: store.UserKindFederated, Status: store.UserStatusActive,
		HomeIssuer: &iss, FederatedEmail: &personEmail,
	}
	require.NoError(t, st.CreateFederatedUser(ctx, person))
	_, err = st.LinkFederatedIdentity(ctx, person.ID, iss, "person-sub", personEmail)
	require.NoError(t, err)
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestUserIssuer, Subject: "person-sub",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Suspended workload -> 409.
	seedLinkedWorkload(t, st, workloadTestSAIssuer, "suspended-sub", "Suspended SA", store.UserStatusSuspended)
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestSAIssuer, Subject: "suspended-sub",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Register an active workload and test Guard W2 directly.
	wl := seedLinkedWorkload(t, st, workloadTestSAIssuer, "active-sub", "Active SA", store.UserStatusActive)
	_, err = srv.grantProjectVisitor(ctx, project.ID, owner.ID, workloadTestSAIssuer, *wl.FederatedEmail, nil, nil)
	assert.ErrorIs(t, err, errVisitorEmailIsWorkload, "guard W2 must refuse email-form grant on a workload row")

	// Non-amplification: a user who holds project.manage_visitors but NOT
	// project-visitor's permissions (e.g. agent.message) is refused with 403.
	narrowUser := &store.User{ID: tid("wl-narrow"), Email: "narrow@test.com", DisplayName: "Narrow", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, st.CreateUser(ctx, narrowUser))
	narrowRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          tid("wl-narrow-role"),
		Name:        "visitor_manager_only",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.manage_visitors"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: narrowRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      narrowUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
	})
	require.NoError(t, err)
	rec = doRequestAsUser(t, srv, narrowUser, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestSAIssuer, Subject: "active-sub",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Owner grants the active workload -> 201, no marker rendered.
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+project.ID+"/visitors", AddProjectVisitorRequest{
		Issuer: workloadTestSAIssuer, Subject: "active-sub",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "fed+wl-", "grant response must never render marker")

	var granted ProjectVisitor
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &granted))
	assert.Equal(t, wl.ID, granted.ID)
	assert.Equal(t, projectVisitorPrincipalWorkload, granted.Principal)
	assert.Equal(t, "active-sub", granted.Subject)
	assert.Equal(t, "Active SA", granted.DisplayName)
	assert.Empty(t, granted.Email)
	assert.True(t, granted.IssuerAccepted)
	assert.Equal(t, projectVisitorSourceSubject, granted.Source)
	assert.Empty(t, granted.SourceRuleID)

	// List visitors renders workload without marker.
	listRec := doRequestAsUser(t, srv, owner, http.MethodGet, "/api/v1/projects/"+project.ID+"/visitors", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	assert.NotContains(t, listRec.Body.String(), "fed+wl-", "visitor list must never render marker")
	var listResp ListProjectVisitorsResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Visitors, 1)
	assert.Equal(t, projectVisitorPrincipalWorkload, listResp.Visitors[0].Principal)
	assert.Equal(t, "active-sub", listResp.Visitors[0].Subject)
	assert.Empty(t, listResp.Visitors[0].Email)

	// PATCH window update and DELETE revoke work by account ID and never log marker.
	exp := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	patchRec := doRequestAsUser(t, srv, owner, http.MethodPatch, "/api/v1/projects/"+project.ID+"/visitors/"+wl.ID, UpdateProjectVisitorRequest{
		ExpiresAt: &exp,
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	assert.NotContains(t, patchRec.Body.String(), "fed+wl-")

	delRec := doRequestAsUser(t, srv, owner, http.MethodDelete, "/api/v1/projects/"+project.ID+"/visitors/"+wl.ID, nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	// Check every visitor audit record for this project never contains the marker.
	for _, mt := range []string{mutationTypeProjectVisitorGrant, mutationTypeProjectVisitorUpdate, mutationTypeProjectVisitorRevoke} {
		audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mt, TargetID: project.ID})
		require.NoError(t, err)
		require.NotEmpty(t, audits, "expected audit for %s", mt)
		for _, a := range audits {
			assert.NotContains(t, a.BeforeSummary, "fed+wl-", "%s before summary leaked marker", mt)
			assert.NotContains(t, a.AfterSummary, "fed+wl-", "%s after summary leaked marker", mt)
		}
	}
}

// Test 10: stampVisitorSender for service and agent workload VisitorIdentities.
func TestStampVisitorSender_Workload(t *testing.T) {
	t.Run("service", func(t *testing.T) {
		v := NewWorkloadVisitorIdentity("wl-id-1", "https://accounts.google.com", "112233", "Deploy SA", workloadClassService)
		md := stampVisitorSender(map[string]string{"foo": "bar"}, v)
		assert.Equal(t, "bar", md["foo"])
		assert.Equal(t, "true", md[messages.MetadataSenderVisitor])
		assert.Equal(t, "accounts.google.com", md[messages.MetadataSenderIssuer])
		assert.Equal(t, "Deploy SA (workload via accounts.google.com)", md[messages.MetadataSenderDisplay])
		assert.Equal(t, "service", md[messages.MetadataSenderWorkload])
		_, hasEmail := md[messages.MetadataSenderEmail]
		assert.False(t, hasEmail, "workload sender stamp must leave sender_email unset")
	})

	t.Run("agent", func(t *testing.T) {
		v := NewWorkloadVisitorIdentity("wl-id-2", "https://peer-hub.example.com", "peer-agent-1", "Peer Agent", workloadClassAgent)
		md := stampVisitorSender(map[string]string{"foo": "bar"}, v)
		assert.Equal(t, "bar", md["foo"])
		assert.Equal(t, "true", md[messages.MetadataSenderVisitor])
		assert.Equal(t, "peer-hub.example.com", md[messages.MetadataSenderIssuer])
		assert.Equal(t, "Peer Agent (workload via peer-hub.example.com)", md[messages.MetadataSenderDisplay])
		assert.Equal(t, "agent", md[messages.MetadataSenderWorkload])
		_, hasEmail := md[messages.MetadataSenderEmail]
		assert.False(t, hasEmail, "workload sender stamp must leave sender_email unset")
	})
}

// AT2 Hub-side: raw FederatedServiceIdentity and FederatedAgentIdentity are
// refused as message senders with today's exact reason strings.
func TestAuthorizeMessage_RawWorkloadIdentityRefused(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	project := &store.Project{ID: tid("at2-proj"), Name: "AT2", Slug: "at2"}
	require.NoError(t, st.CreateProject(ctx, project))
	agent := &store.Agent{ID: tid("at2-agent"), Name: "worker", Slug: "worker", ProjectID: project.ID}
	require.NoError(t, st.CreateAgent(ctx, agent))

	for _, tc := range []struct {
		name       string
		identity   Identity
		wantReason string
	}{
		{
			name:       "federated_service",
			identity:   NewFederatedServiceIdentity(workloadTestSAIssuer, "123", "sa@proj.iam.gserviceaccount.com", nil),
			wantReason: `identity type "federated_service" may not send messages`,
		},
		{
			name:       "federated_agent",
			identity:   &FederatedAgentIdentity{issuerURL: workloadTestHubIssuer, agentID: "ag-1"},
			wantReason: `identity type "federated_agent" may not send messages`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowed, reason, _ := srv.authorizeAgentMessage(ctx, tc.identity, agent, false)
			assert.False(t, allowed)
			assert.Equal(t, tc.wantReason, reason)
		})
	}
}

// R2 / P7.2: visitorIdentityFromUser returns a workload VisitorIdentity (empty
// Email) with class derived from the account's HomeIssuer for workload rows,
// and a person VisitorIdentity (FederatedEmail) for person rows.
func TestVisitorIdentityFromUser_WorkloadVsPerson(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)

	wlSvc := seedLinkedWorkload(t, st, workloadTestSAIssuer, "rebuilt-wl-sub", "Rebuilt SA", store.UserStatusActive)
	wlSvcIdent := srv.visitorIdentityFromUser(wlSvc)
	require.NotNil(t, wlSvcIdent)
	assert.True(t, wlSvcIdent.IsWorkload())
	assert.Equal(t, "service", wlSvcIdent.WorkloadClass())
	assert.Empty(t, wlSvcIdent.Email(), "rebuilt workload identity must never expose marker email")
	assert.Equal(t, "Rebuilt SA", wlSvcIdent.DisplayName())
	assert.Equal(t, workloadTestSAIssuer, wlSvcIdent.IssuerURL())

	wlAgent := seedLinkedWorkload(t, st, workloadTestHubIssuer, "rebuilt-agent-sub", "Rebuilt Peer Agent", store.UserStatusActive)
	wlAgentIdent := srv.visitorIdentityFromUser(wlAgent)
	require.NotNil(t, wlAgentIdent)
	assert.True(t, wlAgentIdent.IsWorkload())
	assert.Equal(t, "agent", wlAgentIdent.WorkloadClass())
	assert.Empty(t, wlAgentIdent.Email(), "rebuilt agent workload identity must never expose marker email")
	assert.Equal(t, "Rebuilt Peer Agent", wlAgentIdent.DisplayName())
	assert.Equal(t, workloadTestHubIssuer, wlAgentIdent.IssuerURL())

	// Unconfigured issuer still returns a workload VisitorIdentity with empty
	// Email (never leaks marker), falling back to service class.
	wlUnknown := seedLinkedWorkload(t, st, "https://removed-issuer.example.com", "rebuilt-removed-sub", "Removed Issuer WL", store.UserStatusActive)
	wlUnknownIdent := srv.visitorIdentityFromUser(wlUnknown)
	require.NotNil(t, wlUnknownIdent)
	assert.True(t, wlUnknownIdent.IsWorkload())
	assert.Equal(t, "service", wlUnknownIdent.WorkloadClass())
	assert.Empty(t, wlUnknownIdent.Email(), "rebuilt workload identity with unconfigured issuer must never expose marker email")

	iss, email := workloadTestUserIssuer, "person@corp.example"
	person := &store.User{
		DisplayName: "Person Visitor", Kind: store.UserKindFederated, Status: store.UserStatusActive,
		HomeIssuer: &iss, FederatedEmail: &email,
	}
	require.NoError(t, st.CreateFederatedUser(ctx, person))
	personIdent := srv.visitorIdentityFromUser(person)
	require.NotNil(t, personIdent)
	assert.False(t, personIdent.IsWorkload())
	assert.Equal(t, email, personIdent.Email())
	assert.Equal(t, "Person Visitor", personIdent.DisplayName())
}

// R2: A decision view whose source author is a workload account contains no
// fed+wl- marker (loadSourceAuthorIdentity uses visitorIdentityFromUser).
func TestDecisionView_WorkloadSourceAuthorContainsNoMarker(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	wl := seedLinkedWorkload(t, st, workloadTestSAIssuer, "decision-wl-sub", "Deploy SA", store.UserStatusActive)
	project := &store.Project{ID: tid("dec-wl-proj"), Name: "Dec WL", Slug: "dec-wl"}
	require.NoError(t, st.CreateProject(ctx, project))
	agent := &store.Agent{ID: tid("dec-wl-agent"), Name: "worker", Slug: "worker", ProjectID: project.ID, Phase: "running"}
	require.NoError(t, st.CreateAgent(ctx, agent))

	rec := httptest.NewRecorder()
	authorIdent, ok := srv.loadSourceAuthorIdentity(rec, ctx, wl.ID)
	require.True(t, ok, "loadSourceAuthorIdentity failed: %s", rec.Body.String())
	require.NotNil(t, authorIdent)
	assert.Empty(t, authorIdent.Email(), "workload source author must have empty email")
	assert.Equal(t, "Deploy SA", authorIdent.DisplayName())
	v, isVisitor := authorIdent.(*VisitorIdentity)
	require.True(t, isVisitor)
	assert.True(t, v.IsWorkload())

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", wl.ID)
	require.NoError(t, err)

	now := time.Now().UTC()
	promptMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      project.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      "user:" + wl.ID,
		Type:           messages.TypeDecisionPrompt,
		AgentID:        agent.ID,
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, st, project.ID, dmKey),
		CreatedAt:      now.Add(-2 * time.Second),
	}
	promptRes, err := st.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message:        promptMsg,
		AskerAgentID:   agent.ID,
		AskerAgentName: agent.Slug,
		Decisions: []messages.Decision{{
			Key:      "deploy-ok",
			Question: "Proceed with deploy?",
			Choices:  []messages.Choice{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}},
		}},
	})
	require.NoError(t, err)
	require.Len(t, promptRes.Decisions, 1)
	dec := promptRes.Decisions[0]

	sourceMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      project.ID,
		Sender:         "user:" + wl.ID,
		SenderID:       wl.ID,
		Recipient:      "agent:" + agent.Slug,
		Msg:            "yes, proceed",
		Type:           messages.TypeInstruction,
		AgentID:        agent.ID,
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, st, project.ID, dmKey),
		CreatedAt:      now.Add(-1 * time.Second),
	}
	require.NoError(t, st.CreateMessage(ctx, sourceMsg))

	respMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      project.ID,
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      userSenderAddress(authorIdent),
		Msg:            "recorded",
		Type:           messages.TypeDecisionResponse,
		AgentID:        agent.ID,
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, st, project.ID, dmKey),
		CreatedAt:      now,
	}
	_, err = st.RecordInterpretedAnswers(ctx, &store.RecordInterpretedInput{
		InterpretedByAgentID: agent.ID,
		SourceMessageID:      sourceMsg.ID,
		AnsweredByUserID:     authorIdent.ID(),
		AnsweredByName:       authorIdent.DisplayName(),
		AnsweredByEmail:      authorIdent.Email(),
		Surface:              decisionSurfaceFromChannel(sourceMsg.Channel),
		Answers:              []store.InterpretedAnswerPair{{DecisionRowID: dec.RowID, Key: dec.Key, ChoiceID: "yes"}},
		ResponseMessage:      respMsg,
		FormatMessage:        func(_ []store.InterpretedFormattedItem) string { return "recorded" },
	})
	require.NoError(t, err)

	updated, err := st.GetDecision(ctx, dec.RowID)
	require.NoError(t, err)
	view := srv.decisionViewFor(ctx, updated)
	rawView, err := json.Marshal(view)
	require.NoError(t, err)
	assert.NotContains(t, string(rawView), "fed+wl-", "decision view must never leak workload marker")
	assert.NotContains(t, string(rawView), ".invalid", "decision view must never leak synthetic domain")
	require.NotNil(t, view.Decision)
	assert.Empty(t, view.Decision.AnsweredByEmail)
	assert.Equal(t, "Deploy SA", view.Decision.AnsweredByName)
}

type workloadRedriveDispatcher struct {
	AgentDispatcher
	mu   sync.Mutex
	msgs []*messages.StructuredMessage
}

func (d *workloadRedriveDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.msgs = append(d.msgs, sm)
	return nil
}

// R2: Held-message redrive for a workload sender revalidates via
// visitorIdentityFromUser and never leaks the fed+wl- marker into the
// delivered message.
func TestHeldMessageRedrive_WorkloadSenderContainsNoMarker(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	wl := seedLinkedWorkload(t, st, workloadTestSAIssuer, "redrive-wl-sub", "Redrive SA", store.UserStatusActive)
	project := &store.Project{ID: tid("redrive-wl-proj"), Name: "Redrive WL", Slug: "redrive-wl"}
	require.NoError(t, st.CreateProject(ctx, project))

	_, err := st.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID:   wl.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       project.ID,
		CreatedBy:     DevUserID,
	})
	require.NoError(t, err)

	agent := &store.Agent{
		ID:          tid("redrive-wl-agent"),
		Name:        "worker",
		Slug:        "worker",
		ProjectID:   project.ID,
		Phase:       "running",
		MessageMode: "project",
		RunID:       "run-redrive-1",
	}
	require.NoError(t, st.CreateAgent(ctx, agent))
	_, err = st.SetAgentRunID(ctx, agent.ID, agent.RunID, nil)
	require.NoError(t, err)

	holdUntil := time.Now().Add(5 * time.Minute)
	heldRow := &store.Message{
		ID:            uuid.NewString(),
		ProjectID:     project.ID,
		Sender:        "user:" + wl.ID,
		SenderID:      wl.ID,
		Recipient:     "agent:" + agent.Slug,
		RecipientID:   agent.ID,
		Msg:           "held message from workload",
		Type:          messages.TypeInstruction,
		AgentID:       agent.ID,
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldLaunchID:  agent.RunID,
		HoldUntil:     &holdUntil,
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateMessage(ctx, heldRow))

	// Revalidation admits the workload when experiment is on and refuses when off.
	allowed, err := srv.revalidateHeldMessageSender(ctx, heldRow, agent)
	require.NoError(t, err)
	assert.True(t, allowed, "linked granted workload must pass held-message revalidation")

	// Redrive via processClaimedHeldRow exercises revalidateClaimedHeldMessage ->
	// revalidateUserHeldMessage -> visitorIdentityFromUser -> dispatchClaimedHeldMessage
	// and delivers with no fed+wl- marker in metadata or DeliveryText.
	disp := &workloadRedriveDispatcher{}
	outcome := srv.processClaimedHeldRow(ctx, disp, agent.ID, heldRow, nil)
	assert.Equal(t, claimedRowDispatched, outcome, "expected held message to be dispatched on redrive")

	disp.mu.Lock()
	msgs := append([]*messages.StructuredMessage(nil), disp.msgs...)
	disp.mu.Unlock()
	require.Len(t, msgs, 1, "expected held message to be redriven")
	rawSM, err := json.Marshal(msgs[0])
	require.NoError(t, err)
	assert.NotContains(t, string(rawSM), "fed+wl-", "redriven workload message must never leak marker")
	assert.NotContains(t, string(rawSM), ".invalid", "redriven workload message must never leak synthetic domain")

	visitorSetExperiment(t, srv, false)
	allowedOff, err := srv.revalidateHeldMessageSender(ctx, heldRow, agent)
	require.NoError(t, err)
	assert.False(t, allowedOff, "workload must not pass revalidation when experiment is off")
}

// TestListAndGetFederatedWorkloads_AuthzAndResponses covers GET
// /api/v1/admin/federated-workloads[/{id}]: method checks, experiment gate,
// hub-admin & credential-class authz, empty list, populated list excluding
// person/human rows, single-item read, 404 on non-workload/missing IDs, and
// zero marker leaks.
func TestListAndGetFederatedWorkloads_AuthzAndResponses(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)

	// Unsupported methods answer 405 even when experiment is off.
	visitorSetExperiment(t, srv, false)
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads/"+tid("wl-id"), nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// 404 when federation.project_visitors is off.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads/"+tid("wl-id"), nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	visitorSetExperiment(t, srv, true)

	// Non-admin member refused (403) on both list and get.
	member := &store.User{ID: tid("wl-list-member"), Email: "wl-list-member@test.com", DisplayName: "Member", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, st.CreateUser(ctx, member))
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/admin/federated-workloads/"+tid("wl-id"), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Disallowed credential classes refused (403) even for an admin user.
	devUser := getDevUser(t, srv, st)
	for _, kind := range []CredentialKind{CredentialKindFederation, CredentialKindAgentJWT, CredentialKindBroker} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/federated-workloads", nil)
		rctx := contextWithIdentity(req.Context(), NewAuthenticatedUser(devUser.ID, devUser.Email, devUser.DisplayName, devUser.Role, "web"))
		rctx = contextWithCredentialContext(rctx, CredentialContext{Kind: kind})
		w := httptest.NewRecorder()
		srv.handleAdminFederatedWorkloads(w, req.WithContext(rctx))
		assert.Equal(t, http.StatusForbidden, w.Code, "list: credential kind %s must be refused", kind)

		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/admin/federated-workloads/"+tid("wl-id"), nil)
		rctx2 := contextWithIdentity(req2.Context(), NewAuthenticatedUser(devUser.ID, devUser.Email, devUser.DisplayName, devUser.Role, "web"))
		rctx2 = contextWithCredentialContext(rctx2, CredentialContext{Kind: kind})
		w2 := httptest.NewRecorder()
		srv.handleAdminFederatedWorkloadByID(w2, req2.WithContext(rctx2))
		assert.Equal(t, http.StatusForbidden, w2.Code, "get: credential kind %s must be refused", kind)
	}

	// Empty list returns {"workloads":[]}, not null.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"workloads":[]`)

	// Seed a person federated visitor (must not appear in workload list or get).
	personIssuer := workloadTestUserIssuer
	personEmail := "person-visitor@example.com"
	person := &store.User{
		ID:             uuid.NewString(),
		DisplayName:    "Person Visitor",
		Kind:           store.UserKindFederated,
		Status:         store.UserStatusActive,
		HomeIssuer:     &personIssuer,
		FederatedEmail: &personEmail,
	}
	require.NoError(t, st.CreateFederatedUser(ctx, person))
	_, err := st.LinkFederatedIdentity(ctx, person.ID, personIssuer, "person-sub-list", personEmail)
	require.NoError(t, err)

	// Register two service-class workloads and one peer-hub agent-class workload.
	reg1 := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     "100000000000000000001",
		DisplayName: "Deploy SA 1",
	})
	require.Equal(t, http.StatusCreated, reg1.Code, reg1.Body.String())
	var wl1 FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(reg1.Body.Bytes(), &wl1))

	reg2 := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     "repo:org/repo:ref:refs/heads/main",
		DisplayName: "CI Deploy",
	})
	require.Equal(t, http.StatusCreated, reg2.Code, reg2.Body.String())
	var wl2 FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(reg2.Body.Bytes(), &wl2))

	reg3 := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestHubIssuer,
		Subject:     "peer-agent-uuid-1",
		DisplayName: "Peer Coordinator",
	})
	require.Equal(t, http.StatusCreated, reg3.Code, reg3.Body.String())
	var wl3 FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(reg3.Body.Bytes(), &wl3))
	assert.Equal(t, "agent", wl3.Class)

	// List returns only the three workloads, with subjects and classes, and no marker.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "fed+wl-")
	var listResp ListFederatedWorkloadsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Workloads, 3)
	byID := map[string]FederatedWorkloadResponse{}
	for _, w := range listResp.Workloads {
		byID[w.ID] = w
	}
	assert.Equal(t, wl1.Subject, byID[wl1.ID].Subject)
	assert.Equal(t, "service", byID[wl1.ID].Class)
	assert.Equal(t, "Deploy SA 1", byID[wl1.ID].DisplayName)
	assert.Equal(t, wl2.Subject, byID[wl2.ID].Subject)
	assert.Equal(t, "service", byID[wl2.ID].Class)
	assert.Equal(t, "CI Deploy", byID[wl2.ID].DisplayName)
	assert.Equal(t, wl3.Subject, byID[wl3.ID].Subject)
	assert.Equal(t, "agent", byID[wl3.ID].Class)
	assert.Equal(t, "Peer Coordinator", byID[wl3.ID].DisplayName)

	// Get by ID returns 200 for both service and agent workloads, with no marker.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads/"+wl2.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "fed+wl-")
	var got FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, wl2.ID, got.ID)
	assert.Equal(t, wl2.Subject, got.Subject)
	assert.Equal(t, "service", got.Class)
	assert.Equal(t, store.UserStatusActive, got.Status)

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads/"+wl3.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "fed+wl-")
	var gotAgent FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotAgent))
	assert.Equal(t, wl3.ID, gotAgent.ID)
	assert.Equal(t, wl3.Subject, gotAgent.Subject)
	assert.Equal(t, "agent", gotAgent.Class)
	assert.Equal(t, store.UserStatusActive, gotAgent.Status)

	// Grant the peer-hub agent workload on a project and verify ProjectVisitor.WorkloadClass == "agent".
	proj := &store.Project{ID: tid("wl-list-proj"), Name: "WL List Proj", Slug: "wl-list-proj"}
	require.NoError(t, st.CreateProject(ctx, proj))
	grantRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/visitors", AddProjectVisitorRequest{
		Issuer:  workloadTestHubIssuer,
		Subject: wl3.Subject,
	})
	require.Equal(t, http.StatusCreated, grantRec.Code, grantRec.Body.String())
	listVisRec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/visitors", nil)
	require.Equal(t, http.StatusOK, listVisRec.Code, listVisRec.Body.String())
	assert.NotContains(t, listVisRec.Body.String(), "fed+wl-")
	var visResp ListProjectVisitorsResponse
	require.NoError(t, json.Unmarshal(listVisRec.Body.Bytes(), &visResp))
	require.Len(t, visResp.Visitors, 1)
	assert.Equal(t, projectVisitorPrincipalWorkload, visResp.Visitors[0].Principal)
	assert.Equal(t, "agent", visResp.Visitors[0].WorkloadClass)
	assert.Equal(t, wl3.Subject, visResp.Visitors[0].Subject)
	assert.Empty(t, visResp.Visitors[0].Email)

	// Get by ID returns 404 for unknown ID, human user, person visitor, empty or nested path.
	for _, path := range []string{
		"/api/v1/admin/federated-workloads/" + uuid.NewString(),
		"/api/v1/admin/federated-workloads/" + member.ID,
		"/api/v1/admin/federated-workloads/" + person.ID,
		"/api/v1/admin/federated-workloads/",
		"/api/v1/admin/federated-workloads/" + wl1.ID + "/extra",
	} {
		r := doRequest(t, srv, http.MethodGet, path, nil)
		assert.Equal(t, http.StatusNotFound, r.Code, "path %s should return 404", path)
	}
}

// TestValidateWorkloadSubject_PullRequestRefusal verifies R1: any ':'-separated
// "pull_request" segment (suffix, mid-string, bare) or "refs/pull/" reference
// is refused, while benign look-alikes are accepted.
func TestValidateWorkloadSubject_PullRequestRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		subject    string
		wantRefuse bool
	}{
		{"suffix pull_request", "repo:org/repo:pull_request", true},
		{"mid-string pull_request in custom template", "repo:o/r:pull_request:job_workflow_ref:o/r/.github/workflows/ci.yml@refs/heads/main", true},
		{"bare pull_request", "pull_request", true},
		{"ref-template merge ref", "repository_owner_id:123:repository_id:456:ref:refs/pull/42/merge", true},
		{"ref-template head ref", "repo:o/r:ref:refs/pull/7/head", true},
		{"benign repo name pull_requests-bot", "repo:org/pull_requests-bot:ref:refs/heads/main", false},
		{"benign repo name my_pull_request_tool", "repo:org/my_pull_request_tool:ref:refs/heads/main", false},
		{"benign uppercase branch name", "repo:org/repo:ref:refs/heads/PULL_REQUEST", false},
		{"benign hardened custom template", "repository_owner_id:123:repository_id:456:ref:refs/heads/main:job_workflow_ref:org/repo/.github/workflows/deploy.yml@refs/heads/main", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := validateWorkloadSubject(tc.subject)
			if tc.wantRefuse {
				assert.NotEmpty(t, msg, "subject %q should be refused", tc.subject)
			} else {
				assert.Empty(t, msg, "subject %q should be accepted, got: %s", tc.subject, msg)
			}
		})
	}
}

// TestFederatedWorkloads_ReadOnlyAuthzCannotRegister verifies R2: the in-handler
// hub.config.update elevation on POST /api/v1/admin/federated-workloads refuses
// callers that hold only hub.config.read (both a read-only UAT and a custom
// read-only system role) while admitting them on GET list and GET by ID.
func TestFederatedWorkloads_ReadOnlyAuthzCannotRegister(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	// Seed one existing workload so GET by ID exercises a 200 hit.
	seedRec := doRequest(t, srv, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     "seed-sub-readonly-test",
		DisplayName: "Seed Workload",
	})
	require.Equal(t, http.StatusCreated, seedRec.Code, seedRec.Body.String())
	var seed FederatedWorkloadResponse
	require.NoError(t, json.Unmarshal(seedRec.Body.Bytes(), &seed))

	// Case 1: Hub-bounded UAT with hub_config:read only.
	adminID := hubConfigTokenUser(t, st, "wl-uat-admin", store.SystemRoleHubAdmin)
	readOnlyUAT := mintHubConfigToken(t, srv, adminID, hubBoundary(), "hub_config:read")

	rec := doRequestWithToken(t, srv, readOnlyUAT, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "read-only UAT must list workloads: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, readOnlyUAT, http.MethodGet, "/api/v1/admin/federated-workloads/"+seed.ID, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "read-only UAT must read workload by ID: %s", rec.Body.String())

	const uatBlockedSub = "sub-blocked-by-readonly-uat"
	rec = doRequestWithToken(t, srv, readOnlyUAT, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     uatBlockedSub,
		DisplayName: "Should Not Register",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "read-only UAT must be refused on POST: %s", rec.Body.String())
	_, err := st.GetFederatedUserBySubject(ctx, workloadTestSAIssuer, uatBlockedSub)
	assert.ErrorIs(t, err, store.ErrNotFound, "refused POST must not create a workload account")

	// Case 2: Interactive session whose custom system role grants hub.config.read only.
	readRoleUserID := tid("wl-readonly-role-user")
	systemRoleUserWithPermissions(t, st, readRoleUserID, []string{"hub.config.read"})
	readRoleUser, err := st.GetUser(ctx, readRoleUserID)
	require.NoError(t, err)

	rec = doRequestAsUser(t, srv, readRoleUser, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "read-only role must list workloads: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, readRoleUser, http.MethodGet, "/api/v1/admin/federated-workloads/"+seed.ID, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "read-only role must read workload by ID: %s", rec.Body.String())

	const roleBlockedSub = "sub-blocked-by-readonly-role"
	rec = doRequestAsUser(t, srv, readRoleUser, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     roleBlockedSub,
		DisplayName: "Should Not Register",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "read-only role must be refused on POST: %s", rec.Body.String())
	_, err = st.GetFederatedUserBySubject(ctx, workloadTestSAIssuer, roleBlockedSub)
	assert.ErrorIs(t, err, store.ErrNotFound, "refused POST must not create a workload account")

	// Control: Hub-bounded UAT with both hub_config:read and hub_config:update succeeds.
	readWriteUAT := mintHubConfigToken(t, srv, adminID, hubBoundary(), "hub_config:read", "hub_config:update")
	rec = doRequestWithToken(t, srv, readWriteUAT, http.MethodPost, "/api/v1/admin/federated-workloads", RegisterFederatedWorkloadRequest{
		Issuer:      workloadTestSAIssuer,
		Subject:     "sub-allowed-by-rw-uat",
		DisplayName: "Allowed RW UAT",
	})
	assert.Equal(t, http.StatusCreated, rec.Code, "read+write UAT must be allowed on POST: %s", rec.Body.String())
}

// TestListFederatedWorkloads_Pagination verifies cursor/limit pagination on
// GET /api/v1/admin/federated-workloads (ptone/scion#10667): empty list,
// multi-page walk with deterministic ordering (including timestamp ties),
// exact page boundary, limit cap, deletion stability across pages, invalid
// limit/cursor rejection, and unchanged admin authorization.
func TestListFederatedWorkloads_Pagination(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setupWorkloadIssuers(t, srv)
	visitorSetExperiment(t, srv, true)

	type paginatedListResp = ListFederatedWorkloadsResponse

	// 1. Empty store returns empty slice, totalCount=0, no nextCursor.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "nextCursor")
	var emptyResp paginatedListResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &emptyResp))
	assert.Empty(t, emptyResp.Workloads)
	assert.Equal(t, 0, emptyResp.TotalCount)
	assert.Empty(t, emptyResp.NextCursor)

	// 2. Invalid limit values return 400 validation_error.
	for _, bad := range []string{"0", "-1", "-50", "abc", "1.5"} {
		r := doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads?limit="+url.QueryEscape(bad), nil)
		assert.Equal(t, http.StatusBadRequest, r.Code, "limit=%q should return 400: %s", bad, r.Body.String())
	}

	// 3. Invalid cursor returns 400 invalid_cursor.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads?cursor=not-a-valid-cursor", nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assertInvalidCursorBody(t, rec)

	// 4. Non-admin caller still gets 403 even with pagination params.
	member := &store.User{ID: tid("wl-page-member"), Email: "wl-page-member@test.com", DisplayName: "Member", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, st.CreateUser(ctx, member))
	rec = doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/admin/federated-workloads?limit=1&cursor=bad", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 5. Seed 5 workloads directly with deterministic timestamps, including two
	// sharing the exact same Created timestamp to exercise ID tie-breaking.
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	specs := []struct {
		id      string
		created time.Time
		sub     string
	}{
		{"00000000-0000-4000-8000-000000000001", base.Add(1 * time.Second), "sub-1"},
		{"00000000-0000-4000-8000-000000000002", base.Add(2 * time.Second), "sub-2-tie-a"},
		{"00000000-0000-4000-8000-000000000003", base.Add(2 * time.Second), "sub-3-tie-b"},
		{"00000000-0000-4000-8000-000000000004", base.Add(3 * time.Second), "sub-4"},
		{"00000000-0000-4000-8000-000000000005", base.Add(4 * time.Second), "sub-5"},
	}
	wantOrder := make([]string, 0, len(specs))
	for i, sp := range specs {
		marker, err := store.FederatedWorkloadMarkerEmail(workloadTestSAIssuer, sp.sub)
		require.NoError(t, err)
		issuer := workloadTestSAIssuer
		u := &store.User{
			ID:             sp.id,
			DisplayName:    fmt.Sprintf("Workload %d", i+1),
			Kind:           store.UserKindFederated,
			Status:         store.UserStatusActive,
			Created:        sp.created,
			HomeIssuer:     &issuer,
			FederatedEmail: &marker,
		}
		require.NoError(t, st.CreateFederatedUser(ctx, u))
		_, err = st.LinkFederatedIdentity(ctx, u.ID, workloadTestSAIssuer, sp.sub, "")
		require.NoError(t, err)
		wantOrder = append(wantOrder, sp.id)
	}

	// 6. Default (no limit/cursor): backward compatible, returns all 5 with totalCount=5 and no nextCursor.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "nextCursor")
	var defaultResp paginatedListResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &defaultResp))
	require.Len(t, defaultResp.Workloads, 5)
	assert.Equal(t, 5, defaultResp.TotalCount)
	assert.Empty(t, defaultResp.NextCursor)
	for i, id := range wantOrder {
		assert.Equal(t, id, defaultResp.Workloads[i].ID)
	}

	// 7. Page through all 5 items with limit=2 (breaks right across the timestamp tie between #2 and #3!).
	var collected []string
	var cursors []string
	cursor := ""
	for pageNum := 1; pageNum <= 5; pageNum++ {
		path := "/api/v1/admin/federated-workloads?limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		r := doRequest(t, srv, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, r.Code, "page %d: %s", pageNum, r.Body.String())
		var p paginatedListResp
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &p))
		assert.Equal(t, 5, p.TotalCount)
		for _, w := range p.Workloads {
			collected = append(collected, w.ID)
		}
		if p.NextCursor == "" {
			assert.NotContains(t, r.Body.String(), "nextCursor", "last page omits nextCursor")
			break
		}
		cursors = append(cursors, p.NextCursor)
		cursor = p.NextCursor
	}
	assert.Equal(t, wantOrder, collected)
	require.Len(t, cursors, 2, "expected 3 pages (2+2+1) -> 2 nextCursors")

	// 8. Exact page boundary (limit=5 with 5 items): no nextCursor.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads?limit=5", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var exactResp paginatedListResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &exactResp))
	assert.Len(t, exactResp.Workloads, 5)
	assert.Equal(t, 5, exactResp.TotalCount)
	assert.Empty(t, exactResp.NextCursor)

	// 9. Over-max limit (limit=999) is clamped rather than rejected.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads?limit=999", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var capResp paginatedListResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &capResp))
	assert.Len(t, capResp.Workloads, 5)
	assert.Equal(t, 5, capResp.TotalCount)
	assert.Empty(t, capResp.NextCursor)

	// 10. Deletion stability: delete item #2 (the last item of page 1), then
	// resume with page 1's cursor; page 2 must still start at #3 (the tie item)
	// and continue to #4 without skipping or duplicating.
	require.NoError(t, st.DeleteUser(ctx, specs[1].id))
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/admin/federated-workloads?limit=2&cursor="+url.QueryEscape(cursors[0]), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterDel paginatedListResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterDel))
	require.Len(t, afterDel.Workloads, 2)
	assert.Equal(t, specs[2].id, afterDel.Workloads[0].ID)
	assert.Equal(t, specs[3].id, afterDel.Workloads[1].ID)
	assert.Equal(t, 4, afterDel.TotalCount)
	assert.NotEmpty(t, afterDel.NextCursor)
}
