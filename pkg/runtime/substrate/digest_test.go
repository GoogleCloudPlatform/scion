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
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func testSHA256(ch string) string {
	return "sha256:" + strings.Repeat(ch, 64)
}

func TestParseImageReference(t *testing.T) {
	validDigest := testSHA256("a")

	t.Run("valid digest-pinned references", func(t *testing.T) {
		cases := []string{
			"us-docker.pkg.dev/proj/repo/scion-agent@" + validDigest,
			"us-docker.pkg.dev./proj/repo/scion-agent@" + validDigest,
			"gcr.io/proj/img:v1@" + validDigest,
			"registry.example.com:5000/org/app@" + validDigest,
			"localhost:5000/org/app@" + validDigest,
			"127.0.0.1:5000/org/app@" + validDigest,
			"[::1]:5000/org/app@" + validDigest,
			"[::1]/org/app@" + validDigest,
			// Non-dotted repo names already pinned by digest remain accepted
			// without registry resolution.
			"repo/image@" + validDigest,
		}
		for _, raw := range cases {
			ref, err := ParseImageReference(raw)
			if err != nil {
				t.Errorf("ParseImageReference(%q) error = %v, want nil", raw, err)
				continue
			}
			if !ref.Pinned || ref.Digest != validDigest || ref.Raw != raw {
				t.Errorf("ParseImageReference(%q) = %+v, want Pinned=true Digest=%q", raw, ref, validDigest)
			}
		}
	})

	t.Run("bare unpinned references", func(t *testing.T) {
		for _, raw := range []string{
			"scion-gemini-cli:latest",
			"alpine",
			"myorg/myimage:v1",
			"library/ubuntu:24.04",
		} {
			ref, err := ParseImageReference(raw)
			if err != nil {
				t.Errorf("ParseImageReference(%q) error = %v, want nil", raw, err)
				continue
			}
			if !ref.Bare || ref.Pinned {
				t.Errorf("ParseImageReference(%q) = %+v, want Bare=true Pinned=false", raw, ref)
			}
		}
	})

	t.Run("registry-qualified unpinned references", func(t *testing.T) {
		cases := []struct {
			raw      string
			registry string
			repo     string
			tag      string
		}{
			{
				raw:      "us-docker.pkg.dev/proj/repo/scion-agent:v1.2.3",
				registry: "us-docker.pkg.dev",
				repo:     "proj/repo/scion-agent",
				tag:      "v1.2.3",
			},
			{
				raw:      "GCR.IO/proj/scion-agent",
				registry: "gcr.io",
				repo:     "proj/scion-agent",
				tag:      "latest",
			},
			{
				raw:      "docker.io/alpine:3.20",
				registry: "docker.io",
				repo:     "library/alpine",
				tag:      "3.20",
			},
			{
				raw:      "index.docker.io/alpine",
				registry: "docker.io",
				repo:     "library/alpine",
				tag:      "latest",
			},
			{
				raw:      "registry-1.docker.io/myorg/app:rc1",
				registry: "docker.io",
				repo:     "myorg/app",
				tag:      "rc1",
			},
			{
				raw:      "registry.example.com:5000/team/scion_agent:2026-01",
				registry: "registry.example.com:5000",
				repo:     "team/scion_agent",
				tag:      "2026-01",
			},
			{
				raw:      "docker.io:443/alpine:3.20",
				registry: "docker.io",
				repo:     "library/alpine",
				tag:      "3.20",
			},
			{
				raw:      "registry-1.docker.io:443/alpine",
				registry: "docker.io",
				repo:     "library/alpine",
				tag:      "latest",
			},
			{
				raw:      "us-docker.pkg.dev./proj/img:v1",
				registry: "us-docker.pkg.dev",
				repo:     "proj/img",
				tag:      "v1",
			},
		}
		for _, tc := range cases {
			ref, err := ParseImageReference(tc.raw)
			if err != nil {
				t.Errorf("ParseImageReference(%q) error = %v", tc.raw, err)
				continue
			}
			if ref.Pinned || ref.Bare {
				t.Errorf("ParseImageReference(%q) = %+v, want unpinned non-bare", tc.raw, ref)
			}
			if ref.Registry != tc.registry || ref.Repository != tc.repo || ref.Tag != tc.tag {
				t.Errorf("ParseImageReference(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.raw, ref.Registry, ref.Repository, ref.Tag, tc.registry, tc.repo, tc.tag)
			}
		}
	})

	t.Run("invalid references and malformed digests", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			kind DigestErrorKind
		}{
			{"empty", "", DigestErrInvalidReference},
			{"leading whitespace", " gcr.io/p/i:v1", DigestErrInvalidReference},
			{"embedded space", "gcr.io/p/i :v1", DigestErrInvalidReference},
			{"newline", "gcr.io/p/i:v1\n", DigestErrInvalidReference},
			{"query string", "gcr.io/p/i:v1?foo=bar", DigestErrInvalidReference},
			{"fragment", "gcr.io/p/i:v1#frag", DigestErrInvalidReference},
			{"short digest", "gcr.io/p/i@sha256:abcd", DigestErrInvalidDigest},
			{"65-char digest", "gcr.io/p/i@sha256:" + strings.Repeat("a", 65), DigestErrInvalidDigest},
			{"uppercase hex digest", "gcr.io/p/i@sha256:" + strings.Repeat("A", 64), DigestErrInvalidDigest},
			{"non-hex digest", "gcr.io/p/i@sha256:" + strings.Repeat("g", 64), DigestErrInvalidDigest},
			{"sha512 digest", "gcr.io/p/i@sha512:" + strings.Repeat("a", 128), DigestErrInvalidDigest},
			{"empty name before @", "@" + validDigest, DigestErrInvalidDigest},
			{"double @", "gcr.io/p/i@" + validDigest + "@extra", DigestErrInvalidDigest},
			{"trailing colon before @", "gcr.io/p/i:@" + validDigest, DigestErrInvalidDigest},
			{"trailing slash before @", "gcr.io/p/@" + validDigest, DigestErrInvalidDigest},
			{"traversal in pinned", "gcr.io/p/../secret@" + validDigest, DigestErrInvalidReference},
			{"pinned parent traversal authority", "../img@" + validDigest, DigestErrInvalidReference},
			{"pinned dot authority", "./img@" + validDigest, DigestErrInvalidReference},
			{"pinned triple dot authority", ".../img@" + validDigest, DigestErrInvalidReference},
			{"pinned bare colon authority", ":/img@" + validDigest, DigestErrInvalidReference},
			{"pinned wildcard authority", "*.example.com/img@" + validDigest, DigestErrInvalidReference},
			{"pinned punctuation authority", "foo!bar.baz/img@" + validDigest, DigestErrInvalidReference},
			{"pinned non-numeric port authority", "evil:notaport/img@" + validDigest, DigestErrInvalidReference},
			{"pinned unbracketed ipv6 authority", "::1/img@" + validDigest, DigestErrInvalidReference},
			{"pinned ipv4 trailing dot authority", "127.0.0.1./img@" + validDigest, DigestErrInvalidReference},
			{"pinned host:port without repo", "gcr.io:5000@" + validDigest, DigestErrInvalidReference},
			{"pinned invalid tag chars", "gcr.io/p/i:bad!tag@" + validDigest, DigestErrInvalidReference},
			{"pinned uppercase repo", "gcr.io/Proj/Img@" + validDigest, DigestErrInvalidReference},
			{"empty tag", "gcr.io/p/i:", DigestErrInvalidReference},
			{"invalid tag leading dash", "gcr.io/p/i:-bad", DigestErrInvalidReference},
			{"uppercase repo", "gcr.io/Proj/Img:v1", DigestErrInvalidReference},
			{"traversal in unpinned repo", "gcr.io/p/../i:v1", DigestErrInvalidReference},
			{"unpinned dot authority", "./img:v1", DigestErrInvalidReference},
			{"unpinned parent traversal authority", "../img:v1", DigestErrInvalidReference},
			{"unpinned bare colon authority", ":/img:v1", DigestErrInvalidReference},
			{"unpinned empty host port 443", ":443/img:v1", DigestErrInvalidReference},
			{"unpinned dot host port 443", ".:443/img:v1", DigestErrInvalidReference},
			{"unpinned wildcard authority", "*.example.com/img:v1", DigestErrInvalidReference},
			{"unpinned non-numeric port", "evil:notaport/img:v1", DigestErrInvalidReference},
			{"unpinned port zero", "example.com:0/img:v1", DigestErrInvalidReference},
			{"unpinned port overflow", "example.com:99999/img:v1", DigestErrInvalidReference},
			{"unpinned leading-zero port", "example.com:0443/img:v1", DigestErrInvalidReference},
			{"double trailing dot host", "us-docker.pkg.dev../proj/img:v1", DigestErrInvalidReference},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseImageReference(tc.raw)
				if err == nil {
					t.Fatalf("ParseImageReference(%q) = nil, want %s", tc.raw, tc.kind)
				}
				var dre *DigestResolutionError
				if !errors.As(err, &dre) {
					t.Fatalf("error = %T (%v), want *DigestResolutionError", err, err)
				}
				if dre.Kind != tc.kind {
					t.Errorf("Kind = %q, want %q (err: %v)", dre.Kind, tc.kind, err)
				}
			})
		}
	})
}

