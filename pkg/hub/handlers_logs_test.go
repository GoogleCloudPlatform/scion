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
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// testServerNoCloudLogs creates a test server and explicitly disables the
// logQueryService so cloud-logs endpoints return 501.
func testServerNoCloudLogs(t *testing.T) (*Server, store.Store) {
	t.Helper()
	srv, s := testServer(t)
	srv.logQueryService = nil
	return srv, s
}

func TestHandleAgentCloudLogs_NotConfigured(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/cloud-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}

	var resp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Error.Message != "Cloud Logging is not configured" {
		t.Errorf("message = %q, want %q", resp.Error.Message, "Cloud Logging is not configured")
	}
	if resp.Error.Code != "not_implemented" {
		t.Errorf("code = %q, want %q", resp.Error.Code, "not_implemented")
	}
}

type cloudLogsTestBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *cloudLogsTestBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *cloudLogsTestBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestHandleAgentCloudLogs_NotConfigured_NotLoggedAtError verifies that an
// unconfigured Cloud Logging read returns 501, is logged below ERROR, and
// emits no duplicate "message" JSON keys under GCPHandler (ptone/scion#12250).
func TestHandleAgentCloudLogs_NotConfigured_NotLoggedAtError(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	var logBuf cloudLogsTestBuffer
	prevLogger := slog.Default()
	prevWriter := log.Writer()
	prevFlags := log.Flags()
	slog.SetDefault(slog.New(logging.NewGCPHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}, "hub", "")))
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/cloud-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}

	var matched int
	for _, rawLine := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if rawLine == "" || !strings.Contains(rawLine, "Cloud Logging is not configured") {
			continue
		}
		matched++
		if n := strings.Count(rawLine, `"message":`); n > 1 {
			t.Errorf("log line has %d \"message\" keys, want <= 1: %s", n, rawLine)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(rawLine), &entry); err != nil {
			t.Fatalf("unmarshal log line %q: %v", rawLine, err)
		}
		if entry["severity"] == "ERROR" || entry["severity"] == "WARNING" {
			t.Errorf("unconfigured Cloud Logging logged at %v, want below WARNING: %s", entry["severity"], rawLine)
		}
		if entry["error_message"] != "Cloud Logging is not configured" {
			t.Errorf("error_message = %v, want %q", entry["error_message"], "Cloud Logging is not configured")
		}
	}
	if matched != 1 {
		t.Fatalf("found %d log lines mentioning Cloud Logging is not configured, want 1\nlogs:\n%s", matched, logBuf.String())
	}
}

func TestHandleAgentCloudLogsStream_NotConfigured(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/cloud-logs/stream", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}
}

