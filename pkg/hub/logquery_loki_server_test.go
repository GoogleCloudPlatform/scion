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

//go:build !no_sqlite

package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
)

// lokiTestGet serves an authenticated GET and returns the recorder.
func lokiTestGet(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// lokiTestErrorMessage decodes the error message of a JSON error response.
func lokiTestErrorMessage(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %s: %v", w.Body.String(), err)
	}
	return resp.Error.Message
}

// TestLokiLogBackend_GatedByExperiment checks that a Loki log backend serves
// the agent cloud logs, diagnostics and message log endpoints only while
// hub.loki_log_backend is on, and that the capability flags follow.
func TestLokiLogBackend_GatedByExperiment(t *testing.T) {
	srv, s := testServer(t)
	url, _ := startLokiStub(t, lokiStreamsBody)
	q, err := newLokiLogQuerier(lokilog.Config{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	srv.logQueryService = q
	agent := createTestAgent(t, s)

	agentLogs := "/api/v1/agents/" + agent.ID + "/cloud-logs"
	diagLogs := "/api/v1/admin/diagnostics/logs"
	agentMessages := "/api/v1/agents/" + agent.ID + "/message-logs"
	projectMessages := "/api/v1/projects/" + agent.ProjectID + "/message-logs"

	cloudLoggingFlag := func(path string) bool {
		t.Helper()
		w := lokiTestGet(t, srv, path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body.String())
		}
		var body struct {
			CloudLogging bool `json:"cloudLogging"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decoding %s: %v", path, err)
		}
		return body.CloudLogging
	}

	// Experiment off: as if no log backend were configured.
	setExperimentOverrides(t, srv, map[string]bool{experiments.LokiLogBackend: false})
	if w := lokiTestGet(t, srv, agentLogs); w.Code != http.StatusNotImplemented || lokiTestErrorMessage(t, w) != errMsgNoLogBackend {
		t.Errorf("agent cloud logs with experiment off = %d %s", w.Code, w.Body.String())
	}
	if w := lokiTestGet(t, srv, diagLogs); w.Code != http.StatusNotImplemented || lokiTestErrorMessage(t, w) != errMsgNoDiagnosticsLogBackend {
		t.Errorf("diagnostics logs with experiment off = %d %s", w.Code, w.Body.String())
	}
	if cloudLoggingFlag("/api/v1/agents/" + agent.ID) {
		t.Error("agent cloudLogging is true with the experiment off")
	}
	for _, path := range []string{agentMessages, projectMessages} {
		if w := lokiTestGet(t, srv, path); w.Code != http.StatusNotImplemented || lokiTestErrorMessage(t, w) != errMsgNoLogBackend {
			t.Errorf("GET %s with experiment off = %d %s", path, w.Code, w.Body.String())
		}
	}
	if cloudLoggingFlag("/api/v1/projects/" + agent.ProjectID) {
		t.Error("project cloudLogging is true with the experiment off")
	}

	// Experiment on: Loki serves every log.
	setExperimentOverrides(t, srv, map[string]bool{experiments.LokiLogBackend: true})
	w := lokiTestGet(t, srv, diagLogs)
	if w.Code != http.StatusOK {
		t.Fatalf("diagnostics logs with experiment on = %d %s", w.Code, w.Body.String())
	}
	var diag DiagnosticsLogResponse
	if err := json.Unmarshal(w.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if diag.LogBackend != LogBackendLoki || diag.GCPProjectID != "" {
		t.Errorf("diagnostics backend = %q, project = %q, want loki and none", diag.LogBackend, diag.GCPProjectID)
	}
	wantSources := []string{"hub", "broker", "messages", "artifacts", "agent"}
	if len(diag.Entries) != len(wantSources) {
		t.Fatalf("diagnostics entries = %+v, want sources %v", diag.Entries, wantSources)
	}
	for i, want := range wantSources {
		if diag.Entries[i].Source != want {
			t.Errorf("diagnostics entry %d source = %q, want %q", i, diag.Entries[i].Source, want)
		}
	}

	w = lokiTestGet(t, srv, agentLogs)
	if w.Code != http.StatusOK {
		t.Fatalf("agent cloud logs with experiment on = %d %s", w.Code, w.Body.String())
	}
	var logs LogQueryResult
	if err := json.Unmarshal(w.Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	if len(logs.Entries) != len(wantSources) || logs.Entries[0].InsertID == "" {
		t.Errorf("agent cloud log entries = %+v", logs.Entries)
	}
	if !cloudLoggingFlag("/api/v1/agents/" + agent.ID) {
		t.Error("agent cloudLogging is false with the Loki backend on")
	}

	// Message logs come from Loki too, and the project shows them.
	for _, path := range []string{agentMessages, projectMessages} {
		if w := lokiTestGet(t, srv, path); w.Code != http.StatusOK {
			t.Errorf("GET %s = %d %s, want 200", path, w.Code, w.Body.String())
		}
	}
	if !cloudLoggingFlag("/api/v1/projects/" + agent.ProjectID) {
		t.Error("project cloudLogging is false with the Loki backend on")
	}
}

// TestLokiLogBackend_CloudLoggingUnaffected checks that the experiment does
// not gate a Cloud Logging backend.
func TestLokiLogBackend_CloudLoggingUnaffected(t *testing.T) {
	srv, s := testServer(t)
	srv.logQueryService = &fakeLogQuerier{}
	agent := createTestAgent(t, s)
	setExperimentOverrides(t, srv, map[string]bool{experiments.LokiLogBackend: false})
	if w := lokiTestGet(t, srv, "/api/v1/agents/"+agent.ID+"/cloud-logs"); w.Code != http.StatusOK {
		t.Errorf("cloud logs on Cloud Logging with the Loki experiment off = %d %s", w.Code, w.Body.String())
	}
	w := lokiTestGet(t, srv, "/api/v1/admin/diagnostics/logs")
	if w.Code != http.StatusOK {
		t.Fatalf("diagnostics = %d %s", w.Code, w.Body.String())
	}
	var diag DiagnosticsLogResponse
	if err := json.Unmarshal(w.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if diag.LogBackend != LogBackendCloudLogging || diag.GCPProjectID != "gcp-proj" {
		t.Errorf("diagnostics backend = %q, project = %q", diag.LogBackend, diag.GCPProjectID)
	}
}
