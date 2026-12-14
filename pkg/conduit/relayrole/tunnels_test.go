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

package relayrole

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// echoTarget is an agent session config that accepts every stream, records
// its StreamOpen and id, and echoes the stream's bytes.
type echoTarget struct {
	mu    sync.Mutex
	opens []*conduitv1.StreamOpen
	ids   chan uint32
	// ends receives once per stream, when its echo ends (the stream closed).
	ends   chan struct{}
	config conduit.Config
}

func newEchoTarget() *echoTarget {
	e := &echoTarget{ids: make(chan uint32, 8), ends: make(chan struct{}, 8)}
	e.config = conduit.Config{StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, open *conduitv1.StreamOpen, ps conduit.PendingStream) error {
		st, err := ps.Accept()
		if err != nil {
			return err
		}
		e.mu.Lock()
		e.opens = append(e.opens, open)
		e.mu.Unlock()
		e.ids <- st.ID()
		go func() {
			_, _ = io.Copy(st, st)
			_ = st.Close()
			e.ends <- struct{}{}
		}()
		return nil
	})}
	return e
}

func (e *echoTarget) lastGrant() []byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.opens) == 0 {
		return nil
	}
	return e.opens[len(e.opens)-1].GetGrant()
}

// tunnelUser is a user session config that accepts the stream the relay
// opens toward it.
func tunnelUser() (conduit.Config, chan conduit.Stream) {
	streams := make(chan conduit.Stream, 4)
	return conduit.Config{StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
		st, err := ps.Accept()
		if err != nil {
			return err
		}
		streams <- st
		return nil
	})}, streams
}

// dialTarget connects the agent target directly to node (not through the
// role's front) and returns its registry row.
func dialTarget(t *testing.T, w *relaytest.World, node *relaytest.Node, cfg conduit.Config) registry.SessionRecord {
	t.Helper()
	w.SetPrincipal("agent", relay.Principal{Kind: registry.PrincipalAgent, ID: testAgentID, ProjectID: testProject,
		Agent: relay.AgentIncarnationFacts{LaunchID: "L1", Generation: 1}})
	_, wel := node.MustDial("agent", relaytest.AgentHello(testAgentID, "L1", "", "pty"), cfg)
	for _, s := range w.Sessions(registry.PrincipalAgent, testAgentID).Sessions {
		if s.Session.SessionID == wel.GetSessionId() {
			return s.Session
		}
	}
	t.Fatalf("no registry row for session %s", wel.GetSessionId())
	return registry.SessionRecord{}
}

// tunnelInstruction is the hub's accepted answer naming target on owner.
func tunnelInstruction(t *testing.T, target registry.SessionRecord, endpoint string) relay.HubRPCResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{relay.TunnelResponseStreamIDKey: 0, "sessionId": "user-session", "agentId": testAgentID, "kind": "pty"})
	if err != nil {
		t.Fatal(err)
	}
	unavailable := mustMarshalRPC(t, &conduitv1.RpcResponse{Status: http.StatusServiceUnavailable, Body: []byte(`{"error":{"code":"agent_session_unavailable"}}`)})
	return relay.HubRPCResponse{
		RPC: mustMarshalRPC(t, &conduitv1.RpcResponse{Status: http.StatusOK, Body: body}),
		Tunnel: &relay.HubTunnelOpen{
			TargetSessionID: target.SessionID,
			OwnerInstanceID: target.RelayInstanceID,
			OwnerGeneration: target.RelayGeneration,
			OwnerEndpoint:   endpoint,
			WantProjectID:   testProject,
			WantIncarnation: "L1",
			Kind:            "pty",
			Params:          map[string]string{"cols": "80", "rows": "24"},
			Grant:           []byte("hub-signed-open-grant"),
			OpenJTI:         "jti-1",
			Unavailable:     unavailable,
		},
	}
}

// requestTunnel sends POST /v1/tunnels on the user session.
func requestTunnel(t *testing.T, ls conduit.LocalSession) *conduitv1.RpcResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := ls.Call(ctx, &conduitv1.RpcRequest{RequestId: "t1", Method: http.MethodPost, Path: "/v1/tunnels", Body: []byte(`{"agent":"agent-1","kind":"pty"}`)})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// streamIDOf reads the user stream id from an accepted answer.
func streamIDOf(t *testing.T, resp *conduitv1.RpcResponse) uint32 {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(resp.GetBody(), &body); err != nil {
		t.Fatalf("answer body %q: %v", resp.GetBody(), err)
	}
	id, ok := body[relay.TunnelResponseStreamIDKey].(float64)
	if !ok || id == 0 {
		t.Fatalf("answer body %s names no user stream", resp.GetBody())
	}
	return uint32(id)
}

