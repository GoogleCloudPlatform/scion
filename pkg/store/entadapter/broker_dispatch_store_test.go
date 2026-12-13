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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDispatch(brokerID, op string) *store.BrokerDispatch {
	return &store.BrokerDispatch{
		ID:       uuid.NewString(),
		BrokerID: brokerID,
		Op:       op,
	}
}

func TestBrokerDispatch_InsertListPending_OnlyPending(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()
	brokerA := uuid.NewString()
	brokerB := uuid.NewString()

	d1 := newDispatch(brokerA, "start")
	d2 := newDispatch(brokerA, "stop")
	dOther := newDispatch(brokerB, "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d1))
	require.NoError(t, s.InsertBrokerDispatch(ctx, d2))
	require.NoError(t, s.InsertBrokerDispatch(ctx, dOther))
	assert.Equal(t, store.DispatchStatePending, d1.State)

	// Claim d1 -> in_progress; it should drop out of the pending drain.
	claimed, err := s.ClaimBrokerDispatch(ctx, d1.ID, "hub-1")
	require.NoError(t, err)
	assert.True(t, claimed)

	pending, err := s.ListPendingDispatch(ctx, brokerA)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, d2.ID, pending[0].ID, "drain returns only pending rows for the broker")
}

func TestBrokerDispatch_ClaimOnceThenFalse(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	d := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d))

	claimed, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
	require.NoError(t, err)
	assert.True(t, claimed)

	again, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-2")
	require.NoError(t, err)
	assert.False(t, again, "a second claim of a non-pending row must lose")
}

func TestBrokerDispatch_ConcurrentClaimSingleWinner(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	d := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d))

	const racers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		go func() {
			defer wg.Done()
			won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub")
			if err == nil && won {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, wins, "exactly one concurrent claim must win (exactly-once execution)")
}

func TestBrokerDispatch_CompleteAndFail(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	d := newDispatch(uuid.NewString(), "check_prompt")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d))
	_, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
	require.NoError(t, err)

	require.NoError(t, s.CompleteBrokerDispatch(ctx, d.ID, `{"ok":true}`))
	got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateDone, got.State)
	assert.Equal(t, `{"ok":true}`, got.Result)

	d2 := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d2))
	_, err = s.ClaimBrokerDispatch(ctx, d2.ID, "hub-1")
	require.NoError(t, err)
	require.NoError(t, s.FailBrokerDispatch(ctx, d2.ID, "boom", ""))
	got2, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d2.ID))
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateFailed, got2.State)
	assert.Equal(t, "boom", got2.Error)
	assert.Equal(t, 1, got2.Attempts, "failure bumps the attempt counter")
}

func TestBrokerDispatch_ScrubsHomeFilesOnTerminalState(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	const canary = "c2VjcmV0LWV2ZW50LWJvZHk=" // base64("secret-event-body")

	t.Run("CompleteBrokerDispatch clears create args containing only homeFiles", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "create")
		d.Args = `{"homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + canary + `"}]}`
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))
		won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
		require.NoError(t, err)
		require.True(t, won)

		require.NoError(t, s.CompleteBrokerDispatch(ctx, d.ID, `{}`))
		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, got.State)
		assert.Empty(t, got.Args)
		assert.NotContains(t, got.Args, canary)
	})

	t.Run("CompleteBrokerDispatch removes homeFiles from non-finalize_env op while preserving other keys", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "create")
		d.Args = `{"task":"keep-me","homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + canary + `"}]}`
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))
		won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
		require.NoError(t, err)
		require.True(t, won)

		require.NoError(t, s.CompleteBrokerDispatch(ctx, d.ID, `{"success":true}`))
		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, got.State)
		assert.NotContains(t, got.Args, "homeFiles")
		assert.NotContains(t, got.Args, canary)
		assert.Contains(t, got.Args, `"task":"keep-me"`)
	})

	t.Run("FailBrokerDispatch clears homeFiles from args", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "create")
		d.Args = `{"homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + canary + `"}]}`
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))
		won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
		require.NoError(t, err)
		require.True(t, won)

		require.NoError(t, s.FailBrokerDispatch(ctx, d.ID, "broker refused", ""))
		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, got.State)
		assert.Empty(t, got.Args)
		assert.NotContains(t, got.Args, canary)
	})

	t.Run("ReapStuckDispatch scrubs homeFiles on max-attempts failure but keeps them on requeue", func(t *testing.T) {
		dFail := newDispatch(uuid.NewString(), "create")
		dFail.Args = `{"homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + canary + `"}]}`
		require.NoError(t, s.InsertBrokerDispatch(ctx, dFail))
		_, err := s.ClaimBrokerDispatch(ctx, dFail.ID, "hub-1")
		require.NoError(t, err)

		dRetry := newDispatch(uuid.NewString(), "create")
		dRetry.Args = `{"homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + canary + `"}]}`
		require.NoError(t, s.InsertBrokerDispatch(ctx, dRetry))
		_, err = s.ClaimBrokerDispatch(ctx, dRetry.ID, "hub-1")
		require.NoError(t, err)

		staleAt := time.Now().Add(-10 * time.Minute)
		require.NoError(t, client.BrokerDispatch.UpdateOneID(uuid.MustParse(dFail.ID)).
			SetAttempts(3).SetUpdatedAt(staleAt).Exec(ctx))
		require.NoError(t, client.BrokerDispatch.UpdateOneID(uuid.MustParse(dRetry.ID)).
			SetAttempts(1).SetUpdatedAt(staleAt).Exec(ctx))

		requeued, failed, err := s.ReapStuckDispatch(ctx, time.Now().Add(-5*time.Minute), 3)
		require.NoError(t, err)
		assert.Equal(t, 1, requeued)
		assert.Equal(t, 1, failed)

		gotFail, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(dFail.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, gotFail.State)
		assert.Empty(t, gotFail.Args)
		assert.NotContains(t, gotFail.Args, canary)

		gotRetry, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(dRetry.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStatePending, gotRetry.State)
		assert.Contains(t, gotRetry.Args, canary, "requeued dispatch must retain homeFiles for retry")
	})
}

