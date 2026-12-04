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

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerEnvV3_VersionAndTypedEventRoot is the R4-1 oracle test for
// r4-typed-trigger-env-design.v1.md §3.1 + Amendment A1 §A1.2:
// EnvironmentVersion is 3, `event` is declared as a typed object carrying
// trigger_chat.{Message,MessageContext,End,Reaction,...}, and `trigger` stays
// map(string, dyn).
func TestTriggerEnvV3_VersionAndTypedEventRoot(t *testing.T) {
	assert.Equal(t, 3, triggerrule.EnvironmentVersion, "R4-1 bumps EnvironmentVersion 2 -> 3 in place")

	env := triggerrule.Env()
	assert.Equal(t, triggerrule.EnvironmentName, env.Name)
	assert.Equal(t, 3, env.Version)

	var eventVar, triggerVar *celengine.Variable
	for i := range env.Variables {
		switch env.Variables[i].Name {
		case "event":
			eventVar = &env.Variables[i]
		case "trigger":
			triggerVar = &env.Variables[i]
		}
	}
	require.NotNil(t, eventVar, "event variable must be declared")
	require.NotNil(t, triggerVar, "trigger variable must be declared")
	assert.NotEqual(t, "map(string, dyn)", eventVar.Type.String(), "event root must be a declared object type in v3, not map(string, dyn)")
	assert.Equal(t, "map(string, dyn)", triggerVar.Type.String(), "trigger root stays map(string, dyn)")

	typeNames := make(map[string]celengine.ObjectTypeDecl, len(env.Types))
	for _, td := range env.Types {
		typeNames[td.Name] = td
	}
	for _, wantType := range []string{
		"trigger_chat.Message",
		"trigger_chat.MessageContext",
		"trigger_chat.Conversation",
		"trigger_chat.Mentions",
		"trigger_chat.Delivery",
		"trigger_chat.End",
		"trigger_chat.EventSource",
		"trigger_chat.Reaction",
	} {
		_, ok := typeNames[wantType]
		assert.True(t, ok, "v3 trigger env must declare %s from rulefacts.TypeSet(trigger_chat)", wantType)
	}
}

// TestTriggerEnvV3_RootMapOnlyFormsRefused is the R4-1 oracle test for
// Amendment A1 §A1.2 / §A1.4: root map-only forms on `event` and unknown /
// opposite-end paths fail compilation under v3, while open maps under
// event.attributes and event.lists still compile.
func TestTriggerEnvV3_RootMapOnlyFormsRefused(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	ctx := context.Background()

	mustFail := []struct {
		name string
		expr string
	}{
		{"index_on_event", `event["type"] == "webhook.test"`},
		{"in_operator_on_event", `"type" in event`},
		{"size_of_event", `size(event) > 0`},
		{"comprehension_over_event", `event.exists(k, k == "type")`},
		{"unknown_message_field", `event.message.bogus == "x"`},
		{"opposite_end_recipient", `event.recipient.kind == "agent"`},
	}
	for _, tc := range mustFail {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			cErr := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: tc.expr})
			assert.Error(t, cErr, "v3 must refuse %q at compile time", tc.expr)
		})
	}

	mustCompile := []struct {
		name string
		expr string
	}{
		{"attributes_index", `event.attributes["k"] == "v"`},
		{"attributes_in", `"k" in event.attributes`},
		{"lists_in", `"bug" in event.lists.labels`},
		{"payload_dotted", `has(event.payload) && has(event.payload.env) && event.payload.env == "prod"`},
		{"chat_typed_message", `event.message.kind == "text" && event.actor.kind == "user"`},
		{"chat_typed_reaction", `event.message.kind == "reaction" && event.message.reaction.type == "reaction.added"`},
	}
	for _, tc := range mustCompile {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			cErr := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: tc.expr})
			assert.NoError(t, cErr, "v3 must compile %q", tc.expr)
		})
	}
}

