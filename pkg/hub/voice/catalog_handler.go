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
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

const (
	// AdminVoiceCatalogRefreshAuditMutation is the mutation_type recorded on
	// explicit admin preset voice catalog refreshes.
	AdminVoiceCatalogRefreshAuditMutation = "hub_voice_catalog_refresh"

	// UserVoiceAppliesAtNextSession documents that voice selection changes take
	// effect at the next voice session.
	UserVoiceAppliesAtNextSession = "next_session"

	// CatalogStatusUnavailable is the sole non-ready/non-stale status exposed to
	// non-admin callers (hiding missing_credentials vs fetch_failed distinctions).
	CatalogStatusUnavailable = "unavailable"

	maxCatalogRefreshBodyBytes = 4 * 1024
)

// CatalogHandlerDeps bridges Hub settings, credential metadata, user preferences,
// admission, origin checks, durable audit logging, and VoiceCatalog into the
// catalog HTTP handlers without importing pkg/hub.
type CatalogHandlerDeps interface {
	Catalog() *VoiceCatalog
	ReadEffectiveSnapshot(ctx context.Context) (EffectiveVoiceSnapshot, int64, bool)
	ResolveCredentialMeta(ctx context.Context, snap EffectiveVoiceSnapshot, sectionRev int64) CredentialMeta
	ReadUserVoicePreset(ctx context.Context, userID string, provider string) string
	CallerID(r *http.Request) string
	ExperimentEnabled() bool
	CheckOrigin(r *http.Request) bool
	AdmitUserRequest(r *http.Request) AdmitResult
	RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool
	AuditCatalogRefresh(ctx context.Context, provider, model string) error
}

// AdminVoiceCatalogResponse is the JSON payload returned by
// GET /api/v1/admin/voice/voices and POST /api/v1/admin/voice/voices/refresh.
type AdminVoiceCatalogResponse struct {
	Provider           string        `json:"provider"`
	Model              string        `json:"model"`
	Status             string        `json:"status"`
	Stale              bool          `json:"stale"`
	ErrorCode          string        `json:"error_code"`
	ErrorMessage       string        `json:"error_message"`
	FetchedAt          string        `json:"fetched_at,omitempty"`
	Voices             []PresetVoice `json:"voices"`
	TotalCount         int           `json:"total_count"`
	HubDefaultVoice    string        `json:"hub_default_voice"`
	HubVoiceCompatible bool          `json:"hub_voice_compatible"`
}

// UserVoiceCatalogResponse is the sanitized JSON payload returned by
// GET /api/v1/voice/voices. It never includes admin-only metadata such as
// credential source, secret references, endpoints, provider source, revision,
// or missing_credentials distinctions.
type UserVoiceCatalogResponse struct {
	Provider            string        `json:"provider"`
	Model               string        `json:"model"`
	Status              string        `json:"status"`
	Stale               bool          `json:"stale"`
	Voices              []PresetVoice `json:"voices"`
	TotalCount          int           `json:"total_count"`
	HubDefaultVoice     string        `json:"hub_default_voice"`
	UserVoice           string        `json:"user_voice"`
	EffectiveVoice      string        `json:"effective_voice"`
	EffectiveSource     string        `json:"effective_source"`
	UserVoiceCompatible bool          `json:"user_voice_compatible"`
	HubVoiceCompatible  bool          `json:"hub_voice_compatible"`
	UnavailableReason   string        `json:"unavailable_reason"`
	AppliesAt           string        `json:"applies_at"`
	// ConfirmHubRequired is the effective Hub require_confirmation policy.
	// It is always serialized (no omitempty) so false is distinguishable from
	// absent. Only this one policy bit is exposed; no user preferences or other
	// admin settings are.
	ConfirmHubRequired bool `json:"confirm_hub_required"`
}

type adminVoiceCatalogRefreshRequest struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// CatalogHandler serves the admin and user preset voice catalog endpoints.
type CatalogHandler struct {
	deps CatalogHandlerDeps
}

// NewCatalogHandler constructs a CatalogHandler.
func NewCatalogHandler(deps CatalogHandlerDeps) *CatalogHandler {
	return &CatalogHandler{deps: deps}
}

