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

package pricing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// HeaderPricingConfigValid is returned on export responses ("true" or
	// "false") so operators and tooling can tell immediately whether the
	// exported snapshot currently validates.
	HeaderPricingConfigValid = "X-Scion-Pricing-Config-Valid"

	errCodePayloadTooLarge = "payload_too_large"

	// maxLoggedDiffKeys caps the number of added/changed/removed keys included
	// per section in the import audit log line.
	maxLoggedDiffKeys = 50
)

// ImportFieldChange describes a single field value change on a modified row.
type ImportFieldChange struct {
	Field    string `json:"field"`
	Old      string `json:"old"`
	New      string `json:"new"`
	ZeroRate bool   `json:"zero_rate,omitempty"`
}

// ImportRowChange describes the field-level changes for one modified row.
type ImportRowChange struct {
	Key     string              `json:"key"`
	Changes []ImportFieldChange `json:"changes"`
}

// ImportAddedField describes a single field value on an added row.
type ImportAddedField struct {
	Field    string `json:"field"`
	Value    string `json:"value"`
	ZeroRate bool   `json:"zero_rate,omitempty"`
}

// ImportAddedRow describes the key fields (such as rates) for one added row.
type ImportAddedRow struct {
	Key    string             `json:"key"`
	Fields []ImportAddedField `json:"fields"`
}

// ImportDiffSection summarizes added, changed, removed, and unchanged entries
// for overrides or aliases in a pricing config import.
type ImportDiffSection struct {
	Added          int               `json:"added"`
	Changed        int               `json:"changed"`
	Removed        int               `json:"removed"`
	Unchanged      int               `json:"unchanged"`
	AddedKeys      []string          `json:"added_keys,omitempty"`
	ChangedKeys    []string          `json:"changed_keys,omitempty"`
	RemovedKeys    []string          `json:"removed_keys,omitempty"`
	AddedDetails   []ImportAddedRow  `json:"added_details,omitempty"`
	ChangedDetails []ImportRowChange `json:"changed_details,omitempty"`
	ZeroRateKeys   []string          `json:"zero_rate_keys,omitempty"`
}

// ImportDiff summarizes the full change set between the currently stored
// pricing configuration and the imported document.
type ImportDiff struct {
	Overrides ImportDiffSection `json:"overrides"`
	Aliases   ImportDiffSection `json:"aliases"`
}

// ImportResponse is returned by POST /api/v1/admin/pricing/import.
type ImportResponse struct {
	DryRun           bool       `json:"dry_run"`
	PreviousRevision int64      `json:"previous_revision"`
	PricingRevision  int64      `json:"pricing_revision"`
	Diff             ImportDiff `json:"diff"`
}

// HandleExport handles GET /api/v1/admin/pricing/export.
func (h *Handlers) HandleExport(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	h.exportConfig(w, r)
}

// HandleImport handles POST /api/v1/admin/pricing/import.
func (h *Handlers) HandleImport(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	caller, ok := h.d.RequirePricingWrite(w, r)
	if !ok {
		return
	}
	h.importConfig(w, r, caller)
}

func (h *Handlers) exportConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := LoadConfigSnapshot(ctx, h.d.Store())
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	cfgErr := validateCandidateConfig(snap.Overrides, snap.Aliases)
	valid := cfgErr == nil
	var cfgErrStr string
	if cfgErr != nil {
		cfgErrStr = cfgErr.Error()
	}

	doc := buildExportDocument(snap, time.Now().UTC(), valid, cfgErrStr)
	setConfigRevisionETag(w, snap.Revision)
	w.Header().Set(HeaderPricingConfigValid, strconv.FormatBool(valid))
	apierr.WriteJSON(w, http.StatusOK, doc)
}

