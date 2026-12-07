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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubSCIMService struct {
	getCfgResp    *hubclient.SCIMConfig
	getCfgErr     error
	updateCfgResp *hubclient.SCIMConfig
	updateCfgErr  error
	lastUpdateReq *hubclient.UpdateSCIMConfigRequest

	listResp       *hubclient.ListSCIMTokensResponse
	listErr        error
	lastListOpts   *hubclient.ListSCIMTokensOptions
	createResp     *hubclient.CreateSCIMTokenResponse
	createErr      error
	lastCreateReq  *hubclient.CreateSCIMTokenRequest
	revokeErr      error
	lastRevokeID   string
	deleteErr      error
	lastDeleteID   string
	deleteCalls    int
}

func (s *stubSCIMService) GetConfig(_ context.Context) (*hubclient.SCIMConfig, error) {
	if s.getCfgErr != nil {
		return nil, s.getCfgErr
	}
	return s.getCfgResp, nil
}

func (s *stubSCIMService) UpdateConfig(_ context.Context, req *hubclient.UpdateSCIMConfigRequest) (*hubclient.SCIMConfig, error) {
	s.lastUpdateReq = req
	if s.updateCfgErr != nil {
		return nil, s.updateCfgErr
	}
	return s.updateCfgResp, nil
}

func (s *stubSCIMService) ListTokens(_ context.Context, opts *hubclient.ListSCIMTokensOptions) (*hubclient.ListSCIMTokensResponse, error) {
	s.lastListOpts = opts
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.listResp, nil
}

func (s *stubSCIMService) CreateToken(_ context.Context, req *hubclient.CreateSCIMTokenRequest) (*hubclient.CreateSCIMTokenResponse, error) {
	s.lastCreateReq = req
	if s.createErr != nil {
		return nil, s.createErr
	}
	return s.createResp, nil
}

func (s *stubSCIMService) RevokeToken(_ context.Context, id string) error {
	s.lastRevokeID = id
	return s.revokeErr
}

func (s *stubSCIMService) DeleteToken(_ context.Context, id string) error {
	s.deleteCalls++
	s.lastDeleteID = id
	return s.deleteErr
}

func saveSCIMOutputGlobals(t *testing.T) {
	t.Helper()
	prevFormat, prevJSON := outputFormat, outputJSONFlag
	t.Cleanup(func() {
		outputFormat = prevFormat
		outputJSONFlag = prevJSON
	})
	outputFormat = ""
	outputJSONFlag = false
}

func TestHubSCIMConfigShow_TextJSONAndYAML(t *testing.T) {
	saveSCIMOutputGlobals(t)

	svc := &stubSCIMService{
		getCfgResp: &hubclient.SCIMConfig{
			Enabled:            true,
			MaxTokens:          10,
			TokenMaxExpiryDays: 365,
			RateLimitPerMinute: 120,
			DeleteMode:         "deactivate",
		},
	}

	// Text mode with derived SCIM Base URL
	var out bytes.Buffer
	require.NoError(t, runHubSCIMConfigShow(context.Background(), svc, "https://hub.example.com/", &out))
	got := out.String()
	assert.Contains(t, got, "Enabled:                 true")
	assert.Contains(t, got, "Delete Mode:             deactivate")
	assert.Contains(t, got, "Max Tokens:              10")
	assert.Contains(t, got, "Token Max Expiry (days): 365")
	assert.Contains(t, got, "Rate Limit (req/min):    120")
	assert.Contains(t, got, "SCIM Base URL:           https://hub.example.com/scim/v2")

	// JSON mode (--format json)
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubSCIMConfigShow(context.Background(), svc, "https://hub.example.com", &out))
	var decoded hubclient.SCIMConfig
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, *svc.getCfgResp, decoded)

	// JSON mode (--json shorthand)
	outputFormat = ""
	outputJSONFlag = true
	out.Reset()
	require.NoError(t, runHubSCIMConfigShow(context.Background(), svc, "https://hub.example.com", &out))
	decoded = hubclient.SCIMConfig{}
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, *svc.getCfgResp, decoded)

	// YAML mode
	outputJSONFlag = false
	outputFormat = "yaml"
	out.Reset()
	require.NoError(t, runHubSCIMConfigShow(context.Background(), svc, "https://hub.example.com", &out))
	assert.Contains(t, out.String(), "delete_mode: deactivate")
	assert.Contains(t, out.String(), "rate_limit_per_minute: 120")
}

