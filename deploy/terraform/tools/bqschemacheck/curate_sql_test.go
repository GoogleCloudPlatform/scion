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

package bqschemacheck

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var curatedSchemaFiles = map[string]bool{
	"curated_usage_records.json":     true,
	"run_release_active.json":        true,
	"run_release_quarantine.json":    true,
	"curated_usage_events.json":      true,
	"curated_lifecycle_events.json":  true,
	"curation_watermarks.json":       true,
	"curation_event_quarantine.json": true,
	"curated_message_events.json":    true,
	"curated_delivery_events.json":   true,
	"curated_delivery_messages.json": true,
}

// referenceSchemaFiles are non-raw, non-curation-script native data tables
// (operator-editable reference/override tables owned by P8.2c and P8.3b).
var referenceSchemaFiles = map[string]bool{
	"usage_source_precedence.json": true,
	"model_price_overrides.json":   true,
}

func sqlTemplatePath(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	p := filepath.Join(filepath.Dir(thisFile), "..", "..", "modules", "scion-analytics", "sql", "curate.sql.tftpl")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("resolve sql template path: %v", err)
	}
	return abs
}

func renderCurateSQL(t *testing.T, projectID, datasetID, hubID, overlapHours, chunkLookbackDays string) string {
	t.Helper()
	raw, err := os.ReadFile(sqlTemplatePath(t))
	if err != nil {
		t.Fatalf("read curate.sql.tftpl: %v", err)
	}
	replacer := strings.NewReplacer(
		"${project_id}", projectID,
		"${dataset_id}", datasetID,
		"${hub_id}", hubID,
		"${overlap_hours}", overlapHours,
		"${chunk_lookback_days}", chunkLookbackDays,
	)
	return replacer.Replace(string(raw))
}

func validateCuratedSchemaStructure(t *testing.T, schemaFile, prefix string, fields []bqSchemaField) {
	t.Helper()
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		path := f.Name
		if prefix != "" {
			path = prefix + "." + f.Name
		}
		if f.Name == "" {
			t.Errorf("%s: schema field under %q has empty name", schemaFile, prefix)
			continue
		}
		lower := strings.ToLower(f.Name)
		if seen[lower] {
			t.Errorf("%s: duplicate column %q (case-insensitive)", schemaFile, path)
		}
		seen[lower] = true

		if !validBQTypes[f.Type] {
			t.Errorf("%s: column %q has unsupported BigQuery type %q", schemaFile, path, f.Type)
		}
		if !validBQModes[f.Mode] {
			t.Errorf("%s: column %q has unsupported BigQuery mode %q", schemaFile, path, f.Mode)
		}
		if f.Type == "RECORD" || f.Type == "STRUCT" {
			if len(f.Fields) == 0 {
				t.Errorf("%s: RECORD column %q must declare nested fields", schemaFile, path)
			} else {
				validateCuratedSchemaStructure(t, schemaFile, path, f.Fields)
			}
		} else if len(f.Fields) > 0 {
			t.Errorf("%s: non-RECORD column %q must not declare nested fields", schemaFile, path)
		}
	}
}

func assertRawToCuratedPromotion(t *testing.T, rawFile, curatedFile string, promotedTS map[string]bool) {
	t.Helper()
	dir := schemasDir(t)
	rawFields := loadSchema(t, filepath.Join(dir, rawFile))
	curFields := loadSchema(t, filepath.Join(dir, curatedFile))

	if len(rawFields) != len(curFields) {
		t.Fatalf("%s has %d columns, %s has %d columns", rawFile, len(rawFields), curatedFile, len(curFields))
	}
	curByName := make(map[string]bqSchemaField, len(curFields))
	for _, f := range curFields {
		curByName[f.Name] = f
	}
	for _, rf := range rawFields {
		cf, ok := curByName[rf.Name]
		if !ok {
			t.Errorf("%s: missing column %q present in %s", curatedFile, rf.Name, rawFile)
			continue
		}
		wantType := rf.Type
		if promotedTS[rf.Name] {
			if rf.Type != "STRING" {
				t.Errorf("%s: expected raw timestamp column %q to be STRING, got %s", rawFile, rf.Name, rf.Type)
			}
			wantType = "TIMESTAMP"
		}
		if cf.Type != wantType {
			t.Errorf("%s: column %q has type %s, want %s", curatedFile, rf.Name, cf.Type, wantType)
		}
		if cf.Mode != rf.Mode {
			t.Errorf("%s: column %q has mode %s, want %s", curatedFile, rf.Name, cf.Mode, rf.Mode)
		}
	}
}

