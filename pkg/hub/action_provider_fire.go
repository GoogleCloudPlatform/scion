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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
)

// providerFireAction adapts any registered source.ProviderAction into a
// dispatcher FireAction. It owns template-slot validation/rendering,
// authorization (frozen ceiling, live permission check, standing, and refusal
// of agent principals), rate limiting, Target construction from stored rows,
// content-free audit emission, and provider-action post counters so provider
// implementations stay thin and bodies are never logged.
type providerFireAction struct {
	srv                    *Server
	action                 source.ProviderAction
	sourceKind             string
	permission             string
	resourceType           string
	authzAction            Action
	templateSlot           string
	subjectToPreFireGuards bool
	sanitizedReasons       []string
	sanitizedFallback      string

	// Provider hooks supplied at registration time.
	sourceEnabled       func(ctx context.Context) bool
	validateProject     func(ctx context.Context, project *store.Project) error
	extractBodySlot     func(rawPayload string) (body string, untrustedVars []string, err error)
	replaceRenderedBody func(rawPayload, renderedBody string) (string, error)
	wrapPayloadErr      func(err error) error
	validateEventTarget func(ev *hubfire.FireEvent, rawPayload string) error
	resolveTarget       func(ctx context.Context, project *store.Project) (source.Target, error)
	minter              func() source.IdentityMinter
	allowRate           func(projectID string) error
	isRateLimited       func(err error) bool
	rateLimitedReason   string
	emitAudit           func(ctx context.Context, req hubfire.FireRequest, res source.ActionFireResult)
}

var (
	_ FireAction           = (*providerFireAction)(nil)
	_ FirePayloadValidator = (*providerFireAction)(nil)
	_ FirePreauthorizer    = (*providerFireAction)(nil)
	_ FireErrorSanitizer   = (*providerFireAction)(nil)
	_ FirePreFireGuarded   = (*providerFireAction)(nil)
)

type providerFireAuthorized struct {
	rawPayload    string
	tmpl          *triggertemplate.Template
	untrustedVars []string
	project       *store.Project
	auth          FireAuthority
}

func (a *providerFireAction) Type() string {
	if a == nil || a.action == nil {
		return ""
	}
	return a.action.Kind()
}

func (a *providerFireAction) Permission() string {
	if a == nil {
		return ""
	}
	return a.permission
}

func (a *providerFireAction) Detaches(_ hubfire.FireRequest) bool {
	return false
}

func (a *providerFireAction) SubjectToPreFireGuards() bool {
	if a == nil {
		return false
	}
	return a.subjectToPreFireGuards
}

func (a *providerFireAction) SanitizedReasons() ([]string, string) {
	if a == nil {
		return nil, "fire failed"
	}
	return a.sanitizedReasons, a.sanitizedFallback
}

func (a *providerFireAction) validateSlotAndAction(ctx context.Context, projectID, rawPayload string) (string, *triggertemplate.Template, []string, error) {
	if a == nil || a.action == nil {
		return "", nil, nil, errors.New("provider action: not configured")
	}
	normalized, err := a.action.Validate(ctx, source.ActionValidateRequest{
		ProjectID: projectID,
		Payload:   rawPayload,
	})
	if err != nil {
		if a.wrapPayloadErr != nil {
			return "", nil, nil, a.wrapPayloadErr(err)
		}
		return "", nil, nil, err
	}
	if a.extractBodySlot == nil || a.templateSlot == "" {
		return normalized, nil, nil, nil
	}
	body, untrustedVars, err := a.extractBodySlot(normalized)
	if err != nil {
		if a.wrapPayloadErr != nil {
			return "", nil, nil, a.wrapPayloadErr(err)
		}
		return "", nil, nil, err
	}
	tmpl, err := triggertemplate.ValidateSlot(body, a.templateSlot, untrustedVars)
	if err != nil {
		if a.wrapPayloadErr != nil {
			return "", nil, nil, a.wrapPayloadErr(err)
		}
		return "", nil, nil, err
	}
	return normalized, tmpl, untrustedVars, nil
}

// Validate checks payload structure, template slots, and stored project readiness
// at authoring time.
func (a *providerFireAction) Validate(ctx context.Context, _ Identity, projectID string, payload string) (string, error) {
	if a == nil || a.srv == nil || a.action == nil {
		return "", errors.New("provider action: server not configured")
	}
	normalized, _, _, err := a.validateSlotAndAction(ctx, projectID, payload)
	if err != nil {
		return "", err
	}
	project, err := a.srv.store.GetProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	if a.validateProject != nil {
		if err := a.validateProject(ctx, project); err != nil {
			return "", err
		}
	}
	return normalized, nil
}

