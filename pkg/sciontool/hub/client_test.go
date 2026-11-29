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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(b bool) *bool { return &b }

// makeJWTWithExpiry builds an unsigned JWT-shaped token whose payload carries the
// given expiry. ParseTokenExpiry only base64-decodes the payload (it does not
// verify the signature), so this is enough to drive the refresh loop's
// expiry-tracking logic in tests.
func makeJWTWithExpiry(t *testing.T, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadJSON, err := json.Marshal(struct {
		Exp int64 `json:"exp"`
	}{Exp: exp.Unix()})
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(payloadJSON)
	return header + "." + payload + ".sig"
}

// scrubHubEnv clears all Hub-related environment variables for the
// duration of the test, preventing accidental communication with a
// real Hub when tests run inside an agent container. See issue #123.
func scrubHubEnv(t *testing.T) {
	t.Helper()
	testutil.ScrubHubEnv(t)
	t.Cleanup(SetHubTestSandboxed())
}

func TestNewClient_FromEnvironment(t *testing.T) {
	// Clear Hub env vars to prevent leakage from the container (issue #123).
	scrubHubEnv(t)

	t.Run("missing env vars returns nil", func(t *testing.T) {
		scrubHubEnv(t)
		client := NewClient()
		assert.Nil(t, client)
	})

	t.Run("missing token returns nil", func(t *testing.T) {
		scrubHubEnv(t)
		t.Setenv(EnvHubURL, "http://hub.example.com")
		client := NewClient()
		assert.Nil(t, client)
	})

	t.Run("missing agentID returns nil", func(t *testing.T) {
		scrubHubEnv(t)
		t.Setenv(EnvHubEndpoint, "http://hub.example.com")
		t.Setenv(EnvHubToken, "test-token")
		client := NewClient()
		assert.Nil(t, client, "should not create client without agent ID (local agent scenario)")
	})

	t.Run("with all env vars returns client", func(t *testing.T) {
		scrubHubEnv(t)
		t.Setenv(EnvHubURL, "http://hub.example.com")
		t.Setenv(EnvHubToken, "test-token")
		t.Setenv(EnvAgentID, "agent-123")

		client := NewClient()
		require.NotNil(t, client)
		assert.True(t, client.IsConfigured())
	})

	t.Run("prefers SCION_HUB_ENDPOINT over SCION_HUB_URL", func(t *testing.T) {
		scrubHubEnv(t)
		t.Setenv(EnvHubEndpoint, "http://endpoint.example.com")
		t.Setenv(EnvHubURL, "http://url.example.com")
		t.Setenv(EnvHubToken, "test-token")
		t.Setenv(EnvAgentID, "agent-123")

		client := NewClient()
		require.NotNil(t, client)
		assert.Equal(t, "http://endpoint.example.com", client.hubURL)
	})

	t.Run("falls back to SCION_HUB_URL when SCION_HUB_ENDPOINT not set", func(t *testing.T) {
		scrubHubEnv(t)
		t.Setenv(EnvHubURL, "http://url.example.com")
		t.Setenv(EnvHubToken, "test-token")
		t.Setenv(EnvAgentID, "agent-123")

		client := NewClient()
		require.NotNil(t, client)
		assert.Equal(t, "http://url.example.com", client.hubURL)
	})
}

func TestNewClientWithConfig(t *testing.T) {
	client := NewClientWithConfig("http://hub.example.com", "test-token", "agent-123")

	require.NotNil(t, client)
	assert.True(t, client.IsConfigured())
}

func TestClient_IsConfigured(t *testing.T) {
	t.Run("nil client", func(t *testing.T) {
		var c *Client
		assert.False(t, c.IsConfigured())
	})

	t.Run("empty client", func(t *testing.T) {
		c := &Client{}
		assert.False(t, c.IsConfigured())
	})

	t.Run("missing agentID", func(t *testing.T) {
		c := NewClientWithConfig("http://hub.example.com", "token", "")
		assert.False(t, c.IsConfigured())
	})

	t.Run("missing token", func(t *testing.T) {
		c := NewClientWithConfig("http://hub.example.com", "", "agent-123")
		assert.False(t, c.IsConfigured())
	})

	t.Run("missing hubURL", func(t *testing.T) {
		c := NewClientWithConfig("", "token", "agent-123")
		assert.False(t, c.IsConfigured())
	})

	t.Run("all fields set", func(t *testing.T) {
		c := NewClientWithConfig("http://hub.example.com", "token", "agent-123")
		assert.True(t, c.IsConfigured())
	})
}

func TestClient_UpdateStatus(t *testing.T) {
	// Create a test server
	var receivedStatus StatusUpdate
	var receivedToken string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check request
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/agents/agent-123/status", r.URL.Path)
		receivedToken = r.Header.Get("X-Scion-Agent-Token")

		// Parse body
		err := json.NewDecoder(r.Body).Decode(&receivedStatus)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")

	err := client.UpdateStatus(context.Background(), StatusUpdate{
		Phase:    state.PhaseRunning,
		Activity: state.ActivityWorking,
		Status:   "working",
		Message:  "test message",
	})

	require.NoError(t, err)
	assert.Equal(t, "test-token", receivedToken)
	assert.Equal(t, state.PhaseRunning, receivedStatus.Phase)
	assert.Equal(t, state.ActivityWorking, receivedStatus.Activity)
	assert.Equal(t, "working", receivedStatus.Status)
	assert.Equal(t, "test message", receivedStatus.Message)
}

