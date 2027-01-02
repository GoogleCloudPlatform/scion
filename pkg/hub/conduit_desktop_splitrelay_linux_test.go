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
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	osuser "os/user"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/target"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/guestwatch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Split-relay recovery (ptone/scion#13142): two hub relays over one store and
// registry, driving the landed guest SessionRunner. E2 is bound on relay A; a
// delayed E3 advances the principal counter on relay B and is refused. With no
// other signal, A's periodic check-in closes E2 and the guest redials.

const splitIssuer = "splitrelay-test"

// splitRelayFixture is a guest fixture (relay A) plus a second hub (relay B)
// whose admissions can be held before the registry insert.
type splitRelayFixture struct {
	*desktopGuestFixture
	token string
	ck    *clock.Fake // check-in clock of relay A

	srvB    *Server
	publicB *httptest.Server
	hold    atomic.Bool
	held    chan struct{}
	resume  chan struct{}

	runnerClk *clock.Fake
	runner    *guestwatch.SessionRunner
	welcomes  chan *conduitv1.Welcome
	sessions  chan conduit.LocalSession
	failed    chan error
	dials     atomic.Int32

	grants *desktops.WatchGrants
}

func newSplitRelayFixture(t *testing.T) *splitRelayFixture {
	t.Helper()
	ctx := context.Background()
	df, ck, tok := newCheckinFixture(t)
	x := &splitRelayFixture{desktopGuestFixture: df, token: tok, ck: ck,
		held: make(chan struct{}), resume: make(chan struct{}),
		runnerClk: clock.NewFake(time.Now()),
		welcomes:  make(chan *conduitv1.Welcome, 16), sessions: make(chan conduit.LocalSession, 16),
		failed: make(chan error, 1),
	}

	cfg := DefaultServerConfig()
	cfg.DevAuthToken = testDevToken
	cfg.BrokerAuthConfig = DefaultBrokerAuthConfig()
	srvB, err := newTestHubServer(t, cfg, df.store)
	require.NoError(t, err)
	srvB.SetHubID("test-hub-id")
	t.Cleanup(func() { _ = srvB.Shutdown(context.Background()) })
	srvB.conduitGrants = df.srv.conduitGrants
	setConduitAndDesktopsExperiments(t, srvB, true)
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	auth, err := relay.NewHMACPeerAuthFromSecret(relay.HMACPeerAuthConfig{Secret: secret, SelfID: "hub-b"})
	require.NoError(t, err)
	require.NoError(t, srvB.StartConduitRelay(ctx, ConduitRelayOptions{
		InstanceID: "hub-b", PeerAuth: auth, Store: df.regStore, Registry: registry.New(df.regStore, registry.Config{}),
		Clock: clock.Real(),
		testHookAdmission: func() {
			if x.hold.CompareAndSwap(true, false) {
				close(x.held)
				<-x.resume
			}
		},
	}))
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srvB.shutdownConduitRelay(sctx)
	})
	x.srvB = srvB
	x.publicB = httptest.NewServer(srvB.Handler())
	t.Cleanup(x.publicB.Close)

	now := time.Now()
	key, err := grant.NewRingKey(now.Add(-time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	ring := grant.KeyRing{Keys: []grant.RingKey{key}}
	signer, err := ring.Signer(now)
	require.NoError(t, err)
	keys := &target.KeyHolder{}
	require.NoError(t, keys.Set(ring.PublicKeys(now)))
	rt := df.srv.conduit.Load()
	x.grants = &desktops.WatchGrants{
		Desktops: df.store, Guests: df.creds, Issuer: splitIssuer,
		Live:      desktops.RelayWatchLive{Relay: rt.relay, Registry: rt.registry},
		Signer:    func(time.Time) (*grant.Signer, error) { return signer, nil },
		Authorize: func(context.Context, *store.Desktop, string) error { return nil },
	}

	creds, err := guestwatch.NewCredentialCoordinator(
		guestwatch.WorkloadCredential{Token: []byte(tok), Expiry: now.Add(desktops.DefaultGuestTokenTTL)},
		func(context.Context, []byte) (guestwatch.WorkloadCredential, error) {
			return guestwatch.WorkloadCredential{}, assert.AnError
		})
	require.NoError(t, err)
	x.runner, err = guestwatch.NewSessionRunner(guestwatch.SessionRunnerConfig{
		GenerationID: 1, Incarnation: x.hello().GetCapabilities().GetEndpointIncarnation(),
		Registry: splitCapture(t), Credentials: creds, Clock: x.runnerClk,
		Backoff: &conduit.Backoff{Rand: func(int64) int64 { return 0 }},
		Guest: &guestwatch.Guest{
			AllocationID: x.d.AllocationID, ProjectID: x.d.ProjectID, Keys: keys,
			Replay: grant.NewMemoryReplayCache(time.Now, 0), Issuer: splitIssuer, ClockSkew: 5 * time.Second,
		},
		Dial: func(ctx context.Context, cfg conduit.Config, hello *conduitv1.Hello, token []byte) (conduit.LocalSession, *conduitv1.Welcome, error) {
			x.dials.Add(1)
			cfg.Clock = clock.Real()
			d := &ws.Dialer{URL: x.wsURL("/api/v1/conduit"), Header: func(context.Context) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer " + string(token)}}, nil
			}}
			s, w, err := conduit.Dial(ctx, d, cfg, hello)
			if err != nil {
				return nil, nil, err
			}
			return s.(conduit.LocalSession), w, nil
		},
		OnSession: func(_ context.Context, s conduit.LocalSession, w *conduitv1.Welcome) {
			x.sessions <- s
			x.welcomes <- w
		},
		OnFailure: func(err error) { x.failed <- err },
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, x.runner.Stop(sctx))
	})
	return x
}

