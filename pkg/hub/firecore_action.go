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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// checkTriggerFireReplaySafety enforces Stage 2 §7.3 and P1c-1 security M1 for
// any trigger action that creates agents or runs commands (dispatch_agent, exec).
//
// It loads the webhook endpoint when ev.SourceKind == webhook, then checks
// trigger.FireReplaySafe(sourceKind, ep, ev.Attributes). Returns the loaded
// endpoint (nil for non-webhook sources) and a non-nil *FireRefusal when the
// event is not replay-safe. P8 (exec) adopts this same helper directly.
func (s *Server) checkTriggerFireReplaySafety(
	ctx context.Context,
	ev *hubfire.FireEvent,
) (*store.WebhookEndpoint, *FireRefusal, error) {
	if ev == nil {
		return nil, nil, nil
	}
	var ep *store.WebhookEndpoint
	if ev.SourceKind == store.TriggerSourceKindWebhook {
		loaded, err := s.store.GetWebhookEndpoint(ctx, ev.SourceID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return nil, &FireRefusal{Reason: trigger.FireReplayReasonSourceNotProtected}, nil
			}
			return nil, nil, fmt.Errorf("trigger fire replay safety: load webhook endpoint: %w", err)
		}
		ep = loaded
	}
	if reason := trigger.FireReplaySafe(ev.SourceKind, ep, ev.Attributes); reason != "" {
		return ep, &FireRefusal{Reason: reason}, nil
	}
	return ep, nil, nil
}

// FireAuthorized carries action-specific state resolved during Authorize so
// Fire never re-resolves authority or target lookup.
type FireAuthorized any

// isFirstFireAdmission reports whether req represents a fire's first admission
// rather than a retry of an already-admitted fire.
func isFirstFireAdmission(req hubfire.FireRequest) bool {
	if req.FireAttempts != nil {
		return *req.FireAttempts <= 1
	}
	return req.Attempts <= 1
}

// triggerMaxEventAge returns the effective maximum event age for a trigger.
// Zero/absent uses firepayload.ScheduledExecMaxWindow (10m); explicit values
// are clamped to [store.MinTriggerEventAgeSeconds, store.MaxTriggerEventAgeSeconds].
func triggerMaxEventAge(maxEventAgeSeconds int) time.Duration {
	if maxEventAgeSeconds <= 0 {
		return firepayload.ScheduledExecMaxWindow
	}
	if maxEventAgeSeconds < store.MinTriggerEventAgeSeconds {
		maxEventAgeSeconds = store.MinTriggerEventAgeSeconds
	}
	if maxEventAgeSeconds > store.MaxTriggerEventAgeSeconds {
		maxEventAgeSeconds = store.MaxTriggerEventAgeSeconds
	}
	return time.Duration(maxEventAgeSeconds) * time.Second
}

// triggerEventTooOld reports whether ev.ReceivedAt is older than the trigger's
// effective maximum event age at now. Clock is ev.ReceivedAt only (hub-assigned
// at ingress; never OccurredAt or provider attributes).
//
// Invariant: trigger-routed fire events always carry a non-zero hub-stamped
// ReceivedAt copied from the stored TriggerEvent (triggerevent.received_at is
// NOT NULL in pkg/ent/schema/triggerevent.go, CreateTriggerEvent stamps
// time.Now().UTC() when zero in pkg/store/entadapter/trigger_store.go, and
// Dispatcher.HandleItem populates ev.ReceivedAt via FireEventFromStored and the
// per-fire FireEvent in pkg/hub/trigger/dispatcher.go). A nil event or zero
// ReceivedAt returns tooOld=false so synthetic non-trigger callers without a
// stored event are not falsely skipped.
func triggerEventTooOld(maxEventAgeSeconds int, ev *hubfire.FireEvent, now time.Time) (maxAge time.Duration, tooOld bool) {
	override := maxEventAgeSeconds
	if override <= 0 && ev != nil && ev.Trigger != nil && ev.Trigger.MaxEventAgeSeconds > 0 {
		override = ev.Trigger.MaxEventAgeSeconds
	}
	maxAge = triggerMaxEventAge(override)
	if ev == nil || ev.ReceivedAt.IsZero() {
		return maxAge, false
	}
	return maxAge, now.Sub(ev.ReceivedAt) > maxAge
}

