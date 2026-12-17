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

package mcpoauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type fakeIPResolver struct {
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func (r *fakeIPResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return r.lookup(ctx, host)
}

func TestValidateCIMDURL(t *testing.T) {
	valid := []string{
		"https://app.example.com/oauth/client.json",
		"https://client.example.org:8443/v1/metadata",
		"https://sub.domain.example/a/b/c",
	}
	for _, u := range valid {
		assert.True(t, mcpoauth.ValidateCIMDURL(u), "expected valid CIMD URL: %s", u)
	}

	invalid := []string{
		"",
		"http://app.example.com/client.json",
		"ftp://app.example.com/client.json",
		"https://app.example.com",
		"https://app.example.com/",
		"https://app.example.com/../secret.json",
		"https://app.example.com/./client.json",
		"https://93.184.216.34/client.json",
		"https://127.0.0.1/client.json",
		"https://[::1]/client.json",
		"https://[2606:2800:220:1:248:1893:25c8:1946]/client.json",
		"https://user:pass@app.example.com/client.json",
		"https://user@app.example.com/client.json",
		"https://app.example.com/client.json#frag",
		"https://app.example.com/client.json#",
		"https://localhost/client.json",
		"https://sub.localhost/client.json",
		" https://app.example.com/client.json",
	}
	for _, u := range invalid {
		assert.False(t, mcpoauth.ValidateCIMDURL(u), "expected invalid CIMD URL: %s", u)
	}
}

func TestIsBlockedSSRFIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.1",
		"100.64.0.1",
		"100.100.100.200",
		"169.254.169.254",
		"169.254.1.1",
		"fe80::1",
		"fc00::1",
		"fd00:ec2::254",
		"0.0.0.0",
		"::",
		"224.0.0.1",
		"ff02::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"192.0.2.1",
		"198.18.0.1",
		"240.0.0.1",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		assert.True(t, mcpoauth.IsBlockedSSRFIP(addr), "expected SSRF-blocked IP: %s", raw)
	}

	allowed := []string{
		"93.184.216.34",
		"8.8.8.8",
		"1.1.1.1",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		assert.False(t, mcpoauth.IsBlockedSSRFIP(addr), "expected public IP allowed: %s", raw)
	}
}

func TestCIMD_SSRFAndDNSRebindingBlocked(t *testing.T) {
	cases := []struct {
		name string
		ips  []string
	}{
		{name: "loopback_v4", ips: []string{"127.0.0.1"}},
		{name: "loopback_v6", ips: []string{"::1"}},
		{name: "rfc1918_10", ips: []string{"10.1.2.3"}},
		{name: "rfc1918_172", ips: []string{"172.16.5.5"}},
		{name: "rfc1918_192", ips: []string{"192.168.0.10"}},
		{name: "cgnat", ips: []string{"100.64.10.1"}},
		{name: "aws_imds_v4", ips: []string{"169.254.169.254"}},
		{name: "aws_imds_v6", ips: []string{"fd00:ec2::254"}},
		{name: "link_local_v6", ips: []string{"fe80::1"}},
		{name: "ipv4_mapped_v6_metadata", ips: []string{"::ffff:169.254.169.254"}},
		{name: "dual_record_dns_rebinding", ips: []string{"93.184.216.34", "169.254.169.254"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lookupCalls atomic.Int32
			resolver := &fakeIPResolver{
				lookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
					lookupCalls.Add(1)
					out := make([]net.IPAddr, 0, len(tc.ips))
					for _, s := range tc.ips {
						out = append(out, net.IPAddr{IP: net.ParseIP(s)})
					}
					return out, nil
				},
			}
			rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDResolver(resolver))
			svc := mcpoauth.NewWithRuntime(&fakeDeps{
				exps: map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
				now:  time.Now().UTC(),
			}, rt)

			resolved, ok := svc.ResolveClient(context.Background(), "https://rebind.example.com/oauth/client.json")
			assert.False(t, ok)
			assert.Nil(t, resolved)
			assert.Equal(t, int32(1), lookupCalls.Load(), "DNS resolver must have been invoked once")
		})
	}
}

