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
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type holdStoreFixture struct {
	client    *ent.Client
	cs        *CompositeStore
	projectID string
	agentID   string
	nowMu     sync.Mutex
	now       time.Time
}

func newHoldStoreFixture(t *testing.T) *holdStoreFixture {
	t.Helper()
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)
	baseNow := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)

	f := &holdStoreFixture{
		client:    client,
		cs:        cs,
		projectID: uuid.NewString(),
		agentID:   uuid.NewString(),
		now:       baseNow,
	}
	cs.SetMessageHoldClockForTest(func() time.Time {
		f.nowMu.Lock()
		defer f.nowMu.Unlock()
		return f.now
	})

	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   f.projectID,
		Name: "Hold Test Project",
		Slug: "hold-test-" + f.projectID[:8],
	}))
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:        f.agentID,
		Slug:      "cloudrun-agent",
		Name:      "Cloud Run Agent",
		ProjectID: f.projectID,
		Phase:     "starting",
		Runtime:   "cloudrun",
	}))
	_, err := cs.SetAgentRunID(ctx, f.agentID, "run-initial", nil)
	require.NoError(t, err)
	return f
}

func (f *holdStoreFixture) advance(d time.Duration) time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	f.now = f.now.Add(d)
	return f.now
}

func (f *holdStoreFixture) currentTime() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *holdStoreFixture) createDispatchedMsg(t *testing.T, body string, createdOffset time.Duration) *store.Message {
	t.Helper()
	m := newTestMessage(uuid.NewString(), f.agentID)
	m.ProjectID = f.projectID
	m.Recipient = "agent:cloudrun-agent"
	m.Msg = body
	m.DispatchState = store.MessageDispatchDispatched
	created := f.currentTime().Add(createdOffset)
	m.CreatedAt = created
	m.DispatchedAt = &created
	require.NoError(t, f.cs.CreateMessage(context.Background(), m))
	return m
}

func (f *holdStoreFixture) stampNoSession(t *testing.T, msgIDs ...string) {
	t.Helper()
	ctx := context.Background()
	deliveryID := "deliv-" + uuid.NewString()
	res, err := f.cs.BindMessageDelivery(ctx, f.agentID, deliveryID, msgIDs, f.currentTime())
	require.NoError(t, err)
	require.Equal(t, store.DeliveryBound, res.Result)
	require.NoError(t, f.cs.UnbindMessageDeliveryWithProof(ctx, deliveryID, msgIDs, store.MessageNotReachedNoSession))
}

func TestMessageHoldStore_ProofStampAndHoldCAS(t *testing.T) {
	ctx := context.Background()

	t.Run("holds only fresh no_session proof and creates marker atomically", func(t *testing.T) {
		f := newHoldStoreFixture(t)
		m := f.createDispatchedMsg(t, "secret boot prompt", 0)

		prep, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m.ID, 100, store.HoldQueueModeAny, 0)
		require.NoError(t, err)
		assert.False(t, prep.Held)
		assert.Equal(t, "run-initial", prep.HoldLaunchID)

		// Unstamped dispatched row (e.g. exec path) cannot be held.
		held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   m.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "unstamped dispatched row must never be held")

		// Plain unbind (not_advertised) leaves no proof stamp -> still rejected.
		res, err := f.cs.BindMessageDelivery(ctx, f.agentID, "d-unadv", []string{m.ID}, f.currentTime())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, res.Result)
		require.NoError(t, f.cs.UnbindMessageDelivery(ctx, "d-unadv", []string{m.ID}))

		held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   m.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "not_advertised unbind must not allow hold")

		// Hub-stamped no_session proof -> CAS holds row and creates marker.
		f.stampNoSession(t, m.ID)
		held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   m.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.True(t, held)

		got, err := f.cs.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
		assert.Equal(t, "run-initial", got.HoldLaunchID)
		assert.Empty(t, got.NotReached, "single-use no_session proof must be consumed on HoldMessageAwaitingSession")
		assert.Nil(t, got.NotReachedAt)
		require.NotNil(t, got.HoldUntil)
		assert.Equal(t, f.currentTime().Add(10*time.Minute), *got.HoldUntil)

		// Internal hold/proof fields are json:"-" and never serialize.
		rawJSON, err := json.Marshal(got)
		require.NoError(t, err)
		assert.NotContains(t, string(rawJSON), "holdUntil")
		assert.NotContains(t, string(rawJSON), "holdLaunchId")
		assert.NotContains(t, string(rawJSON), "notReached")

		hasHold, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
		require.NoError(t, err)
		assert.True(t, hasHold)

		// M-03 & M-04: awaiting_session is neither bindable nor failed by FailUndeliveredMessage.
		bindRes, err := f.cs.BindMessageDelivery(ctx, f.agentID, "d-stale", []string{m.ID}, f.currentTime())
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryConflict, bindRes.Result)

		won, err := f.cs.FailUndeliveredMessage(ctx, m.ID, "late broker failure")
		require.NoError(t, err)
		assert.False(t, won)

		got, err = f.cs.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
	})

	t.Run("rejects stale proof, delivering/partial rows, and ineligible agent states", func(t *testing.T) {
		f := newHoldStoreFixture(t)

		// Stale proof (> 2m old).
		stale := f.createDispatchedMsg(t, "stale proof", 0)
		f.stampNoSession(t, stale.ID)
		f.advance(2*time.Minute + time.Second)

		held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   stale.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "proof older than MaxProofAge must be rejected")

		// Later bind clears a fresh proof stamp, and delivering/partial are rejected.
		ambig := f.createDispatchedMsg(t, "ambiguous", 0)
		f.stampNoSession(t, ambig.ID)
		res, err := f.cs.BindMessageDelivery(ctx, f.agentID, "d-live", []string{ambig.ID}, f.currentTime())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, res.Result)

		gotAmbig, err := f.cs.GetMessage(ctx, ambig.ID)
		require.NoError(t, err)
		assert.Empty(t, gotAmbig.NotReached, "BindMessageDelivery must clear not_reached stamp")
		assert.Nil(t, gotAmbig.NotReachedAt)

		held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   ambig.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "delivering row must never be held")

		_, err = f.cs.FinishMessageDelivery(ctx, "d-live", []string{ambig.ID}, store.MessageDispatchPartial, store.DeliveryOutcomeUnknownPartial)
		require.NoError(t, err)
		held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   ambig.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "partial row must never be held")

		// Non-awaiting_session failure clears proof stamp (R1).
		r1Msg := f.createDispatchedMsg(t, "exec fail", 0)
		f.stampNoSession(t, r1Msg.ID)
		won, err := f.cs.FailUndeliveredMessage(ctx, r1Msg.ID, "exec failed")
		require.NoError(t, err)
		assert.True(t, won)
		gotR1, err := f.cs.GetMessage(ctx, r1Msg.ID)
		require.NoError(t, err)
		assert.Empty(t, gotR1.NotReached)
		assert.Nil(t, gotR1.NotReachedAt)

		// Active AgentHold blocks HoldMessageAwaitingSession.
		heldTargetMsg := f.createDispatchedMsg(t, "held target", 0)
		f.stampNoSession(t, heldTargetMsg.ID)
		_, err = f.cs.CreateAgentHolds(ctx, []*store.AgentHold{{
			AgentID:           f.agentID,
			ProjectID:         f.projectID,
			Cause:             store.AgentHoldCauseOwnerAccessEnded,
			RootPrincipalType: "user",
			RootPrincipalID:   uuid.NewString(),
			Trigger:           store.MembershipLossTriggerMemberRemove,
			ActorKind:         "system",
			ActorID:           "test",
		}})
		require.NoError(t, err)

		held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   heldTargetMsg.ID,
			AgentID:     f.agentID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		assert.False(t, held, "agent under active AgentHold must not enter awaiting_session")
	})
}

func TestMessageHoldStore_PrepareOrHoldAndCap(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// Message 1 enters hold via broker report; cap = 3.
	m1 := f.createDispatchedMsg(t, "m1", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 3, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m1.ID)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m1.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     3,
	})
	require.NoError(t, err)
	require.True(t, held)

	f.advance(10 * time.Second)

	// M-01: Messages 2 and 3 arrive while marker exists -> held pre-dispatch with marker's hold_until.
	m2 := f.createDispatchedMsg(t, "m2", 0)
	res2, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 3, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	assert.True(t, res2.Held)

	m3 := f.createDispatchedMsg(t, "m3", time.Millisecond)
	res3, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m3.ID, 3, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	assert.True(t, res3.Held)

	// 4th message exceeds MaxHeld=3 -> PrepareOrHoldMessage and
	// HoldMessageAwaitingSession both reject with store.ErrMessageHoldCapReached.
	m4 := f.createDispatchedMsg(t, "m4-over-cap", 2*time.Millisecond)
	res4, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m4.ID, 3, store.HoldQueueModeAny, 0)
	require.ErrorIs(t, err, store.ErrMessageHoldCapReached)
	assert.False(t, res4.Held)

	f.stampNoSession(t, m4.ID)
	held4, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m4.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     3,
	})
	require.ErrorIs(t, err, store.ErrMessageHoldCapReached)
	assert.False(t, held4, "HoldMessageAwaitingSession must enforce per-agent cap")

	// Claim all 3 held rows: returned in creation order, marker deleted in same tx.
	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 3)
	assert.Equal(t, []string{m1.ID, m2.ID, m3.ID}, []string{claimed[0].ID, claimed[1].ID, claimed[2].ID})

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker, "marker must be deleted when final held batch is claimed")
}

