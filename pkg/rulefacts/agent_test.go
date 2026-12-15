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

package rulefacts_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func TestTypeSet_TriggerAgent_NoMessageLeak(t *testing.T) {
	// G3: ScopeTriggerAgent is valid, outside AllScopes/ScopesAll, and its
	// TypeSet contains ONLY Agent and Cause with zero message-facts types.
	assert.True(t, rulefacts.ScopeTriggerAgent.Valid())
	assert.Equal(t, rulefacts.ScopeBitTriggerAgent, rulefacts.ScopeTriggerAgent.Bit())
	assert.NotContains(t, rulefacts.AllScopes, rulefacts.ScopeTriggerAgent)
	assert.False(t, rulefacts.ScopesAll.Has(rulefacts.ScopeTriggerAgent))
	assert.Equal(t, []rulefacts.Scope{rulefacts.ScopeTriggerAgent}, rulefacts.ScopeBitTriggerAgent.Scopes())

	decls := rulefacts.TypeSet(rulefacts.ScopeTriggerAgent)
	require.Len(t, decls, 2, "TypeSet(ScopeTriggerAgent) must yield only Agent and Cause")

	byName := make(map[string]celengine.ObjectTypeDecl, len(decls))
	for _, d := range decls {
		byName[d.Name] = d
	}

	agentDecl, ok := byName["trigger_agent.Agent"]
	require.True(t, ok, "missing trigger_agent.Agent")
	assert.Equal(t, map[string]celengine.Type{
		"id":                celengine.String(),
		"slug":              celengine.String(),
		"template":          celengine.String(),
		"parent_id":         celengine.String(),
		"stage":             celengine.String(),
		"transition":        celengine.String(),
		"activity":          celengine.String(),
		"previous_activity": celengine.String(),
		"stop_kind":         celengine.String(),
		"error_code":        celengine.String(),
		"delete_mode":       celengine.String(),
	}, agentDecl.Fields)

	causeDecl, ok := byName["trigger_agent.Cause"]
	require.True(t, ok, "missing trigger_agent.Cause")
	assert.Equal(t, map[string]celengine.Type{
		"depth":      celengine.Int(),
		"fire_id":    celengine.String(),
		"trigger_id": celengine.String(),
	}, causeDecl.Fields)

	// Explicitly confirm zero message/sender/recipient/conversation/mentions/delivery leak.
	for _, forbidden := range []string{
		"trigger_agent.Message",
		"trigger_agent.MessageContext",
		"trigger_agent.End",
		"trigger_agent.Conversation",
		"trigger_agent.Mentions",
		"trigger_agent.Delivery",
		"trigger_agent.Event",
	} {
		_, leaked := byName[forbidden]
		assert.False(t, leaked, "TypeSet(ScopeTriggerAgent) must not contain %q", forbidden)
	}

	// Confirm ScopeTriggerChat TypeSet contains zero agent/cause leak.
	for _, d := range rulefacts.TypeSet(rulefacts.ScopeTriggerChat) {
		assert.NotEqual(t, "trigger_chat.Agent", d.Name)
		assert.NotEqual(t, "trigger_chat.Cause", d.Name)
	}

	// Declarations(ScopeTriggerAgent, NamingTrigger) returns the event variable.
	vars := rulefacts.Declarations(rulefacts.ScopeTriggerAgent, rulefacts.NamingTrigger)
	require.Len(t, vars, 1)
	assert.Equal(t, "event", vars[0].Name)
}

func TestParseCauseDepth(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
	}{
		{"", 0},
		{"   ", 0},
		{"0", 0},
		{"1", 1},
		{"2", 2},
		{" 3 ", 3},
		{"-1", 0},
		{"-99", 0},
		{"+5", 0},
		{"+0", 0},
		{"abc", 0},
		{"1.5", 0},
		{"1abc", 0},
		{"99999999", 99_999_999},
		{"100000000", 99_999_999},
		{"9223372036854775807", 99_999_999},
		{"999999999999999999999999999999", 0},
	}
	for _, tc := range cases {
		assert.Equalf(t, tc.want, rulefacts.ParseCauseDepth(tc.raw), "ParseCauseDepth(%q)", tc.raw)
	}
}

