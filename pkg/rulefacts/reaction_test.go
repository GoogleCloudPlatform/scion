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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func TestReactionProjection_DedicatedKindAndContentFree(t *testing.T) {
	ts := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	reactor := rulefacts.EndFromUser(rulefacts.UserInput{
		ID:          "user-uuid-reactor",
		Slug:        "reactor-alice",
		DisplayName: "Reactor Alice",
		ProjectID:   "proj-uuid-1",
	})
	recipient := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-uuid-target",
			Slug:      "dev-worker",
			Name:      "Dev Worker",
			ProjectID: "proj-uuid-1",
		},
		nil,
		func() (string, rulefacts.TemplateLookupStatus) { return "developer", rulefacts.TemplateLookupOK },
	)

	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			ID:           "msg-rx-hist-1",
			CreatedAt:    ts,
			Type:         messages.TypeReaction,
			Sender:       "user:reactor-alice",
			SenderID:     reactor.ID,
			Recipient:    "agent:dev-worker",
			Body:         "Reactor Alice (user-uuid-reactor) reacted 👍 (+1)",
			BodySource:   rulefacts.BodySourcePersisted,
			SenderEnd:    &reactor,
			RecipientEnd: &recipient,
			Reaction: &rulefacts.ReactionInput{
				Type:            rulefacts.ReactionTypeAdded,
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-target-1",
			},
		},
		&rulefacts.ConversationInfo{
			Ref:                 "conv-group-1",
			ID:                  "conv-group-1",
			Kind:                "group",
			Surface:             "native",
			ProjectID:           "proj-uuid-1",
			AgentCount:          1,
			UserCount:           1,
			AgentParticipantIDs: []string{recipient.ID},
			UserParticipantIDs:  []string{reactor.ID},
		},
		rulefacts.DeliveryInfo{
			Surface: "web_chat",
			Via:     "direct",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, rulefacts.KindReaction, facts.Message.Kind, "reaction must not project as text")
	assert.Empty(t, facts.Message.Intent, "reaction must have empty intent")
	assert.Nil(t, facts.Message.Event, "reaction must have nil event")
	assert.Empty(t, facts.Message.Body, "reaction must clear body")
	assert.Equal(t, int64(0), facts.Message.Bytes, "reaction must clear bytes")
	assert.Empty(t, facts.Message.BodySource, "reaction must clear body_source")
	require.NotNil(t, facts.Message.Reaction)
	assert.Equal(t, rulefacts.ReactionTypeAdded, facts.Message.Reaction.Type)
	assert.Equal(t, "👍", facts.Message.Reaction.Emoji)
	assert.Equal(t, "+1", facts.Message.Reaction.EmojiName)
	assert.Equal(t, "msg-target-1", facts.Message.Reaction.TargetMessageID)

	boolKind := celengine.Kind{Name: "check", Result: celengine.Bool()}

	for _, sc := range rulefacts.AllScopes {
		m := rulefacts.Project(facts, sc).Map()
		msg := m["message"].(map[string]any)
		assert.Equal(t, "reaction", msg["kind"], "scope %s: kind must be reaction", sc)
		assert.NotContains(t, msg, "body", "scope %s: message.body must be absent", sc)
		assert.NotContains(t, msg, "body_source", "scope %s: message.body_source must be absent", sc)
		assert.NotContains(t, msg, "intent", "scope %s: message.intent must be absent", sc)
		assert.NotContains(t, msg, "event", "scope %s: message.event must be absent", sc)
		assert.NotContains(t, msg, "interaction", "scope %s: message.interaction must be absent", sc)
		rx, ok := msg["reaction"].(map[string]any)
		require.Truef(t, ok, "scope %s: message.reaction must be present", sc)
		assert.Equal(t, "reaction.added", rx["type"])
		assert.Equal(t, "👍", rx["emoji"])
		assert.Equal(t, "+1", rx["emoji_name"])
		assert.Equal(t, "msg-target-1", rx["target_message_id"])

		// Verify typed CEL evaluation in every scope (A4 §1.2, §2).
		naming := rulefacts.NamingPolicy
		prefix := "message"
		if sc == rulefacts.ScopeTriggerChat {
			naming = rulefacts.NamingTrigger
			prefix = "event.message"
		}
		eng, err := celengine.New(celengine.Environment{
			Name:      "test_reaction_" + string(sc),
			Version:   rulefacts.Schema.Version,
			Types:     rulefacts.TypeSet(sc),
			Variables: rulefacts.Declarations(sc, naming),
		}, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
		require.NoError(t, err)

		act := rulefacts.ProjectObjects(facts, sc)
		if sc == rulefacts.ScopeTriggerChat {
			act = map[string]any{"event": act}
		}

		for _, expr := range []string{
			prefix + `.kind == "reaction"`,
			prefix + `.kind != "text"`,
			`has(` + prefix + `.reaction)`,
			prefix + `.reaction.type == "reaction.added"`,
			prefix + `.reaction.emoji == "👍"`,
			prefix + `.reaction.emoji_name == "+1"`,
			prefix + `.reaction.target_message_id == "msg-target-1"`,
			`!has(` + prefix + `.body)`,
			`!has(` + prefix + `.body_source)`,
			`!has(` + prefix + `.intent)`,
			`!has(` + prefix + `.event)`,
			`!has(` + prefix + `.interaction)`,
		} {
			prog, err := eng.Compile(expr, boolKind)
			require.NoError(t, err, "scope %s expr %s", sc, expr)
			res, _, err := prog.Eval(context.Background(), act)
			require.NoError(t, err, "scope %s expr %s", sc, expr)
			b, err := res.Bool()
			require.NoError(t, err)
			assert.True(t, b, "scope %s expected true for %s", sc, expr)
		}
	}

	// A4 §2: policy_in must contain NO reactor-identifying value anywhere.
	inMap := rulefacts.Project(facts, rulefacts.ScopePolicyIn).Map()
	assert.NotContains(t, inMap, "sender", "policy_in must omit sender")
	walkStrings("", inMap, func(path, val string) {
		assert.NotContainsf(t, val, reactor.ID, "policy_in leaked reactor ID at %s", path)
		assert.NotContainsf(t, val, reactor.Slug, "policy_in leaked reactor slug at %s", path)
		assert.NotContainsf(t, val, "Reactor Alice", "policy_in leaked reactor name at %s", path)
	})
}

