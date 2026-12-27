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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PresetIDUseDecisionsForChoices is the canonical identifier for the built-in
// preset that enforces using a decisions card when an agent asks the reader to
// pick between enumerated options.
const PresetIDUseDecisionsForChoices = "use-decisions-for-choices"

// PresetSystemOneRequirements describes the System One provider capabilities
// required by a preset's judgment steps so clients can filter eligible project
// instances.
type PresetSystemOneRequirements struct {
	Primitives           []string `json:"primitives,omitempty"`
	RequiresDistribution bool     `json:"requires_distribution,omitempty"`
}

// Clone returns a deep copy of r.
func (r *PresetSystemOneRequirements) Clone() *PresetSystemOneRequirements {
	if r == nil {
		return nil
	}
	return &PresetSystemOneRequirements{
		Primitives:           slices.Clone(r.Primitives),
		RequiresDistribution: r.RequiresDistribution,
	}
}

// PresetSenderSelector is the JSON-tagged sender scope for a preset policy.
type PresetSenderSelector struct {
	AgentIDs  []string `json:"agent_ids,omitempty"`
	AllAgents bool     `json:"all_agents,omitempty"`
}

// PresetScope is the JSON-tagged scope for a preset policy.
type PresetScope struct {
	Surfaces []string             `json:"surfaces"`
	Sender   PresetSenderSelector `json:"sender"`
}

// PresetSpec is the CreateMessagePolicyRequest-compatible policy template
// carried by a built-in preset. Judgment steps leave spec.binding.instance
// unset until a client binds an eligible project System One instance.
type PresetSpec struct {
	Name              string            `json:"name"`
	Description       string            `json:"description,omitempty"`
	Mode              string            `json:"mode"`
	Enabled           bool              `json:"enabled"`
	Scope             PresetScope       `json:"scope"`
	OnUncertain       string            `json:"on_uncertain,omitempty"`
	OnFailed          string            `json:"on_failed"`
	OnFailedReasons   map[string]string `json:"on_failed_reasons,omitempty"`
	RejectReason      string            `json:"reject_reason,omitempty"`
	RejectRemediation string            `json:"reject_remediation,omitempty"`
	Steps             []ChainStepSpec   `json:"steps"`
}

// Clone returns a deep copy of s.
func (s PresetSpec) Clone() PresetSpec {
	cp := s
	cp.Scope.Surfaces = slices.Clone(s.Scope.Surfaces)
	cp.Scope.Sender.AgentIDs = slices.Clone(s.Scope.Sender.AgentIDs)
	cp.OnFailedReasons = maps.Clone(s.OnFailedReasons)
	if len(s.Steps) > 0 {
		cp.Steps = make([]ChainStepSpec, len(s.Steps))
		for i, st := range s.Steps {
			stCp := st
			if st.SystemOne != nil {
				stCp.SystemOne = slices.Clone(st.SystemOne)
			}
			stCp.VerdictMapping = st.VerdictMapping.Clone()
			cp.Steps[i] = stCp
		}
	}
	return cp
}

// Preset describes one built-in message policy preset in the canonical catalog.
type Preset struct {
	ID                    string                       `json:"id"`
	Title                 string                       `json:"title"`
	Summary               string                       `json:"summary"`
	RequiresSystemOne     bool                         `json:"requires_system_one"`
	SystemOneRequirements *PresetSystemOneRequirements `json:"system_one_requirements,omitempty"`
	Policy                PresetSpec                   `json:"policy"`
}

// Clone returns a deep copy of p.
func (p Preset) Clone() Preset {
	return Preset{
		ID:                    p.ID,
		Title:                 p.Title,
		Summary:               p.Summary,
		RequiresSystemOne:     p.RequiresSystemOne,
		SystemOneRequirements: p.SystemOneRequirements.Clone(),
		Policy:                p.Policy.Clone(),
	}
}

