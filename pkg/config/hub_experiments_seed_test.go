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

package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

func TestHubExperiments_SchemaValidation(t *testing.T) {
	validYAML := "schema_version: \"1\"\nserver:\n  hub:\n    experiments:\n      hub.artifacts: true\n      web.agent_edit: false\n"
	errs, err := ValidateSettings([]byte(validYAML), "1")
	if err != nil || len(errs) > 0 {
		t.Fatalf("valid server.hub.experiments rejected: errs=%v err=%v", errs, err)
	}

	badKeyYAML := "schema_version: \"1\"\nserver:\n  hub:\n    experiments:\n      NotValid: true\n"
	errs, err = ValidateSettings([]byte(badKeyYAML), "1")
	if err != nil {
		t.Fatalf("ValidateSettings error: %v", err)
	}
	if len(errs) == 0 {
		t.Fatal("expected schema validation error for invalid experiment key name")
	}

	badValYAML := "schema_version: \"1\"\nserver:\n  hub:\n    experiments:\n      hub.artifacts: \"yes\"\n"
	errs, err = ValidateSettings([]byte(badValYAML), "1")
	if err != nil {
		t.Fatalf("ValidateSettings error: %v", err)
	}
	if len(errs) == 0 {
		t.Fatal("expected schema validation error for non-boolean experiment value")
	}
}

func TestHubExperiments_SchemaPatternMatchesNamePattern(t *testing.T) {
	raw, err := GetSettingsSchemaJSON("1")
	if err != nil {
		t.Fatalf("GetSettingsSchemaJSON: %v", err)
	}
	var root struct {
		Defs struct {
			ServerHub struct {
				Properties struct {
					Experiments struct {
						PatternProperties map[string]json.RawMessage `json:"patternProperties"`
					} `json:"experiments"`
				} `json:"properties"`
			} `json:"serverHub"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	pp := root.Defs.ServerHub.Properties.Experiments.PatternProperties
	if _, ok := pp[experiments.NamePattern]; !ok {
		t.Fatalf("server.hub.experiments patternProperties = %v, want key %q", pp, experiments.NamePattern)
	}
}

func TestHubExperiments_V1RoundTrip(t *testing.T) {
	in := map[string]bool{
		"hub.artifacts":  true,
		"web.agent_edit": false,
	}
	v1 := &V1ServerConfig{
		Hub: &V1ServerHubConfig{
			Experiments: in,
		},
	}
	gc := ConvertV1ServerToGlobalConfig(v1)
	if !maps.Equal(gc.Hub.Experiments, in) {
		t.Fatalf("gc.Hub.Experiments = %v, want %v", gc.Hub.Experiments, in)
	}
	// Mutating v1 does not mutate gc.
	in["hub.artifacts"] = false
	if !gc.Hub.Experiments["hub.artifacts"] {
		t.Fatal("ConvertV1ServerToGlobalConfig aliased v1.Hub.Experiments")
	}

	back := ConvertGlobalToV1ServerConfig(gc)
	want := map[string]bool{"hub.artifacts": true, "web.agent_edit": false}
	if !maps.Equal(back.Hub.Experiments, want) {
		t.Fatalf("back.Hub.Experiments = %v, want %v", back.Hub.Experiments, want)
	}

	empty := ConvertGlobalToV1ServerConfig(&GlobalConfig{})
	if len(empty.Hub.Experiments) != 0 {
		t.Fatalf("empty.Hub.Experiments = %v, want empty", empty.Hub.Experiments)
	}
}

func TestHubExperiments_LoadGlobalConfigPreservesDottedKeys(t *testing.T) {
	dir := t.TempDir()
	settingsYAML := `schema_version: "1"
server:
  hub:
    experiments:
      hub.artifacts: true
      hub.mcp_server: false
`
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(settingsYAML), 0o600); err != nil {
		t.Fatalf("write settings.yaml: %v", err)
	}
	gc, err := LoadGlobalConfig(dir)
	if err != nil {
		t.Fatalf("LoadGlobalConfig: %v", err)
	}
	want := map[string]bool{
		"hub.artifacts":  true,
		"hub.mcp_server": false,
	}
	if !maps.Equal(gc.Hub.Experiments, want) {
		t.Fatalf("gc.Hub.Experiments = %v, want %v", gc.Hub.Experiments, want)
	}
}

func TestSeedExperimentsEnvVar_UnmatchedAndValidate(t *testing.T) {
	unmatched := FindUnmatchedSettingsEnv([]string{
		SeedExperimentsEnvVar + "=hub.artifacts=true,web.agent_edit=false",
	}, nil)
	if len(unmatched) != 0 {
		t.Fatalf("FindUnmatchedSettingsEnv flagged %s: %+v", SeedExperimentsEnvVar, unmatched)
	}

	inert := FindUnmatchedSettingsEnv([]string{
		"SCION_SERVER_HUB_EXPERIMENTS=hub.artifacts=true",
	}, nil)
	if len(inert) != 1 || inert[0].Name != "SCION_SERVER_HUB_EXPERIMENTS" || inert[0].Suggestion != SeedExperimentsEnvVar {
		t.Fatalf("FindUnmatchedSettingsEnv(SCION_SERVER_HUB_EXPERIMENTS) = %+v, want [{Name:SCION_SERVER_HUB_EXPERIMENTS Suggestion:%s}]", inert, SeedExperimentsEnvVar)
	}

	if err := ValidateServerEnv([]string{
		SeedExperimentsEnvVar + "=hub.artifacts=true,web.agent_edit=false",
	}, nil); err != nil {
		t.Fatalf("ValidateServerEnv rejected valid %s: %v", SeedExperimentsEnvVar, err)
	}

	// Unknown (but syntactically valid) names pass ValidateServerEnv; startup warns & skips them.
	if err := ValidateServerEnv([]string{
		SeedExperimentsEnvVar + "=hub.future_flag=true",
	}, nil); err != nil {
		t.Fatalf("ValidateServerEnv rejected unknown-but-valid %s: %v", SeedExperimentsEnvVar, err)
	}

	for _, badVal := range []string{
		"hub.artifacts",
		"hub.artifacts=maybe",
		"BadName=true",
		"=true",
	} {
		err := ValidateServerEnv([]string{SeedExperimentsEnvVar + "=" + badVal}, nil)
		if err == nil {
			t.Fatalf("ValidateServerEnv accepted malformed %s=%q", SeedExperimentsEnvVar, badVal)
		}
		if !strings.Contains(err.Error(), SeedExperimentsEnvVar) {
			t.Fatalf("ValidateServerEnv error %q missing env var name %s", err.Error(), SeedExperimentsEnvVar)
		}
	}
}
