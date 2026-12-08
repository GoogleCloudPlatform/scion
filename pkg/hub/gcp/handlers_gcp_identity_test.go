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
	"strings"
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

func TestCreateGCPServiceAccount_Success(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.Equal(t, "agent@my-project.iam.gserviceaccount.com", sa.Email)
	assert.Equal(t, "my-project", sa.ProjectID)
	assert.NotEmpty(t, sa.ID)
}

func TestCreateGCPServiceAccount_MissingEmail(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	body := map[string]string{
		"projectId": "my-project",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, apierr.ErrCodeInvalidRequest, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "email")
}

func TestCreateGCPServiceAccount_InferProjectIDFromEmail(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	body := map[string]string{
		"email": "agent@my-project.iam.gserviceaccount.com",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.Equal(t, "my-project", sa.ProjectID)
}

func TestCreateGCPServiceAccount_CannotInferProjectID(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	body := map[string]string{
		"email": "agent@example.com",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)

	require.Equal(t, http.StatusBadRequest, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, apierr.ErrCodeInvalidRequest, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "projectId")
}

func TestCreateGCPServiceAccount_InvalidJSON(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequestRaw(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		[]byte("not-json"), "application/json")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, apierr.ErrCodeInvalidRequest, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "invalid request body")
}

func TestCreateGCPServiceAccount_ProjectNotFound(t *testing.T) {
	deps, svc, _, adminIdent := newT4aBasicTest(t)

	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		"/api/v1/projects/nonexistent-project-id/gcp-service-accounts", body)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCreateGCPServiceAccount_Duplicate(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}

	// First create should succeed
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code, "first create: %s", rec.Body.String())

	// Second create with same email should conflict
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusConflict, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, apierr.ErrCodeConflict, errResp.Error.Code)
}

// countingMockAdmin is a mock that fails SetIAMPolicy on the first N calls
// to simulate GCP eventual consistency, then succeeds on subsequent calls.
type countingMockAdmin struct {
	failUntilCall   int // fail SetIAMPolicy until this call count (1-indexed)
	failErr         error
	policyCallCount int
	createdSAs      []string
	deletedSAs      []string
}

func (m *countingMockAdmin) CreateServiceAccount(_ context.Context, projectID, accountID, _, _ string) (string, string, error) {
	email := fmt.Sprintf("%s@%s.iam.gserviceaccount.com", accountID, projectID)
	m.createdSAs = append(m.createdSAs, accountID)
	return email, "unique-id-123", nil
}

func (m *countingMockAdmin) DeleteServiceAccount(_ context.Context, saEmail string) error {
	m.deletedSAs = append(m.deletedSAs, saEmail)
	return nil
}

func (m *countingMockAdmin) SetIAMPolicy(_ context.Context, _, _, _ string) error {
	m.policyCallCount++
	if m.policyCallCount <= m.failUntilCall {
		return m.failErr
	}
	return nil
}

func (m *countingMockAdmin) AddRoleMembers(_ context.Context, _, _ string, _ []string) error {
	return nil
}

func (m *countingMockAdmin) RoleMembers(_ context.Context, _, _ string) ([]string, error) {
	return nil, nil
}

func TestMintGCPServiceAccount_Success(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.True(t, sa.Managed)
	assert.True(t, sa.Verified)
	assert.Contains(t, sa.Email, "@test-hub-project.iam.gserviceaccount.com")
	assert.Contains(t, sa.Email, "scion-")
	assert.Equal(t, "test-hub-project", sa.ProjectID)
	assert.Len(t, mock.createdSAs, 1)
}

func TestMintGCPServiceAccount_SelfActAs_Default(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// No allow_self_act_as field → default true → both grants
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	require.Len(t, mock.iamPolicies, 2, "expected tokenCreator + serviceAccountUser grants")
	assert.Equal(t, "roles/iam.serviceAccountTokenCreator", mock.iamPolicies[0].Role)
	assert.Equal(t, "serviceAccount:hub-sa@test-hub-project.iam.gserviceaccount.com", mock.iamPolicies[0].Member)
	assert.Equal(t, "roles/iam.serviceAccountUser", mock.iamPolicies[1].Role)
	// Self-grant: member is serviceAccount:<minted-sa-email>
	assert.Equal(t, "serviceAccount:"+mock.lastEmail, mock.iamPolicies[1].Member)
	assert.Equal(t, mock.lastEmail, mock.iamPolicies[1].SAEmail)
}

