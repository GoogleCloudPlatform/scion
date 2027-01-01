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
	"net/http"
	"net/http/httptest"
	"sync"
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
	require.Eventually(t, func() bool { return len(f.guestRows(t)) == 1 }, 10*time.Second, 10*time.Millisecond)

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
}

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
	paused := &bindPausingStore{Store: f.srv.store, entered: make(chan struct{}), release: make(chan struct{})}
	f.srv.store = paused

	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	relaytest.Wait(t, paused.entered, "bind in flight")
	require.NoError(t, ls.RefreshAuth([]byte(tok), 0))
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, ls))
	close(paused.release)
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
