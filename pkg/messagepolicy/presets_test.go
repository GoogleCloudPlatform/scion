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

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
)

func TestPresets_AllValidateAuthoring(t *testing.T) {
	presets := messagepolicy.Presets()
	if len(presets) == 0 {
		t.Fatal("expected at least one built-in preset")
	}

	eval := newTestChainEvaluator(t)

	seenIDs := make(map[string]bool, len(presets))
	for _, p := range presets {
		if p.ID == "" {
			t.Fatal("preset has empty ID")
		}
		if seenIDs[p.ID] {
			t.Fatalf("duplicate preset ID %q", p.ID)
		}
		seenIDs[p.ID] = true

		if p.Title == "" {
			t.Errorf("preset %q has empty Title", p.ID)
		}
		if p.Summary == "" {
			t.Errorf("preset %q has empty Summary", p.ID)
		}

		steps := make([]messagepolicy.ChainStepSpec, len(p.Policy.Steps))
		hasJudgment := false
		for i, st := range p.Policy.Steps {
			steps[i] = st
			if st.Role == messagepolicy.StepRoleJudgment {
				hasJudgment = true
				// Unbound preset must not hard-code a System One instance.
				var env struct {
					Spec struct {
						Binding *struct {
							Instance string `json:"instance"`
						} `json:"binding"`
					} `json:"spec"`
				}
				if err := json.Unmarshal(st.SystemOne, &env); err != nil {
					t.Fatalf("preset %q step %d: invalid system_one JSON: %v", p.ID, i, err)
				}
				if env.Spec.Binding != nil && env.Spec.Binding.Instance != "" {
					t.Errorf("preset %q step %d must not hard-code binding.instance (got %q)", p.ID, i, env.Spec.Binding.Instance)
				}
				bound, err := messagepolicy.BindSystemOneInstance(st.SystemOne, "test-instance")
				if err != nil {
					t.Fatalf("preset %q step %d: BindSystemOneInstance: %v", p.ID, i, err)
				}
				steps[i].SystemOne = bound
			}
		}

		if p.RequiresSystemOne != hasJudgment {
			t.Errorf("preset %q RequiresSystemOne=%v does not match hasJudgment=%v", p.ID, p.RequiresSystemOne, hasJudgment)
		}

		mode, err := eval.ValidateAuthoring(context.Background(), messagepolicy.AuthoringSpec{
			Name: p.Policy.Name,
			Mode: p.Policy.Mode,
			Scope: messagepolicy.Scope{
				Surfaces: p.Policy.Scope.Surfaces,
				Sender: messagepolicy.SenderSelector{
					AgentIDs:  p.Policy.Scope.Sender.AgentIDs,
					AllAgents: p.Policy.Scope.Sender.AllAgents,
				},
			},
			HasSteps:                       true,
			Steps:                          steps,
			OnUncertain:                    p.Policy.OnUncertain,
			OnFailed:                       p.Policy.OnFailed,
			OnFailedReasons:                p.Policy.OnFailedReasons,
			RejectReason:                   p.Policy.RejectReason,
			RejectRemediation:              p.Policy.RejectRemediation,
			SkipSystemOneBindingValidation: true,
		})
		if err != nil {
			t.Errorf("preset %q failed ValidateAuthoring: %v", p.ID, err)
		}
		if mode != p.Policy.Mode {
			t.Errorf("preset %q normalized mode = %q, want %q", p.ID, mode, p.Policy.Mode)
		}
	}
}

