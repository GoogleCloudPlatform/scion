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
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	errCodePreconditionRequired = "precondition_required"
	unpricedReasonCostOverflow  = "cost_overflow"
	maxDecimalFieldLen          = 64
)

// Handlers serves the Hub admin pricing endpoints under /api/v1/admin/pricing/*.
//
// Prospective-only semantics: override and alias edits apply prospectively to
// usage ingested after the save (and to live catalog/quote previews); stored
// usage_events keep the cost computed at ingest time and are not repriced.
type Handlers struct {
	d Deps
}

// NewHandlers constructs the Hub admin pricing handlers over d.
func NewHandlers(d Deps) *Handlers {
	return &Handlers{d: d}
}

// ---------------------------------------------------------------------------
// Request / Response DTOs
// ---------------------------------------------------------------------------

// OverrideRequest is the payload for POST /api/v1/admin/pricing/overrides and
// PUT /api/v1/admin/pricing/overrides/{id}.
type OverrideRequest struct {
	ModelKey                   string  `json:"model_key"`
	Provider                   string  `json:"provider"`
	ServiceTier                string  `json:"service_tier"`
	ContextTierThresholdTokens int64   `json:"context_tier_threshold_tokens"`
	EffectiveFrom              string  `json:"effective_from"`
	EffectiveTo                *string `json:"effective_to,omitempty"`
	InputPer1M                 string  `json:"input_per_1m"`
	OutputPer1M                string  `json:"output_per_1m"`
	CacheReadPer1M             *string `json:"cache_read_per_1m,omitempty"`
	CacheWrite5mPer1M          *string `json:"cache_write_5m_per_1m,omitempty"`
	CacheWrite1hPer1M          *string `json:"cache_write_1h_per_1m,omitempty"`
	SpeedMultiplier            *string `json:"speed_multiplier,omitempty"`
	Priority                   *int    `json:"priority,omitempty"`
	PricingSource              string  `json:"pricing_source,omitempty"`
	Notes                      string  `json:"notes,omitempty"`
}

// ListOverridesResponse is returned by GET /api/v1/admin/pricing/overrides.
type ListOverridesResponse struct {
	Overrides       []*store.PricingOverride `json:"overrides"`
	TotalCount      int                      `json:"total_count"`
	PricingRevision int64                    `json:"pricing_revision"`
	ConfigError     string                   `json:"config_error,omitempty"`
}

// AliasRequest is the payload for POST /api/v1/admin/pricing/aliases and
// PUT /api/v1/admin/pricing/aliases/{id}.
type AliasRequest struct {
	Alias    string `json:"alias"`
	ModelKey string `json:"model_key"`
	Notes    string `json:"notes,omitempty"`
}

// ListAliasesResponse is returned by GET /api/v1/admin/pricing/aliases.
type ListAliasesResponse struct {
	Aliases         []*store.PricingAlias `json:"aliases"`
	TotalCount      int                   `json:"total_count"`
	PricingRevision int64                 `json:"pricing_revision"`
	ConfigError     string                `json:"config_error,omitempty"`
}

// CatalogResolution describes how one model resolves at a given timestamp.
type CatalogResolution struct {
	Status         string               `json:"status"`
	CanonicalModel string               `json:"canonical_model,omitempty"`
	SnapshotDate   string               `json:"snapshot_date,omitempty"`
	Source         string               `json:"source,omitempty"`
	Reason         string               `json:"reason,omitempty"`
	Row            *pricingpkg.PriceRow `json:"row,omitempty"`
}

// CatalogResponse is returned by GET /api/v1/admin/pricing/catalog.
type CatalogResponse struct {
	SnapshotDates      []string           `json:"snapshot_dates"`
	ActiveSnapshotDate string             `json:"active_snapshot_date,omitempty"`
	PricingRevision    int64              `json:"pricing_revision"`
	ConfigError        string             `json:"config_error,omitempty"`
	Resolution         *CatalogResolution `json:"resolution,omitempty"`
}