func (h *Handlers) importConfig(w http.ResponseWriter, r *http.Request, caller CallerIdentity) {
	expectedRev, ok := requireConfigRevisionIfMatch(w, r)
	if !ok {
		return
	}

	dryRun := false
	if rawDryRun := strings.TrimSpace(r.URL.Query().Get("dry_run")); rawDryRun != "" {
		parsed, err := strconv.ParseBool(rawDryRun)
		if err != nil {
			apierr.BadRequest(w, "invalid 'dry_run' query parameter (expected boolean)")
			return
		}
		dryRun = parsed
	}

	limitedBody := http.MaxBytesReader(w, r.Body, pricingpkg.MaxConfigDocumentBytes)
	raw, err := io.ReadAll(limitedBody)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge,
				fmt.Sprintf("pricing config document exceeds maximum size of %d bytes", pricingpkg.MaxConfigDocumentBytes), nil)
			return
		}
		apierr.BadRequest(w, "failed to read request body: "+err.Error())
		return
	}

	canon, err := pricingpkg.ParseAndValidateConfigDocument(raw)
	if err != nil {
		if errors.Is(err, pricingpkg.ErrConfigDocumentTooLarge) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, err.Error(), nil)
			return
		}
		var valErr *pricingpkg.ConfigValidationError
		if errors.As(err, &valErr) {
			apierr.ValidationError(w, valErr.Error(), map[string]any{
				"problems": valErr.Problems,
			})
			return
		}
		apierr.ValidationError(w, err.Error(), nil)
		return
	}

	candOverrides, candAliases := canonicalToStoreRows(canon, caller.UserID)
	ctx := r.Context()

	if dryRun {
		snap, err := LoadConfigSnapshot(ctx, h.d.Store())
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		if snap.Revision != expectedRev {
			writeCASMutationError(w, store.ErrRevisionConflict, "Pricing Configuration")
			return
		}
		// Dry-run also enforces full validation without the repair rule.
		if err := validateCandidateConfig(candOverrides, candAliases); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return
		}
		diff := computeConfigDiff(snap.Overrides, snap.Aliases, candOverrides, candAliases)
		apierr.WriteJSON(w, http.StatusOK, ImportResponse{
			DryRun:           true,
			PreviousRevision: snap.Revision,
			PricingRevision:  snap.Revision,
			Diff:             diff,
		})
		return
	}

	var prevRev int64
	var diff ImportDiff
	rev, validationErr, txErr := h.mutate(ctx, h.buildImportPlan(ctx, expectedRev, candOverrides, candAliases, &prevRev, &diff))
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		writeCASMutationError(w, txErr, "Pricing Configuration")
		return
	}

	slog.Info("pricing config imported",
		"previous_revision", prevRev,
		"pricing_revision", rev,
		"overrides_count", len(candOverrides),
		"aliases_count", len(candAliases),
		"overrides_added", diff.Overrides.Added,
		"overrides_changed", diff.Overrides.Changed,
		"overrides_removed", diff.Overrides.Removed,
		"overrides_added_keys", cappedQuotedKeys(diff.Overrides.AddedKeys, maxLoggedDiffKeys),
		"overrides_changed_keys", cappedQuotedKeys(diff.Overrides.ChangedKeys, maxLoggedDiffKeys),
		"overrides_removed_keys", cappedQuotedKeys(diff.Overrides.RemovedKeys, maxLoggedDiffKeys),
		"aliases_added", diff.Aliases.Added,
		"aliases_changed", diff.Aliases.Changed,
		"aliases_removed", diff.Aliases.Removed,
		"aliases_added_keys", cappedQuotedKeys(diff.Aliases.AddedKeys, maxLoggedDiffKeys),
		"aliases_changed_keys", cappedQuotedKeys(diff.Aliases.ChangedKeys, maxLoggedDiffKeys),
		"aliases_removed_keys", cappedQuotedKeys(diff.Aliases.RemovedKeys, maxLoggedDiffKeys),
		"actor_id", caller.UserID,
	)

	setConfigRevisionETag(w, rev)
	apierr.WriteJSON(w, http.StatusOK, ImportResponse{
		DryRun:           false,
		PreviousRevision: prevRev,
		PricingRevision:  rev,
		Diff:             diff,
	})
}