func TestIsValidDigestPinnedImage(t *testing.T) {
	if !IsValidDigestPinnedImage("gcr.io/p/i@" + testSHA256("f")) {
		t.Error("expected canonical digest-pinned image to be valid")
	}
	for _, bad := range []string{
		"",
		"gcr.io/p/i:latest",
		"gcr.io/p/i@sha256:short",
		"gcr.io/p/i@sha256:" + strings.Repeat("F", 64),
		"gcr.io/p/i@" + testSHA256("a") + " extra",
	} {
		if IsValidDigestPinnedImage(bad) {
			t.Errorf("IsValidDigestPinnedImage(%q) = true, want false", bad)
		}
	}
}

func TestParseWWWAuthenticateChallenges(t *testing.T) {
	hdr := `Basic realm="Registry Auth", Bearer realm="https://auth.example.com/token",service="registry.example.com",scope="repository:org/app:pull,push"`
	got := parseWWWAuthenticateChallenges(hdr)
	if len(got) != 2 {
		t.Fatalf("len(challenges) = %d, want 2: %+v", len(got), got)
	}
	if got[0].scheme != "basic" || got[0].params["realm"] != "Registry Auth" {
		t.Errorf("challenge[0] = %+v", got[0])
	}
	if got[1].scheme != "bearer" ||
		got[1].params["realm"] != "https://auth.example.com/token" ||
		got[1].params["service"] != "registry.example.com" ||
		got[1].params["scope"] != "repository:org/app:pull,push" {
		t.Errorf("challenge[1] = %+v", got[1])
	}

	// Unquoted param values, escaped quotes, and empty-param scheme prefix.
	got2 := parseWWWAuthenticateChallenges(`Basic,Bearer realm="https://a.example.com/t\"k", service=reg.example.com`)
	if len(got2) != 2 || got2[0].scheme != "basic" || got2[1].scheme != "bearer" {
		t.Fatalf("challenges2 = %+v", got2)
	}
	if got2[1].params["realm"] != `https://a.example.com/t"k` || got2[1].params["service"] != "reg.example.com" {
		t.Errorf("challenge2[1].params = %+v", got2[1].params)
	}

	// RFC 7235/9110 consecutive empty comma-separated elements inside params.
	got3 := parseWWWAuthenticateChallenges(`Bearer realm="https://auth.example.com/token", , service="reg.example.com", , scope="repository:org/app:pull"`)
	if len(got3) != 1 || got3[0].scheme != "bearer" ||
		got3[0].params["realm"] != "https://auth.example.com/token" ||
		got3[0].params["service"] != "reg.example.com" ||
		got3[0].params["scope"] != "repository:org/app:pull" {
		t.Errorf("challenges3 = %+v", got3)
	}
}

