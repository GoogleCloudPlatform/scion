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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/logqueryhttp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestLogQueryAdapter_GatedByExperiment checks that the log endpoints read
// from the adapter only while hub.log_query_http is on, from Cloud Logging
// otherwise, and that an entry outside the requested agent never reaches
// the response.
func TestLogQueryAdapter_GatedByExperiment(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)

	var bodies []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == logqueryhttp.PathCapabilities {
			_ = json.NewEncoder(w).Encode(logqueryhttp.Capabilities{
				Version: logqueryhttp.Version,
				Filters: []string{"log", "agentId", "projectId", "hub", "sources"},
			})
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		data, _ := json.Marshal(req)
		bodies = append(bodies, string(data))
		_ = json.NewEncoder(w).Encode(logqueryhttp.QueryResponse{Entries: []logqueryhttp.Entry{
			{InsertID: "mine", Message: "m", LogName: "scion-agents", Labels: map[string]string{"agent_id": agent.ID, "project_id": agent.ProjectID},
				SourceLocation: &logqueryhttp.SourceLocation{File: "f.go"}},
			{InsertID: "theirs", Message: "t", LogName: "scion-agents", Labels: map[string]string{"agent_id": "someone-else"}},
		}})
	}))
	defer stub.Close()
	srv.logQueryAdapter = newLogQueryAdapter(logqueryhttp.Config{URL: stub.URL, Token: "t"})
	if srv.logQueryAdapter == nil {
		t.Fatal("no adapter built")
	}

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	agentPath := "/api/v1/agents/" + agent.ID
	const diagPath = "/api/v1/admin/diagnostics/logs?source=agent,bogus"

	setExperimentOverrides(t, srv, map[string]bool{experiments.LogQueryHTTP: false})
	if w := get(agentPath + "/cloud-logs"); w.Code != http.StatusNotImplemented {
		t.Errorf("experiment off, no Cloud Logging: %d, want 501", w.Code)
	}
	srv.logQueryService = &fakeLogQuerier{}
	if w := get(agentPath + "/cloud-logs"); w.Code != http.StatusOK {
		t.Errorf("experiment off, Cloud Logging: %d, want 200", w.Code)
	}
	if len(bodies) != 0 {
		t.Fatalf("the adapter was queried with the experiment off: %v", bodies)
	}
	srv.logQueryService = nil

	setExperimentOverrides(t, srv, map[string]bool{experiments.LogQueryHTTP: true})
	w := get(agentPath + "/cloud-logs")
	var result LogQueryResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK {
		t.Fatalf("agent logs = %d %s (%v)", w.Code, w.Body.String(), err)
	}
	if len(result.Entries) != 1 || result.Entries[0].InsertID != "mine" || result.Entries[0].SourceLocation.File != "f.go" {
		t.Errorf("agent log entries = %+v, want only mine", result.Entries)
	}
	if w := get(agentPath); !strings.Contains(w.Body.String(), `"cloudLogging":true`) {
		t.Error("agent response does not report cloudLogging")
	}

	w = get(diagPath)
	var diag DiagnosticsLogResponse
	if err := json.Unmarshal(w.Body.Bytes(), &diag); err != nil || w.Code != http.StatusOK {
		t.Fatalf("diagnostics = %d %s (%v)", w.Code, w.Body.String(), err)
	}
	if diag.GCPProjectID != "" || len(diag.Entries) != 2 || diag.Entries[0].Source != "agent" {
		t.Errorf("diagnostics = %+v", diag)
	}
	if last := bodies[len(bodies)-1]; !strings.Contains(last, `"sources":["agent"]`) {
		t.Errorf("diagnostics request = %s, want only the known source", last)
	}
	// severity is not in the stub's capabilities: refused, never ignored.
	n := len(bodies)
	if w := get(agentPath + "/cloud-logs?severity=ERROR"); w.Code != http.StatusInternalServerError || len(bodies) != n {
		t.Errorf("unsupported filter = %d with %d new queries, want 500 and none", w.Code, len(bodies)-n)
	}
}

