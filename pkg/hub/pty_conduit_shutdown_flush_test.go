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

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

	// Serve the hub's HTTP handler on an unstarted server whose ConnState
	// records every raw server-side TCP conn so we can sever the PTY leaf
	// socket immediately when shutdownConduitRelay returns.
	var connMu sync.Mutex
	var conns []net.Conn
	recordConn := func(c net.Conn, st http.ConnState) {
		if st == http.StateNew {
			connMu.Lock()
			conns = append(conns, c)
			connMu.Unlock()
		}
	}
	severAll := func() {
		connMu.Lock()
		snap := append([]net.Conn(nil), conns...)
		connMu.Unlock()
		for _, c := range snap {
			_ = c.Close()
		}
	}

	ptySrv := httptest.NewUnstartedServer(f.srv.Handler())
	ptySrv.Config.ConnState = recordConn
	ptySrv.Start()
	defer ptySrv.Close()

	ptyURL := "ws" + strings.TrimPrefix(ptySrv.URL, "http") + "/api/v1/agents/" + f.launched.ID + "/pty?cols=80&rows=24"
	clientConn, resp, err := websocket.DefaultDialer.Dial(ptyURL, http.Header{
		"Authorization": {"Bearer " + f.userToken},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err, "dial direct PTY leaf")
	defer func() { _ = clientConn.Close() }()

	// Wait until the fake PTY has spawned on the agent, proving runAgentPTY is
	// actively bridging the client WebSocket to the conduit PTY stream.
	_ = waitSpawn(t, f.spawned)

	// Drive shutdownConduitRelay with an expired context (mirroring teardownEnd
	// expiring while a PTY stream is still open), then immediately sever all
	// raw server-side TCP connections to model os.Exit.
	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	f.srv.shutdownConduitRelay(sctx)
	severAll()

	// Client must read the WebSocket 4503 relay_restart close frame that was
	// flushed before severAll.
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
		break
	}
}
