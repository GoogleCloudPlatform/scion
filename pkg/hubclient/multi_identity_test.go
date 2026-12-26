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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserService_MultiIdentityProfileEndpoints(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("ListMyIdentities", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/users/me/identities", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ListIdentitiesResponse{
				Identities: []LinkedIdentity{
					{
						ID:               "id-1",
						Provider:         "google",
						Email:            "alice@example.com",
						EmailVerified:    true,
						HostedDomain:     "example.com",
						IsPrimary:        true,
						IsCurrentSession: true,
						CreatedAt:        now,
						LastLoginAt:      &now,
					},
				},
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().ListMyIdentities(context.Background())
		require.NoError(t, err)
		require.Len(t, resp.Identities, 1)
		assert.Equal(t, "id-1", resp.Identities[0].ID)
		assert.Equal(t, "alice@example.com", resp.Identities[0].Email)
		assert.True(t, resp.Identities[0].IsPrimary)
		assert.True(t, resp.Identities[0].IsCurrentSession)
	})

	t.Run("StartIdentityLink", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/users/me/identities/link/start", r.URL.Path)
			var req LinkIdentityStartRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "/profile/settings", req.RedirectAfter)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(LinkIdentityStartResponse{
				AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth?state=abc",
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().StartIdentityLink(context.Background(), &LinkIdentityStartRequest{RedirectAfter: "/profile/settings"})
		require.NoError(t, err)
		assert.Equal(t, "https://accounts.google.com/o/oauth2/v2/auth?state=abc", resp.AuthorizeURL)
	})

	t.Run("SetPrimaryIdentity", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "/api/v1/users/me/identities/id-2/primary", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(LinkedIdentity{
				ID:            "id-2",
				Provider:      "google",
				Email:         "alice@gmail.com",
				EmailVerified: true,
				IsPrimary:     true,
				CreatedAt:     now,
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().SetPrimaryIdentity(context.Background(), "id-2")
		require.NoError(t, err)
		assert.Equal(t, "id-2", resp.ID)
		assert.True(t, resp.IsPrimary)
	})

	t.Run("UnlinkMyIdentity without body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Equal(t, "/api/v1/users/me/identities/id-2", r.URL.Path)
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.Empty(t, raw)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UnlinkIdentityResponse{
				UnlinkedIdentityID: "id-2",
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().UnlinkMyIdentity(context.Background(), "id-2", nil)
		require.NoError(t, err)
		assert.Equal(t, "id-2", resp.UnlinkedIdentityID)
	})

	t.Run("UnlinkMyIdentity with newPrimaryIdentityId", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Equal(t, "/api/v1/users/me/identities/id-1", r.URL.Path)
			var req UnlinkIdentityRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "id-2", req.NewPrimaryIdentityID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UnlinkIdentityResponse{
				UnlinkedIdentityID:        "id-1",
				NewPrimaryIdentityID:      "id-2",
				RoleDemoted:               true,
				CurrentSessionInvalidated: true,
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().UnlinkMyIdentity(context.Background(), "id-1", &UnlinkIdentityRequest{NewPrimaryIdentityID: "id-2"})
		require.NoError(t, err)
		assert.Equal(t, "id-1", resp.UnlinkedIdentityID)
		assert.Equal(t, "id-2", resp.NewPrimaryIdentityID)
		assert.True(t, resp.RoleDemoted)
		assert.True(t, resp.CurrentSessionInvalidated)
	})
}

