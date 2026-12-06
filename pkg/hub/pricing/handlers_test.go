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

//go:build !no_sqlite

package pricing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testDeps struct {
	st         store.Store
	prov       *Provider
	expEnabled bool
	writeAllow bool
	caller     CallerIdentity
}

func (d *testDeps) Store() store.Store  { return d.st }
func (d *testDeps) Provider() *Provider { return d.prov }
func (d *testDeps) ExperimentEnabled(name string) bool {
	return name == experiments.TokenomicsPricing && d.expEnabled
}
func (d *testDeps) RequirePricingWrite(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool) {
	if !d.writeAllow {
		apierr.Forbidden(w)
		return CallerIdentity{}, false
	}
	return d.caller, true
}

func newTestPricingHandlers(t *testing.T) (*Handlers, *testDeps) {
	t.Helper()
	st := newTestCompositeStore(t)
	prov := NewProvider(st)
	deps := &testDeps{
		st:         st,
		prov:       prov,
		expEnabled: true,
		writeAllow: true,
		caller:     CallerIdentity{UserID: "admin-user-1", Email: "admin@example.com"},
	}
	return NewHandlers(deps), deps
}

func doPricingReq(t *testing.T, handler http.HandlerFunc, method, target string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func intPtr(v int) *int       { return &v }
func strPtr(s string) *string { return &s }

func TestHandlers_ExperimentDisabledReturns404(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	deps.expEnabled = false

	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleOverrides, http.MethodGet, "/api/v1/admin/pricing/overrides", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", map[string]any{}, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleOverrideByID, http.MethodGet, "/api/v1/admin/pricing/overrides/id-1", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleAliases, http.MethodGet, "/api/v1/admin/pricing/aliases", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleAliasByID, http.MethodGet, "/api/v1/admin/pricing/aliases/id-1", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleCatalog, http.MethodGet, "/api/v1/admin/pricing/catalog", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleQuote, http.MethodPost, "/api/v1/admin/pricing/quote", map[string]any{"model": "claude-sonnet-4-6"}, nil).Code)
}

func TestHandlers_WriteAuthzDeniedReturns403AndPersistsNothing(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	deps.writeAllow = false

	rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "2.5",
		OutputPer1M:   "12.5",
	}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "my-sonnet",
		ModelKey: "claude-sonnet-4-6",
	}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	overrides, err := deps.st.ListPricingOverrides(context.Background())
	require.NoError(t, err)
	assert.Empty(t, overrides)
	aliases, err := deps.st.ListPricingAliases(context.Background())
	require.NoError(t, err)
	assert.Empty(t, aliases)
}