func TestStatusUpdate_ExitReasonJSON(t *testing.T) {
	raw, err := json.Marshal(StatusUpdate{Phase: state.PhaseStopped, ExitReason: "signaled"})
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"exitReason":"signaled"`)
	var back StatusUpdate
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, "signaled", back.ExitReason)

	raw, err = json.Marshal(StatusUpdate{Phase: state.PhaseStopped})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "exitReason", "an empty reason is omitted")
}

func TestClient_UpdateStatus_Errors(t *testing.T) {
	t.Run("not configured", func(t *testing.T) {
		client := &Client{}
		err := client.UpdateStatus(context.Background(), StatusUpdate{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("no agent ID", func(t *testing.T) {
		client := NewClientWithConfig("http://hub.example.com", "test-token", "")
		err := client.UpdateStatus(context.Background(), StatusUpdate{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("server error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal error"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		err := client.UpdateStatus(context.Background(), StatusUpdate{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "500")
	})
}

func TestClient_ReportState(t *testing.T) {
	var lastPayload map[string]interface{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&lastPayload)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	ctx := context.Background()

	t.Run("running/idle", func(t *testing.T) {
		err := client.ReportState(ctx, state.PhaseRunning, state.ActivityWorking, "ready")
		require.NoError(t, err)
		assert.Equal(t, "running", lastPayload["phase"])
		assert.Equal(t, "working", lastPayload["activity"])
		assert.Equal(t, "working", lastPayload["status"])
		assert.Equal(t, "ready", lastPayload["message"])
	})

	t.Run("stopped", func(t *testing.T) {
		err := client.ReportState(ctx, state.PhaseStopped, "", "session ended")
		require.NoError(t, err)
		assert.Equal(t, "stopped", lastPayload["phase"])
		assert.Equal(t, "stopped", lastPayload["status"])
		assert.Equal(t, "session ended", lastPayload["message"])
	})
}

func TestClient_Heartbeat(t *testing.T) {
	var lastStatus StatusUpdate

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&lastStatus)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	ctx := context.Background()

	err := client.Heartbeat(ctx)
	require.NoError(t, err)
	assert.Equal(t, state.Phase(""), lastStatus.Phase)
	assert.Equal(t, state.Activity(""), lastStatus.Activity)
	assert.True(t, lastStatus.Heartbeat)
}

func TestIsHostedMode(t *testing.T) {
	t.Run("not hosted mode", func(t *testing.T) {
		t.Setenv(EnvAgentMode, "")
		assert.False(t, IsHostedMode())

		t.Setenv(EnvAgentMode, "solo")
		assert.False(t, IsHostedMode())
	})

	t.Run("hosted mode", func(t *testing.T) {
		t.Setenv(EnvAgentMode, "hosted")
		assert.True(t, IsHostedMode())
	})
}

func TestGetAgentID(t *testing.T) {
	t.Setenv(EnvAgentID, "test-agent-id")
	assert.Equal(t, "test-agent-id", GetAgentID())

	t.Setenv(EnvAgentID, "")
	assert.Equal(t, "", GetAgentID())
}

func TestClient_RetryLogic(t *testing.T) {
	t.Run("retries on 5xx errors", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts < 3 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("server error"))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		// Use shorter delays for testing
		client.retryBaseDelay = 10 * time.Millisecond
		client.retryMaxDelay = 50 * time.Millisecond

		err := client.UpdateStatus(context.Background(), StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   "working",
		})
		require.NoError(t, err)
		assert.Equal(t, 3, attempts, "should have retried until success")
	})

	t.Run("does not retry on 4xx errors", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("bad request"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		client.retryBaseDelay = 10 * time.Millisecond

		err := client.UpdateStatus(context.Background(), StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   "working",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "400")
		assert.Equal(t, 1, attempts, "should not retry on 4xx errors")
	})

	t.Run("gives up after max retries", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("server error"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		client.maxRetries = 2
		client.retryBaseDelay = 10 * time.Millisecond

		err := client.UpdateStatus(context.Background(), StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   "working",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "3 attempts")
		assert.Equal(t, 3, attempts, "should have attempted 1 + 2 retries")
	})

	t.Run("respects context cancellation during retry", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		client.maxRetries = 5
		client.retryBaseDelay = 100 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		err := client.UpdateStatus(ctx, StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   "working",
		})
		require.Error(t, err)
		assert.True(t, attempts < 5, "should have stopped early due to context timeout")
	})
}

func TestClient_CalculateBackoff(t *testing.T) {
	client := &Client{
		retryBaseDelay: 100 * time.Millisecond,
		retryMaxDelay:  5 * time.Second,
	}

	// attempt 1: base delay
	assert.Equal(t, 100*time.Millisecond, client.calculateBackoff(1))
	// attempt 2: base * 2
	assert.Equal(t, 200*time.Millisecond, client.calculateBackoff(2))
	// attempt 3: base * 4
	assert.Equal(t, 400*time.Millisecond, client.calculateBackoff(3))
	// attempt 4: base * 8
	assert.Equal(t, 800*time.Millisecond, client.calculateBackoff(4))
}

func TestClient_CalculateBackoff_MaxDelay(t *testing.T) {
	client := &Client{
		retryBaseDelay: 1 * time.Second,
		retryMaxDelay:  3 * time.Second,
	}

	// attempt 1: 1s
	assert.Equal(t, 1*time.Second, client.calculateBackoff(1))
	// attempt 2: 2s
	assert.Equal(t, 2*time.Second, client.calculateBackoff(2))
	// attempt 3: would be 4s, but capped at max
	assert.Equal(t, 3*time.Second, client.calculateBackoff(3))
	// attempt 4: still capped at max
	assert.Equal(t, 3*time.Second, client.calculateBackoff(4))
}

func TestClient_StartHeartbeat(t *testing.T) {
	t.Run("sends heartbeats at interval", func(t *testing.T) {
		heartbeatCount := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			heartbeatCount++
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")

		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()

		done := client.StartHeartbeat(ctx, &HeartbeatConfig{
			Interval: 50 * time.Millisecond,
			Timeout:  100 * time.Millisecond,
		})

		<-done // Wait for heartbeat loop to finish
		// With 250ms timeout and 50ms interval, we expect ~4-5 heartbeats
		assert.GreaterOrEqual(t, heartbeatCount, 3, "should have sent multiple heartbeats")
	})

	t.Run("calls OnError callback on failure", func(t *testing.T) {
		errorCount := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		// Reduce retries for faster test
		client.maxRetries = 0
		client.retryBaseDelay = 5 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		done := client.StartHeartbeat(ctx, &HeartbeatConfig{
			Interval: 50 * time.Millisecond,
			Timeout:  100 * time.Millisecond,
			OnError: func(err error) {
				errorCount++
			},
		})

		<-done
		assert.GreaterOrEqual(t, errorCount, 1, "should have called OnError")
	})

	t.Run("calls OnSuccess callback on success", func(t *testing.T) {
		successCount := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		done := client.StartHeartbeat(ctx, &HeartbeatConfig{
			Interval: 50 * time.Millisecond,
			Timeout:  100 * time.Millisecond,
			OnSuccess: func() {
				successCount++
			},
		})

		<-done
		assert.GreaterOrEqual(t, successCount, 1, "should have called OnSuccess")
	})

	t.Run("stops when context is cancelled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")

		ctx, cancel := context.WithCancel(context.Background())
		done := client.StartHeartbeat(ctx, &HeartbeatConfig{
			Interval: 1 * time.Second, // Long interval
			Timeout:  100 * time.Millisecond,
		})

		// Cancel immediately
		cancel()

		// Should exit quickly
		select {
		case <-done:
			// Good - loop exited
		case <-time.After(100 * time.Millisecond):
			t.Fatal("heartbeat loop did not exit after context cancellation")
		}
	})
}

func TestParseTokenExpiry(t *testing.T) {
	t.Run("valid JWT with exp claim", func(t *testing.T) {
		// Construct a simple JWT with known expiry
		// Header: {"alg":"HS256","typ":"JWT"}
		// Payload: {"sub":"agent-123","exp":1893456000} (2030-01-01T00:00:00Z)
		// Note: signature doesn't matter for expiry parsing
		token := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJhZ2VudC0xMjMiLCJleHAiOjE4OTM0NTYwMDB9.invalid-sig"

		expiry, err := ParseTokenExpiry(token)
		require.NoError(t, err)
		expected := time.Unix(1893456000, 0)
		assert.Equal(t, expected, expiry)
	})

	t.Run("invalid JWT format", func(t *testing.T) {
		_, err := ParseTokenExpiry("not-a-jwt")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid JWT format")
	})

	t.Run("empty token", func(t *testing.T) {
		_, err := ParseTokenExpiry("")
		assert.Error(t, err)
	})

	t.Run("no exp claim", func(t *testing.T) {
		// Header: {"alg":"HS256","typ":"JWT"}
		// Payload: {"sub":"agent-123"} (no exp)
		token := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJhZ2VudC0xMjMifQ.invalid-sig"

		_, err := ParseTokenExpiry(token)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no expiry claim")
	})
}

func TestClient_RefreshToken(t *testing.T) {
	t.Run("successful refresh", func(t *testing.T) {
		cleanup := SetTokenHome(t.TempDir())
		defer cleanup()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/agents/agent-123/token/refresh", r.URL.Path)
			assert.Equal(t, "old-token", r.Header.Get("X-Scion-Agent-Token"))

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"new-token","expires_at":"2030-01-01T00:00:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "old-token", "agent-123")

		newToken, expiresAt, err := client.RefreshToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "new-token", newToken)
		assert.Equal(t, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), expiresAt)

		// Client token should be updated
		assert.Equal(t, "new-token", client.GetToken())

		// Token file should be written for child processes
		fileToken := ReadTokenFile()
		assert.Equal(t, "new-token", fileToken, "refreshed token should be persisted to file")
	})

	t.Run("server rejects refresh", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("token expired"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "expired-token", "agent-123")

		_, _, err := client.RefreshToken(context.Background())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		// Client token should not be updated on failure
		assert.Equal(t, "expired-token", client.GetToken())
	})

	t.Run("not configured", func(t *testing.T) {
		client := &Client{}
		_, _, err := client.RefreshToken(context.Background())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})
}

func TestClient_GetToken(t *testing.T) {
	t.Run("nil client", func(t *testing.T) {
		var c *Client
		assert.Equal(t, "", c.GetToken())
	})

	t.Run("configured client", func(t *testing.T) {
		c := NewClientWithConfig("http://hub", "my-token", "agent-1")
		assert.Equal(t, "my-token", c.GetToken())
	})
}

func TestClient_StartTokenRefresh(t *testing.T) {
	t.Run("refreshes token at scheduled time", func(t *testing.T) {
		// Isolate the token file to a temp dir. Without this, RefreshToken's
		// WriteTokenFile would clobber the real ~/.scion/scion-token when the
		// suite is run inside an agent container (where the scion user exists).
		cleanup := SetTokenHome(t.TempDir())
		defer cleanup()

		refreshed := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshed = true
			futureExpiry := time.Now().Add(10 * time.Hour).UTC().Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"refreshed-token","expires_at":"` + futureExpiry + `"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "old-token", "agent-123")

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
			RefreshAt: time.Now(), // Refresh immediately
			Timeout:   5 * time.Second,
			OnRefreshed: func(newExpiry time.Time) {
				assert.True(t, newExpiry.After(time.Now()))
			},
		})

		<-done
		assert.True(t, refreshed, "should have refreshed the token")
		assert.Equal(t, "refreshed-token", client.GetToken())
	})

	t.Run("stops when context is cancelled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"new","expires_at":"2030-01-01T00:00:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "token", "agent-123")

		ctx, cancel := context.WithCancel(context.Background())
		done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
			RefreshAt: time.Now().Add(1 * time.Hour), // Far in future
		})

		cancel()

		select {
		case <-done:
			// Good
		case <-time.After(200 * time.Millisecond):
			t.Fatal("token refresh loop did not exit after context cancellation")
		}
	})

	t.Run("retries after a transient failure then recovers", func(t *testing.T) {
		cleanup := SetTokenHome(t.TempDir())
		defer cleanup()

		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// First attempt fails transiently (503); the second succeeds.
			if atomic.AddInt32(&calls, 1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("temporarily down"))
				return
			}
			futureExpiry := time.Now().Add(10 * time.Hour).UTC().Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"recovered-token","expires_at":"` + futureExpiry + `"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "old-token", "agent-123")

		var errCount int32
		refreshed := make(chan struct{}, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
			RefreshAt:      time.Now(),
			Timeout:        time.Second,
			RetryBaseDelay: 10 * time.Millisecond,
			RetryMaxDelay:  10 * time.Millisecond,
			OnError:        func(error) { atomic.AddInt32(&errCount, 1) },
			OnRefreshed: func(time.Time) {
				select {
				case refreshed <- struct{}{}:
				default:
				}
			},
		})

		select {
		case <-refreshed:
			// Recovered after the transient failure.
		case <-time.After(time.Second):
			t.Fatal("token refresh did not recover after a transient failure")
		}

		assert.Equal(t, "recovered-token", client.GetToken())
		assert.GreaterOrEqual(t, atomic.LoadInt32(&errCount), int32(1), "transient failure should invoke OnError")

		cancel()
		<-done
	})

	t.Run("auth lost fires once and keeps retrying", func(t *testing.T) {
		cleanup := SetTokenHome(t.TempDir())
		defer cleanup()

		// The current token is already expired, so the first failed refresh is a
		// terminal auth loss. The server always rejects with 401 (as it would
		// after a hub signing-key rotation).
		expiredToken := makeJWTWithExpiry(t, time.Now().Add(-time.Minute))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_token","message":"invalid token"}}` + "\n"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, expiredToken, "agent-123")

		var errCount, authLostCount int32
		var sawUnauthorized atomic.Bool
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
			RefreshAt:      time.Now(),
			Timeout:        time.Second,
			RetryBaseDelay: 10 * time.Millisecond,
			RetryMaxDelay:  10 * time.Millisecond,
			OnError: func(err error) {
				atomic.AddInt32(&errCount, 1)
				if errors.Is(err, ErrTokenRefreshUnauthorized) {
					sawUnauthorized.Store(true)
				}
			},
			OnAuthLost: func() { atomic.AddInt32(&authLostCount, 1) },
		})

		// Let several retries elapse.
		require.Eventually(t, func() bool {
			return atomic.LoadInt32(&errCount) >= 3
		}, time.Second, 5*time.Millisecond, "expected the loop to keep retrying")

		// The loop must still be running (not exited) despite the auth loss.
		select {
		case <-done:
			t.Fatal("refresh loop exited instead of continuing to retry after auth loss")
		default:
		}

		cancel()
		<-done

		assert.Equal(t, int32(1), atomic.LoadInt32(&authLostCount), "OnAuthLost should fire exactly once")
		assert.True(t, sawUnauthorized.Load(), "401 refresh error should wrap ErrTokenRefreshUnauthorized")
	})

	t.Run("initial schedule adjusted for transport token TTL", func(t *testing.T) {
		// Regression test: the initial refreshAt must account for transport
		// tokens that expire sooner than the app token. Without the fix,
		// the first refresh fires at T+8h (2h before the 10h app token
		// expiry), but the transport token dies at T+1h.
		cleanup := SetTokenHome(t.TempDir())
		defer cleanup()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			futureExpiry := time.Now().Add(10 * time.Hour).UTC().Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"refreshed-token","expires_at":"` + futureExpiry + `"}`))
		}))
		defer server.Close()

		// Set up an InjectedSource with a transport token that already needs
		// refreshing: it expires in 2 minutes, and the refresh margin is 5m,
		// so adjustRefreshForTransportTokens returns a time in the past →
		// the timer fires immediately (delay clamped to 0).
		source := transportauth.NewInjectedSource()
		transportExpiry := time.Now().Add(2 * time.Minute)
		source.SetToken("transport-tok", transportExpiry)

		client := NewClientWithConfig(server.URL, "old-token", "agent-123")
		client.oidcSource = source

		// App token refresh at T+8h — without the fix, this is what would be
		// used and the refresh would never fire in the test timeout.
		appRefreshAt := time.Now().Add(8 * time.Hour)

		refreshFired := make(chan time.Time, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		start := time.Now()
		done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
			RefreshAt: appRefreshAt,
			Timeout:   5 * time.Second,
			OnRefreshed: func(newExpiry time.Time) {
				select {
				case refreshFired <- time.Now():
				default:
				}
			},
		})

		// With the fix, the adjusted schedule is now - 3min (in the past),
		// so the refresh fires immediately. Without the fix, the 8h app
		// schedule means this blocks until the 2s context timeout.
		select {
		case fired := <-refreshFired:
			elapsed := fired.Sub(start)
			assert.Less(t, elapsed, 500*time.Millisecond,
				"refresh should fire almost immediately when transport token needs refreshing")
		case <-time.After(2 * time.Second):
			t.Fatal("refresh did not fire within 2s — initial schedule was NOT adjusted for transport token TTL")
		}

		cancel()
		<-done
	})
}

func TestTokenRefreshBackoff(t *testing.T) {
	base := 30 * time.Second
	max := 5 * time.Minute

	assert.Equal(t, base, tokenRefreshBackoff(0, base, max), "non-positive failures clamps to one attempt")
	assert.Equal(t, base, tokenRefreshBackoff(1, base, max))
	assert.Equal(t, 2*base, tokenRefreshBackoff(2, base, max))
	assert.Equal(t, 4*base, tokenRefreshBackoff(3, base, max))
	assert.Equal(t, max, tokenRefreshBackoff(10, base, max), "backoff is capped at max")
}

func TestOperatingMode(t *testing.T) {
	tests := []struct {
		name         string
		endpoint     string
		hubURL       string
		agentMode    string
		expectedMode Mode
		expectedStr  string
	}{
		{
			name:         "no hub configured returns ModeLocal",
			endpoint:     "",
			hubURL:       "",
			agentMode:    "",
			expectedMode: ModeLocal,
			expectedStr:  "local",
		},
		{
			name:         "hub endpoint set without hosted mode returns ModeHubConnected",
			endpoint:     "http://hub.example.com",
			hubURL:       "",
			agentMode:    "",
			expectedMode: ModeHubConnected,
			expectedStr:  "hub-connected",
		},
		{
			name:         "hub endpoint set with hosted mode returns ModeHosted",
			endpoint:     "http://hub.example.com",
			hubURL:       "",
			agentMode:    "hosted",
			expectedMode: ModeHosted,
			expectedStr:  "hosted",
		},
		{
			name:         "legacy hub URL set without hosted mode returns ModeHubConnected",
			endpoint:     "",
			hubURL:       "http://hub.example.com",
			agentMode:    "",
			expectedMode: ModeHubConnected,
			expectedStr:  "hub-connected",
		},
		{
			name:         "legacy hub URL set with hosted mode returns ModeHosted",
			endpoint:     "",
			hubURL:       "http://hub.example.com",
			agentMode:    "hosted",
			expectedMode: ModeHosted,
			expectedStr:  "hosted",
		},
		{
			name:         "non-hosted agent mode with hub returns ModeHubConnected",
			endpoint:     "http://hub.example.com",
			hubURL:       "",
			agentMode:    "solo",
			expectedMode: ModeHubConnected,
			expectedStr:  "hub-connected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear Hub env, then set test values (issue #123).
			scrubHubEnv(t)
			if tt.endpoint != "" {
				t.Setenv(EnvHubEndpoint, tt.endpoint)
			}
			if tt.hubURL != "" {
				t.Setenv(EnvHubURL, tt.hubURL)
			}
			if tt.agentMode != "" {
				t.Setenv(EnvAgentMode, tt.agentMode)
			}

			mode := OperatingMode()
			assert.Equal(t, tt.expectedMode, mode)
			assert.Equal(t, tt.expectedStr, mode.String())
		})
	}
}

func TestOperatingMode_Defaults(t *testing.T) {
	// Clear all relevant env vars (issue #123).
	scrubHubEnv(t)

	mode := OperatingMode()
	assert.Equal(t, ModeLocal, mode, "should default to ModeLocal when no env vars are set")
	assert.Equal(t, "local", mode.String())
}

func TestTokenFile_WriteAndRead(t *testing.T) {
	cleanup := SetTokenHome(t.TempDir())
	defer cleanup()

	t.Run("read returns empty when no file", func(t *testing.T) {
		token := ReadTokenFile()
		assert.Equal(t, "", token)
	})

	t.Run("write and read round-trip", func(t *testing.T) {
		err := WriteTokenFile("my-refreshed-token", 0, 0)
		require.NoError(t, err)

		token := ReadTokenFile()
		assert.Equal(t, "my-refreshed-token", token)
	})

	t.Run("overwrite with newer token", func(t *testing.T) {
		err := WriteTokenFile("even-newer-token", 0, 0)
		require.NoError(t, err)

		token := ReadTokenFile()
		assert.Equal(t, "even-newer-token", token)
	})
}

// TestReadTokenFile_Hardening proves the root read path (ReadTokenFile,
// used by sciontool init for the metadata server's outbound-token function,
// the initial non-empty check, and the SIGUSR2 auth-reset reread) refuses a
// symlink, a hardlink, or a FIFO at the token path instead of reading
// (and, in production, forwarding to the Hub as a bearer token) whatever
// they resolve to.
func TestReadTokenFile_Hardening(t *testing.T) {
	t.Run("refuses a symlink to a root-only file, target untouched", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "root-only-secret")
		require.NoError(t, os.WriteFile(victim, []byte("do-not-leak"), 0600))
		require.NoError(t, os.Symlink(victim, filepath.Join(scionDir, TokenFile)))

		assert.Equal(t, "", ReadTokenFile(), "a symlinked token path must read as absent, not the symlink's target")

		data, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "do-not-leak", string(data))
	})

	t.Run("refuses a hardlink to another file", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("do-not-leak"), 0600))
		require.NoError(t, os.Link(victim, filepath.Join(scionDir, TokenFile)))

		assert.Equal(t, "", ReadTokenFile(), "a hardlinked token path must read as absent")
	})

	t.Run("refuses a FIFO without blocking", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))
		require.NoError(t, mkfifoForTest(filepath.Join(scionDir, TokenFile), 0o600))

		done := make(chan string, 1)
		go func() { done <- ReadTokenFile() }()

		select {
		case got := <-done:
			assert.Equal(t, "", got, "a FIFO token path must read as absent")
		case <-time.After(2 * time.Second):
			t.Fatal("ReadTokenFile blocked on a FIFO with no writer")
		}
	})

	t.Run("refuses a directory at the token path", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(filepath.Join(scionDir, TokenFile), 0700))

		assert.Equal(t, "", ReadTokenFile())
	})

	t.Run("reads a normal token file written by WriteTokenFile", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		require.NoError(t, WriteTokenFile("a-real-token", 0, 0))
		assert.Equal(t, "a-real-token", ReadTokenFile())
	})

	t.Run("reads a token file the host wrote directly (no prior chown)", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, TokenFile), []byte("host-written-token\n"), 0600))

		assert.Equal(t, "host-written-token", ReadTokenFile())
	})

	t.Run("refuses a symlinked .scion directory, target untouched", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		attackerDir := filepath.Join(home, "attacker-dir")
		require.NoError(t, os.MkdirAll(attackerDir, 0700))
		victim := filepath.Join(attackerDir, "root-only-secret")
		require.NoError(t, os.WriteFile(victim, []byte("do-not-leak"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(attackerDir, TokenFile), []byte("do-not-leak"), 0600))

		require.NoError(t, os.Symlink(attackerDir, filepath.Join(home, ".scion")))

		assert.Equal(t, "", ReadTokenFile(), "a symlinked .scion directory must read as absent, not follow into the attacker directory")

		data, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "do-not-leak", string(data))
	})

	t.Run("refuses an oversized file with a warning", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		var warnings []string
		origWarn := warnTokenFile
		warnTokenFile = func(format string, args ...interface{}) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		}
		defer func() { warnTokenFile = origWarn }()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))
		oversized := strings.Repeat("a", tokenFileMaxBytes+1)
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, TokenFile), []byte(oversized), 0600))

		assert.Equal(t, "", ReadTokenFile(), "an oversized token file must be refused, not truncated")
		require.Len(t, warnings, 1, "refusing an oversized token file must log a warning")
		assert.Contains(t, warnings[0], TokenFile)

		_, err := readTokenFileGuarded(filepath.Join(scionDir, TokenFile))
		assert.ErrorIs(t, err, dirfd.ErrTooLarge)
	})

	t.Run("reads a file exactly at the size limit", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))
		atLimit := strings.Repeat("a", tokenFileMaxBytes)
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, TokenFile), []byte(atLimit), 0600))

		assert.Equal(t, atLimit, ReadTokenFile())
	})
}

// TestReadTokenFileUnder covers the base-relative entry point the scion
// CLI uses: the base (a home directory) is trusted and opened normally,
// and everything below it gets ReadTokenFile's checks.
func TestReadTokenFileUnder(t *testing.T) {
	rel := filepath.Join(".scion", TokenFile)

	t.Run("reads a regular token file", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(home, rel), []byte(" cli-token\n"), 0600))

		got, err := ReadTokenFileUnder(home, rel)
		require.NoError(t, err)
		assert.Equal(t, "cli-token", got)
	})

	t.Run("reads through a home reached via a linked prefix", func(t *testing.T) {
		root := t.TempDir()
		realHome := filepath.Join(root, "var", "home", "user")
		require.NoError(t, os.MkdirAll(filepath.Join(realHome, ".scion"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(realHome, rel), []byte("linked-home-token"), 0600))
		require.NoError(t, os.Symlink(filepath.Join(root, "var", "home"), filepath.Join(root, "home")))

		got, err := ReadTokenFileUnder(filepath.Join(root, "home", "user"), rel)
		require.NoError(t, err)
		assert.Equal(t, "linked-home-token", got)
	})

	t.Run("absent file reports not-exist", func(t *testing.T) {
		got, err := ReadTokenFileUnder(t.TempDir(), rel)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Equal(t, "", got)
	})

	t.Run("refuses a linked .scion directory", func(t *testing.T) {
		home := t.TempDir()
		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, TokenFile), []byte("other-token"), 0600))
		require.NoError(t, os.Symlink(other, filepath.Join(home, ".scion")))

		got, err := ReadTokenFileUnder(home, rel)
		assert.Error(t, err)
		assert.Equal(t, "", got)
	})

	t.Run("refuses an oversized file", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(home, rel), []byte(strings.Repeat("a", tokenFileMaxBytes+1)), 0600))

		got, err := ReadTokenFileUnder(home, rel)
		assert.ErrorIs(t, err, dirfd.ErrTooLarge)
		assert.Equal(t, "", got)
	})
}

// TestEnforceTokenFileOwnerChecks_DefaultIsOff proves ReadTokenFile and
// ChownTokenFile work against a host-written token file without ever
// calling EnforceTokenFileOwnerChecks: the owner check it gates defaults
// to off, which is the state every non-substrate runtime runs in.
func TestEnforceTokenFileOwnerChecks_DefaultIsOff(t *testing.T) {
	home := t.TempDir()
	cleanup := SetTokenHome(home)
	defer cleanup()

	scionDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(scionDir, TokenFile), []byte("host-written-token\n"), 0600))

	assert.Equal(t, "host-written-token", ReadTokenFile())
	assert.NoError(t, ChownTokenFile(os.Getuid(), os.Getgid()))
}

// TestEnforceTokenFileOwnerChecks_TogglesWithoutBreakingTheLegitimateCase
// proves turning the owner check on (the substrate-only path) doesn't
// disturb the always-on checks (symlink, hardlink, FIFO, directory
// refusals — none of which depend on the owner) and still accepts the
// legitimate same-owner case, which is what a real substrate token file
// looks like once the host has written it or ChownTokenFile has run.
// Genuinely mismatched ownership can't be constructed without root (chown
// to an arbitrary uid requires it), so that specific branch is exercised
// by code reading rather than by a non-root test — the same limitation
// every other real-fchown scenario in this package already has.
func TestEnforceTokenFileOwnerChecks_TogglesWithoutBreakingTheLegitimateCase(t *testing.T) {
	for _, enforced := range []bool{false, true} {
		t.Run(strconv.FormatBool(enforced), func(t *testing.T) {
			EnforceTokenFileOwnerChecks(enforced)
			t.Cleanup(func() { EnforceTokenFileOwnerChecks(false) })

			home := t.TempDir()
			cleanup := SetTokenHome(home)
			defer cleanup()
			scionDir := filepath.Join(home, ".scion")
			require.NoError(t, os.MkdirAll(scionDir, 0700))
			tokenPath := filepath.Join(scionDir, TokenFile)

			// Symlink and hardlink refusals are unconditional (O_NOFOLLOW /
			// Nlink==1), so both must refuse the same way regardless of
			// the toggle.
			victim := filepath.Join(scionDir, "victim")
			require.NoError(t, os.WriteFile(victim, []byte("do-not-leak"), 0600))
			require.NoError(t, os.Symlink(victim, tokenPath))
			assert.Equal(t, "", ReadTokenFile())
			require.NoError(t, os.Remove(tokenPath))

			require.NoError(t, os.Link(victim, tokenPath))
			assert.Equal(t, "", ReadTokenFile())
			require.NoError(t, os.Remove(tokenPath))

			// The normal, same-owner case must succeed either way.
			require.NoError(t, os.WriteFile(tokenPath, []byte("a-token\n"), 0600))
			assert.Equal(t, "a-token", ReadTokenFile())
			assert.NoError(t, ChownTokenFile(os.Getuid(), os.Getgid()))
		})
	}
}

// TestWriteTokenFile_Hardening exercises WriteFileNoFollowChown's
// symlink/non-regular-file refusal and its random (not predictable) temp
// name through the hub agent-token entry point: a symlink or hardlink
// planted at a fixed, guessable temp name would otherwise let a workload
// redirect the rename and the fd-based chown that follows it onto an
// arbitrary file it does not own.
func TestWriteTokenFile_Hardening(t *testing.T) {
	t.Run("a planted symlink at a fixed, guessable temp name is never reused or followed", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))
		guessableTmp := filepath.Join(scionDir, TokenFile+".tmp")
		require.NoError(t, os.Symlink(victim, guessableTmp))

		require.NoError(t, WriteTokenFile("tok", 0, 0))
		assert.Equal(t, "tok", ReadTokenFile())

		data, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "orig", string(data), "the fixed temp name's symlink target must be untouched")

		linkInfo, err := os.Lstat(guessableTmp)
		require.NoError(t, err)
		assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "the decoy symlink itself must survive unchanged")
	})

	t.Run("a hardlink at a fixed, guessable temp name is never reused or followed", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))
		guessableTmp := filepath.Join(scionDir, TokenFile+".tmp")
		require.NoError(t, os.Link(victim, guessableTmp))

		require.NoError(t, WriteTokenFile("tok", 0, 0))
		assert.Equal(t, "tok", ReadTokenFile())

		data, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, "orig", string(data), "the fixed temp name's hardlink target must be untouched")
	})
}

// TestWriteTokenFile_RefusesSymlinkedScionDir proves that replacing
// $HOME/.scion itself — not just the scion-token leaf — with a symlink
// can't redirect the write: a leaf-only O_NOFOLLOW doesn't protect against
// this, since O_NOFOLLOW only applies to a path's final component, and
// scion owns $HOME and so can always swap out ".scion" for a symlink to an
// attacker-controlled directory.
func TestWriteTokenFile_RefusesSymlinkedScionDir(t *testing.T) {
	home := t.TempDir()
	cleanup := SetTokenHome(home)
	defer cleanup()

	attackerDir := filepath.Join(home, "attacker-dir")
	require.NoError(t, os.MkdirAll(attackerDir, 0700))
	victim := filepath.Join(attackerDir, "victim")
	require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))

	// ".scion" is normally a real directory root creates under $HOME; here
	// it's a symlink to an attacker-controlled directory instead.
	require.NoError(t, os.Symlink(attackerDir, filepath.Join(home, ".scion")))

	err := WriteTokenFile("tok", 0, 0)
	require.Error(t, err)
	// dirfd.EnsureDirNoFollow's O_NOFOLLOW open of ".scion" refuses this at
	// the create-directory step itself (os.MkdirAll's Stat-based existence
	// check would instead have followed the symlink, seen a real directory,
	// and silently no-op'd through it, leaving only the later write's own
	// refusal to catch this).
	assert.Contains(t, err.Error(), "failed to create token file directory",
		"expected the symlinked .scion to be refused at the create-directory step, not merely fail later at the write")

	entries, rerr := os.ReadDir(attackerDir)
	require.NoError(t, rerr)
	require.Len(t, entries, 1, "nothing should have been written into the attacker directory")
	assert.Equal(t, "victim", entries[0].Name())

	data, rerr := os.ReadFile(victim)
	require.NoError(t, rerr)
	assert.Equal(t, "orig", string(data), "the victim file must be untouched")
}

// TestClient_StartTokenRefresh_RefusesSymlinkAtTokenPath proves the refresh
// loop refuses a symlink planted at the final scion-token path instead of
// writing the refreshed token through it and then chowning whatever it
// points at: the fake chown seam only ever accepts a file descriptor, never
// a path, so this also proves ownership can't be redirected by a symlink
// swapped in after the write.
func TestClient_StartTokenRefresh_RefusesSymlinkAtTokenPath(t *testing.T) {
	home := t.TempDir()
	cleanup := SetTokenHome(home)
	defer cleanup()

	scionDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0700))

	victim := filepath.Join(scionDir, "victim")
	require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))
	tokenPath := filepath.Join(scionDir, TokenFile)
	require.NoError(t, os.Symlink(victim, tokenPath))

	origChown := fchownFn
	t.Cleanup(func() { fchownFn = origChown })
	var chownCalled bool
	fchownFn = func(fd, uid, gid int) error {
		chownCalled = true
		return nil
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"new-token","expires_at":"2030-01-01T00:00:00Z"}`))
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "old-token", "agent-123")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	done := client.StartTokenRefresh(ctx, &TokenRefreshConfig{
		RefreshAt: time.Now(),
		Timeout:   time.Second,
		ChownUID:  1000,
		ChownGID:  1000,
	})
	<-done

	// The chown seam only ever takes a file descriptor (never a path), so
	// "chown followed the symlink" is structurally impossible here; what we
	// still need to prove is that the victim was never touched at all and
	// that the symlink itself survives.
	assert.False(t, chownCalled, "the chown seam must never run against a symlinked token path")

	data, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "orig", string(data), "the symlink target must be untouched")

	linkInfo, lerr := os.Lstat(tokenPath)
	require.NoError(t, lerr)
	assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "the symlink at the final path must be untouched")
}