// FireRefusal represents an authorization or standing refusal of a fire. The
// generic Reason is persisted on the fire record; detailed causes are logged
// by Authorize. Cause, when non-nil, carries the wrapped internal error for
// direct caller inspection without widening FireOutcome.Error. When Skip is
// true, the fire core records FireStatusSkipped instead of FireStatusRefused.
type FireRefusal struct {
	Reason string
	Cause  error
	Skip   bool
}

// FireAction defines one deferred action type handled by the fire core. Name
// avoids colliding with package hub's authz Action vocabulary type.
type FireAction interface {
	Type() string
	// Validate parses and bounds payload at authoring time and resolves any
	// target within projectID, returning the normalized payload to store.
	Validate(ctx context.Context, caller Identity, projectID string, payload string) (normalized string, err error)
	// Permission returns the base project permission checked by
	// resolveRecordedAuthority (agent.message, agent.create, agent.attach).
	Permission() string
	// Authorize checks frozen ceiling, live authorization for identity, and
	// standing. A denial returns a non-nil *FireRefusal (not an error).
	Authorize(ctx context.Context, req hubfire.FireRequest, auth FireAuthority, identity Identity) (FireAuthorized, *FireRefusal, error)
	// Fire executes the authorized action.
	Fire(ctx context.Context, req hubfire.FireRequest, a FireAuthorized) (hubfire.FireOutcome, error)
	// Detaches reports, before the fire, whether the schedule adapter must
	// detach: recurring -> firing status + AdvanceScheduleNextRun + tracked
	// run; one-shot -> oneShotFireScope + firing claim. It says nothing about
	// who persists the outcome, which is reported independently by
	// FireOutcome.Detached.
	Detaches(req hubfire.FireRequest) bool
}

// FirePayloadValidator is an optional capability implemented by FireActions
// that validate stored JSON payloads at fire time before recorded-authority
// resolution.
type FirePayloadValidator interface {
	ValidatePayload(req hubfire.FireRequest) error
}

// FireDeliveryGateOwner is an optional capability implemented by FireActions
// that invoke req.BeforeDelivery internally (after action-specific offline or
// waiting checks and immediately before their first irreversible delivery
// effect, ptone/scion#10607). Actions that do not implement this interface (or
// return false) have req.BeforeDelivery invoked by the core right before Fire.
type FireDeliveryGateOwner interface {
	OwnsBeforeDelivery() bool
}

// FireErrorSanitizer is an optional capability implemented by FireActions that
// supply their own allowlisted generic failure reasons and fallback text for
// trigger_fires.error sanitization so provider-specific strings stay out of the
// generic fire core.
type FireErrorSanitizer interface {
	SanitizedReasons() (known []string, fallback string)
}

// FirePreFireGuarded is an optional capability implemented by FireActions that
// declare whether they are subject to trigger pre-fire replay/loop guards
// (stale-event refusal and PreFireRefuser checks).
type FirePreFireGuarded interface {
	SubjectToPreFireGuards() bool
}

// FirePreauthorizer is an optional capability implemented by FireActions that
// evaluate definition-kind guards, feature gates, or staleness windows after
// ValidatePayload and before recorded-authority resolution, returning either a
// *FireRefusal or a skip sentinel without evaluating authority. Retained after
// legacyAction removal because execAction relies on pre-authority experiment,
// staleness-window, and trigger-kind checks to preserve bit-identical skip/refusal
// semantics and audit ordering (2a review O6).
type FirePreauthorizer interface {
	Preauthorize(ctx context.Context, req hubfire.FireRequest) (*FireRefusal, error)
}