func TestCuratedSchemasStructureAndAlignment(t *testing.T) {
	dir := schemasDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read schemas dir %s: %v", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), "raw_") {
			continue
		}
		if !curatedSchemaFiles[e.Name()] && !referenceSchemaFiles[e.Name()] {
			t.Errorf("non-raw schema file %s is not registered in curatedSchemaFiles or referenceSchemaFiles", e.Name())
		}
	}

	for name := range curatedSchemaFiles {
		t.Run(name, func(t *testing.T) {
			fields := loadSchema(t, filepath.Join(dir, name))
			validateCuratedSchemaStructure(t, name, "", fields)
		})
	}

	t.Run("raw_to_curated_usage_records", func(t *testing.T) {
		assertRawToCuratedPromotion(t, "raw_usage_records.json", "curated_usage_records.json", map[string]bool{
			"event_ts":   true,
			"capture_ts": true,
		})
	})

	t.Run("raw_to_curated_usage_events", func(t *testing.T) {
		assertRawToCuratedPromotion(t, "raw_usage_events.json", "curated_usage_events.json", map[string]bool{
			"event_ts":    true,
			"received_at": true,
		})
	})

	t.Run("raw_to_curated_lifecycle_events", func(t *testing.T) {
		assertRawToCuratedPromotion(t, "raw_lifecycle_events.json", "curated_lifecycle_events.json", map[string]bool{
			"event_ts":       true,
			"observed_ts":    true,
			"run_changed_at": true,
			"adopted_at":     true,
		})
	})

	t.Run("raw_to_curated_message_events", func(t *testing.T) {
		assertRawToCuratedPromotion(t, "raw_message_events.json", "curated_message_events.json", map[string]bool{
			"event_ts": true,
		})
	})

	t.Run("raw_to_curated_delivery_events", func(t *testing.T) {
		assertRawToCuratedPromotion(t, "raw_delivery_events.json", "curated_delivery_events.json", map[string]bool{
			"event_ts": true,
		})
	})

	t.Run("curated_delivery_messages", func(t *testing.T) {
		fields := loadSchema(t, filepath.Join(dir, "curated_delivery_messages.json"))
		wantCols := map[string]string{
			"hub_id":              "STRING",
			"event_id":            "STRING",
			"delivery_id":         "STRING",
			"message_id":          "STRING",
			"message_created_at":  "TIMESTAMP",
			"event_ts":            "TIMESTAMP",
			"project_id":          "STRING",
			"agent_id":            "STRING",
			"run_id":              "STRING",
			"source":              "STRING",
			"stage":               "STRING",
			"outcome":             "STRING",
			"replayed":            "BOOLEAN",
			"verified":            "BOOLEAN",
			"verify":              "STRING",
			"attempts":            "INTEGER",
			"latency_ms":          "INTEGER",
			"batch_message_count": "INTEGER",
		}
		if len(fields) != len(wantCols) {
			t.Fatalf("curated_delivery_messages.json has %d columns, want %d", len(fields), len(wantCols))
		}
		for _, f := range fields {
			wt, ok := wantCols[f.Name]
			if !ok {
				t.Errorf("curated_delivery_messages.json: unexpected column %q", f.Name)
				continue
			}
			if f.Type != wt {
				t.Errorf("curated_delivery_messages.json: column %q has type %s, want %s", f.Name, f.Type, wt)
			}
		}
	})

	stateExpectations := map[string]map[string]string{
		"run_release_active.json": {
			"hub_id":         "STRING",
			"run_id":         "STRING",
			"parser_version": "STRING",
			"inventory_seq":  "INTEGER",
			"activated_at":   "TIMESTAMP",
		},
		"run_release_quarantine.json": {
			"hub_id":         "STRING",
			"run_id":         "STRING",
			"parser_version": "STRING",
			"inventory_seq":  "INTEGER",
			"reason":         "STRING",
			"detected_at":    "TIMESTAMP",
		},
		"curation_watermarks.json": {
			"hub_id":                   "STRING",
			"stream_name":              "STRING",
			"watermark_partition_time": "TIMESTAMP",
			"updated_at":               "TIMESTAMP",
		},
		"curation_event_quarantine.json": {
			"hub_id":       "STRING",
			"stream_name":  "STRING",
			"event_id":     "STRING",
			"reason":       "STRING",
			"raw_event_ts": "STRING",
			"detected_at":  "TIMESTAMP",
		},
	}
	for file, wantCols := range stateExpectations {
		t.Run("state_"+file, func(t *testing.T) {
			fields := loadSchema(t, filepath.Join(dir, file))
			if len(fields) != len(wantCols) {
				t.Fatalf("%s has %d columns, want %d", file, len(fields), len(wantCols))
			}
			for _, f := range fields {
				wt, ok := wantCols[f.Name]
				if !ok {
					t.Errorf("%s: unexpected column %q", file, f.Name)
					continue
				}
				if f.Type != wt {
					t.Errorf("%s: column %q has type %s, want %s", file, f.Name, f.Type, wt)
				}
			}
		})
	}
}

