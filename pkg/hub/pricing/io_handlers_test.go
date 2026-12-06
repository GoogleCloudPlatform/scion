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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pricingpkg "github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doRawPricingReq(t *testing.T, handler http.HandlerFunc, method, target string, rawBody []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestHandlers_ExportImport_ExperimentAndAuthz(t *testing.T) {
	h, deps := newTestPricingHandlers(t)

	// Experiment off => 404.
	deps.expEnabled = false
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleExport, http.MethodGet, "/api/v1/admin/pricing/export", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, doPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", nil, nil).Code)

	// Experiment on, write denied => 403 on import.
	deps.expEnabled = true
	deps.writeAllow = false
	assert.Equal(t, http.StatusForbidden, doPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", map[string]any{}, map[string]string{"If-Match": `"rev-0"`}).Code)

	// Method not allowed => 405.
	deps.writeAllow = true
	assert.Equal(t, http.StatusMethodNotAllowed, doPricingReq(t, h.HandleExport, http.MethodPost, "/api/v1/admin/pricing/export", nil, nil).Code)
	assert.Equal(t, http.StatusMethodNotAllowed, doPricingReq(t, h.HandleImport, http.MethodGet, "/api/v1/admin/pricing/import", nil, nil).Code)
}

func TestHandlers_Import_CASAndBodyLimits(t *testing.T) {
	h, _ := newTestPricingHandlers(t)
	validDoc := []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`)

	// Missing If-Match => 428.
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", validDoc, nil)
	assert.Equal(t, http.StatusPreconditionRequired, rec.Code)

	// Weak ETag, wildcard, malformed => 400.
	for _, bad := range []string{`W/"rev-0"`, `"*"`, `*`, `"bad"`, `"rev-abc"`, `"rev--1"`} {
		rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", validDoc, map[string]string{"If-Match": bad})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "If-Match=%s", bad)
	}

	// Stale revision => 412.
	rec = doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", validDoc, map[string]string{"If-Match": `"rev-99"`})
	assert.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// Invalid dry_run query param => 400.
	rec = doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import?dry_run=notabool", validDoc, map[string]string{"If-Match": `"rev-0"`})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Oversized body => 413.
	oversized := bytes.Repeat([]byte(" "), pricingpkg.MaxConfigDocumentBytes+10)
	rec = doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", oversized, map[string]string{"If-Match": `"rev-0"`})
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

func TestHandlers_Import_ValidationErrorsAndLocationsPersistNothing(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// Seed one override so we can verify nothing changes on failed imports.
	seedRec := doPricingReq(t, h.HandleOverrides, http.MethodPost, "/api/v1/admin/pricing/overrides", OverrideRequest{
		ModelKey:      "claude-sonnet-4-6",
		Provider:      "anthropic",
		EffectiveFrom: "2026-12-01T00:00:00Z",
		InputPer1M:    "2",
		OutputPer1M:   "10",
	}, nil)
	require.Equal(t, http.StatusCreated, seedRec.Code)

	revBefore, err := deps.st.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	etag := `"rev-1"`

	badDocs := []struct {
		name         string
		body         string
		wantLocation string
	}{
		{
			name:         "unknown top-level field",
			body:         `{"format":"scion.pricing-config","version":1,"unknown_key":123}`,
			wantLocation: "/unknown_key",
		},
		{
			name:         "wrong format",
			body:         `{"format":"wrong","version":1}`,
			wantLocation: "/format",
		},
		{
			name:         "unsupported version",
			body:         `{"format":"scion.pricing-config","version":99}`,
			wantLocation: "/version",
		},
		{
			name: "field validation error with location",
			body: `{
				"format": "scion.pricing-config",
				"version": 1,
				"overrides": [{
					"model_key": "claude-sonnet-4-6",
					"provider": "anthropic",
					"effective_from": "2026-12-01T00:00:00Z",
					"input_per_1m": "-5",
					"output_per_1m": "10"
				}],
				"aliases": [{"alias": "bad-alias", "model_key": "no-such-model"}]
			}`,
			wantLocation: "/overrides/0/input_per_1m",
		},
	}

	for _, tc := range badDocs {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", []byte(tc.body), map[string]string{"If-Match": etag})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			var errResp struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Details struct {
						Problems []pricingpkg.ConfigProblem `json:"problems"`
					} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			require.NotEmpty(t, errResp.Error.Details.Problems)
			found := false
			for _, p := range errResp.Error.Details.Problems {
				if p.Location == tc.wantLocation {
					found = true
					break
				}
			}
			assert.True(t, found, "expected problem at %q, got %+v", tc.wantLocation, errResp.Error.Details.Problems)

			// Verify nothing was persisted.
			revNow, err := deps.st.GetPricingConfigRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, revBefore, revNow)
			ovs, err := deps.st.ListPricingOverrides(ctx)
			require.NoError(t, err)
			require.Len(t, ovs, 1)
			assert.Equal(t, "2", ovs[0].InputPer1M)
		})
	}
}

func TestHandlers_ExportImport_DryRunRoundTripAndProspectiveRepricing(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// 1. Export initial empty state.
	exp0 := doPricingReq(t, h.HandleExport, http.MethodGet, "/api/v1/admin/pricing/export", nil, nil)
	require.Equal(t, http.StatusOK, exp0.Code)
	assert.Equal(t, `"rev-0"`, exp0.Header().Get("ETag"))
	assert.Equal(t, "true", exp0.Header().Get(HeaderPricingConfigValid))
	var doc0 pricingpkg.ConfigDocument
	require.NoError(t, json.Unmarshal(exp0.Body.Bytes(), &doc0))
	assert.Equal(t, pricingpkg.ConfigFormat, doc0.Format)
	assert.Equal(t, pricingpkg.ConfigVersion, doc0.Version)
	assert.Empty(t, doc0.Overrides)
	assert.Empty(t, doc0.Aliases)
	require.NotNil(t, doc0.Source)
	assert.Equal(t, int64(0), doc0.Source.HubRevision)

	// 2. Dry-run import of a new config => returns diff, writes nothing.
	importDoc := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"source": {"hub_revision": 999, "exported_at": "2026-01-01T00:00:00Z"},
		"overrides": [
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"service_tier": "default",
				"context_tier_threshold_tokens": 0,
				"effective_from": "2026-12-01T00:00:00Z",
				"effective_to": "2027-06-01T00:00:00Z",
				"input_per_1m": "2.250",
				"output_per_1m": "11.50",
				"cache_read_per_1m": "0.20",
				"priority": 120,
				"notes": "Enterprise discount"
			}
		],
		"aliases": [
			{
				"alias": "corp-sonnet",
				"model_key": "claude-sonnet-4-6",
				"notes": "Default corporate alias"
			}
		]
	}`)

	dryRec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import?dry_run=true", importDoc, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryResp ImportResponse
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryResp))
	assert.True(t, dryResp.DryRun)
	assert.Equal(t, int64(0), dryResp.PreviousRevision)
	assert.Equal(t, int64(0), dryResp.PricingRevision)
	assert.Equal(t, 1, dryResp.Diff.Overrides.Added)
	assert.Equal(t, 1, dryResp.Diff.Aliases.Added)
	assert.Equal(t, []string{"corp-sonnet"}, dryResp.Diff.Aliases.AddedKeys)

	// Confirm dry-run persisted nothing.
	rev, err := deps.st.GetPricingConfigRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rev)
	ovs, err := deps.st.ListPricingOverrides(ctx)
	require.NoError(t, err)
	assert.Empty(t, ovs)

	// 3. Apply import => bumps revision, sets created_by, refreshes provider.
	deps.caller = CallerIdentity{UserID: "importer-42", Email: "importer@example.com"}
	applyRec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", importDoc, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, applyRec.Code, applyRec.Body.String())
	assert.Equal(t, `"rev-1"`, applyRec.Header().Get("ETag"))
	var applyResp ImportResponse
	require.NoError(t, json.Unmarshal(applyRec.Body.Bytes(), &applyResp))
	assert.False(t, applyResp.DryRun)
	assert.Equal(t, int64(0), applyResp.PreviousRevision)
	assert.Equal(t, int64(1), applyResp.PricingRevision)

	// Check provenance (created_by) and canonical values in store.
	ovs, err = deps.st.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, ovs, 1)
	assert.Equal(t, "importer-42", ovs[0].CreatedBy)
	assert.Equal(t, "2.25", ovs[0].InputPer1M)
	assert.Equal(t, "11.5", ovs[0].OutputPer1M)
	assert.Equal(t, 120, ovs[0].Priority)
	assert.Equal(t, "Enterprise discount", ovs[0].Notes)

	als, err := deps.st.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 1)
	assert.Equal(t, "importer-42", als[0].CreatedBy)
	assert.Equal(t, "Default corporate alias", als[0].Notes)

	// Prospective repricing: provider sees revision 1 and prices alias via override.
	inTok := int64(1_000_000)
	priced, provRev, provErr := deps.prov.PriceUsage(ctx, pricingpkg.UsageInput{
		Model:   "corp-sonnet",
		EventTS: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
		Calls:   1,
		Input:   &inTok,
	})
	require.NoError(t, provErr)
	assert.Equal(t, int64(1), provRev)
	assert.Equal(t, pricingpkg.CostSourceOverride, priced.CostSource)
	assert.Equal(t, "2.25", formatRatUSD(priced.TotalCostUSD))

	// 4. Round-trip: export -> re-import gives identical stored config (0 added/changed/removed).
	exp1 := doPricingReq(t, h.HandleExport, http.MethodGet, "/api/v1/admin/pricing/export", nil, nil)
	require.Equal(t, http.StatusOK, exp1.Code)
	etag1 := exp1.Header().Get("ETag")
	assert.Equal(t, `"rev-1"`, etag1)
	// Exported JSON must not contain IDs or created_by.
	assert.NotContains(t, exp1.Body.String(), `"created_by"`)
	assert.NotContains(t, exp1.Body.String(), `"updated_at"`)

	rtRec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", exp1.Body.Bytes(), map[string]string{"If-Match": etag1})
	require.Equal(t, http.StatusOK, rtRec.Code, rtRec.Body.String())
	var rtResp ImportResponse
	require.NoError(t, json.Unmarshal(rtRec.Body.Bytes(), &rtResp))
	assert.Equal(t, 0, rtResp.Diff.Overrides.Added)
	assert.Equal(t, 0, rtResp.Diff.Overrides.Changed)
	assert.Equal(t, 0, rtResp.Diff.Overrides.Removed)
	assert.Equal(t, 1, rtResp.Diff.Overrides.Unchanged)
	assert.Equal(t, 0, rtResp.Diff.Aliases.Added)
	assert.Equal(t, 0, rtResp.Diff.Aliases.Changed)
	assert.Equal(t, 0, rtResp.Diff.Aliases.Removed)
	assert.Equal(t, 1, rtResp.Diff.Aliases.Unchanged)

	exp2 := doPricingReq(t, h.HandleExport, http.MethodGet, "/api/v1/admin/pricing/export", nil, nil)
	require.Equal(t, http.StatusOK, exp2.Code)
	var d1, d2 pricingpkg.ConfigDocument
	require.NoError(t, json.Unmarshal(exp1.Body.Bytes(), &d1))
	require.NoError(t, json.Unmarshal(exp2.Body.Bytes(), &d2))
	assert.Equal(t, d1.Overrides, d2.Overrides)
	assert.Equal(t, d1.Aliases, d2.Aliases)
}

