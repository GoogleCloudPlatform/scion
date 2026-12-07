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

package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSCIMService_GetAndUpdateConfig(t *testing.T) {
	var lastMethod, lastPath string
	var lastPutBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == scimConfigPath:
			_ = json.NewEncoder(w).Encode(SCIMConfig{
				Enabled:            true,
				MaxTokens:          10,
				TokenMaxExpiryDays: 365,
				RateLimitPerMinute: 120,
				DeleteMode:         "deactivate",
			})
		case r.Method == http.MethodPut && r.URL.Path == scimConfigPath:
			lastPutBody = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastPutBody))
			_ = json.NewEncoder(w).Encode(SCIMConfig{
				Enabled:            false,
				MaxTokens:          5,
				TokenMaxExpiryDays: 365,
				RateLimitPerMinute: 120,
				DeleteMode:         "safe_delete",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// GetConfig
	cfg, err := c.SCIM().GetConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, lastMethod)
	assert.Equal(t, scimConfigPath, lastPath)
	assert.True(t, cfg.Enabled)
	assert.Equal(t, 10, cfg.MaxTokens)
	assert.Equal(t, 365, cfg.TokenMaxExpiryDays)
	assert.Equal(t, 120, cfg.RateLimitPerMinute)
	assert.Equal(t, "deactivate", cfg.DeleteMode)

	// UpdateConfig nil guard
	_, err = c.SCIM().UpdateConfig(ctx, nil)
	require.Error(t, err)

	// UpdateConfig sends only non-nil fields
	enabled := false
	maxTok := 5
	mode := "safe_delete"
	updated, err := c.SCIM().UpdateConfig(ctx, &UpdateSCIMConfigRequest{
		Enabled:    &enabled,
		MaxTokens:  &maxTok,
		DeleteMode: &mode,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, lastMethod)
	assert.Equal(t, scimConfigPath, lastPath)
	assert.Equal(t, map[string]any{
		"enabled":     false,
		"max_tokens":  float64(5),
		"delete_mode": "safe_delete",
	}, lastPutBody)
	assert.False(t, updated.Enabled)
	assert.Equal(t, 5, updated.MaxTokens)
	assert.Equal(t, "safe_delete", updated.DeleteMode)
}

func TestSCIMService_ListTokens(t *testing.T) {
	created := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	expires := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	lastUsed := time.Date(2026, 6, 2, 11, 30, 0, 0, time.UTC)
	revokedAt := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)

	var lastQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.RawQuery
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, scimTokensPath, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"items": [
				{
					"id": "tok-1",
					"name": "okta-prod",
					"prefix": "scion_scim_abcdef12",
					"created_by": "admin@example.com",
					"created": "` + created.Format(time.RFC3339) + `",
					"expires_at": "` + expires.Format(time.RFC3339) + `",
					"last_used": "` + lastUsed.Format(time.RFC3339) + `",
					"revoked": true,
					"revoked_at": "` + revokedAt.Format(time.RFC3339) + `",
					"revoked_by": "secops@example.com"
				}
			],
			"nextCursor": "cur-next",
			"totalCount": 2
		}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// Nil options sends no query params.
	resp, err := c.SCIM().ListTokens(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, lastQuery)
	assert.Equal(t, "cur-next", resp.NextCursor)
	assert.Equal(t, 2, resp.TotalCount)
	require.Len(t, resp.Items, 1)
	tok := resp.Items[0]
	assert.Equal(t, "tok-1", tok.ID)
	assert.Equal(t, "okta-prod", tok.Name)
	assert.Equal(t, "scion_scim_abcdef12", tok.Prefix)
	assert.Equal(t, "admin@example.com", tok.CreatedBy)
	assert.True(t, tok.Created.Equal(created))
	require.NotNil(t, tok.ExpiresAt)
	assert.True(t, tok.ExpiresAt.Equal(expires))
	require.NotNil(t, tok.LastUsed)
	assert.True(t, tok.LastUsed.Equal(lastUsed))
	assert.True(t, tok.Revoked)
	require.NotNil(t, tok.RevokedAt)
	assert.True(t, tok.RevokedAt.Equal(revokedAt))
	assert.Equal(t, "secops@example.com", tok.RevokedBy)

	// Populated options sends include_revoked, limit, cursor.
	_, err = c.SCIM().ListTokens(ctx, &ListSCIMTokensOptions{
		IncludeRevoked: true,
		Limit:          25,
		Cursor:         "cur-1",
	})
	require.NoError(t, err)
	assert.Contains(t, lastQuery, "include_revoked=true")
	assert.Contains(t, lastQuery, "limit=25")
	assert.Contains(t, lastQuery, "cursor=cur-1")
}

