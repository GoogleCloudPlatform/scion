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

package desktops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/target"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/guestwatch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// These tests run Watch issuance and renewal against real persisted desktop
// and guest binding state (SQLite), a real relay and registry, and the real
// guest end (guestwatch) on a real guest Conduit session.

const watchIssuer = "scion-hub"

// rfbCapture is a minimal RFB 3.8 capture source answering every
// FramebufferUpdateRequest with a 1x1 raw frame.
func rfbCapture(t *testing.T) func(context.Context) (io.ReadWriteCloser, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				read := func(n int) []byte {
					b := make([]byte, n)
					if _, err := io.ReadFull(c, b); err != nil {
						return nil
					}
					return b
				}
				_, _ = c.Write([]byte("RFB 003.008\n"))
				read(12)
				_, _ = c.Write([]byte{1, 1})
				read(1)
				_, _ = c.Write([]byte{0, 0, 0, 0})
				read(1)
				_, _ = c.Write([]byte{0, 1, 0, 1, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0, 0, 0, 0, 0})
				for {
					h := read(1)
					if h == nil || h[0] != 3 {
						return
					}
					read(9)
					_, _ = c.Write([]byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0, 1, 0, 0, 0, 0, 0x5a, 0, 0, 0})
				}
			}(c)
		}
	}()
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
}

type watchEnv struct {
	*guestEnv
	rw      *relaytest.World
	node    *relaytest.Node
	desk    *store.Desktop
	token   *GuestToken
	signer  *grant.Signer
	keys    *target.KeyHolder
	capture func(context.Context) (io.ReadWriteCloser, error)
	wg      *WatchGrants
	allowed atomic.Bool
}

func newWatchEnv(t *testing.T) *watchEnv {
	t.Helper()
	e := &watchEnv{guestEnv: newGuestEnv(t), capture: rfbCapture(t)}
	e.desk = e.createDesktop(t, "Watch", "req-watch")
	require.Equal(t, store.DesktopDispatchConfirmed, e.desk.DispatchState)
	e.token, _ = e.redeemFresh(t, e.desk)

	now := time.Now()
	k, err := grant.NewRingKey(now.Add(-time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	ring := grant.KeyRing{Keys: []grant.RingKey{k}}
	e.signer, err = ring.Signer(now)
	require.NoError(t, err)
	e.keys = &target.KeyHolder{}
	require.NoError(t, e.keys.Set(ring.PublicKeys(now)))

	e.rw = relaytest.NewWorld(t)
	e.node = e.rw.StartNode("hub-a", nil)
	e.rw.SetPrincipal("guest", relay.Principal{
		Kind: registry.PrincipalDesktop, ID: e.desk.AllocationID, ProjectID: e.desk.ProjectID,
		ExecScope: e.desk.ID, Incarnation: strconv.FormatInt(e.desk.Incarnation, 10),
	})
	e.allowed.Store(true)
	e.wg = e.grants(e.node)
	return e
}

func (e *watchEnv) grants(n *relaytest.Node) *WatchGrants {
	return &WatchGrants{
		Desktops: e.st, Guests: e.g, Live: RelayWatchLive{Relay: n.Relay, Registry: e.rw.Registry},
		Signer: func(time.Time) (*grant.Signer, error) { return e.signer, nil },
		Issuer: watchIssuer,
		Authorize: func(_ context.Context, d *store.Desktop, subject string) error {
			if !e.allowed.Load() || subject != "user:viewer-1" {
				return errors.New("not a member")
			}
			return nil
		},
	}
}

// guest is one guest process: its watch end and its Conduit session.
type watchGuest struct {
	g       *guestwatch.Guest
	welcome sessionWelcome
	ls      conduit.LocalSession
}

type sessionWelcome struct {
	SessionID string
	Epoch     int64
}

// connect dials a guest Conduit session to node n and admits and binds it as
// the hub's production path does: the workload token admits the connection,
// and the relay-assigned epoch is bound to it.
func (e *watchEnv) connect(t *testing.T, n *relaytest.Node) *watchGuest {
	t.Helper()
	exp := e.token.ExpiresAt
	g := &guestwatch.Guest{
		AllocationID: e.desk.AllocationID, ProjectID: e.desk.ProjectID, Keys: e.keys,
		Replay: grant.NewMemoryReplayCache(time.Now, 0), Issuer: watchIssuer, ClockSkew: 5 * time.Second,
		CredentialExpiry: func() time.Time { return exp },
		DialCapture:      e.capture,
	}
	ls, wel := n.MustDial("guest", guestwatch.Hello(e.desk.AllocationID, strconv.FormatInt(e.desk.Incarnation, 10)), g.Configure(conduit.Config{}))
	e.admit(t, wel.GetSessionId(), wel.GetConnectionEpoch())
	return &watchGuest{g: g, welcome: sessionWelcome{wel.GetSessionId(), wel.GetConnectionEpoch()}, ls: ls}
}

func (e *watchEnv) admit(t *testing.T, sessionID string, epoch int64) {
	t.Helper()
	ctx := context.Background()
	b, err := e.g.AdmitConnection(ctx, e.token.Token, sessionID)
	require.NoError(t, err)
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, sessionID, epoch))
}

