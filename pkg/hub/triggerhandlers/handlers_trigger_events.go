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

package triggerhandlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// HandleTriggerEvents routes requests under
// /api/v1/projects/{projectId}/trigger-events[/{id}] (§10.1, §10.2).
func (svc Service) HandleTriggerEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if !svc.d.ExperimentEnabled(experiments.Triggers) {
		apierr.NotFound(w, "route")
		return
	}
	identity := svc.identityFromContext(r.Context())
	if identity == nil {
		apierr.Unauthorized(w)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}
	if agentIdentity := svc.agentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			apierr.Forbidden(w)
			return
		}
	}

	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}

	authzAction := authzkernel.ActionList
	if eventPath != "" {
		if strings.Contains(eventPath, "/") {
			apierr.NotFound(w, "Trigger event")
			return
		}
		authzAction = authzkernel.ActionRead
	}

	if !svc.d.AuthorizeTriggerEventAccess(w, r, projectID, authzAction) {
		return
	}

	if eventPath == "" {
		svc.ListTriggerEvents(w, r, projectID)
		return
	}
	svc.GetTriggerEvent(w, r, projectID, eventPath)
}

func (svc Service) ListTriggerEvents(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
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
				if svc.d.WebhookEndpointAccessDecision(ctx, projectID, authzkernel.ActionRead, ep) {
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
			apierr.ValidationError(w, fmt.Sprintf("invalid status %q (expected pending, processed, or failed)", status), nil)
			return
		}
	}

	var since *time.Time
	if sinceRaw := strings.TrimSpace(query.Get("since")); sinceRaw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, sinceRaw)
		if err != nil {
			apierr.ValidationError(w, "invalid since timestamp (expected RFC3339)", nil)
			return
		}
		utc := parsed.UTC()
		since = &utc
	}

	filter := store.TriggerEventFilter{
		ProjectID:          projectID,
		SourceKind:         sourceKind,
		ExcludeSourceKinds: trigger.HiddenStoredEventSourceKinds(),
		SourceID:           sourceID,
		Status:             status,
		Since:              since,
	}
	scope := ""
	if svc.isAgentCaller(ctx) {
		identity := svc.identityFromContext(ctx)
		if identity == nil || identity.ID() == "" {
			apierr.Unauthorized(w)
			return
		}
		filter.VisibleToAgentID = identity.ID()
		scope = "caller"
	}

	if sourceKind != "" {
		if policy, ok := trigger.LookupSourceKind(sourceKind); ok && policy.HideStoredEvents {
			apierr.WriteJSON(w, http.StatusOK, ListTriggerEventsResponse{
				Scope:      scope,
				Events:     []TriggerEventSummaryResponse{},
				TotalCount: 0,
				ServerTime: time.Now().UTC(),
			})
			return
		}
	}

	result, err := st.ListTriggerEvents(ctx, filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	apierr.WriteJSON(w, http.StatusOK, ListTriggerEventsResponse{
		Scope:      scope,
		Events:     buildTriggerEventSummaryResponses(result.Items),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}

func (svc Service) GetTriggerEvent(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}
	ctx := r.Context()
	ev, err := st.GetTriggerEvent(ctx, eventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "Trigger event")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if ev == nil || ev.ProjectID != projectID {
		apierr.NotFound(w, "Trigger event")
		return
	}
	if policy, ok := trigger.LookupSourceKind(ev.SourceKind); ok && policy.HideStoredEvents {
		apierr.NotFound(w, "Trigger event")
		return
	}
	if !svc.d.AuthorizeTriggerEventRow(w, r, projectID, authzkernel.ActionRead, ev) {
		return
	}

	payloadParam := strings.TrimSpace(r.URL.Query().Get("payload"))
	if payloadParam == "1" || strings.EqualFold(payloadParam, "true") {
		svc.StreamTriggerEventPayload(w, r, projectID, ev)
		return
	}

	detail := BuildTriggerEventDetailResponse(*ev)
	if svc.d.ExperimentEnabled(experiments.TriggerNoMatchTrace) && ev.NoMatchSummary != "" {
		detail.NoMatch = svc.buildTriggerEventNoMatch(ctx, st, projectID, ev)
	}

	apierr.WriteJSON(w, http.StatusOK, detail)
}

func (svc Service) buildTriggerEventNoMatch(ctx context.Context, st store.Store, projectID string, ev *store.TriggerEvent) *trigger.NoMatchSummary {
	var summary trigger.NoMatchSummary
	if err := json.Unmarshal([]byte(ev.NoMatchSummary), &summary); err != nil {
		svc.Logger().Warn("trigger: ignoring corrupt no_match_summary on event",
			"eventID", ev.ID, "projectID", projectID, "error", err)
		return nil
	}
	// HiddenCount is strictly read-side; never trust a stored value.
	summary.HiddenCount = 0
	if !svc.isAgentCaller(ctx) || len(summary.Candidates) == 0 {
		return &summary
	}

	visible := make([]trigger.NoMatchCandidate, 0, len(summary.Candidates))
	hidden := 0
	for _, cand := range summary.Candidates {
		if cand.TriggerID == "" {
			hidden++
			continue
		}
		tr, err := st.GetTrigger(ctx, cand.TriggerID)
		if err != nil || tr == nil || tr.ProjectID != projectID {
			hidden++
			continue
		}
		if svc.d.TriggerTargetReadDecision(ctx, projectID, tr) {
			visible = append(visible, cand)
		} else {
			hidden++
		}
	}
	summary.Candidates = visible
	summary.HiddenCount = hidden
	return &summary
}

// StreamTriggerEventPayload streams the raw JSON payload for ev under the
// caller's already-verified trigger.read + row-visibility authorization
// (Stage 2 §8, §9.2, S21). Overflow payloads are streamed directly from
// hub-private pkg/storage without ever issuing a signed URL.
func (svc Service) StreamTriggerEventPayload(w http.ResponseWriter, r *http.Request, projectID string, ev *store.TriggerEvent) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")

	if ev.PayloadRef != "" {
		if !trigger.IsValidOverflowPayloadPath(projectID, ev.PayloadRef) {
			apierr.InternalError(w)
			return
		}
		var stor storage.Storage
		if svc.d != nil {
			stor = svc.d.Storage()
		}
		if stor == nil {
			apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "trigger payload storage unavailable", nil)
			return
		}
		rc, obj, err := stor.Download(r.Context(), ev.PayloadRef)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				apierr.NotFound(w, "Trigger event payload")
				return
			}
			apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "trigger payload storage unavailable", nil)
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

