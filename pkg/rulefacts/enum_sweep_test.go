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

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

// TestClosedEnumSweep_BoundaryAndProjection enforces Fix Round 4's closed-enum
// sweep and joint clarifications C4 (working copy §0a) across BOTH layers
// independently:
//
//  1. Boundary (FromMessage): every closed-enum input field × {"", unknown,
//     case-variant} MUST return an error from FromMessage (no normalisation,
//     no case folding).
//  2. C4 closed list of neutral fallbacks:
//     - ConversationInfo == nil -> Facts.Conversation == nil and the
//     "conversation" block is ABSENT in every scope (out, in, a2a, trigger_chat).
//     - Non-nil ConversationInfo with empty or unknown Kind -> FromMessage error.
//     - Pre-effect DM copy unit (non-nil ConversationInfo{Kind: "direct",
//     Ref: "dm:...", ID: ""}) -> succeeds; ref/id/thread_id absent in out/in,
//     ref present and id absent in a2a/trigger_chat.
//  3. Recursive no-leak sweep over EVERY valid enum value (iterated from the
//     hub-parity-checked enum tables) in policy_out and policy_in.
//  4. Projection defence in depth (Project on hand-built Facts/End bypassing
//     FromMessage): every unknown/empty/mis-cased enum value projected into
//     policy_out and policy_in MUST leak NO opposite-end or third-party ID
//     (recursive walk) and MUST drop guarded paths by default (allow-list only).
func TestClosedEnumSweep_BoundaryAndProjection(t *testing.T) {
	const (
		senderID     = "11111111-1111-1111-1111-111111111111"
		recipientID  = "22222222-2222-2222-2222-222222222222"
		thirdPartyID = "33333333-3333-3333-3333-333333333333"
	)

	validBase := func() (rulefacts.MessageInput, *rulefacts.ConversationInfo, rulefacts.DeliveryInfo) {
		sender := rulefacts.EndFromAgentWithLookup(
			rulefacts.AgentInput{ID: senderID, Slug: "dev", Name: "Dev", ProjectID: "proj-1"},
			nil,
			func() (string, rulefacts.TemplateLookupStatus) { return "developer", rulefacts.TemplateLookupOK },
		)
		recip := rulefacts.EndFromUser(rulefacts.UserInput{ID: recipientID, Slug: "alice", DisplayName: "Alice", ProjectID: "proj-1"})
		in := rulefacts.MessageInput{
			Type:         messages.TypeInstruction,
			Sender:       "agent:dev",
			SenderID:     senderID,
			Recipient:    "user:alice",
			Body:         "hello",
			BodySource:   rulefacts.BodySourceEvaluatedInput,
			SenderEnd:    &sender,
			RecipientEnd: &recip,
			Mentions: rulefacts.MentionsFacts{
				AgentCount: 1,
				UserCount:  1,
				AgentIDs:   []string{thirdPartyID},
				UserIDs:    []string{recipientID},
			},
		}
		conv := &rulefacts.ConversationInfo{
			Ref:                 "dm:agent:" + senderID + ":user:" + recipientID,
			ID:                  "conv-dm-" + recipientID,
			Kind:                "direct",
			Surface:             "native",
			ProjectID:           "proj-1",
			ThreadID:            "dm:agent:" + senderID + ":user:" + recipientID,
			AgentCount:          2,
			UserCount:           1,
			AgentParticipantIDs: []string{senderID, thirdPartyID},
			UserParticipantIDs:  []string{recipientID},
		}
		deliv := rulefacts.DeliveryInfo{
			Surface:      "agent_to_user",
			Via:          "direct",
			CrossProject: true,
		}
		return in, conv, deliv
	}

	// Verify baseline succeeds before mutating each enum field.
	{
		in, conv, deliv := validBase()
		_, err := rulefacts.FromMessage(in, conv, deliv)
		require.NoError(t, err, "validBase must succeed")
	}

	// C4: ConversationInfo == nil -> conversation block absent in EVERY scope.
	t.Run("C4_nil_conversation_absent_every_scope", func(t *testing.T) {
		in, _, deliv := validBase()
		f, err := rulefacts.FromMessage(in, nil, deliv)
		require.NoError(t, err, "C4: ConversationInfo == nil must succeed")
		assert.Nil(t, f.Conversation, "C4: Facts.Conversation must be nil")

		for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A} {
			m := rulefacts.Project(f, sc).Map()
			assert.NotContainsf(t, m, "conversation", "C4: scope %s must omit conversation block when ConversationInfo == nil", sc)
		}
		trig := rulefacts.Project(f, rulefacts.ScopeTriggerChat).Map()
		ctxMap := trig["message"].(map[string]any)["context"].(map[string]any)
		assert.NotContains(t, ctxMap, "conversation", "C4: trigger_chat must omit message.context.conversation when ConversationInfo == nil")
	})

	// C4 (arch-policy-chain note): Pre-effect DM copy units stay NON-nil
	// (kind: "direct", ref = DM key, id absent per A3).
	t.Run("C4_preeffect_DM_copy_unit_non_nil", func(t *testing.T) {
		in, _, _ := validBase()
		in.BodySource = rulefacts.BodySourceCopyBody
		conv := &rulefacts.ConversationInfo{
			Ref:       "dm:agent:" + senderID + ":user:" + recipientID,
			ID:        "", // pre-effect DM copy unit has no persisted conversation ID yet
			Kind:      "direct",
			Surface:   "native",
			ProjectID: "",
			ThreadID:  "dm:agent:" + senderID + ":user:" + recipientID,
		}
		deliv := rulefacts.DeliveryInfo{
			Surface: "mention_delivery",
			Via:     "body-mention",
			Copy:    true,
		}
		f, err := rulefacts.FromMessage(in, conv, deliv)
		require.NoError(t, err)
		require.NotNil(t, f.Conversation)

		for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn} {
			m := rulefacts.Project(f, sc).Map()
			convMap, ok := m["conversation"].(map[string]any)
			require.Truef(t, ok, "scope %s: conversation must be present for non-nil DM copy unit", sc)
			assert.Equal(t, "direct", convMap["kind"])
			assert.NotContains(t, convMap, "ref")
			assert.NotContains(t, convMap, "id")
			assert.NotContains(t, convMap, "thread_id")
			forbiddenID := recipientID
			if sc == rulefacts.ScopePolicyIn {
				forbiddenID = senderID
			}
			walkStrings("", m, func(path, val string) {
				assert.NotContainsf(t, val, forbiddenID, "scope %s leaked opposite-end ID at %s", sc, path)
				assert.NotContainsf(t, val, thirdPartyID, "scope %s leaked third-party ID at %s", sc, path)
			})
		}

		// In policy_a2a and trigger_chat, ref is present and empty id is omitted.
		a2aConv := rulefacts.Project(f, rulefacts.ScopePolicyA2A).Map()["conversation"].(map[string]any)
		assert.Equal(t, conv.Ref, a2aConv["ref"])
		assert.NotContains(t, a2aConv, "id")
		trigConv := rulefacts.Project(f, rulefacts.ScopeTriggerChat).Map()["message"].(map[string]any)["context"].(map[string]any)["conversation"].(map[string]any)
		assert.Equal(t, conv.Ref, trigConv["ref"])
		assert.NotContains(t, trigConv, "id")
	})

	// Part (a): Boundary validation — FromMessage MUST error for {"", unknown, case-variant} on every closed enum.
	boundaryCases := []struct {
		field  string
		values []string
		apply  func(v string, in *rulefacts.MessageInput, conv *rulefacts.ConversationInfo, deliv *rulefacts.DeliveryInfo)
	}{
		{
			// C4: non-nil ConversationInfo with empty or unknown Kind MUST error (no normalisation of "dm" or case folding).
			field:  "ConversationInfo.Kind",
			values: []string{"", "dm", "Direct", "GROUP", "unknown"},
			apply: func(v string, _ *rulefacts.MessageInput, conv *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				conv.Kind = v
			},
		},
		{
			field:  "ConversationInfo.Surface",
			values: []string{"", "unknown", "Native", "SLACK"},
			apply: func(v string, _ *rulefacts.MessageInput, conv *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				conv.Surface = v
			},
		},
		{
			field:  "DeliveryInfo.Surface",
			values: []string{"", "unknown", "Agent_To_User", "AGENT_DM"},
			apply: func(v string, _ *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, deliv *rulefacts.DeliveryInfo) {
				deliv.Surface = v
			},
		},
		{
			field:  "DeliveryInfo.Via",
			values: []string{"", "unknown", "Direct", "EXPLICIT"},
			apply: func(v string, _ *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, deliv *rulefacts.DeliveryInfo) {
				deliv.Via = v
			},
		},
		{
			field:  "MessageInput.BodySource",
			values: []string{"", "unknown", "Evaluated_Input", "PERSISTED"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.BodySource = rulefacts.BodySource(v)
			},
		},
		{
			field:  "MessageInput.Type",
			values: []string{"", "unknown", "Instruction", "SYSTEM"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.Type = v
			},
		},
		{
			field:  "Metadata[system_category]",
			values: []string{"unknown-cat", "Scheduler", "DELIVERY-FAILED"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.Type = messages.TypeSystem
				in.Sender = "system"
				in.SenderID = ""
				in.SenderEnd = nil
				in.Metadata = map[string]string{"system_category": v}
			},
		},
		{
			field:  "SenderEnd.Kind",
			values: []string{"", "bot", "Agent", "USER"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.SenderEnd.Kind = rulefacts.EndKind(v)
			},
		},
		{
			field:  "RecipientEnd.Kind",
			values: []string{"", "bot", "User", "AGENT"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.RecipientEnd.Kind = rulefacts.EndKind(v)
			},
		},
		{
			field:  "SenderEnd.Attributes.TemplateLookup",
			values: []string{"", "unknown", "OK", "Not_Found"},
			apply: func(v string, in *rulefacts.MessageInput, _ *rulefacts.ConversationInfo, _ *rulefacts.DeliveryInfo) {
				in.SenderEnd.Attributes.TemplateLookup = rulefacts.TemplateLookupStatus(v)
			},
		},
	}

	for _, bc := range boundaryCases {
		for _, badVal := range bc.values {
			t.Run("boundary_"+bc.field+"_"+badVal, func(t *testing.T) {
				in, conv, deliv := validBase()
				bc.apply(badVal, &in, conv, &deliv)
				_, err := rulefacts.FromMessage(in, conv, deliv)
				require.Errorf(t, err, "FromMessage must reject %s=%q", bc.field, badVal)
			})
		}
	}

	// Part (b): Requirement C — recursive no-leak sweep with ONE fixture per
	// valid enum value (iterated from hub-parity-checked sets), asserting
	// FromMessage succeeds and Project(out/in) leaks no opposite-end or
	// third-party ID.
	assertProjectedNoLeak := func(t *testing.T, f rulefacts.Facts) {
		t.Helper()
		for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn} {
			m := rulefacts.Project(f, sc).Map()
			forbiddenID := recipientID
			if sc == rulefacts.ScopePolicyIn {
				forbiddenID = senderID
			}
			walkStrings("", m, func(path, val string) {
				assert.NotContainsf(t, val, forbiddenID, "scope %s leaked opposite-end ID at %s", sc, path)
				assert.NotContainsf(t, val, thirdPartyID, "scope %s leaked third-party ID at %s", sc, path)
			})
		}
	}

	for _, kind := range rulefacts.ExportValidConversationKinds() {
		t.Run("valid_enum_ConversationKind_"+kind, func(t *testing.T) {
			in, conv, deliv := validBase()
			conv.Kind = kind
			if kind == "group" {
				// Group conversation ref/id are opaque group IDs (never DM keys).
				conv.Ref = "group:proj-1:room-1"
				conv.ID = "conv-group-1"
			}
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, surf := range rulefacts.ExportValidConversationSurfaces() {
		t.Run("valid_enum_ConversationSurface_"+surf, func(t *testing.T) {
			in, conv, deliv := validBase()
			conv.Surface = surf
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, surf := range rulefacts.ExportValidDeliverySurfaces() {
		t.Run("valid_enum_DeliverySurface_"+surf, func(t *testing.T) {
			in, conv, deliv := validBase()
			deliv.Surface = surf
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, via := range rulefacts.ExportValidDeliveryVias() {
		t.Run("valid_enum_DeliveryVia_"+via, func(t *testing.T) {
			in, conv, deliv := validBase()
			deliv.Via = via
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, bs := range rulefacts.ExportValidBodySources() {
		t.Run("valid_enum_BodySource_"+bs, func(t *testing.T) {
			in, conv, deliv := validBase()
			in.BodySource = rulefacts.BodySource(bs)
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, mt := range rulefacts.ExportValidMessageTypes() {
		t.Run("valid_enum_MessageType_"+mt, func(t *testing.T) {
			in, conv, deliv := validBase()
			in.Type = mt
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, sc := range rulefacts.ExportValidSystemCategories() {
		t.Run("valid_enum_SystemCategory_"+sc, func(t *testing.T) {
			in, conv, deliv := validBase()
			in.Type = messages.TypeSystem
			in.Metadata = map[string]string{"system_category": sc}
			in.SenderEnd = nil
			switch sc {
			case messages.SystemCategoryTrigger:
				in.Sender = "trigger"
				in.SenderID = "TRIGGER"
			case messages.SystemCategoryScheduler:
				in.Sender = "scheduler"
				in.SenderID = "SCHEDULER"
			default:
				in.Sender = "system"
				in.SenderID = ""
			}
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, ek := range rulefacts.ExportValidEndKinds() {
		t.Run("valid_enum_RecipientEndKind_"+ek, func(t *testing.T) {
			in, conv, deliv := validBase()
			in.RecipientEnd.Kind = rulefacts.EndKind(ek)
			if rulefacts.EndKind(ek) == rulefacts.EndKindAgent {
				in.RecipientEnd.Attributes.TemplateLookup = rulefacts.TemplateLookupOK
			}
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}
	for _, tl := range rulefacts.ExportValidTemplateLookupStatuses() {
		t.Run("valid_enum_TemplateLookup_"+tl, func(t *testing.T) {
			in, conv, deliv := validBase()
			in.SenderEnd.Attributes.TemplateLookup = rulefacts.TemplateLookupStatus(tl)
			if rulefacts.TemplateLookupStatus(tl) != rulefacts.TemplateLookupOK {
				in.SenderEnd.Attributes.Template = ""
			}
			f, err := rulefacts.FromMessage(in, conv, deliv)
			require.NoError(t, err)
			assertProjectedNoLeak(t, f)
		})
	}

	// Part (c): Projection defence in depth — hand-built Facts/End bypassing
	// FromMessage MUST fail closed (allow-list only) in policy_out and policy_in.
	handBuiltBase := func() rulefacts.Facts {
		sender := rulefacts.End{
			Kind:       rulefacts.EndKindAgent,
			ID:         senderID,
			Slug:       "dev",
			ProjectID:  "proj-1",
			Attributes: rulefacts.EndAttributes{Name: "Dev", Template: "developer", TemplateLookup: rulefacts.TemplateLookupOK},
		}
		recip := rulefacts.End{
			Kind:       rulefacts.EndKindUser,
			ID:         recipientID,
			Slug:       "alice",
			ProjectID:  "proj-2",
			Attributes: rulefacts.EndAttributes{Name: "Alice", Template: "recip-tmpl", TemplateLookup: rulefacts.TemplateLookupOK},
		}
		return rulefacts.Facts{
			Message: rulefacts.MessageFacts{
				ID:         "msg-1",
				Kind:       rulefacts.KindEvent,
				Type:       messages.TypeSystem,
				Origin:     rulefacts.OriginTrigger,
				Body:       "neutral",
				Bytes:      7,
				BodySource: rulefacts.BodySourceEvaluatedInput,
				Event: &rulefacts.EventFacts{
					Type:          "trigger.fired",
					Reason:        "for " + recipientID,
					Subject:       "agent:" + thirdPartyID,
					Source:        &rulefacts.EventSource{Kind: "agent", ID: recipientID, Name: "named-" + recipientID},
					TemplatedVars: []string{recipientID, thirdPartyID},
				},
				System: &rulefacts.SystemFacts{Category: "trigger"},
			},
			Sender:    &sender,
			Recipient: &recip,
			Conversation: &rulefacts.ConversationFacts{
				Ref:                 "dm:agent:" + senderID + ":user:" + recipientID,
				ID:                  "conv-dm-" + recipientID,
				Kind:                "direct",
				Surface:             "native",
				ProjectID:           "proj-1",
				ThreadID:            "dm:agent:" + senderID + ":user:" + recipientID,
				AgentCount:          2,
				UserCount:           1,
				AgentParticipantIDs: []string{senderID, thirdPartyID},
				UserParticipantIDs:  []string{recipientID},
			},
			Mentions: rulefacts.MentionsFacts{
				AgentCount: 1,
				UserCount:  1,
				AgentIDs:   []string{thirdPartyID},
				UserIDs:    []string{recipientID},
			},
			Delivery: rulefacts.DeliveryFacts{
				Surface:      "agent_to_user",
				Via:          "direct",
				CrossProject: true,
			},
		}
	}

	assertNoLeakAndGuarded := func(t *testing.T, f rulefacts.Facts, checkConvRefDropped bool) {
		t.Helper()
		for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn} {
			m := rulefacts.Project(f, sc).Map()
			if f.Conversation != nil {
				conv := m["conversation"].(map[string]any)
				if checkConvRefDropped {
					assert.NotContainsf(t, conv, "ref", "scope %s: conversation.ref must be absent for non-group kind %q", sc, f.Conversation.Kind)
					assert.NotContainsf(t, conv, "id", "scope %s: conversation.id must be absent for non-group kind %q", sc, f.Conversation.Kind)
				}
				assert.NotContains(t, conv, "thread_id")
			}
			assert.NotContains(t, m["delivery"].(map[string]any), "cross_project")

			forbiddenID := recipientID
			if sc == rulefacts.ScopePolicyIn {
				forbiddenID = senderID
			}
			walkStrings("", m, func(path, val string) {
				assert.NotContainsf(t, val, forbiddenID, "scope %s leaked opposite-end ID at %s", sc, path)
				assert.NotContainsf(t, val, thirdPartyID, "scope %s leaked third-party ID at %s", sc, path)
			})
		}
	}

	// R-1: Conversation.Kind outside "group" (including "", "dm", "Direct", "GROUP", "unknown") MUST drop ref/id in out/in.
	for _, badKind := range []string{"", "dm", "Direct", "GROUP", "unknown"} {
		t.Run("projection_ConversationKind_"+badKind, func(t *testing.T) {
			f := handBuiltBase()
			f.Conversation.Kind = badKind
			assertNoLeakAndGuarded(t, f, true)
		})
	}

	// O-5 (kills mutant M34): hand-built End with Template set but TemplateLookup != "ok" MUST drop attributes.template.
	for _, badLookup := range []rulefacts.TemplateLookupStatus{"", rulefacts.TemplateLookupNotFound, rulefacts.TemplateLookupError, "OK", "unknown"} {
		t.Run("projection_TemplateLookup_"+string(badLookup), func(t *testing.T) {
			f := handBuiltBase()
			f.Sender.Attributes.Template = "leaked-template"
			f.Sender.Attributes.TemplateLookup = badLookup
			f.Recipient.Attributes.Template = "leaked-template"
			f.Recipient.Attributes.TemplateLookup = badLookup

			outAttrs := rulefacts.Project(f, rulefacts.ScopePolicyOut).Map()["sender"].(map[string]any)["attributes"].(map[string]any)
			assert.NotContains(t, outAttrs, "template", "attributes.template must be absent when TemplateLookup=%q", badLookup)
			inAttrs := rulefacts.Project(f, rulefacts.ScopePolicyIn).Map()["recipient"].(map[string]any)["attributes"].(map[string]any)
			assert.NotContains(t, inAttrs, "template", "attributes.template must be absent when TemplateLookup=%q", badLookup)
			if badLookup == "" || badLookup == "OK" || badLookup == "unknown" {
				assert.NotContains(t, outAttrs, "template_lookup", "unrecognised template_lookup=%q must be dropped", badLookup)
				assert.NotContains(t, inAttrs, "template_lookup", "unrecognised template_lookup=%q must be dropped", badLookup)
			}
			assertNoLeakAndGuarded(t, f, true)
		})
	}

	// Message.Kind / Message.Intent / Message.System / Message.Interaction allow-list guards.
	for _, bad := range []string{"", "unknown", "TEXT", "EVENT", "Inform", "Decision_Prompt"} {
		t.Run("projection_MessageAndEventEnums_"+bad, func(t *testing.T) {
			f := handBuiltBase()
			f.Message.Kind = rulefacts.MessageKind(bad)
			f.Message.Intent = rulefacts.TextIntent(bad)
			f.Message.System = &rulefacts.SystemFacts{Category: bad}
			f.Message.Interaction = &rulefacts.InteractionFacts{Kind: rulefacts.InteractionKind(bad), Count: 1}
			mOut := rulefacts.Project(f, rulefacts.ScopePolicyOut).Map()["message"].(map[string]any)
			assert.NotContains(t, mOut, "intent")
			assert.NotContains(t, mOut, "event")
			assert.NotContains(t, mOut, "system")
			assert.NotContains(t, mOut, "interaction")
			assertNoLeakAndGuarded(t, f, true)
		})
	}

	// EventSource.Kind outside {"agent", "user"} MUST drop source.id and source.name in out/in even if source.id == visibleEnd.ID.
	for _, badSrcKind := range []string{"", "unknown", "Agent", "USER", "webhook"} {
		t.Run("projection_EventSourceKind_"+badSrcKind, func(t *testing.T) {
			f := handBuiltBase()
			f.Message.Event.Source = &rulefacts.EventSource{Kind: badSrcKind, ID: senderID, Name: "dev"}
			evOut := rulefacts.Project(f, rulefacts.ScopePolicyOut).Map()["message"].(map[string]any)["event"].(map[string]any)
			srcOut := evOut["source"].(map[string]any)
			assert.NotContains(t, srcOut, "id")
			assert.NotContains(t, srcOut, "name")
			assertNoLeakAndGuarded(t, f, true)
		})
	}

	// Unknown Scope to Project returns empty map (fail-closed).
	for _, badScope := range []rulefacts.Scope{"", "unknown", "POLICY_OUT"} {
		t.Run("projection_UnknownScope_"+string(badScope), func(t *testing.T) {
			f := handBuiltBase()
			assert.Empty(t, rulefacts.Project(f, badScope).Map())
		})
	}
}