func (e *watchEnv) request() WatchRequest {
	return WatchRequest{ProjectID: e.desk.ProjectID, DesktopID: e.desk.ID, Subject: "user:viewer-1"}
}

// watchFrame runs the RFB handshake on st and reads one frame.
func watchFrame(t *testing.T, st conduit.Stream) {
	t.Helper()
	read := func(n int) []byte {
		b := make([]byte, n)
		_, err := io.ReadFull(st, b)
		require.NoError(t, err)
		return b
	}
	require.Equal(t, "RFB 003.008\n", string(read(12)))
	_, _ = st.Write([]byte("RFB 003.008\n"))
	read(2)
	_, _ = st.Write([]byte{1})
	read(4)
	_, _ = st.Write([]byte{1})
	read(24)
	_, _ = st.Write([]byte{3, 0, 0, 0, 0, 0, 0, 1, 0, 1})
	fr := read(20)
	require.Equal(t, byte(0x5a), fr[16], "a real frame from the guest capture source")
}

func openWatch(t *testing.T, n *relaytest.Node, g *WatchGrant) (conduit.Stream, relay.TargetStream, conduit.LocalSession, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return OpenWatch(ctx, n.Relay, g)
}

func assertWatchDenied(t *testing.T, err error, cause WatchRefusal) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, ErrWatchDenied)
	if cause != "" {
		assert.Equal(t, cause, WatchCause(err), "%v", err)
	}
}

// Issuance pins the exact guest connection and caps the deadline at the
// guest credential expiry; the stream reaches the real capture source; a
// renewal with fresh checks is accepted by the guest.
func TestWatchIssueOpenAndRenew(t *testing.T) {
	e := newWatchEnv(t)
	wg := e.connect(t, e.node)
	g, err := e.wg.Issue(context.Background(), e.request())
	require.NoError(t, err)
	assert.Equal(t, grant.Target{Kind: grant.TargetKindDesktop, ID: e.desk.AllocationID,
		EndpointIncarnation: strconv.FormatInt(e.desk.Incarnation, 10), SessionID: wg.welcome.SessionID, ConnectionEpoch: wg.welcome.Epoch}, g.Claims.Target)
	assert.Equal(t, grant.DesktopWatchParams(), g.Claims.Stream.Params)
	assert.False(t, g.Claims.AuthzUntil.After(e.token.ExpiresAt), "deadline capped at the credential expiry")

	st, ids, _, err := openWatch(t, e.node, g)
	require.NoError(t, err)
	watchFrame(t, st)

	r, err := e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
	require.NoError(t, err)
	assert.False(t, r.AuthzUntil.After(e.token.ExpiresAt))
	got := make(chan error, 1)
	wg.g.OnRenewal = func(_ uint32, _ time.Time, err error) { got <- err }
	rs, _, ok := e.node.Relay.Local(context.Background(), wg.welcome.SessionID)
	require.True(t, ok)
	require.NoError(t, rs.RefreshAuth(r.Token, ids.StreamID))
	err = relaytest.Wait(t, got, "renewal outcome")
	// The renewal is valid; it may not move the deadline when the interval
	// is already capped, but it must not be refused as untracked or
	// mismatched.
	if err != nil {
		require.ErrorIs(t, err, grant.ErrAuthzUntil)
	}

	// The viewer must be authorized at renewal too.
	e.allowed.Store(false)
	_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
	assertWatchDenied(t, err, WatchUnauthorized)
}

