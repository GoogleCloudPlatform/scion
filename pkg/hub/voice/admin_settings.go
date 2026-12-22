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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/gorilla/websocket"
)

const (
	// AdminVoiceAuditMutation is the mutation_type recorded on voice settings saves/resets.
	AdminVoiceAuditMutation = "hub_setting_update"
	// AdminVoiceAuditNotAppliedMutation is recorded if a mutation fails after auditing.
	AdminVoiceAuditNotAppliedMutation = "hub_setting_update_not_applied"
	// AdminVoiceAuditSurface identifies the admin voice settings write path.
	AdminVoiceAuditSurface = "admin-voice-settings"

	// MaxVoiceProviderSecretBytes caps the length of a submitted provider API key.
	MaxVoiceProviderSecretBytes = 4096

	maxAdminVoiceBodyBytes = 16 * 1024

	invalidVoiceSecretMsg = "invalid provider API key: must be 1-4096 printable ASCII characters with no whitespace or control characters"
)

// ValidateVoiceProviderSecret validates a write-only voice provider API key.
// Error messages are fixed and never echo the submitted value.
func ValidateVoiceProviderSecret(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", errors.New(invalidVoiceSecretMsg)
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxVoiceProviderSecretBytes {
		return "", errors.New(invalidVoiceSecretMsg)
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b < 0x21 || b > 0x7e {
			return "", errors.New(invalidVoiceSecretMsg)
		}
	}
	return trimmed, nil
}

// AdminSettingsDeps bridges Hub operational settings, system-owned secret storage,
// durable audit logging, CSRF/content-type enforcement, and live session eviction
// into the voice subpackage.
type AdminSettingsDeps interface {
	ReadStoredSettings() (settings opsettings.VoiceSettings, revision int64, hasOps bool)
	UpdateStoredSettings(ctx context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error)
	HasVoiceSystemSecret(ctx context.Context, provider string) bool
	SetVoiceSystemSecret(ctx context.Context, provider, value string) error
	DeleteVoiceSystemSecret(ctx context.Context, provider string) error
	HasHubCredentialRef(ctx context.Context, refName string) bool
	AuditVoiceSettingsChange(ctx context.Context, mutation string, beforeSummary, afterSummary string) error
	ExperimentEnabled() bool
	OnConfigChanged(wsCode int, errCode, errMsg string)
	RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool
	ValidateWriteOriginAndContentType(r *http.Request) (status int, code, msg string)
}

// EffectiveVoiceSnapshot describes the resolved effective Hub Voice provider
// configuration and the precedence source of each field. Never includes raw
// secret values.
type EffectiveVoiceSnapshot struct {
	Stored opsettings.VoiceSettings

	EffectiveProvider            ProviderMode
	ProviderSource               string // "database" | "environment" | "default"
	EffectiveGeminiModel         string
	GeminiModelSource            string // "database" | "environment" | "default"
	EffectiveGeminiVoice         string
	GeminiVoiceSource            string // "database" | "default"
	EffectiveGeminiEndpoint      string
	GeminiEndpointSource         string // "environment" | "default"
	EffectiveCredentialRef       string
	GeminiCredentialSource       string // "system_secret" | "hub_secret" | "environment" | "unconfigured"
	CredentialStatus             string // "configured" | "missing"
	CredentialConfigured         bool
	SystemSecretConfigured       bool
	EffectiveOpenAIModel         string
	OpenAIModelSource            string // "database" | "environment" | "default"
	EffectiveOpenAIVoice         string
	OpenAIVoiceSource            string // "database" | "default"
	EffectiveOpenAIEndpoint      string
	OpenAIEndpointSource         string // "environment" | "default"
	OpenAICredentialSource       string // "system_secret" | "environment" | "unconfigured"
	OpenAICredentialStatus       string // "configured" | "missing"
	OpenAICredentialConfigured   bool
	OpenAISystemSecretConfigured bool
	CustomEndpointOpOnly         bool
	EnvOverrideActive            bool
	RestartRequiredForEnvVar     bool
}

// EffectiveModelFor returns the effective model for the given provider.
func (s EffectiveVoiceSnapshot) EffectiveModelFor(provider ProviderMode) string {
	if provider == ProviderModeOpenAI {
		return s.EffectiveOpenAIModel
	}
	return s.EffectiveGeminiModel
}

// EffectiveVoiceFor returns the Hub-level effective preset voice for the given provider.
func (s EffectiveVoiceSnapshot) EffectiveVoiceFor(provider ProviderMode) string {
	if provider == ProviderModeOpenAI {
		return s.EffectiveOpenAIVoice
	}
	return s.EffectiveGeminiVoice
}

