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

package lokilog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{name: "plain", cfg: Config{URL: "http://loki:3100"}},
		{name: "https with path", cfg: Config{URL: "https://logs.example.com/loki-gw/"}},
		{name: "basic auth", cfg: Config{URL: "https://logs.example.com", Username: "123", Password: "tok"}},
		{name: "empty", cfg: Config{}, wantErr: "required"},
		{name: "no scheme", cfg: Config{URL: "loki:3100"}, wantErr: "scheme"},
		{name: "bad scheme", cfg: Config{URL: "ftp://loki"}, wantErr: "scheme"},
		{name: "no host", cfg: Config{URL: "http:///x"}, wantErr: "no host"},
		{name: "userinfo", cfg: Config{URL: "https://user:secret@loki"}, wantErr: "credentials"},
		{name: "query", cfg: Config{URL: "https://loki/?a=b"}, wantErr: "query"},
		{name: "half basic auth", cfg: Config{URL: "https://loki", Username: "u"}, wantErr: "both"},
		{name: "password only", cfg: Config{URL: "https://loki", Password: "p"}, wantErr: "both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if strings.HasSuffix(c.URL(), "/") {
					t.Errorf("URL() = %q keeps a trailing slash", c.URL())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error echoes the password: %v", err)
			}
		})
	}
}

func TestQuery(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fake, c := startFakeLoki(t, Config{
		TenantID: "tenant-a",
		Username: "user-1",
		Password: "token-1",
		Now:      func() time.Time { return now },
	})
	fake.add(now.Add(-3*time.Minute), "older", hubLine(map[string]string{"agent_id": "a-1"}))
	fake.add(now.Add(-1*time.Minute), "newest", hubLine(map[string]string{
		"agent_id":        "a-1",
		"severity_number": "17",
		"severity_text":   "ERROR",
		"request_id":      "req-9",
	}))
	fake.add(now.Add(-2*time.Minute), "middle", hubLine(map[string]string{"service_name": "scion-broker", "broker_id": "b-1", "subsystem": "broker.runtime"}))

	entries, err := c.Query(context.Background(), Options{AgentID: "a-1", Limit: 2}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}

	reqs := fake.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.path != "/prefix/loki/api/v1/query_range" {
		t.Errorf("path = %q, want the base path plus /loki/api/v1/query_range", req.path)
	}
	if got := req.headers.Get("X-Scope-OrgID"); got != "tenant-a" {
		t.Errorf("X-Scope-OrgID = %q", got)
	}
	r := &http.Request{Header: req.headers}
	if u, p, ok := r.BasicAuth(); !ok || u != "user-1" || p != "token-1" {
		t.Errorf("basic auth = (%q, %q, %v)", u, p, ok)
	}
	wantQuery, _ := BuildQuery(Options{AgentID: "a-1"})
	if got := req.params.Get("query"); got != wantQuery {
		t.Errorf("query = %q, want %q", got, wantQuery)
	}
	if got := req.params.Get("direction"); got != "backward" {
		t.Errorf("direction = %q, want backward", got)
	}
	if got := req.params.Get("limit"); got != "2" {
		t.Errorf("limit = %q, want 2", got)
	}
	if got, want := req.params.Get("end"), strconv.FormatInt(now.UnixNano(), 10); got != want {
		t.Errorf("end = %s, want now (%s)", got, want)
	}
	if got, want := req.params.Get("start"), strconv.FormatInt(now.Add(-24*time.Hour).UnixNano(), 10); got != want {
		t.Errorf("start = %s, want 24h before now (%s)", got, want)
	}

	// The fake ignores the query, so it returns the two newest lines.
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Message != "newest" || entries[1].Message != "middle" {
		t.Fatalf("order = %q, %q, want newest first", entries[0].Message, entries[1].Message)
	}
	e := entries[0]
	if e.Severity != "ERROR" {
		t.Errorf("severity = %q, want ERROR", e.Severity)
	}
	if e.LogName != ServerLogName {
		t.Errorf("log name = %q, want %q", e.LogName, ServerLogName)
	}
	if e.Labels["agent_id"] != "a-1" || e.Labels["hub"] != "hub-a" || e.Labels["component"] != "scion-hub" {
		t.Errorf("labels = %v", e.Labels)
	}
	if e.Payload["subsystem"] != "hub.agents" || e.Payload["request_id"] != "req-9" || e.Payload["message"] != "newest" {
		t.Errorf("payload = %v", e.Payload)
	}
	for _, internal := range []string{"service_name", "service_namespace", "log_name", "severity_number", "severity_text", "scope_name", "hub"} {
		if _, ok := e.Payload[internal]; ok {
			t.Errorf("payload keeps %q: %v", internal, e.Payload)
		}
	}
	if !strings.HasPrefix(e.ID, "loki-") {
		t.Errorf("ID = %q", e.ID)
	}
	if entries[1].Labels["component"] != "scion-broker" || entries[1].Labels["broker_id"] != "b-1" {
		t.Errorf("broker entry labels = %v", entries[1].Labels)
	}

	// The same line read again has the same ID.
	again, err := c.Query(context.Background(), Options{AgentID: "a-1", Limit: 2}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("Query again: %v", err)
	}
	if again[0].ID != e.ID {
		t.Errorf("ID changed between queries: %q then %q", e.ID, again[0].ID)
	}
}