func TestMintGCPServiceAccount_SelfActAs_ExplicitFalse(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Explicit false → only tokenCreator grant
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]interface{}{
			"allow_self_act_as": false,
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	require.Len(t, mock.iamPolicies, 1, "expected only tokenCreator grant")
	assert.Equal(t, "roles/iam.serviceAccountTokenCreator", mock.iamPolicies[0].Role)
}

func TestMintGCPServiceAccount_SelfActAs_ExplicitTrue(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Explicit true → both grants
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]interface{}{
			"allow_self_act_as": true,
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	require.Len(t, mock.iamPolicies, 2, "expected tokenCreator + serviceAccountUser grants")
	assert.Equal(t, "roles/iam.serviceAccountTokenCreator", mock.iamPolicies[0].Role)
	assert.Equal(t, "roles/iam.serviceAccountUser", mock.iamPolicies[1].Role)
	assert.Equal(t, "serviceAccount:"+mock.lastEmail, mock.iamPolicies[1].Member)
}

func TestMintGCPServiceAccount_CustomAccountID(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{
			"account_id":   "my-pipeline",
			"display_name": "My Pipeline SA",
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.True(t, sa.Managed)
	assert.Equal(t, "scion-my-pipeline@test-hub-project.iam.gserviceaccount.com", sa.Email)
	assert.Equal(t, "My Pipeline SA", sa.DisplayName)
	assert.Equal(t, "scion-my-pipeline", mock.createdSAs[0])
}

func TestMintGCPServiceAccount_AccountIDTooLong(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{
			"account_id": "this-is-a-very-long-account-id-that-exceeds",
		})
	require.Equal(t, http.StatusBadRequest, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, apierr.ErrCodeValidationError, errResp.Error.Code)
}

func TestMintGCPServiceAccount_NotConfigured(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t) // No minting configured
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestMintGCPServiceAccount_ProjectNotFound(t *testing.T) {
	deps, svc, _, _, adminIdent := newT4aTestWithMinting(t)

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		"/api/v1/projects/nonexistent-project-id/gcp-service-accounts/mint",
		map[string]string{})
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestMintGCPServiceAccount_NoAuth(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, nil, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	// Should be forbidden or unauthorized without auth
	assert.True(t, rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden,
		"expected 401 or 403, got %d", rec.Code)
}

func TestMintGCPServiceAccount_PerProjectCap(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	deps.config.GCPMintCapPerProject = 2
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Mint first two — should succeed
	for i := 0; i < 2; i++ {
		rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
			map[string]string{})
		require.Equal(t, http.StatusCreated, rec.Code, "mint %d: %s", i+1, rec.Body.String())
	}

	// Third mint should be rejected
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusConflict, rec.Code, "expected cap enforcement: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "per-project mint limit")
}

func TestMintGCPServiceAccount_GlobalCap(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	deps.config.GCPMintCapGlobal = 3

	// Create two projects and mint in each
	project1 := seedGCPProject(t, s, hubtestutil.TID("test-project-sa-1"), "test-project-sa", "test-project-sa", adminIdent.ID())
	project2 := seedGCPProject(t, s, hubtestutil.TID("test-project-sa-2"), "test-project-sa-2", "test-project-sa-2", adminIdent.ID())

	// Mint 2 in project 1, 1 in project 2 (total 3)
	for i := 0; i < 2; i++ {
		rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project1.ID),
			map[string]string{})
		require.Equal(t, http.StatusCreated, rec.Code)
	}
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project2.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Fourth mint (in either project) should be rejected
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project2.ID),
		map[string]string{})
	require.Equal(t, http.StatusConflict, rec.Code)

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "global mint limit")
}

