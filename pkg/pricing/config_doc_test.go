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
	"fmt"
	"runtime"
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
			wantLoc: "/bogus",
			wantSub: "unknown field",
		},
		{
			name:    "unknown override field",
			body:    `{"format":"scion.pricing-config","version":1,"overrides":[{"id":"forbidden","model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
			wantLoc: "/overrides/0/id",
			wantSub: "unknown field",
		},
		{
			name:    "unknown alias field",
			body:    `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"x","model_key":"claude-sonnet-4-6","created_by":"u1"}]}`,
			wantLoc: "/aliases/0/created_by",
			wantSub: "unknown field",
		},
		{
			name:    "UTF-8 BOM rejected",
			body:    "\xef\xbb\xbf{\"format\":\"scion.pricing-config\",\"version\":1}",
			wantLoc: "",
			wantSub: "UTF-8 byte order mark",
		},
		{
			name:    "invalid UTF-8 rejected",
			body:    "{\"format\":\"scion.pricing-config\",\"version\":1,\"aliases\":[{\"alias\":\"z\xff\",\"model_key\":\"claude-sonnet-4-6\"}]}",
			wantLoc: "",
			wantSub: "valid UTF-8",
		},
		{
			name:    "null notes rejected on override",
			body:    `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2","notes":null}]}`,
			wantLoc: "/overrides/0/notes",
			wantSub: "must be a string",
		},
		{
			name:    "null notes rejected on alias",
			body:    `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"corp-x","model_key":"claude-sonnet-4-6","notes":null}]}`,
			wantLoc: "/aliases/0/notes",
			wantSub: "must be a string",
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

func TestParseConfigDocument_DuplicateKeysRejectedWithLocations(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantLoc string
	}{
		{
			name:    "top-level duplicate format",
			body:    `{"format":"wrong","format":"scion.pricing-config","version":1}`,
			wantLoc: "/format",
		},
		{
			name:    "override duplicate input_per_1m",
			body:    `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","input_per_1m":"9","output_per_1m":"2"}]}`,
			wantLoc: "/overrides/0/input_per_1m",
		},
		{
			name:    "alias duplicate model_key",
			body:    `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"corp-x","model_key":"claude-sonnet-4-6","model_key":"claude-opus-4-6"}]}`,
			wantLoc: "/aliases/0/model_key",
		},
		{
			name:    "source duplicate key",
			body:    `{"format":"scion.pricing-config","version":1,"source":{"hub_revision":1,"hub_revision":2}}`,
			wantLoc: "/source/hub_revision",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfigDocument([]byte(tc.body))
			var valErr *ConfigValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("expected *ConfigValidationError, got %v", err)
			}
			found := false
			for _, p := range valErr.Problems {
				if p.Location == tc.wantLoc && strings.Contains(strings.ToLower(p.Message), "duplicate") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected duplicate problem at %q, got %+v", tc.wantLoc, valErr.Problems)
			}
		})
	}
}

