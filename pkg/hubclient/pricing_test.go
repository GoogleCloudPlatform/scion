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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPricingService_ExportAndImport(t *testing.T) {
	var gotIfMatch string
	var gotDryRun string
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == adminPricingExportPath:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"rev-7"`)
			w.Header().Set(headerPricingConfigValid, "false")
			valid := false
			_ = json.NewEncoder(w).Encode(pricing.ConfigDocument{
				Format:  pricing.ConfigFormat,
				Version: pricing.ConfigVersion,
				Source: &pricing.ConfigSource{
					HubRevision: 7,
					ExportedAt:  "2026-12-03T12:00:00Z",
					ConfigValid: &valid,
					ConfigError: "broken alias",
				},
				Overrides: []pricing.ConfigOverride{},
				Aliases:   []pricing.ConfigAlias{{Alias: "bad", ModelKey: "missing"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == adminPricingImportPath:
			gotIfMatch = r.Header.Get("If-Match")
			gotDryRun = r.URL.Query().Get("dry_run")
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"rev-8"`)
			_ = json.NewEncoder(w).Encode(PricingImportResponse{
				DryRun:           gotDryRun == "true",
				PreviousRevision: 7,
				PricingRevision:  8,
				Diff: PricingImportDiff{
					Aliases: PricingImportDiffSection{Added: 1, AddedKeys: []string{"corp-sonnet"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	ctx := context.Background()
	exp, err := c.Pricing().ExportConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"rev-7"`, exp.ETag)
	assert.False(t, exp.ConfigValid)
	require.NotNil(t, exp.Document)
	require.Len(t, exp.Document.Aliases, 1)

	payload := []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[{"alias":"corp-sonnet","model_key":"claude-sonnet-4-6"}]}`)
	imp, err := c.Pricing().ImportConfig(ctx, payload, PricingImportOptions{
		IfMatch: exp.ETag,
		DryRun:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, `"rev-7"`, gotIfMatch)
	assert.Equal(t, "true", gotDryRun)
	assert.Equal(t, payload, gotBody)
	assert.True(t, imp.DryRun)
	assert.Equal(t, int64(7), imp.PreviousRevision)
	assert.Equal(t, `"rev-8"`, imp.ETag)
	assert.Equal(t, 1, imp.Diff.Aliases.Added)
}

func TestPricingService_ImportValidationErrorPreservesProblems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{
			"error": {
				"code": "validation_error",
				"message": "/overrides/0/input_per_1m: negative input_per_1m rate \"-1\"",
				"details": {
					"problems": [
						{"location": "/overrides/0/input_per_1m", "message": "negative input_per_1m rate \"-1\""},
						{"location": "/aliases/0/model_key", "message": "unknown model"}
					]
				}
			}
		}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.Pricing().ImportConfig(context.Background(), []byte(`{}`), PricingImportOptions{IfMatch: `"rev-0"`})
	require.Error(t, err)
	var valErr *PricingImportValidationError
	require.True(t, errors.As(err, &valErr))
	assert.Equal(t, http.StatusBadRequest, valErr.StatusCode)
	require.Len(t, valErr.Problems, 2)
	assert.Equal(t, "/overrides/0/input_per_1m", valErr.Problems[0].Location)
	assert.Equal(t, "/aliases/0/model_key", valErr.Problems[1].Location)
}

func TestPricingService_ExportExceeds2MiBImportCapSucceeds(t *testing.T) {
	// Build a valid export payload larger than pricing.MaxConfigDocumentBytes (2 MiB)
	// to verify ExportConfig does not fail client-side at the 2 MiB import limit.
	padding := make([]byte, pricing.MaxConfigDocumentBytes+4096)
	for i := range padding {
		padding[i] = 'a'
	}
	bigDoc := pricing.ConfigDocument{
		Format:  pricing.ConfigFormat,
		Version: pricing.ConfigVersion,
		Overrides: []pricing.ConfigOverride{
			{
				ModelKey:      "claude-sonnet-4-6",
				Provider:      "anthropic",
				EffectiveFrom: "2026-12-01T00:00:00Z",
				InputPer1M:    "2",
				OutputPer1M:   "10",
				Notes:         string(padding),
			},
		},
		Aliases: []pricing.ConfigAlias{},
	}
	rawBig, err := json.Marshal(bigDoc)
	require.NoError(t, err)
	require.Greater(t, len(rawBig), pricing.MaxConfigDocumentBytes)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"rev-12"`)
		w.Header().Set(headerPricingConfigValid, "true")
		_, _ = w.Write(rawBig)
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	res, err := c.Pricing().ExportConfig(context.Background())
	require.NoError(t, err)
	assert.Equal(t, `"rev-12"`, res.ETag)
	assert.Greater(t, len(res.Raw), pricing.MaxConfigDocumentBytes)
}

func TestPricingService_ImportConfig_DecodesChangedDetailsAndZeroRateKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"rev-2"`)
		_, _ = w.Write([]byte(`{
			"dry_run": true,
			"previous_revision": 1,
			"pricing_revision": 1,
			"diff": {
				"overrides": {
					"added": 1,
					"changed": 1,
					"removed": 0,
					"unchanged": 0,
					"added_keys": ["new-zero|default|0|100|2026-12-01T00:00:00Z"],
					"changed_keys": ["claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z"],
					"added_details": [{
						"key": "new-zero|default|0|100|2026-12-01T00:00:00Z",
						"fields": [
							{"field": "input_per_1m", "value": "15"},
							{"field": "output_per_1m", "value": "0", "zero_rate": true}
						]
					}],
					"changed_details": [{
						"key": "claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z",
						"changes": [{"field": "input_per_1m", "old": "3", "new": "0", "zero_rate": true}]
					}],
					"zero_rate_keys": ["claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z", "new-zero|default|0|100|2026-12-01T00:00:00Z"]
				},
				"aliases": {"added": 0, "changed": 0, "removed": 0, "unchanged": 0}
			}
		}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	res, err := c.Pricing().ImportConfig(context.Background(), []byte(`{}`), PricingImportOptions{
		IfMatch: `"rev-1"`,
		DryRun:  true,
	})
	require.NoError(t, err)
	require.Len(t, res.Diff.Overrides.AddedDetails, 1)
	assert.Equal(t, "input_per_1m", res.Diff.Overrides.AddedDetails[0].Fields[0].Field)
	assert.Equal(t, "15", res.Diff.Overrides.AddedDetails[0].Fields[0].Value)
	assert.Equal(t, "output_per_1m", res.Diff.Overrides.AddedDetails[0].Fields[1].Field)
	assert.Equal(t, "0", res.Diff.Overrides.AddedDetails[0].Fields[1].Value)
	assert.True(t, res.Diff.Overrides.AddedDetails[0].Fields[1].ZeroRate)
	require.Len(t, res.Diff.Overrides.ChangedDetails, 1)
	assert.Equal(t, "input_per_1m", res.Diff.Overrides.ChangedDetails[0].Changes[0].Field)
	assert.Equal(t, "3", res.Diff.Overrides.ChangedDetails[0].Changes[0].Old)
	assert.Equal(t, "0", res.Diff.Overrides.ChangedDetails[0].Changes[0].New)
	assert.True(t, res.Diff.Overrides.ChangedDetails[0].Changes[0].ZeroRate)
	assert.Len(t, res.Diff.Overrides.ZeroRateKeys, 2)
}