// buildImportPlan constructs the mutate-choke-point plan for bulk pricing
// config replacement. Extracted so the mutate-level no-repair-rule guard
// (isDelete: false) is directly testable without being masked by the document
// parser.
func (h *Handlers) buildImportPlan(
	ctx context.Context,
	expectedRev int64,
	candOverrides []*store.PricingOverride,
	candAliases []*store.PricingAlias,
	prevRev *int64,
	diff *ImportDiff,
) func(tx store.Store, snap ConfigSnapshot) (mutationPlan, error) {
	return func(tx store.Store, snap ConfigSnapshot) (mutationPlan, error) {
		if snap.Revision != expectedRev {
			return mutationPlan{}, store.ErrRevisionConflict
		}
		*prevRev = snap.Revision
		*diff = computeConfigDiff(snap.Overrides, snap.Aliases, candOverrides, candAliases)
		writeOverrides, writeAliases := preserveUnchangedMetadata(snap.Overrides, snap.Aliases, candOverrides, candAliases)
		return mutationPlan{
			// Never apply the repair rule on import: an imported candidate
			// must be completely valid even when the stored config is invalid.
			isDelete:           false,
			candidateOverrides: writeOverrides,
			candidateAliases:   writeAliases,
			write: func(tx store.Store) error {
				_, err := tx.ReplacePricingConfig(ctx, writeOverrides, writeAliases)
				return err
			},
		}, nil
	}
}

// preserveUnchangedMetadata returns cloned candidate slices that carry over
// CreatedBy and CreatedAt from matching unchanged rows in the current snapshot
// so replace-mode imports do not clobber original provenance for untouched rows.
func preserveUnchangedMetadata(
	currentOverrides []*store.PricingOverride,
	currentAliases []*store.PricingAlias,
	nextOverrides []*store.PricingOverride,
	nextAliases []*store.PricingAlias,
) ([]*store.PricingOverride, []*store.PricingAlias) {
	curOvMap := make(map[string]*store.PricingOverride, len(currentOverrides))
	for _, ov := range currentOverrides {
		curOvMap[overrideDiffKey(ov)] = ov
	}
	outOverrides := make([]*store.PricingOverride, len(nextOverrides))
	for i, ov := range nextOverrides {
		cp := *ov
		if prev, exists := curOvMap[overrideDiffKey(ov)]; exists && overridesContentEqual(prev, ov) {
			cp.CreatedBy = prev.CreatedBy
			cp.CreatedAt = prev.CreatedAt
		}
		outOverrides[i] = &cp
	}

	curAlMap := make(map[string]*store.PricingAlias, len(currentAliases))
	for _, al := range currentAliases {
		curAlMap[al.Alias] = al
	}
	outAliases := make([]*store.PricingAlias, len(nextAliases))
	for i, al := range nextAliases {
		cp := *al
		if prev, exists := curAlMap[al.Alias]; exists && prev.ModelKey == al.ModelKey && prev.Notes == al.Notes {
			cp.CreatedBy = prev.CreatedBy
			cp.CreatedAt = prev.CreatedAt
		}
		outAliases[i] = &cp
	}

	return outOverrides, outAliases
}