func TestHandleAgentCloudLogs_MethodNotAllowed(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	// POST should not be allowed for cloud-logs
	req := httptest.NewRequest("POST", "/api/v1/agents/"+agent.ID+"/cloud-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
}

func TestHandleAgentCloudLogs_AgentNotFound(t *testing.T) {
	srv, _ := testServerNoCloudLogs(t)

	req := httptest.NewRequest("GET", "/api/v1/agents/nonexistent/cloud-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	// Agent lookup runs before the logQueryService nil check (PR #1393),
	// so a non-existent agent gets 404 without revealing whether Cloud Logging
	// is configured. This is the security improvement from PR #1393.
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestHandleAgentCloudLogs_QueryParameterParsing(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	// When logQueryService is nil, all valid requests return 501 (auth + params parsed first)
	since := time.Now().Add(-1 * time.Hour).Format(time.RFC3339Nano)
	until := time.Now().Format(time.RFC3339Nano)
	req := httptest.NewRequest("GET",
		"/api/v1/agents/"+agent.ID+"/cloud-logs?tail=50&since="+since+"&until="+until+"&severity=ERROR",
		nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	// Should get 501 since logQueryService is nil
	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}
}

// ---------------------------------------------------------------------------
// Message-logs endpoint tests
// ---------------------------------------------------------------------------

func TestHandleAgentMessageLogs_NotConfigured(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/message-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}

	var resp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Error.Message != "Cloud Logging is not configured" {
		t.Errorf("message = %q, want %q", resp.Error.Message, "Cloud Logging is not configured")
	}
}

func TestHandleAgentMessageLogsStream_NotConfigured(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/message-logs/stream", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotImplemented)
	}
}

func TestHandleAgentMessageLogs_MethodNotAllowed(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("POST", "/api/v1/agents/"+agent.ID+"/message-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
}

func TestHandleAgentCloudLogs_Unauthenticated(t *testing.T) {
	srv, s := testServerNoCloudLogs(t)
	agent := createTestAgent(t, s)

	req := httptest.NewRequest("GET", "/api/v1/agents/"+agent.ID+"/cloud-logs", nil)
	// No auth header
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	// Should get 404 or 401 - the auth middleware should prevent access
	if w.Code == http.StatusOK || w.Code == http.StatusNotImplemented {
		t.Errorf("status = %d, expected auth error", w.Code)
	}
}

// TestAgentCloudLogOptions_QueryAndStreamAgree checks that the
// non-streaming and streaming agent cloud-logs endpoints build the same
// Cloud Logging filter for the same agent, and that neither narrows on
// labels.project_id (many server entries carry agent_id without it).
func TestAgentCloudLogOptions_QueryAndStreamAgree(t *testing.T) {
	tests := []struct {
		name     string
		agent    *store.Agent
		severity string
		query    url.Values
	}{
		{
			name:  "agent with project",
			agent: &store.Agent{ID: "8f0c2a4e-agent", ProjectID: "proj-123"},
			query: url.Values{},
		},
		{
			name:     "with severity and broker filters",
			agent:    &store.Agent{ID: "8f0c2a4e-agent", ProjectID: "proj-123"},
			severity: "ERROR",
			query:    url.Values{"broker_id": {"broker-1"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list := agentCloudLogListOptions("hub-a", tt.agent, tt.severity, tt.query)
			stream := agentCloudLogQueryOptions("hub-a", tt.agent, tt.severity, tt.query)

			listFilter := BuildLogFilter(list, "gcp-proj")
			streamFilter := BuildLogFilter(stream, "gcp-proj")

			if listFilter != streamFilter {
				t.Errorf("query and stream filters differ:\n query:  %s\n stream: %s", listFilter, streamFilter)
			}
			if strings.Contains(listFilter, "labels.project_id") {
				t.Errorf("query filter must not narrow on project_id: %s", listFilter)
			}
			if !strings.Contains(listFilter, `labels.agent_id = "8f0c2a4e-agent"`) ||
				!strings.Contains(listFilter, `labels."scion.agent.id" = "8f0c2a4e-agent"`) {
				t.Errorf("query filter missing server/OTel agent ID clauses: %s", listFilter)
			}
		})
	}
}

// TestAgentCloudLogListOptions_ParsesRange checks paging and time-range
// parsing for the non-streaming endpoint.
func TestAgentCloudLogListOptions_ParsesRange(t *testing.T) {
	agent := &store.Agent{ID: "a1", ProjectID: "p1"}
	q := url.Values{
		"tail":  {"25"},
		"since": {"2026-01-02T03:04:05Z"},
		"until": {"2026-01-03T03:04:05Z"},
	}
	opts := agentCloudLogListOptions("hub-a", agent, "", q)
	if opts.Tail != 25 {
		t.Errorf("Tail = %d, want 25", opts.Tail)
	}
	if got := opts.Since.UTC().Format(time.RFC3339); got != "2026-01-02T03:04:05Z" {
		t.Errorf("Since = %s", got)
	}
	if got := opts.Until.UTC().Format(time.RFC3339); got != "2026-01-03T03:04:05Z" {
		t.Errorf("Until = %s", got)
	}
	if opts.HubName != "hub-a" || opts.AgentID != "a1" {
		t.Errorf("unexpected base options: %+v", opts)
	}
}

// TestHandleAgentCloudLogs_HandlersBuildSameFilter checks, through the
// HTTP handlers, that the list and stream endpoints pass the same filter
// to the log query service, with no project_id clause, and that the list
// endpoint also keeps its paging and time-range options.
func TestHandleAgentCloudLogs_HandlersBuildSameFilter(t *testing.T) {
	srv, s := testServer(t)
	fake := &fakeLogQuerier{}
	srv.logQueryService = fake
	agent := createTestAgent(t, s)

	params := url.Values{
		"severity":  {"ERROR"},
		"broker_id": {"broker-1"},
		"tail":      {"25"},
		"since":     {"2026-01-02T03:04:05Z"},
		"until":     {"2026-01-03T03:04:05Z"},
	}.Encode()
	for _, path := range []string{
		"/api/v1/agents/" + agent.ID + "/cloud-logs?" + params,
		"/api/v1/agents/" + agent.ID + "/cloud-logs/stream?" + params,
	} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body = %s", path, w.Code, w.Body.String())
		}
	}

	if len(fake.queryOpts) != 1 || len(fake.tailOpts) != 1 {
		t.Fatalf("calls: Query = %d, Tail = %d, want 1 each", len(fake.queryOpts), len(fake.tailOpts))
	}
	list, stream := fake.queryOpts[0], fake.tailOpts[0]
	if list.Tail != 25 || list.Since.IsZero() || list.Until.IsZero() {
		t.Errorf("list options lost paging or time range: %+v", list)
	}

	// The time range adds timestamp clauses that the stream has no use
	// for; compare the remaining filter.
	list.Tail, list.Since, list.Until = 0, time.Time{}, time.Time{}
	listFilter := BuildLogFilter(list, "gcp-proj")
	streamFilter := BuildLogFilter(stream, "gcp-proj")
	if listFilter != streamFilter {
		t.Errorf("list and stream filters differ:\n list:   %s\n stream: %s", listFilter, streamFilter)
	}
	for name, f := range map[string]string{"list": listFilter, "stream": streamFilter} {
		if strings.Contains(f, "labels.project_id") {
			t.Errorf("%s filter must not narrow on project_id: %s", name, f)
		}
		if !strings.Contains(f, `labels.agent_id = "`+agent.ID+`"`) ||
			!strings.Contains(f, `labels."scion.agent.id" = "`+agent.ID+`"`) {
			t.Errorf("%s filter missing server/OTel agent ID clauses: %s", name, f)
		}
		if !strings.Contains(f, `labels.broker_id = "broker-1"`) ||
			!strings.Contains(f, `labels."scion.broker.id" = "broker-1"`) {
			t.Errorf("%s filter missing server/OTel broker ID clauses: %s", name, f)
		}
	}
}

// TestHandleAgentCloudLogs_EmptyEntriesEncodesJSONArray confirms that zero
// matching Cloud Logging entries serialize as an empty JSON array ([]) rather
// than null, preventing client iteration errors in the Web UI log viewer.
func TestHandleAgentCloudLogs_EmptyEntriesEncodesJSONArray(t *testing.T) {
	srv, s := testServer(t)
	srv.logQueryService = &fakeLogQuerier{}
	agent := createTestAgent(t, s)

	for _, path := range []string{
		"/api/v1/agents/" + agent.ID + "/cloud-logs?tail=200",
		"/api/v1/agents/" + agent.ID + "/message-logs?tail=200",
		"/api/v1/projects/" + agent.ProjectID + "/message-logs?tail=200",
	} {
		w := getWithDevToken(srv, path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body = %s", path, w.Code, w.Body.String())
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("GET %s: invalid JSON %q: %v", path, w.Body.String(), err)
		}
		if got := strings.TrimSpace(string(payload["entries"])); got != "[]" {
			t.Errorf("GET %s: entries = %s, want [] (body: %s)", path, got, w.Body.String())
		}
	}
}

// cloudLogPaths returns the four cloud log endpoints that take a severity.
func cloudLogPaths(agentID string) []string {
	return []string{
		"/api/v1/agents/" + agentID + "/cloud-logs",
		"/api/v1/agents/" + agentID + "/cloud-logs/stream",
		"/api/v1/admin/diagnostics/logs",
		"/api/v1/admin/diagnostics/logs/stream",
	}
}

func getWithDevToken(srv *Server, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// TestCloudLogs_InvalidSeverityRefused checks that every cloud log endpoint
// answers an unknown severity with 400 validation_error (field severity)
// before it calls the log query service or starts a stream.
func TestCloudLogs_InvalidSeverityRefused(t *testing.T) {
	srv, s := testServer(t)
	fake := &fakeLogQuerier{}
	srv.logQueryService = fake
	agent := createTestAgent(t, s)

	for _, bad := range []string{"TRACE", "warn", "INFO OR true", "INFO ", "\u0131nfo"} {
		for _, path := range cloudLogPaths(agent.ID) {
			w := getWithDevToken(srv, path+"?severity="+url.QueryEscape(bad))
			if w.Code != http.StatusBadRequest {
				t.Errorf("GET %s severity=%q: status = %d, want 400; body = %s", path, bad, w.Code, w.Body.String())
				continue
			}
			if ct := w.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
				t.Errorf("GET %s severity=%q: stream started (Content-Type %q)", path, bad, ct)
			}
			var resp struct {
				Error struct {
					Code    string                 `json:"code"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("GET %s: unmarshal response: %v", path, err)
			}
			if resp.Error.Code != ErrCodeValidationError || resp.Error.Details["field"] != "severity" {
				t.Errorf("GET %s severity=%q: code %q field %v, want %q severity", path, bad, resp.Error.Code, resp.Error.Details["field"], ErrCodeValidationError)
			}
		}
	}

	if len(fake.queryOpts) != 0 || len(fake.tailOpts) != 0 {
		t.Errorf("log query service called: Query = %d, Tail = %d, want 0", len(fake.queryOpts), len(fake.tailOpts))
	}
}

// TestCloudLogs_AcceptedSeverities checks that every Cloud Logging severity
// name, in any ASCII case, is accepted by every endpoint and reaches the
// filter as the canonical name.
func TestCloudLogs_AcceptedSeverities(t *testing.T) {
	srv, s := testServer(t)
	fake := &fakeLogQuerier{}
	srv.logQueryService = fake
	agent := createTestAgent(t, s)

	names := []string{"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}
	// Each name is sent in lower case and in mixed case ("eRrOr").
	forms := func(name string) []string {
		mixed := []byte(strings.ToLower(name))
		for i := 1; i < len(mixed); i += 2 {
			mixed[i] -= 'a' - 'A'
		}
		return []string{strings.ToLower(name), string(mixed)}
	}
	for _, name := range names {
		for _, form := range forms(name) {
			for _, path := range cloudLogPaths(agent.ID) {
				w := getWithDevToken(srv, path+"?severity="+form)
				if w.Code != http.StatusOK {
					t.Fatalf("GET %s severity=%s: status = %d, body = %s", path, form, w.Code, w.Body.String())
				}
			}
		}
	}

	// Per name: 2 forms x 2 endpoints each for Query and for Tail.
	const perName = 4
	if len(fake.queryOpts) != perName*len(names) || len(fake.tailOpts) != perName*len(names) {
		t.Fatalf("calls: Query = %d, Tail = %d, want %d each", len(fake.queryOpts), len(fake.tailOpts), perName*len(names))
	}
	for i, name := range names {
		got := append(append([]LogQueryOptions{}, fake.queryOpts[perName*i:perName*(i+1)]...), fake.tailOpts[perName*i:perName*(i+1)]...)
		for _, opts := range got {
			if opts.Severity != name {
				t.Errorf("severity %s: options carry %q, want the canonical name", name, opts.Severity)
			}
			if f := BuildLogFilter(opts); !strings.Contains(f, "severity >= "+name) {
				t.Errorf("severity %s: filter %q lacks the canonical clause", name, f)
			}
		}
	}
}

// TestHandleAgentCloudLogs_SeverityCheckOrder checks that the agent cloud
// log endpoints keep 403 and 404 ahead of the severity 400, and the 400
// ahead of the 501 for an unconfigured log service.
func TestHandleAgentCloudLogs_SeverityCheckOrder(t *testing.T) {
	srv, s := testServer(t)
	srv.logQueryService = &fakeLogQuerier{}
	agent := createTestAgent(t, s)
	other := createTestAgent(t, s) // in another project

	noReadToken := srv.generateRecordedAgentToken(t, agent.ID, agent.ProjectID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	otherProjectToken := srv.generateRecordedAgentToken(t, other.ID, other.ProjectID, []AgentTokenScope{ScopeProjectRead}, nil)

	for _, suffix := range []string{"/cloud-logs", "/cloud-logs/stream"} {
		path := "/api/v1/agents/" + agent.ID + suffix + "?severity=TRACE"

		if w := doRequestWithAgentToken(t, srv, http.MethodGet, path, nil, noReadToken); w.Code != http.StatusForbidden {
			t.Errorf("%s without read scope: status = %d, want 403", suffix, w.Code)
		}
		if w := doRequestWithAgentToken(t, srv, http.MethodGet, path, nil, otherProjectToken); w.Code != http.StatusNotFound {
			t.Errorf("%s from another project: status = %d, want 404", suffix, w.Code)
		}
		if w := getWithDevToken(srv, "/api/v1/agents/nonexistent"+suffix+"?severity=TRACE"); w.Code != http.StatusNotFound {
			t.Errorf("%s for a missing agent: status = %d, want 404", suffix, w.Code)
		}
	}

	srv.logQueryService = nil
	for _, suffix := range []string{"/cloud-logs", "/cloud-logs/stream"} {
		base := "/api/v1/agents/" + agent.ID + suffix
		// Control: with a valid severity the unconfigured service answers 501.
		if w := getWithDevToken(srv, base+"?severity=INFO"); w.Code != http.StatusNotImplemented {
			t.Errorf("%s with no log service and a valid severity: status = %d, want 501", suffix, w.Code)
		}
		w := getWithDevToken(srv, base+"?severity=TRACE")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s with no log service: status = %d, want 400 before 501", suffix, w.Code)
			continue
		}
		var resp struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: unmarshal response: %v", suffix, err)
		}
		if resp.Error.Code != ErrCodeValidationError || resp.Error.Details["field"] != "severity" {
			t.Errorf("%s with no log service: code %q field %v, want %q severity", suffix, resp.Error.Code, resp.Error.Details["field"], ErrCodeValidationError)
		}
	}
}

type cancelLogsDispatcher struct {
	createAgentDispatcher
	onLogs func(ctx context.Context) (string, error)
}

func (d *cancelLogsDispatcher) DispatchAgentLogs(ctx context.Context, _ *store.Agent, _ int) (string, error) {
	return d.onLogs(ctx)
}

type cancelLogQuerier struct {
	fakeLogQuerier
	onQuery func(ctx context.Context) (*LogQueryResult, error)
}

func (q *cancelLogQuerier) Query(ctx context.Context, _ LogQueryOptions) (*LogQueryResult, error) {
	return q.onQuery(ctx)
}

// TestHandleAgentLogs_ClientCanceled verifies that a client-canceled agent
// logs relay returns 499 request_canceled without an error-level log line,
// while a non-canceled failure still logs at ERROR and answers 502
// (ptone/scion#7137).
func TestHandleAgentLogs_ClientCanceled(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	// 1. Client cancels request mid-relay -> 499, no ERROR log.
	ctx, cancel := context.WithCancel(context.Background())
	srv.SetDispatcher(&cancelLogsDispatcher{
		onLogs: func(ctx context.Context) (string, error) {
			cancel()
			return "", fmt.Errorf("broker relay: %w", ctx.Err())
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agent.ID+"/logs", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != 499 {
		t.Fatalf("client-canceled /logs status = %d, want 499; body = %s", w.Code, w.Body.String())
	}
	var errResp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal 499 body: %v", err)
	}
	if errResp.Error.Code != "request_canceled" {
		t.Errorf("error code = %q, want %q", errResp.Error.Code, "request_canceled")
	}
	if strings.Contains(logBuf.String(), `"level":"ERROR"`) {
		t.Errorf("expected no ERROR log on client cancel, got:\n%s", logBuf.String())
	}

	// 2. Non-cancel error (request context still live) -> 502 and ERROR log.
	logBuf.Reset()
	srv.SetDispatcher(&cancelLogsDispatcher{
		onLogs: func(context.Context) (string, error) {
			return "", errors.New("broker unreachable")
		},
	})

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agent.ID+"/logs", nil)
	req2.Header.Set("Authorization", "Bearer "+testDevToken)
	w2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w2, req2)

	if w2.Code != http.StatusBadGateway {
		t.Fatalf("broker-error /logs status = %d, want 502; body = %s", w2.Code, w2.Body.String())
	}
	if !strings.Contains(logBuf.String(), `"level":"ERROR"`) {
		t.Errorf("expected ERROR log on broker failure, got:\n%s", logBuf.String())
	}
}

// TestHandleAgentCloudLogs_ClientCanceled verifies that client-canceled cloud
// and message log queries return 499 request_canceled without an ERROR log,
// while non-canceled backend errors still log at ERROR and answer 500
// (ptone/scion#7137).
func TestHandleAgentCloudLogs_ClientCanceled(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	endpoints := []string{
		"/api/v1/agents/" + agent.ID + "/cloud-logs",
		"/api/v1/agents/" + agent.ID + "/message-logs",
		"/api/v1/projects/" + agent.ProjectID + "/message-logs",
	}

	for _, path := range endpoints {
		t.Run("canceled_"+path, func(t *testing.T) {
			logBuf.Reset()
			ctx, cancel := context.WithCancel(context.Background())
			srv.logQueryService = &cancelLogQuerier{
				onQuery: func(ctx context.Context) (*LogQueryResult, error) {
					cancel()
					return nil, fmt.Errorf("cloud logging: %w", ctx.Err())
				},
			}

			req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != 499 {
				t.Fatalf("GET %s status = %d, want 499; body = %s", path, w.Code, w.Body.String())
			}
			var errResp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("unmarshal 499 body: %v", err)
			}
			if errResp.Error.Code != "request_canceled" {
				t.Errorf("error code = %q, want %q", errResp.Error.Code, "request_canceled")
			}
			if strings.Contains(logBuf.String(), `"level":"ERROR"`) {
				t.Errorf("GET %s: expected no ERROR log on client cancel, got:\n%s", path, logBuf.String())
			}
		})
	}

	// Non-cancel backend error still logs at ERROR and answers 500.
	logBuf.Reset()
	srv.logQueryService = &cancelLogQuerier{
		onQuery: func(context.Context) (*LogQueryResult, error) {
			return nil, errors.New("cloud logging unavailable")
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+agent.ID+"/cloud-logs", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("backend-error /cloud-logs status = %d, want 500; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(logBuf.String(), `"level":"ERROR"`) {
		t.Errorf("expected ERROR log on cloud logging backend failure, got:\n%s", logBuf.String())
	}
}

type tailRecordingLogsDispatcher struct {
	createAgentDispatcher
	calls []int
	logs  string
	err   error
}

func (d *tailRecordingLogsDispatcher) DispatchAgentLogs(_ context.Context, _ *store.Agent, tail int) (string, error) {
	d.calls = append(d.calls, tail)
	if d.err != nil {
		return "", d.err
	}
	return d.logs, nil
}

// TestHandleAgentLogs_TailValidation checks that handleAgentLogs rejects
// negative, non-numeric, and over-limit (> 10000) tail query values with
// 400 validation_error (field "tail") without calling the dispatcher/broker,
// while preserving 403/404 ahead of 400 and 400 ahead of 501.
func TestHandleAgentLogs_TailValidation(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)
	other := createTestAgent(t, s)
	disp := &tailRecordingLogsDispatcher{logs: "line1\n"}
	srv.SetDispatcher(disp)

	badValues := []string{
		"-1",
		"-500",
		"abc",
		"1.5",
		"10lines",
		" 10 ",
		"99999999999999999999",
		"10001",
	}
	for _, bad := range badValues {
		t.Run("invalid_"+bad, func(t *testing.T) {
			w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs?tail="+url.QueryEscape(bad))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("tail=%q: status = %d, want 400; body = %s", bad, w.Code, w.Body.String())
			}
			var resp struct {
				Error struct {
					Code    string                 `json:"code"`
					Message string                 `json:"message"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("tail=%q: unmarshal response: %v", bad, err)
			}
			if resp.Error.Code != ErrCodeValidationError {
				t.Errorf("tail=%q: code = %q, want %q", bad, resp.Error.Code, ErrCodeValidationError)
			}
			if resp.Error.Details["field"] != "tail" {
				t.Errorf("tail=%q: details.field = %v, want %q", bad, resp.Error.Details["field"], "tail")
			}
			if !strings.Contains(resp.Error.Message, "tail") {
				t.Errorf("tail=%q: message = %q, want mention of tail", bad, resp.Error.Message)
			}
		})
	}
	if len(disp.calls) != 0 {
		t.Fatalf("dispatcher called %d times for invalid tail values, want 0", len(disp.calls))
	}

	// Check order: 403 and 404 stay ahead of 400.
	noReadToken := srv.generateRecordedAgentToken(t, agent.ID, agent.ProjectID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	otherProjectToken := srv.generateRecordedAgentToken(t, other.ID, other.ProjectID, []AgentTokenScope{ScopeProjectRead}, nil)
	if w := doRequestWithAgentToken(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID+"/logs?tail=-1", nil, noReadToken); w.Code != http.StatusForbidden {
		t.Errorf("without read scope: status = %d, want 403", w.Code)
	}
	if w := doRequestWithAgentToken(t, srv, http.MethodGet, "/api/v1/agents/"+agent.ID+"/logs?tail=-1", nil, otherProjectToken); w.Code != http.StatusNotFound {
		t.Errorf("other project: status = %d, want 404", w.Code)
	}
	if w := getWithDevToken(srv, "/api/v1/agents/nonexistent/logs?tail=-1"); w.Code != http.StatusNotFound {
		t.Errorf("missing agent: status = %d, want 404", w.Code)
	}

	// Check order: 400 stays ahead of 501 (unconfigured dispatcher).
	srv.SetDispatcher(nil)
	if w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs?tail=10"); w.Code != http.StatusNotImplemented {
		t.Errorf("nil dispatcher + valid tail: status = %d, want 501", w.Code)
	}
	if w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs?tail=-1"); w.Code != http.StatusBadRequest {
		t.Errorf("nil dispatcher + invalid tail: status = %d, want 400", w.Code)
	}
}

