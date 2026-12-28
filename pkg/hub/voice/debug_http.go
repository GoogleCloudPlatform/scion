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
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
)

const (
	maxDebugBodyBytes = 16 * 1024
	maxDebugExportIDs = 500
	debugExportNotice = "This export is a local copy. Deleting or expiring the Hub log does not remove it."
)

// DebugCaptureDeps is the optional extension of Deps implemented by the Hub
// voiceDeps so a voice session can negotiate and feed debug capture. A Deps
// without it never negotiates debug_transcript_v1 (default off).
type DebugCaptureDeps interface {
	// DebugTranscriptGateEnabled reports the dual hub.voice_mode +
	// hub.voice_debug_transcript gate (default off).
	DebugTranscriptGateEnabled() bool
	// DebugCaptureStore returns the shared store, or nil when unavailable.
	DebugCaptureStore() *DebugCaptureStore
}

// DebugTranscriptDeps bridges the Hub to the debug transcript endpoints and
// the voice session sink without importing pkg/hub.
type DebugTranscriptDeps interface {
	DebugCaptureDeps
	AdmitUserRequest(r *http.Request) AdmitResult
	CheckOrigin(r *http.Request) bool
}

// DebugTranscriptHandler serves /api/v1/voice/debug-transcripts*. Every
// endpoint acts only on the authenticated caller's own captures: there is no
// owner parameter and no administrative read path.
type DebugTranscriptHandler struct {
	deps DebugTranscriptDeps
}

// NewDebugTranscriptHandler constructs the handler.
func NewDebugTranscriptHandler(deps DebugTranscriptDeps) *DebugTranscriptHandler {
	return &DebugTranscriptHandler{deps: deps}
}

func (h *DebugTranscriptHandler) gate(w http.ResponseWriter, r *http.Request, write, jsonBody bool) (string, *DebugCaptureStore, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if h.deps == nil || !h.deps.DebugTranscriptGateEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice debug transcript is not enabled")
		return "", nil, false
	}
	admit := h.deps.AdmitUserRequest(r)
	if admit.Status != http.StatusOK {
		status, code, msg := admit.Status, admit.Code, admit.Message
		if status == 0 {
			status = http.StatusForbidden
		}
		if code == "" {
			code = "forbidden"
		}
		if msg == "" {
			msg = "voice debug transcript access denied"
		}
		writeJSONError(w, status, code, msg)
		return "", nil, false
	}
	if admit.Snapshot.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authenticated user required")
		return "", nil, false
	}
	if write {
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" || authctx.IsCookieBridged(r.Context()) {
			if !h.deps.CheckOrigin(r) {
				writeJSONError(w, http.StatusForbidden, "origin_not_allowed", "cross-origin write rejected")
				return "", nil, false
			}
		}
		if jsonBody {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
				return "", nil, false
			}
		}
	}
	st := h.deps.DebugCaptureStore()
	if st == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "capture_unavailable", "voice debug transcript storage is unavailable")
		return "", nil, false
	}
	return admit.Snapshot.UserID, st, true
}

func writeDebugJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// decodeDebugBody strictly decodes an optional JSON object body.
func decodeDebugBody(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDebugBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // an empty body is the same as {}
		}
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing data in request body")
	}
	return nil
}

// HandleStatus serves GET /api/v1/voice/debug-transcripts/status.
func (h *DebugTranscriptHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, false, false)
	if !ok {
		return
	}
	writeDebugJSON(w, http.StatusOK, st.Status(owner))
}

