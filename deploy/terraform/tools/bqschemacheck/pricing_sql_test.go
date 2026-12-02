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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

// bigQueryViewQueryLimitChars is BigQuery's documented maximum SQL query length
// for a view definition: https://cloud.google.com/bigquery/quotas#view_limits
const bigQueryViewQueryLimitChars = 256000

var p83bPricingViewTemplates = []string{
	"model_price_overrides_effective.sql.tftpl",
	"model_price_overrides_issues.sql.tftpl",
	"usage_priced.sql.tftpl",
	"usage_priced_by_run.sql.tftpl",
	"usage_priced_by_task.sql.tftpl",
}

func TestPricingTableSchemas(t *testing.T) {
	dir := schemasDir(t)
	fields := loadSchema(t, filepath.Join(dir, "model_price_overrides.json"))
	validateCuratedSchemaStructure(t, "model_price_overrides.json", "", fields)

	wantCols := map[string]struct{ typ, mode string }{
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
	}
	if len(fields) != len(wantCols) {
		t.Fatalf("model_price_overrides.json has %d columns, want %d", len(fields), len(wantCols))
	}
	for _, f := range fields {
		want, ok := wantCols[f.Name]
		if !ok {
			t.Errorf("model_price_overrides.json: unexpected column %q", f.Name)
			continue
		}
		if f.Type != want.typ || f.Mode != want.mode {
			t.Errorf("model_price_overrides.json: column %q = (%s, %s), want (%s, %s)", f.Name, f.Type, f.Mode, want.typ, want.mode)
		}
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
		"run_aliases",
		"agent_dim_history",
		"agent_dim_current",
		"agent_runs",
		"usage_rows",
		"usage_best",
		"usage_reconciliation",
		"usage_by_run",
		"usage_by_task",
		"pricing_snapshots",
		"model_prices",
		"model_aliases",
		"pricing_normalization",
		"unpriceable_models",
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

func TestPricingLayerHasZeroBigQueryJobs(t *testing.T) {
	tfPath := filepath.Join(moduleSQLDir(t), "..", "warehouse_pricing.tf")
	raw, err := os.ReadFile(tfPath)
	if err != nil {
		t.Fatalf("read warehouse_pricing.tf: %v", err)
	}
	if regexp.MustCompile(`resource\s+"google_bigquery_job"`).Match(raw) {
		t.Error("warehouse_pricing.tf must contain zero google_bigquery_job resources (immutable pricing snapshots are Terraform-managed literal views)")
	}
}

func jsonQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(%q): %v", s, err)
	}
	return string(b)
}