func TestIsPublicGlobalIP(t *testing.T) {
	for _, raw := range []string{
		"8.8.8.8",
		"1.1.1.1",
		"34.120.0.1",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	} {
		addr := netip.MustParseAddr(raw)
		if !isPublicGlobalIP(addr) {
			t.Errorf("isPublicGlobalIP(%q) = false, want true", raw)
		}
	}

	for _, raw := range []string{
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
		"0.0.0.0",
		"0.0.0.1",
		"224.0.0.1",
		"240.0.0.1",
		"192.0.2.1",
		"192.88.99.1",
		"198.18.0.1",
		"::1",
		"::",
		"::127.0.0.1",
		"::169.254.169.254",
		"::ffff:0:0:1",
		"64:ff9b::169.254.169.254",
		"64:ff9b::169.254.169.254%eth0",
		"64:ff9b::10.0.0.1",
		"64:ff9b:1::1",
		"100::1",
		"2001::1",
		"2001:2::1",
		"2001:10::1",
		"2001:20::1",
		"2002:a9fe:a9fe::1",
		"3fff::1",
		"fec0::1",
		"fc00::1",
		"fd12:3456::1",
		"fe80::1",
		"ff02::1",
		"2001:db8::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.1",
	} {
		addr := netip.MustParseAddr(raw)
		if isPublicGlobalIP(addr) {
			t.Errorf("isPublicGlobalIP(%q) = true, want false", raw)
		}
	}
	if isPublicGlobalIP(netip.Addr{}) {
		t.Error("isPublicGlobalIP(zero) = true, want false")
	}
}

type fakeIPResolver struct {
	ips []net.IPAddr
	err error
}

func (f fakeIPResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return f.ips, f.err
}

func TestSafePublicDialContext_BlocksNonPublicAndMixedDNS(t *testing.T) {
	dialer := &net.Dialer{Timeout: time.Second}
	cases := []struct {
		name     string
		addr     string
		resolver fakeIPResolver
		wantErr  error
	}{
		{
			name:    "literal metadata IP",
			addr:    "169.254.169.254:443",
			wantErr: errBlockedPrivateIP,
		},
		{
			name:    "literal IPv6 loopback",
			addr:    "[::1]:443",
			wantErr: errBlockedPrivateIP,
		},
		{
			name: "DNS resolves to RFC1918",
			addr: "registry.example.com:443",
			resolver: fakeIPResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("10.0.0.5")},
			}},
			wantErr: errBlockedPrivateIP,
		},
		{
			name: "DNS resolves to mixed public and private (fail closed)",
			addr: "rebind.example.com:443",
			resolver: fakeIPResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("8.8.8.8")},
				{IP: net.ParseIP("169.254.169.254")},
			}},
			wantErr: errBlockedPrivateIP,
		},
		{
			name: "DNS resolves to IPv4-mapped metadata IPv6",
			addr: "rebind6.example.com:443",
			resolver: fakeIPResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("::ffff:169.254.169.254")},
			}},
			wantErr: errBlockedPrivateIP,
		},
		{
			name: "DNS resolves to NAT64 metadata IPv6",
			addr: "nat64.example.com:443",
			resolver: fakeIPResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("64:ff9b::169.254.169.254")},
			}},
			wantErr: errBlockedPrivateIP,
		},
		{
			name: "DNS resolves to RFC1122 0.0.0.1",
			addr: "zero-net.example.com:443",
			resolver: fakeIPResolver{ips: []net.IPAddr{
				{IP: net.ParseIP("0.0.0.1")},
			}},
			wantErr: errBlockedPrivateIP,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := safePublicDialContext(context.Background(), dialer, tc.resolver, "tcp", tc.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("safePublicDialContext(%q) err = %v, want %v", tc.addr, err, tc.wantErr)
			}
		})
	}

	t.Run("empty DNS result returns IsNotFound", func(t *testing.T) {
		_, err := safePublicDialContext(context.Background(), dialer, fakeIPResolver{}, "tcp", "empty.example.com:443")
		var dnsErr *net.DNSError
		if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
			t.Fatalf("err = %v, want *net.DNSError with IsNotFound=true", err)
		}
	})
}

