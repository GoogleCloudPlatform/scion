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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
)

// MaxSimulateRequestBodyBytes bounds the outer HTTP JSON body for
// POST /triggers/simulate so a full 64 KiB synthetic payload plus 8 KiB
// attributes and request envelope fits cleanly while oversized requests
// return 413 Request Entity Too Large (test-events-and-simulate-design §3.3, R3').
const MaxSimulateRequestBodyBytes = trigger.MaxPayloadBytes + trigger.MaxAttributesBytes + 16*1024

// SimulateTriggersRequest is the request body for
// POST /api/v1/projects/{projectId}/triggers/simulate (test-events-and-simulate-design §3.3).
// Exactly one of EventID (stored event) or Source (synthetic event) must be provided.
type SimulateTriggersRequest struct {
	EventID       string             `json:"eventId,omitempty"`
	Source        *TriggerSourceSpec `json:"source,omitempty"`
	Sample        string             `json:"sample,omitempty"`
	Type          string             `json:"type,omitempty"`
	Subject       string             `json:"subject,omitempty"`
	Attributes    map[string]string  `json:"attributes,omitempty"`
	Payload       json.RawMessage    `json:"payload,omitempty"`
	TriggerIDs    []string           `json:"triggerIds,omitempty"`
	IncludeValues *bool              `json:"includeValues,omitempty"`
}