func TestPerSnapshotViewQueryUnder256KLimit(t *testing.T) {
	snaps, err := pricing.DefaultSnapshots()
	if err != nil {
		t.Fatalf("pricing.DefaultSnapshots: %v", err)
	}
	if len(snaps) == 0 {
		t.Fatal("expected at least one checked-in pricing snapshot")
	}

	// Render pricing_snapshots metadata view and check < 256K.
	var metaBuf strings.Builder
	metaBuf.WriteString("SELECT r.snapshot_date, r.schema_version, r.source_name, r.source_repository, r.source_file, r.source_commit_sha, r.retrieved_at, r.license, r.attribution FROM UNNEST(ARRAY<STRUCT<snapshot_date DATE, schema_version INT64, source_name STRING, source_repository STRING, source_file STRING, source_commit_sha STRING, retrieved_at STRING, license STRING, attribution STRING>>[\n")
	for i, s := range snaps {
		fmt.Fprintf(&metaBuf, "  STRUCT(DATE %s, %d, %s, %s, %s, %s, %s, %s, %s)",
			jsonQuote(t, s.EffectiveDate), s.SchemaVersion,
			jsonQuote(t, s.Source.Name), jsonQuote(t, s.Source.Repository),
			jsonQuote(t, s.Source.File), jsonQuote(t, s.Source.CommitSHA),
			jsonQuote(t, s.Source.RetrievedAt), jsonQuote(t, s.Source.License),
			jsonQuote(t, s.Source.Attribution),
		)
		if i < len(snaps)-1 {
			metaBuf.WriteByte(',')
		}
		metaBuf.WriteByte('\n')
	}
	metaBuf.WriteString("]) AS r\n")
	if metaBuf.Len() >= bigQueryViewQueryLimitChars {
		t.Errorf("pricing_snapshots view SQL length %d >= BigQuery 256K view query limit (%d; https://cloud.google.com/bigquery/quotas#view_limits)", metaBuf.Len(), bigQueryViewQueryLimitChars)
	}
	t.Logf("pricing_snapshots view SQL: %d chars (limit %d)", metaBuf.Len(), bigQueryViewQueryLimitChars)

	for _, s := range snaps {
		// Prices per-snapshot view (largest by far).
		var pBuf strings.Builder
		fmt.Fprintf(&pBuf, "SELECT DATE %s AS snapshot_date, r.model_key, r.provider, r.service_tier, r.context_tier_threshold_tokens, r.input_per_1m, r.output_per_1m, r.cache_read_per_1m, r.cache_write_5m_per_1m, r.cache_write_1h_per_1m, r.speed_multiplier, r.pricing_source, r.priority FROM UNNEST(ARRAY<STRUCT<model_key STRING, provider STRING, service_tier STRING, context_tier_threshold_tokens INT64, input_per_1m BIGNUMERIC, output_per_1m BIGNUMERIC, cache_read_per_1m BIGNUMERIC, cache_write_5m_per_1m BIGNUMERIC, cache_write_1h_per_1m BIGNUMERIC, speed_multiplier BIGNUMERIC, pricing_source STRING, priority INT64>>[\n", jsonQuote(t, s.EffectiveDate))
		optBN := func(p *string) string {
			if p == nil {
				return "CAST(NULL AS BIGNUMERIC)"
			}
			return "CAST(" + jsonQuote(t, *p) + " AS BIGNUMERIC)"
		}
		for i, p := range s.Prices {
			fmt.Fprintf(&pBuf, "  STRUCT(%s, %s, %s, %d, CAST(%s AS BIGNUMERIC), CAST(%s AS BIGNUMERIC), %s, %s, %s, %s, %s, %d)",
				jsonQuote(t, p.ModelKey), jsonQuote(t, p.Provider), jsonQuote(t, p.ServiceTier),
				p.ContextTierThresholdTokens, jsonQuote(t, p.InputPer1M), jsonQuote(t, p.OutputPer1M),
				optBN(p.CacheReadPer1M), optBN(p.CacheWrite5mPer1M), optBN(p.CacheWrite1hPer1M),
				optBN(p.SpeedMultiplier), jsonQuote(t, p.PricingSource), p.Priority,
			)
			if i < len(s.Prices)-1 {
				pBuf.WriteByte(',')
			}
			pBuf.WriteByte('\n')
		}
		pBuf.WriteString("]) AS r\n")
		if pBuf.Len() >= bigQueryViewQueryLimitChars {
			t.Errorf("snapshot %s prices view SQL length %d >= BigQuery 256K view query limit (%d; https://cloud.google.com/bigquery/quotas#view_limits) — split the snapshot in pkg/pricing/internal/gen", s.EffectiveDate, pBuf.Len(), bigQueryViewQueryLimitChars)
		}
		t.Logf("snapshot %s prices view SQL: %d chars / %d rows (limit %d)", s.EffectiveDate, pBuf.Len(), len(s.Prices), bigQueryViewQueryLimitChars)

		// Aliases, normalization, unpriceable views.
		aliasKeys := make([]string, 0, len(s.ModelAliases))
		for k := range s.ModelAliases {
			aliasKeys = append(aliasKeys, k)
		}
		sort.Strings(aliasKeys)
		var aBuf strings.Builder
		for _, k := range aliasKeys {
			fmt.Fprintf(&aBuf, "  STRUCT(%s, %s),\n", jsonQuote(t, k), jsonQuote(t, s.ModelAliases[k]))
		}
		if aBuf.Len()+512 >= bigQueryViewQueryLimitChars {
			t.Errorf("snapshot %s aliases view SQL exceeds 256K limit", s.EffectiveDate)
		}
	}
}