// assertEcho writes through the user stream and reads the target's echo.
func assertEcho(t *testing.T, st conduit.Stream) {
	t.Helper()
	msg := []byte("through the tunnel")
	if _, err := st.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(st, got)
		done <- err
	}()
	if err := relaytest.Wait(t, done, "the echo"); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("echo %q, %v; want %q", got, err, msg)
	}
}

// userSessionFor dials the user through the front, with the hub answering
// tunnel requests with answer.
func userSessionFor(t *testing.T, f *roleFixture, answer func(n int, req relay.HubRPCRequest) hubAnswer) (conduit.LocalSession, chan conduit.Stream) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	f.admitAs(registry.PrincipalUser, "tok-user", func(path string, body []byte) hubAnswer {
		if path != "rpc" {
			return hubAnswer{status: http.StatusServiceUnavailable}
		}
		var req relay.HubRPCRequest
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		n++
		i := n
		mu.Unlock()
		return answer(i, req)
	})
	cfg, streams := tunnelUser()
	ls, _, err := f.dial(t, relaytest.UserHello("user-1"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return ls, streams
}

// TestRoleTunnel_SameRelayOpensLocally (design §3.9 Delivery): when the
// hub names a target session this relay holds, the relay opens the target
// stream itself, with no bridge, passes the hub's grant unchanged, splices
// it to a user stream it opens, and records the tunnel with the target's
// own ids.
func TestRoleTunnel_SameRelayOpensLocally(t *testing.T) {
	f := newRoleFixture(t)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, f.node, target.config)
	ls, streams := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
	})

	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusOK || resp.GetRequestId() != "t1" {
		t.Fatalf("answer %v, want 200 for t1", resp)
	}
	userStreamID := streamIDOf(t, resp)
	targetStreamID := relaytest.Wait(t, target.ids, "the target stream")
	if got := string(target.lastGrant()); got != "hub-signed-open-grant" {
		t.Fatalf("target got grant %q, want the hub's unchanged", got)
	}
	tn, ok := f.role.Tunnel(ls.Info().SessionID, userStreamID)
	if !ok {
		t.Fatalf("no tunnel recorded for user stream %d (tunnels %+v)", userStreamID, f.role.Tunnels())
	}
	if tn.Bridge != nil {
		t.Fatal("a same-relay tunnel has a bridge")
	}
	if want := (relay.TargetStream{SessionID: rec.SessionID, StreamID: targetStreamID}); tn.Target != want || tn.OpenJTI != "jti-1" {
		t.Fatalf("tunnel %+v, want target %+v and jti-1", tn, want)
	}
	if n := f.node.Relay.ActiveBridges(); n != 0 {
		t.Fatalf("%d bridges, want none", n)
	}
	assertEcho(t, relaytest.Wait(t, streams, "the user stream"))
}

// TestRoleTunnel_OtherRelayOpensBridge (design §3.9 Delivery): when the
// target session is held by another relay, the user's relay opens exactly
// one bridge to it, and the tunnel records the bridge and the owner's
// target-side ids.
func TestRoleTunnel_OtherRelayOpensBridge(t *testing.T) {
	f := newRoleFixture(t)
	owner := f.w.StartNode("relay-1", nil)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, owner, target.config)
	ls, streams := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, owner.Internal.URL)}
	})

	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusOK {
		t.Fatalf("answer %v, want 200", resp)
	}
	userStreamID := streamIDOf(t, resp)
	targetStreamID := relaytest.Wait(t, target.ids, "the target stream")
	tn, ok := f.role.Tunnel(ls.Info().SessionID, userStreamID)
	if !ok || tn.Bridge == nil {
		t.Fatalf("tunnel %+v, %v; want one with a bridge", tn, ok)
	}
	want := relay.TargetStream{SessionID: rec.SessionID, StreamID: targetStreamID}
	if tn.Target != want || tn.Bridge.Target() != want {
		t.Fatalf("tunnel target %+v, bridge target %+v; want %+v", tn.Target, tn.Bridge.Target(), want)
	}
	if got := tn.Bridge.Owner(); got.InstanceID != "relay-1" || got.Endpoint != owner.Internal.URL {
		t.Fatalf("bridge owner %+v, want relay-1 at %s", got, owner.Internal.URL)
	}
	if n := owner.Relay.ActiveBridges(); n != 1 {
		t.Fatalf("owner holds %d bridges, want exactly 1", n)
	}
	if got := string(target.lastGrant()); got != "hub-signed-open-grant" {
		t.Fatalf("target got grant %q, want the hub's unchanged", got)
	}
	assertEcho(t, relaytest.Wait(t, streams, "the user stream"))
}

