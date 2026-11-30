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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// trackedHubServer serves f.srv.Handler() on an unstarted server whose
// ConnState records every raw server-side TCP conn, returning the server URL
// and a severAll func that immediately closes every recorded conn (modelling
// os.Exit).
func trackedHubServer(t *testing.T, h http.Handler) (string, func()) {
	t.Helper()
	var connMu sync.Mutex
	var conns []net.Conn
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(c net.Conn, st http.ConnState) {
		if st == http.StateNew {
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	severAll := func() {
		connMu.Lock()
		snap := append([]net.Conn(nil), conns...)
		connMu.Unlock()
		for _, c := range snap {
			_ = c.Close()
		}
	}
	return srv.URL, severAll
}

// waitPTYEstablished proves the PTY leaf bridge has completed Open(), installed
// u.st, and entered steady-state data forwarding before shutdown begins, by
// writing a probe byte into the spawned fakePTY and reading a data message on
// the client WebSocket.
func waitPTYEstablished(t *testing.T, fp *fakePTY, clientConn *websocket.Conn) {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		_, err := fp.Write([]byte("ready"))
		errCh <- err
	}()
	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := clientConn.ReadMessage()
	require.NoError(t, err, "read initial PTY data message to confirm established leaf")
	require.NoError(t, <-errCh, "write probe to fakePTY")
}

func assertPTYLeafClosed4503(t *testing.T, clientConn *websocket.Conn) {
	t.Helper()
	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		_, _, readErr := clientConn.ReadMessage()
		if readErr == nil {
			continue
		}
		var ce *websocket.CloseError
		require.True(t, errors.As(readErr, &ce), "PTY client read err = %v, want *websocket.CloseError", readErr)
		assert.Equal(t, wsprotocol.ClosePTYUpstreamUnavailable, ce.Code, "PTY leaf close code (got %d %q)", ce.Code, ce.Text)
		assert.Equal(t, relay.ReasonRelayRestart, ce.Text, "PTY leaf close reason")
		return
	}
}

