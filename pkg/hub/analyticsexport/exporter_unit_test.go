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
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/usageevent"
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
	if u1 >= u2 {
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

// TestUsageExportRecordV1_MatchesEntUsageEventColumns guards against schema
// drift between the Ent usage_events table and UsageExportRecordV1.
func TestUsageExportRecordV1_MatchesEntUsageEventColumns(t *testing.T) {
	notExportedCols := map[string]bool{
		"id": true,
		// Hub-computed prospective cost and USD budget charge columns are not exported; BigQuery prices independently via usage_priced and is authoritative.
		"cost_usd_nanos":       true,
		"cost_source":          true,
		"cost_unpriced_reason": true,
		"pricing_revision":     true,
		"budget_charge_nanos":  true,
		"cost_counts_unpriced": true,
		// Hub-internal operational weighted quota attribution columns are intentionally excluded from Track 2 exports.
		"quota_weight_revision": true,
		"quota_group_ids":       true,
	}
	var wantCols []string
	for _, col := range usageevent.Columns {
		if notExportedCols[col] {
			continue
		}
		wantCols = append(wantCols, col)
	}
	sort.Strings(wantCols)

	rt := reflect.TypeOf(telemetrycontract.UsageExportRecordV1{})
	var gotCols []string
	for i := 0; i < rt.NumField(); i++ {
		tag := rt.Field(i).Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" || name == "schema_version" {
			continue
		}
		gotCols = append(gotCols, name)
	}
	sort.Strings(gotCols)

	if !reflect.DeepEqual(gotCols, wantCols) {
		t.Fatalf("UsageExportRecordV1 JSON fields drifted from ent usageevent.Columns:\ngot:  %v\nwant: %v", gotCols, wantCols)
	}
}

// TestUsageExportRecordFromStore_AllFieldsPopulatedNonNull uses reflection to
// populate every field of store.UsageEvent with a non-zero value and asserts
// that UsageExportRecordFromStore maps every field into a non-null JSON key.
func TestUsageExportRecordFromStore_AllFieldsPopulatedNonNull(t *testing.T) {
	var ev store.UsageEvent
	rv := reflect.ValueOf(&ev).Elem()
	rt := rv.Type()
	sampleTime := time.Date(2026, 6, 1, 12, 34, 56, 789000000, time.UTC)

	for i := 0; i < rv.NumField(); i++ {
		f := rv.Field(i)
		ft := rt.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString("val-" + ft.Name)
		case reflect.Int64:
			f.SetInt(int64(i + 1))
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Slice:
			if f.Type() == reflect.TypeOf([]string{}) {
				f.Set(reflect.ValueOf([]string{"item-" + ft.Name}))
			} else {
				t.Fatalf("unhandled slice field %s (%s)", ft.Name, f.Type())
			}
		case reflect.Struct:
			if f.Type() == reflect.TypeOf(time.Time{}) {
				f.Set(reflect.ValueOf(sampleTime))
			} else {
				t.Fatalf("unhandled struct field %s (%s)", ft.Name, f.Type())
			}
		case reflect.Pointer:
			elem := reflect.New(f.Type().Elem())
			switch elem.Elem().Kind() {
			case reflect.String:
				elem.Elem().SetString("ptr-" + ft.Name)
			case reflect.Int64:
				elem.Elem().SetInt(int64(i + 100))
			case reflect.Bool:
				elem.Elem().SetBool(true)
			default:
				t.Fatalf("unhandled pointer field %s (%s)", ft.Name, f.Type())
			}
			f.Set(elem)
		default:
			t.Fatalf("unhandled field %s (%s)", ft.Name, f.Type())
		}
	}

	line, err := UsageExportRecordFromStore(&ev).MarshalNDJSONLine()
	if err != nil {
		t.Fatalf("MarshalNDJSONLine: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, hasID := m["id"]; hasID {
		t.Fatal("exported record must not include internal id")
	}
	for k, v := range m {
		if v == nil {
			t.Errorf("exported key %q is null despite non-zero store.UsageEvent field", k)
		}
		if s, ok := v.(string); ok && s == "" {
			t.Errorf("exported key %q is empty string despite non-zero store.UsageEvent field", k)
		}
		if arr, ok := v.([]any); ok && len(arr) == 0 {
			t.Errorf("exported key %q is empty array despite non-zero store.UsageEvent field", k)
		}
	}
}