func TestHubSCIMConfigSet_FlagsAndExecution(t *testing.T) {
	saveSCIMOutputGlobals(t)

	newTestSetCmd := func(t *testing.T, args ...string) *cobra.Command {
		t.Helper()
		cmd := &cobra.Command{Use: "set"}
		f := cmd.Flags()
		f.Bool("enabled", false, "")
		f.String("delete-mode", "", "")
		f.Int("max-tokens", 0, "")
		f.Int("token-max-expiry-days", 0, "")
		f.Int("rate-limit", 0, "")
		require.NoError(t, cmd.ParseFlags(args))
		return cmd
	}

	t.Run("rejects zero flags changed", func(t *testing.T) {
		cmd := newTestSetCmd(t)
		_, err := buildHubSCIMConfigSetRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one setting flag")
	})

	t.Run("rejects invalid delete mode", func(t *testing.T) {
		cmd := newTestSetCmd(t, "--delete-mode", "hard_delete")
		_, err := buildHubSCIMConfigSetRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deactivate")
		assert.Contains(t, err.Error(), "safe_delete")
	})

	t.Run("sends only changed flags", func(t *testing.T) {
		cmd := newTestSetCmd(t, "--enabled=false", "--delete-mode", "safe_delete", "--rate-limit", "60")
		req, err := buildHubSCIMConfigSetRequest(cmd)
		require.NoError(t, err)
		require.NotNil(t, req.Enabled)
		assert.False(t, *req.Enabled)
		require.NotNil(t, req.DeleteMode)
		assert.Equal(t, "safe_delete", *req.DeleteMode)
		require.NotNil(t, req.RateLimitPerMinute)
		assert.Equal(t, 60, *req.RateLimitPerMinute)
		assert.Nil(t, req.MaxTokens)
		assert.Nil(t, req.TokenMaxExpiryDays)

		svc := &stubSCIMService{
			updateCfgResp: &hubclient.SCIMConfig{
				Enabled:            false,
				DeleteMode:         "safe_delete",
				MaxTokens:          10,
				TokenMaxExpiryDays: 365,
				RateLimitPerMinute: 60,
			},
		}
		var out bytes.Buffer
		require.NoError(t, runHubSCIMConfigSet(context.Background(), svc, "https://hub.example.com", req, &out))
		assert.Equal(t, req, svc.lastUpdateReq)
		assert.Contains(t, out.String(), "Delete Mode:             safe_delete")
		assert.Contains(t, out.String(), "Rate Limit (req/min):    60")
	})
}

