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
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseAndValidateConfigDocument_ValidAndCanonical(t *testing.T) {
	raw := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"source": {
			"hub_revision": 42,
			"exported_at": "2026-12-03T12:00:00Z",
			"config_valid": true,
			"extra_future_metadata": "ignored"
		},
		"overrides": [
			{
				"model_key": "custom-enterprise-v1",
				"provider": "anthropic",
				"effective_from": "2026-12-01T00:00:00Z",
				"effective_to": "2027-01-01T00:00:00Z",
				"input_per_1m": "02.500",
				"output_per_1m": "12.00",
				"cache_read_per_1m": "0.2500",
				"cache_write_5m_per_1m": "3.1250",
				"cache_write_1h_per_1m": "5.0",
				"speed_multiplier": "1.50",
				"notes": "  negotiated rate  "
			}
		],
		"aliases": [
			{
				"alias": "corp-default",
				"model_key": "custom-enterprise-v1",
				"notes": "  alias note  "
			},
			{
				"alias": "corp-sonnet",
				"model_key": "claude-sonnet-4-6"
			}
		]
	}`)

	doc, err := ParseConfigDocument(raw)
	if err != nil {
		t.Fatalf("ParseConfigDocument failed: %v", err)
	}
	if doc.Source != nil {
		t.Fatalf("expected source to be discarded on parse, got %+v", doc.Source)
	}

	canon, err := ValidateConfigDocumentDefault(doc)
	if err != nil {
		t.Fatalf("ValidateConfigDocumentDefault failed: %v", err)
	}
	if len(canon.Overrides) != 1 {
		t.Fatalf("want 1 override, got %d", len(canon.Overrides))
	}
	ov := canon.Overrides[0]
	if ov.ServiceTier != ServiceTierDefault {
		t.Errorf("service_tier: got %q, want %q", ov.ServiceTier, ServiceTierDefault)
	}
	if ov.Priority != PriorityOverride {
		t.Errorf("priority: got %d, want %d", ov.Priority, PriorityOverride)
	}
	if ov.PricingSource != PricingSourceOverride {
		t.Errorf("pricing_source: got %q, want %q", ov.PricingSource, PricingSourceOverride)
	}
	if ov.InputPer1M != "2.5" {
		t.Errorf("input_per_1m canonical: got %q, want 2.5", ov.InputPer1M)
	}
	if ov.OutputPer1M != "12" {
		t.Errorf("output_per_1m canonical: got %q, want 12", ov.OutputPer1M)
	}
	if ov.CacheReadPer1M == nil || *ov.CacheReadPer1M != "0.25" {
		t.Errorf("cache_read_per_1m canonical: got %v, want 0.25", ov.CacheReadPer1M)
	}
	if ov.SpeedMultiplier == nil || *ov.SpeedMultiplier != "1.5" {
		t.Errorf("speed_multiplier canonical: got %v, want 1.5", ov.SpeedMultiplier)
	}
	if ov.Notes != "negotiated rate" {
		t.Errorf("notes trimmed: got %q", ov.Notes)
	}
	if len(canon.Aliases) != 2 || canon.Aliases[0].Notes != "alias note" {
		t.Errorf("unexpected canonical aliases: %+v", canon.Aliases)
	}
}

func TestParseConfigDocument_StrictRejections(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantLoc string
		wantSub string
	}{
		{
			name:    "empty",
			body:    "   ",
			wantLoc: "",
			wantSub: "empty",
		},
		{
			name:    "non-object root",
			body:    `[]`,
			wantLoc: "",
			wantSub: "JSON object",
		},
		{
			name:    "null root",
			body:    `null`,
			wantLoc: "",
			wantSub: "JSON object",
		},
		{
			name:    "unknown top-level field",
			body:    `{"format":"scion.pricing-config","version":1,"bogus":true}`,
			wantLoc: "",
			wantSub: "unknown field",
		},
		{
			name:    "unknown override field",
			body:    `{"format":"scion.pricing-config","version":1,"overrides":[{"id":"forbidden","model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
			wantLoc: "",
			wantSub: "unknown field",
		},
		{
			name:    "unknown alias field",
			body:    `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"x","model_key":"claude-sonnet-4-6","created_by":"u1"}]}`,
			wantLoc: "",
			wantSub: "unknown field",
		},
		{
			name:    "trailing tokens",
			body:    `{"format":"scion.pricing-config","version":1}{"extra":1}`,
			wantLoc: "",
			wantSub: "trailing",
		},
		{
			name:    "wrong format",
			body:    `{"format":"other.format","version":1}`,
			wantLoc: "/format",
			wantSub: "unsupported format",
		},
		{
			name:    "missing format",
			body:    `{"version":1}`,
			wantLoc: "/format",
			wantSub: "format is required",
		},
		{
			name:    "unsupported version",
			body:    `{"format":"scion.pricing-config","version":2}`,
			wantLoc: "/version",
			wantSub: "unsupported version",
		},
		{
			name:    "missing version",
			body:    `{"format":"scion.pricing-config"}`,
			wantLoc: "/version",
			wantSub: "version is required",
		},
		{
			name:    "non-object source",
			body:    `{"format":"scion.pricing-config","version":1,"source":"bad"}`,
			wantLoc: "/source",
			wantSub: "JSON object",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfigDocument([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			var valErr *ConfigValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("expected *ConfigValidationError, got %T: %v", err, err)
			}
			found := false
			for _, p := range valErr.Problems {
				if p.Location == tc.wantLoc && strings.Contains(strings.ToLower(p.Message), strings.ToLower(tc.wantSub)) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected problem at %q containing %q, got %+v", tc.wantLoc, tc.wantSub, valErr.Problems)
			}
		})
	}
}

