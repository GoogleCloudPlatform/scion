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

package hub

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// handleTriggerEvents routes requests under
// /api/v1/projects/{projectId}/trigger-events[/{id}] (§10.1, §10.2).
func (svc triggerService) handleTriggerEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if !svc.d.ExperimentEnabled(experiments.Triggers) {
		NotFound(w, "route")
		return
	}
	identity := svc.identityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}
	if agentIdentity := svc.agentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			Forbidden(w)
			return
		}
	}

	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	authzAction := ActionList
	if eventPath != "" {
		if strings.Contains(eventPath, "/") {
			NotFound(w, "Trigger event")
			return
		}
		authzAction = ActionRead
	}

	if !svc.d.AuthorizeTriggerEventAccess(w, r, projectID, authzAction) {
		return
	}

	if eventPath == "" {
		svc.listTriggerEvents(w, r, projectID)
		return
	}
	svc.getTriggerEvent(w, r, projectID, eventPath)
}

func (svc triggerService) listTriggerEvents(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		InternalError(w)
		return
	}
	ctx := r.Context()
	query := r.URL.Query()

	sourceKind := strings.TrimSpace(query.Get("source"))
	if sourceKind == "" {
		sourceKind = strings.TrimSpace(query.Get("sourceKind"))
	}
	sourceID := strings.TrimSpace(query.Get("sourceId"))
	if sourceID != "" {
		if _, parseErr := uuid.Parse(sourceID); parseErr != nil {
			// Allow callers to filter by an endpoint name they can read without
			// revealing endpoints owned by other principals.
			if ep, err := st.GetWebhookEndpointByName(ctx, projectID, sourceID); err == nil && ep != nil {
				if svc.d.WebhookEndpointAccessDecision(ctx, projectID, ActionRead, ep) {
					sourceID = ep.ID
				}
			}
		}
	}

	status := strings.TrimSpace(query.Get("status"))
	if status != "" {
		switch status {
		case store.TriggerEventStatusPending, store.TriggerEventStatusProcessed, store.TriggerEventStatusFailed:
		default:
			ValidationError(w, fmt.Sprintf("invalid status %q (expected pending, processed, or failed)", status), nil)
			return
		}
	}

	var since *time.Time
	if sinceRaw := strings.TrimSpace(query.Get("since")); sinceRaw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, sinceRaw)
		if err != nil {
			ValidationError(w, "invalid since timestamp (expected RFC3339)", nil)
			return
		}
		utc := parsed.UTC()
		since = &utc
	}

	filter := store.TriggerEventFilter{
		ProjectID:  projectID,
		SourceKind: sourceKind,
		SourceID:   sourceID,
		Status:     status,
		Since:      since,
	}
	scope := ""
	if svc.isAgentCaller(ctx) {
		identity := svc.identityFromContext(ctx)
		if identity == nil || identity.ID() == "" {
			Unauthorized(w)
			return
		}
		filter.VisibleToAgentID = identity.ID()
		scope = "caller"
	}

	result, err := st.ListTriggerEvents(ctx, filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, ListTriggerEventsResponse{
		Scope:      scope,
		Events:     buildTriggerEventSummaryResponses(result.Items),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}

func (svc triggerService) getTriggerEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		InternalError(w)
		return
	}
	ctx := r.Context()
	ev, err := st.GetTriggerEvent(ctx, eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Trigger event")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if ev == nil || ev.ProjectID != projectID {
		NotFound(w, "Trigger event")
		return
	}
	if !svc.d.AuthorizeTriggerEventRow(w, r, projectID, ActionRead, ev) {
		return
	}

	payloadParam := strings.TrimSpace(r.URL.Query().Get("payload"))
	if payloadParam == "1" || strings.EqualFold(payloadParam, "true") {
		svc.streamTriggerEventPayload(w, r, projectID, ev)
		return
	}

	writeJSON(w, http.StatusOK, buildTriggerEventDetailResponse(*ev))
}

