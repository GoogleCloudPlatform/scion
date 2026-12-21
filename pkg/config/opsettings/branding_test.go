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

package opsettings

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

func TestBrandingSection_KoanfRoundTripAndValidation(t *testing.T) {
	k := koanf.New(".")
	err := k.Load(confmap.Provider(map[string]interface{}{
		"server.hub.branding.name":            "Acme Cloud",
		"server.hub.branding.short_name":      "Acme",
		"server.hub.branding.attribution":     "shown",
		"server.hub.branding.corners":         "square",
		"server.hub.branding.font_sans":       "ibm-plex-sans",
		"server.hub.branding.accent_color":    "#0d9488",
		"server.hub.branding.palette_mode":    "derived",
		"server.hub.branding.logo.light":      "https://cdn.example.com/acme.svg",
		"server.hub.branding.palette.primary": map[string]interface{}{"600": "#0f766e"},
	}, "."), nil)
	if err != nil {
		t.Fatalf("koanf load: %v", err)
	}

	doc, err := ExtractSectionFromKoanf(k, BrandingSectionName)
	if err != nil {
		t.Fatalf("ExtractSectionFromKoanf: %v", err)
	}
	if errs := Validate(BrandingSectionName, doc); len(errs) > 0 {
		t.Fatalf("Validate valid branding doc: %v", errs)
	}

	merged, err := LoadSectionsIntoKoanf(map[string]json.RawMessage{
		BrandingSectionName: doc,
	})
	if err != nil {
		t.Fatalf("LoadSectionsIntoKoanf: %v", err)
	}
	if got := merged.String("server.hub.branding.name"); got != "Acme Cloud" {
		t.Errorf("merged name = %q, want Acme Cloud", got)
	}
	if got := merged.String("server.hub.branding.logo.light"); got != "https://cdn.example.com/acme.svg" {
		t.Errorf("merged logo.light = %q", got)
	}
	if got := merged.String("server.hub.branding.palette.primary.600"); got != "#0f766e" {
		t.Errorf("merged palette.primary.600 = %q, want #0f766e", got)
	}
	if got := merged.String("server.hub.branding.corners"); got != "square" {
		t.Errorf("merged corners = %q, want square", got)
	}
	if got := merged.String("server.hub.branding.font_sans"); got != "ibm-plex-sans" {
		t.Errorf("merged font_sans = %q, want ibm-plex-sans", got)
	}
	if got := merged.String("server.hub.branding.palette_mode"); got != "derived" {
		t.Errorf("merged palette_mode = %q, want derived", got)
	}

	// Invalid palette_mode enum value is rejected by JSON schema and Validate.
	if errs := Validate(BrandingSectionName, json.RawMessage(`{"palette_mode":"auto"}`)); len(errs) == 0 {
		t.Fatal("Validate should reject unknown palette_mode value auto")
	}
	if errs := Validate(BrandingSectionName, json.RawMessage(`{"palette_mode":"accent_only"}`)); len(errs) > 0 {
		t.Fatalf("Validate should accept palette_mode accent_only, got: %v", errs)
	}
	if errs := Validate(BrandingSectionName, json.RawMessage(`{"palette_mode":"derived"}`)); len(errs) > 0 {
		t.Fatalf("Validate should accept palette_mode derived, got: %v", errs)
	}

	// Invalid corners enum value is rejected by JSON schema.
	if errs := Validate(BrandingSectionName, json.RawMessage(`{"corners":"pill"}`)); len(errs) == 0 {
		t.Fatal("Validate should reject unknown corners value pill")
	}

	// Invalid font_sans (CSS/URL injection characters) is rejected by JSON schema.
	for _, badFont := range []string{
		`{"font_sans":"Inter'; } body { display: none"}`,
		`{"font_sans":"<script>alert(1)</script>"}`,
		`{"font_sans":"Inter&display=block"}`,
		`{"font_sans":" leading-space"}`,
		`{"font_sans":"trailing-space "}`,
	} {
		if errs := Validate(BrandingSectionName, json.RawMessage(badFont)); len(errs) == 0 {
			t.Fatalf("Validate should reject invalid font_sans payload %s", badFont)
		}
	}
	// Arbitrary validated Google Font family name passes schema + Validate.
	if errs := Validate(BrandingSectionName, json.RawMessage(`{"font_sans":"Work Sans"}`)); len(errs) > 0 {
		t.Fatalf("Validate should accept Google Font family name Work Sans, got: %v", errs)
	}

	// Failing WCAG AA contrast is rejected by Validate, while ValidateSchema passes syntax.
	badContrastDoc := json.RawMessage(`{"palette":{"light":{"primary":"#eab308"}}}`)
	if schemaErrs := ValidateSchema(BrandingSectionName, badContrastDoc); len(schemaErrs) > 0 {
		t.Fatalf("ValidateSchema should accept syntactically valid hexes: %v", schemaErrs)
	}
	crossErrs := Validate(BrandingSectionName, badContrastDoc)
	if len(crossErrs) == 0 {
		t.Fatal("Validate should reject low-contrast light.primary")
	}
	if crossErrs[0].Path != "palette.light.primary" {
		t.Errorf("crossErrs[0].Path = %q, want palette.light.primary", crossErrs[0].Path)
	}
	if !strings.Contains(crossErrs[0].Error(), "4.50:1") {
		t.Errorf("expected WCAG AA 4.50:1 error message, got: %v", crossErrs)
	}

	// Invalid shade step key is rejected by JSON schema.
	badStepDoc := json.RawMessage(`{"palette":{"primary":{"999":"#0d9488"}}}`)
	if errs := Validate(BrandingSectionName, badStepDoc); len(errs) == 0 {
		t.Fatal("Validate should reject unknown scale step 999")
	}

	//Verify server.hub.branding keys classify as Layer-1 under "branding".
	for _, kp := range BrandingKoanfPaths {
		if got := OwningSection(kp); got != BrandingSectionName {
			t.Errorf("OwningSection(%q) = %q, want %q", kp, got, BrandingSectionName)
		}
		if IsRestartRequired(kp) {
			t.Errorf("IsRestartRequired(%q) = true, want false (live reload)", kp)
		}
	}
	if got := OwningSection(config.BrandingSectionKey + ".palette.primary.500"); got != BrandingSectionName {
		t.Errorf("OwningSection(palette.primary.500) = %q, want %q", got, BrandingSectionName)
	}
	// Telemetry paths are not flat-mapped via SectionKeyFromKoanfPath / KoanfPathFromSectionKey;
	// verify branding's subtree mapping does not alter telemetry behavior.
	if got := SectionKeyFromKoanfPath("telemetry.enabled"); got != "" {
		t.Errorf("SectionKeyFromKoanfPath(telemetry.enabled) = %q, want empty", got)
	}
	if got := KoanfPathFromSectionKey("telemetry", "enabled"); got != "" {
		t.Errorf("KoanfPathFromSectionKey(telemetry, enabled) = %q, want empty", got)
	}
	if got := SectionKeyFromKoanfPath("server.hub.branding.name"); got != "name" {
		t.Errorf("SectionKeyFromKoanfPath(server.hub.branding.name) = %q, want name", got)
	}
	if got := KoanfPathFromSectionKey(BrandingSectionName, "name"); got != "server.hub.branding.name" {
		t.Errorf("KoanfPathFromSectionKey(branding, name) = %q, want server.hub.branding.name", got)
	}
}

