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

package telegram

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingTransport struct {
	rt    http.RoundTripper
	calls int
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	return c.rt.RoundTrip(r)
}

func newRestartTestClient(t *testing.T, handler http.HandlerFunc) (*httpHubClient, *countingTransport) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tr := &countingTransport{rt: http.DefaultTransport}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	c := NewHTTPHubClient(srv.URL, key, "broker-1", &http.Client{Transport: tr}).(*httpHubClient)
	return c, tr
}

func TestHTTPHubClient_RestartAgent_RequestShape(t *testing.T) {
	var got *http.Request
	c, tr := newRestartTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"agent":{"id":"a/1"}}`))
	})

	warnings, err := c.RestartAgent(context.Background(), "proj/1", "a/1", "user:alice@example.com")

	require.NoError(t, err)
	assert.Empty(t, warnings)
	require.NotNil(t, got)
	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "/api/v1/projects/proj%2F1/agents/a%2F1/restart", got.URL.EscapedPath())
	assert.Equal(t, "user:alice@example.com", got.Header.Get("X-Scion-On-Behalf-Of"))
	assert.Equal(t, "broker-1", got.Header.Get("X-Scion-Broker-ID"))
	assert.NotEmpty(t, got.Header.Get("X-Scion-Signature"))
	assert.Contains(t, strings.ToLower(got.Header.Get("X-Scion-Signed-Headers")), "x-scion-on-behalf-of")
	assert.Equal(t, 1, tr.calls, "custom transport must be used")
}

func TestHTTPHubClient_RestartAgent_Warnings(t *testing.T) {
	c, _ := newRestartTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"warnings":["agent is launching; restart not performed"]}`))
	})

	warnings, err := c.RestartAgent(context.Background(), "p", "a", "user:alice@example.com")

	require.NoError(t, err)
	assert.Equal(t, []string{"agent is launching; restart not performed"}, warnings)
}

func TestHTTPHubClient_RestartAgent_EmptyBodyIsSuccess(t *testing.T) {
	c, _ := newRestartTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	warnings, err := c.RestartAgent(context.Background(), "p", "a", "user:alice@example.com")

	require.NoError(t, err)
	assert.Empty(t, warnings)
}

func TestHTTPHubClient_RestartAgent_HubError(t *testing.T) {
	c, _ := newRestartTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"nope"}}`))
	})

	_, err := c.RestartAgent(context.Background(), "p", "a", "user:alice@example.com")

	var he *HubError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, 403, he.StatusCode)
	assert.Equal(t, "forbidden", he.Code)
	assert.Equal(t, "nope", he.Message)
}

func TestParseRestartArgs(t *testing.T) {
	cases := []struct {
		in             string
		group          bool
		project, agent string
		ok             bool
	}{
		{"/restart stale", true, "", "stale", true},
		{"/restart", true, "", "", false},
		{"/restart alpha stale", true, "", "", false},
		{"/restart alpha stale", false, "alpha", "stale", true},
		{"/restart@scion_bot alpha stale", false, "alpha", "stale", true},
		{"/restart stale", false, "", "", false},
	}
	for _, c := range cases {
		project, agent, ok := parseRestartArgs(c.in, c.group)
		if project != c.project || agent != c.agent || ok != c.ok {
			t.Errorf("parseRestartArgs(%q, %v) = %q, %q, %v", c.in, c.group, project, agent, ok)
		}
	}
}
