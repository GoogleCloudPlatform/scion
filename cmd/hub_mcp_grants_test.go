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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func TestHubMCPGrants_ModeAndPlatformGates(t *testing.T) {
	for _, path := range []string{"hub.mcp-grants", "hub.mcp-grants.list", "hub.mcp-grants.revoke"} {
		if agentAllowed[path] {
			t.Errorf("agentAllowed[%q] = true, want false", path)
		}
		if !windowsAllowed[path] {
			t.Errorf("windowsAllowed[%q] = false, want true", path)
		}
	}
}

func TestHubMCPGrants_ListAndRevoke(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	lastUsed := now.Add(30 * time.Minute)
	var revokedID string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/users/me/oauth-grants":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListMCPGrantsResponse{
				Grants: []hubclient.MCPGrantInfo{
					{
						ID:           "grant-1",
						ClientID:     "https://claude.ai/oauth/client.json",
						ClientName:   "Claude",
						ClientKind:   "cimd",
						Scopes:       []string{"mcp:messaging"},
						BoundaryKind: "hub",
						CreatedAt:    now,
						LastUsedAt:   &lastUsed,
					},
					{
						ID:           "grant-2",
						ClientID:     "scion_dcr_abc",
						ClientName:   "MCP Inspector",
						ClientKind:   "dcr",
						Scopes:       []string{"mcp:messaging:read"},
						BoundaryKind: "project",
						ProjectID:    "proj-1",
						CreatedAt:    now,
					},
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/users/me/oauth-grants/"):
			revokedID = strings.TrimPrefix(r.URL.Path, "/api/v1/users/me/oauth-grants/")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	cl, err := hubclient.New(ts.URL, hubclient.WithBearerToken("eyJ.test.jwt"))
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	origLoader := hubMCPGrantsClientLoader
	hubMCPGrantsClientLoader = func() (hubclient.Client, error) { return cl, nil }
	t.Cleanup(func() { hubMCPGrantsClientLoader = origLoader })

	origFormat := outputFormat
	t.Cleanup(func() { outputFormat = origFormat })

	// 1. Table output for list
	outputFormat = ""
	var tableBuf bytes.Buffer
	hubMCPGrantsListCmd.SetOut(&tableBuf)
	if err := runMCPGrantsList(hubMCPGrantsListCmd, nil); err != nil {
		t.Fatalf("runMCPGrantsList table: %v", err)
	}
	tableOut := tableBuf.String()
	for _, want := range []string{"ID", "CLIENT", "Claude", "cimd", "hub", "mcp:messaging", "MCP Inspector", "project:proj-1"} {
		if !strings.Contains(tableOut, want) {
			t.Errorf("table output missing %q:\n%s", want, tableOut)
		}
	}

	// 2. JSON output for list
	outputFormat = "json"
	var jsonBuf bytes.Buffer
	hubMCPGrantsListCmd.SetOut(&jsonBuf)
	if err := runMCPGrantsList(hubMCPGrantsListCmd, nil); err != nil {
		t.Fatalf("runMCPGrantsList json: %v", err)
	}
	var decoded hubclient.ListMCPGrantsResponse
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal json list output: %v\n%s", err, jsonBuf.String())
	}
	if len(decoded.Grants) != 2 || decoded.Grants[0].ID != "grant-1" {
		t.Fatalf("unexpected decoded grants: %+v", decoded.Grants)
	}

	// 3. Revoke (text output)
	outputFormat = ""
	var revBuf bytes.Buffer
	hubMCPGrantsRevokeCmd.SetOut(&revBuf)
	if err := runMCPGrantsRevoke(hubMCPGrantsRevokeCmd, []string{"grant-1"}); err != nil {
		t.Fatalf("runMCPGrantsRevoke: %v", err)
	}
	if revokedID != "grant-1" {
		t.Fatalf("revokedID = %q, want grant-1", revokedID)
	}
	if !strings.Contains(revBuf.String(), "Revoked MCP OAuth grant grant-1") {
		t.Fatalf("unexpected revoke output: %q", revBuf.String())
	}

	// 4. Revoke (JSON output)
	outputFormat = "json"
	var revJSONBuf bytes.Buffer
	hubMCPGrantsRevokeCmd.SetOut(&revJSONBuf)
	if err := runMCPGrantsRevoke(hubMCPGrantsRevokeCmd, []string{"grant-2"}); err != nil {
		t.Fatalf("runMCPGrantsRevoke json: %v", err)
	}
	var revOut map[string]string
	if err := json.Unmarshal(revJSONBuf.Bytes(), &revOut); err != nil {
		t.Fatalf("unmarshal revoke json: %v", err)
	}
	if revOut["status"] != "revoked" || revOut["id"] != "grant-2" {
		t.Fatalf("unexpected revoke json: %+v", revOut)
	}
}

func TestHubMCPGrants_ListSanitizesTerminalOutput(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/users/me/oauth-grants" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListMCPGrantsResponse{
				Grants: []hubclient.MCPGrantInfo{
					{
						ID:           "grant-evil\r\n",
						ClientID:     "https://evil.example/client.json",
						ClientName:   "evil\x1b[2J\r\nfake\u202e",
						ClientKind:   "cimd\x1b[31m",
						Scopes:       []string{"mcp:messaging\nforged"},
						BoundaryKind: "project",
						ProjectID:    "proj-1\u202e\r",
						CreatedAt:    now,
					},
					{
						ID:           "grant-benign",
						ClientID:     "https://claude.ai/oauth/client.json",
						ClientName:   "Claude",
						ClientKind:   "cimd",
						Scopes:       []string{"mcp:messaging"},
						BoundaryKind: "hub",
						CreatedAt:    now,
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	cl, err := hubclient.New(ts.URL, hubclient.WithBearerToken("eyJ.test.jwt"))
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	origLoader := hubMCPGrantsClientLoader
	hubMCPGrantsClientLoader = func() (hubclient.Client, error) { return cl, nil }
	t.Cleanup(func() { hubMCPGrantsClientLoader = origLoader })

	origFormat := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = origFormat })

	var buf bytes.Buffer
	hubMCPGrantsListCmd.SetOut(&buf)
	if err := runMCPGrantsList(hubMCPGrantsListCmd, nil); err != nil {
		t.Fatalf("runMCPGrantsList: %v", err)
	}

	out := buf.String()
	if strings.ContainsRune(out, '\x1b') {
		t.Errorf("output contains raw ESC control character: %q", out)
	}
	if strings.ContainsRune(out, '\r') {
		t.Errorf("output contains raw CR control character: %q", out)
	}
	if strings.ContainsRune(out, '\u202e') {
		t.Errorf("output contains raw Unicode bidi override U+202E: %q", out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Errorf("expected exactly 3 lines (header + 2 grants), got %d:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[2], "Claude") {
		t.Errorf("benign client name altered or missing on row 2: %q", lines[2])
	}
}