func TestBrokerDispatch_ScrubsFinalizeEnvArgsOnTerminalState(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	const (
		canaryKey = "CANARY_SECRET_KEY_9140"
		canaryVal = "canary-secret-env-val-9140"
		hfCanary  = "c2VjcmV0LWV2ZW50LWJvZHk="
	)
	argsWithEnvAndHF := `{"env":{"` + canaryKey + `":"` + canaryVal + `"},"homeFiles":[{"path":".scion/trigger-event.json","mode":384,"content":"` + hfCanary + `"}]}`
	argsWithEnvOnly := `{"env":{"` + canaryKey + `":"` + canaryVal + `"}}`

	t.Run("pending finalize_env row retains env args", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "finalize_env")
		d.Args = argsWithEnvAndHF
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))

		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStatePending, got.State)
		assert.Contains(t, got.Args, canaryKey)
		assert.Contains(t, got.Args, canaryVal)
	})

	t.Run("CompleteBrokerDispatch clears finalize_env args completely", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "finalize_env")
		d.Args = argsWithEnvAndHF
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))
		won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
		require.NoError(t, err)
		require.True(t, won)

		require.NoError(t, s.CompleteBrokerDispatch(ctx, d.ID, `{"success":true}`))
		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, got.State)
		assert.Empty(t, got.Args)
		assert.NotContains(t, got.Args, canaryKey)
		assert.NotContains(t, got.Args, canaryVal)
		assert.NotContains(t, got.Args, hfCanary)
	})

	t.Run("FailBrokerDispatch clears finalize_env args completely", func(t *testing.T) {
		d := newDispatch(uuid.NewString(), "finalize_env")
		d.Args = argsWithEnvOnly
		require.NoError(t, s.InsertBrokerDispatch(ctx, d))
		won, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
		require.NoError(t, err)
		require.True(t, won)

		require.NoError(t, s.FailBrokerDispatch(ctx, d.ID, "broker refused", ""))
		got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, got.State)
		assert.Empty(t, got.Args)
		assert.NotContains(t, got.Args, canaryKey)
		assert.NotContains(t, got.Args, canaryVal)
	})

	t.Run("ReapStuckDispatch clears finalize_env args on max-attempts failure but keeps them on requeue", func(t *testing.T) {
		dFail := newDispatch(uuid.NewString(), "finalize_env")
		dFail.Args = argsWithEnvOnly // no homeFiles key: exercises the OpEQ("finalize_env") predicate
		require.NoError(t, s.InsertBrokerDispatch(ctx, dFail))
		_, err := s.ClaimBrokerDispatch(ctx, dFail.ID, "hub-1")
		require.NoError(t, err)

		dRetry := newDispatch(uuid.NewString(), "finalize_env")
		dRetry.Args = argsWithEnvOnly
		require.NoError(t, s.InsertBrokerDispatch(ctx, dRetry))
		_, err = s.ClaimBrokerDispatch(ctx, dRetry.ID, "hub-1")
		require.NoError(t, err)

		staleAt := time.Now().Add(-10 * time.Minute)
		require.NoError(t, client.BrokerDispatch.UpdateOneID(uuid.MustParse(dFail.ID)).
			SetAttempts(3).SetUpdatedAt(staleAt).Exec(ctx))
		require.NoError(t, client.BrokerDispatch.UpdateOneID(uuid.MustParse(dRetry.ID)).
			SetAttempts(1).SetUpdatedAt(staleAt).Exec(ctx))

		requeued, failed, err := s.ReapStuckDispatch(ctx, time.Now().Add(-5*time.Minute), 3)
		require.NoError(t, err)
		assert.Equal(t, 1, requeued)
		assert.Equal(t, 1, failed)

		gotFail, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(dFail.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, gotFail.State)
		assert.Empty(t, gotFail.Args)
		assert.NotContains(t, gotFail.Args, canaryKey)
		assert.NotContains(t, gotFail.Args, canaryVal)

		gotRetry, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(dRetry.ID))
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStatePending, gotRetry.State)
		assert.Contains(t, gotRetry.Args, canaryKey)
		assert.Contains(t, gotRetry.Args, canaryVal)
	})
}