// TestRoleTunnel_StaleRouteRetriesWithExclusion: a target the owner no
// longer holds sends the request back to the hub with that target
// excluded, and the tunnel opens on the target the hub names next.
func TestRoleTunnel_StaleRouteRetriesWithExclusion(t *testing.T) {
	f := newRoleFixture(t)
	owner := f.w.StartNode("relay-1", nil)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, owner, target.config)
	gone := rec
	gone.SessionID = "session-gone"
	var (
		mu       sync.Mutex
		excluded [][]string
	)
	ls, _ := userSessionFor(t, f, func(n int, req relay.HubRPCRequest) hubAnswer {
		mu.Lock()
		excluded = append(excluded, req.ExcludeTargets)
		mu.Unlock()
		if n == 1 {
			return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, gone, owner.Internal.URL)}
		}
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, owner.Internal.URL)}
	})

	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusOK {
		t.Fatalf("answer %v, want 200 after re-resolution", resp)
	}
	_ = streamIDOf(t, resp)
	_ = relaytest.Wait(t, target.ids, "the target stream")
	mu.Lock()
	defer mu.Unlock()
	if len(excluded) != 2 || len(excluded[0]) != 0 || len(excluded[1]) != 1 || excluded[1][0] != "session-gone" {
		t.Fatalf("hub requests excluded %v, want [] then [session-gone]", excluded)
	}
}

// TestRoleTunnel_StaleRouteBudget: when every target the hub names is
// stale, the relay stops after the re-resolution budget and answers with
// the hub's unavailable answer; no tunnel is recorded.
func TestRoleTunnel_StaleRouteBudget(t *testing.T) {
	f := newRoleFixture(t)
	owner := f.w.StartNode("relay-1", nil)
	rec := dialTarget(t, f.w, owner, newEchoTarget().config)
	gone := rec
	gone.SessionID = "session-gone"
	ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, gone, owner.Internal.URL)}
	})
	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusServiceUnavailable || !bytes.Contains(resp.GetBody(), []byte("agent_session_unavailable")) {
		t.Fatalf("answer %v, want the hub's 503 agent_session_unavailable", resp)
	}
	if n := f.hub.count("rpc"); n != MaxTunnelReResolves+1 {
		t.Fatalf("%d hub calls, want %d", n, MaxTunnelReResolves+1)
	}
	if tns := f.role.Tunnels(); len(tns) != 0 {
		t.Fatalf("tunnels %+v, want none", tns)
	}
}

// TestRoleTunnel_BridgeRefusesAcceptWithoutTargetIDs: the relay role's
// bridges are strict. An owner whose accept names no target stream gets
// the hop closed with 4400, the user gets the unavailable answer, and no
// tunnel is recorded.
func TestRoleTunnel_BridgeRefusesAcceptWithoutTargetIDs(t *testing.T) {
	f := newRoleFixture(t)
	fake := relaytest.StartFakeOwner(t, "", 0)
	rec := registry.SessionRecord{SessionID: "remote-session", RelayInstanceID: "relay-x", RelayGeneration: 3}
	ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, fake.URL)}
	})
	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusServiceUnavailable {
		t.Fatalf("answer %v, want 503", resp)
	}
	relaytest.Wait(t, fake.Opens, "the bridge's StreamOpen")
	if c := relaytest.Wait(t, fake.Closes, "the relay's StreamClose"); c == nil || c.GetCode() != conduit.CloseProtocolError {
		t.Fatalf("relay sent %v on the hop, want StreamClose 4400", c)
	}
	if tns := f.role.Tunnels(); len(tns) != 0 {
		t.Fatalf("tunnels %+v, want none", tns)
	}
}

