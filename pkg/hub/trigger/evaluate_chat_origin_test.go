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

package trigger

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type allowAllChatSourceAuthorizer struct{}

func (*allowAllChatSourceAuthorizer) AuthorizeEventSource(context.Context, *store.TriggerEvent) (bool, error) {
	return true, nil
}

// TestEvaluate_ChatOriginPrefilterFailsClosed pins sec10048 L1 + triggers-arch
// ruling: any Origin != "user" (including empty or unknown) is treated as
// agent-origin and excluded unless IncludeAgentMessages is true.
func TestEvaluate_ChatOriginPrefilterFailsClosed(t *testing.T) {
	RegisterTestSourceKind(t, store.TriggerSourceKindChat, SourceKindPolicy{
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
		MetricsLabel:            store.TriggerSourceKindChat,
	})
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	convID := uuid.NewString()
	projID := uuid.NewString()

	cases := []struct {
		name                 string
		origin               string
		includeAgentMessages bool
		wantOutcome          string
		wantReason           string
	}{
		{
			name:                 "empty_origin_excluded_by_default",
			origin:               "",
			includeAgentMessages: false,
			wantOutcome:          CandidateOutcomeNoMatch,
			wantReason:           CandidateReasonAgentMessagesExcluded,
		},
		{
			name:                 "unknown_origin_excluded_by_default",
			origin:               "system",
			includeAgentMessages: false,
			wantOutcome:          CandidateOutcomeNoMatch,
			wantReason:           CandidateReasonAgentMessagesExcluded,
		},
		{
			name:                 "agent_origin_excluded_by_default",
			origin:               "agent",
			includeAgentMessages: false,
			wantOutcome:          CandidateOutcomeNoMatch,
			wantReason:           CandidateReasonAgentMessagesExcluded,
		},
		{
			name:                 "user_origin_matches_by_default",
			origin:               "user",
			includeAgentMessages: false,
			wantOutcome:          CandidateOutcomeMatched,
		},
		{
			name:                 "bridge_origin_matches_by_default",
			origin:               "bridge",
			includeAgentMessages: false,
			wantOutcome:          CandidateOutcomeMatched,
		},
		{
			name:                 "empty_origin_allowed_when_opted_in",
			origin:               "",
			includeAgentMessages: true,
			wantOutcome:          CandidateOutcomeMatched,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := store.TriggerEvent{
				ID:         uuid.NewString(),
				ProjectID:  projID,
				SourceKind: store.TriggerSourceKindChat,
				SourceID:   convID,
				Type:       "chat.message.text",
				Subject:    "chat:" + convID,
				Origin:     tc.origin,
				Facts:      `{"message":{"kind":"text","body":"hello"},"actor":{"kind":"user","id":"u1"}}`,
			}
			tr := &store.Trigger{
				ID:                   uuid.NewString(),
				ProjectID:            projID,
				Name:                 "chat-origin-test",
				SourceKind:           store.TriggerSourceKindChat,
				SourceID:             convID,
				MatchTypes:           []string{"chat.message.text"},
				MatchRules:           []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.message.kind == "text"`}},
				ActionType:           store.TriggerActionMessage,
				ActionPayload:        `{"targetAgentId":"ag-1","message":"matched"}`,
				IncludeAgentMessages: tc.includeAgentMessages,
				Status:               store.TriggerStatusActive,
			}
			res, evalErr := Evaluate(context.Background(), EvalInput{
				Event:       FireEventFromStored(&ev, nil),
				StoredEvent: &ev,
				Triggers:    []*store.Trigger{tr},
				Mode:        EvalDryRun,
			}, EvalDeps{
				Rules:            rules,
				Experiment:       func(string) bool { return true },
				SourceAuthorizer: &allowAllChatSourceAuthorizer{},
			})
			require.NoError(t, evalErr)
			require.Len(t, res.Candidates, 1)
			assert.Equal(t, tc.wantOutcome, res.Candidates[0].Outcome)
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, res.Candidates[0].Reason)
			}
		})
	}
}

type countingChatSourceAuthorizer struct {
	calls int
}

func (a *countingChatSourceAuthorizer) AuthorizeEventSource(context.Context, *store.TriggerEvent) (bool, error) {
	a.calls++
	return true, nil
}

// TestEvaluate_DirectChatEventExcluded_RP3_1 pins R-P3-1: direct-conversation
// chat events are candidates ONLY for user-initiated triggers whose normalized
// actions are exclusively react. Excluded triggers receive neutral
// CandidateOutcomeNoMatch with CandidateReasonDirectExcluded BEFORE
// SourceAuthorizer is called, and noMatchReasonRank places it in the neutral tier.
func TestEvaluate_DirectChatEventExcluded_RP3_1(t *testing.T) {
	RegisterTestSourceKind(t, store.TriggerSourceKindChat, SourceKindPolicy{
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
		MetricsLabel:            store.TriggerSourceKindChat,
	})
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	convID := uuid.NewString()
	projID := uuid.NewString()

	assert.Equal(t, 2, noMatchReasonRank(CandidateReasonDirectExcluded),
		"CandidateReasonDirectExcluded must sit in neutral tier 2 alongside agent_messages_excluded")

	cases := []struct {
		name            string
		convKind        string
		principalKind   string
		actionType      string
		actions         []store.TriggerAction
		wantOutcome     string
		wantReason      string
		wantAuthzCalled bool
	}{
		{
			name:            "direct_agent_authored_wildcard_message_excluded",
			convKind:        "direct",
			principalKind:   store.DelegationPrincipalAgent,
			actionType:      store.TriggerActionMessage,
			wantOutcome:     CandidateOutcomeNoMatch,
			wantReason:      CandidateReasonDirectExcluded,
			wantAuthzCalled: false,
		},
		{
			name:            "direct_user_authored_wildcard_message_excluded",
			convKind:        "direct",
			principalKind:   store.DelegationPrincipalUser,
			actionType:      store.TriggerActionMessage,
			wantOutcome:     CandidateOutcomeNoMatch,
			wantReason:      CandidateReasonDirectExcluded,
			wantAuthzCalled: false,
		},
		{
			name:            "direct_legacy_empty_attribution_react_excluded",
			convKind:        "direct",
			principalKind:   "",
			actionType:      store.TriggerActionReact,
			wantOutcome:     CandidateOutcomeNoMatch,
			wantReason:      CandidateReasonDirectExcluded,
			wantAuthzCalled: false,
		},
		{
			name:          "direct_user_authored_multi_action_with_non_react_excluded",
			convKind:      "direct",
			principalKind: store.DelegationPrincipalUser,
			actions: []store.TriggerAction{
				{Type: store.TriggerActionReact, Payload: `{"emoji":"👍","emojiName":"thumbs_up"}`},
				{Type: store.TriggerActionMessage, Payload: `{"targetAgentId":"ag-1","message":"hi"}`},
			},
			wantOutcome:     CandidateOutcomeNoMatch,
			wantReason:      CandidateReasonDirectExcluded,
			wantAuthzCalled: false,
		},
		{
			name:            "direct_user_authored_react_only_matches",
			convKind:        "direct",
			principalKind:   store.DelegationPrincipalUser,
			actionType:      store.TriggerActionReact,
			wantOutcome:     CandidateOutcomeMatched,
			wantAuthzCalled: true,
		},
		{
			name:            "group_agent_authored_message_not_excluded_by_direct_guard",
			convKind:        "group",
			principalKind:   store.DelegationPrincipalAgent,
			actionType:      store.TriggerActionMessage,
			wantOutcome:     CandidateOutcomeMatched,
			wantAuthzCalled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := store.TriggerEvent{
				ID:         uuid.NewString(),
				ProjectID:  projID,
				SourceKind: store.TriggerSourceKindChat,
				SourceID:   convID,
				Type:       "chat.message.text",
				Subject:    "chat:" + convID,
				Origin:     "user",
				Attributes: map[string]string{"conversation_kind": tc.convKind},
				Facts:      `{"message":{"kind":"text","body":"hello"},"actor":{"kind":"user","id":"u1"}}`,
			}
			payload := `{"targetAgentId":"ag-1","message":"matched"}`
			if tc.actionType == store.TriggerActionReact {
				payload = `{"emoji":"👍","emojiName":"thumbs_up"}`
			}
			tr := &store.Trigger{
				ID:            uuid.NewString(),
				ProjectID:     projID,
				Name:          "direct-guard-" + tc.name,
				SourceKind:    store.TriggerSourceKindChat,
				SourceID:      "",
				MatchTypes:    []string{"chat.message.text"},
				MatchRules:    []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.message.kind == "text"`}},
				ActionType:    tc.actionType,
				ActionPayload: payload,
				Actions:       tc.actions,
				Status:        store.TriggerStatusActive,
				InitiatorAttribution: store.InitiatorAttribution{
					InitiatorPrincipalKind: tc.principalKind,
					InitiatorPrincipalID:   "p-1",
				},
			}
			authz := &countingChatSourceAuthorizer{}
			res, evalErr := Evaluate(context.Background(), EvalInput{
				Event:       FireEventFromStored(&ev, nil),
				StoredEvent: &ev,
				Triggers:    []*store.Trigger{tr},
				Mode:        EvalDryRun,
			}, EvalDeps{
				Rules:            rules,
				Experiment:       func(string) bool { return true },
				SourceAuthorizer: authz,
			})
			require.NoError(t, evalErr)
			require.Len(t, res.Candidates, 1)
			assert.Equal(t, tc.wantOutcome, res.Candidates[0].Outcome)
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, res.Candidates[0].Reason)
			}
			if tc.wantAuthzCalled {
				assert.Equal(t, 1, authz.calls, "eligible trigger must invoke SourceAuthorizer")
			} else {
				assert.Equal(t, 0, authz.calls, "direct-excluded trigger must exit before SourceAuthorizer")
			}
		})
	}
}
