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

package hub

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noObservationLag lets an inventory received right after a claim became
// unconfirmed count, so tests need not wait a heartbeat interval.
func noObservationLag(t *testing.T) {
	t.Helper()
	old := unconfirmedObservationLag
	unconfirmedObservationLag = 0
	t.Cleanup(func() { unconfirmedObservationLag = old })
}

func unconfirmedClaim(t *testing.T, f *reconcileFixture, a *store.Agent, kind store.StartClaimKind, hold time.Duration) store.StartClaim {
	t.Helper()
	ctx := context.Background()
	c, err := f.s.ClaimAgentStart(ctx, a.ID, "hub-x", kind, "", time.Minute)
	require.NoError(t, err)
	held, err := f.s.MarkStartUnconfirmed(ctx, a.ID, c.ID, "hub-x", hold)
	require.NoError(t, err)
	require.True(t, held)
	return c
}

func TestStartClaimReaper_DeadOwnerDemotedThenReleasedOnAbsent(t *testing.T) {
	f, _, a := newClaimFixture(t)
	noObservationLag(t)
	ctx := context.Background()
	_, err := f.s.ClaimAgentStart(ctx, a.ID, "dead-hub", store.StartClaimRecovery, "", time.Millisecond)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)

	f.srv.reapStartClaims(ctx)
	got := getAgent(t, f.s, a.ID)
	assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState, "an expired lease is demoted, not released")

	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState, "no inventory yet: kept")

	f.heartbeat(completeInventory()) // the agent is absent from a complete inventory
	f.srv.reapStartClaims(ctx)
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID, "released once a fresh complete inventory shows nothing running")
}

func TestStartClaimReaper_AbsentTooSoonAfterDemotionKeeps(t *testing.T) {
	f, _, a := newClaimFixture(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	f.heartbeat(completeInventory())
	f.srv.reapStartClaims(context.Background())
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState,
		"an inventory received less than one interval after the claim became unconfirmed does not release it")
}

func TestStartClaimReaper_StartInFlight(t *testing.T) {
	t.Run("broker reports the start in flight", func(t *testing.T) {
		f, _, a := newClaimFixture(t)
		noObservationLag(t)
		unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
		f.send(brokerHeartbeatRequest{
			Status:         store.BrokerStatusOnline,
			Inventory:      completeInventory(),
			Capabilities:   &store.BrokerCapabilities{StartsInFlight: true},
			StartsInFlight: []brokerStartInFlight{{ProjectID: f.projectID, Slug: a.Slug}},
			Projects:       []brokerProjectHeartbeat{{ProjectID: f.projectID}},
		})
		f.srv.reapStartClaims(context.Background())
		assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
	})
	t.Run("broker without the capability, start queued on the hub", func(t *testing.T) {
		f, _, a := newClaimFixture(t)
		noObservationLag(t)
		unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
		require.NoError(t, f.s.InsertBrokerDispatch(context.Background(), &store.BrokerDispatch{
			ID: tid("queued-" + a.Slug), BrokerID: f.brokerID, AgentID: a.ID, AgentSlug: a.Slug, ProjectID: f.projectID, Op: "start",
		}))
		f.heartbeat(completeInventory())
		f.srv.reapStartClaims(context.Background())
		assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState,
			"the hub's own queued start is honoured whatever the broker's capabilities")
	})
	t.Run("broker without the capability, nothing queued: time rule only", func(t *testing.T) {
		f, _, a := newClaimFixture(t)
		noObservationLag(t)
		unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
		f.heartbeat(completeInventory())
		f.srv.reapStartClaims(context.Background())
		assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
	})
}

func TestStartClaimReaper_ReleasedWhenAgentReportsRunning(t *testing.T) {
	f, _, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	ctx := context.Background()
	// A status write alone (here the agent's own report) is not enough...
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Heartbeat: true}))
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState, "no inventory lists the container yet")
	// ...with a fresh inventory listing the late container running, the
	// start succeeded.
	f.heartbeat(completeInventory(), a.Slug)
	f.srv.reapStartClaims(ctx)
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
}