// TestRoleTunnel_ReportsOpenTunnelsForCap: each tunnel request tells the
// hub how many tunnels the session already has open or opening, so the hub
// can apply its per-session cap.
func TestRoleTunnel_ReportsOpenTunnelsForCap(t *testing.T) {
	f := newRoleFixture(t)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, f.node, target.config)
	var (
		mu     sync.Mutex
		counts []int
	)
	ls, _ := userSessionFor(t, f, func(_ int, req relay.HubRPCRequest) hubAnswer {
		mu.Lock()
		counts = append(counts, req.OpenTunnels)
		mu.Unlock()
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
	})
	_ = streamIDOf(t, requestTunnel(t, ls))
	_ = streamIDOf(t, requestTunnel(t, ls))
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != 2 || counts[0] != 0 || counts[1] != 1 {
		t.Fatalf("open tunnel counts sent to the hub %v, want [0 1]", counts)
	}
	var last relay.HubRPCRequest
	f.hub.last("rpc", &last)
	if len(last.Features) != 2 || last.Features[0] != relay.HubFeatureTunnels || last.Features[1] != relay.HubFeatureTunnelRecheck {
		t.Fatalf("forwarded features %v, want [%s %s]", last.Features, relay.HubFeatureTunnels, relay.HubFeatureTunnelRecheck)
	}
}

// refusingTarget is an agent session config that refuses every stream
// with code, as a target refusing a grant does.
func refusingTarget(code uint32, opened chan<- struct{}) conduit.Config {
	return refusingTargetWithReason(code, "grant_invalid", opened)
}

func refusingTargetWithReason(code uint32, reason string, opened chan<- struct{}) conduit.Config {
	return conduit.Config{StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
		opened <- struct{}{}
		return ps.Reject(code, reason)
	})}
}

// TestRoleTunnel_TargetRefusalMapped: a target that refuses the tunnel's
// stream with 4403, 4404, or 4504 upstream_unreachable gets the user the
// hub's answer for that close code (the in-process mapping), and no tunnel
// is recorded. A close code the hub gave no answer for (or a 4504 whose
// reason is not a target-port refusal) gets the unavailable answer.
func TestRoleTunnel_TargetRefusalMapped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   uint32
		reason string
		status int32
		want   string
	}{
		{name: "forbidden", code: conduit.CloseForbidden, reason: "grant_invalid", status: http.StatusForbidden, want: "forbidden"},
		{name: "target not found", code: relay.CloseTargetNotFound, reason: "target_not_found", status: http.StatusNotFound, want: "agent_not_found"},
		{name: "upstream unreachable", code: conduit.CloseRelayTimeout, reason: relay.ReasonUpstreamUnreachable, status: http.StatusServiceUnavailable, want: "upstream_unreachable"},
		{name: "4504 non-target reason", code: conduit.CloseRelayTimeout, reason: relay.ReasonRegistryUnavailable, status: http.StatusServiceUnavailable, want: "agent_session_unavailable"},
		{name: "4504 relay link detail", code: conduit.CloseRelayTimeout, reason: relay.ReasonUpstreamUnreachable + ": opening the target stream failed", status: http.StatusServiceUnavailable, want: "agent_session_unavailable"},
		{name: "unmapped", code: conduit.CloseRelayRestart, reason: "relay_restart", status: http.StatusServiceUnavailable, want: "agent_session_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoleFixture(t)
			opened := make(chan struct{}, 4)
			rec := dialTarget(t, f.w, f.node, refusingTargetWithReason(tc.code, tc.reason, opened))
			ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
				in := tunnelInstruction(t, rec, f.node.Internal.URL)
				in.Tunnel.TargetRefusals = testTargetRefusals(t)
				return hubAnswer{status: http.StatusOK, body: in}
			})
			resp := requestTunnel(t, ls)
			if resp.GetStatus() != tc.status || !bytes.Contains(resp.GetBody(), []byte(tc.want)) {
				t.Fatalf("answer %v, want %d %s", resp, tc.status, tc.want)
			}
			relaytest.Wait(t, opened, "the target's StreamOpen")
			if tns := f.role.Tunnels(); len(tns) != 0 {
				t.Fatalf("tunnels %+v, want none", tns)
			}
			if n := f.hub.count("rpc"); n != 1 {
				t.Fatalf("%d hub calls, want 1 (a refusal is not a stale route)", n)
			}
		})
	}
}