// Connection replacement between the eligibility read and delivery: for
// both issuance and renewal, a disconnect or replacement that lands after
// the durable eligibility check yields no grant, no extension and no
// retargeting; the replacement gets its own grant only through a fresh
// issuance.
func TestWatchReplacementDuringIssueAndRenew(t *testing.T) {
	t.Run("issue/disconnect", func(t *testing.T) {
		e := newWatchEnv(t)
		a := e.connect(t, e.node)
		e.wg.afterEligibility = func() { _ = a.ls.Close(); waitGone(t, e.node, a.welcome.SessionID) }
		_, err := e.wg.Issue(context.Background(), e.request())
		assertWatchDenied(t, err, WatchStaleConnection)
	})
	t.Run("issue/replace", func(t *testing.T) {
		e := newWatchEnv(t)
		e.connect(t, e.node)
		var b *watchGuest
		e.wg.afterEligibility = func() { b = e.connect(t, e.node) }
		_, err := e.wg.Issue(context.Background(), e.request())
		assertWatchDenied(t, err, WatchStaleConnection)
		// Fresh issuance targets B, and only B.
		e.wg.afterEligibility = nil
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		assert.Equal(t, b.welcome.SessionID, g.Claims.Target.SessionID)
		assert.Equal(t, b.welcome.Epoch, g.Claims.Target.ConnectionEpoch)
		st, _, _, err := openWatch(t, e.node, g)
		require.NoError(t, err)
		watchFrame(t, st)
	})
	t.Run("renew/replace", func(t *testing.T) {
		e := newWatchEnv(t)
		e.connect(t, e.node)
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		_, ids, _, err := openWatch(t, e.node, g)
		require.NoError(t, err)
		e.wg.afterEligibility = func() { e.connect(t, e.node) }
		_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
		assertWatchDenied(t, err, WatchStaleConnection)
		// Later renewals for A's stream stay refused: A is no longer bound.
		e.wg.afterEligibility = nil
		_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
		assertWatchDenied(t, err, WatchStaleConnection)
		// A's old grant cannot open a stream on the replacement.
		cur, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		stale := *g
		stale.Claims.Target.SessionID = cur.Claims.Target.SessionID // route to B, grant still names A
		stale.Want = cur.Want
		_, _, _, err = openWatch(t, e.node, &stale)
		require.Error(t, err, "a grant for A must not open on B")
	})
	t.Run("renew/disconnect", func(t *testing.T) {
		e := newWatchEnv(t)
		a := e.connect(t, e.node)
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		_, ids, _, err := openWatch(t, e.node, g)
		require.NoError(t, err)
		e.wg.afterEligibility = func() { _ = a.ls.Close(); waitGone(t, e.node, a.welcome.SessionID) }
		_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
		assertWatchDenied(t, err, WatchStaleConnection)
	})
}