func TestPricingViewsScale12SnapshotsLinear(t *testing.T) {
	moduleDir := filepath.Clean(filepath.Join(moduleSQLDir(t), ".."))
	snapshotsSrcDir := filepath.Clean(filepath.Join(moduleDir, "..", "..", "..", "..", "pkg", "pricing", "snapshots"))
	entries, err := os.ReadDir(snapshotsSrcDir)
	if err != nil {
		t.Fatalf("read %s: %v", snapshotsSrcDir, err)
	}
	var baseBytes []byte
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			baseBytes, err = os.ReadFile(filepath.Join(snapshotsSrcDir, e.Name()))
			if err != nil {
				t.Fatalf("read snapshot %s: %v", e.Name(), err)
			}
			break
		}
	}
	if len(baseBytes) == 0 {
		t.Fatalf("no snapshot JSON found in %s", snapshotsSrcDir)
	}

	var baseDoc map[string]any
	if err := json.Unmarshal(baseBytes, &baseDoc); err != nil {
		t.Fatalf("unmarshal base snapshot: %v", err)
	}

	writeNSnapshots := func(n int) string {
		dir := t.TempDir()
		start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		for i := 0; i < n; i++ {
			dateStr := start.AddDate(0, 0, i).Format("2006-01-02")
			doc := make(map[string]any, len(baseDoc))
			for k, v := range baseDoc {
				doc[k] = v
			}
			doc["effective_date"] = dateStr
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal synthetic snapshot %s: %v", dateStr, err)
			}
			if err := os.WriteFile(filepath.Join(dir, dateStr+".json"), raw, 0o600); err != nil {
				t.Fatalf("write synthetic snapshot %s: %v", dateStr, err)
			}
		}
		return dir
	}

	tfBin, err := exec.LookPath("terraform")
	if err != nil {
		t.Skipf("terraform binary not in PATH (%v); skipping HCL scale timing check", err)
	}
	if _, err := os.Stat(filepath.Join(moduleDir, ".terraform")); err != nil {
		t.Skipf("module .terraform not initialized (%v); run terraform init -backend=false to exercise HCL scale timing", err)
	}

	type scaleMetrics struct {
		SnapshotCount     int `json:"snapshot_count"`
		MaxPricesChars    int `json:"max_prices_chars"`
		MaxAliasesChars   int `json:"max_aliases_chars"`
		MaxNormChars      int `json:"max_norm_chars"`
		MaxUnpriceChars   int `json:"max_unprice_chars"`
		UnionPricesChars  int `json:"union_prices_chars"`
		SnapshotsMetaChar int `json:"snapshots_meta_chars"`
	}

	expr := `jsonencode({snapshot_count = length(local.pricing_snapshot_prices_sql), max_prices_chars = max([for v in values(local.pricing_snapshot_prices_sql) : length(v)]...), max_aliases_chars = max([for v in values(local.pricing_snapshot_aliases_sql) : length(v)]...), max_norm_chars = max([for v in values(local.pricing_snapshot_normalization_sql) : length(v)]...), max_unprice_chars = max([for v in values(local.pricing_snapshot_unpriceable_sql) : length(v)]...), union_prices_chars = length(templatefile("${path.module}/sql/pricing_union_all.sql.tftpl", {project_id = var.project_id, dataset_id = local.warehouse_dataset_id, columns = ["snapshot_date", "model_key", "provider", "service_tier", "context_tier_threshold_tokens", "input_per_1m", "output_per_1m", "cache_read_per_1m", "cache_write_5m_per_1m", "cache_write_1h_per_1m", "speed_multiplier", "pricing_source", "priority"], source_views = [for d in local.pricing_snapshot_dates : "pricing_snapshot_${replace(d, "-", "")}_prices"]})), snapshots_meta_chars = length(local.pricing_snapshots_view_sql)})`

	evalScale := func(n int) (scaleMetrics, time.Duration) {
		dir := writeNSnapshots(n)
		args := []string{
			"console",
			"-no-color",
			"-var=project_id=example-project",
			"-var=region=us-central1",
			"-var=hub_id=hub-prod-1",
			"-var=bucket_name=example-project-hub-prod-1-artifacts",
			"-var=converter_image=us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0",
			"-var=enable_warehouse=true",
			"-var=project_number=123456789012",
			"-var=warehouse_location=US",
			"-var=pricing_snapshots_dir=" + dir,
		}
		cmd := exec.Command(tfBin, args...)
		cmd.Dir = moduleDir
		cmd.Stdin = strings.NewReader(expr + "\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		t0 := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatalf("terraform console (N=%d) failed: %v\nstderr:\n%s\nstdout:\n%s", n, err, stderr.String(), stdout.String())
		}
		elapsed := time.Since(t0)

		var quoted string
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &quoted); err != nil {
			t.Fatalf("unquote terraform console output (N=%d): %v\nraw: %s", n, err, stdout.String())
		}
		var m scaleMetrics
		if err := json.Unmarshal([]byte(quoted), &m); err != nil {
			t.Fatalf("unmarshal scale metrics (N=%d): %v\nraw: %s", n, err, quoted)
		}
		return m, elapsed
	}

	counts := []int{1, 6, 12}
	durations := make(map[int]time.Duration, len(counts))
	for _, n := range counts {
		m, d := evalScale(n)
		durations[n] = d
		if m.SnapshotCount != n {
			t.Errorf("N=%d: got snapshot_count=%d", n, m.SnapshotCount)
		}
		for name, sz := range map[string]int{
			"max_prices_chars":     m.MaxPricesChars,
			"max_aliases_chars":    m.MaxAliasesChars,
			"max_norm_chars":       m.MaxNormChars,
			"max_unprice_chars":    m.MaxUnpriceChars,
			"union_prices_chars":   m.UnionPricesChars,
			"snapshots_meta_chars": m.SnapshotsMetaChar,
		} {
			if sz >= bigQueryViewQueryLimitChars {
				t.Errorf("N=%d: %s=%d >= BigQuery 256K view limit (%d)", n, name, sz, bigQueryViewQueryLimitChars)
			}
		}
		t.Logf("N=%2d snapshots: render=%v (%.1f ms/snapshot) | max_prices=%d chars | union_prices=%d chars | meta=%d chars (limit %d)",
			n, d.Round(time.Millisecond), float64(d.Milliseconds())/float64(n),
			m.MaxPricesChars, m.UnionPricesChars, m.SnapshotsMetaChar, bigQueryViewQueryLimitChars)
	}

	// Verify linear scaling (no superlinear blowup from N=1 -> N=6 -> N=12).
	// Compare the marginal per-snapshot cost in [6..12] against [1..6], and
	// confirm total N=12 time stays below 12 * N=1 (since N=1 includes fixed
	// Terraform startup overhead).
	marginal1to6 := float64((durations[6] - durations[1]).Milliseconds()) / 5.0
	marginal6to12 := float64((durations[12] - durations[6]).Milliseconds()) / 6.0
	t.Logf("marginal render time: [1..6]=%.1f ms/snap, [6..12]=%.1f ms/snap (ratio=%.2fx)",
		marginal1to6, marginal6to12, marginal6to12/max(marginal1to6, 1.0))
	if marginal1to6 > 0 && marginal6to12 > 2.0*marginal1to6 {
		t.Errorf("superlinear render growth: marginal [6..12]=%.1f ms/snap > 2.0x marginal [1..6]=%.1f ms/snap", marginal6to12, marginal1to6)
	}
	if durations[12] > 12*durations[1] {
		t.Errorf("N=12 render (%v) exceeded 12x N=1 (%v)", durations[12], 12*durations[1])
	}
}
