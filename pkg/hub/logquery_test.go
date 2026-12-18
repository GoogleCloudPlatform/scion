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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	gcplog "cloud.google.com/go/logging"
	logpb "cloud.google.com/go/logging/apiv2/loggingpb"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestBuildLogFilter(t *testing.T) {
	tests := []struct {
		name     string
		opts     LogQueryOptions
		expected string
	}{
		{
			name:     "empty options",
			opts:     LogQueryOptions{},
			expected: "",
		},
		{
			name: "agent ID only",
			opts: LogQueryOptions{
				AgentID: "agent-123",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123")`,
		},
		{
			name: "agent ID with severity",
			opts: LogQueryOptions{
				AgentID:  "agent-123",
				Severity: "ERROR",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND severity >= ERROR`,
		},
		{
			name: "all filters",
			opts: LogQueryOptions{
				AgentID:  "agent-123",
				Since:    time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC),
				Until:    time.Date(2026, 3, 7, 11, 0, 0, 0, time.UTC),
				Severity: "INFO",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND timestamp >= "2026-03-07T10:00:00Z" AND timestamp < "2026-03-07T11:00:00Z" AND severity >= INFO`,
		},
		{
			name: "severity case normalization",
			opts: LogQueryOptions{
				Severity: "warning",
			},
			expected: `severity >= WARNING`,
		},
		{
			name: "broker ID filter",
			opts: LogQueryOptions{
				AgentID:  "agent-123",
				BrokerID: "broker-west-1",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND (labels.broker_id = "broker-west-1" OR labels."scion.broker.id" = "broker-west-1")`,
		},
		{
			name: "all filters with broker",
			opts: LogQueryOptions{
				AgentID:  "agent-123",
				BrokerID: "broker-east-1",
				Since:    time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC),
				Severity: "ERROR",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND (labels.broker_id = "broker-east-1" OR labels."scion.broker.id" = "broker-east-1") AND timestamp >= "2026-03-07T10:00:00Z" AND severity >= ERROR`,
		},
		{
			name: "project ID filter",
			opts: LogQueryOptions{
				AgentID:   "agent-123",
				ProjectID: "project-abc",
			},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND labels.project_id = "project-abc"`,
		},
		{
			name:     "severity clause uses the table constant",
			opts:     LogQueryOptions{Severity: "Notice"},
			expected: `severity >= NOTICE`,
		},
		{
			name:     "unknown severity writes no clause",
			opts:     LogQueryOptions{AgentID: "agent-123", Severity: "INFO OR true"},
			expected: `(labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123")`,
		},
		{
			name:     "non-ASCII severity writes no clause",
			opts:     LogQueryOptions{Severity: "\u0131nfo"},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildLogFilter(tt.opts)
			if result != tt.expected {
				t.Errorf("BuildLogFilter() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestNormalizeLogSeverity(t *testing.T) {
	for _, name := range []string{"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"} {
		for _, in := range []string{name, strings.ToLower(name), strings.ToUpper(name[:1]) + strings.ToLower(name[1:])} {
			got, ok := normalizeLogSeverity(in)
			if !ok || got != name {
				t.Errorf("normalizeLogSeverity(%q) = %q, %v; want %q, true", in, got, ok, name)
			}
		}
	}

	for _, in := range []string{
		"",
		"TRACE",
		"warn",
		"INFO ",
		" INFO",
		"INFO OR true",
		"INFO\x00",
		"5",
		"\u0131nfo", // dotless i: strings.ToUpper would give INFO
		// The Kelvin sign Unicode-folds to k and the long s to s, but no
		// table name contains k or s, so no table name can Unicode-fold
		// to a non-ASCII form: EqualFold refuses these two even without
		// the non-ASCII byte check, which is defence in depth.
		"\u212Aritical",
		"CRITICA\u017F",
	} {
		if got, ok := normalizeLogSeverity(in); ok {
			t.Errorf("normalizeLogSeverity(%q) = %q, true; want refused", in, got)
		}
	}
}

func TestLogQueryService_InvalidSeverityRefusedBeforeFilter(t *testing.T) {
	// A zero-value service has no clients: reaching the client would panic,
	// so a returned error shows the check runs before any filter is built.
	svc := &LogQueryService{}
	opts := LogQueryOptions{Severity: "TRACE"}

	if _, err := svc.Query(context.Background(), opts); !errors.Is(err, errInvalidLogSeverity) {
		t.Errorf("Query error = %v, want errInvalidLogSeverity", err)
	}
	if _, _, err := svc.Tail(context.Background(), opts); !errors.Is(err, errInvalidLogSeverity) {
		t.Errorf("Tail error = %v, want errInvalidLogSeverity", err)
	}
}

func TestBuildLogFilter_LogID(t *testing.T) {
	tests := []struct {
		name      string
		opts      LogQueryOptions
		projectID string
		expected  string
	}{
		{
			name: "logID with project ID",
			opts: LogQueryOptions{
				AgentID: "agent-123",
				LogID:   "scion-messages",
			},
			projectID: "my-project",
			expected:  `logName = "projects/my-project/logs/scion-messages" AND (labels.recipient_id = "agent-123" OR labels.sender_id = "agent-123") AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*)`,
		},
		{
			name: "logID without project ID",
			opts: LogQueryOptions{
				AgentID: "agent-123",
				LogID:   "scion-messages",
			},
			projectID: "",
			expected:  `(labels.recipient_id = "agent-123" OR labels.sender_id = "agent-123") AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*)`,
		},
		{
			name: "no logID with project ID uses whitelist filter",
			opts: LogQueryOptions{
				AgentID: "agent-123",
			},
			projectID: "my-project",
			expected:  `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts") AND (labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123")`,
		},
		{
			name: "message log uses ID-based sender and recipient filter",
			opts: LogQueryOptions{
				AgentID: "agent-123",
				LogID:   "scion-messages",
			},
			projectID: "my-project",
			expected:  `logName = "projects/my-project/logs/scion-messages" AND (labels.recipient_id = "agent-123" OR labels.sender_id = "agent-123") AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*)`,
		},
		{
			// Project Messages view: only message records, no
			// log_kind=event entries and none without sender or
			// recipient labels.
			name: "project message log keeps message records only",
			opts: LogQueryOptions{
				ProjectID: "project-abc",
				LogID:     "scion-messages",
			},
			projectID: "my-project",
			expected:  `logName = "projects/my-project/logs/scion-messages" AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*) AND labels.project_id = "project-abc"`,
		},
		{
			name: "message log with project_id filter",
			opts: LogQueryOptions{
				AgentID:   "agent-123",
				ProjectID: "project-abc",
				LogID:     "scion-messages",
			},
			projectID: "my-project",
			expected:  `logName = "projects/my-project/logs/scion-messages" AND (labels.recipient_id = "agent-123" OR labels.sender_id = "agent-123") AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*) AND labels.project_id = "project-abc"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildLogFilter(tt.opts, tt.projectID)
			if result != tt.expected {
				t.Errorf("BuildLogFilter() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestBuildLogFilter_Whitelist(t *testing.T) {
	tests := []struct {
		name      string
		opts      LogQueryOptions
		projectID string
		expected  string
	}{
		{
			name:      "default filter produces whitelist not exclusion",
			opts:      LogQueryOptions{},
			projectID: "my-project",
			expected:  `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts")`,
		},
		{
			name:      "whitelist excludes Cloud SQL logs implicitly",
			opts:      LogQueryOptions{},
			projectID: "my-project",
			// The whitelist only admits scion-server, scion-agents, scion-messages, scion-artifacts.
			// A Cloud SQL logName like "projects/my-project/logs/cloudsql.googleapis.com%2Fpostgres.log"
			// would NOT match any of these, so it is excluded.
			expected: `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts")`,
		},
		{
			name:      "whitelist excludes request log implicitly",
			opts:      LogQueryOptions{},
			projectID: "my-project",
			// scion_request_log is NOT in the whitelist, so it is excluded.
			expected: `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts")`,
		},
		{
			name: "explicit LogID overrides whitelist",
			opts: LogQueryOptions{
				LogID: "scion-messages",
			},
			projectID: "my-project",
			expected:  `logName = "projects/my-project/logs/scion-messages" AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildLogFilter(tt.opts, tt.projectID)
			if result != tt.expected {
				t.Errorf("BuildLogFilter() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestBuildLogFilter_HubName(t *testing.T) {
	tests := []struct {
		name      string
		opts      LogQueryOptions
		projectID string
		expected  string
	}{
		{
			name: "HubName filter emitted when set",
			opts: LogQueryOptions{
				HubName: "scion-community",
			},
			projectID: "my-project",
			expected:  `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts") AND labels.hub = "scion-community"`,
		},
		{
			name: "HubName filter omitted when empty",
			opts: LogQueryOptions{
				HubName: "",
			},
			projectID: "my-project",
			expected:  `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts")`,
		},
		{
			name: "HubName filter with agent and severity",
			opts: LogQueryOptions{
				AgentID:  "agent-123",
				HubName:  "scion-gteam",
				Severity: "ERROR",
			},
			projectID: "my-project",
			expected:  `(logName = "projects/my-project/logs/scion-server" OR logName = "projects/my-project/logs/scion-agents" OR logName = "projects/my-project/logs/scion-messages" OR logName = "projects/my-project/logs/scion-artifacts") AND (labels.agent_id = "agent-123" OR labels."scion.agent.id" = "agent-123") AND severity >= ERROR AND labels.hub = "scion-gteam"`,
		},
		{
			name: "HubName filter without project ID",
			opts: LogQueryOptions{
				HubName: "scion-community",
			},
			expected: `labels.hub = "scion-community"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildLogFilter(tt.opts, tt.projectID)
			if result != tt.expected {
				t.Errorf("BuildLogFilter() = %q, want %q", result, tt.expected)
			}
		})
	}
}

func TestBuildLogFilter_CloudSQLExclusion(t *testing.T) {
	// Verify that the whitelist approach excludes non-Scion log names.
	// Cloud SQL logs like "cloudsql.googleapis.com/postgres.log" would have
	// logName = "projects/my-project/logs/cloudsql.googleapis.com%2Fpostgres.log"
	// which does NOT match any of the whitelisted Scion log names.
	filter := BuildLogFilter(LogQueryOptions{}, "my-project")

	// The filter should be a positive whitelist — it should contain OR clauses
	// for scion-server, scion-agents, scion-messages only.
	if !strings.Contains(filter, `logName = "projects/my-project/logs/scion-server"`) {
		t.Error("filter should include scion-server in whitelist")
	}
	if !strings.Contains(filter, `logName = "projects/my-project/logs/scion-agents"`) {
		t.Error("filter should include scion-agents in whitelist")
	}
	if !strings.Contains(filter, `logName = "projects/my-project/logs/scion-messages"`) {
		t.Error("filter should include scion-messages in whitelist")
	}
	// Should NOT contain a negative filter
	if strings.Contains(filter, `logName !=`) {
		t.Error("filter should not use negative logName filter")
	}
	// Should NOT contain cloudsql or request log in the filter
	if strings.Contains(filter, "cloudsql") {
		t.Error("filter should not reference cloudsql logs")
	}
	if strings.Contains(filter, "scion_request_log") {
		t.Error("filter should not reference scion_request_log (it should be excluded by omission from whitelist)")
	}
}

func TestConvertLogEntry(t *testing.T) {
	t.Run("string payload", func(t *testing.T) {
		ts := time.Date(2026, 3, 7, 10, 15, 32, 0, time.UTC)
		entry := &gcplog.Entry{
			Timestamp: ts,
			Severity:  gcplog.Info,
			Payload:   "Agent started processing task",
			Labels: map[string]string{
				"agent_id":   "abc123",
				"project_id": tid("my-project"),
			},
			InsertID: "insert-1",
		}

		result := ConvertLogEntry(entry)

		if result.Timestamp != ts {
			t.Errorf("Timestamp = %v, want %v", result.Timestamp, ts)
		}
		if result.Severity != "Info" {
			t.Errorf("Severity = %q, want %q", result.Severity, "Info")
		}
		if result.Message != "Agent started processing task" {
			t.Errorf("Message = %q, want %q", result.Message, "Agent started processing task")
		}
		if result.InsertID != "insert-1" {
			t.Errorf("InsertID = %q, want %q", result.InsertID, "insert-1")
		}
		if result.Labels["agent_id"] != "abc123" {
			t.Errorf("Labels[agent_id] = %q, want %q", result.Labels["agent_id"], "abc123")
		}
	})

	t.Run("map payload with message", func(t *testing.T) {
		entry := &gcplog.Entry{
			Timestamp: time.Now(),
			Severity:  gcplog.Error,
			Payload: map[string]interface{}{
				"message":   "Failed to route message",
				"subsystem": "hub.dispatch",
				"error":     "connection refused",
			},
			InsertID: "insert-2",
		}

		result := ConvertLogEntry(entry)

		if result.Message != "Failed to route message" {
			t.Errorf("Message = %q, want %q", result.Message, "Failed to route message")
		}
		if result.JSONPayload["subsystem"] != "hub.dispatch" {
			t.Errorf("JSONPayload[subsystem] = %v, want %q", result.JSONPayload["subsystem"], "hub.dispatch")
		}
	})

	t.Run("source location", func(t *testing.T) {
		entry := &gcplog.Entry{
			Timestamp: time.Now(),
			Severity:  gcplog.Warning,
			Payload:   "test",
			InsertID:  "insert-3",
			SourceLocation: &logpb.LogEntrySourceLocation{
				File:     "pkg/hub/dispatch.go",
				Line:     342,
				Function: "github.com/GoogleCloudPlatform/scion/pkg/hub.(*Server).dispatch",
			},
		}

		result := ConvertLogEntry(entry)

		if result.SourceLocation == nil {
			t.Fatal("SourceLocation is nil")
		}
		if result.SourceLocation.File != "pkg/hub/dispatch.go" {
			t.Errorf("File = %q, want %q", result.SourceLocation.File, "pkg/hub/dispatch.go")
		}
		if result.SourceLocation.Line != "342" {
			t.Errorf("Line = %q, want %q", result.SourceLocation.Line, "342")
		}
	})

	t.Run("resource info", func(t *testing.T) {
		entry := &gcplog.Entry{
			Timestamp: time.Now(),
			Severity:  gcplog.Info,
			Payload:   "test",
			InsertID:  "insert-4",
			Resource: &mrpb.MonitoredResource{
				Type: "gce_instance",
				Labels: map[string]string{
					"instance_id": "12345",
					"zone":        "us-central1-a",
				},
			},
		}

		result := ConvertLogEntry(entry)

		if result.Resource == nil {
			t.Fatal("Resource is nil")
		}
		if result.Resource["type"] != "gce_instance" {
			t.Errorf("Resource.type = %v, want %q", result.Resource["type"], "gce_instance")
		}
		labels, ok := result.Resource["labels"].(map[string]interface{})
		if !ok {
			t.Fatal("Resource.labels is not a map")
		}
		if labels["instance_id"] != "12345" {
			t.Errorf("Resource.labels.instance_id = %v, want %q", labels["instance_id"], "12345")
		}
	})
}

func TestLogQueryOptionsTailCapping(t *testing.T) {
	// Test that tail defaults and caps are applied correctly
	// This is tested indirectly through the Query method, but we can
	// verify the BuildLogFilter doesn't add tail to the filter.
	opts := LogQueryOptions{
		AgentID: "test",
		Tail:    5000, // Over the 1000 cap
	}
	filter := BuildLogFilter(opts)
	// Tail should not appear in the filter string
	if filter != `(labels.agent_id = "test" OR labels."scion.agent.id" = "test")` {
		t.Errorf("BuildLogFilter() = %q, tail should not be in filter", filter)
	}
}

func TestNormalizeLogQueryResult_EmptyEntriesEncodesJSONArray(t *testing.T) {
	tests := []struct {
		name string
		in   *LogQueryResult
	}{
		{name: "nil result", in: nil},
		{name: "nil entries slice", in: &LogQueryResult{}},
		{name: "empty entries slice", in: &LogQueryResult{Entries: []CloudLogEntry{}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeLogQueryResult(tt.in)
			if got.Entries == nil {
				t.Fatal("normalized Entries slice is nil, want non-nil empty slice")
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			const want = `{"entries":[],"hasMore":false}`
			if string(raw) != want {
				t.Errorf("JSON = %s, want %s", raw, want)
			}
		})
	}
}

func TestConvertProtoLogEntry_TextPayload(t *testing.T) {
	ts := time.Date(2026, 3, 7, 10, 15, 32, 0, time.UTC)
	entry := &logpb.LogEntry{
		Timestamp: timestamppb.New(ts),
		Severity:  ltype.LogSeverity_INFO,
		Payload:   &logpb.LogEntry_TextPayload{TextPayload: "Agent started"},
		Labels: map[string]string{
			"agent_id":  "abc123",
			"broker_id": "broker-west-1",
		},
		InsertId: "insert-proto-1",
	}

	result := ConvertProtoLogEntry(entry)

	if result.Timestamp != ts {
		t.Errorf("Timestamp = %v, want %v", result.Timestamp, ts)
	}
	if result.Message != "Agent started" {
		t.Errorf("Message = %q, want %q", result.Message, "Agent started")
	}
	if result.Labels["broker_id"] != "broker-west-1" {
		t.Errorf("Labels[broker_id] = %q, want %q", result.Labels["broker_id"], "broker-west-1")
	}
	if result.InsertID != "insert-proto-1" {
		t.Errorf("InsertID = %q, want %q", result.InsertID, "insert-proto-1")
	}
}

func TestConvertProtoLogEntry_JSONPayload(t *testing.T) {
	fields := map[string]*structpb.Value{
		"message":   structpb.NewStringValue("Failed to route"),
		"subsystem": structpb.NewStringValue("hub.dispatch"),
	}
	entry := &logpb.LogEntry{
		Timestamp: timestamppb.New(time.Now()),
		Severity:  ltype.LogSeverity_ERROR,
		Payload: &logpb.LogEntry_JsonPayload{
			JsonPayload: &structpb.Struct{Fields: fields},
		},
		InsertId: "insert-proto-2",
		SourceLocation: &logpb.LogEntrySourceLocation{
			File:     "pkg/hub/dispatch.go",
			Line:     342,
			Function: "dispatch",
		},
	}

	result := ConvertProtoLogEntry(entry)

	if result.Message != "Failed to route" {
		t.Errorf("Message = %q, want %q", result.Message, "Failed to route")
	}
	if result.JSONPayload["subsystem"] != "hub.dispatch" {
		t.Errorf("JSONPayload[subsystem] = %v, want %q", result.JSONPayload["subsystem"], "hub.dispatch")
	}
	if result.SourceLocation == nil {
		t.Fatal("SourceLocation is nil")
	}
	if result.SourceLocation.File != "pkg/hub/dispatch.go" {
		t.Errorf("File = %q, want %q", result.SourceLocation.File, "pkg/hub/dispatch.go")
	}
	if result.SourceLocation.Line != "342" {
		t.Errorf("Line = %q, want %q", result.SourceLocation.Line, "342")
	}
}

func TestConvertProtoLogEntry_Resource(t *testing.T) {
	entry := &logpb.LogEntry{
		Timestamp: timestamppb.New(time.Now()),
		Severity:  ltype.LogSeverity_INFO,
		Payload:   &logpb.LogEntry_TextPayload{TextPayload: "test"},
		InsertId:  "insert-proto-3",
		Resource: &mrpb.MonitoredResource{
			Type: "gce_instance",
			Labels: map[string]string{
				"instance_id": "12345",
			},
		},
	}

	result := ConvertProtoLogEntry(entry)

	if result.Resource == nil {
		t.Fatal("Resource is nil")
	}
	if result.Resource["type"] != "gce_instance" {
		t.Errorf("Resource.type = %v, want %q", result.Resource["type"], "gce_instance")
	}
}

// ---------------------------------------------------------------------------
// DEF-128b: ParticipantID filter
// ---------------------------------------------------------------------------

func TestBuildLogFilter_ParticipantID(t *testing.T) {
	tests := []struct {
		name      string
		opts      LogQueryOptions
		projectID string
		want      string
		wantIn    string // substring that must be present
		wantOut   string // substring that must be absent
	}{
		{
			name: "participant filter added for message logs",
			opts: LogQueryOptions{
				AgentID:       "agent-123",
				ParticipantID: "user-456",
				ProjectID:     "project-abc",
				LogID:         "scion-messages",
			},
			projectID: "my-project",
			wantIn:    `(labels.recipient_id = "user-456" OR labels.sender_id = "user-456")`,
		},
		{
			name: "participant filter absent when ParticipantID is empty",
			opts: LogQueryOptions{
				AgentID:   "agent-123",
				ProjectID: "project-abc",
				LogID:     "scion-messages",
			},
			projectID: "my-project",
			wantOut:   "user-456",
		},
		{
			name: "participant filter applies regardless of LogID",
			opts: LogQueryOptions{
				AgentID:       "agent-123",
				ParticipantID: "user-456",
				LogID:         "scion-agents",
			},
			projectID: "my-project",
			// Access-control constraint is unconditional on log-routing.
			wantIn: `(labels.recipient_id = "user-456" OR labels.sender_id = "user-456")`,
		},
		{
			name: "participant filter applies with no LogID",
			opts: LogQueryOptions{
				AgentID:       "agent-123",
				ParticipantID: "user-456",
			},
			projectID: "",
			wantIn:    `(labels.recipient_id = "user-456" OR labels.sender_id = "user-456")`,
		},
		{
			name: "participant and agent filters coexist",
			opts: LogQueryOptions{
				AgentID:       "agent-123",
				ParticipantID: "user-456",
				LogID:         "scion-messages",
			},
			projectID: "my-project",
			wantIn:    `(labels.recipient_id = "agent-123" OR labels.sender_id = "agent-123") AND NOT labels.log_kind = "event" AND (labels.sender:* OR labels.recipient:*)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := BuildLogFilter(tt.opts, tt.projectID)
			if tt.want != "" && result != tt.want {
				t.Errorf("BuildLogFilter() = %q, want %q", result, tt.want)
			}
			if tt.wantIn != "" && !strings.Contains(result, tt.wantIn) {
				t.Errorf("BuildLogFilter() = %q, want substring %q", result, tt.wantIn)
			}
			if tt.wantOut != "" && strings.Contains(result, tt.wantOut) {
				t.Errorf("BuildLogFilter() = %q, must NOT contain %q", result, tt.wantOut)
			}
		})
	}
}

// TestBuildLogFilter_DEF128b_MutationTest verifies that removing the
// participant constraint causes the test to fail. This is the mutation
// test required by the DEF-128b spec.
func TestBuildLogFilter_DEF128b_MutationTest(t *testing.T) {
	opts := LogQueryOptions{
		AgentID:       "agent-123",
		ParticipantID: "user-456",
		LogID:         "scion-messages",
	}
	result := BuildLogFilter(opts, "my-project")

	// The participant filter MUST be present.
	if !strings.Contains(result, `labels.recipient_id = "user-456"`) {
		t.Fatalf("DEF-128b mutation: participant recipient_id filter missing from %q", result)
	}
	if !strings.Contains(result, `labels.sender_id = "user-456"`) {
		t.Fatalf("DEF-128b mutation: participant sender_id filter missing from %q", result)
	}
}
