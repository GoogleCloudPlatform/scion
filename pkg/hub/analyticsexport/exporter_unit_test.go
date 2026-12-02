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

package analyticsexport

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestNewULID_ValidAndSortable(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Second)

	u1, err := NewULID(t1)
	if err != nil {
		t.Fatalf("NewULID(t1): %v", err)
	}
	u2, err := NewULID(t2)
	if err != nil {
		t.Fatalf("NewULID(t2): %v", err)
	}
	if !IsValidULID(u1) || !IsValidULID(u2) {
		t.Fatalf("invalid ULIDs: u1=%q u2=%q", u1, u2)
	}
	if !(u1 < u2) {
		t.Fatalf("expected u1 < u2 for later timestamp: u1=%q u2=%q", u1, u2)
	}
	if IsValidULID("too-short") || IsValidULID("80000000000000000000000000") || IsValidULID("01ARZ3NDEKTSV4RRFFQ69G5FAI") {
		t.Fatal("IsValidULID accepted invalid input")
	}
}

func TestObjectPath_UsesWriteDateUTC(t *testing.T) {
	// Write timestamp in UTC-7 that is next day in UTC.
	loc := time.FixedZone("UTC-7", -7*3600)
	writtenAt := time.Date(2026, 6, 1, 20, 30, 0, 0, loc) // 2026-06-02T03:30:00Z
	got := ObjectPath("hub-west", StreamUsageEvents, writtenAt, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	want := "hub-west/analytics/v1/usage_events/dt=2026-06-02/01ARZ3NDEKTSV4RRFFQ69G5FAV.jsonl.gz"
	if got != want {
		t.Fatalf("ObjectPath = %q, want %q", got, want)
	}
}

func TestGzipDeterministic_IdenticalBytesAndHeader(t *testing.T) {
	raw, err := EncodeNDJSON([][]byte{[]byte(`{"a":1}`), []byte(`{"b":2}`)})
	if err != nil {
		t.Fatalf("EncodeNDJSON: %v", err)
	}
	gz1, err := GzipDeterministic(raw)
	if err != nil {
		t.Fatalf("GzipDeterministic #1: %v", err)
	}
	gz2, err := GzipDeterministic(raw)
	if err != nil {
		t.Fatalf("GzipDeterministic #2: %v", err)
	}
	if !bytes.Equal(gz1, gz2) {
		t.Fatal("GzipDeterministic produced non-identical output for identical input")
	}

	r, err := gzip.NewReader(bytes.NewReader(gz1))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = r.Close() }()
	if !r.ModTime.IsZero() || r.Name != "" || r.OS != 255 {
		t.Fatalf("unexpected gzip header: modtime=%v name=%q os=%d", r.ModTime, r.Name, r.OS)
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatalf("decoded mismatch: got %q, want %q", decoded, raw)
	}
}

func TestEncodeNDJSON_RejectsEmbeddedNewline(t *testing.T) {
	if _, err := EncodeNDJSON([][]byte{[]byte("{\"a\":1}\n{\"b\":2}")}); err == nil {
		t.Fatal("expected error for embedded newline")
	}
	if _, err := EncodeNDJSON(nil); err == nil {
		t.Fatal("expected error for empty batch")
	}
}

func TestUsageExportRecordFromStore_MapsAllFieldsAndNormalizes(t *testing.T) {
	billing := "user-1"
	in := int64(500)
	cost := int64(999)
	curr := "USD"
	ev := &store.UsageEvent{
		ID:                   "internal-uuid-must-not-appear",
		HubID:                "hub-1",
		EventID:              "evt-1",
		RunID:                "run-1",
		ProjectID:            "proj-1",
		AgentID:              "agent-1",
		BillingUserID:        &billing,
		BrokerID:             "broker-1",
		Harness:              "claude",
		Model:                "claude-sonnet-4-6",
		ModelSource:          telemetrycontract.ModelSourceEvent,
		UsageSource:          store.UsageSourceNative,
		SourceKind:           "otel_log",
		SourceIdentity:       telemetrycontract.SourceIdentityRequestID,
		Status:               telemetrycontract.StatusSuccess,
		Calls:                1,
		Input:                &in,
		TokenStatus:          telemetrycontract.TokenStatusPartial,
		ReportedCostMicros:   &cost,
		ReportedCostCurrency: &curr,
		EventTS:              time.Date(2026, 6, 1, 10, 0, 0, 123000000, time.FixedZone("UTC+2", 2*3600)),
		ReceivedAt:           time.Date(2026, 6, 1, 10, 0, 1, 0, time.FixedZone("UTC+2", 2*3600)),
		ProducerEpoch:        "ep-1",
		ProducerSeq:          7,
		Anomalous:            false,
	}

	rec := UsageExportRecordFromStore(ev)
	if rec.SchemaVersion != telemetrycontract.UsageExportSchemaVersionV1 {
		t.Fatalf("SchemaVersion = %d, want 1", rec.SchemaVersion)
	}
	if rec.EventTS != "2026-06-01T08:00:00.123Z" {
		t.Fatalf("EventTS = %q, want UTC RFC3339Nano", rec.EventTS)
	}
	if rec.ReceivedAt != "2026-06-01T08:00:01Z" {
		t.Fatalf("ReceivedAt = %q, want UTC RFC3339Nano", rec.ReceivedAt)
	}
	if rec.MalformedFields == nil || len(rec.MalformedFields) != 0 {
		t.Fatalf("MalformedFields = %#v, want non-nil empty slice", rec.MalformedFields)
	}
	if rec.ChargedGroupIDs == nil || len(rec.ChargedGroupIDs) != 0 {
		t.Fatalf("ChargedGroupIDs = %#v, want non-nil empty slice", rec.ChargedGroupIDs)
	}

	line, err := rec.MarshalNDJSONLine()
	if err != nil {
		t.Fatalf("MarshalNDJSONLine: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, exists := raw["id"]; exists {
		t.Fatal("internal id must not be serialized")
	}
	if raw["output"] != nil {
		t.Fatalf("nil token field output must serialize as null, got %#v", raw["output"])
	}
}