func TestHandlers_OverridesCRUDValidationAndCAS(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	// Invalid override cases: every one must return 400 and persist nothing.
	invalidCases := []struct {
		name string
		req  OverrideRequest
	}{
		{
			name: "uppercase model_key",
			req: OverrideRequest{
				ModelKey: "Claude-Sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "unpriceable model_key",
			req: OverrideRequest{
				ModelKey: "opus", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "non-canonical service_tier standard",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic", ServiceTier: "standard",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "negative context threshold",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic", ContextTierThresholdTokens: -1,
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "priority below 100",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic", Priority: intPtr(50),
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "reversed effective window",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-10T00:00:00Z", EffectiveTo: strPtr("2026-12-01T00:00:00Z"),
				InputPer1M: "2", OutputPer1M: "10",
			},
		},
		{
			name: "negative input rate",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "-1", OutputPer1M: "10",
			},
		},
		{
			name: "zero speed multiplier",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
				SpeedMultiplier: strPtr("0"),
			},
		},
		{
			name: "wrong pricing_source",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2", OutputPer1M: "10",
				PricingSource: "litellm",
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", tc.req, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		})
	}
	listAfterInvalid, err := deps.st.ListPricingOverrides(context.Background())
	require.NoError(t, err)
	assert.Empty(t, listAfterInvalid, "invalid requests must persist nothing")

	// Create valid override.
	createRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		EffectiveTo:   strPtr("2026-12-15T00:00:00Z"),
		InputPer1M:    "2.5",
		OutputPer1M:   "12.5",
		Notes:         "dec promo",
	}, nil)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	etag1 := createRec.Header().Get("ETag")
	require.NotEmpty(t, etag1)
	var created store.PricingOverride
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// Overlapping override on same (model_key, service_tier, threshold, priority) must be rejected with 400.
	overlapRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-10T00:00:00Z",
		InputPer1M:    "2.0",
		OutputPer1M:   "10.0",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, overlapRec.Code, overlapRec.Body.String())

	// PUT without If-Match => 428.
	putNoMatch := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2.0", OutputPer1M: "10.0",
	}, nil)
	assert.Equal(t, http.StatusPreconditionRequired, putNoMatch.Code)

	// PUT with weak ETag => 400.
	putWeak := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2.0", OutputPer1M: "10.0",
	}, map[string]string{"If-Match": "W/" + etag1})
	assert.Equal(t, http.StatusBadRequest, putWeak.Code)

	// PUT with stale ETag => 412.
	staleETag := `"` + created.UpdatedAt.Add(-time.Second).UTC().Format(time.RFC3339Nano) + `"`
	putStale := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2.0", OutputPer1M: "10.0",
	}, map[string]string{"If-Match": staleETag})
	assert.Equal(t, http.StatusPreconditionFailed, putStale.Code)

	// PUT with matching ETag => 200 and new ETag.
	putOK := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "2.0", OutputPer1M: "10.0",
	}, map[string]string{"If-Match": etag1})
	require.Equal(t, http.StatusOK, putOK.Code, putOK.Body.String())
	etag2 := putOK.Header().Get("ETag")
	assert.NotEqual(t, etag1, etag2)

	// DELETE without If-Match => 428; stale ETag => 412; matching ETag => 204.
	assert.Equal(t, http.StatusPreconditionRequired, doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+created.ID, nil, nil).Code)
	assert.Equal(t, http.StatusPreconditionFailed, doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+created.ID, nil, map[string]string{"If-Match": etag1}).Code)
	assert.Equal(t, http.StatusNoContent, doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+created.ID, nil, map[string]string{"If-Match": etag2}).Code)
}

func TestHandlers_AliasesValidationShadowingCASAndDanglingGuard(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	// Shadowing real catalog model => 400.
	recShadowModel := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "claude-sonnet-4-6",
		ModelKey: "gpt-5.4",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, recShadowModel.Code)

	// Shadowing unpriceable model => 400.
	recShadowUnpriceable := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "opus",
		ModelKey: "claude-sonnet-4-6",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, recShadowUnpriceable.Code)

	// Targeting unknown model => 400.
	recUnknownTarget := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "my-alias",
		ModelKey: "nonexistent-model-xyz",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, recUnknownTarget.Code)

	// Nothing persisted so far.
	aliases, err := deps.st.ListPricingAliases(context.Background())
	require.NoError(t, err)
	assert.Empty(t, aliases)

	// Create a custom-model override, then an alias targeting it.
	ovRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "custom-internal-v1",
		Provider:      "custom",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "1",
		OutputPer1M:   "4",
	}, nil)
	require.Equal(t, http.StatusCreated, ovRec.Code)
	ovETag := ovRec.Header().Get("ETag")
	var ov store.PricingOverride
	require.NoError(t, json.Unmarshal(ovRec.Body.Bytes(), &ov))

	alRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "internal-fast",
		ModelKey: "custom-internal-v1",
	}, nil)
	require.Equal(t, http.StatusCreated, alRec.Code)
	alETag := alRec.Header().Get("ETag")
	var al store.PricingAlias
	require.NoError(t, json.Unmarshal(alRec.Body.Bytes(), &al))

	// Duplicate alias => 409 Conflict.
	dupRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "internal-fast",
		ModelKey: "claude-sonnet-4-6",
	}, nil)
	assert.Equal(t, http.StatusConflict, dupRec.Code)

	// Chained alias targeting "internal-fast" => 400.
	chainRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "internal-fastest",
		ModelKey: "internal-fast",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, chainRec.Code)

	// Deleting the custom-model override while alias still targets it => 400 (fail closed!).
	delOvRec := doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+ov.ID, nil, map[string]string{"If-Match": ovETag})
	assert.Equal(t, http.StatusBadRequest, delOvRec.Code)

	// Update alias to point to catalog model (CAS check first: 428 without If-Match, 412 stale).
	assert.Equal(t, http.StatusPreconditionRequired, doPricingReq(t, h.HandleAliasByID, http.MethodPut, "/api/v1/admin/pricing/aliases/"+al.ID, AliasRequest{
		Alias: "internal-fast", ModelKey: "claude-sonnet-4-6",
	}, nil).Code)
	updAlRec := doPricingReq(t, h.HandleAliasByID, http.MethodPut, "/api/v1/admin/pricing/aliases/"+al.ID, AliasRequest{
		Alias: "internal-fast", ModelKey: "claude-sonnet-4-6",
	}, map[string]string{"If-Match": alETag})
	require.Equal(t, http.StatusOK, updAlRec.Code)
	alETag2 := updAlRec.Header().Get("ETag")

	// Now deleting the override succeeds!
	assert.Equal(t, http.StatusNoContent, doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+ov.ID, nil, map[string]string{"If-Match": ovETag}).Code)

	// Delete alias with stale ETag => 412, matching ETag => 204.
	assert.Equal(t, http.StatusPreconditionFailed, doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al.ID, nil, map[string]string{"If-Match": alETag}).Code)
	assert.Equal(t, http.StatusNoContent, doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al.ID, nil, map[string]string{"If-Match": alETag2}).Code)
}