func TestSafeRegistryHTTPClient_CheckRedirect(t *testing.T) {
	client := newSafeRegistryHTTPClient(5 * time.Second)

	makeReq := func(rawURL, auth string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", rawURL, err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return req
	}

	orig := makeReq("https://registry.example.com/v2/org/img/manifests/latest", "Bearer secret-tok")

	// Same-host HTTPS redirect preserves Authorization.
	sameHost := makeReq("https://registry.example.com/v2/other", "Bearer secret-tok")
	if err := client.CheckRedirect(sameHost, []*http.Request{orig}); err != nil {
		t.Fatalf("same-host redirect failed: %v", err)
	}
	if sameHost.Header.Get("Authorization") != "Bearer secret-tok" {
		t.Errorf("same-host redirect stripped Authorization")
	}

	// Cross-host public HTTPS redirect succeeds and strips Authorization.
	crossHost := makeReq("https://cdn.example.org/manifest", "Bearer secret-tok")
	if err := client.CheckRedirect(crossHost, []*http.Request{orig}); err != nil {
		t.Fatalf("cross-host public redirect failed: %v", err)
	}
	if crossHost.Header.Get("Authorization") != "" {
		t.Errorf("cross-host redirect retained Authorization: %q", crossHost.Header.Get("Authorization"))
	}

	// Multi-hop redirect A -> B/hop1 -> B/hop2: Go's net/http re-attaches
	// Authorization from via[0] on hop 2 for subdomains/port changes; CheckRedirect
	// MUST still strip Authorization on hop 2 (comparing against via[0], not only
	// via[len(via)-1]).
	hop1 := makeReq("https://evil.registry.example.com/hop1", "Bearer secret-tok")
	hop2 := makeReq("https://evil.registry.example.com/hop2", "Bearer secret-tok")
	if err := client.CheckRedirect(hop2, []*http.Request{orig, hop1}); err != nil {
		t.Fatalf("2-hop public redirect failed: %v", err)
	}
	if hop2.Header.Get("Authorization") != "" {
		t.Errorf("2-hop redirect to subdomain retained Authorization: %q", hop2.Header.Get("Authorization"))
	}

	// Bounce redirect A -> B -> A must also strip Authorization.
	bounceBack := makeReq("https://registry.example.com/attacker-path", "Bearer secret-tok")
	if err := client.CheckRedirect(bounceBack, []*http.Request{orig, hop1}); err != nil {
		t.Fatalf("bounce redirect failed: %v", err)
	}
	if bounceBack.Header.Get("Authorization") != "" {
		t.Errorf("bounce redirect A->B->A retained Authorization: %q", bounceBack.Header.Get("Authorization"))
	}

	// Port change on same host must strip Authorization.
	diffPort := makeReq("https://registry.example.com:8443/v2/other", "Bearer secret-tok")
	if err := client.CheckRedirect(diffPort, []*http.Request{orig}); err != nil {
		t.Fatalf("port-change redirect failed: %v", err)
	}
	if diffPort.Header.Get("Authorization") != "" {
		t.Errorf("port-change redirect retained Authorization: %q", diffPort.Header.Get("Authorization"))
	}

	// Explicit :443 matches default HTTPS port on same host.
	explicit443 := makeReq("https://registry.example.com:443/v2/other", "Bearer secret-tok")
	if err := client.CheckRedirect(explicit443, []*http.Request{orig}); err != nil {
		t.Fatalf("same-origin :443 redirect failed: %v", err)
	}
	if explicit443.Header.Get("Authorization") != "Bearer secret-tok" {
		t.Errorf("same-origin :443 redirect stripped Authorization")
	}

	// Unsafe redirects are refused AND wrap errUnsafeRegistryRedirect so
	// classifyTransportError maps them to 422 DigestErrUnsafeRegistry.
	for _, bad := range []string{
		"http://registry.example.com/v2/manifest",
		"https://user:pass@registry.example.com/v2/manifest",
		"https://169.254.169.254/computeMetadata/v1/",
		"https://metadata.google.internal/",
		"https://api.ate-system.svc.cluster.local/",
		"https://localhost/v2/",
	} {
		req := makeReq(bad, "Bearer secret-tok")
		err := client.CheckRedirect(req, []*http.Request{orig})
		if err == nil {
			t.Errorf("CheckRedirect(%q) = nil, want refusal", bad)
			continue
		}
		classified := classifyTransportError("registry.example.com/org/img:v1", err)
		var dre *DigestResolutionError
		if !errors.As(classified, &dre) || dre.Kind != DigestErrUnsafeRegistry {
			t.Errorf("CheckRedirect(%q) classified as %v, want DigestErrUnsafeRegistry", bad, classified)
		}
	}

	// Exceeding maxRegistryRedirects fails.
	via := make([]*http.Request, maxRegistryRedirects)
	for i := range via {
		via[i] = orig
	}
	if err := client.CheckRedirect(makeReq("https://registry.example.com/v2/x", ""), via); err == nil {
		t.Error("CheckRedirect at maxRegistryRedirects = nil, want refusal")
	}

	// Live multi-hop net/http.Client proof (A -> B/hop1 -> B/hop2 and A -> B -> A):
	// both servers run on 127.0.0.1 with distinct ports, which triggers Go's
	// shouldCopyHeaderOnRedirect re-injection from via[0] on hop 2 unless
	// checkRegistryRedirect validates the entire via chain against via[0].
	t.Run("live 2-hop net/http redirect never leaks Authorization on hop 2 or bounce", func(t *testing.T) {
		var mu sync.Mutex
		var seenHop1Auth, seenHop2Auth, seenBounceAuth string
		var serverAURL string

		serverB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			switch r.URL.Path {
			case "/hop1":
				seenHop1Auth = r.Header.Get("Authorization")
				mu.Unlock()
				http.Redirect(w, r, "/hop2", http.StatusFound)
			case "/hop2":
				seenHop2Auth = r.Header.Get("Authorization")
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/to-bounce":
				mu.Unlock()
				http.Redirect(w, r, serverAURL+"/bounce-target", http.StatusFound)
			default:
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer serverB.Close()

		serverA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start-2hop":
				http.Redirect(w, r, serverB.URL+"/hop1", http.StatusFound)
			case "/start-bounce":
				http.Redirect(w, r, serverB.URL+"/to-bounce", http.StatusFound)
			case "/bounce-target":
				mu.Lock()
				seenBounceAuth = r.Header.Get("Authorization")
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer serverA.Close()
		serverAURL = serverA.URL

		// Build a combined TLS client trusting both httptest server certs and
		// wiring the exact production checkRegistryRedirect policy.
		roots := x509.NewCertPool()
		roots.AddCert(serverA.Certificate())
		roots.AddCert(serverB.Certificate())
		tr := serverA.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		liveClient := &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return checkRegistryRedirect(req, via, true)
			},
		}

		req1, _ := http.NewRequest(http.MethodGet, serverA.URL+"/start-2hop", nil)
		req1.Header.Set("Authorization", "Bearer top-secret-token")
		resp1, err := liveClient.Do(req1)
		if err != nil {
			t.Fatalf("2-hop request failed: %v", err)
		}
		_ = resp1.Body.Close()

		req2, _ := http.NewRequest(http.MethodGet, serverA.URL+"/start-bounce", nil)
		req2.Header.Set("Authorization", "Bearer top-secret-token")
		resp2, err := liveClient.Do(req2)
		if err != nil {
			t.Fatalf("bounce request failed: %v", err)
		}
		_ = resp2.Body.Close()

		mu.Lock()
		defer mu.Unlock()
		if seenHop1Auth != "" {
			t.Errorf("hop1 received Authorization = %q, want empty", seenHop1Auth)
		}
		if seenHop2Auth != "" {
			t.Errorf("hop2 received re-injected Authorization = %q, want empty", seenHop2Auth)
		}
		if seenBounceAuth != "" {
			t.Errorf("bounce A->B->A received re-injected Authorization = %q, want empty", seenBounceAuth)
		}
	})
}