func TestUserService_AdminIdentitiesAndMergeEndpoints(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("AdminListUserIdentities", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/admin/users/user-1/identities", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ListIdentitiesResponse{
				Identities: []LinkedIdentity{{ID: "id-1", Provider: "google", Email: "alice@example.com", IsPrimary: true, CreatedAt: now}},
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().AdminListUserIdentities(context.Background(), "user-1")
		require.NoError(t, err)
		require.Len(t, resp.Identities, 1)
		assert.Equal(t, "alice@example.com", resp.Identities[0].Email)
	})

	t.Run("AdminUnlinkUserIdentity", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Equal(t, "/api/v1/admin/users/user-1/identities/id-2", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UnlinkIdentityResponse{UnlinkedIdentityID: "id-2"})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().AdminUnlinkUserIdentity(context.Background(), "user-1", "id-2", nil)
		require.NoError(t, err)
		assert.Equal(t, "id-2", resp.UnlinkedIdentityID)
	})

	t.Run("AdminPreviewUserMerge", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/admin/users/merge/preview", r.URL.Path)
			var req AdminUserMergePreviewRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "u-src", req.SourceUserID)
			assert.Equal(t, "u-tgt", req.TargetUserID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UserMergePreviewResponse{
				Source: UserMergeSummary{ID: "u-src", Email: "src@example.com", Role: "member", Status: "active"},
				Target: UserMergeSummary{ID: "u-tgt", Email: "tgt@example.com", Role: "member", Status: "active"},
				CountsByCategory: UserMergeCategoryCounts{
					Identities: 1,
					Agents:     2,
					Secrets:    1,
				},
				KeyConflicts: []UserMergeKeyConflict{
					{Category: "secret", Key: "API_KEY", DefaultResolution: UserMergeConflictKeepTarget},
				},
				AdminPromotionExpected: true,
				ResolutionDefaults:     map[string]string{"secret:API_KEY": UserMergeConflictKeepTarget},
				PreviewHash:            "deadbeef",
				ExpiresAt:              now.Add(10 * time.Minute),
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().AdminPreviewUserMerge(context.Background(), &AdminUserMergePreviewRequest{
			SourceUserID: "u-src",
			TargetUserID: "u-tgt",
		})
		require.NoError(t, err)
		assert.Equal(t, "deadbeef", resp.PreviewHash)
		assert.True(t, resp.AdminPromotionExpected)
		assert.Equal(t, 2, resp.CountsByCategory.Agents)
		require.Len(t, resp.KeyConflicts, 1)
		assert.Equal(t, "API_KEY", resp.KeyConflicts[0].Key)
	})

	t.Run("AdminCommitUserMerge", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/admin/users/merge/commit", r.URL.Path)
			var req AdminUserMergeCommitRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "u-src", req.SourceUserID)
			assert.Equal(t, "u-tgt", req.TargetUserID)
			assert.Equal(t, "deadbeef", req.PreviewHash)
			assert.Equal(t, UserMergeConflictRenameSource, req.ConflictResolutions["secret:API_KEY"])
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UserMergeCommitResponse{
				MergeID:       "merge-1",
				SourceUserID:  "u-src",
				TargetUserID:  "u-tgt",
				Mode:          "admin",
				PreviewHash:   "deadbeef",
				AdminPromoted: true,
				Manifest: &UserMergeManifest{
					Moved: map[string]int{"agents": 2},
				},
				MergedAt: now,
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().AdminCommitUserMerge(context.Background(), &AdminUserMergeCommitRequest{
			SourceUserID:        "u-src",
			TargetUserID:        "u-tgt",
			PreviewHash:         "deadbeef",
			ConflictResolutions: map[string]string{"secret:API_KEY": UserMergeConflictRenameSource},
		})
		require.NoError(t, err)
		assert.Equal(t, "merge-1", resp.MergeID)
		assert.True(t, resp.AdminPromoted)
		require.NotNil(t, resp.Manifest)
		assert.Equal(t, 2, resp.Manifest.Moved["agents"])
	})

	t.Run("AdminListUserMerges", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/admin/users/merges", r.URL.Path)
			assert.Equal(t, "25", r.URL.Query().Get("limit"))
			assert.Equal(t, "cur-1", r.URL.Query().Get("cursor"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ListUserMergesResponse{
				Merges: []UserMergeRecord{
					{
						ID:                  "merge-1",
						SourceUserID:        "u-src",
						TargetUserID:        "u-tgt",
						Mode:                "admin",
						Status:              "completed",
						SourceEmailSnapshot: "src@example.com",
						TargetEmailSnapshot: "tgt@example.com",
						MergedAt:            now,
					},
				},
				NextCursor: "cur-2",
				TotalCount: 1,
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		resp, err := c.Users().AdminListUserMerges(context.Background(), &ListUserMergesOptions{
			Cursor: "cur-1",
			Limit:  25,
		})
		require.NoError(t, err)
		require.Len(t, resp.Merges, 1)
		assert.Equal(t, "merge-1", resp.Merges[0].ID)
		assert.Equal(t, "cur-2", resp.NextCursor)
		assert.Equal(t, 1, resp.TotalCount)
	})

	t.Run("APIError propagation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "stale_merge_preview",
					"message": "merge preview is stale; re-run preview and confirm",
				},
			})
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithBearerToken("tok"))
		require.NoError(t, err)
		_, err = c.Users().AdminCommitUserMerge(context.Background(), &AdminUserMergeCommitRequest{
			SourceUserID: "u-src",
			TargetUserID: "u-tgt",
			PreviewHash:  "old",
		})
		require.Error(t, err)
		var apiErr *apiclient.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusConflict, apiErr.StatusCode)
		assert.Equal(t, "stale_merge_preview", apiErr.Code)
	})
}
