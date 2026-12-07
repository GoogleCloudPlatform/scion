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
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stable identity error codes (ptone/scion#4019, spec §7). One test group per
// code, plus the unchanged not-available answer.

func assignRequest(name, saID string) CreateAgentRequest {
	return CreateAgentRequest{
		Name: name,
		GCPIdentity: &GCPIdentityAssignment{
			MetadataMode:     store.GCPMetadataModeAssign,
			ServiceAccountID: saID,
		},
	}
}

// --- identity_not_verified ---

func TestIdentityNotVerified_AssignAtCreate(t *testing.T) {
	f := bypassAgentsSetup(t)
	sa := bypassAgentsCreateSA(t, f, f.proj.ID, false)

	rec := createAgentAsOwner(t, f, assignRequest("not-verified-agent", sa.ID))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityNotVerified, apiErr.Code)
	assert.Contains(t, apiErr.Message, sa.Email, "a project member may see the account email (Q1)")
	assert.Contains(t, apiErr.Message, "the hub cannot obtain tokens for it")
	assert.Contains(t, apiErr.Message, "A project admin must grant the hub's service account roles/iam.serviceAccountTokenCreator")
	assert.Contains(t, apiErr.Message, "scion service-accounts verify <id>")
}

func TestIdentityNotVerifiedMessage_NamesAdminByScope(t *testing.T) {
	hub := identityNotVerifiedMessage(&store.GCPServiceAccount{Scope: store.ScopeHub, Email: "hub@example.iam.gserviceaccount.com"})
	assert.Contains(t, hub, "A hub admin must grant")
	assert.Contains(t, hub, "scion service-accounts verify --global <id>")

	project := identityNotVerifiedMessage(&store.GCPServiceAccount{Scope: store.ScopeProject, Email: "p@example.iam.gserviceaccount.com"})
	assert.Contains(t, project, "A project admin must grant")
}

// The not-available answer is unchanged: one text for unknown and not
// visible, no account string, no identity code.
func TestIdentityNotAvailable_Unchanged(t *testing.T) {
	f := bypassAgentsSetup(t)
	rec := createAgentAsOwner(t, f, assignRequest("not-available-agent", uuid.New().String()))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeValidationError, apiErr.Code)
	assert.Equal(t, msgSANotAvailableInProject, apiErr.Message)
}

// --- identity_default_invalid ---