func TestListGCPServiceAccounts_IncludesMintQuota(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	deps.config.GCPMintCapPerProject = 5
	deps.config.GCPMintCapGlobal = 10
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Mint one SA
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code)

	// List should include quota info
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Items     []json.RawMessage `json:"items"`
		MintQuota *struct {
			ProjectMinted int `json:"project_minted"`
			ProjectCap    int `json:"project_cap"`
			GlobalMinted  int `json:"global_minted"`
			GlobalCap     int `json:"global_cap"`
		} `json:"mint_quota"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.MintQuota, "mint_quota should be present")
	assert.Equal(t, 1, resp.MintQuota.ProjectMinted)
	assert.Equal(t, 5, resp.MintQuota.ProjectCap)
	assert.Equal(t, 1, resp.MintQuota.GlobalMinted)
	assert.Equal(t, 10, resp.MintQuota.GlobalCap)
}

func TestMintGCPServiceAccount_ManagedFlagSet(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code)

	var sa struct {
		Managed   bool   `json:"managed"`
		ManagedBy string `json:"managedBy"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.True(t, sa.Managed)
}

func TestCreateGCPServiceAccount_AutoVerifySuccess(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Set a mock token generator that always succeeds
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub@test.iam.gserviceaccount.com"}

	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var resp struct {
		store.GCPServiceAccount
		VerificationFailed  bool `json:"verificationFailed"`
		VerificationDetails *struct {
			HubServiceAccountEmail string `json:"hubServiceAccountEmail"`
			TargetEmail            string `json:"targetEmail"`
		} `json:"verificationDetails"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Verified, "should be verified")
	assert.Equal(t, "verified", resp.VerificationStatus)
	assert.False(t, resp.VerificationFailed, "verificationFailed should be false")
	assert.Nil(t, resp.VerificationDetails, "no verification details on success")
}

func TestCreateGCPServiceAccount_AutoVerifyFailure(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Set a mock token generator that always fails verification
	deps.tokenGenerator = &mockGCPTokenGeneratorVerifyFail{
		email:     "hub@test.iam.gserviceaccount.com",
		verifyErr: fmt.Errorf("hub service account cannot impersonate agent@my-project.iam.gserviceaccount.com"),
	}

	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	// SA is still created successfully
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var resp struct {
		store.GCPServiceAccount
		VerificationFailed  bool `json:"verificationFailed"`
		VerificationDetails *struct {
			HubServiceAccountEmail string `json:"hubServiceAccountEmail"`
			TargetEmail            string `json:"targetEmail"`
		} `json:"verificationDetails"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.False(t, resp.Verified, "should not be verified")
	assert.Equal(t, "failed", resp.VerificationStatus)
	assert.True(t, resp.VerificationFailed, "verificationFailed should be true")
	require.NotNil(t, resp.VerificationDetails, "should include verification details")
	assert.Equal(t, "hub@test.iam.gserviceaccount.com", resp.VerificationDetails.HubServiceAccountEmail)
	assert.Equal(t, "agent@my-project.iam.gserviceaccount.com", resp.VerificationDetails.TargetEmail)
}

func TestMintGCPServiceAccount_PerProjectCap_DifferentProjects(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	deps.config.GCPMintCapPerProject = 1

	project1 := seedGCPProject(t, s, hubtestutil.TID("test-project-sa-1"), "test-project-sa", "test-project-sa", adminIdent.ID())
	project2 := seedGCPProject(t, s, hubtestutil.TID("test-project-sa-3"), "test-project-sa-3", "test-project-sa-3", adminIdent.ID())

	// Mint in project 1 — should succeed
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project1.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Mint in project 2 — should also succeed (different project)
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project2.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code)

	// Second mint in project 1 — should be rejected
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project1.ID),
		map[string]string{})
	require.Equal(t, http.StatusConflict, rec.Code)
}

// ============================================================================
// Mint Failure Semantics Tests (P7C)
// ============================================================================

