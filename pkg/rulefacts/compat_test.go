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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

// TestPolicyMirror_MaxBodyBytesDriftGuard verifies arch-policy-chain review
// ask #2: rulefacts.MaxBodyBytes stays pinned to messagepolicy.MaxBodyBytes.
func TestPolicyMirror_MaxBodyBytesDriftGuard(t *testing.T) {
	assert.Equal(t, messagepolicy.MaxBodyBytes, rulefacts.MaxBodyBytes)
}

// TestPolicyMirror_SystemOneContentEnvSubset verifies contract v1 §3.5:
// every System One content-environment field in messagepolicy.SystemOneContentEnv()
// is declared and eligible in rulefacts.Schema with matching MaxBytes.
func TestPolicyMirror_SystemOneContentEnvSubset(t *testing.T) {
	mpContentEnv := messagepolicy.SystemOneContentEnv()
	rfFields := rulefacts.Schema.ContentInputFields(rulefacts.ScopePolicyA2A)
	byPath := make(map[string]rulefacts.Field, len(rfFields))
	for _, f := range rfFields {
		byPath[f.Path] = f
	}

	for _, decl := range mpContentEnv.Fields {
		f, ok := byPath[decl.Name]
		require.Truef(t, ok, "System One content field %q missing from rulefacts.Schema", decl.Name)
		require.NotNil(t, f.Content)
		assert.True(t, f.Content.Eligible)
		assert.Equal(t, decl.MaxBytes, f.Content.MaxBytes, "MaxBytes mismatch for %q", decl.Name)
	}
}

// TestPolicyMirror_SyntheticChainShapeSmoke is a synthetic chain-shape smoke
// test combining ScopePolicyA2A with a consumer-owned `chain` map.
func TestPolicyMirror_SyntheticChainShapeSmoke(t *testing.T) {
	senderEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-uuid-1",
			Slug:      "dev-worker",
			Name:      "Dev Worker",
			ProjectID: "proj-uuid-1",
		},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-1", TemplateHash: "sha256:v1"},
		func() (string, rulefacts.TemplateLookupStatus) { return "developer", rulefacts.TemplateLookupOK },
	)
	recipientEnd := rulefacts.EndFromUser(rulefacts.UserInput{
		ID:          "user-uuid-1",
		Slug:        "alice",
		DisplayName: "Alice",
		ProjectID:   "proj-uuid-1",
	})

	rfFacts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			Type:            "instruction",
			Sender:          "agent:dev-worker",
			SenderID:        "agent-uuid-1",
			Recipient:       "user:alice",
			Body:            "Please pick A or B.",
			BodySource:      rulefacts.BodySourceEvaluatedInput,
			HasChoices:      false,
			Urgent:          true,
			AttachmentCount: 1,
			SenderEnd:       &senderEnd,
			RecipientEnd:    &recipientEnd,
			Mentions: rulefacts.MentionsFacts{
				AgentIDs: []string{"agent-uuid-2"},
				UserIDs:  []string{"user-uuid-1"},
			},
		},
		&rulefacts.ConversationInfo{
			Ref:                 "dm:agent:agent-uuid-1:user:user-uuid-1",
			ID:                  "conv-dm-1",
			Kind:                "direct",
			Surface:             "native",
			ProjectID:           "proj-uuid-1",
			AgentCount:          1,
			UserCount:           1,
			AgentParticipantIDs: []string{"agent-uuid-1"},
			UserParticipantIDs:  []string{"user-uuid-1"},
		},
		rulefacts.DeliveryInfo{
			Surface: "agent_to_user",
			Via:     "direct",
		},
	)
	require.NoError(t, err)

	v2Vars := append(
		rulefacts.Declarations(rulefacts.ScopePolicyA2A, rulefacts.NamingPolicy),
		celengine.Variable{Name: "chain", Type: celengine.Map(celengine.String(), celengine.Dyn())},
	)
	v2Eng, err := celengine.New(celengine.Environment{
		Name:       "message_policy_compat_chain_v2",
		Version:    2,
		Types:      rulefacts.TypeSet(rulefacts.ScopePolicyA2A),
		Variables:  v2Vars,
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	chainV2Rules := []struct {
		name string
		expr string
		want bool
	}{
		{
			name: "chain_prev_and_message_facts",
			expr: `message.kind == "text" && message.origin == "agent" && delivery.surface == "agent_to_user" && sender.attributes.template == "developer" && chain.step == 1 && chain.flags.asks_choice`,
			want: true,
		},
		{
			name: "agent_forged_event_check",
			expr: `message.kind == "event" && message.origin == "agent"`,
			want: false,
		},
		{
			name: "mentions_and_conversation",
			expr: `mentions.agent_count == 1 && "agent-uuid-2" in mentions.agent_ids && conversation.kind == "direct"`,
			want: true,
		},
	}

	v2Act := rulefacts.ProjectObjects(rfFacts, rulefacts.ScopePolicyA2A)
	v2Act["chain"] = map[string]any{
		"step":  int64(1),
		"flags": map[string]bool{"asks_choice": true},
	}

	for _, tc := range chainV2Rules {
		t.Run("chain_v2_"+tc.name, func(t *testing.T) {
			prog, err := v2Eng.Compile(tc.expr, celengine.Kind{Name: "violation", Result: celengine.Bool()})
			require.NoError(t, err)
			res, _, err := prog.Eval(context.Background(), v2Act)
			require.NoError(t, err)
			got, err := res.Bool()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
