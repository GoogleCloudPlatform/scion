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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func newPolicyTypedMirrorEngine(t *testing.T, scope rulefacts.Scope) *celengine.Engine {
	t.Helper()
	env := celengine.Environment{
		Name:       "test_messagepolicy_mirror_" + string(scope),
		Version:    rulefacts.Schema.Version,
		Types:      rulefacts.TypeSet(scope),
		Variables:  rulefacts.Declarations(scope, rulefacts.NamingPolicy),
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

// TestObject_AbsentIsError_NeverZero is the pkg/messagepolicy consumer mirror
// of R3 design §3.3 / §6 (G3 / constraint 5): in typed environments built from
// rulefacts.TypeSet for policy scopes, reading an absent field (such as
// sender.attributes.template on lookup failure or absent value_dependent
// direct-DM conversation.id) fails with celengine.ReasonMissingInput — which
// messagepolicy.ClassifyError maps to ClassFailed / missing_input (on_failed) —
// and NEVER returns a zero value.
//
// Production messagepolicy environments remain untouched in R3-b (no adoption).
func TestObject_AbsentIsError_NeverZero(t *testing.T) {
	// Verify production chain environment is still untouched (empty Types).
	assert.Empty(t, messagepolicy.ChainEnv().Types, "message_policy_chain v2 env must remain untyped")

	boolKind := celengine.Kind{Name: "violation", Result: celengine.Bool()}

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

	facts := rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind:       rulefacts.KindEvent,
			Type:       "system",
			Origin:     rulefacts.OriginTrigger,
			Body:       "event body",
			BodySource: rulefacts.BodySourceEvaluatedInput,
			Event: &rulefacts.EventFacts{
				Type: "trigger.fired",
				Source: &rulefacts.EventSource{
					Kind: "agent",
					ID:   "agent-opposite",
					Name: "opposite-agent",
				},
			},
		},
		Sender:    &failedLookupEnd,
		Recipient: &failedLookupEnd,
		Conversation: &rulefacts.ConversationFacts{
			Ref:       "dm:agent:agent-1:agent:agent-opposite",
			ID:        "conv-dm-1",
			Kind:      "direct",
			Surface:   "native",
			ProjectID: "proj-1",
		},
		Delivery: rulefacts.DeliveryFacts{
			Surface: "agent_dm",
			Via:     "direct",
		},
	}

	scopeCases := []struct {
		scope rulefacts.Scope
		exprs []string
	}{
		{
			scope: rulefacts.ScopePolicyOut,
			exprs: []string{
				`sender.attributes.template == ""`,
				`sender.created_by.id == ""`,
				`sender.root_user_id == ""`,
				`conversation.id == ""`,
				`conversation.ref == ""`,
				`message.event.source.id == ""`,
			},
		},
		{
			scope: rulefacts.ScopePolicyIn,
			exprs: []string{
				`recipient.attributes.template == ""`,
				`recipient.created_by.id == ""`,
				`recipient.root_user_id == ""`,
				`conversation.id == ""`,
				`conversation.ref == ""`,
				`message.event.source.id == ""`,
			},
		},
		{
			scope: rulefacts.ScopePolicyA2A,
			exprs: []string{
				`sender.attributes.template == ""`,
				`sender.created_by.id == ""`,
				`sender.root_user_id == ""`,
				`message.event.reason == ""`,
			},
		},
	}

	for _, sc := range scopeCases {
		t.Run(string(sc.scope), func(t *testing.T) {
			eng := newPolicyTypedMirrorEngine(t, sc.scope)
			act := rulefacts.ProjectObjects(facts, sc.scope)
			for _, expr := range sc.exprs {
				prog, err := eng.Compile(expr, boolKind)
				require.NoError(t, err, expr)

				res, _, err := prog.Eval(context.Background(), act)
				require.Error(t, err, "absent field must fail, never yield a zero value: %s", expr)
				assert.Nil(t, res)

				var evalErr *celengine.EvalError
				require.ErrorAs(t, err, &evalErr, expr)
				assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)

				// Consumer error classification maps missing_input to ClassFailed (on_failed).
				cls := messagepolicy.ClassifyError(err)
				assert.Equal(t, messagepolicy.ClassFailed, cls.Class, expr)
				assert.Equal(t, string(celengine.ReasonMissingInput), cls.Reason, expr)
			}
		})
	}
}

