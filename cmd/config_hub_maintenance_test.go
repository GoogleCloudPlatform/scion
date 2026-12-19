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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMaintenanceHub struct {
	enabled  bool
	message  string
	status   int
	errBody  string
	requests []struct {
		Method string
		Path   string
		Body   map[string]json.RawMessage
	}
}

func newFakeMaintenanceHub(t *testing.T, enabled bool, message string) (*fakeMaintenanceHub, hubclient.AdminSettingsService) {
	t.Helper()
	f := &fakeMaintenanceHub{enabled: enabled, message: message}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := struct {
			Method string
			Path   string
			Body   map[string]json.RawMessage
		}{Method: r.Method, Path: r.URL.Path}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			require.NoError(t, json.Unmarshal(b, &rec.Body))
		}
		f.requests = append(f.requests, rec)

		w.Header().Set("Content-Type", "application/json")
		if f.status >= 400 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.errBody)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"enabled": f.enabled,
				"message": f.message,
			})
		case http.MethodPut:
			if raw, ok := rec.Body["enabled"]; ok {
				var v bool
				require.NoError(t, json.Unmarshal(raw, &v))
				f.enabled = v
			}
			if raw, ok := rec.Body["message"]; ok {
				var msg string
				require.NoError(t, json.Unmarshal(raw, &msg))
				f.message = msg
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"enabled": f.enabled,
				"message": f.message,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return f, c.AdminSettings()
}

func withOutputFormat(t *testing.T, format string) {
	t.Helper()
	prev := outputFormat
	outputFormat = format
	t.Cleanup(func() { outputFormat = prev })
}

func TestConfigHubMaintenance_GetFormats(t *testing.T) {
	t.Run("text enabled with message", func(t *testing.T) {
		withOutputFormat(t, "")
		_, svc := newFakeMaintenanceHub(t, true, "Scheduled upgrade")
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceGet(context.Background(), svc, &out, &errw))
		assert.Contains(t, out.String(), "Maintenance mode: enabled")
		assert.Contains(t, out.String(), "Scheduled upgrade")
	})

	t.Run("text disabled empty message", func(t *testing.T) {
		withOutputFormat(t, "")
		_, svc := newFakeMaintenanceHub(t, false, "")
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceGet(context.Background(), svc, &out, &errw))
		assert.Contains(t, out.String(), "Maintenance mode: disabled")
		assert.NotContains(t, out.String(), "Message:")
	})

	t.Run("json", func(t *testing.T) {
		withOutputFormat(t, "json")
		_, svc := newFakeMaintenanceHub(t, true, "DB migration")
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceGet(context.Background(), svc, &out, &errw))
		var got hubclient.MaintenanceState
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.True(t, got.Enabled)
		assert.Equal(t, "DB migration", got.Message)
	})

	t.Run("yaml", func(t *testing.T) {
		withOutputFormat(t, "yaml")
		_, svc := newFakeMaintenanceHub(t, false, "Maintenance")
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceGet(context.Background(), svc, &out, &errw))
		assert.Contains(t, out.String(), "enabled: false")
		assert.Contains(t, out.String(), "message: Maintenance")
	})
}

func TestConfigHubMaintenance_UpdateSemantics(t *testing.T) {
	t.Run("enable only preserves existing message", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeMaintenanceHub(t, false, "Existing notice")
		enabled := true
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceUpdate(context.Background(), svc, &out, &errw, &hubclient.UpdateMaintenanceRequest{
			Enabled: &enabled,
		}))
		require.Len(t, f.requests, 1)
		_, hasMessage := f.requests[0].Body["message"]
		assert.False(t, hasMessage, "message must be omitted when not set")
		assert.True(t, f.enabled)
		assert.Equal(t, "Existing notice", f.message)
		assert.Contains(t, out.String(), "Maintenance mode: enabled")
	})

	t.Run("clear message sends explicit empty string", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeMaintenanceHub(t, true, "Old notice")
		empty := ""
		var out, errw bytes.Buffer
		require.NoError(t, runConfigHubMaintenanceUpdate(context.Background(), svc, &out, &errw, &hubclient.UpdateMaintenanceRequest{
			Message: &empty,
		}))
		require.Len(t, f.requests, 1)
		rawMsg, hasMessage := f.requests[0].Body["message"]
		require.True(t, hasMessage, "message must be present as empty string to clear it")
		assert.JSONEq(t, `""`, string(rawMsg))
		assert.True(t, f.enabled, "enabled must be preserved")
		assert.Equal(t, "", f.message)
	})

	t.Run("forbidden error reported", func(t *testing.T) {
		withOutputFormat(t, "")
		f, svc := newFakeMaintenanceHub(t, false, "")
		f.status = http.StatusForbidden
		f.errBody = `{"error":{"code":"forbidden","message":"admin only"}}`
		enabled := true
		var out, errw bytes.Buffer
		err := runConfigHubMaintenanceUpdate(context.Background(), svc, &out, &errw, &hubclient.UpdateMaintenanceRequest{
			Enabled: &enabled,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "admin only")
	})
}

