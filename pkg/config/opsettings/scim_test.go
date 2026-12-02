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
	"testing"

	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

func TestSCIMExtractExcludesSecrets(t *testing.T) {
	k := koanf.New(".")
	_ = k.Load(confmap.Provider(map[string]interface{}{
		"server.scim.enabled":               true,
		"server.scim.max_tokens":            25,
		"server.scim.token_max_expiry_days": 180,
		"server.scim.rate_limit_per_minute": 240,
		"server.scim.delete_mode":           "deactivate",
		"server.scim.token":                 "scion_scim_supersecret",
		"server.scim.bearer_token":          "scion_scim_supersecret2",
		"server.scim.api_key":               "secret_key",
		"server.scim.secret":                "secret_val",
	}, "."), nil)

	raw, err := ExtractSectionFromKoanf(k, SCIMSectionName)
	if err != nil {
		t.Fatalf("ExtractSectionFromKoanf(scim) error: %v", err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal scim doc: %v", err)
	}
	for _, secretKey := range []string{"token", "bearer_token", "api_key", "secret"} {
		if _, exists := doc[secretKey]; exists {
			t.Errorf("scim section doc must NOT contain %q (secret material)", secretKey)
		}
	}
	if errs := Validate(SCIMSectionName, raw); len(errs) > 0 {
		t.Fatalf("Validate(scim) failed: %v", errs)
	}
	for _, secretKey := range []string{"token", "bearer_token", "api_key", "secret"} {
		bad := json.RawMessage(`{"` + secretKey + `":"leaked"}`)
		if errs := Validate(SCIMSectionName, bad); len(errs) == 0 {
			t.Errorf("Validate(scim) should reject %q", secretKey)
		}
	}
}

func TestSCIMSettingsRoundTripAndDefaults(t *testing.T) {
	for _, kp := range []string{
		"server.scim",
		"server.scim.enabled",
		"server.scim.max_tokens",
		"server.scim.token_max_expiry_days",
		"server.scim.rate_limit_per_minute",
		"server.scim.delete_mode",
	} {
		if got := OwningSection(kp); got != SCIMSectionName {
			t.Errorf("OwningSection(%q) = %q, want %q", kp, got, SCIMSectionName)
		}
	}

	eff := (SCIMSettings{}).Effective()
	if eff.Enabled != false {
		t.Errorf("default Enabled = %v, want false", eff.Enabled)
	}
	if eff.MaxTokens != 10 {
		t.Errorf("default MaxTokens = %d, want 10", eff.MaxTokens)
	}
	if eff.TokenMaxExpiryDays != 365 {
		t.Errorf("default TokenMaxExpiryDays = %d, want 365", eff.TokenMaxExpiryDays)
	}
	if eff.RateLimitPerMinute != 120 {
		t.Errorf("default RateLimitPerMinute = %d, want 120", eff.RateLimitPerMinute)
	}
	if eff.DeleteMode != SCIMDeleteModeDeactivate {
		t.Errorf("default DeleteMode = %q, want %q", eff.DeleteMode, SCIMDeleteModeDeactivate)
	}

	withDef := (SCIMSettings{}).WithDefaults()
	if withDef.Enabled == nil || *withDef.Enabled != false {
		t.Errorf("WithDefaults().Enabled = %v, want false", withDef.Enabled)
	}
	if withDef.MaxTokens == nil || *withDef.MaxTokens != 10 {
		t.Errorf("WithDefaults().MaxTokens = %v, want 10", withDef.MaxTokens)
	}

	raw, err := json.Marshal(withDef)
	if err != nil {
		t.Fatalf("marshal WithDefaults: %v", err)
	}
	if errs := Validate(SCIMSectionName, raw); len(errs) > 0 {
		t.Fatalf("Validate(WithDefaults) failed: %v", errs)
	}
}

// Effective never yields a value a validated document could not hold, so an
// unvalidated settings.yaml bootstrap value cannot reach the effective
// config: an unknown delete_mode resolves to the default, a recognizable one
// to its canonical form, and each number is clamped to its bounds.
func TestSCIMSettingsEffectiveFailSafe(t *testing.T) {
	intp := func(v int) *int { return &v }
	cases := []struct {
		name string
		in   SCIMSettings
		want SCIMConfig
	}{
		{
			name: "unknown mode, numbers above bounds",
			in:   SCIMSettings{DeleteMode: "hard_delete", MaxTokens: intp(999), TokenMaxExpiryDays: intp(9999), RateLimitPerMinute: intp(1000000)},
			want: SCIMConfig{MaxTokens: SCIMMaxMaxTokens, TokenMaxExpiryDays: SCIMMaxTokenMaxExpiryDays, RateLimitPerMinute: SCIMMaxRateLimitPerMinute, DeleteMode: SCIMDefaultDeleteMode},
		},
		{
			name: "numbers below bounds",
			in:   SCIMSettings{MaxTokens: intp(0), TokenMaxExpiryDays: intp(-3), RateLimitPerMinute: intp(0)},
			want: SCIMConfig{MaxTokens: SCIMMinMaxTokens, TokenMaxExpiryDays: SCIMMinTokenMaxExpiryDays, RateLimitPerMinute: SCIMMinRateLimitPerMinute, DeleteMode: SCIMDefaultDeleteMode},
		},
		{
			name: "recognizable values in non-canonical form",
			in:   SCIMSettings{Enabled: func() *bool { b := true; return &b }(), DeleteMode: " SAFE_DELETE "},
			want: SCIMConfig{Enabled: true, MaxTokens: SCIMDefaultMaxTokens, TokenMaxExpiryDays: SCIMDefaultTokenMaxExpiryDays, RateLimitPerMinute: SCIMDefaultRateLimitPerMinute, DeleteMode: SCIMDeleteModeSafeDelete},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.Effective(); got != tc.want {
				t.Errorf("Effective() = %+v, want %+v", got, tc.want)
			}
			raw, err := json.Marshal(tc.in.WithDefaults())
			if err != nil {
				t.Fatalf("marshal WithDefaults: %v", err)
			}
			if errs := Validate(SCIMSectionName, raw); len(errs) > 0 {
				t.Errorf("WithDefaults() is not a valid document: %v", errs)
			}
		})
	}
}

