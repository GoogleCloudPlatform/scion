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

var p82cSQLTemplates = []string{
	"seed_usage_source_precedence.sql.tftpl",
	"agent_dim_history.sql.tftpl",
	"agent_dim_current.sql.tftpl",
	"agent_runs.sql.tftpl",
	"usage_rows.sql.tftpl",
	"usage_best.sql.tftpl",
	"usage_reconciliation.sql.tftpl",
	"usage_by_run.sql.tftpl",
	"usage_by_task.sql.tftpl",
}

func moduleSQLDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	p := filepath.Join(filepath.Dir(thisFile), "..", "..", "modules", "scion-analytics", "sql")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("resolve sql dir: %v", err)
	}
	return abs
}

func renderViewTemplate(t *testing.T, filename, projectID, datasetID string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(moduleSQLDir(t), filename))
	if err != nil {
		t.Fatalf("read %s: %v", filename, err)
	}
	return strings.NewReplacer(
		"${project_id}", projectID,
		"${dataset_id}", datasetID,
	).Replace(string(raw))
}

func TestUsageSourcePrecedenceSchema(t *testing.T) {
	dir := schemasDir(t)
	fields := loadSchema(t, filepath.Join(dir, "usage_source_precedence.json"))
	validateCuratedSchemaStructure(t, "usage_source_precedence.json", "", fields)

	want := map[string]struct {
		typ  string
		mode string
	}{
		"harness":         {"STRING", "REQUIRED"},
		"preferred_track": {"STRING", "REQUIRED"},
		"notes":           {"STRING", "NULLABLE"},
		"updated_at":      {"TIMESTAMP", "REQUIRED"},
	}
	if len(fields) != len(want) {
		t.Fatalf("usage_source_precedence.json has %d columns, want %d", len(fields), len(want))
	}
	for _, f := range fields {
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("unexpected column %q in usage_source_precedence.json", f.Name)
			continue
		}
		if f.Type != w.typ || f.Mode != w.mode {
			t.Errorf("column %q = (%s, %s), want (%s, %s)", f.Name, f.Type, f.Mode, w.typ, w.mode)
		}
	}
}

func TestViewSQLTemplatesRenderAndReferenceKnownRelations(t *testing.T) {
	const (
		projectID = "example-project"
		datasetID = "scion_analytics_hub_prod_1_abc123"
	)

	knownRelations := make(map[string]bool)
	for tbl := range loadAllSchemasByTable(t) {
		knownRelations[tbl] = true
	}
	for _, view := range []string{
		"agent_dim_history",
		"agent_dim_current",
		"agent_runs",
		"usage_rows",
		"usage_best",
		"usage_reconciliation",
		"usage_by_run",
		"usage_by_task",
	} {
		knownRelations[view] = true
	}

	placeholderRe := regexp.MustCompile(`\$\{[^}]+\}`)
	tableRefRe := regexp.MustCompile("`" + regexp.QuoteMeta(projectID+"."+datasetID+".") + `([a-z0-9_]+)` + "`")
	stripComments := regexp.MustCompile(`(?m)--.*$`)

	for _, tmpl := range p82cSQLTemplates {
		t.Run(tmpl, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(moduleSQLDir(t), tmpl))
			if err != nil {
				t.Fatalf("read %s: %v", tmpl, err)
			}
			if strings.Contains(string(raw), "example-project") || strings.Contains(string(raw), "hub-prod-1") {
				t.Errorf("%s contains hardcoded example project or hub ID", tmpl)
			}

			rendered := renderViewTemplate(t, tmpl, projectID, datasetID)
			if unresolved := placeholderRe.FindAllString(rendered, -1); len(unresolved) > 0 {
				t.Fatalf("%s has unresolved placeholders: %v", tmpl, unresolved)
			}

			execSQL := stripComments.ReplaceAllString(rendered, "")
			if regexp.MustCompile(`(?i)\bSELECT\s+\*`).FindString(execSQL) != "" {
				t.Errorf("%s must not use SELECT *", tmpl)
			}

			refs := tableRefRe.FindAllStringSubmatch(execSQL, -1)
			if len(refs) == 0 {
				t.Fatalf("%s has no qualified dataset table/view references", tmpl)
			}
			for _, m := range refs {
				rel := m[1]
				if !knownRelations[rel] {
					t.Errorf("%s references unknown relation %q", tmpl, rel)
				}
				if strings.HasPrefix(rel, "raw_") {
					t.Errorf("%s must read from curated tables/views, not raw table %q", tmpl, rel)
				}
			}
		})
	}
}