func TestHubSCIMTokensList_TextAndJSON(t *testing.T) {
	saveSCIMOutputGlobals(t)
	clitime.SetZone(time.UTC)

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	created := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	futureExp := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	pastExp := time.Date(2026, 6, 10, 10, 0, 0, 0, time.UTC)
	lastUsed := time.Date(2026, 6, 14, 8, 30, 0, 0, time.UTC)

	t.Run("empty list", func(t *testing.T) {
		svc := &stubSCIMService{listResp: &hubclient.ListSCIMTokensResponse{Items: []hubclient.SCIMToken{}}}
		var out bytes.Buffer
		require.NoError(t, runHubSCIMTokensList(context.Background(), svc, &hubclient.ListSCIMTokensOptions{Limit: 100}, now, &out))
		assert.Contains(t, out.String(), "No SCIM bearer tokens found.")
	})

	t.Run("populated table with statuses and cursor", func(t *testing.T) {
		svc := &stubSCIMService{
			listResp: &hubclient.ListSCIMTokensResponse{
				Items: []hubclient.SCIMToken{
					{
						ID:        "tok-active",
						Name:      "okta-prod",
						Prefix:    "scion_scim_aaaa1111",
						CreatedBy: "admin@example.com",
						Created:   created,
						ExpiresAt: &futureExp,
						LastUsed:  &lastUsed,
					},
					{
						ID:        "tok-expired",
						Name:      "old-idp",
						Prefix:    "scion_scim_bbbb2222",
						Created:   created,
						ExpiresAt: &pastExp,
					},
					{
						ID:        "tok-revoked",
						Name:      "revoked-idp",
						Prefix:    "scion_scim_cccc3333",
						Created:   created,
						ExpiresAt: &futureExp,
						Revoked:   true,
					},
				},
				NextCursor: "cur-page-2",
				TotalCount: 4,
			},
		}
		var out bytes.Buffer
		require.NoError(t, runHubSCIMTokensList(context.Background(), svc, &hubclient.ListSCIMTokensOptions{IncludeRevoked: true, Limit: 100}, now, &out))
		got := out.String()
		assert.Contains(t, got, "ID")
		assert.Contains(t, got, "tok-active")
		assert.Contains(t, got, "active")
		assert.Contains(t, got, "tok-expired")
		assert.Contains(t, got, "expired")
		assert.Contains(t, got, "tok-revoked")
		assert.Contains(t, got, "revoked")
		assert.Contains(t, got, clitime.Format(created, clitime.Full))
		assert.Contains(t, got, clitime.Format(lastUsed, clitime.Full))
		assert.Contains(t, got, "--cursor cur-page-2")

		// JSON output
		outputFormat = "json"
		out.Reset()
		require.NoError(t, runHubSCIMTokensList(context.Background(), svc, &hubclient.ListSCIMTokensOptions{Limit: 100}, now, &out))
		var decoded hubclient.ListSCIMTokensResponse
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, "cur-page-2", decoded.NextCursor)
		assert.Equal(t, 4, decoded.TotalCount)
		assert.Len(t, decoded.Items, 3)
	})
}

func TestHubSCIMTokensCreate_ValidationAndOutput(t *testing.T) {
	saveSCIMOutputGlobals(t)
	clitime.SetZone(time.UTC)

	newTestCreateCmd := func(t *testing.T, args ...string) *cobra.Command {
		t.Helper()
		cmd := &cobra.Command{Use: "create"}
		f := cmd.Flags()
		f.String("name", "", "")
		f.Int("expires-in-days", 0, "")
		f.String("expires-at", "", "")
		require.NoError(t, cmd.ParseFlags(args))
		return cmd
	}

	t.Run("rejects empty name", func(t *testing.T) {
		cmd := newTestCreateCmd(t, "--name", "   ")
		_, err := buildHubSCIMTokenCreateRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--name is required")
	})

	t.Run("rejects both expiry flags", func(t *testing.T) {
		cmd := newTestCreateCmd(t, "--name", "okta", "--expires-in-days", "30", "--expires-at", "2026-12-31T00:00:00Z")
		_, err := buildHubSCIMTokenCreateRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})

	t.Run("rejects invalid expires-at RFC3339", func(t *testing.T) {
		cmd := newTestCreateCmd(t, "--name", "okta", "--expires-at", "not-a-timestamp")
		_, err := buildHubSCIMTokenCreateRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "RFC3339")
	})

	t.Run("rejects non-positive expires-in-days", func(t *testing.T) {
		cmd := newTestCreateCmd(t, "--name", "okta", "--expires-in-days", "0")
		_, err := buildHubSCIMTokenCreateRequest(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "positive integer")
	})

	t.Run("builds expires-at and prints one-time token only to stdout", func(t *testing.T) {
		cmd := newTestCreateCmd(t, "--name", "okta-prod", "--expires-at", "2026-12-31T00:00:00Z")
		req, err := buildHubSCIMTokenCreateRequest(cmd)
		require.NoError(t, err)
		assert.Equal(t, "okta-prod", req.Name)
		require.NotNil(t, req.ExpiresAt)
		assert.Equal(t, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), *req.ExpiresAt)
		assert.Nil(t, req.ExpiresInDays)

		const rawToken = "scion_scim_12345678_raw_one_time_secret"
		exp := *req.ExpiresAt
		svc := &stubSCIMService{
			createResp: &hubclient.CreateSCIMTokenResponse{
				SCIMToken: hubclient.SCIMToken{
					ID:        "tok-created",
					Name:      "okta-prod",
					Prefix:    "scion_scim_12345678",
					ExpiresAt: &exp,
				},
				Token: rawToken,
			},
		}

		// Text output
		var out bytes.Buffer
		require.NoError(t, runHubSCIMTokensCreate(context.Background(), svc, req, &out))
		assert.Equal(t, 1, strings.Count(out.String(), rawToken))
		assert.Contains(t, out.String(), "Save this token now; it will not be shown again.")

		// JSON output
		outputFormat = "json"
		out.Reset()
		require.NoError(t, runHubSCIMTokensCreate(context.Background(), svc, req, &out))
		var decoded hubclient.CreateSCIMTokenResponse
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, rawToken, decoded.Token)
		assert.Equal(t, "tok-created", decoded.ID)
	})
}