// FireAuthorityRefusalHandler is an optional capability implemented by
// FireActions that emit action-specific audit records and return their own
// generic refusal text when resolveRecordedAuthority denies a fire. Retained
// after legacyAction removal because execAction emits schedule.exec.refused
// audit records and records "exec refused" on authority denial (2a review O6).
type FireAuthorityRefusalHandler interface {
	OnAuthorityRefused(ctx context.Context, req hubfire.FireRequest, err error) string
}

type actionRegistry struct {
	mu      sync.RWMutex
	actions map[string]FireAction
}

func (r *actionRegistry) Register(a FireAction) {
	if a == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.actions == nil {
		r.actions = make(map[string]FireAction)
	}
	r.actions[a.Type()] = a
}

func (r *actionRegistry) Lookup(actionType string) (FireAction, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.actions[actionType]
	return a, ok
}

func (r *actionRegistry) Types() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.actions))
	for t := range r.actions {
		out = append(out, t)
	}
	return out
}

// RegisterAction registers a FireAction on the server's fire-core registry and
// propagates any declared pre-fire guard policy to trigger.RegisterActionPolicy.
func (s *Server) RegisterAction(a FireAction) {
	s.actions.Register(a)
	if a != nil {
		if g, ok := a.(FirePreFireGuarded); ok {
			trigger.RegisterActionPolicy(a.Type(), trigger.ActionPolicy{
				SubjectToPreFireGuards: g.SubjectToPreFireGuards(),
			})
		}
	}
}

// LookupAction returns the FireAction registered on s for actionType.
func (s *Server) LookupAction(actionType string) (FireAction, bool) {
	if s == nil {
		return nil, false
	}
	return s.actions.Lookup(actionType)
}

func unknownActionTypeError(actionType string) string {
	return "unknown action type: " + actionType
}

func fireAuthorityRefusalText(req hubfire.FireRequest, err error) string {
	if errors.Is(err, errScheduledAuthorityUnrecorded) {
		return errScheduledAuthorityUnrecorded.Error()
	}
	if req.ActionType == "message" {
		return errScheduledMessageRefused.Error()
	}
	if req.ActionType == "dispatch_agent" &&
		(req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule ||
			req.Authority.DefinitionKind == hubfire.DefinitionKindScheduledEvent) {
		return err.Error()
	}
	return req.ActionType + " refused"
}

func (s *Server) logFireAuthorityRefusal(req hubfire.FireRequest, permissionID string, err error) {
	var scheduleID string
	if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule {
		scheduleID = req.Authority.DefinitionID
	}
	msg := "deferred fire authority denied"
	if req.ActionType == "message" &&
		(req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule ||
			req.Authority.DefinitionKind == hubfire.DefinitionKindScheduledEvent) {
		msg = "Scheduler: scheduled message authority denied at fire time"
	}
	slog.Warn(msg,
		"actionType", req.ActionType,
		"permission", permissionID,
		"eventID", req.Authority.FireID,
		"scheduleID", scheduleID,
		"definitionKind", req.Authority.DefinitionKind,
		"definitionID", req.Authority.DefinitionID,
		"projectID", req.ProjectID,
		"authorization_revision", req.Authority.Attribution.AuthorizationRevision,
		"error", err)
}

// fireAction is the single source-neutral entry point that turns a FireRequest
// into a FireOutcome for both scheduler adapters and the trigger dispatcher.
func (s *Server) fireAction(ctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome {
	out, _, _ := s.fireActionWithError(ctx, req)
	return out
}

// fireActionWithError is fireAction plus the resolved FireAction and underlying
// Go error returned by action execution so callers such as serverTriggerCore.Fire
// can apply action-supplied FireErrorSanitizer rules and inspect typed errors
// without adding source-specific branches to the shared fire core.
func (s *Server) fireActionWithError(ctx context.Context, req hubfire.FireRequest) (hubfire.FireOutcome, FireAction, error) {
	action, ok := s.LookupAction(req.ActionType)
	if !ok {
		errText := unknownActionTypeError(req.ActionType)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  errText,
		}, nil, errors.New(errText)
	}
	out, err := s.fireActionWithRawError(ctx, req, action)
	return out, action, err
}

