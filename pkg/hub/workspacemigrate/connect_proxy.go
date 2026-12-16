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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

const (
	connectProxyHeaderTimeout = 10 * time.Second
	connectProxyMaxHeaderRead = 16 * 1024
	connectProxyDialTimeout   = 15 * time.Second
)

// PinnedConnectProxyConfig configures an ephemeral target-locked loopback
// HTTP CONNECT proxy for hosted HTTPS git probes.
type PinnedConnectProxyConfig struct {
	// ExpectedHost is the exact remote hostname allowed in CONNECT requests.
	ExpectedHost string
	// ExpectedPort is the exact remote port allowed in CONNECT requests (e.g. "443").
	ExpectedPort string
	// PinnedIP is the already-vetted IP address to dial. It must be valid,
	// zone-free, and not blocked by ssrfclient.IsBlockedPrivateOrLocal.
	PinnedIP netip.Addr
	// DialContext overrides the raw TCP dialer (defaults to net.Dialer).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// PinnedConnectProxy is an ephemeral loopback HTTP CONNECT proxy that accepts
// CONNECT tunnels exclusively for a single expected host:port and dials only
// the pre-vetted IP address, closing the DNS-rebinding TOCTOU window for
// subprocess HTTPS clients such as git/libcurl.
type PinnedConnectProxy struct {
	expectedHost string
	expectedPort string
	pinnedAddr   string
	dialContext  func(ctx context.Context, network, addr string) (net.Conn, error)

	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	conns     map[net.Conn]struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartPinnedConnectProxy validates cfg, starts an ephemeral loopback listener
// on 127.0.0.1:0, and begins serving CONNECT tunnels until ctx is cancelled or
// Close is called.
func StartPinnedConnectProxy(ctx context.Context, cfg PinnedConnectProxyConfig) (*PinnedConnectProxy, error) {
	host := strings.TrimSpace(cfg.ExpectedHost)
	port := strings.TrimSpace(cfg.ExpectedPort)
	if host == "" || port == "" {
		return nil, errors.New("pinned connect proxy: expected host and port are required")
	}
	if !cfg.PinnedIP.IsValid() || cfg.PinnedIP.Zone() != "" {
		return nil, errors.New("pinned connect proxy: pinned IP is invalid")
	}
	pinned := cfg.PinnedIP.Unmap()
	if ssrfclient.IsBlockedPrivateOrLocal(pinned.AsSlice()) {
		return nil, ssrfclient.ErrBlockedAddress
	}

	dialFn := cfg.DialContext
	if dialFn == nil {
		d := &net.Dialer{
			Timeout:   connectProxyDialTimeout,
			KeepAlive: 30 * time.Second,
		}
		dialFn = d.DialContext
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("pinned connect proxy: listen loopback: %w", err)
	}

	proxyCtx, cancel := context.WithCancel(ctx)
	p := &PinnedConnectProxy{
		expectedHost: host,
		expectedPort: port,
		pinnedAddr:   net.JoinHostPort(pinned.String(), port),
		dialContext:  dialFn,
		ln:           ln,
		ctx:          proxyCtx,
		cancel:       cancel,
		conns:        make(map[net.Conn]struct{}),
	}

	p.wg.Add(1)
	go p.serve()

	// Tear down listener and active tunnels immediately if caller context cancels.
	go func() {
		<-proxyCtx.Done()
		p.shutdownConns()
	}()

	return p, nil
}

// ProxyURL returns the http://127.0.0.1:<port> proxy URL for git's http.proxy setting.
func (p *PinnedConnectProxy) ProxyURL() string {
	return "http://" + p.ln.Addr().String()
}

// Addr returns the listener's 127.0.0.1:<port> address.
func (p *PinnedConnectProxy) Addr() string {
	return p.ln.Addr().String()
}

// Close stops accepting new connections, closes any active tunnels, and waits
// for proxy goroutines to exit. It is safe to call multiple times.
func (p *PinnedConnectProxy) Close() error {
	p.shutdownConns()
	p.wg.Wait()
	return nil
}

func (p *PinnedConnectProxy) shutdownConns() {
	p.closeOnce.Do(func() {
		p.cancel()
		_ = p.ln.Close()
		p.mu.Lock()
		p.closed = true
		for c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
	})
}

func (p *PinnedConnectProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *PinnedConnectProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *PinnedConnectProxy) serve() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		if !p.trackConn(conn) {
			_ = conn.Close()
			return
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			defer func() {
				p.untrackConn(c)
				_ = c.Close()
			}()
			p.handleConn(c)
		}(conn)
	}
}

