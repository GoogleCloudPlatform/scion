package gen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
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
	if _, ok := byKey[rowKey{"gpt-4o-realtime-preview", "default", 0}]; ok {
		t.Error("realtime model gpt-4o-realtime-preview should be excluded")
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

func TestGenerate_ReAddedTierAndNewTierStartAtTransition(t *testing.T) {
	// (a) Drop -> re-add priority tier across 3 generations + (b) add 200k tier
	// on an existing model in gen 2 (must NOT backdate to 1970).
	gen1JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05,
			"input_cost_per_token_priority": 5e-06,
			"output_cost_per_token_priority": 2.5e-05
		}
	}`)
	gen2JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05,
			"input_cost_per_token_above_200k_tokens": 6e-06,
			"output_cost_per_token_above_200k_tokens": 2.25e-05
		}
	}`)
	gen3JSON := []byte(`{
		"claude-opus-4-6": {
			"litellm_provider": "anthropic",
			"mode": "chat",
			"input_cost_per_token": 3e-06,
			"output_cost_per_token": 1.5e-05,
			"input_cost_per_token_above_200k_tokens": 6e-06,
			"output_cost_per_token_above_200k_tokens": 2.25e-05,
			"input_cost_per_token_priority": 5.5e-06,
			"output_cost_per_token_priority": 2.75e-05
		}
	}`)

	c1, err := Generate(gen1JSON, Options{
		CommitSHA:   "1111111111111111111111111111111111111111",
		RetrievedAt: "2026-12-01",
	})
	if err != nil {
		t.Fatalf("Generate gen1: %v", err)
	}
	c2, err := Generate(gen2JSON, Options{
		CommitSHA:   "2222222222222222222222222222222222222222",
		RetrievedAt: "2026-12-05",
		Previous:    c1,
	})
	if err != nil {
		t.Fatalf("Generate gen2: %v", err)
	}
	c3, err := Generate(gen3JSON, Options{
		CommitSHA:   "3333333333333333333333333333333333333333",
		RetrievedAt: "2026-12-10",
		Previous:    c2,
	})
	if err != nil {
		t.Fatalf("Generate gen3 (re-added priority tier): %v", err)
	}

	res, err := pricing.NewResolver(c3)
	if err != nil {
		t.Fatalf("NewResolver(c3): %v", err)
	}

	d1 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	ctx300k := int64(300_000)

	// (a) Inside the drop->re-add gap (2026-12-07): priority returns not_found.
	inGap := res.Lookup(pricing.LookupRequest{
		Model:       "claude-opus-4-6",
		ServiceTier: pricing.ServiceTierPriority,
		At:          time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
	})
	if inGap.Status != pricing.LookupStatusNotFound {
		t.Fatalf("priority inside gap = %+v, want not_found", inGap)
	}
	// At D2: re-added priority row starts at D2 with new rate 5.5.
	reAdded := res.Lookup(pricing.LookupRequest{
		Model:       "claude-opus-4-6",
		ServiceTier: pricing.ServiceTierPriority,
		At:          d2,
	})
	if reAdded.Status != pricing.LookupStatusMatched || reAdded.Row.InputPer1M != "5.5" || reAdded.Row.EffectiveFrom != "2026-12-10T00:00:00Z" {
		t.Fatalf("re-added priority at D2 = %+v, want input=5.5 effective_from=2026-12-10T00:00:00Z", reAdded)
	}

	// (b) New 200k tier added in gen2 starts at D1 (NOT 1970):
	// Before D1, 300k context matches base row (3); at D1, matches 200k tier (6).
	beforeD1 := res.Lookup(pricing.LookupRequest{
		Model:             "claude-opus-4-6",
		ContextInputTotal: &ctx300k,
		At:                d1.Add(-time.Second),
	})
	if beforeD1.Status != pricing.LookupStatusMatched || beforeD1.Row.InputPer1M != "3" || beforeD1.Row.ContextTierThresholdTokens != 0 {
		t.Fatalf("300k before D1 = %+v, want base tier input=3", beforeD1)
	}
	atD1 := res.Lookup(pricing.LookupRequest{
		Model:             "claude-opus-4-6",
		ContextInputTotal: &ctx300k,
		At:                d1,
	})
	if atD1.Status != pricing.LookupStatusMatched || atD1.Row.InputPer1M != "6" || atD1.Row.ContextTierThresholdTokens != 200000 {
		t.Fatalf("300k at D1 = %+v, want 200k tier input=6", atD1)
	}
}