func waitGone(t *testing.T, n *relaytest.Node, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		ls, _, ok := n.Relay.Local(ctx, sessionID)
		cancel()
		if !ok || ls.Err() != nil {
			return
		}
		select {
		case <-ls.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("session %s still live", sessionID)
}

// A surviving durable binding with no live transport (a crash while bound,
// or a Hub restart) grants nothing even though durable eligibility holds;
// after a Hub restart the guest's fresh authorized reconnect is served from
// persisted state alone.
func TestWatchDurableEligibilityAloneGrantsNothing(t *testing.T) {
	e := newWatchEnv(t)
	a := e.connect(t, e.node)
	// Crash: the transport ends with no release, so the binding still names A.
	_ = a.ls.Close()
	waitGone(t, e.node, a.welcome.SessionID)
	b, err := e.st.GetDesktopGuestBindingByLaunch(context.Background(), e.desk.AllocationID, e.desk.Incarnation)
	require.NoError(t, err)
	require.Equal(t, a.welcome.SessionID, b.SessionID)
	m, err := e.g.Media(context.Background(), b.ID, a.welcome.SessionID, a.welcome.Epoch)
	require.NoError(t, err)
	require.True(t, m.Eligible, "durable eligibility survives the crash")
	_, err = e.wg.Issue(context.Background(), e.request())
	assertWatchDenied(t, err, WatchStaleConnection)

	// Hub restart: a new relay and a new grant service see only persisted
	// state, which still names A.
	e.node.Relay.Kill()
	n2 := e.rw.StartNode("hub-b", nil)
	wg2 := e.grants(n2)
	_, err = wg2.Issue(context.Background(), e.request())
	require.Error(t, err)
	// Fresh authorized reconnect to the restarted Hub.
	c := e.connect(t, n2)
	g, err := wg2.Issue(context.Background(), e.request())
	require.NoError(t, err)
	assert.Equal(t, c.welcome.SessionID, g.Claims.Target.SessionID)
	assert.Greater(t, g.Claims.Target.ConnectionEpoch, a.welcome.Epoch)
	st, _, _, err := openWatch(t, n2, g)
	require.NoError(t, err)
	watchFrame(t, st)
}

// A direct Bind of a lower epoch is refused by the authoritative epoch
// guard; without the guard, a lower durable epoch still yields no grant
// because issuance requires the registry's current epoch for the live
// session.
func TestWatchDirectLowerBind(t *testing.T) {
	e := newWatchEnv(t)
	a := e.connect(t, e.node)
	ctx := context.Background()
	_, wel := e.node.MustDial("guest", guestwatch.Hello(e.desk.AllocationID, strconv.FormatInt(e.desk.Incarnation, 10)), conduit.Config{})
	require.Greater(t, wel.GetConnectionEpoch(), a.welcome.Epoch)
	b, err := e.g.AdmitConnection(ctx, e.token.Token, wel.GetSessionId())
	require.NoError(t, err)

	guarded := *e.g
	guarded.CurrentEpoch = func(ctx context.Context, alloc string) (int64, error) {
		ps, err := e.rw.Inner.ListPrincipalSessions(ctx, registry.PrincipalDesktop, alloc)
		return ps.CurrentEpoch, err
	}
	err = guarded.BindEpoch(ctx, b.ID, wel.GetSessionId(), a.welcome.Epoch)
	require.ErrorIs(t, err, ErrGuestDenied)
	assert.Equal(t, store.DesktopGuestStaleEpoch, GuestCause(err))

	// Unguarded lower bind (bypassing the relay's admission path).
	require.NoError(t, e.g.BindEpoch(ctx, b.ID, wel.GetSessionId(), a.welcome.Epoch))
	_, err = e.wg.Issue(ctx, e.request())
	assertWatchDenied(t, err, WatchStaleConnection)
}

// Structurally complete targets that are revoked or superseded fail at
// issuance and at renewal, as do stale-but-unexpired sessions and targets
// in another project.
func TestWatchCompleteTargetIsNotAuthority(t *testing.T) {
	t.Run("revoked", func(t *testing.T) {
		e := newWatchEnv(t)
		e.connect(t, e.node)
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		_, ids, _, err := openWatch(t, e.node, g)
		require.NoError(t, err)
		_, err = e.g.Revoke(context.Background(), e.desk.ID, "", "test")
		require.NoError(t, err)
		_, err = e.wg.Issue(context.Background(), e.request())
		assertWatchDenied(t, err, WatchNoLaunch)
		_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
		assertWatchDenied(t, err, WatchNoLaunch)
	})
	t.Run("superseded target", func(t *testing.T) {
		e := newWatchEnv(t)
		e.connect(t, e.node)
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		for _, mutate := range map[string]func(*grant.Claims){
			"older incarnation": func(c *grant.Claims) { c.Target.EndpointIncarnation = "0" },
			"older epoch":       func(c *grant.Claims) { c.Target.ConnectionEpoch-- },
			"other session":     func(c *grant.Claims) { c.Target.SessionID = "other" },
			"other allocation":  func(c *grant.Claims) { c.Target.ID = "alloc-other" },
		} {
			c := g.Claims
			mutate(&c)
			_, err := e.wg.Renew(context.Background(), e.desk.ID, c, 2)
			assertWatchDenied(t, err, WatchStaleConnection)
		}
		other := g.Claims
		other.ProjectID = "another-project"
		_, err = e.wg.Renew(context.Background(), e.desk.ID, other, 2)
		assertWatchDenied(t, err, WatchNoLaunch)
		req := e.request()
		req.ProjectID = "another-project"
		_, err = e.wg.Issue(context.Background(), req)
		assertWatchDenied(t, err, WatchNoLaunch)
	})
	t.Run("stale but unexpired session", func(t *testing.T) {
		e := newWatchEnv(t)
		e.connect(t, e.node)
		g, err := e.wg.Issue(context.Background(), e.request())
		require.NoError(t, err)
		e.rw.Advance(time.Hour) // registry clock: the session row and relay go stale
		_, err = e.wg.Issue(context.Background(), e.request())
		assertWatchDenied(t, err, WatchNotAdmissible)
		_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, 2)
		assertWatchDenied(t, err, WatchNotAdmissible)
	})
	t.Run("not connected", func(t *testing.T) {
		e := newWatchEnv(t)
		_, err := e.wg.Issue(context.Background(), e.request())
		assertWatchDenied(t, err, WatchNotConnected)
	})
}

