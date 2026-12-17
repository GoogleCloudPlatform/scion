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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMCPGrantService_ListAndRevoke(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var deletedPath string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/users/me/oauth-grants":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ListMCPGrantsResponse{
				Grants: []MCPGrantInfo{
					{
						ID:           "grant-1",
						ClientID:     "https://claude.ai/oauth/client.json",
						ClientName:   "Claude",
						ClientKind:   "cimd",
						Scopes:       []string{"mcp:messaging"},
						BoundaryKind: "hub",
						CreatedAt:    now,
					},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/users/me/oauth-grants/grant-1":
			deletedPath = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	cl, err := New(ts.URL, WithBearerToken("eyJ.test.jwt"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	resp, err := cl.MCPGrants().List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(resp.Grants) != 1 || resp.Grants[0].ID != "grant-1" || resp.Grants[0].ClientName != "Claude" {
		t.Fatalf("unexpected grants: %+v", resp.Grants)
	}

	if err := cl.MCPGrants().Revoke(context.Background(), "grant-1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if deletedPath != "/api/v1/users/me/oauth-grants/grant-1" {
		t.Fatalf("deletedPath = %q, want /api/v1/users/me/oauth-grants/grant-1", deletedPath)
	}

	if err := cl.MCPGrants().Revoke(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty grant ID")
	}
}
