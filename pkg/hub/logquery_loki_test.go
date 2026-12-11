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

package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// lokiStreamsBody is a query_range response with one line of each log: a
// hub line, a broker line, a message, an artifact decision and an agent
// line, newest first.
const lokiStreamsBody = `{"status":"success","data":{"resultType":"streams","result":[` +
	`{"stream":{"service_name":"scion-hub","log_name":"scion-server","severity_number":"13","hub":"hub-a","agent_id":"agent-1","subsystem":"hub.dispatcher"},` +
	`"values":[["1765368000000000000","dispatch slow"]]},` +
	`{"stream":{"service_name":"scion-broker","log_name":"scion-server","severity_number":"9","subsystem":"broker.runtime"},` +
	`"values":[["1765367000000000000","container started"]]},` +
	`{"stream":{"service_name":"scion-hub","log_name":"scion-messages","severity_number":"9","sender":"agent:a","recipient_id":"user-1","message_content":"hi"},` +
	`"values":[["1765366000000000000","message dispatched"]]},` +
	`{"stream":{"service_name":"scion-hub","log_name":"scion-artifacts","severity_number":"9","artifact_id":"art-1","outcome":"allow"},` +
	`"values":[["1765365000000000000","artifact read"]]},` +
	`{"stream":{"service_name":"claude-code","log_name":"scion-agents","severity_number":"9","scion_agent_id":"agent-1","hub":"hub-a"},` +
	`"values":[["1765364000000000000","api_request"]]}]}}`

// startLokiStub serves body for every request and returns its URL and a
// function that returns the LogQL query of the last request.
func startLokiStub(t *testing.T, body string) (string, func() string) {
	t.Helper()
	var mu sync.Mutex
	var last string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.URL.Query().Get("query")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

// lokiTestPlainQuerier is a logQuerier with only the base methods, as Cloud
// Logging and the handler test fakes are.
type lokiTestPlainQuerier struct{}

func (lokiTestPlainQuerier) Query(context.Context, LogQueryOptions) (*LogQueryResult, error) {
	return &LogQueryResult{}, nil
}

func (lokiTestPlainQuerier) Tail(context.Context, LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	ch := make(chan CloudLogEntry)
	close(ch)
	return ch, func() {}, nil
}
func (lokiTestPlainQuerier) GCPProjectID() string { return "p" }
func (lokiTestPlainQuerier) Close() error         { return nil }

func TestLogQueryBackendOf(t *testing.T) {
	if got := logQueryBackend(lokiTestPlainQuerier{}); got != LogBackendCloudLogging {
		t.Errorf("plain querier backend = %q, want %q", got, LogBackendCloudLogging)
	}
	loki := &lokiLogQuerier{}
	if got := logQueryBackend(loki); got != LogBackendLoki {
		t.Errorf("loki backend = %q, want %q", got, LogBackendLoki)
	}
	if loki.GCPProjectID() != "" {
		t.Error("loki querier reports a GCP project")
	}
}

func TestNewLogQueryService_Backends(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		cfg      ServerConfig
		wantLoki bool
		wantNil  bool
	}{
		{name: "loki", cfg: ServerConfig{LogQuery: LogQueryConfig{Backend: "loki", Loki: lokilog.Config{URL: "http://127.0.0.1:1"}}}, wantLoki: true},
		{name: "loki is case-insensitive", cfg: ServerConfig{LogQuery: LogQueryConfig{Backend: " Loki ", Loki: lokilog.Config{URL: "http://127.0.0.1:1"}}}, wantLoki: true},
		{name: "loki without URL", cfg: ServerConfig{LogQuery: LogQueryConfig{Backend: "loki"}}, wantNil: true},
		{name: "loki with bad URL", cfg: ServerConfig{LogQuery: LogQueryConfig{Backend: "loki", Loki: lokilog.Config{URL: "loki:3100"}}}, wantNil: true},
		{name: "unknown backend", cfg: ServerConfig{LogQuery: LogQueryConfig{Backend: "elasticsearch"}}, wantNil: true},
		{name: "default without cloud log query", cfg: ServerConfig{DisableCloudLogQuery: true}, wantNil: true},
		{name: "cloud logging without cloud log query", cfg: ServerConfig{DisableCloudLogQuery: true, LogQuery: LogQueryConfig{Backend: "cloud_logging"}}, wantNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newLogQueryService(ctx, tc.cfg)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("newLogQueryService = %T, want nil", got)
				}
				return
			}
			if _, ok := got.(*lokiLogQuerier); ok != tc.wantLoki {
				t.Fatalf("newLogQueryService = %T, want loki %v", got, tc.wantLoki)
			}
		})
	}
}

