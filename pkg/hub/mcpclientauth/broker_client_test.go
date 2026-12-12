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

package mcpclientauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubHTTPDeps struct {
	validateErr error
	signErr     error
	signed      bool
	doFn        func(req *http.Request) (*http.Response, error)
}

func (d *stubHTTPDeps) ValidateEndpoint(_, _ string) error { return d.validateErr }
func (d *stubHTTPDeps) WithRecordedRuntimeURL(_ context.Context, endpoint string) string {
	return endpoint + "&recorded=1"
}
func (d *stubHTTPDeps) SignRequest(_ context.Context, req *http.Request, brokerID string) error {
	d.signed = true
	if d.signErr != nil {
		return d.signErr
	}
	req.Header.Set("X-Test-Broker", brokerID)
	return nil
}
func (d *stubHTTPDeps) DoKeysRequest(req *http.Request) (*http.Response, error) {
	return d.doFn(req)
}

func jsonResponse(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(bytes.NewReader(b)),
		Header:     make(http.Header),
	}
}

func TestHTTPBrokerClient_AllOperationsAndSecurityInvariants(t *testing.T) {
	ctx := context.Background()
	binding := mcpauth.BrokerBinding{
		HubID:           "hub-1",
		ProjectID:       "proj/1",
		AgentID:         "agent-1",
		ContainerID:     "cid-1",
		AgentRunID:      "run-1",
		AgentGeneration: 3,
		ConfigSHA256:    "sha-abc",
		ProcessNonce:    "nonce-1",
		ServerName:      "auth-probe",
	}

	var lastReq *http.Request
	deps := &stubHTTPDeps{
		doFn: func(req *http.Request) (*http.Response, error) {
			lastReq = req
			// Replay protection: GetBody must be nil on every credential-path request.
			assert.Nil(t, req.GetBody, "GetBody must be cleared on MCP auth HTTP requests")
			assert.Equal(t, "broker-1", req.Header.Get("X-Test-Broker"))
			if strings.HasSuffix(req.URL.Path, "/authorization-link") {
				return jsonResponse(http.StatusOK, mcpauth.AuthorizationLinkResponse{
					URL: "https://auth.example.com/authorize?state=xyz",
				}), nil
			}
			return jsonResponse(http.StatusOK, mcpauth.BrokerAttemptReceipt{
				AttemptID:    "att/1",
				ProcessNonce: "nonce-1",
				State:        mcpauth.StateAwaitingAuthorization,
				EventSeq:     2,
			}), nil
		},
	}
	client := NewHTTPBrokerClient(deps)

	// Start
	rec, err := client.StartMCPAuthAttempt(ctx, "broker-1", "https://broker.local/", "slug/with space", mcpauth.BrokerStartRequest{
		Binding:  binding,
		Mode:     mcpauth.ModeLogin,
		Deadline: time.Now().Add(time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), rec.EventSeq)
	assert.Equal(t, http.MethodPost, lastReq.Method)
	assert.Equal(t, "/api/v1/agents/slug%2Fwith%20space/mcp-auth/attempts", lastReq.URL.EscapedPath())
	assert.Equal(t, "application/json", lastReq.Header.Get("Content-Type"))
	assert.Contains(t, lastReq.URL.RawQuery, "projectId="+url.QueryEscape("proj/1"))
	assert.Contains(t, lastReq.URL.RawQuery, "recorded=1")

	// Get
	rec, err = client.GetMCPAuthAttempt(ctx, "broker-1", "https://broker.local", "agent-slug", "att/1", binding)
	require.NoError(t, err)
	assert.Equal(t, "att/1", rec.AttemptID)
	assert.Equal(t, http.MethodGet, lastReq.Method)
	assert.Equal(t, "/api/v1/agents/agent-slug/mcp-auth/attempts/att%2F1", lastReq.URL.EscapedPath())
	assert.Empty(t, lastReq.Header.Get("Content-Type"))
	q := lastReq.URL.Query()
	assert.Equal(t, "hub-1", q.Get("hubId"))
	assert.Equal(t, "proj/1", q.Get("projectId"))
	assert.Equal(t, "agent-1", q.Get("agentId"))
	assert.Equal(t, "cid-1", q.Get("containerId"))
	assert.Equal(t, "run-1", q.Get("agentRunId"))
	assert.Equal(t, "3", q.Get("agentGeneration"))
	assert.Equal(t, "sha-abc", q.Get("configSha256"))
	assert.Equal(t, "nonce-1", q.Get("processNonce"))
	assert.Equal(t, "auth-probe", q.Get("serverName"))

	// Authorization link
	link, err := client.GetMCPAuthAuthorizationLink(ctx, "broker-1", "https://broker.local", "agent-slug", "att/1", mcpauth.BrokerAuthLinkRequest{
		Binding: binding,
	})
	require.NoError(t, err)
	assert.Equal(t, "https://auth.example.com/authorize?state=xyz", link.URL)
	assert.Equal(t, http.MethodPost, lastReq.Method)
	assert.Equal(t, "/api/v1/agents/agent-slug/mcp-auth/attempts/att%2F1/authorization-link", lastReq.URL.EscapedPath())

	// Check
	_, err = client.CheckMCPAuthAttempt(ctx, "broker-1", "https://broker.local", "agent-slug", "att/1", mcpauth.BrokerCheckRequest{
		Binding: binding,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, lastReq.Method)
	assert.Equal(t, "/api/v1/agents/agent-slug/mcp-auth/attempts/att%2F1/check", lastReq.URL.EscapedPath())

	// Cancel
	_, err = client.CancelMCPAuthAttempt(ctx, "broker-1", "https://broker.local", "agent-slug", "att/1", mcpauth.BrokerCancelRequest{
		Binding: binding,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, lastReq.Method)
	assert.Equal(t, "/api/v1/agents/agent-slug/mcp-auth/attempts/att%2F1", lastReq.URL.EscapedPath())
}

func TestHTTPBrokerClient_ErrorsAndResponseCap(t *testing.T) {
	ctx := context.Background()

	t.Run("missing endpoint", func(t *testing.T) {
		client := NewHTTPBrokerClient(&stubHTTPDeps{})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no HTTP endpoint configured")
	})

	t.Run("endpoint transport policy error", func(t *testing.T) {
		client := NewHTTPBrokerClient(&stubHTTPDeps{validateErr: errors.New("plain http rejected")})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "http://broker.remote", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "plain http rejected")
	})

	t.Run("sign error", func(t *testing.T) {
		client := NewHTTPBrokerClient(&stubHTTPDeps{signErr: errors.New("hmac failed")})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "https://broker.remote", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sign mcp-auth request")
	})

	t.Run("oversized response rejected", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), MaxBrokerResponseBytes+1)
		client := NewHTTPBrokerClient(&stubHTTPDeps{
			doFn: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(oversized)),
					Header:     make(http.Header),
				}, nil
			},
		})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "https://broker.remote", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded")
	})

	t.Run("404 maps to ErrUnsupportedRuntime", func(t *testing.T) {
		client := NewHTTPBrokerClient(&stubHTTPDeps{
			doFn: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("404 page not found")),
					Header:     make(http.Header),
				}, nil
			},
		})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "https://broker.remote", "slug", "att-1", mcpauth.BrokerBinding{})
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, mcpauth.ErrUnsupportedRuntime, be.ErrorCode)
		assert.Equal(t, http.StatusUnprocessableEntity, be.StatusCode)
	})

	t.Run("structured broker error preserved", func(t *testing.T) {
		client := NewHTTPBrokerClient(&stubHTTPDeps{
			doFn: func(_ *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusGone, mcpauth.BrokerError{
					ErrorCode: mcpauth.ErrSessionLost,
					Message:   "session gone",
				}), nil
			},
		})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "https://broker.remote", "slug", "att-1", mcpauth.BrokerBinding{})
		var be *mcpauth.BrokerError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, mcpauth.ErrSessionLost, be.ErrorCode)
		assert.Equal(t, http.StatusGone, be.StatusCode)
		assert.Equal(t, "session gone", be.Message)
	})
}