func TestHandlers_CatalogAndQuoteOverrideCatalogUnpricedAndInvalidConfig(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	at := "2026-12-03T12:00:00Z"

	// 1. Catalog lookup for catalog model.
	catRec := doPricingReq(t, h.HandleCatalog, http.MethodGet, "/api/v1/admin/pricing/catalog?model=claude-sonnet-4-6&at="+at, nil, nil)
	require.Equal(t, http.StatusOK, catRec.Code)
	var catResp CatalogResponse
	require.NoError(t, json.Unmarshal(catRec.Body.Bytes(), &catResp))
	assert.NotEmpty(t, catResp.SnapshotDates)
	require.NotNil(t, catResp.Resolution)
	assert.Equal(t, "matched", catResp.Resolution.Status)
	assert.Equal(t, "catalog", catResp.Resolution.Source)
	assert.Equal(t, "claude-sonnet-4-6", catResp.Resolution.CanonicalModel)

	// 2. Quote for catalog model.
	qCatRec := doPricingReq(t, h.HandleQuote, http.MethodPost, "/api/v1/admin/pricing/quote", QuoteRequest{
		Model:        "claude-sonnet-4-6",
		At:           at,
		InputTokens:  int64Ptr(1_000_000),
		OutputTokens: int64Ptr(0),
	}, nil)
	require.Equal(t, http.StatusOK, qCatRec.Code)
	var qCat QuoteResponse
	require.NoError(t, json.Unmarshal(qCatRec.Body.Bytes(), &qCat))
	assert.Equal(t, "catalog", qCat.CostSource)
	require.NotNil(t, qCat.CostUSDNanos)
	require.NotNil(t, qCat.CostUSDMicros)

	// 3. Quote for unknown model => unpriced.
	qUnpRec := doPricingReq(t, h.HandleQuote, http.MethodPost, "/api/v1/admin/pricing/quote", QuoteRequest{
		Model:       "totally-unknown-model",
		At:          at,
		InputTokens: int64Ptr(1000),
	}, nil)
	require.Equal(t, http.StatusOK, qUnpRec.Code)
	var qUnp QuoteResponse
	require.NoError(t, json.Unmarshal(qUnpRec.Body.Bytes(), &qUnp))
	assert.Equal(t, "unpriced", qUnp.CostSource)
	assert.Nil(t, qUnp.CostUSDNanos)

	// 4. Add override => catalog and quote reflect override immediately.
	ovRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "1.5",
		OutputPer1M:   "7.5",
	}, nil)
	require.Equal(t, http.StatusCreated, ovRec.Code)

	catOvRec := doPricingReq(t, h.HandleCatalog, http.MethodGet, "/api/v1/admin/pricing/catalog?model=claude-sonnet-4-6&at="+at, nil, nil)
	require.Equal(t, http.StatusOK, catOvRec.Code)
	var catOv CatalogResponse
	require.NoError(t, json.Unmarshal(catOvRec.Body.Bytes(), &catOv))
	require.NotNil(t, catOv.Resolution)
	assert.Equal(t, "override", catOv.Resolution.Source)

	qOvRec := doPricingReq(t, h.HandleQuote, http.MethodPost, "/api/v1/admin/pricing/quote", QuoteRequest{
		Model:        "claude-sonnet-4-6",
		At:           at,
		InputTokens:  int64Ptr(1_000_000),
		OutputTokens: int64Ptr(0),
	}, nil)
	require.Equal(t, http.StatusOK, qOvRec.Code)
	var qOv QuoteResponse
	require.NoError(t, json.Unmarshal(qOvRec.Body.Bytes(), &qOv))
	assert.Equal(t, "override", qOv.CostSource)
	assert.Equal(t, "1.5", qOv.TotalCostUSD)
	require.NotNil(t, qOv.CostUSDNanos)
	assert.Equal(t, int64(1_500_000_000), *qOv.CostUSDNanos)
	require.NotNil(t, qOv.CostUSDMicros)
	assert.Equal(t, int64(1_500_000), *qOv.CostUSDMicros)

	// 5. Corrupt stored DB row => admin GET, catalog, and quote expose config_error
	//    and fail closed (unpriced: pricing_config_invalid, never catalog fallback).
	_, err := deps.st.CreatePricingAlias(context.Background(), &store.PricingAlias{
		Alias:    "opus",
		ModelKey: "claude-sonnet-4-6",
	})
	require.NoError(t, err)
	_, _, _ = deps.prov.Refresh(context.Background())

	listRec := doPricingReq(t, h.HandleOverrides, http.MethodGet, "/api/v1/admin/pricing/overrides", nil, nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp ListOverridesResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	assert.Contains(t, listResp.ConfigError, UnpricedReasonConfigInvalid)

	catBadRec := doPricingReq(t, h.HandleCatalog, http.MethodGet, "/api/v1/admin/pricing/catalog?model=claude-sonnet-4-6&at="+at, nil, nil)
	require.Equal(t, http.StatusOK, catBadRec.Code)
	var catBad CatalogResponse
	require.NoError(t, json.Unmarshal(catBadRec.Body.Bytes(), &catBad))
	assert.Contains(t, catBad.ConfigError, UnpricedReasonConfigInvalid)
	require.NotNil(t, catBad.Resolution)
	assert.Equal(t, string(pricingpkg.CostSourceUnpriced), catBad.Resolution.Status)
	assert.Equal(t, UnpricedReasonConfigInvalid, catBad.Resolution.Reason)

	qBadRec := doPricingReq(t, h.HandleQuote, http.MethodPost, "/api/v1/admin/pricing/quote", QuoteRequest{
		Model:       "claude-sonnet-4-6",
		At:          at,
		InputTokens: int64Ptr(1_000_000),
	}, nil)
	require.Equal(t, http.StatusOK, qBadRec.Code)
	var qBad QuoteResponse
	require.NoError(t, json.Unmarshal(qBadRec.Body.Bytes(), &qBad))
	assert.Equal(t, string(pricingpkg.CostSourceUnpriced), qBad.CostSource)
	assert.Equal(t, UnpricedReasonConfigInvalid, qBad.UnpricedReason)
	assert.Contains(t, qBad.ConfigError, UnpricedReasonConfigInvalid)
	assert.Nil(t, qBad.CostUSDNanos)
}

