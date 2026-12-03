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

package telemetrycontract

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func strPtr(s string) *string { return &s }
func i64Ptr(v int64) *int64   { return &v }
func boolPtr(v bool) *bool    { return &v }

func TestUsageExportRecordV1_Golden(t *testing.T) {
	tests := []struct {
		name       string
		rec        UsageExportRecordV1
		goldenFile string
	}{
		{
			name: "full",
			rec: UsageExportRecordV1{
				SchemaVersion:        UsageExportSchemaVersionV1,
				HubID:                "hub-prod-us",
				EventID:              "evt-001",
				RunID:                "run-001",
				ProjectID:            "proj-001",
				AgentID:              "agent-001",
				BillingUserID:        strPtr("user-001"),
				BrokerID:             "broker-001",
				Harness:              "claude",
				Model:                "claude-sonnet-4-6",
				ModelSource:          ModelSourceEvent,
				UsageSource:          "native",
				SourceKind:           "otel_log",
				SourceIdentity:       SourceIdentityRequestID,
				NativeRequestID:      strPtr("rid1:abcdef0123456789"),
				SessionIDHash:        strPtr("sha256:0123456789abcdef"),
				Status:               StatusSuccess,
				Calls:                1,
				Input:                i64Ptr(1200),
				Output:               i64Ptr(350),
				CacheRead:            i64Ptr(800),
				CacheWrite:           i64Ptr(100),
				CacheWrite1h:         i64Ptr(50),
				Reasoning:            i64Ptr(40),
				TokenStatus:          TokenStatusReported,
				MalformedFields:      []string{"cache_write_1h"},
				ReportedCostMicros:   i64Ptr(12345),
				ReportedCostCurrency: strPtr("USD"),
				ReportedCostSource:   strPtr("provider"),
				EventTS:              "2026-06-01T12:00:00.123456789Z",
				ReceivedAt:           "2026-06-01T12:00:01.5Z",
				ProducerEpoch:        "epoch-1",
				ProducerSeq:          42,
				Anomalous:            true,
				ChargedGroupIDs:      []string{"grp-a", "grp-b"},
				RelocatedFromHubID:   strPtr("hub-old"),
				InputDerivation:      strPtr("derived"),
				IdentityAmbiguous:    boolPtr(true),
				SourceOccurrence:     i64Ptr(2),
				SourceEventID:        strPtr("src-001"),
				SourceSchemaVersion:  strPtr("2"),
			},
			goldenFile: "usage_export_record_v1_full.golden.json",
		},
		{
			name: "nullable_and_empty_arrays",
			rec: UsageExportRecordV1{
				HubID:           "hub-prod-us",
				EventID:         "evt-002",
				RunID:           "run-002",
				ProjectID:       "proj-002",
				AgentID:         "agent-002",
				Harness:         "codex",
				Model:           "unknown",
				ModelSource:     ModelSourceUnknown,
				UsageSource:     "hooks",
				Status:          StatusError,
				Calls:           1,
				TokenStatus:     TokenStatusNotReported,
				EventTS:         "2026-06-01T12:01:00Z",
				ReceivedAt:      "2026-06-01T12:01:02Z",
				ProducerEpoch:   "epoch-2",
				ProducerSeq:     1,
				Anomalous:       false,
				MalformedFields: nil, // must normalize to []
				ChargedGroupIDs: nil, // must normalize to []
			},
			goldenFile: "usage_export_record_v1_nullable.golden.json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, err := tt.rec.MarshalNDJSONLine()
			if err != nil {
				t.Fatalf("MarshalNDJSONLine: %v", err)
			}
			if bytes.Contains(line, []byte("\n")) {
				t.Fatalf("NDJSON line must not contain embedded newlines: %s", line)
			}

			goldenPath := filepath.Join("testdata", tt.goldenFile)
			wantRaw, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden %s: %v", goldenPath, err)
			}
			want := bytes.TrimSpace(wantRaw)
			if !bytes.Equal(line, want) {
				t.Fatalf("golden mismatch for %s:\ngot:  %s\nwant: %s", tt.name, line, want)
			}

			// Verify every expected field key is present and internal `id` is absent.
			var obj map[string]any
			if err := json.Unmarshal(line, &obj); err != nil {
				t.Fatalf("unmarshal line: %v", err)
			}
			if _, hasID := obj["id"]; hasID {
				t.Fatalf("exported row must not include internal id column")
			}
			if len(obj) != 41 {
				t.Fatalf("expected 41 JSON fields (40 columns + schema_version), got %d", len(obj))
			}
		})
	}
}

func TestUsageExportRecordV1_InvalidSchemaVersion(t *testing.T) {
	rec := UsageExportRecordV1{SchemaVersion: 2}
	if _, err := rec.MarshalNDJSONLine(); err == nil {
		t.Fatal("expected error for unsupported schema_version")
	}
}