func TestStartClaimReaper_HoldExpiryStopsPresentContainer(t *testing.T) {
	f, d, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	present := brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "starting", ContainerStatus: "Pending", RuntimeTarget: "docker"},
		}}},
	}
	f.send(present)
	ctx := context.Background()
	f.srv.reapStartClaims(ctx)
	require.Eventually(t, func() bool { return d.stops.Load() == 1 }, 5*time.Second, 10*time.Millisecond,
		"a container still present past the hold is stopped (normal grace)")
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState, "the claim is kept until it is gone")
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, int32(1), d.stops.Load(), "the stop is rate-limited")

	f.heartbeat(completeInventory()) // now gone
	f.srv.reapStartClaims(ctx)
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
}

func TestStartClaimReaper_OfflineBrokerKeepsClaimPastHold(t *testing.T) {
	f, d, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	f.srv.reapStartClaims(context.Background()) // no inventory of the target at all
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState, "expiry alone never releases")
	assert.Equal(t, int32(0), d.stops.Load())

	// The first fresh complete inventory after the broker is back settles it.
	f.heartbeat(completeInventory())
	f.srv.reapStartClaims(context.Background())
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
}

func TestStartClaimReaper_LaunchActiveIsLeftAlone(t *testing.T) {
	f, _, _ := newClaimFixture(t)
	ctx := context.Background()
	a := f.addAgent("launching", "created", "")
	_, err := f.s.ClaimAgentStart(ctx, a.ID, "hub-x", store.StartClaimCreate, "", time.Millisecond)
	require.NoError(t, err)
	_, err = f.s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, time.Hour)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimLive, getAgent(t, f.s, a.ID).StartClaimState, "no reaper action while the launch is active")

	// The launch ends without settling the claim (a running status write):
	// the reaper's backstop applies the end reason.
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	f.srv.reapStartClaims(ctx)
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
}

func TestStartClaimReaper_StopKindFollowsLeaseRules(t *testing.T) {
	f, _, a := newClaimFixture(t)
	ctx := context.Background()
	at, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentStopped)
	require.NoError(t, err)
	_, err = f.s.ClaimAgentStop(ctx, a.ID, "dead-hub", at, time.Millisecond)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
}

func TestStartClaimReaper_NoRecordedTargetUsesBrokersOnlyTarget(t *testing.T) {
	f, _, _ := newClaimFixture(t)
	noObservationLag(t)
	a := f.addAgent("k8s-new", "created", "", func(a *store.Agent) {
		a.Runtime = "kubernetes"
		a.AppliedConfig = &store.AgentAppliedConfig{}
	})
	unconfirmedClaim(t, f, a, store.StartClaimCreate, time.Hour)
	f.heartbeat(completeInventory())
	f.srv.reapStartClaims(context.Background())
	assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID)
}

func TestStartClaimReaper_PodRestartDemotesOwnPreviousClaims(t *testing.T) {
	f, _, a := newClaimFixture(t)
	t.Setenv("POD_NAME", "hub-0")
	f.srv.instanceID = "hub-0-new"
	ctx := context.Background()
	_, err := f.s.ClaimAgentStart(ctx, a.ID, "hub-0-old", store.StartClaimUser, "", time.Hour)
	require.NoError(t, err)
	mine := f.addAgent("mine", "stopped", "")
	_, err = f.s.ClaimAgentStart(ctx, mine.ID, "hub-0-new", store.StartClaimUser, "", time.Hour)
	require.NoError(t, err)

	f.srv.demoteOwnClaimsOnRestart(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
	assert.Equal(t, store.StartClaimLive, getAgent(t, f.s, mine.ID).StartClaimState, "this process's own claims are untouched")
}

// skewedClockStore moves the store clock forward, so inventories recorded
// now read as old.
type skewedClockStore struct {
	store.Store
	skew time.Duration
}

func (s *skewedClockStore) StoreClock(ctx context.Context) (time.Time, error) {
	t, err := s.Store.StoreClock(ctx)
	return t.Add(s.skew), err
}

func TestStartClaimReaper_StaleInventoryKeepsClaim(t *testing.T) {
	f, _, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	f.heartbeat(completeInventory()) // absent, but this inventory will be stale
	f.srv.store = &skewedClockStore{Store: f.s, skew: 5 * time.Minute}
	f.srv.reapStartClaims(context.Background())
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState,
		"an inventory older than two heartbeat intervals does not release the claim")
}

