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
	"strings"
	"testing"
)

var p83bPricingViewTemplates = []string{
	"model_price_overrides_effective.sql.tftpl",
	"model_price_overrides_issues.sql.tftpl",
	"usage_priced.sql.tftpl",
	"usage_priced_by_run.sql.tftpl",
	"usage_priced_by_task.sql.tftpl",
}

func TestPricingTableSchemas(t *testing.T) {
	dir := schemasDir(t)

	cases := []struct {
		file string
		cols map[string]struct {
			typ  string
			mode string
		}
	}{
		{
			file: "pricing_snapshots.json",
			cols: map[string]struct{ typ, mode string }{
				"snapshot_date":     {"DATE", "REQUIRED"},
				"schema_version":    {"INTEGER", "REQUIRED"},
				"source_name":       {"STRING", "REQUIRED"},
				"source_repository": {"STRING", "REQUIRED"},
				"source_file":       {"STRING", "REQUIRED"},
				"source_commit_sha": {"STRING", "REQUIRED"},
				"retrieved_at":      {"STRING", "REQUIRED"},
				"license":           {"STRING", "REQUIRED"},
				"attribution":       {"STRING", "REQUIRED"},
			},
		},
		{
			file: "model_prices.json",
			cols: map[string]struct{ typ, mode string }{
				"snapshot_date":                 {"DATE", "REQUIRED"},
				"model_key":                     {"STRING", "REQUIRED"},
				"provider":                      {"STRING", "REQUIRED"},
				"service_tier":                  {"STRING", "REQUIRED"},
				"context_tier_threshold_tokens": {"INTEGER", "REQUIRED"},
				"input_per_1m":                  {"BIGNUMERIC", "REQUIRED"},
				"output_per_1m":                 {"BIGNUMERIC", "REQUIRED"},
				"cache_read_per_1m":             {"BIGNUMERIC", "NULLABLE"},
				"cache_write_5m_per_1m":         {"BIGNUMERIC", "NULLABLE"},
				"cache_write_1h_per_1m":         {"BIGNUMERIC", "NULLABLE"},
				"speed_multiplier":              {"BIGNUMERIC", "NULLABLE"},
				"pricing_source":                {"STRING", "REQUIRED"},
				"priority":                      {"INTEGER", "REQUIRED"},
			},
		},
		{
			file: "model_aliases.json",
			cols: map[string]struct{ typ, mode string }{
				"snapshot_date": {"DATE", "REQUIRED"},
				"alias":         {"STRING", "REQUIRED"},
				"model_key":     {"STRING", "REQUIRED"},
			},
		},
		{
			file: "pricing_normalization.json",
			cols: map[string]struct{ typ, mode string }{
				"snapshot_date":   {"DATE", "REQUIRED"},
				"rule_type":       {"STRING", "REQUIRED"},
				"raw_value":       {"STRING", "REQUIRED"},
				"canonical_value": {"STRING", "NULLABLE"},
				"rule_order":      {"INTEGER", "REQUIRED"},
			},
		},
		{
			file: "unpriceable_models.json",
			cols: map[string]struct{ typ, mode string }{
				"snapshot_date": {"DATE", "REQUIRED"},
				"model_key":     {"STRING", "REQUIRED"},
			},
		},
		{
			file: "model_price_overrides.json",
			cols: map[string]struct{ typ, mode string }{
				"model_key":                     {"STRING", "REQUIRED"},
				"provider":                      {"STRING", "REQUIRED"},
				"service_tier":                  {"STRING", "REQUIRED"},
				"context_tier_threshold_tokens": {"INTEGER", "REQUIRED"},
				"effective_from":                {"TIMESTAMP", "REQUIRED"},
				"effective_to":                  {"TIMESTAMP", "NULLABLE"},
				"input_per_1m":                  {"BIGNUMERIC", "REQUIRED"},
				"output_per_1m":                 {"BIGNUMERIC", "REQUIRED"},
				"cache_read_per_1m":             {"BIGNUMERIC", "NULLABLE"},
				"cache_write_5m_per_1m":         {"BIGNUMERIC", "NULLABLE"},
				"cache_write_1h_per_1m":         {"BIGNUMERIC", "NULLABLE"},
				"speed_multiplier":              {"BIGNUMERIC", "NULLABLE"},
				"pricing_source":                {"STRING", "REQUIRED"},
				"priority":                      {"INTEGER", "REQUIRED"},
				"notes":                         {"STRING", "NULLABLE"},
				"updated_at":                    {"TIMESTAMP", "NULLABLE"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			fields := loadSchema(t, filepath.Join(dir, tc.file))
			validateCuratedSchemaStructure(t, tc.file, "", fields)
			if len(fields) != len(tc.cols) {
				t.Fatalf("%s has %d columns, want %d", tc.file, len(fields), len(tc.cols))
			}
			for _, f := range fields {
				want, ok := tc.cols[f.Name]
				if !ok {
					t.Errorf("%s: unexpected column %q", tc.file, f.Name)
					continue
				}
				if f.Type != want.typ || f.Mode != want.mode {
					t.Errorf("%s: column %q = (%s, %s), want (%s, %s)", tc.file, f.Name, f.Type, f.Mode, want.typ, want.mode)
				}
			}
		})
	}
}

func TestPricingViewSQLTemplatesRenderAndReferenceKnownRelations(t *testing.T) {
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
		"agent_dim_history",
		"agent_dim_current",
		"agent_runs",
		"usage_rows",
		"usage_best",
		"usage_reconciliation",
		"usage_by_run",
		"usage_by_task",
		"model_price_overrides_effective",
		"model_price_overrides_issues",
		"usage_priced",
		"usage_priced_by_run",
		"usage_priced_by_task",
	} {
		knownRelations[view] = true
	}

	placeholderRe := regexp.MustCompile(`\$\{[^}]+\}`)
	tableRefRe := regexp.MustCompile("`" + regexp.QuoteMeta(projectID+"."+datasetID+".") + `([a-z0-9_]+)` + "`")
	stripComments := regexp.MustCompile(`(?m)--.*$`)

	for _, tmpl := range p83bPricingViewTemplates {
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
					t.Errorf("%s must read from curated/view/pricing relations, not raw table %q", tmpl, rel)
				}
				if rel == "usage_source_precedence" {
					t.Errorf("%s must not read usage_source_precedence directly (O5: join usage_best instead)", tmpl)
				}
			}
			if strings.Contains(execSQL, "ROW_NUMBER() OVER ()") {
				t.Errorf("%s must not use nondeterministic ROW_NUMBER() OVER () (C1)", tmpl)
			}
		})
	}
}

func TestPricingSeedTemplateTargetsOnlySeedTables(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleSQLDir(t), "seed_pricing_snapshot.sql.tftpl"))
	if err != nil {
		t.Fatalf("read seed_pricing_snapshot.sql.tftpl: %v", err)
	}
	src := string(raw)

	for _, tbl := range []string{
		"pricing_snapshots",
		"model_prices",
		"model_aliases",
		"pricing_normalization",
		"unpriceable_models",
	} {
		want := "MERGE `${project_id}.${dataset_id}." + tbl + "`"
		if !strings.Contains(src, want) {
			t.Errorf("seed_pricing_snapshot.sql.tftpl missing %q", want)
		}
	}

	if strings.Contains(src, "MERGE `${project_id}.${dataset_id}.model_price_overrides`") {
		t.Error("seed_pricing_snapshot.sql.tftpl must never write to operator-owned model_price_overrides")
	}
}