func TestHandlers_RateCanonicalizationLengthCapAndWholeSecondWindows(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	// 10,000-digit rate must be rejected with 400 and persist nothing.
	hugeRate := strings.Repeat("9", 10_000)
	hugeRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    hugeRate,
		OutputPer1M:   "10",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, hugeRec.Code)

	// Sub-second effective_from or effective_to must be rejected with 400 and persist nothing.
	subSecFromRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00.700Z",
		InputPer1M:    "2.5",
		OutputPer1M:   "10",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, subSecFromRec.Code)

	subSecToRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		EffectiveTo:   strPtr("2026-12-02T00:00:00.250Z"),
		InputPer1M:    "2.5",
		OutputPer1M:   "10",
	}, nil)
	assert.Equal(t, http.StatusBadRequest, subSecToRec.Code)

	listEmpty, err := deps.st.ListPricingOverrides(context.Background())
	require.NoError(t, err)
	assert.Empty(t, listEmpty)

	// POST rejects scientific notation / explicit sign (enforcing plain decimal grammar ^[0-9]+(\.[0-9]+)?$).
	for _, badRate := range []string{"+0002.50e0", "1e-3", "3.75E-06", "+1", ".5", "5.", "-0", " 2.5"} {
		badRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
			ModelKey:      "claude-sonnet-4-6",
			Provider:      "anthropic",
			EffectiveFrom: "2026-12-01T00:00:00Z",
			InputPer1M:    badRate,
			OutputPer1M:   "10",
		}, nil)
		assert.Equal(t, http.StatusBadRequest, badRec.Code, "rate %q must be rejected", badRate)
	}

	// POST with non-canonical plain decimal representations stores and returns canonical decimals.
	createRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:          "claude-sonnet-4-6",
		Provider:          "anthropic",
		EffectiveFrom:     "2026-12-01T00:00:00Z",
		InputPer1M:        "0002.50",
		OutputPer1M:       "0.00100",
		CacheReadPer1M:    strPtr("0.250000"),
		CacheWrite5mPer1M: strPtr("3.12500"),
		CacheWrite1hPer1M: strPtr("5.000"),
		SpeedMultiplier:   strPtr("001.500"),
	}, nil)
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	etag := createRec.Header().Get("ETag")

	var created store.PricingOverride
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	assert.Equal(t, "2.5", created.InputPer1M)
	assert.Equal(t, "0.001", created.OutputPer1M)
	require.NotNil(t, created.CacheReadPer1M)
	assert.Equal(t, "0.25", *created.CacheReadPer1M)
	require.NotNil(t, created.CacheWrite5mPer1M)
	assert.Equal(t, "3.125", *created.CacheWrite5mPer1M)
	require.NotNil(t, created.CacheWrite1hPer1M)
	assert.Equal(t, "5", *created.CacheWrite1hPer1M)
	require.NotNil(t, created.SpeedMultiplier)
	assert.Equal(t, "1.5", *created.SpeedMultiplier)

	// Verify stored row itself is canonical.
	stored, err := deps.st.GetPricingOverride(context.Background(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "2.5", stored.InputPer1M)
	assert.Equal(t, "0.001", stored.OutputPer1M)

	// PUT rejects oversized rate and sub-second window, and canonicalizes valid rates.
	putHuge := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    hugeRate,
		OutputPer1M:   "10",
	}, map[string]string{"If-Match": etag})
	assert.Equal(t, http.StatusBadRequest, putHuge.Code)

	putSubSec := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00.500Z",
		InputPer1M:    "2.5",
		OutputPer1M:   "10",
	}, map[string]string{"If-Match": etag})
	assert.Equal(t, http.StatusBadRequest, putSubSec.Code)

	putCanon := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+created.ID, OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "004.000",
		OutputPer1M:   "0.0250",
	}, map[string]string{"If-Match": etag})
	require.Equal(t, http.StatusOK, putCanon.Code, putCanon.Body.String())
	var updated store.PricingOverride
	require.NoError(t, json.Unmarshal(putCanon.Body.Bytes(), &updated))
	assert.Equal(t, "4", updated.InputPer1M)
	assert.Equal(t, "0.025", updated.OutputPer1M)
}

