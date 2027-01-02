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
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Owning-relay check-in of desktop guest sessions (ptone/scion#13142),
// through the production conduit callbacks.

// newCheckinFixture is a desktop guest fixture whose check-in runs on a fake
// clock, with a confirmed provider and a redeemed token.
func newCheckinFixture(t *testing.T) (*desktopGuestFixture, *clock.Fake, string) {
	t.Helper()
	ck := clock.NewFake(time.Now())
	f := newDesktopGuestFixtureWith(t, func(o *ConduitRelayOptions) {
		o.DesktopCheckin = desktops.CheckinConfig{Clock: ck}
	})
	f.confirmProvider(t)
	tok, _ := f.redeem(t)
	return f, ck, tok
}

// waitArmed waits until a deadline timer for a full budget from now exists.
func waitArmed(t *testing.T, ck *clock.Fake) {
	t.Helper()
	require.True(t, ck.WaitForTimer(10*time.Second, ck.Now().Add(desktops.DefaultInitialCheckinDeadline)), "check-in deadline armed")
}

func (f *desktopGuestFixture) waitBound(t *testing.T, sessionID string) {
	t.Helper()
	require.Eventually(t, func() bool { return f.binding(t).SessionID == sessionID }, 10*time.Second, 10*time.Millisecond)
}

func TestConduitDesktopCheckin_ExpiresDespiteKeepalivesAndReleases(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	waitArmed(t, ck)
	ck.Advance(35*time.Second - time.Nanosecond)
	assertSessionOpen(t, ls)
	ck.Advance(time.Nanosecond)
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, ls))
	f.waitBound(t, "") // released after Serve
}

func TestConduitDesktopCheckin_RefreshRenewsTheDeadline(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	waitArmed(t, ck)
	for range 2 {
		ck.Advance(30 * time.Second)
		require.NoError(t, ls.RefreshAuth([]byte(tok), 0))
		waitArmed(t, ck)
	}
	ck.Advance(34 * time.Second)
	assertSessionOpen(t, ls)
	require.NoError(t, ls.RefreshAuth([]byte("dgw1.wrong.token"), 0))
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, ls))
}

// A disconnect of a replaced connection never disarms its successor.
func TestConduitDesktopCheckin_StaleDisconnectKeepsSuccessorArmed(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	a, welA, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	f.waitBound(t, welA.GetSessionId())
	waitArmed(t, ck)
	ck.Advance(10 * time.Second)
	b, welB, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	f.waitBound(t, welB.GetSessionId())
	waitArmed(t, ck)
	require.NoError(t, a.Close())
	f.waitSoleRow(t, welB.GetSessionId())

	ck.Advance(30 * time.Second) // past A's deadline
	require.NoError(t, b.RefreshAuth([]byte(tok), 0))
	waitArmed(t, ck)
	assert.Equal(t, welB.GetSessionId(), f.binding(t).SessionID)
	ck.Advance(35 * time.Second)
	waitSessionClosed(t, b)
}

// bindPausingStore holds BindDesktopGuestEpoch until released.
type bindPausingStore struct {
	store.Store
	entered, release chan struct{}
	opened           sync.Once
}

// pauseBind installs a bindPausingStore. The test's cleanup opens it too, so a
// failed test never tears down around a held bind.
func pauseBind(t *testing.T, f *desktopGuestFixture) *bindPausingStore {
	t.Helper()
	p := &bindPausingStore{Store: f.srv.store, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(p.open)
	f.srv.store = p
	return p
}

// open releases the bind for good. It is safe to call more than once.
func (p *bindPausingStore) open() { p.opened.Do(func() { close(p.release) }) }

func (p *bindPausingStore) BindDesktopGuestEpoch(ctx context.Context, bindingID, sessionID string, epoch int64, l store.DesktopGuestLaunch) (*store.DesktopGuestBinding, error) {
	close(p.entered)
	<-p.release
	return p.Store.BindDesktopGuestEpoch(ctx, bindingID, sessionID, epoch, l)
}

// A check-in entering while the bind is still in flight gets no credit: the
// session closes and the late bind cannot arm it.
func TestConduitDesktopCheckin_RefreshRacingPausedBindIsRefused(t *testing.T) {
	revalidated := make(chan struct{}, 1)
	ck := clock.NewFake(time.Now())
	f := newDesktopGuestFixtureWith(t, func(o *ConduitRelayOptions) {
		o.DesktopCheckin = desktops.CheckinConfig{Clock: ck}
		o.testHookRevalidated = func() { revalidated <- struct{}{} }
	})
	tok, _ := f.redeem(t)
	paused := pauseBind(t, f)

	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, paused.entered, "bind in flight")
	require.NoError(t, ls.RefreshAuth([]byte(tok), 0))
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, ls))
	paused.open()
	relaytest.Wait(t, revalidated, "bind returned")
	assert.Zero(t, ck.Pending(), "the refused session was never armed")
	f.waitBound(t, "")
}