func TestSCIMValidateCrossField(t *testing.T) {
	invalidCases := []struct {
		name string
		doc  string
	}{
		{"removed default_role rejected", `{"default_role":"member"}`},
		{"zero max_tokens", `{"max_tokens":0}`},
		{"negative max_tokens", `{"max_tokens":-1}`},
		{"too large max_tokens", `{"max_tokens":51}`},
		{"zero token_max_expiry_days", `{"token_max_expiry_days":0}`},
		{"too large token_max_expiry_days", `{"token_max_expiry_days":366}`},
		{"zero rate_limit_per_minute", `{"rate_limit_per_minute":0}`},
		{"too large rate_limit_per_minute", `{"rate_limit_per_minute":10001}`},
		{"unknown delete_mode", `{"delete_mode":"hard_delete"}`},
		{"non-canonical delete_mode", `{"delete_mode":"Safe_Delete"}`},
		{"empty delete_mode", `{"delete_mode":""}`},
		{"additional unknown property", `{"unknown_field":true}`},
	}
	for _, tc := range invalidCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if errs := Validate(SCIMSectionName, json.RawMessage(tc.doc)); len(errs) == 0 {
				t.Errorf("Validate(scim, %s) returned no errors, want rejection", tc.doc)
			}
		})
	}

	validCases := []struct {
		name string
		doc  string
	}{
		{"empty object", `{}`},
		{"disabled defaults", `{"enabled":false,"max_tokens":10,"token_max_expiry_days":365,"rate_limit_per_minute":120,"delete_mode":"deactivate"}`},
		{"enabled min bounds", `{"enabled":true,"max_tokens":1,"token_max_expiry_days":1,"rate_limit_per_minute":1,"delete_mode":"deactivate"}`},
		{"max bounds opt-in safe_delete", `{"enabled":true,"max_tokens":50,"token_max_expiry_days":365,"rate_limit_per_minute":10000,"delete_mode":"safe_delete"}`},
	}
	for _, tc := range validCases {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			if errs := Validate(SCIMSectionName, json.RawMessage(tc.doc)); len(errs) > 0 {
				t.Errorf("Validate(scim, %s) returned unexpected errors: %v", tc.doc, errs)
			}
		})
	}

	// Direct struct Validate() checks (for programmatic callers bypassing JSON Schema).
	zero := 0
	over := 51
	s := SCIMSettings{
		MaxTokens:          &over,
		TokenMaxExpiryDays: &zero,
		RateLimitPerMinute: &zero,
		DeleteMode:         "DEACTIVATE",
	}
	if errs := s.Validate(); len(errs) != 4 {
		t.Errorf("SCIMSettings.Validate() returned %d errors, want 4: %v", len(errs), errs)
	}
}