// TestChownTokenFile proves ChownTokenFile fixes ownership via an fd-based
// fchown and refuses a symlink or hardlink at the token path instead of
// following it.
func TestChownTokenFile(t *testing.T) {
	t.Run("refuses a symlink at the token path", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))
		require.NoError(t, os.Symlink(victim, filepath.Join(scionDir, TokenFile)))

		err := ChownTokenFile(os.Getuid(), os.Getgid())
		require.Error(t, err)
	})

	t.Run("refuses a hardlink at the token path", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		scionDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0700))

		victim := filepath.Join(scionDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))
		require.NoError(t, os.Link(victim, filepath.Join(scionDir, TokenFile)))

		err := ChownTokenFile(os.Getuid(), os.Getgid())
		require.Error(t, err)
	})

	t.Run("chowns a regular token file via the fd", func(t *testing.T) {
		home := t.TempDir()
		cleanup := SetTokenHome(home)
		defer cleanup()

		require.NoError(t, WriteTokenFile("tok", 0, 0))

		// uid<=0 skips chown in the writer, so an ordinary non-root test can
		// still exercise ChownTokenFile itself by chowning to its own
		// uid/gid, which is always permitted.
		err := ChownTokenFile(os.Getuid(), os.Getgid())
		require.NoError(t, err)
	})
}