// CredentialConfigRevision returns a deterministic, non-secret revision token
// identifying the active voice provider credential configuration for cache
// keying (provider, model, credential_config_revision).
func CredentialConfigRevision(snap EffectiveVoiceSnapshot, sectionRev int64) string {
	if snap.EffectiveProvider == ProviderModeOpenAI {
		return fmt.Sprintf("rev-%d:%s:cv-%d", sectionRev, snap.OpenAICredentialSource, snap.Stored.CredentialVersion)
	}
	return fmt.Sprintf("rev-%d:%s:cv-%d", sectionRev, snap.GeminiCredentialSource, snap.Stored.CredentialVersion)
}

// ResolveEffectiveVoiceSnapshot computes the effective Hub Voice provider
// configuration from DB-backed VoiceSettings, system-owned secret presence,
// legacy Hub secret references, and deploy-time environment variables.
// Precedence for Gemini credentials: dedicated system-owned Hub secret -> legacy
// Hub secret ref -> deploy-time GEMINI_API_KEY env var -> unconfigured.
// Precedence for OpenAI credentials (strictly isolated from Gemini): dedicated
// system-owned Hub secret (voice.provider.openai.api_key) -> deploy-time
// OPENAI_API_KEY env var -> unconfigured (fail closed).
func ResolveEffectiveVoiceSnapshot(
	ctx context.Context,
	stored opsettings.VoiceSettings,
	hasSystemSecret func(context.Context, string) bool,
	hasHubSecret func(context.Context, string) bool,
) EffectiveVoiceSnapshot {
	snap := EffectiveVoiceSnapshot{
		Stored:                   stored,
		CustomEndpointOpOnly:     true,
		RestartRequiredForEnvVar: true,
	}

	envProvider := strings.ToLower(strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_PROVIDER")))
	envModel := strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_GEMINI_MODEL"))
	envEndpoint := strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_GEMINI_ENDPOINT"))
	envHasKey := strings.TrimSpace(os.Getenv(gemini.DefaultCredentialEnvVar)) != ""
	envOpenAIModel := strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_OPENAI_MODEL"))
	envOpenAIEndpoint := strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_OPENAI_ENDPOINT"))
	envHasOpenAIKey := strings.TrimSpace(os.Getenv(openai.DefaultCredentialEnvVar)) != ""

	// Provider precedence: database -> environment -> default (unconfigured).
	switch {
	case stored.Provider != "":
		snap.EffectiveProvider = ProviderMode(stored.Provider)
		snap.ProviderSource = "database"
	case envProvider == string(ProviderModeGemini):
		snap.EffectiveProvider = ProviderModeGemini
		snap.ProviderSource = "environment"
		snap.EnvOverrideActive = true
	case envProvider == string(ProviderModeOpenAI):
		snap.EffectiveProvider = ProviderModeOpenAI
		snap.ProviderSource = "environment"
		snap.EnvOverrideActive = true
	case envProvider == string(ProviderModeSimulator):
		snap.EffectiveProvider = ProviderModeSimulator
		snap.ProviderSource = "environment"
		snap.EnvOverrideActive = true
	default:
		snap.EffectiveProvider = ProviderModeUnconfigured
		snap.ProviderSource = "default"
	}

	// Gemini model precedence: database -> environment -> canonical default.
	switch {
	case stored.GeminiModel != "":
		snap.EffectiveGeminiModel = stored.GeminiModel
		snap.GeminiModelSource = "database"
	case envModel != "":
		snap.EffectiveGeminiModel = envModel
		snap.GeminiModelSource = "environment"
		snap.EnvOverrideActive = true
	default:
		snap.EffectiveGeminiModel = gemini.DefaultModel
		snap.GeminiModelSource = "default"
	}

	// Gemini default preset voice precedence: database -> provider default ("").
	if stored.GeminiVoice != "" {
		snap.EffectiveGeminiVoice = stored.GeminiVoice
		snap.GeminiVoiceSource = "database"
	} else {
		snap.EffectiveGeminiVoice = ""
		snap.GeminiVoiceSource = "default"
	}

	// Gemini endpoint precedence: deploy-time operator env -> canonical default.
	// Custom endpoint URLs are never API-writable.
	if envEndpoint != "" {
		snap.EffectiveGeminiEndpoint = envEndpoint
		snap.GeminiEndpointSource = "environment"
		snap.EnvOverrideActive = true
	} else {
		snap.EffectiveGeminiEndpoint = gemini.DefaultEndpointURL
		snap.GeminiEndpointSource = "default"
	}

	// Gemini credential precedence: dedicated system-owned Hub secret -> legacy Hub
	// secret ref -> fixed deploy-time GEMINI_API_KEY env var -> unconfigured.
	systemConfigured := hasSystemSecret != nil && hasSystemSecret(ctx, opsettings.VoiceProviderGemini)
	switch {
	case systemConfigured:
		snap.SystemSecretConfigured = true
		snap.EffectiveCredentialRef = ""
		snap.GeminiCredentialSource = "system_secret"
		snap.CredentialConfigured = true
		snap.CredentialStatus = "configured"
	case stored.GeminiCredentialRef != "":
		snap.EffectiveCredentialRef = stored.GeminiCredentialRef
		snap.GeminiCredentialSource = "hub_secret"
		if hasHubSecret != nil && hasHubSecret(ctx, stored.GeminiCredentialRef) {
			snap.CredentialConfigured = true
			snap.CredentialStatus = "configured"
		} else {
			snap.CredentialConfigured = false
			snap.CredentialStatus = "missing"
		}
	case envHasKey:
		snap.EffectiveCredentialRef = gemini.DefaultCredentialEnvVar
		snap.GeminiCredentialSource = "environment"
		snap.CredentialConfigured = true
		snap.CredentialStatus = "configured"
		snap.EnvOverrideActive = true
	default:
		snap.EffectiveCredentialRef = ""
		snap.GeminiCredentialSource = "unconfigured"
		snap.CredentialConfigured = false
		snap.CredentialStatus = "missing"
	}

	// OpenAI model precedence: database -> environment -> canonical default.
	switch {
	case stored.OpenAIModel != "":
		snap.EffectiveOpenAIModel = stored.OpenAIModel
		snap.OpenAIModelSource = "database"
	case envOpenAIModel != "":
		snap.EffectiveOpenAIModel = envOpenAIModel
		snap.OpenAIModelSource = "environment"
		snap.EnvOverrideActive = true
	default:
		snap.EffectiveOpenAIModel = openai.DefaultModel
		snap.OpenAIModelSource = "default"
	}

	// OpenAI default preset voice precedence: database -> provider default ("").
	if stored.OpenAIVoice != "" {
		snap.EffectiveOpenAIVoice = stored.OpenAIVoice
		snap.OpenAIVoiceSource = "database"
	} else {
		snap.EffectiveOpenAIVoice = ""
		snap.OpenAIVoiceSource = "default"
	}

	// OpenAI endpoint precedence: deploy-time operator env -> canonical default.
	// Custom endpoint URLs are never API-writable.
	if envOpenAIEndpoint != "" {
		snap.EffectiveOpenAIEndpoint = envOpenAIEndpoint
		snap.OpenAIEndpointSource = "environment"
		snap.EnvOverrideActive = true
	} else {
		snap.EffectiveOpenAIEndpoint = openai.DefaultEndpointURL
		snap.OpenAIEndpointSource = "default"
	}

	// OpenAI credential precedence (strictly isolated from Gemini):
	// dedicated system-owned Hub secret -> deploy-time OPENAI_API_KEY env -> unconfigured.
	openaiSystemConfigured := hasSystemSecret != nil && hasSystemSecret(ctx, opsettings.VoiceProviderOpenAI)
	switch {
	case openaiSystemConfigured:
		snap.OpenAISystemSecretConfigured = true
		snap.OpenAICredentialSource = "system_secret"
		snap.OpenAICredentialConfigured = true
		snap.OpenAICredentialStatus = "configured"
	case envHasOpenAIKey:
		snap.OpenAICredentialSource = "environment"
		snap.OpenAICredentialConfigured = true
		snap.OpenAICredentialStatus = "configured"
		snap.EnvOverrideActive = true
	default:
		snap.OpenAICredentialSource = "unconfigured"
		snap.OpenAICredentialConfigured = false
		snap.OpenAICredentialStatus = "missing"
	}

	return snap
}

// AdminVoiceResponse is the JSON payload returned by GET/PUT/DELETE /api/v1/admin/voice.
// It exposes only non-secret configuration metadata and credential status/source.
type AdminVoiceResponse struct {
	Provider                     string   `json:"provider"`
	EffectiveProvider            string   `json:"effective_provider"`
	ProviderSource               string   `json:"provider_source"`
	GeminiModel                  string   `json:"gemini_model"`
	EffectiveGeminiModel         string   `json:"effective_gemini_model"`
	GeminiModelSource            string   `json:"gemini_model_source"`
	DefaultGeminiModel           string   `json:"default_gemini_model"`
	GeminiVoice                  string   `json:"gemini_voice"`
	EffectiveGeminiVoice         string   `json:"effective_gemini_voice"`
	GeminiVoiceSource            string   `json:"gemini_voice_source"`
	EffectiveGeminiEndpoint      string   `json:"effective_gemini_endpoint"`
	GeminiEndpointSource         string   `json:"gemini_endpoint_source"`
	DefaultGeminiEndpoint        string   `json:"default_gemini_endpoint"`
	OpenAIModel                  string   `json:"openai_model"`
	EffectiveOpenAIModel         string   `json:"effective_openai_model"`
	OpenAIModelSource            string   `json:"openai_model_source"`
	DefaultOpenAIModel           string   `json:"default_openai_model"`
	OpenAIVoice                  string   `json:"openai_voice"`
	EffectiveOpenAIVoice         string   `json:"effective_openai_voice"`
	OpenAIVoiceSource            string   `json:"openai_voice_source"`
	EffectiveOpenAIEndpoint      string   `json:"effective_openai_endpoint"`
	OpenAIEndpointSource         string   `json:"openai_endpoint_source"`
	DefaultOpenAIEndpoint        string   `json:"default_openai_endpoint"`
	CustomEndpointOperatorOnly   bool     `json:"custom_endpoint_operator_only"`
	CredentialStatus             string   `json:"credential_status"`
	CredentialConfigured         bool     `json:"credential_configured"`
	SystemSecretConfigured       bool     `json:"system_secret_configured"`
	GeminiCredentialSource       string   `json:"gemini_credential_source"`
	GeminiCredentialRef          string   `json:"gemini_credential_ref"`
	EffectiveCredentialRef       string   `json:"effective_gemini_credential_ref"`
	OpenAICredentialStatus       string   `json:"openai_credential_status"`
	OpenAICredentialConfigured   bool     `json:"openai_credential_configured"`
	OpenAISystemSecretConfigured bool     `json:"openai_system_secret_configured"`
	OpenAICredentialSource       string   `json:"openai_credential_source"`
	CredentialConfigRevision     string   `json:"credential_config_revision"`
	ExperimentEnabled            bool     `json:"experiment_enabled"`
	Revision                     int64    `json:"revision"`
	RestartRequired              bool     `json:"restart_required"`
	StartupOnlyNotes             []string `json:"startup_only_notes"`
}

// AdminVoicePutRequest is the request body for PUT /api/v1/admin/voice.
// Unknown fields (such as legacy gemini_credential_ref or custom endpoint_url) are rejected.
type AdminVoicePutRequest struct {
	Provider            *string `json:"provider,omitempty"`
	GeminiModel         *string `json:"gemini_model,omitempty"`
	GeminiVoice         *string `json:"gemini_voice,omitempty"`
	GeminiAPIKey        *string `json:"gemini_api_key,omitempty"`
	ClearGeminiAPIKey   bool    `json:"clear_gemini_api_key,omitempty"`
	OpenAIModel         *string `json:"openai_model,omitempty"`
	OpenAIVoice         *string `json:"openai_voice,omitempty"`
	OpenAIAPIKey        *string `json:"openai_api_key,omitempty"`
	ClearOpenAIAPIKey   bool    `json:"clear_openai_api_key,omitempty"`
	ConfirmSecretChange bool    `json:"confirm_secret_change,omitempty"`
	ExpectedRevision    *int64  `json:"expected_revision"`
}

// AdminVoiceDeleteRequest is the request body for DELETE /api/v1/admin/voice.
type AdminVoiceDeleteRequest struct {
	ExpectedRevision *int64 `json:"expected_revision"`
}

// VoiceSettingsAuditSummary formats strictly non-secret before/after values for
// durable mutation audit records (never secret values, prefixes, suffixes, or hashes).
func VoiceSettingsAuditSummary(snap EffectiveVoiceSnapshot, action string) string {
	return fmt.Sprintf(
		"provider=%q,gemini_model=%q,gemini_voice=%q,openai_model=%q,openai_voice=%q,action=%q,credential_status=%q,credential_source=%q,system_secret_configured=%t,openai_credential_status=%q,openai_credential_source=%q,openai_system_secret_configured=%t,credential_version=%d",
		snap.Stored.Provider,
		snap.Stored.GeminiModel,
		snap.Stored.GeminiVoice,
		snap.Stored.OpenAIModel,
		snap.Stored.OpenAIVoice,
		action,
		snap.CredentialStatus,
		snap.GeminiCredentialSource,
		snap.SystemSecretConfigured,
		snap.OpenAICredentialStatus,
		snap.OpenAICredentialSource,
		snap.OpenAISystemSecretConfigured,
		snap.Stored.CredentialVersion,
	)
}

// AdminSettingsHandler serves GET/PUT/DELETE /api/v1/admin/voice.
type AdminSettingsHandler struct {
	deps AdminSettingsDeps
}

// NewAdminSettingsHandler constructs the Hub Admin Voice settings HTTP handler.
func NewAdminSettingsHandler(deps AdminSettingsDeps) *AdminSettingsHandler {
	return &AdminSettingsHandler{deps: deps}
}

// ServeHTTP dispatches GET, PUT, and DELETE for /api/v1/admin/voice.
func (h *AdminSettingsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handleGet(w, r)
	case http.MethodPut:
		h.handlePut(w, r)
	case http.MethodDelete:
		h.handleDelete(w, r)
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (h *AdminSettingsHandler) buildResponse(ctx context.Context, stored opsettings.VoiceSettings, rev int64) AdminVoiceResponse {
	snap := ResolveEffectiveVoiceSnapshot(ctx, stored, h.deps.HasVoiceSystemSecret, h.deps.HasHubCredentialRef)
	return AdminVoiceResponse{
		Provider:                     stored.Provider,
		EffectiveProvider:            string(snap.EffectiveProvider),
		ProviderSource:               snap.ProviderSource,
		GeminiModel:                  stored.GeminiModel,
		EffectiveGeminiModel:         snap.EffectiveGeminiModel,
		GeminiModelSource:            snap.GeminiModelSource,
		DefaultGeminiModel:           gemini.DefaultModel,
		GeminiVoice:                  stored.GeminiVoice,
		EffectiveGeminiVoice:         snap.EffectiveGeminiVoice,
		GeminiVoiceSource:            snap.GeminiVoiceSource,
		EffectiveGeminiEndpoint:      snap.EffectiveGeminiEndpoint,
		GeminiEndpointSource:         snap.GeminiEndpointSource,
		DefaultGeminiEndpoint:        gemini.DefaultEndpointURL,
		OpenAIModel:                  stored.OpenAIModel,
		EffectiveOpenAIModel:         snap.EffectiveOpenAIModel,
		OpenAIModelSource:            snap.OpenAIModelSource,
		DefaultOpenAIModel:           openai.DefaultModel,
		OpenAIVoice:                  stored.OpenAIVoice,
		EffectiveOpenAIVoice:         snap.EffectiveOpenAIVoice,
		OpenAIVoiceSource:            snap.OpenAIVoiceSource,
		EffectiveOpenAIEndpoint:      snap.EffectiveOpenAIEndpoint,
		OpenAIEndpointSource:         snap.OpenAIEndpointSource,
		DefaultOpenAIEndpoint:        openai.DefaultEndpointURL,
		CustomEndpointOperatorOnly:   true,
		CredentialStatus:             snap.CredentialStatus,
		CredentialConfigured:         snap.CredentialConfigured,
		SystemSecretConfigured:       snap.SystemSecretConfigured,
		GeminiCredentialSource:       snap.GeminiCredentialSource,
		GeminiCredentialRef:          stored.GeminiCredentialRef,
		EffectiveCredentialRef:       snap.EffectiveCredentialRef,
		OpenAICredentialStatus:       snap.OpenAICredentialStatus,
		OpenAICredentialConfigured:   snap.OpenAICredentialConfigured,
		OpenAISystemSecretConfigured: snap.OpenAISystemSecretConfigured,
		OpenAICredentialSource:       snap.OpenAICredentialSource,
		CredentialConfigRevision:     CredentialConfigRevision(snap, rev),
		ExperimentEnabled:            h.deps.ExperimentEnabled(),
		Revision:                     rev,
		RestartRequired:              false,
		StartupOnlyNotes: []string{
			"Hub-managed Voice settings and API keys saved here take effect live for new sessions and close active sessions immediately.",
			"Deploy-time environment variables (SCION_HUB_VOICE_PROVIDER, SCION_HUB_VOICE_GEMINI_ENDPOINT, SCION_HUB_VOICE_GEMINI_MODEL, GEMINI_API_KEY, SCION_HUB_VOICE_OPENAI_ENDPOINT, SCION_HUB_VOICE_OPENAI_MODEL, OPENAI_API_KEY) are startup-only and require a Hub restart to change.",
		},
	}
}

func (h *AdminSettingsHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	stored, rev, _ := h.deps.ReadStoredSettings()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(h.buildResponse(r.Context(), stored, rev))
}

func (h *AdminSettingsHandler) handlePut(w http.ResponseWriter, r *http.Request) {
	if status, code, msg := h.deps.ValidateWriteOriginAndContentType(r); status != 0 {
		writeJSONError(w, status, code, msg)
		return
	}
	if h.deps.RejectTestAdminWrite(w, r) {
		return
	}
	cur, curRev, hasOps := h.deps.ReadStoredSettings()
	if !hasOps {
		writeJSONError(w, http.StatusNotImplemented, "not_implemented",
			"Updating voice settings requires DB-backed operational settings")
		return
	}

	rawBody, err := readBoundedBody(r, maxAdminVoiceBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}
	var body AdminVoicePutRequest
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}
	if body.ExpectedRevision == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
		return
	}
	if *body.ExpectedRevision != curRev {
		writeJSONError(w, http.StatusConflict, "revision_conflict",
			"Voice settings were modified concurrently. Please refresh and retry.")
		return
	}

	// Track explicit JSON field presence so null clears a field while omission keeps it.
	var presence map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &presence); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}

	// Carry forward cur.GeminiCredentialRef untouched (read-only legacy fallback).
	next := cur
	if body.Provider != nil {
		next.Provider = *body.Provider
	} else if _, ok := presence["provider"]; ok {
		next.Provider = ""
	}
	if body.GeminiModel != nil {
		next.GeminiModel = *body.GeminiModel
	} else if _, ok := presence["gemini_model"]; ok {
		next.GeminiModel = ""
	}
	if body.GeminiVoice != nil {
		next.GeminiVoice = *body.GeminiVoice
	} else if _, ok := presence["gemini_voice"]; ok {
		next.GeminiVoice = ""
	}
	if body.OpenAIModel != nil {
		next.OpenAIModel = *body.OpenAIModel
	} else if _, ok := presence["openai_model"]; ok {
		next.OpenAIModel = ""
	}
	if body.OpenAIVoice != nil {
		next.OpenAIVoice = *body.OpenAIVoice
	} else if _, ok := presence["openai_voice"]; ok {
		next.OpenAIVoice = ""
	}

	validated, err := next.Validate()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
		return
	}

	rawGeminiKey := ""
	if body.GeminiAPIKey != nil {
		rawGeminiKey = *body.GeminiAPIKey
	}
	if strings.ContainsAny(rawGeminiKey, "\r\n\x00") {
		writeJSONError(w, http.StatusBadRequest, "validation_failed", invalidVoiceSecretMsg)
		return
	}
	hasGeminiKeyInput := strings.TrimSpace(rawGeminiKey) != ""
	if hasGeminiKeyInput && body.ClearGeminiAPIKey {
		writeJSONError(w, http.StatusBadRequest, "validation_failed",
			"Cannot set and clear gemini_api_key in the same request")
		return
	}

	rawOpenAIKey := ""
	if body.OpenAIAPIKey != nil {
		rawOpenAIKey = *body.OpenAIAPIKey
	}
	if strings.ContainsAny(rawOpenAIKey, "\r\n\x00") {
		writeJSONError(w, http.StatusBadRequest, "validation_failed", invalidVoiceSecretMsg)
		return
	}
	hasOpenAIKeyInput := strings.TrimSpace(rawOpenAIKey) != ""
	if hasOpenAIKeyInput && body.ClearOpenAIAPIKey {
		writeJSONError(w, http.StatusBadRequest, "validation_failed",
			"Cannot set and clear openai_api_key in the same request")
		return
	}

	mutatesGeminiKey := hasGeminiKeyInput || body.ClearGeminiAPIKey
	mutatesOpenAIKey := hasOpenAIKeyInput || body.ClearOpenAIAPIKey
	if mutatesGeminiKey && mutatesOpenAIKey {
		writeJSONError(w, http.StatusBadRequest, "validation_failed",
			"Cannot modify both gemini_api_key and openai_api_key in the same request")
		return
	}

	var trimmedKey string
	if hasGeminiKeyInput {
		trimmedKey, err = ValidateVoiceProviderSecret(rawGeminiKey)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
	} else if hasOpenAIKeyInput {
		trimmedKey, err = ValidateVoiceProviderSecret(rawOpenAIKey)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
	}

	ctx := r.Context()
	hadGeminiSecret := h.deps.HasVoiceSystemSecret(ctx, opsettings.VoiceProviderGemini)
	hadOpenAISecret := h.deps.HasVoiceSystemSecret(ctx, opsettings.VoiceProviderOpenAI)

	secretProvider := ""
	secretAction := "none"
	switch {
	case hasGeminiKeyInput:
		secretProvider = opsettings.VoiceProviderGemini
		if hadGeminiSecret {
			secretAction = "replace"
		} else {
			secretAction = "set"
		}
	case body.ClearGeminiAPIKey:
		if hadGeminiSecret {
			secretProvider = opsettings.VoiceProviderGemini
			secretAction = "clear"
		}
	case hasOpenAIKeyInput:
		secretProvider = opsettings.VoiceProviderOpenAI
		if hadOpenAISecret {
			secretAction = "replace"
		} else {
			secretAction = "set"
		}
	case body.ClearOpenAIAPIKey:
		if hadOpenAISecret {
			secretProvider = opsettings.VoiceProviderOpenAI
			secretAction = "clear"
		}
	}

	if (secretAction == "replace" || secretAction == "clear") && !body.ConfirmSecretChange {
		writeJSONError(w, http.StatusBadRequest, "confirmation_required",
			"Explicit confirmation (confirm_secret_change=true) is required to replace or clear an existing provider API key")
		return
	}

	if secretAction != "none" {
		validated.CredentialVersion = cur.CredentialVersion + 1
	}

	changed := validated != cur || secretAction != "none"
	if !changed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(h.buildResponse(ctx, cur, curRev))
		return
	}

	willHaveGeminiSecret := hadGeminiSecret
	willHaveOpenAISecret := hadOpenAISecret
	switch secretProvider {
	case opsettings.VoiceProviderGemini:
		willHaveGeminiSecret = secretAction == "set" || secretAction == "replace"
	case opsettings.VoiceProviderOpenAI:
		willHaveOpenAISecret = secretAction == "set" || secretAction == "replace"
	}

	beforeHasSys := func(_ context.Context, p string) bool {
		switch p {
		case opsettings.VoiceProviderGemini:
			return hadGeminiSecret
		case opsettings.VoiceProviderOpenAI:
			return hadOpenAISecret
		default:
			return false
		}
	}
	afterHasSys := func(_ context.Context, p string) bool {
		switch p {
		case opsettings.VoiceProviderGemini:
			return willHaveGeminiSecret
		case opsettings.VoiceProviderOpenAI:
			return willHaveOpenAISecret
		default:
			return false
		}
	}

	beforeSnap := ResolveEffectiveVoiceSnapshot(ctx, cur, beforeHasSys, h.deps.HasHubCredentialRef)
	afterSnap := ResolveEffectiveVoiceSnapshot(ctx, validated, afterHasSys, h.deps.HasHubCredentialRef)
	beforeSummary := VoiceSettingsAuditSummary(beforeSnap, secretAction)
	afterSummary := VoiceSettingsAuditSummary(afterSnap, secretAction)

	// 1. Fail-closed durable audit BEFORE any state mutation.
	if err := h.deps.AuditVoiceSettingsChange(ctx, AdminVoiceAuditMutation, beforeSummary, afterSummary); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error",
			"Failed to record voice settings change; settings not updated")
		return
	}

	// 2. Atomic DB CAS claim before touching secret backend.
	newRev, err := h.deps.UpdateStoredSettings(ctx, validated, curRev)
	if err != nil {
		_ = h.deps.AuditVoiceSettingsChange(ctx, AdminVoiceAuditNotAppliedMutation, beforeSummary, afterSummary)
		if errors.Is(err, store.ErrRevisionConflict) {
			writeJSONError(w, http.StatusConflict, "revision_conflict",
				"Voice settings were modified concurrently. Please refresh and retry.")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "Failed to update voice settings")
		return
	}

	// 3. Atomic in-place secret backend upsert/delete (rollback DB on failure).
	if secretAction != "none" {
		var secErr error
		switch secretAction {
		case "set", "replace":
			secErr = h.deps.SetVoiceSystemSecret(ctx, secretProvider, trimmedKey)
		case "clear":
			secErr = h.deps.DeleteVoiceSystemSecret(ctx, secretProvider)
		}
		if secErr != nil {
			_, _ = h.deps.UpdateStoredSettings(ctx, cur, newRev)
			_ = h.deps.AuditVoiceSettingsChange(ctx, AdminVoiceAuditNotAppliedMutation, beforeSummary, afterSummary)
			writeJSONError(w, http.StatusInternalServerError, "internal_error",
				"Failed to update provider API key; previous configuration remains active")
			return
		}
	}

	// 4. Live eviction and cache invalidation.
	// Changing provider, model, or credentials evicts active sessions and
	// invalidates the voice catalog immediately. A voice-only change takes
	// effect at the next voice session without disrupting active turns.
	egressOrCredentialChanged := validated.Provider != cur.Provider ||
		validated.GeminiModel != cur.GeminiModel ||
		validated.GeminiCredentialRef != cur.GeminiCredentialRef ||
		validated.OpenAIModel != cur.OpenAIModel ||
		secretAction != "none"
	if egressOrCredentialChanged {
		h.deps.OnConfigChanged(websocket.CloseGoingAway, string(voiceproto.ErrCodeProviderError),
			"voice session closed because hub voice configuration changed")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(h.buildResponse(ctx, validated, newRev))
}