// deadTransport reports the wrapped live view unchanged, except that while
// dead is set the session's transport reads as ended although its relay
// entry and registry row are still present and admissible.
type deadTransport struct {
	inner WatchLive
	dead  atomic.Bool
}

func (d *deadTransport) GuestSession(ctx context.Context, sessionID string, want registry.Want) (WatchSession, error) {
	s, err := d.inner.GuestSession(ctx, sessionID, want)
	if d.dead.Load() {
		s.Live = false
	}
	return s, err
}

// A registered but dead transport is refused even though every other
// check (binding, epoch, relay generation, registry admission, durable
// eligibility) holds; the same session with live transport is issued.
func TestWatchRegisteredButDeadTransport(t *testing.T) {
	e := newWatchEnv(t)
	e.connect(t, e.node)
	live := &deadTransport{inner: e.wg.Live}
	e.wg.Live = live

	g, err := e.wg.Issue(context.Background(), e.request())
	require.NoError(t, err, "healthy transport")
	_, ids, _, err := openWatch(t, e.node, g)
	require.NoError(t, err)

	live.dead.Store(true)
	s, err := live.GuestSession(context.Background(), g.Claims.Target.SessionID, g.Want)
	require.NoError(t, err)
	require.True(t, s.Admission.Admissible, "the registry still admits the session")
	require.Equal(t, g.Claims.Target.ConnectionEpoch, s.Record.ConnectionEpoch)
	_, err = e.wg.Issue(context.Background(), e.request())
	assertWatchDenied(t, err, WatchStaleConnection)
	_, err = e.wg.Renew(context.Background(), e.desk.ID, g.Claims, ids.StreamID)
	assertWatchDenied(t, err, WatchStaleConnection)

	live.dead.Store(false)
	_, err = e.wg.Issue(context.Background(), e.request())
	require.NoError(t, err, "transport live again")
}