func TestHandlers_RepairInvalidStoredConfigViaDeleteAndPreserveValidDeleteGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("two colliding aliases repairable via sequential deletes", func(t *testing.T) {
		h, deps := newTestPricingHandlers(t)

		al1, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
			Alias:    "claude-sonnet-4-6",
			ModelKey: "gpt-5.4",
		})
		require.NoError(t, err)
		al2, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
			Alias:    "opus",
			ModelKey: "gpt-5.4",
		})
		require.NoError(t, err)

		_, _, err = deps.prov.Refresh(ctx)
		require.ErrorIs(t, err, ErrConfigInvalid)

		// Creating another invalid row while broken is still rejected.
		postBad := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
			Alias:    "new-valid-alias",
			ModelKey: "claude-sonnet-4-6",
		}, nil)
		assert.Equal(t, http.StatusBadRequest, postBad.Code)

		// First delete is accepted under the repair rule (CAS still required).
		etag1 := `"` + revisionString(al1.UpdatedAt) + `"`
		assert.Equal(t, http.StatusPreconditionRequired,
			doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al1.ID, nil, nil).Code)
		assert.Equal(t, http.StatusNoContent,
			doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al1.ID, nil, map[string]string{"If-Match": etag1}).Code)

		// Still invalid until the second colliding alias is removed.
		_, _, err = deps.prov.Current(ctx)
		require.ErrorIs(t, err, ErrConfigInvalid)

		// Second delete succeeds and restores a valid resolver.
		etag2 := `"` + revisionString(al2.UpdatedAt) + `"`
		assert.Equal(t, http.StatusNoContent,
			doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al2.ID, nil, map[string]string{"If-Match": etag2}).Code)

		res, _, err := deps.prov.Current(ctx)
		require.NoError(t, err)
		require.NotNil(t, res)
	})

	t.Run("alias targeting override on unpriceable model repairable via deletes", func(t *testing.T) {
		h, deps := newTestPricingHandlers(t)

		ov, err := deps.st.CreatePricingOverride(ctx, &store.PricingOverride{
			ModelKey:      "opus",
			Provider:      "anthropic",
			ServiceTier:   pricingpkg.ServiceTierDefault,
			EffectiveFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			InputPer1M:    "1",
			OutputPer1M:   "2",
			Priority:      100,
			PricingSource: pricingpkg.PricingSourceOverride,
		})
		require.NoError(t, err)
		al, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
			Alias:    "my-opus-alias",
			ModelKey: "opus",
		})
		require.NoError(t, err)

		_, _, err = deps.prov.Refresh(ctx)
		require.ErrorIs(t, err, ErrConfigInvalid)

		// Deleting the override first is accepted under the repair rule, then deleting the alias restores validity.
		ovETag := `"` + revisionString(ov.UpdatedAt) + `"`
		assert.Equal(t, http.StatusNoContent,
			doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+ov.ID, nil, map[string]string{"If-Match": ovETag}).Code)

		_, _, err = deps.prov.Current(ctx)
		require.ErrorIs(t, err, ErrConfigInvalid)

		alETag := `"` + revisionString(al.UpdatedAt) + `"`
		assert.Equal(t, http.StatusNoContent,
			doPricingReq(t, h.HandleAliasByID, http.MethodDelete, "/api/v1/admin/pricing/aliases/"+al.ID, nil, map[string]string{"If-Match": alETag}).Code)

		res, _, err := deps.prov.Current(ctx)
		require.NoError(t, err)
		require.NotNil(t, res)
	})

	t.Run("delete against valid config that would invalidate it is still rejected", func(t *testing.T) {
		h, deps := newTestPricingHandlers(t)

		ovRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
			ModelKey:      "custom-valid-repair-boundary",
			Provider:      "custom",
			EffectiveFrom: "2026-12-01T00:00:00Z",
			InputPer1M:    "1",
			OutputPer1M:   "2",
		}, nil)
		require.Equal(t, http.StatusCreated, ovRec.Code)
		ovETag := ovRec.Header().Get("ETag")
		var ov store.PricingOverride
		require.NoError(t, json.Unmarshal(ovRec.Body.Bytes(), &ov))

		alRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
			Alias:    "valid-boundary-alias",
			ModelKey: "custom-valid-repair-boundary",
		}, nil)
		require.Equal(t, http.StatusCreated, alRec.Code)

		delRec := doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+ov.ID, nil, map[string]string{"If-Match": ovETag})
		assert.Equal(t, http.StatusBadRequest, delRec.Code)

		stillThere, err := deps.st.GetPricingOverride(ctx, ov.ID)
		require.NoError(t, err)
		assert.Equal(t, ov.ID, stillThere.ID)
	})
}

