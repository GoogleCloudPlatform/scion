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

package messagepolicy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

func TestEvaluateChainTest_UncachedAndPerStep(t *testing.T) {
	celEng, err := NewCELEngine()
	require.NoError(t, err)
	chainEng, err := NewChainCELEngine()
	require.NoError(t, err)

	celDialect, err := ruleengine.NewCELDialect(celEng, chainEng)
	require.NoError(t, err)

	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(celDialect))
	require.NoError(t, eng.AllowConsumerDialects(
		ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
	))

	ev, err := New(eng)
	require.NoError(t, err)

	steps := []ChainStepInput{
		{
			ID:      "only_user",
			Role:    StepRoleGuard,
			Dialect: StepDialectCEL,
			Expr:    `surface == "agent_to_user"`,
		},
		{
			ID:          "no_secret",
			Role:        StepRoleViolation,
			Dialect:     StepDialectCEL,
			Expr:        `message.body.contains("SECRET")`,
			Reason:      "Step secret reject",
			Remediation: "Remove secret",
		},
	}

	// 1. Guard false -> skip_policy, uncached compile leaves chainEng cache empty (L21).
	cls := ev.EvaluateChainTest(
		context.Background(),
		steps,
		"Chain default reason",
		"Chain default remediation",
		Facts{
			Surface: SurfaceAgentToConversation,
			Message: MessageFacts{Body: "contains SECRET"},
		},
		WithBudget(NewSendBudget()),
	)
	assert.Equal(t, ClassPass, cls.Class)
	require.NotNil(t, cls.ChainProvenance)
	assert.Equal(t, ChainSourceAuthored, cls.ChainProvenance.Source)
	assert.Equal(t, 1, cls.ChainProvenance.Through)
	require.NotNil(t, cls.ChainProvenance.Deciding)
	assert.Equal(t, "only_user", cls.ChainProvenance.Deciding.ID)
	assert.Equal(t, StepRoleGuard, cls.ChainProvenance.Deciding.Role)
	assert.Equal(t, ChainVerdictSkipPolicy, cls.ChainProvenance.Verdict)
	assert.Equal(t, HandlingSkipPolicy, cls.ChainProvenance.ConsumerHandling)
	assert.Equal(t, []int{1}, cls.ChainProvenance.Unexecuted)
	assert.Equal(t, 0, chainEng.CacheStats().Entries, "EvaluateChainTest must not populate the runtime LRU cache")

	// 2. Violation true -> reject with step reason and deciding step provenance.
	cls = ev.EvaluateChainTest(
		context.Background(),
		steps,
		"Chain default reason",
		"Chain default remediation",
		Facts{
			Surface: SurfaceAgentToUser,
			Message: MessageFacts{Body: "contains SECRET"},
		},
		WithBudget(NewSendBudget()),
	)
	assert.Equal(t, ClassViolation, cls.Class)
	assert.Equal(t, "Step secret reject", cls.DecidingReason)
	assert.Equal(t, "Remove secret", cls.DecidingRemediation)
	require.NotNil(t, cls.ChainProvenance)
	assert.Equal(t, 2, cls.ChainProvenance.Through)
	require.NotNil(t, cls.ChainProvenance.Deciding)
	assert.Equal(t, "no_secret", cls.ChainProvenance.Deciding.ID)
	assert.Equal(t, StepRoleViolation, cls.ChainProvenance.Deciding.Role)
	assert.Equal(t, ChainVerdictReject, cls.ChainProvenance.Verdict)
	assert.Equal(t, HandlingRejectViolation, cls.ChainProvenance.ConsumerHandling)
	assert.Equal(t, 0, chainEng.CacheStats().Entries)

	// 3. All pass -> allow, no deciding step.
	cls = ev.EvaluateChainTest(
		context.Background(),
		steps,
		"Chain default reason",
		"",
		Facts{
			Surface: SurfaceAgentToUser,
			Message: MessageFacts{Body: "clean message"},
		},
		WithBudget(NewSendBudget()),
	)
	assert.Equal(t, ClassPass, cls.Class)
	require.NotNil(t, cls.ChainProvenance)
	assert.Equal(t, 2, cls.ChainProvenance.Through)
	assert.Nil(t, cls.ChainProvenance.Deciding)
	assert.Equal(t, ChainVerdictAllow, cls.ChainProvenance.Verdict)
	assert.Equal(t, HandlingContinue, cls.ChainProvenance.ConsumerHandling)
	assert.Equal(t, 0, chainEng.CacheStats().Entries)

	// 4. Unsupported judgment step -> failed/chain_unsupported.
	cls = ev.EvaluateChainTest(
		context.Background(),
		[]ChainStepInput{{ID: "j1", Role: StepRoleJudgment, Dialect: StepDialectSystemOne}},
		"",
		"",
		Facts{Surface: SurfaceAgentToUser},
	)
	assert.Equal(t, ClassFailed, cls.Class)
	assert.Equal(t, ReasonChainUnsupported, cls.Reason)
	require.NotNil(t, cls.ChainProvenance)
	assert.Equal(t, 0, cls.ChainProvenance.Through)

	// 5. Cache invalidation across reorder/edit: EvaluateChain populates v2 cache,
	// Invalidate(policyID, rev) clears all steps bound under that policy scope.
	cls = ev.EvaluateChain(
		context.Background(),
		"pol-cache-test",
		1,
		steps,
		"Chain default reason",
		"",
		Facts{Surface: SurfaceAgentToUser, Message: MessageFacts{Body: "clean"}},
		WithBudget(NewSendBudget()),
	)
	assert.Equal(t, ClassPass, cls.Class)
	assert.Equal(t, 2, chainEng.CacheStats().Entries, "EvaluateChain should cache both step programs")

	ev.Invalidate("pol-cache-test", 1)
	assert.Equal(t, 0, chainEng.CacheStats().Entries, "Invalidate must evict all chain step programs for the policy")

	// Reorder at revision 2 compiles and evaluates in the new order.
	reordered := []ChainStepInput{steps[1], steps[0]}
	cls = ev.EvaluateChain(
		context.Background(),
		"pol-cache-test",
		2,
		reordered,
		"Chain default reason",
		"",
		Facts{Surface: SurfaceAgentToConversation, Message: MessageFacts{Body: "contains SECRET"}},
		WithBudget(NewSendBudget()),
	)
	assert.Equal(t, ClassViolation, cls.Class, "violation first must reject even on agent_to_conversation")
	require.NotNil(t, cls.ChainProvenance)
	assert.Equal(t, 1, cls.ChainProvenance.Through)
	require.NotNil(t, cls.ChainProvenance.Deciding)
	assert.Equal(t, "no_secret", cls.ChainProvenance.Deciding.ID)
	assert.Equal(t, 2, chainEng.CacheStats().Entries)
}