// A guest credential about to expire yields no grant.
func TestWatchCredentialExpiryCaps(t *testing.T) {
	e := newWatchEnv(t)
	e.connect(t, e.node)
	e.wg.Now = func() time.Time { return e.token.ExpiresAt.Add(-500 * time.Millisecond) }
	_, err := e.wg.Issue(context.Background(), e.request())
	require.Error(t, err)
	e.wg.Now = func() time.Time { return e.token.ExpiresAt.Add(-90 * time.Second) }
	g, err := e.wg.Issue(context.Background(), e.request())
	require.NoError(t, err)
	assert.True(t, g.Claims.AuthzUntil.Equal(e.token.ExpiresAt.Truncate(time.Second)), "authz_until %v, credential %v", g.Claims.AuthzUntil, e.token.ExpiresAt)
}

// relayGenOverride wraps a live WatchLive view and overrides only the observed
// session and relay generations, leaving transport liveness, identity, epoch,
// and registry admission untouched.
type relayGenOverride struct {
	inner     WatchLive
	recordGen atomic.Int64
	relayGen  atomic.Int64
}

func (r *relayGenOverride) GuestSession(ctx context.Context, sessionID string, want registry.Want) (WatchSession, error) {
	s, err := r.inner.GuestSession(ctx, sessionID, want)
	s.Record.RelayGeneration = r.recordGen.Load()
	s.RelayGeneration = r.relayGen.Load()
	return s, err
}

// Isolated Hub relay-generation guard: when every other check (live transport,
// desktop identity, bound connection epoch, registry admission, and durable
// eligibility) holds, an older positive record generation or non-positive
// generation refuses both Issue and Renew with WatchStaleConnection and nil
// grant/renewal. Restoring matched positive generation (> 1) succeeds.
func TestWatchStaleRelayGenerationGuard(t *testing.T) {
	ctx := context.Background()
	e := newWatchEnv(t)
	e.connect(t, e.node)

	live := &relayGenOverride{inner: e.wg.Live}
	live.recordGen.Store(2)
	live.relayGen.Store(2)
	e.wg.Live = live

	openGrant, err := e.wg.Issue(ctx, e.request())
	require.NoError(t, err, "initial matched positive generation (> 1) must succeed")
	require.True(t, openGrant != nil, "expected non-nil open grant")
	st, ids, _, err := openWatch(t, e.node, openGrant)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	assertEligibleExceptGen := func(t *testing.T, wantRecordGen, wantRelayGen int64) {
		t.Helper()
		s, err := live.GuestSession(ctx, openGrant.Claims.Target.SessionID, openGrant.Want)
		require.NoError(t, err)
		require.True(t, s.Live)
		require.Equal(t, openGrant.Claims.Target.SessionID, s.Record.SessionID)
		require.Equal(t, registry.PrincipalDesktop, s.Record.PrincipalKind)
		require.Equal(t, openGrant.Claims.Target.ID, s.Record.PrincipalID)
		require.Equal(t, openGrant.Claims.Target.ConnectionEpoch, s.Record.ConnectionEpoch)
		require.True(t, s.Admission.Admissible)
		require.Equal(t, wantRecordGen, s.Record.RelayGeneration)
		require.Equal(t, wantRelayGen, s.RelayGeneration)
	}

	// Stale record generation: 1 <= r.RelayGeneration < s.RelayGeneration.
	live.recordGen.Store(1)
	live.relayGen.Store(2)
	assertEligibleExceptGen(t, 1, 2)

	g, err := e.wg.Issue(ctx, e.request())
	assert.True(t, g == nil, "expected nil grant on stale relay generation")
	assertWatchDenied(t, err, WatchStaleConnection)
	assert.Contains(t, err.Error(), "session relay generation 1 is not the current 2")

	r, err := e.wg.Renew(ctx, e.desk.ID, openGrant.Claims, ids.StreamID)
	assert.True(t, r == nil, "expected nil renewal on stale relay generation")
	assertWatchDenied(t, err, WatchStaleConnection)
	assert.Contains(t, err.Error(), "session relay generation 1 is not the current 2")

	// Equal non-positive generations (0 and -1).
	for _, gen := range []int64{0, -1} {
		live.recordGen.Store(gen)
		live.relayGen.Store(gen)
		assertEligibleExceptGen(t, gen, gen)
		wantMsg := fmt.Sprintf("session relay generation %d is not the current %d", gen, gen)

		g, err := e.wg.Issue(ctx, e.request())
		assert.True(t, g == nil, "expected nil grant on stale relay generation")
		assertWatchDenied(t, err, WatchStaleConnection)
		assert.Contains(t, err.Error(), wantMsg)

		r, err := e.wg.Renew(ctx, e.desk.ID, openGrant.Claims, ids.StreamID)
		assert.True(t, r == nil, "expected nil renewal on stale relay generation")
		assertWatchDenied(t, err, WatchStaleConnection)
		assert.Contains(t, err.Error(), wantMsg)
	}

	// Positive control: restore matched positive generation (> 1).
	live.recordGen.Store(2)
	live.relayGen.Store(2)
	assertEligibleExceptGen(t, 2, 2)

	g, err = e.wg.Issue(ctx, e.request())
	require.NoError(t, err)
	require.True(t, g != nil, "expected non-nil grant on matched positive relay generation")

	r, err = e.wg.Renew(ctx, e.desk.ID, openGrant.Claims, ids.StreamID)
	require.NoError(t, err)
	require.True(t, r != nil, "expected non-nil renewal on matched positive relay generation")
}