func TestSCIMService_CreateToken_AndNoRetry(t *testing.T) {
	created := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	expires := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	t.Run("success and request body", func(t *testing.T) {
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, scimTokensPath, r.URL.Path)
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(CreateSCIMTokenResponse{
				SCIMToken: SCIMToken{
					ID:        "tok-new",
					Name:      "entra-id",
					Prefix:    "scion_scim_12345678",
					CreatedBy: "admin@example.com",
					Created:   created,
					ExpiresAt: &expires,
				},
				Token: "scion_scim_12345678_raw_secret_value",
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL)
		require.NoError(t, err)

		// Nil req guard
		_, err = c.SCIM().CreateToken(context.Background(), nil)
		require.Error(t, err)

		days := 30
		resp, err := c.SCIM().CreateToken(context.Background(), &CreateSCIMTokenRequest{
			Name:          "entra-id",
			ExpiresInDays: &days,
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"name":            "entra-id",
			"expires_in_days": float64(30),
		}, gotBody)
		assert.Equal(t, "tok-new", resp.ID)
		assert.Equal(t, "scion_scim_12345678_raw_secret_value", resp.Token)
	})

	t.Run("does not retry on 5xx even when WithRetry is enabled", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"boom"}}`))
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithRetry(3, time.Millisecond))
		require.NoError(t, err)

		_, err = c.SCIM().CreateToken(context.Background(), &CreateSCIMTokenRequest{Name: "once"})
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load(), "CreateToken must use postNoRetry and never duplicate-mint on 5xx")
	})
}

func TestCreateSCIMTokenResponse_LogValueRedactsToken(t *testing.T) {
	const rawSecret = "scion_scim_secret_must_never_be_logged_987654"
	exp := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	resp := &CreateSCIMTokenResponse{
		SCIMToken: SCIMToken{
			ID:        "tok-redact",
			Name:      "idp-primary",
			Prefix:    "scion_scim_secret_m",
			CreatedBy: "admin@example.com",
			Created:   time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			ExpiresAt: &exp,
		},
		Token: rawSecret,
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("created token", "resp_ptr", resp, "resp_val", *resp)

	logged := buf.String()
	assert.NotContains(t, logged, rawSecret)
	assert.Contains(t, logged, "[REDACTED]")
	assert.Contains(t, logged, "tok-redact")
	assert.Contains(t, logged, "idp-primary")
}

func TestSCIMService_RevokeAndDeleteToken(t *testing.T) {
	var lastMethod, lastRawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastRawPath = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	ctx := context.Background()

	// Empty ID guards
	require.Error(t, c.SCIM().RevokeToken(ctx, ""))
	require.Error(t, c.SCIM().RevokeToken(ctx, "   "))
	require.Error(t, c.SCIM().DeleteToken(ctx, ""))
	require.Error(t, c.SCIM().DeleteToken(ctx, "   "))

	// Revoke escapes path segments
	require.NoError(t, c.SCIM().RevokeToken(ctx, "tok/1"))
	assert.Equal(t, http.MethodPost, lastMethod)
	assert.Equal(t, "/api/v1/admin/scim/tokens/tok%2F1/revoke", lastRawPath)

	// Delete escapes path segments
	require.NoError(t, c.SCIM().DeleteToken(ctx, "tok/1"))
	assert.Equal(t, http.MethodDelete, lastMethod)
	assert.Equal(t, "/api/v1/admin/scim/tokens/tok%2F1", lastRawPath)
}

func TestSCIMService_APIErrorPropagation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"interactive session required","details":{"credential":"session_required"}}}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.SCIM().CreateToken(context.Background(), &CreateSCIMTokenRequest{Name: "test"})
	require.Error(t, err)
	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Equal(t, "session_required", apiErr.Details["credential"])
}