// HandleTriggerFires routes requests under
// /api/v1/projects/{projectId}/trigger-fires (Stage 2 §9.2).
func (svc Service) HandleTriggerFires(w http.ResponseWriter, r *http.Request, projectID, firePath string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if !svc.d.ExperimentEnabled(experiments.Triggers) {
		apierr.NotFound(w, "route")
		return
	}
	identity := svc.identityFromContext(r.Context())
	if identity == nil {
		apierr.Unauthorized(w)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}
	if agentIdentity := svc.agentIdentityFromContext(r.Context()); agentIdentity != nil {
		if agentIdentity.ProjectID() != projectID {
			apierr.Forbidden(w)
			return
		}
	}

	if firePath != "" {
		apierr.NotFound(w, "Trigger fire")
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !svc.d.AuthorizeTriggerAccess(w, r, projectID, authzkernel.ActionList) {
		return
	}

	svc.ListTriggerFires(w, r, projectID)
}

func (svc Service) ListTriggerFires(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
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
				if svc.d.TriggerAccessDecision(ctx, projectID, authzkernel.ActionRead, tr) {
					resolved = tr.ID
				}
			}
			if resolved == "" {
				apierr.ValidationError(w, "unknown trigger", nil)
				return
			}
			triggerID = resolved
		}
	}

	eventID := strings.TrimSpace(query.Get("eventId"))
	if eventID != "" {
		if _, parseErr := uuid.Parse(eventID); parseErr != nil {
			apierr.ValidationError(w, "invalid eventId", nil)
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
			apierr.ValidationError(w, fmt.Sprintf("invalid status %q", status), nil)
			return
		}
	}

	var since *time.Time
	if sinceRaw := strings.TrimSpace(query.Get("since")); sinceRaw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, sinceRaw)
		if err != nil {
			apierr.ValidationError(w, "invalid since timestamp (expected RFC3339)", nil)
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
			apierr.Unauthorized(w)
			return
		}
		filter.VisibleToAgentID = identity.ID()
		scope = "caller"
	}

	result, err := st.ListTriggerFires(ctx, filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	apierr.WriteJSON(w, http.StatusOK, ListTriggerFiresResponse{
		Scope:      scope,
		Fires:      svc.BuildTriggerFireResponses(ctx, result.Items),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}
