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

package scmfetch

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
)

// Request describes one HTTP GET made through a Doer.
type Request struct {
	URL           string
	Authorization string
	// Header carries optional allowlisted request headers (Accept, If-None-Match).
	Header http.Header
	// MaxBytes optionally bounds the response body stream for this request.
	MaxBytes int64
}

// Response is an open streaming HTTP response from a Doer.
type Response struct {
	Status int
	// Header holds allowlisted response headers (ETag, Retry-After,
	// X-RateLimit-*, X-GitHub-SSO, Content-Type, Content-Length).
	Header http.Header
	Body   io.ReadCloser
}

// Doer is the transport seam for SCM fetchers. Production builds a Doer backed
// by remotefetch.Fetcher via NewDoer; tests inject an httptest-backed Doer
// (such as NewGuardedHTTPDoer) without relaxing remotefetch's unexported seams.
type Doer interface {
	Open(ctx context.Context, r Request) (*Response, error)
}

// RemoteFetchDoer adapts a *remotefetch.Fetcher to Doer.
type RemoteFetchDoer struct {
	Fetcher *remotefetch.Fetcher
}

// Open delegates to Fetcher.Open.
func (d *RemoteFetchDoer) Open(ctx context.Context, r Request) (*Response, error) {
	resp, err := d.Fetcher.Open(ctx, remotefetch.Request{
		URL:           r.URL,
		Authorization: r.Authorization,
		Header:        r.Header,
		MaxBytes:      r.MaxBytes,
	})
	if err != nil {
		return nil, err
	}
	return &Response{
		Status: resp.Status,
		Header: resp.Header,
		Body:   resp.Body,
	}, nil
}

// CloseIdleConnections closes any idle keep-alive connections held by the
// underlying remotefetch.Fetcher. It does not interrupt active requests and
// is a no-op in NetworkVetted mode or before any request has been made.
func (d *RemoteFetchDoer) CloseIdleConnections() {
	if d != nil && d.Fetcher != nil {
		d.Fetcher.CloseIdleConnections()
	}
}

// NewDoer builds a production Doer backed by remotefetch.Fetcher with the
// given allowedHosts, the requested network mode, and a redirect cap of 3.
// remotefetch enforces HTTPS, port 443, no userinfo, AllowedHosts on every
// hop, and hop-0-only Authorization.
func NewDoer(allowedHosts []string, network remotefetch.NetworkMode, maxBytes int64, timeout time.Duration, logger *slog.Logger) Doer {
	f := remotefetch.New(remotefetch.Config{
		MaxBytes:     maxBytes,
		Timeout:      timeout,
		MaxRedirects: 3,
		Network:      network,
		AllowedHosts: allowedHosts,
		Logger:       logger,
	})
	return &RemoteFetchDoer{Fetcher: f}
}

// NewNoRedirectDoer builds a production Doer backed by remotefetch.Fetcher
// that refuses every HTTP redirect (DisableRedirects: true). Use for providers
// whose legitimate endpoints do not redirect (such as Azure DevOps, where a
// 302 redirect indicates a sign-in page rather than content).
func NewNoRedirectDoer(allowedHosts []string, network remotefetch.NetworkMode, maxBytes int64, timeout time.Duration, logger *slog.Logger) Doer {
	f := remotefetch.New(remotefetch.Config{
		MaxBytes:         maxBytes,
		Timeout:          timeout,
		DisableRedirects: true,
		Network:          network,
		AllowedHosts:     allowedHosts,
		Logger:           logger,
	})
	return &RemoteFetchDoer{Fetcher: f}
}

// GuardedHTTPDoer is a reusable Doer over an http.RoundTripper that enforces
// the shared SCM transport invariants:
//   - Authorization is refused if AllowedHosts is empty;
//   - every hop's host must match AllowedHosts (exact case-insensitive or
//     single-label wildcard "*.suffix");
//   - Authorization is sent ONLY on hop 0 and NEVER on any redirect (hop > 0);
//   - redirects are capped at MaxRedirects (default 3), or refused outright
//     when DisableRedirects is true;
//   - optional HTTPS-only enforcement when RequireHTTPS is true.
//
// Production fetchers should use NewDoer or NewNoRedirectDoer (which
// additionally perform DNS vetting and IP denylisting via remotefetch).
// GuardedHTTPDoer provides the same hop-0/redirect/allowlist contract for
// provider tests and custom transports.
type GuardedHTTPDoer struct {
	Transport        http.RoundTripper
	AllowedHosts     []string
	MaxRedirects     int
	DisableRedirects bool
	RequireHTTPS     bool
}

// NewGuardedHTTPDoer builds a GuardedHTTPDoer over rt with allowedHosts and a
// redirect cap (defaults to 3 when maxRedirects <= 0).
func NewGuardedHTTPDoer(rt http.RoundTripper, allowedHosts []string, maxRedirects int) *GuardedHTTPDoer {
	if maxRedirects <= 0 {
		maxRedirects = 3
	}
	return &GuardedHTTPDoer{
		Transport:    rt,
		AllowedHosts: allowedHosts,
		MaxRedirects: maxRedirects,
	}
}

// Open executes r while enforcing AllowedHosts on every hop and sending
// r.Authorization only on hop 0 (never on redirects).
func (d *GuardedHTTPDoer) Open(ctx context.Context, r Request) (*Response, error) {
	if r.Authorization != "" && len(d.AllowedHosts) == 0 {
		return nil, &remotefetch.Error{
			Reason: remotefetch.ReasonAuthorization,
			Detail: "authorization requires non-empty AllowedHosts",
		}
	}
	maxRedir := d.MaxRedirects
	if maxRedir <= 0 {
		maxRedir = 3
	}
	current := r.URL
	for hop := 0; ; hop++ {
		u, err := url.Parse(current)
		if err != nil || u.Hostname() == "" || u.Opaque != "" {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonBadURL, Detail: "bad url"}
		}
		if u.User != nil {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonUserinfo, Detail: "userinfo not allowed"}
		}
		if d.RequireHTTPS && !strings.EqualFold(u.Scheme, "https") {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonScheme, Detail: "scheme not https"}
		}
		if len(d.AllowedHosts) > 0 && !hostMatchesAllowed(u.Hostname(), d.AllowedHosts) {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonHostNotAllowed, Detail: "host not allowed"}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return nil, err
		}
		for k, vals := range r.Header {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		// Token goes ONLY on hop 0, NEVER on redirects.
		if hop == 0 && r.Authorization != "" {
			req.Header.Set("Authorization", r.Authorization)
		}
		c := &http.Client{
			Transport: d.Transport,
			Jar:       nil,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if d.DisableRedirects {
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonRedirects, Detail: "redirects are not allowed"}
			}
			if hop >= maxRedir {
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonRedirects, Detail: "too many redirects"}
			}
			next, err := u.Parse(loc)
			if err != nil {
				return nil, &remotefetch.Error{Reason: remotefetch.ReasonBadURL, Detail: "bad redirect"}
			}
			current = next.String()
			continue
		}
		return &Response{
			Status: resp.StatusCode,
			Header: resp.Header,
			Body:   resp.Body,
		}, nil
	}
}

func hostMatchesAllowed(host string, allowed []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, pattern := range allowed {
		p := strings.ToLower(strings.TrimSpace(pattern))
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "*.") && len(p) > 2 {
			suffix := p[1:]
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				label := h[:len(h)-len(suffix)]
				if label != "" && !strings.ContainsAny(label, "./:@ \t\r\n") {
					return true
				}
			}
			continue
		}
		if h == p {
			return true
		}
	}
	return false
}
