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

package triggerrule_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// TestAgentEnv_IsSupersetOfTriggerV3 verifies G1 (ptone/scion#11882):
// trigger_agent.Event carries every trigger.Event v3 field with identical types
// (including chat-typed message/actor/target/source) plus agent and cause, and
// AgentEnv().Types contains every non-root type from Env().Types verbatim.
func TestAgentEnv_IsSupersetOfTriggerV3(t *testing.T) {
	v3 := triggerrule.Env()
	ag := triggerrule.AgentEnv()

	assert.Equal(t, 4, triggerrule.EnvironmentVersion)
	assert.Equal(t, triggerrule.EnvironmentName, v3.Name)
	assert.Equal(t, 4, v3.Version)
	assert.Equal(t, triggerrule.AgentEnvironmentName, ag.Name)
	assert.Equal(t, 2, ag.Version)

	v3Types := make(map[string]celengine.ObjectTypeDecl, len(v3.Types))
	for _, td := range v3.Types {
		v3Types[td.Name] = td
	}
	agTypes := make(map[string]celengine.ObjectTypeDecl, len(ag.Types))
	for _, td := range ag.Types {
		agTypes[td.Name] = td
	}

	v3Event, ok := v3Types[triggerrule.EventObjectTypeName]
	require.True(t, ok, "v3 missing %s", triggerrule.EventObjectTypeName)
	agEvent, ok := agTypes[triggerrule.AgentEventObjectTypeName]
	require.True(t, ok, "agent env missing %s", triggerrule.AgentEventObjectTypeName)

	// Every field of trigger.Event v3 must exist in trigger_agent.Event with identical type.
	for name, wantType := range v3Event.Fields {
		gotType, exists := agEvent.Fields[name]
		require.Truef(t, exists, "trigger_agent.Event missing v3 field %q", name)
		assert.Truef(t, wantType.Equal(gotType), "trigger_agent.Event.%s type %s != v3 %s", name, gotType, wantType)
	}
	// Plus exactly agent and cause.
	assert.Len(t, agEvent.Fields, len(v3Event.Fields)+2)
	assert.True(t, celengine.Object("trigger_agent.Agent").Equal(agEvent.Fields["agent"]))
	assert.True(t, celengine.Object("trigger_agent.Cause").Equal(agEvent.Fields["cause"]))

	// Every non-root type from v3 must be present verbatim in AgentEnv().Types.
	for name, wantDecl := range v3Types {
		if name == triggerrule.EventObjectTypeName {
			continue
		}
		gotDecl, exists := agTypes[name]
		require.Truef(t, exists, "AgentEnv().Types missing v3 type %q", name)
		assert.Equal(t, wantDecl.Fields, gotDecl.Fields, "AgentEnv().Types[%q] drifted from v3", name)
	}
}

func TestEnvironmentNameForSourceKind_AgentLifecycle(t *testing.T) {
	assert.Equal(t, triggerrule.AgentEnvironmentName, triggerrule.EnvironmentNameForSourceKind(triggerrule.SourceKindAgentLifecycle))
	assert.Equal(t, triggerrule.AgentEnvironmentName, triggerrule.EnvironmentNameForSourceKind(" agent_lifecycle "))
	assert.Equal(t, triggerrule.ChatEnvironmentName, triggerrule.EnvironmentNameForSourceKind(triggerrule.SourceKindChat))
	assert.Equal(t, triggerrule.EnvironmentName, triggerrule.EnvironmentNameForSourceKind("webhook"))
}

func TestAgentEnv_NonLifecycleCompileErrorWording(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	ctx := context.Background()

	// G4: non-lifecycle sources must fail compile on event.agent.* and event.cause.*
	// with "<path> is only available on agent_lifecycle triggers (trigger_agent)"
	// and never name trigger_chat.
	nonLifecycleSources := []string{"webhook", "github", "chat", ""}
	exprs := []struct {
		expr     string
		wantPath string
	}{
		{expr: `event.agent.stage == "stopped"`, wantPath: "event.agent"},
		{expr: `event.cause.depth < 2`, wantPath: "event.cause"},
	}

	for _, src := range nonLifecycleSources {
		for _, tc := range exprs {
			var opts []triggerrule.CompileOption
			if src != "" {
				opts = append(opts, triggerrule.WithCompileSourceKind(src))
			}
			err := rules.CompileMatch(ctx, triggerrule.Rule{
				Dialect: ruleengine.DialectCEL,
				Expr:    tc.expr,
			}, opts...)
			require.Error(t, err, "source=%q expr=%q must fail compile", src, tc.expr)
			var ce *celengine.CompileError
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, celengine.CategoryType, ce.Category)
			assert.Equal(t, 1, ce.Line)
			assert.Greater(t, ce.Column, 1)
			assert.Equal(t, tc.wantPath+" is only available on agent_lifecycle triggers (trigger_agent)", ce.Message)
			assert.NotContains(t, ce.Message, "trigger_chat")
		}

		// Subject slot rejects agent/cause fields on non-lifecycle sources with the same G4 message.
		var opts []triggerrule.CompileOption
		if src != "" {
			opts = append(opts, triggerrule.WithCompileSourceKind(src))
		}
		subjErr := rules.CompileSubject(ctx, triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `"agent:" + event.agent.id`,
		}, opts...)
		require.Error(t, subjErr)
		var ce *celengine.CompileError
		require.ErrorAs(t, subjErr, &ce)
		assert.Equal(t, "event.agent is only available on agent_lifecycle triggers (trigger_agent)", ce.Message)
	}

	// Plain typo on agent_lifecycle keeps undefined-field wording without scope message.
	typoErr := rules.CompileMatch(ctx, triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    `event.agent.bogus == "x"`,
	}, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
	require.Error(t, typoErr)
	var typoCE *celengine.CompileError
	require.ErrorAs(t, typoErr, &typoCE)
	assert.Contains(t, typoCE.Message, "undefined field 'bogus'")
	assert.NotContains(t, typoCE.Message, "only available on")
	assert.NotContains(t, typoCE.Message, "is not visible in")

	// Valid lifecycle match and subject rules compile cleanly with zero lint warnings.
	matchRule := triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    `event.agent.stage == "stopped" && event.cause.depth < 2`,
	}
	require.NoError(t, rules.CompileMatch(ctx, matchRule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle)))
	warns, err := rules.LintMatch(ctx, matchRule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
	require.NoError(t, err)
	assert.Empty(t, warns)

	subjRule := triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    `"agent:" + event.agent.slug`,
	}
	require.NoError(t, rules.CompileSubject(ctx, subjRule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle)))
	subjWarns, err := rules.LintSubject(ctx, subjRule, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
	require.NoError(t, err)
	assert.Empty(t, subjWarns)
}

