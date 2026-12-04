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
)

func TestCreateTemplateRequest_UnmarshalJSON(t *testing.T) {
	t.Run("HandleProjectIdKey", func(t *testing.T) {
		data := `{"name":"tmpl","scope":"project","projectId":"p1"}`
		var req CreateTemplateRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "p1" {
			t.Errorf("Expected project ID 'p1', got '%s'", req.ProjectID)
		}
	})

	t.Run("IgnoresLegacyGroveIdKey", func(t *testing.T) {
		data := `{"name":"tmpl","scope":"project","groveId":"g1"}`
		var req CreateTemplateRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "" {
			t.Errorf("ProjectID = %q, want empty (legacy groveId must not be honored)", req.ProjectID)
		}
	})
}

func TestCreateTemplateRequest_MarshalJSON(t *testing.T) {
	req := CreateTemplateRequest{
		Name:      "tmpl",
		Scope:     "project",
		ProjectID: "p1",
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if m["projectId"] != "p1" {
		t.Errorf("Expected projectId 'p1', got %v", m["projectId"])
	}
	if _, ok := m["groveId"]; ok {
		t.Errorf("Expected no groveId field, got %v", m["groveId"])
	}
}

func TestCloneTemplateRequest_UnmarshalJSON(t *testing.T) {
	t.Run("HandleProjectIdKey", func(t *testing.T) {
		data := `{"name":"clone","scope":"project","projectId":"p1"}`
		var req CloneTemplateRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "p1" {
			t.Errorf("Expected project ID 'p1', got '%s'", req.ProjectID)
		}
	})

	t.Run("IgnoresLegacyGroveIdKey", func(t *testing.T) {
		data := `{"name":"clone","scope":"project","groveId":"g1"}`
		var req CloneTemplateRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "" {
			t.Errorf("ProjectID = %q, want empty (legacy groveId must not be honored)", req.ProjectID)
		}
	})

	t.Run("IgnoresLegacyGroveIdKeyWhenProjectIdPresent", func(t *testing.T) {
		data := `{"name":"clone","scope":"project","projectId":"p1","groveId":"g1"}`
		var req CloneTemplateRequest
		if err := json.Unmarshal([]byte(data), &req); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if req.ProjectID != "p1" {
			t.Errorf("ProjectID = %q, want %q (legacy groveId must not be honored)", req.ProjectID, "p1")
		}
	})
}

func TestCloneTemplateRequest_MarshalJSON(t *testing.T) {
	req := CloneTemplateRequest{
		Name:      "clone",
		Scope:     "project",
		ProjectID: "p1",
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if m["projectId"] != "p1" {
		t.Errorf("Expected projectId 'p1', got %v", m["projectId"])
	}
	if _, ok := m["groveId"]; ok {
		t.Errorf("Expected no groveId field, got %v", m["groveId"])
	}
}

func TestTemplateReimport(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody ReimportTemplateRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ReimportTemplateResponse{Templates: []string{"my-template"}, Count: 1})
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := client.Templates().Reimport(context.Background(), "tmpl-1", "https://github.com/acme/repo/tree/main/t")
	if err != nil {
		t.Fatalf("Reimport: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/templates/tmpl-1/reimport" {
		t.Errorf("unexpected request %s %s", gotMethod, gotPath)
	}
	if gotBody.SourceURL != "https://github.com/acme/repo/tree/main/t" {
		t.Errorf("unexpected sourceUrl %q", gotBody.SourceURL)
	}
	if resp.Count != 1 || len(resp.Templates) != 1 || resp.Templates[0] != "my-template" {
		t.Errorf("unexpected response %+v", resp)
	}
	if resp.NotRefreshed() {
		t.Errorf("normal reimport must not report NotRefreshed()")
	}
}

func TestTemplateReimport_NotRefreshed(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ReimportTemplateResponse{
			Templates:         []string{},
			Count:             0,
			Status:            ReimportStatusNotRefreshed,
			Reason:            "not refreshed, keeping 1111111 (GitHub rate limit exceeded; retry later)",
			KeptCommit:        sha,
			RetryAfterSeconds: 45,
		})
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := client.Templates().Reimport(context.Background(), "tmpl-1", "")
	if err != nil {
		t.Fatalf("Reimport: %v", err)
	}
	if !resp.NotRefreshed() {
		t.Fatalf("expected NotRefreshed() == true, got %+v", resp)
	}
	if resp.KeptCommit != sha || resp.RetryAfterSeconds != 45 || resp.Count != 0 {
		t.Errorf("unexpected response %+v", resp)
	}
}

func TestTemplateReimport_ErrorStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"unsupported_source","message":"not supported"}}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := client.Templates().Reimport(context.Background(), "tmpl-1", ""); err == nil {
		t.Fatal("expected an error for a 400 response")
	}
}