// TestHandleAgentLogs_TailValidForwarded checks that absent, empty, zero, and
// valid positive tail values up to 10000 are accepted and forwarded to the
// dispatcher unchanged.
func TestHandleAgentLogs_TailValidForwarded(t *testing.T) {
	srv, s := testServer(t)
	agent := createTestAgent(t, s)
	disp := &tailRecordingLogsDispatcher{logs: "ok\n"}
	srv.SetDispatcher(disp)

	cases := []struct {
		name     string
		query    string
		wantTail int
	}{
		{name: "absent", query: "", wantTail: 0},
		{name: "empty", query: "?tail=", wantTail: 0},
		{name: "zero", query: "?tail=0", wantTail: 0},
		{name: "one", query: "?tail=1", wantTail: 1},
		{name: "fifty", query: "?tail=50", wantTail: 50},
		{name: "max_limit", query: "?tail=10000", wantTail: 10000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disp.calls = nil
			w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs"+tc.query)
			if w.Code != http.StatusOK {
				t.Fatalf("query=%q: status = %d, want 200; body = %s", tc.query, w.Code, w.Body.String())
			}
			if len(disp.calls) != 1 || disp.calls[0] != tc.wantTail {
				t.Fatalf("query=%q: dispatcher calls = %v, want [%d]", tc.query, disp.calls, tc.wantTail)
			}
		})
	}
}

