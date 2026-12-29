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

package entadapter_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

type guestFixture struct {
	t      *testing.T
	client *ent.Client
	st     store.Store
	d      *store.Desktop
	launch store.DesktopGuestLaunch
	now    time.Time
}

func newGuestFixture(t *testing.T) *guestFixture { return newGuestFixtureAt(t, 1) }

// newGuestFixtureAt creates a desktop whose create intent names incarnation inc.
func newGuestFixtureAt(t *testing.T, inc int64) *guestFixture {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "guest-" + uuid.NewString()[:8], Slug: "guest-" + uuid.NewString()[:8]}
	require.NoError(t, st.CreateProject(ctx, proj))
	in, d, owner := newIntentFixture(proj.ID, "req-"+uuid.NewString())
	in.Incarnation = inc
	_, created, err := st.BeginDesktopCreate(ctx, in, d, owner)
	require.NoError(t, err)
	require.True(t, created)
	return &guestFixture{t: t, client: client, st: st, d: d, now: time.Now().UTC(), launch: store.DesktopGuestLaunch{
		ProjectID: proj.ID, DesktopID: d.ID, AllocationID: d.AllocationID, Incarnation: in.Incarnation,
		OperationID: in.ID, BrokerID: in.BrokerID, Scope: store.DesktopGuestScopeConduit,
	}}
}

func (f *guestFixture) issue(id, hash string) (*store.DesktopGuestBinding, error) {
	return f.st.IssueDesktopGuestBootstrap(context.Background(), store.DesktopGuestIssue{
		BindingID: id, Launch: f.launch, SecretHash: hash, ExpiresAt: f.now.Add(time.Minute), Now: f.now,
	})
}

func (f *guestFixture) redeem(id, hash, tok string) (*store.DesktopGuestBinding, error) {
	return f.st.RedeemDesktopGuestBootstrap(context.Background(), store.DesktopGuestRedeem{
		BindingID: id, Launch: f.launch, SecretHash: hash, TokenHash: tok, TokenExpiresAt: f.now.Add(time.Minute), Now: f.now,
	})
}

func (f *guestFixture) admit(id, tok, sess string) (*store.DesktopGuestBinding, error) {
	return f.st.AdmitDesktopGuestConnection(context.Background(), store.DesktopGuestAdmit{
		BindingID: id, Launch: f.launch, TokenHash: tok, SessionID: sess, Now: f.now,
	})
}

// confirmProvider is the launch writer's confirmed create result.
func (f *guestFixture) confirmProvider() {
	f.t.Helper()
	ctx := context.Background()
	cur, err := f.st.GetDesktop(ctx, f.d.ID)
	require.NoError(f.t, err)
	no := false
	_, err = f.st.TransitionDesktop(ctx, f.d.ID, store.DesktopWriteGuard{
		AllocationID: cur.AllocationID, Incarnation: cur.Incarnation, OperationID: cur.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true,
	}, store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no})
	require.NoError(f.t, err)
}

func (f *guestFixture) media(id, sess string, epoch int64) store.DesktopGuestMedia {
	m, err := f.st.EvaluateDesktopGuestMedia(context.Background(), id, sess, epoch, f.launch, f.now)
	require.NoError(f.t, err)
	return m
}

func requireRefusal(t *testing.T, err error, want store.DesktopGuestRefusal) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
	assert.Equal(t, want, store.DesktopGuestRefusalOf(err))
}