func TestBrandingKoanfPaths_Exhaustive(t *testing.T) {
	wantSet := map[string]struct{}{}
	var walk func(typ reflect.Type, prefix string)
	walk = func(typ reflect.Type, prefix string) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		wantSet[prefix] = struct{}{}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("koanf")
			if tag == "" || tag == "-" {
				continue
			}
			name := strings.Split(tag, ",")[0]
			if name == "" {
				continue
			}
			childPath := prefix + "." + name
			wantSet[childPath] = struct{}{}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(ft, childPath)
			}
		}
	}
	walk(reflect.TypeOf(config.BrandingConfig{}), config.BrandingSectionKey)

	gotSet := make(map[string]struct{}, len(BrandingKoanfPaths))
	for _, p := range BrandingKoanfPaths {
		if _, dup := gotSet[p]; dup {
			t.Errorf("duplicate path in BrandingKoanfPaths: %q", p)
		}
		gotSet[p] = struct{}{}
	}

	var missing, extra []string
	for p := range wantSet {
		if _, ok := gotSet[p]; !ok {
			missing = append(missing, p)
		}
	}
	for p := range gotSet {
		if _, ok := wantSet[p]; !ok {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("BrandingKoanfPaths missing config.BrandingConfig paths: %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("BrandingKoanfPaths has paths absent from config.BrandingConfig: %v", extra)
	}
}

func TestBrandingSection_LegacyAgentBadgesRowIgnoredOnLoad(t *testing.T) {
	// A legacy hub_settings row containing the retired agent_badges key must
	// load into koanf and decode into config.BrandingConfig without error.
	legacyDoc := json.RawMessage(`{"name":"Acme","agent_badges":"on"}`)
	merged, err := LoadSectionsIntoKoanf(map[string]json.RawMessage{
		BrandingSectionName: legacyDoc,
	})
	if err != nil {
		t.Fatalf("LoadSectionsIntoKoanf with legacy agent_badges key: %v", err)
	}
	var cfg config.BrandingConfig
	if err := merged.Unmarshal(config.BrandingSectionKey, &cfg); err != nil {
		t.Fatalf("koanf Unmarshal with legacy agent_badges key: %v", err)
	}
	if cfg.Name != "Acme" {
		t.Errorf("cfg.Name = %q, want Acme", cfg.Name)
	}
	if cfg.AgentHarnessBadge != "" || cfg.AgentModelBadge != "" {
		t.Errorf("expected empty new badge fields, got harness=%q model=%q",
			cfg.AgentHarnessBadge, cfg.AgentModelBadge)
	}
	resolved, errs := config.ResolveBranding(&cfg)
	if len(errs) != 0 {
		t.Fatalf("ResolveBranding errors: %v", errs)
	}
	if resolved.AgentHarnessBadgeEnabled() || resolved.AgentModelBadgeEnabled() {
		t.Error("expected both badge toggles off after loading legacy agent_badges row")
	}
}