// TestMintGCPServiceAccount_IAMGrantFailure_NoVerifiedTrue verifies that when
// the tokenCreator IAM grant fails, the SA is NOT stored as Verified=true and
// the caller receives a non-2xx response.
func TestMintGCPServiceAccount_IAMGrantFailure_NoVerifiedTrue(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	mock.policyErr = fmt.Errorf("IAM policy mutation failed: permission denied")
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})

	// Must NOT be 2xx
	require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "IAM grants failed")

	// No SA should have been stored — the mint failed before store.
	managed := true
	count, err := s.CountGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Managed: &managed,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, count, "no SA should be stored when IAM grant fails")
}

// TestMintGCPServiceAccount_IAMGrantFailure_CleanupAttempted verifies that when
// the IAM grant fails, the handler best-effort deletes the orphaned SA.
func TestMintGCPServiceAccount_IAMGrantFailure_CleanupAttempted(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	mock.policyErr = fmt.Errorf("IAM policy mutation failed")
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})

	require.Equal(t, http.StatusBadGateway, rec.Code)

	// The SA should have been created in GCP then deleted as cleanup.
	require.Len(t, mock.createdSAs, 1, "SA should have been created in GCP")
	require.Len(t, mock.deletedSAs, 1, "cleanup delete should have been attempted")
	assert.Contains(t, mock.deletedSAs[0], "@test-hub-project.iam.gserviceaccount.com")
}

// TestMintGCPServiceAccount_IAMGrantFailure_CleanupFailsToo verifies that when
// the IAM grant fails AND the cleanup delete also fails, the handler still
// returns a non-2xx response and does not store a Verified=true record.
func TestMintGCPServiceAccount_IAMGrantFailure_CleanupFailsToo(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	mock.policyErr = fmt.Errorf("IAM policy mutation failed")
	mock.deleteErr = fmt.Errorf("delete also failed")
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})

	require.Equal(t, http.StatusBadGateway, rec.Code)

	// Cleanup was attempted even though it failed.
	require.Len(t, mock.deletedSAs, 1)

	// No SA stored in the hub store.
	managed := true
	count, err := s.CountGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Managed: &managed,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

// TestMintGCPServiceAccount_StoreWriteFailure_CleanupAttempted verifies that
// when CreateGCPServiceAccount fails after the cloud SA has been created,
// mintGCPServiceAccount makes a best-effort DeleteServiceAccount call and
// preserves the original store error (even if the cleanup delete also fails).
func TestMintGCPServiceAccount_StoreWriteFailure_CleanupAttempted(t *testing.T) {
	tests := []struct {
		name           string
		storeErr       error
		deleteErr      error
		wantStatus     int
		wantCode       string
		wantMsgContain string
	}{
		{
			name:       "generic store error cleans up SA",
			storeErr:   errors.New("simulated store write failure"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   apierr.ErrCodeInternalError,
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
			deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
				h.Fault = fault
				h.OnCreateGCPServiceAccount = func(_ context.Context, _ *store.GCPServiceAccount) error {
					return tc.storeErr
				}
			}))
			mock.deleteErr = tc.deleteErr

			project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())
			fault.Arm()

			rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
				map[string]string{})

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
			count, err := s.CountGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{
				Scope:   store.ScopeProject,
				ScopeID: project.ID,
				Managed: &managed,
			})
			require.NoError(t, err)
			assert.Equal(t, 0, count)
		})
	}
}

// TestMintGCPServiceAccount_Success_StillWorks is a regression test ensuring
// that the normal successful mint path continues to work correctly after the
// failure-semantics fix.
func TestMintGCPServiceAccount_Success_StillWorks(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))
	assert.True(t, sa.Verified, "successful mint should be Verified=true")
	assert.Equal(t, store.GCPVerificationVerified, sa.VerificationStatus)
	assert.True(t, sa.Managed)
	assert.Contains(t, sa.Email, "@test-hub-project.iam.gserviceaccount.com")

	// Verify stored record is also verified.
	stored, err := s.GetGCPServiceAccount(context.Background(), sa.ID)
	require.NoError(t, err)
	assert.True(t, stored.Verified)
	assert.Equal(t, store.GCPVerificationVerified, stored.VerificationStatus)

	// No cleanup deletions should have happened.
	assert.Len(t, mock.deletedSAs, 0, "no cleanup deletes on success")
	assert.Len(t, mock.createdSAs, 1, "exactly one SA created")
}