func (s *Server) fireActionWith(ctx context.Context, req hubfire.FireRequest, action FireAction) hubfire.FireOutcome {
	out, _ := s.fireActionWithRawError(ctx, req, action)
	return out
}

func (s *Server) fireActionWithRawError(ctx context.Context, req hubfire.FireRequest, action FireAction) (hubfire.FireOutcome, error) {
	if req.Executor.Kind != "" || req.Executor.ID != "" {
		ctx = ContextWithExecutor(ctx, req.Executor)
	}
	if pv, ok := action.(FirePayloadValidator); ok {
		if err := pv.ValidatePayload(req); err != nil {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  err.Error(),
			}, err
		}
	}
	if s == nil {
		err := errors.New("fire action: server not configured")
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  err.Error(),
		}, err
	}
	if pa, ok := action.(FirePreauthorizer); ok {
		refusal, err := pa.Preauthorize(ctx, req)
		if err != nil {
			if reason, skipped := asScheduledSkip(err); skipped {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusSkipped,
					Error:  reason,
				}, err
			}
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  err.Error(),
			}, err
		}
		if refusal != nil {
			if refusal.Skip {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusSkipped,
					Error:  refusal.Reason,
				}, nil
			}
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusRefused,
				Error:  refusal.Reason,
			}, scheduledKnownError(refusal.Reason)
		}
	}
	if req.Tracked == nil {
		req.Tracked = newScheduledFireTracker(s, req.Authority.FireID)
	} else if st, ok := req.Tracked.(*scheduledFireTracker); ok && st.srv == nil {
		st.srv = s
	}
	permissionID := action.Permission()
	auth, identity, err := s.resolveRecordedAuthority(ctx, req.Authority, req.ProjectID, permissionID)
	if err != nil {
		if handler, ok := action.(FireAuthorityRefusalHandler); ok {
			refusalText := handler.OnAuthorityRefused(ctx, req, err)
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusRefused,
				Error:  refusalText,
			}, scheduledKnownError(refusalText)
		}
		s.logFireAuthorityRefusal(req, permissionID, err)
		refusalText := fireAuthorityRefusalText(req, err)
		rawErr := scheduledKnownError(refusalText)
		if refusalText == err.Error() {
			rawErr = err
		}
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  refusalText,
		}, rawErr
	}
	authorized, refusal, err := action.Authorize(ctx, req, auth, identity)
	if err != nil {
		if reason, skipped := asScheduledSkip(err); skipped {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  reason,
			}, err
		}
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  err.Error(),
		}, err
	}
	if refusal != nil {
		if refusal.Skip {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  refusal.Reason,
			}, nil
		}
		rawErr := refusal.Cause
		if rawErr == nil {
			rawErr = scheduledKnownError(refusal.Reason)
		}
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  refusal.Reason,
		}, rawErr
	}
	if req.BeforeFire != nil {
		skipReason, bfErr := req.BeforeFire(ctx)
		if bfErr != nil {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  bfErr.Error(),
			}, bfErr
		}
		if skipReason != "" {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  skipReason,
			}, nil
		}
	}
	if req.BeforeDelivery != nil {
		ownsGate := false
		if g, ok := action.(FireDeliveryGateOwner); ok && g.OwnsBeforeDelivery() {
			ownsGate = true
		}
		if !ownsGate {
			// Q2 / #10607 rebase-carry (ptone/scion#10466): authority check
			// runs strictly BEFORE the BeforeDelivery marker write so a refused
			// fire never commits delivery_started_at.
			if refused, rErr := s.recheckActionSystemOneAuthority(ctx, nil, req); rErr != nil {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusFailed,
					Error:  rErr.Error(),
				}, rErr
			} else if refused {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusRefused,
					Error:  trigger.ErrFireRecordedAuthorityRefused,
				}, nil
			}
			if bdErr := req.BeforeDelivery(ctx); bdErr != nil {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusLeaseLost,
				}, nil
			}
		}
	}
	out, err := action.Fire(ctx, req, authorized)
	if err != nil {
		if reason, ok := asScheduledSkip(err); ok {
			return hubfire.FireOutcome{
				Status:      hubfire.FireStatusSkipped,
				Error:       reason,
				AfterRecord: out.AfterRecord,
				Detached:    out.Detached,
			}, err
		}
		return hubfire.FireOutcome{
			Status:      hubfire.FireStatusFailed,
			Error:       err.Error(),
			AfterRecord: out.AfterRecord,
			Detached:    out.Detached,
		}, err
	}
	if out.Status == "" {
		out.Status = hubfire.FireStatusFired
	}
	return out, nil
}

