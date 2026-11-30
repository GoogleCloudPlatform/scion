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

package servermigrate

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
)

func TestTopoSort_MigrateTablesAcyclicAndParentsFirst(t *testing.T) {
	names := make([]string, 0, len(migrate.Tables))
	deps := make(map[string]map[string]struct{}, len(migrate.Tables))
	for _, mt := range migrate.Tables {
		names = append(names, mt.Name)
		for _, fk := range mt.ForeignKeys {
			if fk.RefTable == nil {
				continue
			}
			if deps[mt.Name] == nil {
				deps[mt.Name] = make(map[string]struct{})
			}
			deps[mt.Name][fk.RefTable.Name] = struct{}{}
		}
	}

	ordered, err := topoSort(names, deps)
	if err != nil {
		t.Fatalf("topoSort(migrate.Tables) failed: %v", err)
	}
	if len(ordered) != len(names) {
		t.Fatalf("ordered len = %d, want %d", len(ordered), len(names))
	}

	pos := make(map[string]int, len(ordered))
	for i, n := range ordered {
		pos[n] = i
	}
	for child, parents := range deps {
		for parent := range parents {
			if pos[parent] >= pos[child] {
				t.Errorf("parent %q (pos %d) did not precede child %q (pos %d)", parent, pos[parent], child, pos[child])
			}
		}
	}
}

func TestTopoSort_CycleDetection(t *testing.T) {
	t.Run("self-reference", func(t *testing.T) {
		_, err := topoSort([]string{"a"}, map[string]map[string]struct{}{
			"a": {"a": {}},
		})
		if err == nil || !strings.Contains(err.Error(), "a") {
			t.Fatalf("expected self-reference error naming 'a', got %v", err)
		}
	})

	t.Run("two-node cycle", func(t *testing.T) {
		_, err := topoSort([]string{"a", "b", "c"}, map[string]map[string]struct{}{
			"a": {"b": {}},
			"b": {"a": {}},
		})
		if err == nil || !strings.Contains(err.Error(), "a") || !strings.Contains(err.Error(), "b") {
			t.Fatalf("expected cycle error naming 'a' and 'b', got %v", err)
		}
	})
}

