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

package commands

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

func TestJiraTokenCommand_CacheAndRefresh(t *testing.T) {
	scrubScionEnv(t)
	t.Cleanup(hub.SetTokenHome(t.TempDir()))

	baseTime := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	now := baseTime

	var hubCalls atomic.Int32
	var nextToken atomic.Value
	var nextExpiry atomic.Value
	nextToken.Store("jira-tok-1")
	nextExpiry.Store(baseTime.Add(60 * time.Minute).Format(time.RFC3339))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/agents/agent-jira-1/jira-token", r.URL.Path)
		assert.Equal(t, "test-agent-jwt", r.Header.Get("X-Scion-Agent-Token"))
		hubCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      nextToken.Load().(string),
			"expires_at": nextExpiry.Load().(string),
			"cloud_id":   "cloud-123",
			"api_base":   "https://api.atlassian.com/ex/jira/cloud-123",
		})
	}))
	defer srv.Close()

	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_AGENT_ID", "agent-jira-1")
	t.Setenv("SCION_AUTH_TOKEN", "test-agent-jwt")

	cachePath := filepath.Join(t.TempDir(), ".scion-jira-token")
	origPath := jiraTokenCachePath
	origNow := jiraTokenNow
	jiraTokenCachePath = cachePath
	jiraTokenNow = func() time.Time { return now }
	t.Cleanup(func() {
		jiraTokenCachePath = origPath
		jiraTokenNow = origNow
	})

	runCmd := func() (string, error) {
		resetRootCmdState(t)
		var stdout, stderr bytes.Buffer
		rootCmd.SetOut(&stdout)
		rootCmd.SetErr(&stderr)
		rootCmd.SetArgs([]string{"jira", "token"})
		err := rootCmd.Execute()
		assert.Empty(t, stderr.String(), "unexpected stderr output")
		return stdout.String(), err
	}

	// 1. Missing cache: fetches from Hub, writes 0600 cache, prints ONLY token.
	out, err := runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-1", out)
	assert.Equal(t, int32(1), hubCalls.Load())

	info, statErr := os.Stat(cachePath)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "cache file must have mode 0600")

	// 2. Cached token with >= 5m remaining (exactly 5m remaining): returns cached without hitting Hub.
	now = baseTime.Add(55 * time.Minute)
	out, err = runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-1", out)
	assert.Equal(t, int32(1), hubCalls.Load(), "must not hit Hub when >= 5m remain")

	// 3. Cached token with < 5m remaining (4m59s): refreshes from Hub and updates cache.
	now = baseTime.Add(55*time.Minute + time.Second)
	nextToken.Store("jira-tok-2")
	nextExpiry.Store(now.Add(60 * time.Minute).Format(time.RFC3339))

	out, err = runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-2", out)
	assert.Equal(t, int32(2), hubCalls.Load())

	// Subsequent call hits updated cache without calling Hub again.
	out, err = runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-2", out)
	assert.Equal(t, int32(2), hubCalls.Load())

	// 4. Corrupt cache file: refreshes from Hub and repairs cache with 0600.
	require.NoError(t, os.WriteFile(cachePath, []byte("{corrupt json"), 0o600))
	nextToken.Store("jira-tok-3")
	nextExpiry.Store(now.Add(60 * time.Minute).Format(time.RFC3339))

	out, err = runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-3", out)
	assert.Equal(t, int32(3), hubCalls.Load())

	info, statErr = os.Stat(cachePath)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// 5. Empty token in cache JSON: refreshes from Hub.
	require.NoError(t, os.WriteFile(cachePath, []byte(`{"token":"","expires_at":"2099-01-01T00:00:00Z"}`), 0o600))
	nextToken.Store("jira-tok-4")
	out, err = runCmd()
	require.NoError(t, err)
	assert.Equal(t, "jira-tok-4", out)
	assert.Equal(t, int32(4), hubCalls.Load())
}
