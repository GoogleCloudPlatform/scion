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

package workspacemigrate

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

func TestPinnedConnectProxy_RejectsInvalidAndBlockedConfig(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name    string
		cfg     PinnedConnectProxyConfig
		wantErr error
	}{
		{
			name: "missing host",
			cfg: PinnedConnectProxyConfig{
				ExpectedPort: "443",
				PinnedIP:     netip.MustParseAddr("93.184.216.34"),
			},
		},
		{
			name: "missing port",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				PinnedIP:     netip.MustParseAddr("93.184.216.34"),
			},
		},
		{
			name: "invalid IP",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				ExpectedPort: "443",
			},
		},
		{
			name: "zoned IP",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				ExpectedPort: "443",
				PinnedIP:     netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946%eth0"),
			},
		},
		{
			name: "loopback IP blocked",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				ExpectedPort: "443",
				PinnedIP:     netip.MustParseAddr("127.0.0.1"),
			},
			wantErr: ssrfclient.ErrBlockedAddress,
		},
		{
			name: "metadata link-local IP blocked",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				ExpectedPort: "443",
				PinnedIP:     netip.MustParseAddr("169.254.169.254"),
			},
			wantErr: ssrfclient.ErrBlockedAddress,
		},
		{
			name: "private IP blocked",
			cfg: PinnedConnectProxyConfig{
				ExpectedHost: "example.com",
				ExpectedPort: "443",
				PinnedIP:     netip.MustParseAddr("10.0.0.1"),
			},
			wantErr: ssrfclient.ErrBlockedAddress,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := StartPinnedConnectProxy(ctx, tc.cfg)
			if err == nil {
				_ = p.Close()
				t.Fatalf("StartPinnedConnectProxy(%s) succeeded, want error", tc.name)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestPinnedConnectProxy_TargetLockPinnedDialAndCleanup(t *testing.T) {
	// Echo TCP backend simulating the remote origin.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	defer func() { _ = backendLn.Close() }()
	go func() {
		for {
			c, err := backendLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	var mu sync.Mutex
	var dialed []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proxy, err := StartPinnedConnectProxy(ctx, PinnedConnectProxyConfig{
		ExpectedHost: "repo.example.com",
		ExpectedPort: "443",
		PinnedIP:     netip.MustParseAddr("93.184.216.34"),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, backendLn.Addr().String())
		},
	})
	if err != nil {
		t.Fatalf("StartPinnedConnectProxy: %v", err)
	}
	proxyAddr := proxy.Addr()

	// 1. Non-CONNECT request -> 405 Method Not Allowed, zero dials.
	t.Run("non-CONNECT returns 405", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "GET http://repo.example.com:443/ HTTP/1.1\r\nHost: repo.example.com:443\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != http.MethodConnect {
			t.Fatalf("Allow header = %q, want %q", got, http.MethodConnect)
		}
	})

	// 2. CONNECT to wrong host or wrong port -> 403 Forbidden, zero dials.
	for _, badTarget := range []string{"evil.example.com:443", "repo.example.com:8443", "127.0.0.1:443", "169.254.169.254:80"} {
		t.Run("CONNECT wrong target "+badTarget, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "CONNECT "+badTarget+" HTTP/1.1\r\nHost: "+badTarget+"\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("CONNECT %s status = %d, want 403", badTarget, resp.StatusCode)
			}
		})
	}

	// 2b. CONNECT where request-target authority and Host header disagree -> 400 Bad Request, zero dials.
	for _, tc := range []struct {
		name   string
		target string
		host   string
	}{
		{name: "expected-target-evil-host", target: "repo.example.com:443", host: "evil.example.com:443"},
		{name: "evil-target-expected-host", target: "evil.example.com:443", host: "repo.example.com:443"},
		{name: "port-mismatch", target: "repo.example.com:443", host: "repo.example.com:8443"},
	} {
		t.Run("CONNECT authority mismatch "+tc.name, func(t *testing.T) {
			c, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "CONNECT "+tc.target+" HTTP/1.1\r\nHost: "+tc.host+"\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("CONNECT %s (Host: %s) status = %d, want 400", tc.target, tc.host, resp.StatusCode)
			}
		})
	}

	mu.Lock()
	if len(dialed) != 0 {
		t.Fatalf("rejected requests triggered dials: %v", dialed)
	}
	mu.Unlock()

	// 3. CONNECT to exact target (case-insensitive host) -> 200, dials ONLY pinned IP, splices payload.
	t.Run("CONNECT expected target dials pinned IP and splices", func(t *testing.T) {
		c, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "CONNECT Repo.Example.COM:443 HTTP/1.1\r\nHost: Repo.Example.COM:443\r\n\r\n")
		br := bufio.NewReader(c)
		statusLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read status: %v", err)
		}
		if !strings.HasPrefix(statusLine, "HTTP/1.1 200 ") {
			t.Fatalf("statusLine = %q, want HTTP/1.1 200", statusLine)
		}
		// Drain blank line ending CONNECT response headers.
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read header line: %v", err)
			}
			if line == "\r\n" {
				break
			}
		}

		const payload = "hello-pinned-tunnel"
		if _, err := io.WriteString(c, payload); err != nil {
			t.Fatalf("write payload: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(br, got); err != nil {
			t.Fatalf("read echoed payload: %v", err)
		}
		if string(got) != payload {
			t.Fatalf("echoed = %q, want %q", string(got), payload)
		}
	})

	mu.Lock()
	gotDialed := append([]string(nil), dialed...)
	mu.Unlock()
	if len(gotDialed) != 1 || gotDialed[0] != "93.184.216.34:443" {
		t.Fatalf("dialed = %v, want [93.184.216.34:443]", gotDialed)
	}

	// 4. Context cancellation / Close shuts down the listener cleanly.
	cancel()
	if err := proxy.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c, err := net.DialTimeout("tcp", proxyAddr, 500*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("expected closed proxy listener at %s to refuse connections", proxyAddr)
	}
}