func TestAgentEnv_HydrationAllKeysAbsentGarbageAndOldRows(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC)

	t.Run("all_attribute_keys_mapped", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-ag-all",
			ProjectID:  "proj-1",
			SourceKind: triggerrule.SourceKindAgentLifecycle,
			SourceID:   "proj-1",
			Type:       "agent.stopped",
			Subject:    "agent:ag-1",
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{
				"agent_id":          "ag-1",
				"agent_slug":        "worker-1",
				"template":          "dev-go",
				"parent_agent_id":   "ag-parent",
				"stage":             "stopped",
				"transition":        "stopped",
				"activity":          "idle",
				"previous_activity": "thinking",
				"stop_kind":         "stopped",
				"error_code":        "E_TIMEOUT",
				"delete_mode":       "soft",
				"cause_depth":       "1",
				"cause_fire_id":     "fire-42",
				"cause_trigger_id":  "trig-7",
			},
		}
		act, err := triggerrule.NewEventActivation(ev)
		require.NoError(t, err)

		expr := `event.agent.id == "ag-1" && event.agent.slug == "worker-1" && event.agent.template == "dev-go" && ` +
			`event.agent.parent_id == "ag-parent" && event.agent.stage == "stopped" && event.agent.transition == "stopped" && ` +
			`event.agent.activity == "idle" && event.agent.previous_activity == "thinking" && event.agent.stop_kind == "stopped" && ` +
			`event.agent.error_code == "E_TIMEOUT" && event.agent.delete_mode == "soft" && ` +
			`event.cause.depth == 1 && event.cause.fire_id == "fire-42" && event.cause.trigger_id == "trig-7"`
		res, _, err := rules.MatchAllWithTrace(ctx, celengine.CacheScope{ID: "tr-all", Revision: 1}, []triggerrule.Rule{
			{Dialect: ruleengine.DialectCEL, Expr: expr},
		}, act)
		require.NoError(t, err)
		assert.True(t, res.Matched)
	})

	t.Run("absent_keys_and_garbage_cause_depth", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-ag-absent",
			ProjectID:  "proj-1",
			SourceKind: triggerrule.SourceKindAgentLifecycle,
			SourceID:   "proj-1",
			Type:       "agent.stopped",
			Subject:    "agent:ag-2",
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{
				"agent_id":    "ag-2",
				"stage":       "stopped",
				"cause_depth": "not-an-int",
			},
		}
		act, err := triggerrule.NewEventActivation(ev)
		require.NoError(t, err)

		expr := `event.agent.stage == "stopped" && !has(event.agent.slug) && !has(event.cause.fire_id) && event.cause.depth == 0 && event.cause.depth < 2`
		res, _, err := rules.MatchAllWithTrace(ctx, celengine.CacheScope{ID: "tr-absent", Revision: 1}, []triggerrule.Rule{
			{Dialect: ruleengine.DialectCEL, Expr: expr},
		}, act)
		require.NoError(t, err)
		assert.True(t, res.Matched)
	})

	t.Run("old_row_without_facts_json_hydrates_identically", func(t *testing.T) {
		// Pre-Q2-A stored rows have FactsJSON == nil and only Attributes populated.
		ev := hubfire.FireEvent{
			ID:         "ev-ag-old",
			ProjectID:  "proj-1",
			SourceKind: triggerrule.SourceKindAgentLifecycle,
			SourceID:   "proj-1",
			Type:       "agent.stopped",
			Subject:    "agent:ag-3",
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{
				"agent_id":   "ag-3",
				"agent_slug": "legacy-worker",
				"stage":      "stopped",
			},
			FactsJSON: nil,
		}
		act, err := triggerrule.NewEventActivation(ev)
		require.NoError(t, err)

		res, _, err := rules.MatchAllWithTrace(ctx, celengine.CacheScope{ID: "tr-old", Revision: 1}, []triggerrule.Rule{
			{Dialect: ruleengine.DialectCEL, Expr: `event.agent.stage == "stopped" && event.cause.depth < 2 && event.agent.slug == "legacy-worker"`},
		}, act)
		require.NoError(t, err)
		assert.True(t, res.Matched)

		// Subject rule over typed fields works on lifecycle events.
		subj, err := rules.Subject(ctx, celengine.CacheScope{ID: "tr-old-subj", Revision: 1}, triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `"agent:" + event.agent.slug`,
		}, act)
		require.NoError(t, err)
		assert.Equal(t, "agent:legacy-worker", subj)
	})
}