// ValidatePayload checks stored payload structure, template slots, and source kind
// before recorded-authority resolution.
func (a *providerFireAction) ValidatePayload(req hubfire.FireRequest) error {
	if _, _, _, err := a.validateSlotAndAction(context.Background(), req.ProjectID, req.Payload); err != nil {
		return err
	}
	if req.Event == nil || req.Event.SourceKind != a.sourceKind {
		err := fmt.Errorf("%s requires a %s trigger event", a.Type(), a.sourceKind)
		if a.wrapPayloadErr != nil {
			return a.wrapPayloadErr(err)
		}
		return err
	}
	return nil
}

// Preauthorize enforces the trigger definition kind, source kind experiment gate,
// stale-event refusal, and generic PreFireRefuser checks.
func (a *providerFireAction) Preauthorize(ctx context.Context, req hubfire.FireRequest) (*FireRefusal, error) {
	refusedText := a.Type() + " refused"
	if req.Authority.DefinitionKind != hubfire.DefinitionKindTrigger {
		return &FireRefusal{Reason: refusedText}, nil
	}
	if a == nil || a.srv == nil || (a.sourceEnabled != nil && !a.sourceEnabled(ctx)) {
		return &FireRefusal{Reason: refusedText}, nil
	}
	if req.Event != nil && req.Event.Attributes["stale"] == "true" {
		return &FireRefusal{Reason: "stale event"}, nil
	}
	act := store.TriggerAction{Type: a.Type(), Payload: req.Payload}
	if a.subjectToPreFireGuards && !trigger.ActionSubjectToPreFireGuards(act) {
		return &FireRefusal{Reason: refusedText}, nil
	}
	if reason, _, refused := a.srv.preFireRefusal(ctx, req.Authority.DefinitionID, act, req.Event, isFirstFireAdmission(req)); refused {
		return &FireRefusal{Reason: reason}, nil
	}
	return nil, nil
}

// authorizeProviderFire verifies the frozen effect ceiling and live permission
// authorization for the recorded revision principal. Agent principals are refused.
func (s *Server) authorizeProviderFire(
	ctx context.Context,
	projectID string,
	actionKind string,
	permission string,
	resourceType string,
	authzAction Action,
	auth FireAuthority,
	identity Identity,
) error {
	if !EffectCeilingAllows(auth.Ceiling, permission, false) {
		return fmt.Errorf("frozen ceiling denies %s", permission)
	}
	if s.authzService == nil {
		return errors.New("authorization service is uninitialized")
	}

	switch auth.PrincipalKind {
	case store.DelegationPrincipalUser:
		userIdent, ok := identity.(UserIdentity)
		if !ok {
			return errors.New("invalid user identity")
		}
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource: Resource{
				Type:       resourceType,
				ID:         projectID,
				ParentType: "project",
				ParentID:   projectID,
			},
			Action:     authzAction,
			Permission: permission,
		})
		if !decision.Allowed {
			return fmt.Errorf("policy denied %s: %s", permission, decision.Reason)
		}
		return nil

	case store.DelegationPrincipalAgent:
		return fmt.Errorf("agent principals cannot execute %s triggers", actionKind)

	default:
		return fmt.Errorf("unsupported principal kind %q", auth.PrincipalKind)
	}
}

func (a *providerFireAction) authorizeProviderFire(
	ctx context.Context,
	projectID string,
	auth FireAuthority,
	identity Identity,
) error {
	return a.srv.authorizeProviderFire(
		ctx,
		projectID,
		a.Type(),
		a.permission,
		a.resourceType,
		a.authzAction,
		auth,
		identity,
	)
}