func TestHubSCIMTokensRevoke_TextAndJSON(t *testing.T) {
	saveSCIMOutputGlobals(t)

	svc := &stubSCIMService{}
	var out bytes.Buffer
	require.NoError(t, runHubSCIMTokensRevoke(context.Background(), svc, "tok-123", &out))
	assert.Equal(t, "tok-123", svc.lastRevokeID)
	assert.Contains(t, out.String(), "Revoked SCIM bearer token tok-123.")

	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubSCIMTokensRevoke(context.Background(), svc, "tok-123", &out))
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, true, decoded["revoked"])
	assert.Equal(t, "tok-123", decoded["id"])
}

func TestHubSCIMTokensDelete_ConfirmationAndJSON(t *testing.T) {
	saveSCIMOutputGlobals(t)

	t.Run("fails safely in nonInteractive mode without --yes or --force", func(t *testing.T) {
		svc := &stubSCIMService{}
		var out bytes.Buffer
		err := runHubSCIMTokensDelete(context.Background(), svc, "tok-del", scimDeleteConfirm{
			NonInteractive: true,
			Interactive:    false,
		}, &out)
		require.ErrorIs(t, err, errSCIMDeleteNeedsConfirmation)
		assert.Zero(t, svc.deleteCalls)
	})

	t.Run("declined prompt cancels without deleting", func(t *testing.T) {
		svc := &stubSCIMService{}
		var out bytes.Buffer
		prompted := false
		err := runHubSCIMTokensDelete(context.Background(), svc, "tok-del", scimDeleteConfirm{
			Interactive: true,
			Ask: func(prompt string) bool {
				prompted = true
				assert.Contains(t, prompt, "tok-del")
				return false
			},
		}, &out)
		require.Error(t, err)
		assert.True(t, prompted)
		assert.Zero(t, svc.deleteCalls)
	})

	t.Run("accepted prompt deletes and prints text confirmation", func(t *testing.T) {
		svc := &stubSCIMService{}
		var out bytes.Buffer
		err := runHubSCIMTokensDelete(context.Background(), svc, "tok-del", scimDeleteConfirm{
			Interactive: true,
			Ask:         func(string) bool { return true },
		}, &out)
		require.NoError(t, err)
		assert.Equal(t, 1, svc.deleteCalls)
		assert.Equal(t, "tok-del", svc.lastDeleteID)
		assert.Contains(t, out.String(), "Deleted SCIM bearer token tok-del.")
	})

	t.Run("--yes bypasses prompt and JSON emits deleted true", func(t *testing.T) {
		outputFormat = "json"
		svc := &stubSCIMService{}
		var out bytes.Buffer
		err := runHubSCIMTokensDelete(context.Background(), svc, "tok-yes", scimDeleteConfirm{
			Yes:            true,
			NonInteractive: true,
			Interactive:    false,
		}, &out)
		require.NoError(t, err)
		assert.Equal(t, 1, svc.deleteCalls)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, true, decoded["deleted"])
		assert.Equal(t, "tok-yes", decoded["id"])
	})

	t.Run("--force bypasses prompt", func(t *testing.T) {
		outputFormat = ""
		svc := &stubSCIMService{}
		var out bytes.Buffer
		err := runHubSCIMTokensDelete(context.Background(), svc, "tok-force", scimDeleteConfirm{
			Force:          true,
			NonInteractive: true,
			Interactive:    false,
		}, &out)
		require.NoError(t, err)
		assert.Equal(t, 1, svc.deleteCalls)
		assert.Equal(t, "tok-force", svc.lastDeleteID)
	})
}

