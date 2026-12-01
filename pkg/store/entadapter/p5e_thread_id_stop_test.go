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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ensureTestConversationForChatKey upserts a native Conversation whose
// decisionChatKeyFromConversation(kind, external_ref) equals chatKey, so
// store-level tests can populate Message.ConversationID instead of the retired
// Message.ThreadID field.
func ensureTestConversationForChatKey(t *testing.T, cs *CompositeStore, projectID, chatKey string) string {
	t.Helper()
	if chatKey == "" {
		return ""
	}
	ctx := context.Background()
	conv := &store.Conversation{
		Surface:    "native",
		DriftState: "active",
	}
	if strings.HasPrefix(chatKey, "dm:") {
		conv.Kind = "direct"
		conv.ExternalRef = chatKey
	} else {
		pid := projectID
		conv.Kind = "group"
		conv.ProjectID = &pid
		conv.ExternalRef = "thread:" + projectID + ":" + chatKey
	}
	got, err := cs.UpsertConversationByExternalRef(ctx, conv)
	require.NoError(t, err)
	return got.ID
}

// TestP5e_CreateMessage_LeavesThreadIDEmpty verifies that CreateMessage no
// longer writes messages.thread_id (leaving the column empty/default on both
// SQLite and Postgres via enttest) while GetMessageLegacyThreadIDs still reads
// pre-P5e rows that have thread_id populated.
func TestP5e_CreateMessage_LeavesThreadIDEmpty(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "P5e Project",
		Slug: "p5e-" + projID[:8],
	}))
	convID := ensureTestConversationForChatKey(t, cs, projID, "topic-p5e")

	// New-binary message persisted via CreateMessage.
	newMsgID := uuid.NewString()
	require.NoError(t, cs.CreateMessage(ctx, &store.Message{
		ID:             newMsgID,
		ProjectID:      projID,
		Sender:         "user:alice",
		SenderID:       uuid.NewString(),
		Recipient:      "agent:bot",
		RecipientID:    uuid.NewString(),
		Msg:            "hello P5e",
		Type:           "chat",
		Channel:        "web",
		ConversationID: convID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}))

	// Inspect raw Ent entity and SQL NULL predicate: thread_id must be NULL/empty.
	entNew, err := client.Message.Get(ctx, uuid.MustParse(newMsgID))
	require.NoError(t, err)
	assert.Empty(t, entNew.ThreadID, "new-binary CreateMessage must not write messages.thread_id")
	nullCount, err := client.Message.Query().
		Where(message.ID(uuid.MustParse(newMsgID)), message.ThreadIDIsNil()).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, nullCount, "new-binary CreateMessage must leave messages.thread_id SQL NULL")

	// Simulate a pre-P5e row with thread_id set directly at the schema layer.
	legacyMsgID := uuid.NewString()
	require.NoError(t, cs.CreateMessage(ctx, &store.Message{
		ID:            legacyMsgID,
		ProjectID:     projID,
		Sender:        "user:alice",
		SenderID:      uuid.NewString(),
		Recipient:     "agent:bot",
		RecipientID:   uuid.NewString(),
		Msg:           "legacy row",
		Type:          "chat",
		Channel:       "web",
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     time.Now().UTC(),
	}))
	require.NoError(t, client.Message.UpdateOneID(uuid.MustParse(legacyMsgID)).SetThreadID("legacy-topic-1").Exec(ctx))

	// GetMessageLegacyThreadIDs reads only the pre-P5e row's thread_id.
	lr, ok := any(cs).(store.LegacyThreadIDReader)
	require.True(t, ok, "CompositeStore must implement store.LegacyThreadIDReader")
	got, err := lr.GetMessageLegacyThreadIDs(ctx, []string{newMsgID, legacyMsgID})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{legacyMsgID: "legacy-topic-1"}, got)
}
