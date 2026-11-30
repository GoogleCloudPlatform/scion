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

package messagepolicy_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
)

// TestChainAuthoringW_WidenedSurfaceAndModeMatrix verifies the W ruling
// (SP1 §4): all four covered surfaces (Coverage().EnforcedSurfaces) are
// admitted in both enforce and shadow modes (and empty mode defaults to
// shadow), uncovered surfaces return ErrCodeSurfaceNotCovered, judgment steps
// return ErrCodeUnsupportedDialect when System One is off, and recipient
// selector rules match legacy.
func TestChainAuthoringW_WidenedSurfaceAndModeMatrix(t *testing.T) {
	ev := newTestChainEvaluator(t)
	ctx := context.Background()

	validSteps := []messagepolicy.ChainStepSpec{
		{
			ID:      "g1",
			Role:    messagepolicy.StepRoleGuard,
			Dialect: messagepolicy.StepDialectCEL,
			Expr:    `message.body.size() > 0`,
		},
		{
			ID:      "v1",
			Role:    messagepolicy.StepRoleViolation,
			Dialect: messagepolicy.StepDialectCEL,
			Expr:    `message.body.contains("SECRET")`,
		},
	}

	// 1. All 4 covered surfaces x {enforce, shadow, "" (defaults to shadow)} accepted.
	for _, surface := range messagepolicy.Coverage().EnforcedSurfaces {
		for _, tc := range []struct {
			mode     string
			wantMode string
		}{
			{mode: messagepolicy.ModeEnforce, wantMode: messagepolicy.ModeEnforce},
			{mode: messagepolicy.ModeShadow, wantMode: messagepolicy.ModeShadow},
			{mode: "", wantMode: messagepolicy.ModeShadow},
		} {
			t.Run(surface+"/"+tc.mode, func(t *testing.T) {
				gotMode, err := ev.ValidateAuthoring(ctx, messagepolicy.AuthoringSpec{
					Name:     "w-chain",
					Mode:     tc.mode,
					Scope:    messagepolicy.Scope{Surfaces: []string{surface}},
					HasSteps: true,
					Steps:    validSteps,
					OnFailed: messagepolicy.OutcomeReject,
				})
				require.NoError(t, err)
				assert.Equal(t, tc.wantMode, gotMode)
			})
		}
	}

	// 2. Uncovered surfaces return surface_not_covered (same as legacy).
	for _, uncovered := range []string{
		messagepolicy.SurfaceGroupPost,
		messagepolicy.SurfaceGroupSet,
		messagepolicy.SurfaceMentionFanout,
	} {
		t.Run("uncovered/"+uncovered, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(ctx, messagepolicy.AuthoringSpec{
				Name:     "w-uncovered",
				Mode:     messagepolicy.ModeEnforce,
				Scope:    messagepolicy.Scope{Surfaces: []string{uncovered}},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: messagepolicy.OutcomeReject,
			})
			var vErr *messagepolicy.ValidationError
			require.ErrorAs(t, err, &vErr)
			assert.Equal(t, messagepolicy.ErrCodeSurfaceNotCovered, vErr.Code)
			assert.Equal(t, "scope.surfaces", vErr.Field)
		})
	}

	// 3. Judgment step returns 400 unsupported_dialect on all covered surfaces/modes when System One is off.
	for _, surface := range messagepolicy.Coverage().EnforcedSurfaces {
		t.Run("judgment/"+surface, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(ctx, messagepolicy.AuthoringSpec{
				Name:     "w-judgment",
				Mode:     messagepolicy.ModeShadow,
				Scope:    messagepolicy.Scope{Surfaces: []string{surface}},
				HasSteps: true,
				Steps: []messagepolicy.ChainStepSpec{
					{
						ID:        "j1",
						Role:      messagepolicy.StepRoleJudgment,
						Dialect:   messagepolicy.StepDialectSystemOne,
						SystemOne: json.RawMessage(`{"version":1}`),
					},
					validSteps[1],
				},
				OnFailed: messagepolicy.OutcomeReject,
			})
			var vErr *messagepolicy.ValidationError
			require.ErrorAs(t, err, &vErr)
			assert.Equal(t, messagepolicy.ErrCodeUnsupportedDialect, vErr.Code)
			assert.Equal(t, "steps[0].dialect", vErr.Field)
		})
	}

	// 4. Recipient agent_ids selector rules match legacy: allowed on agent_dm and
	// mention_delivery, rejected on non-agent surfaces.
	for _, surface := range []string{messagepolicy.SurfaceAgentDM, messagepolicy.SurfaceMentionDelivery} {
		t.Run("recipient_agent_ids_allowed/"+surface, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(ctx, messagepolicy.AuthoringSpec{
				Name: "w-agent-recip",
				Mode: messagepolicy.ModeEnforce,
				Scope: messagepolicy.Scope{
					Surfaces:  []string{surface},
					Recipient: messagepolicy.RecipientSelector{AgentIDs: []string{"agent-1"}},
				},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: messagepolicy.OutcomeReject,
			})
			require.NoError(t, err)
		})
	}
	for _, surface := range []string{messagepolicy.SurfaceAgentToUser, messagepolicy.SurfaceAgentToConversation} {
		t.Run("recipient_agent_ids_rejected/"+surface, func(t *testing.T) {
			_, err := ev.ValidateAuthoring(ctx, messagepolicy.AuthoringSpec{
				Name: "w-non-agent-recip",
				Mode: messagepolicy.ModeEnforce,
				Scope: messagepolicy.Scope{
					Surfaces:  []string{surface},
					Recipient: messagepolicy.RecipientSelector{AgentIDs: []string{"agent-1"}},
				},
				HasSteps: true,
				Steps:    validSteps,
				OnFailed: messagepolicy.OutcomeReject,
			})
			var vErr *messagepolicy.ValidationError
			require.ErrorAs(t, err, &vErr)
			assert.Equal(t, messagepolicy.ErrCodeValidation, vErr.Code)
			assert.Equal(t, "scope.recipient.agent_ids", vErr.Field)
		})
	}
}