func TestHandlers_RejectsNormalisedFormShadowAliases(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	for _, alias := range []string{
		"anthropic/claude-sonnet-4-6",
		"claude-sonnet-4-6[1m]",
		"anthropic/claude-sonnet-4-6[1m]",
		"anthropic/opus",
	} {
		rec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
			Alias:    alias,
			ModelKey: "gpt-5.4",
		}, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "alias %q should be rejected, body=%s", alias, rec.Body.String())
	}

	aliases, err := deps.st.ListPricingAliases(context.Background())
	require.NoError(t, err)
	assert.Empty(t, aliases)

	// A genuinely new name is still accepted.
	okRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias:    "internal-fast",
		ModelKey: "claude-sonnet-4-6",
	}, nil)
	assert.Equal(t, http.StatusCreated, okRec.Code)
}

func assertStoreConfigValid(t *testing.T, st store.PricingConfigStore) {
	t.Helper()
	snap, err := LoadConfigSnapshot(context.Background(), st)
	require.NoError(t, err)
	require.NoError(t, validateCandidateConfig(snap.Overrides, snap.Aliases),
		"persisted pricing config must pass full resolver validation")
}

// TestHandlers_ConcurrentOverlappingOverridesSerialized drives the real
// HandleOverrides HTTP handler concurrently from two goroutines behind a start
// barrier (with per-iteration timeout). On PostgreSQL (-tags integration +
// SCION_TEST_POSTGRES_URL) this proves Handlers.mutate's LockPricingConfig
// prevents two overlapping overrides from both committing.
func TestHandlers_ConcurrentOverlappingOverridesSerialized(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	h.afterSnapshotHook = func() { time.Sleep(15 * time.Millisecond) }
	const iterations = 6

	for iter := 0; iter < iterations; iter++ {
		modelKey := fmt.Sprintf("custom-handler-overlap-%d", iter)
		effFroms := []string{"2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z"}

		start := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, 2)

		for i := 0; i < 2; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
					ModelKey:      modelKey,
					Provider:      "custom",
					EffectiveFrom: effFroms[idx],
					InputPer1M:    "1",
					OutputPer1M:   "2",
				}, nil)
				codes[idx] = rec.Code
			}()
		}

		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("iteration %d timed out (possible deadlock)", iter)
		}

		createdCount := 0
		for _, code := range codes {
			if code == http.StatusCreated {
				createdCount++
			}
		}
		assert.Equal(t, 1, createdCount, "iteration %d: expected exactly 1 overlapping create to succeed, codes=%v", iter, codes)
		assertStoreConfigValid(t, deps.st)
	}
}

