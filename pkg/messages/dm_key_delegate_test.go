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

package messages_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
)

func TestDelegateDMKeyAndReservedSenderKind(t *testing.T) {
	agentID := uuid.NewString()
	delegateID := uuid.NewString()
	userID := uuid.NewString()

	// Canonical sorted DM key: "agent:" < "delegate:" < "user:".
	keyAB, err := messages.DMConversationKey("agent", agentID, "delegate", delegateID)
	require.NoError(t, err)
	keyBA, err := messages.DMConversationKey("delegate", delegateID, "agent", agentID)
	require.NoError(t, err)
	assert.Equal(t, "dm:agent:"+agentID+":delegate:"+delegateID, keyAB)
	assert.Equal(t, keyAB, keyBA, "DM key must be order-independent")

	// Distinct from user DM key for the same agent.
	userKey, err := messages.DMConversationKey("agent", agentID, "user", userID)
	require.NoError(t, err)
	assert.NotEqual(t, userKey, keyAB)

	kindA, idA, kindB, idB, err := messages.ParseDMKey(keyAB)
	require.NoError(t, err)
	assert.Equal(t, "agent", kindA)
	assert.Equal(t, agentID, idA)
	assert.Equal(t, "delegate", kindB)
	assert.Equal(t, delegateID, idB)

	// CheckDMParticipantKey admits named participants and rejects outsiders.
	assert.NoError(t, messages.CheckDMParticipantKey("direct", keyAB, "delegate", delegateID))
	assert.NoError(t, messages.CheckDMParticipantKey("direct", keyAB, "agent", agentID))
	assert.Error(t, messages.CheckDMParticipantKey("direct", keyAB, "user", userID))
	assert.Error(t, messages.CheckDMParticipantKey("direct", keyAB, "user", delegateID), "wrong kind with same UUID must fail")

	kind, ok := messages.PrincipalKindFromAddress("delegate:" + delegateID)
	assert.True(t, ok)
	assert.Equal(t, "delegate", kind)

	// Reserved sender_kind metadata is stripped at ingress by StripReservedMetadata.
	stripped := messaging.StripReservedMetadata(map[string]string{
		messages.MetadataSenderKind: messages.SenderKindLiveAgent,
		messages.MetadataOnBehalfOf: "user:mallory@example.com",
		"RE-to":                     "msg-1",
	})
	assert.Empty(t, stripped[messages.MetadataSenderKind], "forged sender_kind must be stripped at ingress")
	assert.Empty(t, stripped[messages.MetadataOnBehalfOf], "forged on_behalf_of must be stripped at ingress")
	assert.Equal(t, "msg-1", stripped["RE-to"])

	// When stamped by the Hub, FormatForDelivery forwards sender_kind to the agent.
	delivered := messages.FormatForDelivery(&messages.StructuredMessage{
		Version:   messages.Version,
		Sender:    "delegate:" + delegateID,
		SenderID:  delegateID,
		Recipient: "agent:build",
		Msg:       "What failed?",
		Type:      messages.TypeInstruction,
		Metadata: map[string]string{
			messages.MetadataSenderKind: messages.SenderKindLiveAgent,
		},
	})
	assert.Contains(t, delivered, `"sender_kind": "live_agent"`)
}