func makeJSONResp(status int, ct string, cacheControl string, body []byte) *http.Response {
	h := make(http.Header)
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	if cacheControl != "" {
		h.Set("Cache-Control", cacheControl)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestCIMD_HTTPValidation(t *testing.T) {
	clientURL := "https://app.example.com/oauth/client.json"
	validDoc, _ := json.Marshal(map[string]any{
		"client_id":                  clientURL,
		"client_name":                "Example MCP App",
		"redirect_uris":              []string{"https://app.example.com/callback", "http://127.0.0.1/callback"},
		"token_endpoint_auth_method": "none",
	})

	t.Run("happy_path", func(t *testing.T) {
		rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			assert.Equal(t, clientURL, r.URL.String())
			return makeJSONResp(http.StatusOK, "application/json; charset=utf-8", "max-age=300", validDoc), nil
		})))
		svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)

		c, ok := svc.ResolveClient(context.Background(), clientURL)
		require.True(t, ok)
		assert.Equal(t, clientURL, c.ClientID)
		assert.Equal(t, "Example MCP App", c.ClientName)
		assert.Equal(t, store.MCPOAuthClientKindCIMD, c.ClientKind)
		assert.Equal(t, []string{"https://app.example.com/callback", "http://127.0.0.1/callback"}, c.RedirectURIs)
	})

	t.Run("disallowed_redirect", func(t *testing.T) {
		var calls atomic.Int32
		rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			resp := makeJSONResp(http.StatusFound, "application/json", "", nil)
			resp.Header.Set("Location", "https://other.example.com/oauth/client.json")
			return resp, nil
		})))
		svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)

		c, ok := svc.ResolveClient(context.Background(), clientURL)
		assert.False(t, ok)
		assert.Nil(t, c)
		assert.Equal(t, int32(1), calls.Load(), "redirect must not be followed")
	})

	t.Run("oversized_body_rejected", func(t *testing.T) {
		oversized, _ := json.Marshal(map[string]any{
			"client_id":                  clientURL,
			"client_name":                strings.Repeat("a", 65<<10),
			"redirect_uris":              []string{"https://app.example.com/cb"},
			"token_endpoint_auth_method": "none",
		})
		require.Greater(t, len(oversized), 64<<10)
		rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return makeJSONResp(http.StatusOK, "application/json", "", oversized), nil
		})))
		svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)

		c, ok := svc.ResolveClient(context.Background(), clientURL)
		assert.False(t, ok)
		assert.Nil(t, c)
	})

	t.Run("non_json_content_type_rejected", func(t *testing.T) {
		for _, ct := range []string{"text/html", "text/plain", ""} {
			rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeJSONResp(http.StatusOK, ct, "", validDoc), nil
			})))
			svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)
			c, ok := svc.ResolveClient(context.Background(), clientURL)
			assert.False(t, ok, "content-type %q must be rejected", ct)
			assert.Nil(t, c)
		}
	})

	t.Run("mismatched_client_id_rejected", func(t *testing.T) {
		mismatched, _ := json.Marshal(map[string]any{
			"client_id":                  "https://app.example.com/oauth/other.json",
			"client_name":                "Spoof",
			"redirect_uris":              []string{"https://app.example.com/cb"},
			"token_endpoint_auth_method": "none",
		})
		rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return makeJSONResp(http.StatusOK, "application/json", "", mismatched), nil
		})))
		svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)
		c, ok := svc.ResolveClient(context.Background(), clientURL)
		assert.False(t, ok)
		assert.Nil(t, c)
	})

	t.Run("confidential_auth_method_rejected", func(t *testing.T) {
		for _, method := range []string{"", "client_secret_basic", "client_secret_post", "private_key_jwt"} {
			badDoc, _ := json.Marshal(map[string]any{
				"client_id":                  clientURL,
				"redirect_uris":              []string{"https://app.example.com/cb"},
				"token_endpoint_auth_method": method,
			})
			rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeJSONResp(http.StatusOK, "application/json", "", badDoc), nil
			})))
			svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)
			c, ok := svc.ResolveClient(context.Background(), clientURL)
			assert.False(t, ok, "auth method %q must be rejected", method)
			assert.Nil(t, c)
		}
	})

	t.Run("invalid_redirect_uris_rejected", func(t *testing.T) {
		badURISets := [][]string{
			{},
			{"http://evil.example/cb"},
			{"https://app.example.com/cb#frag"},
			{"https://user@app.example.com/cb"},
		}
		for _, uris := range badURISets {
			badDoc, _ := json.Marshal(map[string]any{
				"client_id":                  clientURL,
				"redirect_uris":              uris,
				"token_endpoint_auth_method": "none",
			})
			rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return makeJSONResp(http.StatusOK, "application/json", "", badDoc), nil
			})))
			svc := mcpoauth.NewWithRuntime(&fakeDeps{now: time.Now().UTC()}, rt)
			c, ok := svc.ResolveClient(context.Background(), clientURL)
			assert.False(t, ok, "redirect_uris %v must be rejected", uris)
			assert.Nil(t, c)
		}
	})
}