// assertWatchGrantCryptographicallyValid verifies g's signature, expected
// signed claims (including NotBefore, Expiry, AuthzUntil), and guest
// credential validity without consuming replay state or logging raw token/JTI.
func assertWatchGrantCryptographicallyValid(t *testing.T, e *watchEnv, g *WatchGrant) {
	t.Helper()
	now := time.Now()
	rc, err := grant.VerifyRecheck(g.Token, e.keys, grant.RecheckExpectation{
		Issuer:   watchIssuer,
		Target:   g.Claims.Target,
		OpenJTI:  g.Claims.JTI,
		StreamID: 1,
	}, now)
	require.NoError(t, err, "pre-crash grant must retain a valid cryptographic signature and expected binding")
	require.False(t, rc.Renewal)
	require.Equal(t, watchIssuer, rc.Issuer)
	require.Equal(t, g.Claims.Subject, rc.Subject)
	require.Equal(t, g.Claims.ProjectID, rc.ProjectID)
	require.Equal(t, g.Claims.Target, rc.Target)
	require.True(t, rc.Stream.Equal(g.Claims.Stream))
	require.Equal(t, grant.ViaWatch, rc.Via)
	require.True(t, rc.NotBefore.Equal(g.Claims.NotBefore))
	require.False(t, now.Before(rc.NotBefore), "grant NotBefore must not be in the future")
	require.True(t, rc.Expiry.Equal(g.Claims.Expiry))
	require.True(t, now.Before(rc.Expiry), "grant Expiry must remain in the future")
	require.True(t, rc.AuthzUntil.Equal(g.Claims.AuthzUntil))
	require.True(t, now.Before(rc.AuthzUntil), "grant AuthzUntil must remain in the future")
	require.True(t, now.Before(e.token.ExpiresAt), "guest credential must remain unexpired")
}