// splitCapture publishes a one-frame RFB capture source served by this
// process on a private Unix socket.
func splitCapture(t *testing.T) *guestwatch.CaptureRegistry {
	t.Helper()
	u, err := osuser.Current()
	require.NoError(t, err)
	dir, err := os.MkdirTemp(u.HomeDir, ".sr-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.Chmod(dir, 0o700))
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.NoError(t, os.Chmod(sock, 0o600))
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSplitCapture(c)
		}
	}()
	exit := make(chan struct{})
	reg := guestwatch.NewCaptureRegistry()
	require.NoError(t, reg.Publish(1, guestwatch.CaptureEndpoint{
		SocketPath: sock, PeerUID: uint32(os.Geteuid()), PeerPID: os.Getpid(), ExitCh: exit,
	}))
	return reg
}

func serveSplitCapture(c net.Conn) {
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
}

// next waits for the runner's next session and for relay A to arm it.
func (x *splitRelayFixture) next(t *testing.T) (conduit.LocalSession, *conduitv1.Welcome) {
	t.Helper()
	s := relaytest.Wait(t, x.sessions, "guest session")
	w := relaytest.Wait(t, x.welcomes, "guest welcome")
	x.waitBound(t, w.GetSessionId())
	require.Eventually(t, func() bool { return x.binding(t).ConnectionEpoch == w.GetConnectionEpoch() }, 10*time.Second, 10*time.Millisecond)
	waitArmed(t, x.ck)
	return s, w
}

// checkIn fires the runner's next check-in, delay after the previous one.
func (x *splitRelayFixture) checkIn(t *testing.T, delay time.Duration) {
	t.Helper()
	require.True(t, x.runnerClk.WaitForTimer(10*time.Second, x.runnerClk.Now().Add(delay)), "runner check-in scheduled")
	x.runnerClk.Advance(delay)
}