func loadAllSchemasByTable(t *testing.T) map[string]map[string]bqSchemaField {
	t.Helper()
	dir := schemasDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read schemas dir: %v", err)
	}
	out := make(map[string]map[string]bqSchemaField)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		table := strings.TrimSuffix(e.Name(), ".json")
		fields := loadSchema(t, filepath.Join(dir, e.Name()))
		cols := make(map[string]bqSchemaField, len(fields))
		for _, f := range fields {
			cols[f.Name] = f
		}
		out[table] = cols
	}
	return out
}

func TestCurateSQLTemplateRenderingAndSchemaAlignment(t *testing.T) {
	const (
		projectID         = "example-project"
		datasetID         = "scion_analytics_hub_prod_1_abc123"
		hubID             = "hub-prod-1"
		overlapHours      = "24"
		chunkLookbackDays = "30"
	)

	rendered := renderCurateSQL(t, projectID, datasetID, hubID, overlapHours, chunkLookbackDays)

	// 1. No unresolved Terraform templatefile placeholders.
	if unresolved := regexp.MustCompile(`\$\{[^}]+\}`).FindAllString(rendered, -1); len(unresolved) > 0 {
		t.Fatalf("rendered SQL contains unresolved template placeholders: %v", unresolved)
	}

	schemas := loadAllSchemasByTable(t)

	// 2. Every qualified table reference must exist in checked-in schemas.
	tableRefRe := regexp.MustCompile("`" + regexp.QuoteMeta(projectID+"."+datasetID+".") + `([a-z0-9_]+)` + "`")
	matches := tableRefRe.FindAllStringSubmatch(rendered, -1)
	if len(matches) == 0 {
		t.Fatal("rendered SQL contains no qualified table references")
	}
	referencedTables := make(map[string]bool)
	for _, m := range matches {
		tbl := m[1]
		referencedTables[tbl] = true
		if _, ok := schemas[tbl]; !ok {
			t.Errorf("SQL references table %q which has no checked-in schema under schemas/", tbl)
		}
	}

	// Confirm every raw and curated table is referenced by the script.
	for tbl := range schemas {
		if referenceSchemaFiles[tbl+".json"] {
			continue
		}
		if !referencedTables[tbl] {
			t.Errorf("checked-in schema table %q is never referenced in curate.sql.tftpl", tbl)
		}
	}

	// 3. Every MERGE target's INSERT (...) columns must exist in its schema and
	// cover 100% of the target table's columns, with matching VALUES count.
	mergeInsertRe := regexp.MustCompile(
		"(?s)MERGE `" + regexp.QuoteMeta(projectID+"."+datasetID+".") +
			`([a-z0-9_]+)` + "`" + ` AS T.*?WHEN NOT MATCHED BY TARGET THEN INSERT \(\s*([^)]+?)\s*\) VALUES \(\s*([^)]+?)\s*\)`,
	)
	mergeMatches := mergeInsertRe.FindAllStringSubmatch(rendered, -1)
	if len(mergeMatches) != len(curatedSchemaFiles) {
		t.Fatalf("found %d MERGE INSERT statements, want %d (one per curated/state table)", len(mergeMatches), len(curatedSchemaFiles))
	}

	mergedTargets := make(map[string]bool)
	for _, m := range mergeMatches {
		tbl := m[1]
		mergedTargets[tbl] = true
		cols := splitCSVIdentifiers(m[2])
		vals := splitCSVIdentifiers(m[3])

		if len(cols) != len(vals) {
			t.Errorf("MERGE into %s: INSERT has %d columns but VALUES has %d expressions", tbl, len(cols), len(vals))
		}

		schemaCols, ok := schemas[tbl]
		if !ok {
			t.Errorf("MERGE target %q has no schema", tbl)
			continue
		}
		seen := make(map[string]bool, len(cols))
		for _, c := range cols {
			if _, exists := schemaCols[c]; !exists {
				t.Errorf("MERGE into %s: INSERT column %q does not exist in %s.json", tbl, c, tbl)
			}
			if seen[c] {
				t.Errorf("MERGE into %s: duplicate INSERT column %q", tbl, c)
			}
			seen[c] = true
		}
		for schemaCol := range schemaCols {
			if !seen[schemaCol] {
				t.Errorf("MERGE into %s: schema column %q is omitted from INSERT column list", tbl, schemaCol)
			}
		}
	}

	for file := range curatedSchemaFiles {
		tbl := strings.TrimSuffix(file, ".json")
		if !mergedTargets[tbl] {
			t.Errorf("curated/state table %q has no MERGE target statement in curate.sql.tftpl", tbl)
		}
	}

	// 4. Verify UPDATE SET assignments in MERGE into curated_usage_records only
	// reference valid target schema columns.
	updateBlockRe := regexp.MustCompile(
		"(?s)MERGE `" + regexp.QuoteMeta(projectID+"."+datasetID+".curated_usage_records") +
			"` AS T.*?WHEN MATCHED THEN UPDATE SET(.*?)WHEN NOT MATCHED BY TARGET",
	)
	um := updateBlockRe.FindStringSubmatch(rendered)
	if len(um) != 2 {
		t.Fatal("could not locate WHEN MATCHED THEN UPDATE SET block for curated_usage_records")
	}
	assignRe := regexp.MustCompile(`([a-z0-9_]+)\s*=\s*S\.([a-z0-9_]+)`)
	assigns := assignRe.FindAllStringSubmatch(um[1], -1)
	if len(assigns) == 0 {
		t.Fatal("no UPDATE SET assignments found for curated_usage_records")
	}
	curUsageCols := schemas["curated_usage_records"]
	for _, a := range assigns {
		if a[1] != a[2] {
			t.Errorf("curated_usage_records UPDATE SET mismatch: %s = S.%s", a[1], a[2])
		}
		if _, ok := curUsageCols[a[1]]; !ok {
			t.Errorf("curated_usage_records UPDATE SET column %q not in curated_usage_records.json", a[1])
		}
	}
}