// fireActionPreviewResult carries the dry-run validation and recorded-authority
// outcome from previewFireAction without invoking action.Fire or emitting
// fire-refusal audit records.
type fireActionPreviewResult struct {
	Validate  string // "ok" | "failed"
	Authority string // "ok" | "refused" | "skipped"
	Note      string
}

// previewFireAction runs payload validation, optional preauthorization,
// recorded-authority resolution, and action.Authorize without executing
// action.Fire or emitting audit/log side effects. Kept in firecore_action.go
// so resolveRecordedAuthority stays strictly contained inside
// firecore_*/action_*.go.
func (s *Server) previewFireAction(ctx context.Context, req hubfire.FireRequest) fireActionPreviewResult {
	ctx = withDryRunPreview(ctx)
	if s == nil {
		return fireActionPreviewResult{
			Validate: "failed",
			Note:     "server not configured",
		}
	}
	action, ok := s.LookupAction(req.ActionType)
	if !ok {
		return fireActionPreviewResult{
			Validate:  "failed",
			Authority: "skipped",
			Note:      "unknown action type",
		}
	}

	if pv, ok := action.(FirePayloadValidator); ok {
		if err := pv.ValidatePayload(req); err != nil {
			return fireActionPreviewResult{
				Validate:  "failed",
				Authority: "skipped",
				Note:      "invalid action payload",
			}
		}
	}

	if pa, ok := action.(FirePreauthorizer); ok {
		refusal, err := pa.Preauthorize(ctx, req)
		if err != nil {
			if reason, skipped := asScheduledSkip(err); skipped {
				return fireActionPreviewResult{
					Validate:  "ok",
					Authority: "skipped",
					Note:      reason,
				}
			}
			return fireActionPreviewResult{
				Validate:  "failed",
				Authority: "skipped",
				Note:      "preauthorization check failed",
			}
		}
		if refusal != nil {
			authority := "refused"
			if refusal.Skip {
				authority = "skipped"
			}
			return fireActionPreviewResult{
				Validate:  "ok",
				Authority: authority,
				Note:      refusal.Reason,
			}
		}
	}

	auth, identity, err := s.resolveRecordedAuthority(ctx, req.Authority, req.ProjectID, action.Permission())
	if err != nil {
		return fireActionPreviewResult{
			Validate:  "ok",
			Authority: "refused",
			Note:      fireAuthorityRefusalText(req, err),
		}
	}

	_, refusal, err := action.Authorize(ctx, req, auth, identity)
	if err != nil {
		if reason, skipped := asScheduledSkip(err); skipped {
			return fireActionPreviewResult{
				Validate:  "ok",
				Authority: "ok",
				Note:      reason,
			}
		}
		return fireActionPreviewResult{
			Validate:  "ok",
			Authority: "refused",
			Note:      "authority check failed",
		}
	}
	if refusal != nil {
		authority := "refused"
		if refusal.Skip {
			authority = "skipped"
		}
		return fireActionPreviewResult{
			Validate:  "ok",
			Authority: authority,
			Note:      refusal.Reason,
		}
	}

	return fireActionPreviewResult{
		Validate:  "ok",
		Authority: "ok",
	}
}
