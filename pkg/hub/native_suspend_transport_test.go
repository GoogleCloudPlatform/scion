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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// suspendRecordingBroker is a broker HTTP server that records the path and
// query of every request. Its suspend route answers suspendBody; every other
// route answers 200 with an empty JSON object.
type suspendRecordingBroker struct {
	mu          sync.Mutex
	paths       []string
	queries     []string
	suspendBody string
	server      *httptest.Server
}

func newSuspendRecordingBroker(t *testing.T, suspendBody string) *suspendRecordingBroker {
	t.Helper()
	b := &suspendRecordingBroker{suspendBody: suspendBody}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.paths = append(b.paths, r.Method+" "+r.URL.Path)
		b.queries = append(b.queries, r.URL.RawQuery)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/suspend") {
			_, _ = w.Write([]byte(b.suspendBody))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(b.server.Close)
	return b
}

// lifecycleCalls returns the recorded stop and suspend requests.
func (b *suspendRecordingBroker) lifecycleCalls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, p := range b.paths {
		if strings.HasSuffix(p, "/stop") || strings.HasSuffix(p, "/suspend") {
			out = append(out, p)
		}
	}
	return out
}

// lastQuery returns the query of the last stop or suspend request.
func (b *suspendRecordingBroker) lastQuery() url.Values {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.paths) - 1; i >= 0; i-- {
		if strings.HasSuffix(b.paths[i], "/stop") || strings.HasSuffix(b.paths[i], "/suspend") {
			q, _ := url.ParseQuery(b.queries[i])
			return q
		}
	}
	return nil
}

func TestNativeSuspend_ParseOutcome(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"native", `{"suspendMode":"native"}`, suspendModeNative},
		{"explicit stop", `{"suspendMode":"stop"}`, suspendModeStop},
		{"missing mode", `{}`, suspendModeStop},
		{"stop response shape", `{"agent":{"id":"a1"}}`, suspendModeStop},
		{"empty body", ``, suspendModeStop},
		{"undecodable body", `not json`, suspendModeStop},
		{"unknown mode", `{"suspendMode":"hibernate"}`, suspendModeStop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseSuspendOutcome([]byte(tc.body)).Mode)
		})
	}
}

func TestNativeSuspend_HTTPClientPostsSuspendRoute(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"native", `{"suspendMode":"native"}`, suspendModeNative},
		{"older broker", `{}`, suspendModeStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSuspendRecordingBroker(t, tc.body)
			c := NewHTTPRuntimeBrokerClient()
			got, err := c.SuspendAgent(context.Background(), "broker-1", b.server.URL+"/", "agent one", "project-1", "run-1")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Mode)
			assert.Equal(t, []string{"POST /api/v1/agents/agent one/suspend"}, b.lifecycleCalls())
			q := b.lastQuery()
			assert.Equal(t, "project-1", q.Get("projectId"))
			assert.Equal(t, "run-1", q.Get("runId"))
		})
	}
}

