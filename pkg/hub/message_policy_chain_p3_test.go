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

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestChainConvert_LegacyToChainAndGuards(t *testing.T) {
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
			Expr:        `message.body.contains("SECRET")`,
			Reason:      "Step blocked secret.",
			Remediation: "Remove secret.",
		},
	}

	// Seed a legacy policy with system_one_refs and custom reject_reason/remediation
	// to verify conversion clears system_one_refs and moves reasons to chain level.
	legacy := &store.MessagePolicy{
		ProjectID:         f.project.ID,
		Name:              "legacy-convert-ok",
		Enabled:           true,
		Mode:              store.MessagePolicyModeEnforce,
		Scope:             store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule:     `message.body.contains("OLD_RULE")`,
		SystemOneRule:     `{"version":1,"inputs":["message.body"],"questions":[]}`,
		SystemOneRefs:     []string{"inst-legacy"},
		OnUncertain:       store.MessagePolicyOutcomeReject,
		OnFailed:          store.MessagePolicyOutcomeReject,
		RejectReason:      "Inherited legacy reason",
		RejectRemediation: "Inherited legacy remediation",
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacy))
	require.Equal(t, int64(1), legacy.Revision)

	// 1. Stale expected_revision -> 409 revision_conflict; row remains legacy.
	rr := f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &steps,
		ExpectedRevision: 99,
	})
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeRevisionConflict)
	stillLegacy, err := f.s.GetMessagePolicy(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Nil(t, stillLegacy.Chain)
	assert.Equal(t, int64(1), stillLegacy.Revision)

	// 2. Mixing steps with explicit violation_rule or system_one_rule -> 400 validation_error.
	badRule := "true"
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:         &steps,
		ViolationRule: &badRule,
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeValidationError)

	// 3. Flag off -> convert returns 400 experiment_disabled.
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, false)
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &steps,
		ExpectedRevision: 1,
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, true)

	// 4. Valid convert with matching expected_revision -> 200, single revision bump (1->2),
	// sentinel in DB row, chain-level reasons preserved, system_one_refs cleared.
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{
		Steps:            &steps,
		ExpectedRevision: 1,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var resp MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, int64(2), resp.Revision)
	assert.Equal(t, store.MessagePolicyChainSourceAuthored, resp.ChainSource)
	require.Len(t, resp.Steps, 2)
	assert.Equal(t, "Inherited legacy reason", resp.RejectReason)
	assert.Equal(t, "Inherited legacy remediation", resp.RejectRemediation)
	assert.Empty(t, resp.SystemOneRefs)
	assert.Empty(t, resp.ViolationRule)
	assert.Nil(t, resp.Chain)

	stored, err := f.s.GetMessagePolicy(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), stored.Revision)
	require.NotNil(t, stored.Chain)
	assert.Equal(t, store.MessagePolicyChainVersion, stored.Chain.Version)
	assert.Equal(t, "Inherited legacy reason", stored.Chain.RejectReason)
	assert.Equal(t, "Inherited legacy remediation", stored.Chain.RejectRemediation)
	assert.Equal(t, messagepolicy.ChainLegacySentinelViolationRule, stored.ViolationRule)
	assert.Empty(t, stored.SystemOneRule)
	assert.Empty(t, stored.SystemOneRefs)
	assert.Equal(t, messagepolicy.ChainLegacySentinelRejectReason("legacy-convert-ok"), stored.RejectReason)
	assert.Empty(t, stored.RejectRemediation)

	// 5. No chain -> legacy path: setting violation_rule or system_one_rule on chain policy -> 400.
	vRule := `false`
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{ViolationRule: &vRule})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeValidationError)

	s1Rule := `{"version":1}`
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacy.ID, PatchMessagePolicyRequest{SystemOneRule: &s1Rule})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeValidationError)

	// 6. W phase scope: converting shadow and agent_dm legacy policies succeeds (200);
	// judgment step remains 400 not_yet_supported.
	legacyShadow := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "legacy-shadow",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyShadow))
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyShadow.ID, PatchMessagePolicyRequest{Steps: &steps})
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	legacyDM := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "legacy-dm",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyDM))
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyDM.ID, PatchMessagePolicyRequest{Steps: &steps})
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	judgmentSteps := []store.MessagePolicyStep{
		{ID: "j1", Role: store.MessagePolicyStepRoleJudgment, Dialect: store.MessagePolicyStepDialectSystemOne, SystemOne: json.RawMessage(`{}`)},
		{ID: "v1", Role: store.MessagePolicyStepRoleViolation, Dialect: store.MessagePolicyStepDialectCEL, Expr: `true`},
	}
	legacyForJdg := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "legacy-jdg",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, legacyForJdg))
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyForJdg.ID, PatchMessagePolicyRequest{Steps: &judgmentSteps})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), messagepolicy.ErrCodeUnsupportedDialect)
}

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
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:          "sentinel-convert",
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `false`,
		OnFailed:      store.MessagePolicyOutcomeReject,
	})
	require.Equal(t, http.StatusCreated, rr.Code)
	var convPol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &convPol))

	rr = f.ownerReq(t, http.MethodPatch, base+"/"+convPol.ID, PatchMessagePolicyRequest{Steps: &reordered})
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

	// 8. Legacy /test stays byte-identical (no additive through/deciding_step/verdict/steps).
	legacyTestReq := TestMessagePolicyRequest{
		Name:          "legacy-inline-test",
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("LEGACY")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "Legacy hit",
		Sample:        &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "LEGACY"},
	}
	rrOn := f.ownerReq(t, http.MethodPost, base+"/test", legacyTestReq)
	require.Equal(t, http.StatusOK, rrOn.Code, rrOn.Body.String())

	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, false)
	rrOff := f.ownerReq(t, http.MethodPost, base+"/test", legacyTestReq)
	require.Equal(t, http.StatusOK, rrOff.Code, rrOff.Body.String())

	var mapOn, mapOff map[string]any
	require.NoError(t, json.Unmarshal(rrOn.Body.Bytes(), &mapOn))
	require.NoError(t, json.Unmarshal(rrOff.Body.Bytes(), &mapOff))
	delete(mapOn, "elapsed_ms")
	delete(mapOff, "elapsed_ms")
	assert.Equal(t, mapOff, mapOn, "legacy /test response must be identical whether chains flag is on or off")
	assert.NotContains(t, mapOn, "through")
	assert.NotContains(t, mapOn, "deciding_step")
	assert.NotContains(t, mapOn, "verdict")
	assert.NotContains(t, mapOn, "steps")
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

	// Also create a legacy policy matching E1.
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:          "legacy-422-details",
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("LEGACY_BLOCK")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "Legacy rejected.",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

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