func TestReaction_UnknownOrMissingReactionTypeFailsClosed(t *testing.T) {
	baseConv := &rulefacts.ConversationInfo{Kind: "group", ID: "conv-1", Surface: "native"}
	baseDeliv := rulefacts.DeliveryInfo{Surface: "web_chat", Via: "direct"}

	cases := []struct {
		name string
		rx   *rulefacts.ReactionInput
	}{
		{name: "nil_reaction", rx: nil},
		{name: "empty_type", rx: &rulefacts.ReactionInput{Type: ""}},
		{name: "unknown_type", rx: &rulefacts.ReactionInput{Type: "reaction.edited"}},
		{name: "case_variant", rx: &rulefacts.ReactionInput{Type: "REACTION.ADDED"}},
		{name: "bare_op", rx: &rulefacts.ReactionInput{Type: "add"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := rulefacts.FromMessage(rulefacts.MessageInput{
				Type:     messages.TypeReaction,
				Sender:   "user:alice",
				SenderID: "user-uuid-alice",
				Reaction: tc.rx,
			}, baseConv, baseDeliv)
			assert.Error(t, err, "expected fail-closed error for %s", tc.name)
		})
	}
}

func TestReaction_SchemaGrades(t *testing.T) {
	wantGrades := map[string]rulefacts.Grade{
		"message.reaction":                   rulefacts.GradeAuthority,
		"message.reaction.type":              rulefacts.GradeAuthority,
		"message.reaction.emoji":             rulefacts.GradeAsserted,
		"message.reaction.emoji_name":        rulefacts.GradeAsserted,
		"message.reaction.target_message_id": rulefacts.GradeAuthority,
	}
	for path, want := range wantGrades {
		f, ok := rulefacts.Schema.Lookup(path)
		require.Truef(t, ok, "path %q missing from Schema", path)
		assert.Equal(t, want, f.Grade, "grade mismatch for %q", path)
		assert.Equal(t, rulefacts.IdentityRefNone, f.IdentityRef, "IdentityRef mismatch for %q", path)
		assert.Equal(t, rulefacts.ScopesAll, f.Visible, "Visible mismatch for %q", path)
	}
}

func TestReaction_ProjectDefenceInDepth(t *testing.T) {
	// Even if a caller bypasses FromMessage and constructs Facts directly with
	// Body populated and an invalid Reaction.Type, Project must omit body,
	// body_source, and reaction, and zero bytes/body_truncated.
	f := rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind:          rulefacts.KindReaction,
			Type:          messages.TypeReaction,
			Origin:        rulefacts.OriginUser,
			Body:          "Secret Reactor Name reacted 👍",
			Bytes:         32,
			BodyTruncated: true,
			BodySource:    rulefacts.BodySourcePersisted,
			Reaction: &rulefacts.ReactionFacts{
				Type:            rulefacts.ReactionType("bogus.type"),
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-1",
			},
		},
		Delivery: rulefacts.DeliveryFacts{Surface: "web_chat", Via: "direct"},
	}

	for _, sc := range rulefacts.AllScopes {
		msg := rulefacts.Project(f, sc).Map()["message"].(map[string]any)
		assert.NotContains(t, msg, "body", "scope %s", sc)
		assert.NotContains(t, msg, "body_source", "scope %s", sc)
		assert.NotContains(t, msg, "reaction", "scope %s: unrecognised reaction.type must be dropped", sc)
		assert.Equal(t, int64(0), msg["bytes"], "scope %s", sc)
		assert.Equal(t, false, msg["body_truncated"], "scope %s", sc)
	}
}