func TestConfigHubMaintenance_FlagValidation(t *testing.T) {
	t.Run("set requires at least one flag", func(t *testing.T) {
		err := configHubMaintenanceSetCmd.RunE(configHubMaintenanceSetCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "specify at least one of --enabled, --message, or --clear-message")
	})

	t.Run("set rejects message and clear-message together", func(t *testing.T) {
		require.NoError(t, configHubMaintenanceSetCmd.Flags().Set("message", "hi"))
		require.NoError(t, configHubMaintenanceSetCmd.Flags().Set("clear-message", "true"))
		t.Cleanup(func() {
			_ = configHubMaintenanceSetCmd.Flags().Set("message", "")
			configHubMaintenanceSetCmd.Flags().Lookup("message").Changed = false
			_ = configHubMaintenanceSetCmd.Flags().Set("clear-message", "false")
			configHubMaintenanceSetCmd.Flags().Lookup("clear-message").Changed = false
		})
		err := configHubMaintenanceSetCmd.RunE(configHubMaintenanceSetCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--message and --clear-message cannot be used together")
	})

	t.Run("buildMaintenanceUpdateRequest reads cmd flags cleanly", func(t *testing.T) {
		newSetCmd := func() *cobra.Command {
			c := &cobra.Command{Use: "set"}
			c.Flags().Bool("enabled", false, "")
			c.Flags().String("message", "", "")
			c.Flags().Bool("clear-message", false, "")
			return c
		}

		c1 := newSetCmd()
		require.NoError(t, c1.Flags().Set("enabled", "true"))
		req, err := buildMaintenanceUpdateRequest(c1, nil)
		require.NoError(t, err)
		require.NotNil(t, req.Enabled)
		assert.True(t, *req.Enabled)
		assert.Nil(t, req.Message)

		c2 := newSetCmd()
		require.NoError(t, c2.Flags().Set("clear-message", "true"))
		req, err = buildMaintenanceUpdateRequest(c2, nil)
		require.NoError(t, err)
		assert.Nil(t, req.Enabled)
		require.NotNil(t, req.Message)
		assert.Equal(t, "", *req.Message)

		c3 := newSetCmd()
		require.NoError(t, c3.Flags().Set("message", "Scheduled upgrade"))
		forced := true
		req, err = buildMaintenanceUpdateRequest(c3, &forced)
		require.NoError(t, err)
		require.NotNil(t, req.Enabled)
		assert.True(t, *req.Enabled)
		require.NotNil(t, req.Message)
		assert.Equal(t, "Scheduled upgrade", *req.Message)
	})

	t.Run("writeMaintenanceState rejects nil state", func(t *testing.T) {
		var out bytes.Buffer
		err := writeMaintenanceState(&out, "", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty maintenance state")
	})
}

func TestConfigHub_GatesAndRegistration(t *testing.T) {
	paths := [][]string{
		{"config", "hub"},
		{"config", "hub", "maintenance"},
		{"config", "hub", "maintenance", "get"},
		{"config", "hub", "maintenance", "set"},
		{"config", "hub", "maintenance", "on"},
		{"config", "hub", "maintenance", "off"},
		{"config", "hub", "skills"},
		{"config", "hub", "skills", "list"},
		{"config", "hub", "skills", "add"},
		{"config", "hub", "skills", "remove"},
		{"config", "hub", "skills", "set"},
	}

	for _, parts := range paths {
		assert.True(t, resolveCLIPath(rootCmd, parts), "command %v must be registered on rootCmd", parts)
	}

	dotPaths := []string{
		"config.hub",
		"config.hub.maintenance",
		"config.hub.maintenance.get",
		"config.hub.maintenance.set",
		"config.hub.maintenance.on",
		"config.hub.maintenance.off",
		"config.hub.skills",
		"config.hub.skills.list",
		"config.hub.skills.add",
		"config.hub.skills.remove",
		"config.hub.skills.set",
	}

	for _, p := range dotPaths {
		assert.False(t, agentAllowed[p], "%s must be human-only (not in agentAllowed)", p)
		assert.True(t, windowsAllowed[p], "%s must be allowed on all platforms (in windowsAllowed)", p)
	}
}