// QuoteRequest is the payload for POST /api/v1/admin/pricing/quote.
type QuoteRequest struct {
	Model                string `json:"model"`
	At                   string `json:"at,omitempty"`
	ServiceTier          string `json:"service_tier,omitempty"`
	Calls                *int64 `json:"calls,omitempty"`
	InputTokens          *int64 `json:"input_tokens,omitempty"`
	OutputTokens         *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens      *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens     *int64 `json:"cache_write_tokens,omitempty"`
	CacheWrite1hTokens   *int64 `json:"cache_write_1h_tokens,omitempty"`
	ContextInputTotal    *int64 `json:"context_input_total,omitempty"`
	ReportedCostMicros   *int64 `json:"reported_cost_micros,omitempty"`
	ReportedCostCurrency string `json:"reported_cost_currency,omitempty"`
}

// QuoteResponse is returned by POST /api/v1/admin/pricing/quote.
type QuoteResponse struct {
	PricingRevision     int64                `json:"pricing_revision"`
	ConfigError         string               `json:"config_error,omitempty"`
	CostSource          string               `json:"cost_source"`
	UnpricedReason      string               `json:"unpriced_reason,omitempty"`
	Malformed           bool                 `json:"malformed,omitempty"`
	CanonicalModel      string               `json:"canonical_model,omitempty"`
	MatchedRow          *pricingpkg.PriceRow `json:"matched_row,omitempty"`
	SummableTokens      int64                `json:"summable_tokens"`
	UnpricedTokens      int64                `json:"unpriced_tokens,omitempty"`
	TotalCostUSD        string               `json:"total_cost_usd,omitempty"`
	InputCostUSD        string               `json:"input_cost_usd,omitempty"`
	OutputCostUSD       string               `json:"output_cost_usd,omitempty"`
	CacheReadCostUSD    string               `json:"cache_read_cost_usd,omitempty"`
	CacheWrite5mCostUSD string               `json:"cache_write_5m_cost_usd,omitempty"`
	CacheWrite1hCostUSD string               `json:"cache_write_1h_cost_usd,omitempty"`
	CacheSavingsUSD     string               `json:"cache_savings_usd,omitempty"`
	CostUSDNanos        *int64               `json:"cost_usd_nanos,omitempty"`
	CostUSDMicros       *int64               `json:"cost_usd_micros,omitempty"`
}

// ---------------------------------------------------------------------------
// Route entry points
// ---------------------------------------------------------------------------