func TestDesktopGuest_IssueVerifiesAuthoritativePendingLaunch(t *testing.T) {
	f := newGuestFixture(t)
	for name, mut := range map[string]func(*store.DesktopGuestLaunch){
		"wrong project":     func(l *store.DesktopGuestLaunch) { l.ProjectID = "other" },
		"wrong allocation":  func(l *store.DesktopGuestLaunch) { l.AllocationID = "other" },
		"wrong incarnation": func(l *store.DesktopGuestLaunch) { l.Incarnation = 9 },
		"wrong operation":   func(l *store.DesktopGuestLaunch) { l.OperationID = "other" },
		"wrong broker":      func(l *store.DesktopGuestLaunch) { l.BrokerID = "b2" },
		"wrong scope":       func(l *store.DesktopGuestLaunch) { l.Scope = "desktop.stream.capture" },
		"incomplete":        func(l *store.DesktopGuestLaunch) { l.OperationID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			l := f.launch
			mut(&l)
			_, err := f.st.IssueDesktopGuestBootstrap(context.Background(), store.DesktopGuestIssue{
				BindingID: uuid.NewString(), Launch: l, SecretHash: "h", ExpiresAt: f.now.Add(time.Minute), Now: f.now})
			requireRefusal(t, err, store.DesktopGuestBindingMismatch)
		})
	}
	// A well-formed target for a desktop that does not exist has no authority.
	l := f.launch
	l.DesktopID = "missing"
	_, err := f.st.IssueDesktopGuestBootstrap(context.Background(), store.DesktopGuestIssue{
		BindingID: uuid.NewString(), Launch: l, SecretHash: "h", ExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestNoLaunch)

	b, err := f.issue("b1", "h1")
	require.NoError(t, err)
	assert.Equal(t, store.DesktopGuestPending, b.State)
	// Re-issue before redemption rotates the secret; the old one is dead.
	_, err = f.issue("b2", "h2")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	requireRefusal(t, err, store.DesktopGuestUnknown)
	_, err = f.redeem("b1", "h2", "t1")
	require.NoError(t, err)
	// After redemption there is no re-issue for the launch.
	_, err = f.issue("b3", "h3")
	requireRefusal(t, err, store.DesktopGuestAlreadyIssued)
}

func TestDesktopGuest_IssueRefusedAfterCancellation(t *testing.T) {
	f := newGuestFixture(t)
	ctx := context.Background()
	_, err := f.st.MarkDesktopDeleting(ctx, f.d.ID, f.now)
	require.NoError(t, err)
	_, err = f.issue("b1", "h1")
	requireRefusal(t, err, store.DesktopGuestNoLaunch)
}

func TestDesktopGuest_ConcurrentRedemptionHasOneWinner(t *testing.T) {
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := f.redeem("b1", "h1", "tok"+uuid.NewString()); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			} else {
				assert.ErrorIs(t, err, store.ErrDesktopGuestRefused)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, 1, wins)
}

func TestDesktopGuest_ReplayAndExpiry(t *testing.T) {
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t2")
	requireRefusal(t, err, store.DesktopGuestConsumed)

	// An expired bootstrap cannot be redeemed.
	g := newGuestFixture(t)
	_, err = g.issue("g1", "h1")
	require.NoError(t, err)
	g.now = g.now.Add(2 * time.Minute)
	_, err = g.redeem("g1", "h1", "t1")
	requireRefusal(t, err, store.DesktopGuestExpired)
}