func TestNewClient_UsesTokenFile(t *testing.T) {
	cleanup := SetTokenHome(t.TempDir())
	defer cleanup()

	// Clear Hub env, then set test values (issue #123).
	scrubHubEnv(t)
	t.Setenv(EnvHubEndpoint, "http://hub.example.com")
	t.Setenv(EnvHubToken, "original-env-token")
	t.Setenv(EnvAgentID, "agent-123")

	t.Run("uses env token when no file exists", func(t *testing.T) {
		client := NewClient()
		require.NotNil(t, client)
		assert.Equal(t, "original-env-token", client.GetToken())
	})

	t.Run("prefers file token over env token", func(t *testing.T) {
		err := WriteTokenFile("refreshed-file-token", 0, 0)
		require.NoError(t, err)

		client := NewClient()
		require.NotNil(t, client)
		assert.Equal(t, "refreshed-file-token", client.GetToken(),
			"NewClient should prefer the token file over the env var")
	})
}

func TestClient_RefreshToken_ConcurrentAccess(t *testing.T) {
	cleanup := SetTokenHome(t.TempDir())
	defer cleanup()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agents/agent-123/token/refresh" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"concurrent-new-token","expires_at":"2030-01-01T00:00:00Z"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "initial-token", "agent-123")

	// Run concurrent refresh and heartbeat to detect data races.
	// Use -race flag to validate: go test -race ./pkg/sciontool/hub/
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_, _, _ = client.RefreshToken(context.Background())
		}
	}()

	// Concurrent heartbeats
	for ctx.Err() == nil {
		_ = client.Heartbeat(context.Background())
	}

	<-done
	// If we get here without a race detector failure, the mutex is working
	assert.NotEmpty(t, client.GetToken())
}

