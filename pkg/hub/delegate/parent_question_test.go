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

package delegate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveAuthorizedParentWithQuestion_ScrubsBoundsAndKeepsOffJSON(t *testing.T) {
	ctx := context.Background()
	st := newTestDelegateStore(t)

	aliceID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-alpha", "coordinator")

	deps := &testDelegateDeps{
		st:           st,
		experimentOn: true,
		allowSend:    true,
	}
	h := NewHandlers(deps)
	alice := newTestUser(aliceID, "member")

	// Send an originating question containing a raw UUID and > 400 runes.
	longQ := "Anything pending cleanup for 37a7a707-8a8a-48f6-9328-1596f072ef78? " + strings.Repeat("Please check recent runs. ", 20)
	sendRes, err := h.SendMessage(ctx, SendInput{
		Caller:    alice,
		AgentID:   agentA.ID,
		Message:   longQ,
		RequestID: "req-pq-1",
	})
	require.NoError(t, err)

	del, err := st.GetPersonalDelegateByOwner(ctx, aliceID)
	require.NoError(t, err)

	replyMsg := &store.Message{
		ID:               uuid.NewString(),
		ConversationID:   sendRes.ConversationID,
		ReplyToMessageID: sendRes.MessageID,
		Msg:              "No agents are waiting for cleanup.",
	}
	rep := store.DelegatePendingReply{
		ID:              uuid.NewString(),
		OwnerUserID:     aliceID,
		DelegateID:      del.ID,
		ConversationID:  sendRes.ConversationID,
		MessageID:       replyMsg.ID,
		SenderAgentID:   agentA.ID,
		SenderAgentSlug: agentA.Slug,
		ProjectID:       agentA.ProjectID,
	}

	view, parentQ, ok := h.ResolveAuthorizedParentWithQuestion(ctx, del, agentA, rep, replyMsg, nil)
	require.True(t, ok)
	require.NotNil(t, view)
	assert.Equal(t, sendRes.MessageID, view.MessageID)
	assert.NotEmpty(t, parentQ)
	assert.LessOrEqual(t, utf8.RuneCountInString(parentQ), replyrender.DefaultMaxParentQuestionRunes)
	assert.NotContains(t, parentQ, "37a7a707-8a8a-48f6-9328-1596f072ef78", "raw UUID must be scrubbed from ParentQuestion")
	assert.Contains(t, parentQ, "Anything pending cleanup")

	// PendingReplyParentView JSON MUST NOT contain the parent question body.
	rawJSON, err := json.Marshal(view)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "Anything pending cleanup")

	// Fail closed on wrong conversation or missing link.
	badConv := rep
	badConv.ConversationID = uuid.NewString()
	v2, q2, ok2 := h.ResolveAuthorizedParentWithQuestion(ctx, del, agentA, badConv, replyMsg, nil)
	assert.False(t, ok2)
	assert.Nil(t, v2)
	assert.Empty(t, q2)

	unlinked := *replyMsg
	unlinked.ReplyToMessageID = ""
	v3, q3, ok3 := h.ResolveAuthorizedParentWithQuestion(ctx, del, agentA, rep, &unlinked, nil)
	assert.False(t, ok3)
	assert.Nil(t, v3)
	assert.Empty(t, q3)
}