// refuseDelayedE3 starts the guest's E2 on relay A while an earlier admission
// E3 is held on relay B, then lets E3 insert (advancing the counter) and be
// refused. It returns E2.
func (x *splitRelayFixture) refuseDelayedE3(t *testing.T) (conduit.LocalSession, *conduitv1.Welcome) {
	t.Helper()
	x.hold.Store(true)
	type dialed struct {
		s   conduit.LocalSession
		err error
	}
	e3 := make(chan dialed, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	go func() {
		d := &ws.Dialer{URL: "ws" + x.publicB.URL[len("http"):] + "/api/v1/conduit", Header: func(context.Context) (http.Header, error) {
			return http.Header{"Authorization": {"Bearer " + x.token}}, nil
		}}
		s, _, err := conduit.Dial(ctx, d, conduit.Config{Clock: clock.Real()}, x.hello())
		ls, _ := s.(conduit.LocalSession)
		e3 <- dialed{ls, err}
	}()
	relaytest.Wait(t, x.held, "E3 admitted and held on relay B")

	require.NoError(t, x.runner.Start(context.Background()))
	s2, w2 := x.next(t)
	close(x.resume)
	got := relaytest.Wait(t, e3, "E3 handshake")
	require.NoError(t, got.err)
	waitSessionClosed(t, got.s)
	require.Eventually(t, func() bool { return len(x.guestRows(t)) == 1 }, 10*time.Second, 10*time.Millisecond, "E3's row is deleted")
	assert.Equal(t, w2.GetSessionId(), x.guestRows(t)[0].Session.SessionID)
	assert.Equal(t, w2.GetSessionId(), x.binding(t).SessionID, "E3 never bound")
	return s2, w2
}

func (x *splitRelayFixture) issue() (*desktops.WatchGrant, error) {
	return x.grants.Issue(context.Background(), desktops.WatchRequest{ProjectID: x.d.ProjectID, DesktopID: x.d.ID, Subject: "user:viewer-1"})
}

// watch opens a Watch stream on relay A and reads one captured frame.
func (x *splitRelayFixture) watch(t *testing.T) {
	t.Helper()
	g, err := x.issue()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, _, _, err := desktops.OpenWatch(ctx, x.srv.conduit.Load().relay, g)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	read := func(n int) []byte {
		b := make([]byte, n)
		_, err := io.ReadFull(st, b)
		require.NoError(t, err)
		return b
	}
	write := func(b ...byte) {
		_, err := st.Write(b)
		require.NoError(t, err)
	}
	require.Equal(t, "RFB 003.008\n", string(read(12)))
	write([]byte("RFB 003.008\n")...)
	read(2)
	write(1)
	read(4)
	write(0)
	read(24)
	write(3, 0, 0, 0, 0, 0, 0, 1, 0, 1)
	assert.True(t, bytes.Contains(read(20), []byte{0x5a, 0, 0, 0}), "fresh frame")
}

func TestConduitDesktopSplitRelay_CheckinRecoversSupersededGuest(t *testing.T) {
	x := newSplitRelayFixture(t)
	s2, w2 := x.refuseDelayedE3(t)

	// E2 stays open with a live credential, but Watch is refused.
	assertSessionOpen(t, s2)
	_, err := x.creds.CheckSession(context.Background(), x.binding(t).ID, w2.GetSessionId(), x.token)
	require.NoError(t, err)
	_, err = x.issue()
	require.ErrorIs(t, err, desktops.ErrWatchDenied, "first Watch during recovery")
	assert.Contains(t, err.Error(), string(registry.ReasonEpochObsolete))

	// A's periodic check-in detects the supersession.
	x.checkIn(t, guestwatch.DefaultInitialCheckDelay)
	assert.Equal(t, uint32(conduit.CloseUnauthenticated), waitSessionClosed(t, s2))

	s4, w4 := x.next(t)
	assert.Greater(t, w4.GetConnectionEpoch(), w2.GetConnectionEpoch()+1)
	assert.NotEqual(t, w2.GetSessionId(), w4.GetSessionId())
	x.watch(t)

	// E4 checks in and renews; stale notifications of E2 do not touch it.
	x.ck.Advance(30 * time.Second)
	x.checkIn(t, guestwatch.DefaultInitialCheckDelay)
	waitArmed(t, x.ck)
	released, err := x.creds.Release(context.Background(), x.binding(t).ID, w2.GetSessionId())
	require.NoError(t, err)
	assert.False(t, released)
	a := x.srv.conduit.Load()
	p := relay.Principal{Kind: registry.PrincipalDesktop, ID: x.d.AllocationID, ProjectID: x.d.ProjectID, ExecScope: x.d.ID,
		Incarnation: w2.GetEndpointIncarnation(), SessionID: w2.GetSessionId()}
	err = conduitDesktopRefresh(context.Background(), x.srv, a, p,
		relay.RefreshSession{SessionID: w2.GetSessionId(), EndpointIncarnation: w2.GetEndpointIncarnation()},
		&conduitv1.AuthRefresh{Credential: []byte(x.token)})
	require.Error(t, err)
	x.ck.Advance(30 * time.Second)
	x.checkIn(t, guestwatch.DefaultMaxCheckInterval)
	waitArmed(t, x.ck)
	assertSessionOpen(t, s4)
	assert.Equal(t, w4.GetSessionId(), x.binding(t).SessionID)
	assert.Equal(t, int32(2), x.dials.Load(), "one replacement")
}

// waitSoleRow waits until sessionID's row is the desktop's only row: a closed
// predecessor's row is deleted asynchronously and may briefly remain. It polls
// on the test goroutine, and its queries are bound by the deadline.
func (x *splitRelayFixture) waitSoleRow(t *testing.T, sessionID string) registry.SessionView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		ps, err := x.regStore.ListPrincipalSessions(ctx, registry.PrincipalDesktop, x.d.AllocationID)
		require.NoError(t, err)
		if len(ps.Sessions) == 1 && ps.Sessions[0].Session.SessionID == sessionID {
			return ps.Sessions[0]
		}
		select {
		case <-ctx.Done():
			require.FailNowf(t, "session rows did not settle", "want only %s, got %+v", sessionID, ps.Sessions)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Each new Welcome followed by a delayed refusal spends one replacement; the
// sixth refusal ends the runner visibly.
func TestConduitDesktopSplitRelay_ReplacementCapIsTerminal(t *testing.T) {
	x := newSplitRelayFixture(t)
	ctx := context.Background()
	s, w := x.refuseDelayedE3(t)
	rt := x.srv.conduit.Load()
	for i := 0; ; i++ {
		x.checkIn(t, guestwatch.DefaultInitialCheckDelay)
		waitSessionClosed(t, s)
		if i == guestwatch.DefaultMaxRecoveryRetries {
			break
		}
		s, w = x.next(t)
		// Another relay's refused admission: the counter advances and its
		// row is gone.
		other := x.waitSoleRow(t, w.GetSessionId()).Session
		other.SessionID, other.RelayInstanceID = tid("refused"), "hub-b"
		other.RelayGeneration = x.srvB.conduit.Load().relay.Generation()
		_, err := rt.registry.InsertSessionWithNextEpoch(ctx, other)
		require.NoError(t, err)
		_, err = rt.registry.DeleteSessionCAS(ctx, other.SessionID, other.RelayInstanceID, other.RelayGeneration)
		require.NoError(t, err)
	}
	assert.ErrorIs(t, relaytest.Wait(t, x.failed, "terminal failure"), guestwatch.ErrRunnerRetryExhausted)
	assert.ErrorIs(t, x.runner.Err(), guestwatch.ErrRunnerRetryExhausted)
	assert.Equal(t, int32(guestwatch.DefaultMaxRecoveryRetries+1), x.dials.Load())
}