func TestParseConfigDocument_LocatedDecodeErrorsAndNoGoTypeLeaks(t *testing.T) {
	body := []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_1m": 2.5,
				"output_per_1m": "12"
			},
			{"model_key": "claude-sonnet-4-6", "provider": "anthropic", "effective_from": "2026-12-01T00:00:00Z", "input_per_1m": "2", "output_per_1m": "10"},
			{"model_key": "claude-sonnet-4-6", "provider": "anthropic", "effective_from": "2026-12-01T00:00:00Z", "input_per_1m": "2", "output_per_1m": "10"},
			{
				"model_key": "claude-sonnet-4-6",
				"provider": "anthropic",
				"effective_from": "2026-12-01T00:00:00Z",
				"input_per_mtok": "3",
				"output_per_1m": "10"
			}
		],
		"aliases": [
			{"alias": 123, "model_key": "claude-sonnet-4-6"}
		]
	}`)

	_, err := ParseConfigDocument(body)
	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ConfigValidationError, got %v", err)
	}

	locs := make(map[string]string)
	for _, p := range valErr.Problems {
		locs[p.Location] = p.Message
		if strings.Contains(p.Message, "Go struct") || strings.Contains(p.Message, "ConfigOverride") || strings.Contains(p.Message, "ConfigAlias") {
			t.Errorf("problem message leaked Go type info: %+v", p)
		}
	}
	if _, ok := locs["/overrides/0/input_per_1m"]; !ok {
		t.Errorf("expected problem at /overrides/0/input_per_1m, got %+v", valErr.Problems)
	}
	if _, ok := locs["/overrides/3/input_per_mtok"]; !ok {
		t.Errorf("expected problem at /overrides/3/input_per_mtok, got %+v", valErr.Problems)
	}
	if _, ok := locs["/aliases/0/alias"]; !ok {
		t.Errorf("expected problem at /aliases/0/alias, got %+v", valErr.Problems)
	}
}

func TestParseConfigDocument_BoundedAllocationOnMaxSizeEmptyEntries(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(`{"format":"scion.pricing-config","version":1,"overrides":[`)
	first := true
	for buf.Len()+4 < MaxConfigDocumentBytes {
		if !first {
			buf.WriteByte(',')
		}
		buf.WriteString(`{}`)
		first = false
	}
	buf.WriteString(`]}`)
	payload := buf.Bytes()
	if len(payload) > MaxConfigDocumentBytes {
		t.Fatalf("test payload %d exceeds MaxConfigDocumentBytes", len(payload))
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ParseConfigDocument(payload)
	runtime.ReadMemStats(&after)

	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) || len(valErr.Problems) == 0 || valErr.Problems[0].Location != "/overrides" {
		t.Fatalf("expected /overrides count error, got %v", err)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	const maxAllowedAlloc = 64 << 20 // 64 MiB
	if allocDelta > maxAllowedAlloc {
		t.Fatalf("allocation amplification too high: %d bytes (limit %d bytes)", allocDelta, maxAllowedAlloc)
	}
}

func TestParseConfigDocument_AdversarialBoundedAlloc(t *testing.T) {
	// Build max-size (~2 MiB) adversarial payloads covering every dimension of
	// parseLimits: deep array nesting in source, deep object nesting in source,
	// deep nesting inside an override, wide object with many duplicate keys,
	// huge string value, and many empty entries.
	makeDeepArraysInSource := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"source":`
		suffix := `}`
		half := (MaxConfigDocumentBytes - len(prefix) - len(suffix) - 16) / 2
		var b bytes.Buffer
		b.WriteString(prefix)
		b.Write(bytes.Repeat([]byte("["), half))
		b.Write(bytes.Repeat([]byte("]"), half))
		b.WriteString(suffix)
		return b.Bytes()
	}
	makeDeepObjectsInSource := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"source":`
		suffix := `}`
		unitOpen := `{"a":`
		unitClose := `}`
		depth := (MaxConfigDocumentBytes - len(prefix) - len(suffix) - 16) / (len(unitOpen) + len(unitClose))
		var b bytes.Buffer
		b.WriteString(prefix)
		for i := 0; i < depth; i++ {
			b.WriteString(unitOpen)
		}
		b.WriteString("1")
		for i := 0; i < depth; i++ {
			b.WriteString(unitClose)
		}
		b.WriteString(suffix)
		return b.Bytes()
	}
	makeDeepObjectsInOverride := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"overrides":[{"x":`
		suffix := `}]}`
		unitOpen := `{"a":`
		unitClose := `}`
		depth := (MaxConfigDocumentBytes - len(prefix) - len(suffix) - 16) / (len(unitOpen) + len(unitClose))
		var b bytes.Buffer
		b.WriteString(prefix)
		for i := 0; i < depth; i++ {
			b.WriteString(unitOpen)
		}
		b.WriteString("1")
		for i := 0; i < depth; i++ {
			b.WriteString(unitClose)
		}
		b.WriteString(suffix)
		return b.Bytes()
	}
	makeManyDupKeysInSource := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"source":{`
		suffix := `}}`
		var b bytes.Buffer
		b.WriteString(prefix)
		first := true
		for b.Len()+10 < MaxConfigDocumentBytes {
			if !first {
				b.WriteByte(',')
			}
			b.WriteString(`"a":1`)
			first = false
		}
		b.WriteString(suffix)
		return b.Bytes()
	}
	makeLongString := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"source":{"big":"`
		suffix := `"}}`
		n := MaxConfigDocumentBytes - len(prefix) - len(suffix) - 16
		var b bytes.Buffer
		b.WriteString(prefix)
		b.Write(bytes.Repeat([]byte("x"), n))
		b.WriteString(suffix)
		return b.Bytes()
	}
	makeWideDistinctKeysInSource := func() []byte {
		prefix := `{"format":"scion.pricing-config","version":1,"source":{`
		suffix := `}}`
		var b bytes.Buffer
		b.WriteString(prefix)
		for i := 0; b.Len()+20 < MaxConfigDocumentBytes; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"k%d":1`, i)
		}
		b.WriteString(suffix)
		return b.Bytes()
	}

	cases := []struct {
		name    string
		payload []byte
		wantSub string
	}{
		{"deep_arrays_in_source", makeDeepArraysInSource(), "nesting depth"},
		{"deep_objects_in_source", makeDeepObjectsInSource(), "nesting depth"},
		{"deep_objects_in_override", makeDeepObjectsInOverride(), "nesting depth"},
		{"many_duplicate_keys_in_source", makeManyDupKeysInSource(), "duplicate key"},
		{"long_string_in_source", makeLongString(), "maximum length"},
		{"wide_distinct_keys_in_source", makeWideDistinctKeysInSource(), "token count"},
	}

	const maxAllowedAlloc = 64 << 20 // 64 MiB
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.payload) > MaxConfigDocumentBytes {
				t.Fatalf("payload %d exceeds MaxConfigDocumentBytes", len(tc.payload))
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := ParseConfigDocument(tc.payload)
			runtime.ReadMemStats(&after)

			var valErr *ConfigValidationError
			if !errors.As(err, &valErr) || len(valErr.Problems) == 0 {
				t.Fatalf("expected *ConfigValidationError, got %v", err)
			}
			if len(valErr.Problems) > MaxConfigProblems+1 {
				t.Fatalf("problem list exceeded cap: %d > %d", len(valErr.Problems), MaxConfigProblems+1)
			}
			if !strings.Contains(strings.ToLower(valErr.Problems[0].Message), tc.wantSub) {
				t.Fatalf("expected problem containing %q, got %+v", tc.wantSub, valErr.Problems[0])
			}
			allocDelta := after.TotalAlloc - before.TotalAlloc
			if allocDelta > maxAllowedAlloc {
				t.Fatalf("%s allocated %d bytes (limit %d bytes)", tc.name, allocDelta, maxAllowedAlloc)
			}
		})
	}
}

func TestParseAndValidateConfigDocument_ErrorBodyStaysUnder1MiB(t *testing.T) {
	// 1. Pathological echoed timestamps: 500 overrides with 4,000-byte DEL (\x7f)
	// effective_from and effective_to (would produce 2.84 MB without truncation).
	delStr := strings.Repeat("\x7f", 4000)
	delJSON, err := json.Marshal(delStr)
	if err != nil {
		t.Fatal(err)
	}
	var delBuf bytes.Buffer
	delBuf.WriteString(`{"format":"scion.pricing-config","version":1,"overrides":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			delBuf.WriteByte(',')
		}
		fmt.Fprintf(&delBuf, `{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":%s,"effective_to":%s,"input_per_1m":"1","output_per_1m":"2"}`, delJSON, delJSON)
	}
	delBuf.WriteString(`]}`)

	// 2. Pathological unknown 4 KB keys made of '/' (escaped to '~1' in JSON Pointer).
	slashKey := strings.Repeat("/", 4000)
	var slashBuf bytes.Buffer
	slashBuf.WriteString(`{"format":"scion.pricing-config","version":1,"overrides":[`)
	for i := 0; i < 150; i++ {
		if i > 0 {
			slashBuf.WriteByte(',')
		}
		fmt.Fprintf(&slashBuf, `{"%s":1,"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}`, slashKey)
	}
	slashBuf.WriteString(`]}`)

	// 3. Pathological unknown 4 KB keys made of '"' (quoted to '\"' in Message
	// and '\\\"' on JSON wire -> ~1.6 MB without the 512 B message cap).
	quoteKey := strings.Repeat(`"`, 4000)
	quoteKeyJSON, err := json.Marshal(quoteKey)
	if err != nil {
		t.Fatal(err)
	}
	var quoteBuf bytes.Buffer
	quoteBuf.WriteString(`{"format":"scion.pricing-config","version":1,"overrides":[`)
	for i := 0; i < 120; i++ {
		if i > 0 {
			quoteBuf.WriteByte(',')
		}
		fmt.Fprintf(&quoteBuf, `{%s:1,"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}`, quoteKeyJSON)
	}
	quoteBuf.WriteString(`]}`)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"del_timestamps", delBuf.Bytes()},
		{"slash_unknown_keys", slashBuf.Bytes()},
		{"long_escaped_unknown_keys", quoteBuf.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.body) > MaxConfigDocumentBytes {
				t.Fatalf("test fixture %d > MaxConfigDocumentBytes", len(tc.body))
			}
			_, err := ParseAndValidateConfigDocument(tc.body)
			var valErr *ConfigValidationError
			if !errors.As(err, &valErr) || len(valErr.Problems) == 0 {
				t.Fatalf("expected *ConfigValidationError, got %v", err)
			}
			for _, p := range valErr.Problems {
				if len(p.Location) > MaxConfigProblemLocationBytes {
					t.Fatalf("%s problem location exceeded cap: %d > %d", tc.name, len(p.Location), MaxConfigProblemLocationBytes)
				}
				if len(p.Message) > MaxConfigProblemMessageBytes {
					t.Fatalf("%s problem message exceeded cap: %d > %d", tc.name, len(p.Message), MaxConfigProblemMessageBytes)
				}
			}
			// Serialize in the exact Hub apierr.ErrorResponse shape.
			envelope := map[string]any{
				"error": map[string]any{
					"code":    "validation_error",
					"message": valErr.Error(),
					"details": map[string]any{
						"problems": valErr.Problems,
					},
				},
			}
			wire, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			const maxWireBytes = 512 << 10 // strictly under 512 KiB (well below 1 MiB hubclient cap)
			if len(wire) >= maxWireBytes {
				t.Fatalf("%s serialized error body too large: %d bytes (limit %d bytes)", tc.name, len(wire), maxWireBytes)
			}
		})
	}
}

