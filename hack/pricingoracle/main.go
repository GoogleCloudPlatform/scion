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

// Command pricingoracle evaluates a JSON batch of usage rows against the real
// Go pkg/pricing.Resolver and emits exact rational strings (Rat.RatString())
// for offline parity testing of the BigQuery usage_priced SQL views
// (curatesim/pricingsim.py).
package main

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

type oracleInput struct {
	Snapshots       []*pricing.Snapshot `json:"snapshots"`
	Overrides       []pricing.PriceRow  `json:"overrides"`
	Rows            []usageRowInput     `json:"rows"`
	Groups          map[string][]string `json:"groups,omitempty"`
	ValidateOnlyErr bool                `json:"validate_only_err,omitempty"`
}

type usageRowInput struct {
	RowKey               string `json:"row_key"`
	Model                string `json:"model"`
	ServiceTier          string `json:"service_tier"`
	EventTS              string `json:"event_ts"`
	Calls                int64  `json:"calls"`
	Input                *int64 `json:"input"`
	Output               *int64 `json:"output"`
	CacheRead            *int64 `json:"cache_read"`
	CacheWrite           *int64 `json:"cache_write"`
	CacheWrite1h         *int64 `json:"cache_write_1h"`
	ContextInputTotal    *int64 `json:"context_input_total"`
	ReportedCostMicros   *int64 `json:"reported_cost_micros"`
	ReportedCostCurrency string `json:"reported_cost_currency"`
}

type pricedRowOutput struct {
	RowKey              string  `json:"row_key"`
	CostSource          string  `json:"cost_source"`
	CanonicalModel      string  `json:"canonical_model"`
	PricingSource       *string `json:"pricing_source"`
	MatchedServiceTier  *string `json:"matched_service_tier"`
	MatchedThreshold    *int64  `json:"matched_context_tier_threshold_tokens"`
	MatchedPriority     *int    `json:"matched_priority"`
	SummableTokens      int64   `json:"summable_tokens"`
	UnpricedTokens      int64   `json:"unpriced_tokens"`
	UnpricedReason      *string `json:"unpriced_reason"`
	Malformed           bool    `json:"malformed"`
	TotalCostUSD        *string `json:"total_cost_usd"`
	InputCostUSD        *string `json:"input_cost_usd"`
	OutputCostUSD       *string `json:"output_cost_usd"`
	CacheReadCostUSD    *string `json:"cache_read_cost_usd"`
	CacheWrite5mCostUSD *string `json:"cache_write_5m_cost_usd"`
	CacheWrite1hCostUSD *string `json:"cache_write_1h_cost_usd"`
	CacheSavingsUSD     *string `json:"cache_savings_usd"`
}

type groupOutput struct {
	TotalCostUSD      *string `json:"total_cost_usd"`
	PricedSubtotalUSD string  `json:"priced_subtotal_usd"`
	UnpricedTokens    int64   `json:"unpriced_tokens"`
	UnpricedRows      int64   `json:"unpriced_rows"`
	PricedRows        int64   `json:"priced_rows"`
	CacheSavingsUSD   string  `json:"cache_savings_usd"`
}

type oracleOutput struct {
	ValidationError string                 `json:"validation_error,omitempty"`
	Rows            []pricedRowOutput      `json:"rows,omitempty"`
	Groups          map[string]groupOutput `json:"groups,omitempty"`
}

