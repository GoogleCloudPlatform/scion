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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func compilePricingConfigV1Schema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	schemaPath := filepath.Join("schemas", "pricing-config-v1.schema.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema %s: %v", schemaPath, err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("unmarshal schema JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	const schemaURL = "https://scion.dev/schemas/pricing-config-v1.schema.json"
	if err := c.AddResource(schemaURL, doc); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	sch, err := c.Compile(schemaURL)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	return sch
}

func extractDocCompleteExampleJSON(t *testing.T) []byte {
	t.Helper()
	docPath := filepath.Join("..", "..", "docs-site", "src", "content", "docs", "reference", "pricing-config.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read docs reference %s: %v", docPath, err)
	}
	content := string(raw)
	const heading = "## Complete Example"
	idx := strings.Index(content, heading)
	if idx < 0 {
		t.Fatalf("missing %q heading in %s", heading, docPath)
	}
	rest := content[idx+len(heading):]
	const startFence = "```json\n"
	start := strings.Index(rest, startFence)
	if start < 0 {
		t.Fatalf("missing json code fence under %q in %s", heading, docPath)
	}
	rest = rest[start+len(startFence):]
	end := strings.Index(rest, "\n```")
	if end < 0 {
		t.Fatalf("unterminated json code fence under %q in %s", heading, docPath)
	}
	return []byte(rest[:end])
}

func TestConfigDocument_DocsExampleAndSchemaStayInSync(t *testing.T) {
	sch := compilePricingConfigV1Schema(t)
	example := extractDocCompleteExampleJSON(t)

	// 1. Complete example in docs must validate against JSON Schema v1.
	val, err := jsonschema.UnmarshalJSON(bytes.NewReader(example))
	if err != nil {
		t.Fatalf("unmarshal doc example: %v", err)
	}
	if err := sch.Validate(val); err != nil {
		t.Fatalf("doc example failed JSON Schema validation: %v", err)
	}

	// 2. Complete example in docs must pass strict Go parser + validator.
	canon, err := ParseAndValidateConfigDocument(example)
	if err != nil {
		t.Fatalf("doc example failed ParseAndValidateConfigDocument: %v", err)
	}
	if len(canon.Overrides) != 2 || len(canon.Aliases) != 2 {
		t.Fatalf("expected 2 overrides and 2 aliases in doc example, got %d overrides and %d aliases",
			len(canon.Overrides), len(canon.Aliases))
	}

	// 3. Round-trip marshaled ConfigDocument with source block must also pass
	// both JSON Schema and Go parser.
	valid := true
	docWithSource := ConfigDocument{
		Format:  ConfigFormat,
		Version: ConfigVersion,
		Source: &ConfigSource{
			HubRevision: 5,
			ExportedAt:  "2026-12-03T12:00:00Z",
			ConfigValid: &valid,
		},
		Overrides: []ConfigOverride{
			{
				ModelKey:      "claude-sonnet-4-6",
				Provider:      "anthropic",
				ServiceTier:   ServiceTierDefault,
				EffectiveFrom: "2026-12-01T00:00:00Z",
				InputPer1M:    "2.5",
				OutputPer1M:   "12",
			},
		},
		Aliases: []ConfigAlias{
			{Alias: "corp-sonnet", ModelKey: "claude-sonnet-4-6"},
		},
	}
	rtBytes, err := json.Marshal(docWithSource)
	if err != nil {
		t.Fatal(err)
	}
	rtVal, err := jsonschema.UnmarshalJSON(bytes.NewReader(rtBytes))
	if err != nil {
		t.Fatal(err)
	}
	if err := sch.Validate(rtVal); err != nil {
		t.Fatalf("exported ConfigDocument with source failed JSON Schema validation: %v", err)
	}
	if _, err := ParseAndValidateConfigDocument(rtBytes); err != nil {
		t.Fatalf("exported ConfigDocument with source failed ParseAndValidateConfigDocument: %v", err)
	}

	// 4. Schema-violating fixtures must be rejected by BOTH the JSON Schema
	// AND ParseAndValidateConfigDocument.
	badFixtures := []struct {
		name string
		raw  string
	}{
		{
			name: "unknown top-level property",
			raw:  `{"format":"scion.pricing-config","version":1,"extra":true}`,
		},
		{
			name: "wrong format",
			raw:  `{"format":"wrong.format","version":1}`,
		},
		{
			name: "unsupported version",
			raw:  `{"format":"scion.pricing-config","version":2}`,
		},
		{
			name: "unknown override property (id)",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"id":"abc","model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "negative input_per_1m",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"-1","output_per_1m":"2"}]}`,
		},
		{
			name: "zero speed_multiplier",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2","speed_multiplier":"0"}]}`,
		},
		{
			name: "service_tier standard rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","service_tier":"standard","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "priority below 100",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","priority":50,"effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "fractional seconds in effective_from",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00.500Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "unknown alias property",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"x","model_key":"claude-sonnet-4-6","created_by":"u1"}]}`,
		},
	}

	for _, tc := range badFixtures {
		t.Run(tc.name, func(t *testing.T) {
			v, err := jsonschema.UnmarshalJSON(strings.NewReader(tc.raw))
			if err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			if err := sch.Validate(v); err == nil {
				t.Errorf("JSON Schema unexpectedly accepted invalid fixture %q", tc.name)
			}
			if _, err := ParseAndValidateConfigDocument([]byte(tc.raw)); err == nil {
				t.Errorf("ParseAndValidateConfigDocument unexpectedly accepted invalid fixture %q", tc.name)
			}
		})
	}
}
