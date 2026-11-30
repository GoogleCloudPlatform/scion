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
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
)

func TestChainAuthoringScope_ValuesAndJSON(t *testing.T) {
	t.Run("experiment_enabled_post_W_values", func(t *testing.T) {
		got := messagepolicy.ChainAuthoringScope(true)
		assert.Equal(t, messagepolicy.ChainAuthoringScopeInfo{
			Enabled:      true,
			ChainVersion: 1,
			Surfaces: []string{
				messagepolicy.SurfaceAgentToUser,
				messagepolicy.SurfaceAgentToConversation,
				messagepolicy.SurfaceAgentDM,
				messagepolicy.SurfaceMentionDelivery,
			},
			Modes: []string{
				messagepolicy.ModeEnforce,
				messagepolicy.ModeShadow,
			},
			StepKinds: []messagepolicy.ChainAuthoringStepKind{
				{Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL},
				{Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL},
			},
			MaxSteps: 8,
		}, got)

		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"enabled": true,
			"chain_version": 1,
			"surfaces": ["agent_to_user", "agent_to_conversation", "agent_dm", "mention_delivery"],
			"modes": ["enforce", "shadow"],
			"step_kinds": [
				{"role": "guard", "dialect": "cel"},
				{"role": "violation", "dialect": "cel"}
			],
			"max_steps": 8
		}`, string(raw))

		// Verify fresh slices are returned each call.
		got.Surfaces[0] = "mutated"
		got.Modes[0] = "mutated"
		got.StepKinds[0].Role = "mutated"
		fresh := messagepolicy.ChainAuthoringScope(true)
		assert.Equal(t, messagepolicy.SurfaceAgentToUser, fresh.Surfaces[0])
		assert.Equal(t, messagepolicy.ModeEnforce, fresh.Modes[0])
		assert.Equal(t, messagepolicy.StepRoleGuard, fresh.StepKinds[0].Role)
	})

	t.Run("experiment_disabled_empty_non_null_arrays", func(t *testing.T) {
		got := messagepolicy.ChainAuthoringScope(false)
		assert.False(t, got.Enabled)
		assert.Equal(t, 1, got.ChainVersion)
		assert.NotNil(t, got.Surfaces)
		assert.Empty(t, got.Surfaces)
		assert.NotNil(t, got.Modes)
		assert.Empty(t, got.Modes)
		assert.NotNil(t, got.StepKinds)
		assert.Empty(t, got.StepKinds)
		assert.Equal(t, 0, got.MaxSteps)

		raw, err := json.Marshal(got)
		require.NoError(t, err)
		// Exact JSON bytes: integer typing preserved and empty arrays (never null).
		assert.Equal(t,
			`{"enabled":false,"chain_version":1,"surfaces":[],"modes":[],"step_kinds":[],"max_steps":0}`,
			string(raw),
		)
	})

	t.Run("IsP1ChainSurface_matches_scope", func(t *testing.T) {
		scope := messagepolicy.ChainAuthoringScope(true)
		allSurfaces := []string{
			messagepolicy.SurfaceAgentToUser,
			messagepolicy.SurfaceAgentToConversation,
			messagepolicy.SurfaceAgentDM,
			messagepolicy.SurfaceMentionDelivery,
			messagepolicy.SurfaceGroupPost,
			messagepolicy.SurfaceGroupSet,
			messagepolicy.SurfaceMentionFanout,
			"broadcast",
			"unknown_surface",
		}
		for _, s := range allSurfaces {
			assert.Equal(t, slices.Contains(scope.Surfaces, s), messagepolicy.IsP1ChainSurface(s), "surface=%s", s)
		}
	})
}

// TestChainAuthoringScope_ParityTable verifies that for every (surface, mode,
// step role+dialect) combination on an otherwise valid chain policy,
// ValidateAuthoring accepts if and only if ChainAuthoringScope(true) lists the
// combination, and rejects combinations outside the lists with today's error
// codes (surface_not_covered, not_yet_supported, role_dialect_mismatch, or
// validation_error).
func TestChainAuthoringScope_ParityTable(t *testing.T) {
	ctx := context.Background()
	ev := newTestChainEvaluator(t)
	scope := messagepolicy.ChainAuthoringScope(true)

	surfaces := []string{
		messagepolicy.SurfaceAgentToUser,
		messagepolicy.SurfaceAgentToConversation,
		messagepolicy.SurfaceAgentDM,
		messagepolicy.SurfaceMentionDelivery,
		messagepolicy.SurfaceGroupPost,
		messagepolicy.SurfaceGroupSet,
		messagepolicy.SurfaceMentionFanout,
		"broadcast",
		"unknown_surface",
	}

	modes := []string{
		messagepolicy.ModeEnforce,
		messagepolicy.ModeShadow,
		"",
		"bogus_mode",
	}

	stepKinds := []messagepolicy.ChainAuthoringStepKind{
		{Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectCEL},
		{Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectCEL},
		{Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne},
		{Role: messagepolicy.StepRoleGuard, Dialect: messagepolicy.StepDialectSystemOne},
		{Role: messagepolicy.StepRoleViolation, Dialect: messagepolicy.StepDialectSystemOne},
		{Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectCEL},
		{Role: "unknown_role", Dialect: messagepolicy.StepDialectCEL},
		{Role: messagepolicy.StepRoleGuard, Dialect: "unknown_dialect"},
	}

	expectedRejectCode := func(surface, mode string, sk messagepolicy.ChainAuthoringStepKind) string {
		// 1. Unknown mode fails validation before surface/chain checks.
		normMode := mode
		if normMode == "" {
			normMode = messagepolicy.ModeShadow
		}
		if normMode != messagepolicy.ModeShadow && normMode != messagepolicy.ModeEnforce {
			return messagepolicy.ErrCodeValidation
		}
		// 2. Uncovered/unknown surface fails before chain checks.
		if !messagepolicy.IsCoveredSurface(surface) {
			return messagepolicy.ErrCodeSurfaceNotCovered
		}
		// 3. Chain mode scope check.
		if !slices.Contains(scope.Modes, normMode) {
			return messagepolicy.ErrCodeNotYetSupported
		}
		// 4. Chain surface scope check.
		if !slices.Contains(scope.Surfaces, surface) {
			return messagepolicy.ErrCodeNotYetSupported
		}
		// 5. Step role/dialect enum checks.
		if sk.Role != messagepolicy.StepRoleGuard &&
			sk.Role != messagepolicy.StepRoleViolation &&
			sk.Role != messagepolicy.StepRoleJudgment {
			return messagepolicy.ErrCodeValidation
		}
		if sk.Dialect != messagepolicy.StepDialectCEL &&
			sk.Dialect != messagepolicy.StepDialectSystemOne {
			return messagepolicy.ErrCodeValidation
		}
		// 6. Role/dialect canonical pairing check.
		expectedDialect := messagepolicy.StepDialectCEL
		if sk.Role == messagepolicy.StepRoleJudgment {
			expectedDialect = messagepolicy.StepDialectSystemOne
		}
		if sk.Dialect != expectedDialect {
			return messagepolicy.ErrCodeRoleDialectMismatch
		}
		// 7. Valid pair outside phase-supported StepKinds.
		return messagepolicy.ErrCodeNotYetSupported
	}

	for _, surface := range surfaces {
		for _, mode := range modes {
			for _, sk := range stepKinds {
				name := fmt.Sprintf("surface=%s/mode=%q/role=%s/dialect=%s", surface, mode, sk.Role, sk.Dialect)
				t.Run(name, func(t *testing.T) {
					step := messagepolicy.ChainStepSpec{
						ID:      "probe",
						Role:    sk.Role,
						Dialect: sk.Dialect,
					}
					switch sk.Dialect {
					case messagepolicy.StepDialectCEL:
						step.Expr = "true"
					case messagepolicy.StepDialectSystemOne:
						step.SystemOne = json.RawMessage(`{"version":1}`)
					}
					steps := []messagepolicy.ChainStepSpec{step}
					if sk.Role != messagepolicy.StepRoleViolation {
						// Ensure the chain has a verdict-capable step so non-violation
						// roles (e.g. guard) are tested on their own admissibility.
						steps = append(steps, messagepolicy.ChainStepSpec{
							ID:      "verdict",
							Role:    messagepolicy.StepRoleViolation,
							Dialect: messagepolicy.StepDialectCEL,
							Expr:    "false",
						})
					}

					spec := messagepolicy.AuthoringSpec{
						Name: "parity-chain",
						Mode: mode,
						Scope: messagepolicy.Scope{
							Surfaces: []string{surface},
						},
						HasSteps: true,
						Steps:    steps,
						OnFailed: messagepolicy.OutcomeReject,
					}

					normMode := mode
					if normMode == "" {
						normMode = messagepolicy.ModeShadow
					}
					wantAdmitted := slices.Contains(scope.Surfaces, surface) &&
						slices.Contains(scope.Modes, normMode) &&
						slices.Contains(scope.StepKinds, sk)

					_, err := ev.ValidateAuthoring(ctx, spec)
					if wantAdmitted {
						require.NoError(t, err, "expected combination in ChainAuthoringScope to be admitted")
						return
					}
					require.Error(t, err, "expected combination outside ChainAuthoringScope to be rejected")
					var ve *messagepolicy.ValidationError
					require.True(t, errors.As(err, &ve), "expected *ValidationError, got %T: %v", err, err)
					assert.Equal(t, expectedRejectCode(surface, mode, sk), ve.Code)
				})
			}
		}
	}

	t.Run("max_steps_boundary_matches_scope", func(t *testing.T) {
		buildSteps := func(n int) []messagepolicy.ChainStepSpec {
			out := make([]messagepolicy.ChainStepSpec, n)
			for i := range out {
				out[i] = messagepolicy.ChainStepSpec{
					ID:      fmt.Sprintf("step_%d", i),
					Role:    messagepolicy.StepRoleViolation,
					Dialect: messagepolicy.StepDialectCEL,
					Expr:    "false",
				}
			}
			return out
		}

		atCap := validChainAuthoringSpec()
		atCap.Steps = buildSteps(scope.MaxSteps)
		_, err := ev.ValidateAuthoring(ctx, atCap)
		require.NoError(t, err)

		overCap := validChainAuthoringSpec()
		overCap.Steps = buildSteps(scope.MaxSteps + 1)
		_, err = ev.ValidateAuthoring(ctx, overCap)
		require.Error(t, err)
		var ve *messagepolicy.ValidationError
		require.True(t, errors.As(err, &ve))
		assert.Equal(t, messagepolicy.ErrCodeValidation, ve.Code)
		assert.Equal(t, "steps", ve.Field)
	})
}