// Authorize checks frozen ceiling, live authorization, standing, and loads the
// stored project row for Target construction in Fire.
func (a *providerFireAction) Authorize(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
) (FireAuthorized, *FireRefusal, error) {
	if a == nil || a.srv == nil || a.action == nil {
		return nil, nil, errors.New("provider action: server not configured")
	}
	normalized, tmpl, untrustedVars, err := a.validateSlotAndAction(ctx, req.ProjectID, req.Payload)
	if err != nil {
		return nil, nil, err
	}
	refusedText := a.Type() + " refused"
	if authErr := a.authorizeProviderFire(ctx, req.ProjectID, auth, identity); authErr != nil {
		if !isDryRunPreview(ctx) {
			slog.WarnContext(ctx, "provider action fire refused at authorization",
				"action", a.Type(),
				"fire_id", req.Authority.FireID,
				"trigger_id", req.Authority.DefinitionID,
				"project_id", req.ProjectID,
				"principal_kind", auth.PrincipalKind,
				"principal_id", auth.PrincipalID,
				"authorization_revision", auth.Revision,
				"error", authErr)
		}
		return nil, &FireRefusal{Reason: refusedText}, nil
	}
	if err := a.srv.fireStanding(ctx, auth, nil); err != nil {
		return nil, &FireRefusal{Reason: refusedText}, nil
	}

	project, err := a.srv.store.GetProject(ctx, req.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return nil, &FireRefusal{Reason: refusedText}, nil
		}
		return nil, nil, fmt.Errorf("%s project lookup: %w", a.Type(), err)
	}
	return &providerFireAuthorized{
		rawPayload:    normalized,
		tmpl:          tmpl,
		untrustedVars: untrustedVars,
		project:       project,
		auth:          auth,
	}, nil, nil
}

// Fire renders template slots, enforces the per-project rate bucket, constructs
// Target strictly from stored rows (never from request input), invokes
// ProviderAction.Fire, emits post metrics, and records content-free audit.
// Comment bodies are never logged or audited.
func (a *providerFireAction) Fire(
	ctx context.Context,
	req hubfire.FireRequest,
	authorized FireAuthorized,
) (hubfire.FireOutcome, error) {
	if a == nil || a.srv == nil || a.action == nil {
		return hubfire.FireOutcome{}, errors.New("provider action: server not configured")
	}
	pa, ok := authorized.(*providerFireAuthorized)
	if !ok || pa == nil || pa.project == nil {
		return hubfire.FireOutcome{}, errors.New("provider action: missing authorized state")
	}
	kind := a.Type()
	fallback := a.sanitizedFallback
	if fallback == "" {
		fallback = "fire failed"
	}
	metrics := serverTriggerMetrics{srv: a.srv}

	if req.Event == nil {
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  "invalid " + kind + " payload",
		}, nil
	}

	// Validate the event target BEFORE spending a rate-bucket token so events
	// missing required target attributes never consume outbound budget.
	if a.validateEventTarget != nil {
		if targetErr := a.validateEventTarget(req.Event, pa.rawPayload); targetErr != nil {
			slog.WarnContext(ctx, "provider action fire missing event target",
				"action", kind,
				"fire_id", req.Authority.FireID,
				"trigger_id", req.Authority.DefinitionID,
				"project_id", req.ProjectID,
				"event_id", req.Event.ID,
				"error", targetErr)
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  fallback,
			}, nil
		}
	}

	// Render the body template slot if configured. Never log renderedBody.
	firePayload := pa.rawPayload
	if pa.tmpl != nil && a.replaceRenderedBody != nil {
		vars := buildProviderActionTemplateVars(req.Event, pa.project)
		renderedBody, _, renderErr := pa.tmpl.Render(vars, pa.untrustedVars)
		if renderErr != nil {
			slog.WarnContext(ctx, "provider action template render failed",
				"action", kind,
				"fire_id", req.Authority.FireID,
				"trigger_id", req.Authority.DefinitionID,
				"project_id", req.ProjectID,
				"event_id", req.Event.ID,
				"error", renderErr)
			if isPayloadOutOfLineRenderErr(renderErr) {
				metrics.RecordProviderActionPost(kind, ProviderActionPostStatusRefused)
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusRefused,
					Error:  triggertemplate.ErrPayloadOutOfLine.Error(),
				}, nil
			}
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  fallback,
			}, nil
		}
		replaced, repErr := a.replaceRenderedBody(pa.rawPayload, renderedBody)
		if repErr != nil {
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  fallback,
			}, nil
		}
		firePayload = replaced
	}

	// Q2 binding action-time M1/D2 re-check (ptone/scion#10466): run BEFORE
	// consuming a per-project outbound rate token (N3) and before any outbound
	// provider send or token minting. Transient lookup errors return an error
	// so the queue retries (O2); terminal denials record FireStatusRefused.
	if refused, rErr := a.srv.recheckActionSystemOneAuthority(ctx, nil, req); rErr != nil {
		return hubfire.FireOutcome{}, rErr
	} else if refused {
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusRefused)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  trigger.ErrFireRecordedAuthorityRefused,
		}, nil
	}

	// Per-project outbound rate bucket.
	if a.allowRate != nil {
		if err := a.allowRate(pa.project.ID); err != nil {
			if a.isRateLimited != nil && a.isRateLimited(err) {
				metrics.RecordProviderActionPost(kind, ProviderActionPostStatusRateLimited)
				reason := a.rateLimitedReason
				if reason == "" {
					reason = "rate limited"
				}
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusSkipped,
					Error:  reason,
				}, nil
			}
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  fallback,
			}, nil
		}
	}

	// Build Target strictly from stored project rows (carry #7).
	if a.resolveTarget == nil || a.minter == nil {
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  fallback,
		}, nil
	}
	target, err := a.resolveTarget(ctx, pa.project)
	if err != nil {
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusRefused)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  kind + " refused",
		}, nil
	}

	attempts := req.Attempts
	if attempts <= 0 {
		attempts = 1
	}

	res, fireErr := a.action.Fire(ctx, source.ActionFireRequest{
		ProjectID: req.ProjectID,
		TriggerID: req.Authority.DefinitionID,
		FireID:    req.Authority.FireID,
		Payload:   firePayload,
		Event:     fireEventToSourceEvent(req.Event),
		Target:    target,
		Attempts:  attempts,
		Minter:    a.minter(),
	})
	if fireErr != nil {
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  fallback,
		}, nil
	}

	switch res.Status {
	case "fired":
		if res.Deduplicated {
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusDeduplicated)
		} else {
			metrics.RecordProviderActionPost(kind, ProviderActionPostStatusPosted)
		}
		if a.emitAudit != nil {
			a.emitAudit(ctx, req, res)
		}
		return hubfire.FireOutcome{
			Status:    hubfire.FireStatusFired,
			ResultRef: res.ResultRef,
		}, nil
	case "refused":
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusRefused)
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusRefused,
			Error:  res.Error,
		}, nil
	default:
		metrics.RecordProviderActionPost(kind, ProviderActionPostStatusFailed)
		errText := res.Error
		if errText == "" {
			errText = fallback
		}
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  errText,
		}, nil
	}
}

