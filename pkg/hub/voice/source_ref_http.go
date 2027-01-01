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
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
)

const sourceRefRoutePrefix = "/api/v1/voice/source-ref/"

// SourceRefDeps bridges Hub server authorization and source-ref resolution into
// SourceRefHTTPHandler without importing pkg/hub.
type SourceRefDeps interface {
	ExperimentEnabled() bool
	AdmitUserRequest(r *http.Request) AdmitResult
	ResolveAuthorizedSourceRefForLiveMessage(ctx context.Context, snap AuthSnapshot, liveMessageID string) (*sourceref.View, bool)
}

// SourceRefHTTPHandler serves GET /api/v1/voice/source-ref/{liveMessageId},
// re-authorizing a Live item's cross-conversation source reference immediately
// before navigating from Live to chat (ptone/scion#13359).
type SourceRefHTTPHandler struct {
	deps SourceRefDeps
}

// NewSourceRefHTTPHandler constructs a SourceRefHTTPHandler.
func NewSourceRefHTTPHandler(deps SourceRefDeps) *SourceRefHTTPHandler {
	return &SourceRefHTTPHandler{deps: deps}
}

// HandleGetSourceRef handles GET /api/v1/voice/source-ref/{liveMessageId}.
//
// Enforcement order (fail-closed, zero writes, Cache-Control: no-store on all
// responses):
//  1. Set Cache-Control: no-store.
//  2. HTTP method check (GET only).
//  3. Experiment gate (hub.voice_mode -> 404 experiment_disabled).
//  4. Cross-site Sec-Fetch-Site guard.
//  5. Interactive human session admission (AdmitUserRequest).
//  6. UUID validation of {liveMessageId} -> 404 source_unavailable.
//  7. Live admission of {liveMessageId} + live source re-authorization ->
//     200 OK with AuthorizedSourceRef JSON or uniform 404 source_unavailable.
func (h *SourceRefHTTPHandler) HandleGetSourceRef(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "Voice mode is not enabled on this hub")
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeJSONError(w, http.StatusForbidden, "forbidden", "cross-site request rejected")
		return
	}
	admit := h.deps.AdmitUserRequest(r)
	if admit.Status != http.StatusOK {
		writeJSONError(w, admit.Status, admit.Code, admit.Message)
		return
	}

	liveMessageID := strings.TrimSpace(r.PathValue("liveMessageId"))
	if liveMessageID == "" && strings.HasPrefix(r.URL.Path, sourceRefRoutePrefix) {
		rest := strings.TrimPrefix(r.URL.Path, sourceRefRoutePrefix)
		if rest != "" && !strings.Contains(rest, "/") {
			liveMessageID = strings.TrimSpace(rest)
		}
	}
	if _, err := uuid.Parse(liveMessageID); err != nil {
		writeJSONError(w, http.StatusNotFound, "source_unavailable", "Source is not available")
		return
	}

	view, ok := h.deps.ResolveAuthorizedSourceRefForLiveMessage(r.Context(), admit.Snapshot, liveMessageID)
	if !ok || view == nil {
		writeJSONError(w, http.StatusNotFound, "source_unavailable", "Source is not available")
		return
	}
	writeJSONOK(w, view)
}
