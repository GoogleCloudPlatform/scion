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
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type syncDelegateLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncDelegateLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncDelegateLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDeliverReply_LogsDurableCreatedContentFree(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)

	aliceID := uuid.NewString()
	_, _, agentA := seedUserProjectAgent(t, st, aliceID, "proj-diag", "builder-diag")
	alice := newTestUser(aliceID, "member")

	deps := &callerAwareDelegateDeps{
		testDelegateDeps: testDelegateDeps{
			st:           st,
			experimentOn: true,
			allowSend:    true,
			authzFn: func(_ context.Context, _ principal.Identity, _ *store.Agent) (bool, string) {
				return true, ""
			},
		},
		caller: alice,
	}
	h := NewHandlers(deps)

	disp, err := h.SendMessage(ctx, SendInput{Caller: alice, AgentID: agentA.ID, Message: "check build", RequestID: "req-diag-1"})
	require.NoError(t, err)

	origSlog := slog.Default()
	origLogOut := log.Default().Writer()
	origLogFlags := log.Default().Flags()
	var buf syncDelegateLogBuf
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.Default().SetOutput(origLogOut)
		log.Default().SetFlags(origLogFlags)
	})

	const sentinelBody = "SENTINEL_REPLY_BODY_994 private reply content"
	_, err = h.DeliverReply(ctx, DeliverReplyInput{
		DelegateID:     disp.DelegateID,
		ConversationID: disp.ConversationID,
		SenderAgent:    agentA,
		Message: &store.Message{
			ID:             uuid.NewString(),
			ProjectID:      agentA.ProjectID,
			ConversationID: disp.ConversationID,
			Sender:         "agent:" + agentA.Slug,
			SenderID:       agentA.ID,
			Recipient:      "delegate:" + disp.DelegateID,
			RecipientID:    disp.DelegateID,
			Msg:            sentinelBody,
			Type:           messages.TypeInstruction,
			AgentID:        agentA.ID,
			DispatchState:  store.MessageDispatchDispatched,
			CreatedAt:      time.Now().UTC(),
		},
	})
	require.NoError(t, err)

	raw := buf.String()
	require.NotContains(t, raw, "SENTINEL_REPLY_BODY_994", "durable_created log leaked message body")

	var found map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "voice.reply.durable_created" {
			found = rec
			break
		}
	}
	require.NotNil(t, found, "expected voice.reply.durable_created log entry; got:\n%s", raw)
	require.Equal(t, float64(1), found["schema_version"])
	require.Equal(t, "hub", found["source"])
	require.Equal(t, "voice.delegate", found["component"])
	require.Equal(t, "reply.durable_created", found["stage"])
	require.Equal(t, "ok", found["outcome"])
	require.Equal(t, "ok", found["stage_duration_state"])
	require.Equal(t, aliceID, found["user_id"])
}
