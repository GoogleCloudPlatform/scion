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

package substrate

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRouterClient_DialWebSocket_ControlPortAndRetries503(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var attempts atomic.Int32
	var gotActor, gotAuth, gotQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			http.Error(w, "resuming actor", http.StatusServiceUnavailable)
			return
		}
		gotActor = r.Header.Get(TargetActorHeader)
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(mt, append([]byte("echo:"), msg...))
	}))
	t.Cleanup(srv.Close)

	c := NewRouterClient(srv.URL)
	sleeps := recordSleeps(c)

	conn, _, err := c.DialWebSocket(testCtx(t), "scion-proj", "actor-1", ControlServerPort, "/scion/v1/pty?cols=100&rows=30", http.Header{
		"Authorization": []string{"Bearer tok-123"},
	})
	if err != nil {
		t.Fatalf("DialWebSocket() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	if attempts.Load() != 3 {
		t.Errorf("attempts = %d, want 3", attempts.Load())
	}
	if len(*sleeps) != 2 {
		t.Errorf("sleeps = %v, want 2 backoff waits", *sleeps)
	}
	if gotActor != "scion-proj/actor-1" {
		t.Errorf("TargetActorHeader = %q, want scion-proj/actor-1", gotActor)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want Bearer tok-123", gotAuth)
	}
	if gotQuery != "cols=100&rows=30" {
		t.Errorf("RawQuery = %q, want cols=100&rows=30", gotQuery)
	}

	if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	_, got, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if string(got) != "echo:ping" {
		t.Errorf("echo = %q, want echo:ping", got)
	}
}

func TestRouterClient_DialWebSocket_ControlPortOverMTLS(t *testing.T) {
	fx := newRouterTLSFixture(t)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	type seen struct {
		actor, cn, alpn string
	}
	gotCh := make(chan seen, 1)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn, alpn := "", ""
		if r.TLS != nil {
			alpn = r.TLS.NegotiatedProtocol
			if len(r.TLS.PeerCertificates) > 0 {
				cn = r.TLS.PeerCertificates[0].Subject.CommonName
			}
		}
		gotCh <- seen{r.Header.Get(TargetActorHeader), cn, alpn}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("hello-mtls"))
	}))
	srv.TLS = fx.serverTLS()
	srv.StartTLS()
	t.Cleanup(srv.Close)

	c := NewRouterClientWithOptions(RouterOptions{
		Endpoint: srv.URL,
		TLS:      fx.src,
	})
	conn, _, err := c.DialWebSocket(testCtx(t), "scion-space", "actor-tls", ControlServerPort, "/scion/v1/pty", nil)
	if err != nil {
		t.Fatalf("DialWebSocket() over mTLS error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if string(msg) != "hello-mtls" {
		t.Errorf("msg = %q, want hello-mtls", msg)
	}

	got := <-gotCh
	if got.actor != "scion-space/actor-tls" || got.cn != "scion-broker" || got.alpn != "http/1.1" {
		t.Errorf("mTLS seen = %+v, want actor=scion-space/actor-tls cn=scion-broker alpn=http/1.1", got)
	}
}

func TestRouterClient_DialWebSocket_RefusesPlaintextWhenTLSEnabled(t *testing.T) {
	fx := newRouterTLSFixture(t)
	c := NewRouterClientWithOptions(RouterOptions{
		Endpoint: "http://atenet-router.ate-system.svc",
		TLS:      fx.src,
	})
	_, _, err := c.DialWebSocket(testCtx(t), "space", "actor", ControlServerPort, "/scion/v1/pty", nil)
	if err == nil || !strings.Contains(err.Error(), "must use https://") {
		t.Fatalf("DialWebSocket() err = %v, want https:// refusal", err)
	}
}

func TestRouterClient_DialWebSocket_ConnectPathAnd503Retry(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	innerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("via-connect:"+r.URL.Path))
	}))
	t.Cleanup(innerSrv.Close)
	innerAddr := strings.TrimPrefix(innerSrv.URL, "http://")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var connectAttempts atomic.Int32
	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if connectAttempts.Add(1) == 1 {
					_, _ = c.Write([]byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n"))
					return
				}
				if req.Method != http.MethodConnect || req.Header.Get(TargetActorHeader) != "space/actor-2" {
					_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n"))
					return
				}
				up, err := net.DialTimeout("tcp", innerAddr, 2*time.Second)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				done := make(chan struct{}, 2)
				go func() {
					_, _ = br.WriteTo(up)
					done <- struct{}{}
				}()
				go func() {
					buf := make([]byte, 4096)
					for {
						n, rerr := up.Read(buf)
						if n > 0 {
							_, _ = c.Write(buf[:n])
						}
						if rerr != nil {
							break
						}
					}
					done <- struct{}{}
				}()
				<-done
			}(clientConn)
		}
	}()

	c := NewRouterClientWithOptions(RouterOptions{
		Endpoint:        "http://unused",
		ConnectEndpoint: ln.Addr().String(),
	})
	sleeps := recordSleeps(c)

	conn, _, err := c.DialWebSocket(testCtx(t), "space", "actor-2", 8080, "/ws/test", nil)
	if err != nil {
		t.Fatalf("DialWebSocket(8080) error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	if connectAttempts.Load() != 2 || len(*sleeps) != 1 {
		t.Errorf("connectAttempts=%d sleeps=%v, want 2 attempts and 1 retry sleep", connectAttempts.Load(), *sleeps)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if string(msg) != "via-connect:/ws/test" {
		t.Errorf("msg = %q, want via-connect:/ws/test", msg)
	}
}

func TestRouterWebSocketBaseURL(t *testing.T) {
	tests := []struct {
		endpoint string
		tls      bool
		want     string
		wantErr  bool
	}{
		{"https://atenet-router.ate-system.svc", true, "wss://atenet-router.ate-system.svc", false},
		{"https://atenet-router.ate-system.svc/", true, "wss://atenet-router.ate-system.svc", false},
		{"http://127.0.0.1:8080", false, "ws://127.0.0.1:8080", false},
		{"http://atenet-router.ate-system.svc", true, "", true},
		{"ftp://example.com", false, "", true},
		{"", false, "", true},
	}
	for _, tc := range tests {
		got, err := routerWebSocketBaseURL(tc.endpoint, tc.tls)
		if (err != nil) != tc.wantErr {
			t.Errorf("routerWebSocketBaseURL(%q, %v) err=%v, wantErr=%v", tc.endpoint, tc.tls, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("routerWebSocketBaseURL(%q, %v) = %q, want %q", tc.endpoint, tc.tls, got, tc.want)
		}
	}
}

// Keep unused-import guard clean for tls/context.
var (
	_ = tls.VersionTLS13
	_ = context.Background
)
