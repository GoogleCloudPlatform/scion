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

// Package remotefetch fetches remote images for the artifact service at
// publish time. Every request it makes is constrained so that a URL taken
// from a published document cannot reach anything but a public HTTPS image
// server:
//
//   - https only, on port 443, with no userinfo, checked on the first request
//     and on every redirect hop (at most MaxRedirects);
//   - the host name is resolved once per hop and the fetch fails if ANY
//     resolved address is denied (loopback, private, link-local including
//     the cloud metadata address, multicast, unspecified and other special
//     ranges, in IPv4, IPv6 and IPv4-mapped forms);
//   - the connection goes to the first vetted address only (no other
//     address is tried and the name is not resolved again), and TLS is
//     verified against the hop's own host name;
//   - no proxy, cookies, credentials or authorization headers (except the
//     caller-supplied Authorization of FetchBytesAuthorized, see below);
//   - connect, per-fetch and caller-supplied (total) deadlines;
//   - the body is capped while streaming and must sniff as PNG, JPEG, GIF or
//     WebP; SVG and everything else are refused. The returned content type
//     is the sniffed one, never the server's.
//
// FetchBytes applies the same request rules but returns the capped body
// without sniffing its type, for callers that fetch non-image content. A
// Config.AllowedHosts list, when set, further limits every hop (including
// redirects) to the named hosts. FetchBytesAuthorized is FetchBytes plus one
// caller-supplied Authorization header, sent only to the first request's
// host: a redirect to any other host is followed without it.
//
// Errors carry a Reason for server-side logs. Callers must not show the
// reason to the publisher or to readers: a refused address and a missing
// image must look the same from outside.
package remotefetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
)

// Defaults for a zero Config field.
const (
	DefaultMaxBytes       int64 = 5 << 20
	DefaultTimeout              = 10 * time.Second
	DefaultConnectTimeout       = 5 * time.Second
	DefaultMaxRedirects         = 3

	// systemIdleConnTimeout caps how long an idle NetworkSystem keep-alive
	// connection stays open when a caller does not invoke CloseIdleConnections.
	// 15 s covers multi-file fetches within one operation while limiting FD and
	// goroutine linger for per-operation Fetchers.
	systemIdleConnTimeout = 15 * time.Second
)

// Reason classifies why a fetch failed. It is for server-side logs only.
type Reason string

// Failure reasons.
const (
	ReasonBadURL         Reason = "bad_url"
	ReasonScheme         Reason = "scheme_not_https"
	ReasonUserinfo       Reason = "userinfo"
	ReasonPort           Reason = "port_not_443"
	ReasonHost           Reason = "bad_host"
	ReasonResolve        Reason = "resolve_failed"
	ReasonDeniedAddress  Reason = "denied_address"
	ReasonConnect        Reason = "connect_failed"
	ReasonTimeout        Reason = "timeout"
	ReasonRedirects      Reason = "too_many_redirects"
	ReasonStatus         Reason = "bad_status"
	ReasonTooLarge       Reason = "too_large"
	ReasonType           Reason = "type_not_allowed"
	ReasonHostNotAllowed Reason = "host_not_allowed"
	ReasonAuthorization  Reason = "authorization_not_allowed"
)

// NetworkMode selects how a Fetcher connects to remote hosts.
type NetworkMode int

const (
	// NetworkVetted is the default mode: DNS is resolved and vetted against
	// the private/special-range IP denylist, the connection is pinned to the
	// first vetted address on port 443, and no HTTP proxy is used.
	NetworkVetted NetworkMode = iota
	// NetworkSystem uses a clone of http.DefaultTransport (honouring
	// HTTPS_PROXY and without the IP denylist). HTTPS-only, no userinfo,
	// AllowedHosts on every hop, redirect cap and hop-0-only Authorization
	// are still enforced.
	NetworkSystem
)

// Error is a failed fetch.
type Error struct {
	Reason Reason
	// Detail is free text for logs; it may name hosts and addresses, except
	// for a URL urlredact.HostAndPath rejects (see hiddenDetail).
	Detail string
	// Status is the HTTP status code when Reason is ReasonStatus.
	Status int
	// Header holds allowlisted response headers when Reason is ReasonStatus.
	Header http.Header
	// Body holds a bounded prefix (up to 4 KiB) of the response body when
	// Reason is ReasonStatus from Open. It is never logged or included in
	// Error().
	Body []byte
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return "remote fetch failed: " + string(e.Reason)
	}
	return "remote fetch failed: " + string(e.Reason) + ": " + e.Detail
}

