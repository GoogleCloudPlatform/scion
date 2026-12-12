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

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
)

// TestMigrateTables_AllClassifiedAsEntityOrJoinTable guards design §6.1 item 2:
// every table in migrate.Tables must be either an Ent entity table in
// ent.EntityTables or an M2M join table (all columns are FK columns), and
// every table is either copied by the Plan or in excludedTables with a
// non-empty reason.
func TestMigrateTables_AllClassifiedAsEntityOrJoinTable(t *testing.T) {
	entByTable := make(map[string]ent.EntityTable, len(ent.EntityTables))
	for _, et := range ent.EntityTables {
		entByTable[et.Table] = et
	}

	migrateByTable := make(map[string]bool, len(migrate.Tables))
	for _, mt := range migrate.Tables {
		migrateByTable[mt.Name] = true
		if reason, excluded := excludedTables[mt.Name]; excluded {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("excludedTables[%q] must have a non-empty reason", mt.Name)
			}
			continue
		}
		if _, isEntity := entByTable[mt.Name]; isEntity {
			continue
		}
		// Not an Ent entity table: must be an M2M join table whose columns are
		// all foreign-key columns.
		fkCols := make(map[string]bool, len(mt.Columns))
		for _, fk := range mt.ForeignKeys {
			for _, col := range fk.Columns {
				fkCols[col.Name] = true
			}
		}
		if len(mt.Columns) == 0 || len(fkCols) != len(mt.Columns) {
			t.Errorf("migrate.Tables entry %q is neither in ent.EntityTables nor a pure-FK M2M join table (cols=%d, fkCols=%d)",
				mt.Name, len(mt.Columns), len(fkCols))
		}
	}

	for _, et := range ent.EntityTables {
		if !migrateByTable[et.Table] {
			t.Errorf("ent.EntityTables entry %q (%s) is missing from migrate.Tables", et.Client, et.Table)
		}
	}

	for tbl, reason := range excludedTables {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("excludedTables[%q] has empty reason", tbl)
		}
	}
}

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

func TestTopoSort_NonEntArtifactFKOrder(t *testing.T) {
	names := []string{
		"artifact",
		"artifact_blob",
		"artifact_delivery_redemption",
		"artifact_event",
		"artifact_file",
		"artifact_grant",
		"artifact_message_ref",
		"artifact_migrations",
		"artifact_review_draft",
		"artifact_review_request",
		"artifact_review_session",
		"artifact_version",
	}
	deps := map[string]map[string]struct{}{
		"artifact_version":        {"artifact": {}},
		"artifact_grant":          {"artifact": {}},
		"artifact_message_ref":    {"artifact": {}},
		"artifact_review_session": {"artifact": {}},
		"artifact_review_draft":   {"artifact": {}},
		"artifact_review_request": {"artifact": {}},
		"artifact_file":           {"artifact_version": {}},
	}

	ordered, err := topoSort(names, deps)
	if err != nil {
		t.Fatalf("topoSort(artifact DAG) failed: %v", err)
	}
	pos := make(map[string]int, len(ordered))
	for i, n := range ordered {
		pos[n] = i
	}
	if pos["artifact"] >= pos["artifact_version"] {
		t.Errorf("artifact (pos %d) must precede artifact_version (pos %d)", pos["artifact"], pos["artifact_version"])
	}
	if pos["artifact_version"] >= pos["artifact_file"] {
		t.Errorf("artifact_version (pos %d) must precede artifact_file (pos %d)", pos["artifact_version"], pos["artifact_file"])
	}
	for child, parents := range deps {
		for parent := range parents {
			if pos[parent] >= pos[child] {
				t.Errorf("parent %q (pos %d) must precede child %q (pos %d)", parent, pos[parent], child, pos[child])
			}
		}
	}
}