func TestCanSendCredentialToRealm(t *testing.T) {
	r := NewDigestResolverWithOptions(DigestResolverOptions{})

	gcpCred := RegistryCredential{Username: "oauth2accesstoken", Password: "tok", FromGCPADC: true}
	dockerCred := RegistryCredential{Username: "alice", Password: "secret"}

	if !r.canSendCredentialToRealm("us-docker.pkg.dev", "us-docker.pkg.dev", gcpCred) {
		t.Error("expected GCP ADC cred allowed for same Artifact Registry host")
	}
	if !r.canSendCredentialToRealm("gcr.io", "us.gcr.io", gcpCred) {
		t.Error("expected GCP ADC cred allowed across verified GCR hosts")
	}
	if r.canSendCredentialToRealm("us-docker.pkg.dev", "evil.example.com", gcpCred) {
		t.Error("GCP ADC cred must NEVER be sent to non-GCP realm")
	}
	if r.canSendCredentialToRealm("us-docker.pkg.dev", "us-docker.pkg.dev:8443", gcpCred) {
		t.Error("GCP ADC cred must not be sent to non-default realm port")
	}
	if r.canSendCredentialToRealm("us-docker.pkg.dev:8443", "gcr.io", gcpCred) {
		t.Error("GCP ADC cred must not be sent across hosts when registry uses a non-default port")
	}
	if !r.canSendCredentialToRealm("docker.io", "auth.docker.io", dockerCred) {
		t.Error("Docker cred should be allowed for auth.docker.io")
	}
	if r.canSendCredentialToRealm("docker.io:5000", "auth.docker.io", dockerCred) {
		t.Error("Docker cred for non-default registry port must not be sent to auth.docker.io")
	}
	if r.canSendCredentialToRealm("us-docker.pkg.dev:8443", "gcr.io", dockerCred) {
		t.Error("static cred for non-default GCP registry port must not be sent to another GCP host")
	}
	if r.canSendCredentialToRealm("docker.io", "evil.example.com", dockerCred) {
		t.Error("Docker cred must not be sent to unrelated realm")
	}
	if !r.canSendCredentialToRealm("ghcr.io", "ghcr.io", dockerCred) {
		t.Error("Docker cred should be allowed for same host")
	}
	if got := normalizeDockerAuthKey("https://us-docker.pkg.dev.:443/v2/"); got != "us-docker.pkg.dev" {
		t.Errorf("normalizeDockerAuthKey trailing dot = %q, want %q", got, "us-docker.pkg.dev")
	}
}