func TestTemplate_SourceURLRoundTrip(t *testing.T) {
	var tmpl Template
	if err := json.Unmarshal([]byte(`{"id":"t1","sourceUrl":"https://github.com/acme/repo/tree/main/t"}`), &tmpl); err != nil {
		t.Fatal(err)
	}
	if tmpl.SourceURL != "https://github.com/acme/repo/tree/main/t" {
		t.Errorf("SourceURL not decoded: %q", tmpl.SourceURL)
	}
}

// Template.AgentConfig decodes the Hub's read-only agentConfig snapshot
// (ptone/scion#4223); a legacy "config" member is ignored.
func TestTemplate_AgentConfigDecodes(t *testing.T) {
	var tmpl Template
	data := `{"id":"t1","name":"t","agentConfig":{"model":"opus","message_mode":"owner"},"config":{"model":"row"}}`
	if err := json.Unmarshal([]byte(data), &tmpl); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if tmpl.AgentConfig == nil || tmpl.AgentConfig.Model != "opus" || tmpl.AgentConfig.MessageMode != "owner" {
		t.Errorf("AgentConfig = %+v, want model opus, message_mode owner", tmpl.AgentConfig)
	}
}

func TestTemplateService_WithTemplateAgentID(t *testing.T) {
	var gotQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQueries = append(gotQueries, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/templates/tmpl-1":
			_ = json.NewEncoder(w).Encode(Template{ID: "tmpl-1", Name: "user-tpl"})
		case "/api/v1/templates/tmpl-1/download":
			_ = json.NewEncoder(w).Encode(DownloadResponse{Files: []DownloadURLInfo{{Path: "scion-agent.yaml", URL: "https://example.invalid/f"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctxWithAgent := WithTemplateAgentID(context.Background(), "agent-uuid-123")
	if _, err := client.Templates().Get(ctxWithAgent, "tmpl-1"); err != nil {
		t.Fatalf("Get with agentId: %v", err)
	}
	if _, err := client.Templates().RequestDownloadURLs(ctxWithAgent, "tmpl-1"); err != nil {
		t.Fatalf("RequestDownloadURLs with agentId: %v", err)
	}
	if _, err := client.Templates().Get(context.Background(), "tmpl-1"); err != nil {
		t.Fatalf("Get without agentId: %v", err)
	}
	if _, err := client.Templates().RequestDownloadURLs(WithTemplateAgentID(context.Background(), ""), "tmpl-1"); err != nil {
		t.Fatalf("RequestDownloadURLs with empty agentId: %v", err)
	}

	want := []string{
		"/api/v1/templates/tmpl-1?agentId=agent-uuid-123",
		"/api/v1/templates/tmpl-1/download?agentId=agent-uuid-123",
		"/api/v1/templates/tmpl-1?",
		"/api/v1/templates/tmpl-1/download?",
	}
	if len(gotQueries) != len(want) {
		t.Fatalf("got %d requests %v, want %v", len(gotQueries), gotQueries, want)
	}
	for i := range want {
		if gotQueries[i] != want[i] {
			t.Errorf("request[%d] = %q, want %q", i, gotQueries[i], want[i])
		}
	}
}