func TestQuery_TimeRangeAndLimits(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fake, c := startFakeLoki(t, Config{Now: func() time.Time { return now }})
	since := now.Add(-time.Hour)
	until := now.Add(-time.Minute)
	for _, tc := range []struct {
		limit int
		want  string
	}{{0, "200"}, {5000, "1000"}, {7, "7"}} {
		if _, err := c.Query(context.Background(), Options{Limit: tc.limit}, since, until); err != nil {
			t.Fatalf("Query: %v", err)
		}
		reqs := fake.snapshot()
		req := reqs[len(reqs)-1]
		if got := req.params.Get("limit"); got != tc.want {
			t.Errorf("Limit %d: limit = %s, want %s", tc.limit, got, tc.want)
		}
		if req.params.Get("start") != strconv.FormatInt(since.UnixNano(), 10) || req.params.Get("end") != strconv.FormatInt(until.UnixNano(), 10) {
			t.Errorf("range = [%s, %s), want [since, until)", req.params.Get("start"), req.params.Get("end"))
		}
	}
	if len(fake.snapshot()) != 3 {
		t.Fatalf("requests = %d, want 3", len(fake.snapshot()))
	}
}

func TestQuery_NoStreamSendsNothing(t *testing.T) {
	fake, c := startFakeLoki(t, Config{})
	entries, err := c.Query(context.Background(), Options{LogID: "scion-other"}, time.Time{}, time.Time{})
	if err != nil || len(entries) != 0 {
		t.Fatalf("Query = (%v, %v), want no entries and no error", entries, err)
	}
	if n := len(fake.snapshot()); n != 0 {
		t.Fatalf("requests = %d, want none", n)
	}
}

func TestQuery_InvalidSeverity(t *testing.T) {
	fake, c := startFakeLoki(t, Config{})
	if _, err := c.Query(context.Background(), Options{Severity: "warn"}, time.Time{}, time.Time{}); !errors.Is(err, ErrInvalidSeverity) {
		t.Fatalf("error = %v, want ErrInvalidSeverity", err)
	}
	if _, _, err := c.Tail(context.Background(), Options{Severity: "warn"}); !errors.Is(err, ErrInvalidSeverity) {
		t.Fatalf("Tail error = %v, want ErrInvalidSeverity", err)
	}
	if n := len(fake.snapshot()); n != 0 {
		t.Fatalf("requests = %d, want none", n)
	}
}

func TestQuery_HTTPError(t *testing.T) {
	fake, c := startFakeLoki(t, Config{Password: "token-xyz", Username: "u"})
	fake.fail(http.StatusBadRequest, "parse error at line 1\ncol 5")
	_, err := c.Query(context.Background(), Options{}, time.Time{}, time.Time{})
	if err == nil {
		t.Fatal("Query succeeded against a failing Loki")
	}
	msg := err.Error()
	if !strings.Contains(msg, "HTTP 400") || !strings.Contains(msg, "parse error at line 1 col 5") {
		t.Errorf("error = %q, want the status and the one-line body", msg)
	}
	if strings.Contains(msg, "token-xyz") {
		t.Errorf("error echoes the password: %q", msg)
	}
}