func ratToExactString(r *big.Rat) *string {
	if r == nil {
		return nil
	}
	s := r.RatString()
	return &s
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func main() {
	var in oracleInput
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		fmt.Fprintf(os.Stderr, "pricingoracle: decode stdin: %v\n", err)
		os.Exit(1)
	}

	var opts []pricing.ResolverOption
	if len(in.Overrides) > 0 {
		opts = append(opts, pricing.WithOverrides(in.Overrides))
	}
	resolver, err := pricing.NewResolver(in.Snapshots, opts...)
	if in.ValidateOnlyErr {
		out := oracleOutput{}
		if err != nil {
			out.ValidationError = err.Error()
		}
		if encErr := json.NewEncoder(os.Stdout).Encode(out); encErr != nil {
			fmt.Fprintf(os.Stderr, "pricingoracle: encode stdout: %v\n", encErr)
			os.Exit(1)
		}
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "pricingoracle: NewResolver: %v\n", err)
		os.Exit(1)
	}

	out := oracleOutput{
		Rows:   make([]pricedRowOutput, 0, len(in.Rows)),
		Groups: make(map[string]groupOutput, len(in.Groups)),
	}
	byKey := make(map[string]pricing.PricedUsage, len(in.Rows))

	for _, row := range in.Rows {
		ts, err := time.Parse(time.RFC3339Nano, row.EventTS)
		if err != nil {
			fmt.Fprintf(os.Stderr, "pricingoracle: row %s invalid event_ts %q: %v\n", row.RowKey, row.EventTS, err)
			os.Exit(1)
		}
		res := resolver.Price(pricing.UsageInput{
			Model:                row.Model,
			ServiceTier:          row.ServiceTier,
			EventTS:              ts,
			Calls:                row.Calls,
			Input:                row.Input,
			Output:               row.Output,
			CacheRead:            row.CacheRead,
			CacheWrite:           row.CacheWrite,
			CacheWrite1h:         row.CacheWrite1h,
			ContextInputTotal:    row.ContextInputTotal,
			ReportedCostMicros:   row.ReportedCostMicros,
			ReportedCostCurrency: row.ReportedCostCurrency,
		})
		byKey[row.RowKey] = res

		pOut := pricedRowOutput{
			RowKey:              row.RowKey,
			CostSource:          string(res.CostSource),
			CanonicalModel:      res.CanonicalModel,
			SummableTokens:      res.SummableTokens,
			UnpricedTokens:      res.UnpricedTokens,
			UnpricedReason:      optString(res.UnpricedReason),
			Malformed:           res.Malformed,
			TotalCostUSD:        ratToExactString(res.TotalCostUSD),
			InputCostUSD:        ratToExactString(res.InputCostUSD),
			OutputCostUSD:       ratToExactString(res.OutputCostUSD),
			CacheReadCostUSD:    ratToExactString(res.CacheReadCostUSD),
			CacheWrite5mCostUSD: ratToExactString(res.CacheWrite5mCostUSD),
			CacheWrite1hCostUSD: ratToExactString(res.CacheWrite1hCostUSD),
			CacheSavingsUSD:     ratToExactString(res.CacheSavingsUSD),
		}
		if res.MatchedRow != nil {
			ps := res.MatchedRow.PricingSource
			st := res.MatchedRow.ServiceTier
			th := res.MatchedRow.ContextTierThresholdTokens
			pr := res.MatchedRow.Priority
			pOut.PricingSource = &ps
			pOut.MatchedServiceTier = &st
			pOut.MatchedThreshold = &th
			pOut.MatchedPriority = &pr
		}
		out.Rows = append(out.Rows, pOut)
	}

	for gName, keys := range in.Groups {
		items := make([]pricing.PricedUsage, 0, len(keys))
		for _, k := range keys {
			items = append(items, byKey[k])
		}
		gc := pricing.AggregateGroup(items)
		out.Groups[gName] = groupOutput{
			TotalCostUSD:      ratToExactString(gc.TotalCostUSD),
			PricedSubtotalUSD: gc.PricedSubtotalUSD.RatString(),
			UnpricedTokens:    gc.UnpricedTokens,
			UnpricedRows:      gc.UnpricedRows,
			PricedRows:        gc.PricedRows,
			CacheSavingsUSD:   gc.CacheSavingsUSD.RatString(),
		}
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintf(os.Stderr, "pricingoracle: encode stdout: %v\n", err)
		os.Exit(1)
	}
}