func TestChainDisabledFlag(t *testing.T) {
	f := newMPChainP1Fixture(t, true, true)
	ctx := context.Background()
	base := "/api/v1/projects/" + f.project.ID + "/message-policies"

	steps := []store.MessagePolicyStep{
		{
			ID:      "v1",
			Role:    store.MessagePolicyStepRoleViolation,
			Dialect: store.MessagePolicyStepDialectCEL,
			Expr:    `false`,
		},
	}

	// Create two chain policies: one on_failed=admit, one on_failed=reject.
	rr := f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:     "chain-admit-on-disabled",
		Mode:     store.MessagePolicyModeEnforce,
		Scope:    store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:    steps,
		OnFailed: store.MessagePolicyOutcomeAdmit,
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var admitPol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &admitPol))

	// Create a legacy policy that must stay unaffected when chains flag is off.
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:          "legacy-unaffected",
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: `message.body.contains("LEGACY_HIT")`,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "Legacy active",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var legacyPol MessagePolicyResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &legacyPol))

	// Turn chains flag OFF.
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, false)

	// 1. Existing chain with on_failed=admit -> admits with failed/chain_disabled (never falls back to sentinel!).
	rr = f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       "clean message",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		PolicyID:  admitPol.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, decs.Items, 1)
	assert.Equal(t, store.MessagePolicyClassFailed, decs.Items[0].Class)
	assert.Equal(t, messagepolicy.ReasonChainDisabled, decs.Items[0].CELErrorReason)
	assert.Equal(t, store.MessagePolicyActionAdmitted, decs.Items[0].Action)

	// Legacy policy still enforces while chains flag is off.
	rr = f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       "contains LEGACY_HIT",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	assert.Contains(t, rr.Body.String(), "Legacy active")

	// Seed a chain policy with on_failed=reject -> rejects with failed/chain_disabled.
	rejectPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "chain-reject-on-disabled",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		ViolationRule: messagepolicy.ChainLegacySentinelViolationRule,
		RejectReason:  messagepolicy.ChainLegacySentinelRejectReason("chain-reject-on-disabled"),
		Chain: &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps:   steps,
		},
		OnFailed: store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(ctx, rejectPol))

	rr = f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.ID,
		Msg:       "clean message blocked by on_failed=reject",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	decs, err = f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		PolicyID:  rejectPol.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, decs.Items, 1)
	assert.Equal(t, store.MessagePolicyClassFailed, decs.Items[0].Class)
	assert.Equal(t, messagepolicy.ReasonChainDisabled, decs.Items[0].CELErrorReason)
	assert.Equal(t, store.MessagePolicyActionRejected, decs.Items[0].Action)

	// 2. Flag off: create, convert, reorder/step edit, description edit, and /test on chain input -> 400 experiment_disabled.
	rr = f.ownerReq(t, http.MethodPost, base, CreateMessagePolicyRequest{
		Name:     "blocked-create",
		Mode:     store.MessagePolicyModeEnforce,
		Scope:    store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:    steps,
		OnFailed: store.MessagePolicyOutcomeReject,
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)

	rr = f.ownerReq(t, http.MethodPatch, base+"/"+legacyPol.ID, PatchMessagePolicyRequest{Steps: &steps})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)

	rr = f.ownerReq(t, http.MethodPatch, base+"/"+admitPol.ID, PatchMessagePolicyRequest{Steps: &steps})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)

	rr = f.ownerReq(t, http.MethodPost, base+"/"+admitPol.ID+"/test", TestMessagePolicyRequest{
		Sample: &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "hi"},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)

	rr = f.ownerReq(t, http.MethodPost, base+"/test", TestMessagePolicyRequest{
		Mode:     store.MessagePolicyModeEnforce,
		Steps:    steps,
		OnFailed: store.MessagePolicyOutcomeReject,
		Sample:   &MessagePolicyTestSample{Surface: store.MessagePolicySurfaceAgentToUser, Body: "hi"},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), ErrCodeExperimentDisabled)

	// 3. Flag off: disable-only PATCH and DELETE stay allowed.
	disabled := false
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+rejectPol.ID, PatchMessagePolicyRequest{Enabled: &disabled})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	rr = f.ownerReq(t, http.MethodDelete, base+"/"+rejectPol.ID, nil)
	assert.Equal(t, http.StatusNoContent, rr.Code)

	// 4. Flag ON: disable-only PATCH succeeds even when the stored chain would no longer validate
	// (P1 audit recommendation + EM decision #4).
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicyChains, true)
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
	rr = f.ownerReq(t, http.MethodPatch, base+"/"+invalidStoredChain.ID, PatchMessagePolicyRequest{Description: &desc})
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
	badRule := "true"

	negCases := []struct {
		name     string
		req      PatchMessagePolicyRequest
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
			req:      PatchMessagePolicyRequest{Enabled: &disabled, ViolationRule: &badRule},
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