// TestHubShutdown_FlushesDirectPTYLeaf4503BeforeExit (ptone/scion#10125):
// a PTY WebSocket client connected directly to the draining hub receives its
// WebSocket 4503 relay_restart close frame from runAgentPTY before
// shutdownConduitRelay returns. Severing all raw server-side TCP connections
// the instant shutdownConduitRelay returns (modelling os.Exit) must still
// leave the PTY client observing close code 4503 "relay_restart", not 1006.
func TestHubShutdown_FlushesDirectPTYLeaf4503BeforeExit(t *testing.T) {
	f := newPTYConduitFixture(t)
	// Point agent at a non-attach broker so PTY takes the agent conduit path.
	f.setBrokerRow(t, attachCaps(false), "")
	f.startSciontoolAgent(t, f.public.URL, false)

	baseURL, severAll := trackedHubServer(t, f.srv.Handler())
	ptyURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agents/" + f.launched.ID + "/pty?cols=80&rows=24"
	clientConn, resp, err := websocket.DefaultDialer.Dial(ptyURL, http.Header{
		"Authorization": {"Bearer " + f.userToken},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err, "dial direct PTY leaf")
	defer func() { _ = clientConn.Close() }()

	// Wait until the fake PTY has spawned and delivered a data frame to the
	// client WebSocket, proving runAgentPTY has finished Open() and is actively
	// bridging the client WebSocket to the conduit PTY stream.
	fp := waitSpawn(t, f.spawned)
	waitPTYEstablished(t, fp, clientConn)

	// Drive shutdownConduitRelay with an expired context (mirroring teardownEnd
	// expiring while a PTY stream is still open), then immediately sever all
	// raw server-side TCP connections to model os.Exit.
	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	f.srv.shutdownConduitRelay(sctx)
	severAll()

	assertPTYLeafClosed4503(t, clientConn)
}

// TestHubShutdown_FlushesDirectPTYLeaf4503_RemoteAgent (ptone/scion#10125):
// cross-hub topology where the agent's conduit session is held by a peer hub
// ("hub-peer") while the PTY WebSocket client connects directly to the draining
// hub (f.srv / "hub-a"). Because the draining hub's local relay holds no
// session for the agent, relay.closeLate does NOT close the PTY leaf's
// upstream; only flushAgentPTYLeaves's explicit 4503 close ends the leaf and
// flushes WS 4503 relay_restart before severAll.
func TestHubShutdown_FlushesDirectPTYLeaf4503_RemoteAgent(t *testing.T) {
	f := newPTYConduitFixture(t)
	f.setBrokerRow(t, attachCaps(false), "")
	peerURL := f.startPeerRelay(t, "hub-peer")
	f.startSciontoolAgent(t, peerURL, false)

	baseURL, severAll := trackedHubServer(t, f.srv.Handler())
	ptyURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agents/" + f.launched.ID + "/pty?cols=80&rows=24"
	clientConn, resp, err := websocket.DefaultDialer.Dial(ptyURL, http.Header{
		"Authorization": {"Bearer " + f.userToken},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err, "dial direct PTY leaf onto remote agent")
	defer func() { _ = clientConn.Close() }()

	fp := waitSpawn(t, f.spawned)
	waitPTYEstablished(t, fp, clientConn)

	// Drain only f.srv (hub-a); hub-peer keeps holding the agent session.
	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	f.srv.shutdownConduitRelay(sctx)
	severAll()

	assertPTYLeafClosed4503(t, clientConn)
}

// TestHubShutdown_FlushesDirectPTYLeaf4503_OpenInFlight (ptone/scion#10125):
// cross-hub topology where flushAgentPTYLeaves runs while the draining hub's
// remote OpenStream to the peer hub is still blocked in flight (u.st == nil).
// closeWithCode must cancel the in-flight open and record 4503 relay_restart
// so the PTY leaf closes cleanly with WS 4503 relay_restart within the flush
// bound instead of hanging or being severed with 1006.
func TestHubShutdown_FlushesDirectPTYLeaf4503_OpenInFlight(t *testing.T) {
	f := newPTYConduitFixture(t)
	f.setBrokerRow(t, attachCaps(false), "")
	peerURL := f.startPeerRelay(t, "hub-peer")

	// Dial an agent session directly to the peer relay whose StreamHandler
	// blocks on unblockOpen before accepting, holding the draining hub's
	// remote OpenStream in flight.
	openArrived := make(chan struct{}, 1)
	unblockOpen := make(chan struct{})
	defer close(unblockOpen)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	agentToken := f.agentToken(t, f.launched)
	agentSess, _, err := conduit.Dial(
		dialCtx,
		&ws.Dialer{
			URL: "ws" + strings.TrimPrefix(peerURL, "http") + "/api/v1/conduit",
			Header: func(context.Context) (http.Header, error) {
				return http.Header{"X-Scion-Agent-Token": {agentToken}}, nil
			},
		},
		conduit.Config{
			Clock: clock.Real(),
			StreamHandler: conduit.StreamHandlerFunc(func(ctx context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
				select {
				case openArrived <- struct{}{}:
				default:
				}
				select {
				case <-unblockOpen:
				case <-ctx.Done():
					return ctx.Err()
				}
				st, err := ps.Accept()
				if err != nil {
					return err
				}
				_ = st.Close()
				return nil
			}),
		},
		&conduitv1.Hello{
			PrincipalKind: conduitv1.PrincipalKind_PRINCIPAL_KIND_AGENT,
			PrincipalId:   f.launched.ID,
			Capabilities:  &conduitv1.Capabilities{StreamKinds: []string{"pty"}, EndpointIncarnation: f.launched.RunID},
		},
	)
	require.NoError(t, err, "dial blocking agent to peer relay")
	defer func() { _ = agentSess.Close() }()

	baseURL, severAll := trackedHubServer(t, f.srv.Handler())
	ptyURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agents/" + f.launched.ID + "/pty?cols=80&rows=24"
	clientConn, resp, err := websocket.DefaultDialer.Dial(ptyURL, http.Header{
		"Authorization": {"Bearer " + f.userToken},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err, "dial direct PTY leaf with blocked remote open")
	defer func() { _ = clientConn.Close() }()

	// Wait until the remote StreamOpen has reached the peer agent, proving
	// agentPTYUpstream.Open is blocked in flight with u.st == nil.
	select {
	case <-openArrived:
	case <-time.After(10 * time.Second):
		t.Fatal("remote StreamOpen never reached peer agent")
	}

	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	f.srv.shutdownConduitRelay(sctx)
	severAll()

	assertPTYLeafClosed4503(t, clientConn)
}