func TestFormatSCIMError_ActionableHints(t *testing.T) {
	t.Run("403 session_required hints interactive login", func(t *testing.T) {
		err := formatSCIMError(&apiclient.APIError{
			StatusCode: http.StatusForbidden,
			Code:       "forbidden",
			Message:    "interactive session required",
			Details:    map[string]interface{}{"credential": "session_required"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scion hub auth login")
		assert.Contains(t, err.Error(), "SCION_HUB_TOKEN")
	})

	t.Run("404 on collection hints experiment disabled", func(t *testing.T) {
		err := formatSCIMError(&apiclient.APIError{
			StatusCode: http.StatusNotFound,
			Code:       "not_found",
			Message:    "Not found",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hub.scim_provisioning")
	})

	t.Run("404 on specific missing token does not claim experiment disabled", func(t *testing.T) {
		err := formatSCIMTokenItemError(&apiclient.APIError{
			StatusCode: http.StatusNotFound,
			Code:       "not_found",
			Message:    "SCIM token not found",
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "hub.scim_provisioning")
	})

	t.Run("409 revision_conflict hints retry", func(t *testing.T) {
		err := formatSCIMError(&apiclient.APIError{
			StatusCode: http.StatusConflict,
			Code:       "revision_conflict",
			Message:    "modified concurrently",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "concurrently")
	})

	t.Run("409 max tokens hints token limit", func(t *testing.T) {
		err := formatSCIMError(&apiclient.APIError{
			StatusCode: http.StatusConflict,
			Code:       "conflict",
			Message:    "active SCIM token limit reached (10)",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--max-tokens")
	})

	t.Run("501 hints file-backed mode unsupported", func(t *testing.T) {
		err := formatSCIMError(&apiclient.APIError{
			StatusCode: http.StatusNotImplemented,
			Code:       "not_implemented",
			Message:    "Updating SCIM settings requires DB-backed operational settings",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file-backed")
	})
}

func TestHubSCIMCommands_ModeAndPlatformGates(t *testing.T) {
	assert.Contains(t, hubSCIMTokensCmd.Aliases, "token")

	paths := []string{
		"hub.scim",
		"hub.scim.config",
		"hub.scim.config.show",
		"hub.scim.config.set",
		"hub.scim.tokens",
		"hub.scim.tokens.list",
		"hub.scim.tokens.create",
		"hub.scim.tokens.revoke",
		"hub.scim.tokens.delete",
	}
	for _, p := range paths {
		assert.False(t, agentAllowed[p], "%q must not be allowed in agent mode", p)
		assert.True(t, windowsAllowed[p], "%q must be allowed on Windows (client-only Hub API)", p)
	}
}
