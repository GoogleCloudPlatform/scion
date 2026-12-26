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
	// VoiceProviderOpenAI selects the OpenAI Realtime turn-based provider.
	VoiceProviderOpenAI = "openai"

	// VoiceMaxModelLength caps configured voice provider model identifiers.
	VoiceMaxModelLength = 128
	// VoiceMaxVoiceIDLength caps preset voice identifiers.
	VoiceMaxVoiceIDLength = 64
	// VoiceMaxCredentialRefLength caps Hub-scoped credential reference names.
	VoiceMaxCredentialRefLength = 128
)

// VoiceSettings is the stored "voice" operational settings section.
// DB-only (no settings.yaml representation); written exclusively through
// /api/v1/admin/voice. Never stores raw secret values or arbitrary custom
// endpoints (custom endpoint overrides remain deploy-time operator-only).
type VoiceSettings struct {
	Provider                 string `json:"provider,omitempty"`
	GeminiModel              string `json:"gemini_model,omitempty"`
	GeminiVoice              string `json:"gemini_voice,omitempty"`
	GeminiCredentialRef      string `json:"gemini_credential_ref,omitempty"`
	OpenAIModel              string `json:"openai_model,omitempty"`
	OpenAIVoice              string `json:"openai_voice,omitempty"`
	ReplyRendererProvider    string `json:"reply_renderer_provider,omitempty"`
	ReplyRendererGeminiModel string `json:"reply_renderer_gemini_model,omitempty"`
	ReplyRendererOpenAIModel string `json:"reply_renderer_openai_model,omitempty"`
	CredentialVersion        int64  `json:"credential_version,omitempty"`
	// RequireConfirmation is the Hub policy restriction for spoken sends: when
	// true every Live send needs spoken readback and confirmation regardless
	// of any user's saved preference. It can only require confirmation, never
	// force immediate delivery.
	RequireConfirmation bool `json:"require_confirmation,omitempty"`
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
		"sk-",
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

// IsValidVoiceID checks that a preset voice identifier is either empty (unset)
// or 1..VoiceMaxVoiceIDLength ASCII bytes matching ^[A-Za-z0-9._-]{1,64}$.
// Rejects whitespace, control characters, slashes, query/fragment characters,
// HTML/markup characters, and non-ASCII bytes.
func IsValidVoiceID(id string) bool {
	if id == "" {
		return true
	}
	if len(id) > VoiceMaxVoiceIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// Validate normalizes and validates VoiceSettings against the closed provider
// allowlist, model identifier rules, voice identifier rules, and credential
// reference identifier rules.
func (s VoiceSettings) Validate() (VoiceSettings, error) {
	out := VoiceSettings{
		Provider:                 strings.ToLower(strings.TrimSpace(s.Provider)),
		GeminiModel:              strings.TrimSpace(s.GeminiModel),
		GeminiVoice:              strings.Trim(s.GeminiVoice, " "),
		GeminiCredentialRef:      strings.TrimSpace(s.GeminiCredentialRef),
		OpenAIModel:              strings.TrimSpace(s.OpenAIModel),
		OpenAIVoice:              strings.Trim(s.OpenAIVoice, " "),
		ReplyRendererProvider:    strings.ToLower(strings.TrimSpace(s.ReplyRendererProvider)),
		ReplyRendererGeminiModel: strings.TrimSpace(s.ReplyRendererGeminiModel),
		ReplyRendererOpenAIModel: strings.TrimSpace(s.ReplyRendererOpenAIModel),
		CredentialVersion:        s.CredentialVersion,
		RequireConfirmation:      s.RequireConfirmation,
	}
	if out.CredentialVersion < 0 {
		return VoiceSettings{}, fmt.Errorf("invalid credential_version: must be non-negative")
	}
	switch out.Provider {
	case VoiceProviderUnconfigured, VoiceProviderGemini, VoiceProviderOpenAI:
		// valid closed allowlist
	default:
		return VoiceSettings{}, fmt.Errorf("voice provider %q is not supported; allowed values are \"\" (unconfigured), \"gemini\", or \"openai\"", out.Provider)
	}
	if out.GeminiModel != "" && !IsValidVoiceModel(out.GeminiModel) {
		return VoiceSettings{}, fmt.Errorf("invalid gemini_model %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._:-]", out.GeminiModel, VoiceMaxModelLength)
	}
	if out.GeminiVoice != "" && !IsValidVoiceID(out.GeminiVoice) {
		return VoiceSettings{}, fmt.Errorf("invalid gemini_voice %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._-]", out.GeminiVoice, VoiceMaxVoiceIDLength)
	}
	if out.GeminiCredentialRef != "" && !IsValidVoiceCredentialRefName(out.GeminiCredentialRef) {
		if looksLikeRawAPIKey(out.GeminiCredentialRef) {
			return VoiceSettings{}, fmt.Errorf("invalid gemini_credential_ref: raw API keys are not permitted; provide a Hub-scoped secret reference name")
		}
		return VoiceSettings{}, fmt.Errorf("invalid gemini_credential_ref: must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$")
	}
	if out.OpenAIModel != "" && !IsValidVoiceModel(out.OpenAIModel) {
		return VoiceSettings{}, fmt.Errorf("invalid openai_model %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._:-]", out.OpenAIModel, VoiceMaxModelLength)
	}
	if out.OpenAIVoice != "" && !IsValidVoiceID(out.OpenAIVoice) {
		return VoiceSettings{}, fmt.Errorf("invalid openai_voice %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._-]", out.OpenAIVoice, VoiceMaxVoiceIDLength)
	}
	switch out.ReplyRendererProvider {
	case VoiceProviderUnconfigured, VoiceProviderGemini, VoiceProviderOpenAI:
		// valid closed allowlist
	default:
		return VoiceSettings{}, fmt.Errorf("reply_renderer_provider %q is not supported; allowed values are \"\" (unconfigured), \"gemini\", or \"openai\"", out.ReplyRendererProvider)
	}
	if out.ReplyRendererGeminiModel != "" && !IsValidVoiceModel(out.ReplyRendererGeminiModel) {
		return VoiceSettings{}, fmt.Errorf("invalid reply_renderer_gemini_model %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._:-]", out.ReplyRendererGeminiModel, VoiceMaxModelLength)
	}
	if out.ReplyRendererOpenAIModel != "" && !IsValidVoiceModel(out.ReplyRendererOpenAIModel) {
		return VoiceSettings{}, fmt.Errorf("invalid reply_renderer_openai_model %q: must be 1-%d ASCII identifier characters [A-Za-z0-9._:-]", out.ReplyRendererOpenAIModel, VoiceMaxModelLength)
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
				"enum": []interface{}{"", "gemini", "openai"},
			},
			"gemini_model": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxModelLength,
			},
			"gemini_voice": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxVoiceIDLength,
			},
			"gemini_credential_ref": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxCredentialRefLength,
			},
			"openai_model": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxModelLength,
			},
			"openai_voice": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxVoiceIDLength,
			},
			"reply_renderer_provider": map[string]interface{}{
				"type": "string",
				"enum": []interface{}{"", "gemini", "openai"},
			},
			"reply_renderer_gemini_model": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxModelLength,
			},
			"reply_renderer_openai_model": map[string]interface{}{
				"type":      "string",
				"maxLength": VoiceMaxModelLength,
			},
			"credential_version": map[string]interface{}{
				"type":    "integer",
				"minimum": 0,
			},
			"require_confirmation": map[string]interface{}{
				"type": "boolean",
			},
		},
		"additionalProperties": false,
	}
}
