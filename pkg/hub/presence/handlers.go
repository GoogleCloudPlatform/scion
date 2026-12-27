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

package presence

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// MaxPresenceBodyBytes caps POST /api/v1/presence and /presence/offline
	// request bodies (SEC-6).
	MaxPresenceBodyBytes = 1024
)

// Handlers serves HTTP endpoints for Scion-wide user presence.
type Handlers struct {
	deps    Deps
	service *Service
	limiter *UserRateLimiter
}

// NewHandlers constructs HTTP handlers for the presence area.
func NewHandlers(deps Deps, service *Service) *Handlers {
	return &Handlers{
		deps:    deps,
		service: service,
		limiter: NewUserRateLimiter(DefaultRateBurst, DefaultRateInterval),
	}
}

type upsertPresenceRequest struct {
	ClientID string `json:"clientId"`
	State    string `json:"state"`
}

type offlinePresenceRequest struct {
	ClientID string `json:"clientId"`
}

// HandleUpsert serves POST /api/v1/presence.
func (h *Handlers) HandleUpsert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.UserPresence) {
		apierr.WriteError(w, http.StatusNotFound, "experiment_disabled", "user presence is not enabled", nil)
		return
	}
	user, ok := h.deps.RequireWriteSession(w, r)
	if !ok {
		return
	}
	if status, code, msg := h.deps.ValidateWriteOriginAndContentType(r); status != 0 {
		apierr.WriteError(w, status, code, msg, nil)
		return
	}
	if allowed, retryAfter := h.limiter.Allow(user.ID(), h.service.now()); !allowed {
		secs := int(retryAfter.Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		apierr.WriteError(w, http.StatusTooManyRequests, "rate_limited", "too many presence requests", nil)
		return
	}

	var req upsertPresenceRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	if !ValidClientID(req.ClientID) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid clientId", nil)
		return
	}
	state := store.PresenceState(req.State)
	if state != store.PresenceStateActive && state != store.PresenceStateAway {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "state must be active or away", nil)
		return
	}

	var sessionGen int64
	if st := h.deps.Store(); st != nil {
		if u, err := st.GetUser(r.Context(), user.ID()); err == nil && u != nil {
			sessionGen = u.SessionGeneration
		}
	}

	res, err := h.service.UpsertLease(r.Context(), user.ID(), req.ClientID, state, sessionGen)
	if err != nil {
		switch {
		case errors.Is(err, ErrUserNotActive):
			apierr.Forbidden(w)
		case errors.Is(err, ErrInvalidClientID), errors.Is(err, ErrInvalidState):
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid presence request", nil)
		case errors.Is(err, store.ErrNotFound):
			apierr.Forbidden(w)
		default:
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to update presence", nil)
		}
		return
	}

	w.Header().Set("Cache-Control", "no-store, private")
	apierr.WriteJSON(w, http.StatusOK, map[string]string{"state": res.State})
}

// HandleLegacyChat serves POST /api/v1/chat/presence when hub.user_presence is
// enabled. It enforces the same interactive-session, same-origin CSRF/JSON,
// and per-user rate-limit invariants as HandleUpsert before delegating to
// Service.UpsertLease with a fixed legacy-chat client token.
func (h *Handlers) HandleLegacyChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.UserPresence) {
		apierr.WriteError(w, http.StatusNotFound, "experiment_disabled", "user presence is not enabled", nil)
		return
	}
	user, ok := h.deps.RequireWriteSession(w, r)
	if !ok {
		return
	}
	if status, code, msg := h.deps.ValidateWriteOriginAndContentType(r); status != 0 {
		apierr.WriteError(w, status, code, msg, nil)
		return
	}
	if allowed, retryAfter := h.limiter.Allow(user.ID(), h.service.now()); !allowed {
		secs := int(retryAfter.Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		apierr.WriteError(w, http.StatusTooManyRequests, "rate_limited", "too many presence requests", nil)
		return
	}

	var sessionGen int64
	if st := h.deps.Store(); st != nil {
		if u, err := st.GetUser(r.Context(), user.ID()); err == nil && u != nil {
			sessionGen = u.SessionGeneration
		}
	}

	res, err := h.service.UpsertLease(r.Context(), user.ID(), "legacy-chat", store.PresenceStateActive, sessionGen)
	if err != nil {
		switch {
		case errors.Is(err, ErrUserNotActive), errors.Is(err, store.ErrNotFound):
			apierr.Forbidden(w)
		default:
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to update presence", nil)
		}
		return
	}

	w.Header().Set("Cache-Control", "no-store, private")
	if res.Disabled {
		apierr.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "state": "disabled"})
		return
	}
	apierr.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleOffline serves POST /api/v1/presence/offline.