func TestMessageHoldStore_COALESCENeverExtendsHoldUntil(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	start := f.currentTime()
	wantHoldUntil := start.Add(10 * time.Minute)

	m := f.createDispatchedMsg(t, "flapping session", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m.ID)

	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held)

	// 4 minutes later: claim row, hit transient authz lookup error -> ReholdClaimedMessage (M-11 / R3).
	f.advance(4 * time.Minute)
	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.NotNil(t, claimed[0].HoldUntil)
	assert.Equal(t, wantHoldUntil, *claimed[0].HoldUntil)

	reheld, err := f.cs.ReholdClaimedMessage(ctx, f.agentID, m.ID, 100)
	require.NoError(t, err)
	assert.True(t, reheld)

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasMarker, "ReholdClaimedMessage must restore marker")

	// 3 minutes later (T+7m): claim again, dispatch, session drops -> new no_session proof and HoldMessageAwaitingSession.
	f.advance(3 * time.Minute)
	claimed, err = f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	f.stampNoSession(t, m.ID)
	held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held)

	got, err := f.cs.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	require.NotNil(t, got.HoldUntil)
	assert.Equal(t, wantHoldUntil, *got.HoldUntil, "re-hold must preserve original hold_until via COALESCE")

	// Advance past original 10m bound (T+10m+1s): claim returns nothing, re-hold refused, sweep expires it.
	f.advance(3*time.Minute + time.Second)
	claimedAfterDeadline, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	assert.Empty(t, claimedAfterDeadline)

	expired, err := f.cs.ExpireHeldMessagesPastDeadline(ctx, "agent session did not connect", 100)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, m.ID, expired[0].ID)

	hasMarker, err = f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker)
}

// TestMessageHoldStore_ConcurrentClaimWithReadWriteInterceptor verifies M-08 /
// AC A2-4 / A2-S7: three concurrent ClaimHeldMessages callers (two admission
// triggers plus the 30s sweep) paused by an Ent query interceptor right after
// reading the same candidate rows and released simultaneously claim each row
// at most once.
func TestMessageHoldStore_ConcurrentClaimWithReadWriteInterceptor(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	const totalRows = 20
	wantIDs := make([]string, totalRows)
	for i := 0; i < totalRows; i++ {
		m := f.createDispatchedMsg(t, "msg", time.Duration(i)*time.Millisecond)
		wantIDs[i] = m.ID
		if i == 0 {
			_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			f.stampNoSession(t, m.ID)
			held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
				MessageID:   m.ID,
				AgentID:     f.agentID,
				MaxProofAge: 2 * time.Minute,
				HoldTTL:     10 * time.Minute,
				MaxHeld:     100,
			})
			require.NoError(t, err)
			require.True(t, held)
		} else {
			res, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			require.True(t, res.Held)
		}
	}

	type pauseFlagKey struct{}
	const callers = 3
	var arrived atomic.Int32
	allRead := make(chan struct{})
	release := make(chan struct{})

	f.client.Message.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(qCtx context.Context, query ent.Query) (ent.Value, error) {
			val, err := next.Query(qCtx, query)
			if flag, ok := qCtx.Value(pauseFlagKey{}).(*atomic.Bool); ok && flag.CompareAndSwap(false, true) {
				if arrived.Add(1) == callers {
					close(allRead)
				}
				<-release
			}
			return val, err
		})
	}))

	var wg sync.WaitGroup
	results := make([][]store.Message, callers)
	errs := make([]error, callers)

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var once atomic.Bool
			pCtx := context.WithValue(ctx, pauseFlagKey{}, &once)
			results[idx], errs[idx] = f.cs.ClaimHeldMessages(pCtx, f.agentID, 64)
		}(i)
	}

	<-allRead
	close(release)
	wg.Wait()

	seen := make(map[string]int, totalRows)
	totalClaimed := 0
	for i := 0; i < callers; i++ {
		require.NoError(t, errs[i])
		for _, m := range results[i] {
			seen[m.ID]++
			totalClaimed++
		}
	}
	assert.Equal(t, totalRows, totalClaimed, "every held row must be claimed exactly once across all concurrent callers")
	for _, id := range wantIDs {
		assert.Equal(t, 1, seen[id], "row %s claimed %d times", id, seen[id])
	}

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker)
}

// TestMessageHoldStore_InterleavingPrepareAndClaim exercises M-02: new sends
// calling PrepareOrHoldMessage interleaved with ClaimHeldMessages batches.
func TestMessageHoldStore_InterleavingPrepareAndClaim(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	seed := f.createDispatchedMsg(t, "seed", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, seed.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, seed.ID)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   seed.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held)

	const dynamicSends = 25
	directDispatched := make(map[string]bool)
	var directMu sync.Mutex
	var claimedIDs []string
	var claimedMu sync.Mutex

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < dynamicSends; i++ {
			m := f.createDispatchedMsg(t, "dyn", time.Duration(i+1)*time.Millisecond)
			res, pErr := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, pErr)
			if !res.Held {
				directMu.Lock()
				directDispatched[m.ID] = true
				directMu.Unlock()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < dynamicSends; i++ {
			batch, cErr := f.cs.ClaimHeldMessages(ctx, f.agentID, 5)
			require.NoError(t, cErr)
			claimedMu.Lock()
			for _, m := range batch {
				claimedIDs = append(claimedIDs, m.ID)
			}
			claimedMu.Unlock()
		}
	}()
	wg.Wait()

	// Drain any remaining held rows after writers finish.
	rest, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 100)
	require.NoError(t, err)
	for _, m := range rest {
		claimedIDs = append(claimedIDs, m.ID)
	}

	seen := make(map[string]int)
	for _, id := range claimedIDs {
		seen[id]++
		assert.False(t, directDispatched[id], "row %s was both held-claimed and directly dispatched", id)
	}
	for id := range directDispatched {
		seen[id]++
	}
	assert.Equal(t, 1+dynamicSends, len(seen), "every message must be accounted for exactly once")
	for id, count := range seen {
		assert.Equal(t, 1, count, "row %s accounted %d times", id, count)
	}

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker)
}

// TestMessageHoldStore_ExpiryAndSweepsIgnoreAwaitingSession covers M-06, M-10,
// M-13, AC A2-5, AC A2-9, and verifies partial index usage on SQLite.
func TestMessageHoldStore_ExpiryAndSweepsIgnoreAwaitingSession(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	mHeld := f.createDispatchedMsg(t, "held", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, mHeld.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mHeld.ID)
	ok, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mHeld.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, ok)

	mDelivering := f.createDispatchedMsg(t, "delivering", time.Millisecond)
	bindRes, err := f.cs.BindMessageDelivery(ctx, f.agentID, "d-keep", []string{mDelivering.ID}, f.currentTime())
	require.NoError(t, err)
	require.Equal(t, store.DeliveryBound, bindRes.Result)

	// M-13 / AC A2-9: stuck-pending sweep and stale-delivery sweep ignore awaiting_session.
	farFuture := f.currentTime().Add(48 * time.Hour)
	cnt, err := f.cs.CountStuckPendingMessages(ctx, farFuture)
	require.NoError(t, err)
	assert.Zero(t, cnt)

	expPending, err := f.cs.ExpireAndListStuckPendingMessages(ctx, farFuture, "expired pending")
	require.NoError(t, err)
	assert.Empty(t, expPending)

	sweptDelivering, err := f.cs.SweepStaleDeliveries(ctx, f.currentTime().Add(-time.Minute), store.DeliveryOutcomeUnknownPartial)
	require.NoError(t, err)
	assert.Zero(t, sweptDelivering)

	// Verify partial indexes exist with expected key columns on both SQLite and Postgres;
	// check the partial WHERE predicate in pg_indexes on Postgres and EXPLAIN QUERY PLAN
	// index usage on SQLite.
	assert.Equal(t, []string{"recipient_id", "created", "id"},
		messageIndexColumns(t, f.client, "message_awaiting_session_recipient_created_id"))
	assert.Equal(t, []string{"created", "id"},
		messageIndexColumns(t, f.client, "message_awaiting_session_created_id"))
	if f.client.Driver().Dialect() == dialect.Postgres {
		var rows entsql.Rows
		require.NoError(t, f.client.Driver().Query(ctx,
			`SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'messages' AND indexname IN ('message_awaiting_session_recipient_created_id', 'message_awaiting_session_created_id') ORDER BY indexname`,
			[]any{}, &rows))
		var defs []string
		for rows.Next() {
			var def string
			require.NoError(t, rows.Scan(&def))
			defs = append(defs, def)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Len(t, defs, 2)
		for _, def := range defs {
			assert.Regexp(t, `WHERE .*dispatch_state.*'awaiting_session'`, def, "expected partial WHERE predicate on Postgres index, got: %s", def)
		}
	} else {
		var rows entsql.Rows
		require.NoError(t, f.client.Driver().Query(ctx,
			"EXPLAIN QUERY PLAN SELECT id FROM messages WHERE dispatch_state = 'awaiting_session' AND recipient_id = ? ORDER BY created, id LIMIT 64",
			[]any{f.agentID}, &rows))
		var plans []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			plans = append(plans, detail)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.True(t, strings.Contains(strings.Join(plans, " "), "message_awaiting_session"),
			"expected partial index in query plan, got: %v", plans)
	}

	// M-10: ExpireHeldMessagesForAgent fails held rows, deletes marker, leaves delivering row untouched.
	expired, err := f.cs.ExpireHeldMessagesForAgent(ctx, f.agentID, "agent stopped")
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, mHeld.ID, expired[0].ID)

	gotHeld, err := f.cs.GetMessage(ctx, mHeld.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, gotHeld.DispatchState)
	require.NotNil(t, gotHeld.DispatchFailureReason)
	assert.Equal(t, "agent stopped", *gotHeld.DispatchFailureReason)

	gotDeliv, err := f.cs.GetMessage(ctx, mDelivering.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDelivering, gotDeliv.DispatchState)

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker)
}

