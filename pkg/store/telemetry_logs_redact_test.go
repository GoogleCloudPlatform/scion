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

package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// TestRedactTelemetryForResponse_LogsHeaders checks that the log
// destination's headers (telemetry.cloud.logs.headers) are hidden like the
// cloud destination's, and that the response never aliases the input.
func TestRedactTelemetryForResponse_LogsHeaders(t *testing.T) {
	insecure := true
	src := &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{
		Headers: map[string]string{"Authorization": "Bearer collector"},
		Logs: &api.TelemetryLogs{
			Endpoint: "https://logs.example.com/otlp",
			Protocol: "http",
			Headers:  map[string]string{"Authorization": "Basic loki"},
			Insecure: &insecure,
		},
	}}

	hidden := redactTelemetryForResponse(src, false)
	if hidden.Cloud.Headers != nil || hidden.Cloud.Logs.Headers != nil {
		t.Fatalf("headers must be absent when canAttach is false, got %+v and %+v", hidden.Cloud.Headers, hidden.Cloud.Logs.Headers)
	}
	if hidden.Cloud.Logs.Endpoint != "https://logs.example.com/otlp" || hidden.Cloud.Logs.Protocol != "http" {
		t.Errorf("the other log destination fields must be kept, got %+v", hidden.Cloud.Logs)
	}
	if src.Cloud.Logs.Headers["Authorization"] != "Basic loki" {
		t.Error("redacting must not clear the input's log headers")
	}

	shown := redactTelemetryForResponse(src, true)
	if shown.Cloud.Logs.Headers["Authorization"] != "Basic loki" {
		t.Fatalf("log headers must be present when canAttach is true, got %+v", shown.Cloud.Logs.Headers)
	}
	shown.Cloud.Logs.Headers["Authorization"] = "changed"
	*shown.Cloud.Logs.Insecure = false
	if src.Cloud.Logs.Headers["Authorization"] != "Basic loki" || !*src.Cloud.Logs.Insecure {
		t.Error("the response must not alias the input's log destination")
	}
}

// TestAgentPendingConfig_RedactsLogsHeaders checks that a pending config
// edit hides the log destination's headers like the cloud destination's.
func TestAgentPendingConfig_RedactsLogsHeaders(t *testing.T) {
	p := &AgentPendingConfig{Config: map[string]json.RawMessage{
		"telemetry": json.RawMessage(`{"Cloud":{"LOGS":{"endpoint":"https://logs.example.com/otlp","Headers":{"Authorization":"Basic loki"}}}}`),
	}}

	hidden, err := json.Marshal(p.ResponseView(false))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(hidden), "Basic loki") {
		t.Fatalf("log headers leaked without attach access: %s", hidden)
	}
	if !strings.Contains(string(hidden), "logs.example.com") {
		t.Errorf("the other log destination fields must be kept: %s", hidden)
	}

	shown, err := json.Marshal(p.ResponseView(true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(shown), "Basic loki") {
		t.Errorf("log headers must be present with attach access: %s", shown)
	}

	malformed := &AgentPendingConfig{Config: map[string]json.RawMessage{
		"telemetry": json.RawMessage(`{"cloud":{"logs":"Basic loki"}}`),
	}}
	out, err := json.Marshal(malformed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "Basic loki") {
		t.Errorf("a malformed log destination must be dropped: %s", out)
	}
}