func fail(r Reason, format string, args ...any) *Error {
	return &Error{Reason: r, Detail: fmt.Sprintf(format, args...)}
}

// Result is a fetched body.
type Result struct {
	Body []byte
	// ContentType is the sniffed media type for Fetch: image/png,
	// image/jpeg, image/gif or image/webp. It is empty for FetchBytes.
	ContentType string
	// SHA256 is the lowercase hex digest of Body.
	SHA256 string
}

// Resolver resolves host names. *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Request describes one streaming request to Fetcher.Open.
type Request struct {
	URL string
	// Authorization, when non-empty, is sent as the Authorization header on
	// hop 0 (and any redirect back to hop 0's host) only. Requires
	// Config.AllowedHosts to be non-empty.
	Authorization string
	// Header carries optional request headers. Only allowlisted headers
	// (Accept, If-None-Match) are forwarded.
	Header http.Header
	// MaxBytes optionally overrides Config.MaxBytes for this request when > 0.
	MaxBytes int64
}

// Response is an open streaming 2xx response from Fetcher.Open. The caller
// must close Body.
type Response struct {
	Status int
	// Header holds allowlisted response headers.
	Header http.Header
	Body   io.ReadCloser
}

// Config tunes a Fetcher. Zero fields take the defaults above.
type Config struct {
	MaxBytes       int64
	Timeout        time.Duration
	ConnectTimeout time.Duration
	MaxRedirects   int
	// DisableRedirects refuses every HTTP redirect (0 hops allowed),
	// overriding MaxRedirects.
	DisableRedirects bool
	// Network selects the network mode (default NetworkVetted).
	Network NetworkMode
	Logger  *slog.Logger
	// AllowedHosts, when non-empty, is the complete set of host names the
	// fetcher may contact, checked on the first request and on every
	// redirect hop. Names are compared case-insensitively and exactly (no
	// subdomain matching). Empty means any host that passes the other rules.
	AllowedHosts []string
}

// Fetcher fetches remote images. It is safe for concurrent use.
type Fetcher struct {
	cfg      Config
	resolver Resolver

	// Lazily initialized shared transport for NetworkSystem mode so sequential
	// and parallel calls reuse TCP/TLS connections. NetworkVetted never uses
	// this field and keeps a per-hop IP-pinned transport with DisableKeepAlives.
	systemTransportOnce sync.Once
	systemTransport     atomic.Pointer[http.Transport]

	// Test seams, unexported so production code cannot relax them. In
	// production denied is isDenied, port is "443" and rootCAs is nil (the
	// system roots).
	denied  func(netip.Addr) bool
	port    string
	rootCAs *x509.CertPool
}

// New returns a Fetcher with the system resolver.
func New(cfg Config) *Fetcher {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	if cfg.MaxRedirects <= 0 {
		cfg.MaxRedirects = DefaultMaxRedirects
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Fetcher{
		cfg:      cfg,
		resolver: &net.Resolver{PreferGo: true},
		denied:   isDenied,
		port:     "443",
	}
}

// NetworkMode returns the Fetcher's configured NetworkMode (NetworkVetted or
// NetworkSystem).
func (f *Fetcher) NetworkMode() NetworkMode { return f.cfg.Network }

// RedirectsDisabled reports whether HTTP redirects are refused on this Fetcher.
func (f *Fetcher) RedirectsDisabled() bool { return f.cfg.DisableRedirects }

// AllowedHosts returns a copy of the Fetcher's configured host allowlist.
func (f *Fetcher) AllowedHosts() []string {
	if len(f.cfg.AllowedHosts) == 0 {
		return nil
	}
	return append([]string(nil), f.cfg.AllowedHosts...)
}

// fetchMode selects how a successful response body is read.
type fetchMode int

const (
	modeImage fetchMode = iota // capped, must sniff as an allowed image
	modeBytes                  // capped, any content
)

// Fetch downloads one image. The per-fetch timeout applies on top of any
// deadline ctx already carries (the caller's total budget).
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*Result, error) {
	return f.run(ctx, rawURL, modeImage, "")
}