func fireEventToSourceEvent(ev *hubfire.FireEvent) source.Event {
	if ev == nil {
		return source.Event{}
	}
	return source.Event{
		ID:           ev.ID,
		Handled:      true,
		SourceKind:   ev.SourceKind,
		SourceID:     ev.SourceID,
		Type:         ev.Type,
		Subject:      ev.Subject,
		OccurredAt:   ev.OccurredAt,
		ReceivedAt:   ev.ReceivedAt,
		Attributes:   ev.Attributes,
		Lists:        ev.Lists,
		Payload:      ev.Payload,
		PayloadBytes: ev.PayloadBytes,
	}
}

func buildProviderActionTemplateVars(ev *hubfire.FireEvent, project *store.Project) triggertemplate.Vars {
	fixed := make(triggertemplate.MapVars, 16+len(ev.Attributes))
	fixed["event.id"] = ev.ID
	fixed["event.source.kind"] = ev.SourceKind
	fixed["event.source.id"] = ev.SourceID
	if name := ev.Attributes["endpoint_name"]; name != "" {
		fixed["event.source.name"] = name
	} else {
		fixed["event.source.name"] = ev.SourceKind
	}
	if !ev.ReceivedAt.IsZero() {
		fixed["event.received_at"] = ev.ReceivedAt.UTC().Format(time.RFC3339)
	}
	fixed["event.type"] = ev.Type
	fixed["event.subject"] = ev.Subject
	if !ev.OccurredAt.IsZero() {
		fixed["event.occurred_at"] = ev.OccurredAt.UTC().Format(time.RFC3339)
	}
	if ev.Trigger != nil {
		fixed["trigger.id"] = ev.Trigger.ID
		fixed["trigger.name"] = ev.Trigger.Name
	}
	if project != nil {
		fixed["project.id"] = project.ID
		fixed["project.name"] = project.Name
	}
	for k, v := range ev.Attributes {
		fixed["event.attributes."+k] = v
	}

	if ev.PayloadRef != "" {
		return triggertemplate.ChainVars(fixed, payloadErrorVars{err: triggertemplate.ErrPayloadOutOfLine})
	}
	if len(ev.Payload) > 0 {
		if pv, err := triggertemplate.NewPayloadVars(ev.Payload); err == nil {
			return triggertemplate.ChainVars(fixed, pv)
		}
	}
	return fixed
}