func TestDigestResolver_Resolve_Flows(t *testing.T) {
	wantDigest := testSHA256("d")

	t.Run("direct 200 HEAD returns digest", func(t *testing.T) {
		var hits atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodHead || r.URL.Path != "/v2/team/scion-agent/manifests/v1" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.manifest.v1+json") {
				t.Errorf("missing OCI Accept header: %q", r.Header.Get("Accept"))
			}
			w.Header().Set("Docker-Content-Digest", wantDigest)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		pinned, digest, err := resolver.Resolve(context.Background(), host+"/team/scion-agent:v1")
		if err != nil {
			t.Fatalf("Resolve() error = %v", err)
		}
		if digest != wantDigest {
			t.Errorf("digest = %q, want %q", digest, wantDigest)
		}
		if wantPinned := host + "/team/scion-agent@" + wantDigest; pinned != wantPinned {
			t.Errorf("pinned = %q, want %q", pinned, wantPinned)
		}
		if hits.Load() != 1 {
			t.Errorf("hits = %d, want 1", hits.Load())
		}
	})

	t.Run("already pinned bypasses network", func(t *testing.T) {
		var hits atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		raw := "us-docker.pkg.dev/proj/repo/img@" + wantDigest
		pinned, digest, err := resolver.Resolve(context.Background(), raw)
		if err != nil {
			t.Fatalf("Resolve() error = %v", err)
		}
		if pinned != raw || digest != wantDigest || hits.Load() != 0 {
			t.Fatalf("got (%q, %q, hits=%d), want (%q, %q, hits=0)", pinned, digest, hits.Load(), raw, wantDigest)
		}
	})

	t.Run("bare image rejected without network", func(t *testing.T) {
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{})
		_, _, err := resolver.Resolve(context.Background(), "scion-gemini-cli:latest")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrBareImage {
			t.Fatalf("err = %v, want DigestErrBareImage", err)
		}
	})

	t.Run("unsafe registry host rejected before dialing", func(t *testing.T) {
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{})
		for _, img := range []string{
			"169.254.169.254/proj/img:latest",
			"localhost:5000/proj/img:latest",
			"registry.ate-system.svc.cluster.local/proj/img:latest",
			"registry.internal/proj/img:latest",
		} {
			_, _, err := resolver.Resolve(context.Background(), img)
			var dre *DigestResolutionError
			if !errors.As(err, &dre) || dre.Kind != DigestErrUnsafeRegistry {
				t.Errorf("Resolve(%q) err = %v, want DigestErrUnsafeRegistry", img, err)
			}
		}
	})

	t.Run("allowed_registries enforced", func(t *testing.T) {
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			AllowedRegistries: []string{"us-docker.pkg.dev", "*.gcr.io"},
		})
		_, _, err := resolver.Resolve(context.Background(), "ghcr.io/org/img:latest")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrRegistryDisallowed {
			t.Fatalf("err = %v, want DigestErrRegistryDisallowed", err)
		}
	})

	t.Run("401 anonymous Bearer exchange with multiple WWW-Authenticate headers", func(t *testing.T) {
		var serverURL string
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/org/img/manifests/latest":
				if r.Header.Get("Authorization") != "Bearer anon-jwt-123" {
					w.Header().Add("Www-Authenticate", `Basic realm="fallback"`)
					w.Header().Add("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg",scope="repository:org/img:pull"`, serverURL))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", wantDigest)
				w.WriteHeader(http.StatusOK)
			case "/token":
				if r.URL.Query().Get("service") != "reg" || r.URL.Query().Get("scope") != "repository:org/img:pull" {
					t.Errorf("unexpected token query: %s", r.URL.RawQuery)
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"token": "anon-jwt-123"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer ts.Close()
		serverURL = ts.URL

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
	})

	t.Run("401 Basic using Docker config.json auth", func(t *testing.T) {
		var sawAuth string
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("Www-Authenticate", `Basic realm="Registry"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sawAuth = r.Header.Get("Authorization")
			w.Header().Set("Docker-Content-Digest", wantDigest)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.json")
		encoded := base64.StdEncoding.EncodeToString([]byte("robot:s3cr3t"))
		if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"auths":{"https://%s/v2/":{"auth":%q}}}`, host, encoded)), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}

		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			DockerConfigPath:       cfgPath,
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img:v2")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
		if sawAuth != "Basic "+encoded {
			t.Errorf("Authorization = %q, want %q", sawAuth, "Basic "+encoded)
		}
	})

	t.Run("401 Bearer using GCP ADC token", func(t *testing.T) {
		var serverURL string
		var sawTokenBasicAuth string
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/proj/img/manifests/dev":
				if r.Header.Get("Authorization") != "Bearer gcp-exchanged" {
					w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/v2/token",service="gcr.io",scope="repository:proj/img:pull"`, serverURL))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", wantDigest)
				w.WriteHeader(http.StatusOK)
			case "/v2/token":
				sawTokenBasicAuth = r.Header.Get("Authorization")
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gcp-exchanged"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer ts.Close()
		serverURL = ts.URL

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
			GCPTokenFunc: func(context.Context) (string, error) {
				return "test-adc-access-token", nil
			},
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/proj/img:dev")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
		wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2accesstoken:test-adc-access-token"))
		if sawTokenBasicAuth != wantBasic {
			t.Errorf("token endpoint auth = %q, want %q", sawTokenBasicAuth, wantBasic)
		}
	})

	t.Run("401 Bearer with plaintext http realm rejected", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Www-Authenticate", `Bearer realm="http://auth.example.com/token",service="reg"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, _, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrUnsafeRegistry {
			t.Fatalf("err = %v, want DigestErrUnsafeRegistry", err)
		}
	})

	t.Run("HEAD 405 falls back to GET and handles 401 Bearer challenge", func(t *testing.T) {
		var serverURL string
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/org/img/manifests/v1":
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				if r.Header.Get("Authorization") != "Bearer get-jwt" {
					w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg",scope="repository:org/img:pull"`, serverURL))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", wantDigest)
				w.WriteHeader(http.StatusOK)
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]string{"token": "get-jwt"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer ts.Close()
		serverURL = ts.URL

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
	})

	t.Run("prefers Bearer over Basic when both advertised and credentials exist", func(t *testing.T) {
		var serverURL string
		var sawManifestAuth string
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/org/img/manifests/v1":
				if r.Header.Get("Authorization") != "Bearer scoped-jwt" {
					w.Header().Add("Www-Authenticate", `Basic realm="fallback"`)
					w.Header().Add("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg",scope="repository:org/img:pull"`, serverURL))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				sawManifestAuth = r.Header.Get("Authorization")
				w.Header().Set("Docker-Content-Digest", wantDigest)
				w.WriteHeader(http.StatusOK)
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]string{"token": "scoped-jwt"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer ts.Close()
		serverURL = ts.URL

		host := strings.TrimPrefix(ts.URL, "https://")
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.json")
		encoded := base64.StdEncoding.EncodeToString([]byte("robot:s3cr3t"))
		if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"auths":{"https://%s":{"auth":%q}}}`, host, encoded)), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			DockerConfigPath:       cfgPath,
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
		if sawManifestAuth != "Bearer scoped-jwt" {
			t.Errorf("manifest Authorization = %q, want Bearer scoped-jwt", sawManifestAuth)
		}
	})

	t.Run("already canceled context fails before spawning singleflight lookup", func(t *testing.T) {
		var hits atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Docker-Content-Digest", wantDigest)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := resolver.Resolve(ctx, host+"/org/img:v1")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrRegistryUnavailable {
			t.Fatalf("err = %v, want DigestErrRegistryUnavailable", err)
		}
		if hits.Load() != 0 {
			t.Errorf("hits = %d, want 0 for pre-canceled context", hits.Load())
		}
	})

	t.Run("non-443 GCP registry port does not mint GCP ADC credential", func(t *testing.T) {
		var called atomic.Int32
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			DockerConfigPath: filepath.Join(t.TempDir(), "nonexistent.json"),
			GCPTokenFunc: func(context.Context) (string, error) {
				called.Add(1)
				return "test-adc-token", nil
			},
		})
		if _, ok := resolver.lookupCredential(context.Background(), "us-docker.pkg.dev:8443"); ok {
			t.Error("lookupCredential(us-docker.pkg.dev:8443) = ok, want false")
		}
		if called.Load() != 0 {
			t.Errorf("GCPTokenFunc called %d times for non-443 port, want 0", called.Load())
		}
		if cred, ok := resolver.lookupCredential(context.Background(), "us-docker.pkg.dev"); !ok || !cred.FromGCPADC {
			t.Errorf("lookupCredential(us-docker.pkg.dev) = (%+v, %v), want GCP ADC cred", cred, ok)
		}
	})

	t.Run("HEAD 405 falls back to GET reading header", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Docker-Content-Digest", wantDigest)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || digest != wantDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, wantDigest)
		}
	})

	t.Run("HEAD without digest falls back to GET and hashes OCI manifest body", func(t *testing.T) {
		manifestBody := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
		sum := sha256.Sum256([]byte(manifestBody))
		expectedDigest := "sha256:" + hex.EncodeToString(sum[:])

		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(manifestBody))
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, digest, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || digest != expectedDigest {
			t.Fatalf("Resolve() = (%q, %v), want %q", digest, err, expectedDigest)
		}
	})

	t.Run("GET fallback rejects non-manifest Content-Type", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>oops</html>"))
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, _, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrInvalidRegistryResponse {
			t.Fatalf("err = %v, want DigestErrInvalidRegistryResponse", err)
		}
	})

	t.Run("invalid Docker-Content-Digest header rejected", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Docker-Content-Digest", "md5:12345")
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		host := strings.TrimPrefix(ts.URL, "https://")
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			AllowUnsafeHostForTest: true,
		})
		_, _, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrInvalidRegistryResponse {
			t.Fatalf("err = %v, want DigestErrInvalidRegistryResponse", err)
		}
	})

	t.Run("HTTP error status classification", func(t *testing.T) {
		cases := []struct {
			status int
			kind   DigestErrorKind
		}{
			{http.StatusNotFound, DigestErrNotFound},
			{http.StatusForbidden, DigestErrUnauthorized},
			{http.StatusInternalServerError, DigestErrRegistryUnavailable},
			{http.StatusServiceUnavailable, DigestErrRegistryUnavailable},
			{http.StatusTooManyRequests, DigestErrRegistryUnavailable},
		}
		for _, tc := range cases {
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			host := strings.TrimPrefix(ts.URL, "https://")
			resolver := NewDigestResolverWithOptions(DigestResolverOptions{
				HTTPClient:             ts.Client(),
				AllowUnsafeHostForTest: true,
			})
			_, _, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
			ts.Close()
			var dre *DigestResolutionError
			if !errors.As(err, &dre) || dre.Kind != tc.kind {
				t.Errorf("status %d: err = %v, want %s", tc.status, err, tc.kind)
			}
		}
	})
}