type stubTunnelDeps struct {
	connected    bool
	bodySizeErr  error
	headerErr    error
	tunnelResp   *wsprotocol.ResponseEnvelope
	tunnelErr    error
	lastEnvelope *wsprotocol.RequestEnvelope
}

func (d *stubTunnelDeps) IsConnected(_ string) bool { return d.connected }
func (d *stubTunnelDeps) WithRecordedRuntimeQuery(_ context.Context, query string) string {
	if query == "" {
		return "recorded=1"
	}
	return query + "&recorded=1"
}
func (d *stubTunnelDeps) CheckBodySize(_, _ string, _ []byte) error { return d.bodySizeErr }
func (d *stubTunnelDeps) BuildRequestHeaders(_ context.Context, brokerID, _, _, _ string, _ []byte) (map[string]string, error) {
	if d.headerErr != nil {
		return nil, d.headerErr
	}
	return map[string]string{"X-Signed-Broker": brokerID}, nil
}
func (d *stubTunnelDeps) TunnelRequest(_ context.Context, _ string, env *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	d.lastEnvelope = env
	return d.tunnelResp, d.tunnelErr
}

func TestTunnelBrokerClient_BehaviorAndCaps(t *testing.T) {
	ctx := context.Background()

	t.Run("disconnected broker fails", func(t *testing.T) {
		client := NewTunnelBrokerClient(&stubTunnelDeps{connected: false})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not connected via control channel")
	})

	t.Run("oversized request body fails check", func(t *testing.T) {
		client := NewTunnelBrokerClient(&stubTunnelDeps{
			connected:   true,
			bodySizeErr: errors.New("body too large"),
		})
		_, err := client.StartMCPAuthAttempt(ctx, "b-1", "", "slug", mcpauth.BrokerStartRequest{
			Binding: mcpauth.BrokerBinding{ProjectID: "p-1"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "body too large")
	})

	t.Run("oversized tunnel response rejected", func(t *testing.T) {
		client := NewTunnelBrokerClient(&stubTunnelDeps{
			connected: true,
			tunnelResp: &wsprotocol.ResponseEnvelope{
				StatusCode: http.StatusOK,
				Body:       bytes.Repeat([]byte("x"), MaxBrokerResponseBytes+1),
			},
		})
		_, err := client.GetMCPAuthAttempt(ctx, "b-1", "", "slug", "att-1", mcpauth.BrokerBinding{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeded")
	})

	t.Run("successful tunnel request preserves envelope", func(t *testing.T) {
		body, _ := json.Marshal(mcpauth.BrokerAttemptReceipt{
			AttemptID: "att-1",
			State:     mcpauth.StateChecking,
			EventSeq:  4,
		})
		deps := &stubTunnelDeps{
			connected: true,
			tunnelResp: &wsprotocol.ResponseEnvelope{
				StatusCode: http.StatusOK,
				Body:       body,
			},
		}
		client := NewTunnelBrokerClient(deps)
		rec, err := client.CheckMCPAuthAttempt(ctx, "b-1", "", "slug", "att-1", mcpauth.BrokerCheckRequest{
			Binding: mcpauth.BrokerBinding{ProjectID: "p-1"},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(4), rec.EventSeq)
		require.NotNil(t, deps.lastEnvelope)
		assert.Equal(t, http.MethodPost, deps.lastEnvelope.Method)
		assert.Equal(t, "/api/v1/agents/slug/mcp-auth/attempts/att-1/check", deps.lastEnvelope.Path)
		assert.Equal(t, "projectId=p-1&recorded=1", deps.lastEnvelope.Query)
		assert.Equal(t, "b-1", deps.lastEnvelope.Headers["X-Signed-Broker"])
	})
}