// TestHandlers_ConcurrentOverrideDeleteVsAliasCreateSerialized drives the real
// HandleOverrideByID (DELETE) and HandleAliases (POST) handlers concurrently
// behind a start barrier (with per-iteration timeout). Proves Handlers.mutate's
// LockPricingConfig prevents deleting an override while a concurrent alias
// creation targeting it commits a dangling alias.
func TestHandlers_ConcurrentOverrideDeleteVsAliasCreateSerialized(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	h.afterSnapshotHook = func() { time.Sleep(15 * time.Millisecond) }
	const iterations = 6

	for iter := 0; iter < iterations; iter++ {
		modelKey := fmt.Sprintf("custom-handler-dangling-%d", iter)
		aliasName := fmt.Sprintf("alias-handler-dangling-%d", iter)

		ovRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
			ModelKey:      modelKey,
			Provider:      "custom",
			EffectiveFrom: "2027-01-01T00:00:00Z",
			InputPer1M:    "1",
			OutputPer1M:   "2",
		}, nil)
		require.Equal(t, http.StatusCreated, ovRec.Code)
		ovETag := ovRec.Header().Get("ETag")
		var ov store.PricingOverride
		require.NoError(t, json.Unmarshal(ovRec.Body.Bytes(), &ov))

		start := make(chan struct{})
		var wg sync.WaitGroup
		var delCode, aliasCode int
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-start
			rec := doPricingReq(t, h.HandleOverrideByID, http.MethodDelete, "/api/v1/admin/pricing/overrides/"+ov.ID, nil, map[string]string{"If-Match": ovETag})
			delCode = rec.Code
		}()

		go func() {
			defer wg.Done()
			<-start
			rec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
				Alias:    aliasName,
				ModelKey: modelKey,
			}, nil)
			aliasCode = rec.Code
		}()

		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("iteration %d timed out (possible deadlock)", iter)
		}

		assert.False(t, delCode == http.StatusNoContent && aliasCode == http.StatusCreated,
			"iteration %d: both override delete (204) and alias create (201) succeeded (dangling alias)", iter)
		assertStoreConfigValid(t, deps.st)
	}
}

