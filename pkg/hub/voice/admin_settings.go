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
	"github.com/gorilla/websocket"
)

const (
	// AdminVoiceAuditMutation is the mutation_type recorded on voice settings saves/resets.
	AdminVoiceAuditMutation = "hub_setting_update"
	// AdminVoiceAuditNotAppliedMutation is recorded if the DB write fails after auditing.
	AdminVoiceAuditNotAppliedMutation = "hub_setting_update_not_applied"
	// AdminVoiceAuditSurface identifies the admin voice settings write path.
	AdminVoiceAuditSurface = "admin-voice-settings"

	maxAdminVoiceBodyBytes = 16 * 1024
)

// AdminSettingsDeps bridges Hub operational settings, Hub-scope secret validation,
// durable audit logging, and live session eviction into the voice subpackage.
type AdminSettingsDeps interface {
	ReadStoredSettings() (settings opsettings.VoiceSettings, revision int64, hasOps bool)
	UpdateStoredSettings(ctx context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error)
	ValidateHubCredentialRef(ctx context.Context, refName string) error
	HasHubCredentialRef(ctx context.Context, refName string) bool
	AuditVoiceSettingsChange(ctx context.Context, mutation string, before, after opsettings.VoiceSettings) error
	ExperimentEnabled() bool
	OnConfigChanged(wsCode int, errCode, errMsg string)
	RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool
}

// EffectiveVoiceSnapshot describes the resolved effective Hub Voice provider
// configuration and the precedence source of each field. Never includes raw
// secret values.
type EffectiveVoiceSnapshot struct {
	Stored opsettings.VoiceSettings

	EffectiveProvider        ProviderMode
	ProviderSource           string // "database" | "environment" | "default"
	EffectiveGeminiModel     string
	GeminiModelSource        string // "database" | "environment" | "default"
	EffectiveGeminiEndpoint  string
	GeminiEndpointSource     string // "environment" | "default"
	EffectiveCredentialRef   string
	GeminiCredentialSource   string // "hub_secret" | "environment" | "unconfigured"
	CredentialConfigured     bool
	CustomEndpointOpOnly     bool
	EnvOverrideActive        bool
	RestartRequiredForEnvVar bool
}