func TestHandlers_ExportImport_InvalidStoredConfigRecoveryAndNoRepairRule(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// Corrupt stored config directly in store (dangling alias targeting unknown model).
	_, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:    "broken-alias",
		ModelKey: "nonexistent-model-xyz",
	})
	require.NoError(t, err)
	_, _, provErr := deps.prov.Refresh(ctx)
	require.ErrorIs(t, provErr, ErrConfigInvalid)

	// 1. Export STILL succeeds when stored config is invalid, flagging it invalid.
	expRec := doPricingReq(t, h.HandleExport, http.MethodGet, "/api/v1/admin/pricing/export", nil, nil)
	require.Equal(t, http.StatusOK, expRec.Code, expRec.Body.String())
	assert.Equal(t, "false", expRec.Header().Get(HeaderPricingConfigValid))
	etag := expRec.Header().Get("ETag")
	require.True(t, strings.HasPrefix(etag, `"rev-`))

	var expDoc pricingpkg.ConfigDocument
	require.NoError(t, json.Unmarshal(expRec.Body.Bytes(), &expDoc))
	require.NotNil(t, expDoc.Source)
	require.NotNil(t, expDoc.Source.ConfigValid)
	assert.False(t, *expDoc.Source.ConfigValid)
	assert.NotEmpty(t, expDoc.Source.ConfigError)
	require.Len(t, expDoc.Aliases, 1)
	assert.Equal(t, "broken-alias", expDoc.Aliases[0].Alias)

	// 2. Importing an INVALID document over the invalid stored config is STILL
	// rejected (repair rule MUST NOT apply to import).
	invalidImport := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [],
		"aliases": [{"alias": "still-broken", "model_key": "still-nonexistent"}]
	}`)
	badRec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", invalidImport, map[string]string{"If-Match": etag})
	assert.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())

	// Stored config must still have the original broken alias untouched.
	als, err := deps.st.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 1)
	assert.Equal(t, "broken-alias", als[0].Alias)

	// 3. Importing a VALID document replaces the invalid stored config and
	// restores the runtime provider immediately.
	validImport := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [],
		"aliases": [{"alias": "repaired-alias", "model_key": "claude-sonnet-4-6"}]
	}`)
	okRec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", validImport, map[string]string{"If-Match": etag})
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	res, rev, err := deps.prov.Current(ctx)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, int64(2), rev)
}

