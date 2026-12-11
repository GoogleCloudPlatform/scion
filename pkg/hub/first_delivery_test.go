//go:build !no_sqlite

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

package hub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsFirstDeliveryForAgent_StoreState(t *testing.T) {
	_, s, _, _, target, _, _ := deliverySetup(t)
	ctx := context.Background()

	// Nil/empty guards fail open to false.
	assert.False(t, isFirstDeliveryForAgent(ctx, s, nil, "msg-1"))
	assert.False(t, isFirstDeliveryForAgent(ctx, s, &store.Agent{}, "msg-1"))
	assert.False(t, isFirstDeliveryForAgent(ctx, nil, target, "msg-1"))

	// Agent with LastDeliveryAt already set is never a first delivery.
	now := time.Now().UTC()
	alreadyDelivered := *target
	alreadyDelivered.LastDeliveryAt = &now
	assert.False(t, isFirstDeliveryForAgent(ctx, s, &alreadyDelivered, ""))

	// Store error fails open to false rather than blocking delivery.
	failingStore := &hubstorefakes.HookStore{
		Store: s,
		OnListMessages: func(_ context.Context, _ store.MessageFilter, _ store.ListOptions) (*store.ListResult[store.Message], error) {
			return nil, errors.New("db down")
		},
	}
	assert.False(t, isFirstDeliveryForAgent(ctx, failingStore, target, ""))

	// Fresh agent with no persisted messages: first delivery (both unpersisted and pre-persist).
	assert.True(t, isFirstDeliveryForAgent(ctx, s, target, ""))
	assert.True(t, isFirstDeliveryForAgent(ctx, s, target, "not-yet-persisted-id"))

	// Persist first message to target.
	msg1ID := api.NewUUID()
	t1 := time.Now().UTC().Add(-2 * time.Second)
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:          msg1ID,
		ProjectID:   target.ProjectID,
		Sender:      "user:alice",
		Recipient:   "agent:" + target.Slug,
		RecipientID: target.ID,
		AgentID:     target.ID,
		Msg:         "first",
		Type:        messages.TypeInstruction,
		CreatedAt:   t1,
	}))

	// Earliest row matches msg1ID -> true; unpersisted or another message ID -> false.
	assert.True(t, isFirstDeliveryForAgent(ctx, s, target, msg1ID))
	assert.False(t, isFirstDeliveryForAgent(ctx, s, target, ""))
	assert.False(t, isFirstDeliveryForAgent(ctx, s, target, api.NewUUID()))

	// Persist second message (simulating held-message queue or subsequent send).
	msg2ID := api.NewUUID()
	t2 := t1.Add(time.Second)
	require.NoError(t, s.CreateMessage(ctx, &store.Message{
		ID:          msg2ID,
		ProjectID:   target.ProjectID,
		Sender:      "user:alice",
		Recipient:   "agent:" + target.Slug,
		RecipientID: target.ID,
		AgentID:     target.ID,
		Msg:         "second",
		Type:        messages.TypeInstruction,
		CreatedAt:   t2,
	}))

	// Earliest row is still msg1ID (so redriving msg1 gets preamble, msg2 does not).
	assert.True(t, isFirstDeliveryForAgent(ctx, s, target, msg1ID))
	assert.False(t, isFirstDeliveryForAgent(ctx, s, target, msg2ID))
}

func TestFirstDeliveryPreamble_ExecuteAgentDM(t *testing.T) {
	srv, s, _, sender, target, _, dispatcher := deliverySetup(t)
	ctx := context.Background()

	// 1st delivery to target: must include FirstDeliveryPreamble + DeliveryIntro + envelope.
	res1, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "first hello"))
	require.Nil(t, dmErr)
	require.Equal(t, AgentDMAccepted, res1.Outcome)

	// 2nd delivery to the same target: must omit FirstDeliveryPreamble, keeping DeliveryIntro.
	res2, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, target, "second hello"))
	require.Nil(t, dmErr)
	require.Equal(t, AgentDMAccepted, res2.Outcome)

	// 1st delivery to a separate agent record: must include FirstDeliveryPreamble.
	otherTarget := *target
	otherTarget.ID = api.NewUUID()
	otherTarget.Slug = "other-target-agent"
	otherTarget.Name = "Other Target Agent"
	otherTarget.LastDeliveryAt = nil
	require.NoError(t, s.CreateAgent(ctx, &otherTarget))
	res3, dmErr := srv.ExecuteAgentDM(ctx, deliveryDMInput(sender, &otherTarget, "hello other"))
	require.Nil(t, dmErr)
	require.Equal(t, AgentDMAccepted, res3.Outcome)

	calls := dispatcher.getCalls()
	require.Len(t, calls, 3)

	wantFirstPrefix := messages.FirstDeliveryPreamble + "\n\n" + messages.DeliveryIntro + "\n\n---BEGIN SCION MESSAGE---\n"
	wantSubsequentPrefix := messages.DeliveryIntro + "\n\n---BEGIN SCION MESSAGE---\n"

	firstText := calls[0].StructuredMessage.DeliveryText
	assert.True(t, strings.HasPrefix(firstText, wantFirstPrefix),
		"1st delivery must start with first-delivery preamble + intro + envelope; got:\n%s", firstText)

	secondText := calls[1].StructuredMessage.DeliveryText
	assert.NotContains(t, secondText, messages.FirstDeliveryPreamble,
		"2nd delivery to same agent must omit first-delivery preamble; got:\n%s", secondText)
	assert.True(t, strings.HasPrefix(secondText, wantSubsequentPrefix),
		"2nd delivery must start with standard DeliveryIntro + envelope; got:\n%s", secondText)

	otherFirstText := calls[2].StructuredMessage.DeliveryText
	assert.True(t, strings.HasPrefix(otherFirstText, wantFirstPrefix),
		"1st delivery to a different agent must include first-delivery preamble; got:\n%s", otherFirstText)
}