// HandleAdminList serves GET /api/v1/admin/voice/voices.
func (h *CatalogHandler) HandleAdminList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	rawQuery := r.URL.Query()
	for k := range rawQuery {
		switch k {
		case "q", "provider", "model":
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "unsupported query parameter")
			return
		}
	}

	q := strings.TrimSpace(rawQuery.Get("q"))
	if utf8.RuneCountInString(q) > MaxVoiceSearchQueryRunes {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "search query is too long")
		return
	}

	snap, secRev, _ := h.deps.ReadEffectiveSnapshot(r.Context())
	provider, model, errMsg := resolveAdminTarget(snap, rawQuery.Get("provider"), rawQuery.Get("model"))
	if errMsg != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", errMsg)
		return
	}

	cat := h.deps.Catalog()
	if cat == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "voice catalog is unavailable")
		return
	}
	if !cat.AllowCallerRead(h.deps.CallerID(r)) {
		writeRateLimitError(w, 5*time.Second, "Voice catalog request rate limit exceeded.")
		return
	}

	targetSnap := snap
	targetSnap.EffectiveProvider = provider
	credMeta := h.deps.ResolveCredentialMeta(r.Context(), targetSnap, secRev)
	res, err := cat.Get(r.Context(), provider, model, credMeta, q)
	if errors.Is(err, ErrCatalogRateLimited) {
		writeRateLimitError(w, res.RetryAfter, res.ErrorMessage)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, CatalogErrProviderFetchFailed, "Unable to load preset voices from provider.")
		return
	}

	h.writeAdminResponse(w, cat, provider, model, credMeta, snap.EffectiveVoiceFor(provider), res)
}

// HandleAdminRefresh serves POST /api/v1/admin/voice/voices/refresh.
func (h *CatalogHandler) HandleAdminRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h.deps.RejectTestAdminWrite(w, r) {
		return
	}
	if !h.deps.CheckOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "origin_forbidden", "cross-origin or invalid origin request rejected")
		return
	}

	mediaType, _, ctErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ctErr != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json")
		return
	}

	rawBody, err := readBoundedBody(r, maxCatalogRefreshBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return
	}
	var body adminVoiceCatalogRefreshRequest
	if len(bytes.TrimSpace(rawBody)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body: "+err.Error())
			return
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid request body: unexpected trailing data")
			return
		}
	}

	snap, secRev, _ := h.deps.ReadEffectiveSnapshot(r.Context())
	provider, model, errMsg := resolveAdminTarget(snap, body.Provider, body.Model)
	if errMsg != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", errMsg)
		return
	}

	cat := h.deps.Catalog()
	if cat == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "voice catalog is unavailable")
		return
	}
	if !cat.AllowCallerRefresh(h.deps.CallerID(r)) {
		writeRateLimitError(w, DefaultCatalogMinRefreshInterval, "Voice list refresh is temporarily rate limited.")
		return
	}

	if err := h.deps.AuditCatalogRefresh(r.Context(), string(provider), model); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error",
			"Failed to record voice catalog refresh; refresh not executed")
		return
	}

	targetSnap := snap
	targetSnap.EffectiveProvider = provider
	credMeta := h.deps.ResolveCredentialMeta(r.Context(), targetSnap, secRev)
	res, err := cat.Refresh(r.Context(), provider, model, credMeta, "")
	if errors.Is(err, ErrCatalogRateLimited) {
		writeRateLimitError(w, res.RetryAfter, res.ErrorMessage)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, CatalogErrProviderFetchFailed, "Unable to refresh preset voices from provider.")
		return
	}

	h.writeAdminResponse(w, cat, provider, model, credMeta, snap.EffectiveVoiceFor(provider), res)
}