func TestDigestResolver_CacheTTLDisableAndEviction(t *testing.T) {
	d1 := testSHA256("1")
	d2 := testSHA256("2")

	var hits atomic.Int32
	var currentDigest atomic.Value
	currentDigest.Store(d1)

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Docker-Content-Digest", currentDigest.Load().(string))
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	host := strings.TrimPrefix(ts.URL, "https://")

	t.Run("TTL hit and expiry", func(t *testing.T) {
		hits.Store(0)
		currentDigest.Store(d1)
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		resolver := NewDigestResolverWithOptions(DigestResolverOptions{
			HTTPClient:             ts.Client(),
			CacheTTL:               2 * time.Minute,
			AllowUnsafeHostForTest: true,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
		})

		_, got1, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || got1 != d1 || hits.Load() != 1 {
			t.Fatalf("first resolve = (%q, %v, hits=%d)", got1, err, hits.Load())
		}

		currentDigest.Store(d2)
		_, got2, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || got2 != d1 || hits.Load() != 1 {
			t.Fatalf("cached resolve = (%q, %v, hits=%d), want cached %q with hits=1", got2, err, hits.Load(), d1)
		}

		mu.Lock()
		now = now.Add(3 * time.Minute)
		mu.Unlock()
		_, got3, err := resolver.Resolve(context.Background(), host+"/org/img:v1")
		if err != nil || got3 != d2 || hits.Load() != 2 {
			t.Fatalf("post-expiry resolve = (%q, %v, hits=%d), want %q with hits=2", got3, err, hits.Load(), d2)
		}
	})

	t.Run("cache disabled via 0s", func(t *testing.T) {
		hits.Store(0)
		currentDigest.Store(d1)
		r := NewDigestResolver(config.V1SubstrateConfig{ImageDigestCacheTTL: "0s"})
		r.httpClient = ts.Client()
		r.allowUnsafeHostForTest = true

		if _, _, err := r.Resolve(context.Background(), host+"/org/img:v1"); err != nil {
			t.Fatalf("first resolve: %v", err)
		}
		if _, _, err := r.Resolve(context.Background(), host+"/org/img:v1"); err != nil {
			t.Fatalf("second resolve: %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("hits = %d, want 2 with 0s cache TTL", hits.Load())
		}
	})

	t.Run("bounded cache eviction", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		r := NewDigestResolverWithOptions(DigestResolverOptions{
			CacheTTL: time.Minute,
			Now:      func() time.Time { return now },
		})
		for i := 0; i < maxDigestCacheEntries+25; i++ {
			now = now.Add(time.Millisecond)
			r.cacheSet(fmt.Sprintf("reg.example.com/repo:t%d", i), d1)
		}
		r.cacheMu.Lock()
		n := len(r.cache)
		r.cacheMu.Unlock()
		if n > maxDigestCacheEntries {
			t.Fatalf("cache size = %d, exceeds maxDigestCacheEntries %d", n, maxDigestCacheEntries)
		}
	})
}