func TestHandlers_ImportMutationPlan_NoRepairRuleGuard(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// Seed an invalid stored config directly (dangling alias).
	_, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
		Alias:    "stored-broken",
		ModelKey: "nonexistent-model-a",
	})
	require.NoError(t, err)

	// Reach mutate directly with buildImportPlan and an invalid candidate
	// (unmasked by ParseAndValidateConfigDocument). Because buildImportPlan
	// sets isDelete: false, the repair rule MUST NOT apply and validation
	// must reject the candidate.
	var prevRev int64
	var diff ImportDiff
	invalidCandAliases := []*store.PricingAlias{
		{Alias: "still-broken", ModelKey: "nonexistent-model-b"},
	}
	_, valErr, txErr := h.mutate(ctx, h.buildImportPlan(ctx, 1, nil, invalidCandAliases, &prevRev, &diff))
	require.Error(t, valErr, "mutate must reject invalid import candidate even when stored config is invalid")
	require.Error(t, txErr)

	// Stored config must remain untouched.
	als, err := deps.st.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, als, 1)
	assert.Equal(t, "stored-broken", als[0].Alias)
}

type failOnRefreshPricingStore struct {
	store.PricingConfigStore
	fail bool
}

func (f *failOnRefreshPricingStore) GetPricingConfigRevision(ctx context.Context) (int64, error) {
	if f.fail {
		return 0, errors.New("injected refresh store failure")
	}
	return f.PricingConfigStore.GetPricingConfigRevision(ctx)
}