// TestMintGCPServiceAccount_NilTokenGenerator verifies that minting fails
// gracefully when gcpTokenGenerator is nil. The Hub cannot impersonate any SA
// without a token generator, so a minted SA would be unusable.
func TestMintGCPServiceAccount_NilTokenGenerator(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	// Clear the token generator — simulates misconfiguration.
	deps.tokenGenerator = nil
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})

	require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "token generator")

	// SA was created in GCP then cleanup-deleted.
	require.Len(t, mock.createdSAs, 1)
	require.Len(t, mock.deletedSAs, 1)

	// No SA stored in the hub.
	managed := true
	count, err := s.CountGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Managed: &managed,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

// TestMintGCPServiceAccount_EmptyHubEmail verifies that minting fails when the
// token generator is configured but returns an empty service account email.
func TestMintGCPServiceAccount_EmptyHubEmail(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	deps.tokenGenerator = &mockGCPTokenGenerator{email: ""}
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})

	require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "Hub service account email")

	// SA was created in GCP then cleanup-deleted.
	require.Len(t, mock.createdSAs, 1)
	require.Len(t, mock.deletedSAs, 1)

	// No SA stored in the hub.
	managed := true
	count, err := s.CountGCPServiceAccounts(context.Background(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Managed: &managed,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

// TestMintGCPServiceAccount_IAMGrantFailure_DoesNotCountAgainstQuota verifies
// that a failed mint does not permanently consume a quota slot.
func TestMintGCPServiceAccount_IAMGrantFailure_DoesNotCountAgainstQuota(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	deps.config.GCPMintCapPerProject = 1
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// First attempt fails on IAM grant.
	mock.policyErr = fmt.Errorf("IAM policy failed")
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusBadGateway, rec.Code)

	// Fix the mock and retry — should succeed since the failed attempt didn't
	// store anything that would count against the quota.
	mock.policyErr = nil
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "retry should succeed: %s", rec.Body.String())
}

func TestMintGCPServiceAccount_RetryOnEventualConsistency(t *testing.T) {
	deps, svc, s, _, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Use a counter-based mock that fails on the first SetIAMPolicy call with
	// a "does not exist" error (simulating GCP eventual consistency after SA
	// creation) and succeeds on the retry.
	retryMock := &countingMockAdmin{
		failUntilCall: 1,
		failErr:       fmt.Errorf("googleapi: Error 400: Service account does not exist., badRequest"),
	}
	deps.iamAdmin = retryMock

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code, "mint should succeed after retry: %s", rec.Body.String())

	// The first SetIAMPolicy call failed, the retry (call #2) succeeded.
	assert.GreaterOrEqual(t, retryMock.policyCallCount, 2,
		"expected at least 2 SetIAMPolicy calls (1 failed + 1 retry)")
}

func TestMintGCPServiceAccount_NoRetryOnNonConsistencyError(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// SetIAMPolicy fails with a non-retryable error (no "does not exist").
	mock.policyErr = fmt.Errorf("googleapi: Error 403: permission denied")

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusBadGateway, rec.Code, "mint should fail immediately for non-retryable error")

	// Only one SetIAMPolicy call should have been made — no retry.
	assert.Equal(t, 1, len(mock.iamPolicies),
		"expected exactly 1 SetIAMPolicy call (no retry for non-consistency error)")

	// SA should have been cleaned up.
	assert.Len(t, mock.deletedSAs, 1, "orphaned SA should be cleaned up")
}

// ============================================================================
// GCP Service Account Authorization Tests
// ============================================================================