func (h *AdminSettingsHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if status, code, msg := h.deps.ValidateWriteOriginAndContentType(r); status != 0 {
		writeJSONError(w, status, code, msg)
		return
	}
	if h.deps.RejectTestAdminWrite(w, r) {
		return
	}
	cur, curRev, hasOps := h.deps.ReadStoredSettings()
	if !hasOps {
		writeJSONError(w, http.StatusNotImplemented, "not_implemented",
			"Resetting voice settings requires DB-backed operational settings")
		return
	}

	rawBody, err := readBoundedBody(r, maxAdminVoiceBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}
	var body AdminVoiceDeleteRequest
	if len(bytes.TrimSpace(rawBody)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
			return
		}
	}
	if body.ExpectedRevision == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_revision is required")
		return
	}
	if *body.ExpectedRevision != curRev {
		writeJSONError(w, http.StatusConflict, "revision_conflict",
			"Voice settings were modified concurrently. Please refresh and retry.")
		return
	}

	// Reset provider, model, and legacy credential_ref while preserving
	// CredentialVersion and leaving the system-owned secret intact.
	next := opsettings.DefaultVoiceSettings()
	next.CredentialVersion = cur.CredentialVersion

	ctx := r.Context()
	changed := next != cur
	var beforeSummary, afterSummary string
	if changed {
		hasGeminiSys := h.deps.HasVoiceSystemSecret(ctx, opsettings.VoiceProviderGemini)
		hasOpenAISys := h.deps.HasVoiceSystemSecret(ctx, opsettings.VoiceProviderOpenAI)
		hasSysFn := func(_ context.Context, p string) bool {
			switch p {
			case opsettings.VoiceProviderGemini:
				return hasGeminiSys
			case opsettings.VoiceProviderOpenAI:
				return hasOpenAISys
			default:
				return false
			}
		}
		beforeSnap := ResolveEffectiveVoiceSnapshot(ctx, cur, hasSysFn, h.deps.HasHubCredentialRef)
		afterSnap := ResolveEffectiveVoiceSnapshot(ctx, next, hasSysFn, h.deps.HasHubCredentialRef)
		beforeSummary = VoiceSettingsAuditSummary(beforeSnap, "reset")
		afterSummary = VoiceSettingsAuditSummary(afterSnap, "reset")

		if err := h.deps.AuditVoiceSettingsChange(ctx, AdminVoiceAuditMutation, beforeSummary, afterSummary); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error",
				"Failed to record voice settings reset; settings not updated")
			return
		}
	}

	newRev := curRev
	if changed {
		newRev, err = h.deps.UpdateStoredSettings(ctx, next, curRev)
		if err != nil {
			_ = h.deps.AuditVoiceSettingsChange(ctx, AdminVoiceAuditNotAppliedMutation, beforeSummary, afterSummary)
			if errors.Is(err, store.ErrRevisionConflict) {
				writeJSONError(w, http.StatusConflict, "revision_conflict",
					"Voice settings were modified concurrently. Please refresh and retry.")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "Failed to reset voice settings")
			return
		}

		h.deps.OnConfigChanged(websocket.CloseGoingAway, string(voiceproto.ErrCodeProviderError),
			"voice session closed because hub voice configuration was reset")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(h.buildResponse(ctx, next, newRev))
}

func readBoundedBody(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("request body too large")
	}
	return data, nil
}