func TestClient_RefreshGitHubToken(t *testing.T) {
	t.Run("successful refresh", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/agents/agent-123/refresh-token", r.URL.Path)
			assert.Equal(t, "hub-token", r.Header.Get("X-Scion-Agent-Token"))

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_fresh_github_token","expires_at":"2030-01-01T01:00:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		newToken, expiresAt, err := client.RefreshGitHubToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "ghs_fresh_github_token", newToken)
		assert.Equal(t, time.Date(2030, 1, 1, 1, 0, 0, 0, time.UTC), expiresAt)
	})

	t.Run("server rejects request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"no github app installation"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		_, _, err := client.RefreshGitHubToken(context.Background())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "403")
	})

	t.Run("not configured", func(t *testing.T) {
		client := &Client{}
		_, _, err := client.RefreshGitHubToken(context.Background())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("parses ISO 8601 without timezone name", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// This is the format returned by mintGitHubAppToken: "2006-01-02T15:04:05Z"
			_, _ = w.Write([]byte(`{"token":"ghs_token","expires_at":"2030-06-15T14:30:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		_, expiresAt, err := client.RefreshGitHubToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, time.Date(2030, 6, 15, 14, 30, 0, 0, time.UTC), expiresAt)
	})
}

func TestClient_RefreshGitHubExtraReadToken(t *testing.T) {
	t.Run("accepts extra_read purpose", func(t *testing.T) {
		var gotBody string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/agents/agent-123/refresh-token", r.URL.Path)
			assert.Equal(t, "hub-token", r.Header.Get("X-Scion-Agent-Token"))
			raw, _ := io.ReadAll(r.Body)
			gotBody = string(raw)

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_extra_only","expires_at":"2030-01-01T01:00:00Z","purpose":"extra_read","repos":["acme/shared-lib"]}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")
		tok, err := client.RefreshGitHubExtraReadToken(context.Background(), "acme/shared-lib")
		require.NoError(t, err)
		assert.Equal(t, "ghs_extra_only", tok)
		assert.JSONEq(t, `{"scope":{"purpose":"extra_read","repo":"acme/shared-lib"}}`, gotBody)
	})

	t.Run("old hub omitting purpose falls back", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_primary_should_be_discarded","expires_at":"2030-01-01T01:00:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")
		tok, err := client.RefreshGitHubExtraReadToken(context.Background(), "acme/shared-lib")
		require.ErrorIs(t, err, ErrExtraReadFallback)
		assert.Empty(t, tok)
		assert.NotContains(t, err.Error(), "ghs_primary_should_be_discarded")
	})

	t.Run("404 not_extra_repo falls back", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_extra_repo"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")
		tok, err := client.RefreshGitHubExtraReadToken(context.Background(), "acme/unknown")
		require.ErrorIs(t, err, ErrExtraReadFallback)
		assert.Empty(t, tok)
	})
}

func TestGitHubTokenFile_WriteAndRead(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := tmpDir + "/github-token"

	t.Run("read returns empty when no file", func(t *testing.T) {
		token := ReadGitHubTokenFile(tokenPath)
		assert.Equal(t, "", token)
	})

	t.Run("write and read round-trip", func(t *testing.T) {
		err := WriteGitHubTokenFile(tokenPath, "ghs_test_token", 0, 0)
		require.NoError(t, err)

		token := ReadGitHubTokenFile(tokenPath)
		assert.Equal(t, "ghs_test_token", token)
	})

	t.Run("overwrites with newer token", func(t *testing.T) {
		err := WriteGitHubTokenFile(tokenPath, "ghs_newer_token", 0, 0)
		require.NoError(t, err)

		token := ReadGitHubTokenFile(tokenPath)
		assert.Equal(t, "ghs_newer_token", token)
	})
}

// TestWriteGitHubTokenFile_Hardening exercises WriteFileNoFollowChown's
// symlink/non-regular-file refusal, its fd-based chown/chmod, and its use
// of a random (not predictable) temp name, through the public
// WriteGitHubTokenFile entry point.
func TestWriteGitHubTokenFile_Hardening(t *testing.T) {
	t.Run("normal write sets content and mode, and chowns via the injected fd seam", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "github-token")

		origChown := fchownFn
		t.Cleanup(func() { fchownFn = origChown })
		var chownCalled bool
		var gotUID, gotGID int
		fchownFn = func(fd, uid, gid int) error {
			chownCalled = true
			gotUID, gotGID = uid, gid
			return nil
		}

		require.NoError(t, WriteGitHubTokenFile(tokenPath, "ghs_token", 1000, 1000))

		assert.True(t, chownCalled, "expected the fd-based chown seam to run")
		assert.Equal(t, 1000, gotUID)
		assert.Equal(t, 1000, gotGID)

		info, err := os.Lstat(tokenPath)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		assert.Equal(t, "ghs_token", ReadGitHubTokenFile(tokenPath))
	})

	t.Run("uid <= 0 skips the chown seam entirely", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "github-token")

		origChown := fchownFn
		t.Cleanup(func() { fchownFn = origChown })
		var chownCalled bool
		fchownFn = func(fd, uid, gid int) error {
			chownCalled = true
			return nil
		}

		require.NoError(t, WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0))
		assert.False(t, chownCalled, "uid<=0 must not call the chown seam")
	})

	t.Run("refuses a planted symlink at the final path, target untouched", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "secret")
		require.NoError(t, os.WriteFile(target, []byte("do-not-touch"), 0600))

		tokenPath := filepath.Join(dir, "github-token")
		require.NoError(t, os.Symlink(target, tokenPath))

		err := WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0)
		require.Error(t, err)

		linkInfo, lerr := os.Lstat(tokenPath)
		require.NoError(t, lerr)
		assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "the symlink at the final path should be untouched")

		data, rerr := os.ReadFile(target)
		require.NoError(t, rerr)
		assert.Equal(t, "do-not-touch", string(data))
	})

	t.Run("refuses a planted non-regular file (a directory) at the final path", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "github-token")
		require.NoError(t, os.Mkdir(tokenPath, 0700))

		err := WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0)
		require.Error(t, err)

		info, serr := os.Stat(tokenPath)
		require.NoError(t, serr)
		assert.True(t, info.IsDir(), "the directory at the final path should be untouched")
	})

	// TestWriteGitHubTokenFile_Hardening/refuses a symlinked containing
	// directory, not just a symlinked leaf: the workload owns every
	// directory this can be pointed at (a custom EnvGitHubTokenPath) and can
	// replace any of them with a symlink to an attacker-controlled
	// directory. dirfd.EnsureDirNoFollow's O_NOFOLLOW open of the directory
	// leaf refuses this at the directory-creation step itself — proven here
	// by the error coming from that step, not merely from the write that
	// follows it.
	t.Run("refuses a symlinked containing directory, target directory untouched", func(t *testing.T) {
		root := t.TempDir()
		attackerDir := filepath.Join(root, "attacker-dir")
		require.NoError(t, os.Mkdir(attackerDir, 0700))
		victim := filepath.Join(attackerDir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("orig"), 0600))

		linked := filepath.Join(root, "linked")
		require.NoError(t, os.Symlink(attackerDir, linked))
		tokenPath := filepath.Join(linked, "github-token")

		err := WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create token file directory",
			"expected the symlinked directory to be refused at the create-directory step, not merely fail later at the write")

		entries, rerr := os.ReadDir(attackerDir)
		require.NoError(t, rerr)
		require.Len(t, entries, 1, "nothing should have been written into the attacker directory")
		assert.Equal(t, "victim", entries[0].Name())

		data, rerr := os.ReadFile(victim)
		require.NoError(t, rerr)
		assert.Equal(t, "orig", string(data), "the victim file must be untouched")
	})

	t.Run("a planted symlink at a predictable github-token.tmp path is never reused or followed", func(t *testing.T) {
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, "github-token")

		// path+".tmp" is a predictable name a workload can plant a symlink
		// at in advance; the writer must create a randomly named temp file
		// instead of reusing (or following) that name.
		decoyTarget := filepath.Join(dir, "decoy-target")
		require.NoError(t, os.WriteFile(decoyTarget, []byte("untouched"), 0600))
		require.NoError(t, os.Symlink(decoyTarget, tokenPath+".tmp"))

		require.NoError(t, WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0))
		assert.Equal(t, "ghs_token", ReadGitHubTokenFile(tokenPath))

		data, rerr := os.ReadFile(decoyTarget)
		require.NoError(t, rerr)
		assert.Equal(t, "untouched", string(data), "the decoy at the predictable temp path must be untouched")

		linkInfo, lerr := os.Lstat(tokenPath + ".tmp")
		require.NoError(t, lerr)
		assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "the decoy symlink itself must survive unchanged")
	})

	t.Run("replaces an existing regular file atomically", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "github-token")
		require.NoError(t, os.WriteFile(tokenPath, []byte("old"), 0600))

		require.NoError(t, WriteGitHubTokenFile(tokenPath, "new-token", 0, 0))
		assert.Equal(t, "new-token", ReadGitHubTokenFile(tokenPath))
	})

	t.Run("leaves no temp file behind on success", func(t *testing.T) {
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, "github-token")

		require.NoError(t, WriteGitHubTokenFile(tokenPath, "ghs_token", 0, 0))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1, "only the final token file should remain in the directory")
		assert.Equal(t, "github-token", entries[0].Name())
	})
}

// TestWriteGitHubTokenExpiry_Hardening covers the expiry file's own
// symlink refusal and fd-based chown, mirroring
// TestWriteGitHubTokenFile_Hardening: the token and expiry files are
// separate writes on separate paths, so each needs its own coverage.
func TestWriteGitHubTokenExpiry_Hardening(t *testing.T) {
	t.Run("normal write sets mode and chowns via the injected fd seam", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "github-token")

		origChown := fchownFn
		t.Cleanup(func() { fchownFn = origChown })
		var gotUID int
		fchownFn = func(fd, uid, gid int) error {
			gotUID = uid
			return nil
		}

		expiry := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, WriteGitHubTokenExpiry(tokenPath, expiry, 2000, 2000))
		assert.Equal(t, 2000, gotUID)

		info, err := os.Lstat(GitHubTokenExpiryPath(tokenPath))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	})

	t.Run("refuses a planted symlink at the expiry path, target untouched", func(t *testing.T) {
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, "github-token")
		target := filepath.Join(dir, "secret")
		require.NoError(t, os.WriteFile(target, []byte("do-not-touch"), 0600))
		require.NoError(t, os.Symlink(target, GitHubTokenExpiryPath(tokenPath)))

		err := WriteGitHubTokenExpiry(tokenPath, time.Now(), 0, 0)
		require.Error(t, err)

		data, rerr := os.ReadFile(target)
		require.NoError(t, rerr)
		assert.Equal(t, "do-not-touch", string(data))
	})
}

func TestIsGitHubAppEnabled(t *testing.T) {
	t.Setenv(EnvGitHubAppEnabled, "")
	assert.False(t, IsGitHubAppEnabled())

	t.Setenv(EnvGitHubAppEnabled, "false")
	assert.False(t, IsGitHubAppEnabled())

	t.Setenv(EnvGitHubAppEnabled, "true")
	assert.True(t, IsGitHubAppEnabled())
}

func TestGitHubTokenPath(t *testing.T) {
	t.Setenv(EnvGitHubTokenPath, "")
	assert.Equal(t, DefaultGitHubTokenPath, GitHubTokenPath())

	t.Setenv(EnvGitHubTokenPath, "/custom/path/token")
	assert.Equal(t, "/custom/path/token", GitHubTokenPath())
}

func TestClient_StartGitHubTokenRefresh(t *testing.T) {
	t.Run("refreshes token and writes to file", func(t *testing.T) {
		tmpDir := t.TempDir()
		tokenPath := tmpDir + "/github-token"

		refreshed := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshed = true
			futureExpiry := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_refreshed","expires_at":"` + futureExpiry + `"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		var receivedToken string
		done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
			RefreshAt: time.Now(), // Refresh immediately
			TokenPath: tokenPath,
			OnRefreshed: func(newToken string, newExpiry time.Time) {
				receivedToken = newToken
			},
		})

		<-done
		assert.True(t, refreshed, "should have refreshed the GitHub token")
		assert.Equal(t, "ghs_refreshed", receivedToken)

		// Token file should have been written
		fileToken := ReadGitHubTokenFile(tokenPath)
		assert.Equal(t, "ghs_refreshed", fileToken)
	})

	t.Run("stops when context is cancelled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_new","expires_at":"2030-01-01T00:00:00Z"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		ctx, cancel := context.WithCancel(context.Background())
		done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
			RefreshAt: time.Now().Add(1 * time.Hour), // Far in future
			TokenPath: "/tmp/test-token-never-written",
		})

		cancel()

		select {
		case <-done:
			// Good
		case <-time.After(200 * time.Millisecond):
			t.Fatal("GitHub token refresh loop did not exit after context cancellation")
		}
	})

	t.Run("calls error callback on failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("server error"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		// Use a short context — we just want to verify the error callback fires
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		errorCount := 0
		done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
			RefreshAt: time.Now(), // Refresh immediately
			TokenPath: "",
			OnError: func(err error) {
				errorCount++
			},
		})

		<-done
		assert.GreaterOrEqual(t, errorCount, 1, "should have called OnError at least once")
	})

	// This proves the refresh loop calls into the hardened
	// WriteGitHubTokenFile rather than writing the token file itself: a
	// planted symlink at the token path must be refused (surfaced via
	// OnError) with its target left untouched, not silently followed.
	t.Run("refuses a planted symlink at the token path via the hardened writer", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "secret")
		require.NoError(t, os.WriteFile(target, []byte("do-not-touch"), 0600))
		tokenPath := filepath.Join(dir, "github-token")
		require.NoError(t, os.Symlink(target, tokenPath))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			futureExpiry := time.Now().Add(1 * time.Hour).UTC().Format(time.RFC3339)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"ghs_refreshed","expires_at":"` + futureExpiry + `"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		var errs []error
		done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
			RefreshAt: time.Now(),
			TokenPath: tokenPath,
			OnError:   func(err error) { errs = append(errs, err) },
		})
		<-done

		require.NotEmpty(t, errs, "expected the write to fail because the token path is a symlink")

		data, rerr := os.ReadFile(target)
		require.NoError(t, rerr)
		assert.Equal(t, "do-not-touch", string(data), "the refresh loop must not have followed the symlink")
	})
}

func TestGitHubTokenExpiry_WriteAndRead(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := tmpDir + "/github-token"

	t.Run("read returns error when no expiry file", func(t *testing.T) {
		_, err := ReadGitHubTokenExpiry(tokenPath)
		assert.Error(t, err)
	})

	t.Run("write and read round-trip", func(t *testing.T) {
		expiry := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
		err := WriteGitHubTokenExpiry(tokenPath, expiry, 0, 0)
		require.NoError(t, err)

		got, err := ReadGitHubTokenExpiry(tokenPath)
		require.NoError(t, err)
		assert.True(t, expiry.Equal(got), "expected %v, got %v", expiry, got)
	})

	t.Run("expiry file path is companion to token path", func(t *testing.T) {
		assert.Equal(t, "/tmp/.github-token.expiry", GitHubTokenExpiryPath("/tmp/.github-token"))
	})
}

func TestIsGitHubTokenExpired(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := tmpDir + "/github-token"

	t.Run("returns true when no expiry file exists", func(t *testing.T) {
		assert.True(t, IsGitHubTokenExpired(tokenPath))
	})

	t.Run("returns true when token is expired", func(t *testing.T) {
		expiry := time.Now().Add(-1 * time.Hour) // expired 1 hour ago
		err := WriteGitHubTokenExpiry(tokenPath, expiry, 0, 0)
		require.NoError(t, err)
		assert.True(t, IsGitHubTokenExpired(tokenPath))
	})

	t.Run("returns false when token is still valid", func(t *testing.T) {
		expiry := time.Now().Add(1 * time.Hour) // valid for 1 more hour
		err := WriteGitHubTokenExpiry(tokenPath, expiry, 0, 0)
		require.NoError(t, err)
		assert.False(t, IsGitHubTokenExpired(tokenPath))
	})
}

func TestStartGitHubTokenRefresh_WritesExpiryFile(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := tmpDir + "/github-token"

	futureExpiry := time.Now().Add(1 * time.Hour).UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"ghs_refreshed","expires_at":"` + futureExpiry.Format(time.RFC3339) + `"}`))
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		RefreshAt: time.Now(),
		TokenPath: tokenPath,
	})

	<-done

	// Verify both token and expiry files were written
	fileToken := ReadGitHubTokenFile(tokenPath)
	assert.Equal(t, "ghs_refreshed", fileToken)

	gotExpiry, err := ReadGitHubTokenExpiry(tokenPath)
	require.NoError(t, err)
	// Allow 1 second tolerance for time formatting precision
	assert.WithinDuration(t, futureExpiry, gotExpiry, 1*time.Second)

	// Token should not be considered expired
	assert.False(t, IsGitHubTokenExpired(tokenPath))
}