func (h *Handlers) HandleOffline(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.UserPresence) {
		apierr.WriteError(w, http.StatusNotFound, "experiment_disabled", "user presence is not enabled", nil)
		return
	}
	user, ok := h.deps.RequireWriteSession(w, r)
	if !ok {
		return
	}
	if status, code, msg := h.deps.ValidateWriteOriginAndContentType(r); status != 0 {
		apierr.WriteError(w, status, code, msg, nil)
		return
	}
	if allowed, retryAfter := h.limiter.Allow(user.ID(), h.service.now()); !allowed {
		secs := int(retryAfter.Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		apierr.WriteError(w, http.StatusTooManyRequests, "rate_limited", "too many presence requests", nil)
		return
	}

	var req offlinePresenceRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	if !ValidClientID(req.ClientID) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid clientId", nil)
		return
	}

	// Verify caller user status is active (SEC-3).
	if st := h.deps.Store(); st != nil {
		u, err := st.GetUser(r.Context(), user.ID())
		if err != nil || u == nil || u.Status != store.UserStatusActive {
			apierr.Forbidden(w)
			return
		}
	}

	if err := h.service.ClearClient(r.Context(), user.ID(), req.ClientID); err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to clear presence", nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store, private")
	apierr.WriteJSON(w, http.StatusOK, map[string]string{"state": string(store.PresenceStateOffline)})
}

// HandleProjectPresence serves GET /api/v1/projects/{projectId}/presence.
func (h *Handlers) HandleProjectPresence(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.UserPresence) {
		apierr.WriteError(w, http.StatusNotFound, "experiment_disabled", "user presence is not enabled", nil)
		return
	}
	if projectID == "" {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "projectId is required", nil)
		return
	}

	ctx := r.Context()
	identity := h.deps.CallerIdentity(ctx)
	if identity == nil {
		apierr.Unauthorized(w)
		return
	}

	callerIsAgent := false
	switch id := identity.(type) {
	case principal.UserIdentity:
		// Human callers require SessionOnly (interactive web session, POL-3).
		uIdent, ok := h.deps.RequireHumanReadSession(w, r)
		if !ok {
			return
		}
		if st := h.deps.Store(); st != nil {
			u, err := st.GetUser(ctx, uIdent.ID())
			if err != nil || u == nil || u.Status != store.UserStatusActive {
				apierr.Forbidden(w)
				return
			}
		}
	case principal.AgentIdentity:
		callerIsAgent = true
		if id.ProjectID() != projectID {
			apierr.Forbidden(w)
			return
		}
	default:
		apierr.Forbidden(w)
		return
	}

	st := h.deps.Store()
	if st == nil {
		apierr.Forbidden(w)
		return
	}

	proj, err := st.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.Forbidden(w)
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to load project", nil)
		return
	}

	if !h.deps.CheckProjectRead(ctx, identity, proj) {
		apierr.Forbidden(w)
		return
	}

	states, err := h.service.GetProjectStates(ctx, projectID, callerIsAgent)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to read project presence", nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store, private")
	apierr.WriteJSON(w, http.StatusOK, map[string]any{
		"presence": states,
	})
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "request body is required", nil)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxPresenceBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body too large", nil)
			return false
		}
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request payload", nil)
		return false
	}
	// Reject trailing JSON values.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request payload", nil)
		return false
	}
	return true
}