// FetchBytes downloads one body of any content type under the same request
// rules as Fetch (https, port, address vetting, redirect checks, AllowedHosts,
// size cap and timeouts). The body is not sniffed.
func (f *Fetcher) FetchBytes(ctx context.Context, rawURL string) (*Result, error) {
	return f.run(ctx, rawURL, modeBytes, "")
}

// FetchBytesAuthorized is FetchBytes with authorization sent as the
// Authorization header. The header goes only to the host of rawURL (on the
// first request and on any redirect hop back to that same host); a hop to
// any other host, such as a download host that carries its own short-lived
// access in the redirect URL, is sent without it. The value is never logged.
// An empty authorization makes it identical to FetchBytes. A non-empty one
// is refused (ReasonAuthorization, before any request) unless the Fetcher
// has AllowedHosts.
func (f *Fetcher) FetchBytesAuthorized(ctx context.Context, rawURL, authorization string) (*Result, error) {
	if authorization != "" && len(f.cfg.AllowedHosts) == 0 {
		return nil, fail(ReasonAuthorization, "authorization requires AllowedHosts")
	}
	return f.run(ctx, rawURL, modeBytes, authorization)
}

// Open opens a streaming 2xx response for req under the Fetcher's URL, network,
// redirect, AllowedHosts, Authorization and timeout rules. The returned Body
// enforces MaxBytes mid-stream (returning a *Error with ReasonTooLarge once
// exceeded) and cancels the per-request timeout when closed.
//
// Non-2xx responses are closed and returned as a *Error with ReasonStatus,
// Status, allowlisted Header, and up to 4 KiB of Body.
func (f *Fetcher) Open(ctx context.Context, req Request) (*Response, error) {
	if req.Authorization != "" && len(f.cfg.AllowedHosts) == 0 {
		return nil, fail(ReasonAuthorization, "authorization requires AllowedHosts")
	}
	maxBytes := f.cfg.MaxBytes
	if req.MaxBytes > 0 {
		maxBytes = req.MaxBytes
	}
	reqCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout)
	resp, current, err := f.doFollow(reqCtx, req.URL, modeBytes, req.Authorization, req.Header)
	if err != nil {
		fe := f.normalizeError(reqCtx, err, req.URL, modeBytes)
		cancel()
		return nil, fe
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		fe := &Error{
			Reason: ReasonStatus,
			Detail: fmt.Sprintf("status %d", resp.StatusCode),
			Status: resp.StatusCode,
			Header: filterResponseHeaders(resp.Header),
			Body:   snippet,
		}
		fe = f.normalizeError(reqCtx, hideDetail(fe, current), req.URL, modeBytes)
		cancel()
		return nil, fe
	}
	if resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		fe := fail(ReasonTooLarge, "content-length %d over %d", resp.ContentLength, maxBytes)
		fe = f.normalizeError(reqCtx, hideDetail(fe, current), req.URL, modeBytes)
		cancel()
		return nil, fe
	}
	return &Response{
		Status: resp.StatusCode,
		Header: filterResponseHeaders(resp.Header),
		Body: &limitedStreamBody{
			rc:       resp.Body,
			cancel:   cancel,
			ctx:      reqCtx,
			maxBytes: maxBytes,
		},
	}, nil
}

// limitedStreamBody enforces a mid-stream byte cap and cancels the request
// timeout context on Close.
type limitedStreamBody struct {
	rc       io.ReadCloser
	cancel   context.CancelFunc
	ctx      context.Context
	maxBytes int64
	read     int64
}

func (b *limitedStreamBody) Read(p []byte) (int, error) {
	if b.read > b.maxBytes {
		return 0, fail(ReasonTooLarge, "body over %d bytes", b.maxBytes)
	}
	rem := b.maxBytes - b.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.maxBytes {
		return n, fail(ReasonTooLarge, "body over %d bytes", b.maxBytes)
	}
	if err != nil && err != io.EOF {
		if expired(b.ctx) {
			return n, fail(ReasonTimeout, "read body: %v", innerError(err))
		}
		return n, fail(ReasonConnect, "read body: %v", innerError(err))
	}
	return n, err
}

func (b *limitedStreamBody) Close() error {
	err := b.rc.Close()
	b.cancel()
	return err
}

