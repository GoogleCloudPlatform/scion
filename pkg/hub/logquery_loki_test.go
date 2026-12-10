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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// lokiStreamsBody is a query_range response with one hub line and one
// broker line.
const lokiStreamsBody = `{"status":"success","data":{"resultType":"streams","result":[` +
	`{"stream":{"service_name":"scion-hub","severity_number":"13","hub":"hub-a","agent_id":"agent-1","subsystem":"hub.dispatcher"},` +
	`"values":[["1765368000000000000","dispatch slow"]]},` +
	`{"stream":{"service_name":"scion-broker","severity_number":"9","subsystem":"broker.runtime"},` +
	`"values":[["1765367000000000000","container started"]]}]}}`

// startLokiStub serves body for every request and returns its URL.
func startLokiStub(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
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
	if !logQuerySupportsMessageLogs(lokiTestPlainQuerier{}) {
		t.Error("plain querier should hold the message log")
	}
	loki := &lokiLogQuerier{}
	if got := logQueryBackend(loki); got != LogBackendLoki {
		t.Errorf("loki backend = %q, want %q", got, LogBackendLoki)
	}
	if logQuerySupportsMessageLogs(loki) {
		t.Error("loki querier should not hold the message log")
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
	want := lokilog.Options{AgentID: "a", ProjectID: "p", BrokerID: "b", ParticipantID: "u", HubName: "h",
		Severity: "WARNING", Sources: []string{"hub"}, Search: "s", Limit: 50}
	if got.AgentID != want.AgentID || got.ProjectID != want.ProjectID || got.BrokerID != want.BrokerID ||
		got.ParticipantID != want.ParticipantID || got.HubName != want.HubName || got.Severity != want.Severity ||
		len(got.Sources) != 1 || got.Sources[0] != "hub" || got.Search != want.Search || got.Limit != want.Limit {
		t.Fatalf("lokiOptions = %+v, want %+v", got, want)
	}

	for _, logID := range []string{logging.MessageLogID, logging.ArtifactLogID, logging.AgentLogID} {
		if _, err := lokiOptions(LogQueryOptions{LogID: logID}); !errors.Is(err, errLogNotInLoki) {
			t.Errorf("lokiOptions(LogID %q) error = %v, want errLogNotInLoki", logID, err)
		}
	}
	if _, err := lokiOptions(LogQueryOptions{Severity: "LOUD"}); !errors.Is(err, errInvalidLogSeverity) {
		t.Errorf("invalid severity error = %v, want errInvalidLogSeverity", err)
	}
}

func TestLokiLogQuerier_Query(t *testing.T) {
	q, err := newLokiLogQuerier(lokilog.Config{URL: startLokiStub(t, lokiStreamsBody)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := q.Query(context.Background(), LogQueryOptions{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(result.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(result.Entries))
	}
	hubEntry, brokerEntry := result.Entries[0], result.Entries[1]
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

	if _, err := q.Query(context.Background(), LogQueryOptions{LogID: logging.MessageLogID}); !errors.Is(err, errLogNotInLoki) {
		t.Errorf("message log query error = %v, want errLogNotInLoki", err)
	}
}

func TestLokiLogQuerier_TailCancel(t *testing.T) {
	q, err := newLokiLogQuerier(lokilog.Config{
		URL:          startLokiStub(t, `{"status":"success","data":{"resultType":"streams","result":[]}}`),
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