func TestStartGitHubTokenRefresh_CallsOnRefreshedAfterEnvUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := tmpDir + "/github-token"

	t.Setenv("GITHUB_TOKEN", "ghs_original_stale")

	futureExpiry := time.Now().Add(1 * time.Hour).UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      "ghs_fresh_token",
			"expires_at": futureExpiry.Format(time.RFC3339),
		})
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "hub-token", "agent-123")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	var callbackToken string
	done := client.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		RefreshAt: time.Now(),
		TokenPath: tokenPath,
		OnRefreshed: func(newToken string, newExpiry time.Time) {
			// At callback time, GITHUB_TOKEN env var should already be updated
			callbackToken = newToken
			assert.Equal(t, "ghs_fresh_token", os.Getenv("GITHUB_TOKEN"),
				"GITHUB_TOKEN env var should be updated before OnRefreshed is called")
		},
	})

	<-done

	assert.Equal(t, "ghs_fresh_token", callbackToken,
		"OnRefreshed callback should have been called with the new token")
}

func TestClient_StartHeartbeat_DefaultConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	// Should work with nil config (uses defaults)
	done := client.StartHeartbeat(ctx, nil)
	<-done
}

func TestClient_SetSecret_Created(t *testing.T) {
	var receivedReq SetSecretRequest
	var receivedToken string
	var receivedMethod string
	var receivedPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path
		receivedToken = r.Header.Get("X-Scion-Agent-Token")
		if err := json.NewDecoder(r.Body).Decode(&receivedReq); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(SetSecretResponse{
			Key:     "MY_KEY",
			Scope:   "project",
			ScopeID: "project-123",
		})
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	apFalse := boolPtr(false)
	resp, err := client.SetSecret(context.Background(), "MY_KEY", "c2VjcmV0", "file", "~/.config/auth.json", "", false, apFalse)

	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, receivedMethod)
	assert.Equal(t, "/api/v1/agents/agent-123/secrets/MY_KEY", receivedPath)
	assert.Equal(t, "test-token", receivedToken)
	assert.Equal(t, "c2VjcmV0", receivedReq.Value)
	assert.Equal(t, "file", receivedReq.Type)
	assert.Equal(t, "~/.config/auth.json", receivedReq.Target)
	assert.False(t, receivedReq.Force)
	require.NotNil(t, receivedReq.AllowProgeny)
	assert.False(t, *receivedReq.AllowProgeny)

	require.NotNil(t, resp)
	assert.Equal(t, "MY_KEY", resp.Key)
	assert.Equal(t, "project", resp.Scope)
	assert.Equal(t, "project-123", resp.ScopeID)
}