// TestReaction_CopyMentionUnitHasNoBody pins Amendment A4 erratum 1 (§1.6):
// any copy/mention unit derived from a reaction carries kind == "reaction" and
// NO message.body (absent: has(message.body) == false, direct read yields
// missing_input rather than evaluating to ""), in every scope.
func TestReaction_CopyMentionUnitHasNoBody(t *testing.T) {
	reactor := rulefacts.EndFromUser(rulefacts.UserInput{
		ID:          "user-uuid-reactor",
		Slug:        "reactor-alice",
		DisplayName: "Reactor Alice",
		ProjectID:   "proj-uuid-1",
	})
	recipient := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-uuid-target",
			Slug:      "dev-worker",
			Name:      "Dev Worker",
			ProjectID: "proj-uuid-1",
		},
		nil,
		func() (string, rulefacts.TemplateLookupStatus) { return "developer", rulefacts.TemplateLookupOK },
	)

	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			Type:         messages.TypeReaction,
			Sender:       "user:reactor-alice",
			SenderID:     reactor.ID,
			Recipient:    "agent:dev-worker",
			Body:         "Reactor Alice (user-uuid-reactor) reacted 👍 (+1)",
			BodySource:   rulefacts.BodySourceCopyBody,
			SenderEnd:    &reactor,
			RecipientEnd: &recipient,
			Reaction: &rulefacts.ReactionInput{
				Type:            rulefacts.ReactionTypeAdded,
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-target-copy-1",
			},
		},
		&rulefacts.ConversationInfo{
			Ref:       "conv-group-1",
			ID:        "conv-group-1",
			Kind:      "group",
			Surface:   "native",
			ProjectID: "proj-uuid-1",
		},
		rulefacts.DeliveryInfo{
			Surface: "mention_delivery",
			Via:     "body-mention",
			Copy:    true,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, rulefacts.KindReaction, facts.Message.Kind)
	assert.True(t, facts.Delivery.Copy)

	boolKind := celengine.Kind{Name: "check", Result: celengine.Bool()}
	for _, sc := range rulefacts.AllScopes {
		m := rulefacts.Project(facts, sc).Map()
		msg := m["message"].(map[string]any)
		assert.NotContains(t, msg, "body", "scope %s: copy/mention reaction must omit message.body", sc)
		assert.NotContains(t, msg, "body_source", "scope %s: copy/mention reaction must omit message.body_source", sc)

		naming := rulefacts.NamingPolicy
		prefix := "message"
		delivPrefix := "delivery"
		if sc == rulefacts.ScopeTriggerChat {
			naming = rulefacts.NamingTrigger
			prefix = "event.message"
			delivPrefix = "event.message.context.delivery"
		}
		eng, err := celengine.New(celengine.Environment{
			Name:      "test_reaction_copy_" + string(sc),
			Version:   rulefacts.Schema.Version,
			Types:     rulefacts.TypeSet(sc),
			Variables: rulefacts.Declarations(sc, naming),
		}, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
		require.NoError(t, err)

		act := rulefacts.ProjectObjects(facts, sc)
		if sc == rulefacts.ScopeTriggerChat {
			act = map[string]any{"event": act}
		}

		// has(message.body) == false and delivery.copy == true.
		progHas, err := eng.Compile(`!has(`+prefix+`.body) && !has(`+prefix+`.body_source) && `+delivPrefix+`.copy && `+prefix+`.kind == "reaction"`, boolKind)
		require.NoError(t, err)
		res, _, err := progHas.Eval(context.Background(), act)
		require.NoError(t, err)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.True(t, b, "scope %s: expected absent body on copy reaction", sc)

		// Direct reference to message.body must error with missing_input (not "").
		progRead, err := eng.Compile(prefix+`.body == ""`, boolKind)
		require.NoError(t, err)
		_, _, err = progRead.Eval(context.Background(), act)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, "scope %s: direct read of absent message.body must fail with EvalError", sc)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, "scope %s", sc)
	}

	// policy_in must not leak reactor identity.
	inMap := rulefacts.Project(facts, rulefacts.ScopePolicyIn).Map()
	walkStrings("", inMap, func(path, val string) {
		assert.NotContainsf(t, val, reactor.ID, "policy_in copy reaction leaked reactor ID at %s", path)
		assert.NotContainsf(t, val, reactor.Slug, "policy_in copy reaction leaked reactor slug at %s", path)
		assert.NotContainsf(t, val, "Reactor Alice", "policy_in copy reaction leaked reactor name at %s", path)
	})
}
