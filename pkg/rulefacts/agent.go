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

package rulefacts

import (
	"strconv"
	"strings"
)

// TriggerAgentAttributeMapping maps each agent_lifecycle event attribute key to
// its canonical ScopeTriggerAgent field name under agent.* (string fields).
var TriggerAgentAttributeMapping = []struct {
	AttrKey   string
	FieldName string
}{
	{AttrKey: "agent_id", FieldName: "id"},
	{AttrKey: "agent_slug", FieldName: "slug"},
	{AttrKey: "template", FieldName: "template"},
	{AttrKey: "parent_agent_id", FieldName: "parent_id"},
	{AttrKey: "stage", FieldName: "stage"},
	{AttrKey: "transition", FieldName: "transition"},
	{AttrKey: "activity", FieldName: "activity"},
	{AttrKey: "previous_activity", FieldName: "previous_activity"},
	{AttrKey: "stop_kind", FieldName: "stop_kind"},
	{AttrKey: "error_code", FieldName: "error_code"},
	{AttrKey: "delete_mode", FieldName: "delete_mode"},
}

// TriggerCauseStringAttributeMapping maps each string causal attribute key on
// agent_lifecycle events to its canonical ScopeTriggerAgent field name under
// cause.*. cause_depth is parsed separately as int via ParseCauseDepth.
var TriggerCauseStringAttributeMapping = []struct {
	AttrKey   string
	FieldName string
}{
	{AttrKey: "cause_fire_id", FieldName: "fire_id"},
	{AttrKey: "cause_trigger_id", FieldName: "trigger_id"},
}

// ParseCauseDepth parses a causal chain depth attribute string into a
// non-negative int64. It is total and never fails: absent, empty, negative,
// non-numeric, or overflowing inputs return 0.
func ParseCauseDepth(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return int64(n)
}

// HydrateTriggerAgentObjects projects hub-derived agent_lifecycle event
// attributes into typed ScopeTriggerAgent objects ("trigger_agent.Agent" and
// "trigger_agent.Cause") matching TypeSet(ScopeTriggerAgent).
//
// Absent or whitespace-only string attributes are omitted so CEL has()
// evaluates to false. cause.depth is always present as an int64 (0 when absent
// or unparsable via ParseCauseDepth).
func HydrateTriggerAgentObjects(attrs map[string]string) (agentObj *Object, causeObj *Object) {
	agentFields := make(map[string]any, len(TriggerAgentAttributeMapping))
	for _, m := range TriggerAgentAttributeMapping {
		if v := strings.TrimSpace(attrs[m.AttrKey]); v != "" {
			agentFields[m.FieldName] = v
		}
	}

	causeFields := map[string]any{
		"depth": ParseCauseDepth(attrs["cause_depth"]),
	}
	for _, m := range TriggerCauseStringAttributeMapping {
		if v := strings.TrimSpace(attrs[m.AttrKey]); v != "" {
			causeFields[m.FieldName] = v
		}
	}

	return NewObject(ScopedTypeName(ScopeTriggerAgent, "Agent"), agentFields),
		NewObject(ScopedTypeName(ScopeTriggerAgent, "Cause"), causeFields)
}