func TestGCPSA_Create_ProjectOwnerAllowed(t *testing.T) {
	deps, svc, _, owner, _, _, project := newT4aAuthzTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		map[string]string{"email": "sa@proj.iam.gserviceaccount.com", "projectId": hubtestutil.TID("proj")})
	require.Equal(t, http.StatusCreated, rec.Code,
		"project owner should be able to create SA; got: %s", rec.Body.String())
}

func TestGCPSA_Create_MemberDenied(t *testing.T) {
	deps, svc, _, _, member, _, project := newT4aAuthzTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		map[string]string{"email": "sa@proj.iam.gserviceaccount.com", "projectId": hubtestutil.TID("proj")})
	require.Equal(t, http.StatusForbidden, rec.Code,
		"project member should not be able to create SA; got: %s", rec.Body.String())
}

func TestGCPSA_Create_OutsiderDenied(t *testing.T) {
	deps, svc, _, _, _, outsider, project := newT4aAuthzTest(t)

	rec := doGCPRequest(t, deps, svc, userIdentityFor(outsider), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		map[string]string{"email": "sa@proj.iam.gserviceaccount.com", "projectId": hubtestutil.TID("proj")})
	require.Equal(t, http.StatusForbidden, rec.Code,
		"outsider should not be able to create SA; got: %s", rec.Body.String())
}

func TestGCPSA_Delete_ProjectOwnerAllowed(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID("sa-del-owner"),
		Scope:     store.ScopeProject,
		ScopeID:   project.ID,
		Email:     "del-owner@proj.iam.gserviceaccount.com",
		ProjectID: hubtestutil.TID("proj"),
		CreatedBy: owner.ID,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", project.ID, sa.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code,
		"project owner should be able to delete SA; got: %s", rec.Body.String())
}

func TestGCPSA_Delete_MemberDenied(t *testing.T) {
	deps, svc, s, owner, member, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID("sa-del-member"),
		Scope:     store.ScopeProject,
		ScopeID:   project.ID,
		Email:     "del-member@proj.iam.gserviceaccount.com",
		ProjectID: hubtestutil.TID("proj"),
		CreatedBy: owner.ID,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", project.ID, sa.ID), nil)
	require.Equal(t, http.StatusForbidden, rec.Code,
		"project member should not be able to delete SA; got: %s", rec.Body.String())
}

func TestGCPSA_Mint_ProjectOwnerAllowed(t *testing.T) {
	deps, svc, _, owner, _, _, project := newT4aAuthzTest(t)

	mock := &t4aMockGCPAdmin{}
	deps.iamAdmin = mock
	deps.config.GCPProjectID = "test-hub-project"
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusCreated, rec.Code,
		"project owner should be able to mint SA; got: %s", rec.Body.String())
}

func TestGCPSA_Mint_MemberDenied(t *testing.T) {
	deps, svc, _, _, member, _, project := newT4aAuthzTest(t)

	mock := &t4aMockGCPAdmin{}
	deps.iamAdmin = mock
	deps.config.GCPProjectID = "test-hub-project"
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusForbidden, rec.Code,
		"project member should not be able to mint SA; got: %s", rec.Body.String())
}

func TestGCPSA_Verify_ProjectOwnerAllowed(t *testing.T) {
	deps, svc, s, owner, _, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID("sa-verify-owner"),
		Scope:     store.ScopeProject,
		ScopeID:   project.ID,
		Email:     "verify@proj.iam.gserviceaccount.com",
		ProjectID: hubtestutil.TID("proj"),
		CreatedBy: owner.ID,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, sa.ID), nil)
	// Should not be 403 — project owner has manage permission
	assert.NotEqual(t, http.StatusForbidden, rec.Code,
		"project owner should not get 403 for verify; got: %s", rec.Body.String())
}