func TestMarkMessageDispatched_Dedupe(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	msg := &store.Message{
		ID:        uuid.NewString(),
		ProjectID: uuid.NewString(),
		Sender:    "user:alice",
		Recipient: "agent:bob",
		Msg:       "hi",
	}
	require.NoError(t, cs.CreateMessage(ctx, msg))
	assert.Equal(t, store.MessageDispatchPending, msg.DispatchState)

	ok, err := cs.MarkMessageDispatched(ctx, msg.ID)
	require.NoError(t, err)
	assert.True(t, ok)

	again, err := cs.MarkMessageDispatched(ctx, msg.ID)
	require.NoError(t, err)
	assert.False(t, again, "second dispatch CAS must dedupe")

	got, err := cs.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, got.DispatchState)
	require.NotNil(t, got.DispatchedAt)
}

func TestListPendingMessages_ByBrokerAgent(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()
	brokerA := uuid.NewString()
	brokerB := uuid.NewString()

	// A project and two agents, one per broker.
	proj := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8], OwnerID: uuid.NewString()}
	require.NoError(t, cs.CreateProject(ctx, proj))
	projUID := uuid.MustParse(proj.ID)
	agentA := mustCreateAgent(t, client, projUID, brokerA)
	agentB := mustCreateAgent(t, client, projUID, brokerB)

	// Pending message to agentA (on brokerA), and one to agentB (on brokerB).
	msgA := &store.Message{ID: uuid.NewString(), ProjectID: proj.ID, Sender: "user:x", Recipient: "agent:a", RecipientID: agentA, Msg: "for A", AgentID: agentA}
	msgB := &store.Message{ID: uuid.NewString(), ProjectID: proj.ID, Sender: "user:x", Recipient: "agent:b", RecipientID: agentB, Msg: "for B", AgentID: agentB}
	require.NoError(t, cs.CreateMessage(ctx, msgA))
	require.NoError(t, cs.CreateMessage(ctx, msgB))

	pending, err := cs.ListPendingMessages(ctx, brokerA)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, msgA.ID, pending[0].ID, "only the message for an agent on brokerA")

	// Once dispatched, it drops out of the pending set.
	_, err = cs.MarkMessageDispatched(ctx, msgA.ID)
	require.NoError(t, err)
	pending, err = cs.ListPendingMessages(ctx, brokerA)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestListPendingMessages_AgentDMUsesRecipientIDNotAgentID(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()
	brokerA := uuid.NewString()
	brokerB := uuid.NewString()

	proj := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8], OwnerID: uuid.NewString()}
	require.NoError(t, cs.CreateProject(ctx, proj))
	projUID := uuid.MustParse(proj.ID)
	senderAgent := mustCreateAgent(t, client, projUID, brokerA)
	recipientAgent := mustCreateAgent(t, client, projUID, brokerB)

	// Agent-to-agent DM row: ExecuteAgentDM sets AgentID to the sender while
	// RecipientID names the target agent on brokerB.
	dm := &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   proj.ID,
		Sender:      "agent:sender",
		SenderID:    senderAgent,
		Recipient:   "agent:recipient",
		RecipientID: recipientAgent,
		AgentID:     senderAgent,
		Msg:         "cross-broker dm",
	}
	require.NoError(t, cs.CreateMessage(ctx, dm))

	// Must appear on the recipient's broker (brokerB), not the sender's broker (brokerA).
	pendingRecipientBroker, err := cs.ListPendingMessages(ctx, brokerB)
	require.NoError(t, err)
	require.Len(t, pendingRecipientBroker, 1)
	assert.Equal(t, dm.ID, pendingRecipientBroker[0].ID)

	pendingSenderBroker, err := cs.ListPendingMessages(ctx, brokerA)
	require.NoError(t, err)
	assert.Empty(t, pendingSenderBroker, "DM must not be attributed to the sender's broker via AgentID")
}