func TestNativeSuspend_HTTPClientError(t *testing.T) {
	t.Run("500 broker error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		got, err := NewHTTPRuntimeBrokerClient().SuspendAgent(context.Background(), "broker-1", srv.URL, "a1", "p1", "")
		require.Error(t, err)
		var se *brokerStatusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, http.StatusInternalServerError, se.StatusCode)
		assert.Equal(t, suspendModeStop, got.Mode)
	})

	t.Run("run mismatch 404 maps to ErrStopRunNotFound", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"` + api.BrokerErrorCodeRunMismatch + `","message":"mismatch","details":{"runId":"run-1","currentRunId":"run-2"}}}`))
		}))
		t.Cleanup(srv.Close)
		got, err := NewHTTPRuntimeBrokerClient().SuspendAgent(context.Background(), "broker-1", srv.URL, "a1", "p1", "run-1")
		require.ErrorIs(t, err, ErrStopRunNotFound)
		assert.Equal(t, suspendModeStop, got.Mode)
	})
}

func TestNativeSuspend_ControlChannelPostsSuspendRoute(t *testing.T) {
	tunnel := &mockControlChannelTunnel{connected: true, body: []byte(`{"suspendMode":"native"}`)}
	c := &ControlChannelBrokerClient{manager: tunnel, signer: &mockBrokerSigner{}}
	got, err := c.SuspendAgent(context.Background(), "broker-1", "", "a1", "project-1", "run-1")
	require.NoError(t, err)
	assert.Equal(t, suspendModeNative, got.Mode)
	require.NotNil(t, tunnel.lastRequest)
	assert.Equal(t, http.MethodPost, tunnel.lastRequest.Method)
	assert.Equal(t, "/api/v1/agents/a1/suspend", tunnel.lastRequest.Path)
	q, err := url.ParseQuery(tunnel.lastRequest.Query)
	require.NoError(t, err)
	assert.Equal(t, "project-1", q.Get("projectId"))
	assert.Equal(t, "run-1", q.Get("runId"))

	// A broker answering as for a stop (no body) is a stop.
	tunnel.body = nil
	got, err = c.SuspendAgent(context.Background(), "broker-1", "", "a1", "project-1", "")
	require.NoError(t, err)
	assert.Equal(t, suspendModeStop, got.Mode)

	// Run mismatch 404 maps to ErrStopRunNotFound.
	tunnel.status = http.StatusNotFound
	tunnel.body = []byte(`{"error":{"code":"` + api.BrokerErrorCodeRunMismatch + `","message":"mismatch","details":{"runId":"run-1","currentRunId":"run-2"}}}`)
	got, err = c.SuspendAgent(context.Background(), "broker-1", "", "a1", "project-1", "run-1")
	require.ErrorIs(t, err, ErrStopRunNotFound)
	assert.Equal(t, suspendModeStop, got.Mode)
}

type scriptedControlChannelTunnel struct {
	mu       sync.Mutex
	requests []*wsprotocol.RequestEnvelope
	replies  []struct {
		status int
		body   []byte
	}
}

func (m *scriptedControlChannelTunnel) IsConnected(string) bool { return true }

func (m *scriptedControlChannelTunnel) TunnelRequest(_ context.Context, _ string, req *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := len(m.requests)
	m.requests = append(m.requests, req)
	status := http.StatusOK
	var body []byte
	if idx < len(m.replies) {
		status = m.replies[idx].status
		body = m.replies[idx].body
	}
	return wsprotocol.NewResponseEnvelope(req.RequestID, status, nil, body), nil
}

// TestNativeSuspend_LegacyBrokerFallbackAndRunMismatchNoFallback (F4) verifies
// that both HTTP and ControlChannel transports fall back to POST /stop when an
// older broker rejects /suspend with 404 (not_found), 405, or 501, while NEVER
// falling back on a 404 run_mismatch response.
func TestNativeSuspend_LegacyBrokerFallbackAndRunMismatchNoFallback(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run("HTTP fallback "+http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/suspend") {
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Action not found"}}`))
					return
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"message":"Stop operation accepted"}`))
			}))
			t.Cleanup(srv.Close)

			got, err := NewHTTPRuntimeBrokerClient().SuspendAgent(context.Background(), "broker-1", srv.URL, "a1", "proj-1", "run-1")
			require.NoError(t, err)
			assert.Equal(t, suspendModeStop, got.Mode)
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, calls, 2)
			assert.True(t, strings.HasPrefix(calls[0], "POST /api/v1/agents/a1/suspend?"))
			assert.True(t, strings.HasPrefix(calls[1], "POST /api/v1/agents/a1/stop?"))
			assert.Contains(t, calls[1], "projectId=proj-1")
			assert.Contains(t, calls[1], "runId=run-1")
		})

		t.Run("ControlChannel fallback "+http.StatusText(status), func(t *testing.T) {
			tunnel := &scriptedControlChannelTunnel{
				replies: []struct {
					status int
					body   []byte
				}{
					{status: status, body: []byte(`{"error":{"code":"not_found","message":"Action not found"}}`)},
					{status: http.StatusAccepted, body: []byte(`{"message":"Stop operation accepted"}`)},
				},
			}
			c := &ControlChannelBrokerClient{manager: tunnel, signer: &mockBrokerSigner{}}
			got, err := c.SuspendAgent(context.Background(), "broker-1", "", "a1", "proj-1", "run-1")
			require.NoError(t, err)
			assert.Equal(t, suspendModeStop, got.Mode)
			require.Len(t, tunnel.requests, 2)
			assert.Equal(t, "/api/v1/agents/a1/suspend", tunnel.requests[0].Path)
			assert.Equal(t, "/api/v1/agents/a1/stop", tunnel.requests[1].Path)
			assert.Contains(t, tunnel.requests[1].Query, "projectId=proj-1")
			assert.Contains(t, tunnel.requests[1].Query, "runId=run-1")
		})
	}

	t.Run("HTTP 404 run_mismatch never falls back to stop", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"` + api.BrokerErrorCodeRunMismatch + `","message":"mismatch","details":{"runId":"run-1","currentRunId":"run-2"}}}`))
		}))
		t.Cleanup(srv.Close)

		_, err := NewHTTPRuntimeBrokerClient().SuspendAgent(context.Background(), "broker-1", srv.URL, "a1", "proj-1", "run-1")
		require.ErrorIs(t, err, ErrStopRunNotFound)
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"/api/v1/agents/a1/suspend"}, paths)
	})

	t.Run("ControlChannel 404 run_mismatch never falls back to stop", func(t *testing.T) {
		tunnel := &scriptedControlChannelTunnel{
			replies: []struct {
				status int
				body   []byte
			}{
				{
					status: http.StatusNotFound,
					body:   []byte(`{"error":{"code":"` + api.BrokerErrorCodeRunMismatch + `","message":"mismatch","details":{"runId":"run-1","currentRunId":"run-2"}}}`),
				},
			},
		}
		c := &ControlChannelBrokerClient{manager: tunnel, signer: &mockBrokerSigner{}}
		_, err := c.SuspendAgent(context.Background(), "broker-1", "", "a1", "proj-1", "run-1")
		require.ErrorIs(t, err, ErrStopRunNotFound)
		require.Len(t, tunnel.requests, 1)
		assert.Equal(t, "/api/v1/agents/a1/suspend", tunnel.requests[0].Path)
	})
}