// setupAgentWithBroker creates a broker, project, and agent in s so that
// HTTPAgentDispatcher dispatches GET /logs through client to that broker.
func setupAgentWithBroker(t *testing.T, s store.Store, brokerEndpoint string) (*store.RuntimeBroker, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID:       tid("broker-logs"),
		Name:     "logs-broker",
		Slug:     "logs-broker",
		Endpoint: brokerEndpoint,
		Status:   store.BrokerStatusOnline,
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("CreateRuntimeBroker: %v", err)
	}
	project := &store.Project{
		ID:        tid("proj-logs"),
		Name:      "logs-project",
		Slug:      "logs-project-" + tid("p"),
		GitRemote: "https://github.com/example/logs.git",
	}
	if err := s.CreateProject(ctx, project); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	agent := &store.Agent{
		ID:              tid("agent-logs"),
		Slug:            "agent-logs",
		Name:            "agent-logs",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
	}
	if err := s.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	return broker, agent
}

// TestHandleAgentLogs_Broker400Passthrough_BothTransports verifies end-to-end
// through HTTPAgentDispatcher on both the HTTP transport and the control
// channel transport that:
//   - a broker 400 invalid_request is passed through as 400 invalid_request
//     with a hub-owned fixed message (never leaking broker body text);
//   - a broker 400 with another code or non-JSON body stays 502 internal_error;
//   - a broker 500 or unreachable transport stays 502 internal_error.
func TestHandleAgentLogs_Broker400Passthrough_BothTransports(t *testing.T) {
	const hostileBrokerMsg = "leaked: /var/run/broker-secret internal-stack-trace"

	type brokerCase struct {
		name        string
		status      int
		body        string
		unreachable bool
		wantStatus  int
		wantCode    string
		wantNoLeak  bool
	}

	cases := []brokerCase{
		{
			name:       "broker_400_invalid_request_passthrough",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"invalid_request","message":"` + hostileBrokerMsg + `"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   ErrCodeInvalidRequest,
			wantNoLeak: true,
		},
		{
			name:       "broker_400_other_code_stays_502",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"some_other_code","message":"other 400"}}`,
			wantStatus: http.StatusBadGateway,
			wantCode:   ErrCodeInternalError,
		},
		{
			name:       "broker_400_non_json_proxy_stays_502",
			status:     http.StatusBadRequest,
			body:       `<html>Bad Request</html>`,
			wantStatus: http.StatusBadGateway,
			wantCode:   ErrCodeInternalError,
		},
		{
			name:       "broker_500_stays_502",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":"internal_error","message":"boom"}}`,
			wantStatus: http.StatusBadGateway,
			wantCode:   ErrCodeInternalError,
		},
		{
			name:        "broker_unreachable_stays_502",
			unreachable: true,
			wantStatus:  http.StatusBadGateway,
			wantCode:    ErrCodeInternalError,
		},
	}

	assertCase := func(t *testing.T, tc brokerCase, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d; body = %s", tc.name, w.Code, tc.wantStatus, w.Body.String())
		}
		var errResp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("%s: unmarshal body %q: %v", tc.name, w.Body.String(), err)
		}
		if errResp.Error.Code != tc.wantCode {
			t.Errorf("%s: code = %q, want %q", tc.name, errResp.Error.Code, tc.wantCode)
		}
		if tc.wantNoLeak {
			if strings.Contains(w.Body.String(), "broker-secret") || strings.Contains(w.Body.String(), "internal-stack-trace") {
				t.Errorf("%s: response leaked broker internals: %s", tc.name, w.Body.String())
			}
		}
	}

	t.Run("http_transport", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotTail string
				brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotTail = r.URL.Query().Get("tail")
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				endpoint := brokerSrv.URL
				if tc.unreachable {
					brokerSrv.Close()
				} else {
					t.Cleanup(brokerSrv.Close)
				}

				srv, s := testServer(t)
				_, agent := setupAgentWithBroker(t, s, endpoint)
				disp := NewHTTPAgentDispatcherWithClient(s, NewHTTPRuntimeBrokerClient(), false, slog.Default())
				srv.SetDispatcher(disp)

				w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs?tail=25")
				assertCase(t, tc, w)
				if !tc.unreachable && gotTail != "25" {
					t.Errorf("HTTP transport forwarded tail=%q, want %q", gotTail, "25")
				}
			})
		}
	})

	t.Run("control_channel_transport", func(t *testing.T) {
		runOverHubTunnels(t, func(t *testing.T, tr hubTunnelTransport) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					tunnel := &mockControlChannelTunnel{
						connected: !tc.unreachable,
						status:    tc.status,
						body:      []byte(tc.body),
					}
					ccClient := &ControlChannelBrokerClient{manager: tr.wrap(t, tunnel)}

					srv, s := testServer(t)
					_, agent := setupAgentWithBroker(t, s, "http://unused.local")
					disp := NewHTTPAgentDispatcherWithClient(s, ccClient, false, slog.Default())
					srv.SetDispatcher(disp)

					w := getWithDevToken(srv, "/api/v1/agents/"+agent.ID+"/logs?tail=25")
					assertCase(t, tc, w)
					if !tc.unreachable {
						if tunnel.lastRequest == nil {
							t.Fatalf("control channel did not receive request")
						}
						q, err := url.ParseQuery(tunnel.lastRequest.Query)
						if err != nil {
							t.Fatalf("parse tunnel query %q: %v", tunnel.lastRequest.Query, err)
						}
						if got := q.Get("tail"); got != "25" {
							t.Errorf("control channel forwarded tail=%q, want %q", got, "25")
						}
					}
				})
			}
		})
	})
}
