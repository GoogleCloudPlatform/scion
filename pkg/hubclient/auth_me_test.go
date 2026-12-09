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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthMe_DecodesCredentialKindAndScope(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, "/api/v1/auth/me", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "u1",
				"email": "u1@example.com",
				"displayName": "User One",
				"role": "member",
				"principalKind": "user",
				"credentialKind": "uat",
				"credentialScope": "project:proj-1"
			}`))
		}))
		defer srv.Close()

		c, err := New(srv.URL)
		require.NoError(t, err)
		u, err := c.Auth().Me(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "u1", u.ID)
		assert.Equal(t, "u1@example.com", u.Email)
		assert.Equal(t, "user", u.PrincipalKind)
		assert.Equal(t, "uat", u.CredentialKind)
		assert.Equal(t, "project:proj-1", u.CredentialScope)
	})

	t.Run("absent_older_hub", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "u1",
				"email": "u1@example.com",
				"displayName": "User One",
				"role": "member"
			}`))
		}))
		defer srv.Close()

		c, err := New(srv.URL)
		require.NoError(t, err)
		u, err := c.Auth().Me(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "u1", u.ID)
		assert.Empty(t, u.CredentialKind)
		assert.Empty(t, u.CredentialScope)
	})
}

func TestAuthMe_DecodesHubPublicURL(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, "/api/v1/auth/me", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "u1",
				"email": "u1@example.com",
				"displayName": "User One",
				"role": "member",
				"hubPublicUrl": "https://public.scion.example.com"
			}`))
		}))
		defer srv.Close()

		c, err := New(srv.URL)
		require.NoError(t, err)
		u, err := c.Auth().Me(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "https://public.scion.example.com", u.HubPublicURL)
	})

	t.Run("absent_older_hub", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "u1",
				"email": "u1@example.com",
				"displayName": "User One",
				"role": "member"
			}`))
		}))
		defer srv.Close()

		c, err := New(srv.URL)
		require.NoError(t, err)
		u, err := c.Auth().Me(context.Background())
		require.NoError(t, err)
		assert.Empty(t, u.HubPublicURL)
	})
}