func TestMessageHoldStore_RedriveLeaseExclusivityAndExpiry(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// No marker -> AcquireAgentRedriveLease returns false.
	ok, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-a", time.Minute)
	require.NoError(t, err)
	assert.False(t, ok)

	m1 := f.createDispatchedMsg(t, "lease-1", 0)
	m2 := f.createDispatchedMsg(t, "lease-2", time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m1.ID)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m1.ID, AgentID: f.agentID, MaxProofAge: 2 * time.Minute, HoldTTL: 10 * time.Minute, MaxHeld: 100,
	})
	require.NoError(t, err)
	require.True(t, held)
	res2, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	require.True(t, res2.Held)

	// Replica A acquires the lease; Replica B is refused at both Acquire and Claim.
	ok, err = f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-a", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)

	okB, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-b", time.Minute)
	require.NoError(t, err)
	assert.False(t, okB, "competing replica must not acquire unexpired lease")

	stolen, err := f.cs.ClaimHeldMessages(store.WithRedriveLeaseOwner(ctx, "replica-b"), f.agentID, 64)
	require.NoError(t, err)
	assert.Empty(t, stolen, "non-owner must not claim rows while lease is active")

	unleased, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	assert.Empty(t, unleased, "unleased caller must not claim rows while lease is active")

	// Replica A claims batch 1 (1 row), renews lease, then claims final row.
	ctxA := store.WithRedriveLeaseOwner(ctx, "replica-a")
	batch1, err := f.cs.ClaimHeldMessages(ctxA, f.agentID, 1)
	require.NoError(t, err)
	require.Len(t, batch1, 1)
	assert.Equal(t, m1.ID, batch1[0].ID)

	f.advance(30 * time.Second)
	renewed, err := f.cs.RenewAgentRedriveLease(ctx, f.agentID, "replica-a", time.Minute)
	require.NoError(t, err)
	require.True(t, renewed)

	// Past original 1m TTL (now T+70s), renewed lease keeps blocking Replica B.
	f.advance(40 * time.Second)
	okB, err = f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-b", time.Minute)
	require.NoError(t, err)
	assert.False(t, okB)

	batch2, err := f.cs.ClaimHeldMessages(ctxA, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, batch2, 1)
	assert.Equal(t, m2.ID, batch2[0].ID)

	// Marker stays present while Replica A still holds the lease (so live sends
	// arriving mid-drain queue behind batch 2 instead of overtaking it), and is
	// deleted once ReleaseAgentRedriveLease runs with zero awaiting_session rows.
	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasMarker, "leased marker stays alive until drain releases lease")

	require.NoError(t, f.cs.ReleaseAgentRedriveLease(ctx, f.agentID, "replica-a"))
	hasMarker, err = f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker, "releasing lease with 0 held rows must delete marker")

	// Lease expiry takeover: if Replica A stalls past TTL, Replica B can take over.
	m3 := f.createDispatchedMsg(t, "lease-3", 2*time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, m3.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m3.ID)
	held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m3.ID, AgentID: f.agentID, MaxProofAge: 2 * time.Minute, HoldTTL: 10 * time.Minute, MaxHeld: 100,
	})
	require.NoError(t, err)
	require.True(t, held)

	ok, err = f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, ok)

	f.advance(31 * time.Second)
	okB, err = f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-b", time.Minute)
	require.NoError(t, err)
	require.True(t, okB, "expired lease must allow replica B takeover")

	renewStaleA, err := f.cs.RenewAgentRedriveLease(ctx, f.agentID, "replica-a", time.Minute)
	require.NoError(t, err)
	assert.False(t, renewStaleA, "superseded owner must not renew lease")

	staleClaimA, err := f.cs.ClaimHeldMessages(ctxA, f.agentID, 64)
	require.NoError(t, err)
	assert.Empty(t, staleClaimA, "superseded owner must not claim rows")

	claimedB, err := f.cs.ClaimHeldMessages(store.WithRedriveLeaseOwner(ctx, "replica-b"), f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimedB, 1)
	assert.Equal(t, m3.ID, claimedB[0].ID)
	require.NoError(t, f.cs.ReleaseAgentRedriveLease(ctx, f.agentID, "replica-b"))
}

func TestMessageHoldStore_ConcurrentCapNeverExceedsMaxHeld(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	const maxHeld = 10
	const totalSenders = 32

	msgs := make([]*store.Message, totalSenders)
	for i := 0; i < totalSenders; i++ {
		msgs[i] = f.createDispatchedMsg(t, "cap-race", time.Duration(i)*time.Millisecond)
		if i%2 == 0 {
			_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, msgs[i].ID, maxHeld, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			f.stampNoSession(t, msgs[i].ID)
		}
	}

	// Seed the first held row so both PrepareOrHoldMessage and HoldMessageAwaitingSession
	// race concurrently against maxHeld.
	held0, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: msgs[0].ID, AgentID: f.agentID, MaxProofAge: 2 * time.Minute, HoldTTL: 10 * time.Minute, MaxHeld: maxHeld,
	})
	require.NoError(t, err)
	require.True(t, held0)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var admitted atomic.Int32
	admitted.Store(1)
	for i := 1; i < totalSenders; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				ok, hErr := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
					MessageID: msgs[i].ID, AgentID: f.agentID, MaxProofAge: 2 * time.Minute, HoldTTL: 10 * time.Minute, MaxHeld: maxHeld,
				})
				if hErr != nil {
					assert.ErrorIs(t, hErr, store.ErrMessageHoldCapReached)
				}
				if ok {
					admitted.Add(1)
				}
			} else {
				res, pErr := f.cs.PrepareOrHoldMessage(ctx, f.agentID, msgs[i].ID, maxHeld, store.HoldQueueModeAny, 0)
				if pErr != nil {
					assert.ErrorIs(t, pErr, store.ErrMessageHoldCapReached)
				}
				if res.Held {
					admitted.Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(maxHeld), admitted.Load(), "concurrent callers must admit exactly maxHeld rows")
	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 100)
	require.NoError(t, err)
	assert.Len(t, claimed, maxHeld)
}

func TestMessageHoldStore_ScheduledEventIDRoundTripAndJSONOmission(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	evtID := uuid.NewString()
	m := &store.Message{
		ID:               uuid.NewString(),
		ProjectID:        f.projectID,
		Sender:           "scheduler",
		SenderID:         "SCHEDULER",
		Recipient:        "agent:target",
		RecipientID:      f.agentID,
		AgentID:          f.agentID,
		Msg:              "scheduled body",
		Type:             "system",
		DispatchState:    store.MessageDispatchDispatched,
		ScheduledEventID: evtID,
		CreatedAt:        f.currentTime(),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, m))

	got, err := f.cs.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, evtID, got.ScheduledEventID)

	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), evtID, "ScheduledEventID must be omitted from JSON")
}