// TestObject_HasFalseWhenAbsent is the pkg/messagepolicy consumer mirror of R3
// design §6: has() returns false on absent fields (lookup failure, absent
// optional fields, absent value_dependent fields) without error.
func TestObject_HasFalseWhenAbsent(t *testing.T) {
	eng := newPolicyTypedMirrorEngine(t, rulefacts.ScopePolicyOut)
	boolKind := celengine.Kind{Name: "violation", Result: celengine.Bool()}

	failedLookupEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{ID: "agent-1", Slug: "dev-worker", ProjectID: "proj-1"},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-1"},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "", rulefacts.TemplateLookupNotFound
		},
	)
	act := rulefacts.ProjectObjects(rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind:       rulefacts.KindText,
			Type:       "chat",
			Origin:     rulefacts.OriginAgent,
			BodySource: rulefacts.BodySourceEvaluatedInput,
		},
		Sender: &failedLookupEnd,
		Conversation: &rulefacts.ConversationFacts{
			Ref:     "dm:agent:agent-1:agent:agent-2",
			ID:      "conv-dm-1",
			Kind:    "direct",
			Surface: "native",
		},
	}, rulefacts.ScopePolicyOut)

	for _, expr := range []string{
		`has(sender.attributes.template)`,
		`has(sender.created_by)`,
		`has(sender.root_user_id)`,
		`has(conversation.id)`,
		`has(conversation.ref)`,
		`has(message.event)`,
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

// TestObject_ReactionKindMirror verifies Amendment A4 §2 at the messagepolicy
// consumer boundary: a reaction message projects as kind == "reaction" with
// message.reaction populated and message.body / body_source / intent / event /
// interaction absent in every policy scope.
func TestObject_ReactionKindMirror(t *testing.T) {
	boolKind := celengine.Kind{Name: "violation", Result: celengine.Bool()}
	reactor := rulefacts.EndFromUser(rulefacts.UserInput{
		ID:          "user-uuid-reactor",
		Slug:        "alice",
		DisplayName: "Alice",
		ProjectID:   "proj-1",
	})
	recipient := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{ID: "agent-1", Slug: "dev-worker", ProjectID: "proj-1"},
		nil,
		func() (string, rulefacts.TemplateLookupStatus) { return "developer", rulefacts.TemplateLookupOK },
	)

	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			Type:         "reaction",
			Sender:       "user:alice",
			SenderID:     reactor.ID,
			Recipient:    "agent:dev-worker",
			Body:         "Alice reacted 👍 (+1)",
			SenderEnd:    &reactor,
			RecipientEnd: &recipient,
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

	for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A} {
		t.Run(string(sc), func(t *testing.T) {
			eng := newPolicyTypedMirrorEngine(t, sc)
			act := rulefacts.ProjectObjects(facts, sc)
			for _, expr := range []string{
				`message.kind == "reaction"`,
				`has(message.reaction) && message.reaction.type == "reaction.added"`,
				`!has(message.body)`,
				`!has(message.body_source)`,
				`!has(message.intent)`,
				`!has(message.event)`,
				`!has(message.interaction)`,
			} {
				prog, err := eng.Compile(expr, boolKind)
				require.NoError(t, err, expr)
				res, _, err := prog.Eval(context.Background(), act)
				require.NoError(t, err, expr)
				b, err := res.Bool()
				require.NoError(t, err)
				assert.True(t, b, "scope %s: expected true for %s", sc, expr)
			}
		})
	}
}