func TestValidateConfigDocument_ServiceTierLengthCap(t *testing.T) {
	atCap := strings.Repeat("t", MaxConfigProviderLen)
	overCap := strings.Repeat("t", MaxConfigProviderLen+1)

	docAtCap := []byte(fmt.Sprintf(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [{
			"model_key": "claude-sonnet-4-6",
			"provider": "anthropic",
			"service_tier": %q,
			"effective_from": "2026-12-01T00:00:00Z",
			"input_per_1m": "1",
			"output_per_1m": "2"
		}]
	}`, atCap))
	if _, err := ParseAndValidateConfigDocument(docAtCap); err != nil {
		t.Fatalf("service_tier at exact cap (%d bytes) rejected: %v", MaxConfigProviderLen, err)
	}

	docOverCap := []byte(fmt.Sprintf(`{
		"format": "scion.pricing-config",
		"version": 1,
		"overrides": [{
			"model_key": "claude-sonnet-4-6",
			"provider": "anthropic",
			"service_tier": %q,
			"effective_from": "2026-12-01T00:00:00Z",
			"input_per_1m": "1",
			"output_per_1m": "2"
		}]
	}`, overCap))
	_, err := ParseAndValidateConfigDocument(docOverCap)
	var valErr *ConfigValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ConfigValidationError for over-cap service_tier, got %v", err)
	}
	found := false
	for _, p := range valErr.Problems {
		if p.Location == "/overrides/0/service_tier" && strings.Contains(p.Message, "exceeds maximum length") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected /overrides/0/service_tier length cap problem, got %+v", valErr.Problems)
	}
}