// TestLogQueryAdapter_StreamsAndMessages covers the adapter's remaining
// paths: the tail through the SSE handlers, the message logs, and the
// project's cloudLogging flag.
func TestLogQueryAdapter_StreamsAndMessages(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)
	labels := map[string]string{"agent_id": agent.ID, "project_id": agent.ProjectID, "recipient": "agent:" + agent.Slug, "recipient_id": agent.ID, "hub": srv.config.HubName}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == logqueryhttp.PathCapabilities {
			_ = json.NewEncoder(w).Encode(logqueryhttp.Capabilities{
				Version: logqueryhttp.Version,
				Filters: []string{"log", "agentId", "projectId", "participantId", "hub"},
			})
			return
		}
		var f logqueryhttp.Filter
		_ = json.NewDecoder(r.Body).Decode(&f)
		logName := f.Log
		if logName == "" {
			logName = "scion-agents"
		}
		entries := []logqueryhttp.Entry{
			{InsertID: "theirs", Message: "theirs", LogName: logName, Labels: map[string]string{"agent_id": "someone-else"}},
			{InsertID: "mine", Message: "mine", LogName: logName, Labels: labels},
		}
		if r.URL.Path == logqueryhttp.PathQuery {
			_ = json.NewEncoder(w).Encode(logqueryhttp.QueryResponse{Entries: entries})
			return
		}
		for _, e := range entries {
			_ = json.NewEncoder(w).Encode(logqueryhttp.TailLine{Entry: &e})
		}
	}))
	defer stub.Close()
	srv.logQueryAdapter = newLogQueryAdapter(logqueryhttp.Config{URL: stub.URL, Token: "t"})
	setExperimentOverrides(t, srv, map[string]bool{experiments.LogQueryHTTP: true})

	agentPath := "/api/v1/agents/" + agent.ID
	for path, want := range map[string]string{
		agentPath + "/cloud-logs/stream":        "event: log\n",
		agentPath + "/message-logs/stream":      "event: log\n",
		agentPath + "/message-logs":             `"insertId":"mine"`,
		"/api/v1/projects/" + agent.ProjectID:   `"cloudLogging":true`,
		"/api/v1/admin/diagnostics/logs/stream": `"insertId":"mine"`,
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			body := w.Body.String()
			if w.Code != http.StatusOK || !strings.Contains(body, want) {
				t.Errorf("response = %d %s, want %s", w.Code, body, want)
			}
			if strings.HasPrefix(path, agentPath) && strings.Contains(body, "theirs") {
				t.Errorf("response has another agent's entry: %s", body)
			}
		})
	}
}

// TestLogQueryAdapter_MessageScope reads messages from an adapter that
// ignores every filter: a user without full history sees only their own
// messages, and neither view shows another log's, project's or hub's rows.
func TestLogQueryAdapter_MessageScope(t *testing.T) {
	srv, s, alice, bob, agentID := setupMessagePrivacyTest(t)
	agent, err := s.GetAgent(t.Context(), agentID)
	if err != nil {
		t.Fatal(err)
	}
	srv.config.HubName = "hub-under-test"
	row := func(id, logName, from, to string, extra map[string]string) logqueryhttp.Entry {
		labels := map[string]string{"sender": from, "sender_id": from, "recipient": to, "recipient_id": to,
			"agent_id": agentID, "project_id": agent.ProjectID, "hub": srv.config.HubName}
		maps.Copy(labels, extra)
		return logqueryhttp.Entry{InsertID: id, Message: id, LogName: logName, Labels: labels}
	}
	const messages = "scion-messages"
	rows := []logqueryhttp.Entry{
		row("agent-to-bob", messages, agentID, bob.ID, nil),
		row("bob-to-agent", messages, bob.ID, agentID, nil),
		row("agent-to-alice", messages, agentID, alice.ID, nil),
		row("event", messages, bob.ID, agentID, map[string]string{"log_kind": "event"}),
		row("other-project", messages, bob.ID, agentID, map[string]string{"project_id": "other"}),
		row("other-hub", messages, bob.ID, agentID, map[string]string{"hub": "other"}),
		row("wrong-log", "scion-server", bob.ID, agentID, nil),
		row("no-log", "", bob.ID, agentID, nil),
	}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case logqueryhttp.PathCapabilities:
			_ = json.NewEncoder(w).Encode(logqueryhttp.Capabilities{
				Version: logqueryhttp.Version,
				Filters: []string{"log", "agentId", "projectId", "participantId", "hub"},
			})
		case logqueryhttp.PathQuery:
			_ = json.NewEncoder(w).Encode(logqueryhttp.QueryResponse{Entries: rows})
		default:
			for _, e := range rows {
				_ = json.NewEncoder(w).Encode(logqueryhttp.TailLine{Entry: &e})
			}
		}
	}))
	defer stub.Close()
	srv.logQueryAdapter = newLogQueryAdapter(logqueryhttp.Config{URL: stub.URL, Token: "t"})
	setExperimentOverrides(t, srv, map[string]bool{experiments.LogQueryHTTP: true})

	agentPath := "/api/v1/agents/" + agentID + "/message-logs"
	projectPath := "/api/v1/projects/" + agent.ProjectID + "/message-logs"
	for name, tc := range map[string]struct {
		user *store.User
		path string
		want []string
	}{
		"member, agent": {bob, agentPath, []string{"agent-to-bob", "bob-to-agent"}},
		"owner, agent":  {alice, agentPath, []string{"agent-to-bob", "bob-to-agent", "agent-to-alice"}},
		"project":       {alice, projectPath, []string{"agent-to-bob", "bob-to-agent", "agent-to-alice"}},
	} {
		for _, suffix := range []string{"", "/stream"} {
			t.Run(name+suffix, func(t *testing.T) {
				tok, _, _, err := srv.userTokenService.GenerateTokenPair(tc.user.ID, tc.user.Email, tc.user.DisplayName, tc.user.Role, ClientTypeWeb)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodGet, tc.path+suffix, nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("response = %d %s", w.Code, w.Body.String())
				}
				for _, e := range rows {
					got := strings.Contains(w.Body.String(), `"insertId":"`+e.InsertID+`"`)
					if want := slices.Contains(tc.want, e.InsertID); got != want {
						t.Errorf("%s shown = %v, want %v", e.InsertID, got, want)
					}
				}
			})
		}
	}
}