func TestCountStuckPendingMessages(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	// A message created 10 minutes ago (stuck).
	oldMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:a", Msg: "old",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
	require.NoError(t, cs.CreateMessage(ctx, oldMsg))
	assert.Equal(t, store.MessageDispatchPending, oldMsg.DispatchState)

	// A message created just now (not stuck).
	newMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:b", Msg: "new",
	}
	require.NoError(t, cs.CreateMessage(ctx, newMsg))

	cutoff := time.Now().Add(-5 * time.Minute)
	count, err := cs.CountStuckPendingMessages(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "only the old message is stuck")

	// Dispatch the old message — it should no longer be stuck.
	_, err = cs.MarkMessageDispatched(ctx, oldMsg.ID)
	require.NoError(t, err)
	count, err = cs.CountStuckPendingMessages(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "dispatched message is not stuck")
}

func TestExpireStuckPendingMessages(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	// A message created 25 hours ago (past TTL).
	expiredMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:a", Msg: "old",
		CreatedAt: time.Now().Add(-25 * time.Hour),
	}
	require.NoError(t, cs.CreateMessage(ctx, expiredMsg))

	// A message created 10 minutes ago (within TTL, but past stuck threshold).
	recentMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:b", Msg: "recent",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
	require.NoError(t, cs.CreateMessage(ctx, recentMsg))

	// A message created just now (fresh).
	freshMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:c", Msg: "fresh",
	}
	require.NoError(t, cs.CreateMessage(ctx, freshMsg))

	ttlCutoff := time.Now().Add(-24 * time.Hour)
	reason := "expired: stuck in pending state beyond TTL"
	expired, err := cs.ExpireStuckPendingMessages(ctx, ttlCutoff, reason)
	require.NoError(t, err)
	assert.Equal(t, 1, expired, "only the 25h-old message should be expired")

	got, err := cs.GetMessage(ctx, expiredMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, got.DispatchState)

	gotRecent, err := cs.GetMessage(ctx, recentMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotRecent.DispatchState, "recent message still pending")

	gotFresh, err := cs.GetMessage(ctx, freshMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotFresh.DispatchState, "fresh message still pending")

	// Running again should expire 0.
	expired, err = cs.ExpireStuckPendingMessages(ctx, ttlCutoff, reason)
	require.NoError(t, err)
	assert.Equal(t, 0, expired, "already-expired message not counted again")
}

// TestCountStuckPendingMessages_ExcludesUserRecipients is a regression test
// for nc-promote-busy round 2 (R1): only a message addressed to an agent is
// ever actually dispatched through the broker/runtime, so only that row can
// be genuinely "stuck". A "user:" recipient row landing in dispatch_state
// "pending" is always a writer bug (e.g. the deliverToUser omission fixed by
// nc-promote-busy), not a stalled dispatch, and must not be counted here —
// counting it would let the sweep "heal" the bug into a silent data loss
// instead of surfacing it.
func TestCountStuckPendingMessages_ExcludesUserRecipients(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	// An old pending row addressed to a user — must never be counted stuck.
	userMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "agent:a", Recipient: "user:alice", Msg: "old",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
	require.NoError(t, cs.CreateMessage(ctx, userMsg))

	// An old pending row addressed to an agent — still counted stuck.
	agentMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:b", Msg: "old",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
	require.NoError(t, cs.CreateMessage(ctx, agentMsg))

	cutoff := time.Now().Add(-5 * time.Minute)
	count, err := cs.CountStuckPendingMessages(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "only the agent-recipient row is counted stuck")
}

// TestExpireStuckPendingMessages_SkipsUserRecipients is the ExpireStuck
// counterpart of TestCountStuckPendingMessages_ExcludesUserRecipients: a
// user-recipient pending row past the TTL must survive untouched (not be
// flipped to failed, which would put it on the failed-message purge clock).
func TestExpireStuckPendingMessages_SkipsUserRecipients(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	userMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "agent:a", Recipient: "user:alice", Msg: "old",
		CreatedAt: time.Now().Add(-25 * time.Hour),
	}
	require.NoError(t, cs.CreateMessage(ctx, userMsg))

	agentMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:b", Msg: "old",
		CreatedAt: time.Now().Add(-25 * time.Hour),
	}
	require.NoError(t, cs.CreateMessage(ctx, agentMsg))

	ttlCutoff := time.Now().Add(-24 * time.Hour)
	reason := "expired: stuck in pending state beyond TTL"
	expired, err := cs.ExpireStuckPendingMessages(ctx, ttlCutoff, reason)
	require.NoError(t, err)
	assert.Equal(t, 1, expired, "only the agent-recipient row is expired")

	gotUser, err := cs.GetMessage(ctx, userMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotUser.DispatchState,
		"user-recipient row must survive untouched, not be flipped to failed")

	gotAgent, err := cs.GetMessage(ctx, agentMsg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, gotAgent.DispatchState,
		"agent-recipient row is still expired")
}