// TestMessageHoldStore_LaterEpisodeExtendsMarkerHoldUntil verifies RV3-O1:
// when a second hold episode holds (or re-holds) a fresh row with a later
// hold_until while an earlier marker still exists, the marker's hold_until
// advances to the max across remaining awaiting_session rows so new sends keep
// queueing behind unexpired held rows even after the first episode's bound
// passes, while individual rows keep their own COALESCE(hold_until, now+10m).
func TestMessageHoldStore_LaterEpisodeExtendsMarkerHoldUntil(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	start := f.currentTime()
	ep1Bound := start.Add(10 * time.Minute)

	// Episode 1 at T=0: m1 held until T+10m; m2 created before marker (HoldUntil nil)
	// so it represents an in-flight/cap-bypassed message from a later drop at T+6m.
	m2 := f.createDispatchedMsg(t, "ep2-fresh", 0)
	m1 := f.createDispatchedMsg(t, "ep1", time.Millisecond)
	f.stampNoSession(t, m1.ID)
	held1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m1.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held1)

	// Episode 2 at T+6m while marker from Episode 1 still exists: m2 gets a
	// fresh no_session proof and holds until T+16m.
	f.advance(6 * time.Minute)
	ep2Bound := f.currentTime().Add(10 * time.Minute)
	f.stampNoSession(t, m2.ID)
	held2, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m2.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held2)

	// Individual row bounds: m1 keeps T+10m (COALESCE), m2 gets T+16m.
	got1, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	require.NotNil(t, got1.HoldUntil)
	assert.True(t, got1.HoldUntil.Equal(ep1Bound), "m1 must keep its original T+10m bound")

	got2, err := f.cs.GetMessage(ctx, m2.ID)
	require.NoError(t, err)
	require.NotNil(t, got2.HoldUntil)
	assert.True(t, got2.HoldUntil.Equal(ep2Bound), "m2 must get T+16m bound")

	// Advance to T+11m (past Episode 1's T+10m bound, still within Episode 2's T+16m bound).
	f.advance(5 * time.Minute)

	// New send m3 at T+11m MUST still queue behind m2 because marker.HoldUntil extended to T+16m!
	m3 := f.createDispatchedMsg(t, "ep2-queued-after-ep1-deadline", 2*time.Millisecond)
	res3, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m3.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	require.True(t, res3.Held, "new send must keep queueing behind m2 after Episode 1 deadline passed")
	require.NotNil(t, res3.HoldUntil)
	assert.True(t, res3.HoldUntil.Equal(ep2Bound), "queued row must inherit the extended Episode 2 marker bound")

	// ExpireHeldMessagesPastDeadlineForAgent expires ONLY m1 (past T+10m) and keeps m2 + m3 + marker.
	expired, err := f.cs.ExpireHeldMessagesPastDeadlineForAgent(ctx, f.agentID, "agent session did not connect")
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, m1.ID, expired[0].ID)

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasMarker, "marker must remain for unexpired Episode 2 rows")

	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	assert.Equal(t, []string{m2.ID, m3.ID}, []string{claimed[0].ID, claimed[1].ID})
}

func TestMessageHoldStore_HoldTimestampsNormalizedToUTC(t *testing.T) {
	// 1. Direct mapper check: pgx scans PostgreSQL timestamptz columns in
	// time.Local (non-UTC Location). Verify entMessageToStore normalizes
	// HoldUntil and NotReachedAt to time.UTC even when running on SQLite.
	nonUTC := time.FixedZone("pgx-local", -7*3600)
	localHold := time.Date(2026, 11, 15, 0, 10, 0, 0, time.UTC).In(nonUTC)
	localProof := time.Date(2026, 11, 15, 0, 0, 30, 0, time.UTC).In(nonUTC)
	mapped := entMessageToStore(&ent.Message{
		ID:           uuid.New(),
		ProjectID:    uuid.New(),
		HoldUntil:    &localHold,
		NotReachedAt: &localProof,
	})
	require.NotNil(t, mapped.HoldUntil)
	require.NotNil(t, mapped.NotReachedAt)
	assert.Equal(t, time.UTC, mapped.HoldUntil.Location(), "HoldUntil must normalize to time.UTC")
	assert.Equal(t, time.Date(2026, 11, 15, 0, 10, 0, 0, time.UTC), *mapped.HoldUntil)
	assert.Equal(t, time.UTC, mapped.NotReachedAt.Location(), "NotReachedAt must normalize to time.UTC")
	assert.Equal(t, time.Date(2026, 11, 15, 0, 0, 30, 0, time.UTC), *mapped.NotReachedAt)

	// 2. Round-trip store check across HoldMessageAwaitingSession,
	// PrepareOrHoldMessage, GetMessage, and ClaimHeldMessages.
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	wantHoldUntil := f.currentTime().Add(10 * time.Minute)

	m1 := f.createDispatchedMsg(t, "utc-1", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m1.ID)

	gotProof, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	require.NotNil(t, gotProof.NotReachedAt)
	assert.Equal(t, time.UTC, gotProof.NotReachedAt.Location())

	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m1.ID, AgentID: f.agentID, MaxProofAge: 2 * time.Minute, HoldTTL: 10 * time.Minute, MaxHeld: 100,
	})
	require.NoError(t, err)
	require.True(t, held)

	m2 := f.createDispatchedMsg(t, "utc-2", time.Millisecond)
	prep2, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	require.True(t, prep2.Held)
	require.NotNil(t, prep2.HoldUntil)
	assert.Equal(t, time.UTC, prep2.HoldUntil.Location())
	assert.Equal(t, wantHoldUntil, *prep2.HoldUntil)

	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	for _, cm := range claimed {
		require.NotNil(t, cm.HoldUntil)
		assert.Equal(t, time.UTC, cm.HoldUntil.Location())
		assert.Equal(t, wantHoldUntil, *cm.HoldUntil)
	}
}

// TestMessageHold_ReadyKind_LifecycleAndMultiReplicaLease verifies Phase 2A
// hold_kind=ready store semantics (ptone/scion#10319):
//   - HoldMessageAwaitingSession with HoldKind="ready" holds both pending and
//     dispatched rows without requiring a Conduit no_session proof, stamping
//     hold_launch_id from the agent's RunID when unset.
//   - ClaimHeldMessages hold-kind filtering isolates kind=ready from kind=session rows.
//   - ExpireHeldMessagesPastDeadline uses "agent did not become ready" for
//     kind=ready rows and preserves "agent session did not connect" for NULL.
//   - Two concurrent replicas racing on the redrive lease claim kind=ready rows
//     exactly once.
func TestMessageHold_ReadyKind_LifecycleAndMultiReplicaLease(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// 1. Hold a pending row with HoldKind=ready (wake timeout path, no proof).
	mPending := newTestMessage(uuid.NewString(), f.agentID)
	mPending.ProjectID = f.projectID
	mPending.Recipient = "agent:cloudrun-agent"
	mPending.Msg = "ready-pending"
	mPending.DispatchState = store.MessageDispatchPending
	mPending.CreatedAt = f.currentTime()
	require.NoError(t, f.cs.CreateMessage(ctx, mPending))
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: mPending.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held, "kind=ready must hold a pending row without no_session proof")

	got, err := f.cs.GetMessage(ctx, mPending.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, got.HoldKind)
	assert.Equal(t, "run-initial", got.HoldLaunchID, "hold_launch_id must be stamped from agent RunID")

	// 2. Hold a dispatched row with HoldKind=session (with proof) alongside it.
	mSession := f.createDispatchedMsg(t, "session-dispatched", time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, mSession.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mSession.ID)
	heldSess, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSession.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess)

	// 3. Kind-filtered claim: claiming only ready returns only mPending and
	// leaves mSession untouched; claiming only session returns only mSession
	// and leaves a ready row untouched. Race two concurrent replicas on the
	// redrive lease for kind=ready to verify exactly-once claim.
	var (
		wg             sync.WaitGroup
		claimedByOwner [2][]store.Message
	)
	owners := [2]string{"replica-ready-a", "replica-ready-b"}
	for idx, owner := range owners {
		wg.Add(1)
		go func(i int, own string) {
			defer wg.Done()
			acq, aErr := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, own, time.Minute)
			if aErr != nil || !acq {
				return
			}
			defer func() { _ = f.cs.ReleaseAgentRedriveLease(ctx, f.agentID, own) }()
			cCtx := store.WithRedriveLeaseOwner(ctx, own)
			rows, cErr := f.cs.ClaimHeldMessages(cCtx, f.agentID, 64, store.MessageHoldKindReady)
			if cErr == nil {
				claimedByOwner[i] = rows
			}
		}(idx, owner)
	}
	wg.Wait()

	totalReady := len(claimedByOwner[0]) + len(claimedByOwner[1])
	require.Equal(t, 1, totalReady, "concurrent replicas must claim kind=ready row exactly once")
	var readyRow store.Message
	if len(claimedByOwner[0]) == 1 {
		readyRow = claimedByOwner[0][0]
	} else {
		readyRow = claimedByOwner[1][0]
	}
	assert.Equal(t, mPending.ID, readyRow.ID)
	assert.Equal(t, store.MessageHoldKindReady, readyRow.HoldKind)

	// mSession must still be awaiting_session (untouched by kind=ready claim).
	gotSess, err := f.cs.GetMessage(ctx, mSession.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotSess.DispatchState)
	assert.Equal(t, store.MessageHoldKindSession, gotSess.HoldKind)

	// Seed a second ready row alongside mSession and verify session-only claim
	// returns only mSession while leaving the ready row held.
	mReadyStay := f.createDispatchedMsg(t, "ready-stays-held", 2*time.Millisecond)
	heldStay, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: mReadyStay.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, heldStay)

	claimedSess, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 64, store.MessageHoldKindSession)
	require.NoError(t, err)
	require.Len(t, claimedSess, 1)
	assert.Equal(t, mSession.ID, claimedSess[0].ID)

	gotReadyStay, err := f.cs.GetMessage(ctx, mReadyStay.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotReadyStay.DispatchState)

	// Kind-filtered expiry: expiring session-only rows fails only session rows
	// and leaves mReadyStay and the hold marker intact.
	mSessionExpireNow := f.createDispatchedMsg(t, "session-expire-by-kind", 3*time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, mSessionExpireNow.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mSessionExpireNow.ID)
	heldSess2, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSessionExpireNow.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess2)

	expSessOnly, err := f.cs.ExpireHeldMessagesForAgent(ctx, f.agentID, "agent cannot receive messages over conduit", store.MessageHoldKindSession)
	require.NoError(t, err)
	require.Len(t, expSessOnly, 1)
	assert.Equal(t, mSessionExpireNow.ID, expSessOnly[0].ID)

	gotReadyAfterSessExp, err := f.cs.GetMessage(ctx, mReadyStay.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotReadyAfterSessExp.DispatchState)
	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasMarker, "hold marker must remain while ready row is still held")

	// 4. Past-deadline expiry differentiates kind=ready vs kind=session failure reasons.
	mSessionDeadline := f.createDispatchedMsg(t, "session-deadline", 4*time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, mSessionDeadline.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mSessionDeadline.ID)
	heldSess3, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSessionDeadline.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess3)

	f.advance(11 * time.Minute)
	expired, err := f.cs.ExpireHeldMessagesPastDeadline(ctx, "agent session did not connect", 100)
	require.NoError(t, err)
	require.Len(t, expired, 2)

	reasons := make(map[string]string, len(expired))
	for _, m := range expired {
		require.NotNil(t, m.DispatchFailureReason)
		reasons[m.ID] = *m.DispatchFailureReason
	}
	assert.Equal(t, "agent session did not connect", reasons[mSessionDeadline.ID])
	assert.Equal(t, store.MessageHoldFailReasonReadyTimeout, reasons[mReadyStay.ID])
}

