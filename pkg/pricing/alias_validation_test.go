package pricing

import (
	"strings"
	"testing"
	"time"
)

func testAliasSnapshot() *Snapshot {
	return &Snapshot{
		SchemaVersion: CatalogSchemaVersion,
		EffectiveDate: "2026-12-01",
		Source: CatalogSource{
			Name:        "test",
			CommitSHA:   "abc123",
			RetrievedAt: "2026-12-01",
			License:     "MIT",
		},
		Normalization: DefaultNormalizationRules(),
		Prices: []PriceRow{
			{
				ModelKey:      "model-a",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				InputPer1M:    "3",
				OutputPer1M:   "15",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
			{
				ModelKey:      "model-b",
				Provider:      "openai",
				ServiceTier:   ServiceTierDefault,
				InputPer1M:    "2",
				OutputPer1M:   "10",
				PricingSource: PricingSourceLiteLLM,
				Priority:      PriorityCatalog,
			},
		},
		ModelAliases: map[string]string{
			"snap-alias": "model-a",
		},
		UnpriceableModels: []string{
			"opus",
		},
	}
}

func TestWithAliases_ValidationRules(t *testing.T) {
	snap := testAliasSnapshot()
	overrideRow := PriceRow{
		ModelKey:      "custom-model",
		Provider:      "custom",
		ServiceTier:   ServiceTierDefault,
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "1",
		OutputPer1M:   "5",
		PricingSource: PricingSourceOverride,
		Priority:      PriorityOverride,
	}

	t.Run("valid alias targeting snapshot model", func(t *testing.T) {
		r, err := NewResolver([]*Snapshot{snap}, WithAliases(map[string]string{
			"my-alias": "model-a",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res := r.Lookup(LookupRequest{Model: "my-alias", At: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
		if res.Status != LookupStatusMatched || res.CanonicalModel != "model-a" {
			t.Fatalf("Lookup(my-alias) = (%s, %q), want (matched, model-a)", res.Status, res.CanonicalModel)
		}
	})

	t.Run("valid alias targeting override model", func(t *testing.T) {
		r, err := NewResolver([]*Snapshot{snap},
			WithOverrides([]PriceRow{overrideRow}),
			WithAliases(map[string]string{"custom-alias": "custom-model"}),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res := r.Lookup(LookupRequest{Model: "custom-alias", At: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)})
		if res.Status != LookupStatusMatched || res.CanonicalModel != "custom-model" {
			t.Fatalf("Lookup(custom-alias) = (%s, %q), want (matched, custom-model)", res.Status, res.CanonicalModel)
		}
	})

	t.Run("same target as snapshot alias is allowed", func(t *testing.T) {
		if _, err := NewResolver([]*Snapshot{snap}, WithAliases(map[string]string{
			"snap-alias": "model-a",
		})); err != nil {
			t.Fatalf("expected same-target alias to succeed, got: %v", err)
		}
	})

	rejectCases := []struct {
		name      string
		overrides []PriceRow
		aliases   map[string]string
		wantSub   string
	}{
		{
			name:    "shadows real snapshot model_key",
			aliases: map[string]string{"model-a": "model-b"},
			wantSub: "shadows existing model_key",
		},
		{
			name:      "shadows override model_key",
			overrides: []PriceRow{overrideRow},
			aliases:   map[string]string{"custom-model": "model-a"},
			wantSub:   "shadows existing model_key",
		},
		{
			name:    "shadows unpriceable model",
			aliases: map[string]string{"opus": "model-a"},
			wantSub: "unpriceable_models",
		},
		{
			name:    "shadows snapshot alias with different target",
			aliases: map[string]string{"snap-alias": "model-b"},
			wantSub: "conflicts with snapshot alias",
		},
		{
			name:    "targets unknown model",
			aliases: map[string]string{"my-alias": "nonexistent"},
			wantSub: "unknown model_key",
		},
		{
			name:    "targets snapshot alias (chain)",
			aliases: map[string]string{"my-alias": "snap-alias"},
			wantSub: "unknown model_key",
		},
		{
			name: "alias chain between admin aliases",
			aliases: map[string]string{
				"alias-1": "alias-2",
				"alias-2": "model-a",
			},
			wantSub: "unknown model_key",
		},
		{
			name:    "self-alias",
			aliases: map[string]string{"model-a": "model-a"},
			wantSub: "self-alias",
		},
		{
			name:    "unnormalized alias key",
			aliases: map[string]string{"My-Alias": "model-a"},
			wantSub: "lowercase and trimmed",
		},
		{
			name:    "unnormalized alias target",
			aliases: map[string]string{"my-alias": "Model-A"},
			wantSub: "lowercase and trimmed",
		},
		{
			name:    "empty alias key",
			aliases: map[string]string{"": "model-a"},
			wantSub: "invalid override alias",
		},
		{
			name:    "empty alias target",
			aliases: map[string]string{"my-alias": ""},
			wantSub: "invalid override alias",
		},
		{
			name:    "normalised form shadows real model via provider prefix",
			aliases: map[string]string{"anthropic/model-a": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows real model via suffix",
			aliases: map[string]string{"model-a[1m]": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows real model via prefix and suffix",
			aliases: map[string]string{"anthropic/model-a[1m]": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows real model via google-vertex prefix",
			aliases: map[string]string{"google-vertex/model-a": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows real model via @default suffix",
			aliases: map[string]string{"model-a@default": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows real model via google-vertex prefix and @default suffix",
			aliases: map[string]string{"google-vertex/model-a@default": "model-b"},
			wantSub: "normalizes to existing model_key",
		},
		{
			name:      "normalised form shadows override model via provider prefix",
			overrides: []PriceRow{overrideRow},
			aliases:   map[string]string{"anthropic/custom-model": "model-a"},
			wantSub:   "normalizes to existing model_key",
		},
		{
			name:    "normalised form shadows unpriceable model via provider prefix",
			aliases: map[string]string{"anthropic/opus": "model-a"},
			wantSub: "normalizes to unpriceable model",
		},
		{
			name:    "normalised form shadows snapshot alias via provider prefix",
			aliases: map[string]string{"anthropic/snap-alias": "model-b"},
			wantSub: "normalizes to snapshot alias",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []ResolverOption
			if len(tc.overrides) > 0 {
				opts = append(opts, WithOverrides(tc.overrides))
			}
			opts = append(opts, WithAliases(tc.aliases))
			_, err := NewResolver([]*Snapshot{snap}, opts...)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestWithAliases_RejectsChainAcrossSnapshots(t *testing.T) {
	// Edge case: model-x was a real model in snap1 and became an alias in snap2.
	snap1 := testAliasSnapshot()
	snap2 := testAliasSnapshot()
	snap2.EffectiveDate = "2026-12-02"
	snap2.ModelAliases = map[string]string{"model-b": "model-a"}
	snap2.Prices = snap2.Prices[:1] // only model-a

	_, err := NewResolver([]*Snapshot{snap1, snap2}, WithAliases(map[string]string{
		"chain-alias": "model-b",
	}))
	if err == nil || !strings.Contains(err.Error(), "alias chains are forbidden") {
		t.Fatalf("expected alias chain error, got: %v", err)
	}
}

func TestValidateConfigAndSnapshotDates(t *testing.T) {
	if err := ValidateConfig(nil, nil); err != nil {
		t.Fatalf("ValidateConfig(nil, nil) = %v", err)
	}
	if err := ValidateConfig(nil, map[string]string{"opus": "claude-sonnet-4-6"}); err == nil {
		t.Fatal("ValidateConfig accepted alias shadowing unpriceable model")
	}

	r, err := NewDefaultResolver()
	if err != nil {
		t.Fatalf("NewDefaultResolver: %v", err)
	}
	dates := r.SnapshotDates()
	if len(dates) == 0 {
		t.Fatal("SnapshotDates() returned empty slice")
	}
	latestDate, err := time.Parse("2006-01-02", dates[len(dates)-1])
	if err != nil {
		t.Fatalf("parse latest snapshot date %q: %v", dates[len(dates)-1], err)
	}
	active := r.ActiveSnapshotDate(latestDate.AddDate(0, 0, 1))
	if active != dates[len(dates)-1] {
		t.Fatalf("ActiveSnapshotDate = %q, want %q", active, dates[len(dates)-1])
	}
}

func TestCheckAliasConflicts_SnapshotUpgrade(t *testing.T) {
	snap1 := testAliasSnapshot()

	adminAliases := map[string]string{
		"future-model":       "model-a",
		"future-unpriceable": "model-b",
		"still-valid":        "model-a",
	}

	// Against snap1, all admin aliases are valid.
	conflicts, err := CheckAliasConflicts([]*Snapshot{snap1}, nil, adminAliases)
	if err != nil {
		t.Fatalf("CheckAliasConflicts(snap1): %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("expected 0 conflicts against snap1, got %+v", conflicts)
	}

	// Future snapshot adds a model_key equal to "future-model" and an
	// unpriceable_models entry equal to "future-unpriceable".
	snap2 := testAliasSnapshot()
	snap2.EffectiveDate = "2026-12-10"
	snap2.Prices = append(append([]PriceRow(nil), snap2.Prices...), PriceRow{
		ModelKey:      "future-model",
		Provider:      "anthropic",
		ServiceTier:   ServiceTierDefault,
		InputPer1M:    "4",
		OutputPer1M:   "20",
		PricingSource: PricingSourceLiteLLM,
		Priority:      PriorityCatalog,
	})
	snap2.UnpriceableModels = append(append([]string(nil), snap2.UnpriceableModels...), "future-unpriceable")

	conflicts, err = CheckAliasConflicts([]*Snapshot{snap1, snap2}, nil, adminAliases)
	if err != nil {
		t.Fatalf("CheckAliasConflicts(snap1, snap2): %v", err)
	}
	if len(conflicts) != 2 {
		t.Fatalf("expected 2 conflicts after snapshot upgrade, got %d: %+v", len(conflicts), conflicts)
	}
	// Deterministic sorted order by alias name.
	if conflicts[0].Alias != "future-model" || conflicts[0].ModelKey != "model-a" || !strings.Contains(conflicts[0].Reason, "shadows existing model_key") {
		t.Errorf("conflicts[0] = %+v, want future-model shadowing model_key", conflicts[0])
	}
	if conflicts[1].Alias != "future-unpriceable" || conflicts[1].ModelKey != "model-b" || !strings.Contains(conflicts[1].Reason, "unpriceable_models") {
		t.Errorf("conflicts[1] = %+v, want future-unpriceable conflicting with unpriceable_models", conflicts[1])
	}
}