func TestLokiOptions(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got, err := lokiOptions(LogQueryOptions{
		AgentID:       "a",
		ProjectID:     "p",
		BrokerID:      "b",
		ParticipantID: "u",
		HubName:       "h",
		Severity:      "warning",
		Sources:       []string{"hub"},
		Search:        "s",
		Tail:          50,
		Since:         since,
		LogID:         logging.ServerLogID,
	})
	if err != nil {
		t.Fatalf("lokiOptions: %v", err)
	}
	want := lokilog.Options{LogID: logging.ServerLogID, AgentID: "a", ProjectID: "p", BrokerID: "b", ParticipantID: "u", HubName: "h",
		Severity: "WARNING", Sources: []string{"hub"}, Search: "s", Limit: 50}
	if got.LogID != want.LogID || got.AgentID != want.AgentID || got.ProjectID != want.ProjectID || got.BrokerID != want.BrokerID ||
		got.ParticipantID != want.ParticipantID || got.HubName != want.HubName || got.Severity != want.Severity ||
		len(got.Sources) != 1 || got.Sources[0] != "hub" || got.Search != want.Search || got.Limit != want.Limit {
		t.Fatalf("lokiOptions = %+v, want %+v", got, want)
	}

	if _, err := lokiOptions(LogQueryOptions{Severity: "LOUD"}); !errors.Is(err, errInvalidLogSeverity) {
		t.Errorf("invalid severity error = %v, want errInvalidLogSeverity", err)
	}
}

// TestLokiLogNames pins lokilog's log names and service namespace to the
// ones the exporters write (pkg/util/logging), as lokilog does not import
// that package.
func TestLokiLogNames(t *testing.T) {
	for got, want := range map[string]string{
		lokilog.ServerLogName:   logging.ServerLogID,
		lokilog.MessageLogName:  logging.MessageLogID,
		lokilog.ArtifactLogName: logging.ArtifactLogID,
		lokilog.AgentLogName:    logging.AgentLogID,
	} {
		if got != want {
			t.Errorf("lokilog log name %q, want the log ID %q", got, want)
		}
	}
	query, _ := lokilog.BuildQuery(lokilog.Options{})
	if want := "service_namespace=" + strconv.Quote(logging.OTelServiceNamespace); !strings.Contains(query, want) {
		t.Errorf("query %q does not select %s", query, want)
	}
}

func TestLokiLogQuerier_Query(t *testing.T) {
	url, lastQuery := startLokiStub(t, lokiStreamsBody)
	q, err := newLokiLogQuerier(lokilog.Config{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	result, err := q.Query(context.Background(), LogQueryOptions{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(result.Entries) != 5 {
		t.Fatalf("entries = %d, want 5", len(result.Entries))
	}
	hubEntry, brokerEntry := result.Entries[0], result.Entries[1]
	msgEntry, artEntry, agentEntry := result.Entries[2], result.Entries[3], result.Entries[4]
	if hubEntry.Message != "dispatch slow" || hubEntry.Severity != "WARNING" {
		t.Errorf("hub entry = %+v", hubEntry)
	}
	if hubEntry.LogName != logging.ServerLogID || hubEntry.InsertID == "" {
		t.Errorf("hub entry log name %q, insert ID %q", hubEntry.LogName, hubEntry.InsertID)
	}
	if hubEntry.Labels["agent_id"] != "agent-1" || hubEntry.Labels["hub"] != "hub-a" {
		t.Errorf("hub entry labels = %v", hubEntry.Labels)
	}
	if got := classifySource(hubEntry); got != "hub" {
		t.Errorf("hub entry source = %q, want hub", got)
	}
	if got := classifySource(brokerEntry); got != "broker" {
		t.Errorf("broker entry source = %q, want broker", got)
	}
	if diag := toDiagnosticEntry(brokerEntry); diag.Source != "broker" || diag.Severity != "INFO" {
		t.Errorf("broker diagnostic entry = %+v", diag)
	}

	for entry, want := range map[*CloudLogEntry]string{&msgEntry: "messages", &artEntry: "artifacts", &agentEntry: "agent"} {
		if got := classifySource(*entry); got != want {
			t.Errorf("entry %q source = %q, want %q", entry.Message, got, want)
		}
	}
	if msgEntry.Labels["sender"] != "agent:a" || msgEntry.Labels["recipient_id"] != "user-1" || msgEntry.JSONPayload["message_content"] != "hi" {
		t.Errorf("message entry = %+v", msgEntry)
	}
	if agentEntry.Labels["agent_id"] != "agent-1" || agentEntry.Labels["component"] != "claude-code" {
		t.Errorf("agent entry labels = %v", agentEntry.Labels)
	}

	// A message log query selects the message log, scoped to the
	// participant.
	if _, err := q.Query(context.Background(), LogQueryOptions{LogID: logging.MessageLogID, ParticipantID: "user-1"}); err != nil {
		t.Fatalf("message log query: %v", err)
	}
	for _, want := range []string{`log_name="scion-messages"`, `recipient_id="user-1" or sender_id="user-1"`} {
		if got := lastQuery(); !strings.Contains(got, want) {
			t.Errorf("message log query %q lacks %s", got, want)
		}
	}
}

func TestLokiLogQuerier_TailCancel(t *testing.T) {
	url, _ := startLokiStub(t, `{"status":"success","data":{"resultType":"streams","result":[]}}`)
	q, err := newLokiLogQuerier(lokilog.Config{
		URL:          url,
		TailInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := q.Tail(context.Background(), LogQueryOptions{})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("unexpected entry")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tail channel not closed after cancel")
	}
}