// TestMessageHold_PrepareOrHoldReadyOnly_DrainAndSessionIsolation verifies:
//   - PrepareOrHoldMessage with MessageHoldKindReady does not queue behind a
//     session-only marker (hold_kind="") that exec redrive cannot claim.
//   - PrepareOrHoldMessage with MessageHoldKindReady queues with hold_kind="ready"
//     when a ready-kind row is held OR while an active redrive lease has drained
//     held_count to 0 (preventing stranding as NULL during an active drain).
//   - store.Message.HoldKind is excluded from JSON marshaling (json:"-").
func TestMessageHold_PrepareOrHoldReadyOnly_DrainAndSessionIsolation(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// 1. Seed a session-only hold marker (hold_kind="").
	mSess := f.createDispatchedMsg(t, "session-only", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, mSess.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mSess.ID)
	heldSess, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSess.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess)

	// Exec-path caller (readyOnly) must NOT queue behind a session-only marker.
	mExecLive := f.createDispatchedMsg(t, "exec-live", time.Millisecond)
	prepExec, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, mExecLive.ID, 100, store.HoldQueueModeReadyOnly, 0)
	require.NoError(t, err)
	assert.False(t, prepExec.Held, "exec-path send must not queue behind a session-only hold marker")

	// Clear the session row so we can test ready-kind drain.
	_, err = f.cs.ExpireHeldMessagesForAgent(ctx, f.agentID, "cleanup", store.MessageHoldKindSession)
	require.NoError(t, err)

	// 2. Seed a ready-kind row, acquire the redrive lease, and claim it so
	// held_count == 0 while the lease is active (mid-drain window).
	mReady1 := f.createDispatchedMsg(t, "ready-1", 2*time.Millisecond)
	heldReady1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: mReady1.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, heldReady1)

	// Verify HoldKind is never serialized into JSON.
	gotReady1, err := f.cs.GetMessage(ctx, mReady1.ID)
	require.NoError(t, err)
	require.Equal(t, store.MessageHoldKindReady, gotReady1.HoldKind)
	rawJSON, err := json.Marshal(gotReady1)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "holdKind")

	acquired, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "owner-drain", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)

	claimCtx := store.WithRedriveLeaseOwner(ctx, "owner-drain")
	claimed1, err := f.cs.ClaimHeldMessages(claimCtx, f.agentID, 10, store.MessageHoldKindReady)
	require.NoError(t, err)
	require.Len(t, claimed1, 1)

	// Now held_count == 0 while the redrive lease is still active.
	// A live exec-path send arriving now must queue with hold_kind="ready".
	mReady2 := f.createDispatchedMsg(t, "ready-2-during-drain", 3*time.Millisecond)
	prepDrain, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, mReady2.ID, 100, store.HoldQueueModeReadyOnly, 0)
	require.NoError(t, err)
	assert.True(t, prepDrain.Held, "exec-path send arriving during active drain must be queued")
	assert.Equal(t, store.MessageHoldKindReady, prepDrain.HoldKind, "queued send during active drain must have hold_kind=ready")

	gotReady2, err := f.cs.GetMessage(ctx, mReady2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotReady2.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, gotReady2.HoldKind)

	// The same drain pass (or next pass) claims mReady2 with kind=ready.
	claimed2, err := f.cs.ClaimHeldMessages(claimCtx, f.agentID, 10, store.MessageHoldKindReady)
	require.NoError(t, err)
	require.Len(t, claimed2, 1)
	assert.Equal(t, mReady2.ID, claimed2[0].ID)
	require.NoError(t, f.cs.ReleaseAgentRedriveLease(ctx, f.agentID, "owner-drain"))
}

// TestMessageHold_PrepareOrHoldSessionBranch_ClearsStaleReadyHoldKind verifies
// that a row previously held with hold_kind="ready", claimed to dispatched, and
// later re-queued behind a session-only marker via PrepareOrHoldMessage resets
// hold_kind to NULL (session) instead of retaining stale "ready".
func TestMessageHold_PrepareOrHoldSessionBranch_ClearsStaleReadyHoldKind(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// 1. Hold m1 with hold_kind="ready", then claim it so it moves to dispatched
	// while retaining hold_kind="ready" in the column.
	m1 := f.createDispatchedMsg(t, "was-ready-then-session", 0)
	heldReady, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m1.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, heldReady)

	acquired, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "owner-1", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	claimed, err := f.cs.ClaimHeldMessages(store.WithRedriveLeaseOwner(ctx, "owner-1"), f.agentID, 10, store.MessageHoldKindReady)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.NoError(t, f.cs.ReleaseAgentRedriveLease(ctx, f.agentID, "owner-1"))

	// 2. Create a session-only hold marker on the agent.
	mSess := f.createDispatchedMsg(t, "session-marker-seed", time.Millisecond)
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, mSess.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, mSess.ID)
	heldSess, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   mSess.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, heldSess)

	// 3. Re-enter m1 into the session hold via PrepareOrHoldMessage: hold_kind must be cleared to "".
	prep, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	assert.True(t, prep.Held)
	assert.Equal(t, store.MessageHoldKindSession, prep.HoldKind)

	got, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, got.DispatchState)
	assert.Equal(t, store.MessageHoldKindSession, got.HoldKind, "re-entering session hold via PrepareOrHoldMessage must clear stale hold_kind=ready")
}

// TestMessageHold_PrepareOrHoldMessage_RejectsExpiredExistingHoldUntil verifies
// D4a (ptone/scion#10724): PrepareOrHoldMessage must not admit a message whose
// existing hold_until <= now into awaiting_session even when the agent's hold
// marker has a later HoldUntil > now.
func TestMessageHold_PrepareOrHoldMessage_RejectsExpiredExistingHoldUntil(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
	}{
		{name: "exact_boundary", advance: time.Minute},
		{name: "strictly_past", advance: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newHoldStoreFixture(t)

			// 1. Hold m1 with a 1m deadline, then claim it back to dispatched (retaining hold_until = T0+1m).
			m1 := f.createDispatchedMsg(t, "expired-hold-row", 0)
			_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 0, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			f.stampNoSession(t, m1.ID)
			held1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
				MessageID:   m1.ID,
				AgentID:     f.agentID,
				MaxProofAge: 2 * time.Minute,
				HoldTTL:     time.Minute,
				MaxHeld:     100,
			})
			require.NoError(t, err)
			require.True(t, held1)

			claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 10)
			require.NoError(t, err)
			require.Len(t, claimed, 1)
			require.Equal(t, m1.ID, claimed[0].ID)

			// 2. Advance to or past m1's hold_until, then seed an active hold marker via m2 (HoldUntil = now+10m).
			f.advance(tc.advance)
			m2 := f.createDispatchedMsg(t, "active-marker-row", time.Millisecond)
			_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 0, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			f.stampNoSession(t, m2.ID)
			held2, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
				MessageID:   m2.ID,
				AgentID:     f.agentID,
				MaxProofAge: 2 * time.Minute,
				HoldTTL:     10 * time.Minute,
				MaxHeld:     100,
			})
			require.NoError(t, err)
			require.True(t, held2)

			// 3. PrepareOrHoldMessage on m1 must NOT re-admit it to awaiting_session because m1.hold_until <= now.
			prep, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			assert.False(t, prep.Held, "PrepareOrHoldMessage must not admit a row whose existing hold_until <= now")

			got, err := f.cs.GetMessage(ctx, m1.ID)
			require.NoError(t, err)
			assert.Equal(t, store.MessageDispatchDispatched, got.DispatchState, "expired-hold row must remain dispatched")
		})
	}
}

