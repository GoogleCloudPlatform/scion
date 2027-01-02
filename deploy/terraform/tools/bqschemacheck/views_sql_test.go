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
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/lifecycleevents"
)

var p82cSQLTemplates = []string{
	"seed_usage_source_precedence.sql.tftpl",
	"usage_source_precedence_effective.sql.tftpl",
	"run_aliases.sql.tftpl",
	"agent_dim_history.sql.tftpl",
	"agent_dim_current.sql.tftpl",
	"agent_runs.sql.tftpl",
	"usage_rows.sql.tftpl",
	"usage_best.sql.tftpl",
	"usage_reconciliation.sql.tftpl",
	"usage_by_run.sql.tftpl",
	"usage_by_task.sql.tftpl",
	"message_metadata.sql.tftpl",
	"message_bookkeeping_events.sql.tftpl",
	"delivery_attempts.sql.tftpl",
	"delivery_outcomes.sql.tftpl",
	"message_delivery_links.sql.tftpl",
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
		"usage_source_precedence_effective",
		"run_aliases",
		"agent_dim_history",
		"agent_dim_current",
		"agent_runs",
		"usage_rows",
		"usage_best",
		"usage_reconciliation",
		"usage_by_run",
		"usage_by_task",
		"message_metadata",
		"message_bookkeeping_events",
		"delivery_attempts",
		"delivery_outcomes",
		"message_delivery_links",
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

// TestPrecedenceSingleChokePoint enforces the R1 structural invariant across
// EVERY .sql.tftpl file under deploy/terraform/modules/scion-analytics/sql/:
// no SQL template other than seed_usage_source_precedence.sql.tftpl and
// usage_source_precedence_effective.sql.tftpl may reference the raw
// usage_source_precedence table token, and both usage_best and
// usage_reconciliation must join usage_source_precedence_effective using a
// LOWER(TRIM(...)) normalized harness key.
func TestPrecedenceSingleChokePoint(t *testing.T) {
	const (
		projectID = "example-project"
		datasetID = "example_dataset"
	)
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	rawTableTokenRe := regexp.MustCompile(`\busage_source_precedence\b`)
	effViewRef := "`" + projectID + "." + datasetID + ".usage_source_precedence_effective`"

	entries, err := os.ReadDir(moduleSQLDir(t))
	if err != nil {
		t.Fatalf("read sql dir: %v", err)
	}
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql.tftpl") {
			continue
		}
		checked++
		if e.Name() == "seed_usage_source_precedence.sql.tftpl" || e.Name() == "usage_source_precedence_effective.sql.tftpl" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(moduleSQLDir(t), e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		execSQL := stripComments.ReplaceAllString(string(raw), "")
		if rawTableTokenRe.MatchString(execSQL) {
			t.Errorf("%s references raw usage_source_precedence directly; must read usage_source_precedence_effective instead", e.Name())
		}
	}
	if checked == 0 {
		t.Fatal("no .sql.tftpl files found in sql/")
	}

	for _, consumer := range []string{"usage_best.sql.tftpl", "usage_reconciliation.sql.tftpl"} {
		execSQL := stripComments.ReplaceAllString(renderViewTemplate(t, consumer, projectID, datasetID), "")
		if !strings.Contains(execSQL, effViewRef) {
			t.Errorf("%s must read %s", consumer, effViewRef)
		}
		if !strings.Contains(execSQL, "LOWER(TRIM(") {
			t.Errorf("%s must normalize run harness with LOWER(TRIM(...)) when joining usage_source_precedence_effective", consumer)
		}
	}
}