// ResolveEffectiveVoiceSnapshot computes the effective Hub Voice provider
// configuration from DB-backed VoiceSettings and deploy-time environment
// variables. DB settings take precedence over SCION_HUB_VOICE_* env vars when
// set; unset fields fall back to deploy-time env vars and then canonical
// defaults (provider and credentials fail closed when unset).
func ResolveEffectiveVoiceSnapshot(
	ctx context.Context,
	stored opsettings.VoiceSettings,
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

	// Provider precedence: database -> environment -> default (unconfigured).
	switch {
	case stored.Provider != "":
		snap.EffectiveProvider = ProviderMode(stored.Provider)
		snap.ProviderSource = "database"
	case envProvider == string(ProviderModeGemini):
		snap.EffectiveProvider = ProviderModeGemini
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

	// Model precedence: database -> environment -> canonical default.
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

	// Endpoint precedence: deploy-time operator env -> canonical default.
	// Custom endpoint URLs are never API-writable.
	if envEndpoint != "" {
		snap.EffectiveGeminiEndpoint = envEndpoint
		snap.GeminiEndpointSource = "environment"
		snap.EnvOverrideActive = true
	} else {
		snap.EffectiveGeminiEndpoint = gemini.DefaultEndpointURL
		snap.GeminiEndpointSource = "default"
	}

	// Credential reference precedence: Hub-scoped secret ref -> fixed deploy-time
	// GEMINI_API_KEY env var -> unconfigured (fail closed).
	switch {
	case stored.GeminiCredentialRef != "":
		snap.EffectiveCredentialRef = stored.GeminiCredentialRef
		snap.GeminiCredentialSource = "hub_secret"
		if hasHubSecret != nil {
			snap.CredentialConfigured = hasHubSecret(ctx, stored.GeminiCredentialRef)
		}
	case envHasKey:
		snap.EffectiveCredentialRef = gemini.DefaultCredentialEnvVar
		snap.GeminiCredentialSource = "environment"
		snap.CredentialConfigured = true
		snap.EnvOverrideActive = true
	default:
		snap.EffectiveCredentialRef = ""
		snap.GeminiCredentialSource = "unconfigured"
		snap.CredentialConfigured = false
	}

	return snap
}

// AdminVoiceResponse is the JSON payload returned by GET/PUT/DELETE /api/v1/admin/voice.
// It exposes only non-secret configuration metadata and credential reference names.
type AdminVoiceResponse struct {
	Provider                   string   `json:"provider"`
	EffectiveProvider          string   `json:"effective_provider"`
	ProviderSource             string   `json:"provider_source"`
	GeminiModel                string   `json:"gemini_model"`
	EffectiveGeminiModel       string   `json:"effective_gemini_model"`
	GeminiModelSource          string   `json:"gemini_model_source"`
	DefaultGeminiModel         string   `json:"default_gemini_model"`
	EffectiveGeminiEndpoint    string   `json:"effective_gemini_endpoint"`
	GeminiEndpointSource       string   `json:"gemini_endpoint_source"`
	DefaultGeminiEndpoint      string   `json:"default_gemini_endpoint"`
	CustomEndpointOperatorOnly bool     `json:"custom_endpoint_operator_only"`
	GeminiCredentialRef        string   `json:"gemini_credential_ref"`
	EffectiveCredentialRef     string   `json:"effective_gemini_credential_ref"`
	GeminiCredentialSource     string   `json:"gemini_credential_source"`
	CredentialConfigured       bool     `json:"credential_configured"`
	ExperimentEnabled          bool     `json:"experiment_enabled"`
	Revision                   int64    `json:"revision"`
	RestartRequired            bool     `json:"restart_required"`
	StartupOnlyNotes           []string `json:"startup_only_notes"`
}

// AdminVoicePutRequest is the request body for PUT /api/v1/admin/voice.
// Unknown fields (such as raw api_key or custom endpoint_url) are rejected.
type AdminVoicePutRequest struct {
	Provider            *string `json:"provider,omitempty"`
	GeminiModel         *string `json:"gemini_model,omitempty"`
	GeminiCredentialRef *string `json:"gemini_credential_ref,omitempty"`
	ExpectedRevision    *int64  `json:"expected_revision"`
}

// AdminVoiceDeleteRequest is the request body for DELETE /api/v1/admin/voice.
type AdminVoiceDeleteRequest struct {
	ExpectedRevision *int64 `json:"expected_revision"`
}

// VoiceSettingsAuditSummary formats non-secret before/after values for durable
// mutation audit records (credential reference name only, never secret values).
func VoiceSettingsAuditSummary(s opsettings.VoiceSettings) string {
	return fmt.Sprintf("provider=%q,gemini_model=%q,gemini_credential_ref=%q",
		s.Provider, s.GeminiModel, s.GeminiCredentialRef)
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
	snap := ResolveEffectiveVoiceSnapshot(ctx, stored, h.deps.HasHubCredentialRef)
	return AdminVoiceResponse{
		Provider:                   stored.Provider,
		EffectiveProvider:          string(snap.EffectiveProvider),
		ProviderSource:             snap.ProviderSource,
		GeminiModel:                stored.GeminiModel,
		EffectiveGeminiModel:       snap.EffectiveGeminiModel,
		GeminiModelSource:          snap.GeminiModelSource,
		DefaultGeminiModel:         gemini.DefaultModel,
		EffectiveGeminiEndpoint:    snap.EffectiveGeminiEndpoint,
		GeminiEndpointSource:       snap.GeminiEndpointSource,
		DefaultGeminiEndpoint:      gemini.DefaultEndpointURL,
		CustomEndpointOperatorOnly: true,
		GeminiCredentialRef:        stored.GeminiCredentialRef,
		EffectiveCredentialRef:     snap.EffectiveCredentialRef,
		GeminiCredentialSource:     snap.GeminiCredentialSource,
		CredentialConfigured:       snap.CredentialConfigured,
		ExperimentEnabled:          h.deps.ExperimentEnabled(),
		Revision:                   rev,
		RestartRequired:            false,
		StartupOnlyNotes: []string{
			"Hub-managed Voice settings saved here take effect live for new sessions and close active sessions immediately.",
			"Deploy-time environment variables (SCION_HUB_VOICE_PROVIDER, SCION_HUB_VOICE_GEMINI_ENDPOINT, SCION_HUB_VOICE_GEMINI_MODEL, GEMINI_API_KEY) are startup-only and require a Hub restart to change.",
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
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body: "+err.Error())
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
	if body.GeminiCredentialRef != nil {
		next.GeminiCredentialRef = *body.GeminiCredentialRef
	} else if _, ok := presence["gemini_credential_ref"]; ok {
		next.GeminiCredentialRef = ""
	}

	validated, err := next.Validate()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
		return
	}
	if validated.GeminiCredentialRef != "" {
		if err := h.deps.ValidateHubCredentialRef(r.Context(), validated.GeminiCredentialRef); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
	}

	changed := validated != cur
	if changed {
		if err := h.deps.AuditVoiceSettingsChange(r.Context(), AdminVoiceAuditMutation, cur, validated); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error",
				"Failed to record voice settings change; settings not updated")
			return
		}
	}

	newRev, err := h.deps.UpdateStoredSettings(r.Context(), validated, curRev)
	if err != nil {
		if changed {
			_ = h.deps.AuditVoiceSettingsChange(r.Context(), AdminVoiceAuditNotAppliedMutation, cur, validated)
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeJSONError(w, http.StatusConflict, "revision_conflict",
				"Voice settings were modified concurrently. Please refresh and retry.")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "Failed to update voice settings")
		return
	}

	if changed {
		h.deps.OnConfigChanged(websocket.CloseGoingAway, string(voiceproto.ErrCodeProviderError),
			"voice session closed because hub voice configuration changed")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(h.buildResponse(r.Context(), validated, newRev))
}

func (h *AdminSettingsHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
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
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body: "+err.Error())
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

	next := opsettings.DefaultVoiceSettings()
	changed := next != cur
	if changed {
		if err := h.deps.AuditVoiceSettingsChange(r.Context(), AdminVoiceAuditMutation, cur, next); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error",
				"Failed to record voice settings reset; settings not updated")
			return
		}
	}

	newRev, err := h.deps.UpdateStoredSettings(r.Context(), next, curRev)
	if err != nil {
		if changed {
			_ = h.deps.AuditVoiceSettingsChange(r.Context(), AdminVoiceAuditNotAppliedMutation, cur, next)
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeJSONError(w, http.StatusConflict, "revision_conflict",
				"Voice settings were modified concurrently. Please refresh and retry.")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "Failed to reset voice settings")
		return
	}

	if changed {
		h.deps.OnConfigChanged(websocket.CloseGoingAway, string(voiceproto.ErrCodeProviderError),
			"voice session closed because hub voice configuration was reset")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(h.buildResponse(r.Context(), next, newRev))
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