func TestUsageRowsMatchesContractC7ColumnsAndTypes(t *testing.T) {
	rendered := renderViewTemplate(t, "usage_rows.sql.tftpl", "example-project", "example_dataset")
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	branches := regexp.MustCompile(`(?i)\bUNION\s+ALL\b`).Split(execSQL, -1)
	if len(branches) != 2 {
		t.Fatalf("usage_rows.sql.tftpl must contain exactly 2 UNION ALL branches, got %d", len(branches))
	}

	schemas := loadAllSchemasByTable(t)
	wantCols := []struct {
		name  string
		bqTyp string
	}{
		{"hub_id", "STRING"},
		{"track", "STRING"},
		{"row_key", "STRING"},
		{"run_id", "STRING"},
		{"project_id", "STRING"},
		{"agent_id", "STRING"},
		{"billing_user_id", "STRING"},
		{"harness", "STRING"},
		{"harness_config", "STRING"},
		{"model", "STRING"},
		{"service_tier", "STRING"},
		{"event_ts", "TIMESTAMP"},
		{"calls", "INTEGER"},
		{"input", "INTEGER"},
		{"output", "INTEGER"},
		{"cache_read", "INTEGER"},
		{"cache_write", "INTEGER"},
		{"cache_write_1h", "INTEGER"},
		{"reasoning", "INTEGER"},
		{"context_input_total", "INTEGER"},
		{"reported_cost_micros", "INTEGER"},
		{"reported_cost_currency", "STRING"},
	}

	branchMeta := []struct {
		label       string
		sourceTable string
		wantTrack   string
		wantRowKey  string
		nullCols    map[string]string
	}{
		{
			label:       "track1_curated_usage_events",
			sourceTable: "curated_usage_events",
			wantTrack:   "'t1'",
			wantRowKey:  "event_id",
			nullCols: map[string]string{
				"harness_config":      "CAST(NULL AS STRING)",
				"service_tier":        "CAST(NULL AS STRING)",
				"context_input_total": "CAST(NULL AS INT64)",
			},
		},
		{
			label:       "track2_curated_usage_records",
			sourceTable: "curated_usage_records",
			wantTrack:   "'t2'",
			wantRowKey:  "dedupe_key",
			nullCols:    map[string]string{},
		},
	}

	selectRe := regexp.MustCompile(`(?is)\bSELECT\s+(.*?)\s+FROM\b`)
	asRe := regexp.MustCompile(`(?is)^(.*?)\s+AS\s+([a-z0-9_]+)$`)

	for i, bm := range branchMeta {
		t.Run(bm.label, func(t *testing.T) {
			sm := selectRe.FindStringSubmatch(branches[i])
			if len(sm) != 2 {
				t.Fatalf("could not extract SELECT projection list for branch %d", i)
			}
			exprs := splitCSVIdentifiers(sm[1])
			if len(exprs) != len(wantCols) {
				t.Fatalf("branch %s projects %d columns, want %d (C7)", bm.label, len(exprs), len(wantCols))
			}

			srcCols := schemas[bm.sourceTable]
			for idx, rawExpr := range exprs {
				want := wantCols[idx]
				expr := rawExpr
				alias := rawExpr
				if am := asRe.FindStringSubmatch(rawExpr); len(am) == 3 {
					expr = strings.TrimSpace(am[1])
					alias = strings.TrimSpace(am[2])
				}
				if alias != want.name {
					t.Errorf("column #%d alias = %q, want %q (C7 order)", idx+1, alias, want.name)
					continue
				}
				switch want.name {
				case "track":
					if expr != bm.wantTrack {
						t.Errorf("track expr = %q, want %q", expr, bm.wantTrack)
					}
				case "row_key":
					if expr != bm.wantRowKey {
						t.Errorf("row_key expr = %q, want %q", expr, bm.wantRowKey)
					}
					if f, ok := srcCols[bm.wantRowKey]; !ok || f.Type != "STRING" {
						t.Errorf("source column %s.%s missing or non-STRING", bm.sourceTable, bm.wantRowKey)
					}
				default:
					if wantNull, isNull := bm.nullCols[want.name]; isNull {
						if !strings.EqualFold(expr, wantNull) {
							t.Errorf("column %q expr = %q, want %q", want.name, expr, wantNull)
						}
					} else {
						f, ok := srcCols[expr]
						if !ok {
							t.Errorf("column %q references %q which does not exist in %s.json", want.name, expr, bm.sourceTable)
							continue
						}
						if f.Type != want.bqTyp {
							t.Errorf("column %q has source type %s in %s.json, want %s", want.name, f.Type, bm.sourceTable, want.bqTyp)
						}
					}
				}
			}
		})
	}
}

func TestUsageSourcePrecedenceSeedMatchesC6(t *testing.T) {
	rendered := renderViewTemplate(t, "seed_usage_source_precedence.sql.tftpl", "example-project", "example_dataset")
	structRe := regexp.MustCompile(`STRUCT\('([a-z0-9-]+)'\s+AS\s+harness,\s*'(t[12])'\s+AS\s+preferred_track`)
	matches := structRe.FindAllStringSubmatch(rendered, -1)

	want := map[string]string{
		"claude":      "t1",
		"copilot":     "t1",
		"gemini-cli":  "t1",
		"codex":       "t2",
		"pi":          "t2",
		"muse-code":   "t2",
		"grok-build":  "t2",
		"antigravity": "t2",
		"opencode":    "t2",
	}
	got := make(map[string]string, len(matches))
	for _, m := range matches {
		if _, dup := got[m[1]]; dup {
			t.Errorf("duplicate harness seed %q in seed_usage_source_precedence.sql.tftpl", m[1])
		}
		got[m[1]] = m[2]
	}
	if len(got) != len(want) {
		t.Fatalf("seed has %d harnesses (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for h, track := range want {
		if got[h] != track {
			t.Errorf("precedence seed for %q = %q, want %q (C6)", h, got[h], track)
		}
	}
}
