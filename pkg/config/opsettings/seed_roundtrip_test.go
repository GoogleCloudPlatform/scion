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

package opsettings_test

import (
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

// TestSeedEquivalentRoundTrip verifies that every SeedEquivalent produced by
// DetectDeprecatedServerEnv maps back through LoadSeedEnvKoanf to the original
// KoanfKey. This catches prefix mismatches — e.g. SCION_SEED_SERVER_ being
// used for non-server.* keys like telemetry.enabled (which would map to
// server.telemetry.enabled instead of telemetry.enabled).
func TestSeedEquivalentRoundTrip(t *testing.T) {
	// Build a koanf with a mix of server.* and non-server.* Layer-1 keys.
	k := koanf.New(".")
	_ = k.Load(confmap.Provider(map[string]interface{}{
		"server.hub.admin_emails":      []string{"admin@test.com"},
		"server.auth.user_access_mode": "invite",
		"server.hub.public_url":        "https://hub.test.com",
		"telemetry.enabled":            true,
		"default_max_turns":            100,
		"image_registry":               "gcr.io/test",
	}, "."), nil)

	deprecated := opsettings.DetectDeprecatedServerEnv(k)
	if len(deprecated) == 0 {
		t.Fatal("expected deprecated vars for round-trip test")
	}

	for _, d := range deprecated {
		d := d
		t.Run(d.KoanfKey, func(t *testing.T) {
			t.Setenv(d.SeedEquivalent, "test-value")
			seedK := config.LoadSeedEnvKoanf()

			if !seedK.Exists(d.KoanfKey) {
				t.Errorf("SeedEquivalent round-trip failed:\n  SeedEquivalent: %s\n  expected key:   %s\n  actual keys:    %v",
					d.SeedEquivalent, d.KoanfKey, seedK.Keys())
			}
		})
	}
}

// TestSeedEquivalentRoundTrip_TelemetrySpecific is a focused test for
// telemetry.enabled, the specific key that triggered the B2 fix.
func TestSeedEquivalentRoundTrip_TelemetrySpecific(t *testing.T) {
	k := koanf.New(".")
	_ = k.Load(confmap.Provider(map[string]interface{}{
		"telemetry.enabled": true,
	}, "."), nil)

	deprecated := opsettings.DetectDeprecatedServerEnv(k)
	if len(deprecated) != 1 {
		t.Fatalf("expected 1 deprecated var for telemetry.enabled, got %d", len(deprecated))
	}

	d := deprecated[0]
	if d.SeedEquivalent != "SCION_SEED_TELEMETRY_ENABLED" {
		t.Fatalf("expected SeedEquivalent SCION_SEED_TELEMETRY_ENABLED, got %q", d.SeedEquivalent)
	}

	t.Setenv("SCION_SEED_TELEMETRY_ENABLED", "true")
	seedK := config.LoadSeedEnvKoanf()

	if !seedK.Exists("telemetry.enabled") {
		t.Errorf("SCION_SEED_TELEMETRY_ENABLED did not map to telemetry.enabled; keys: %v", seedK.Keys())
	}
	if seedK.Exists("server.telemetry.enabled") {
		t.Error("SCION_SEED_TELEMETRY_ENABLED should NOT map to server.telemetry.enabled")
	}
}

// TestExperimentsSectionSkippedBySeeding verifies that the experiments
// section, like messaging and maintenance, has KoanfPaths == nil and is
// therefore invisible to seeding: ExtractSectionFromKoanf returns an empty
// document regardless of what the bootstrap koanf contains (ptone/scion#2217).
func TestExperimentsSectionSkippedBySeeding(t *testing.T) {
	sec := opsettings.SectionByName("experiments")
	if sec == nil {
		t.Fatal("experiments section not registered")
	}
	if sec.KoanfPaths != nil {
		t.Fatalf("experiments section has KoanfPaths %v, want nil (DB-only, seeding skips it)", sec.KoanfPaths)
	}

	k := koanf.New(".")
	_ = k.Load(confmap.Provider(map[string]interface{}{
		"web.sample_flag": false,
	}, "."), nil)

	raw, err := opsettings.ExtractSectionFromKoanf(k, "experiments")
	if err != nil {
		t.Fatalf("ExtractSectionFromKoanf: %v", err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(doc) != 0 {
		t.Errorf("expected empty doc (seeding skipped), got %v", doc)
	}
}

// SCION_SEED_SERVER_FEDERATION_ALGORITHMS is comma-split in bootstrap material,
// so the extracted federation section carries a list (ptone/scion#3836).
func TestExtractFederationSection_AlgorithmsFromSeedEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_SEED_SERVER_FEDERATION_ALGORITHMS", "RS256,ES256")

	doc, err := opsettings.ExtractSectionFromKoanf(config.LoadServerSeedBootstrapKoanf("", nil), "federation")
	if err != nil {
		t.Fatal(err)
	}
	var fed struct {
		Algorithms []string `json:"algorithms"`
	}
	if err := json.Unmarshal(doc, &fed); err != nil {
		t.Fatalf("federation section %s: %v", doc, err)
	}
	if len(fed.Algorithms) != 2 || fed.Algorithms[0] != "RS256" || fed.Algorithms[1] != "ES256" {
		t.Errorf("federation algorithms = %v, want [RS256 ES256] (doc %s)", fed.Algorithms, doc)
	}
}