// HandleOverrides handles GET and POST /api/v1/admin/pricing/overrides.
func (h *Handlers) HandleOverrides(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.listOverrides(w, r)
	case http.MethodPost:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.createOverride(w, r, caller)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// HandleOverrideByID handles GET, PUT, and DELETE /api/v1/admin/pricing/overrides/{id}.
func (h *Handlers) HandleOverrideByID(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	id, ok := extractSingleID(r.URL.Path, "/api/v1/admin/pricing/overrides/")
	if !ok {
		apierr.NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.getOverride(w, r, id)
	case http.MethodPut:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.updateOverride(w, r, id, caller)
	case http.MethodDelete:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.deleteOverride(w, r, id, caller)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// HandleAliases handles GET and POST /api/v1/admin/pricing/aliases.
func (h *Handlers) HandleAliases(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.listAliases(w, r)
	case http.MethodPost:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.createAlias(w, r, caller)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// HandleAliasByID handles GET, PUT, and DELETE /api/v1/admin/pricing/aliases/{id}.
func (h *Handlers) HandleAliasByID(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	id, ok := extractSingleID(r.URL.Path, "/api/v1/admin/pricing/aliases/")
	if !ok {
		apierr.NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.getAlias(w, r, id)
	case http.MethodPut:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.updateAlias(w, r, id, caller)
	case http.MethodDelete:
		caller, ok := h.d.RequirePricingWrite(w, r)
		if !ok {
			return
		}
		h.deleteAlias(w, r, id, caller)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// HandleCatalog handles GET /api/v1/admin/pricing/catalog.
func (h *Handlers) HandleCatalog(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	h.getCatalog(w, r)
}

// HandleQuote handles POST /api/v1/admin/pricing/quote.
func (h *Handlers) HandleQuote(w http.ResponseWriter, r *http.Request) {
	if !h.d.ExperimentEnabled(experiments.TokenomicsPricing) {
		apierr.NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	h.postQuote(w, r)
}

// ---------------------------------------------------------------------------
// Overrides CRUD
// ---------------------------------------------------------------------------

func (h *Handlers) listOverrides(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	overrides, err := h.d.Store().ListPricingOverrides(ctx)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if overrides == nil {
		overrides = []*store.PricingOverride{}
	}
	_, rev, provErr := h.d.Provider().Current(ctx)
	resp := ListOverridesResponse{
		Overrides:       overrides,
		TotalCount:      len(overrides),
		PricingRevision: rev,
	}
	if provErr != nil {
		resp.ConfigError = provErr.Error()
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handlers) getOverride(w http.ResponseWriter, r *http.Request, id string) {
	ov, err := h.d.Store().GetPricingOverride(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Pricing Override")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	setStrongETag(w, ov.UpdatedAt)
	apierr.WriteJSON(w, http.StatusOK, ov)
}

func (h *Handlers) createOverride(w http.ResponseWriter, r *http.Request, caller CallerIdentity) {
	var req OverrideRequest
	if !apierr.DecodeJSON(w, r, &req) {
		return
	}
	candidate, err := overrideFromRequest(&req, caller.UserID)
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return
	}

	ctx := r.Context()
	var created *store.PricingOverride
	var validationErr error
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		allOverrides := make([]*store.PricingOverride, 0, len(existingOverrides)+1)
		allOverrides = append(allOverrides, existingOverrides...)
		allOverrides = append(allOverrides, candidate)

		if err := validateCandidateConfig(allOverrides, existingAliases); err != nil {
			validationErr = err
			return err
		}
		created, err = tx.CreatePricingOverride(ctx, candidate)
		return err
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		apierr.WriteErrorFromErr(w, txErr, "")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing override created",
		"override_id", created.ID,
		"model_key", created.ModelKey,
		"service_tier", created.ServiceTier,
		"priority", created.Priority,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	setStrongETag(w, created.UpdatedAt)
	apierr.WriteJSON(w, http.StatusCreated, created)
}

func (h *Handlers) updateOverride(w http.ResponseWriter, r *http.Request, id string, caller CallerIdentity) {
	expectedUpdatedAt, ok := requireIfMatchHeader(w, r)
	if !ok {
		return
	}
	var req OverrideRequest
	if !apierr.DecodeJSON(w, r, &req) {
		return
	}
	candidate, err := overrideFromRequest(&req, caller.UserID)
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return
	}
	candidate.ID = id

	ctx := r.Context()
	var updated *store.PricingOverride
	var validationErr error
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existing, err := tx.GetPricingOverride(ctx, id)
		if err != nil {
			return err
		}
		if !timestampsMatchMicro(existing.UpdatedAt, expectedUpdatedAt) {
			return store.ErrRevisionConflict
		}

		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		allOverrides := make([]*store.PricingOverride, 0, len(existingOverrides))
		for _, ov := range existingOverrides {
			if ov.ID == id {
				allOverrides = append(allOverrides, candidate)
			} else {
				allOverrides = append(allOverrides, ov)
			}
		}

		if err := validateCandidateConfig(allOverrides, existingAliases); err != nil {
			validationErr = err
			return err
		}
		updated, err = tx.UpdatePricingOverrideIfMatch(ctx, candidate, expectedUpdatedAt)
		return err
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		writeCASMutationError(w, txErr, "Pricing Override")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing override updated",
		"override_id", updated.ID,
		"model_key", updated.ModelKey,
		"service_tier", updated.ServiceTier,
		"priority", updated.Priority,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	setStrongETag(w, updated.UpdatedAt)
	apierr.WriteJSON(w, http.StatusOK, updated)
}

func (h *Handlers) deleteOverride(w http.ResponseWriter, r *http.Request, id string, caller CallerIdentity) {
	expectedUpdatedAt, ok := requireIfMatchHeader(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	var validationErr error
	var deletedModelKey string
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existing, err := tx.GetPricingOverride(ctx, id)
		if err != nil {
			return err
		}
		if !timestampsMatchMicro(existing.UpdatedAt, expectedUpdatedAt) {
			return store.ErrRevisionConflict
		}
		deletedModelKey = existing.ModelKey

		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		remaining := make([]*store.PricingOverride, 0, len(existingOverrides))
		for _, ov := range existingOverrides {
			if ov.ID != id {
				remaining = append(remaining, ov)
			}
		}

		if err := validateCandidateConfig(remaining, existingAliases); err != nil {
			validationErr = err
			return err
		}
		return tx.DeletePricingOverrideIfMatch(ctx, id, expectedUpdatedAt)
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		writeCASMutationError(w, txErr, "Pricing Override")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing override deleted",
		"override_id", id,
		"model_key", deletedModelKey,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Aliases CRUD
// ---------------------------------------------------------------------------

func (h *Handlers) listAliases(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	aliases, err := h.d.Store().ListPricingAliases(ctx)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if aliases == nil {
		aliases = []*store.PricingAlias{}
	}
	_, rev, provErr := h.d.Provider().Current(ctx)
	resp := ListAliasesResponse{
		Aliases:         aliases,
		TotalCount:      len(aliases),
		PricingRevision: rev,
	}
	if provErr != nil {
		resp.ConfigError = provErr.Error()
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handlers) getAlias(w http.ResponseWriter, r *http.Request, id string) {
	al, err := h.d.Store().GetPricingAlias(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Pricing Alias")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	setStrongETag(w, al.UpdatedAt)
	apierr.WriteJSON(w, http.StatusOK, al)
}

func (h *Handlers) createAlias(w http.ResponseWriter, r *http.Request, caller CallerIdentity) {
	var req AliasRequest
	if !apierr.DecodeJSON(w, r, &req) {
		return
	}
	candidate := &store.PricingAlias{
		Alias:     req.Alias,
		ModelKey:  req.ModelKey,
		Notes:     strings.TrimSpace(req.Notes),
		CreatedBy: caller.UserID,
	}

	ctx := r.Context()
	var created *store.PricingAlias
	var validationErr error
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		for _, al := range existingAliases {
			if al.Alias == candidate.Alias {
				return store.ErrAlreadyExists
			}
		}
		allAliases := make([]*store.PricingAlias, 0, len(existingAliases)+1)
		allAliases = append(allAliases, existingAliases...)
		allAliases = append(allAliases, candidate)

		if err := validateCandidateConfig(existingOverrides, allAliases); err != nil {
			validationErr = err
			return err
		}
		created, err = tx.CreatePricingAlias(ctx, candidate)
		return err
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		if errors.Is(txErr, store.ErrAlreadyExists) {
			apierr.Conflict(w, fmt.Sprintf("pricing alias %q already exists", candidate.Alias))
			return
		}
		apierr.WriteErrorFromErr(w, txErr, "")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing alias created",
		"alias_id", created.ID,
		"alias", created.Alias,
		"model_key", created.ModelKey,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	setStrongETag(w, created.UpdatedAt)
	apierr.WriteJSON(w, http.StatusCreated, created)
}

func (h *Handlers) updateAlias(w http.ResponseWriter, r *http.Request, id string, caller CallerIdentity) {
	expectedUpdatedAt, ok := requireIfMatchHeader(w, r)
	if !ok {
		return
	}
	var req AliasRequest
	if !apierr.DecodeJSON(w, r, &req) {
		return
	}
	candidate := &store.PricingAlias{
		ID:       id,
		Alias:    req.Alias,
		ModelKey: req.ModelKey,
		Notes:    strings.TrimSpace(req.Notes),
	}

	ctx := r.Context()
	var updated *store.PricingAlias
	var validationErr error
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existing, err := tx.GetPricingAlias(ctx, id)
		if err != nil {
			return err
		}
		if !timestampsMatchMicro(existing.UpdatedAt, expectedUpdatedAt) {
			return store.ErrRevisionConflict
		}

		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		allAliases := make([]*store.PricingAlias, 0, len(existingAliases))
		for _, al := range existingAliases {
			if al.ID == id {
				allAliases = append(allAliases, candidate)
			} else {
				if al.Alias == candidate.Alias {
					return store.ErrAlreadyExists
				}
				allAliases = append(allAliases, al)
			}
		}

		if err := validateCandidateConfig(existingOverrides, allAliases); err != nil {
			validationErr = err
			return err
		}
		updated, err = tx.UpdatePricingAliasIfMatch(ctx, candidate, expectedUpdatedAt)
		return err
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		if errors.Is(txErr, store.ErrAlreadyExists) {
			apierr.Conflict(w, fmt.Sprintf("pricing alias %q already exists", candidate.Alias))
			return
		}
		writeCASMutationError(w, txErr, "Pricing Alias")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing alias updated",
		"alias_id", updated.ID,
		"alias", updated.Alias,
		"model_key", updated.ModelKey,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	setStrongETag(w, updated.UpdatedAt)
	apierr.WriteJSON(w, http.StatusOK, updated)
}

func (h *Handlers) deleteAlias(w http.ResponseWriter, r *http.Request, id string, caller CallerIdentity) {
	expectedUpdatedAt, ok := requireIfMatchHeader(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	var validationErr error
	var deletedAlias string
	txErr := h.d.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockPricingConfig(ctx); err != nil {
			return err
		}
		existing, err := tx.GetPricingAlias(ctx, id)
		if err != nil {
			return err
		}
		if !timestampsMatchMicro(existing.UpdatedAt, expectedUpdatedAt) {
			return store.ErrRevisionConflict
		}
		deletedAlias = existing.Alias

		existingOverrides, err := tx.ListPricingOverrides(ctx)
		if err != nil {
			return err
		}
		existingAliases, err := tx.ListPricingAliases(ctx)
		if err != nil {
			return err
		}
		remaining := make([]*store.PricingAlias, 0, len(existingAliases))
		for _, al := range existingAliases {
			if al.ID != id {
				remaining = append(remaining, al)
			}
		}

		if err := validateCandidateConfig(existingOverrides, remaining); err != nil {
			validationErr = err
			return err
		}
		return tx.DeletePricingAliasIfMatch(ctx, id, expectedUpdatedAt)
	})
	if validationErr != nil {
		apierr.ValidationError(w, validationErr.Error(), nil)
		return
	}
	if txErr != nil {
		writeCASMutationError(w, txErr, "Pricing Alias")
		return
	}

	_, rev, _ := h.d.Provider().Refresh(ctx)
	slog.Info("pricing alias deleted",
		"alias_id", id,
		"alias", deletedAlias,
		"pricing_revision", rev,
		"actor_id", caller.UserID,
	)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Catalog Lookup & Quote Preview
// ---------------------------------------------------------------------------

func (h *Handlers) getCatalog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	model := strings.TrimSpace(q.Get("model"))
	serviceTier := strings.TrimSpace(q.Get("service_tier"))

	at := time.Now().UTC()
	if rawAt := strings.TrimSpace(q.Get("at")); rawAt != "" {
		parsed, err := time.Parse(time.RFC3339, rawAt)
		if err != nil {
			apierr.BadRequest(w, "invalid 'at' timestamp (expected RFC3339): "+err.Error())
			return
		}
		at = parsed.UTC()
	}

	var contextInputTotal *int64
	if rawCtx := strings.TrimSpace(q.Get("context_input_total")); rawCtx != "" {
		v, err := strconv.ParseInt(rawCtx, 10, 64)
		if err != nil || v < 0 {
			apierr.BadRequest(w, "invalid 'context_input_total' (expected non-negative integer)")
			return
		}
		contextInputTotal = &v
	}

	ctx := r.Context()
	res, rev, provErr := h.d.Provider().Current(ctx)
	if provErr != nil || res == nil {
		dates := defaultSnapshotDates()
		resp := CatalogResponse{
			SnapshotDates:   dates,
			PricingRevision: rev,
		}
		if provErr != nil {
			resp.ConfigError = provErr.Error()
		}
		if model != "" {
			reason := UnpricedReasonConfigInvalid
			if errors.Is(provErr, ErrPricingUnavailable) {
				reason = UnpricedReasonUnavailable
			}
			resp.Resolution = &CatalogResolution{
				Status: string(pricingpkg.CostSourceUnpriced),
				Reason: reason,
			}
		}
		apierr.WriteJSON(w, http.StatusOK, resp)
		return
	}

	resp := CatalogResponse{
		SnapshotDates:      res.SnapshotDates(),
		ActiveSnapshotDate: res.ActiveSnapshotDate(at),
		PricingRevision:    rev,
	}
	if model != "" {
		lookup := res.Lookup(pricingpkg.LookupRequest{
			Model:             model,
			ServiceTier:       serviceTier,
			ContextInputTotal: contextInputTotal,
			At:                at,
		})
		resolution := &CatalogResolution{
			Status:         string(lookup.Status),
			CanonicalModel: lookup.CanonicalModel,
			SnapshotDate:   lookup.SnapshotDate,
			Row:            lookup.Row,
		}
		if lookup.Row != nil {
			if lookup.Row.PricingSource == pricingpkg.PricingSourceOverride {
				resolution.Source = string(pricingpkg.CostSourceOverride)
			} else {
				resolution.Source = string(pricingpkg.CostSourceCatalog)
			}
		}
		resp.Resolution = resolution
	}

	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handlers) postQuote(w http.ResponseWriter, r *http.Request) {
	var req QuoteRequest
	if !apierr.DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		apierr.BadRequest(w, "model is required")
		return
	}

	at := time.Now().UTC()
	if strings.TrimSpace(req.At) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(req.At))
		if err != nil {
			apierr.BadRequest(w, "invalid 'at' timestamp (expected RFC3339): "+err.Error())
			return
		}
		at = parsed.UTC()
	}

	calls := int64(1)
	if req.Calls != nil {
		calls = *req.Calls
	}

	in := pricingpkg.UsageInput{
		Model:                req.Model,
		ServiceTier:          req.ServiceTier,
		EventTS:              at,
		Calls:                calls,
		Input:                req.InputTokens,
		Output:               req.OutputTokens,
		CacheRead:            req.CacheReadTokens,
		CacheWrite:           req.CacheWriteTokens,
		CacheWrite1h:         req.CacheWrite1hTokens,
		ContextInputTotal:    req.ContextInputTotal,
		ReportedCostMicros:   req.ReportedCostMicros,
		ReportedCostCurrency: req.ReportedCostCurrency,
	}

	priced, rev, provErr := h.d.Provider().PriceUsage(r.Context(), in)
	resp := QuoteResponse{
		PricingRevision: rev,
		CostSource:      string(priced.CostSource),
		UnpricedReason:  priced.UnpricedReason,
		Malformed:       priced.Malformed,
		CanonicalModel:  priced.CanonicalModel,
		MatchedRow:      priced.MatchedRow,
		SummableTokens:  priced.SummableTokens,
		UnpricedTokens:  priced.UnpricedTokens,
	}
	if provErr != nil {
		resp.ConfigError = provErr.Error()
	}

	if priced.TotalCostUSD != nil {
		nanos, ok := pricingpkg.RatToNanos(priced.TotalCostUSD)
		if !ok {
			resp.CostSource = string(pricingpkg.CostSourceUnpriced)
			resp.UnpricedReason = unpricedReasonCostOverflow
			resp.Malformed = true
		} else {
			micros := pricingpkg.NanosToMicros(nanos)
			resp.CostUSDNanos = &nanos
			resp.CostUSDMicros = &micros
			resp.TotalCostUSD = formatRatUSD(priced.TotalCostUSD)
			resp.InputCostUSD = formatRatUSD(priced.InputCostUSD)
			resp.OutputCostUSD = formatRatUSD(priced.OutputCostUSD)
			resp.CacheReadCostUSD = formatRatUSD(priced.CacheReadCostUSD)
			resp.CacheWrite5mCostUSD = formatRatUSD(priced.CacheWrite5mCostUSD)
			resp.CacheWrite1hCostUSD = formatRatUSD(priced.CacheWrite1hCostUSD)
			resp.CacheSavingsUSD = formatRatUSD(priced.CacheSavingsUSD)
		}
	}

	apierr.WriteJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func overrideFromRequest(req *OverrideRequest, createdBy string) (*store.PricingOverride, error) {
	if strings.TrimSpace(req.EffectiveFrom) == "" {
		return nil, errors.New("effective_from is required (RFC3339)")
	}
	effFrom, err := time.Parse(time.RFC3339, req.EffectiveFrom)
	if err != nil {
		return nil, fmt.Errorf("invalid effective_from %q: %w", req.EffectiveFrom, err)
	}
	if effFrom.Truncate(time.Second) != effFrom {
		return nil, fmt.Errorf("effective_from %q must be whole-second RFC3339 without fractional seconds", req.EffectiveFrom)
	}
	var effTo *time.Time
	if req.EffectiveTo != nil {
		parsedTo, err := time.Parse(time.RFC3339, *req.EffectiveTo)
		if err != nil {
			return nil, fmt.Errorf("invalid effective_to %q: %w", *req.EffectiveTo, err)
		}
		if parsedTo.Truncate(time.Second) != parsedTo {
			return nil, fmt.Errorf("effective_to %q must be whole-second RFC3339 without fractional seconds", *req.EffectiveTo)
		}
		t := parsedTo.UTC()
		effTo = &t
	}

	serviceTier := req.ServiceTier
	if serviceTier == "" {
		serviceTier = pricingpkg.ServiceTierDefault
	}

	priority := pricingpkg.PriorityOverride
	if req.Priority != nil {
		priority = *req.Priority
	}

	pricingSource := pricingpkg.PricingSourceOverride
	if req.PricingSource != "" && req.PricingSource != pricingpkg.PricingSourceOverride {
		return nil, fmt.Errorf("pricing_source must be %q", pricingpkg.PricingSourceOverride)
	}

	inputPer1M, err := canonicalizeDecimalField("input_per_1m", req.InputPer1M, true)
	if err != nil {
		return nil, err
	}
	outputPer1M, err := canonicalizeDecimalField("output_per_1m", req.OutputPer1M, true)
	if err != nil {
		return nil, err
	}
	cacheRead, err := canonicalizeOptionalDecimalField("cache_read_per_1m", req.CacheReadPer1M, true)
	if err != nil {
		return nil, err
	}
	cacheWrite5m, err := canonicalizeOptionalDecimalField("cache_write_5m_per_1m", req.CacheWrite5mPer1M, true)
	if err != nil {
		return nil, err
	}
	cacheWrite1h, err := canonicalizeOptionalDecimalField("cache_write_1h_per_1m", req.CacheWrite1hPer1M, true)
	if err != nil {
		return nil, err
	}
	speedMultiplier, err := canonicalizeOptionalDecimalField("speed_multiplier", req.SpeedMultiplier, false)
	if err != nil {
		return nil, err
	}

	return &store.PricingOverride{
		ModelKey:                   req.ModelKey,
		Provider:                   req.Provider,
		ServiceTier:                serviceTier,
		ContextTierThresholdTokens: req.ContextTierThresholdTokens,
		EffectiveFrom:              effFrom.UTC(),
		EffectiveTo:                effTo,
		InputPer1M:                 inputPer1M,
		OutputPer1M:                outputPer1M,
		CacheReadPer1M:             cacheRead,
		CacheWrite5mPer1M:          cacheWrite5m,
		CacheWrite1hPer1M:          cacheWrite1h,
		SpeedMultiplier:            speedMultiplier,
		Priority:                   priority,
		PricingSource:              pricingSource,
		Notes:                      strings.TrimSpace(req.Notes),
		CreatedBy:                  createdBy,
	}, nil
}

func canonicalizeDecimalField(field, raw string, allowZero bool) (string, error) {
	if len(raw) > maxDecimalFieldLen {
		return "", fmt.Errorf("%s exceeds maximum length of %d bytes", field, maxDecimalFieldLen)
	}
	r, err := pricingpkg.ParseDecimal(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	if allowZero {
		if r.Sign() < 0 {
			return "", fmt.Errorf("negative %s rate %q", field, raw)
		}
	} else {
		if r.Sign() <= 0 {
			return "", fmt.Errorf("%s %q must be > 0", field, raw)
		}
	}
	canon, err := pricingpkg.FormatExactDecimal(r)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	return canon, nil
}

func canonicalizeOptionalDecimalField(field string, raw *string, allowZero bool) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	canon, err := canonicalizeDecimalField(field, *raw, allowZero)
	if err != nil {
		return nil, err
	}
	return &canon, nil
}

func validateCandidateConfig(overrides []*store.PricingOverride, aliases []*store.PricingAlias) error {
	rows := OverridesToPriceRows(overrides)
	aliasMap := make(map[string]string, len(aliases))
	for _, al := range aliases {
		if _, dup := aliasMap[al.Alias]; dup {
			return fmt.Errorf("pricing: duplicate alias %q", al.Alias)
		}
		aliasMap[al.Alias] = al.ModelKey
	}
	return pricingpkg.ValidateConfig(rows, aliasMap)
}

func extractSingleID(path, prefix string) (string, bool) {
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(path, prefix)
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

func revisionString(updatedAt time.Time) string {
	return updatedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func setStrongETag(w http.ResponseWriter, updatedAt time.Time) {
	if updatedAt.IsZero() {
		return
	}
	w.Header().Set("ETag", `"`+revisionString(updatedAt)+`"`)
}

func timestampsMatchMicro(a, b time.Time) bool {
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

func requireIfMatchHeader(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		apierr.WriteError(w, http.StatusPreconditionRequired, errCodePreconditionRequired,
			"If-Match header with strong ETag is required for this mutation", nil)
		return time.Time{}, false
	}
	if strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		apierr.BadRequest(w, "weak ETags are not allowed in If-Match")
		return time.Time{}, false
	}
	v := strings.TrimSpace(strings.Trim(raw, `"`))
	if v == "" || v == "*" {
		apierr.BadRequest(w, "If-Match must contain a specific revision timestamp")
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		apierr.BadRequest(w, "invalid If-Match revision timestamp: "+err.Error())
		return time.Time{}, false
	}
	return ts.UTC().Truncate(time.Microsecond), true
}

func writeCASMutationError(w http.ResponseWriter, err error, resource string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		apierr.NotFound(w, resource)
	case errors.Is(err, store.ErrRevisionConflict):
		apierr.WriteError(w, http.StatusPreconditionFailed, apierr.ErrCodeRevisionConflict,
			resource+" has been modified since it was last read; reload and retry with the latest ETag", nil)
	default:
		apierr.WriteErrorFromErr(w, err, "")
	}
}

func defaultSnapshotDates() []string {
	snaps, err := pricingpkg.DefaultSnapshots()
	if err != nil {
		return nil
	}
	dates := make([]string, len(snaps))
	for i, s := range snaps {
		dates[i] = s.EffectiveDate
	}
	return dates
}

func formatRatUSD(r *big.Rat) string {
	if r == nil {
		return ""
	}
	if s, err := pricingpkg.FormatExactDecimal(r); err == nil {
		return s
	}
	return pricingpkg.FormatDecimalScale(r, 12)
}