func TestDigestResolver_SingleflightDedupAndWaiterIsolation(t *testing.T) {
	wantDigest := testSHA256("e")
	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-release
		w.Header().Set("Docker-Content-Digest", wantDigest)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	host := strings.TrimPrefix(ts.URL, "https://")

	resolver := NewDigestResolverWithOptions(DigestResolverOptions{
		HTTPClient:             ts.Client(),
		AllowUnsafeHostForTest: true,
	})

	ctxCancel, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	digestCh := make(chan string, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, err := resolver.Resolve(ctxCancel, host+"/org/img:shared")
		errCh <- err
	}()

	<-started

	// Launch two sibling waiters while the first call is still in flight.
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, d, err := resolver.Resolve(context.Background(), host+"/org/img:shared")
			if err != nil {
				t.Errorf("sibling waiter error = %v", err)
				return
			}
			digestCh <- d
		}()
	}

	// Cancel the first caller before releasing the upstream response.
	cancel()
	select {
	case err := <-errCh:
		var dre *DigestResolutionError
		if !errors.As(err, &dre) || dre.Kind != DigestErrRegistryUnavailable {
			t.Fatalf("canceled waiter err = %v, want DigestErrRegistryUnavailable", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled waiter did not return promptly")
	}

	close(release)
	wg.Wait()
	close(digestCh)

	gotCount := 0
	for d := range digestCh {
		if d != wantDigest {
			t.Errorf("sibling digest = %q, want %q", d, wantDigest)
		}
		gotCount++
	}
	if gotCount != 2 {
		t.Fatalf("got %d sibling digests, want 2", gotCount)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (singleflight dedup)", hits.Load())
	}
}
