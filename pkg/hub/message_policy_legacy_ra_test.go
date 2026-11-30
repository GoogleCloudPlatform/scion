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
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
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

func newMPLegacyRAFixture(t *testing.T, policiesOn, chainsOn bool) *mpLegacyRAFixture {
	t.Helper()
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.MessagePolicies, policiesOn)
	setServerExperimentDefault(t, srv, experiments.MessagePolicyChains, chainsOn)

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

	// Retired top-level fields on POST, PATCH (chain & legacy), and /test (top-level & nested policy.*),
	// tested both with chains ON and chains OFF.
	for _, chainsOn := range []bool{true, false} {
		setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, chainsOn)
		flagLabel := "chains_on"
		if !chainsOn {
			flagLabel = "chains_off"
		}
		for _, field := range []string{"violation_rule", "system_one_rule", "chain_source"} {
			t.Run(flagLabel+"/create/"+field, func(t *testing.T) {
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

			t.Run(flagLabel+"/patch_chain/"+field, func(t *testing.T) {
				rr := f.ownerReq(t, http.MethodPatch, base+"/"+chainPol.ID, map[string]any{field: "retired-value"})
				require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
				e := raDecodeErr(t, rr)
				assert.Equal(t, ErrCodeValidationError, e.Code)
				assert.Equal(t, field, e.Details["field"])
			})

			t.Run(flagLabel+"/patch_legacy/"+field, func(t *testing.T) {
				rr := f.ownerReq(t, http.MethodPatch, base+"/"+legacyPol.ID, map[string]any{field: "retired-value"})
				require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
				e := raDecodeErr(t, rr)
				assert.Equal(t, ErrCodeValidationError, e.Code)
				assert.Equal(t, field, e.Details["field"])
			})

			t.Run(flagLabel+"/test_top/"+field, func(t *testing.T) {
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

			t.Run(flagLabel+"/test_nested/"+field, func(t *testing.T) {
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
			t.Run(flagLabel+"/test_sample/"+sampleField, func(t *testing.T) {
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
}

// TestMessagePolicyLegacyRA_OldFormatReadOnlyAndInPlaceReplacement verifies the
// complete R-A contract for existing old-format (chain == NULL) rows:
//   - GET omits steps, chain_source, and needs_reauthoring; keeps legacy rule visible;
//   - enable/disable-only PATCH succeeds with chains ON or OFF;
//   - partial PATCH without steps returns 400 validation_error;
//   - /test on old-format row without steps override returns 400 validation_error;
//   - full-steps replacement requires expected_revision (missing -> 400, stale -> 409,
//     matching -> 200 with fail-closed sentinel, cleared system_one_refs, no auto-derivation,
//     and runtime evaluation switched to the new steps).
func TestMessagePolicyLegacyRA_OldFormatReadOnlyAndInPlaceReplacement(t *testing.T) {
	f := newMPLegacyRAFixture(t, true, true)
	ctx := context.Background()
	base := f.basePath()

	legacy := &store.MessagePolicy{
		ProjectID:         f.project.ID,
		Name:              "ra-old-format",
		Enabled:           true,
		Mode:              store.MessagePolicyModeEnforce,
		Scope:             store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule:     `message.body.contains("OLD_TOKEN")`,
		SystemOneRefs:     []string{"stale-inst"},
		OnFailed:          store.MessagePolicyOutcomeReject,
		RejectReason:      "Old format rejected",
		RejectRemediation: "Old remediation",
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacy))
	require.Equal(t, int64(1), legacy.Revision)

	// 1. GET returns read-only old-format shape: no steps, no chain_source, needs_reauthoring: true.
	getRec := f.ownerReq(t, http.MethodGet, base+"/"+legacy.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	rawBody := getRec.Body.String()
	assert.NotContains(t, rawBody, `"steps"`)
	assert.NotContains(t, rawBody, `"chain_source"`)
	assert.Contains(t, rawBody, `"needs_reauthoring":true`)
	var got MessagePolicyResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
	assert.True(t, got.NeedsReauthoring)
	assert.Equal(t, `message.body.contains("OLD_TOKEN")`, got.ViolationRule)
	assert.Equal(t, "Old format rejected", got.RejectReason)
	assert.Equal(t, "Old remediation", got.RejectRemediation)

	// 2. Runtime evaluation of the old-format row works unchanged (even with chains OFF).
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, false)
	sendRec := f.sendOutbound(t, "leaking OLD_TOKEN")
	require.Equal(t, http.StatusUnprocessableEntity, sendRec.Code, sendRec.Body.String())
	assert.Contains(t, sendRec.Body.String(), "Old format rejected")

	// 3. Enable/disable-only PATCH succeeds with chains OFF (rev 1 -> 2 -> 3).
	disabled := false
	enabled := true
	disRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{Enabled: &disabled})
	require.Equal(t, http.StatusOK, disRec.Code, disRec.Body.String())
	var disResp MessagePolicyResponse
	require.NoError(t, json.Unmarshal(disRec.Body.Bytes(), &disResp))
	assert.False(t, disResp.Enabled)
	assert.Equal(t, int64(2), disResp.Revision)

	enRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{Enabled: &enabled})
	require.Equal(t, http.StatusOK, enRec.Code, enRec.Body.String())
	var enResp MessagePolicyResponse
	require.NoError(t, json.Unmarshal(enRec.Body.Bytes(), &enResp))
	assert.True(t, enResp.Enabled)
	assert.Equal(t, int64(3), enResp.Revision)

	// 4. Chains OFF: no legacy authoring fallback; POST/PATCH-steps/test all return 400 experiment_disabled.
	newSteps := []store.MessagePolicyStep{
		{ID: "v_new", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("NEW_TOKEN")`},
	}
	assertExpDisabled := func(t *testing.T, rr *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Equal(t, ErrCodeExperimentDisabled, raDecodeErr(t, rr).Code)
	}
	assertExpDisabled(t, f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:     "blocked-when-chains-off",
		Scope:    store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:    newSteps,
		OnFailed: store.MessagePolicyOutcomeReject,
	}))
	assertExpDisabled(t, f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &newSteps,
		ExpectedRevision: 3,
	}))
	assertExpDisabled(t, f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Steps:    newSteps,
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "NEW_TOKEN"},
	}))
	assertExpDisabled(t, f.ownerReq(t, http.MethodPost, base+"/"+legacy.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "OLD_TOKEN"},
	}))

	// 5. Turn chains ON: partial edits on old-format row without steps -> 400 validation_error.
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, true)
	desc := "cannot edit description on legacy row"
	shadowMode := store.MessagePolicyModeShadow
	newReason := "cannot edit reason alone"
	for _, tc := range []struct {
		name string
		req  PatchMessagePolicyRequest
	}{
		{"description_only", PatchMessagePolicyRequest{Description: &desc}},
		{"mode_only", PatchMessagePolicyRequest{Mode: &shadowMode}},
		{"reject_reason_only", PatchMessagePolicyRequest{RejectReason: &newReason}},
		{"enabled_plus_description", PatchMessagePolicyRequest{Enabled: &disabled, Description: &desc}},
	} {
		t.Run("partial_legacy_patch_rejected/"+tc.name, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, tc.req)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Equal(t, ErrCodeValidationError, raDecodeErr(t, rr).Code)
		})
	}

	// /test on old-format row without steps override -> 400 validation_error (field: steps).
	legacyTestRec := f.ownerReq(t, http.MethodPost, base+"/"+legacy.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "OLD_TOKEN"},
	})
	require.Equal(t, http.StatusBadRequest, legacyTestRec.Code, legacyTestRec.Body.String())
	assert.Equal(t, ErrCodeValidationError, raDecodeErr(t, legacyTestRec).Code)
	assert.Equal(t, "steps", raDecodeErr(t, legacyTestRec).Details["field"])

	// 6. Full-steps replacement on old-format row requires expected_revision:
	//    omitted -> 400 validation_error (field: expected_revision); stale -> 409 revision_conflict.
	missingRevRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps: &newSteps,
	})
	require.Equal(t, http.StatusBadRequest, missingRevRec.Code, missingRevRec.Body.String())
	missingErr := raDecodeErr(t, missingRevRec)
	assert.Equal(t, ErrCodeValidationError, missingErr.Code)
	assert.Equal(t, "expected_revision", missingErr.Details["field"])

	staleRevRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &newSteps,
		ExpectedRevision: 2, // current is 3
	})
	require.Equal(t, http.StatusConflict, staleRevRec.Code, staleRevRec.Body.String())
	assert.Equal(t, ErrCodeRevisionConflict, raDecodeErr(t, staleRevRec).Code)

	// 7. Valid full-steps replacement with matching expected_revision=3 and companion fields
	//    succeeds (200), clears needs_reauthoring, writes fail-closed sentinel, clears
	//    system_one_refs, bumps revision 3 -> 4, and does NOT auto-derive steps from the old rule.
	newDesc := "Replaced in place with chain steps"
	newRejectReason := "New chain default reason"
	newRejectRemediation := "New chain default remediation"
	replaceRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Description:       &newDesc,
		Steps:             &newSteps,
		RejectReason:      &newRejectReason,
		RejectRemediation: &newRejectRemediation,
		ExpectedRevision:  3,
	})
	require.Equal(t, http.StatusOK, replaceRec.Code, replaceRec.Body.String())
	assert.NotContains(t, replaceRec.Body.String(), `"needs_reauthoring"`)
	var replaced MessagePolicyResponse
	require.NoError(t, json.Unmarshal(replaceRec.Body.Bytes(), &replaced))
	assert.Equal(t, int64(4), replaced.Revision)
	assert.False(t, replaced.NeedsReauthoring)
	assert.Equal(t, newDesc, replaced.Description)
	assert.Equal(t, newRejectReason, replaced.RejectReason)
	assert.Equal(t, newRejectRemediation, replaced.RejectRemediation)
	assert.Equal(t, newSteps, replaced.Steps)
	assert.Empty(t, replaced.SystemOneRefs)
	assert.Empty(t, replaced.ViolationRule)

	stored, err := f.s.GetMessagePolicy(ctx, legacy.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.Chain)
	assert.Equal(t, newSteps, stored.Chain.Steps)
	assert.Equal(t, messagepolicy.ChainLegacySentinelViolationRule, stored.ViolationRule)
	assert.Empty(t, stored.SystemOneRefs)

	// Runtime evaluation now uses NEW_TOKEN (OLD_TOKEN is admitted, NEW_TOKEN is rejected).
	oldSend := f.sendOutbound(t, "contains OLD_TOKEN only")
	require.Equal(t, http.StatusOK, oldSend.Code, oldSend.Body.String())

	newSend := f.sendOutbound(t, "contains NEW_TOKEN")
	require.Equal(t, http.StatusUnprocessableEntity, newSend.Code, newSend.Body.String())

	// 8. O3: Replacing a legacy row with RejectReason="Old" using PATCH {steps, expected_revision}
	//    with NO reject_* fields clears chain-level reasons (does not inherit legacy RejectReason)
	//    and never exposes the downgrade sentinel.
	t.Run("replace_legacy_omitting_reject_defaults_clears_chain_reason", func(t *testing.T) {
		legacyWithOldReason := &store.MessagePolicy{
			ProjectID:         f.project.ID,
			Name:              "ra-old-reason-omit",
			Enabled:           true,
			Mode:              store.MessagePolicyModeEnforce,
			Scope:             store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			ViolationRule:     `message.body.contains("OLD")`,
			OnFailed:          store.MessagePolicyOutcomeReject,
			RejectReason:      "Old",
			RejectRemediation: "Old remediation",
		}
		require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyWithOldReason))

		repRec := f.ownerReq(t, http.MethodPatch, base+"/"+legacyWithOldReason.ID, PatchMessagePolicyRequest{
			Steps:            &newSteps,
			ExpectedRevision: 1,
		})
		require.Equal(t, http.StatusOK, repRec.Code, repRec.Body.String())
		assert.NotContains(t, repRec.Body.String(), "requires a newer Hub")
		assert.NotContains(t, repRec.Body.String(), `"needs_reauthoring"`)
		var repResp MessagePolicyResponse
		require.NoError(t, json.Unmarshal(repRec.Body.Bytes(), &repResp))
		assert.Empty(t, repResp.RejectReason)
		assert.Empty(t, repResp.RejectRemediation)

		storedRep, err := f.s.GetMessagePolicy(ctx, legacyWithOldReason.ID)
		require.NoError(t, err)
		require.NotNil(t, storedRep.Chain)
		assert.Empty(t, storedRep.Chain.RejectReason)
		assert.Empty(t, storedRep.Chain.RejectRemediation)
	})

	// 9. Delete of an old-format row succeeds even with chains OFF.
	legacyToDelete := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "ra-old-delete",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeAdmit,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyToDelete))
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, false)
	delRec := f.ownerReq(t, http.MethodDelete, base+"/"+legacyToDelete.ID, nil)
	assert.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
}
