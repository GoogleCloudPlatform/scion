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

// Package bqschemacheck verifies that the checked-in BigQuery raw-table JSON
// schemas under deploy/terraform/modules/scion-analytics/schemas/ stay in
// lockstep with the Go wire contract structs that produce the corresponding
// Tier A GCS objects.
//
// Every JSON field emitted by the Go source structs must have a type- and
// mode-compatible column in the checked-in BigQuery schema, and the BigQuery
// schema must contain no stale or misspelled columns absent from the Go wire
// types. This runs as a pure Go test in both ci.yml and terraform-ci.yml
// without requiring Terraform or GCP credentials.
package bqschemacheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

type bqSchemaField struct {
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Mode        string          `json:"mode"`
	Description string          `json:"description,omitempty"`
	Fields      []bqSchemaField `json:"fields,omitempty"`
}

type schemaContractCase struct {
	schemaFile string
	// goTypes is the list of Go structs whose JSON fields combine to form one
	// row in the raw table (nil when the Go contract type is not on main yet).
	goTypes []reflect.Type
}

// rawSchemaContracts is the table-driven registry of every checked-in BigQuery
// raw table schema under deploy/terraform/modules/scion-analytics/schemas/.
var rawSchemaContracts = []schemaContractCase{
	{
		schemaFile: "raw_usage_records.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.UsageRecord{}),
			reflect.TypeOf(l1.StampedUsageRecordFields{}),
		},
	},
	{
		schemaFile: "raw_run_inventories.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.RunInventory{}),
		},
	},
	{
		schemaFile: "raw_lifecycle_events.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.LifecycleEvent{}),
		},
	},
	{
		schemaFile: "raw_usage_events.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.UsageExportRecordV1{}),
		},
	},
	{
		schemaFile: "raw_message_events.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.MessageExportRecordV1{}),
		},
	},
	{
		schemaFile: "raw_delivery_events.json",
		goTypes: []reflect.Type{
			reflect.TypeOf(telemetrycontract.DeliveryExportRecordV1{}),
		},
	},
}

func schemasDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	p := filepath.Join(filepath.Dir(thisFile), "..", "..", "modules", "scion-analytics", "schemas")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("resolve schemas dir: %v", err)
	}
	return abs
}

func loadSchema(t *testing.T, path string) []bqSchemaField {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read schema %s: %v", path, err)
	}
	var fields []bqSchemaField
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("parse schema %s: %v", path, err)
	}
	if len(fields) == 0 {
		t.Fatalf("schema %s has no fields", path)
	}
	return fields
}

type expectedField struct {
	name      string
	goType    reflect.Type
	omitempty bool
}

func collectStructFields(t *testing.T, rt reflect.Type, out map[string]expectedField) {
	t.Helper()
	if rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		t.Fatalf("expected struct type, got %s", rt)
	}
	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		// Embedded struct without an explicit json name promotes its fields.
		if sf.Anonymous && (tag == "" || strings.HasPrefix(tag, ",")) {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				collectStructFields(t, ft, out)
				continue
			}
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		if name == "" {
			name = sf.Name
		}
		omitempty := false
		for _, opt := range parts[1:] {
			if opt == "omitempty" {
				omitempty = true
			}
		}
		if _, dup := out[name]; dup {
			t.Fatalf("duplicate JSON field %q across Go structs for schema", name)
		}
		out[name] = expectedField{
			name:      name,
			goType:    sf.Type,
			omitempty: omitempty,
		}
	}
}

var validBQTypes = map[string]bool{
	"STRING": true, "BYTES": true,
	"INTEGER": true, "INT64": true,
	"FLOAT": true, "FLOAT64": true,
	"BOOLEAN": true, "BOOL": true,
	"TIMESTAMP": true, "DATE": true, "TIME": true, "DATETIME": true,
	"NUMERIC": true, "BIGNUMERIC": true, "JSON": true,
	"RECORD": true, "STRUCT": true,
}