// Actual pre-crash grants (A1 and reserved unused A2) replayed across an
// abrupt transport loss and Hub relay restart are refused at the relay
// boundary (*relay.StaleRouteError, Reason == "not_local") both before and
// after fresh authorized connection C, with zero new capture dials, C's
// OpenStreams unchanged, and continuing C frame delivery unaffected.
func TestWatchPreCrashGrantReplayAcrossRestart(t *testing.T) {
	ctx := context.Background()
	e := newWatchEnv(t)

	// Instrument capture dials before connecting any guest.
	var captureDials atomic.Int64
	baseCapture := e.capture
	e.capture = func(ctx context.Context) (io.ReadWriteCloser, error) {
		captureDials.Add(1)
		return baseCapture(ctx)
	}

	a := e.connect(t, e.node)
	grantA1, err := e.wg.Issue(ctx, e.request())
	require.NoError(t, err)
	require.True(t, grantA1 != nil, "expected non-nil pre-crash grant A1")
	grantA2, err := e.wg.Issue(ctx, e.request())
	require.NoError(t, err)
	require.True(t, grantA2 != nil, "expected non-nil pre-crash grant A2")
	require.True(t, len(grantA1.Claims.JTI) > 0, "expected non-empty JTI on grant A1")
	require.True(t, len(grantA2.Claims.JTI) > 0, "expected non-empty JTI on grant A2")
	require.True(t, grantA1.Claims.JTI != grantA2.Claims.JTI, "A1 and A2 must carry distinct JTIs")
	require.Equal(t, int64(0), captureDials.Load())

	// Abrupt transport loss without release, retaining durable binding and keys.
	_ = a.ls.Close()
	waitGone(t, e.node, a.welcome.SessionID)
	b, err := e.st.GetDesktopGuestBindingByLaunch(ctx, e.desk.AllocationID, e.desk.Incarnation)
	require.NoError(t, err)
	require.Equal(t, a.welcome.SessionID, b.SessionID)

	// Restart relay and grant service over persisted state.
	e.node.Relay.Kill()
	n2 := e.rw.StartNode("hub-b", nil)
	wg2 := e.grants(n2)

	assertNotLocalRefusal := func(t *testing.T, g *WatchGrant, wantDials int64) {
		t.Helper()
		st, ids, ls, err := openWatch(t, n2, g)
		var staleErr *relay.StaleRouteError
		require.ErrorAs(t, err, &staleErr)
		assert.Equal(t, "not_local", staleErr.Reason)
		assert.True(t, st == nil, "expected nil stream on stale route refusal")
		assert.True(t, ls == nil, "expected nil session on stale route refusal")
		assert.True(t, ids == (relay.TargetStream{}), "expected zero TargetStream on stale route refusal")
		assert.Equal(t, wantDials, captureDials.Load())
	}

	// Before fresh auth C: A1 is cryptographically valid and unexpired, yet refused.
	assertWatchGrantCryptographicallyValid(t, e, grantA1)
	assertNotLocalRefusal(t, grantA1, 0)

	// After fresh auth C: same allocation/incarnation, fresh binding, higher epoch.
	c := e.connect(t, n2)
	grantC, err := wg2.Issue(ctx, e.request())
	require.NoError(t, err)
	require.True(t, grantC != nil, "expected non-nil grant C")
	assert.Equal(t, e.desk.AllocationID, grantC.Claims.Target.ID)
	assert.Equal(t, strconv.FormatInt(e.desk.Incarnation, 10), grantC.Claims.Target.EndpointIncarnation)
	assert.Equal(t, c.welcome.SessionID, grantC.Claims.Target.SessionID)
	assert.NotEqual(t, a.welcome.SessionID, c.welcome.SessionID)
	assert.Greater(t, grantC.Claims.Target.ConnectionEpoch, a.welcome.Epoch)

	stC, _, _, err := openWatch(t, n2, grantC)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stC.Close() })
	assert.Equal(t, int64(1), captureDials.Load())
	watchFrame(t, stC)
	require.Equal(t, 1, c.g.OpenStreams())

	// Post-C replay of A1 and reserved unused A2.
	for _, stale := range []*WatchGrant{grantA1, grantA2} {
		assertWatchGrantCryptographicallyValid(t, e, stale)
		require.Equal(t, 1, c.g.OpenStreams())
		assertNotLocalRefusal(t, stale, 1)
		assert.Equal(t, 1, c.g.OpenStreams())
	}

	// Continuing C traffic on the already-handshaked stream without re-handshaking.
	_, err = stC.Write([]byte{3, 0, 0, 0, 0, 0, 0, 1, 0, 1})
	require.NoError(t, err)
	fr := make([]byte, 20)
	_, err = io.ReadFull(stC, fr)
	require.NoError(t, err)
	require.True(t, fr[16] == byte(0x5a), "expected continuing frame marker from guest capture source")
	assert.Equal(t, int64(1), captureDials.Load())
	assert.Equal(t, 1, c.g.OpenStreams())
}