// TestRoleTunnel_UpstreamUnreachableFallbackWithoutTargetRefusals: even when
// the hub does not populate TargetRefusals[4504], a target 4504
// upstream_unreachable refusal still reports upstream_unreachable rather than
// agent_session_unavailable.
func TestRoleTunnel_UpstreamUnreachableFallbackWithoutTargetRefusals(t *testing.T) {
	f := newRoleFixture(t)
	opened := make(chan struct{}, 4)
	rec := dialTarget(t, f.w, f.node, refusingTargetWithReason(conduit.CloseRelayTimeout, relay.ReasonUpstreamUnreachable, opened))
	ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		in := tunnelInstruction(t, rec, f.node.Internal.URL)
		return hubAnswer{status: http.StatusOK, body: in}
	})
	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusServiceUnavailable || !bytes.Contains(resp.GetBody(), []byte("upstream_unreachable")) {
		t.Fatalf("answer %v, want 503 upstream_unreachable", resp)
	}
	relaytest.Wait(t, opened, "the target's StreamOpen")
}

// TestRoleTunnel_UserSessionDrainingAfterHubAnswer: when the user session
// starts draining after the hub answered, the user stream cannot be
// opened: the target stream already opened is closed, the user gets the
// session layer's bare 503 with Retry-After 0, and no tunnel is recorded.
func TestRoleTunnel_UserSessionDrainingAfterHubAnswer(t *testing.T) {
	f := newRoleFixture(t)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, f.node, target.config)
	var (
		mu          sync.Mutex
		userSession string
	)
	ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		// The tunnel request is still in flight, so the drained session
		// stays open until it is answered.
		mu.Lock()
		id := userSession
		mu.Unlock()
		if rls, _, ok := f.node.Relay.Local(context.Background(), id); ok {
			_ = rls.GoAway(conduit.GoAwayOptions{})
		}
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
	})
	mu.Lock()
	userSession = ls.Info().SessionID
	mu.Unlock()
	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusServiceUnavailable || resp.GetHeaders()[conduit.RetryAfterHeader] != "0" || len(resp.GetBody()) != 0 {
		t.Fatalf("answer %v, want a bare 503 with Retry-After 0", resp)
	}
	relaytest.Wait(t, target.ids, "the target stream")
	relaytest.Wait(t, target.ends, "the target stream's end")
	if tns := f.role.Tunnels(); len(tns) != 0 {
		t.Fatalf("tunnels %+v, want none", tns)
	}
}

// TestRoleTunnel_InstructionOnlyForTunnelRequests: an instruction to open
// a tunnel in the hub's answer to any other RPC is a malformed answer, and
// nothing is opened.
func TestRoleTunnel_InstructionOnlyForTunnelRequests(t *testing.T) {
	f := newRoleFixture(t)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, f.node, target.config)
	ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, req := range []*conduitv1.RpcRequest{
		{RequestId: "g1", Method: http.MethodGet, Path: relay.TunnelsRPCPath},
		{RequestId: "p1", Method: http.MethodPost, Path: "/v1/other"},
	} {
		resp, err := ls.Call(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetStatus() != http.StatusBadGateway {
			t.Fatalf("%s %s: answer %v, want 502 (malformed hub answer)", req.GetMethod(), req.GetPath(), resp)
		}
	}
	if tns := f.role.Tunnels(); len(tns) != 0 {
		t.Fatalf("tunnels %+v, want none", tns)
	}
	select {
	case id := <-target.ids:
		t.Fatalf("the target accepted stream %d, want none", id)
	default:
	}
}

// TestRoleTunnel_UnreachableOwnerExcludesRelay: when the owner relay the
// hub named cannot be reached, the request goes back to the hub with that
// relay excluded (not just the one session), as the router excludes an
// unreachable owner, and the tunnel opens on the target named next.
func TestRoleTunnel_UnreachableOwnerExcludesRelay(t *testing.T) {
	f := newRoleFixture(t)
	owner := f.w.StartNode("relay-1", nil)
	target := newEchoTarget()
	rec := dialTarget(t, f.w, owner, target.config)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	gone := registry.SessionRecord{SessionID: "session-on-dead-relay", RelayInstanceID: "relay-dead", RelayGeneration: 1}
	var (
		mu   sync.Mutex
		reqs []relay.HubRPCRequest
	)
	ls, _ := userSessionFor(t, f, func(n int, req relay.HubRPCRequest) hubAnswer {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		if n == 1 {
			return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, gone, deadURL)}
		}
		return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, owner.Internal.URL)}
	})
	resp := requestTunnel(t, ls)
	if resp.GetStatus() != http.StatusOK {
		t.Fatalf("answer %v, want 200 after re-resolution", resp)
	}
	_ = relaytest.Wait(t, target.ids, "the target stream")
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 || len(reqs[1].ExcludeRelays) != 1 || reqs[1].ExcludeRelays[0] != "relay-dead" || len(reqs[1].ExcludeTargets) != 0 {
		t.Fatalf("hub requests %+v, want the second to exclude relay-dead only", reqs)
	}
}