func TestHandlers_Import_ReturnsWrittenRevisionWhenRefreshFails(t *testing.T) {
	st := newTestCompositeStore(t)
	wrapped := &failOnRefreshPricingStore{PricingConfigStore: st}
	prov := NewProvider(wrapped)
	// Warm cache at rev 0 so Refresh failure falls back to cached rev 0.
	_, rev0, err := prov.Current(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(0), rev0)

	deps := &testDeps{
		st:         st,
		prov:       prov,
		expEnabled: true,
		writeAllow: true,
		caller:     CallerIdentity{UserID: "admin-1", Email: "admin@example.com"},
	}
	h := NewHandlers(deps)
	h.afterCommitHook = func() {
		wrapped.fail = true
	}

	doc := []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[{"alias":"corp-s","model_key":"claude-sonnet-4-6"}]}`)
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, `"rev-1"`, rec.Header().Get("ETag"))

	var resp ImportResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(0), resp.PreviousRevision)
	assert.Equal(t, int64(1), resp.PricingRevision)
}

func TestHandlers_Import_ReturnsWrittenRevisionWhenConcurrentCommitPrecedesRefresh(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// Between commit (rev 1) and Provider().Refresh(ctx), another admin commits rev 2.
	h.afterCommitHook = func() {
		_, err := deps.st.CreatePricingAlias(ctx, &store.PricingAlias{
			Alias:    "concurrent-alias",
			ModelKey: "claude-sonnet-4-6",
		})
		require.NoError(t, err)
	}

	doc := []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[{"alias":"first-alias","model_key":"claude-sonnet-4-6"}]}`)
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	// Response must report rev 1 (written by this import), NOT rev 2 from the concurrent commit.
	assert.Equal(t, `"rev-1"`, rec.Header().Get("ETag"))

	var resp ImportResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(0), resp.PreviousRevision)
	assert.Equal(t, int64(1), resp.PricingRevision)

	// Meanwhile the provider refreshed to rev 2.
	_, provRev, err := deps.prov.Current(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), provRev)
}

