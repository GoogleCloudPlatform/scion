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
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type mpLegacyRAFixture struct {
	srv     *Server
	s       store.Store
	project *store.Project
	owner   *store.User
	alice   *store.User
	sender  *store.Agent
}

func newMPLegacyRAFixture(t *testing.T, policiesOn, _ bool) *mpLegacyRAFixture {
	t.Helper()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, policiesOn)

	ctx := context.Background()
	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	project := &store.Project{
		ID:   tid("mp-ra-proj"),
		Name: "mp-ra-proj",
		Slug: "mp-ra-proj",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	owner := &store.User{
		ID:          tid("mp-ra-owner"),
		Email:       "owner-ra@example.com",
		DisplayName: "Owner RA",
		Role:        store.UserRoleAdmin,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)
	projectOpsGrant(t, s, owner.ID, project.ID, store.ProjectRoleOwner)

	alice := &store.User{
		ID:          tid("mp-ra-alice"),
		Email:       "alice-ra@example.com",
		DisplayName: "Alice RA",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, alice))
	ensureHubMembership(ctx, s, alice.ID)
	bindProjectMember(t, s, project.ID, alice.ID)

	sender := &store.Agent{
		ID:        tid("mp-ra-sender"),
		Slug:      "sender-ra",
		Name:      "sender-ra",
		ProjectID: project.ID,
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, sender))

	return &mpLegacyRAFixture{
		srv:     srv,
		s:       s,
		project: project,
		owner:   owner,
		alice:   alice,
		sender:  sender,
	}
}

func (f *mpLegacyRAFixture) basePath() string {
	return "/api/v1/projects/" + f.project.ID + "/message-policies"
}

func (f *mpLegacyRAFixture) ownerReq(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		switch v := body.(type) {
		case string:
			raw = []byte(v)
		case []byte:
			raw = v
		default:
			raw, err = json.Marshal(body)
			require.NoError(t, err)
		}
	}
	ident := NewAuthenticatedUser(f.owner.ID, f.owner.Email, f.owner.DisplayName, f.owner.Role, string(ClientTypeAPI))
	ctx := contextWithIdentity(context.Background(), ident)
	ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "mp-ra-sess"})
	req := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rr, req)
	return rr
}

func (f *mpLegacyRAFixture) sendOutbound(t *testing.T, msg string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       msg,
	})
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/projects/"+f.project.ID+"/agents/"+f.sender.ID+"/outbound-message",
		bytes.NewReader(raw))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq = httpReq.WithContext(contextWithIdentity(httpReq.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: f.sender.ID},
		ProjectID: f.project.ID,
		Ancestry:  f.sender.Ancestry,
	}}))
	rr := httptest.NewRecorder()
	f.srv.handleAgentOutboundMessage(rr, httpReq, f.sender.ID)
	return rr
}

func raDecodeErr(t *testing.T, rr *httptest.ResponseRecorder) APIError {
	t.Helper()
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), "body: %s", rr.Body.String())
	return resp.Error
}

