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
	"reflect"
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

	// Invalid UTF-8 bytes must be rejected by the parser (JSON Schema validators
	// operate on decoded Unicode text and cannot enforce raw UTF-8 validity).
	invalidUTF8 := []byte("{\"format\":\"scion.pricing-config\",\"version\":1,\"aliases\":[{\"alias\":\"z\xff\",\"model_key\":\"claude-sonnet-4-6\"}]}")
	if _, err := ParseAndValidateConfigDocument(invalidUTF8); err == nil {
		t.Fatalf("ParseAndValidateConfigDocument unexpectedly accepted invalid UTF-8")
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
		{
			name: "null notes on override",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2","notes":null}]}`,
		},
		{
			name: "null notes on alias",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"x","model_key":"claude-sonnet-4-6","notes":null}]}`,
		},
		{
			name: "scientific notation 1e3 rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1e3","output_per_1m":"2"}]}`,
		},
		{
			name: "scientific notation 3.75E-06 rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"3.75E-06","output_per_1m":"2"}]}`,
		},
		{
			name: "leading plus sign rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"+1","output_per_1m":"2"}]}`,
		},
		{
			name: "leading dot rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":".5","output_per_1m":"2"}]}`,
		},
		{
			name: "trailing dot rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"5.","output_per_1m":"2"}]}`,
		},
		{
			name: "negative zero rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"-0","output_per_1m":"2"}]}`,
		},
		{
			name: "leading whitespace in decimal rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":" 2.5","output_per_1m":"2"}]}`,
		},
		{
			name: "unicode line separator U+2028 in model_key rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude\u2028sonnet","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "unicode paragraph separator U+2029 in alias rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"my\u2029alias","model_key":"claude-sonnet-4-6"}]}`,
		},
		{
			name: "mid-string uppercase model_key rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"acme-Model-x","provider":"acme","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "overrides null rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":null}`,
		},
		{
			name: "aliases null rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":null}`,
		},
		{
			name: "ESC control char in model_key rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"m\u001b[2k","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "newline in model_key rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"m\nfake","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "NUL in model_key rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"m\u0000x","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
		},
		{
			name: "bidi override U+202E in alias rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"a\u202ex","model_key":"claude-sonnet-4-6"}]}`,
		},
		{
			name: "zero-width U+200B in alias rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"aliases":[{"alias":"a\u200bx","model_key":"claude-sonnet-4-6"}]}`,
		},
		{
			name: "ESC in provider rejected",
			raw:  `{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"p\u001b[31m","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"1","output_per_1m":"2"}]}`,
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

func goStructJSONTagSet(t reflect.Type) map[string]struct{} {
	out := make(map[string]struct{})
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			out[name] = struct{}{}
		}
	}
	return out
}

func mapKeySet(m map[string]any) map[string]struct{} {
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

func assertTagSetMatchesSchema(t *testing.T, label string, goType reflect.Type, schemaProps map[string]any) {
	t.Helper()
	gotGo := goStructJSONTagSet(goType)
	gotSchema := mapKeySet(schemaProps)
	if !reflect.DeepEqual(gotGo, gotSchema) {
		t.Fatalf("%s property set drift: Go tags=%v vs schema properties=%v", label, gotGo, gotSchema)
	}
}

func TestConfigDocument_ReflectiveSchemaAndLimitParity(t *testing.T) {
	schemaPath := filepath.Join("schemas", "pricing-config-v1.schema.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}

	topProps := root["properties"].(map[string]any)
	defs := root["$defs"].(map[string]any)
	overrideProps := defs["override"].(map[string]any)["properties"].(map[string]any)
	aliasProps := defs["alias"].(map[string]any)["properties"].(map[string]any)
	sourceProps := topProps["source"].(map[string]any)["properties"].(map[string]any)

	// 1. Reflective JSON tag parity with schema properties (catches Go fields
	// added without schema updates or schema properties missing from Go types).
	assertTagSetMatchesSchema(t, "ConfigDocument", reflect.TypeFor[ConfigDocument](), topProps)
	assertTagSetMatchesSchema(t, "ConfigOverride", reflect.TypeFor[ConfigOverride](), overrideProps)
	assertTagSetMatchesSchema(t, "ConfigAlias", reflect.TypeFor[ConfigAlias](), aliasProps)
	assertTagSetMatchesSchema(t, "ConfigSource", reflect.TypeFor[ConfigSource](), sourceProps)

	// Also verify the strict parser's allowed-key maps stay equal to Go struct tags.
	if !reflect.DeepEqual(goStructJSONTagSet(reflect.TypeFor[ConfigDocument]()), allowedTopLevelKeys) {
		t.Fatalf("allowedTopLevelKeys drifted from ConfigDocument tags")
	}
	if !reflect.DeepEqual(goStructJSONTagSet(reflect.TypeFor[ConfigOverride]()), allowedOverrideKeys) {
		t.Fatalf("allowedOverrideKeys drifted from ConfigOverride tags")
	}
	if !reflect.DeepEqual(goStructJSONTagSet(reflect.TypeFor[ConfigAlias]()), allowedAliasKeys) {
		t.Fatalf("allowedAliasKeys drifted from ConfigAlias tags")
	}

	// 2. Schema maxItems / maxLength bounds must equal Go constants.
	assertNum := func(label string, got any, want int) {
		t.Helper()
		f, ok := got.(float64)
		if !ok || int(f) != want {
			t.Fatalf("%s limit drift: schema=%v, Go constant=%d", label, got, want)
		}
	}
	assertNum("overrides.maxItems", topProps["overrides"].(map[string]any)["maxItems"], MaxConfigOverrides)
	assertNum("aliases.maxItems", topProps["aliases"].(map[string]any)["maxItems"], MaxConfigAliases)
	assertNum("override.model_key.maxLength", overrideProps["model_key"].(map[string]any)["maxLength"], MaxConfigModelKeyLen)
	assertNum("override.provider.maxLength", overrideProps["provider"].(map[string]any)["maxLength"], MaxConfigProviderLen)
	assertNum("override.service_tier.maxLength", overrideProps["service_tier"].(map[string]any)["maxLength"], MaxConfigProviderLen)
	assertNum("override.notes.maxLength", overrideProps["notes"].(map[string]any)["maxLength"], MaxConfigNotesLen)
	assertNum("alias.alias.maxLength", aliasProps["alias"].(map[string]any)["maxLength"], MaxConfigModelKeyLen)
	assertNum("alias.model_key.maxLength", aliasProps["model_key"].(map[string]any)["maxLength"], MaxConfigModelKeyLen)
	assertNum("alias.notes.maxLength", aliasProps["notes"].(map[string]any)["maxLength"], MaxConfigNotesLen)
	assertNum("nonNegativeDecimal.maxLength", defs["nonNegativeDecimal"].(map[string]any)["maxLength"], MaxConfigDecimalFieldLen)
	assertNum("positiveDecimal.maxLength", defs["positiveDecimal"].(map[string]any)["maxLength"], MaxConfigDecimalFieldLen)
}