func buildExportDocument(snap ConfigSnapshot, exportedAt time.Time, valid bool, cfgErr string) pricingpkg.ConfigDocument {
	sortedOverrides := make([]*store.PricingOverride, len(snap.Overrides))
	copy(sortedOverrides, snap.Overrides)
	sort.Slice(sortedOverrides, func(i, j int) bool {
		a, b := sortedOverrides[i], sortedOverrides[j]
		if a.ModelKey != b.ModelKey {
			return a.ModelKey < b.ModelKey
		}
		if a.ServiceTier != b.ServiceTier {
			return a.ServiceTier < b.ServiceTier
		}
		if a.ContextTierThresholdTokens != b.ContextTierThresholdTokens {
			return a.ContextTierThresholdTokens < b.ContextTierThresholdTokens
		}
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if !a.EffectiveFrom.Equal(b.EffectiveFrom) {
			return a.EffectiveFrom.Before(b.EffectiveFrom)
		}
		return a.ID < b.ID
	})

	overrides := make([]pricingpkg.ConfigOverride, 0, len(sortedOverrides))
	for _, ov := range sortedOverrides {
		prio := ov.Priority
		var effTo *string
		if ov.EffectiveTo != nil {
			s := ov.EffectiveTo.UTC().Format(time.RFC3339)
			effTo = &s
		}
		overrides = append(overrides, pricingpkg.ConfigOverride{
			ModelKey:                   ov.ModelKey,
			Provider:                   ov.Provider,
			ServiceTier:                ov.ServiceTier,
			ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
			EffectiveFrom:              ov.EffectiveFrom.UTC().Format(time.RFC3339),
			EffectiveTo:                effTo,
			InputPer1M:                 ov.InputPer1M,
			OutputPer1M:                ov.OutputPer1M,
			CacheReadPer1M:             cloneStringPtr(ov.CacheReadPer1M),
			CacheWrite5mPer1M:          cloneStringPtr(ov.CacheWrite5mPer1M),
			CacheWrite1hPer1M:          cloneStringPtr(ov.CacheWrite1hPer1M),
			SpeedMultiplier:            cloneStringPtr(ov.SpeedMultiplier),
			Priority:                   &prio,
			PricingSource:              ov.PricingSource,
			Notes:                      ov.Notes,
		})
	}

	sortedAliases := make([]*store.PricingAlias, len(snap.Aliases))
	copy(sortedAliases, snap.Aliases)
	sort.Slice(sortedAliases, func(i, j int) bool {
		if sortedAliases[i].Alias != sortedAliases[j].Alias {
			return sortedAliases[i].Alias < sortedAliases[j].Alias
		}
		return sortedAliases[i].ID < sortedAliases[j].ID
	})

	aliases := make([]pricingpkg.ConfigAlias, 0, len(sortedAliases))
	for _, al := range sortedAliases {
		aliases = append(aliases, pricingpkg.ConfigAlias{
			Alias:    al.Alias,
			ModelKey: al.ModelKey,
			Notes:    al.Notes,
		})
	}

	v := valid
	return pricingpkg.ConfigDocument{
		Format:  pricingpkg.ConfigFormat,
		Version: pricingpkg.ConfigVersion,
		Source: &pricingpkg.ConfigSource{
			HubRevision: snap.Revision,
			ExportedAt:  exportedAt.UTC().Format(time.RFC3339),
			ConfigValid: &v,
			ConfigError: cfgErr,
		},
		Overrides: overrides,
		Aliases:   aliases,
	}
}

func canonicalToStoreRows(canon *pricingpkg.CanonicalConfig, createdBy string) ([]*store.PricingOverride, []*store.PricingAlias) {
	overrides := make([]*store.PricingOverride, 0, len(canon.Overrides))
	for _, ov := range canon.Overrides {
		var effTo *time.Time
		if ov.EffectiveTo != nil {
			t := ov.EffectiveTo.UTC()
			effTo = &t
		}
		overrides = append(overrides, &store.PricingOverride{
			ModelKey:                   ov.ModelKey,
			Provider:                   ov.Provider,
			ServiceTier:                ov.ServiceTier,
			ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
			EffectiveFrom:              ov.EffectiveFrom.UTC(),
			EffectiveTo:                effTo,
			InputPer1M:                 ov.InputPer1M,
			OutputPer1M:                ov.OutputPer1M,
			CacheReadPer1M:             cloneStringPtr(ov.CacheReadPer1M),
			CacheWrite5mPer1M:          cloneStringPtr(ov.CacheWrite5mPer1M),
			CacheWrite1hPer1M:          cloneStringPtr(ov.CacheWrite1hPer1M),
			SpeedMultiplier:            cloneStringPtr(ov.SpeedMultiplier),
			Priority:                   ov.Priority,
			PricingSource:              ov.PricingSource,
			Notes:                      ov.Notes,
			CreatedBy:                  createdBy,
		})
	}

	aliases := make([]*store.PricingAlias, 0, len(canon.Aliases))
	for _, al := range canon.Aliases {
		aliases = append(aliases, &store.PricingAlias{
			Alias:     al.Alias,
			ModelKey:  al.ModelKey,
			Notes:     al.Notes,
			CreatedBy: createdBy,
		})
	}
	return overrides, aliases
}

func setConfigRevisionETag(w http.ResponseWriter, rev int64) {
	w.Header().Set("ETag", fmt.Sprintf(`"rev-%d"`, rev))
}