func TestDesktopGuest_StoppedReplacedOrWrongBrokerRunRefused(t *testing.T) {
	ctx := context.Background()
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)

	// A guest of another broker or incarnation presenting this binding.
	l := f.launch
	l.BrokerID = "b-other"
	_, err = f.st.RedeemDesktopGuestBootstrap(ctx, store.DesktopGuestRedeem{BindingID: "b1", Launch: l, SecretHash: "h1",
		TokenHash: "t", TokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestBindingMismatch)
	l = f.launch
	l.Incarnation = 2
	_, err = f.st.RedeemDesktopGuestBootstrap(ctx, store.DesktopGuestRedeem{BindingID: "b1", Launch: l, SecretHash: "h1",
		TokenHash: "t", TokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestBindingMismatch)

	// A stopped (deleting) run cannot redeem, admit or refresh.
	_, err = f.st.MarkDesktopDeleting(ctx, f.d.ID, f.now)
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	requireRefusal(t, err, store.DesktopGuestNoLaunch)
}

func TestDesktopGuest_RevokedBindingFailsEveryOperation(t *testing.T) {
	ctx := context.Background()
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	require.NoError(t, err)
	_, err = f.admit("b1", "t1", "s1")
	require.NoError(t, err)
	n, err := f.st.RevokeDesktopGuestBindings(ctx, f.d.ID, f.d.AllocationID, "test")
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = f.admit("b1", "t1", "s2")
	requireRefusal(t, err, store.DesktopGuestRevokedState)
	_, err = f.st.RefreshDesktopGuestToken(ctx, store.DesktopGuestRefresh{BindingID: "b1", Launch: f.launch, TokenHash: "t1",
		NewTokenHash: "t2", NewTokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestRevokedState)
	_, err = f.redeem("b1", "h1", "t9")
	requireRefusal(t, err, store.DesktopGuestRevokedState)
	m := f.media("b1", "s1", 1)
	assert.False(t, m.Eligible)
}

func TestDesktopGuest_BothArrivalOrdersGrantMediaOnlyAfterBoth(t *testing.T) {
	ctx := context.Background()
	for _, providerFirst := range []bool{true, false} {
		name := "redemption-first"
		if providerFirst {
			name = "provider-first"
		}
		t.Run(name, func(t *testing.T) {
			f := newGuestFixture(t)
			_, err := f.issue("b1", "h1")
			require.NoError(t, err)
			if providerFirst {
				f.confirmProvider()
				// Provider confirmation leaves the pending bootstrap redeemable.
				m := f.media("b1", "", 0)
				assert.True(t, m.ProviderConfirmed)
				assert.False(t, m.Eligible, "provider confirmation alone grants no media")
			}
			_, err = f.redeem("b1", "h1", "t1")
			require.NoError(t, err)
			_, err = f.admit("b1", "t1", "s1")
			require.NoError(t, err)
			_, err = f.st.BindDesktopGuestEpoch(ctx, "b1", "s1", 5, f.launch)
			require.NoError(t, err)
			m := f.media("b1", "s1", 5)
			if providerFirst {
				assert.True(t, m.Eligible)
				return
			}
			assert.True(t, m.Connected)
			assert.False(t, m.ProviderConfirmed)
			assert.False(t, m.Eligible, "redemption alone grants no media")
			f.confirmProvider()
			assert.True(t, f.media("b1", "s1", 5).Eligible)
		})
	}
}

func TestDesktopGuest_QuarantinedOrCancelledLaunchGrantsNoMedia(t *testing.T) {
	ctx := context.Background()
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	require.NoError(t, err)
	_, err = f.admit("b1", "t1", "s1")
	require.NoError(t, err)
	_, err = f.st.BindDesktopGuestEpoch(ctx, "b1", "s1", 1, f.launch)
	require.NoError(t, err)
	// Lost create reply: attempted + quarantined. Redemption stands, media does not.
	yes := true
	_, err = f.st.TransitionDesktop(ctx, f.d.ID, store.DesktopWriteGuard{AllocationID: f.d.AllocationID, Incarnation: 1,
		OperationID: f.launch.OperationID, PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true},
		store.DesktopTransition{DispatchState: store.DesktopDispatchAttempted, Quarantine: &yes, QuarantineReason: "lost reply"})
	require.NoError(t, err)
	m := f.media("b1", "s1", 1)
	assert.True(t, m.Connected)
	assert.False(t, m.Eligible)
	// Inventory confirms the workload (the writer clears quarantine).
	f.confirmProvider()
	assert.True(t, f.media("b1", "s1", 1).Eligible)
	// Cancellation between observations wins and cannot be revived.
	_, err = f.st.MarkDesktopDeleting(ctx, f.d.ID, f.now)
	require.NoError(t, err)
	m = f.media("b1", "s1", 1)
	assert.False(t, m.Eligible)
	assert.Equal(t, store.DesktopGuestNoLaunch, m.Reason)
}

func TestDesktopGuest_ReplacementConnectionKeepsOnlyCurrentEpoch(t *testing.T) {
	ctx := context.Background()
	f := newGuestFixture(t)
	f.confirmProvider()
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	require.NoError(t, err)
	_, err = f.admit("b1", "t1", "A")
	require.NoError(t, err)
	_, err = f.st.BindDesktopGuestEpoch(ctx, "b1", "A", 1, f.launch)
	require.NoError(t, err)
	assert.True(t, f.media("b1", "A", 1).Eligible)

	// Authorized replacement B with a newer epoch.
	_, err = f.admit("b1", "t1", "B")
	require.NoError(t, err)
	_, err = f.st.BindDesktopGuestEpoch(ctx, "b1", "B", 2, f.launch)
	require.NoError(t, err)

	// A's delayed epoch bind, renewal, disconnect and expiry change nothing.
	_, err = f.st.BindDesktopGuestEpoch(ctx, "b1", "A", 1, f.launch)
	requireRefusal(t, err, store.DesktopGuestStaleSession)
	_, err = f.st.CheckDesktopGuestSession(ctx, "b1", "A", "t1", f.launch, f.now)
	requireRefusal(t, err, store.DesktopGuestStaleSession)
	released, err := f.st.ReleaseDesktopGuestConnection(ctx, "b1", "A")
	require.NoError(t, err)
	assert.False(t, released, "a stale disconnect must not clear the replacement")
	assert.False(t, f.media("b1", "A", 1).Eligible)
	assert.True(t, f.media("b1", "B", 2).Eligible)
	_, err = f.st.CheckDesktopGuestSession(ctx, "b1", "B", "t1", f.launch, f.now)
	require.NoError(t, err)

	// Provider inventory arriving after A's stale events changes nothing for A.
	f.confirmProviderNoop()
	assert.True(t, f.media("b1", "B", 2).Eligible)

	// The actual disconnect of B removes eligibility although the provider
	// still confirms the workload, and does not stop or release the desktop.
	released, err = f.st.ReleaseDesktopGuestConnection(ctx, "b1", "B")
	require.NoError(t, err)
	assert.True(t, released)
	m := f.media("b1", "B", 2)
	assert.False(t, m.Eligible)
	assert.True(t, m.ProviderConfirmed)
	d, err := f.st.GetDesktop(ctx, f.d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, d.Status)
	assert.False(t, d.CapacityReleased)
	assert.Nil(t, d.DeletedAt)
}

// confirmProviderNoop re-delivers a provider confirmation for the already
// confirmed run: a guarded writer from the old state is refused and nothing
// changes.
func (f *guestFixture) confirmProviderNoop() {
	f.t.Helper()
	no := false
	_, err := f.st.TransitionDesktop(context.Background(), f.d.ID, store.DesktopWriteGuard{
		AllocationID: f.d.AllocationID, Incarnation: 1, OperationID: f.launch.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true,
	}, store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no})
	require.ErrorIs(f.t, err, store.ErrVersionConflict)
}

func TestDesktopGuest_TokenRefreshAndExpiry(t *testing.T) {
	ctx := context.Background()
	f := newGuestFixture(t)
	_, err := f.issue("b1", "h1")
	require.NoError(t, err)
	_, err = f.redeem("b1", "h1", "t1")
	require.NoError(t, err)
	_, err = f.st.RefreshDesktopGuestToken(ctx, store.DesktopGuestRefresh{BindingID: "b1", Launch: f.launch, TokenHash: "t1",
		NewTokenHash: "t2", NewTokenExpiresAt: f.now.Add(2 * time.Minute), Now: f.now})
	require.NoError(t, err)
	// The rotated-out token is dead.
	_, err = f.admit("b1", "t1", "s1")
	requireRefusal(t, err, store.DesktopGuestUnknown)
	_, err = f.admit("b1", "t2", "s1")
	require.NoError(t, err)
	// Past expiry neither admission nor renewal works.
	f.now = f.now.Add(3 * time.Minute)
	_, err = f.admit("b1", "t2", "s2")
	requireRefusal(t, err, store.DesktopGuestExpired)
	_, err = f.st.RefreshDesktopGuestToken(ctx, store.DesktopGuestRefresh{BindingID: "b1", Launch: f.launch, TokenHash: "t2",
		NewTokenHash: "t3", NewTokenExpiresAt: f.now.Add(time.Minute), Now: f.now})
	requireRefusal(t, err, store.DesktopGuestExpired)
}