// Launch deletion racing in-flight check-ins and deadline expiry ends cleanly.
func TestConduitDesktopCheckin_LaunchDeletionRacesRefreshAndExpiry(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	ctx := context.Background()
	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	waitArmed(t, ck)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 50 {
			if ls.RefreshAuth([]byte(tok), 0) != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		ck.Advance(35 * time.Second)
	}()
	go func() {
		defer wg.Done()
		_, err := f.store.MarkDesktopDeleting(ctx, f.d.ID, time.Now())
		assert.NoError(t, err)
		conduitForgetDesktopGuest(ctx, f.srv, f.d)
	}()
	wg.Wait()
	waitSessionClosed(t, ls)
	require.Eventually(t, func() bool { return ck.Pending() == 0 }, 10*time.Second, 10*time.Millisecond, "no timer left")
	assert.Empty(t, f.guestRows(t))
}

// admitGuest runs the pre-upgrade admission of one guest handshake.
func (f *desktopGuestFixture) admitGuest(t *testing.T, tok string) (conduitAdmission, *http.Request) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	a, ok := decideConduitDesktop(f.srv, httptest.NewRecorder(), r, tok, false)
	require.True(t, ok)
	return a, r
}

// A failed upgrade releases the connection it was admitted as, and only it.
func TestConduitDesktopCheckin_FailedUpgradeReleases(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, _ := f.redeem(t)

	a, r := f.admitGuest(t, tok)
	require.Equal(t, a.principal.SessionID, f.binding(t).SessionID)
	serveConduitDesktop(f.srv, httptest.NewRecorder(), r, a) // not hijackable
	assert.Empty(t, f.binding(t).SessionID, "no stranded session id")

	old, oldReq := f.admitGuest(t, tok)
	newer, _ := f.admitGuest(t, tok)
	serveConduitDesktop(f.srv, httptest.NewRecorder(), oldReq, old)
	assert.Equal(t, newer.principal.SessionID, f.binding(t).SessionID)
}

// Without its runtime or a reservation a guest callback fails closed.
func TestConduitDesktopCheckin_MissingRuntimeOrReservationFailsClosed(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, _ := f.redeem(t)
	ctx := context.Background()
	a, _ := f.admitGuest(t, tok)
	p := a.principal
	sess := relay.RefreshSession{SessionID: p.SessionID, EndpointIncarnation: p.Incarnation}
	ar := &conduitv1.AuthRefresh{Credential: []byte(tok)}

	assert.ErrorIs(t, f.srv.conduitRevalidatePrincipal(ctx, p), errConduitPrincipalNotServed)
	assert.ErrorIs(t, conduitRevalidateDesktop(ctx, f.srv, nil, p), errConduitPrincipalNotServed)
	assert.ErrorIs(t, conduitRevalidateDesktop(ctx, f.srv, a.rt, p), desktops.ErrCheckinNotPending)
	for _, rt := range []*conduitRuntime{nil, {}, a.rt} {
		err := conduitDesktopRefresh(ctx, f.srv, rt, p, sess, ar)
		assert.Equal(t, uint32(conduit.CloseUnauthenticated), conduit.CodeOf(err, 0))
	}
	assert.Zero(t, f.binding(t).ConnectionEpoch, "nothing was bound")
}