type trackingOversizedReader struct {
	remaining int
	totalRead int
}

func (r *trackingOversizedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, errors.New("unexpected read past end")
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = ' '
	}
	r.remaining -= n
	r.totalRead += n
	return n, nil
}

func TestHandlers_Import_MaxBytesReaderStopsEarly(t *testing.T) {
	h, _ := newTestPricingHandlers(t)
	// Stream 4 MiB (> 2 MiB cap) and assert http.MaxBytesReader stops reading
	// immediately past the 2 MiB boundary rather than buffering all 4 MiB.
	const totalStream = pricingpkg.MaxConfigDocumentBytes + (2 << 20)
	tr := &trackingOversizedReader{remaining: totalStream}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/pricing/import", tr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", `"rev-0"`)
	rec := httptest.NewRecorder()
	h.HandleImport(rec, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.LessOrEqual(t, tr.totalRead, pricingpkg.MaxConfigDocumentBytes+8192,
		"MaxBytesReader must halt reading near 2 MiB instead of buffering entire stream")
}

func TestHandlers_Import_DryRunStaleIfMatchReturns412(t *testing.T) {
	h, _ := newTestPricingHandlers(t)
	validDoc := []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`)

	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import?dry_run=true", validDoc, map[string]string{"If-Match": `"rev-99"`})
	assert.Equal(t, http.StatusPreconditionFailed, rec.Code)
}

func TestCappedQuotedKeys(t *testing.T) {
	assert.Nil(t, cappedQuotedKeys(nil, 50))
	assert.Equal(t, []string{`"a"`, `"b\tc"`}, cappedQuotedKeys([]string{"a", "b\tc"}, 50))

	many := make([]string, 55)
	for i := range many {
		many[i] = fmt.Sprintf("key-%02d", i)
	}
	got := cappedQuotedKeys(many, 50)
	require.Len(t, got, 51)
	assert.Equal(t, `"key-00"`, got[0])
	assert.Equal(t, `"key-49"`, got[49])
	assert.Equal(t, "... (+5 more)", got[50])
}

func TestHandlers_Import_LogsCappedQuotedKeysWithActorAndRevision(t *testing.T) {
	h, _ := newTestPricingHandlers(t)

	var logBuf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })

	// Import 1: add an override and an alias.
	doc1 := []byte(`{
		"format":"scion.pricing-config",
		"version":1,
		"overrides":[{
			"model_key":"claude-sonnet-4-6",
			"provider":"anthropic",
			"effective_from":"2026-12-01T00:00:00Z",
			"input_per_1m":"3.00",
			"output_per_1m":"15.00"
		}],
		"aliases":[{
			"alias":"audit-alias",
			"model_key":"claude-sonnet-4-6"
		}]
	}`)
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc1, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Parse the JSON log line for "pricing config imported".
	var found map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["msg"] == "pricing config imported" {
			found = entry
		}
	}
	require.NotNil(t, found, "expected 'pricing config imported' log entry, got: %s", logBuf.String())
	assert.Equal(t, "admin-user-1", found["actor_id"])
	assert.Equal(t, float64(1), found["pricing_revision"])
	assert.Equal(t, float64(0), found["previous_revision"])
	assert.Equal(t, []any{`"claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z"`}, found["overrides_added_keys"])
	assert.Equal(t, []any{`"audit-alias"`}, found["aliases_added_keys"])
}

func TestHandlers_Import_DryRunDiffDetailsAndZeroRateFlags(t *testing.T) {
	h, _ := newTestPricingHandlers(t)

	// Seed revision 1 with an override and an alias.
	doc1 := []byte(`{
		"format":"scion.pricing-config",
		"version":1,
		"overrides":[{
			"model_key":"claude-sonnet-4-6",
			"provider":"anthropic",
			"effective_from":"2026-12-01T00:00:00Z",
			"input_per_1m":"3",
			"output_per_1m":"15",
			"notes":"initial"
		}],
		"aliases":[{
			"alias":"corp-default",
			"model_key":"claude-sonnet-4-6"
		}]
	}`)
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc1, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Dry-run import that:
	// - changes claude-sonnet-4-6 input_per_1m from 3 -> 0 (zero rate!) and notes
	// - adds a new override with output_per_1m = 0 (zero rate!)
	// - changes corp-default alias target
	doc2 := []byte(`{
		"format":"scion.pricing-config",
		"version":1,
		"overrides":[
			{
				"model_key":"claude-sonnet-4-6",
				"provider":"anthropic",
				"effective_from":"2026-12-01T00:00:00Z",
				"input_per_1m":"0",
				"output_per_1m":"15",
				"notes":"promo zero"
			},
			{
				"model_key":"claude-opus-4-6",
				"provider":"anthropic",
				"effective_from":"2026-12-01T00:00:00Z",
				"input_per_1m":"15",
				"output_per_1m":"0"
			}
		],
		"aliases":[{
			"alias":"corp-default",
			"model_key":"claude-opus-4-6"
		}]
	}`)
	rec = doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import?dry_run=true", doc2, map[string]string{"If-Match": `"rev-1"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp ImportResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.DryRun)
	assert.Equal(t, 1, resp.Diff.Overrides.Added)
	assert.Equal(t, 1, resp.Diff.Overrides.Changed)
	assert.ElementsMatch(t, []string{
		"claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z",
		"claude-opus-4-6|default|0|100|2026-12-01T00:00:00Z",
	}, resp.Diff.Overrides.ZeroRateKeys)

	require.Len(t, resp.Diff.Overrides.AddedDetails, 1)
	addedOv := resp.Diff.Overrides.AddedDetails[0]
	assert.Equal(t, "claude-opus-4-6|default|0|100|2026-12-01T00:00:00Z", addedOv.Key)
	assert.Equal(t, []ImportAddedField{
		{Field: "input_per_1m", Value: "15", ZeroRate: false},
		{Field: "output_per_1m", Value: "0", ZeroRate: true},
	}, addedOv.Fields)

	require.Len(t, resp.Diff.Overrides.ChangedDetails, 1)
	ovDetail := resp.Diff.Overrides.ChangedDetails[0]
	assert.Equal(t, "claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z", ovDetail.Key)
	assert.Equal(t, []ImportFieldChange{
		{Field: "input_per_1m", Old: "3", New: "0", ZeroRate: true},
		{Field: "notes", Old: "initial", New: "promo zero"},
	}, ovDetail.Changes)

	require.Len(t, resp.Diff.Aliases.ChangedDetails, 1)
	alDetail := resp.Diff.Aliases.ChangedDetails[0]
	assert.Equal(t, "corp-default", alDetail.Key)
	assert.Equal(t, []ImportFieldChange{
		{Field: "model_key", Old: "claude-sonnet-4-6", New: "claude-opus-4-6"},
	}, alDetail.Changes)
}