// A phase of running left from before the claim (no report since the claim
// became unconfirmed) is not a success: a restart's ambiguous start leg
// leaves the old phase in place.
func TestStartClaimReaper_StaleRunningPhaseIsNotSuccess(t *testing.T) {
	f, _, _ := newClaimFixture(t)
	a := f.addAgent("restarting", "running", "working") // last seen an hour ago
	unconfirmedClaim(t, f, a, store.StartClaimRestart, time.Hour)
	f.srv.reapStartClaims(context.Background())
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState,
		"running without a report after the claim became unconfirmed does not release it")
}

// No stop is sent while the hold runs, even for a container that is present.
func TestStartClaimReaper_NoStopBeforeHoldExpires(t *testing.T) {
	f, d, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	f.send(brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "starting", ContainerStatus: "Pending", RuntimeTarget: "docker"},
		}}},
	})
	f.srv.reapStartClaims(context.Background())
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(0), d.stops.Load())
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
}

// swapClaimAfterListStore releases the listed claim and takes a new one
// right after the reaper lists claims: the agent is now another start's.
type swapClaimAfterListStore struct {
	store.Store
	t *testing.T
}

func (s swapClaimAfterListStore) ListAgentsWithStartClaim(ctx context.Context) ([]*store.Agent, error) {
	list, err := s.Store.ListAgentsWithStartClaim(ctx)
	for _, a := range list {
		_, rerr := s.ReleaseUnconfirmedStart(ctx, a.ID, a.StartClaimID)
		require.NoError(s.t, rerr)
		_, cerr := s.ClaimAgentStart(ctx, a.ID, "newer-hub", store.StartClaimUser, "", time.Minute)
		require.NoError(s.t, cerr)
	}
	return list, err
}

// The reaper's stop is tied to the claim it judged: if that claim was
// released and a newer start claimed the agent since the tick listed it, no
// stop is sent.
func TestStartClaimReaper_StopSkippedWhenClaimChanged(t *testing.T) {
	f, d, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	f.send(brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "starting", ContainerStatus: "Pending", RuntimeTarget: "docker"},
		}}},
	})
	f.srv.store = swapClaimAfterListStore{Store: f.s, t: t}
	f.srv.reapStartClaims(context.Background())
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(0), d.stops.Load(), "a newer start's container is never stopped")
}

// A running status while the broker still lists the start in flight is not
// a success: the start has not finished.
func TestStartClaimReaper_RunningStatusWithStartInFlightIsNotSuccess(t *testing.T) {
	f, _, a := newClaimFixture(t)
	noObservationLag(t)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	ctx := context.Background()
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Heartbeat: true}))
	f.send(brokerHeartbeatRequest{
		Status:         store.BrokerStatusOnline,
		Inventory:      completeInventory(),
		Capabilities:   &store.BrokerCapabilities{StartsInFlight: true},
		StartsInFlight: []brokerStartInFlight{{ProjectID: f.projectID, Slug: a.Slug}},
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "starting", ContainerStatus: "Pending", RuntimeTarget: "docker"},
		}}},
	})
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
}

// Success also needs the inventory to be taken at least one heartbeat
// interval after the claim became unconfirmed: a running status with an
// inventory inside that window keeps the claim.
func TestStartClaimReaper_SuccessInventoryInsideLagKeeps(t *testing.T) {
	f, _, a := newClaimFixture(t) // default lag: one heartbeat interval
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
	ctx := context.Background()
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Heartbeat: true}))
	f.heartbeat(completeInventory(), a.Slug)
	f.srv.reapStartClaims(ctx)
	assert.Equal(t, store.StartClaimUnconfirmed, getAgent(t, f.s, a.ID).StartClaimState)
}

// claimDuringStopDispatcher tries a user start while the reaper's stop is
// being applied.
type claimDuringStopDispatcher struct {
	*claimTestDispatcher
	s        store.Store
	agentID  string
	heldKind store.StartClaimKind
}

