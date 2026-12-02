package gen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

func TestGenerate_SyntheticFixture(t *testing.T) {
	fixturePath := filepath.Join("testdata", "litellm_subset.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	opts := Options{
		CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
		RetrievedAt: "2026-12-02",
	}

	cat, err := Generate(raw, opts)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if cat.SchemaVersion != pricing.CatalogSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", cat.SchemaVersion, pricing.CatalogSchemaVersion)
	}
	if cat.Source.CommitSHA != opts.CommitSHA {
		t.Errorf("source.commit_sha = %q, want %q", cat.Source.CommitSHA, opts.CommitSHA)
	}
	if cat.Source.RetrievedAt != opts.RetrievedAt {
		t.Errorf("source.retrieved_at = %q, want %q", cat.Source.RetrievedAt, opts.RetrievedAt)
	}
	if cat.Source.License != "MIT" {
		t.Errorf("source.license = %q, want MIT", cat.Source.License)
	}

	// Build lookup index over generated rows.
	type rowKey struct {
		model     string
		tier      string
		threshold int64
	}
	byKey := make(map[rowKey]pricing.PriceRow, len(cat.Prices))
	for _, r := range cat.Prices {
		k := rowKey{model: r.ModelKey, tier: r.ServiceTier, threshold: r.ContextTierThresholdTokens}
		if _, dup := byKey[k]; dup {
			t.Errorf("duplicate row key %+v", k)
		}
		byKey[k] = r

		// Resellers and non-interactive tiers must never appear.
		if r.Provider == "bedrock" || r.Provider == "azure" || r.Provider == "vertex_ai-anthropic_models" {
			t.Errorf("excluded provider %q leaked into catalog for %q", r.Provider, r.ModelKey)
		}
		if r.ServiceTier == "batches" || r.ServiceTier == "ultrafast" {
			t.Errorf("dropped service tier %q leaked into catalog for %q", r.ServiceTier, r.ModelKey)
		}
	}

	// 1. Bare claude-opus-4-6 wins over [1m] key, and [1m] becomes an alias.
	opus, ok := byKey[rowKey{"claude-opus-4-6", "default", 0}]
	if !ok {
		t.Fatal("missing claude-opus-4-6 default row")
	}
	if opus.InputPer1M != "5" || opus.OutputPer1M != "25" {
		t.Errorf("claude-opus-4-6 in/out = %s/%s, want 5/25", opus.InputPer1M, opus.OutputPer1M)
	}
	if opus.CacheReadPer1M == nil || *opus.CacheReadPer1M != "0.5" {
		t.Errorf("claude-opus-4-6 cache_read = %v, want 0.5", opus.CacheReadPer1M)
	}
	if opus.CacheWrite5mPer1M == nil || *opus.CacheWrite5mPer1M != "6.25" {
		t.Errorf("claude-opus-4-6 cache_write_5m = %v, want 6.25", opus.CacheWrite5mPer1M)
	}
	if opus.CacheWrite1hPer1M == nil || *opus.CacheWrite1hPer1M != "10" {
		t.Errorf("claude-opus-4-6 cache_write_1h = %v, want 10", opus.CacheWrite1hPer1M)
	}
	if got := cat.ModelAliases["claude-opus-4-6[1m]"]; got != "claude-opus-4-6" {
		t.Errorf("alias claude-opus-4-6[1m] = %q, want claude-opus-4-6", got)
	}
	if got := cat.ModelAliases["claude-opus-4.6"]; got != "claude-opus-4-6" {
		t.Errorf("alias claude-opus-4.6 = %q, want claude-opus-4-6", got)
	}

	// 2. Context-tier + 1h cache write above 100k on claude-haiku-5-5.
	haiku100k, ok := byKey[rowKey{"claude-haiku-5-5", "default", 100000}]
	if !ok {
		t.Fatal("missing claude-haiku-5-5 100k context tier row")
	}
	if haiku100k.InputPer1M != "0.5" || haiku100k.OutputPer1M != "2.5" {
		t.Errorf("claude-haiku-5-5 100k in/out = %s/%s, want 0.5/2.5", haiku100k.InputPer1M, haiku100k.OutputPer1M)
	}
	if haiku100k.CacheWrite5mPer1M == nil || *haiku100k.CacheWrite5mPer1M != "0.625" {
		t.Errorf("claude-haiku-5-5 100k cache_write_5m = %v, want 0.625", haiku100k.CacheWrite5mPer1M)
	}
	if haiku100k.CacheWrite1hPer1M == nil || *haiku100k.CacheWrite1hPer1M != "1" {
		t.Errorf("claude-haiku-5-5 100k cache_write_1h = %v, want 1", haiku100k.CacheWrite1hPer1M)
	}

	// 3. First-party provider precedence: gemini beats vertex_ai for gemini-2.5-pro,
	// while vertex_ai still supplies gemini-2.0-flash.
	g25, ok := byKey[rowKey{"gemini-2.5-pro", "default", 0}]
	if !ok {
		t.Fatal("missing gemini-2.5-pro default row")
	}
	if g25.Provider != "gemini" || g25.InputPer1M != "1.25" {
		t.Errorf("gemini-2.5-pro provider/input = %s/%s, want gemini/1.25", g25.Provider, g25.InputPer1M)
	}
	g20, ok := byKey[rowKey{"gemini-2.0-flash", "default", 0}]
	if !ok {
		t.Fatal("missing vertex_ai fallback gemini-2.0-flash row")
	}
	if g20.Provider != "vertex_ai" || g20.InputPer1M != "0.1" {
		t.Errorf("gemini-2.0-flash provider/input = %s/%s, want vertex_ai/0.1", g20.Provider, g20.InputPer1M)
	}
	// NO derived cache prices when LiteLLM omits them.
	if g20.CacheReadPer1M != nil || g20.CacheWrite5mPer1M != nil || g20.CacheWrite1hPer1M != nil {
		t.Errorf("gemini-2.0-flash must have nil cache rates, got read=%v w5m=%v w1h=%v",
			g20.CacheReadPer1M, g20.CacheWrite5mPer1M, g20.CacheWrite1hPer1M)
	}

	// 3b. vertex_ai-language-models supplies Vertex-only Gemini previews (lower precedence).
	g25Prev, ok := byKey[rowKey{"gemini-2.5-flash-preview-09-2025", "default", 0}]
	if !ok {
		t.Fatal("missing vertex_ai-language-models gemini-2.5-flash-preview-09-2025 row")
	}
	if g25Prev.Provider != "vertex_ai" || g25Prev.InputPer1M != "0.3" || g25Prev.OutputPer1M != "2.5" {
		t.Errorf("gemini-2.5-flash-preview-09-2025 = (%s, %s/%s), want (vertex_ai, 0.3/2.5)",
			g25Prev.Provider, g25Prev.InputPer1M, g25Prev.OutputPer1M)
	}

	// 4. OpenAI service tiers (priority, flex) + context tier (272k), excluding ft: and image.
	if _, ok := byKey[rowKey{"gpt-5.4", "priority", 0}]; !ok {
		t.Error("missing gpt-5.4 priority tier row")
	}
	if _, ok := byKey[rowKey{"gpt-5.4", "flex", 0}]; !ok {
		t.Error("missing gpt-5.4 flex tier row")
	}
	if _, ok := byKey[rowKey{"gpt-5.4", "default", 272000}]; !ok {
		t.Error("missing gpt-5.4 272k context tier row")
	}
	if _, ok := byKey[rowKey{"ft:gpt-4.1-2025-04-14", "default", 0}]; ok {
		t.Error("fine-tuned model ft:gpt-4.1-2025-04-14 should be excluded")
	}
	if _, ok := byKey[rowKey{"gpt-image-1", "default", 0}]; ok {
		t.Error("image model gpt-image-1 should be excluded")
	}

	// 5. xAI grok, Meta muse, and Antigravity effort aliases.
	if _, ok := byKey[rowKey{"grok-4.6", "default", 200000}]; !ok {
		t.Error("missing grok-4.6 200k context tier row")
	}
	if _, ok := byKey[rowKey{"muse-spark-1.2", "default", 0}]; !ok {
		t.Error("missing muse-spark-1.2 row")
	}
	if got := cat.ModelAliases["gemini-4-neon-medium"]; got != "gemini-4-neon" {
		t.Errorf("alias gemini-4-neon-medium = %q, want gemini-4-neon", got)
	}

	// 6. Determinism: regenerating produces byte-for-byte identical JSON.
	out1, err := MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog 1: %v", err)
	}
	cat2, err := Generate(raw, opts)
	if err != nil {
		t.Fatalf("Generate 2: %v", err)
	}
	out2, err := MarshalCatalog(cat2)
	if err != nil {
		t.Fatalf("MarshalCatalog 2: %v", err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatal("generator output is not deterministic across runs")
	}
}