func TestConvertRawValue(t *testing.T) {
	wantTime := time.Date(2026, 5, 1, 14, 30, 15, 123456000, time.UTC)

	t.Run("timestamps", func(t *testing.T) {
		cases := []struct {
			name string
			in   any
			want time.Time
		}{
			{"rfc3339nano_non_utc", "2026-05-01T16:30:15.123456789+02:00", wantTime},
			{"artifacts_layout", "2026-05-01T14:30:15.123456789Z", wantTime},
			{"modernc_default", "2026-05-01 16:30:15.123456789+02:00", wantTime},
			{"sqlite_current_timestamp", "2026-05-01 14:30:15", time.Date(2026, 5, 1, 14, 30, 15, 0, time.UTC)},
			{"go_time", time.Date(2026, 5, 1, 16, 30, 15, 123456789, time.FixedZone("CEST", 7200)), wantTime},
		}
		for _, tc := range cases {
			got, err := convertRawValue("webchat_thread", "last_activity_at", "timestamp with time zone", true, 3, tc.in)
			if err != nil {
				t.Errorf("%s: unexpected err: %v", tc.name, err)
				continue
			}
			gotTime, ok := got.(time.Time)
			if !ok || !gotTime.Equal(tc.want) || gotTime.Location() != time.UTC {
				t.Errorf("%s: got %v (%v), want %v (UTC)", tc.name, got, gotTime.Location(), tc.want)
			}
		}

		// Empty string -> nil when nullable, error when not nullable.
		if got, err := convertRawValue("webchat_thread", "last_read_at", "timestamp with time zone", true, 0, ""); err != nil || got != nil {
			t.Errorf("nullable empty string: got (%v, %v), want (nil, nil)", got, err)
		}
		if _, err := convertRawValue("artifact", "created_at", "timestamp with time zone", false, 2, ""); err == nil {
			t.Error("non-nullable empty string: expected error")
		}

		// Integer unix seconds must be rejected.
		if _, err := convertRawValue("artifact", "created_at", "timestamp with time zone", false, 4, int64(1700000000)); err == nil {
			t.Error("int64 unix timestamp: expected error")
		}

		// Error must never leak the raw value.
		_, err := convertRawValue("artifact", "created_at", "timestamp with time zone", false, 7, "secret-timestamp-token")
		if err == nil {
			t.Fatal("expected parse error")
		}
		if strings.Contains(err.Error(), "secret-timestamp-token") {
			t.Errorf("error leaked raw value: %v", err)
		}
		if !strings.Contains(err.Error(), "artifact.created_at row 7") {
			t.Errorf("error missing table.col row ordinal: %v", err)
		}
	})

	t.Run("booleans", func(t *testing.T) {
		for _, tc := range []struct {
			in   any
			want bool
		}{
			{int64(0), false},
			{int64(1), true},
			{"0", false},
			{"1", true},
			{"false", false},
			{"true", true},
			{true, true},
		} {
			got, err := convertRawValue("t", "b", "boolean", false, 0, tc.in)
			if err != nil || got != tc.want {
				t.Errorf("bool(%v): got (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
			}
		}
		if _, err := convertRawValue("t", "b", "boolean", false, 1, int64(2)); err == nil {
			t.Error("bool(2): expected error")
		}
	})

	t.Run("uuid_json_int_text_bytes", func(t *testing.T) {
		id := uuid.New()
		got, err := convertRawValue("group_child_groups", "group_id", "uuid", false, 0, id.String())
		if err != nil || got != id.String() {
			t.Errorf("uuid text: got (%v, %v)", got, err)
		}
		got, err = convertRawValue("group_child_groups", "group_id", "uuid", false, 0, id[:])
		if err != nil || got != id.String() {
			t.Errorf("uuid bytes: got (%v, %v)", got, err)
		}
		if _, err := convertRawValue("t", "j", "jsonb", false, 0, `{"ok":true}`); err != nil {
			t.Errorf("valid jsonb: %v", err)
		}
		if _, err := convertRawValue("t", "j", "jsonb", false, 0, `{bad`); err == nil {
			t.Error("invalid jsonb: expected error")
		}
		if got, err := convertRawValue("t", "n", "bigint", false, 0, "42"); err != nil || got != int64(42) {
			t.Errorf("bigint text: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "s", "text", false, 0, []byte("hello")); err != nil || got != "hello" {
			t.Errorf("text bytes: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "b", "bytea", false, 0, []byte{1, 2, 3}); err != nil || !bytes.Equal(got.([]byte), []byte{1, 2, 3}) {
			t.Errorf("bytea: got (%v, %v)", got, err)
		}
	})
}

func TestRedactError_StripsPgErrorDetailAndWhere(t *testing.T) {
	pgErr := &pgconn.PgError{
		Severity:       "ERROR",
		Code:           "23505",
		Message:        "duplicate key value violates unique constraint",
		Detail:         "Key (key_hash)=(super-secret-hash-abc) already exists.",
		Where:          "SQL statement with secret-where-xyz",
		TableName:      "api_keys",
		ColumnName:     "key_hash",
		ConstraintName: "api_keys_key_hash_key",
	}
	wrapped := fmt.Errorf("copying api_keys: %w", pgErr)
	redacted := RedactError(wrapped)

	msg := redacted.Error()
	if strings.Contains(msg, "super-secret-hash-abc") || strings.Contains(msg, "secret-where-xyz") {
		t.Fatalf("redacted error leaked Detail or Where: %q", msg)
	}
	if !strings.Contains(msg, "23505") || !strings.Contains(msg, "table=api_keys") || !strings.Contains(msg, "constraint=api_keys_key_hash_key") {
		t.Errorf("redacted error lost diagnostic metadata: %q", msg)
	}

	var unwrapped *pgconn.PgError
	if !errors.As(redacted, &unwrapped) {
		t.Fatal("expected errors.As(*pgconn.PgError) to succeed on redacted error")
	}
	if unwrapped.Detail != "" || unwrapped.Where != "" {
		t.Errorf("unwrapped PgError still contains Detail=%q Where=%q", unwrapped.Detail, unwrapped.Where)
	}
	if unwrapped.Code != "23505" {
		t.Errorf("unwrapped PgError Code = %q, want 23505", unwrapped.Code)
	}
}

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		in     string
		secret string
	}{
		{"postgres://scion:mySuperSecret@db.example.com:5432/scion?sslmode=require", "mySuperSecret"},
		{"notpostgres://scion:mySuperSecret@bad host:5432/scion", "mySuperSecret"},
		{"scion:hunter2@db.example.com:5432/scion", "hunter2"},
		{"host=db.example.com user=scion password=kvSecretPassword dbname=scion", "kvSecretPassword"},
		{"host=db.example.com password='quoted secret' dbname=scion", "quoted secret"},
	}
	for _, tc := range cases {
		out := RedactDSN(tc.in)
		if strings.Contains(out, tc.secret) {
			t.Errorf("RedactDSN(%q) leaked secret -> %q", tc.in, out)
		}
	}
}

func TestReport_FormatTable(t *testing.T) {
	r := &Report{
		Tables: []TableReport{
			{Table: "users", Strategy: StrategyEntCopy, Source: 2, Target: 2, Status: StatusOK},
			{Table: "agents", Strategy: StrategyEntCopy, Status: StatusNotYetMigrated},
		},
		Sequences: []SequenceReport{
			{Table: "hub_encryption_policy", Column: "id", Sequence: "hub_encryption_policy_id_seq", Value: 1, IsCalled: true},
		},
		Committed: false,
	}
	var buf bytes.Buffer
	r.FormatTable(&buf)
	out := buf.String()
	for _, want := range []string{"users", "agents", "not yet migrated", "hub_encryption_policy.id -> 1", "rolled back"} {
		if !strings.Contains(out, want) {
			t.Errorf("FormatTable output missing %q:\n%s", want, out)
		}
	}
}