// TestMessageHold_PrepareOrHoldMessage_DoesNotOverwriteHoldLaunchIDOnAwaitingSession
// verifies D4b (ptone/scion#10724): the non-held fallthrough in
// PrepareOrHoldMessage must not overwrite hold_launch_id on a row that is
// already in awaiting_session (or already bound to a delivery_id), preserving
// the launch-incarnation check after an agent restart.
func TestMessageHold_PrepareOrHoldMessage_DoesNotOverwriteHoldLaunchIDOnAwaitingSession(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// 1. Hold m1 under run-initial.
	m1 := f.createDispatchedMsg(t, "held-before-restart", 0)
	_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	f.stampNoSession(t, m1.ID)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:   m1.ID,
		AgentID:     f.agentID,
		MaxProofAge: 2 * time.Minute,
		HoldTTL:     10 * time.Minute,
		MaxHeld:     100,
	})
	require.NoError(t, err)
	require.True(t, held)

	gotBefore, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	require.Equal(t, store.MessageDispatchAwaitingSession, gotBefore.DispatchState)
	require.Equal(t, "run-initial", gotBefore.HoldLaunchID)

	// 2. Simulate agent restart with a new RunID.
	agentUID := uuid.MustParse(f.agentID)
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).SetRunID("run-restarted").Exec(ctx))

	// 3. Call PrepareOrHoldMessage on the already-awaiting_session row.
	prep, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	assert.False(t, prep.Held)

	gotAfter, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotAfter.DispatchState)
	assert.Equal(t, "run-initial", gotAfter.HoldLaunchID, "PrepareOrHoldMessage must not overwrite hold_launch_id on an awaiting_session row")

	// Also verify a row already bound to a delivery_id (delivering) is not overwritten.
	m2 := f.createDispatchedMsg(t, "delivering-before-restart", time.Millisecond)
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).SetRunID("run-initial").Exec(ctx))
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)
	bindRes, err := f.cs.BindMessageDelivery(ctx, f.agentID, "deliv-1", []string{m2.ID}, f.currentTime())
	require.NoError(t, err)
	require.Equal(t, store.DeliveryBound, bindRes.Result)

	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).SetRunID("run-restarted").Exec(ctx))
	_, err = f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 0, store.HoldQueueModeAny, 0)
	require.NoError(t, err)

	gotM2, err := f.cs.GetMessage(ctx, m2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDelivering, gotM2.DispatchState)
	assert.Equal(t, "run-initial", gotM2.HoldLaunchID, "PrepareOrHoldMessage must not overwrite hold_launch_id on a delivering row")
}

// TestMessageHold_RenewAgentRedriveLease_RefusesExpiredLease verifies D5
// (ptone/scion#10724): RenewAgentRedriveLease must refuse to renew a lease
// whose ClaimUntil <= now even when ClaimOwner still matches ownerID (for
// example after an unleased ClaimHeldMessages claimed rows during the expired
// window).
func TestMessageHold_RenewAgentRedriveLease_RefusesExpiredLease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
	}{
		{name: "exact_boundary", advance: 30 * time.Second},
		{name: "strictly_past", advance: 31 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newHoldStoreFixture(t)

			m1 := f.createDispatchedMsg(t, "lease-expire-1", 0)
			m2 := f.createDispatchedMsg(t, "lease-expire-2", time.Millisecond)
			_, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m1.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			f.stampNoSession(t, m1.ID)
			held1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
				MessageID:   m1.ID,
				AgentID:     f.agentID,
				MaxProofAge: 2 * time.Minute,
				HoldTTL:     10 * time.Minute,
				MaxHeld:     100,
			})
			require.NoError(t, err)
			require.True(t, held1)

			res2, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m2.ID, 100, store.HoldQueueModeAny, 0)
			require.NoError(t, err)
			require.True(t, res2.Held)

			// Replica A acquires the lease with a 30s TTL.
			ok, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "replica-a", 30*time.Second)
			require.NoError(t, err)
			require.True(t, ok)

			// Advance to or past the 30s TTL so the lease expires while ClaimOwner is still "replica-a".
			f.advance(tc.advance)

			// During the expired window, an unleased caller legally claims m1 (m2 remains held).
			unleased1, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 1)
			require.NoError(t, err)
			require.Len(t, unleased1, 1)
			assert.Equal(t, m1.ID, unleased1[0].ID)

			// Replica A must NOT be able to resurrect its expired lease.
			renewed, err := f.cs.RenewAgentRedriveLease(ctx, f.agentID, "replica-a", time.Minute)
			require.NoError(t, err)
			assert.False(t, renewed, "RenewAgentRedriveLease must refuse to renew an expired lease")

			// Because the lease was not resurrected, an unleased caller can still claim m2.
			unleased2, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 1)
			require.NoError(t, err)
			require.Len(t, unleased2, 1)
			assert.Equal(t, m2.ID, unleased2[0].ID)
		})
	}
}

func TestMessageHold_SuspendedKind_LifecycleCapAndRebind(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// Move agent to user-suspended with an active run ID.
	require.NoError(t, f.cs.UpdateAgentStatus(ctx, f.agentID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))

	m1 := f.createDispatchedMsg(t, "susp-1", 0)
	m2 := f.createDispatchedMsg(t, "susp-2", time.Millisecond)
	m3 := f.createDispatchedMsg(t, "susp-3", 2*time.Millisecond)

	// Hold m1 and m2 with HoldKind=suspended and MaxHeld=2.
	held1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m1.ID,
		AgentID:   f.agentID,
		HoldTTL:   24 * time.Hour,
		MaxHeld:   2,
		HoldKind:  store.MessageHoldKindSuspended,
	})
	require.NoError(t, err)
	require.True(t, held1)

	held2, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m2.ID,
		AgentID:   f.agentID,
		HoldTTL:   24 * time.Hour,
		MaxHeld:   2,
		HoldKind:  store.MessageHoldKindSuspended,
	})
	require.NoError(t, err)
	require.True(t, held2)

	// 3rd message hits MaxHeld=2 and returns store.ErrMessageHoldCapReached.
	held3, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m3.ID,
		AgentID:   f.agentID,
		HoldTTL:   24 * time.Hour,
		MaxHeld:   2,
		HoldKind:  store.MessageHoldKindSuspended,
	})
	require.ErrorIs(t, err, store.ErrMessageHoldCapReached)
	assert.False(t, held3)

	// Verify stored fields on m1.
	got1, err := f.cs.GetMessage(ctx, m1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, got1.DispatchState)
	assert.Equal(t, store.MessageHoldKindSuspended, got1.HoldKind)
	assert.NotNil(t, got1.HoldUntil)

	// ExpireHeldMessagesForAgent("agent stopped") preserves rows while user-suspended.
	expired, err := f.cs.ExpireHeldMessagesForAgent(ctx, f.agentID, "agent stopped")
	require.NoError(t, err)
	assert.Empty(t, expired, "user-suspended agent must preserve held messages")

	// Simulate a failed resume attempt that bumped RunID to "run-failed-2"
	// while keeping the agent suspended, followed by a successful resume to
	// "run-resumed-3". RebindHeldMessagesLaunch("run-failed-2" -> "run-resumed-3")
	// must still rebind both earlier hold_kind=suspended rows stamped with got1.HoldLaunchID.
	_, err = f.cs.SetAgentRunID(ctx, f.agentID, "run-failed-2", nil)
	require.NoError(t, err)
	_, err = f.cs.SetAgentRunID(ctx, f.agentID, "run-resumed-3", nil)
	require.NoError(t, err)
	require.NoError(t, f.cs.UpdateAgentStatus(ctx, f.agentID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))
	rebound, err := f.cs.RebindHeldMessagesLaunch(ctx, f.agentID, "run-failed-2", "run-resumed-3")
	require.NoError(t, err)
	assert.Equal(t, 2, rebound)

	// Claim both in FIFO order under MessageHoldKindSuspended.
	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 10, store.MessageHoldKindReady, store.MessageHoldKindSuspended)
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	assert.Equal(t, m1.ID, claimed[0].ID)
	assert.Equal(t, m2.ID, claimed[1].ID)
	assert.Equal(t, "run-resumed-3", claimed[0].HoldLaunchID)

	// Expiry past TTL stamps MessageHoldFailReasonSuspendedTimeout.
	require.NoError(t, f.cs.UpdateAgentStatus(ctx, f.agentID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	m4 := f.createDispatchedMsg(t, "susp-ttl", 3*time.Millisecond)
	held4, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: m4.ID,
		AgentID:   f.agentID,
		HoldTTL:   24 * time.Hour,
		MaxHeld:   10,
		HoldKind:  store.MessageHoldKindSuspended,
	})
	require.NoError(t, err)
	require.True(t, held4)

	f.advance(25 * time.Hour)
	past, err := f.cs.ExpireHeldMessagesPastDeadline(ctx, "fallback reason", 10)
	require.NoError(t, err)
	require.Len(t, past, 1)
	assert.Equal(t, m4.ID, past[0].ID)
	require.NotNil(t, past[0].DispatchFailureReason)
	assert.Equal(t, store.MessageHoldFailReasonSuspendedTimeout, *past[0].DispatchFailureReason)
}