var allowlistedResponseHeaders = []string{
	"ETag",
	"Retry-After",
	"X-RateLimit-Limit",
	"X-RateLimit-Remaining",
	"X-RateLimit-Reset",
	"X-RateLimit-Used",
	"X-RateLimit-Resource",
	"RateLimit-Limit",
	"RateLimit-Remaining",
	"RateLimit-Reset",
	"Link",
	"X-Next-Page",
	"X-GitHub-SSO",
	"Content-Type",
	"Content-Length",
}

func filterResponseHeaders(src http.Header) http.Header {
	if len(src) == 0 {
		return nil
	}
	out := make(http.Header)
	for _, k := range allowlistedResponseHeaders {
		if vals := src.Values(k); len(vals) > 0 {
			cp := make([]string, len(vals))
			copy(cp, vals)
			out[http.CanonicalHeaderKey(k)] = cp
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (f *Fetcher) normalizeError(ctx context.Context, err error, rawURL string, mode fetchMode) *Error {
	var fe *Error
	if !errors.As(err, &fe) {
		fe = fail(ReasonConnect, "%v", innerError(err))
	}
	if expired(ctx) && fe.Reason != ReasonDeniedAddress {
		fe = fail(ReasonTimeout, "%s", fe.Detail)
	}
	msg := "artifacts: remote image not fetched"
	if mode == modeBytes {
		msg = "remotefetch: remote content not fetched"
	}
	f.cfg.Logger.WarnContext(ctx, msg,
		"reason", string(fe.Reason), "detail", fe.Detail, "url", redactURL(rawURL))
	return fe
}

func (f *Fetcher) run(ctx context.Context, rawURL string, mode fetchMode, authorization string) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Timeout)
	defer cancel()
	res, err := f.fetch(ctx, rawURL, mode, authorization)
	if err != nil {
		return nil, f.normalizeError(ctx, err, rawURL, mode)
	}
	return res, nil
}

// expired reports whether ctx is done or its deadline has passed. The
// deadline check covers a failure that races the timer that cancels ctx,
// which runs on another goroutine.
func expired(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	d, ok := ctx.Deadline()
	return ok && !time.Now().Before(d)
}

// fetch follows redirects under the per-hop rules. authorization, when set, is
// sent on each hop whose host is the first request's host, and on no other.
func (f *Fetcher) fetch(ctx context.Context, rawURL string, mode fetchMode, authorization string) (*Result, error) {
	resp, current, err := f.doFollow(ctx, rawURL, mode, authorization, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var res *Result
	if mode == modeBytes {
		res, err = f.readBytes(resp)
	} else {
		res, err = f.readImage(resp)
	}
	if err != nil {
		return nil, hideDetail(err, current)
	}
	return res, nil
}

// doFollow executes the per-hop request and redirect loop, returning the final
// non-redirect *http.Response and its URL string.
func (f *Fetcher) doFollow(ctx context.Context, rawURL string, mode fetchMode, authorization string, reqHeader http.Header) (*http.Response, string, error) {
	current := rawURL
	authOrigin := ""
	for hop := 0; ; hop++ {
		u, err := f.checkURL(current)
		if err != nil {
			return nil, current, hideDetail(err, current)
		}
		origin := f.canonicalOrigin(u)
		if hop == 0 {
			authOrigin = origin
		}
		hopAuth := ""
		if origin == authOrigin {
			hopAuth = authorization
		}
		var resp *http.Response
		if f.cfg.Network == NetworkSystem {
			resp, err = f.getSystem(ctx, u, mode, hopAuth, reqHeader)
		} else {
			shownHost := u.Hostname()
			if _, ok := urlredact.HostAndPath(current); !ok {
				shownHost = hiddenHost
			}
			addr, vetErr := f.vet(ctx, u.Hostname(), shownHost)
			if vetErr != nil {
				return nil, current, hideDetail(vetErr, current)
			}
			resp, err = f.get(ctx, u, addr, mode, hopAuth, reqHeader)
		}
		if err != nil {
			return nil, current, hideDetail(err, current)
		}
		if isRedirect(resp.StatusCode) {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if f.cfg.DisableRedirects {
				return nil, current, fail(ReasonRedirects, "redirects are not allowed")
			}
			if hop >= f.cfg.MaxRedirects {
				return nil, current, fail(ReasonRedirects, "more than %d redirects", f.cfg.MaxRedirects)
			}
			next, err := u.Parse(loc)
			if err != nil || loc == "" {
				return nil, current, fail(ReasonBadURL, "unusable redirect location")
			}
			current = next.String()
			continue
		}
		return resp, current, nil
	}
}

// hiddenHost stands for the host of a URL that urlredact.HostAndPath
// rejects, in logs.
const hiddenHost = "(host not shown)"

// hiddenDetail is the Detail of a failure on a URL that
// urlredact.HostAndPath rejects (it holds an '@' the shared user info rule
// cannot place). The host and port of such a URL may be part of a
// credential (a token read as a host, a password read as a port), and so
// may any error that quotes them, so none of it is kept.
const hiddenDetail = "(detail not shown for this URL)"

// hideDetail returns err with its Detail replaced by hiddenDetail when
// urlredact.HostAndPath rejects rawURL, keeping its Reason; any other error
// is returned as it is.
func hideDetail(err error, rawURL string) error {
	if _, ok := urlredact.HostAndPath(rawURL); ok {
		return err
	}
	var fe *Error
	if errors.As(err, &fe) {
		return &Error{Reason: fe.Reason, Detail: hiddenDetail, Status: fe.Status, Header: fe.Header, Body: fe.Body}
	}
	return &Error{Reason: ReasonConnect, Detail: hiddenDetail}
}

// checkURL enforces the per-hop URL rules: https, port 443, no userinfo, a
// host that is either a canonical IP literal or a DNS name.
func (f *Fetcher) checkURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" {
		return nil, fail(ReasonBadURL, "not an absolute URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fail(ReasonScheme, "scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fail(ReasonUserinfo, "userinfo in URL")
	}
	if f.cfg.Network == NetworkVetted {
		if p := u.Port(); p != "" && p != f.port {
			return nil, fail(ReasonPort, "port %q", p)
		}
	}
	host := u.Hostname()
	if host == "" {
		return nil, fail(ReasonHost, "empty host")
	}
	if len(f.cfg.AllowedHosts) > 0 && !f.hostAllowed(host) {
		return nil, fail(ReasonHostNotAllowed, "host %q is not allowed", host)
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Zone() != "" {
			return nil, fail(ReasonHost, "zone in IP literal")
		}
		return u, nil
	}
	if !plausibleDNSName(host) {
		return nil, fail(ReasonHost, "host %q is neither an IP literal nor a DNS name", host)
	}
	return u, nil
}

// canonicalOrigin returns the normalized host:port for u so that hop-0
// Authorization is never sent across a host or port change in either
// NetworkVetted or NetworkSystem mode. An omitted port defaults to f.port in
// NetworkVetted mode ("443" in production) and "443" in NetworkSystem mode.
func (f *Fetcher) canonicalOrigin(u *url.URL) string {
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	port := u.Port()
	if port == "" {
		if f.cfg.Network == NetworkVetted && f.port != "" {
			port = f.port
		} else {
			port = "443"
		}
	}
	return net.JoinHostPort(host, port)
}

// hostAllowed reports whether host is in Config.AllowedHosts.
func (f *Fetcher) hostAllowed(host string) bool {
	host = strings.TrimSuffix(host, ".")
	for _, h := range f.cfg.AllowedHosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// plausibleDNSName rejects host strings that some resolvers would read as a
// numeric address (decimal, octal or hex forms such as 2130706433, 0x7f.1
// or 127.1) and other non-hostnames. A real top-level label always has a
// letter and is never hex-prefixed.
func plausibleDNSName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "%[]") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 {
			return false
		}
		for _, r := range l {
			if !isHostnameRune(r) {
				return false
			}
		}
	}
	tld := strings.ToLower(labels[len(labels)-1])
	if strings.HasPrefix(tld, "0x") {
		return false
	}
	return strings.IndexFunc(tld, func(r rune) bool { return r >= 'a' && r <= 'z' }) >= 0
}

func isHostnameRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
}

// vet resolves host once and returns the address to connect to. It fails if
// any resolved address is denied; it never picks an allowed address out of
// a mixed answer. Denials are logged here, before any connection, with the
// host shown as shownHost.
func (f *Fetcher) vet(ctx context.Context, host, shownHost string) (netip.Addr, error) {
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		addrs, err = f.resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return netip.Addr{}, fail(ReasonResolve, "resolve %s: %v", host, err)
		}
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fail(ReasonResolve, "no addresses for %s", host)
	}
	for _, a := range addrs {
		if f.denied(a) {
			f.cfg.Logger.WarnContext(ctx, "artifacts: remote image address denied before connecting",
				"host", shownHost, "address", a.String())
			return netip.Addr{}, fail(ReasonDeniedAddress, "%s resolves to denied address %s", host, a)
		}
	}
	return addrs[0].Unmap(), nil
}

// DialTCP opens a TCP connection to host:port using the Fetcher's network mode.
// In NetworkVetted mode it validates the host, resolves DNS once, rejects any
// denied address (loopback, private, link-local, metadata) with
// ReasonDeniedAddress, and dials the vetted IP directly so DNS rebinding cannot
// bypass the denylist. In NetworkSystem mode it dials host:port directly.
func (f *Fetcher) DialTCP(ctx context.Context, host string, port int) (net.Conn, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fail(ReasonBadURL, "host is required")
	}
	if port < 1 || port > 65535 {
		return nil, fail(ReasonBadURL, "invalid port %d", port)
	}
	dialer := &net.Dialer{Timeout: f.cfg.ConnectTimeout}
	portStr := strconv.Itoa(port)
	if f.cfg.Network == NetworkSystem {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, portStr))
		if err != nil {
			if expired(ctx) || errors.Is(err, context.DeadlineExceeded) {
				return nil, fail(ReasonTimeout, "dial %s: %v", host, err)
			}
			return nil, fail(ReasonConnect, "dial %s: %v", host, err)
		}
		return conn, nil
	}
	// NetworkVetted: accept either a literal IP (checked by vet) or a plausible DNS name.
	if _, err := netip.ParseAddr(host); err != nil && !plausibleDNSName(host) {
		return nil, fail(ReasonHost, "invalid host %q", host)
	}
	addr, err := f.vet(ctx, host, host)
	if err != nil {
		return nil, err
	}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(addr.String(), portStr))
	if err != nil {
		if expired(ctx) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fail(ReasonTimeout, "dial %s: %v", host, err)
		}
		return nil, fail(ReasonConnect, "dial %s: %v", host, err)
	}
	return conn, nil
}