// SimulateEventSummary describes the event evaluated by a simulate call.
// Subject and Attributes are omitted when includeValues is false.
type SimulateEventSummary struct {
	ID         string            `json:"id,omitempty"`
	Type       string            `json:"type"`
	Subject    string            `json:"subject,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Source     TriggerSourceSpec `json:"source"`
	Synthetic  bool              `json:"synthetic"`
	ReceivedAt *time.Time        `json:"receivedAt,omitempty"`
}

// SimulateTriggersResponse is the response body for
// POST /api/v1/projects/{projectId}/triggers/simulate (§3.3).
type SimulateTriggersResponse struct {
	Event        SimulateEventSummary     `json:"event"`
	Candidates   []trigger.CandidateTrace `json:"candidates"`
	Notes        []string                 `json:"notes,omitempty"`
	BudgetUsedMs int64                    `json:"budgetUsedMs"`
}

// SetTriggerSimulateAuditSink overrides the audit sink used for
// trigger.simulate records (primarily for tests). Passing nil restores the
// default SlogAuditSink.
func (svc Service) SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink) {
	if svc.d == nil {
		return
	}
	svc.d.SetTriggerSimulateAuditSink(sink)
}

func (svc Service) triggerSimulateAudit() trigger.SimulateAuditSink {
	if svc.d == nil {
		return trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
	}
	return svc.d.TriggerSimulateAudit()
}

const DefaultTriggerSimulateRateWindow = 250 * time.Millisecond

// SetTriggerSimulateRateWindow overrides the dry-run rate window for
// POST /triggers/simulate and POST /triggers/validate (test helper). Zero uses
// the 250ms default; a negative duration disables the cap for tests that issue
// rapid sequential calls against the same project.
func (svc Service) SetTriggerSimulateRateWindow(d time.Duration) {
	if svc.d == nil {
		return
	}
	svc.d.SetTriggerSimulateRateWindow(d)
}

// allowTriggerSimulate enforces the dry-run rate limit for simulate and
// validate: one request per 250 ms per (project, principal) plus a per-project
// fixed-window ceiling (10 requests per 250 ms) per replica. The principal ID
// comes strictly from the authenticated identity in ctx (user ID, agent ID, or
// UAT subject ID); an empty principal falls back to the project-only slot.
func (svc Service) allowTriggerSimulate(ctx context.Context, projectID string) bool {
	if svc.d == nil {
		return false
	}
	var principalID string
	if id := svc.identityFromContext(ctx); id != nil {
		principalID = id.ID()
	}
	return svc.d.AllowTriggerSimulate(projectID, principalID)
}

func (svc Service) allowTriggerSimulateSynthetic(ctx context.Context, projectID string) bool {
	if svc.d == nil {
		return false
	}
	var principalID string
	if id := svc.identityFromContext(ctx); id != nil {
		principalID = id.ID()
	}
	return svc.d.AllowTriggerSimulateSynthetic(projectID, principalID)
}

// SimulateTriggers handles POST /api/v1/projects/{projectId}/triggers/simulate.
//
// Security invariant (dry-run side-effect-free):
//   - Requires trigger.read on the project and read visibility on the event.
//   - Never inserts or updates trigger_events, never creates trigger_fires,
//     never writes or releases trigger_subject_claims, never enqueues
//     durablequeue items, never invokes Core.Fire, and never invokes System One
//     / IO dialects.
//   - Emits one content-free trigger.simulate audit record (IDs and counts only).
//   - includeValues defaults to true for users and false for agents.
func (svc Service) SimulateTriggers(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()

	var req SimulateTriggersRequest
	r.Body = http.MaxBytesReader(w, r.Body, MaxSimulateRequestBodyBytes)
	if err := apierr.ReadJSON(r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body exceeds maximum size", nil)
			return
		}
		apierr.WriteError(w, http.StatusBadRequest, "invalid_payload", "invalid JSON request body", nil)
		return
	}

	eventID := strings.TrimSpace(req.EventID)
	hasEventID := eventID != ""
	hasSource := req.Source != nil
	if hasEventID == hasSource {
		if !hasEventID {
			apierr.ValidationError(w, "either eventId or source is required", map[string]any{"field": "eventId"})
		} else {
			apierr.ValidationError(w, "eventId and source are mutually exclusive", map[string]any{"field": "source"})
		}
		return
	}

	if hasSource {
		if !svc.allowTriggerSimulateSynthetic(ctx, projectID) {
			w.Header().Set("Retry-After", "1")
			apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited,
				"synthetic trigger simulate rate limit exceeded (1 request per 250ms per project)", nil)
			return
		}
	} else {
		if !svc.allowTriggerSimulate(ctx, projectID) {
			w.Header().Set("Retry-After", "1")
			apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited,
				"trigger simulate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)", nil)
			return
		}
	}

	if len(req.TriggerIDs) > store.MaxTriggersPerProject {
		apierr.ValidationError(w, fmt.Sprintf("triggerIds exceeds maximum of %d", store.MaxTriggersPerProject), map[string]any{"field": "triggerIds"})
		return
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}
	roStore := dryrun.NewReadOnlyStore(st)

	// Default includeValues: true for users, false for agents (§3.3, §3.5).
	includeValues := svc.agentIdentityFromContext(ctx) == nil
	if req.IncludeValues != nil {
		includeValues = *req.IncludeValues
	}

	var (
		ev        *store.TriggerEvent
		fireEv    *hubfire.FireEvent
		synthetic bool
	)
	if hasSource {
		synthetic = true
		var ok bool
		ev, fireEv, ok = svc.synthesizeSimulateEvent(w, r, projectID, roStore, &req)
		if !ok {
			return
		}
	} else {
		var err error
		ev, err = roStore.GetTriggerEvent(ctx, eventID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				apierr.NotFound(w, "Trigger event")
				return
			}
			slog.ErrorContext(ctx, "trigger simulate: failed to load trigger event",
				"project_id", projectID, "event_id", eventID, "error", err)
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
		fireEv = trigger.FireEventFromStored(ev, nil)
	}

	candidates, ok := svc.loadSimulateCandidatesWithStore(w, r, roStore, projectID, ev, req.TriggerIDs)
	if !ok {
		return
	}

	evalRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:         fireEv,
		StoredEvent:   ev,
		Triggers:      candidates,
		Budget:        trigger.DefaultEventRuleBudget,
		CompileBudget: trigger.DefaultEventCompileBudget,
		Mode:          trigger.EvalDryRun,
		IncludeValues: includeValues,
	}, trigger.EvalDeps{
		Rules:                    svc.d.TriggerRules(),
		Store:                    roStore,
		SubjectClaims:            trigger.NewSubjectClaims(roStore, roStore, nil),
		Experiment:               svc.d.ExperimentEnabled,
		SourceAuthorizer:         DryRunSourceAuthorizer(svc),
		SourceEnricher:           DryRunSourceEnricher(svc),
		RecordedAuthorityChecker: DryRunRecordedAuthorityChecker(svc),
		PreFireRefuser:           svc.d.TriggerPreFireRefuser(),
		ActionPreviewer:          DryRunActionPreviewer(svc),
		LimitsPreviewer:          DryRunLimitsPreviewer(svc),
	})
	if err != nil {
		slog.WarnContext(ctx, "trigger simulate: evaluation failed",
			"project_id", projectID, "event_id", eventID, "synthetic", synthetic, "error", err)
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	var (
		notes          []string
		rulesChanged   bool
		s1NotEvalCount int
		ioNotEvalCount int
		matchedCount   int
	)
	for _, c := range evalRes.Candidates {
		if c.Outcome == trigger.CandidateOutcomeMatched {
			matchedCount++
		}
		if !synthetic && !rulesChanged && !ev.ReceivedAt.IsZero() {
			rulesAt := c.Trigger.CreatedAt
			if c.Trigger.RulesUpdatedAt != nil && !c.Trigger.RulesUpdatedAt.IsZero() {
				rulesAt = *c.Trigger.RulesUpdatedAt
			}
			if !rulesAt.IsZero() && rulesAt.After(ev.ReceivedAt) {
				rulesChanged = true
			}
		}
		for _, el := range c.Elements {
			if el.Class == triggerrule.MatchClassNotEvaluated {
				if el.Dialect == "system_one" {
					s1NotEvalCount++
				} else {
					ioNotEvalCount++
				}
			}
		}
	}
	if evalRes.SourceKindDisabled {
		notes = append(notes, "source kind is disabled; candidates not evaluated")
	}
	if rulesChanged {
		notes = append(notes, "rules changed since this event; trace reflects current rules")
	}
	if evalRes.EnrichmentStatus != "" {
		notes = append(notes, "enrichment: "+evalRes.EnrichmentStatus)
		if evalRes.EnrichmentStatus == trigger.EnrichmentStatusRun {
			notes = append(notes, "source enrichment run now, not as of the event")
		}
	}
	if s1NotEvalCount == 1 {
		notes = append(notes, "1 System One element not evaluated")
	} else if s1NotEvalCount > 1 {
		notes = append(notes, fmt.Sprintf("%d System One elements not evaluated", s1NotEvalCount))
	}
	if s1NotEvalCount > 0 {
		// D1 (instance allow-list) stays not_evaluated in dry run by design (J16e).
		notes = append(notes, "System One instance allow-list (D1) is not evaluated in dry run")
	}
	if ioNotEvalCount == 1 {
		notes = append(notes, "1 non-CEL element not evaluated")
	} else if ioNotEvalCount > 1 {
		notes = append(notes, fmt.Sprintf("%d non-CEL elements not evaluated", ioNotEvalCount))
	}

	evSummary := SimulateEventSummary{
		ID:   ev.ID,
		Type: ev.Type,
		Source: TriggerSourceSpec{
			Kind: ev.SourceKind,
			ID:   ev.SourceID,
		},
		Synthetic: synthetic,
	}
	if !synthetic && !ev.ReceivedAt.IsZero() {
		ts := ev.ReceivedAt.UTC()
		evSummary.ReceivedAt = &ts
	}
	if includeValues {
		if evalRes.EnrichedEvent != nil {
			evSummary.Subject = evalRes.EnrichedEvent.Subject
			evSummary.Attributes = evalRes.EnrichedEvent.Attributes
		} else {
			evSummary.Subject = ev.Subject
			evSummary.Attributes = ev.Attributes
		}
	}

	svc.triggerSimulateAudit().RecordSimulate(ctx, trigger.SimulateAuditRecord{
		ProjectID:      projectID,
		SourceKind:     ev.SourceKind,
		SourceID:       ev.SourceID,
		EventID:        ev.ID,
		Synthetic:      synthetic,
		CandidateCount: len(evalRes.Candidates),
		MatchedCount:   matchedCount,
	})

	resp := SimulateTriggersResponse{
		Event:        evSummary,
		Candidates:   evalRes.Candidates,
		Notes:        notes,
		BudgetUsedMs: evalRes.BudgetUsed.Milliseconds(),
	}
	if resp.Candidates == nil {
		resp.Candidates = []trigger.CandidateTrace{}
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (svc Service) synthesizeSimulateEvent(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	roStore store.Store,
	req *SimulateTriggersRequest,
) (*store.TriggerEvent, *hubfire.FireEvent, bool) {
	ctx := r.Context()

	// Enforce 64 KiB raw payload bound BEFORE any JSON parse or endpoint lookup (R3').
	rawPayload := bytes.TrimSpace(req.Payload)
	if len(rawPayload) > trigger.MaxPayloadBytes {
		apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest,
			fmt.Sprintf("payload exceeds maximum size of %d bytes", trigger.MaxPayloadBytes), nil)
		return nil, nil, false
	}
	if len(req.Attributes) > 0 {
		attrBytes, err := json.Marshal(req.Attributes)
		if err != nil || len(attrBytes) > trigger.MaxAttributesBytes {
			apierr.ValidationError(w, fmt.Sprintf("attributes exceed maximum size of %d bytes", trigger.MaxAttributesBytes),
				map[string]any{"field": "attributes"})
			return nil, nil, false
		}
	}

	srcKind := strings.TrimSpace(req.Source.Kind)
	srcID := strings.TrimSpace(req.Source.ID)

	var fireEv *hubfire.FireEvent
	if srcKind == store.TriggerSourceKindWebhook {
		if srcID == "" {
			apierr.ValidationError(w, "source.id is required for webhook simulate",
				map[string]any{"field": "source.id"})
			return nil, nil, false
		}

		var (
			ep  *store.WebhookEndpoint
			err error
		)
		if uuid.Validate(srcID) == nil {
			ep, err = roStore.GetWebhookEndpoint(ctx, srcID)
			if errors.Is(err, store.ErrNotFound) {
				ep, err = roStore.GetWebhookEndpointByName(ctx, projectID, srcID)
			}
		} else {
			ep, err = roStore.GetWebhookEndpointByName(ctx, projectID, srcID)
		}
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				apierr.NotFound(w, "Webhook endpoint")
				return nil, nil, false
			}
			apierr.WriteErrorFromErr(w, err, "")
			return nil, nil, false
		}
		if ep == nil || ep.ProjectID != projectID {
			apierr.NotFound(w, "Webhook endpoint")
			return nil, nil, false
		}
		if !svc.d.WebhookEndpointAccessDecision(ctx, projectID, authzkernel.ActionRead, ep) {
			apierr.Forbidden(w)
			return nil, nil, false
		}

		tester := trigger.WebhookTester{}
		inst := source.Instance{
			ProjectID:    ep.ProjectID,
			Kind:         store.TriggerSourceKindWebhook,
			ID:           ep.ID,
			Name:         ep.Name,
			MaxBodyBytes: ep.MaxBodyBytes,
			Config:       ep,
		}
		fireEv, err = tester.Synthesize(ctx, inst, source.Sample{
			Name:    req.Sample,
			Type:    req.Type,
			Subject: req.Subject,
			Payload: rawPayload,
		})
		if err != nil {
			switch {
			case errors.Is(err, trigger.ErrSimulatePayloadTooLarge):
				apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest,
					fmt.Sprintf("payload exceeds maximum size of %d bytes", trigger.MaxPayloadBytes), nil)
			case errors.Is(err, trigger.ErrSimulateInvalidPayload):
				apierr.WriteError(w, http.StatusBadRequest, "invalid_payload", "payload must be a valid JSON object", nil)
			case errors.Is(err, trigger.ErrSimulateInvalidType):
				apierr.ValidationError(w, "event type does not match allowed bounds or format", map[string]any{"field": "type"})
			case errors.Is(err, trigger.ErrSimulateInvalidSubject):
				apierr.ValidationError(w, "event subject does not match allowed bounds or format", map[string]any{"field": "subject"})
			case errors.Is(err, trigger.ErrSimulateUnknownSample):
				apierr.ValidationError(w, "unknown sample for endpoint", map[string]any{"field": "sample"})
			case errors.Is(err, trigger.ErrSimulateAttributesTooLarge):
				apierr.ValidationError(w, fmt.Sprintf("attributes exceed maximum size of %d bytes", trigger.MaxAttributesBytes),
					map[string]any{"field": "attributes"})
			default:
				apierr.ValidationError(w, "failed to synthesize webhook event", nil)
			}
			return nil, nil, false
		}
	} else {
		sourcePolicy, hasPolicy := trigger.LookupSourceKind(srcKind)
		if !hasPolicy {
			apierr.ValidationError(w, "unsupported synthetic simulate source.kind",
				map[string]any{"field": "source.kind"})
			return nil, nil, false
		}
		if !svc.d.SourceKindPolicyEnabled(ctx, sourcePolicy) {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeExperimentDisabled,
				sourcePolicy.ExperimentDisabledMessage(srcKind), nil)
			return nil, nil, false
		}
		var (
			simErr    *TriggerSimulateErrorView
			supported bool
			infraErr  error
		)
		fireEv, simErr, supported, infraErr = svc.d.SynthesizeTriggerSourceEvent(
			ctx, roStore, projectID, srcKind, srcID,
			source.Sample{
				Name:    req.Sample,
				Type:    req.Type,
				Subject: req.Subject,
				Payload: rawPayload,
			},
		)
		if !supported {
			apierr.ValidationError(w, "synthetic simulate is not supported for source.kind",
				map[string]any{"field": "source.kind"})
			return nil, nil, false
		}
		if infraErr != nil {
			apierr.WriteErrorFromErr(w, infraErr, "")
			return nil, nil, false
		}
		if simErr != nil {
			var details map[string]any
			if simErr.Field != "" {
				details = map[string]any{"field": simErr.Field}
			}
			apierr.WriteError(w, simErr.Status, simErr.Code, simErr.Message, details)
			return nil, nil, false
		}
	}

	if err := trigger.MergeSyntheticAttributes(fireEv, req.Attributes); err != nil {
		apierr.ValidationError(w, fmt.Sprintf("attributes exceed maximum size of %d bytes", trigger.MaxAttributesBytes),
			map[string]any{"field": "attributes"})
		return nil, nil, false
	}

	syntheticEv := &store.TriggerEvent{
		ProjectID:    projectID,
		SourceKind:   fireEv.SourceKind,
		SourceID:     fireEv.SourceID,
		Type:         fireEv.Type,
		Subject:      fireEv.Subject,
		OccurredAt:   fireEv.OccurredAt,
		Attributes:   fireEv.Attributes,
		Lists:        fireEv.Lists,
		Payload:      string(fireEv.Payload),
		PayloadBytes: fireEv.PayloadBytes,
	}
	return syntheticEv, fireEv, true
}

func (svc Service) LoadSimulateCandidates(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	ev *store.TriggerEvent,
	triggerIDs []string,
) ([]*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}
	return svc.loadSimulateCandidatesWithStore(w, r, dryrun.NewReadOnlyStore(st), projectID, ev, triggerIDs)
}

func (svc Service) loadSimulateCandidatesWithStore(
	w http.ResponseWriter,
	r *http.Request,
	roStore *dryrun.ReadOnlyStore,
	projectID string,
	ev *store.TriggerEvent,
	triggerIDs []string,
) ([]*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	if roStore == nil {
		apierr.InternalError(w)
		return nil, false
	}
	st := roStore
	ctx := r.Context()

	if len(triggerIDs) > 0 {
		seen := make(map[string]bool, len(triggerIDs))
		out := make([]*store.Trigger, 0, len(triggerIDs))
		for _, rawID := range triggerIDs {
			tid := strings.TrimSpace(rawID)
			if tid == "" || seen[tid] {
				continue
			}
			seen[tid] = true
			tr, err := roStore.GetTrigger(ctx, tid)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
					apierr.NotFound(w, "Trigger")
					return nil, false
				}
				apierr.WriteErrorFromErr(w, err, "")
				return nil, false
			}
			if tr.ProjectID != projectID {
				apierr.NotFound(w, "Trigger")
				return nil, false
			}
			if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
				return nil, false
			}
			out = append(out, tr)
		}
		return out, true
	}

	filter := store.TriggerFilter{
		ProjectID:  projectID,
		SourceKind: ev.SourceKind,
		Status:     store.TriggerStatusActive,
	}
	if policy, ok := trigger.LookupSourceKind(ev.SourceKind); ok && policy.MatchesAnySourceID {
		if ev.SourceID == "" {
			filter.SourceIDs = []string{""}
		} else {
			filter.SourceIDs = []string{"", ev.SourceID}
		}
	} else {
		filter.SourceID = ev.SourceID
	}

	var (
		all    []store.Trigger
		cursor string
	)
	for {
		res, err := st.ListTriggers(ctx, filter, store.ListOptions{
			Limit:  store.MaxTriggersPerProject,
			Cursor: cursor,
		})
		if err != nil {
			slog.ErrorContext(ctx, "trigger simulate: failed to list candidate triggers",
				"project_id", projectID, "event_id", ev.ID, "error", err)
			apierr.WriteErrorFromErr(w, err, "")
			return nil, false
		}
		all = append(all, res.Items...)
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}

	slices.SortFunc(all, func(a, b store.Trigger) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	isAgent := svc.agentIdentityFromContext(ctx) != nil
	out := make([]*store.Trigger, 0, len(all))
	for i := range all {
		tr := &all[i]
		if isAgent && !svc.d.TriggerAccessDecision(ctx, projectID, authzkernel.ActionRead, tr) {
			continue
		}
		out = append(out, tr)
	}
	return out, true
}

// DryRunSourceAuthorizer runs the registered per-kind SourceAuthorizer under
// withDryRunPreview(ctx) so dry-run simulate stays strictly read-only without
// updating provider status in the store.
type DryRunSourceAuthorizer struct {
	d Deps
}

func (a DryRunSourceAuthorizer) AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (bool, error) {
	if a.d == nil {
		return false, errors.New("trigger source authorizer unavailable")
	}
	return a.d.AuthorizeEventSource(authz.WithDryRunPreview(ctx), ev)
}

// DryRunSourceEnricher wraps Deps's enrichment seam with
// withDryRunPreview(ctx) so GitHub installation token minting never writes
// project.GitHubAppStatus or publishes project-updated events (R2, design rev 1.1 §9).
type DryRunSourceEnricher struct {
	d Deps
}

func (e DryRunSourceEnricher) NeedsEnrichment(ev *hubfire.FireEvent) bool {
	if e.d == nil {
		return false
	}
	return e.d.NeedsTriggerEventEnrichment(ev)
}

func (e DryRunSourceEnricher) Enrich(ctx context.Context, ev *hubfire.FireEvent) (map[string]string, map[string][]string, error) {
	if e.d == nil {
		return nil, nil, errors.New("github enrichment: hub unavailable")
	}
	return e.d.EnrichTriggerEvent(authz.WithDryRunPreview(ctx), ev)
}

// DryRunRecordedAuthorityChecker runs M1 recorded-authority verification for
// System One-bearing triggers under withDryRunPreview(ctx) so dry-run simulate
// matches live refusals while suppressing decision-audit emissions.
type DryRunRecordedAuthorityChecker struct {
	d Deps
}

func (c DryRunRecordedAuthorityChecker) CheckRecordedAuthority(ctx context.Context, tr *store.Trigger) (string, error) {
	if c.d == nil {
		return "", errors.New("trigger recorded authority checker unavailable")
	}
	return c.d.CheckTriggerRecordedAuthority(authz.WithDryRunPreview(ctx), tr)
}

// DryRunActionPreviewer validates each action and checks the trigger's recorded
// authority without firing, mutating state, or emitting fire audit records.
type DryRunActionPreviewer struct {
	d Deps
}

func (p DryRunActionPreviewer) PreviewAction(
	ctx context.Context,
	tr *store.Trigger,
	actionIdx int,
	act store.TriggerAction,
	ev *hubfire.FireEvent,
) trigger.CandidateActionTrace {
	evCopy := *ev
	evCopy.Trigger = &hubfire.FireTriggerRef{
		ID:                      tr.ID,
		Name:                    tr.Name,
		SubjectMode:             tr.SubjectMode,
		ActionIndex:             actionIdx,
		MaxFiresPerMinute:       tr.MaxFiresPerMinute,
		MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
		MaxEventAgeSeconds:      tr.MaxEventAgeSeconds,
	}
	req := hubfire.FireRequest{
		ProjectID: tr.ProjectID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
		},
		ActionType: act.Type,
		Payload:    act.Payload,
		Event:      &evCopy,
		FireAt:     ev.ReceivedAt,
	}

	var prev FireActionPreview
	if p.d == nil {
		prev = FireActionPreview{
			Validate: "failed",
			Note:     "server not configured",
		}
	} else {
		prev = p.d.PreviewFireAction(ctx, req)
	}
	note := prev.Note
	if note == "" && prev.Validate == trigger.ActionCheckOK && prev.Authority == trigger.ActionCheckOK {
		note = summarizeActionPreviewNote(act)
	}
	return trigger.CandidateActionTrace{
		Index:     actionIdx,
		Type:      act.Type,
		Validate:  prev.Validate,
		Authority: prev.Authority,
		Note:      note,
	}
}

// summarizeActionPreviewNote builds an action-kind-level description without
// exposing secrets or template bodies (test-events-and-simulate-design §3.1, §3.5).
func summarizeActionPreviewNote(act store.TriggerAction) string {
	switch act.Type {
	case store.TriggerActionDispatchAgent:
		var p struct {
			Template string `json:"template"`
		}
		_ = json.Unmarshal([]byte(act.Payload), &p)
		if p.Template != "" {
			return fmt.Sprintf("would create agent from template %s", p.Template)
		}
		return "would dispatch agent"
	case store.TriggerActionMessage:
		var p struct {
			AgentName string `json:"agentName"`
			AgentID   string `json:"agentId"`
		}
		_ = json.Unmarshal([]byte(act.Payload), &p)
		if p.AgentName != "" {
			return fmt.Sprintf("would message agent %s", p.AgentName)
		}
		if p.AgentID != "" {
			return fmt.Sprintf("would message agent %s", p.AgentID)
		}
		return "would send message"
	case store.TriggerActionGitHubComment:
		return "would post GitHub comment"
	case store.TriggerActionReact:
		return "would react to message"
	case store.TriggerActionExec:
		return "would execute command on agent"
	default:
		return fmt.Sprintf("would run %s", act.Type)
	}
}

// DryRunLimitsPreviewer checks rate and concurrency caps read-only without
// locking, recording rate decisions, or emitting notifications.
type DryRunLimitsPreviewer struct {
	d Deps
}

func (l DryRunLimitsPreviewer) PreviewLimits(
	ctx context.Context,
	tr *store.Trigger,
	actions []store.TriggerAction,
) *trigger.CandidateLimitsTrace {
	if l.d == nil || tr == nil {
		return nil
	}
	st := dryrun.NewReadOnlyStore(l.d.Store())
	if st == nil {
		return nil
	}
	out := &trigger.CandidateLimitsTrace{
		Rate: trigger.LimitPreviewOK,
	}

	if tr.MaxFiresPerMinute > 0 {
		maxPerMin := min(tr.MaxFiresPerMinute, store.MaxTriggerFiresPerMinute)
		since := time.Now().UTC().Add(-time.Minute)
		if recent, err := st.CountRecentTriggerFires(ctx, tr.ID, since, ""); err == nil && recent >= maxPerMin {
			out.Rate = trigger.LimitPreviewWouldSkip
		}
	}

	hasDispatch := trigger.ActionsHaveDispatchClass(actions)
	if hasDispatch {
		out.Concurrency = trigger.LimitPreviewOK
		maxConc := tr.MaxConcurrentDispatches
		if maxConc <= 0 {
			maxConc = store.DefaultTriggerMaxConcurrentDispatches
		}
		if maxConc > store.MaxTriggerConcurrentDispatches {
			maxConc = store.MaxTriggerConcurrentDispatches
		}
		if liveForTrigger, err := l.d.CountLiveAgentsMatching(ctx, store.AgentFilter{
			ProjectID: tr.ProjectID,
			Labels:    map[string]string{firepayload.TriggerLabelKeyTrigger: tr.ID},
		}); err == nil && liveForTrigger >= maxConc {
			out.Concurrency = trigger.LimitPreviewWouldSkip
		} else if liveInProject, err := l.d.CountLiveAgentsMatching(ctx, store.AgentFilter{
			ProjectID: tr.ProjectID,
			LabelKeys: []string{firepayload.TriggerLabelKeyTrigger},
		}); err == nil && liveInProject >= store.MaxLiveTriggerAgentsPerProject {
			out.Concurrency = trigger.LimitPreviewWouldSkip
		}
	}

	return out
}