// The desktop check-in deadline does not apply to agent or broker sessions.
func TestConduitDesktopCheckin_AgentAndBrokerSessionsUnaffected(t *testing.T) {
	f, ck, _ := newCheckinFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	broker := f.dialAs(t, f.brokerID, f.secret)

	agent := &store.Agent{ID: tid("checkin-agent"), Slug: "checkin-agent", Name: "a", ProjectID: f.d.ProjectID, Phase: "running"}
	require.NoError(t, f.store.CreateAgent(ctx, agent))
	agentTok, err := f.srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	d := &ws.Dialer{URL: f.wsURL("/api/v1/conduit"), Header: func(context.Context) (http.Header, error) {
		return http.Header{"X-Scion-Agent-Token": {agentTok}}, nil
	}}
	s, _, err := conduit.Dial(ctx, d, conduit.Config{Clock: clock.Real()}, relaytest.AgentHello(agent.ID, "", ""))
	require.NoError(t, err)
	agentSession := s.(conduit.LocalSession)
	t.Cleanup(func() { _ = agentSession.Close() })

	assert.Zero(t, ck.Pending(), "no check-in deadline for agents or brokers")
	ck.Advance(time.Hour)
	require.NoError(t, agentSession.RefreshAuth([]byte(agentTok), 0))
	assertSessionOpen(t, agentSession)
	assertSessionOpen(t, broker)
	ps, err := f.regStore.ListPrincipalSessions(ctx, registry.PrincipalAgent, agent.ID)
	require.NoError(t, err)
	assert.Len(t, ps.Sessions, 1)
}

// gatedCheckStore holds every CheckDesktopGuestSession, ignoring ctx.
type gatedCheckStore struct {
	store.Store
	entered, release, returned chan struct{}
	calls                      atomic.Int32
	opened                     sync.Once
}

// open releases every held and later check. It is safe to call more than once.
func (g *gatedCheckStore) open() { g.opened.Do(func() { close(g.release) }) }

func (g *gatedCheckStore) CheckDesktopGuestSession(ctx context.Context, bindingID, sessionID, hash string, l store.DesktopGuestLaunch, now time.Time) (*store.DesktopGuestBinding, error) {
	g.calls.Add(1)
	g.entered <- struct{}{}
	<-g.release
	b, err := g.Store.CheckDesktopGuestSession(context.WithoutCancel(ctx), bindingID, sessionID, hash, l, now)
	g.returned <- struct{}{}
	return b, err
}

// gate installs a gatedCheckStore, opened by the test's cleanup at the latest.
func gate(t *testing.T, f *desktopGuestFixture) *gatedCheckStore {
	t.Helper()
	g := &gatedCheckStore{Store: f.srv.store, entered: make(chan struct{}, 16), release: make(chan struct{}), returned: make(chan struct{}, 16)}
	t.Cleanup(g.open)
	f.srv.store = g
	return g
}

// trafficGuest is a guest session whose Ping traffic is driven and observed.
type trafficGuest struct {
	ls       conduit.LocalSession
	welcome  *conduitv1.Welcome
	clk      *clock.Fake
	interval time.Duration
	pongs    chan struct{}
	seen     atomic.Int32
}