// TestBackfillNonAgentDispatchState seeds every recipient shape the pre-fix
// bug (and the sweep that later "healed" it) could have left behind —
// "user:", "thread:", and "conv:" recipients, pending or TTL-expired-failed
// — plus a differently-reasoned failure and a genuine agent-recipient
// pending row, and asserts only the non-agent bug shapes are repaired.
func TestBackfillNonAgentDispatchState(t *testing.T) {
	const expiredReason = "expired: stuck in pending state beyond TTL"

	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	seed := func(recipient, msg string, age time.Duration) *store.Message {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID,
			Sender: "agent:a", Recipient: recipient, Msg: msg,
			CreatedAt: time.Now().Add(-age),
		}
		require.NoError(t, cs.CreateMessage(ctx, m))
		return m
	}

	// Bug shapes: still pending, or swept to failed with the exact TTL
	// reason, across every non-agent recipient prefix the writer bug could
	// produce (DM, group thread, conv-ref group).
	userPending := seed("user:alice", "reply 1", 2*time.Hour)
	threadPending := seed("thread:space-42", "reply 2", 2*time.Hour)
	convExpiredFailed := seed("conv:"+uuid.NewString(), "reply 3", 30*time.Hour)
	require.NoError(t, cs.MarkMessageFailed(ctx, convExpiredFailed.ID, expiredReason))

	// Negative control 1: failed for a genuine, unrelated reason — only the
	// exact TTL-expiry string is eligible.
	userOtherFailed := seed("user:carol", "reply 4", 30*time.Hour)
	require.NoError(t, cs.MarkMessageFailed(ctx, userOtherFailed.ID, "some unrelated delivery failure"))

	// Negative control 2: an agent-recipient row, genuinely pending. Only a
	// message addressed to an agent is ever legitimately pending.
	agentPending := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:b", Msg: "instruction",
		CreatedAt: time.Now().Add(-2 * time.Hour),
	}
	require.NoError(t, cs.CreateMessage(ctx, agentPending))

	repaired, err := cs.BackfillNonAgentDispatchState(ctx, expiredReason)
	require.NoError(t, err)
	assert.Equal(t, 3, repaired, "user:, thread:, and conv: bug shapes are all repaired")

	for _, m := range []*store.Message{userPending, threadPending, convExpiredFailed} {
		got, err := cs.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, got.DispatchState, "recipient %q", m.Recipient)
		assert.Nil(t, got.DispatchFailureReason, "recipient %q", m.Recipient)
		require.NotNil(t, got.DispatchedAt, "recipient %q", m.Recipient)
		assert.WithinDuration(t, m.CreatedAt, *got.DispatchedAt, time.Second,
			"dispatched_at is backdated to the row's own created time")
	}

	gotOtherFailed, err := cs.GetMessage(ctx, userOtherFailed.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, gotOtherFailed.DispatchState,
		"a genuine, differently-reasoned failure must never be repaired")
	require.NotNil(t, gotOtherFailed.DispatchFailureReason)
	assert.Equal(t, "some unrelated delivery failure", *gotOtherFailed.DispatchFailureReason)

	gotAgentPending, err := cs.GetMessage(ctx, agentPending.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotAgentPending.DispatchState,
		"an agent-recipient row is never touched by this backfill")

	// Idempotent: running again repairs nothing further.
	repairedAgain, err := cs.BackfillNonAgentDispatchState(ctx, expiredReason)
	require.NoError(t, err)
	assert.Equal(t, 0, repairedAgain, "a second pass finds nothing left to repair")
}

// TestBackfillNonAgentDispatchState_PagesAcrossMultipleBatches shrinks the
// page size and seeds more rows than one page holds, proving the
// self-draining pagination (each page's repaired rows drop out of the
// eligible predicate, so the next call naturally fetches the remainder)
// terminates and repairs every eligible row, not just the first page.
func TestBackfillNonAgentDispatchState_PagesAcrossMultipleBatches(t *testing.T) {
	origPageSize := backfillPageSize
	backfillPageSize = 3
	t.Cleanup(func() { backfillPageSize = origPageSize })

	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	const rowCount = 7 // more than 2x backfillPageSize(3), forcing 3 pages
	ids := make([]string, rowCount)
	for i := 0; i < rowCount; i++ {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID,
			Sender: "agent:a", Recipient: "user:bulk", Msg: "reply",
			CreatedAt: time.Now().Add(-2 * time.Hour),
		}
		require.NoError(t, cs.CreateMessage(ctx, m))
		ids[i] = m.ID
	}

	repaired, err := cs.BackfillNonAgentDispatchState(ctx, "expired: stuck in pending state beyond TTL")
	require.NoError(t, err)
	assert.Equal(t, rowCount, repaired, "every row across every page is repaired")

	for _, id := range ids {
		got, err := cs.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchDispatched, got.DispatchState)
	}
}