// get sends one request to addr, the vetted address of u's host. The
// transport dials that address only and verifies TLS against u's host.
// authorization, when non-empty, is sent as the Authorization header.
func (f *Fetcher) get(ctx context.Context, u *url.URL, addr netip.Addr, mode fetchMode, authorization string, reqHeader http.Header) (*http.Response, error) {
	target := net.JoinHostPort(addr.String(), f.port)
	dialer := &net.Dialer{Timeout: f.cfg.ConnectTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// The requested address is ignored: the connection always
			// goes to the address vetted for this hop.
			return dialer.DialContext(ctx, "tcp", target)
		},
		TLSClientConfig: &tls.Config{
			ServerName: u.Hostname(),
			RootCAs:    f.rootCAs,
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout:    f.cfg.ConnectTimeout,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		ForceAttemptHTTP2:      false,
	}
	return f.sendRequest(ctx, transport, u, target, mode, authorization, reqHeader)
}

// getSystemTransport lazily initializes and returns the shared *http.Transport
// used by NetworkSystem requests. Reusing one transport per Fetcher keeps
// TCP/TLS connections alive across sequential and parallel fetches while
// preserving HTTPS_PROXY, TLS >= 1.2, DisableCompression, and header limits.
func (f *Fetcher) getSystemTransport() *http.Transport {
	f.systemTransportOnce.Do(func() {
		var transport *http.Transport
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			transport = dt.Clone()
		} else {
			transport = &http.Transport{
				Proxy: http.ProxyFromEnvironment,
			}
		}
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
			if transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
				transport.TLSClientConfig.MinVersion = tls.VersionTLS12
			}
		}
		if f.rootCAs != nil {
			transport.TLSClientConfig.RootCAs = f.rootCAs
		}
		transport.TLSHandshakeTimeout = f.cfg.ConnectTimeout
		transport.DisableKeepAlives = false
		transport.DisableCompression = true
		transport.MaxResponseHeaderBytes = 64 << 10
		if transport.MaxIdleConns == 0 || transport.MaxIdleConns > 32 {
			transport.MaxIdleConns = 32
		}
		if transport.MaxIdleConnsPerHost < 8 {
			transport.MaxIdleConnsPerHost = 8
		}
		if transport.IdleConnTimeout == 0 || transport.IdleConnTimeout > systemIdleConnTimeout {
			transport.IdleConnTimeout = systemIdleConnTimeout
		}
		f.systemTransport.Store(transport)
	})
	return f.systemTransport.Load()
}