func TestGCPSA_Verify_MemberDenied(t *testing.T) {
	deps, svc, s, owner, member, _, project := newT4aAuthzTest(t)
	ctx := context.Background()

	sa := &store.GCPServiceAccount{
		ID:        hubtestutil.TID("sa-verify-member"),
		Scope:     store.ScopeProject,
		ScopeID:   project.ID,
		Email:     "verify-m@proj.iam.gserviceaccount.com",
		ProjectID: hubtestutil.TID("proj"),
		CreatedBy: owner.ID,
		CreatedAt: time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))

	rec := doGCPRequest(t, deps, svc, userIdentityFor(member), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, sa.ID), nil)
	require.Equal(t, http.StatusForbidden, rec.Code,
		"project member should not be able to verify SA; got: %s", rec.Body.String())
}

func TestVerifyGCPServiceAccount_NoTokenGenerator_Returns503(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t) // no token generator configured
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	// Create a SA to verify
	body := map[string]string{
		"email":     "agent@my-project.iam.gserviceaccount.com",
		"projectId": "my-project",
	}
	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), body)
	require.Equal(t, http.StatusCreated, rec.Code, "create SA: %s", rec.Body.String())

	var sa store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&sa))

	// Attempt to verify — should fail with 503 because no token generator
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, sa.ID), nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code,
		"verify without token generator should return 503; got: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Equal(t, "gcp_not_configured", errResp.Error.Code)

	// Verify the SA was NOT marked as Verified=true
	storedSA, err := s.GetGCPServiceAccount(context.Background(), sa.ID)
	require.NoError(t, err)
	assert.False(t, storedSA.Verified, "SA should NOT be marked as verified when token generator is nil")
}

func TestProjectIDFromServiceAccountEmail(t *testing.T) {
	tests := []struct {
		email string
		want  string
	}{
		{"agent@my-project.iam.gserviceaccount.com", "my-project"},
		{"fold-run-infra@foldrun-ptone-argolis.iam.gserviceaccount.com", "foldrun-ptone-argolis"},
		{"Worker@My-Proj.IAM.GServiceAccount.COM", "my-proj"},
		{"  worker@My-Proj-123.IAM.GSERVICEACCOUNT.COM  ", "my-proj-123"},
		{"sa@example.com", ""},
		{"no-at-sign", ""},
		{"", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, ProjectIDFromServiceAccountEmail(tt.email), "email=%q", tt.email)
	}
}

// TestGCPServiceAccount_FailedVerificationIsDurable is the end-to-end version of
// the defect P0.1 fixes. The "failed" status and its error message used to exist
// only in the response body of the request that produced them: the next read
// recomputed the status from the verified bool and reported "unverified",
// dropping the diagnostic entirely.
func TestGCPServiceAccount_FailedVerificationIsDurable(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	deps.tokenGenerator = &mockGCPTokenGeneratorVerifyFail{
		email:     "hub@test.iam.gserviceaccount.com",
		verifyErr: fmt.Errorf("hub service account cannot impersonate agent@my-project.iam.gserviceaccount.com"),
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		map[string]string{
			"email":     "agent@my-project.iam.gserviceaccount.com",
			"projectId": "my-project",
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var created store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.Equal(t, store.GCPVerificationFailed, created.VerificationStatus)
	require.NotEmpty(t, created.VerificationError)

	// Re-read through the store: status and error must both still be there.
	stored, err := s.GetGCPServiceAccount(context.Background(), created.ID)
	require.NoError(t, err)
	assert.False(t, stored.Verified)
	assert.Equal(t, store.GCPVerificationFailed, stored.VerificationStatus)
	assert.Equal(t, created.VerificationError, stored.VerificationError,
		"the diagnostic must survive the round-trip, not just the response")

	// ...and through the list endpoint the UI actually calls.
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var list ListGCPServiceAccountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, store.GCPVerificationFailed, list.Items[0].VerificationStatus)
	assert.Equal(t, created.VerificationError, list.Items[0].VerificationError)
}

// A retry that succeeds must clear the stale error, not leave it alongside a
// "verified" status.
func TestGCPServiceAccount_VerifyClearsPreviousFailure(t *testing.T) {
	deps, svc, s, adminIdent := newT4aBasicTest(t)
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	deps.tokenGenerator = &mockGCPTokenGeneratorVerifyFail{
		email:     "hub@test.iam.gserviceaccount.com",
		verifyErr: fmt.Errorf("IAM policy not yet propagated"),
	}

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		map[string]string{
			"email":     "agent@my-project.iam.gserviceaccount.com",
			"projectId": "my-project",
		})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var created store.GCPServiceAccount
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.Equal(t, store.GCPVerificationFailed, created.VerificationStatus)

	// The IAM policy propagates; verify now succeeds.
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub@test.iam.gserviceaccount.com"}
	rec = doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, created.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	stored, err := s.GetGCPServiceAccount(context.Background(), created.ID)
	require.NoError(t, err)
	assert.True(t, stored.Verified)
	assert.Equal(t, store.GCPVerificationVerified, stored.VerificationStatus)
	assert.Empty(t, stored.VerificationError, "the stale failure message must not outlive the failure")
}