// TestMessageHold_SuspendedKind_StalledAndRebindLaunchID verifies ptone/scion#9593
// hold semantics on top of ptone/scion#8363:
//   - HoldMessageAwaitingSession with HoldKind="suspended" holds dispatched rows
//     on suspended(stalled) agents and preserves them across "agent stopped".
//   - HoldMessageAwaitingSession with RebindLaunchID=true refreshes a stale
//     hold_launch_id to the agent's current RunID when the agent already
//     restarted on a new RunID.
func TestMessageHold_SuspendedKind_StalledAndRebindLaunchID(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	agentUID := uuid.MustParse(f.agentID)

	// 1. Agent is suspended(stalled): HoldKind="suspended" holds the dispatched row.
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseSuspended)).
		SetSuspendReason(string(state.SuspendReasonStalled)).
		Exec(ctx))
	mStalled := f.createDispatchedMsg(t, "async-flush-during-stalled", 0)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:      mStalled.ID,
		AgentID:        f.agentID,
		HoldTTL:        24 * time.Hour,
		MaxHeld:        100,
		HoldKind:       store.MessageHoldKindSuspended,
		RebindLaunchID: true,
	})
	require.NoError(t, err)
	require.True(t, held)
	gotStalled, err := f.cs.GetMessage(ctx, mStalled.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotStalled.DispatchState)
	assert.Equal(t, store.MessageHoldKindSuspended, gotStalled.HoldKind)
	assert.Equal(t, "run-initial", gotStalled.HoldLaunchID)

	// ExpireHeldMessagesForAgent("agent stopped") preserves it across suspended(stalled).
	expStalled, err := f.cs.ExpireHeldMessagesForAgent(ctx, f.agentID, "agent stopped")
	require.NoError(t, err)
	assert.Empty(t, expStalled)

	// 2. RebindLaunchID refreshes stale hold_launch_id when agent already restarted on a new RunID.
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseRunning)).
		ClearSuspendReason().
		SetRunID("run-restarted").
		Exec(ctx))
	mRestarted := f.createDispatchedMsg(t, "late-flush-after-restart", 2*time.Millisecond)
	require.NoError(t, f.client.Message.UpdateOneID(uuid.MustParse(mRestarted.ID)).
		SetHoldLaunchID("run-initial").
		Exec(ctx))
	heldRestarted, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:      mRestarted.ID,
		AgentID:        f.agentID,
		HoldTTL:        5 * time.Minute,
		MaxHeld:        100,
		HoldKind:       store.MessageHoldKindReady,
		RebindLaunchID: true,
	})
	require.NoError(t, err)
	require.True(t, heldRestarted)
	gotRestarted, err := f.cs.GetMessage(ctx, mRestarted.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-restarted", gotRestarted.HoldLaunchID, "RebindLaunchID must refresh stale hold_launch_id to current RunID")

	// 3. Past-deadline expiry stamps MessageHoldFailReasonSuspendedTimeout and MessageHoldFailReasonReadyTimeout.
	f.advance(25 * time.Hour)
	expired, err := f.cs.ExpireHeldMessagesPastDeadline(ctx, "session timeout", 100)
	require.NoError(t, err)
	reasons := map[string]string{}
	for _, m := range expired {
		if m.DispatchFailureReason != nil {
			reasons[m.ID] = *m.DispatchFailureReason
		}
	}
	assert.Equal(t, store.MessageHoldFailReasonSuspendedTimeout, reasons[mStalled.ID])
	assert.Equal(t, store.MessageHoldFailReasonReadyTimeout, reasons[mRestarted.ID])
}

// TestMessageHold_ReholdClaimedMessage_SuspendedUser verifies that when a
// hold_kind="suspended" row is claimed during redrive and the agent moves to
// suspended(user) before dispatch finishes, ReholdClaimedMessage re-holds it
// (symmetric with HoldMessageAwaitingSession under ptone/scion#8363), while a
// stopped agent is not re-held.
func TestMessageHold_ReholdClaimedMessage_SuspendedUser(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	agentUID := uuid.MustParse(f.agentID)

	// Hold two hold_kind="suspended" rows while running.
	mSusp := f.createDispatchedMsg(t, "rehold-suspended-row", 0)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:      mSusp.ID,
		AgentID:        f.agentID,
		HoldTTL:        24 * time.Hour,
		MaxHeld:        100,
		HoldKind:       store.MessageHoldKindSuspended,
		RebindLaunchID: true,
	})
	require.NoError(t, err)
	require.True(t, held)

	mStopped := f.createDispatchedMsg(t, "rehold-stopped-row", time.Millisecond)
	held, err = f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:      mStopped.ID,
		AgentID:        f.agentID,
		HoldTTL:        24 * time.Hour,
		MaxHeld:        100,
		HoldKind:       store.MessageHoldKindSuspended,
		RebindLaunchID: true,
	})
	require.NoError(t, err)
	require.True(t, held)

	// Claim both rows for redrive (transitions them back to dispatched).
	claimed, err := f.cs.ClaimHeldMessages(ctx, f.agentID, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 2)

	// Agent transitions to suspended(user) before dispatch completes.
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseSuspended)).
		SetSuspendReason(string(state.SuspendReasonUser)).
		Exec(ctx))

	// hold_kind="suspended" row must be re-held and restore the hold marker.
	reheldSusp, err := f.cs.ReholdClaimedMessage(ctx, f.agentID, mSusp.ID, 100)
	require.NoError(t, err)
	require.True(t, reheldSusp, "ReholdClaimedMessage must preserve hold_kind=suspended on suspended(user)")

	gotSusp, err := f.cs.GetMessage(ctx, mSusp.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotSusp.DispatchState)
	assert.Equal(t, store.MessageHoldKindSuspended, gotSusp.HoldKind)

	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasMarker, "ReholdClaimedMessage must restore agent_delivery_holds marker")

	// When the agent moves to stopped, ReholdClaimedMessage must refuse re-holding.
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseStopped)).
		ClearSuspendReason().
		Exec(ctx))
	reheldStopped, err := f.cs.ReholdClaimedMessage(ctx, f.agentID, mStopped.ID, 100)
	require.NoError(t, err)
	assert.False(t, reheldStopped, "ReholdClaimedMessage must not re-hold rows on stopped agent")
}