// streamTriggerEventPayload streams the raw JSON payload for ev under the
// caller's already-verified trigger.read + row-visibility authorization
// (Stage 2 §8, §9.2, S21). Overflow payloads are streamed directly from
// hub-private pkg/storage without ever issuing a signed URL.
func (svc triggerService) streamTriggerEventPayload(w http.ResponseWriter, r *http.Request, projectID string, ev *store.TriggerEvent) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")

	if ev.PayloadRef != "" {
		if !trigger.IsValidOverflowPayloadPath(projectID, ev.PayloadRef) {
			InternalError(w)
			return
		}
		var stor storage.Storage
		if svc.d != nil {
			stor = svc.d.Storage()
		}
		if stor == nil {
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "trigger payload storage unavailable", nil)
			return
		}
		rc, obj, err := stor.Download(r.Context(), ev.PayloadRef)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				NotFound(w, "Trigger event payload")
				return
			}
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "trigger payload storage unavailable", nil)
			return
		}
		defer func() { _ = rc.Close() }()
		if obj != nil && obj.Size >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)
		return
	}

	body := ev.Payload
	if body == "" {
		body = "{}"
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

// handleTriggerFires routes requests under
// /api/v1/projects/{projectId}/trigger-fires (Stage 2 §9.2).
func (svc triggerService) handleTriggerFires(w http.ResponseWriter, r *http.Request, projectID, firePath string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if !svc.d.ExperimentEnabled(experiments.Triggers) {
		NotFound(w, "route")
		return
	}
	identity := svc.identityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}
	if agentIdentity := svc.agentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			Forbidden(w)
			return
		}
	}

	if firePath != "" {
		NotFound(w, "Trigger fire")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !svc.d.AuthorizeTriggerAccess(w, r, projectID, ActionList) {
		return
	}

	svc.listTriggerFires(w, r, projectID)
}

func (svc triggerService) listTriggerFires(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		InternalError(w)
		return
	}
	ctx := r.Context()
	query := r.URL.Query()

	triggerID := strings.TrimSpace(query.Get("triggerId"))
	if triggerID != "" {
		if _, parseErr := uuid.Parse(triggerID); parseErr != nil {
			// Allow callers to filter by a trigger name they can read without
			// revealing triggers owned by other principals.
			resolved := ""
			if tr, err := st.GetTriggerByName(ctx, projectID, triggerID); err == nil && tr != nil {
				if svc.d.TriggerAccessDecision(ctx, projectID, ActionRead, tr) {
					resolved = tr.ID
				}
			}
			if resolved == "" {
				ValidationError(w, "unknown trigger", nil)
				return
			}
			triggerID = resolved
		}
	}

	eventID := strings.TrimSpace(query.Get("eventId"))
	if eventID != "" {
		if _, parseErr := uuid.Parse(eventID); parseErr != nil {
			ValidationError(w, "invalid eventId", nil)
			return
		}
	}

	status := strings.TrimSpace(query.Get("status"))
	if status != "" {
		switch status {
		case store.TriggerFireStatusCoalescing,
			store.TriggerFireStatusDeferred,
			store.TriggerFireStatusFiring,
			store.TriggerFireStatusWaiting,
			store.TriggerFireStatusFired,
			store.TriggerFireStatusFailed,
			store.TriggerFireStatusRefused,
			store.TriggerFireStatusSkipped,
			store.TriggerFireStatusExpired:
		default:
			ValidationError(w, fmt.Sprintf("invalid status %q", status), nil)
			return
		}
	}

	var since *time.Time
	if sinceRaw := strings.TrimSpace(query.Get("since")); sinceRaw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, sinceRaw)
		if err != nil {
			ValidationError(w, "invalid since timestamp (expected RFC3339)", nil)
			return
		}
		utc := parsed.UTC()
		since = &utc
	}

	filter := store.TriggerFireFilter{
		ProjectID: projectID,
		TriggerID: triggerID,
		EventID:   eventID,
		Status:    status,
		Since:     since,
	}
	scope := ""
	if svc.isAgentCaller(ctx) {
		identity := svc.identityFromContext(ctx)
		if identity == nil || identity.ID() == "" {
			Unauthorized(w)
			return
		}
		filter.VisibleToAgentID = identity.ID()
		scope = "caller"
	}

	result, err := st.ListTriggerFires(ctx, filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, ListTriggerFiresResponse{
		Scope:      scope,
		Fires:      svc.buildTriggerFireResponses(ctx, result.Items),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}