func (p *PinnedConnectProxy) handleConn(clientConn net.Conn) {
	_ = clientConn.SetDeadline(time.Now().Add(connectProxyHeaderTimeout))

	br := bufio.NewReaderSize(io.LimitReader(clientConn, connectProxyMaxHeaderRead), 4096)
	tp := textproto.NewReader(br)
	reqLine, err := tp.ReadLine()
	if err != nil {
		writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
		return
	}
	parts := strings.Split(reqLine, " ")
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "HTTP/1.") {
		writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
		return
	}
	method, reqTarget := parts[0], parts[1]
	hdr, err := tp.ReadMIMEHeader()
	if err != nil {
		writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
		return
	}
	if method != http.MethodConnect {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 405 Method Not Allowed\r\nAllow: CONNECT\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		return
	}

	targetHost, targetPort, err := net.SplitHostPort(reqTarget)
	if err != nil || targetHost == "" || targetPort == "" {
		writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
		return
	}
	// RFC 9110 §9.3.6: when present, Host must match the CONNECT request-target authority.
	hostVals := hdr.Values("Host")
	if len(hostVals) > 1 {
		writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
		return
	}
	if len(hostVals) == 1 {
		headerHost, headerPort, hErr := net.SplitHostPort(strings.TrimSpace(hostVals[0]))
		if hErr != nil || !strings.EqualFold(headerHost, targetHost) || headerPort != targetPort {
			writeProxyStatus(clientConn, http.StatusBadRequest, "Bad Request")
			return
		}
	}
	if !strings.EqualFold(targetHost, p.expectedHost) || targetPort != p.expectedPort {
		writeProxyStatus(clientConn, http.StatusForbidden, "Forbidden")
		return
	}

	upstreamConn, err := p.dialContext(p.ctx, "tcp", p.pinnedAddr)
	if err != nil {
		writeProxyStatus(clientConn, http.StatusBadGateway, "Bad Gateway")
		return
	}
	if !p.trackConn(upstreamConn) {
		_ = upstreamConn.Close()
		return
	}
	defer func() {
		p.untrackConn(upstreamConn)
		_ = upstreamConn.Close()
	}()

	_ = clientConn.SetDeadline(time.Time{})
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	var clientReader io.Reader = clientConn
	if buffered := br.Buffered(); buffered > 0 {
		clientReader = io.MultiReader(io.LimitReader(br, int64(buffered)), clientConn)
	}

	var spliceWG sync.WaitGroup
	spliceWG.Add(2)

	go func() {
		defer spliceWG.Done()
		_, _ = io.Copy(upstreamConn, clientReader)
		closeWrite(upstreamConn)
	}()

	go func() {
		defer spliceWG.Done()
		_, _ = io.Copy(clientConn, upstreamConn)
		closeWrite(clientConn)
	}()

	spliceWG.Wait()
}

func writeProxyStatus(w io.Writer, code int, text string) {
	_, _ = fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", code, text)
}

func closeWrite(c net.Conn) {
	type halfCloser interface {
		CloseWrite() error
	}
	if hc, ok := c.(halfCloser); ok {
		_ = hc.CloseWrite()
		return
	}
	_ = c.Close()
}
