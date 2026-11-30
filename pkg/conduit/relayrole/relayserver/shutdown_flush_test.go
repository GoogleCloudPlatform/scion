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

package relayserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// TestServer_ShutdownFlushes4503OnInternalHop (ptone/scion#10125): in
// standalone `--role relay` mode, when Server.Shutdown's context expires while
// an agent session and a peer hub's internal-hop stream are open, Shutdown
// waits (bounded) for the 4503 relay_restart frames to flush on both the
// direct agent session and the internal hop before returning. Severing all
// server-side raw TCP connections the instant Shutdown returns (modelling
// os.Exit) must still leave both peers seeing 4503 relay_restart.
func TestServer_ShutdownFlushes4503OnInternalHop(t *testing.T) {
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

	w := relaytest.NewWorld(t)
	cfg := testConfig(t, w, newFakeExperiment(expAnswer{on: true}))
	cfg.Clock = clock.Real()
	cfg.testInternalConnState = recordConn
	s := startServer(t, cfg)

	// Serve one agent session directly on the standalone relay's Relay instance,
	// recording its raw server-side TCP conn so we can sever it on Shutdown return.
	wsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		conn, err := ws.Upgrade(rw, req, nil, ws.Options{})
		if err != nil {
			return
		}
		_ = s.Relay.Serve(req.Context(), conn, relay.Principal{
			Kind:      registry.PrincipalAgent,
			ID:        "agent-1",
			ProjectID: "proj-1",
			Agent:     relay.AgentIncarnationFacts{LaunchID: "L1", Generation: 1},
			GrantKeys: []*conduitv1.GrantKey{},
		})
	}))
	wsSrv.Config.ConnState = recordConn
	wsSrv.Start()
	defer wsSrv.Close()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	agentCfg := conduit.Config{
		StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
			st, err := ps.Accept()
			if err != nil {
				return err
			}
			go func() { _, _ = io.Copy(st, st) }()
			return nil
		}),
	}
	targetSess, wel, err := conduit.Dial(
		dialCtx,
		&ws.Dialer{URL: "ws" + strings.TrimPrefix(wsSrv.URL, "http")},
		agentCfg,
		relaytest.AgentHello("agent-1", "L1", "", "pty"),
	)
	if err != nil {
		t.Fatalf("agent dial: %v", err)
	}
	target := targetSess.(conduit.LocalSession)
	defer func() { _ = target.Close() }()

	// Open a cross-relay internal hop to the standalone relay's real internal listener.
	hubAuth, err := relay.NewHMACPeerAuthFromPeerSecret(relay.HMACPeerAuthConfig{
		Secret: []byte(testPeerSecret),
		SelfID: "hub-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := registry.SessionRecord{
		SessionID:       wel.GetSessionId(),
		RelayInstanceID: "relay-0",
		RelayGeneration: s.Relay.Generation(),
		PrincipalKind:   registry.PrincipalAgent,
		PrincipalID:     "agent-1",
		ProjectID:       "proj-1",
	}
	want := registry.Want{ProjectID: "proj-1", Incarnation: "L1"}
	remote := relay.NewRemoteSession(&relay.PeerClient{Auth: hubAuth}, "http://"+s.InternalAddr.String(), rec, want)
	hopStream, err := remote.OpenStream(dialCtx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
	if err != nil {
		t.Fatalf("remote OpenStream: %v", err)
	}
	defer func() { _ = hopStream.Close() }()

	if _, err := hopStream.Write([]byte("ping")); err != nil {
		t.Fatalf("hop Write: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := hopStream.Read(buf); err != nil || string(buf) != "ping" {
		t.Fatalf("hop Read = %q, %v; want ping", buf, err)
	}

	// Drive standalone Server.Shutdown with an already-expired context so
	// relay.ShutdownWith takes the closeLate path, then immediately sever
	// every server-side raw TCP conn to model os.Exit.
	sctx, scancel := context.WithCancel(context.Background())
	scancel()
	err = s.Shutdown(sctx, true, time.Second)
	severAll()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown = %v, want context.Canceled", err)
	}

	// Peer hub on the internal hop must have received 4503 relay_restart before sever.
	_, readErr := hopStream.Read(buf)
	var ce *conduit.CloseError
	if !errors.As(readErr, &ce) || ce.Code != conduit.CloseRelayRestart || !strings.HasPrefix(ce.Reason, relay.ReasonRelayRestart) {
		t.Fatalf("internal hop Read err = %v, want CloseError{4503, relay_restart...}", readErr)
	}

	// Direct agent session must also have received 4503 before sever.
	select {
	case <-target.Done():
		if got := conduit.CodeOf(target.Err(), 0); got != conduit.CloseRelayRestart {
			t.Fatalf("agent session close code = %d (%v), want 4503", got, target.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent session did not end with 4503")
	}
}