func TestCIMD_LRUCacheHitTTLEviction(t *testing.T) {
	baseTime := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	deps := &fakeDeps{now: baseTime}

	var fetchCounts atomic.Int32
	cacheControlByURL := map[string]string{
		"https://a.example.com/c.json": "max-age=5",     // clamps up to 1m
		"https://b.example.com/c.json": "max-age=86400", // clamps down to 1h
		"https://c.example.com/c.json": "max-age=300",   // stays 5m
	}

	rt := mcpoauth.NewRuntime(
		mcpoauth.WithCIMDCacheSize(2),
		mcpoauth.WithCIMDTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			fetchCounts.Add(1)
			u := r.URL.String()
			doc, _ := json.Marshal(map[string]any{
				"client_id":                  u,
				"client_name":                u,
				"redirect_uris":              []string{"https://app.example.com/cb"},
				"token_endpoint_auth_method": "none",
			})
			return makeJSONResp(http.StatusOK, "application/json", cacheControlByURL[u], doc), nil
		})),
	)
	svc := mcpoauth.NewWithRuntime(deps, rt)

	// Fetch A (max-age=5 -> clamped to 1m).
	_, ok := svc.ResolveClient(context.Background(), "https://a.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(1), fetchCounts.Load())

	// At +30s, still cached (floor 1m).
	deps.now = baseTime.Add(30 * time.Second)
	_, ok = svc.ResolveClient(context.Background(), "https://a.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(1), fetchCounts.Load())

	// At +61s, A expired -> refetches.
	deps.now = baseTime.Add(61 * time.Second)
	_, ok = svc.ResolveClient(context.Background(), "https://a.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(2), fetchCounts.Load())

	// Fetch B (max-age=86400 -> clamped to 1h). Cache now holds [B, A].
	_, ok = svc.ResolveClient(context.Background(), "https://b.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(3), fetchCounts.Load())

	// Touch A so B becomes LRU. Cache order: [A, B].
	_, ok = svc.ResolveClient(context.Background(), "https://a.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(3), fetchCounts.Load())

	// Fetch C -> evicts B (cache size 2). Cache now holds [C, A].
	_, ok = svc.ResolveClient(context.Background(), "https://c.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(4), fetchCounts.Load())

	// A is still cached; B was evicted and must refetch.
	_, ok = svc.ResolveClient(context.Background(), "https://a.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(4), fetchCounts.Load())

	_, ok = svc.ResolveClient(context.Background(), "https://b.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(5), fetchCounts.Load())

	// Verify B's 1h ceiling clamp: at +59m still cached, at +61m expired.
	bFetchedAt := deps.now
	deps.now = bFetchedAt.Add(59 * time.Minute)
	_, ok = svc.ResolveClient(context.Background(), "https://b.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(5), fetchCounts.Load())

	deps.now = bFetchedAt.Add(61 * time.Minute)
	_, ok = svc.ResolveClient(context.Background(), "https://b.example.com/c.json")
	require.True(t, ok)
	assert.Equal(t, int32(6), fetchCounts.Load())
}

func TestResolveClient_PriorityOrder(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Static client using an https:// URL must win over CIMD fetch.
	staticURL := "https://static.example.com/client.json"
	var cimdCalled atomic.Int32
	rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		cimdCalled.Add(1)
		return makeJSONResp(http.StatusInternalServerError, "application/json", "", nil), nil
	})))

	dcrID := store.MCPOAuthDCRClientPrefix + uuid.NewString()
	exp := now.Add(30 * 24 * time.Hour)
	require.NoError(t, cs.CreateMCPOAuthClient(ctx, &store.MCPOAuthClient{
		ID:           uuid.NewString(),
		ClientID:     dcrID,
		ClientName:   "DCR App",
		RedirectURIs: []string{"https://dcr.example.com/cb"},
		CreatedAt:    now,
		ExpiresAt:    &exp,
	}))

	deps := &fakeDeps{
		st:   cs,
		exps: map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     staticURL,
			ClientName:   "Static Override",
			RedirectURIs: []string{"https://static.example.com/cb"},
		}},
		now: now,
	}
	svc := mcpoauth.NewWithRuntime(deps, rt)

	gotStatic, ok := svc.ResolveClient(ctx, staticURL)
	require.True(t, ok)
	assert.Equal(t, store.MCPOAuthClientKindStatic, gotStatic.ClientKind)
	assert.Equal(t, int32(0), cimdCalled.Load())

	gotDCR, ok := svc.ResolveClient(ctx, dcrID)
	require.True(t, ok)
	assert.Equal(t, store.MCPOAuthClientKindDCR, gotDCR.ClientKind)
	assert.Equal(t, "DCR App", gotDCR.ClientName)
}