func TestClient_SetSecret_AllowProgeny(t *testing.T) {
	var receivedReq SetSecretRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&receivedReq); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(SetSecretResponse{
			Key:     "MY_SECRET",
			Scope:   "user",
			ScopeID: "user-456",
		})
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	apTrue := boolPtr(true)
	resp, err := client.SetSecret(context.Background(), "MY_SECRET", "c2VjcmV0", "environment", "", "user", false, apTrue)

	require.NoError(t, err)
	assert.Equal(t, "c2VjcmV0", receivedReq.Value)
	assert.Equal(t, "environment", receivedReq.Type)
	assert.Equal(t, "user", receivedReq.Scope)
	require.NotNil(t, receivedReq.AllowProgeny)
	assert.True(t, *receivedReq.AllowProgeny, "allowProgeny should be true in the serialized request")
	assert.False(t, receivedReq.Force)

	require.NotNil(t, resp)
	assert.Equal(t, "MY_SECRET", resp.Key)
	assert.Equal(t, "user", resp.Scope)
	assert.Equal(t, "user-456", resp.ScopeID)
}

func TestClient_SetSecret_NoContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	resp, err := client.SetSecret(context.Background(), "MY_KEY", "dmFsdWU=", "", "", "", true, nil)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "MY_KEY", resp.Key)
	assert.Equal(t, "project", resp.Scope)
}