func TestPresets_UseDecisionsForChoicesDefaults(t *testing.T) {
	p, ok := messagepolicy.LookupPreset(messagepolicy.PresetIDUseDecisionsForChoices)
	if !ok {
		t.Fatalf("preset %q not found", messagepolicy.PresetIDUseDecisionsForChoices)
	}
	if p.Policy.Mode != messagepolicy.ModeEnforce {
		t.Errorf("mode = %q, want %q", p.Policy.Mode, messagepolicy.ModeEnforce)
	}
	if !p.Policy.Enabled {
		t.Error("expected enabled = true")
	}
	wantSurfaces := []string{
		messagepolicy.SurfaceAgentToConversation,
		messagepolicy.SurfaceAgentToUser,
	}
	if len(p.Policy.Scope.Surfaces) != len(wantSurfaces) ||
		p.Policy.Scope.Surfaces[0] != wantSurfaces[0] ||
		p.Policy.Scope.Surfaces[1] != wantSurfaces[1] {
		t.Errorf("surfaces = %v, want %v", p.Policy.Scope.Surfaces, wantSurfaces)
	}
	if !p.Policy.Scope.Sender.AllAgents {
		t.Error("expected scope.sender.all_agents = true")
	}
	if !p.RequiresSystemOne || p.SystemOneRequirements == nil || !p.SystemOneRequirements.RequiresDistribution {
		t.Errorf("unexpected system_one requirements: requires=%v reqs=%+v", p.RequiresSystemOne, p.SystemOneRequirements)
	}
	if len(p.Policy.Steps) != 2 {
		t.Fatalf("len(steps) = %d, want 2", len(p.Policy.Steps))
	}
	if p.Policy.Steps[0].Role != messagepolicy.StepRoleGuard || p.Policy.Steps[0].Expr != "!message.has_choices" {
		t.Errorf("unexpected guard step: %+v", p.Policy.Steps[0])
	}
	if p.Policy.Steps[1].Role != messagepolicy.StepRoleJudgment || p.Policy.Steps[1].VerdictMapping == nil || p.Policy.Steps[1].VerdictMapping.Threshold != 0.8 {
		t.Errorf("unexpected judgment step: %+v", p.Policy.Steps[1])
	}
}

func TestPresets_ReturnsDeepCopies(t *testing.T) {
	first, ok := messagepolicy.LookupPreset(messagepolicy.PresetIDUseDecisionsForChoices)
	if !ok {
		t.Fatal("preset not found")
	}
	first.Policy.Scope.Surfaces[0] = "mutated"
	first.Policy.Steps[0].Expr = "mutated"
	first.Policy.Steps[1].VerdictMapping.Threshold = 0.1
	first.SystemOneRequirements.Primitives[0] = "mutated"

	second, ok := messagepolicy.LookupPreset(messagepolicy.PresetIDUseDecisionsForChoices)
	if !ok {
		t.Fatal("preset not found on second lookup")
	}
	if second.Policy.Scope.Surfaces[0] == "mutated" {
		t.Error("Surfaces slice was mutated across LookupPreset calls")
	}
	if second.Policy.Steps[0].Expr == "mutated" {
		t.Error("Steps slice was mutated across LookupPreset calls")
	}
	if second.Policy.Steps[1].VerdictMapping.Threshold == 0.1 {
		t.Error("VerdictMapping was mutated across LookupPreset calls")
	}
	if second.SystemOneRequirements.Primitives[0] == "mutated" {
		t.Error("SystemOneRequirements.Primitives was mutated across LookupPreset calls")
	}
}

func TestBindSystemOneInstance(t *testing.T) {
	p, ok := messagepolicy.LookupPreset(messagepolicy.PresetIDUseDecisionsForChoices)
	if !ok {
		t.Fatal("preset not found")
	}
	bound, err := messagepolicy.BindSystemOneInstance(p.Policy.Steps[1].SystemOne, "gemini-prod")
	if err != nil {
		t.Fatalf("BindSystemOneInstance: %v", err)
	}
	var env struct {
		Spec struct {
			Binding struct {
				Instance string `json:"instance"`
			} `json:"binding"`
			Version   int               `json:"version"`
			Questions []json.RawMessage `json:"questions"`
		} `json:"spec"`
		Inputs []string `json:"inputs"`
	}
	if err := json.Unmarshal(bound, &env); err != nil {
		t.Fatalf("Unmarshal bound: %v", err)
	}
	if env.Spec.Binding.Instance != "gemini-prod" {
		t.Errorf("binding.instance = %q, want %q", env.Spec.Binding.Instance, "gemini-prod")
	}
	if env.Spec.Version != 1 || len(env.Spec.Questions) != 1 || len(env.Inputs) != 1 {
		t.Errorf("bound envelope lost fields: %+v", env)
	}
	if _, err := messagepolicy.BindSystemOneInstance(p.Policy.Steps[1].SystemOne, "   "); err == nil {
		t.Error("expected error for blank instance name")
	}
}