// TestMessagePolicyLegacyRA_RetiredFieldsRejected400 verifies that every retired
// legacy authoring field (violation_rule, system_one_rule, chain_source, and
// legacy /test sample.judgments*) returns 400 validation_error naming the field
// across create, PATCH, and /test (both chains-on and chains-off), while
// chain-level reject_reason / reject_remediation stay accepted alongside steps.
func TestMessagePolicyLegacyRA_RetiredFieldsRejected400(t *testing.T) {
	f := newMPLegacyRAFixture(t, true, true)
	ctx := context.Background()
	base := f.basePath()

	validSteps := []map[string]any{
		{"id": "v1", "role": "violation", "dialect": "cel", "expr": `message.body.contains("SECRET")`},
	}

	// Create a chain policy with chain-level reject_reason / reject_remediation.
	createRec := f.ownerReq(t, http.MethodPost, base, map[string]any{
		"name":               "ra-chain-defaults",
		"mode":               store.MessagePolicyModeEnforce,
		"scope":              map[string]any{"surfaces": []string{store.MessagePolicySurfaceAgentToUser}},
		"steps":              validSteps,
		"on_failed":          store.MessagePolicyOutcomeReject,
		"reject_reason":      "Chain default reason for {policy}",
		"reject_remediation": "Chain default remediation",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	assert.NotContains(t, createRec.Body.String(), `"chain_source"`)
	assert.NotContains(t, createRec.Body.String(), `"needs_reauthoring"`)
	var chainPol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &chainPol))
	assert.Equal(t, "Chain default reason for {policy}", chainPol.RejectReason)
	assert.Equal(t, "Chain default remediation", chainPol.RejectRemediation)

	// O2: PATCH with reject_reason / reject_remediation WITHOUT steps on an existing steps row
	// is accepted (the row already has steps), updates only Chain.RejectReason/RejectRemediation,
	// leaves steps unchanged, and bumps revision.
	t.Run("patch_chain_reject_defaults_without_steps_allowed", func(t *testing.T) {
		updReason := "Updated chain default reason"
		updRem := "Updated chain default remediation"
		patchRec := f.ownerReq(t, http.MethodPatch, base+"/"+chainPol.ID, PatchMessagePolicyRequest{
			RejectReason:      &updReason,
			RejectRemediation: &updRem,
		})
		require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
		var patched MessagePolicyResponse
		require.NoError(t, json.Unmarshal(patchRec.Body.Bytes(), &patched))
		assert.Equal(t, int64(2), patched.Revision)
		assert.Equal(t, updReason, patched.RejectReason)
		assert.Equal(t, updRem, patched.RejectRemediation)
		assert.Equal(t, chainPol.Steps, patched.Steps)

		stored, err := f.s.GetMessagePolicy(ctx, chainPol.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.Chain)
		assert.Equal(t, updReason, stored.Chain.RejectReason)
		assert.Equal(t, updRem, stored.Chain.RejectRemediation)
		assert.Equal(t, chainPol.Steps, stored.Chain.Steps)
	})

	// Seed an old-format row for PATCH and /:id/test checks.
	legacyPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "ra-seeded-legacy",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("OLD_SECRET")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "Legacy reason",
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyPol))

	// Create without steps (even with reject_reason/reject_remediation) -> 400 validation_error (field: steps).
	noStepsRec := f.ownerReq(t, http.MethodPost, base, map[string]any{
		"name":               "ra-no-steps",
		"scope":              map[string]any{"surfaces": []string{store.MessagePolicySurfaceAgentToUser}},
		"on_failed":          store.MessagePolicyOutcomeReject,
		"reject_reason":      "Only reason",
		"reject_remediation": "Only remediation",
	})
	require.Equal(t, http.StatusBadRequest, noStepsRec.Code, noStepsRec.Body.String())
	apiErr := raDecodeErr(t, noStepsRec)
	assert.Equal(t, ErrCodeValidationError, apiErr.Code)
	assert.Equal(t, "steps", apiErr.Details["field"])

	// Retired top-level fields on POST, PATCH (chain & legacy), and /test (top-level & nested policy.*).
	for _, field := range []string{"violation_rule", "system_one_rule", "chain_source"} {
		t.Run("create/"+field, func(t *testing.T) {
			body := map[string]any{
				"name":      "ra-retired-" + field,
				"scope":     map[string]any{"surfaces": []string{store.MessagePolicySurfaceAgentToUser}},
				"steps":     validSteps,
				"on_failed": store.MessagePolicyOutcomeReject,
				field:       "retired-value",
			}
			rr := f.ownerReq(t, http.MethodPost, base, body)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, field, e.Details["field"])
		})

		t.Run("patch_chain/"+field, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPatch, base+"/"+chainPol.ID, map[string]any{field: "retired-value"})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, field, e.Details["field"])
		})

		t.Run("patch_legacy/"+field, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPatch, base+"/"+legacyPol.ID, map[string]any{field: "retired-value"})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, field, e.Details["field"])
		})

		t.Run("test_top/"+field, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPost, base+"/test", map[string]any{
				"steps":     validSteps,
				"on_failed": store.MessagePolicyOutcomeReject,
				field:       "retired-value",
				"sample":    map[string]any{"surface": store.MessagePolicySurfaceAgentToUser, "body": "hi"},
			})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, field, e.Details["field"])
		})

		t.Run("test_nested/"+field, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPost, base+"/test", map[string]any{
				"policy": map[string]any{
					"steps":     validSteps,
					"on_failed": store.MessagePolicyOutcomeReject,
					field:       "retired-value",
				},
				"sample": map[string]any{"surface": store.MessagePolicySurfaceAgentToUser, "body": "hi"},
			})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, "policy."+field, e.Details["field"])
		})
	}

	// Retired legacy /test synthetic judgment sample fields.
	for _, sampleField := range []string{"judgments", "judgment_flags", "judgment_labels"} {
		t.Run("test_sample/"+sampleField, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPost, base+"/"+chainPol.ID+"/test", map[string]any{
				"sample": map[string]any{
					"surface":   store.MessagePolicySurfaceAgentToUser,
					"body":      "hi",
					sampleField: map[string]any{"q1": true},
				},
			})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			e := raDecodeErr(t, rr)
			assert.Equal(t, ErrCodeValidationError, e.Code)
			assert.Equal(t, "sample."+sampleField, e.Details["field"])
		})
	}
}
