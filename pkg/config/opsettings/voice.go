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
	"fmt"
	"strings"
)

// VoiceSectionName is the name of the DB-backed operational settings section
// that stores Hub-level Voice Mode provider configuration.
const VoiceSectionName = "voice"

const (
	// VoiceProviderUnconfigured fails voice session creation closed.
	VoiceProviderUnconfigured = ""
	// VoiceProviderGemini selects the Gemini Live turn-based provider.
	VoiceProviderGemini = "gemini"

	// VoiceMaxModelLength caps configured Gemini Live model identifiers.
	VoiceMaxModelLength = 128
	// VoiceMaxCredentialRefLength caps Hub-scoped credential reference names.
	VoiceMaxCredentialRefLength = 128
)

// VoiceSettings is the stored "voice" operational settings section.
// DB-only (no settings.yaml representation); written exclusively through
// /api/v1/admin/voice. Never stores raw secret values or arbitrary custom
// endpoints (custom endpoint overrides remain deploy-time operator-only).
type VoiceSettings struct {
	Provider            string `json:"provider,omitempty"`
	GeminiModel         string `json:"gemini_model,omitempty"`
	GeminiCredentialRef string `json:"gemini_credential_ref,omitempty"`
	CredentialVersion   int64  `json:"credential_version,omitempty"`
}

// DefaultVoiceSettings returns the fail-closed zero configuration.
func DefaultVoiceSettings() VoiceSettings {
	return VoiceSettings{}
}

// looksLikeRawAPIKey reports whether name matches a known raw API key or token
// prefix so raw credentials cannot be stored as a credential reference name.
func looksLikeRawAPIKey(name string) bool {
	for _, prefix := range []string{
		"AIza",
		"AKIA",
		"ASIA",
		"ghp_",
		"gho_",
		"ghu_",
		"ghs_",
		"ghr_",
		"github_pat_",
		"glpat_",
		"sk_",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// IsValidVoiceCredentialRefName checks strict server-side credential reference
// identifier grammar: ^[A-Za-z_][A-Za-z0-9_]{0,127}$, and rejects raw API key prefixes.
func IsValidVoiceCredentialRefName(name string) bool {
	if len(name) == 0 || len(name) > VoiceMaxCredentialRefLength {
		return false
	}
	if looksLikeRawAPIKey(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// IsValidVoiceModel checks that a non-empty Gemini model identifier uses only
// safe identifier characters and fits within VoiceMaxModelLength.
func IsValidVoiceModel(model string) bool {
	if len(model) == 0 || len(model) > VoiceMaxModelLength {
		return false
	}
	for i := 0; i < len(model); i++ {
		c := model[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == ':' {
			continue
		}
		return false
	}
	return true
}

// Validate normalizes and validates VoiceSettings against the closed provider
// allowlist, model identifier rules, and credential reference identifier rules.
func (s VoiceSettings) Validate() (VoiceSettings, error) {
	out := VoiceSettings{
		Provider:            strings.ToLower(strings.TrimSpace(s.Provider)),
		GeminiModel:         strings.TrimSpace(s.GeminiModel),
		GeminiCredentialRef: strings.TrimSpace(s.GeminiCredentialRef),
		CredentialVersion:   s.CredentialVersion,
	}
	if out.CredentialVersion < 0 {
		return VoiceSettings{}, fmt.Errorf("invalid credential_version: must be non-negative")
	}
	switch out.Provider {
	case VoiceProviderUnconfigured, VoiceProviderGemini:
		// valid closed allowlist
	default:
		return VoiceSettings{}, fmt.Errorf("voice provider %q is not supported; allowed values are \"\" (unconfigured) or \"gemini\"", out.Provider)
	}
	if out.GeminiModel != "" && !IsValidVoiceModel(out.GeminiModel) {
		return VoiceSettings{}, fmt.Errorf("invalid gemini_model %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._:-]", out.GeminiModel, VoiceMaxModelLength)
	}
	if out.GeminiCredentialRef != "" && !IsValidVoiceCredentialRefName(out.GeminiCredentialRef) {
		if looksLikeRawAPIKey(out.GeminiCredentialRef) {
			return VoiceSettings{}, fmt.Errorf("invalid gemini_credential_ref: raw API keys are not permitted; provide a Hub-scoped secret reference name")
		}
		return VoiceSettings{}, fmt.Errorf("invalid gemini_credential_ref: must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$")
	}
	return out, nil
}

// ParseVoiceDoc resolves a stored "voice" operational settings document.
// Empty/absent documents return DefaultVoiceSettings (fail-closed).
func ParseVoiceDoc(raw json.RawMessage) (VoiceSettings, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return DefaultVoiceSettings(), nil
	}
	var s VoiceSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		return VoiceSettings{}, fmt.Errorf("parse voice settings: %w", err)
	}
	return s.Validate()
}

func voiceSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"provider": map[string]interface{}{
				"type": "string",
				"enum": []interface{}{"", "gemini"},
			},
			"gemini_model": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxModelLength,
			},
			"gemini_credential_ref": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxCredentialRefLength,
			},
			"credential_version": map[string]interface{}{
				"type":    "integer",
				"minimum": 0,
			},
		},
		"additionalProperties": false,
	}
}