// testTargetRefusals are the answers by target close code, as the hub
// sends them (pkg/hub relayTunnelTargetRefusals).
func testTargetRefusals(t *testing.T) map[uint32][]byte {
	t.Helper()
	return map[uint32][]byte{
		relay.CloseTargetNotFound: mustMarshalRPC(t, &conduitv1.RpcResponse{Status: http.StatusNotFound, Body: []byte(`{"error":{"code":"agent_not_found"}}`)}),
		conduit.CloseForbidden:    mustMarshalRPC(t, &conduitv1.RpcResponse{Status: http.StatusForbidden, Body: []byte(`{"error":{"code":"forbidden"}}`)}),
		conduit.CloseRelayTimeout: mustMarshalRPC(t, &conduitv1.RpcResponse{Status: http.StatusServiceUnavailable, Body: []byte(`{"error":{"code":"upstream_unreachable"}}`)}),
	}
}

// TestRoleTunnel_TargetRefusalOverBridge: the bridge path. The owner relay
// admits the bridge and opens the target stream, the target refuses it
// (4403 grant_invalid when the stale-route race slips past the owner's
// admission, 4404, or 4504 upstream_unreachable), and the refusal reaches the
// user as the hub's answer for that close code. No tunnel is recorded, and
// the hub is asked once (a refusal is not a stale route).
func TestRoleTunnel_TargetRefusalOverBridge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   uint32
		reason string
		status int32
		want   string
	}{
		{name: "forbidden", code: conduit.CloseForbidden, reason: "grant_invalid", status: http.StatusForbidden, want: "forbidden"},
		{name: "target not found", code: relay.CloseTargetNotFound, reason: "target_not_found", status: http.StatusNotFound, want: "agent_not_found"},
		{name: "upstream unreachable", code: conduit.CloseRelayTimeout, reason: relay.ReasonUpstreamUnreachable, status: http.StatusServiceUnavailable, want: "upstream_unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoleFixture(t)
			owner := f.w.StartNode("relay-1", nil)
			opened := make(chan struct{}, 4)
			rec := dialTarget(t, f.w, owner, refusingTargetWithReason(tc.code, tc.reason, opened))
			ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
				in := tunnelInstruction(t, rec, owner.Internal.URL)
				in.Tunnel.TargetRefusals = testTargetRefusals(t)
				return hubAnswer{status: http.StatusOK, body: in}
			})
			resp := requestTunnel(t, ls)
			if resp.GetStatus() != tc.status || !bytes.Contains(resp.GetBody(), []byte(tc.want)) {
				t.Fatalf("answer %v, want %d %s", resp, tc.status, tc.want)
			}
			relaytest.Wait(t, opened, "the target's StreamOpen, through the owner relay")
			if tns := f.role.Tunnels(); len(tns) != 0 {
				t.Fatalf("tunnels %+v, want none", tns)
			}
			if n := f.hub.count("rpc"); n != 1 {
				t.Fatalf("%d hub calls, want 1 (a refusal is not a stale route)", n)
			}
		})
	}
}

// tunnelLogRecorder records the attributes of every log record whose
// message is msg.
type tunnelLogRecorder struct {
	msg  string
	mu   sync.Mutex
	recs []map[string]string
}

func (h *tunnelLogRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *tunnelLogRecorder) Handle(_ context.Context, r slog.Record) error {
	if r.Message != h.msg {
		return nil
	}
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.recs = append(h.recs, attrs)
	h.mu.Unlock()
	return nil
}
func (h *tunnelLogRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *tunnelLogRecorder) WithGroup(string) slog.Handler      { return h }

// only returns the single recorded record, failing the test otherwise.
func (h *tunnelLogRecorder) only(t *testing.T) map[string]string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.recs) != 1 {
		t.Fatalf("%d %q records, want 1: %v", len(h.recs), h.msg, h.recs)
	}
	return h.recs[0]
}