var validBQModes = map[string]bool{
	"NULLABLE": true, "REQUIRED": true, "REPEATED": true,
}

// allowedRawTimestampColumns is the explicit allowlist of raw table columns
// permitted to use BigQuery TIMESTAMP instead of STRING (keyed by
// "<schemaFile>:<columnPath>").
//
// Intentionally empty (contract Amendment A1): producers emit RFC3339 strings
// with up to nanosecond precision, whereas BigQuery JSON loads accept at most
// microseconds and max_bad_records=0 would wedge the transfer on a single row.
// Raw tables therefore store all RFC3339 timestamp fields as STRING and let
// curated SQL parse them safely.
var allowedRawTimestampColumns = map[string]bool{}

func validateSchemaStructure(t *testing.T, schemaFile, prefix string, fields []bqSchemaField) {
	t.Helper()
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		path := f.Name
		if prefix != "" {
			path = prefix + "." + f.Name
		}
		if f.Name == "" {
			t.Errorf("schema field under %q has empty name", prefix)
			continue
		}
		lower := strings.ToLower(f.Name)
		if seen[lower] {
			t.Errorf("duplicate column %q (case-insensitive)", path)
		}
		seen[lower] = true

		if !validBQTypes[f.Type] {
			t.Errorf("column %q has unsupported BigQuery type %q", path, f.Type)
		}
		if f.Type == "TIMESTAMP" && !allowedRawTimestampColumns[schemaFile+":"+path] {
			t.Errorf("column %q in %s uses TIMESTAMP, which is disallowed in raw schemas (use STRING and parse in curated SQL, or explicitly allowlist)", path, schemaFile)
		}
		if !validBQModes[f.Mode] {
			t.Errorf("column %q has unsupported BigQuery mode %q", path, f.Mode)
		}
		if f.Mode == "REQUIRED" {
			t.Errorf("column %q in %s uses REQUIRED mode; raw ingestion tables must use NULLABLE (or REPEATED for arrays) to avoid load-time rejection", path, schemaFile)
		}
		if f.Type == "RECORD" || f.Type == "STRUCT" {
			if len(f.Fields) == 0 {
				t.Errorf("RECORD column %q must declare nested fields", path)
			} else {
				validateSchemaStructure(t, schemaFile, path, f.Fields)
			}
		} else if len(f.Fields) > 0 {
			t.Errorf("non-RECORD column %q must not declare nested fields", path)
		}
	}
}

func compareFields(t *testing.T, schemaFile, prefix string, want map[string]expectedField, got []bqSchemaField) {
	t.Helper()
	gotMap := make(map[string]bqSchemaField, len(got))
	for _, f := range got {
		gotMap[f.Name] = f
	}

	// 1. Every Go field must exist in the BQ schema with compatible type & mode.
	wantNames := make([]string, 0, len(want))
	for name := range want {
		wantNames = append(wantNames, name)
	}
	sort.Strings(wantNames)

	for _, name := range wantNames {
		ef := want[name]
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		col, ok := gotMap[name]
		if !ok {
			t.Errorf("Go field %q (%s) missing from BigQuery schema", path, ef.goType)
			continue
		}
		checkFieldCompatibility(t, schemaFile, path, ef, col)
	}

	// 2. Every BQ schema column must correspond to a Go field (no stale columns).
	for _, col := range got {
		if _, ok := want[col.Name]; !ok {
			path := col.Name
			if prefix != "" {
				path = prefix + "." + col.Name
			}
			t.Errorf("BigQuery schema column %q (%s %s) has no matching Go field (stale column)", path, col.Type, col.Mode)
		}
	}
}