// TestAgentRunsClosuresMatchLifecycleEvents is the R2 structural contract test:
// it derives the closed set of segment-closing transitions and their conditions
// from pkg/lifecycleevents.RunClosureRules() and asserts that agent_runs.sql.tftpl's
// is_closure_candidate predicate covers that exact set. Adding a closing
// transition in pkg/lifecycleevents or dropping one from agent_runs fails this test.
func TestAgentRunsClosuresMatchLifecycleEvents(t *testing.T) {
	rendered := renderViewTemplate(t, "agent_runs.sql.tftpl", "example-project", "example_dataset")
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	execSQL := stripComments.ReplaceAllString(rendered, "")

	rules := lifecycleevents.RunClosureRules()
	var wantUncond, wantSegRev []string
	for _, r := range rules {
		if r.RequiresSegmentMetadataRevision {
			wantSegRev = append(wantSegRev, r.Transition)
		} else {
			wantUncond = append(wantUncond, r.Transition)
		}
	}
	sort.Strings(wantUncond)
	sort.Strings(wantSegRev)

	inRe := regexp.MustCompile(`transition\s+IN\s*\(([^)]+)\)`)
	inMatches := inRe.FindAllStringSubmatch(execSQL, -1)
	if len(inMatches) != 1 {
		t.Fatalf("expected 1 transition IN (...) closure-candidate predicate in agent_runs.sql.tftpl, got %d", len(inMatches))
	}
	quoteRe := regexp.MustCompile(`'([a-z0-9_]+)'`)
	var got []string
	for _, qm := range quoteRe.FindAllStringSubmatch(inMatches[0][1], -1) {
		got = append(got, qm[1])
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(wantUncond, ",") {
		t.Errorf("closure-candidate unconditional transitions = %v, want %v (from pkg/lifecycleevents.RunClosureRules)", got, wantUncond)
	}

	segRevRe := regexp.MustCompile(`transition\s*=\s*'([a-z0-9_]+)'\s+AND\s+[a-z0-9_.]*segment_metadata_revision\s+IS\s+NOT\s+NULL`)
	segRevMatches := segRevRe.FindAllStringSubmatch(execSQL, -1)
	if len(segRevMatches) != len(wantSegRev) {
		t.Fatalf("expected %d segment_metadata_revision-gated closure-candidate predicate(s), got %d", len(wantSegRev), len(segRevMatches))
	}
	var gotSegRev []string
	for _, m := range segRevMatches {
		gotSegRev = append(gotSegRev, m[1])
	}
	sort.Strings(gotSegRev)
	if strings.Join(gotSegRev, ",") != strings.Join(wantSegRev, ",") {
		t.Errorf("closure-candidate segment_metadata_revision transitions = %v, want %v (from pkg/lifecycleevents.RunClosureRules)", gotSegRev, wantSegRev)
	}
}

// TestCrossRunTrack2DeduplicationContract verifies that both usage_best and
// usage_reconciliation apply identical cross-run Track 2 deduplication per
// (hub_id, agent_id, track, row_key) using agent_runs lifecycle windows
// (strict in-window -> ±60s skew-tolerant -> earliest started_at -> canonical
// run_id -> deterministic tie-break), with defensive fallback to canonical
// run_id when agent_id is NULL/empty, and that usage_priced remains free of
// run_aliases/agent_runs joins to preserve 1-day event_ts partition pruning.
func TestCrossRunTrack2DeduplicationContract(t *testing.T) {
	const (
		projectID = "example-project"
		datasetID = "example_dataset"
	)
	stripComments := regexp.MustCompile(`(?m)--.*$`)
	qualifyRe := regexp.MustCompile(`(?s)QUALIFY ROW_NUMBER\(\) OVER \(.*?\)\s*=\s*1`)
	agentRunsRef := "`" + projectID + "." + datasetID + ".agent_runs`"

	var qualifyBlocks []string
	for _, tmpl := range []string{"usage_best.sql.tftpl", "usage_reconciliation.sql.tftpl"} {
		rendered := renderViewTemplate(t, tmpl, projectID, datasetID)
		execSQL := stripComments.ReplaceAllString(rendered, "")

		if !strings.Contains(execSQL, "LEFT JOIN "+agentRunsRef+" AS ar") {
			t.Errorf("%s must LEFT JOIN %s AS ar for cross-run Track 2 run-window attribution", tmpl, agentRunsRef)
		}
		if !strings.Contains(execSQL, "ar.run_id = COALESCE(ra.canonical_run_id, u.run_id)") {
			t.Errorf("%s must join agent_runs on canonical run_id", tmpl)
		}

		q := qualifyRe.FindString(execSQL)
		if q == "" {
			t.Fatalf("%s missing QUALIFY ROW_NUMBER() OVER (...) = 1 clause", tmpl)
		}
		qualifyBlocks = append(qualifyBlocks, q)

		for _, mustContain := range []string{
			"WHEN u.track = 't2' AND u.agent_id IS NOT NULL AND u.agent_id != '' THEN u.agent_id",
			"ELSE COALESCE(ra.canonical_run_id, u.run_id)",
			"u.event_ts >= ar.started_at",
			"COALESCE(ar.has_open_segment, FALSE) OR u.event_ts < ar.stopped_at",
			"TIMESTAMP_SUB(ar.started_at, INTERVAL 60 SECOND)",
			"TIMESTAMP_ADD(ar.stopped_at, INTERVAL 60 SECOND)",
			"COALESCE(ar.started_at, TIMESTAMP '9999-12-31 00:00:00 UTC') ASC",
			"(u.run_id = COALESCE(ra.canonical_run_id, u.run_id)) DESC",
			"COALESCE(ra.canonical_run_id, u.run_id) ASC",
		} {
			if !strings.Contains(q, mustContain) {
				t.Errorf("%s QUALIFY clause missing required expression %q", tmpl, mustContain)
			}
		}
	}

	if qualifyBlocks[0] != qualifyBlocks[1] {
		t.Errorf("usage_best.sql.tftpl and usage_reconciliation.sql.tftpl QUALIFY clauses drifted:\n--- usage_best ---\n%s\n--- usage_reconciliation ---\n%s",
			qualifyBlocks[0], qualifyBlocks[1])
	}

	// Verify usage_priced stays pruned (does not join run_aliases or agent_runs).
	pricedSQL := stripComments.ReplaceAllString(renderViewTemplate(t, "usage_priced.sql.tftpl", projectID, datasetID), "")
	for _, forbidden := range []string{"run_aliases", "agent_runs"} {
		if strings.Contains(pricedSQL, forbidden) {
			t.Errorf("usage_priced.sql.tftpl must not reference %s (would break 1-day event_ts partition pruning)", forbidden)
		}
	}
}

// TestPriority1MessageAndDeliveryViewContracts verifies the structural
// invariants of the Priority 1 message and delivery analytical views:
//   - message_metadata filters is_bookkeeping = FALSE and exposes event_ts
//   - message_bookkeeping_events filters is_bookkeeping = TRUE and exposes event_ts
//   - delivery_attempts exposes 1 row per (hub_id, event_id) with canonical_run_id
//   - delivery_outcomes enforces deterministic precedence per (hub_id, delivery_id),
//     exposes replay_only, has_outcome_conflict, original_latency_ms (NULL on replay),
//     run_aliases, and exact half-open agent_dim_history join
//   - message_delivery_links joins curated_delivery_messages to the winning
//     (hub_id, event_id) of delivery_outcomes before projecting distinct links
func TestPriority1MessageAndDeliveryViewContracts(t *testing.T) {
	const (
		projectID = "example-project"
		datasetID = "example_dataset"
	)
	stripComments := regexp.MustCompile(`(?m)--.*$`)

	cases := []struct {
		tmpl     string
		required []string
	}{
		{
			tmpl: "message_metadata.sql.tftpl",
			required: []string{
				"curated_message_events",
				"event_ts,",
				"WHERE is_bookkeeping = FALSE",
			},
		},
		{
			tmpl: "message_bookkeeping_events.sql.tftpl",
			required: []string{
				"curated_message_events",
				"event_ts,",
				"WHERE is_bookkeeping = TRUE",
			},
		},
		{
			tmpl: "delivery_attempts.sql.tftpl",
			required: []string{
				"curated_delivery_events",
				"run_aliases",
				"d.event_ts,",
				"AS canonical_run_id",
			},
		},
		{
			tmpl: "delivery_outcomes.sql.tftpl",
			required: []string{
				"curated_delivery_events",
				"run_aliases",
				"agent_dim_history",
				"AS replay_only",
				"AS has_outcome_conflict",
				"IF(COALESCE(replayed, FALSE), CAST(NULL AS INT64), latency_ms) AS original_latency_ms",
				"ORDER BY precedence_rank ASC, event_ts DESC, event_id DESC",
				"d.event_ts >= adh.valid_from",
				"(adh.valid_to IS NULL OR d.event_ts < adh.valid_to)",
				"adh.harness_config AS effective_harness_config",
				"adh.effective_template AS effective_template",
				"adh.broker_id AS effective_broker_id",
			},
		},
		{
			tmpl: "message_delivery_links.sql.tftpl",
			required: []string{
				"delivery_outcomes",
				"curated_delivery_messages",
				"curated_message_events",
				"ON dm.hub_id = d.hub_id",
				"AND dm.event_id = d.event_id",
				"AND dm.delivery_id = d.delivery_id",
				"PARTITION BY dm.hub_id, dm.delivery_id, dm.message_id",
				"wl.message_created_at,",
				"wl.event_ts,",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.tmpl, func(t *testing.T) {
			execSQL := stripComments.ReplaceAllString(renderViewTemplate(t, tc.tmpl, projectID, datasetID), "")
			for _, needle := range tc.required {
				if !strings.Contains(execSQL, needle) {
					t.Errorf("%s missing required SQL clause %q", tc.tmpl, needle)
				}
			}
		})
	}
}