func TestHandlers_TextFieldLengthCaps(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	overModel := strings.Repeat("a", pricingpkg.MaxConfigModelKeyLen+1)
	overProvider := strings.Repeat("p", pricingpkg.MaxConfigProviderLen+1)
	overNotes := strings.Repeat("n", pricingpkg.MaxConfigNotesLen+1)

	overrideBadCases := []struct {
		name string
		req  OverrideRequest
	}{
		{
			name: "model_key too long",
			req: OverrideRequest{
				ModelKey: overModel, Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
			},
		},
		{
			name: "provider too long",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: overProvider,
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
			},
		},
		{
			name: "service_tier too long",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic", ServiceTier: overProvider,
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
			},
		},
		{
			name: "notes too long",
			req: OverrideRequest{
				ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
				Notes: overNotes,
			},
		},
	}
	for _, tc := range overrideBadCases {
		t.Run("override_post_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", tc.req, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}

	aliasBadCases := []struct {
		name string
		req  AliasRequest
	}{
		{
			name: "alias too long",
			req:  AliasRequest{Alias: overModel, ModelKey: "claude-sonnet-4-6"},
		},
		{
			name: "model_key too long",
			req:  AliasRequest{Alias: "short-alias", ModelKey: overModel},
		},
		{
			name: "notes too long",
			req:  AliasRequest{Alias: "short-alias", ModelKey: "claude-sonnet-4-6", Notes: overNotes},
		},
	}
	for _, tc := range aliasBadCases {
		t.Run("alias_post_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", tc.req, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}

	// Nothing persisted on rejected POSTs.
	ovs, err := deps.st.ListPricingOverrides(context.Background())
	require.NoError(t, err)
	assert.Empty(t, ovs)
	als, err := deps.st.ListPricingAliases(context.Background())
	require.NoError(t, err)
	assert.Empty(t, als)

	// PUT enforces the same length caps on both overrides and aliases.
	ovRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
	}, nil)
	require.Equal(t, http.StatusCreated, ovRec.Code)
	ovETag := ovRec.Header().Get("ETag")
	var ov store.PricingOverride
	require.NoError(t, json.Unmarshal(ovRec.Body.Bytes(), &ov))

	putOvBad := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+ov.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
		Notes: overNotes,
	}, map[string]string{"If-Match": ovETag})
	assert.Equal(t, http.StatusBadRequest, putOvBad.Code)

	putOvBadTier := doPricingReq(t, h.HandleOverrideByID, http.MethodPut, "/api/v1/admin/pricing/overrides/"+ov.ID, OverrideRequest{
		ModelKey: "claude-sonnet-4-6", Provider: "anthropic", ServiceTier: overProvider,
		EffectiveFrom: "2026-12-01T00:00:00Z", InputPer1M: "1", OutputPer1M: "2",
	}, map[string]string{"If-Match": ovETag})
	assert.Equal(t, http.StatusBadRequest, putOvBadTier.Code)
	assert.Contains(t, putOvBadTier.Body.String(), "service_tier exceeds maximum length")

	alRec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
		Alias: "cap-test-alias", ModelKey: "claude-sonnet-4-6",
	}, nil)
	require.Equal(t, http.StatusCreated, alRec.Code)
	alETag := alRec.Header().Get("ETag")
	var al store.PricingAlias
	require.NoError(t, json.Unmarshal(alRec.Body.Bytes(), &al))

	putAlBad := doPricingReq(t, h.HandleAliasByID, http.MethodPut, "/api/v1/admin/pricing/aliases/"+al.ID, AliasRequest{
		Alias: "cap-test-alias", ModelKey: "claude-sonnet-4-6", Notes: overNotes,
	}, map[string]string{"If-Match": alETag})
	assert.Equal(t, http.StatusBadRequest, putAlBad.Code)
}

func TestHandlers_RejectsControlAndFormatRunesInCRUD(t *testing.T) {
	h, _ := newTestPricingHandlers(t)
	badTokens := []struct {
		name string
		val  string
	}{
		{"ESC", "m\x1b[2k"},
		{"newline", "m\nfake"},
		{"NUL", "m\x00x"},
		{"bidi_U+202E", "m\u202ex"},
		{"zero_width_U+200B", "m\u200bx"},
	}

	for _, tc := range badTokens {
		t.Run("override_model_key_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
				ModelKey:      tc.val,
				Provider:      "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z",
				InputPer1M:    "1",
				OutputPer1M:   "2",
			}, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
		t.Run("override_provider_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
				ModelKey:      "claude-sonnet-4-6",
				Provider:      tc.val,
				EffectiveFrom: "2026-12-01T00:00:00Z",
				InputPer1M:    "1",
				OutputPer1M:   "2",
			}, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
		t.Run("alias_"+tc.name, func(t *testing.T) {
			rec := doPricingReq(t, h.HandleAliases, http.MethodPost, "/api/v1/admin/pricing/aliases", AliasRequest{
				Alias:    tc.val,
				ModelKey: "claude-sonnet-4-6",
			}, nil)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}
