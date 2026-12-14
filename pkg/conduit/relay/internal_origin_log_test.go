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

package relay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

type relayLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *relayLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *relayLogCapture) raw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *relayLogCapture) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(c.raw(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

func (c *relayLogCapture) waitRecords(t *testing.T, msg string, want int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		recs := c.records(t, msg)
		if len(recs) >= want {
			return recs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d %q log records, got %d", want, msg, len(recs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newPairWithLogCapture(t *testing.T) (*pair, *relayLogCapture) {
	t.Helper()
	cap := &relayLogCapture{}
	logger := slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := relaytest.NewWorld(t)
	a := w.StartNode("relay-a", func(c *relay.Config) { c.Logger = logger })
	b := w.StartNode("relay-b", nil)
	w.SetPrincipal("a", agentPrincipal("L1", 1))
	target, _ := a.MustDial("a", relaytest.AgentHello(agentID, "L1", "", "pty", "tcp"), echoConfig())
	rec := w.Sessions(registry.PrincipalAgent, agentID).Sessions[0].Session
	return &pair{
		w: w, a: a, b: b, target: target, rec: rec,
		want: registry.Want{ProjectID: project, Incarnation: "L1"},
	}, cap
}

// TestInternalStreamOriginLogLevel verifies that the owning relay logs
// "Conduit internal stream opened" at INFO for tunnel and pty origins and at
// DEBUG for proxy, absent, and unrecognised origins.
func TestInternalStreamOriginLogLevel(t *testing.T) {
	p, logs := newPairWithLogCapture(t)
	rs := p.remote()

	cases := []struct {
		name       string
		origin     relay.StreamOrigin
		setOrigin  bool
		kind       conduitv1.StreamKind
		wantLevel  string
		wantOrigin string
		hasOrigin  bool
	}{
		{
			name:       "tunnel TCP logs INFO",
			origin:     relay.StreamOriginTunnel,
			setOrigin:  true,
			kind:       conduitv1.StreamKind_STREAM_KIND_TCP,
			wantLevel:  "INFO",
			wantOrigin: "tunnel",
			hasOrigin:  true,
		},
		{
			name:       "pty logs INFO",
			origin:     relay.StreamOriginPTY,
			setOrigin:  true,
			kind:       conduitv1.StreamKind_STREAM_KIND_PTY,
			wantLevel:  "INFO",
			wantOrigin: "pty",
			hasOrigin:  true,
		},
		{
			name:       "proxy TCP logs DEBUG",
			origin:     relay.StreamOriginProxy,
			setOrigin:  true,
			kind:       conduitv1.StreamKind_STREAM_KIND_TCP,
			wantLevel:  "DEBUG",
			wantOrigin: "proxy",
			hasOrigin:  true,
		},
		{
			name:      "missing origin defaults to DEBUG",
			setOrigin: false,
			kind:      conduitv1.StreamKind_STREAM_KIND_TCP,
			wantLevel: "DEBUG",
			hasOrigin: false,
		},
		{
			name:      "unknown origin ignored and defaults to DEBUG",
			origin:    relay.StreamOrigin("not-a-valid-origin"),
			setOrigin: true,
			kind:      conduitv1.StreamKind_STREAM_KIND_TCP,
			wantLevel: "DEBUG",
			hasOrigin: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if tc.setOrigin {
				ctx = relay.WithStreamOrigin(ctx, tc.origin)
			}
			st, err := rs.OpenStream(ctx, &conduitv1.StreamOpen{Kind: tc.kind})
			if err != nil {
				t.Fatalf("OpenStream: %v", err)
			}
			_ = st.Close()

			recs := logs.waitRecords(t, "Conduit internal stream opened", i+1)
			rec := recs[i]
			if got := rec["level"]; got != tc.wantLevel {
				t.Errorf("level = %v, want %s", got, tc.wantLevel)
			}
			if got := rec["session_id"]; got != p.rec.SessionID {
				t.Errorf("session_id = %v, want %s", got, p.rec.SessionID)
			}
			if got := rec["kind"]; got != tc.kind.String() {
				t.Errorf("kind = %v, want %s", got, tc.kind.String())
			}
			if got := rec["peer"]; got != "relay-b" {
				t.Errorf("peer = %v, want relay-b", got)
			}
			if _, ok := rec["stream_id"]; !ok {
				t.Errorf("missing stream_id field in %v", rec)
			}
			gotOrigin, present := rec["origin"]
			if present != tc.hasOrigin {
				t.Errorf("origin present = %v (%v), want %v", present, gotOrigin, tc.hasOrigin)
			}
			if tc.hasOrigin && gotOrigin != tc.wantOrigin {
				t.Errorf("origin = %v, want %s", gotOrigin, tc.wantOrigin)
			}
		})
	}
	if strings.Contains(logs.raw(), "not-a-valid-origin") {
		t.Errorf("unrecognised origin leaked into logs: %s", logs.raw())
	}
}

// dialSignedInternalStream opens a raw signed WebSocket to the owner relay's
// internal stream endpoint with an arbitrary rawQuery, sends StreamOpen, waits
// for StreamAccept, and closes the socket.
func dialSignedInternalStream(t *testing.T, p *pair, rawQuery string, kind conduitv1.StreamKind) {
	t.Helper()
	u := strings.TrimRight(p.a.Internal.URL, "/") + relay.InternalPathPrefix + "sessions/" + url.PathEscape(p.rec.SessionID) + "/stream"
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	kindStr, err := conduit.StreamKindFromProto(kind)
	if err != nil {
		t.Fatalf("StreamKindFromProto: %v", err)
	}
	wantJSON, err := json.Marshal(struct {
		ProjectID   string `json:"project_id,omitempty"`
		Incarnation string `json:"incarnation"`
		Capability  string `json:"capability,omitempty"`
	}{
		ProjectID:   p.want.ProjectID,
		Incarnation: p.want.Incarnation,
		Capability:  string(kindStr),
	})
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	req.Header.Set(relay.HeaderWant, string(wantJSON))
	relay.SetPeerTarget(req, p.rec.RelayInstanceID, p.rec.RelayGeneration)
	if err := p.b.Peers.Auth.Sign(req); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(u, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, req.Header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("Dial(%q) failed (status %d): %v", rawQuery, status, err)
	}
	defer func() { _ = conn.Close() }()
	openBytes, err := proto.Marshal(&conduitv1.Frame{
		Body: &conduitv1.Frame_StreamOpen{
			StreamOpen: &conduitv1.StreamOpen{
				StreamId:      1,
				Kind:          kind,
				InitialWindow: conduit.DefaultStreamWindow,
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal StreamOpen: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, openBytes); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	_, acceptBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	f := &conduitv1.Frame{}
	if err := proto.Unmarshal(acceptBytes, f); err != nil {
		t.Fatalf("unmarshal accept: %v", err)
	}
	if f.GetStreamAccept() == nil {
		t.Fatalf("expected StreamAccept, got %s", conduit.FrameType(f))
	}
}

// TestInternalStreamOriginSecretQueryParamsNotLogged proves that secret-bearing
// or unrecognised query parameters and values on the internal stream endpoint
// are never recorded in relay logs.
func TestInternalStreamOriginSecretQueryParamsNotLogged(t *testing.T) {
	p, logs := newPairWithLogCapture(t)

	// Valid origin alongside secret-bearing query parameters.
	dialSignedInternalStream(t, p, "origin=tunnel&token=secret-bearer-12345&api_key=sk-secret-999", conduitv1.StreamKind_STREAM_KIND_TCP)
	recs := logs.waitRecords(t, "Conduit internal stream opened", 1)
	if recs[0]["level"] != "INFO" || recs[0]["origin"] != "tunnel" {
		t.Fatalf("record 0 = %v, want level=INFO origin=tunnel", recs[0])
	}

	// Secret-bearing unrecognised origin value and credential query parameter.
	dialSignedInternalStream(t, p, "origin=secret-origin-token-67890&credential=super-secret-cred", conduitv1.StreamKind_STREAM_KIND_TCP)
	recs = logs.waitRecords(t, "Conduit internal stream opened", 2)
	if recs[1]["level"] != "DEBUG" {
		t.Fatalf("record 1 level = %v, want DEBUG", recs[1]["level"])
	}
	if _, present := recs[1]["origin"]; present {
		t.Fatalf("record 1 must omit unrecognised origin, got %v", recs[1]["origin"])
	}

	raw := logs.raw()
	for _, forbidden := range []string{
		"secret-bearer-12345",
		"sk-secret-999",
		"secret-origin-token-67890",
		"super-secret-cred",
		"api_key",
		"credential",
		"token=",
	} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("relay logs must not contain %q; logs:\n%s", forbidden, raw)
		}
	}
}

// TestInternalStreamOriginSignatureTamperRejected verifies that the relay-peer
// signature covers the origin query parameter: tampering with ?origin= after
// signing fails with HTTP 401 before serveStream executes.
func TestInternalStreamOriginSignatureTamperRejected(t *testing.T) {
	p, logs := newPairWithLogCapture(t)

	base := strings.TrimRight(p.a.Internal.URL, "/") + relay.InternalPathPrefix + "sessions/" + url.PathEscape(p.rec.SessionID) + "/stream"
	signedURL := base + "?origin=proxy"
	req, err := http.NewRequest(http.MethodGet, signedURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set(relay.HeaderWant, `{"project_id":"`+p.want.ProjectID+`","incarnation":"`+p.want.Incarnation+`","capability":"tcp"}`)
	relay.SetPeerTarget(req, p.rec.RelayInstanceID, p.rec.RelayGeneration)
	if err := p.b.Peers.Auth.Sign(req); err != nil {
		t.Fatalf("Sign: %v", err)
	}

	tamperedWS := "ws" + strings.TrimPrefix(base, "http") + "?origin=tunnel"
	conn, resp, err := websocket.DefaultDialer.Dial(tamperedWS, req.Header)
	if err == nil {
		_ = conn.Close()
		t.Fatal("tampered origin query parameter was accepted, want 401")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("tampered origin status = %d, want 401 (err=%v)", status, err)
	}
	if recs := logs.records(t, "Conduit internal stream opened"); len(recs) != 0 {
		t.Fatalf("expected 0 open logs after rejected tamper, got %d", len(recs))
	}
}