func dialTrafficGuest(t *testing.T, f *desktopGuestFixture, tok string) *trafficGuest {
	t.Helper()
	g := &trafficGuest{clk: clock.NewFake(time.Now()), pongs: make(chan struct{}, 64)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := &ws.Dialer{URL: f.wsURL("/api/v1/conduit"), Header: func(context.Context) (http.Header, error) {
		return http.Header{"Authorization": {"Bearer " + tok}}, nil
	}}
	// A Pong can arrive before the writer stops its write timer, which runs
	// on g.clk; keep that timer out of reach of the test's advances.
	s, w, err := conduit.Dial(ctx, d, conduit.Config{Clock: g.clk, WriteWait: 24 * time.Hour, Interceptor: func(dir conduit.Direction, fr *conduitv1.Frame) []*conduitv1.Frame {
		if dir == conduit.Inbound && fr.GetPong() != nil {
			g.seen.Add(1)
			g.pongs <- struct{}{}
		}
		return []*conduitv1.Frame{fr}
	}}, f.hello())
	require.NoError(t, err)
	g.ls, g.welcome = s.(conduit.LocalSession), w
	g.interval = time.Duration(w.GetPingIntervalMs()) * time.Millisecond
	require.Positive(t, g.interval)
	t.Cleanup(func() { _ = g.ls.Close() })
	return g
}

// ping sends one Ping and waits for the relay's Pong.
func (g *trafficGuest) ping(t *testing.T) {
	t.Helper()
	g.clk.Advance(g.interval)
	relaytest.Wait(t, g.pongs, "pong from the relay")
}

// Real Ping traffic during a blocked evaluation neither credits nor delays
// the deadline, and the late success arms nothing.
func TestConduitDesktopCheckin_TrafficDuringBlockedEvaluationGivesNoCredit(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	gated := gate(t, f)
	g := dialTrafficGuest(t, f, tok)
	waitArmed(t, ck)
	ck.Advance(30 * time.Second)
	require.NoError(t, g.ls.RefreshAuth([]byte(tok), 0))
	relaytest.Wait(t, gated.entered, "evaluation blocked")
	for range 3 {
		g.ping(t)
	}
	ck.Advance(5*time.Second - time.Nanosecond)
	for range 3 {
		g.ping(t)
	}
	assertSessionOpen(t, g.ls)
	t.Logf("pongs observed while evaluation blocked, before the deadline: %d", g.seen.Load())
	ck.Advance(time.Nanosecond)
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, g.ls), "closed at the original deadline, evaluator still blocked")
	assert.Zero(t, ck.Pending())

	gated.open() // late success
	relaytest.Wait(t, gated.returned, "late check result")
	f.waitBound(t, "")
	assert.Zero(t, ck.Pending(), "late success armed nothing")
	assert.Equal(t, int32(1), gated.calls.Load())
}

// Refreshes coalesced behind a blocked one earn no deadline of their own.
func TestConduitDesktopCheckin_CoalescedRefreshesGiveNoCredit(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	gated := gate(t, f)
	g := dialTrafficGuest(t, f, tok)
	waitArmed(t, ck)
	ck.Advance(10 * time.Second)
	require.NoError(t, g.ls.RefreshAuth([]byte(tok), 0))
	relaytest.Wait(t, gated.entered, "first evaluation blocked")
	for range 5 {
		require.NoError(t, g.ls.RefreshAuth([]byte(tok), 0))
	}
	g.ping(t)
	assert.Equal(t, int32(1), gated.calls.Load(), "later frames wait behind the first")
	ck.Advance(3 * time.Second)
	gated.release <- struct{}{} // only this one commits
	relaytest.Wait(t, gated.entered, "the coalesced evaluation")
	waitArmed(t, ck)
	ck.Advance(35*time.Second - time.Nanosecond)
	g.ping(t)
	assertSessionOpen(t, g.ls)
	ck.Advance(time.Nanosecond)
	waitSessionClosed(t, g.ls)
	gated.open()
	assert.Equal(t, int32(2), gated.calls.Load(), "six frames, two evaluations")
	f.waitBound(t, "")
	assert.Zero(t, ck.Pending())
}

// A check-in entered after the arm reads current state.
func TestConduitDesktopCheckin_PostArmEntryChecksCurrentState(t *testing.T) {
	f, ck, tok := newCheckinFixture(t)
	ls, wel, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	waitArmed(t, ck)
	f.waitBound(t, wel.GetSessionId())
	rt := f.srv.conduit.Load()
	other := f.guestRows(t)[0].Session
	other.SessionID, other.RelayGeneration = tid("other"), rt.relay.Generation()
	ctx := context.Background()
	_, err = rt.registry.InsertSessionWithNextEpoch(ctx, other)
	require.NoError(t, err)
	_, err = rt.registry.DeleteSessionCAS(ctx, other.SessionID, other.RelayInstanceID, other.RelayGeneration)
	require.NoError(t, err)
	assertSessionOpen(t, ls)
	require.NoError(t, ls.RefreshAuth([]byte(tok), 0))
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, ls))
	assert.Zero(t, ck.Pending())
}

// armCounter counts initial/renewed deadline timers.
type armCounter struct {
	*clock.Fake
	arms atomic.Int32
}