func TestValidateLedgerSteps(t *testing.T) {
	base := map[string]bool{
		"0001_initial":       true,
		"0013_review":        true,
		"0014_review_ladder": true,
	}

	t.Run("exact match", func(t *testing.T) {
		if err := validateLedgerSteps("artifact_migrations", base, base); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("source has 0012_sponsor_backfill absent from fresh target", func(t *testing.T) {
		src := map[string]bool{
			"0001_initial":          true,
			"0012_sponsor_backfill": true,
			"0013_review":           true,
			"0014_review_ladder":    true,
		}
		if err := validateLedgerSteps("artifact_migrations", src, base); err != nil {
			t.Fatalf("expected 0012_sponsor_backfill to be allowed, got: %v", err)
		}
	})

	t.Run("source deferred 0014_review_ladder", func(t *testing.T) {
		src := map[string]bool{
			"0001_initial": true,
			"0013_review":  true,
		}
		if err := validateLedgerSteps("artifact_migrations", src, base); err != nil {
			t.Fatalf("expected deferred 0014_review_ladder to be allowed, got: %v", err)
		}
	})

	t.Run("source has unknown newer step", func(t *testing.T) {
		src := map[string]bool{
			"0001_initial":       true,
			"0013_review":        true,
			"0014_review_ladder": true,
			"0099_future_step":   true,
		}
		err := validateLedgerSteps("artifact_migrations", src, base)
		if err == nil || !strings.Contains(err.Error(), "newer scion") || !strings.Contains(err.Error(), "0099_future_step") {
			t.Fatalf("expected newer-scion error naming 0099_future_step, got: %v", err)
		}
	})

	t.Run("source missing required schema step", func(t *testing.T) {
		src := map[string]bool{
			"0001_initial":       true,
			"0014_review_ladder": true,
		}
		err := validateLedgerSteps("artifact_migrations", src, base)
		if err == nil || !strings.Contains(err.Error(), "start the Hub once") || !strings.Contains(err.Error(), "0013_review") {
			t.Fatalf("expected schema-too-old error naming 0013_review, got: %v", err)
		}
	})

	t.Run("webchat historical sqlite aliases accepted", func(t *testing.T) {
		wcSrc := map[string]bool{
			"add_user_prefs_thread_columns":            true,
			"add_user_prefs_thread_groups_migrated_at": true,
		}
		wcDst := map[string]bool{
			"user_prefs_thread_columns":            true,
			"user_prefs_thread_groups_migrated_at": true,
		}
		if err := validateLedgerSteps("webchat_migrations", wcSrc, wcDst); err != nil {
			t.Fatalf("expected aliased webchat steps to pass, got: %v", err)
		}
	})

	t.Run("webchat retired steps accepted in source only", func(t *testing.T) {
		wcTarget := map[string]bool{
			"wave1_seed":                           true,
			"user_prefs_thread_columns":            true,
			"user_prefs_thread_groups_migrated_at": true,
		}
		// Pre-retirement source ledger with both retired steps and historical aliases.
		wcPreRetirement := map[string]bool{
			"wave1_seed":                               true,
			"add_user_prefs_thread_columns":            true,
			"add_user_prefs_thread_groups_migrated_at": true,
			"thread_id_backfill":                       true,
			"thread_id_index":                          true,
		}
		if err := validateLedgerSteps("webchat_migrations", wcPreRetirement, wcTarget); err != nil {
			t.Fatalf("expected pre-retirement webchat ledger to pass, got: %v", err)
		}

		// Every retired step individually must be accepted in source when absent from target.
		for _, retired := range []string{"thread_id_backfill", "thread_id_index"} {
			src := map[string]bool{
				"wave1_seed":                           true,
				"user_prefs_thread_columns":            true,
				"user_prefs_thread_groups_migrated_at": true,
				retired:                                true,
			}
			if err := validateLedgerSteps("webchat_migrations", src, wcTarget); err != nil {
				t.Fatalf("expected retired step %q to be accepted, got: %v", retired, err)
			}
		}

		// An unknown step alongside retired steps must still be refused as newer-binary,
		// naming only the unknown step.
		wcWithUnknown := map[string]bool{
			"wave1_seed":                           true,
			"user_prefs_thread_columns":            true,
			"user_prefs_thread_groups_migrated_at": true,
			"thread_id_backfill":                   true,
			"thread_id_index":                      true,
			"future_step_99":                       true,
		}
		err := validateLedgerSteps("webchat_migrations", wcWithUnknown, wcTarget)
		if err == nil || !strings.Contains(err.Error(), "newer scion") || !strings.Contains(err.Error(), "future_step_99") {
			t.Fatalf("expected newer-scion error naming future_step_99, got: %v", err)
		}
		if strings.Contains(err.Error(), "thread_id_backfill") || strings.Contains(err.Error(), "thread_id_index") {
			t.Fatalf("error should not report retired steps as unknown: %v", err)
		}

		// Retired webchat steps must not be accepted in a different ledger table.
		artWithWebchatRetired := map[string]bool{
			"0001_initial":       true,
			"0013_review":        true,
			"0014_review_ladder": true,
			"thread_id_backfill": true,
		}
		if err := validateLedgerSteps("artifact_migrations", artWithWebchatRetired, base); err == nil || !strings.Contains(err.Error(), "thread_id_backfill") {
			t.Fatalf("expected retired webchat step to be refused in artifact_migrations, got: %v", err)
		}

		// Retired allow-list must not weaken missing-from-source (T \ S): if a step
		// is present in target, omitting it from source must still be refused.
		targetWithRetiredName := map[string]bool{
			"wave1_seed":         true,
			"thread_id_backfill": true,
		}
		if err := validateLedgerSteps("webchat_migrations", map[string]bool{"wave1_seed": true}, targetWithRetiredName); err == nil || !strings.Contains(err.Error(), "thread_id_backfill") {
			t.Fatalf("expected missing-from-source error when target requires step, got: %v", err)
		}
	})

	t.Run("webchat missing or unknown step refused", func(t *testing.T) {
		wcTarget := map[string]bool{"step_a": true, "step_b": true}
		if err := validateLedgerSteps("webchat_migrations", map[string]bool{"step_a": true}, wcTarget); err == nil || !strings.Contains(err.Error(), "step_b") {
			t.Fatalf("expected webchat missing-step refusal, got: %v", err)
		}
		if err := validateLedgerSteps("webchat_migrations", map[string]bool{"step_a": true, "step_b": true, "step_future": true}, wcTarget); err == nil || !strings.Contains(err.Error(), "step_future") {
			t.Fatalf("expected webchat unknown-step refusal, got: %v", err)
		}
	})
}

func TestResolveRawCopyColumns(t *testing.T) {
	targetCols := []ColumnMeta{
		{Name: "id", DataType: "text", IsNullable: false, Ordinal: 1},
		{Name: "title", DataType: "text", IsNullable: true, Ordinal: 2},
		{Name: "count", DataType: "integer", IsNullable: false, HasDefault: true, Ordinal: 3},
	}

	t.Run("exact match", func(t *testing.T) {
		src := map[string]sqliteColInfo{
			"id":    {name: "id", pk: 1},
			"title": {name: "title"},
			"count": {name: "count"},
		}
		cols, err := resolveRawCopyColumns("artifact", targetCols, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cols) != 3 {
			t.Fatalf("len(cols) = %d, want 3", len(cols))
		}
	})

	t.Run("missing target column refused", func(t *testing.T) {
		src := map[string]sqliteColInfo{
			"id":    {name: "id", pk: 1},
			"count": {name: "count"},
		}
		_, err := resolveRawCopyColumns("artifact", targetCols, src)
		if err == nil || !strings.Contains(err.Error(), "missing required column title") {
			t.Fatalf("expected missing-column error, got: %v", err)
		}
	})

	t.Run("missing nullable or defaulted column allowed when in rawColumnDefaults", func(t *testing.T) {
		rawColumnDefaults["artifact.title"] = "test nullable default"
		rawColumnDefaults["artifact.count"] = "test has default"
		t.Cleanup(func() {
			delete(rawColumnDefaults, "artifact.title")
			delete(rawColumnDefaults, "artifact.count")
		})
		src := map[string]sqliteColInfo{
			"id": {name: "id", pk: 1},
		}
		cols, err := resolveRawCopyColumns("artifact", targetCols, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cols) != 1 || cols[0].Name != "id" {
			t.Fatalf("got cols %+v, want [id]", cols)
		}
	})

	t.Run("missing non-nullable non-defaulted column refused even if in rawColumnDefaults", func(t *testing.T) {
		rawColumnDefaults["artifact.id"] = "test invalid default"
		t.Cleanup(func() {
			delete(rawColumnDefaults, "artifact.id")
		})
		src := map[string]sqliteColInfo{
			"title": {name: "title"},
			"count": {name: "count"},
		}
		if _, err := resolveRawCopyColumns("artifact", targetCols, src); err == nil {
			t.Fatal("expected error for non-nullable column without default")
		}
	})

	t.Run("unexpected source column refused", func(t *testing.T) {
		src := map[string]sqliteColInfo{
			"id":      {name: "id", pk: 1},
			"title":   {name: "title"},
			"count":   {name: "count"},
			"extra_x": {name: "extra_x"},
		}
		_, err := resolveRawCopyColumns("artifact", targetCols, src)
		if err == nil || !strings.Contains(err.Error(), "unexpected column extra_x") {
			t.Fatalf("expected unexpected-column error, got: %v", err)
		}
	})

	t.Run("extra source column allowed when in ignoredSourceColumns", func(t *testing.T) {
		ignoredSourceColumns["artifact.extra_x"] = "legacy test column"
		t.Cleanup(func() {
			delete(ignoredSourceColumns, "artifact.extra_x")
		})
		src := map[string]sqliteColInfo{
			"id":      {name: "id", pk: 1},
			"title":   {name: "title"},
			"count":   {name: "count"},
			"extra_x": {name: "extra_x"},
		}
		cols, err := resolveRawCopyColumns("artifact", targetCols, src)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cols) != 3 {
			t.Fatalf("len(cols) = %d, want 3", len(cols))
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
		if got, err := convertRawValue("t", "n", "integer", false, 0, int64(7)); err != nil || got != int64(7) {
			t.Errorf("integer: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "n", "smallint", false, 0, []byte("12")); err != nil || got != int64(12) {
			t.Errorf("smallint bytes: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "s", "character varying", false, 0, "abc"); err != nil || got != "abc" {
			t.Errorf("varchar: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "j", "json", false, 0, []byte(`[1,2]`)); err != nil || got != `[1,2]` {
			t.Errorf("json bytes: got (%v, %v)", got, err)
		}
		if got, err := convertRawValue("t", "x", "text", true, 0, nil); err != nil || got != nil {
			t.Errorf("nil passthrough: got (%v, %v)", got, err)
		}
		if _, err := convertRawValue("t", "s", "text", false, 2, []byte{0xff, 0xfe}); err == nil {
			t.Error("invalid UTF-8 bytes for text: expected error")
		}
		if _, err := convertRawValue("t", "b", "bytea", false, 2, "not-bytes"); err == nil {
			t.Error("string for bytea: expected error")
		}
		if _, err := convertRawValue("t", "x", "numeric", false, 5, "1.23"); err == nil || !strings.Contains(err.Error(), "unsupported target column type") {
			t.Errorf("unsupported type: got %v", err)
		}
		// Ensure conversion errors never leak raw values.
		for _, tc := range []struct {
			typ string
			val any
		}{
			{"boolean", "secret-bool-val"},
			{"bigint", "secret-int-val"},
			{"jsonb", "secret-json-val"},
			{"uuid", "secret-uuid-val"},
		} {
			_, err := convertRawValue("tbl", "col", tc.typ, false, 9, tc.val)
			if err == nil {
				t.Errorf("type %s: expected error for invalid input", tc.typ)
				continue
			}
			if strings.Contains(err.Error(), tc.val.(string)) {
				t.Errorf("type %s: error leaked raw value: %v", tc.typ, err)
			}
			if !strings.Contains(err.Error(), "tbl.col row 9") {
				t.Errorf("type %s: error missing table.col row ordinal: %v", tc.typ, err)
			}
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
		{"postgres://scion@db.example.com:5432/scion?password=querySecret&sslmode=require", "querySecret"},
		{"postgres://scion:urlPass@db.example.com:5432/scion?sslmode=require&password=queryPass2", "urlPass"},
		{"postgres://scion:urlPass@db.example.com:5432/scion?sslmode=require&password=queryPass2", "queryPass2"},
		{"notpostgres://scion:mySuperSecret@bad host:5432/scion", "mySuperSecret"},
		{"notpostgres://scion:p@ss@word@bad host:5432/scion?password=qSecret", "p@ss@word"},
		{"notpostgres://scion:p@ss@word@bad host:5432/scion?password=qSecret", "qSecret"},
		{"scion:hunter2@db.example.com:5432/scion", "hunter2"},
		{"scion:p@ss@word@db.example.com:5432/scion", "p@ss@word"},
		{"scion:ab/cd@db/x", "ab/cd"},
		{"postgress://u:ab/cd@h", "ab/cd"},
		{"scion:pa ss@db/scion", "pa ss"},
		{"scion:pa ss@db/scion?sslmode=require", "pa ss"},
		{"host=db.example.com user=scion password=kvSecretPassword dbname=scion", "kvSecretPassword"},
		{"host=db.example.com password='quoted secret' dbname=scion", "quoted secret"},
		{"hostaddr=1.2.3.4 sslpassword=SSLKW password=PW", "SSLKW"},
		{"hostaddr=1.2.3.4 sslpassword=SSLKW password=PW", "PW"},
	}
	for _, tc := range cases {
		out := RedactDSN(tc.in)
		if strings.Contains(out, tc.secret) {
			t.Errorf("RedactDSN(%q) leaked secret %q -> %q", tc.in, tc.secret, out)
		}
	}
}

func TestReport_FormatTable(t *testing.T) {
	r := &Report{
		Tables: []TableReport{
			{Table: "users", Strategy: StrategyEntCopy, Source: 2, Target: 2, Status: StatusOK},
			{Table: "agents", Strategy: StrategyEntCopy, Status: StatusExcluded, Note: "test reason"},
		},
		Sequences: []SequenceReport{
			{Table: "hub_encryption_policy", Column: "id", Sequence: "hub_encryption_policy_id_seq", Value: 1, IsCalled: true},
		},
		Committed: false,
	}
	var buf bytes.Buffer
	r.FormatTable(&buf)
	out := buf.String()
	for _, want := range []string{"users", "agents", "excluded (test reason)", "sequence hub_encryption_policy.id → 1", "Summary: 1 tables copied, 1 excluded, 2 rows, 1 sequences reset — rolled back"} {
		if !strings.Contains(out, want) {
			t.Errorf("FormatTable output missing %q:\n%s", want, out)
		}
	}
}