func splitCSVIdentifiers(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func TestCurateSQLForbiddenPatterns(t *testing.T) {
	rawBytes, err := os.ReadFile(sqlTemplatePath(t))
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	rawTemplate := string(rawBytes)
	rendered := renderCurateSQL(t, "example-project", "example_dataset", "hub-1", "24", "30")

	// Strip single-line SQL comments before scanning executable SQL.
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	forbidden := []struct {
		name    string
		pattern *regexp.Regexp
	}{
		{
			name:    "SELECT_star",
			pattern: regexp.MustCompile(`(?i)\bSELECT\s+\*`),
		},
		{
			name:    "DROP_TABLE",
			pattern: regexp.MustCompile(`(?i)\bDROP\s+TABLE\b`),
		},
		{
			name:    "TRUNCATE_TABLE",
			pattern: regexp.MustCompile(`(?i)\bTRUNCATE\s+TABLE\b`),
		},
		{
			name:    "subquery_in_WHEN_NOT_MATCHED_BY_SOURCE",
			pattern: regexp.MustCompile(`(?is)WHEN\s+NOT\s+MATCHED\s+BY\s+SOURCE[^;]*\(\s*SELECT\b`),
		},
	}

	for _, f := range forbidden {
		if loc := f.pattern.FindString(execSQL); loc != "" {
			t.Errorf("forbidden SQL pattern %s found: %q", f.name, loc)
		}
	}

	// Any DELETE FROM must execute inside BEGIN TRANSACTION ... COMMIT TRANSACTION
	// (no non-transactional standalone DELETE FROM).
	beginIdx := strings.Index(execSQL, "BEGIN TRANSACTION;")
	commitIdx := strings.LastIndex(execSQL, "COMMIT TRANSACTION;")
	if beginIdx < 0 || commitIdx < 0 || commitIdx <= beginIdx {
		t.Fatal("could not locate BEGIN TRANSACTION; ... COMMIT TRANSACTION; bounds")
	}
	deleteRe := regexp.MustCompile(`(?i)\bDELETE\s+FROM\b`)
	outsideTx := execSQL[:beginIdx] + "\n" + execSQL[commitIdx+len("COMMIT TRANSACTION;"):]
	if loc := deleteRe.FindString(outsideTx); loc != "" {
		t.Errorf("non-transactional DELETE FROM found outside BEGIN TRANSACTION ... COMMIT TRANSACTION: %q", loc)
	}

	// Ensure every TIMESTAMP(...) function call is either SAFE.TIMESTAMP(...) or
	// CURRENT_TIMESTAMP(...), never an unguarded TIMESTAMP(...).
	tsCallRe := regexp.MustCompile(`(?i)(SAFE\.|CURRENT_)?\bTIMESTAMP\s*\(`)
	for _, m := range tsCallRe.FindAllStringSubmatch(execSQL, -1) {
		if m[1] == "" {
			t.Errorf("unguarded TIMESTAMP(...) call found (use SAFE.TIMESTAMP per Amendment A1): %q", m[0])
		}
	}

	// Template must not hardcode example IDs.
	if strings.Contains(rawTemplate, "example-project") || strings.Contains(rawTemplate, "hub-prod-1") {
		t.Error("curate.sql.tftpl contains hardcoded example project or hub ID")
	}
}

func TestCurateSQLSafetyInvariants(t *testing.T) {
	rendered := renderCurateSQL(t, "example-project", "example_dataset", "hub-1", "24", "30")
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	invariants := []struct {
		name     string
		required []string
	}{
		{
			name: "transactional_rollback_and_reraise",
			required: []string{
				"BEGIN TRANSACTION;",
				"COMMIT TRANSACTION;",
				"EXCEPTION WHEN ERROR THEN",
				"ROLLBACK TRANSACTION;",
				"RAISE;",
			},
		},
		{
			name: "bounded_clustered_raw_reads",
			required: []string{
				"CREATE TEMP TABLE candidate_run_ids AS",
				"WHERE run_id IN (SELECT run_id FROM candidate_run_ids)",
				"CREATE TEMP TABLE eligible_run_ids AS",
				"WHERE run_id IN (SELECT run_id FROM eligible_run_ids)",
				"INTERVAL chunk_lookback_days DAY",
			},
		},
		{
			name: "completeness_check_and_zero_row_releases",
			required: []string{
				"WHEN ARRAY_LENGTH(inv.chunks) = 0 THEN TRUE",
				"COALESCE(ac.actual_row_count, 0) = ch.expected_row_count",
				"HAVING LOGICAL_AND(chunk_ok)",
			},
		},
		{
			name: "raw_usage_records_deduplication",
			required: []string{
				"PARTITION BY run_id, parser_version, release_seq, chunk_id, row_ordinal",
			},
		},
		{
			name: "dedupe_key_uniqueness_and_quarantine",
			required: []string{
				"GROUP BY run_id, parser_version, release_seq, dedupe_key",
				"HAVING COUNT(*) > 1",
				"missing_dedupe_key",
				"duplicate_dedupe_key",
				"WHERE has_missing_dedupe_key OR has_duplicate_dedupe_key OR has_invalid_timestamp",
				"WHERE NOT has_missing_dedupe_key",
				"AND NOT has_duplicate_dedupe_key",
				"MERGE `example-project.example_dataset.run_release_quarantine`",
			},
		},
		{
			name: "no_older_release_over_newer_active",
			required: []string{
				"LEFT JOIN `example-project.example_dataset.run_release_active` AS act",
				"parser_version_num(inv.parser_version) > parser_version_num(act.parser_version)",
				"inv.inventory_seq > act.inventory_seq",
				"S.inventory_seq > T.inventory_seq",
			},
		},
		{
			name: "bounded_event_merges",
			required: []string{
				"IF min_ue_event_ts IS NOT NULL THEN",
				"AND T.event_ts >= min_ue_event_ts",
				"IF min_le_event_ts IS NOT NULL THEN",
				"AND T.event_ts >= min_le_event_ts",
				"IF min_me_event_ts IS NOT NULL THEN",
				"AND T.event_ts >= min_me_event_ts",
				"IF min_de_event_ts IS NOT NULL THEN",
				"AND T.event_ts >= min_de_event_ts",
				"IF min_dm_event_ts IS NOT NULL THEN",
				"AND T.event_ts >= min_dm_event_ts",
			},
		},
		{
			name: "atomic_delete_of_dropped_facts_and_zero_row_releases",
			required: []string{
				"CREATE TEMP TABLE changed_run_ids AS",
				"IF EXISTS (SELECT 1 FROM changed_run_ids) THEN",
				"DELETE FROM `example-project.example_dataset.curated_usage_records` AS T",
				"AND T.run_id IN (SELECT run_id FROM changed_run_ids)",
				"AND NOT EXISTS (",
				"FROM staged_valid_usage_records AS S",
			},
		},
		{
			name: "amendment_a1_microsecond_truncation_and_safe_parse",
			required: []string{
				"SAFE.TIMESTAMP(",
				`r'(\.\d{6})\d+([Zz]|[+-]\d{2}:\d{2})$'`,
				"MERGE `example-project.example_dataset.curation_event_quarantine`",
			},
		},
		{
			name: "incremental_watermarks_with_overlap",
			required: []string{
				"TIMESTAMP_SUB(inv_watermark, INTERVAL overlap_hours HOUR)",
				"TIMESTAMP_SUB(rec_watermark, INTERVAL overlap_hours HOUR)",
				"TIMESTAMP_SUB(ue_watermark, INTERVAL overlap_hours HOUR)",
				"TIMESTAMP_SUB(le_watermark, INTERVAL overlap_hours HOUR)",
				"TIMESTAMP_SUB(me_watermark, INTERVAL overlap_hours HOUR)",
				"TIMESTAMP_SUB(de_watermark, INTERVAL overlap_hours HOUR)",
				"GREATEST(T.watermark_partition_time, S.watermark_partition_time)",
			},
		},
		{
			name: "delivery_messages_unnest_dedupe_and_quarantine",
			required: []string{
				"CREATE TEMP TABLE staged_message_events AS",
				"CREATE TEMP TABLE staged_delivery_events AS",
				"CREATE TEMP TABLE staged_delivery_messages AS",
				"JOIN UNNEST(e.message_links) AS ml WITH OFFSET AS ml_offset",
				"PARTITION BY e.hub_id, e.event_id, ml.message_id",
				"'message_events' AS stream_name",
				"'delivery_events' AS stream_name",
			},
		},
	}

	for _, inv := range invariants {
		t.Run(inv.name, func(t *testing.T) {
			for _, needle := range inv.required {
				if !strings.Contains(execSQL, needle) {
					t.Errorf("safety invariant %s missing required SQL clause: %q", inv.name, needle)
				}
			}
		})
	}
}

// TestCurateSQLDeclareOrdering enforces GoogleSQL scripting's ParsedScript rule
// (C1): all top-level DECLARE statements must appear at the start of the script
// before CREATE TEMP FUNCTION or any other statement.
func TestCurateSQLDeclareOrdering(t *testing.T) {
	rendered := renderCurateSQL(t, "example-project", "example_dataset", "hub-1", "24", "30")
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	stmts := splitTopLevelStatements(execSQL)
	if len(stmts) == 0 {
		t.Fatal("splitTopLevelStatements returned 0 statements")
	}

	seenNonDeclare := false
	declareCount := 0
	for i, stmt := range stmts {
		upper := strings.ToUpper(strings.TrimSpace(stmt))
		isDeclare := strings.HasPrefix(upper, "DECLARE ") || strings.HasPrefix(upper, "DECLARE\n") || strings.HasPrefix(upper, "DECLARE\t")
		if isDeclare {
			declareCount++
			if seenNonDeclare {
				firstLine := strings.SplitN(strings.TrimSpace(stmt), "\n", 2)[0]
				t.Errorf("top-level statement #%d is a DECLARE after a non-DECLARE statement (rejected by BigQuery ParsedScript): %s", i+1, firstLine)
			}
		} else {
			seenNonDeclare = true
		}
	}
	if declareCount == 0 {
		t.Fatal("expected at least one top-level DECLARE statement in curate.sql.tftpl")
	}
}

// TestCurateSQLCandidateRunIDsTempTable ensures candidate_run_ids,
// eligible_run_ids, and changed_run_ids are materialized as TEMP TABLEs rather
// than DECLARE ARRAY script variables (which hit BigQuery's 1 MiB script
// variable size limit), and that no unbounded DECLARE ... ARRAY variable
// remains in the script.
func TestCurateSQLCandidateRunIDsTempTable(t *testing.T) {
	rendered := renderCurateSQL(t, "example-project", "example_dataset", "hub-1", "24", "30")
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	forbidden := []struct {
		name    string
		pattern *regexp.Regexp
	}{
		{
			name:    "any_DECLARE_ARRAY_variable",
			pattern: regexp.MustCompile(`(?i)\bDECLARE\s+[a-z0-9_]+\s+ARRAY\b`),
		},
		{
			name:    "DECLARE_candidate_run_ids_ARRAY",
			pattern: regexp.MustCompile(`(?i)\bDECLARE\s+candidate_run_ids\b`),
		},
		{
			name:    "SET_candidate_run_ids",
			pattern: regexp.MustCompile(`(?i)\bSET\s+candidate_run_ids\s*=`),
		},
		{
			name:    "UNNEST_candidate_run_ids",
			pattern: regexp.MustCompile(`(?i)\bUNNEST\s*\(\s*candidate_run_ids\s*\)`),
		},
		{
			name:    "DECLARE_eligible_run_ids_ARRAY",
			pattern: regexp.MustCompile(`(?i)\bDECLARE\s+eligible_run_ids\b`),
		},
		{
			name:    "SET_eligible_run_ids",
			pattern: regexp.MustCompile(`(?i)\bSET\s+eligible_run_ids\s*=`),
		},
		{
			name:    "UNNEST_eligible_run_ids",
			pattern: regexp.MustCompile(`(?i)\bUNNEST\s*\(\s*eligible_run_ids\s*\)`),
		},
		{
			name:    "DECLARE_changed_run_ids_ARRAY",
			pattern: regexp.MustCompile(`(?i)\bDECLARE\s+changed_run_ids\b`),
		},
		{
			name:    "SET_changed_run_ids",
			pattern: regexp.MustCompile(`(?i)\bSET\s+changed_run_ids\s*=`),
		},
		{
			name:    "UNNEST_changed_run_ids",
			pattern: regexp.MustCompile(`(?i)\bUNNEST\s*\(\s*changed_run_ids\s*\)`),
		},
		{
			name:    "ARRAY_LENGTH_changed_run_ids",
			pattern: regexp.MustCompile(`(?i)\bARRAY_LENGTH\s*\(\s*changed_run_ids\s*\)`),
		},
	}

	for _, f := range forbidden {
		if loc := f.pattern.FindString(execSQL); loc != "" {
			t.Errorf("forbidden script-variable pattern %s found: %q", f.name, loc)
		}
	}

	required := []struct {
		name    string
		pattern *regexp.Regexp
	}{
		{
			name:    "CREATE_TEMP_TABLE_candidate_run_ids",
			pattern: regexp.MustCompile(`(?i)\bCREATE\s+TEMP\s+TABLE\s+candidate_run_ids\s+AS\b`),
		},
		{
			name:    "SELECT_FROM_candidate_run_ids",
			pattern: regexp.MustCompile(`(?i)\bIN\s*\(\s*SELECT\s+run_id\s+FROM\s+candidate_run_ids\s*\)`),
		},
		{
			name:    "CREATE_TEMP_TABLE_eligible_run_ids",
			pattern: regexp.MustCompile(`(?i)\bCREATE\s+TEMP\s+TABLE\s+eligible_run_ids\s+AS\b`),
		},
		{
			name:    "SELECT_FROM_eligible_run_ids",
			pattern: regexp.MustCompile(`(?i)\bIN\s*\(\s*SELECT\s+run_id\s+FROM\s+eligible_run_ids\s*\)`),
		},
		{
			name:    "CREATE_TEMP_TABLE_changed_run_ids",
			pattern: regexp.MustCompile(`(?i)\bCREATE\s+TEMP\s+TABLE\s+changed_run_ids\s+AS\b`),
		},
		{
			name:    "IF_EXISTS_changed_run_ids",
			pattern: regexp.MustCompile(`(?i)\bIF\s+EXISTS\s*\(\s*SELECT\s+1\s+FROM\s+changed_run_ids\s*\)\s+THEN\b`),
		},
		{
			name:    "transactional_DELETE_curated_usage_records",
			pattern: regexp.MustCompile(`(?is)\bDELETE\s+FROM\s+` + "`" + `example-project\.example_dataset\.curated_usage_records` + "`" + `\s+AS\s+T\s+WHERE\s+T\.hub_id\s*=\s*target_hub_id\s+AND\s+T\.run_id\s+IN\s*\(\s*SELECT\s+run_id\s+FROM\s+changed_run_ids\s*\)\s+AND\s+NOT\s+EXISTS\s*\(`),
		},
		{
			name:    "SELECT_FROM_changed_run_ids_in_MERGE",
			pattern: regexp.MustCompile(`(?is)\bMERGE\s+` + "`" + `example-project\.example_dataset\.curated_usage_records` + "`" + `.*?WHERE\s+run_id\s+IN\s*\(\s*SELECT\s+run_id\s+FROM\s+changed_run_ids\s*\)`),
		},
	}

	for _, r := range required {
		if !r.pattern.MatchString(execSQL) {
			t.Errorf("required temp-table pattern %s not found in rendered curate.sql.tftpl", r.name)
		}
	}
}

// splitTopLevelStatements splits a GoogleSQL script into top-level statements
// separated by ';', ignoring semicolons inside single-quoted / raw strings and
// inside BEGIN ... END blocks.
func splitTopLevelStatements(sql string) []string {
	var stmts []string
	var cur strings.Builder
	inSingle := false
	blockDepth := 0

	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			stmts = append(stmts, s)
		}
		cur.Reset()
	}

	n := len(sql)
	for i := 0; i < n; i++ {
		ch := sql[i]
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < n {
				i++
				cur.WriteByte(sql[i])
			} else if ch == '\'' {
				if i+1 < n && sql[i+1] == '\'' {
					i++
					cur.WriteByte(sql[i])
				} else {
					inSingle = false
				}
			}
			continue
		}
		if ch == '\'' {
			inSingle = true
			cur.WriteByte(ch)
			continue
		}

		// Track standalone BEGIN / END block nesting (ignoring BEGIN TRANSACTION).
		if isWordAt(sql, i, "BEGIN") && !isFollowedByWord(sql, i+len("BEGIN"), "TRANSACTION") {
			blockDepth++
		} else if isWordAt(sql, i, "END") && !isFollowedByWord(sql, i+len("END"), "IF") && !isPrecededByCase(cur.String()) {
			if blockDepth > 0 {
				blockDepth--
			}
		}

		if ch == ';' && blockDepth == 0 {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return stmts
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isWordAt(s string, pos int, word string) bool {
	if pos+len(word) > len(s) {
		return false
	}
	if !strings.EqualFold(s[pos:pos+len(word)], word) {
		return false
	}
	if pos > 0 && isIdentChar(s[pos-1]) {
		return false
	}
	if pos+len(word) < len(s) && isIdentChar(s[pos+len(word)]) {
		return false
	}
	return true
}

func isFollowedByWord(s string, pos int, word string) bool {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
		pos++
	}
	return isWordAt(s, pos, word)
}