func TestHandlers_Import_PreservesCreatedMetadataForUnchangedRows(t *testing.T) {
	h, deps := newTestPricingHandlers(t)
	ctx := context.Background()

	// Original admin seeds two overrides and two aliases.
	deps.caller = CallerIdentity{UserID: "admin-orig", Email: "orig@example.com"}

	doc1 := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"service_tier": "default",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": "3",
				"output_per_1m": "15",
				"notes": "keep-unchanged"
			},
			{
				"model_key": "claude-opus-4-6",
				"provider": "anthropic",
				"service_tier": "default",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": "15",
				"output_per_1m": "75",
				"notes": "will-change"
			}
		],
		"aliases": [
			{"alias": "keep-alias", "model_key": "claude-sonnet-4-6", "notes": "unchanged"},
			{"alias": "change-alias", "model_key": "claude-sonnet-4-6", "notes": "v1"}
		]
	}`)
	rec := doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc1, map[string]string{"If-Match": `"rev-0"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	origOvs, err := deps.st.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, origOvs, 2)
	origOvByModel := map[string]*store.PricingOverride{}
	for _, ov := range origOvs {
		origOvByModel[ov.ModelKey] = ov
	}

	origAls, err := deps.st.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, origAls, 2)
	origAlByName := map[string]*store.PricingAlias{}
	for _, al := range origAls {
		origAlByName[al.Alias] = al
	}

	// Ensure wall clock advances past microsecond precision before the second import.
	time.Sleep(5 * time.Millisecond)

	// Second admin imports: 1 unchanged + 1 changed + 1 added override,
	// and 1 unchanged + 1 changed + 1 added alias.
	deps.caller = CallerIdentity{UserID: "admin-importer", Email: "importer@example.com"}

	doc2 := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"service_tier": "default",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": "3",
				"output_per_1m": "15",
				"notes": "keep-unchanged"
			},
			{
				"model_key": "claude-opus-4-6",
				"provider": "anthropic",
				"service_tier": "default",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": "12",
				"output_per_1m": "75",
				"notes": "will-change"
			},
			{
				"model_key": "claude-haiku-4-5-20251001",
				"provider": "anthropic",
				"service_tier": "default",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": "0.8",
				"output_per_1m": "4"
			}
		],
		"aliases": [
			{"alias": "keep-alias", "model_key": "claude-sonnet-4-6", "notes": "unchanged"},
			{"alias": "change-alias", "model_key": "claude-sonnet-4-6", "notes": "v2"},
			{"alias": "new-alias", "model_key": "claude-haiku-4-5-20251001"}
		]
	}`)
	rec = doRawPricingReq(t, h.HandleImport, http.MethodPost, "/api/v1/admin/pricing/import", doc2, map[string]string{"If-Match": `"rev-1"`})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	afterOvs, err := deps.st.ListPricingOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, afterOvs, 3)
	afterOvByModel := map[string]*store.PricingOverride{}
	for _, ov := range afterOvs {
		afterOvByModel[ov.ModelKey] = ov
	}

	// Unchanged override preserves original created_by and created_at.
	unchangedOv := afterOvByModel["claude-sonnet-4-6"]
	assert.Equal(t, "admin-orig", unchangedOv.CreatedBy)
	assert.True(t, unchangedOv.CreatedAt.Equal(origOvByModel["claude-sonnet-4-6"].CreatedAt),
		"unchanged override created_at changed: got %v, want %v", unchangedOv.CreatedAt, origOvByModel["claude-sonnet-4-6"].CreatedAt)

	// Changed and added overrides record the importing admin and a newer created_at.
	changedOv := afterOvByModel["claude-opus-4-6"]
	assert.Equal(t, "admin-importer", changedOv.CreatedBy)
	assert.True(t, changedOv.CreatedAt.After(origOvByModel["claude-opus-4-6"].CreatedAt))

	addedOv := afterOvByModel["claude-haiku-4-5-20251001"]
	assert.Equal(t, "admin-importer", addedOv.CreatedBy)
	assert.True(t, addedOv.CreatedAt.After(origOvByModel["claude-sonnet-4-6"].CreatedAt))

	afterAls, err := deps.st.ListPricingAliases(ctx)
	require.NoError(t, err)
	require.Len(t, afterAls, 3)
	afterAlByName := map[string]*store.PricingAlias{}
	for _, al := range afterAls {
		afterAlByName[al.Alias] = al
	}

	// Unchanged alias preserves original created_by and created_at.
	unchangedAl := afterAlByName["keep-alias"]
	assert.Equal(t, "admin-orig", unchangedAl.CreatedBy)
	assert.True(t, unchangedAl.CreatedAt.Equal(origAlByName["keep-alias"].CreatedAt),
		"unchanged alias created_at changed: got %v, want %v", unchangedAl.CreatedAt, origAlByName["keep-alias"].CreatedAt)

	// Changed and added aliases record the importing admin and a newer created_at.
	changedAl := afterAlByName["change-alias"]
	assert.Equal(t, "admin-importer", changedAl.CreatedBy)
	assert.True(t, changedAl.CreatedAt.After(origAlByName["change-alias"].CreatedAt))

	addedAl := afterAlByName["new-alias"]
	assert.Equal(t, "admin-importer", addedAl.CreatedBy)
	assert.True(t, addedAl.CreatedAt.After(origAlByName["keep-alias"].CreatedAt))
}