// TestRoleTunnel_OpenedLogCarriesRoute (ptone/scion#6562): the relay's
// "Conduit tunnel opened" line names the relay that holds the target
// session (owner_instance) and whether that is this relay (route=local) or
// another one reached through a bridge (route=remote), as the hub's tunnel
// lines do.
func TestRoleTunnel_OpenedLogCarriesRoute(t *testing.T) {
	t.Run("same relay", func(t *testing.T) {
		f := newRoleFixture(t)
		logs := &tunnelLogRecorder{msg: "Conduit tunnel opened"}
		f.role.log = slog.New(logs)
		target := newEchoTarget()
		rec := dialTarget(t, f.w, f.node, target.config)
		ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
			return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
		})
		if resp := requestTunnel(t, ls); resp.GetStatus() != http.StatusOK {
			t.Fatalf("answer %v, want 200", resp)
		}
		got := logs.only(t)
		if got["route"] != "local" || got["owner_instance"] != "relay-0" || got["bridged"] != "false" {
			t.Fatalf("tunnel opened %v; want route=local owner_instance=relay-0 bridged=false", got)
		}
	})
	t.Run("other relay", func(t *testing.T) {
		f := newRoleFixture(t)
		logs := &tunnelLogRecorder{msg: "Conduit tunnel opened"}
		f.role.log = slog.New(logs)
		owner := f.w.StartNode("relay-1", nil)
		target := newEchoTarget()
		rec := dialTarget(t, f.w, owner, target.config)
		ls, _ := userSessionFor(t, f, func(int, relay.HubRPCRequest) hubAnswer {
			return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, owner.Internal.URL)}
		})
		if resp := requestTunnel(t, ls); resp.GetStatus() != http.StatusOK {
			t.Fatalf("answer %v, want 200", resp)
		}
		got := logs.only(t)
		if got["route"] != "remote" || got["owner_instance"] != "relay-1" || got["bridged"] != "true" {
			t.Fatalf("tunnel opened %v; want route=remote owner_instance=relay-1 bridged=true", got)
		}
	})
}

// blockingTunnelOpenedHandler intercepts the first "Conduit tunnel opened" log
// record (which runs after the tunnel is added to the table and before
// openTunnel returns to HandleRPC's deferred release), signalling paused and
// waiting for release before returning.
type blockingTunnelOpenedHandler struct {
	tripped atomic.Bool
	paused  chan struct{}
	release chan struct{}
}

func (h *blockingTunnelOpenedHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *blockingTunnelOpenedHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "Conduit tunnel opened" && h.tripped.CompareAndSwap(false, true) {
		close(h.paused)
		<-h.release
	}
	return nil
}
func (h *blockingTunnelOpenedHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingTunnelOpenedHandler) WithGroup(string) slog.Handler      { return h }