func TestFailPendingMessagesWithMissingRecipient(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))
	projUID := uuid.MustParse(proj.ID)

	// A live agent — its pending message must be left alone.
	aliveID := mustCreateAgent(t, client, projUID, "broker-1")

	// A soft-deleted agent — its pending message must be failed early.
	deletedID := mustCreateAgent(t, client, projUID, "broker-1")
	_, err := client.Agent.UpdateOneID(uuid.MustParse(deletedID)).SetDeletedAt(time.Now()).Save(ctx)
	require.NoError(t, err)

	// A recipient_id that never existed (e.g. hard-deleted/purged) — also failed early.
	goneID := uuid.NewString()

	toAlive := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:alive", RecipientID: aliveID, Msg: "hi",
	}
	toDeleted := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:deleted", RecipientID: deletedID, Msg: "hi",
	}
	toGone := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:gone", RecipientID: goneID, Msg: "hi",
	}
	// A pending message to a human recipient must never be treated as an
	// orphaned agent DM, even though its recipient_id resolves to nothing.
	toUser := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "agent:alive", Recipient: "user:carol", RecipientID: "carol-user-id", Msg: "hi",
	}
	require.NoError(t, cs.CreateMessage(ctx, toAlive))
	require.NoError(t, cs.CreateMessage(ctx, toDeleted))
	require.NoError(t, cs.CreateMessage(ctx, toGone))
	require.NoError(t, cs.CreateMessage(ctx, toUser))

	reason := "recipient agent no longer exists"
	failed, err := cs.FailPendingMessagesWithMissingRecipient(ctx, reason)
	require.NoError(t, err)
	assert.Equal(t, 2, failed, "the soft-deleted and never-existed recipients are failed")

	gotAlive, err := cs.GetMessage(ctx, toAlive.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotAlive.DispatchState, "live recipient untouched")

	gotDeleted, err := cs.GetMessage(ctx, toDeleted.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, gotDeleted.DispatchState)
	require.NotNil(t, gotDeleted.DispatchFailureReason)
	assert.Equal(t, reason, *gotDeleted.DispatchFailureReason)

	gotGone, err := cs.GetMessage(ctx, toGone.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, gotGone.DispatchState)

	gotUser, err := cs.GetMessage(ctx, toUser.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotUser.DispatchState, "human recipient never touched")

	// Running again should fail 0 (already-failed rows are excluded by the
	// dispatch_state=pending guard).
	failed, err = cs.FailPendingMessagesWithMissingRecipient(ctx, reason)
	require.NoError(t, err)
	assert.Equal(t, 0, failed, "already-failed messages not counted again")
}

func mustCreateAgent(t *testing.T, client *ent.Client, projectID uuid.UUID, brokerID string) string {
	t.Helper()
	a, err := client.Agent.Create().
		SetSlug("agent-" + uuid.NewString()[:8]).
		SetName("agent").
		SetProjectID(projectID).
		SetRuntimeBrokerID(brokerID).
		Save(context.Background())
	require.NoError(t, err)
	return a.ID.String()
}

func TestBrokerDispatch_FailRecordsResult(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	d := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d))
	_, err := s.ClaimBrokerDispatch(ctx, d.ID, "hub-1")
	require.NoError(t, err)
	const envelope = `{"brokerError":{"status":429,"body":"{}"}}`
	require.NoError(t, s.FailBrokerDispatch(ctx, d.ID, "boom", envelope))
	got, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateFailed, got.State)
	assert.Equal(t, "boom", got.Error)
	assert.Equal(t, envelope, got.Result, "result is written with the failed state")

	// The CAS still rejects a row that is not in_progress.
	err = s.FailBrokerDispatch(ctx, d.ID, "again", `{"other":true}`)
	assert.ErrorIs(t, err, store.ErrNotFound)
	got, err = client.BrokerDispatch.Get(ctx, uuid.MustParse(d.ID))
	require.NoError(t, err)
	assert.Equal(t, "boom", got.Error)
	assert.Equal(t, envelope, got.Result)

	// An empty result leaves the column empty.
	d2 := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d2))
	_, err = s.ClaimBrokerDispatch(ctx, d2.ID, "hub-1")
	require.NoError(t, err)
	require.NoError(t, s.FailBrokerDispatch(ctx, d2.ID, "boom", ""))
	got2, err := client.BrokerDispatch.Get(ctx, uuid.MustParse(d2.ID))
	require.NoError(t, err)
	assert.Empty(t, got2.Result)
}

