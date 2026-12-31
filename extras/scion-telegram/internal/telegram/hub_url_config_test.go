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
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newProjectsHubServer(t *testing.T, projects []hubProject) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubProjectsResponse{Projects: projects})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestV2_ReconfigureEmptyHubURL_RejectedAndPreservesStateChangeDMDelivery(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	hubSrv := newProjectsHubServer(t, []hubProject{{ID: "proj-1", Name: "Alpha", Slug: "alpha"}})
	dbPath := filepath.Join(t.TempDir(), "test.db")

	var logBuf lockedBuffer
	b := NewV2(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { _ = b.Close() })

	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      hubSrv.URL,
		"broker_id":    "broker-1",
		"db_path":      dbPath,
	}))

	ctx := context.Background()
	require.NoError(t, b.store.SaveUserMapping(ctx, &TelegramUserMapping{
		TelegramUserID: "456",
		ScionUserID:    "user-alice",
		ScionEmail:     "alice@example.com",
	}))

	// Reconfiguring with an empty hub_url must fail loudly and keep the
	// previous valid configuration intact.
	err := b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      "",
		"broker_id":    "broker-1",
		"db_path":      dbPath,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub_url")
	assert.Equal(t, hubSrv.URL, b.hubURL)

	// State-change DM must still be delivered using the preserved Hub base URL.
	msg := stateChangeFor("user:alice@example.com")
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", msg))

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1, "state-change DM should be delivered; logs: %s", logBuf.String())
	assert.Equal(t, int64(456), sent[0].ChatID)
	assert.NotContains(t, logBuf.String(), "unsupported protocol scheme")
}

func TestV2_Configure_InvalidOrMissingHubURL(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)

	cases := []struct {
		name      string
		extra     map[string]string
		wantError bool
	}{
		{
			name:      "empty hub_url",
			extra:     map[string]string{"hub_url": ""},
			wantError: true,
		},
		{
			name:      "whitespace hub_url",
			extra:     map[string]string{"hub_url": "   "},
			wantError: true,
		},
		{
			name:      "relative path hub_url",
			extra:     map[string]string{"hub_url": "/api/v1"},
			wantError: true,
		},
		{
			name:      "missing scheme hub_url",
			extra:     map[string]string{"hub_url": "hub.example.test"},
			wantError: true,
		},
		{
			name:      "missing hub_url with broker_id",
			extra:     map[string]string{"broker_id": "broker-1"},
			wantError: true,
		},
		{
			name:      "missing hub_url with hmac_key",
			extra:     map[string]string{"hmac_key": "c2VjcmV0"},
			wantError: true,
		},
		{
			name:      "valid https hub_url",
			extra:     map[string]string{"hub_url": "https://hub.example.test", "broker_id": "broker-1"},
			wantError: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := NewV2(slog.Default())
			t.Cleanup(func() { _ = b.Close() })

			cfg := map[string]string{
				"bot_token":    "test-token",
				"api_base_url": tgSrv.srv.URL,
				"db_path":      filepath.Join(t.TempDir(), "test.db"),
			}
			for k, v := range tc.extra {
				cfg[k] = v
			}
			err := b.Configure(cfg)
			if tc.wantError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "hub_url")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestV2_Phase1UnconfiguredHubURL_DoesNotCacheFailureAndDeliversAfterPhase2(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	hubSrv := newProjectsHubServer(t, []hubProject{{ID: "proj-1", Name: "Alpha", Slug: "alpha"}})
	dbPath := filepath.Join(t.TempDir(), "test.db")

	var logBuf lockedBuffer
	b := NewV2(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { _ = b.Close() })

	// Phase 1: startup before hub credentials are injected.
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"db_path":      dbPath,
	}))

	ctx := context.Background()
	require.NoError(t, b.store.SaveUserMapping(ctx, &TelegramUserMapping{
		TelegramUserID: "456",
		ScionUserID:    "user-alice",
		ScionEmail:     "alice@example.com",
	}))

	// A state-change DM during Phase 1 fails closed without producing an
	// "unsupported protocol scheme" HTTP error and without caching the
	// misconfiguration failure for the full failure TTL.
	msg1 := &messages.StructuredMessage{
		Type:      messages.TypeStateChange,
		Sender:    "agent:coder",
		Recipient: "user:alice@example.com",
		Msg:       "Agent is now idle (phase 1)",
	}
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", msg1))
	assert.Empty(t, tgSrv.getSentMessages())
	assert.NotContains(t, logBuf.String(), "unsupported protocol scheme")

	b.userProjectsMu.Lock()
	_, cached := b.userProjects["user:alice@example.com"]
	b.userProjectsMu.Unlock()
	assert.False(t, cached, "unconfigured hub_url failure must not be cached for the failure TTL")

	// Phase 2: inject hub_url; the very next state-change DM must be delivered
	// immediately without waiting for any cache TTL to expire.
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      hubSrv.URL,
		"broker_id":    "broker-1",
		"db_path":      dbPath,
	}))

	msg2 := &messages.StructuredMessage{
		Type:      messages.TypeStateChange,
		Sender:    "agent:coder",
		Recipient: "user:alice@example.com",
		Msg:       "Agent is now idle (phase 2)",
	}
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.coder.messages", msg2))

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(456), sent[0].ChatID)
}

func TestHTTPHubClient_EmptyHubURL_ReturnsClearConfigError(t *testing.T) {
	c := NewHTTPHubClient("", "", "", nil)
	_, err := c.ListProjectsForUser(context.Background(), "user:alice@example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub_url")
	assert.NotContains(t, err.Error(), "unsupported protocol scheme")
}