func TestMintCreateErrorMessage(t *testing.T) {
	const hint = "the hub's own GCP service account (the identity the hub runs as, not the signed-in user) needs roles/iam.serviceAccountAdmin on project test-hub-project"
	wrap := func(err error) error {
		return fmt.Errorf("creating service account scion-abc in project test-hub-project: %w", err)
	}
	tests := []struct {
		name     string
		err      error
		wantHint bool
	}{
		{
			name: "IAM permission denied names the role",
			err: wrap(&googleapi.Error{Code: http.StatusForbidden,
				Message: "Permission 'iam.serviceAccounts.create' denied on resource (or it may not exist).",
				Body:    `{"error":{"status":"PERMISSION_DENIED","details":[{"reason":"IAM_PERMISSION_DENIED"}]}}`}),
			wantHint: true,
		},
		{
			name: "disabled API gets no role hint",
			err: wrap(&googleapi.Error{Code: http.StatusForbidden,
				Message: "Identity and Access Management (IAM) API has not been used in project 123 before or it is disabled.",
				Body:    `{"error":{"details":[{"reason":"SERVICE_DISABLED"}]}}`}),
		},
		{
			name: "insufficient scopes get no role hint",
			err: wrap(&googleapi.Error{Code: http.StatusForbidden,
				Message: "Request had insufficient authentication scopes.",
				Body:    `{"error":{"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`}),
		},
		{
			name: "non-403 API error gets no role hint",
			err:  wrap(&googleapi.Error{Code: http.StatusInternalServerError, Message: "internal"}),
		},
		{
			name: "non-API error gets no role hint",
			err:  errors.New("dial tcp: connection refused"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MintCreateErrorMessage(tt.err, "test-hub-project")
			assert.True(t, strings.HasPrefix(got, "failed to create GCP service account: "+tt.err.Error()),
				"message must keep the underlying error: %s", got)
			if tt.wantHint {
				assert.Contains(t, got, hint)
			} else {
				assert.NotContains(t, got, "roles/iam.serviceAccountAdmin")
			}
		})
	}
}

func TestMintGCPServiceAccount_CreatePermissionDenied_NamesRole(t *testing.T) {
	deps, svc, s, mock, adminIdent := newT4aTestWithMinting(t)
	mock.createErr = fmt.Errorf("creating service account: %w", &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Permission 'iam.serviceAccounts.create' denied on resource (or it may not exist).",
	})
	project := seedGCPProject(t, s, hubtestutil.TID("test-project-sa"), "test-project-sa", "test-project-sa", adminIdent.ID())

	rec := doGCPRequest(t, deps, svc, adminIdent, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID),
		map[string]string{})
	require.Equal(t, http.StatusBadGateway, rec.Code, "body: %s", rec.Body.String())

	var errResp apierr.ErrorResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
	assert.Contains(t, errResp.Error.Message, "iam.serviceAccounts.create")
	assert.Contains(t, errResp.Error.Message, "the hub's own GCP service account")
	assert.Contains(t, errResp.Error.Message, "roles/iam.serviceAccountAdmin on project test-hub-project")
	assert.Empty(t, mock.createdSAs)
}