// HandleStart serves POST /api/v1/voice/debug-transcripts/start.
func (h *DebugTranscriptHandler) HandleStart(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, true, true)
	if !ok {
		return
	}
	var req struct{}
	if err := decodeDebugBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	status, err := st.Start(owner)
	switch {
	case errors.Is(err, ErrDebugSessionLimit):
		writeJSONError(w, http.StatusConflict, "session_limit_reached", "delete an existing debug transcript log before starting another")
	case errors.Is(err, ErrDebugGateClosed):
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice debug transcript is not enabled")
	case errors.Is(err, ErrDebugStoreFull):
		writeJSONError(w, http.StatusServiceUnavailable, "capture_unavailable", "voice debug transcript capacity is exhausted")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "could not start debug transcript")
	default:
		writeDebugJSON(w, http.StatusOK, status)
	}
}

// HandleStop serves POST /api/v1/voice/debug-transcripts/stop.
func (h *DebugTranscriptHandler) HandleStop(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, true, true)
	if !ok {
		return
	}
	var req struct{}
	if err := decodeDebugBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	writeDebugJSON(w, http.StatusOK, st.Stop(owner))
}

// HandleEntries serves GET /api/v1/voice/debug-transcripts/entries.
func (h *DebugTranscriptHandler) HandleEntries(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, false, false)
	if !ok {
		return
	}
	status, entries, err := st.Entries(owner, r.URL.Query().Get("log_session_id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "no debug transcript log")
		return
	}
	resp := map[string]any{"entries": entries}
	if status.LogSessionID != nil {
		resp["log_session_id"] = *status.LogSessionID
	}
	if status.ExpiresAt != nil {
		resp["expires_at"] = *status.ExpiresAt
	}
	writeDebugJSON(w, http.StatusOK, resp)
}

// HandleDeleteSession serves DELETE /api/v1/voice/debug-transcripts/sessions/{id}.
func (h *DebugTranscriptHandler) HandleDeleteSession(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, true, false)
	if !ok {
		return
	}
	n, err := st.DeleteSession(owner, r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "no such debug transcript log")
		return
	}
	writeDebugJSON(w, http.StatusOK, map[string]any{"deleted": true, "deleted_entries": n})
}

// HandleDeleteAll serves DELETE /api/v1/voice/debug-transcripts.
func (h *DebugTranscriptHandler) HandleDeleteAll(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, true, false)
	if !ok {
		return
	}
	n := st.DeleteAll(owner)
	writeDebugJSON(w, http.StatusOK, map[string]any{"deleted": true, "deleted_entries": n})
}

var debugRedactableFields = []string{
	"user_input_transcription", "translation", "intended_speech",
	"provider_output_transcript", "browser_playback_status",
}

// HandleExport serves POST /api/v1/voice/debug-transcripts/export. It
// revalidates ownership and expiry, then returns the selected entries with the
// requested fields removed. Export is always explicit and per-entry.
func (h *DebugTranscriptHandler) HandleExport(w http.ResponseWriter, r *http.Request) {
	owner, st, ok := h.gate(w, r, true, true)
	if !ok {
		return
	}
	var req struct {
		EntryIDs     []string `json:"entry_ids"`
		RedactFields []string `json:"redact_fields"`
	}
	if err := decodeDebugBody(w, r, &req); err != nil || len(req.EntryIDs) == 0 || len(req.EntryIDs) > maxDebugExportIDs {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid export request")
		return
	}
	for _, f := range req.RedactFields {
		if !slices.Contains(debugRedactableFields, f) {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "unknown redact field")
			return
		}
	}
	entries, err := st.EntriesByID(owner, req.EntryIDs)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "selected entries are no longer available")
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		raw, merr := json.Marshal(e)
		if merr != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "could not export entries")
			return
		}
		m := map[string]any{}
		_ = json.Unmarshal(raw, &m)
		for _, f := range req.RedactFields {
			delete(m, f)
		}
		out = append(out, m)
	}
	redacted := req.RedactFields
	if redacted == nil {
		redacted = []string{}
	}
	writeDebugJSON(w, http.StatusOK, map[string]any{
		"exported_at":     st.now().UTC().Format(time.RFC3339Nano),
		"redacted_fields": redacted,
		"notice":          debugExportNotice,
		"entries":         out,
	})
}
