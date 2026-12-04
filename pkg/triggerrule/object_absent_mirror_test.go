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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func newTriggerTypedMirrorEngine(t *testing.T) *celengine.Engine {
	t.Helper()
	env := celengine.Environment{
		Name:       "test_triggerrule_mirror_trigger_chat",
		Version:    rulefacts.Schema.Version,
		Types:      rulefacts.TypeSet(rulefacts.ScopeTriggerChat),
		Variables:  rulefacts.Declarations(rulefacts.ScopeTriggerChat, rulefacts.NamingTrigger),
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

// TestObject_AbsentIsError_NeverZero is the pkg/triggerrule consumer mirror of
// R3 design §3.3 / §6 (G3 / constraint 5): in a typed environment built from
// rulefacts.TypeSet(ScopeTriggerChat) with NamingTrigger (`event` carrying
// typed objects), reading an absent field (such as event.actor.attributes.template
// on lookup failure, absent created_by/root_user_id, or absent event.message.event)
// fails with celengine.ReasonMissingInput (trigger `failed`), NEVER a zero value.
//
// Production triggerrule environment remains untouched in R3-b (no adoption).
func TestObject_AbsentIsError_NeverZero(t *testing.T) {
	// R4-1: production triggerrule env v3 now declares trigger.Event + rulefacts.TypeSet(ScopeTriggerChat).
	assert.NotEmpty(t, triggerrule.Env().Types, "production triggerrule env v3 declares typed objects")

	eng := newTriggerTypedMirrorEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	failedLookupEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-1",
			Slug:      "dev-worker",
			Name:      "Dev Worker",
			ProjectID: "proj-1",
		},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-1"},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "", rulefacts.TemplateLookupError
		},
	)

	act := map[string]any{
		"event": rulefacts.ProjectObjects(rulefacts.Facts{
			Message: rulefacts.MessageFacts{
				Kind:       rulefacts.KindEvent,
				Type:       "system",
				Origin:     rulefacts.OriginTrigger,
				Body:       "event body",
				BodySource: rulefacts.BodySourcePersisted,
				Event: &rulefacts.EventFacts{
					Type: "trigger.fired",
				},
			},
			Sender: &failedLookupEnd,
			Delivery: rulefacts.DeliveryFacts{
				Surface: "agent_dm",
				Via:     "direct",
			},
		}, rulefacts.ScopeTriggerChat),
	}

	// Covers actor/event absent reads plus O4 trigger_chat message-level,
	// target, and conversation absent reads (defeats M14).
	for _, expr := range []string{
		`event.actor.attributes.template == ""`,
		`event.actor.created_by.id == ""`,
		`event.actor.root_user_id == ""`,
		`event.message.id == ""`,
		`event.message.created_at == timestamp("1970-01-01T00:00:00Z")`,
		`event.message.intent == ""`,
		`event.message.system.category == ""`,
		`event.message.interaction.count == 0`,
		`event.message.event.reason == ""`,
		`event.message.event.subject == ""`,
		`size(event.message.event.templated_vars) == 0`,
		`event.target.id == ""`,
		`event.message.context.conversation.id == ""`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)

		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "absent field must fail, never yield a zero value: %s", expr)
		assert.Nil(t, res)

		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, expr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}
}

// TestObject_HasFalseWhenAbsent is the pkg/triggerrule consumer mirror of R3
// design §6: has() returns false on absent fields without error.
func TestObject_HasFalseWhenAbsent(t *testing.T) {
	eng := newTriggerTypedMirrorEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	failedLookupEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{ID: "agent-1", Slug: "dev-worker", ProjectID: "proj-1"},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-1"},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "", rulefacts.TemplateLookupNotFound
		},
	)

	act := map[string]any{
		"event": rulefacts.ProjectObjects(rulefacts.Facts{
			Message: rulefacts.MessageFacts{
				Kind:       rulefacts.KindText,
				Type:       "chat",
				Origin:     rulefacts.OriginAgent,
				BodySource: rulefacts.BodySourcePersisted,
			},
			Sender: &failedLookupEnd,
		}, rulefacts.ScopeTriggerChat),
	}

	for _, expr := range []string{
		`has(event.actor.attributes.template)`,
		`has(event.actor.created_by)`,
		`has(event.actor.root_user_id)`,
		`has(event.message.id)`,
		`has(event.message.created_at)`,
		`has(event.message.intent)`,
		`has(event.message.event)`,
		`has(event.message.system)`,
		`has(event.message.interaction)`,
		`has(event.target)`,
		`has(event.message.context.conversation)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, "expected has()==false for %s", expr)
	}
}

// TestObject_ReactionKindMirror verifies Amendment A4 §2 at the triggerrule
// consumer boundary: a reaction message projects as kind == "reaction" with
// event.message.reaction populated and event.message.body / body_source /
// intent / event / interaction absent.
func TestObject_ReactionKindMirror(t *testing.T) {
	eng := newTriggerTypedMirrorEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	reactor := rulefacts.EndFromUser(rulefacts.UserInput{
		ID:          "user-uuid-reactor",
		Slug:        "alice",
		DisplayName: "Alice",
		ProjectID:   "proj-1",
	})
	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			ID:        "msg-rx-1",
			Type:      "reaction",
			Sender:    "user:alice",
			SenderID:  reactor.ID,
			Body:      "Alice reacted 👍 (+1)",
			SenderEnd: &reactor,
			Reaction: &rulefacts.ReactionInput{
				Type:            rulefacts.ReactionTypeAdded,
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-target-1",
			},
		},
		&rulefacts.ConversationInfo{Kind: "group", ID: "conv-1", Surface: "native", ProjectID: "proj-1"},
		rulefacts.DeliveryInfo{Surface: "web_chat", Via: "direct"},
	)
	require.NoError(t, err)

	act := map[string]any{
		"event": rulefacts.ProjectObjects(facts, rulefacts.ScopeTriggerChat),
	}
	for _, expr := range []string{
		`event.message.kind == "reaction"`,
		`has(event.message.reaction) && event.message.reaction.type == "reaction.added"`,
		`!has(event.message.body)`,
		`!has(event.message.body_source)`,
		`!has(event.message.intent)`,
		`!has(event.message.event)`,
		`!has(event.message.interaction)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.True(t, b, "expected true for %s", expr)
	}
}