// TestNewLogQueryAdapter_CleartextWarning checks which URLs log the warning
// about an unencrypted token.
func TestNewLogQueryAdapter_CleartextWarning(t *testing.T) {
	saved := slog.Default()
	defer slog.SetDefault(saved)
	for url, want := range map[string]bool{
		"http://adapter:8080": true, "https://adapter": false,
		"http://localhost:8080": false, "http://127.0.0.1:8080": false, "http://[::1]:8080": false,
	} {
		var buf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		if newLogQueryAdapter(logqueryhttp.Config{URL: url, Token: "t"}) == nil {
			t.Fatalf("%s: no adapter built", url)
		}
		if got := strings.Contains(buf.String(), "unencrypted"); got != want {
			t.Errorf("%s: warned = %v, want %v", url, got, want)
		}
	}
}

func TestNewLogQueryAdapter_InvalidConfig(t *testing.T) {
	for _, cfg := range []logqueryhttp.Config{{}, {URL: "nope", Token: "t"}, {URL: "http://adapter"}} {
		if q := newLogQueryAdapter(cfg); q != nil {
			t.Errorf("newLogQueryAdapter(%+v) = %v, want nil", cfg, q)
		}
	}
}

// lateTailQuerier is a log backend whose tail delivers one entry after delay.
type lateTailQuerier struct {
	fakeLogQuerier
	delay time.Duration
}

func (q *lateTailQuerier) Tail(ctx context.Context, _ LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	ch := make(chan CloudLogEntry)
	go func() {
		defer close(ch)
		select {
		case <-time.After(q.delay):
		case <-ctx.Done():
			return
		}
		select {
		case ch <- CloudLogEntry{InsertID: "late", Message: "late entry"}:
		case <-ctx.Done():
		}
	}()
	return ch, func() {}, nil
}

// TestLogStreams_OutliveWriteTimeout checks that the server's WriteTimeout
// does not cut the log streams.
func TestLogStreams_OutliveWriteTimeout(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)
	const writeTimeout = 200 * time.Millisecond
	srv.logQueryService = &lateTailQuerier{delay: 3 * writeTimeout}

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.WriteTimeout = writeTimeout
	ts.Start()
	defer ts.Close()

	for _, path := range []string{
		"/api/v1/agents/" + agent.ID + "/cloud-logs/stream",
		"/api/v1/agents/" + agent.ID + "/message-logs/stream",
		"/api/v1/projects/" + agent.ProjectID + "/message-logs/stream",
		"/api/v1/admin/diagnostics/logs/stream",
	} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "late entry") {
				t.Errorf("stream = %d %q (%v), want the entry sent after the write timeout", resp.StatusCode, body, err)
			}
		})
	}
}