// insertDispatchAt inserts a dispatch and forces its state and updated_at, so
// a test can place a row exactly on either side of a cutoff.
func insertDispatchAt(t *testing.T, client *ent.Client, s *BrokerDispatchStore, state string, updatedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	d := newDispatch(uuid.NewString(), "start")
	require.NoError(t, s.InsertBrokerDispatch(ctx, d))
	require.NoError(t, client.BrokerDispatch.UpdateOneID(uuid.MustParse(d.ID)).
		SetState(state).
		SetUpdatedAt(updatedAt).
		Exec(ctx))
}

// TestCountBrokerDispatchHealth_Boundaries pins both cutoffs: stuck is
// strictly before stuckBefore, failed is at or after failedSince. Times are
// whole seconds so the boundary holds at SQLite and Postgres precision.
func TestCountBrokerDispatchHealth_Boundaries(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Second)
	stuckBefore := now.Add(-270 * time.Second)
	failedSince := now.Add(-time.Hour)

	// in_progress: one second older than the cutoff counts, exactly at the
	// cutoff and newer do not.
	insertDispatchAt(t, client, s, store.DispatchStateInProgress, stuckBefore.Add(-time.Second))
	insertDispatchAt(t, client, s, store.DispatchStateInProgress, stuckBefore)
	insertDispatchAt(t, client, s, store.DispatchStateInProgress, now)

	// failed: exactly at the window start and newer count, one second older
	// does not.
	insertDispatchAt(t, client, s, store.DispatchStateFailed, failedSince)
	insertDispatchAt(t, client, s, store.DispatchStateFailed, now)
	insertDispatchAt(t, client, s, store.DispatchStateFailed, failedSince.Add(-time.Second))

	// Other states never count, however old or recent.
	insertDispatchAt(t, client, s, store.DispatchStatePending, stuckBefore.Add(-time.Hour))
	insertDispatchAt(t, client, s, store.DispatchStateDone, stuckBefore.Add(-time.Hour))
	insertDispatchAt(t, client, s, store.DispatchStateDone, now)

	stuck, failed, err := s.CountBrokerDispatchHealth(ctx, stuckBefore, failedSince)
	require.NoError(t, err)
	assert.Equal(t, 1, stuck, "only the in_progress row strictly before stuckBefore is stuck")
	assert.Equal(t, 2, failed, "failed rows at or after failedSince are counted")
}

func TestCountBrokerDispatchHealth_Empty(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewBrokerDispatchStore(client)

	now := time.Now().UTC()
	stuck, failed, err := s.CountBrokerDispatchHealth(context.Background(), now, now.Add(-time.Hour))
	require.NoError(t, err)
	assert.Zero(t, stuck)
	assert.Zero(t, failed)
}

// TestExpireAndListStuckPendingMessages checks that the listing expiry
// flips the same rows as ExpireStuckPendingMessages and returns exactly
// those rows, oldest first, with ID, recipient and created time
// (ptone/scion#5211).
func TestExpireAndListStuckPendingMessages(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	newMsg := func(recipient string, age time.Duration) *store.Message {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID,
			Sender: "user:x", Recipient: recipient, Msg: "body",
			CreatedAt: time.Now().Add(-age),
		}
		require.NoError(t, cs.CreateMessage(ctx, m))
		return m
	}
	older := newMsg("agent:older", 30*time.Hour)
	newer := newMsg("agent:newer", 25*time.Hour)
	recent := newMsg("agent:recent", 10*time.Minute)
	userRow := newMsg("user:u", 30*time.Hour)

	reason := store.MessageExpiredStuckPendingReason
	ttlCutoff := time.Now().Add(-24 * time.Hour)
	expired, err := cs.ExpireAndListStuckPendingMessages(ctx, ttlCutoff, reason)
	require.NoError(t, err)
	require.Len(t, expired, 2)
	assert.Equal(t, older.ID, expired[0].ID, "oldest first")
	assert.Equal(t, "agent:older", expired[0].Recipient)
	assert.WithinDuration(t, older.CreatedAt, expired[0].CreatedAt, time.Second, "created time of the row")
	assert.Equal(t, newer.ID, expired[1].ID)
	assert.Equal(t, "agent:newer", expired[1].Recipient)
	assert.WithinDuration(t, newer.CreatedAt, expired[1].CreatedAt, time.Second, "created time of the newer row")

	for _, m := range []*store.Message{older, newer} {
		got, err := cs.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchFailed, got.DispatchState, "row %s is expired", m.Recipient)
		require.NotNil(t, got.DispatchFailureReason)
		assert.Equal(t, reason, *got.DispatchFailureReason, "row %s carries the TTL reason", m.Recipient)
	}
	for _, m := range []*store.Message{recent, userRow} {
		got, err := cs.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchPending, got.DispatchState, "row %s is left pending", m.Recipient)
	}

	again, err := cs.ExpireAndListStuckPendingMessages(ctx, ttlCutoff, reason)
	require.NoError(t, err)
	assert.Empty(t, again, "an already-expired row is not returned again")
}