// TestGenerate_MergePiecewiseEqualityProperty enforces the piecewise-equality
// invariant over randomized multi-snapshot sequences:
//
// Over every snapshot k's validity window [D_k, D_{k+1}), lookups against the
// merged catalog equal lookups against the standalone catalog of snapshot k,
// with the sole documented exception that a model absent entirely from snapshot
// k stays open with its last known snapshot's prices until it reappears.
func TestGenerate_MergePiecewiseEqualityProperty(t *testing.T) {
	iters := 50
	if raw := os.Getenv("PRICING_PROP_ITERS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			iters = n
		}
	}

	rng := rand.New(rand.NewSource(20261202))

	type modelSpec struct {
		canonical string
		rawKey    string
		provider  string
	}
	pool := []modelSpec{
		{canonical: "claude-opus-4-6", rawKey: "claude-opus-4-6", provider: "anthropic"},
		{canonical: "gpt-5.4", rawKey: "gpt-5.4", provider: "openai"},
		{canonical: "gemini-2.5-pro", rawKey: "gemini/gemini-2.5-pro", provider: "gemini"},
		{canonical: "grok-4.6", rawKey: "xai/grok-4.6", provider: "xai"},
	}

	rates := []float64{1e-06, 2e-06, 3e-06, 5e-06, 1e-05}
	tiers := []string{pricing.ServiceTierDefault, pricing.ServiceTierPriority, pricing.ServiceTierFlex}
	ctx50k := int64(50_000)
	ctx250k := int64(250_000)
	contexts := []*int64{nil, &ctx50k, &ctx250k}

	for iter := 0; iter < iters; iter++ {
		numSnaps := 3 + rng.Intn(4) // 3..6 snapshots
		baseDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		snapDates := make([]time.Time, numSnaps)
		snapJSONs := make([][]byte, numSnaps)
		snapModels := make([]map[string]bool, numSnaps)
		standalones := make([]*pricing.Catalog, numSnaps)
		standaloneResolvers := make([]*pricing.Resolver, numSnaps)

		var merged *pricing.Catalog

		for k := 0; k < numSnaps; k++ {
			snapDates[k] = baseDate.AddDate(0, 0, k*10+1)
			dateStr := snapDates[k].Format("2006-01-02")
			sha := fmt.Sprintf("%040x", iter*100+k+1)

			doc := make(map[string]map[string]any)
			present := make(map[string]bool)

			for _, m := range pool {
				// 70% chance model is present in snapshot k (ensure at least one model in k==0).
				if rng.Intn(10) >= 7 {
					continue
				}
				present[m.canonical] = true
				inRate := rates[rng.Intn(len(rates))]
				outRate := inRate * 4
				entry := map[string]any{
					"litellm_provider":      m.provider,
					"mode":                  "chat",
					"input_cost_per_token":  inRate,
					"output_cost_per_token": outRate,
				}
				// Optional cache rates (nil <-> non-nil flips across snapshots).
				if rng.Intn(2) == 0 {
					entry["cache_read_input_token_cost"] = inRate * 0.1
				}
				if rng.Intn(2) == 0 {
					entry["cache_creation_input_token_cost"] = inRate * 1.25
				}
				if rng.Intn(2) == 0 {
					entry["cache_creation_input_token_cost_above_1hr"] = inRate * 2
				}
				// Optional 200k context tier.
				if rng.Intn(2) == 0 {
					entry["input_cost_per_token_above_200k_tokens"] = inRate * 2
					entry["output_cost_per_token_above_200k_tokens"] = outRate * 2
					if rng.Intn(2) == 0 {
						entry["cache_read_input_token_cost_above_200k_tokens"] = inRate * 0.2
					}
				}
				// Optional priority tier (with optional 200k).
				if rng.Intn(2) == 0 {
					entry["input_cost_per_token_priority"] = inRate * 1.5
					entry["output_cost_per_token_priority"] = outRate * 1.5
					if rng.Intn(2) == 0 {
						entry["input_cost_per_token_above_200k_tokens_priority"] = inRate * 3
						entry["output_cost_per_token_above_200k_tokens_priority"] = outRate * 3
					}
				}
				// Optional flex tier (with optional 200k).
				if rng.Intn(2) == 0 {
					entry["input_cost_per_token_flex"] = inRate * 0.5
					entry["output_cost_per_token_flex"] = outRate * 0.5
					if rng.Intn(2) == 0 {
						entry["input_cost_per_token_above_200k_tokens_flex"] = inRate
						entry["output_cost_per_token_above_200k_tokens_flex"] = outRate
					}
				}
				doc[m.rawKey] = entry

				// Optional [1m] alias key flapping across snapshots.
				if rng.Intn(3) == 0 {
					doc[m.rawKey+"[1m]"] = map[string]any{
						"litellm_provider":      m.provider,
						"mode":                  "chat",
						"input_cost_per_token":  inRate * 9,
						"output_cost_per_token": outRate * 9,
					}
				}
			}

			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("iter %d snap %d marshal: %v", iter, k, err)
			}
			snapJSONs[k] = raw
			snapModels[k] = present

			sa, err := Generate(raw, Options{CommitSHA: sha, RetrievedAt: dateStr})
			if err != nil {
				t.Fatalf("iter %d snap %d standalone Generate: %v", iter, k, err)
			}
			standalones[k] = sa
			saRes, err := pricing.NewResolver(sa)
			if err != nil {
				t.Fatalf("iter %d snap %d standalone NewResolver: %v", iter, k, err)
			}
			standaloneResolvers[k] = saRes

			merged, err = Generate(raw, Options{
				CommitSHA:   sha,
				RetrievedAt: dateStr,
				Previous:    merged,
			})
			if err != nil {
				t.Fatalf("iter %d snap %d merged Generate: %v", iter, k, err)
			}
		}

		if err := merged.Validate(); err != nil {
			t.Fatalf("iter %d merged Validate failed: %v", iter, err)
		}

		// Idempotency: re-merging the last snapshot must be byte-identical.
		lastIdx := numSnaps - 1
		lastDateStr := snapDates[lastIdx].Format("2006-01-02")
		lastSHA := fmt.Sprintf("%040x", iter*100+lastIdx+1)
		b1, err := MarshalCatalog(merged)
		if err != nil {
			t.Fatalf("iter %d MarshalCatalog 1: %v", iter, err)
		}
		reMerged, err := Generate(snapJSONs[lastIdx], Options{
			CommitSHA:   lastSHA,
			RetrievedAt: lastDateStr,
			Previous:    merged,
		})
		if err != nil {
			t.Fatalf("iter %d idempotent re-merge: %v", iter, err)
		}
		b2, err := MarshalCatalog(reMerged)
		if err != nil {
			t.Fatalf("iter %d MarshalCatalog 2: %v", iter, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("iter %d idempotent re-merge produced different bytes", iter)
		}

		mergedRes, err := pricing.NewResolver(merged)
		if err != nil {
			t.Fatalf("iter %d merged NewResolver: %v", iter, err)
		}

		// Verify piecewise-equality over every snapshot k's window [D_k, D_{k+1}).
		for k := 0; k < numSnaps; k++ {
			var sampleTimes []time.Time
			if k == 0 {
				// Initial snapshot starts at 1970-01-01.
				sampleTimes = append(sampleTimes,
					time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC),
					snapDates[0],
					snapDates[1].Add(-time.Second),
				)
			} else if k < numSnaps-1 {
				mid := snapDates[k].Add(snapDates[k+1].Sub(snapDates[k]) / 2)
				sampleTimes = append(sampleTimes,
					snapDates[k],
					mid,
					snapDates[k+1].Add(-time.Second),
				)
			} else {
				sampleTimes = append(sampleTimes,
					snapDates[k],
					snapDates[k].Add(24*time.Hour),
				)
			}

			for _, ts := range sampleTimes {
				for _, m := range pool {
					// Determine which standalone snapshot governs model m at window k.
					expectedSnap := -1
					for j := k; j >= 0; j-- {
						if snapModels[j][m.canonical] {
							expectedSnap = j
							break
						}
					}
					for _, tier := range tiers {
						for _, ctxTok := range contexts {
							req := pricing.LookupRequest{
								Model:             m.canonical,
								ServiceTier:       tier,
								ContextInputTotal: ctxTok,
								At:                ts,
							}
							got := mergedRes.Lookup(req)
							if expectedSnap == -1 {
								if got.Status != pricing.LookupStatusNotFound {
									t.Fatalf("iter %d k=%d ts=%s model=%s tier=%s ctx=%v: got %s, want not_found",
										iter, k, ts.Format(time.RFC3339), m.canonical, tier, ctxTok, got.Status)
								}
								continue
							}
							want := standaloneResolvers[expectedSnap].Lookup(req)
							if !lookupResultsRateEqual(got, want) {
								t.Fatalf("iter %d k=%d (expectedSnap=%d) ts=%s model=%s tier=%s ctx=%v:\n  got:  status=%s row=%+v\n  want: status=%s row=%+v",
									iter, k, expectedSnap, ts.Format(time.RFC3339), m.canonical, tier, ctxTok,
									got.Status, got.Row, want.Status, want.Row)
							}
						}
					}
				}
			}
		}
	}
}

func lookupResultsRateEqual(a, b pricing.LookupResult) bool {
	if a.Status != b.Status {
		return false
	}
	if a.Status != pricing.LookupStatusMatched {
		return true
	}
	if a.Row == nil || b.Row == nil {
		return a.Row == b.Row
	}
	return a.CanonicalModel == b.CanonicalModel &&
		a.Row.ModelKey == b.Row.ModelKey &&
		a.Row.Provider == b.Row.Provider &&
		a.Row.ServiceTier == b.Row.ServiceTier &&
		a.Row.ContextTierThresholdTokens == b.Row.ContextTierThresholdTokens &&
		priceRowRatesEqual(*a.Row, *b.Row)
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