func TestGenerate_EffectiveDatedHistoryAndIdempotency(t *testing.T) {
	v1JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05
		},
		"gpt-5.4": {
			"litellm_provider": "openai",
			"mode": "chat",
			"input_cost_per_token": 2e-06,
			"output_cost_per_token": 1e-05
		},
		"xai/grok-4.6": {
			"litellm_provider": "xai",
			"mode": "chat",
			"input_cost_per_token": 1e-06,
			"output_cost_per_token": 4e-06
		}
	}`)

	v2JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 2e-06,
			"output_cost_per_token": 1.5e-05
		},
		"gpt-5.4": {
			"litellm_provider": "openai",
			"mode": "chat",
			"input_cost_per_token": 2e-06,
			"output_cost_per_token": 1e-05
		}
	}`)

	catA, err := Generate(v1JSON, Options{
		CommitSHA:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RetrievedAt: "2026-12-02",
	})
	if err != nil {
		t.Fatalf("Generate v1: %v", err)
	}

	// Merge v2 onto v1 with effective transition date D = 2027-01-15T00:00:00Z.
	catB, err := Generate(v2JSON, Options{
		CommitSHA:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		RetrievedAt: "2027-01-15",
		Previous:    catA,
	})
	if err != nil {
		t.Fatalf("Generate v2 with previous: %v", err)
	}

	res, err := pricing.NewResolver(catB)
	if err != nil {
		t.Fatalf("NewResolver(catB): %v", err)
	}

	d := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)

	// Event at D-1s prices claude-opus-4-6 at v1 rate (3).
	before := res.Lookup(pricing.LookupRequest{Model: "claude-opus-4-6", At: d.Add(-time.Second)})
	if before.Status != pricing.LookupStatusMatched || before.Row.InputPer1M != "3" {
		t.Fatalf("D-1s lookup = %+v, want input=3", before)
	}
	// Event at D prices claude-opus-4-6 at v2 rate (2).
	atD := res.Lookup(pricing.LookupRequest{Model: "claude-opus-4-6", At: d})
	if atD.Status != pricing.LookupStatusMatched || atD.Row.InputPer1M != "2" {
		t.Fatalf("D lookup = %+v, want input=2", atD)
	}

	// Unchanged gpt-5.4 row is identical in A and B (same effective_from, open).
	gptA := findRows(catA, "gpt-5.4")
	gptB := findRows(catB, "gpt-5.4")
	if len(gptA) != 1 || len(gptB) != 1 || gptA[0].EffectiveFrom != gptB[0].EffectiveFrom || gptB[0].EffectiveTo != nil {
		t.Fatalf("gpt-5.4 rows changed unexpectedly: A=%+v B=%+v", gptA, gptB)
	}

	// Model dropped by LiteLLM (grok-4.6) stays open in B.
	grokB := findRows(catB, "grok-4.6")
	if len(grokB) != 1 || grokB[0].EffectiveTo != nil {
		t.Fatalf("dropped grok-4.6 should stay open, got %+v", grokB)
	}

	// Idempotent regeneration: re-running v2 against catB yields byte-identical JSON.
	bytesB1, err := MarshalCatalog(catB)
	if err != nil {
		t.Fatalf("MarshalCatalog(catB): %v", err)
	}
	catB2, err := Generate(v2JSON, Options{
		CommitSHA:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		RetrievedAt: "2027-01-15",
		Previous:    catB,
	})
	if err != nil {
		t.Fatalf("Generate v2 idempotent: %v", err)
	}
	bytesB2, err := MarshalCatalog(catB2)
	if err != nil {
		t.Fatalf("MarshalCatalog(catB2): %v", err)
	}
	if !bytes.Equal(bytesB1, bytesB2) {
		t.Fatal("idempotent regeneration against previous catalog produced different bytes")
	}
}

