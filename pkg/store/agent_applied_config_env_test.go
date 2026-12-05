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

package store

import (
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

// TestAgentAppliedConfigMarshalJSONHidesEnvByDefault is the guard for the
// structural env-redaction choke point: AppliedConfig.Env must never reach a
// JSON encoding unless ResponseView has explicitly been called first. This is
// what lets a brand-new hub handler serialize a store.Agent (or an
// AgentAppliedConfig embedded in any other response type) without
// independently re-deriving the env-redaction rule -- forgetting to opt in
// fails closed (no env at all), never open.
func TestAgentAppliedConfigMarshalJSONHidesEnvByDefault(t *testing.T) {
	cfg := &AgentAppliedConfig{
		Image: "some-image",
		Env: map[string]string{
			"PLAIN_VAR":    "plain-value",
			"GITHUB_TOKEN": "ghp_should_never_be_marshaled",
		},
		InlineConfig: &api.ScionConfig{
			Env: map[string]string{
				"INLINE_PLAIN_VAR": "inline-plain-value",
				"GITHUB_TOKEN":     "ghp_should_never_be_marshaled",
			},
			Telemetry: &api.TelemetryConfig{
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://collector.example.com",
					Headers: map[string]string{
						"Authorization": "Bearer should-never-be-marshaled",
					},
				},
			},
		},
	}

	t.Run("direct marshal of a freshly constructed config omits env", func(t *testing.T) {
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, ok := decoded["env"]; ok {
			t.Errorf("env must not be present in the default marshal, got: %s", data)
		}
		// Unrelated fields still marshal normally -- this isn't a blanket
		// suppression of the whole type, only of Env.
		if decoded["image"] != "some-image" {
			t.Errorf("expected image to still marshal, got: %s", data)
		}
	})

	t.Run("marshal after ResponseView(false) still omits env", func(t *testing.T) {
		view := cfg.ResponseView(false)
		data, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, ok := decoded["env"]; ok {
			t.Errorf("env must not be present when canAttach is false, got: %s", data)
		}
	})

	t.Run("marshal after ResponseView(true) includes env minus GITHUB_TOKEN", func(t *testing.T) {
		view := cfg.ResponseView(true)
		data, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded struct {
			Env map[string]string `json:"env"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if decoded.Env["PLAIN_VAR"] != "plain-value" {
			t.Errorf("expected PLAIN_VAR to be present, got: %s", data)
		}
		if _, ok := decoded.Env["GITHUB_TOKEN"]; ok {
			t.Errorf("GITHUB_TOKEN must never be marshaled, even with canAttach true, got: %s", data)
		}
	})

	type inlineConfigJSON struct {
		Env       map[string]string `json:"env"`
		Telemetry *struct {
			Cloud *struct {
				Headers map[string]string `json:"headers"`
			} `json:"cloud"`
		} `json:"telemetry"`
	}
	decodeInlineConfig := func(t *testing.T, view *AgentAppliedConfig) inlineConfigJSON {
		t.Helper()
		data, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded struct {
			InlineConfig inlineConfigJSON `json:"inlineConfig"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return decoded.InlineConfig
	}

	t.Run("marshal after ResponseView(false) hides InlineConfig.Env and the telemetry header map", func(t *testing.T) {
		got := decodeInlineConfig(t, cfg.ResponseView(false))
		if got.Env != nil {
			t.Errorf("expected InlineConfig.Env to be absent when canAttach is false, got: %s", testutil.FormatEnvMap(got.Env))
		}
		if got.Telemetry != nil && got.Telemetry.Cloud != nil && got.Telemetry.Cloud.Headers != nil {
			t.Errorf("expected the telemetry header map to be absent when canAttach is false, got: %+v", got.Telemetry.Cloud.Headers)
		}
	})

	t.Run("marshal after ResponseView(true) includes InlineConfig.Env minus GITHUB_TOKEN, and the telemetry header map", func(t *testing.T) {
		got := decodeInlineConfig(t, cfg.ResponseView(true))
		if got.Env["INLINE_PLAIN_VAR"] != "inline-plain-value" {
			t.Errorf("expected INLINE_PLAIN_VAR to be present, got: %s", testutil.FormatEnvMap(got.Env))
		}
		if _, ok := got.Env["GITHUB_TOKEN"]; ok {
			t.Errorf("GITHUB_TOKEN must never be marshaled in InlineConfig.Env either, got: %s", testutil.FormatEnvMap(got.Env))
		}
		if got.Telemetry == nil || got.Telemetry.Cloud == nil {
			t.Fatal("expected telemetry cloud config to survive the response view")
		}
		if got.Telemetry.Cloud.Headers["Authorization"] != "Bearer should-never-be-marshaled" {
			t.Errorf("expected the telemetry header map to be present when canAttach is true, got: %+v", got.Telemetry.Cloud.Headers)
		}
	})

	t.Run("ResponseView deep-copies InlineConfig instead of aliasing it", func(t *testing.T) {
		original := &AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{"PLAIN_VAR": "v"},
				Telemetry: &api.TelemetryConfig{
					Cloud: &api.TelemetryCloudConfig{Headers: map[string]string{"Authorization": "v"}},
				},
			},
		}
		_ = original.ResponseView(false)

		// The response-hidden copy must not have cleared the original's
		// nested maps -- if ResponseView aliased InlineConfig instead of
		// deep-copying it, this would now be nil too.
		if original.InlineConfig.Env == nil {
			t.Error("ResponseView(false) must not clear the original InlineConfig.Env")
		}
		if original.InlineConfig.Telemetry.Cloud.Headers == nil {
			t.Error("ResponseView(false) must not clear the original telemetry header map")
		}

		data, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded struct {
			InlineConfig inlineConfigJSON `json:"inlineConfig"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if decoded.InlineConfig.Env["PLAIN_VAR"] != "v" {
			t.Errorf("expected the untouched original to still marshal its own InlineConfig.Env directly (no gate exists on the type itself), got: %s", testutil.FormatEnvMap(decoded.InlineConfig.Env))
		}
	})

	t.Run("ResponseView does not mutate the original config", func(t *testing.T) {
		original := &AgentAppliedConfig{Env: map[string]string{"PLAIN_VAR": "v"}}
		_ = original.ResponseView(true)
		data, err := json.Marshal(original)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, ok := decoded["env"]; ok {
			t.Errorf("calling ResponseView on a copy must not flip visibility on the original, got: %s", data)
		}
	})

	t.Run("a nil config's ResponseView is nil", func(t *testing.T) {
		var nilCfg *AgentAppliedConfig
		if got := nilCfg.ResponseView(true); got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})

	t.Run("an agent embedding the config also hides env by default", func(t *testing.T) {
		// Regression guard for the case that actually matters in the hub: a
		// handler that serializes a *store.Agent (or a type that embeds one,
		// like AgentWithCapabilities) without calling redactedAgentCopy /
		// ResponseView must still get no Env, because AppliedConfig keeps its
		// own MarshalJSON method regardless of what wraps it.
		agent := &Agent{
			ID:            "agent-1",
			AppliedConfig: cfg,
		}
		data, err := json.Marshal(agent)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded struct {
			AppliedConfig map[string]interface{} `json:"appliedConfig"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, ok := decoded.AppliedConfig["env"]; ok {
			t.Errorf("a store.Agent serialized without going through the response-view gate must not expose env, got: %s", data)
		}
	})

	t.Run("gatheredAsNeededKeys is always omitted from API JSON responses", func(t *testing.T) {
		withGathered := &AgentAppliedConfig{
			Image:                "test:latest",
			GatheredAsNeededKeys: map[string]string{"GOOGLE_CLOUD_PROJECT": "GOOGLE_CLOUD_PROJECT"},
		}
		for _, tc := range []struct {
			name string
			cfg  *AgentAppliedConfig
		}{
			{"raw", withGathered},
			{"ResponseView(false)", withGathered.ResponseView(false)},
			{"ResponseView(true)", withGathered.ResponseView(true)},
		} {
			data, err := json.Marshal(tc.cfg)
			if err != nil {
				t.Fatalf("%s marshal: %v", tc.name, err)
			}
			var decoded map[string]interface{}
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatalf("%s unmarshal: %v", tc.name, err)
			}
			if _, ok := decoded["gatheredAsNeededKeys"]; ok {
				t.Errorf("%s must omit gatheredAsNeededKeys from API responses, got: %s", tc.name, data)
			}
		}
		// Original struct is not mutated by ResponseView.
		if withGathered.GatheredAsNeededKeys["GOOGLE_CLOUD_PROJECT"] != "GOOGLE_CLOUD_PROJECT" {
			t.Errorf("ResponseView mutated original GatheredAsNeededKeys: %+v", withGathered.GatheredAsNeededKeys)
		}
	})

	t.Run("provisionFailed is cleared in ResponseView and omitted from API JSON responses", func(t *testing.T) {
		withFailed := &AgentAppliedConfig{
			Image:           "test:latest",
			ProvisionFailed: true,
		}
		for _, tc := range []struct {
			name      string
			cfg       *AgentAppliedConfig
			checkView bool
		}{
			{"raw", withFailed, false},
			{"ResponseView(false)", withFailed.ResponseView(false), true},
			{"ResponseView(true)", withFailed.ResponseView(true), true},
		} {
			if tc.checkView && tc.cfg.ProvisionFailed {
				t.Errorf("%s must clear ProvisionFailed in memory", tc.name)
			}
			data, err := json.Marshal(tc.cfg)
			if err != nil {
				t.Fatalf("%s marshal: %v", tc.name, err)
			}
			var decoded map[string]interface{}
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatalf("%s unmarshal: %v", tc.name, err)
			}
			if _, ok := decoded["provisionFailed"]; ok {
				t.Errorf("%s must omit provisionFailed from API responses, got: %s", tc.name, data)
			}
		}
		// Original struct is not mutated by ResponseView.
		if !withFailed.ProvisionFailed {
			t.Errorf("ResponseView mutated original ProvisionFailed to false")
		}
	})
}
