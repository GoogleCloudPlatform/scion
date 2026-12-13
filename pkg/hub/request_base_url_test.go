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

package hub

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// requestBaseURLWith honours X-Forwarded-Host and X-Forwarded-Proto only from
// a peer in a non-empty trusted proxy list; otherwise the URL comes from the
// request's Host and TLS state, whatever the client sent.
func TestRequestBaseURLWith_ForwardedHeadersOnlyFromTrustedProxies(t *testing.T) {
	_, proxyNet, err := net.ParseCIDR("10.20.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []*net.IPNet{proxyNet}
	forged := map[string][]string{"X-Forwarded-Host": {"attacker.example"}, "X-Forwarded-Proto": {"https"}}
	cases := []struct {
		name    string
		remote  string
		tls     bool
		headers map[string][]string
		trusted []*net.IPNet
		want    string
	}{
		{name: "no headers, plain", remote: "192.0.2.1:1", want: "http://hub.example.com"},
		{name: "no headers, TLS", remote: "192.0.2.1:1", tls: true, want: "https://hub.example.com"},
		{name: "forged headers, empty list", remote: "192.0.2.1:1", headers: forged, want: "http://hub.example.com"},
		{name: "forged headers, loopback peer, empty list", remote: "127.0.0.1:1", headers: forged, want: "http://hub.example.com"},
		{name: "forged headers, peer outside the list", remote: "192.0.2.1:1", headers: forged, trusted: trusted, want: "http://hub.example.com"},
		{name: "forged http proto over TLS, empty list", remote: "192.0.2.1:1", tls: true,
			headers: map[string][]string{"X-Forwarded-Proto": {"http"}}, want: "https://hub.example.com"},
		{name: "trusted proxy", remote: "10.20.3.4:1", headers: map[string][]string{"X-Forwarded-Host": {"hub.public.example"}, "X-Forwarded-Proto": {"https"}},
			trusted: trusted, want: "https://hub.public.example"},
		{name: "trusted proxy, proto only", remote: "10.20.3.4:1", headers: map[string][]string{"X-Forwarded-Proto": {"https"}},
			trusted: trusted, want: "https://hub.example.com"},
		{name: "trusted proxy, appended host list ignored", remote: "10.20.3.4:1",
			headers: map[string][]string{"X-Forwarded-Host": {"attacker.example, hub.public.example"}}, trusted: trusted, want: "http://hub.example.com"},
		{name: "trusted proxy, odd proto ignored", remote: "10.20.3.4:1",
			headers: map[string][]string{"X-Forwarded-Proto": {"javascript"}}, trusted: trusted, want: "http://hub.example.com"},
		{name: "trusted proxy, two proto lines ignored", remote: "10.20.3.4:1",
			headers: map[string][]string{"X-Forwarded-Proto": {"https", "http"}}, trusted: trusted, want: "http://hub.example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/templates/t1/upload", nil)
			r.Host = "hub.example.com"
			r.RemoteAddr = tc.remote
			r.TLS = nil
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			for k, v := range tc.headers {
				r.Header[http.CanonicalHeaderKey(k)] = v
			}
			if got := requestBaseURLWith(r, tc.trusted); got != tc.want {
				t.Errorf("requestBaseURLWith = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProxyBaseURL_PublicURLSchemeAndFallbacks(t *testing.T) {
	_, proxyNet, err := net.ParseCIDR("10.20.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []*net.IPNet{proxyNet}

	cases := []struct {
		name      string
		publicURL string
		trusted   []*net.IPNet
		remote    string
		host      string
		headers   map[string][]string
		want      string
	}{
		{
			name:      "trusted proxy sends X-Forwarded-Proto http with public_url https",
			publicURL: "https://hub.example.com",
			trusted:   trusted,
			remote:    "10.20.3.4:1",
			host:      "hub-internal:8080",
			headers:   map[string][]string{"X-Forwarded-Host": {"hub.example.com"}, "X-Forwarded-Proto": {"http"}},
			want:      "https://hub.example.com",
		},
		{
			name:      "plain http request matching public_url host without trusted_proxies",
			publicURL: "https://hub.example.com",
			remote:    "192.0.2.1:1",
			host:      "hub.example.com",
			headers:   map[string][]string{"X-Forwarded-Proto": {"http"}},
			want:      "https://hub.example.com",
		},
		{
			name:      "default port 443 normalized against public_url",
			publicURL: "https://hub.example.com:443",
			trusted:   trusted,
			remote:    "10.20.3.4:1",
			host:      "hub-internal:8080",
			headers:   map[string][]string{"X-Forwarded-Host": {"hub.example.com"}, "X-Forwarded-Proto": {"http"}},
			want:      "https://hub.example.com",
		},
		{
			name:      "trusted proxy sends X-Forwarded-Proto https with public_url unset",
			publicURL: "",
			trusted:   trusted,
			remote:    "10.20.3.4:1",
			host:      "hub-internal:8080",
			headers:   map[string][]string{"X-Forwarded-Host": {"hub.example.com"}, "X-Forwarded-Proto": {"https"}},
			want:      "https://hub.example.com",
		},
		{
			name:      "public_url unset keeps request-derived http scheme",
			publicURL: "",
			trusted:   trusted,
			remote:    "10.20.3.4:1",
			host:      "hub-internal:8080",
			headers:   map[string][]string{"X-Forwarded-Host": {"hub.example.com"}, "X-Forwarded-Proto": {"http"}},
			want:      "http://hub.example.com",
		},
		{
			name:      "untrusted forged X-Forwarded-Host ignored even with public_url",
			publicURL: "https://hub.example.com",
			trusted:   trusted,
			remote:    "192.0.2.1:1",
			host:      "hub-internal:8080",
			headers:   map[string][]string{"X-Forwarded-Host": {"hub.example.com"}, "X-Forwarded-Proto": {"https"}},
			want:      "http://hub-internal:8080",
		},
		{
			name:      "non-matching internal host preserves request host",
			publicURL: "https://hub.example.com",
			remote:    "192.0.2.1:1",
			host:      "host.docker.internal:8080",
			want:      "http://host.docker.internal:8080",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{
				config:               ServerConfig{HubEndpoint: tc.publicURL},
				transportTrustedNets: tc.trusted,
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
			r.Host = tc.host
			r.RemoteAddr = tc.remote
			r.TLS = nil
			for k, v := range tc.headers {
				r.Header[http.CanonicalHeaderKey(k)] = v
			}
			if got := srv.proxyBaseURL(r); got != tc.want {
				t.Errorf("proxyBaseURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProxyBaseURL_PublicIngressAndContentCandidates(t *testing.T) {
	_, proxyNet, err := net.ParseCIDR("10.20.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []*net.IPNet{proxyNet}

	srv := &Server{
		config: ServerConfig{
			HubEndpoint: "https://hub.example.com",
			ContentURL:  "https://content.example-usercontent.com",
			PublicIngress: config.PublicIngressConfig{
				URL: "https://public.example.com",
			},
		},
		transportTrustedNets: trusted,
	}
	setPublicIngressExperimentForEndpointsTest(t, srv, true)

	for _, tc := range []struct {
		name string
		host string
		want string
	}{
		{name: "public ingress host", host: "public.example.com", want: "https://public.example.com"},
		{name: "content host", host: "content.example-usercontent.com", want: "https://content.example-usercontent.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/skills/s1/download", nil)
			r.Host = tc.host
			r.RemoteAddr = "10.20.3.4:1"
			r.TLS = nil
			r.Header.Set("X-Forwarded-Host", tc.host)
			r.Header.Set("X-Forwarded-Proto", "http")
			if got := srv.proxyBaseURL(r); got != tc.want {
				t.Errorf("proxyBaseURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClearLocalManifestURL(t *testing.T) {
	if got := clearLocalManifestURL("file:///var/lib/scion/manifest.json"); got != "" {
		t.Errorf("clearLocalManifestURL(file://...) = %q, want empty", got)
	}
	signed := "https://storage.googleapis.com/bucket/manifest.json?X-Goog-Signature=abc"
	if got := clearLocalManifestURL(signed); got != signed {
		t.Errorf("clearLocalManifestURL(https://...) = %q, want %q", got, signed)
	}
	if got := clearLocalManifestURL(""); got != "" {
		t.Errorf("clearLocalManifestURL(empty) = %q, want empty", got)
	}
}

func TestProxyBaseURL_NeverDowngradesHTTPSAndChecksExplicitPorts(t *testing.T) {
	_, proxyNet, err := net.ParseCIDR("10.20.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []*net.IPNet{proxyNet}

	t.Run("HTTPS request is never downgraded by http AgentEndpoint", func(t *testing.T) {
		srv := &Server{
			config: ServerConfig{
				AgentEndpoint: "http://hub.example.com",
				HubEndpoint:   "https://hub.example.com",
			},
			transportTrustedNets: trusted,
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
		r.Host = "hub-internal:8080"
		r.RemoteAddr = "10.20.3.4:1"
		r.Header.Set("X-Forwarded-Host", "hub.example.com")
		r.Header.Set("X-Forwarded-Proto", "https")
		if got := srv.proxyBaseURL(r); got != "https://hub.example.com" {
			t.Errorf("proxyBaseURL = %q, want %q", got, "https://hub.example.com")
		}
	})

	t.Run("direct TLS request is never downgraded by http candidate", func(t *testing.T) {
		srv := &Server{
			config: ServerConfig{
				AgentEndpoint: "http://hub.example.com:80",
				HubEndpoint:   "http://hub.example.com",
			},
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
		r.Host = "hub.example.com"
		r.RemoteAddr = "192.0.2.1:1"
		r.TLS = &tls.ConnectionState{}
		if got := srv.proxyBaseURL(r); got != "https://hub.example.com" {
			t.Errorf("proxyBaseURL = %q, want %q", got, "https://hub.example.com")
		}
	})

	t.Run("explicit mismatched ports do not upgrade to https", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			publicURL string
			reqHost   string
			want      string
		}{
			{
				name:      "explicit port 80 does not match https 443",
				publicURL: "https://hub.example.com",
				reqHost:   "hub.example.com:80",
				want:      "http://hub.example.com:80",
			},
			{
				name:      "explicit port 8080 does not match https 443",
				publicURL: "https://hub.example.com",
				reqHost:   "hub.example.com:8080",
				want:      "http://hub.example.com:8080",
			},
			{
				name:      "implicit http port does not match non-default https 8443",
				publicURL: "https://hub.example.com:8443",
				reqHost:   "hub.example.com",
				want:      "http://hub.example.com",
			},
			{
				name:      "matching explicit non-default port 8443 upgrades",
				publicURL: "https://hub.example.com:8443",
				reqHost:   "hub.example.com:8443",
				want:      "https://hub.example.com:8443",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := &Server{
					config: ServerConfig{HubEndpoint: tc.publicURL},
				}
				r := httptest.NewRequest(http.MethodPost, "/api/v1/templates/t1/upload", nil)
				r.Host = tc.reqHost
				r.RemoteAddr = "192.0.2.1:1"
				r.TLS = nil
				if got := srv.proxyBaseURL(r); got != tc.want {
					t.Errorf("proxyBaseURL = %q, want %q", got, tc.want)
				}
			})
		}
	})
}