// TestExpireAndListStuckPendingMessages_InsideWithTx checks that the method
// joins the caller's transaction instead of failing to nest one.
func TestExpireAndListStuckPendingMessages_InsideWithTx(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))
	stuck := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID,
		Sender: "user:x", Recipient: "agent:a", Msg: "body",
		CreatedAt: time.Now().Add(-25 * time.Hour),
	}
	require.NoError(t, cs.CreateMessage(ctx, stuck))

	var expired []store.ExpiredPendingMessage
	txErr := cs.WithTx(ctx, func(tx store.Store) error {
		var err error
		expired, err = tx.ExpireAndListStuckPendingMessages(ctx, time.Now().Add(-24*time.Hour), store.MessageExpiredStuckPendingReason)
		return err
	})
	require.NoError(t, txErr, "the expiry joins the caller's transaction")
	require.Len(t, expired, 1)
	assert.Equal(t, stuck.ID, expired[0].ID)

	got, err := cs.GetMessage(ctx, stuck.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, got.DispatchState, "the expiry inside WithTx is committed with it")
}

// TestExpireAndListStuckPendingMessages_OnePagePerCall checks that one call
// expires at most expirePageSize rows, oldest first, and the next call
// expires the rest, so a large backlog drains across sweeps instead of
// timing out in one transaction.
func TestExpireAndListStuckPendingMessages_OnePagePerCall(t *testing.T) {
	origPageSize := expirePageSize
	expirePageSize = 2
	t.Cleanup(func() { expirePageSize = origPageSize })

	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))
	var ids []string
	for _, age := range []time.Duration{30 * time.Hour, 29 * time.Hour, 28 * time.Hour} {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID,
			Sender: "user:x", Recipient: "agent:a", Msg: "body",
			CreatedAt: time.Now().Add(-age),
		}
		require.NoError(t, cs.CreateMessage(ctx, m))
		ids = append(ids, m.ID)
	}
	expiredIDs := func(rows []store.ExpiredPendingMessage) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}

	cutoff := time.Now().Add(-24 * time.Hour)
	first, err := cs.ExpireAndListStuckPendingMessages(ctx, cutoff, store.MessageExpiredStuckPendingReason)
	require.NoError(t, err)
	assert.Equal(t, ids[:2], expiredIDs(first), "the first call expires one page, oldest first")
	gotLast, err := cs.GetMessage(ctx, ids[2])
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchPending, gotLast.DispatchState, "the row past the page is left for the next call")

	second, err := cs.ExpireAndListStuckPendingMessages(ctx, cutoff, store.MessageExpiredStuckPendingReason)
	require.NoError(t, err)
	assert.Equal(t, ids[2:], expiredIDs(second), "the next call expires the rest")
}

// TestExpireAndListStuckPendingMessages_SkipsRowDispatchedConcurrently
// checks the compare-and-swap: a row that leaves pending after the select
// (here, dispatched by a hook just before the first expiry update) is
// neither expired nor returned.
func TestExpireAndListStuckPendingMessages_SkipsRowDispatchedConcurrently(t *testing.T) {
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	ctx := context.Background()

	proj := &store.Project{
		ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8],
		OwnerID: uuid.NewString(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))
	newMsg := func(age time.Duration) *store.Message {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID,
			Sender: "user:x", Recipient: "agent:a", Msg: "body",
			CreatedAt: time.Now().Add(-age),
		}
		require.NoError(t, cs.CreateMessage(ctx, m))
		return m
	}
	older := newMsg(30 * time.Hour)
	raced := newMsg(25 * time.Hour)

	// Before the first expiry update runs, dispatch the newer row in the same
	// transaction, as a concurrent dispatcher would after the select.
	racedUID := uuid.MustParse(raced.ID)
	fired := false
	client.Message.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			mm, ok := m.(*ent.MessageMutation)
			if ok && !fired && mm.Op().Is(ent.OpUpdate) {
				fired = true
				if err := mm.Client().Message.Update().
					Where(message.IDEQ(racedUID)).
					SetDispatchState(store.MessageDispatchDispatched).
					Exec(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, m)
		})
	})

	expired, err := cs.ExpireAndListStuckPendingMessages(ctx, time.Now().Add(-24*time.Hour), store.MessageExpiredStuckPendingReason)
	require.NoError(t, err)
	require.True(t, fired, "the hook ran inside the expiry")
	require.Len(t, expired, 1, "the row dispatched after the select is not returned")
	assert.Equal(t, older.ID, expired[0].ID)

	gotRaced, err := cs.GetMessage(ctx, raced.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, gotRaced.DispatchState, "the dispatched row is not overwritten to failed")
}