func isPrecededByCase(prefix string) bool {
	// Heuristic: if an unclosed CASE appears after the last semicolon, this END
	// closes CASE rather than BEGIN.
	lastSemi := strings.LastIndexByte(prefix, ';')
	tail := prefix[lastSemi+1:]
	return strings.Contains(strings.ToUpper(tail), "CASE")
}

func TestTimestampTruncationRegex(t *testing.T) {
	// BigQuery REGEXP_REPLACE uses RE2, identical to Go's regexp package.
	// Extract the exact regex from curate.sql.tftpl so this test never drifts
	// from the SQL script.
	rawBytes, err := os.ReadFile(sqlTemplatePath(t))
	if err != nil {
		t.Fatalf("read curate.sql.tftpl: %v", err)
	}
	extractRe := regexp.MustCompile(`REGEXP_REPLACE\(\s*TRIM\(raw_ts\),\s*r'([^']+)',\s*r'([^']+)'`)
	m := extractRe.FindStringSubmatch(string(rawBytes))
	if len(m) != 3 {
		t.Fatalf("could not extract parse_ts_micros REGEXP_REPLACE from curate.sql.tftpl")
	}
	re := regexp.MustCompile(m[1])
	// Go ReplaceAllString uses $1$2 instead of RE2/BQ \1\2.
	repl := strings.ReplaceAll(strings.ReplaceAll(m[2], `\1`, `$1`), `\2`, `$2`)

	cases := []struct {
		in   string
		want string
	}{
		{"2026-12-02T09:32:12Z", "2026-12-02T09:32:12Z"},
		{"2026-12-02T09:32:12.123Z", "2026-12-02T09:32:12.123Z"},
		{"2026-12-02T09:32:12.123456Z", "2026-12-02T09:32:12.123456Z"},
		{"2026-12-02T09:32:12.1234567Z", "2026-12-02T09:32:12.123456Z"},
		{"2026-12-02T09:32:12.123456789Z", "2026-12-02T09:32:12.123456Z"},
		{"2026-12-02T09:32:12.123456789z", "2026-12-02T09:32:12.123456z"},
		{"2026-12-02T09:32:12.123456789+05:30", "2026-12-02T09:32:12.123456+05:30"},
		{"2026-12-02T09:32:12.123456789-07:00", "2026-12-02T09:32:12.123456-07:00"},
		{"not-a-timestamp", "not-a-timestamp"},
		{"", ""},
	}
	for _, tc := range cases {
		got := re.ReplaceAllString(strings.TrimSpace(tc.in), repl)
		if got != tc.want {
			t.Errorf("truncate(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