func TestParseConfigDocument_SizeAndCountLimits(t *testing.T) {
	oversized := bytes.Repeat([]byte(" "), MaxConfigDocumentBytes+1)
	_, err := ParseConfigDocument(oversized)
	if !errors.Is(err, ErrConfigDocumentTooLarge) {
		t.Fatalf("want ErrConfigDocumentTooLarge, got %v", err)
	}

	doc := ConfigDocument{
		Format:    ConfigFormat,
		Version:   ConfigVersion,
		Overrides: make([]ConfigOverride, MaxConfigOverrides+1),
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseConfigDocument(raw)
	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) || len(valErr.Problems) == 0 || valErr.Problems[0].Location != "/overrides" {
		t.Fatalf("expected /overrides limit problem, got %v", err)
	}

	doc2 := ConfigDocument{
		Format:  ConfigFormat,
		Version: ConfigVersion,
		Aliases: make([]ConfigAlias, MaxConfigAliases+1),
	}
	raw2, err := json.Marshal(doc2)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseConfigDocument(raw2)
	valErr = nil
	if !errors.As(err, &valErr) || len(valErr.Problems) == 0 || valErr.Problems[0].Location != "/aliases" {
		t.Fatalf("expected /aliases limit problem, got %v", err)
	}
}

func TestValidateConfigDocument_MultipleProblemsWithLocations(t *testing.T) {
	badPrio := 50
	badEffTo := "2026-11-01T00:00:00Z"
	badSpeed := "0"
	raw := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [
			{
				"model_key": "Claude-Sonnet",
				"provider": "",
				"service_tier": "standard",
				"context_tier_threshold_tokens": -1,
				"effective_from": "2026-12-01T00:00:00Z",
				"effective_to": "` + badEffTo + `",
				"input_per_1m": "-1.5",
				"output_per_1m": "not-a-number",
				"speed_multiplier": "` + badSpeed + `",
				"priority": 50,
				"pricing_source": "litellm"
			},
			{
				"model_key": "sonnet",
				"provider": "anthropic",
				"effective_from": "2026-12-01T00:00:00.123Z",
				"input_per_1m": "1",
				"output_per_1m": "2"
			}
		],
		"aliases": [
			{"alias": "claude-sonnet-4-6", "model_key": "claude-sonnet-4-6"},
			{"alias": "bad-target", "model_key": "no-such-model-xyz"},
			{"alias": "anthropic/claude-sonnet-4-6", "model_key": "claude-sonnet-4-6"},
			{"alias": "dup-alias", "model_key": "claude-sonnet-4-6"},
			{"alias": "dup-alias", "model_key": "claude-sonnet-4-6"}
		]
	}`)
	_ = badPrio

	_, err := ParseAndValidateConfigDocument(raw)
	if err == nil {
		t.Fatal("expected validation error")
	}
	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ConfigValidationError, got %T", err)
	}

	locs := make(map[string]bool)
	for _, p := range valErr.Problems {
		locs[p.Location] = true
	}

	wantLocs := []string{
		"/overrides/0/model_key",
		"/overrides/0/provider",
		"/overrides/0/service_tier",
		"/overrides/0/context_tier_threshold_tokens",
		"/overrides/0/effective_to",
		"/overrides/0/input_per_1m",
		"/overrides/0/output_per_1m",
		"/overrides/0/speed_multiplier",
		"/overrides/0/priority",
		"/overrides/0/pricing_source",
		"/overrides/1/model_key",
		"/overrides/1/effective_from",
		"/aliases/0/alias",
		"/aliases/1/model_key",
		"/aliases/2/alias",
		"/aliases/4/alias",
	}
	for _, want := range wantLocs {
		if !locs[want] {
			t.Errorf("missing expected problem location %q; got %+v", want, valErr.Problems)
		}
	}
}

func TestValidateConfigDocument_OverlapReportedAtOverrideIndex(t *testing.T) {
	raw := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"effective_from": "2026-12-01T00:00:00Z",
				"effective_to": "2026-12-15T00:00:00Z",
				"input_per_1m": "2",
				"output_per_1m": "10"
			},
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"effective_from": "2026-12-10T00:00:00Z",
				"input_per_1m": "2.5",
				"output_per_1m": "12"
			}
		],
		"aliases": []
	}`)

	_, err := ParseAndValidateConfigDocument(raw)
	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ConfigValidationError, got %v", err)
	}
	if len(valErr.Problems) != 1 || valErr.Problems[0].Location != "/overrides/1" {
		t.Fatalf("expected overlap problem at /overrides/1, got %+v", valErr.Problems)
	}
}
