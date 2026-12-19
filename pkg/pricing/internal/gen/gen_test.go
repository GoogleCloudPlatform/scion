package gen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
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
		CommitSHA:     "0123456789abcdef0123456789abcdef01234567",
		RetrievedAt:   "2026-12-02",
		EffectiveDate: "2026-12-02",
	}

	snap, err := Generate(raw, opts)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	if snap.SchemaVersion != pricing.CatalogSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", snap.SchemaVersion, pricing.CatalogSchemaVersion)
	}
	if snap.EffectiveDate != "2026-12-02" {
		t.Errorf("effective_date = %q, want 2026-12-02", snap.EffectiveDate)
	}
	if snap.Source.CommitSHA != opts.CommitSHA || snap.Source.RetrievedAt != opts.RetrievedAt || snap.Source.License != "MIT" {
		t.Errorf("unexpected source header: %+v", snap.Source)
	}

	type rowKey struct {
		model     string
		tier      string
		threshold int64
	}
	byKey := make(map[rowKey]pricing.PriceRow, len(snap.Prices))
	for _, r := range snap.Prices {
		k := rowKey{model: r.ModelKey, tier: r.ServiceTier, threshold: r.ContextTierThresholdTokens}
		if _, dup := byKey[k]; dup {
			t.Errorf("duplicate row key %+v", k)
		}
		byKey[k] = r

		if r.Provider == "bedrock" || r.Provider == "azure" || r.Provider == "vertex_ai-anthropic_models" {
			t.Errorf("excluded provider %q leaked into snapshot for %q", r.Provider, r.ModelKey)
		}
		if r.ServiceTier == "batches" || r.ServiceTier == "ultrafast" {
			t.Errorf("dropped service tier %q leaked into snapshot for %q", r.ServiceTier, r.ModelKey)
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
	if got := snap.ModelAliases["claude-opus-4-6[1m]"]; got != "claude-opus-4-6" {
		t.Errorf("alias claude-opus-4-6[1m] = %q, want claude-opus-4-6", got)
	}
	if got := snap.ModelAliases["claude-opus-4.6"]; got != "claude-opus-4-6" {
		t.Errorf("alias claude-opus-4.6 = %q, want claude-opus-4-6", got)
	}
	// rev4 O4: dated Claude key must NOT emit a dot-versioned alias.
	if _, badAlias := snap.ModelAliases["claude-opus-4.20250514"]; badAlias {
		t.Errorf("dated key claude-opus-4-20250514 must not emit alias claude-opus-4.20250514")
	}
	// Dated Claude key emits its Vertex AI @YYYYMMDD alias.
	if got := snap.ModelAliases["claude-opus-4@20250514"]; got != "claude-opus-4-20250514" {
		t.Errorf("alias claude-opus-4@20250514 = %q, want claude-opus-4-20250514", got)
	}

	// 2. Context-tier + 1h cache write above 100k on claude-haiku-5-5.
	haiku100k, ok := byKey[rowKey{"claude-haiku-5-5", "default", 100000}]
	if !ok {
		t.Fatal("missing claude-haiku-5-5 100k context tier row")
	}
	if haiku100k.InputPer1M != "0.5" || haiku100k.OutputPer1M != "2.5" ||
		haiku100k.CacheWrite5mPer1M == nil || *haiku100k.CacheWrite5mPer1M != "0.625" ||
		haiku100k.CacheWrite1hPer1M == nil || *haiku100k.CacheWrite1hPer1M != "1" {
		t.Errorf("unexpected claude-haiku-5-5 100k row: %+v", haiku100k)
	}

	// 3. First-party provider precedence: gemini > vertex_ai > vertex_ai-language-models.
	if g25, ok := byKey[rowKey{"gemini-2.5-pro", "default", 0}]; !ok || g25.Provider != "gemini" || g25.InputPer1M != "1.25" {
		t.Errorf("gemini-2.5-pro = (%v, %+v), want gemini/1.25", ok, g25)
	}
	if g20, ok := byKey[rowKey{"gemini-2.0-flash", "default", 0}]; !ok || g20.Provider != "vertex_ai" || g20.InputPer1M != "0.1" {
		t.Errorf("gemini-2.0-flash = (%v, %+v), want vertex_ai/0.1", ok, g20)
	} else if g20.CacheReadPer1M != nil || g20.CacheWrite5mPer1M != nil || g20.CacheWrite1hPer1M != nil {
		t.Errorf("gemini-2.0-flash must have nil cache rates")
	}
	if g25Prev, ok := byKey[rowKey{"gemini-2.5-flash-preview-09-2025", "default", 0}]; !ok || g25Prev.Provider != "vertex_ai" || g25Prev.InputPer1M != "0.3" {
		t.Errorf("gemini-2.5-flash-preview-09-2025 = (%v, %+v), want vertex_ai/0.3", ok, g25Prev)
	}

	// 4. OpenAI service tiers + exclusions (ft:, image, realtime).
	if _, ok := byKey[rowKey{"gpt-5.4", "priority", 0}]; !ok {
		t.Error("missing gpt-5.4 priority tier row")
	}
	if _, ok := byKey[rowKey{"gpt-5.4", "flex", 0}]; !ok {
		t.Error("missing gpt-5.4 flex tier row")
	}
	if _, ok := byKey[rowKey{"gpt-5.4", "default", 272000}]; !ok {
		t.Error("missing gpt-5.4 272k context tier row")
	}
	for _, excluded := range []string{"ft:gpt-4.1-2025-04-14", "gpt-image-1", "gpt-4o-realtime-preview"} {
		if _, ok := byKey[rowKey{excluded, "default", 0}]; ok {
			t.Errorf("excluded model %q leaked into snapshot", excluded)
		}
	}

	// 5. xAI grok, Meta muse, and Antigravity effort aliases.
	if _, ok := byKey[rowKey{"grok-4.6", "default", 200000}]; !ok {
		t.Error("missing grok-4.6 200k context tier row")
	}
	if _, ok := byKey[rowKey{"muse-spark-1.2", "default", 0}]; !ok {
		t.Error("missing muse-spark-1.2 row")
	}
	if got := snap.ModelAliases["gemini-4-neon-medium"]; got != "gemini-4-neon" {
		t.Errorf("alias gemini-4-neon-medium = %q, want gemini-4-neon", got)
	}
	if got := snap.ModelAliases["antigravity-model-1466"]; got != "gemini-4-neon" {
		t.Errorf("alias antigravity-model-1466 = %q, want gemini-4-neon", got)
	}
	if got := snap.ModelAliases["gemini 4 neon (medium)"]; got != "gemini-4-neon" {
		t.Errorf("alias gemini 4 neon (medium) = %q, want gemini-4-neon", got)
	}

	// 6. Determinism: regenerating produces byte-for-byte identical JSON.
	out1, err := MarshalSnapshot(snap)
	if err != nil {
		t.Fatalf("MarshalSnapshot 1: %v", err)
	}
	snap2, err := Generate(raw, opts)
	if err != nil {
		t.Fatalf("Generate 2: %v", err)
	}
	out2, err := MarshalSnapshot(snap2)
	if err != nil {
		t.Fatalf("MarshalSnapshot 2: %v", err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatal("generator output is not deterministic across runs")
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

func TestWriteSnapshot_RefusesOverwriteAndOutOfOrderDates(t *testing.T) {
	raw := []byte(`{
		"gpt-5.4": {
			"litellm_provider": "openai",
			"mode": "chat",
			"input_cost_per_token": 2.5e-06,
			"output_cost_per_token": 1.5e-05
		}
	}`)
	dir := t.TempDir()

	s1, err := Generate(raw, Options{CommitSHA: "1111111111111111111111111111111111111111", RetrievedAt: "2026-12-02"})
	if err != nil {
		t.Fatalf("Generate s1: %v", err)
	}
	if _, err := WriteSnapshot(dir, s1); err != nil {
		t.Fatalf("WriteSnapshot s1: %v", err)
	}

	// Same date -> refused (immutable).
	if _, err := WriteSnapshot(dir, s1); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected overwrite refusal, got %v", err)
	}

	// Earlier date -> refused (rev4 O1).
	sEarlier, err := Generate(raw, Options{CommitSHA: "2222222222222222222222222222222222222222", RetrievedAt: "2026-12-01"})
	if err != nil {
		t.Fatalf("Generate sEarlier: %v", err)
	}
	if _, err := WriteSnapshot(dir, sEarlier); err == nil || !strings.Contains(err.Error(), "strictly after") {
		t.Fatalf("expected out-of-order date refusal, got %v", err)
	}

	// Strictly later date -> succeeds and appends to SHA256SUMS.
	sLater, err := Generate(raw, Options{CommitSHA: "3333333333333333333333333333333333333333", RetrievedAt: "2026-12-03"})
	if err != nil {
		t.Fatalf("Generate sLater: %v", err)
	}
	if _, err := WriteSnapshot(dir, sLater); err != nil {
		t.Fatalf("WriteSnapshot sLater: %v", err)
	}

	manifestBytes, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatalf("read SHA256SUMS: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(manifestBytes)), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "  2026-12-02.json") || !strings.HasSuffix(lines[1], "  2026-12-03.json") {
		t.Fatalf("unexpected SHA256SUMS contents:\n%s", string(manifestBytes))
	}

	// Tampering with an existing snapshot file causes the next WriteSnapshot to fail.
	if err := os.WriteFile(filepath.Join(dir, "2026-12-02.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("tamper 2026-12-02.json: %v", err)
	}
	sNext, err := Generate(raw, Options{CommitSHA: "4444444444444444444444444444444444444444", RetrievedAt: "2026-12-04"})
	if err != nil {
		t.Fatalf("Generate sNext: %v", err)
	}
	if _, err := WriteSnapshot(dir, sNext); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error after tampering, got %v", err)
	}
	// Verify no orphan snapshot file was left behind on the tampered tree.
	if _, statErr := os.Stat(filepath.Join(dir, "2026-12-04.json")); !os.IsNotExist(statErr) {
		t.Fatalf("expected no orphan 2026-12-04.json after checksum mismatch, statErr=%v", statErr)
	}
}

// TestGenerate_DerivedHistoryProperty_IndependentOracle verifies derived
// effective-dated history across randomized sequences of 3..6 immutable
// snapshots against a deliberately naive, independent brute-force oracle
// implemented directly over the raw fixture data (without calling gen or
// lookup helpers).
func TestGenerate_DerivedHistoryProperty_IndependentOracle(t *testing.T) {
	iters := 50
	if raw := os.Getenv("PRICING_PROP_ITERS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			iters = n
		}
	}

	rng := rand.New(rand.NewSource(20261202))

	// Brute-force raw model representation owned exclusively by the test oracle.
	type bruteRates struct {
		provider     string
		input        string
		output       string
		cacheRead    *string
		cacheWrite5m *string
		cacheWrite1h *string
	}
	type bruteSnap struct {
		date   time.Time
		models map[string]map[string]map[int64]bruteRates // model -> tier -> threshold -> rates
		alias  map[string]string
	}

	// Helper to format integer micro-USD-per-token (e.g. 2500 -> "2.5" per 1M) independently.
	// Using integer tenths of a dollar per 1M (e.g. 10 -> "1", 25 -> "2.5") avoids float math completely.
	rateChoices := []struct {
		perTokenJSON string
		per1MExact   string
	}{
		{"1e-06", "1"},
		{"2e-06", "2"},
		{"2.5e-06", "2.5"},
		{"3e-06", "3"},
		{"5e-06", "5"},
	}
	cacheReadChoices := []struct {
		perTokenJSON string
		per1MExact   string
	}{
		{"1e-07", "0.1"},
		{"2.5e-07", "0.25"},
		{"5e-07", "0.5"},
	}
	cache5mChoices := []struct {
		perTokenJSON string
		per1MExact   string
	}{
		{"1.25e-06", "1.25"},
		{"3.75e-06", "3.75"},
		{"6.25e-06", "6.25"},
	}
	cache1hChoices := []struct {
		perTokenJSON string
		per1MExact   string
	}{
		{"2e-06", "2"},
		{"6e-06", "6"},
		{"1e-05", "10"},
	}

	strPtrCopy := func(s string) *string { return &s }
	strPtrEq := func(a, b *string) bool {
		if a == nil || b == nil {
			return a == b
		}
		return *a == *b
	}

	// Deliberately naive brute-force lookup over bruteSnaps (linear scan).
	bruteLookup := func(snaps []bruteSnap, queryModel, tier string, ctxTok *int64, at time.Time) (bool, string, bruteRates, int64) {
		// 1. Linear scan to pick active snapshot (latest with date <= at, or 0 if before first).
		active := 0
		for i := 0; i < len(snaps); i++ {
			if !at.Before(snaps[i].date) {
				active = i
			}
		}
		// 2. Walk backwards from active on whole-model-absent.
		for idx := active; idx >= 0; idx-- {
			bs := snaps[idx]
			canon := queryModel
			if _, hasReal := bs.models[canon]; !hasReal {
				if target, hasAlias := bs.alias[canon]; hasAlias {
					canon = target
				} else if stripped, ok := strings.CutSuffix(canon, "[1m]"); ok {
					if _, hasReal2 := bs.models[stripped]; hasReal2 {
						canon = stripped
					} else if target2, hasAlias2 := bs.alias[stripped]; hasAlias2 {
						canon = target2
					} else {
						continue
					}
				} else {
					continue
				}
			}
			// Model is present in bs: match ONLY from bs.
			byTier := bs.models[canon]
			// Cross-tier triggered threshold check.
			var maxTriggered int64
			if ctxTok != nil {
				for _, byThresh := range byTier {
					for th := range byThresh {
						if th > 0 && *ctxTok > th && th > maxTriggered {
							maxTriggered = th
						}
					}
				}
			}
			byThresh, ok := byTier[tier]
			if !ok {
				return false, canon, bruteRates{}, 0
			}
			bestTh := int64(-1)
			var best bruteRates
			for th, r := range byThresh {
				if th > 0 && (ctxTok == nil || *ctxTok <= th) {
					continue
				}
				if th > bestTh {
					bestTh = th
					best = r
				}
			}
			if bestTh < 0 || bestTh < maxTriggered {
				return false, canon, bruteRates{}, 0
			}
			return true, canon, best, bestTh
		}
		return false, "", bruteRates{}, 0
	}

	tiers := []string{pricing.ServiceTierDefault, pricing.ServiceTierPriority, pricing.ServiceTierFlex}
	ctx50k := int64(50_000)
	ctx250k := int64(250_000)
	contexts := []*int64{nil, &ctx50k, &ctx250k}

	// Fixed UsageInput tokens with ALL 5 categories non-zero (kills any mutant
	// ignoring CacheRead, CacheWrite5m, or CacheWrite1h).
	tokIn := int64(10_000)
	tokOut := int64(5_000)
	tokCR := int64(4_000)
	tokCW := int64(3_000)   // 2000 5m + 1000 1h
	tokCW1h := int64(1_000) // subset of tokCW

	for iter := 0; iter < iters; iter++ {
		numSnaps := 3 + rng.Intn(4) // 3..6 snapshots
		baseDate := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		snaps := make([]*pricing.Snapshot, numSnaps)
		brutes := make([]bruteSnap, numSnaps)

		for k := 0; k < numSnaps; k++ {
			dt := baseDate.AddDate(0, 0, k*10+1)
			dateStr := dt.Format("2006-01-02")
			sha := fmt.Sprintf("%040x", iter*100+k+1)

			doc := make(map[string]map[string]any)
			bs := bruteSnap{
				date:   dt,
				models: make(map[string]map[string]map[int64]bruteRates),
				alias:  make(map[string]string),
			}

			addModel := func(canon, rawKey, litellmProv, canonProv string) {
				inC := rateChoices[rng.Intn(len(rateChoices))]
				outC := rateChoices[rng.Intn(len(rateChoices))]
				entry := map[string]any{
					"litellm_provider":      litellmProv,
					"mode":                  "chat",
					"input_cost_per_token":  json.Number(inC.perTokenJSON),
					"output_cost_per_token": json.Number(outC.perTokenJSON),
				}
				baseR := bruteRates{provider: canonProv, input: inC.per1MExact, output: outC.per1MExact}
				if rng.Intn(2) == 0 {
					c := cacheReadChoices[rng.Intn(len(cacheReadChoices))]
					entry["cache_read_input_token_cost"] = json.Number(c.perTokenJSON)
					baseR.cacheRead = strPtrCopy(c.per1MExact)
				}
				if rng.Intn(2) == 0 {
					c := cache5mChoices[rng.Intn(len(cache5mChoices))]
					entry["cache_creation_input_token_cost"] = json.Number(c.perTokenJSON)
					baseR.cacheWrite5m = strPtrCopy(c.per1MExact)
				}
				if rng.Intn(2) == 0 {
					c := cache1hChoices[rng.Intn(len(cache1hChoices))]
					entry["cache_creation_input_token_cost_above_1hr"] = json.Number(c.perTokenJSON)
					baseR.cacheWrite1h = strPtrCopy(c.per1MExact)
				}

				byTier := map[string]map[int64]bruteRates{
					pricing.ServiceTierDefault: {0: baseR},
				}

				if rng.Intn(2) == 0 {
					in2 := rateChoices[rng.Intn(len(rateChoices))]
					out2 := rateChoices[rng.Intn(len(rateChoices))]
					entry["input_cost_per_token_above_200k_tokens"] = json.Number(in2.perTokenJSON)
					entry["output_cost_per_token_above_200k_tokens"] = json.Number(out2.perTokenJSON)
					r200 := bruteRates{provider: canonProv, input: in2.per1MExact, output: out2.per1MExact}
					if rng.Intn(2) == 0 {
						c := cacheReadChoices[rng.Intn(len(cacheReadChoices))]
						entry["cache_read_input_token_cost_above_200k_tokens"] = json.Number(c.perTokenJSON)
						r200.cacheRead = strPtrCopy(c.per1MExact)
					}
					byTier[pricing.ServiceTierDefault][200000] = r200
				}

				for _, st := range []string{pricing.ServiceTierPriority, pricing.ServiceTierFlex} {
					if rng.Intn(2) == 0 {
						inS := rateChoices[rng.Intn(len(rateChoices))]
						outS := rateChoices[rng.Intn(len(rateChoices))]
						entry["input_cost_per_token_"+st] = json.Number(inS.perTokenJSON)
						entry["output_cost_per_token_"+st] = json.Number(outS.perTokenJSON)
						byTier[st] = map[int64]bruteRates{
							0: {provider: canonProv, input: inS.per1MExact, output: outS.per1MExact},
						}
						if rng.Intn(2) == 0 {
							inS2 := rateChoices[rng.Intn(len(rateChoices))]
							outS2 := rateChoices[rng.Intn(len(rateChoices))]
							entry["input_cost_per_token_above_200k_tokens_"+st] = json.Number(inS2.perTokenJSON)
							entry["output_cost_per_token_above_200k_tokens_"+st] = json.Number(outS2.perTokenJSON)
							byTier[st][200000] = bruteRates{provider: canonProv, input: inS2.per1MExact, output: outS2.per1MExact}
						}
					}
				}

				doc[rawKey] = entry
				bs.models[canon] = byTier
			}

			// Model 1: claude-haiku-4-5 (70% present) + optional real claude-haiku-4.5 (35% present)
			hasHaikuDash := rng.Intn(10) < 7
			if hasHaikuDash {
				addModel("claude-haiku-4-5", "claude-haiku-4-5", "anthropic", "anthropic")
			}
			hasHaikuDot := rng.Intn(10) < 4
			if hasHaikuDot {
				addModel("claude-haiku-4.5", "claude-haiku-4.5", "anthropic", "anthropic")
			}
			if hasHaikuDash && !hasHaikuDot {
				bs.alias["claude-haiku-4.5"] = "claude-haiku-4-5"
			}

			// Model 2: gemini-2.5-pro (randomly switches between gemini and vertex_ai providers!)
			if rng.Intn(10) < 7 {
				if rng.Intn(2) == 0 {
					addModel("gemini-2.5-pro", "gemini/gemini-2.5-pro", "gemini", "gemini")
				} else {
					addModel("gemini-2.5-pro", "vertex_ai/gemini-2.5-pro", "vertex_ai", "vertex_ai")
				}
			}

			// Model 3: grok-4.6 (70% present)
			if rng.Intn(10) < 7 {
				addModel("grok-4.6", "xai/grok-4.6", "xai", "xai")
			}

			rawBytes, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("iter %d snap %d marshal: %v", iter, k, err)
			}
			snap, err := Generate(rawBytes, Options{
				CommitSHA:     sha,
				RetrievedAt:   dateStr,
				EffectiveDate: dateStr,
			})
			if err != nil {
				t.Fatalf("iter %d snap %d Generate: %v", iter, k, err)
			}
			snaps[k] = snap
			brutes[k] = bs
		}

		res, err := pricing.NewResolver(snaps)
		if err != nil {
			t.Fatalf("iter %d NewResolver: %v", iter, err)
		}

		queryModels := []string{"claude-haiku-4-5", "claude-haiku-4.5", "claude-haiku-4-5[1m]", "gemini-2.5-pro", "grok-4.6"}

		for k := 0; k < numSnaps; k++ {
			var sampleTimes []time.Time
			if k == 0 {
				sampleTimes = append(sampleTimes,
					brutes[0].date.AddDate(0, -1, 0), // before first snapshot
					brutes[0].date,
					brutes[1].date.Add(-time.Second),
				)
			} else if k < numSnaps-1 {
				mid := brutes[k].date.Add(brutes[k+1].date.Sub(brutes[k].date) / 2)
				sampleTimes = append(sampleTimes, brutes[k].date, mid, brutes[k+1].date.Add(-time.Second))
			} else {
				sampleTimes = append(sampleTimes, brutes[k].date, brutes[k].date.Add(24*time.Hour))
			}

			for _, ts := range sampleTimes {
				for _, qm := range queryModels {
					for _, tier := range tiers {
						for _, ctxTok := range contexts {
							got := res.Lookup(pricing.LookupRequest{
								Model:             qm,
								ServiceTier:       tier,
								ContextInputTotal: ctxTok,
								At:                ts,
							})
							wantOK, wantCanon, wantRates, wantTh := bruteLookup(brutes, qm, tier, ctxTok, ts)
							if !wantOK {
								if got.Status == pricing.LookupStatusMatched {
									t.Fatalf("iter %d ts=%s q=%s tier=%s ctx=%v: got matched (%+v), want not_found",
										iter, ts.Format(time.RFC3339), qm, tier, ctxTok, got.Row)
								}
								continue
							}
							if got.Status != pricing.LookupStatusMatched || got.Row == nil {
								t.Fatalf("iter %d ts=%s q=%s tier=%s ctx=%v: got %s, want matched %s",
									iter, ts.Format(time.RFC3339), qm, tier, ctxTok, got.Status, wantCanon)
							}
							// Explicit field-by-field comparison (never calling gen helpers).
							r := got.Row
							if got.CanonicalModel != wantCanon ||
								r.Provider != wantRates.provider ||
								r.ServiceTier != tier ||
								r.ContextTierThresholdTokens != wantTh ||
								r.InputPer1M != wantRates.input ||
								r.OutputPer1M != wantRates.output ||
								!strPtrEq(r.CacheReadPer1M, wantRates.cacheRead) ||
								!strPtrEq(r.CacheWrite5mPer1M, wantRates.cacheWrite5m) ||
								!strPtrEq(r.CacheWrite1hPer1M, wantRates.cacheWrite1h) {
								t.Fatalf("iter %d ts=%s q=%s tier=%s ctx=%v field mismatch:\n  got:  canon=%s row=%+v\n  want: canon=%s th=%d rates=%+v",
									iter, ts.Format(time.RFC3339), qm, tier, ctxTok,
									got.CanonicalModel, r, wantCanon, wantTh, wantRates)
							}

							// Also verify Resolver.Price with all 5 token categories non-zero when all cache rates present.
							if wantRates.cacheRead != nil && wantRates.cacheWrite5m != nil && wantRates.cacheWrite1h != nil {
								p := res.Price(pricing.UsageInput{
									Model:             qm,
									ServiceTier:       tier,
									EventTS:           ts,
									Input:             &tokIn,
									Output:            &tokOut,
									CacheRead:         &tokCR,
									CacheWrite:        &tokCW,
									CacheWrite1h:      &tokCW1h,
									ContextInputTotal: ctxTok,
								})
								if p.CostSource != pricing.CostSourceCatalog || p.TotalCostUSD == nil {
									t.Fatalf("iter %d Price failed: %+v", iter, p)
								}
								wantTotal := bruteTotalCost(t, tokIn, tokOut, tokCR, tokCW-tokCW1h, tokCW1h, wantRates.input, wantRates.output, *wantRates.cacheRead, *wantRates.cacheWrite5m, *wantRates.cacheWrite1h)
								if p.TotalCostUSD.Cmp(wantTotal) != 0 {
									t.Fatalf("iter %d Price total=%s, want=%s", iter, p.TotalCostUSD.RatString(), wantTotal.RatString())
								}
							}
						}
					}
				}
			}
		}
	}
}

func bruteTotalCost(t *testing.T, in, out, cr, cw5m, cw1h int64, rIn, rOut, rCR, rCW5m, rCW1h string) *big.Rat {
	t.Helper()
	term := func(toks int64, rateStr string) *big.Rat {
		r, err := pricing.ParseDecimal(rateStr)
		if err != nil {
			t.Fatalf("ParseDecimal(%q): %v", rateStr, err)
		}
		return new(big.Rat).Mul(new(big.Rat).SetFrac64(toks, 1_000_000), r)
	}
	sum := new(big.Rat)
	sum.Add(sum, term(in, rIn))
	sum.Add(sum, term(out, rOut))
	sum.Add(sum, term(cr, rCR))
	sum.Add(sum, term(cw5m, rCW5m))
	sum.Add(sum, term(cw1h, rCW1h))
	return sum
}

func TestGenerate_HeliumAndHydrogenAliases(t *testing.T) {
	opts := Options{
		CommitSHA:     "0123456789abcdef0123456789abcdef01234567",
		RetrievedAt:   "2026-12-19",
		EffectiveDate: "2026-12-19",
	}

	t.Run("emits helium and hydrogen aliases when both canonical models are present", func(t *testing.T) {
		raw := []byte(`{
			"gemini-helium": {
				"litellm_provider": "gemini",
				"mode": "chat",
				"input_cost_per_token": 1e-06,
				"output_cost_per_token": 4e-06
			},
			"gemini-4-hydrogen": {
				"litellm_provider": "gemini",
				"mode": "chat",
				"input_cost_per_token": 1e-06,
				"output_cost_per_token": 4e-06
			}
		}`)
		snap, err := Generate(raw, opts)
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		wantAliases := map[string]string{
			"gemini-helium-low":          "gemini-helium",
			"gemini-helium-medium":       "gemini-helium",
			"gemini-helium-high":         "gemini-helium",
			"gemini-helium-xhigh":        "gemini-helium",
			"gemini helium":              "gemini-helium",
			"gemini helium (low)":        "gemini-helium",
			"gemini helium (medium)":     "gemini-helium",
			"gemini helium (high)":       "gemini-helium",
			"gemini helium (extra high)": "gemini-helium",
			"gemini helium (xhigh)":      "gemini-helium",
			"gemini-4-hydrogen-low":      "gemini-4-hydrogen",
			"gemini-4-hydrogen-medium":   "gemini-4-hydrogen",
			"gemini-4-hydrogen-high":     "gemini-4-hydrogen",
			"gemini 4 hydrogen":          "gemini-4-hydrogen",
			"gemini 4 hydrogen (low)":    "gemini-4-hydrogen",
			"gemini 4 hydrogen (medium)": "gemini-4-hydrogen",
			"gemini 4 hydrogen (high)":   "gemini-4-hydrogen",
		}
		for alias, want := range wantAliases {
			if got := snap.ModelAliases[alias]; got != want {
				t.Errorf("ModelAliases[%q] = %q, want %q", alias, got, want)
			}
		}
	})

	t.Run("omits helium aliases when canonical gemini-helium is absent", func(t *testing.T) {
		raw := []byte(`{
			"gemini-4-hydrogen": {
				"litellm_provider": "gemini",
				"mode": "chat",
				"input_cost_per_token": 1e-06,
				"output_cost_per_token": 4e-06
			}
		}`)
		snap, err := Generate(raw, opts)
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		for _, alias := range []string{"gemini-helium-low", "gemini-helium-xhigh", "gemini helium (extra high)"} {
			if got, ok := snap.ModelAliases[alias]; ok {
				t.Errorf("ModelAliases[%q] = %q, want absent when gemini-helium is not in snapshot", alias, got)
			}
		}
		if got := snap.ModelAliases["gemini-4-hydrogen-medium"]; got != "gemini-4-hydrogen" {
			t.Errorf("ModelAliases[gemini-4-hydrogen-medium] = %q, want gemini-4-hydrogen", got)
		}
	})
}
