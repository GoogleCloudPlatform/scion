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
	"strings"
	"testing"

	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestAPIRateLimitsSection_Validation(t *testing.T) {
	valid := []string{
		`{}`,
		`{"hub_requests_per_minute":0,"hub_burst":0}`,
		`{"hub_requests_per_minute":600,"hub_burst":1200,"default_project_requests_per_minute":120,"default_project_burst":240,"max_project_requests_per_minute":300}`,
		`{"default_project_requests_per_minute":0,"max_project_requests_per_minute":300}`,
		`{"hub_requests_per_minute":1000000,"hub_burst":5000000}`,
	}
	for _, raw := range valid {
		if errs := Validate(APIRateLimitsSectionName, json.RawMessage(raw)); len(errs) > 0 {
			t.Errorf("Validate(%s) unexpectedly failed: %v", raw, errs)
		}
		if _, err := ParseAPIRateLimitsDoc(json.RawMessage(raw)); err != nil {
			t.Errorf("ParseAPIRateLimitsDoc(%s) unexpectedly failed: %v", raw, err)
		}
	}

	invalid := []struct {
		raw     string
		wantSub string
	}{
		{`{"hub_requests_per_minute":-1}`, "hub_requests_per_minute"},
		{`{"hub_requests_per_minute":1000001}`, "hub_requests_per_minute"},
		{`{"hub_burst":5000001}`, "hub_burst"},
		{`{"default_project_requests_per_minute":1000001}`, "default_project_requests_per_minute"},
		{`{"default_project_burst":5000001}`, "default_project_burst"},
		{`{"max_project_requests_per_minute":1000001}`, "max_project_requests_per_minute"},
		{`{"default_project_requests_per_minute":500,"max_project_requests_per_minute":300}`, "exceeds max_project_requests_per_minute"},
		{`{"unknown_field":1}`, "additional"},
	}
	for _, tc := range invalid {
		errs := Validate(APIRateLimitsSectionName, json.RawMessage(tc.raw))
		if len(errs) == 0 {
			t.Errorf("Validate(%s): expected error containing %q, got nil", tc.raw, tc.wantSub)
			continue
		}
		var msgs []string
		for _, e := range errs {
			msgs = append(msgs, e.Path+": "+e.Message)
		}
		joined := strings.Join(msgs, "; ")
		if !strings.Contains(strings.ToLower(joined), strings.ToLower(tc.wantSub)) {
			t.Errorf("Validate(%s): got %q, want substring %q", tc.raw, joined, tc.wantSub)
		}
	}
}

func TestAPIRateLimitsSection_KoanfRoundTrip(t *testing.T) {
	k := koanf.New(".")
	if err := k.Load(confmap.Provider(map[string]any{
		config.HubAPIRateLimitsHubRequestsPerMinuteKey:            600,
		config.HubAPIRateLimitsHubBurstKey:                        1000,
		config.HubAPIRateLimitsDefaultProjectRequestsPerMinuteKey: 120,
		config.HubAPIRateLimitsDefaultProjectBurstKey:             240,
		config.HubAPIRateLimitsMaxProjectRequestsPerMinuteKey:     300,
	}, "."), nil); err != nil {
		t.Fatal(err)
	}

	raw, err := ExtractSectionFromKoanf(k, APIRateLimitsSectionName)
	if err != nil {
		t.Fatalf("ExtractSectionFromKoanf: %v", err)
	}
	parsed, err := ParseAPIRateLimitsDoc(raw)
	if err != nil {
		t.Fatalf("ParseAPIRateLimitsDoc: %v", err)
	}
	cfg := parsed.ToConfig()
	if cfg.HubRequestsPerMinute != 600 || cfg.HubBurst != 1000 ||
		cfg.DefaultProjectRequestsPerMinute != 120 || cfg.DefaultProjectBurst != 240 ||
		cfg.MaxProjectRequestsPerMinute != 300 {
		t.Fatalf("unexpected round-tripped config: %+v", cfg)
	}

	reloaded, err := LoadSectionsIntoKoanf(map[string]json.RawMessage{
		APIRateLimitsSectionName: raw,
	})
	if err != nil {
		t.Fatalf("LoadSectionsIntoKoanf: %v", err)
	}
	if reloaded.Int(config.HubAPIRateLimitsHubRequestsPerMinuteKey) != 600 ||
		reloaded.Int(config.HubAPIRateLimitsMaxProjectRequestsPerMinuteKey) != 300 {
		t.Fatalf("unexpected reloaded koanf values: hub=%d max=%d",
			reloaded.Int(config.HubAPIRateLimitsHubRequestsPerMinuteKey),
			reloaded.Int(config.HubAPIRateLimitsMaxProjectRequestsPerMinuteKey))
	}
}