func TestHydrateTriggerAgentObjects(t *testing.T) {
	t.Run("all_keys_mapped", func(t *testing.T) {
		attrs := map[string]string{
			"agent_id":          "ag-123",
			"agent_slug":        "worker-1",
			"template":          "dev-go",
			"parent_agent_id":   "ag-parent",
			"stage":             "stopped",
			"transition":        "stopped",
			"activity":          "idle",
			"previous_activity": "thinking",
			"stop_kind":         "stopped",
			"error_code":        "E_NONE",
			"delete_mode":       "soft",
			"cause_depth":       "2",
			"cause_fire_id":     "fire-9",
			"cause_trigger_id":  "trig-4",
			"extra_unmapped":    "ignored",
		}
		agentObj, causeObj := rulefacts.HydrateTriggerAgentObjects(attrs)
		require.NotNil(t, agentObj)
		require.NotNil(t, causeObj)
		assert.Equal(t, "trigger_agent.Agent", agentObj.TypeName())
		assert.Equal(t, "trigger_agent.Cause", causeObj.TypeName())

		assert.Equal(t, map[string]any{
			"id":                "ag-123",
			"slug":              "worker-1",
			"template":          "dev-go",
			"parent_id":         "ag-parent",
			"stage":             "stopped",
			"transition":        "stopped",
			"activity":          "idle",
			"previous_activity": "thinking",
			"stop_kind":         "stopped",
			"error_code":        "E_NONE",
			"delete_mode":       "soft",
		}, agentObj.ObjectFields())

		assert.Equal(t, map[string]any{
			"depth":      int64(2),
			"fire_id":    "fire-9",
			"trigger_id": "trig-4",
		}, causeObj.ObjectFields())
	})

	t.Run("absent_keys_and_garbage_depth", func(t *testing.T) {
		agentObj, causeObj := rulefacts.HydrateTriggerAgentObjects(map[string]string{
			"agent_id":    "ag-1",
			"stage":       "stalled",
			"cause_depth": "not-a-number",
		})
		assert.Equal(t, map[string]any{
			"id":    "ag-1",
			"stage": "stalled",
		}, agentObj.ObjectFields())
		assert.False(t, agentObj.Has("slug"))
		assert.False(t, agentObj.Has("template"))

		assert.Equal(t, map[string]any{
			"depth": int64(0),
		}, causeObj.ObjectFields())
		assert.False(t, causeObj.Has("fire_id"))
		assert.False(t, causeObj.Has("trigger_id"))
	})

	t.Run("nil_attrs_defaults_depth_to_zero", func(t *testing.T) {
		agentObj, causeObj := rulefacts.HydrateTriggerAgentObjects(nil)
		assert.Empty(t, agentObj.ObjectFields())
		assert.Equal(t, map[string]any{"depth": int64(0)}, causeObj.ObjectFields())
	})
}

func TestFormatCompileError_TriggerAgentScopeWording(t *testing.T) {
	ce := &celengine.CompileError{
		Category: celengine.CategoryType,
		Message:  "undefined field 'agent'",
		Line:     1,
		Column:   6,
		Path:     "event.agent",
	}
	got := rulefacts.FormatCompileError(rulefacts.ScopeTriggerChat, ce)
	var out *celengine.CompileError
	require.ErrorAs(t, got, &out)
	assert.Equal(t, "event.agent is only available on agent_lifecycle triggers (trigger_agent)", out.Message)
	assert.NotContains(t, out.Message, "trigger_chat")

	ceCause := &celengine.CompileError{
		Category: celengine.CategoryType,
		Message:  "undefined field 'cause'",
		Line:     1,
		Column:   6,
		Path:     "event.cause.depth",
	}
	gotCause := rulefacts.FormatCompileError(rulefacts.ScopeTriggerChat, ceCause)
	var outCause *celengine.CompileError
	require.ErrorAs(t, gotCause, &outCause)
	assert.Equal(t, "event.cause.depth is only available on agent_lifecycle triggers (trigger_agent)", outCause.Message)
}