func TestQuery_TransportErrorOmitsURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, err := New(Config{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Query(context.Background(), Options{Search: "secret-search-term"}, time.Time{}, time.Time{})
	if err == nil {
		t.Fatal("Query succeeded against a closed server")
	}
	if strings.Contains(err.Error(), "secret-search-term") || strings.Contains(err.Error(), "query_range?") {
		t.Errorf("transport error carries the request URL: %v", err)
	}
}

func TestQuery_BadResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      "nope",
		"error status":  `{"status":"error","data":{"resultType":"streams","result":[]}}`,
		"matrix result": `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		"short value":   `{"status":"success","data":{"resultType":"streams","result":[{"stream":{},"values":[["1"]]}]}}`,
		"bad timestamp": `{"status":"success","data":{"resultType":"streams","result":[{"stream":{},"values":[["x","l"]]}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c, err := New(Config{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Query(context.Background(), Options{}, time.Time{}, time.Time{}); err == nil {
				t.Fatal("Query accepted a malformed response")
			}
		})
	}
}

func TestQuery_CategorizedValueAccepted(t *testing.T) {
	// A third element (categorized labels) in a value is ignored.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"streams","result":[` +
			`{"stream":{"service_name":"scion-hub","severity_number":"13"},"values":[["1765368000000000000","careful",{"structuredMetadata":{"x":"y"}}]]}]}}`))
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := c.Query(context.Background(), Options{}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(entries) != 1 || entries[0].Message != "careful" || entries[0].Severity != "WARNING" {
		t.Fatalf("entries = %+v", entries)
	}
	if !entries[0].Timestamp.Equal(time.Unix(0, 1765368000000000000)) {
		t.Errorf("timestamp = %v", entries[0].Timestamp)
	}
}

// TestNewEntry_DedicatedLogs checks the conversion of message, artifact and
// agent log lines: the log name comes from log_name, the dedicated logs'
// attributes are promoted to labels as the Cloud Logging handlers promote
// them, and an agent line takes its identity from the stamped attributes.
func TestNewEntry_DedicatedLogs(t *testing.T) {
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	msg := newEntry(ts, "message dispatched", hubLine(map[string]string{
		"log_name": MessageLogName, "sender": "agent:a", "sender_id": "a-1", "recipient": "user:u",
		"recipient_id": "u-1", "msg_type": "instruction", "urgent": "true", "message_content": "hi",
		"action": "not-promoted-here",
	}))
	if msg.LogName != MessageLogName {
		t.Errorf("message log name = %q", msg.LogName)
	}
	for k, want := range map[string]string{"sender": "agent:a", "sender_id": "a-1", "recipient": "user:u", "recipient_id": "u-1", "msg_type": "instruction", "urgent": "true"} {
		if msg.Labels[k] != want {
			t.Errorf("message label %s = %q, want %q (labels %v)", k, msg.Labels[k], want, msg.Labels)
		}
	}
	if _, ok := msg.Labels["action"]; ok {
		t.Errorf("message entry promotes an artifact attribute: %v", msg.Labels)
	}
	if msg.Payload["message_content"] != "hi" {
		t.Errorf("message payload = %v, want message_content", msg.Payload)
	}

	art := newEntry(ts, "artifact read", hubLine(map[string]string{
		"log_name": ArtifactLogName, "artifact_id": "art-1", "action": "read", "outcome": "allow", "sender": "x",
	}))
	if art.LogName != ArtifactLogName || art.Labels["artifact_id"] != "art-1" || art.Labels["action"] != "read" || art.Labels["outcome"] != "allow" {
		t.Errorf("artifact entry = %+v", art)
	}
	if _, ok := art.Labels["sender"]; ok {
		t.Errorf("artifact entry promotes a message attribute: %v", art.Labels)
	}

	agent := newEntry(ts, "api_request", map[string]string{
		"service_name": "claude-code", "service_namespace": "scion", "log_name": AgentLogName,
		"scion_agent_id": "a-1", "scion_project_id": "p-1", "scion_broker_id": "b-1", "hub": "hub-a",
		// Record attributes a harness wrote under the server's identity
		// names: they must not label the entry as another agent's.
		"agent_id": "victim", "project_id": "other-project",
	})
	if agent.LogName != AgentLogName {
		t.Errorf("agent log name = %q", agent.LogName)
	}
	for k, want := range map[string]string{"agent_id": "a-1", "project_id": "p-1", "broker_id": "b-1", "hub": "hub-a", "component": "claude-code"} {
		if agent.Labels[k] != want {
			t.Errorf("agent label %s = %q, want %q (labels %v)", k, agent.Labels[k], want, agent.Labels)
		}
	}

	if agent.Payload["agent_id"] != "victim" {
		t.Errorf("the harness's own agent_id attribute stays in the payload, got %v", agent.Payload["agent_id"])
	}

	// On the server log, the stamped attributes do not stand in for the
	// server's own.
	server := newEntry(ts, "x", hubLine(map[string]string{"scion_agent_id": "a-9"}))
	if _, ok := server.Labels["agent_id"]; ok {
		t.Errorf("server entry took agent_id from scion_agent_id: %v", server.Labels)
	}
}