// HandleUserList serves GET /api/v1/voice/voices.
func (h *CatalogHandler) HandleUserList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice mode is not enabled")
		return
	}

	admit := h.deps.AdmitUserRequest(r)
	if admit.Status != http.StatusOK {
		status := admit.Status
		if status == 0 {
			status = http.StatusForbidden
		}
		code := admit.Code
		if code == "" {
			code = "forbidden"
		}
		msg := admit.Message
		if msg == "" {
			msg = "voice endpoint access denied"
		}
		writeJSONError(w, status, code, msg)
		return
	}

	rawQuery := r.URL.Query()
	for k := range rawQuery {
		if k != "q" {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "unsupported query parameter")
			return
		}
	}
	q := strings.TrimSpace(rawQuery.Get("q"))
	if utf8.RuneCountInString(q) > MaxVoiceSearchQueryRunes {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "search query is too long")
		return
	}

	cat := h.deps.Catalog()
	if cat == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "voice catalog is unavailable")
		return
	}
	if !cat.AllowCallerRead(admit.Snapshot.UserID) {
		writeRateLimitError(w, 5*time.Second, "Voice catalog request rate limit exceeded.")
		return
	}

	snap, secRev, _ := h.deps.ReadEffectiveSnapshot(r.Context())
	provider := snap.EffectiveProvider
	model := snap.EffectiveModelFor(provider)
	hubDefault := snap.EffectiveVoiceFor(provider)
	credMeta := h.deps.ResolveCredentialMeta(r.Context(), snap, secRev)

	res, err := cat.Get(r.Context(), provider, model, credMeta, q)
	if errors.Is(err, ErrCatalogRateLimited) {
		writeRateLimitError(w, res.RetryAfter, "Voice catalog request rate limit exceeded.")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "Preset voices are currently unavailable.")
		return
	}

	sanitizedStatus := CatalogStatusUnavailable
	switch res.Status {
	case CatalogStatusReady:
		sanitizedStatus = CatalogStatusReady
	case CatalogStatusStaleCached:
		sanitizedStatus = CatalogStatusStaleCached
	}

	catalogKnown := sanitizedStatus == CatalogStatusReady || sanitizedStatus == CatalogStatusStaleCached
	allVoices := res.Voices
	if catalogKnown {
		if cached, ok := cat.LookupCached(provider, model, credMeta); ok {
			allVoices = cached
		}
	}
	userVoice := h.deps.ReadUserVoicePreset(r.Context(), admit.Snapshot.UserID, string(provider))
	resolved := ResolveEffectiveVoice(string(provider), model, userVoice, hubDefault, allVoices, catalogKnown)

	voices := res.Voices
	if voices == nil {
		voices = []PresetVoice{}
	}

	resp := UserVoiceCatalogResponse{
		Provider:            string(provider),
		Model:               model,
		Status:              sanitizedStatus,
		Stale:               res.Stale && sanitizedStatus == CatalogStatusStaleCached,
		Voices:              voices,
		TotalCount:          res.TotalCount,
		HubDefaultVoice:     resolved.HubDefaultVoice,
		UserVoice:           resolved.UserVoice,
		EffectiveVoice:      resolved.EffectiveVoice,
		EffectiveSource:     resolved.EffectiveSource,
		UserVoiceCompatible: resolved.UserVoiceCompatible,
		HubVoiceCompatible:  resolved.HubVoiceCompatible,
		UnavailableReason:   resolved.UnavailableReason,
		AppliesAt:           UserVoiceAppliesAtNextSession,
		ConfirmHubRequired:  snap.Stored.RequireConfirmation,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *CatalogHandler) writeAdminResponse(
	w http.ResponseWriter,
	cat *VoiceCatalog,
	provider ProviderMode,
	model string,
	credMeta CredentialMeta,
	hubDefault string,
	res CatalogResult,
) {
	catalogKnown := res.Status == CatalogStatusReady || res.Status == CatalogStatusStaleCached
	allVoices := res.Voices
	if catalogKnown {
		if cached, ok := cat.LookupCached(provider, model, credMeta); ok {
			allVoices = cached
		}
	}
	resolved := ResolveEffectiveVoice(string(provider), model, "", hubDefault, allVoices, catalogKnown)

	voices := res.Voices
	if voices == nil {
		voices = []PresetVoice{}
	}
	fetchedAt := ""
	if !res.FetchedAt.IsZero() {
		fetchedAt = res.FetchedAt.UTC().Format(time.RFC3339)
	}

	resp := AdminVoiceCatalogResponse{
		Provider:           string(provider),
		Model:              model,
		Status:             res.Status,
		Stale:              res.Stale,
		ErrorCode:          res.ErrorCode,
		ErrorMessage:       res.ErrorMessage,
		FetchedAt:          fetchedAt,
		Voices:             voices,
		TotalCount:         res.TotalCount,
		HubDefaultVoice:    resolved.HubDefaultVoice,
		HubVoiceCompatible: resolved.HubVoiceCompatible,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func resolveAdminTarget(snap EffectiveVoiceSnapshot, rawProvider, rawModel string) (ProviderMode, string, string) {
	provider := snap.EffectiveProvider
	if p := strings.ToLower(strings.TrimSpace(rawProvider)); p != "" {
		switch p {
		case opsettings.VoiceProviderGemini:
			provider = ProviderModeGemini
		case opsettings.VoiceProviderOpenAI:
			provider = ProviderModeOpenAI
		case string(ProviderModeSimulator):
			if snap.EffectiveProvider == ProviderModeSimulator {
				provider = ProviderModeSimulator
			} else {
				return "", "", "unsupported voice provider"
			}
		default:
			return "", "", "unsupported voice provider"
		}
	}

	model := snap.EffectiveModelFor(provider)
	if m := strings.TrimSpace(rawModel); m != "" {
		if !opsettings.IsValidVoiceModel(m) {
			return "", "", "invalid voice model identifier"
		}
		model = m
	}

	return provider, model, ""
}

func writeRateLimitError(w http.ResponseWriter, retryAfter time.Duration, message string) {
	secs := int(math.Ceil(retryAfter.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	if message == "" {
		message = "Voice list refresh is temporarily rate limited."
	}
	writeJSONError(w, http.StatusTooManyRequests, CatalogErrRateLimited, message)
}