// TestMessageHold_CloningEligibleAndRebindUnboundReady verifies that cloning is
// an eligible hold phase and that RebindHeldMessagesLaunch binds unbound
// hold_kind="ready" rows (held before initial RunID) without binding empty-launch
// session-hold rows or prior-run ready rows from a different incarnation.
func TestMessageHold_CloningEligibleAndRebindUnboundReady(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	agentUID := uuid.MustParse(f.agentID)

	// Move agent to cloning with no RunID yet (fresh provisioning/cloning agent).
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseCloning)).
		ClearRunID().
		Exec(ctx))

	mReadyUnbound := newTestMessage(uuid.NewString(), f.agentID)
	mReadyUnbound.ProjectID = f.projectID
	mReadyUnbound.Recipient = "agent:cloudrun-agent"
	mReadyUnbound.Msg = "ready-unbound"
	mReadyUnbound.DispatchState = store.MessageDispatchPending
	mReadyUnbound.CreatedAt = f.currentTime()
	require.NoError(t, f.cs.CreateMessage(ctx, mReadyUnbound))
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: mReadyUnbound.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   100,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held, "cloning phase must be eligible for ready hold")

	gotUnbound, err := f.cs.GetMessage(ctx, mReadyUnbound.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotUnbound.DispatchState)
	assert.Equal(t, store.MessageHoldKindReady, gotUnbound.HoldKind)
	assert.Empty(t, gotUnbound.HoldLaunchID)

	// Seed an empty-launch session-hold row (R2: must NOT be rebound) and a
	// prior-run ready-hold row (different run: must NOT be rebound when fromLaunchID=="").
	holdUntil := f.currentTime().Add(10 * time.Minute)
	mSessionEmpty := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "session-empty", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "",
		CreatedAt:     f.currentTime().Add(time.Millisecond),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mSessionEmpty))

	mPriorReady := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "prior-run-ready", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldKind:      store.MessageHoldKindReady,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "run-old-prior",
		CreatedAt:     f.currentTime().Add(2 * time.Millisecond),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mPriorReady))

	// Mint the initial RunID and rebind with fromLaunchID == "".
	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetRunID("run-first-1").
		Exec(ctx))
	rebound, err := f.cs.RebindHeldMessagesLaunch(ctx, f.agentID, "", "run-first-1")
	require.NoError(t, err)
	assert.Equal(t, 1, rebound, "only the unbound ready-hold row should be rebound")

	gotUnboundAfter, err := f.cs.GetMessage(ctx, mReadyUnbound.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-first-1", gotUnboundAfter.HoldLaunchID)

	gotSessionAfter, err := f.cs.GetMessage(ctx, mSessionEmpty.ID)
	require.NoError(t, err)
	assert.Empty(t, gotSessionAfter.HoldLaunchID, "empty-launch session row must never be rebound")

	gotPriorAfter, err := f.cs.GetMessage(ctx, mPriorReady.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-old-prior", gotPriorAfter.HoldLaunchID, "prior-run ready row must not be rebound on empty fromLaunchID")
}

// TestMessageHold_RebindReadySince_ScopesToStartingWindow verifies that when
// WithRebindReadySince is attached to ctx, RebindHeldMessagesLaunch rebinds
// only unbound hold_kind="ready" rows and hold_kind="ready" rows matching
// fromLaunchID with created_at >= since, leaving pre-existing old-run ready
// rows and session-hold rows untouched.
func TestMessageHold_RebindReadySince_ScopesToStartingWindow(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	agentUID := uuid.MustParse(f.agentID)

	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseStarting)).
		SetRunID("run-old").
		Exec(ctx))

	cutoff := f.currentTime()
	holdUntil := cutoff.Add(10 * time.Minute)

	mOldReady := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "old-ready", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldKind:      store.MessageHoldKindReady,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "run-old",
		CreatedAt:     cutoff.Add(-time.Second),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mOldReady))

	mSessionNew := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "session-new", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "run-old",
		CreatedAt:     cutoff.Add(time.Second),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mSessionNew))

	mStartingReady := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "starting-ready", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldKind:      store.MessageHoldKindReady,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "run-old",
		CreatedAt:     cutoff.Add(time.Second),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mStartingReady))

	mUnboundReady := &store.Message{
		ID: uuid.NewString(), ProjectID: f.projectID, AgentID: f.agentID,
		Sender: "agent:s", SenderID: "s-1", Recipient: "agent:r", RecipientID: f.agentID,
		Msg: "unbound-ready", Type: "instruction",
		DispatchState: store.MessageDispatchAwaitingSession,
		HoldKind:      store.MessageHoldKindReady,
		HoldUntil:     &holdUntil,
		HoldLaunchID:  "",
		CreatedAt:     cutoff.Add(-5 * time.Second),
	}
	require.NoError(t, f.cs.CreateMessage(ctx, mUnboundReady))

	require.NoError(t, f.client.Agent.UpdateOneID(agentUID).
		SetRunID("run-new").
		Exec(ctx))

	rebound, err := f.cs.RebindHeldMessagesLaunch(store.WithRebindReadySince(ctx, cutoff), f.agentID, "run-old", "run-new")
	require.NoError(t, err)
	assert.Equal(t, 2, rebound, "only starting-window ready and unbound ready rows should be rebound")

	gotOldReady, err := f.cs.GetMessage(ctx, mOldReady.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-old", gotOldReady.HoldLaunchID, "pre-cutoff old-run ready row must not be rebound")

	gotSessionNew, err := f.cs.GetMessage(ctx, mSessionNew.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-old", gotSessionNew.HoldLaunchID, "session-hold row must not be rebound by starting-window cutoff")

	gotStartingReady, err := f.cs.GetMessage(ctx, mStartingReady.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-new", gotStartingReady.HoldLaunchID, "starting-window ready row must be rebound")

	gotUnboundReady, err := f.cs.GetMessage(ctx, mUnboundReady.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-new", gotUnboundReady.HoldLaunchID, "unbound ready row must be rebound")
}

func TestMessageHoldStore_CountCapEnforcedAcrossAllHoldKinds(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{store.MessageHoldKindSession, store.MessageHoldKindReady, store.MessageHoldKindSuspended} {
		name := kind
		if name == "" {
			name = "session"
		}
		t.Run(name, func(t *testing.T) {
			f := newHoldStoreFixture(t)
			if kind == store.MessageHoldKindSuspended {
				require.NoError(t, f.client.Agent.UpdateOneID(uuid.MustParse(f.agentID)).
					SetPhase("suspended").Exec(ctx))
			}
			const capLimit = 2
			for i := 0; i < capLimit; i++ {
				m := f.createDispatchedMsg(t, "m", time.Duration(i)*time.Millisecond)
				if kind == store.MessageHoldKindSession {
					f.stampNoSession(t, m.ID)
				}
				held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
					MessageID:    m.ID,
					AgentID:      f.agentID,
					MaxProofAge:  2 * time.Minute,
					HoldTTL:      10 * time.Minute,
					MaxHeld:      capLimit,
					MaxBufferAge: 10 * time.Minute,
					HoldKind:     kind,
				})
				require.NoError(t, err)
				require.True(t, held)
			}

			overflow := f.createDispatchedMsg(t, "overflow", time.Second)
			if kind == store.MessageHoldKindSession {
				f.stampNoSession(t, overflow.ID)
			}
			held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
				MessageID:    overflow.ID,
				AgentID:      f.agentID,
				MaxProofAge:  2 * time.Minute,
				HoldTTL:      10 * time.Minute,
				MaxHeld:      capLimit,
				MaxBufferAge: 10 * time.Minute,
				HoldKind:     kind,
			})
			require.ErrorIs(t, err, store.ErrMessageHoldCapReached)
			assert.False(t, held)
		})
	}
}

func TestMessageHoldStore_NonSlidingBufferAgeAndDeadlineClamp(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)
	start := f.currentTime()
	const maxAge = 10 * time.Minute
	episodeDeadline := start.Add(maxAge)

	// 1. First message starts the hold episode at start.
	m1 := f.createDispatchedMsg(t, "m1", 0)
	held1, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:    m1.ID,
		AgentID:      f.agentID,
		HoldTTL:      10 * time.Minute,
		MaxHeld:      10,
		MaxBufferAge: maxAge,
		HoldKind:     store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held1)

	// 2. Trickle at +6m with a 10m HoldTTL must clamp both row and marker
	// hold_until to episodeDeadline (start + 10m), not start + 16m.
	f.advance(6 * time.Minute)
	m2 := f.createDispatchedMsg(t, "m2", 0)
	held2, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:    m2.ID,
		AgentID:      f.agentID,
		HoldTTL:      10 * time.Minute,
		MaxHeld:      10,
		MaxBufferAge: maxAge,
		HoldKind:     store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held2)

	gotM2, err := f.cs.GetMessage(ctx, m2.ID)
	require.NoError(t, err)
	require.NotNil(t, gotM2.HoldUntil)
	assert.False(t, gotM2.HoldUntil.After(episodeDeadline), "row hold_until must be clamped to episode deadline")

	marker, err := f.client.AgentDeliveryHold.Get(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, marker.HoldUntil.After(episodeDeadline), "marker hold_until must not slide past episode deadline")

	// 3. At +10m (episodeDeadline reached, before sweep runs), both
	// HoldMessageAwaitingSession and PrepareOrHoldMessage reject immediately
	// with ErrMessageHoldAgeExceeded.
	f.advance(4 * time.Minute)
	m3 := f.createDispatchedMsg(t, "m3-aged-out", 0)
	held3, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:    m3.ID,
		AgentID:      f.agentID,
		HoldTTL:      10 * time.Minute,
		MaxHeld:      10,
		MaxBufferAge: maxAge,
		HoldKind:     store.MessageHoldKindReady,
	})
	require.ErrorIs(t, err, store.ErrMessageHoldAgeExceeded)
	assert.False(t, held3)

	prep3, err := f.cs.PrepareOrHoldMessage(ctx, f.agentID, m3.ID, 10, store.HoldQueueModeAny, maxAge)
	require.ErrorIs(t, err, store.ErrMessageHoldAgeExceeded)
	assert.False(t, prep3.Held)

	// 4. Sweep expires all rows in the episode and deletes the marker.
	expired, err := f.cs.ExpireHeldMessagesPastDeadline(ctx, "timeout", 500)
	require.NoError(t, err)
	assert.Len(t, expired, 2)
	hasMarker, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.False(t, hasMarker)

	// 5. Draining marker edge case: heldCount == 0 with active redrive lease
	// must not spuriously reject a fresh message even if marker.Created is old.
	mDrain := f.createDispatchedMsg(t, "m-drain", 0)
	heldDrain, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:    mDrain.ID,
		AgentID:      f.agentID,
		HoldTTL:      10 * time.Minute,
		MaxHeld:      10,
		MaxBufferAge: maxAge,
		HoldKind:     store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, heldDrain)
	acquired, err := f.cs.AcquireAgentRedriveLease(ctx, f.agentID, "owner-1", 15*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	claimed, err := f.cs.ClaimHeldMessages(store.WithRedriveLeaseOwner(ctx, "owner-1"), f.agentID, 64)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	f.advance(11 * time.Minute)
	mFresh := f.createDispatchedMsg(t, "m-fresh", 0)
	heldFresh, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID:    mFresh.ID,
		AgentID:      f.agentID,
		HoldTTL:      10 * time.Minute,
		MaxHeld:      10,
		MaxBufferAge: maxAge,
		HoldKind:     store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	assert.True(t, heldFresh, "fresh message during zero-count active redrive lease must not be rejected by stale marker age")
}