func (d *claimDuringStopDispatcher) DispatchAgentStop(ctx context.Context, a *store.Agent) error {
	_, err := d.s.ClaimAgentStart(context.Background(), d.agentID, "user-hub", store.StartClaimUser, "", time.Minute)
	var held *store.ClaimHeldError
	if errors.As(err, &held) {
		d.heldKind = held.Kind
	}
	return d.claimTestDispatcher.DispatchAgentStop(ctx, a)
}

// While the reaper stops a container an unconfirmed start left running, no
// start can claim the agent, and afterwards the stop claim stays held,
// unconfirmed, until an inventory shows the container gone.
func TestStartClaimReaper_StopHoldsAStopClaim(t *testing.T) {
	f, base, a := newClaimFixture(t)
	noObservationLag(t)
	d := &claimDuringStopDispatcher{claimTestDispatcher: base, s: f.s, agentID: a.ID}
	f.srv.SetDispatcher(d)
	unconfirmedClaim(t, f, a, store.StartClaimUser, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	f.send(brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "starting", ContainerStatus: "Pending", RuntimeTarget: "docker"},
		}}},
	})
	f.srv.reapStartClaims(context.Background())
	require.Eventually(t, func() bool { return base.stops.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return getAgent(t, f.s, a.ID).StartClaimState == store.StartClaimUnconfirmed
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, store.StartClaimStop, d.heldKind, "a start during the stop meets the stop claim")
	got := getAgent(t, f.s, a.ID)
	assert.Equal(t, store.StartClaimStop, got.StartClaimKind)
}

// An unconfirmed StartClaimStop must NOT be released as "agent reported running"
// while the container is still running; it stays held until a fresh complete
// inventory shows the container gone (ptone/scion#10723 D1).
func TestStartClaimReaper_UnconfirmedStopClaimNotReleasedWhileRunning(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, ctx context.Context, f *reconcileFixture, a *store.Agent) store.StartClaim
	}{
		{
			name: "from ClaimAgentStop",
			setup: func(t *testing.T, ctx context.Context, f *reconcileFixture, a *store.Agent) store.StartClaim {
				at, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentStopped)
				require.NoError(t, err)
				c, err := f.s.ClaimAgentStop(ctx, a.ID, "hub-x", at, time.Minute)
				require.NoError(t, err)
				held, err := f.s.MarkStartUnconfirmed(ctx, a.ID, c.ID, "hub-x", time.Hour)
				require.NoError(t, err)
				require.True(t, held)
				return c
			},
		},
		{
			name: "from ConvertUnconfirmedToStop",
			setup: func(t *testing.T, ctx context.Context, f *reconcileFixture, a *store.Agent) store.StartClaim {
				orig := unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
				stop, err := f.s.ConvertUnconfirmedToStop(ctx, a.ID, orig.ID, "reaper", time.Minute)
				require.NoError(t, err)
				held, err := f.s.MarkStartUnconfirmed(ctx, a.ID, stop.ID, "reaper", time.Hour)
				require.NoError(t, err)
				require.True(t, held)
				return stop
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, a := newClaimFixture(t)
			noObservationLag(t)
			ctx := context.Background()

			stopClaim := tc.setup(t, ctx, f, a)

			// Agent reports running after the stop claim became unconfirmed,
			// and a fresh complete inventory still lists its container running.
			require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Heartbeat: true}))
			f.heartbeat(completeInventory(), a.Slug)
			f.srv.reapStartClaims(ctx)

			got := getAgent(t, f.s, a.ID)
			assert.Equal(t, stopClaim.ID, got.StartClaimID, "unconfirmed stop claim must stay held while container is running")
			assert.Equal(t, store.StartClaimStop, got.StartClaimKind)
			assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)

			// Once a fresh complete inventory shows the container gone, the stop claim is released.
			f.heartbeat(completeInventory())
			f.srv.reapStartClaims(ctx)
			assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID, "unconfirmed stop claim is released once container is gone")
		})
	}
}

