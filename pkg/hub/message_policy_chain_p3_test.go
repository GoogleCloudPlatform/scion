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
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestChainSentinel_LegacyColumns(t *testing.T) {
	f := newMPChainP1Fixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	assertSentinelHidden := func(t *testing.T, body string, name string) {
		t.Helper()
		assert.NotContains(t, body, `"violation_rule"`)
		assert.NotContains(t, body, `"chain":`)
		assert.NotContains(t, body, messagepolicy.ChainLegacySentinelRejectReason(name))
	}

	assertSentinelInDB := func(t *testing.T, id, name string) {
		t.Helper()
		stored, err := f.s.GetMessagePolicy(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, stored.Chain)
		assert.Equal(t, messagepolicy.ChainLegacySentinelViolationRule, stored.ViolationRule)
		assert.Empty(t, stored.SystemOneRule)
		assert.Equal(t, messagepolicy.ChainLegacySentinelRejectReason(name), stored.RejectReason)
		assert.Empty(t, stored.RejectRemediation)
	}

	stepA := store.MessagePolicyStep{
		ID:      "guard_a",
		Role:    store.MessagePolicyStepRoleGuard,
		Dialect: store.MessagePolicyStepDialectCEL,
		Expr:    `surface == "agent_to_user"`,
	}
	stepB := store.MessagePolicyStep{
		ID:      "viol_b",
		Role:    store.MessagePolicyStepRoleViolation,
		Dialect: store.MessagePolicyStepDialectCEL,
		Expr:    `message.body.contains("BAD")`,
	}

	// 1. Create
	rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:         "sentinel-pol",
		Mode:         store.MessagePolicyModeEnforce,
		Scope:        store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:        []store.MessagePolicyStep{stepA, stepB},
		OnFailed:     store.MessagePolicyOutcomeReject,
		RejectReason: "Authored chain reason",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assertSentinelHidden(t, rr.Body.String(), "sentinel-pol")
	var pol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &pol))
	assertSentinelInDB(t, pol.ID, "sentinel-pol")

	// 2. Rename -> sentinel reject_reason refreshed to new name, API still hides sentinel.
	newName := "sentinel-renamed"
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+pol.ID, PatchMessagePolicyRequest{Name: &newName})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assertSentinelHidden(t, rr.Body.String(), newName)
	assertSentinelInDB(t, pol.ID, newName)

	// 3. Reorder -> revision bumps, sentinel preserved, API hides sentinel.
	reordered := []store.MessagePolicyStep{stepB, stepA}
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+pol.ID, PatchMessagePolicyRequest{Steps: &reordered})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assertSentinelHidden(t, rr.Body.String(), newName)
	var afterReorder MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &afterReorder))
	assert.Equal(t, int64(3), afterReorder.Revision)
	require.Len(t, afterReorder.Steps, 2)
	assert.Equal(t, "viol_b", afterReorder.Steps[0].ID)
	assert.Equal(t, "guard_a", afterReorder.Steps[1].ID)
	assertSentinelInDB(t, pol.ID, newName)

	// 4. Old-shape PATCH (description only) preserves chain and sentinel.
	desc := "keep chain intact"
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+pol.ID, PatchMessagePolicyRequest{Description: &desc})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assertSentinelHidden(t, rr.Body.String(), newName)
	assertSentinelInDB(t, pol.ID, newName)

	// 5. GET and LIST never expose sentinel.
	rr = f.ownerReq(t, http.MethodGet, base+"/"+pol.ID, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assertSentinelHidden(t, rr.Body.String(), newName)

	rr = f.ownerReq(t, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assertSentinelHidden(t, rr.Body.String(), newName)

	// 6. Convert -> sentinel written in DB and hidden in response.
	convPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "sentinel-convert",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		Revision:      1,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, convPol))

	rr = f.ownerReq(t, http.MethodPatch, base+"/"+convPol.ID, PatchMessagePolicyRequest{
		Steps:            &reordered,
		ExpectedRevision: 1,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assertSentinelHidden(t, rr.Body.String(), "sentinel-convert")
	assertSentinelInDB(t, convPol.ID, "sentinel-convert")
}

func TestTest_PerStep(t *testing.T) {
	f := newMPChainP1Fixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	steps := []store.MessagePolicyStep{
		{
			ID:      "only_user",
			Role:    store.MessagePolicyStepRoleGuard,
			Dialect: store.MessagePolicyStepDialectCEL,
			Expr:    `surface == "agent_to_user"`,
		},
		{
			ID:          "no_secret",
			Role:        store.MessagePolicyStepRoleViolation,
			Dialect:     store.MessagePolicyStepDialectCEL,
			Expr:        `message.body.contains("TOP_SECRET")`,
			Reason:      "Step blocked secret to {recipient}.",
			Remediation: "Strip secret.",
		},
	}

	// 1. Inline /test: guard-false -> through=1, deciding_step=only_user, verdict=skip_policy, step[1].executed=false.
	rr := f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Mode: store.MessagePolicyModeEnforce,
		Scope: &store.MessagePolicyScope{
			Surfaces: []string{store.MessagePolicySurfaceAgentToUser, store.MessagePolicySurfaceAgentToConversation},
		},
		Steps:    steps,
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample: &MessagePolicyTestSample{
			Surface: store.MessagePolicySurfaceAgentToConversation,
			Body:    "TOP_SECRET_CANARY_NEVER_ECHO",
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "TOP_SECRET_CANARY_NEVER_ECHO")

	var resp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.True(t, resp.ScopeMatched)
	assert.Equal(t, store.MessagePolicyClassPass, resp.Class)
	assert.Equal(t, messagepolicy.OutcomeAdmit, resp.Outcome)
	require.NotNil(t, resp.Through)
	assert.Equal(t, 1, *resp.Through)
	require.NotNil(t, resp.DecidingStep)
	assert.Equal(t, "only_user", resp.DecidingStep.ID)
	assert.Equal(t, store.MessagePolicyStepRoleGuard, resp.DecidingStep.Role)
	assert.Equal(t, messagepolicy.ChainVerdictSkipPolicy, resp.Verdict)
	require.Len(t, resp.Steps, 2)
	assert.True(t, resp.Steps[0].Executed)
	assert.Equal(t, "fail", resp.Steps[0].Class)
	assert.Equal(t, messagepolicy.HandlingSkipPolicy, resp.Steps[0].ConsumerHandling)
	require.NotNil(t, resp.Steps[0].DurationMs)
	assert.False(t, resp.Steps[1].Executed)
	assert.Empty(t, resp.Steps[1].Class)
	assert.Empty(t, resp.Steps[1].ConsumerHandling)
	assert.Nil(t, resp.Steps[1].DurationMs)

	// 2. Stored chain /test: violation-true -> reject with step reason and per-step trace.
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:         "chain-for-test",
		Mode:         store.MessagePolicyModeEnforce,
		Scope:        store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:        steps,
		OnFailed:     store.MessagePolicyOutcomeReject,
		RejectReason: "Chain fallback reason.",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))

	rr = f.ownerReq(t, http.MethodPost, base+"/"+created.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{
			Surface: store.MessagePolicySurfaceAgentToUser,
			Body:    "leaking TOP_SECRET here",
			Recipient: &messagepolicy.RecipientFacts{
				Kind: "user",
				ID:   "u1",
				Slug: "alice",
			},
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "TOP_SECRET")
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, store.MessagePolicyClassViolation, resp.Class)
	assert.Equal(t, messagepolicy.OutcomeReject, resp.Outcome)
	assert.Equal(t, store.MessagePolicyActionRejected, resp.Action)
	assert.Equal(t, "Step blocked secret to alice.", resp.Reason)
	assert.Equal(t, "Strip secret.", resp.Remediation)
	require.NotNil(t, resp.Through)
	assert.Equal(t, 2, *resp.Through)
	require.NotNil(t, resp.DecidingStep)
	assert.Equal(t, "no_secret", resp.DecidingStep.ID)
	assert.Equal(t, store.MessagePolicyStepRoleViolation, resp.DecidingStep.Role)
	assert.Equal(t, messagepolicy.ChainVerdictReject, resp.Verdict)
	require.Len(t, resp.Steps, 2)
	assert.True(t, resp.Steps[0].Executed)
	assert.Equal(t, messagepolicy.HandlingContinue, resp.Steps[0].ConsumerHandling)
	assert.True(t, resp.Steps[1].Executed)
	assert.Equal(t, messagepolicy.HandlingRejectViolation, resp.Steps[1].ConsumerHandling)

	// 3. Truncated body (>16 KiB) -> failed/body_truncated, through=0, all steps executed=false.
	oversize := strings.Repeat("a", messagepolicy.MaxBodyBytes+128)
	rr = f.ownerReq(t, http.MethodPost, base+"/"+created.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{
			Surface: store.MessagePolicySurfaceAgentToUser,
			Body:    oversize,
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.True(t, resp.BodyTruncated)
	assert.Equal(t, store.MessagePolicyClassFailed, resp.Class)
	assert.Equal(t, messagepolicy.ReasonBodyTruncated, resp.ReasonCode)
	require.NotNil(t, resp.Through)
	assert.Equal(t, 0, *resp.Through)
	assert.Equal(t, messagepolicy.ChainVerdictError, resp.Verdict)
	require.Len(t, resp.Steps, 2)
	assert.False(t, resp.Steps[0].Executed)
	assert.False(t, resp.Steps[1].Executed)

	// 4. Scope miss -> scope_matched=false; uncovered surface -> 400 surface_not_covered.
	rr = f.ownerReq(t, http.MethodPost, base+"/"+created.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{
			Surface: store.MessagePolicySurfaceAgentToConversation,
			Body:    "SECRET_SHOULD_NOT_ECHO",
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "SECRET_SHOULD_NOT_ECHO")
	var missResp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &missResp))
	assert.False(t, missResp.ScopeMatched)

	rr = f.ownerReq(t, http.MethodPost, base+"/"+created.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{
			Surface: store.MessagePolicySurfaceGroupPost,
			Body:    "hi",
		},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeSurfaceNotCovered)

	// 5. Judgment step with System One off -> 400 unsupported_dialect; sample.step_judgments on CEL-only policy -> 400 validation_error.
	rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Mode: store.MessagePolicyModeEnforce,
		Steps: []store.MessagePolicyStep{
			{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{}`)},
			{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `true`},
		},
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "hi"},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)

	rr = f.ownerReq(t, http.MethodPost, base+"/"+created.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{
			Surface:       store.MessagePolicySurfaceAgentToUser,
			Body:          "hi",
			StepJudgments: map[string]json.RawMessage{"j1": json.RawMessage(`{"flags":{"bad":true}}`)},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeValidation)

	// 6. W phase validator on /test: shadow mode accepted (action=shadow).
	rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Mode:     store.MessagePolicyModeShadow,
		Steps:    steps,
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "TOP_SECRET"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var shadowTestResp TestMessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &shadowTestResp))
	assert.Equal(t, store.MessagePolicyModeShadow, shadowTestResp.Mode)
	assert.Equal(t, store.MessagePolicyActionShadow, shadowTestResp.Action)
	assert.Equal(t, store.MessagePolicyClassViolation, shadowTestResp.Class)

	// 7. No decision row persisted by any /test call.
	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, decs.Items)

	// 8. Legacy /test with violation_rule is rejected with 400 validation_error (chains flag on or off).
	legacyTestReq := map[string]any{
		"name":           "legacy-inline-test",
		"mode":           store.MessagePolicyModeEnforce,
		"scope":          map[string]any{"surfaces": []string{store.MessagePolicySurfaceAgentToUser}},
		"violation_rule": `message.body.contains("LEGACY")`,
		"on_failed":      store.MessagePolicyOutcomeReject,
		"reject_reason":  "Legacy hit",
		"sample":         map[string]any{"surface": store.MessagePolicySurfaceAgentToUser, "body": "LEGACY"},
	}
	rrOn := f.ownerReq(t, http.MethodPost, base+"/test", legacyTestReq)
	assert.Equal(t, http.StatusBadRequest, rrOn.Code, rrOn.Body.String())
	assert.Contains(t, rrOn.Body.String(), ErrCodeValidationError)
	assert.Contains(t, rrOn.Body.String(), "violation_rule")
}

func TestChainReject422_StepRoleDetails(t *testing.T) {
	f := newMPChainP1Fixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	// Create a chain policy matching E1 (agent_to_user) and E2 (agent_to_conversation).
	rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name: "chain-422-details",
		Mode: store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{store.MessagePolicySurfaceAgentToUser, store.MessagePolicySurfaceAgentToConversation},
		},
		Steps: []store.MessagePolicyStep{
			{
				ID:          "block_token",
				Role:        store.MessagePolicyStepRoleViolation,
				Dialect:     store.MessagePolicyStepDialectCEL,
				Expr:        `message.body.contains("CHAIN_BLOCK")`,
				Reason:      "Step rejected token.",
				Remediation: "Remove token.",
			},
		},
		OnFailed:     store.MessagePolicyOutcomeReject,
		RejectReason: "Chain fallback.",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	// Also seed a legacy policy matching E1 directly in the store (runtime evaluation unchanged).
	legacyPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "legacy-422-details",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("LEGACY_BLOCK")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "Legacy rejected.",
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyPol))

	// 1. E1 authored chain reject -> 422 details carry step and role.
	rr = f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       "contains CHAIN_BLOCK",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var body struct {
		Error struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, string(MessageDenialPolicyRejected), body.Error.Code)
	assert.Equal(t, "Step rejected token.", body.Error.Message)
	assert.Equal(t, "chain-422-details", body.Error.Details["policy"])
	assert.Equal(t, "block_token", body.Error.Details["step"])
	assert.Equal(t, store.MessagePolicyStepRoleViolation, body.Error.Details["role"])
	assert.Equal(t, "Remove token.", body.Error.Details["remediation"])

	// 2. E2 authored chain reject -> 422 details carry step and role.
	rr = f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + f.conv.ID,
		Msg:             "contains CHAIN_BLOCK in conv",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	body.Error.Details = nil
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, "block_token", body.Error.Details["step"])
	assert.Equal(t, store.MessagePolicyStepRoleViolation, body.Error.Details["role"])

	// 3. toAgentDMError surfaces step and role from originPolicyRejection.details.
	_, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
		sender: f.sender,
		originSnap: h2FactSnapshot{
			surface:       store.MessagePolicySurfaceAgentToUser,
			projectID:     f.project.ID,
			senderID:      f.sender.ID,
			senderSlug:    f.sender.Slug,
			recipientKind: "user",
			recipientID:   f.alice.ID,
			recipientSlug: f.alice.Email,
			msgType:       "message",
			msgBody:       "contains CHAIN_BLOCK",
			introBody:     "contains CHAIN_BLOCK",
		},
	})
	require.NotNil(t, rej)
	dmErr := rej.toAgentDMError()
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusUnprocessableEntity, dmErr.HTTPStatus)
	assert.Equal(t, "block_token", dmErr.Details["step"])
	assert.Equal(t, store.MessagePolicyStepRoleViolation, dmErr.Details["role"])

	// 4. Legacy reject -> 422 details MUST NOT carry step or role.
	rr = f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       "contains LEGACY_BLOCK",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	body.Error.Details = nil
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	assert.Equal(t, "Legacy rejected.", body.Error.Message)
	assert.Equal(t, "legacy-422-details", body.Error.Details["policy"])
	assert.NotContains(t, body.Error.Details, "step")
	assert.NotContains(t, body.Error.Details, "role")
}

func TestChainDisableOnlyPatch_SkipsFullRevalidation(t *testing.T) {
	f := newMPChainP1Fixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"
	disabled := false

	// 4. Flag ON: disable-only PATCH succeeds even when the stored chain would no longer validate
	// (P1 audit recommendation + EM decision #4).
	invalidStoredChain := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "stored-invalid-chain",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow, // out of P1/P3 phase scope
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		RejectReason:  messagepolicy.ChainLegacySentinelRejectReason("stored-invalid-chain"),
		Chain: &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{ID: "bad_expr", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `this is not valid CEL !!!`},
			},
		},
		OnFailed: store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, invalidStoredChain))

	// Non-disable edit on the invalid stored chain fails validation (400).
	desc := "should fail validation"
	rr := f.ownerReq(t, http.MethodPatch, base+"/"+invalidStoredChain.ID, PatchMessagePolicyRequest{Description: &desc})
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// Disable-only PATCH succeeds (200) even with flag ON.
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+invalidStoredChain.ID, PatchMessagePolicyRequest{Enabled: &disabled})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var disabledResp MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &disabledResp))
	assert.False(t, disabledResp.Enabled)

	// 5. Negative cases for the disable-only predicate (Review Opt 2):
	// combining enabled:false with any other mutable field (mode, scope, steps,
	// violation_rule, or on_failed_reasons) must NOT bypass full chain validation
	// and must leave the stored policy unchanged at the same revision.
	admitPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "p3-neg-disable-target",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		RejectReason:  messagepolicy.ChainLegacySentinelRejectReason("p3-neg-disable-target"),
		Chain: &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `message.body.contains("BLOCK")`},
			},
		},
		OnFailed: store.MessagePolicyOutcomeAdmit,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, admitPol))
	beforeNeg, err := f.s.GetMessagePolicy(ctx, admitPol.ID)
	require.NoError(t, err)
	require.True(t, beforeNeg.Enabled)

	badMode := "bogus_mode"
	uncoveredScope := store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceGroupPost}}
	judgmentSteps := []store.MessagePolicyStep{
		{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{}`)},
		{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `true`},
	}
	badReasons := map[string]string{"bogus_reason": store.MessagePolicyOutcomeReject}

	negCases := []struct {
		name     string
		req      any
		wantCode string
	}{
		{
			name:     "disable+mode_invalid",
			req:      PatchMessagePolicyRequest{Enabled: &disabled, Mode: &badMode},
			wantCode: ErrCodeValidationError,
		},
		{
			name:     "disable+scope_uncovered",
			req:      PatchMessagePolicyRequest{Enabled: &disabled, Scope: &uncoveredScope},
			wantCode: messagepolicy.ErrCodeSurfaceNotCovered,
		},
		{
			name:     "disable+steps_judgment",
			req:      PatchMessagePolicyRequest{Enabled: &disabled, Steps: &judgmentSteps},
			wantCode: messagepolicy.ErrCodeUnsupportedDialect,
		},
		{
			name:     "disable+invalid_on_failed_reasons",
			req:      PatchMessagePolicyRequest{Enabled: &disabled, OnFailedReasons: &badReasons},
			wantCode: ErrCodeValidationError,
		},
		{
			name:     "disable+violation_rule",
			req:      map[string]any{"enabled": false, "violation_rule": "true"},
			wantCode: ErrCodeValidationError,
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			rr := f.ownerReq(t, http.MethodPatch, base+"/"+admitPol.ID, tc.req)
			assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.wantCode)

			after, err := f.s.GetMessagePolicy(ctx, admitPol.ID)
			require.NoError(t, err)
			assert.Equal(t, beforeNeg.Revision, after.Revision)
			assert.True(t, after.Enabled)
			assert.Equal(t, beforeNeg.Mode, after.Mode)
			assert.Equal(t, beforeNeg.Scope, after.Scope)
		})
	}
}