func TestIdentityDefaultInvalid_ProjectDefaultUnverified(t *testing.T) {
	f := bypassAgentsSetup(t)
	sa := bypassAgentsCreateSA(t, f, f.proj.ID, false)
	setStaleProjectDefaultSA(t, f, sa.ID)

	rec := createAgentAsOwner(t, f, CreateAgentRequest{Name: "default-unverified"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityDefaultInvalid, apiErr.Code)
	assert.Contains(t, apiErr.Message, "project default GCP service account")
	assert.Contains(t, apiErr.Message, sa.Email)
	assert.Contains(t, apiErr.Message, "roles/iam.serviceAccountTokenCreator")
	assert.Contains(t, apiErr.Message, "a project admin can point defaultGCPIdentityServiceAccountID")
}

func TestIdentityDefaultInvalid_ProjectDefaultNotAvailable(t *testing.T) {
	f := bypassAgentsSetup(t)
	setStaleProjectDefaultSA(t, f, uuid.New().String())

	rec := createAgentAsOwner(t, f, CreateAgentRequest{Name: "default-missing"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityDefaultInvalid, apiErr.Code)
	assert.Contains(t, apiErr.Message, "project default GCP service account is not available in this project")
	assert.Contains(t, apiErr.Message, "a project admin must change or clear defaultGCPIdentityServiceAccountID")
}

// Each tier names its own setting and who changes it.
func TestIdentityDefaultInvalid_NamesTheDefault(t *testing.T) {
	f := bypassAgentsSetup(t)
	ctx := contextWithIdentity(context.Background(),
		NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, store.UserRoleMember, "test"))

	cases := []struct {
		tier defaultTier
		want []string
	}{
		{gcp.DefaultTierProject, []string{"project default GCP service account", "a project admin", "defaultGCPIdentityServiceAccountID in the project settings"}},
		{brokerDefaultTier("b-1", "cr-east"), []string{`project default for Runtime Broker "cr-east"`, "a project admin", `the "b-1" (cr-east) entry of defaultGCPIdentityServiceAccountIDByBroker`, "scion project identity default set|unset --broker b-1"}},
		{profileDefaultTier("remote"), []string{`project default for profile "remote"`, "a project admin", `the "remote" entry of defaultGCPIdentityServiceAccountIDByProfile`}},
		{gcp.DefaultTierHub, []string{"hub default GCP service account", "a hub admin", "agent_defaults.default_gcp_identity_service_account_id"}},
	}
	for _, tc := range cases {
		t.Run(tc.tier.Subject(), func(t *testing.T) {
			_, err := f.srv.resolveDefaultSAAssignmentCore(ctx, nil, f.proj.ID, uuid.New().String(), SurfaceProjectDefault, tc.tier)
			var unusable *defaultSAUnusableError
			require.True(t, errors.As(err, &unusable), "want a default-invalid refusal, got %v", err)
			for _, w := range tc.want {
				assert.Contains(t, unusable.Error(), w)
			}
		})
	}
}

// --- identity_assign_denied ---

func TestIdentityAssignDenied_WriteCarriesCode(t *testing.T) {
	rec := httptest.NewRecorder()
	(&saAssignDenial{kind: saAssignDenyForbiddenStructured, msg: "m", resourceType: "gcp_service_account"}).write(rec)
	require.Equal(t, http.StatusForbidden, rec.Code)
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityAssignDenied, apiErr.Code)
	assert.Equal(t, "gcp_service_account", apiErr.Details["resource_type"], "structured details are unchanged")
	assert.Equal(t, string(ActionAssign), apiErr.Details["denied_action"])

	rec = httptest.NewRecorder()
	(&saAssignDenial{kind: saAssignDenyForbidden, msg: "m"}).write(rec)
	require.Equal(t, http.StatusForbidden, rec.Code)
	apiErr = decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityAssignDenied, apiErr.Code)
	// Structured details too, so a client labelling by denied_action does not
	// fall back to showing the code.
	assert.Equal(t, "gcp_service_account", apiErr.Details["resource_type"])
	assert.Equal(t, string(ActionAssign), apiErr.Details["denied_action"])

	rec = httptest.NewRecorder()
	(&saAssignDenial{kind: saAssignDenyUnauthorized}).write(rec)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "no caller identity stays a 401")
}

func TestIdentityAssignDenied_PolicyMessageNamesPermissionAndGrantor(t *testing.T) {
	hub := saAssignPolicyDeniedMessage(&store.GCPServiceAccount{Scope: store.ScopeHub, Email: "hub@example.iam.gserviceaccount.com"})
	assert.Contains(t, hub, "gcp_service_account.assign")
	assert.Contains(t, hub, "A hub admin grants it")
	assert.NotContains(t, hub, "hub@example.iam.gserviceaccount.com")

	project := saAssignPolicyDeniedMessage(&store.GCPServiceAccount{Scope: store.ScopeProject, Email: "p@example.iam.gserviceaccount.com"})
	assert.Contains(t, project, "gcp_service_account.assign")
	assert.Contains(t, project, "A project owner or admin grants it")
	assert.NotContains(t, project, "p@example.iam.gserviceaccount.com")
}

func TestIdentityAssignDenied_ActAsOverHTTP(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)
	sa := wiringSA(t, s, store.ScopeProject, project.ID, "identity-actas-deny@example.iam.gserviceaccount.com")
	enforceSAAssign(srv, store.NewFakeCallerPermissionChecker().
		DenyTarget(sa.Email, "caller lacks iam.serviceAccounts.actAs"))

	req := assignRequest("identity-actas-deny", sa.ID)
	req.ProjectID = project.ID
	req.Task = "do something"
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", req)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityAssignDenied, apiErr.Code)
	assert.Contains(t, apiErr.Message, store.PermissionActAs+" is required on "+sa.Email)
	assert.Contains(t, apiErr.Message, "roles/iam.serviceAccountUser")
}