func TestStartClaimReaper_DemoteErrorKeepsLiveClaimAndRetriesNextTick(t *testing.T) {
	f, _, a := newClaimFixture(t)
	ctx := context.Background()

	var demoteCalls atomic.Int32
	injectedErr := errors.New("start claim: commit: injected")
	hook, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnDemoteExpiredStartClaim: func(_ context.Context, _, _ string, _ store.StartClaimHolds) (bool, error) {
				demoteCalls.Add(1)
				return false, injectedErr
			},
		}
	})

	claim, err := f.s.ClaimAgentStart(ctx, a.ID, "dead-hub", store.StartClaimRecovery, "", time.Millisecond)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)

	fault.Arm()
	f.srv.reapStartClaims(ctx)

	assert.Equal(t, int32(1), demoteCalls.Load(), "reaper must attempt demote once per tick without a retry storm")
	got := getAgent(t, f.s, a.ID)
	assert.Equal(t, claim.ID, got.StartClaimID, "claim must not be lost on demote error")
	assert.Equal(t, store.StartClaimLive, got.StartClaimState, "claim must remain live when demote fails")

	// Clearing the fault lets the next reaper tick demote the claim normally.
	hook.OnDemoteExpiredStartClaim = nil
	f.srv.reapStartClaims(ctx)
	got = getAgent(t, f.s, a.ID)
	assert.Equal(t, claim.ID, got.StartClaimID)
	assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState, "subsequent tick demotes the claim once commits succeed")
}

func TestStartClaimReaper_SettleAndReleaseErrorsKeepClaimAndRetryNextTick(t *testing.T) {
	injectedErr := errors.New("start claim: commit: injected")

	t.Run("SettleEndedLaunchClaim", func(t *testing.T) {
		f, _, _ := newClaimFixture(t)
		ctx := context.Background()
		a := f.addAgent("settle-err", "created", "")

		var settleCalls atomic.Int32
		hook, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnSettleEndedLaunchClaim: func(_ context.Context, _, _ string) (bool, error) {
					settleCalls.Add(1)
					return false, injectedErr
				},
			}
		})

		claim, err := f.s.ClaimAgentStart(ctx, a.ID, "hub-1", store.StartClaimCreate, "", time.Minute)
		require.NoError(t, err)
		_, err = f.s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, time.Hour)
		require.NoError(t, err)
		require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))

		fault.Arm()
		f.srv.reapStartClaims(ctx)

		assert.Equal(t, int32(1), settleCalls.Load(), "reaper must attempt settle once per tick without a retry storm")
		got := getAgent(t, f.s, a.ID)
		assert.Equal(t, claim.ID, got.StartClaimID, "claim must remain held when settle fails")
		assert.Equal(t, store.StartClaimLive, got.StartClaimState)

		// Clearing the fault lets the next reaper tick settle and release the claim.
		hook.OnSettleEndedLaunchClaim = nil
		f.srv.reapStartClaims(ctx)
		assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID, "subsequent tick settles the claim once commits succeed")
	})

	t.Run("ReleaseUnconfirmedStart", func(t *testing.T) {
		f, _, a := newClaimFixture(t)
		noObservationLag(t)
		ctx := context.Background()

		var releaseCalls atomic.Int32
		hook, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnReleaseUnconfirmedStart: func(_ context.Context, _, _ string) (bool, error) {
					releaseCalls.Add(1)
					return false, injectedErr
				},
			}
		})

		claim := unconfirmedClaim(t, f, a, store.StartClaimUser, time.Hour)
		f.heartbeat(completeInventory())

		fault.Arm()
		f.srv.reapStartClaims(ctx)

		assert.Equal(t, int32(1), releaseCalls.Load(), "reaper must attempt release once per tick without a retry storm")
		got := getAgent(t, f.s, a.ID)
		assert.Equal(t, claim.ID, got.StartClaimID, "claim must remain held when release fails")
		assert.Equal(t, store.StartClaimUnconfirmed, got.StartClaimState)

		// Clearing the fault lets the next reaper tick release the claim.
		hook.OnReleaseUnconfirmedStart = nil
		f.srv.reapStartClaims(ctx)
		assert.Empty(t, getAgent(t, f.s, a.ID).StartClaimID, "subsequent tick releases the claim once commits succeed")
	})
}