// CloseIdleConnections closes any idle keep-alive connections held by this
// Fetcher's NetworkSystem transport. It is safe for concurrent use, does not
// interrupt active requests, and is a no-op in NetworkVetted mode or before
// any NetworkSystem request has been made.
func (f *Fetcher) CloseIdleConnections() {
	if t := f.systemTransport.Load(); t != nil {
		t.CloseIdleConnections()
	}
}

// getSystem sends one request using the Fetcher's shared clone of
// http.DefaultTransport (honouring HTTPS_PROXY and without the IP denylist).
func (f *Fetcher) getSystem(ctx context.Context, u *url.URL, mode fetchMode, authorization string, reqHeader http.Header) (*http.Response, error) {
	return f.sendRequest(ctx, f.getSystemTransport(), u, u.Host, mode, authorization, reqHeader)
}

func (f *Fetcher) sendRequest(ctx context.Context, transport *http.Transport, u *url.URL, target string, mode fetchMode, authorization string, reqHeader http.Header) (*http.Response, error) {
	client := &http.Client{
		Transport: transport,
		Jar:       nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fail(ReasonBadURL, "build request for %s: %v", redactURL(u.String()), innerError(err))
	}
	req.Header.Set("User-Agent", "scion-artifacts/1")
	if mode == modeBytes {
		req.Header.Set("Accept", "*/*")
	} else {
		req.Header.Set("Accept", "image/png, image/jpeg, image/gif, image/webp")
	}
	if reqHeader != nil {
		if accept := reqHeader.Get("Accept"); accept != "" {
			req.Header.Set("Accept", accept)
		}
		if inm := reqHeader.Get("If-None-Match"); inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fail(ReasonConnect, "%s via %s: %v", redactURL(u.String()), target, innerError(err))
	}
	return resp, nil
}

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// readImage reads a 200 response under the size cap and sniffs its type.
func (f *Fetcher) readImage(resp *http.Response) (*Result, error) {
	res, err := f.readBytes(resp)
	if err != nil {
		return nil, err
	}
	ctype := SniffImage(res.Body)
	if ctype == "" {
		return nil, fail(ReasonType, "body is not an allowed image type")
	}
	res.ContentType = ctype
	return res, nil
}

// readBytes reads a 200 response under the size cap.
func (f *Fetcher) readBytes(resp *http.Response) (*Result, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{
			Reason: ReasonStatus,
			Detail: fmt.Sprintf("status %d", resp.StatusCode),
			Status: resp.StatusCode,
			Header: filterResponseHeaders(resp.Header),
		}
	}
	if resp.ContentLength > f.cfg.MaxBytes {
		return nil, fail(ReasonTooLarge, "content-length %d over %d", resp.ContentLength, f.cfg.MaxBytes)
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(resp.Body, f.cfg.MaxBytes+1))
	if err != nil {
		return nil, fail(ReasonConnect, "read body: %v", innerError(err))
	}
	if n > f.cfg.MaxBytes {
		return nil, fail(ReasonTooLarge, "body over %d bytes", f.cfg.MaxBytes)
	}
	sum := sha256.Sum256(buf.Bytes())
	return &Result{Body: buf.Bytes(), SHA256: hex.EncodeToString(sum[:])}, nil
}

// SniffImage returns the media type of an allowed raster image from its
// leading bytes, or "" for anything else (SVG included).
func SniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// redactURL drops the user info, query and fragment, which may carry
// tokens, from a URL before it is logged. A URL that does not parse, or
// holds an '@' the shared user info rule cannot place
// (urlredact.HostAndPath), is shown as "(unparseable)".
func redactURL(raw string) string {
	u, ok := urlredact.HostAndPath(raw)
	if !ok {
		return "(unparseable)"
	}
	return u.String()
}

// innerError strips every *url.Error from err, whose message repeats the
// full request URL (query string included), and returns the error it wraps.
// Error details pair it with redactURL instead.
func innerError(err error) error {
	var ue *url.Error
	for errors.As(err, &ue) {
		err = ue.Err
	}
	return err
}