func TestClient_SetSecret_Conflict(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"exists"}`))
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	_, err := client.SetSecret(context.Background(), "MY_KEY", "dmFsdWU=", "", "", "", false, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestClient_SetSecret_NotConfigured(t *testing.T) {
	client := &Client{}
	_, err := client.SetSecret(context.Background(), "KEY", "VAL", "", "", "", false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestClient_RequestIdentityToken(t *testing.T) {
	t.Run("successful request", func(t *testing.T) {
		wantToken := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhZ2VudC0xMjMifQ.sig"

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/agent/identity-token", r.URL.Path)
			assert.Equal(t, "test-token", r.Header.Get("X-Scion-Agent-Token"))
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "https://vault.example.com", body["audience"])

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"token":      wantToken,
				"expires_at": "2030-01-01T00:15:00Z",
			})
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		resp, err := client.RequestIdentityToken(context.Background(), "https://vault.example.com")

		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, wantToken, resp.Token)
		assert.Equal(t, time.Date(2030, 1, 1, 0, 15, 0, 0, time.UTC), resp.ExpiresAt)
	})

	t.Run("not configured", func(t *testing.T) {
		client := &Client{}
		_, err := client.RequestIdentityToken(context.Background(), "test")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("server returns 403", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"agent not authorized to request identity tokens"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		_, err := client.RequestIdentityToken(context.Background(), "test")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
	})

	t.Run("server returns 429", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		_, err := client.RequestIdentityToken(context.Background(), "test")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "429")
	})
}

func TestClient_SetSecret_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	_, err := client.SetSecret(context.Background(), "KEY", "dmFsdWU=", "", "", "", false, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

func TestClient_SetSecret_PendingApproval(t *testing.T) {
	expires := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"key": "MY_SECRET", "scope": "user", "state": "pending", "pendingId": "pend-1",
			"expiresAt": expires, "replacesExisting": true, "message": "awaiting user approval",
		})
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	resp, err := client.SetSecret(context.Background(), "MY_SECRET", "c2VjcmV0", "", "", "user", false, boolPtr(true))
	require.NoError(t, err)
	assert.True(t, resp.Pending())
	assert.Equal(t, "pend-1", resp.PendingID)
	assert.True(t, resp.ReplacesExisting)
	assert.True(t, resp.ExpiresAt.Equal(expires))
	assert.Equal(t, "user", resp.Scope)
}

func TestClient_SetSecret_Conflicts(t *testing.T) {
	cases := []struct {
		name     string
		code     string
		contains string
		excludes string
	}{
		{"held by another agent", ErrCodeSecretPendingHeldByOtherAgent, ErrCodeSecretPendingHeldByOtherAgent, "already exists"},
		{"existing secret", "conflict", "already exists", ErrCodeSecretPendingHeldByOtherAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]string{"code": tc.code, "message": "conflict"},
				})
			}))
			defer server.Close()
			client := NewClientWithConfig(server.URL, "test-token", "agent-123")
			_, err := client.SetSecret(context.Background(), "MY_SECRET", "c2VjcmV0", "", "", "user", true, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.contains)
			assert.NotContains(t, err.Error(), tc.excludes)
		})
	}
}

func TestClient_SetSecret_PendingCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]interface{}{"code": ErrCodeSecretPendingCap, "message": "cap",
				"details": map[string]interface{}{"cap": "agent", "limit": 10}},
		})
	}))
	defer server.Close()
	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	_, err := client.SetSecret(context.Background(), "MY_SECRET", "c2VjcmV0", "", "", "user", false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), ErrCodeSecretPendingCap)
	assert.Contains(t, err.Error(), "await your approval")
	assert.NotContains(t, err.Error(), "already exists")
}

func TestClient_GetSelf_Provenance(t *testing.T) {
	cleanup := SetHubTestSandboxed()
	defer cleanup()

	const digestImage = "us-docker.pkg.dev/proj/scion/claude:v2@sha256:abcdef0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/agents/agent-123", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"phase":      "running",
			"image":      digestImage,
			"generation": 2,
			"appliedConfig": map[string]any{
				"image": "ghcr.io/example/fallback:latest",
			},
		})
	}))
	defer server.Close()

	client := NewClientWithConfig(server.URL, "test-token", "agent-123")
	self, err := client.GetSelf(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "running", self.Phase)
	assert.Equal(t, digestImage, self.Image)
	assert.Equal(t, 2, self.Generation)
	require.NotNil(t, self.AppliedConfig)
	assert.Equal(t, "ghcr.io/example/fallback:latest", self.AppliedConfig.Image)
}

func TestClient_GetHubID(t *testing.T) {
	cleanup := SetHubTestSandboxed()
	defer cleanup()

	t.Run("success sends agent token and returns trimmed hub_id", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/agent/hub", r.URL.Path)
			assert.Equal(t, "test-token", r.Header.Get("X-Scion-Agent-Token"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"hub_id": "  hub-abc123  "})
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		id, err := client.GetHubID(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "hub-abc123", id)
	})

	t.Run("404 wraps ErrHubInfoUnsupported", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		_, err := client.GetHubID(context.Background())
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrHubInfoUnsupported), "expected ErrHubInfoUnsupported, got %v", err)
	})

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("HTTP %d does not wrap ErrHubInfoUnsupported", status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"err","message":"denied"}}`))
			}))
			defer server.Close()

			client := NewClientWithConfig(server.URL, "test-token", "agent-123")
			_, err := client.GetHubID(context.Background())
			require.Error(t, err)
			assert.False(t, errors.Is(err, ErrHubInfoUnsupported), "status %d must not trigger older-hub fallback", status)
		})
	}

	t.Run("empty hub_id returns error without ErrHubInfoUnsupported", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"hub_id":""}`))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		_, err := client.GetHubID(context.Background())
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrHubInfoUnsupported))
	})

	t.Run("invalid JSON returns error without ErrHubInfoUnsupported", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
		defer server.Close()

		client := NewClientWithConfig(server.URL, "test-token", "agent-123")
		_, err := client.GetHubID(context.Background())
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrHubInfoUnsupported))
	})

	t.Run("unconfigured client returns error", func(t *testing.T) {
		var client *Client
		_, err := client.GetHubID(context.Background())
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrHubInfoUnsupported))
	})
}