// TestTriggerEnvV3_CompatGuard_ByteIdenticalTraces is the R4-1 compat guard
// oracle (Amendment A1 §A1.2): representative dotted-path webhook and GitHub
// trigger rules compile and evaluate under v3 with identical MatchResult,
// matched_through, decided_dialect, and normalized RuleTrace JSON.
func TestTriggerEnvV3_CompatGuard_ByteIdenticalTraces(t *testing.T) {
	require.Equal(t, 3, triggerrule.EnvironmentVersion, "compat guard requires env v3")

	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	ev := hubfire.FireEvent{
		ID:         "ev-compat-1",
		ProjectID:  "proj-1",
		SourceKind: "github",
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:org/repo#12",
		OccurredAt: time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC),
		ReceivedAt: time.Date(2026, 12, 4, 7, 0, 1, 0, time.UTC),
		Attributes: map[string]string{
			"repo":        "org/repo",
			"author_role": "maintainer",
		},
		Lists: map[string][]string{
			"labels": {"bug", "triage"},
		},
		Payload: []byte(`{"env":"prod","action":"created","number":12}`),
	}
	act, err := triggerrule.NewActivation(ev, hubfire.FireTriggerRef{ID: "tr-1", Name: "compat-trig"})
	require.NoError(t, err)

	matchRules := []triggerrule.Rule{
		{Dialect: ruleengine.DialectCEL, Expr: `event.type == "github.issue_comment.created" && event.source.kind == "github"`},
		{Dialect: ruleengine.DialectCEL, Expr: `event.attributes["author_role"] == "maintainer" && "bug" in event.lists.labels`},
		{Dialect: ruleengine.DialectCEL, Expr: `has(event.payload) && has(event.payload.env) && event.payload.env == "prod"`},
	}

	res, trace, evalErr := rules.MatchAllWithTrace(context.Background(), celengine.CacheScope{ID: "tr-1", Revision: 1}, matchRules, act)
	require.NoError(t, evalErr)
	assert.Equal(t, triggerrule.MatchResult{
		Matched: true,
		Through: 3,
		Dialect: ruleengine.DialectCEL,
		Class:   triggerrule.MatchClassMatched,
	}, res)
	assert.Equal(t,
		`{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":0},{"i":2,"dialect":"cel","class":"matched","duration_ms":0},{"i":3,"dialect":"cel","class":"matched","duration_ms":0}]}`,
		triggerrule.EncodeRuleTrace(normalizeTraceDuration(trace)),
	)
}

// TestTriggerEnvV3_ReactionEvent_A4 is the R4-1 oracle test for Amendment A4:
// a reaction event projected in trigger_chat exposes message.kind == "reaction"
// with message.reaction.{type,emoji,emoji_name,target_message_id} and NO
// message.body (has(event.message.body) == false).
func TestTriggerEnvV3_ReactionEvent_A4(t *testing.T) {
	require.Equal(t, 3, triggerrule.EnvironmentVersion, "A4 reaction oracle requires env v3")

	now := time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC)
	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			ID:        "msg-react-1",
			CreatedAt: now,
			Type:      "reaction",
			Sender:    "user:u-1",
			SenderID:  "u-1",
			Body:      "Alice reacted 👍", // fallback text must NEVER appear in facts per A4 §1.2
			SenderEnd: &rulefacts.End{
				Kind:      rulefacts.EndKindUser,
				ID:        "u-1",
				Slug:      "alice",
				ProjectID: "proj-1",
			},
			Reaction: &rulefacts.ReactionInput{
				Type:            rulefacts.ReactionTypeAdded,
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-target-1",
			},
		},
		&rulefacts.ConversationInfo{
			Ref:       "conv:c-1",
			ID:        "c-1",
			Kind:      "group",
			Surface:   "native",
			ProjectID: "proj-1",
			UserCount: 2,
		},
		rulefacts.DeliveryInfo{
			Surface: "web_chat",
			Via:     "explicit",
		},
	)
	require.NoError(t, err)

	projected := rulefacts.ProjectObjects(facts, rulefacts.ScopeTriggerChat)
	require.Contains(t, projected, "message")
	msgObj, ok := projected["message"].(*rulefacts.Object)
	require.True(t, ok)
	assert.False(t, msgObj.Has("body"), "A4: reaction message must not carry body")

	// Compile & evaluate against triggerrule v3 engine using the serialized FactsJSON snapshot.
	snapBytes, err := rulefacts.MarshalTriggerChatSnapshot(facts)
	require.NoError(t, err)

	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	act, err := triggerrule.NewActivation(hubfire.FireEvent{
		ID:         "ev-react-1",
		ProjectID:  "proj-1",
		SourceKind: "chat",
		SourceID:   "c-1",
		Type:       "chat.message.reaction",
		Subject:    "chat:c-1",
		OccurredAt: now,
		ReceivedAt: now,
		FactsJSON:  snapBytes,
	}, hubfire.FireTriggerRef{ID: "tr-react", Name: "react-trig"})
	require.NoError(t, err)

	expr := `event.message.kind == "reaction" && event.message.reaction.type == "reaction.added" && event.message.reaction.emoji_name == "+1" && !has(event.message.body)`
	require.NoError(t, rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr}))
	matched, evalErr := rules.Match(context.Background(), celengine.CacheScope{ID: "tr-react", Revision: 1}, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr}, act)
	require.NoError(t, evalErr)
	assert.True(t, matched, "A4: reaction event must match kind==reaction with message.reaction and no body")

	textGuardMatched, evalErr := rules.Match(context.Background(), celengine.CacheScope{ID: "tr-react", Revision: 1}, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: `event.message.kind == "text"`}, act)
	require.NoError(t, evalErr)
	assert.False(t, textGuardMatched, "A4: text-guarded rule must not match reaction")
}
