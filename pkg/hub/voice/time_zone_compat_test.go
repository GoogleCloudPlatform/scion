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

package voice

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// legacyHello is the strict pre-time_zone session.hello decoder shape.
type legacyHello struct {
	V                     int                        `json:"v"`
	Type                  voiceproto.MessageType     `json:"type"`
	SessionID             string                     `json:"session_id,omitempty"`
	ClientKind            voiceproto.ClientKind      `json:"client_kind"`
	Audio                 voiceproto.AudioFormat     `json:"audio"`
	RequestedCreditWindow int                        `json:"requested_credit_window,omitempty"`
	Cursor                *voiceproto.PlaybackCursor `json:"cursor,omitempty"`
	Capabilities          []string                   `json:"capabilities,omitempty"`
}

func newTimeZoneHub(t *testing.T) *httptest.Server {
	t.Helper()
	base := newFakeDeps()
	base.checkOrigin = func(_ *http.Request) bool { return true }
	base.admit = func(_ *http.Request) AdmitResult {
		return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: "user-1"}}
	}
	h := NewHandler(base, Config{ProviderMode: ProviderModeSimulator, HelloTimeout: 2 * time.Second})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func baseHello() voiceproto.SessionHelloMessage {
	return voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	}
}

// expectReady sends the hello and reports whether the Hub answered with
// session.ready (true) or closed the connection (false).
func expectReady(t *testing.T, conn *websocket.Conn, raw []byte) bool {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for range 10 {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return false
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		if _, ok := msg.(voiceproto.SessionReadyMessage); ok {
			return true
		}
	}
	return false
}

func dialHub(t *testing.T, srv *httptest.Server, protos ...string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: protos}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func marshalHello(t *testing.T, m voiceproto.SessionHelloMessage) []byte {
	t.Helper()
	raw, err := voiceproto.MarshalMessage(m)
	if err != nil {
		t.Fatalf("marshal hello: %v", err)
	}
	return raw
}

// clientAdvert is what a client advertises; negotiated is what the peer picks.
// Client behavior under test is voiceproto.SessionHelloMessage.WithNegotiatedTimeZone,
// the exact rule voiceclient applies after the dial.
func TestTimeZoneCompatibilityMatrix(t *testing.T) {
	const zone = "America/Los_Angeles"
	newClientProtos := []string{SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1}
	oldClientProtos := []string{SubprotocolV1}

	t.Run("old_client_new_hub", func(t *testing.T) {
		srv := newTimeZoneHub(t)
		conn := dialHub(t, srv, oldClientProtos...)
		if conn.Subprotocol() != SubprotocolV1 {
			t.Fatalf("subprotocol = %q", conn.Subprotocol())
		}
		hello := baseHello().WithNegotiatedTimeZone(conn.Subprotocol(), zone)
		if !expectReady(t, conn, marshalHello(t, hello)) {
			t.Fatal("old client rejected by new hub")
		}
	})

	t.Run("new_client_new_hub", func(t *testing.T) {
		srv := newTimeZoneHub(t)
		conn := dialHub(t, srv, newClientProtos...)
		if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
			t.Fatalf("subprotocol = %q", conn.Subprotocol())
		}
		hello := baseHello().WithNegotiatedTimeZone(conn.Subprotocol(), zone)
		if hello.TimeZone != zone {
			t.Fatal("negotiated client omitted time_zone")
		}
		if !expectReady(t, conn, marshalHello(t, hello)) {
			t.Fatal("new client rejected by new hub")
		}
	})

	t.Run("new_client_new_hub_invalid_zone_ignored", func(t *testing.T) {
		srv := newTimeZoneHub(t)
		conn := dialHub(t, srv, newClientProtos...)
		hello := baseHello().WithNegotiatedTimeZone(conn.Subprotocol(), "Not/AZone")
		if !expectReady(t, conn, marshalHello(t, hello)) {
			t.Fatal("invalid browser zone must not fail the session")
		}
	})

	t.Run("new_hub_rejects_time_zone_without_negotiation", func(t *testing.T) {
		srv := newTimeZoneHub(t)
		conn := dialHub(t, srv, oldClientProtos...)
		hello := baseHello()
		hello.TimeZone = zone // a buggy client ignoring the negotiation
		if expectReady(t, conn, marshalHello(t, hello)) {
			t.Fatal("hub accepted time_zone from a peer that did not negotiate it")
		}
	})

	// Old hubs: strict decoder without time_zone and a subprotocol list that
	// predates the tz token.
	newLegacyHub := func(t *testing.T) (*httptest.Server, chan []byte) {
		t.Helper()
		got := make(chan []byte, 1)
		up := websocket.Upgrader{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			got <- raw
		}))
		t.Cleanup(srv.Close)
		return srv, got
	}
	strictLegacyDecode := func(t *testing.T, raw []byte) {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var h legacyHello
		if err := dec.Decode(&h); err != nil {
			t.Fatalf("legacy hub decoder rejected hello %s: %v", raw, err)
		}
	}

	for _, tc := range []struct {
		name   string
		protos []string
		want   string
	}{
		{"new_client_old_hub", newClientProtos, SubprotocolV1Feed},
		{"old_client_old_hub", oldClientProtos, SubprotocolV1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := newLegacyHub(t)
			conn := dialHub(t, srv, tc.protos...)
			if conn.Subprotocol() != tc.want {
				t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), tc.want)
			}
			hello := baseHello().WithNegotiatedTimeZone(conn.Subprotocol(), zone)
			if err := conn.WriteMessage(websocket.TextMessage, marshalHello(t, hello)); err != nil {
				t.Fatal(err)
			}
			select {
			case raw := <-got:
				if bytes.Contains(raw, []byte("time_zone")) {
					t.Fatalf("time_zone sent to a peer that did not negotiate it: %s", raw)
				}
				strictLegacyDecode(t, raw)
			case <-time.After(3 * time.Second):
				t.Fatal("legacy hub never received hello")
			}
		})
	}
}