// BindSystemOneInstance returns a copy of raw (a System One Envelope JSON
// document) with spec.binding.instance set to instance.
func BindSystemOneInstance(raw json.RawMessage, instance string) (json.RawMessage, error) {
	trimmedInstance := strings.TrimSpace(instance)
	if trimmedInstance == "" {
		return nil, fmt.Errorf("system_one instance name must not be empty")
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("invalid system_one envelope JSON: %w", err)
	}
	if env == nil {
		return nil, fmt.Errorf("system_one envelope must be a JSON object")
	}
	specObj, ok := env["spec"].(map[string]any)
	if !ok || specObj == nil {
		return nil, fmt.Errorf("system_one envelope missing spec object")
	}
	bindingObj, ok := specObj["binding"].(map[string]any)
	if !ok || bindingObj == nil {
		bindingObj = make(map[string]any)
		specObj["binding"] = bindingObj
	}
	bindingObj["instance"] = trimmedInstance
	out, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal bound system_one envelope: %w", err)
	}
	return json.RawMessage(out), nil
}

func boolPtr(v bool) *bool { return &v }

var builtinPresets = []Preset{
	{
		ID:                PresetIDUseDecisionsForChoices,
		Title:             "Use decisions for choices",
		Summary:           "Require a decisions card when an agent asks the reader to pick between enumerated options.",
		RequiresSystemOne: true,
		SystemOneRequirements: &PresetSystemOneRequirements{
			Primitives:           []string{"binary"},
			RequiresDistribution: true,
		},
		Policy: PresetSpec{
			Name:        PresetIDUseDecisionsForChoices,
			Description: "Agent messages to conversations or users that ask the reader to pick between enumerated options must use a decisions card (--decisions). Guard (a precondition: false skips the policy) runs the check only on messages sent without --decisions; System One judges those.",
			Mode:        ModeEnforce,
			Enabled:     true,
			Scope: PresetScope{
				Surfaces: []string{
					SurfaceAgentToConversation,
					SurfaceAgentToUser,
				},
				Sender: PresetSenderSelector{
					AllAgents: true,
				},
			},
			OnUncertain:       OutcomeAdmit,
			OnFailed:          OutcomeAdmit,
			RejectReason:      "Questions with choices must use a decisions card.",
			RejectRemediation: "Resend with scion message --decisions-file so the reader gets one-click options (scion-messaging skill, references/decisions.md).",
			Steps: []ChainStepSpec{
				{
					ID:      "no_decisions_card",
					Role:    StepRoleGuard,
					Dialect: StepDialectCEL,
					Expr:    "!message.has_choices",
				},
				{
					ID:          "asks_choice",
					Role:        StepRoleJudgment,
					Dialect:     StepDialectSystemOne,
					SystemOne:   json.RawMessage(`{"spec":{"version":1,"questions":[{"id":"asks_choice","type":"binary","criteria":{"true":"The message presents two or more distinct, named or numbered alternatives and asks the reader to choose one, approve one, or say which they prefer.","false":"The message is a status report, a statement, a single yes/no confirmation without alternatives, an open-ended question with no listed options, a rhetorical or already-answered question, or it only describes options that the sender has already decided between."},"instructions":"Is the sender asking the reader to pick between two or more specific, enumerated options (a multiple-choice decision such as 'A or B?', 'option 1/2/3', 'should I do X or Y?') and wait for their answer?"}]},"inputs":["message.body"]}`),
					Reason:      "This message asks the reader to choose between options but was sent as plain text.",
					Remediation: "Resend it as a decisions card: put the options in a decisions JSON file and use scion message --decisions-file (see the scion-messaging skill, references/decisions.md). Keep any context in the message body.",
					VerdictMapping: &VerdictMappingInput{
						Question:    "asks_choice",
						AnswerMatch: &AnswerMatchInput{Bool: boolPtr(true)},
						Metric:      "p_top",
						Op:          ">=",
						Threshold:   0.8,
						Verdict:     ChainVerdictReject,
					},
					HasVerdictMapping: true,
				},
			},
		},
	},
}

// Presets returns deep copies of all built-in message policy presets in
// deterministic catalog order.
func Presets() []Preset {
	out := make([]Preset, len(builtinPresets))
	for i, p := range builtinPresets {
		out[i] = p.Clone()
	}
	return out
}

// LookupPreset returns a deep copy of the built-in preset with the given ID.
func LookupPreset(id string) (Preset, bool) {
	trimmed := strings.TrimSpace(id)
	for _, p := range builtinPresets {
		if p.ID == trimmed {
			return p.Clone(), true
		}
	}
	return Preset{}, false
}