func TestChainAuthoring_Validation_P3Matrix(t *testing.T) {
	celEng, err := NewCELEngine()
	require.NoError(t, err)
	chainEng, err := NewChainCELEngine()
	require.NoError(t, err)
	celDialect, err := ruleengine.NewCELDialect(celEng, chainEng)
	require.NoError(t, err)
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(celDialect))
	require.NoError(t, eng.AllowConsumerDialects(ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	ev, err := New(eng)
	require.NoError(t, err)
	validSteps := []ChainStepSpec{
		{ID: "g1", Role: StepRoleGuard, Dialect: StepDialectCEL, Expr: `surface == "agent_to_user"`},
		{ID: "v1", Role: StepRoleViolation, Dialect: StepDialectCEL, Expr: `message.body.contains("BAD")`},
	}

	cases := []struct {
		name     string
		spec     AuthoringSpec
		wantCode string
	}{
		{
			name: "valid enforce chain on covered surfaces",
			spec: AuthoringSpec{
				Name:     "p3-valid",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser, SurfaceAgentToConversation}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
		},
		{
			name: "shadow mode accepted in W",
			spec: AuthoringSpec{
				Name:     "p3-shadow",
				Mode:     ModeShadow,
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
		},
		{
			name: "omitted mode defaults to shadow and is accepted in W",
			spec: AuthoringSpec{
				Name:     "p3-default-mode",
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
		},
		{
			name: "agent_dm surface accepted in W",
			spec: AuthoringSpec{
				Name:     "p3-dm",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceAgentDM}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
		},
		{
			name: "mention_delivery surface accepted in W",
			spec: AuthoringSpec{
				Name:     "p3-mention",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceMentionDelivery}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
		},
		{
			name: "uncovered surface group_post rejected",
			spec: AuthoringSpec{
				Name:     "p3-group-post",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceGroupPost}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: OutcomeReject,
			},
			wantCode: ErrCodeSurfaceNotCovered,
		},
		{
			name: "judgment step rejected",
			spec: AuthoringSpec{
				Name:     "p3-judgment",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps: true,
				Steps: []ChainStepSpec{
					{ID: "j1", Role: StepRoleJudgment, Dialect: StepDialectSystemOne, SystemOne: json.RawMessage(`{}`)},
					{ID: "v1", Role: StepRoleViolation, Dialect: StepDialectCEL, Expr: `true`},
				},
				OnFailed: OutcomeReject,
			},
			wantCode: ErrCodeUnsupportedDialect,
		},
		{
			name: "steps combined with violation_rule rejected",
			spec: AuthoringSpec{
				Name:          "p3-mixed-v",
				Mode:          ModeEnforce,
				Scope:         Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps:      true,
				Steps:         validSteps,
				ViolationRule: `true`,
				OnFailed:      OutcomeReject,
			},
			wantCode: ErrCodeValidation,
		},
		{
			name: "steps combined with system_one_rule rejected",
			spec: AuthoringSpec{
				Name:          "p3-mixed-s1",
				Mode:          ModeEnforce,
				Scope:         Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps:      true,
				Steps:         validSteps,
				SystemOneRule: `{"version":1}`,
				OnFailed:      OutcomeReject,
			},
			wantCode: ErrCodeValidation,
		},
		{
			name: "reserved legacy name rejected",
			spec: AuthoringSpec{
				Name:     "p3-reserved",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps: true,
				Steps: []ChainStepSpec{
					{ID: "v1", Role: StepRoleViolation, Dialect: StepDialectCEL, Expr: `judgment_flags["x"] == true`},
				},
				OnFailed: OutcomeReject,
			},
			wantCode: ErrCodeReservedName,
		},
		{
			name: "forward reference rejected",
			spec: AuthoringSpec{
				Name:     "p3-forward",
				Mode:     ModeEnforce,
				Scope:    Scope{Surfaces: []string{SurfaceAgentToUser}},
				HasSteps: true,
				Steps: []ChainStepSpec{
					{ID: "v1", Role: StepRoleViolation, Dialect: StepDialectCEL, Expr: `chain.later.flags["x"] == true`},
				},
				OnFailed: OutcomeReject,
			},
			wantCode: ErrCodeForwardReference,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(context.Background(), tc.spec)
			if tc.wantCode == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var ve *ValidationError
			require.True(t, errors.As(err, &ve), "expected *ValidationError, got %T: %v", err, err)
			assert.Equal(t, tc.wantCode, ve.Code)
		})
	}
}