func checkFieldCompatibility(t *testing.T, schemaFile, path string, ef expectedField, col bqSchemaField) {
	t.Helper()
	gt := ef.goType

	// Slices -> REPEATED.
	if gt.Kind() == reflect.Slice {
		if col.Mode != "REPEATED" {
			t.Errorf("field %q is Go slice %s, want BQ mode REPEATED, got %s", path, gt, col.Mode)
			return
		}
		elem := gt.Elem()
		if elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		checkScalarOrRecordType(t, schemaFile, path, elem, col)
		return
	}

	// Pointer or omitempty must be NULLABLE (never REQUIRED).
	isPtr := gt.Kind() == reflect.Pointer
	if isPtr {
		gt = gt.Elem()
	}
	if col.Mode == "REPEATED" {
		t.Errorf("field %q is non-slice Go type %s, got BQ mode REPEATED", path, ef.goType)
		return
	}
	if (isPtr || ef.omitempty) && col.Mode != "NULLABLE" {
		t.Errorf("field %q is nullable/omitempty in Go (%s), want BQ mode NULLABLE, got %s", path, ef.goType, col.Mode)
	}

	checkScalarOrRecordType(t, schemaFile, path, gt, col)
}

func checkScalarOrRecordType(t *testing.T, schemaFile, path string, gt reflect.Type, col bqSchemaField) {
	t.Helper()
	switch gt.Kind() {
	case reflect.String:
		if col.Type == "TIMESTAMP" && allowedRawTimestampColumns[schemaFile+":"+path] {
			return
		}
		if col.Type != "STRING" {
			t.Errorf("field %q is Go string, want BQ STRING (or allowlisted TIMESTAMP), got %s", path, col.Type)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if col.Type != "INTEGER" && col.Type != "INT64" {
			t.Errorf("field %q is Go integer (%s), want BQ INTEGER/INT64, got %s", path, gt, col.Type)
		}
	case reflect.Float32, reflect.Float64:
		if col.Type != "FLOAT" && col.Type != "FLOAT64" {
			t.Errorf("field %q is Go float (%s), want BQ FLOAT/FLOAT64, got %s", path, gt, col.Type)
		}
	case reflect.Bool:
		if col.Type != "BOOLEAN" && col.Type != "BOOL" {
			t.Errorf("field %q is Go bool, want BQ BOOLEAN/BOOL, got %s", path, col.Type)
		}
	case reflect.Struct:
		if col.Type != "RECORD" && col.Type != "STRUCT" {
			t.Errorf("field %q is Go struct %s, want BQ RECORD/STRUCT, got %s", path, gt, col.Type)
			return
		}
		nestedWant := make(map[string]expectedField)
		collectStructFields(t, gt, nestedWant)
		compareFields(t, schemaFile, path, nestedWant, col.Fields)
	default:
		t.Errorf("field %q has unsupported Go kind %s (%s)", path, gt.Kind(), gt)
	}
}

func TestRawSchemasMatchGoContracts(t *testing.T) {
	dir := schemasDir(t)

	// Guard against orphan schema JSON files not covered by rawSchemaContracts.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read schemas dir %s: %v", dir, err)
	}
	registered := make(map[string]bool, len(rawSchemaContracts))
	for _, tc := range rawSchemaContracts {
		registered[tc.schemaFile] = true
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || !strings.HasPrefix(e.Name(), "raw_") {
			continue
		}
		if !registered[e.Name()] {
			t.Errorf("raw schema file %s is not registered in rawSchemaContracts", e.Name())
		}
	}

	for _, tc := range rawSchemaContracts {
		t.Run(tc.schemaFile, func(t *testing.T) {
			fields := loadSchema(t, filepath.Join(dir, tc.schemaFile))
			validateSchemaStructure(t, tc.schemaFile, "", fields)

			if len(tc.goTypes) == 0 {
				t.Logf("%s: Go contract type not yet on main; structural validation passed (%d columns)", tc.schemaFile, len(fields))
				return
			}

			want := make(map[string]expectedField)
			for _, rt := range tc.goTypes {
				collectStructFields(t, rt, want)
			}
			compareFields(t, tc.schemaFile, "", want, fields)
		})
	}
}
