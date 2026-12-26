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

package hub

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestImportGitHubClient_RefusesUnmockedNonLoopback verifies that a test server
// without a configured fake GitHub client or mock transport fails fast with a
// clear hermetic-guard error instead of reaching live api.github.com.
func TestImportGitHubClient_RefusesUnmockedNonLoopback(t *testing.T) {
	// Ensure no mock transport is installed on http.DefaultClient, and replace
	// http.DefaultTransport with a failing spy so we can prove the request is
	// refused before ever reaching the network layer.
	origClientTransport := http.DefaultClient.Transport
	http.DefaultClient.Transport = nil
	t.Cleanup(func() { http.DefaultClient.Transport = origClientTransport })

	var reachedTransport atomic.Bool
	origDefaultTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reachedTransport.Store(true)
		return nil, errors.New("network blocked in test: attempted dial to " + req.URL.Host)
	})
	t.Cleanup(func() { http.DefaultTransport = origDefaultTransport })

	srv, _ := testServer(t)
	client := srv.getImportGitHubClient(githubfetch.ImportHostedLimits())

	_, _, err := client.ResolveRef(
		context.Background(),
		githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main"},
		githubfetch.Credential{},
	)
	require.Error(t, err)
	assert.False(t, reachedTransport.Load(), "unmocked GitHub request must not reach http.DefaultTransport")
	assert.ErrorIs(t, err, errHermeticTestNetworkBlocked)
	assert.Contains(t, err.Error(), "hermetic test guard")
	assert.Contains(t, err.Error(), "non-loopback")
}

// TestDefaultGitHubDoers_RefuseUnmockedNonLoopback verifies that the default
// skill and template/drift GitHub doers also refuse non-loopback hosts in
// tests rather than dialing live api.github.com.
func TestDefaultGitHubDoers_RefuseUnmockedNonLoopback(t *testing.T) {
	srv, _ := testServer(t)
	ep := githubfetch.DefaultEndpoint()
	req := githubfetch.Request{URL: "https://api.github.com/repos/acme/repo/commits/main"}

	_, err := srv.skillGitHubDoerForEndpoint(ep).Open(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hermetic test guard")
	assert.Contains(t, err.Error(), "non-loopback")

	_, err = srv.newTemplateGitHubDoer(ep, githubfetch.ImportHostedLimits()).Open(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hermetic test guard")
	assert.Contains(t, err.Error(), "non-loopback")
}

// TestImportGitHubClient_CooldownIsolatedPerServer verifies that a 429 rate
// limit recorded by one test server does not poison another test server's
// GitHub client cooldown, while still taking effect on the originating server.
func TestImportGitHubClient_CooldownIsolatedPerServer(t *testing.T) {
	const wantSHA = "1111111111111111111111111111111111111111"

	srv1, _ := testServer(t)
	srv2, _ := testServer(t)

	var returnRateLimit atomic.Bool
	returnRateLimit.Store(true)
	var transportCalls atomic.Int32

	origTransport := http.DefaultClient.Transport
	t.Cleanup(func() { http.DefaultClient.Transport = origTransport })
	http.DefaultClient.Transport = &mockRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "api.github.com" {
				transportCalls.Add(1)
			}
			if returnRateLimit.Load() {
				hdr := make(http.Header)
				hdr.Set("Retry-After", "60")
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader(`{"message":"API rate limit exceeded"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(wantSHA)),
			}, nil
		},
	}

	src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main"}
	lim := githubfetch.ImportHostedLimits()

	// 1. srv1 hits a 429, recording an anonymous cooldown on srv1.
	_, _, err := srv1.getImportGitHubClient(lim).ResolveRef(context.Background(), src, githubfetch.Credential{})
	require.Error(t, err)
	var ghe *githubfetch.Error
	require.ErrorAs(t, err, &ghe)
	assert.Equal(t, githubfetch.KindRateLimited, ghe.Kind)

	// 2. Subsequent requests would succeed if allowed through the transport.
	returnRateLimit.Store(false)
	callsAfterRateLimit := transportCalls.Load()

	// 3. srv2 must NOT see srv1's cooldown.
	resolved, _, err := srv2.getImportGitHubClient(lim).ResolveRef(context.Background(), src, githubfetch.Credential{})
	require.NoError(t, err, "cooldown from srv1 must not leak to srv2")
	assert.Equal(t, wantSHA, resolved.CommitSHA)
	assert.Greater(t, transportCalls.Load(), callsAfterRateLimit, "srv2 must have reached the mock transport")

	// 4. srv1 itself still honors its own active cooldown without hitting transport.
	callsBeforeSrv1Retry := transportCalls.Load()
	_, _, err = srv1.getImportGitHubClient(lim).ResolveRef(context.Background(), src, githubfetch.Credential{})
	require.Error(t, err)
	require.ErrorAs(t, err, &ghe)
	assert.Equal(t, githubfetch.KindRateLimited, ghe.Kind)
	assert.Equal(t, callsBeforeSrv1Retry, transportCalls.Load(), "srv1 should short-circuit on its own cooldown")
}