func TestIdentityAssignDenied_HubScopedWithCheckModeOff(t *testing.T) {
	f := bypassAgentsSetup(t)
	setMode(f.srv, SAAssignCheckOff)
	ensureHubMembership(context.Background(), f.store, f.owner.ID)
	sa := hubScopedSACreatedBy(t, f, f.owner.ID, true)

	rec := createAgentAsOwner(t, f, assignRequest("hub-mode-off", sa.ID))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	apiErr := decodeTargetAPIError(t, rec)
	assert.Equal(t, ErrCodeIdentityAssignDenied, apiErr.Code)
	assert.Contains(t, apiErr.Message, "requires gcpIamCheckMode=enforce")
	assert.Contains(t, apiErr.Message, saAssignHubModeRemedy)
}

// --- start refusal ---

func TestGCPIdentityStartRefusalText(t *testing.T) {
	status, code, msg := gcpIdentityStartRefusalText("start", gcp.ErrGCPSANotVerified)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, ErrCodeIdentityNotVerified, code)
	assert.Contains(t, msg, "Cannot start agent")
	assert.Contains(t, msg, "not verified")
	assert.Contains(t, msg, "roles/iam.serviceAccountTokenCreator")

	// identity_assign_denied is a 403 on every path, start included.
	status, code, msg = gcpIdentityStartRefusalText("restart", gcp.ErrGCPSAHubModeOff)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, ErrCodeIdentityAssignDenied, code)
	assert.Contains(t, msg, "gcpIamCheckMode=enforce")
	assert.Contains(t, msg, saAssignHubModeRemedy)

	// A vanished account reads as before: 400, no identity code, no remedy
	// that would reveal more than the not-available text.
	status, code, msg = gcpIdentityStartRefusalText("start", gcp.ErrGCPSANotAvailable)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, ErrCodeValidationError, code)
	assert.Contains(t, msg, gcp.ErrGCPSANotAvailable.Error())
}

// --- broker 400 GCP identity error classification (reviews/i3-rev-2.md O1) ---

func TestIsBrokerGCPIdentityError_TightenedMarkers(t *testing.T) {
	positives := []string{
		`agent "cr-agent": GCP identity mode "assign" on Cloud Run Instances: account not attachable on this broker`,
		`agent "cr-agent": GCP identity mode "assign" on Cloud Run Instances: service_account is not attachable on flat Cloud Run instance "cr-east"; add it to server.broker.instances[cr-east].runtime_target.assignable_service_accounts`,
		`agent "cr-agent": flat Cloud Run instance "cr-east" has no block service account; set server.broker.instances[cr-east].runtime_target.block_service_account`,
		`agent "cr-agent": flat Cloud Run instance "cr-east" has no service account; set server.broker.instances[cr-east].runtime_target.service_account`,
		`agent "cr-agent": the hub did not mark this dispatch for native Cloud Run identity`,
		`agent "cr-agent": passthrough is not available on Cloud Run Instances; assign an account or use block`,
		`agent "cr-agent": runtime entry "cr" of type cloudrun-instances does not support assigned identities (GCP identity mode "assign" with the hub.cloudrun_native_identity experiment on)`,
		`agent "cr-agent": the init firewall (SCION_INIT_FIREWALL) is an unsupported combination with Cloud Run native identity (hub.cloudrun_native_identity); remove one of the two`,
		`kubernetes_block_service_account: "Not_Valid" is not a valid Kubernetes ServiceAccount name: a lowercase RFC 1123 subdomain must consist of lower case alphanumeric characters`,
		`kubernetes_service_account_mappings: "Bad@proj.iam.gserviceaccount.com" is not a well-formed, lowercase GCP service account email`,
	}
	for _, msg := range positives {
		assert.True(t, isBrokerGCPIdentityError(msg), "expected GCP identity broker 400 to match: %s", msg)
	}

	negatives := []string{
		`pod spec serviceAccount "foo" invalid`,
		`template validation failed: service account "default" not found in namespace "agents"`,
		`invalid Kubernetes ServiceAccountName "Not_Valid" in inline config`,
		`invalid template configuration: unknown harness`,
	}
	for _, msg := range negatives {
		assert.False(t, isBrokerGCPIdentityError(msg), "generic non-GCP serviceAccount/service account 400 must not match: %s", msg)
	}
}
