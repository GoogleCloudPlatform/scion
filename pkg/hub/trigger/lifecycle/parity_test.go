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

package lifecycle_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/lifecycle"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// TestSourceKindConstantParity verifies G6 (ptone/scion#11882): the leaf
// constant triggerrule.SourceKindAgentLifecycle must stay identical to
// lifecycle.SourceKind.
func TestSourceKindConstantParity(t *testing.T) {
	assert.Equal(t, lifecycle.SourceKind, triggerrule.SourceKindAgentLifecycle)
}

// TestLifecycleAttributeKeys_ParityWithRulefactsSchema verifies that every
// attribute key emitted by lifecycle.BuildEvent maps 1:1 to a declared
// ScopeTriggerAgent field in rulefacts.Schema (and vice versa).
func TestLifecycleAttributeKeys_ParityWithRulefactsSchema(t *testing.T) {
	ev, emit, err := lifecycle.BuildEvent(lifecycle.BuildInput{
		EventID:   "ev-parity-1",
		AgentID:   "ag-parity-1",
		CreatedAt: time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC),
		TriggerExt: []byte(`{
			"v": 1,
			"stage": "errored",
			"project_id": "proj-1",
			"transition": "stopped",
			"stop_kind": "error",
			"activity": "stalled",
			"previous_activity": "thinking",
			"delete_mode": "soft",
			"error_code": "E_LAUNCH",
			"cause": {
				"trigger_id": "trig-1",
				"fire_id": "fire-1",
				"depth": 2
			}
		}`),
		Agent: &lifecycle.AgentProjection{
			Slug:          "worker-1",
			Template:      "dev-go",
			ParentAgentID: "ag-parent",
		},
	})
	require.NoError(t, err)
	require.True(t, emit)

	mapped := make(map[string]string)
	for _, m := range rulefacts.TriggerAgentAttributeMapping {
		mapped[m.AttrKey] = "agent." + m.FieldName
	}
	for _, m := range rulefacts.TriggerCauseStringAttributeMapping {
		mapped[m.AttrKey] = "cause." + m.FieldName
	}
	mapped["cause_depth"] = "cause.depth"

	// Every emitted attribute key must be mapped and declared in ScopeTriggerAgent.
	for attrKey := range ev.Attributes {
		schemaPath, ok := mapped[attrKey]
		require.Truef(t, ok, "emitted lifecycle attribute %q is missing from rulefacts TriggerAgent mapping", attrKey)
		f, found := rulefacts.Schema.Lookup(schemaPath)
		require.Truef(t, found, "mapped schema path %q missing from rulefacts.Schema", schemaPath)
		assert.Truef(t, f.Visible.Has(rulefacts.ScopeTriggerAgent), "schema path %q must be visible in ScopeTriggerAgent", schemaPath)
	}
	// Every mapped key must have been emitted in the full fixture above.
	for attrKey := range mapped {
		_, emitted := ev.Attributes[attrKey]
		assert.Truef(t, emitted, "mapped attribute %q was not emitted by BuildEvent", attrKey)
	}
}

// TestAgentEnv_ShippedLifecyclePresetsCompile verifies Stop-1 item 7 / P5:
// every shipped agent_lifecycle preset compiles cleanly under the trigger_agent
// CEL scope with zero advisory lint warnings, both with default (empty) fields
// and with populated agent_slug + label filters.
func TestAgentEnv_ShippedLifecyclePresetsCompile(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	ctx := context.Background()

	presets := lifecycle.Presets()
	require.NotEmpty(t, presets)

	fieldSets := []map[string]any{
		nil,
		{"agent_slug": "worker-1", "label": "team=triggers"},
	}
	for _, p := range presets {
		for _, fields := range fieldSets {
			compiled, err := lifecycle.CompilePreset(lifecycle.CompilePresetRequest{
				Preset: p.ID,
				Fields: fields,
			})
			require.NoError(t, err, "preset %s fields=%v", p.ID, fields)
			for i, r := range compiled.Match.Rules {
				rule := triggerrule.Rule{Dialect: r.Dialect, Expr: r.Expr}
				require.NoError(t, rules.CompileMatch(ctx, rule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle)),
					"preset %s rule[%d] failed trigger_agent compile: %s", p.ID, i, r.Expr)
				warns, lErr := rules.LintMatch(ctx, rule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
				require.NoError(t, lErr)
				assert.Empty(t, warns, "preset %s rule[%d] produced advisory lint warnings", p.ID, i)
			}
			if compiled.Subject.Expr != "" {
				subjRule := triggerrule.Rule{Dialect: lifecycle.DialectCEL, Expr: compiled.Subject.Expr}
				require.NoError(t, rules.CompileSubject(ctx, subjRule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle)),
					"preset %s subject failed trigger_agent compile: %s", p.ID, compiled.Subject.Expr)
			}
		}
	}
}