func requireConfigRevisionIfMatch(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		apierr.WriteError(w, http.StatusPreconditionRequired, errCodePreconditionRequired,
			"If-Match header with strong config revision ETag (e.g. \"rev-0\") is required for import", nil)
		return 0, false
	}
	if strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		apierr.BadRequest(w, "weak ETags are not allowed in If-Match")
		return 0, false
	}
	v := strings.TrimSpace(strings.Trim(raw, `"`))
	if v == "" || v == "*" {
		apierr.BadRequest(w, "If-Match must contain a specific config revision ETag (e.g. \"rev-0\")")
		return 0, false
	}
	numStr, ok := strings.CutPrefix(v, "rev-")
	if !ok || numStr == "" {
		apierr.BadRequest(w, "invalid If-Match config revision ETag (expected \"rev-<N>\")")
		return 0, false
	}
	rev, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || rev < 0 {
		apierr.BadRequest(w, "invalid If-Match config revision number")
		return 0, false
	}
	return rev, true
}

func overrideDiffKey(ov *store.PricingOverride) string {
	return fmt.Sprintf("%s|%s|%d|%d|%s",
		ov.ModelKey,
		ov.ServiceTier,
		ov.ContextTierThresholdTokens,
		ov.Priority,
		ov.EffectiveFrom.UTC().Format(time.RFC3339),
	)
}

func overridesContentEqual(a, b *store.PricingOverride) bool {
	if a.ModelKey != b.ModelKey ||
		a.Provider != b.Provider ||
		a.ServiceTier != b.ServiceTier ||
		a.ContextTierThresholdTokens != b.ContextTierThresholdTokens ||
		!a.EffectiveFrom.UTC().Equal(b.EffectiveFrom.UTC()) ||
		a.InputPer1M != b.InputPer1M ||
		a.OutputPer1M != b.OutputPer1M ||
		a.Priority != b.Priority ||
		a.PricingSource != b.PricingSource ||
		a.Notes != b.Notes {
		return false
	}
	if (a.EffectiveTo == nil) != (b.EffectiveTo == nil) {
		return false
	}
	if a.EffectiveTo != nil && !a.EffectiveTo.UTC().Equal(b.EffectiveTo.UTC()) {
		return false
	}
	return optStrEqual(a.CacheReadPer1M, b.CacheReadPer1M) &&
		optStrEqual(a.CacheWrite5mPer1M, b.CacheWrite5mPer1M) &&
		optStrEqual(a.CacheWrite1hPer1M, b.CacheWrite1hPer1M) &&
		optStrEqual(a.SpeedMultiplier, b.SpeedMultiplier)
}

func optStrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func cappedQuotedKeys(keys []string, limit int) []string {
	if len(keys) == 0 || limit <= 0 {
		return nil
	}
	n := len(keys)
	truncated := 0
	if n > limit {
		truncated = n - limit
		n = limit
	}
	out := make([]string, 0, n+1)
	for i := 0; i < n; i++ {
		out = append(out, strconv.Quote(keys[i]))
	}
	if truncated > 0 {
		out = append(out, fmt.Sprintf("... (+%d more)", truncated))
	}
	return out
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func isZeroRate(v string) bool {
	return v != "" && strings.Trim(v, "0.") == ""
}

func overrideHasZeroRate(ov *store.PricingOverride) bool {
	if isZeroRate(ov.InputPer1M) || isZeroRate(ov.OutputPer1M) {
		return true
	}
	for _, p := range []*string{ov.CacheReadPer1M, ov.CacheWrite5mPer1M, ov.CacheWrite1hPer1M} {
		if p != nil && isZeroRate(*p) {
			return true
		}
	}
	return false
}

func fmtOptTime(t *time.Time) string {
	if t == nil {
		return "(none)"
	}
	return t.UTC().Format(time.RFC3339)
}

func fmtOptStr(p *string) string {
	if p == nil {
		return "(none)"
	}
	return *p
}

func addedOverrideFields(ov *store.PricingOverride) []ImportAddedField {
	fields := []ImportAddedField{
		{Field: "input_per_1m", Value: ov.InputPer1M, ZeroRate: isZeroRate(ov.InputPer1M)},
		{Field: "output_per_1m", Value: ov.OutputPer1M, ZeroRate: isZeroRate(ov.OutputPer1M)},
	}
	if ov.CacheReadPer1M != nil {
		fields = append(fields, ImportAddedField{Field: "cache_read_per_1m", Value: *ov.CacheReadPer1M, ZeroRate: isZeroRate(*ov.CacheReadPer1M)})
	}
	if ov.CacheWrite5mPer1M != nil {
		fields = append(fields, ImportAddedField{Field: "cache_write_5m_per_1m", Value: *ov.CacheWrite5mPer1M, ZeroRate: isZeroRate(*ov.CacheWrite5mPer1M)})
	}
	if ov.CacheWrite1hPer1M != nil {
		fields = append(fields, ImportAddedField{Field: "cache_write_1h_per_1m", Value: *ov.CacheWrite1hPer1M, ZeroRate: isZeroRate(*ov.CacheWrite1hPer1M)})
	}
	if ov.SpeedMultiplier != nil {
		fields = append(fields, ImportAddedField{Field: "speed_multiplier", Value: *ov.SpeedMultiplier})
	}
	return fields
}

func diffOverrideFields(prev, next *store.PricingOverride) []ImportFieldChange {
	var changes []ImportFieldChange
	add := func(field, oldVal, newVal string, zeroRate bool) {
		if oldVal != newVal {
			changes = append(changes, ImportFieldChange{
				Field:    field,
				Old:      oldVal,
				New:      newVal,
				ZeroRate: zeroRate,
			})
		}
	}
	add("provider", prev.Provider, next.Provider, false)
	add("effective_to", fmtOptTime(prev.EffectiveTo), fmtOptTime(next.EffectiveTo), false)
	add("input_per_1m", prev.InputPer1M, next.InputPer1M, isZeroRate(next.InputPer1M))
	add("output_per_1m", prev.OutputPer1M, next.OutputPer1M, isZeroRate(next.OutputPer1M))
	add("cache_read_per_1m", fmtOptStr(prev.CacheReadPer1M), fmtOptStr(next.CacheReadPer1M), next.CacheReadPer1M != nil && isZeroRate(*next.CacheReadPer1M))
	add("cache_write_5m_per_1m", fmtOptStr(prev.CacheWrite5mPer1M), fmtOptStr(next.CacheWrite5mPer1M), next.CacheWrite5mPer1M != nil && isZeroRate(*next.CacheWrite5mPer1M))
	add("cache_write_1h_per_1m", fmtOptStr(prev.CacheWrite1hPer1M), fmtOptStr(next.CacheWrite1hPer1M), next.CacheWrite1hPer1M != nil && isZeroRate(*next.CacheWrite1hPer1M))
	add("speed_multiplier", fmtOptStr(prev.SpeedMultiplier), fmtOptStr(next.SpeedMultiplier), false)
	add("pricing_source", prev.PricingSource, next.PricingSource, false)
	add("notes", prev.Notes, next.Notes, false)
	return changes
}

func diffAliasFields(prev, next *store.PricingAlias) []ImportFieldChange {
	var changes []ImportFieldChange
	if prev.ModelKey != next.ModelKey {
		changes = append(changes, ImportFieldChange{Field: "model_key", Old: prev.ModelKey, New: next.ModelKey})
	}
	if prev.Notes != next.Notes {
		changes = append(changes, ImportFieldChange{Field: "notes", Old: prev.Notes, New: next.Notes})
	}
	return changes
}

func computeConfigDiff(
	currentOverrides []*store.PricingOverride,
	currentAliases []*store.PricingAlias,
	nextOverrides []*store.PricingOverride,
	nextAliases []*store.PricingAlias,
) ImportDiff {
	var diff ImportDiff

	curOvMap := make(map[string]*store.PricingOverride, len(currentOverrides))
	for _, ov := range currentOverrides {
		curOvMap[overrideDiffKey(ov)] = ov
	}
	nextOvMap := make(map[string]*store.PricingOverride, len(nextOverrides))
	for _, ov := range nextOverrides {
		k := overrideDiffKey(ov)
		nextOvMap[k] = ov
		prev, exists := curOvMap[k]
		if !exists {
			diff.Overrides.Added++
			diff.Overrides.AddedKeys = append(diff.Overrides.AddedKeys, k)
			diff.Overrides.AddedDetails = append(diff.Overrides.AddedDetails, ImportAddedRow{
				Key:    k,
				Fields: addedOverrideFields(ov),
			})
			if overrideHasZeroRate(ov) {
				diff.Overrides.ZeroRateKeys = append(diff.Overrides.ZeroRateKeys, k)
			}
		} else if !overridesContentEqual(prev, ov) {
			diff.Overrides.Changed++
			diff.Overrides.ChangedKeys = append(diff.Overrides.ChangedKeys, k)
			changes := diffOverrideFields(prev, ov)
			diff.Overrides.ChangedDetails = append(diff.Overrides.ChangedDetails, ImportRowChange{
				Key:     k,
				Changes: changes,
			})
			for _, ch := range changes {
				if ch.ZeroRate {
					diff.Overrides.ZeroRateKeys = append(diff.Overrides.ZeroRateKeys, k)
					break
				}
			}
		} else {
			diff.Overrides.Unchanged++
		}
	}
	for k := range curOvMap {
		if _, exists := nextOvMap[k]; !exists {
			diff.Overrides.Removed++
			diff.Overrides.RemovedKeys = append(diff.Overrides.RemovedKeys, k)
		}
	}
	sort.Strings(diff.Overrides.AddedKeys)
	sort.Strings(diff.Overrides.ChangedKeys)
	sort.Strings(diff.Overrides.RemovedKeys)
	sort.Strings(diff.Overrides.ZeroRateKeys)
	sort.Slice(diff.Overrides.AddedDetails, func(i, j int) bool {
		return diff.Overrides.AddedDetails[i].Key < diff.Overrides.AddedDetails[j].Key
	})
	sort.Slice(diff.Overrides.ChangedDetails, func(i, j int) bool {
		return diff.Overrides.ChangedDetails[i].Key < diff.Overrides.ChangedDetails[j].Key
	})

	curAlMap := make(map[string]*store.PricingAlias, len(currentAliases))
	for _, al := range currentAliases {
		curAlMap[al.Alias] = al
	}
	nextAlMap := make(map[string]*store.PricingAlias, len(nextAliases))
	for _, al := range nextAliases {
		nextAlMap[al.Alias] = al
		prev, exists := curAlMap[al.Alias]
		if !exists {
			diff.Aliases.Added++
			diff.Aliases.AddedKeys = append(diff.Aliases.AddedKeys, al.Alias)
			diff.Aliases.AddedDetails = append(diff.Aliases.AddedDetails, ImportAddedRow{
				Key:    al.Alias,
				Fields: []ImportAddedField{{Field: "model_key", Value: al.ModelKey}},
			})
		} else if prev.ModelKey != al.ModelKey || prev.Notes != al.Notes {
			diff.Aliases.Changed++
			diff.Aliases.ChangedKeys = append(diff.Aliases.ChangedKeys, al.Alias)
			diff.Aliases.ChangedDetails = append(diff.Aliases.ChangedDetails, ImportRowChange{
				Key:     al.Alias,
				Changes: diffAliasFields(prev, al),
			})
		} else {
			diff.Aliases.Unchanged++
		}
	}
	for k := range curAlMap {
		if _, exists := nextAlMap[k]; !exists {
			diff.Aliases.Removed++
			diff.Aliases.RemovedKeys = append(diff.Aliases.RemovedKeys, k)
		}
	}
	sort.Strings(diff.Aliases.AddedKeys)
	sort.Strings(diff.Aliases.ChangedKeys)
	sort.Strings(diff.Aliases.RemovedKeys)
	sort.Slice(diff.Aliases.AddedDetails, func(i, j int) bool {
		return diff.Aliases.AddedDetails[i].Key < diff.Aliases.AddedDetails[j].Key
	})
	sort.Slice(diff.Aliases.ChangedDetails, func(i, j int) bool {
		return diff.Aliases.ChangedDetails[i].Key < diff.Aliases.ChangedDetails[j].Key
	})

	return diff
}