func TestGenerate_FailsOnIncompleteTierRatePair(t *testing.T) {
	badJSON := []byte(`{
		"gpt-5.4": {
			"litellm_provider": "openai",
			"mode": "chat",
			"input_cost_per_token": 2.5e-06,
			"output_cost_per_token": 1.5e-05,
			"input_cost_per_token_above_272k_tokens": 5e-06
		}
	}`)

	_, err := Generate(badJSON, Options{
		CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
		RetrievedAt: "2026-12-02",
	})
	if err == nil || !strings.Contains(err.Error(), "incomplete rate pair") {
		t.Fatalf("expected incomplete rate pair error, got %v", err)
	}
}

func TestGenerate_DroppedTierClosedWhileWholeModelStaysOpen(t *testing.T) {
	v1JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05,
			"input_cost_per_token_above_200k_tokens": 6e-06,
			"output_cost_per_token_above_200k_tokens": 2.25e-05,
			"input_cost_per_token_priority": 5e-06,
			"output_cost_per_token_priority": 2.5e-05
		},
		"xai/grok-4.6": {
			"litellm_provider": "xai",
			"mode": "chat",
			"input_cost_per_token": 1e-06,
			"output_cost_per_token": 4e-06
		}
	}`)

	// v2 keeps claude-opus-4-6 base only (dropping _above_200k and _priority)
	// and drops grok-4.6 completely.
	v2JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05
		}
	}`)

	catA, err := Generate(v1JSON, Options{
		CommitSHA:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RetrievedAt: "2026-12-02",
	})
	if err != nil {
		t.Fatalf("Generate v1: %v", err)
	}

	catB, err := Generate(v2JSON, Options{
		CommitSHA:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		RetrievedAt: "2027-01-15",
		Previous:    catA,
	})
	if err != nil {
		t.Fatalf("Generate v2: %v", err)
	}

	res, err := pricing.NewResolver(catB)
	if err != nil {
		t.Fatalf("NewResolver(catB): %v", err)
	}

	d := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	ctx300k := int64(300_000)

	// Before D: 300k lookup returns old 200k row ($6).
	before := res.Lookup(pricing.LookupRequest{
		Model:             "claude-opus-4-6",
		ContextInputTotal: &ctx300k,
		At:                d.Add(-time.Second),
	})
	if before.Status != pricing.LookupStatusMatched || before.Row.InputPer1M != "6" || before.Row.ContextTierThresholdTokens != 200000 {
		t.Fatalf("before D 300k = %+v, want input=6 threshold=200000", before)
	}

	// At and after D: 300k lookup returns base row ($3) because 200k tier was closed.
	for _, ts := range []time.Time{d, d.Add(30 * 24 * time.Hour)} {
		after := res.Lookup(pricing.LookupRequest{
			Model:             "claude-opus-4-6",
			ContextInputTotal: &ctx300k,
			At:                ts,
		})
		if after.Status != pricing.LookupStatusMatched || after.Row.InputPer1M != "3" || after.Row.ContextTierThresholdTokens != 0 {
			t.Fatalf("at/after D (%s) 300k = %+v, want input=3 threshold=0", ts, after)
		}
	}

	// At and after D: dropped priority tier returns not_found.
	prioAfter := res.Lookup(pricing.LookupRequest{
		Model:       "claude-opus-4-6",
		ServiceTier: pricing.ServiceTierPriority,
		At:          d,
	})
	if prioAfter.Status != pricing.LookupStatusNotFound {
		t.Fatalf("at D priority = %+v, want not_found", prioAfter)
	}

	// Whole-model-absent grok-4.6 stays open.
	grokRows := findRows(catB, "grok-4.6")
	if len(grokRows) != 1 || grokRows[0].EffectiveTo != nil {
		t.Fatalf("whole-model-absent grok-4.6 should stay open, got %+v", grokRows)
	}

	// Idempotent re-run against merged result is byte-identical.
	bytesB1, err := MarshalCatalog(catB)
	if err != nil {
		t.Fatalf("MarshalCatalog(catB): %v", err)
	}
	catB2, err := Generate(v2JSON, Options{
		CommitSHA:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		RetrievedAt: "2027-01-15",
		Previous:    catB,
	})
	if err != nil {
		t.Fatalf("Generate v2 idempotent: %v", err)
	}
	bytesB2, err := MarshalCatalog(catB2)
	if err != nil {
		t.Fatalf("MarshalCatalog(catB2): %v", err)
	}
	if !bytes.Equal(bytesB1, bytesB2) {
		t.Fatal("idempotent re-run after tier drop produced different bytes")
	}
}

func findRows(cat *pricing.Catalog, model string) []pricing.PriceRow {
	var out []pricing.PriceRow
	for _, r := range cat.Prices {
		if r.ModelKey == model {
			out = append(out, r)
		}
	}
	return out
}