func (a *armCounter) AfterFunc(d time.Duration, f func()) clock.Timer {
	if d == desktops.DefaultInitialCheckinDeadline {
		a.arms.Add(1)
	}
	return a.Fake.AfterFunc(d, f)
}

type bindFailStore struct{ store.Store }

func (bindFailStore) BindDesktopGuestEpoch(context.Context, string, string, int64, store.DesktopGuestLaunch) (*store.DesktopGuestBinding, error) {
	return nil, errors.New("bind unavailable")
}

func newArmCountingFixture(t *testing.T) (*desktopGuestFixture, *armCounter, chan struct{}, string) {
	t.Helper()
	ck := &armCounter{Fake: clock.NewFake(time.Now())}
	revalidated := make(chan struct{}, 4)
	f := newDesktopGuestFixtureWith(t, func(o *ConduitRelayOptions) {
		o.DesktopCheckin = desktops.CheckinConfig{Clock: ck}
		o.testHookRevalidated = func() { revalidated <- struct{}{} }
	})
	tok, _ := f.redeem(t)
	return f, ck, revalidated, tok
}

// assertRecordRemoved proves no record remains: the id can be reserved again.
func assertRecordRemoved(t *testing.T, f *desktopGuestFixture, sessionID string) {
	t.Helper()
	tr := f.srv.conduit.Load().checkins
	require.Eventually(t, func() bool {
		r, err := tr.Reserve(sessionID)
		if err == nil {
			tr.Disarm(r)
		}
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "record removed")
}

// A refused bind leaves a never-armed reservation that is removed.
func TestConduitDesktopCheckin_NeverArmedBindFailureIsCleanedUp(t *testing.T) {
	f, ck, revalidated, tok := newArmCountingFixture(t)
	f.srv.store = bindFailStore{f.srv.store}
	ls, wel, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, revalidated, "revalidation")
	waitSessionClosed(t, ls)
	assertRecordRemoved(t, f, wel.GetSessionId())
	assert.Zero(t, ck.arms.Load(), "never armed")
	assert.Zero(t, ck.Pending())
}

// A disconnect the relay has seen while the bind is in flight creates no
// deadline timer, and leaves the session's end reason unchanged.
func TestConduitDesktopCheckin_DisconnectDuringPausedBind(t *testing.T) {
	f, ck, revalidated, tok := newArmCountingFixture(t)
	paused := pauseBind(t, f)
	ls, wel, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, paused.entered, "bind in flight")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	relaySide, _, ok := f.srv.conduit.Load().relay.Local(ctx, wel.GetSessionId())
	require.True(t, ok)
	require.NoError(t, ls.Close())
	relaytest.Wait(t, relaySide.Done(), "relay saw the disconnect")
	ended := relaySide.Err()
	paused.open()
	relaytest.Wait(t, revalidated, "bind returned")
	assertRecordRemoved(t, f, wel.GetSessionId())
	assert.Zero(t, ck.arms.Load(), "a disconnected session is never armed")
	assert.Zero(t, ck.Pending())
	assert.Equal(t, ended, relaySide.Err(), "the session end is unchanged")
	f.waitBound(t, "")
}

// A disconnect right after the arm stops the one timer, releases only that
// connection and frees the record for a successor.
func TestConduitDesktopCheckin_DisconnectAfterArmReleasesAndFrees(t *testing.T) {
	f, ck, revalidated, tok := newArmCountingFixture(t)
	ls, wel, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, revalidated, "armed")
	assert.Equal(t, int32(1), ck.arms.Load(), "healthy admission arms once")
	assert.Equal(t, 1, ck.Pending())
	require.NoError(t, ls.Close())
	assertRecordRemoved(t, f, wel.GetSessionId())
	f.waitBound(t, "")
	assert.Zero(t, ck.Pending())

	next, welNext, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, revalidated, "successor armed")
	f.waitBound(t, welNext.GetSessionId())
	assert.Equal(t, int32(2), ck.arms.Load())
	released, err := f.creds.Release(context.Background(), f.binding(t).ID, wel.GetSessionId())
	require.NoError(t, err)
	assert.False(t, released, "the predecessor's release touches nothing")
	assertSessionOpen(t, next)
}