// TestRoleTunnel_NoDoubleCountDuringOpen verifies that a concurrent tunnel
// request arriving after the first tunnel is added to tunnelTable and before
// HandleRPC returns does not double-count the first tunnel (pending + open == 2)
// in OpenTunnels, and that error paths still release the pending reservation.
func TestRoleTunnel_NoDoubleCountDuringOpen(t *testing.T) {
	t.Run("concurrent open does not double-count", func(t *testing.T) {
		f := newRoleFixture(t)
		hook := &blockingTunnelOpenedHandler{
			paused:  make(chan struct{}),
			release: make(chan struct{}),
		}
		f.role.log = slog.New(hook)

		target := newEchoTarget()
		rec := dialTarget(t, f.w, f.node, target.config)
		var (
			mu     sync.Mutex
			counts []int
		)
		ls, _ := userSessionFor(t, f, func(_ int, req relay.HubRPCRequest) hubAnswer {
			mu.Lock()
			counts = append(counts, req.OpenTunnels)
			mu.Unlock()
			// Enforce a hub cap of 2 open tunnels per session: if the first
			// tunnel is double-counted as 2, the second request is rejected.
			if req.OpenTunnels >= 2 {
				return hubAnswer{
					status: http.StatusOK,
					body: relay.HubRPCResponse{
						RPC: mustMarshalRPC(t, &conduitv1.RpcResponse{
							Status: http.StatusTooManyRequests,
							Body:   []byte(`{"error":{"code":"too_many_tunnels"}}`),
						}),
					},
				}
			}
			return hubAnswer{status: http.StatusOK, body: tunnelInstruction(t, rec, f.node.Internal.URL)}
		})

		callTunnel := func(reqID string) *conduitv1.RpcResponse {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			resp, err := ls.Call(ctx, &conduitv1.RpcRequest{
				RequestId: reqID,
				Method:    http.MethodPost,
				Path:      "/v1/tunnels",
				Body:      []byte(`{"agent":"agent-1","kind":"pty"}`),
			})
			if err != nil {
				t.Errorf("request %s: %v", reqID, err)
				return nil
			}
			return resp
		}

		firstDone := make(chan *conduitv1.RpcResponse, 1)
		go func() {
			firstDone <- callTunnel("t-first")
		}()

		// Wait until tunnel 1 has been committed to tunnelTable, while
		// HandleRPC for tunnel 1 has not yet returned.
		relaytest.Wait(t, hook.paused, "first tunnel added to table")

		// Send tunnel 2 concurrently while tunnel 1's HandleRPC is still active.
		secondResp := callTunnel("t-second")
		close(hook.release)
		firstResp := relaytest.Wait(t, firstDone, "first tunnel RPC answer")

		if firstResp.GetStatus() != http.StatusOK {
			t.Fatalf("first tunnel answer = %v, want 200", firstResp)
		}
		if secondResp.GetStatus() != http.StatusOK {
			t.Fatalf("second tunnel answer = %v, want 200 (first tunnel was double-counted)", secondResp)
		}

		mu.Lock()
		gotCounts := append([]int(nil), counts...)
		mu.Unlock()
		if len(gotCounts) != 2 || gotCounts[0] != 0 || gotCounts[1] != 1 {
			t.Fatalf("OpenTunnels sent to hub = %v, want [0 1]", gotCounts)
		}
		if got := len(f.role.Tunnels()); got != 2 {
			t.Fatalf("open tunnels = %d, want 2", got)
		}
	})

	t.Run("error path releases pending reservation", func(t *testing.T) {
		f := newRoleFixture(t)
		opened := make(chan struct{}, 4)
		rec := dialTarget(t, f.w, f.node, refusingTargetWithReason(conduit.CloseForbidden, "grant_invalid", opened))
		var (
			mu     sync.Mutex
			counts []int
		)
		ls, _ := userSessionFor(t, f, func(_ int, req relay.HubRPCRequest) hubAnswer {
			mu.Lock()
			counts = append(counts, req.OpenTunnels)
			mu.Unlock()
			in := tunnelInstruction(t, rec, f.node.Internal.URL)
			in.Tunnel.TargetRefusals = testTargetRefusals(t)
			return hubAnswer{status: http.StatusOK, body: in}
		})

		resp1 := requestTunnel(t, ls)
		if resp1.GetStatus() != http.StatusForbidden {
			t.Fatalf("first attempt status = %d, want 403", resp1.GetStatus())
		}
		resp2 := requestTunnel(t, ls)
		if resp2.GetStatus() != http.StatusForbidden {
			t.Fatalf("second attempt status = %d, want 403", resp2.GetStatus())
		}

		mu.Lock()
		gotCounts := append([]int(nil), counts...)
		mu.Unlock()
		if len(gotCounts) != 2 || gotCounts[0] != 0 || gotCounts[1] != 0 {
			t.Fatalf("OpenTunnels sent to hub = %v, want [0 0] after error-path release", gotCounts)
		}
	})
}

// TestTunnelTable_CommitAndRelease verifies tunnelTable's atomic reservation
// promotion: commit moves the count from pending to open in one critical
// section, a subsequent release is a no-op, and uncommitted reservations are
// freed on release.
func TestTunnelTable_CommitAndRelease(t *testing.T) {
	var tbl tunnelTable

	n1, res1 := tbl.reserve("user-s1")
	if n1 != 0 {
		t.Fatalf("first reserve others = %d, want 0", n1)
	}
	remove1 := tbl.commit(res1, Tunnel{UserSessionID: "user-s1", UserStreamID: 1})

	// Before res1.release() runs (simulating deferred release after commit),
	// another reserve must see 1, not 2.
	n2, res2 := tbl.reserve("user-s1")
	if n2 != 1 {
		t.Fatalf("reserve after commit before release = %d, want 1", n2)
	}

	// Deferred release of the already-committed reservation must be a no-op
	// and must not decrement res2's pending count.
	res1.release()
	res1.release()

	n3, res3 := tbl.reserve("user-s1")
	if n3 != 2 {
		t.Fatalf("reserve after no-op release = %d, want 2", n3)
	}

	// Release uncommitted reservations (error/abort path).
	res2.release()
	res3.release()

	n4, res4 := tbl.reserve("user-s1")
	if n4 != 1 {
		t.Fatalf("reserve after releasing uncommitted reservations = %d, want 1", n4)
	}
	res4.release()

	// Removing the committed tunnel brings the count back to 0.
	remove1()
	n5, res5 := tbl.reserve("user-s1")
	if n5 != 0 {
		t.Fatalf("reserve after remove = %d, want 0", n5)
	}
	res5.release()
}
