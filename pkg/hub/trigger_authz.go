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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	// agentTriggerEditAllowed mirrors agentScheduleEditAllowed: agent callers
	// may create, pause, resume, and delete triggers they hold, but do not
	// PATCH trigger definitions.
	agentTriggerEditAllowed = false

	// maxTriggerActionMessageBytes bounds the message template text stored on a
	// trigger's message action (§5.8).
	maxTriggerActionMessageBytes = 16 * 1024

	webhookEndpointNotFoundMessage = "webhook endpoint not found"

	mutationTypeWebhookEndpointCreate       = "webhook_endpoint_create"
	mutationTypeWebhookEndpointUpdate       = "webhook_endpoint_update"
	mutationTypeWebhookEndpointUnbind       = "webhook_endpoint_unbind"
	mutationTypeWebhookEndpointRotateSecret = "webhook_endpoint_rotate_secret"
	mutationTypeWebhookEndpointDelete       = "webhook_endpoint_delete"
	mutationTypeTriggerPause                = "trigger_pause"
	mutationTypeTriggerDelete               = "trigger_delete"

	// agentAuthoringFloorScope is the baseline agent scope required for trigger
	// and webhook-endpoint authoring routes and live agent-authored trigger
	// fires (Stage 2 §4.3, ptone/scion#8065). Pinned by
	// TestAgentAuthoringFloorScope_MatchesBaselineFloor in agentrole_test.go so
	// adding this scope to AgentRoleReadOnly fails a test rather than silently
	// reopening authoring.
	agentAuthoringFloorScope = ScopeAgentNotify

	agentAuthoringFloorForbiddenMessage = "Agent role must be baseline or higher to author triggers or webhook endpoints"
)

// requireAgentAuthoringFloor enforces the baseline agent floor (Stage 2 §4.3,
// ptone/scion#8065) for an agent identity. Non-agent identities are unaffected
// (returns nil). Agent identities lacking agentAuthoringFloorScope return an
// error so HTTP handlers write 403 and fire-time authorization refuses the fire.
func requireAgentAuthoringFloor(identity Identity) error {
	// Untyped nil means no agent identity (e.g. non-agent HTTP caller via
	// GetAgentIdentityFromContext); floor does not apply.
	if identity == nil {
		return nil
	}
	// Fail closed on a typed-nil concrete identity (e.g. (*agentIdentityWrapper)(nil))
	// so it never passes the floor or panics in HasScope (security Low-1).
	if isNilIdentity(identity) {
		return fmt.Errorf("%w: agent lacks baseline authoring floor (%s)", errScheduledAuthorityDenied, agentAuthoringFloorScope)
	}
	agentIdent, ok := identity.(AgentIdentity)
	if !ok {
		return nil
	}
	if !agentIdent.HasScope(agentAuthoringFloorScope) {
		return fmt.Errorf("%w: agent lacks baseline authoring floor (%s)", errScheduledAuthorityDenied, agentAuthoringFloorScope)
	}
	return nil
}

// checkAgentAuthoringFloor enforces requireAgentAuthoringFloor on HTTP routes
// that create or widen trigger/webhook-endpoint authority. User and UAT callers
// are unaffected (returns true). Below-baseline agents receive the hub's
// standard 403 forbidden response with an authoring-specific message.
func checkAgentAuthoringFloor(w http.ResponseWriter, r *http.Request) bool {
	if err := requireAgentAuthoringFloor(GetAgentIdentityFromContext(r.Context())); err != nil {
		writeForbidden(w, agentAuthoringFloorForbiddenMessage)
		return false
	}
	return true
}

func newWebhookEndpointAudit(ctx context.Context, mutationType, endpointID string) *store.MutationAuditRecord {
	record := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   permissions.ResourceWebhookEndpoint,
		TargetID:     endpointID,
		Timestamp:    time.Now(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	return record
}

func newTriggerAudit(ctx context.Context, mutationType, triggerID string) *store.MutationAuditRecord {
	record := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   permissions.ResourceTrigger,
		TargetID:     triggerID,
		Timestamp:    time.Now(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	return record
}

// triggerRevisionAuthorityCeiling resolves the caller's frozen effect ceiling
// and provenance for a trigger authoring write (create, dispatch-affecting
// PATCH, or resume), mirroring revisionAuthorityCeiling for schedules.
func (s *Server) triggerRevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, projectID string, action Action) (store.EffectCeiling, store.AuthorityProvenance, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if s.authzService == nil {
		slog.ErrorContext(ctx, "trigger authoring: no authorization service", "project_id", projectID)
		InternalError(w)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	ceiling, prov, err := s.authzService.SourceEffectCeiling(ctx, identity)
	if err != nil {
		cause, structural := ceilingDenyCauseForError(err)
		if !structural {
			slog.ErrorContext(ctx, "trigger authoring: effect ceiling lookup failed",
				"project_id", projectID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Unable to evaluate the credential's delegation ceiling; retry later", nil)
			return store.EffectCeiling{}, store.AuthorityProvenance{}, false
		}
		logAuthzDenial(r, identity, triggerResource(projectID), action,
			"effect ceiling denied: "+string(cause)+": "+err.Error())
		msg := ceilingSourceDenialMessage(cause)
		if cause == DenyCauseCeilingSourceNotAllowed {
			msg = "This credential kind cannot authorize trigger work"
		}
		writeForbiddenDenial(w, msg, DeniedByDelegationCeiling)
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	return ceiling, prov, true
}

// resolveDispatchAgentAuthoringCeiling returns the caller's effect ceiling and
// provenance for dispatch_agent authoring, reusing pre-resolved values when
// supplied by an HTTP handler and otherwise resolving them via
// authzService.sourceEffectCeiling so dispatchAgentAction.Validate is
// self-sufficient while keeping sourceEffectCeiling out of fire-core files.
func (s *Server) resolveDispatchAgentAuthoringCeiling(
	ctx context.Context,
	caller Identity,
	ceiling *store.EffectCeiling,
	prov *store.AuthorityProvenance,
) (store.EffectCeiling, store.AuthorityProvenance, error) {
	if ceiling != nil && prov != nil {
		return *ceiling, *prov, nil
	}
	if s.authzService == nil {
		return store.EffectCeiling{}, store.AuthorityProvenance{}, errors.New("dispatch_agent authoring: no authorization service")
	}
	c, p, err := s.authzService.SourceEffectCeiling(ctx, caller)
	if err != nil {
		cause, structural := ceilingDenyCauseForError(err)
		if !structural {
			return store.EffectCeiling{}, store.AuthorityProvenance{}, err
		}
		msg := ceilingSourceDenialMessage(cause)
		if cause == DenyCauseCeilingSourceNotAllowed {
			msg = "This credential kind cannot authorize trigger work"
		}
		return store.EffectCeiling{}, store.AuthorityProvenance{}, &dispatchAgentValidationError{
			status:   http.StatusForbidden,
			code:     ErrCodeForbidden,
			message:  msg,
			reason:   "effect ceiling denied: " + string(cause) + ": " + err.Error(),
			deniedBy: DeniedByDelegationCeiling,
		}
	}
	return c, p, nil
}

func writeWebhookEndpointNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, ErrCodeNotFound, webhookEndpointNotFoundMessage, nil)
}

func webhookEndpointResource(projectID string) Resource {
	return Resource{
		Type:       permissions.ResourceWebhookEndpoint,
		ParentType: permissions.ResourceProject,
		ParentID:   projectID,
	}
}

func triggerResource(projectID string) Resource {
	return Resource{
		Type:       permissions.ResourceTrigger,
		ParentType: permissions.ResourceProject,
		ParentID:   projectID,
	}
}

// webhookEndpointAccess is the outcome of webhookEndpointAccessDecision.
type webhookEndpointAccess struct {
	allowed         bool
	reason          string
	byPolicy        bool
	notOwnedByAgent bool
	boundNotOwner   bool
}

// webhookEndpointAccessDecision decides whether the identity in ctx may
// perform action on webhook endpoints in projectID (ep == nil for the
// project-level router gate, non-nil for a specific endpoint row).
//
// Security inventory (Stage 2 §4.1, §4.3, §4.4, §7.1, §11.2, §18 S18):
//   - Users/dev/federated_user: decided via webhook_endpoint.<action> (including
//     webhook_endpoint.send for hub_token ingress and webhook_endpoint.update
//     for PATCH/rotate). UATs must carry the matching scope and project/hub boundary.
//   - Agents: must be in good standing;
//   - ActionCreate / rotate-secret / non-disable ActionUpdate: additionally
//     gated on ScopeAgentNotify (baseline floor, Stage 2 §4.3, ptone/scion#8065)
//     in handleWebhookEndpoints / updateWebhookEndpoint; reads, DELETE, and
//     disable-only PATCH stay at project:read.
//   - ActionCreate / project-level gate (ep == nil): admitted for agents in
//     projectID (they become the endpoint owner).
//   - ActionSend (hub_token ingress): requires same project
//     (agent.ProjectID() == projectID — other projects' agents are ALWAYS
//     refused even when allowProjectAgents is true), ScopeAgentNotify
//     (project:agent:notify; present in baseline/full role ceilings, absent
//     from readonly/status-only tokens), AND either endpoint ownership,
//     bound-agent match (ep.BoundAgentID == agent.ID()), or
//     ep.AllowProjectAgents == true.
//   - Owner agent (ep.OwnerPrincipalKind == "agent" && ep.OwnerPrincipalID == agent.ID()):
//     admitted on ActionRead, ActionUpdate (non-binding fields), ActionDelete.
//     Binding mutation via PATCH is refused for all agent callers in
//     updateWebhookEndpoint (users only, §4.1).
//   - Bound non-owner agent (ep.BoundAgentID == agent.ID()): admitted ONLY for
//     ActionRead (and ActionSend above); update/rotate/delete are denied (403).
//   - Unrelated agents receive 404 (notOwnedByAgent) on read/update/delete so
//     endpoint IDs cannot be probed.
//   - All other identity types (broker, visitor, unknown): denied.
func (s *Server) webhookEndpointAccessDecision(ctx context.Context, projectID string, action Action, ep *store.WebhookEndpoint) webhookEndpointAccess {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return webhookEndpointAccess{reason: "no identity"}
	}
	switch identity.Type() {
	case "agent":
		if s.agentStanding(ctx, identity.ID()) != nil {
			return webhookEndpointAccess{reason: "agent not in good standing"}
		}
		if action == ActionSend {
			if ep == nil {
				return webhookEndpointAccess{reason: "webhook endpoint required for send"}
			}
			agentIdent, ok := identity.(AgentIdentity)
			if !ok || agentIdent.ProjectID() != projectID {
				return webhookEndpointAccess{reason: "agent does not belong to endpoint project"}
			}
			if !agentIdent.HasScope(ScopeAgentNotify) {
				return webhookEndpointAccess{reason: "missing required scope: " + string(ScopeAgentNotify)}
			}
			isOwner := ep.OwnerPrincipalKind == store.DelegationPrincipalAgent && ep.OwnerPrincipalID != "" && ep.OwnerPrincipalID == identity.ID()
			isBound := ep.BoundAgentID != "" && ep.BoundAgentID == identity.ID()
			if isOwner || isBound || ep.AllowProjectAgents {
				return webhookEndpointAccess{allowed: true}
			}
			return webhookEndpointAccess{reason: "agent is not authorized to send to this webhook endpoint"}
		}
		if ep == nil || action == ActionCreate {
			return webhookEndpointAccess{allowed: true}
		}
		isOwner := ep.OwnerPrincipalKind == store.DelegationPrincipalAgent &&
			ep.OwnerPrincipalID != "" &&
			ep.OwnerPrincipalID == identity.ID()
		if isOwner {
			return webhookEndpointAccess{allowed: true}
		}
		isBound := ep.BoundAgentID != "" && ep.BoundAgentID == identity.ID()
		if isBound {
			if action == ActionRead {
				return webhookEndpointAccess{allowed: true}
			}
			return webhookEndpointAccess{
				reason:        "bound agent may read but not modify this webhook endpoint",
				boundNotOwner: true,
			}
		}
		return webhookEndpointAccess{
			reason:          "agent does not own this webhook endpoint",
			notOwnedByAgent: true,
		}

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok {
			return webhookEndpointAccess{reason: "invalid user identity"}
		}
		if s.authzService == nil {
			return webhookEndpointAccess{reason: "authorization service is uninitialized"}
		}
		permissionID := "webhook_endpoint." + string(action)
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   webhookEndpointResource(projectID),
			Action:     action,
			Permission: permissionID,
		})
		if !decision.Allowed {
			return webhookEndpointAccess{reason: decision.Reason, byPolicy: true}
		}
		return webhookEndpointAccess{allowed: true}

	default:
		return webhookEndpointAccess{reason: "identity type may not access webhook endpoints"}
	}
}

func (s *Server) authorizeWebhookEndpointAccess(w http.ResponseWriter, r *http.Request, projectID string, action Action) bool {
	return s.authorizeWebhookEndpointRow(w, r, projectID, action, nil)
}

// authorizeWebhookEndpointRow decides action on one webhook endpoint row (nil
// for the project-level gate). When an agent addresses an endpoint owned by
// another principal, it writes 404 identical to a missing endpoint so endpoint
// IDs cannot be probed (§10.2).
func (s *Server) authorizeWebhookEndpointRow(w http.ResponseWriter, r *http.Request, projectID string, action Action, ep *store.WebhookEndpoint) bool {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return false
	}
	if ep != nil && identity.Type() != "agent" {
		return true
	}
	d := s.webhookEndpointAccessDecision(r.Context(), projectID, action, ep)
	if d.allowed {
		return true
	}
	logAuthzDenial(r, identity, webhookEndpointResource(projectID), action, d.reason)
	if d.notOwnedByAgent {
		writeWebhookEndpointNotFound(w)
	} else if d.boundNotOwner {
		writeForbidden(w, "Bound agents may read this webhook endpoint but cannot modify or delete it")
	} else if d.byPolicy {
		writeForbidden(w, "You don't have permission to access webhook endpoints in this project")
	} else {
		writeForbidden(w, "")
	}
	return false
}

// triggerRow wraps a Trigger's attribution for triggerAccessDecision.
type triggerRow struct {
	attribution store.InitiatorAttribution
	edit        bool
}

func triggerRowOf(tr *store.Trigger) *triggerRow {
	return &triggerRow{attribution: tr.InitiatorAttribution}
}

func triggerEditRowOf(tr *store.Trigger) *triggerRow {
	return &triggerRow{attribution: tr.InitiatorAttribution, edit: true}
}

// triggerAccess is the outcome of triggerAccessDecision.
type triggerAccess struct {
	allowed        bool
	reason         string
	byPolicy       bool
	notHeldByAgent bool
}

// triggerAccessDecision mirrors scheduledEventAccessDecision for triggers:
// users are decided via trigger.<action>; agents manage only rows whose
// current initiator principal is that agent, and do not PATCH definitions.
func (s *Server) triggerAccessDecision(ctx context.Context, projectID string, action Action, row *triggerRow) triggerAccess {
	return s.triggerAccessDecisionForIdentity(ctx, GetIdentityFromContext(ctx), projectID, action, row)
}

func (s *Server) triggerAccessDecisionForIdentity(ctx context.Context, identity Identity, projectID string, action Action, row *triggerRow) triggerAccess {
	if identity == nil {
		return triggerAccess{reason: "no identity"}
	}
	switch identity.Type() {
	case "agent":
		if row == nil || action == ActionCreate {
			return triggerAccess{allowed: true}
		}
		if row.edit && !agentTriggerEditAllowed {
			if !s.agentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.update") {
				return triggerAccess{reason: "agent callers do not edit trigger definitions"}
			}
		}
		if !s.agentHoldsScheduledRow(identity, row.attribution) {
			return triggerAccess{
				reason:         "agent does not hold authority for this trigger",
				notHeldByAgent: true,
			}
		}
		return triggerAccess{allowed: true}

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok {
			return triggerAccess{reason: "invalid user identity"}
		}
		if s.authzService == nil {
			return triggerAccess{reason: "authorization service is uninitialized"}
		}
		permissionID := "trigger." + string(action)
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   triggerResource(projectID),
			Action:     action,
			Permission: permissionID,
		})
		if !decision.Allowed {
			return triggerAccess{reason: decision.Reason, byPolicy: true}
		}
		return triggerAccess{allowed: true}

	default:
		return triggerAccess{reason: "identity type may not access triggers"}
	}
}

func (s *Server) authorizeTriggerAccess(w http.ResponseWriter, r *http.Request, projectID string, action Action) bool {
	return s.authorizeTriggerRow(w, r, projectID, action, nil)
}

func (s *Server) authorizeTriggerRow(w http.ResponseWriter, r *http.Request, projectID string, action Action, row *triggerRow) bool {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return false
	}
	if row != nil && identity.Type() != "agent" {
		return true
	}
	d := s.triggerAccessDecision(r.Context(), projectID, action, row)
	if d.allowed {
		return true
	}
	logAuthzDenial(r, identity, triggerResource(projectID), action, d.reason)
	if d.byPolicy {
		writeForbidden(w, "You don't have permission to access triggers in this project")
	} else if d.notHeldByAgent {
		writeForbidden(w, "Trigger is not visible to this agent (agent callers can only access triggers they hold)")
	} else {
		writeForbidden(w, "")
	}
	return false
}

// agentIsMessageTarget reports whether identity is an agent in the same
// project as tr and is the target of at least one stored "message" action on
// tr (matched by stored AgentID only, never AgentName or request input).
// Fails closed on nil inputs, empty IDs, cross-project rows, or decode errors.
func agentIsMessageTarget(identity Identity, tr *store.Trigger) bool {
	if identity == nil || tr == nil {
		return false
	}
	agentIdent, ok := identity.(AgentIdentity)
	if !ok {
		return false
	}
	callerID := agentIdent.ID()
	callerProjectID := agentIdent.ProjectID()
	if callerID == "" || callerProjectID == "" {
		return false
	}
	// Check same project FIRST before scanning stored actions.
	if tr.ProjectID == "" || tr.ProjectID != callerProjectID {
		return false
	}
	actions, err := triggerActions(*tr)
	if err != nil {
		return false
	}
	for _, act := range actions {
		if act.Type != store.TriggerActionMessage {
			continue
		}
		var payload MessageEventPayload
		if err := json.Unmarshal([]byte(act.Payload), &payload); err != nil {
			return false
		}
		if payload.AgentID != "" && payload.AgentID == callerID {
			return true
		}
	}
	return false
}

// triggerTargetReadDecision decides ActionRead on tr for GetTrigger and
// GetTriggerHistory. It runs the standard hold check first; only when that
// fails for an agent caller, and hub.triggers_target_agent_read is enabled, it
// admits the message-target agent read-only.
func (s *Server) triggerTargetReadDecision(ctx context.Context, projectID string, tr *store.Trigger) triggerAccess {
	var row *triggerRow
	if tr != nil {
		row = triggerRowOf(tr)
	}
	d := s.triggerAccessDecision(ctx, projectID, ActionRead, row)
	if d.allowed {
		return d
	}
	identity := GetIdentityFromContext(ctx)
	if identity != nil && identity.Type() == "agent" &&
		s.experimentEnabled(experiments.TriggersTargetAgentRead) &&
		tr != nil && tr.ProjectID == projectID &&
		agentIsMessageTarget(identity, tr) {
		return triggerAccess{allowed: true, reason: "message target read"}
	}
	return d
}

// authorizeTriggerTargetRead authorizes ActionRead on tr for GetTrigger and
// GetTriggerHistory, writing the denial response at most once.
func (s *Server) authorizeTriggerTargetRead(w http.ResponseWriter, r *http.Request, projectID string, tr *store.Trigger) bool {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return false
	}
	if tr != nil && identity.Type() != "agent" {
		return true
	}
	d := s.triggerTargetReadDecision(r.Context(), projectID, tr)
	if d.allowed {
		return true
	}
	logAuthzDenial(r, identity, triggerResource(projectID), ActionRead, d.reason)
	if d.byPolicy {
		writeForbidden(w, "You don't have permission to access triggers in this project")
	} else if d.notHeldByAgent {
		writeForbidden(w, "Trigger is not visible to this agent (agent callers can only access triggers they hold)")
	} else {
		writeForbidden(w, "")
	}
	return false
}

// resolveTriggerWebhookSource resolves source.id (by UUID or endpoint name in
// projectID) and checks webhookEndpointAccessDecision(..., ActionRead, ep) for
// the caller. Missing, cross-project, disabled, and unreadable/unowned
// endpoints all return the identical 404 "webhook endpoint not found" so
// endpoint IDs and names cannot be probed (§10.2).
func (s *Server) resolveTriggerWebhookSource(w http.ResponseWriter, r *http.Request, projectID, idOrName string) (*store.WebhookEndpoint, bool) {
	ctx := r.Context()
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		BadRequest(w, "source.id is required")
		return nil, false
	}

	var ep *store.WebhookEndpoint
	var err error
	if _, parseErr := uuid.Parse(idOrName); parseErr == nil {
		ep, err = s.store.GetWebhookEndpoint(ctx, idOrName)
		if errors.Is(err, store.ErrNotFound) || (err == nil && ep != nil && ep.ProjectID != projectID) {
			// Also fall back to name lookup in case an endpoint was named like a UUID.
			ep, err = s.store.GetWebhookEndpointByName(ctx, projectID, idOrName)
		}
	} else {
		ep, err = s.store.GetWebhookEndpointByName(ctx, projectID, idOrName)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.ErrorContext(ctx, "trigger source lookup failed", "project_id", projectID, "error", err)
		InternalError(w)
		return nil, false
	}
	if err != nil || ep == nil || ep.ProjectID != projectID || ep.Status != store.WebhookEndpointStatusActive {
		writeWebhookEndpointNotFound(w)
		return nil, false
	}

	d := s.webhookEndpointAccessDecision(ctx, projectID, ActionRead, ep)
	if !d.allowed {
		if identity := GetIdentityFromContext(ctx); identity != nil {
			logAuthzDenial(r, identity, webhookEndpointResource(projectID), ActionRead, "trigger source resolve: "+d.reason)
		}
		writeWebhookEndpointNotFound(w)
		return nil, false
	}
	return ep, true
}

// resolveTriggerMessageTarget validates a trigger message or notify-agent
// payload through messageAction.Validate and enforces the Stage 3 §8.1
// self-only targeting rule for agent callers on github triggers.
func (s *Server) resolveTriggerMessageTarget(
	w http.ResponseWriter,
	r *http.Request,
	identity Identity,
	projectID string,
	sourceKind string,
	payload MessageEventPayload,
	denialPrefix string,
) (string, MessageEventPayload, bool) {
	ctx := r.Context()
	var (
		raw []byte
		err error
	)
	if payload.UntrustedVars != nil && len(payload.UntrustedVars) == 0 {
		// Preserve an explicitly supplied empty untrustedVars ([]) distinct from
		// omitted (nil), since MessageEventPayload.UntrustedVars has omitempty.
		type explicitEmptyUntrusted struct {
			MessageEventPayload
			UntrustedVars []string `json:"untrustedVars"`
		}
		raw, err = json.Marshal(explicitEmptyUntrusted{
			MessageEventPayload: payload,
			UntrustedVars:       []string{},
		})
	} else {
		raw, err = json.Marshal(payload)
	}
	if err != nil {
		InternalError(w)
		return "", MessageEventPayload{}, false
	}

	action := &messageAction{srv: s}
	normalized, err := action.Validate(ctx, identity, projectID, string(raw))
	if err != nil {
		writeMessageAuthoringError(w, r, identity, err)
		return "", MessageEventPayload{}, false
	}

	var resolved MessageEventPayload
	if err := json.Unmarshal([]byte(normalized), &resolved); err != nil {
		InternalError(w)
		return "", MessageEventPayload{}, false
	}
	if policy, ok := trigger.LookupSourceKind(sourceKind); ok && policy.AgentCallerSelfTargetOnly && isAgentCaller(ctx) && resolved.AgentID != identity.ID() {
		logAuthzDenial(r, identity, Resource{
			Type:       permissions.ResourceAgent,
			ID:         resolved.AgentID,
			ParentType: permissions.ResourceProject,
			ParentID:   projectID,
		}, ActionMessage, denialPrefix+": agent caller may only target itself")
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			fmt.Sprintf("agent callers may only target themselves on %s triggers", sourceKind), nil)
		return "", MessageEventPayload{}, false
	}
	return normalized, resolved, true
}

// authorizeTriggerMessageAuthoring validates a Stage 1 message action spec
// through the shared HTTP-free target rule (messageAction.Validate), enforcing
// self-only targeting for agent callers on github triggers (Stage 3 §8.1),
// updating spec with the authoritative AgentID and display AgentName, and
// returning the canonical JSON action_payload.
func (s *Server) authorizeTriggerMessageAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	prevSourceKind string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
	prevPayload *DispatchAgentEventPayload,
	pairingMode dispatchActionPairingMode,
) (string, bool, dispatchRoleChangeCause, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return "", false, dispatchRoleCauseNone, false
	}

	var normalizedHistory *MessageHistorySpec
	if spec.History != nil {
		var hErr error
		normalizedHistory, hErr = validateMessageHistorySpec(spec.History, sourceKind)
		if hErr != nil {
			ValidationError(w, hErr.Error(), map[string]any{"field": "action.history"})
			return "", false, dispatchRoleCauseNone, false
		}
	}

	normalized, resolved, ok := s.resolveTriggerMessageTarget(w, r, identity, projectID, sourceKind, MessageEventPayload{
		AgentID:         spec.AgentID,
		AgentName:       spec.AgentName,
		Message:         spec.Message,
		Interrupt:       spec.Interrupt,
		Plain:           spec.Plain,
		Wake:            spec.Wake,
		Offline:         spec.Offline,
		QueueTTLSeconds: spec.QueueTTLSeconds,
		Template:        spec.Template,
		GithubToken:     spec.GithubToken,
		AgentRole:       spec.AgentRole,
		NoAuth:          spec.NoAuth,
		UntrustedVars:   spec.UntrustedVars,
		History:         normalizedHistory,
	}, "github trigger message authoring")
	if !ok {
		return "", false, dispatchRoleCauseNone, false
	}

	var roleChanged bool
	var roleChangeCause dispatchRoleChangeCause
	if resolved.Offline == MessageOfflineStart {
		if !trigger.SourceReplayProtected(sourceKind, ep) {
			writeError(w, http.StatusBadRequest, "source_not_replay_protected",
				"message triggers with offline \"start\" require a replay-protected source", nil)
			return "", false, dispatchRoleCauseNone, false
		}
		if resolved.GithubToken == "" {
			if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.Dispatch != nil && reg.Dispatch.DefaultCredentialModeOnAuthoring != "" {
				resolved.GithubToken = reg.Dispatch.DefaultCredentialModeOnAuthoring
			} else {
				resolved.GithubToken = DispatchAgentGitHubTokenUserPreferred
			}
		}
		// Never trust client-supplied AgentRoleSource (ptone/scion#10795 C5);
		// route role resolution through nextDispatchRole (the same single
		// writer used by dispatch_agent) so explicit-role cap violations return
		// 403 and stored provenance is preserved only via prevPayload.
		resolved.AgentRoleSource = ""
		roleInputJSON, mErr := json.Marshal(resolved)
		if mErr != nil {
			InternalError(w)
			return "", false, dispatchRoleCauseNone, false
		}
		var submitted DispatchAgentEventPayload
		if uErr := json.Unmarshal(roleInputJSON, &submitted); uErr != nil {
			InternalError(w)
			return "", false, dispatchRoleCauseNone, false
		}
		role, roleSource, changed, cause, authErr := s.nextDispatchRole(
			ctx, prevPayload, &submitted, pairingMode, prevSourceKind, sourceKind, identity, projectID, &ceiling, &prov,
		)
		if authErr != nil {
			var ve *dispatchAgentValidationError
			if errors.As(authErr, &ve) {
				if ve.status == http.StatusUnauthorized {
					Unauthorized(w)
					return "", false, dispatchRoleCauseNone, false
				}
				if ve.status == http.StatusForbidden && ve.reason != "" {
					logAuthzDenial(r, identity, agentCreateResource(projectID), ActionCreate, ve.reason)
				}
				if ve.deniedBy != "" {
					writeForbiddenDenialCause(w, ve.message, ve.deniedBy, ve.cause)
					return "", false, dispatchRoleCauseNone, false
				}
				writeError(w, ve.status, ve.code, ve.message, ve.details)
				return "", false, dispatchRoleCauseNone, false
			}
			InternalError(w)
			return "", false, dispatchRoleCauseNone, false
		}
		resolved.AgentRole = role
		resolved.AgentRoleSource = roleSource
		roleChanged = changed
		roleChangeCause = cause
		reencoded, mErr := json.Marshal(resolved)
		if mErr != nil {
			InternalError(w)
			return "", false, dispatchRoleCauseNone, false
		}
		normalized = string(reencoded)
	}

	spec.AgentID = resolved.AgentID
	spec.AgentName = resolved.AgentName
	spec.Offline = resolved.Offline
	spec.QueueTTLSeconds = resolved.QueueTTLSeconds
	spec.Template = resolved.Template
	spec.GithubToken = resolved.GithubToken
	spec.AgentRole = resolved.AgentRole
	spec.AgentRoleSource = resolved.AgentRoleSource
	spec.NoAuth = resolved.NoAuth
	spec.UntrustedVars = resolved.UntrustedVars
	spec.History = resolved.History
	return normalized, roleChanged, roleChangeCause, true
}

// authorizeTriggerNotifyAuthoring validates and authorizes a trigger's notify
// policy (Stage 2 §10): outcomes must be a subset of {failed, refused, expired,
// skipped} (defaulting to failed/refused/expired), userNotice defaults to true,
// and an optional agentId/agentName is validated through messageAction.Validate
// under the caller's live authority so an author who cannot message that agent
// cannot save, edit, or resume the rule.
func (s *Server) authorizeTriggerNotifyAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	sourceKind string,
	spec *TriggerNotifySpec,
) (*store.TriggerNotifyPolicy, bool) {
	if spec == nil {
		return nil, true
	}
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return nil, false
	}

	var normalizedOutcomes []string
	if len(spec.OnOutcomes) == 0 {
		normalizedOutcomes = []string{
			store.TriggerFireStatusFailed,
			store.TriggerFireStatusRefused,
			store.TriggerFireStatusExpired,
		}
	} else {
		seen := make(map[string]bool, len(spec.OnOutcomes))
		for _, raw := range spec.OnOutcomes {
			v := strings.TrimSpace(raw)
			switch v {
			case store.TriggerFireStatusFailed,
				store.TriggerFireStatusRefused,
				store.TriggerFireStatusExpired,
				store.TriggerFireStatusSkipped:
				if !seen[v] {
					seen[v] = true
					normalizedOutcomes = append(normalizedOutcomes, v)
				}
			default:
				ValidationError(w, fmt.Sprintf("invalid notify.onOutcomes value %q (supported: failed, refused, expired, skipped)", v), map[string]any{
					"field": "notify.onOutcomes",
				})
				return nil, false
			}
		}
	}

	userNotice := true
	if spec.UserNotice != nil {
		userNotice = *spec.UserNotice
	}

	agentID := strings.TrimSpace(spec.AgentID)
	agentName := strings.TrimSpace(spec.AgentName)
	if agentID != "" || agentName != "" {
		_, resolved, ok := s.resolveTriggerMessageTarget(w, r, identity, projectID, sourceKind, MessageEventPayload{
			AgentID:       agentID,
			AgentName:     agentName,
			Message:       "Trigger failure notification",
			Wake:          false,
			Plain:         false,
			UntrustedVars: []string{},
		}, "github trigger notify authoring")
		if !ok {
			return nil, false
		}
		agentID = resolved.AgentID
		agentName = resolved.AgentName
	}

	return &store.TriggerNotifyPolicy{
		OnOutcomes: normalizedOutcomes,
		UserNotice: &userNotice,
		AgentID:    agentID,
		AgentName:  agentName,
	}, true
}

// authorizeTriggerDispatchAgentAuthoring validates a Stage 2 dispatch_agent
// action spec for triggers (§5.1, §5.1a, §5.5, §7.3) through the single
// self-sufficient dispatchAgentAction.validateForAuthoring entry point
// (replay-protected source, github-source gate, payload/template/label checks,
// authorizeAgentCreateDecision incl. standing, role caps, CanDelegate, and the
// caller's UAT-hop effect ceiling).
func (s *Server) authorizeTriggerDispatchAgentAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	prevSourceKind string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
	prevPayload *DispatchAgentEventPayload,
	pairingMode dispatchActionPairingMode,
) (string, bool, dispatchRoleChangeCause, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return "", false, dispatchRoleCauseNone, false
	}
	if spec.History != nil {
		writeError(w, http.StatusBadRequest, "history_unsupported_for_action",
			"action.history is not supported for dispatch_agent actions: history requires the target agent to already be a conversation participant",
			map[string]any{"field": "action.history"})
		return "", false, dispatchRoleCauseNone, false
	}

	dispatchPayload := DispatchAgentEventPayload{
		AgentName:     spec.AgentName,
		NameConflict:  spec.NameConflict,
		Template:      spec.Template,
		Task:          spec.Task,
		Branch:        spec.Branch,
		Labels:        spec.Labels,
		Ephemeral:     spec.Ephemeral,
		GithubToken:   spec.GithubToken,
		AgentRole:     spec.AgentRole,
		ReuseMessage:  spec.ReuseMessage,
		AckComment:    spec.AckComment,
		UntrustedVars: spec.UntrustedVars,
		NoAuth:        spec.NoAuth,
	}
	var (
		raw []byte
		err error
	)
	if spec.UntrustedVars != nil {
		// Preserve an explicit empty slice ("untrustedVars": []) across the
		// JSON boundary so Validate distinguishes omitted from supplied-empty.
		raw, err = json.Marshal(struct {
			DispatchAgentEventPayload
			UntrustedVars []string `json:"untrustedVars"`
		}{
			DispatchAgentEventPayload: dispatchPayload,
			UntrustedVars:             spec.UntrustedVars,
		})
	} else {
		raw, err = json.Marshal(dispatchPayload)
	}
	if err != nil {
		InternalError(w)
		return "", false, dispatchRoleCauseNone, false
	}

	action := &dispatchAgentAction{srv: s}
	var roleChanged bool
	var roleChangeCause dispatchRoleChangeCause
	authCtx := withDispatchAgentAuthoringOpts(ctx, dispatchAgentAuthoringOpts{
		sourceKind:     sourceKind,
		prevSourceKind: prevSourceKind,
		endpoint:       ep,
		ceiling:        &ceiling,
		provenance:     &prov,
		prevPayload:    prevPayload,
		pairingMode:    pairingMode,
		outChanged:     &roleChanged,
		outCause:       &roleChangeCause,
	})
	normalized, err := action.Validate(authCtx, identity, projectID, string(raw))
	if err != nil {
		var ve *dispatchAgentValidationError
		if errors.As(err, &ve) {
			if ve.status == http.StatusUnauthorized {
				Unauthorized(w)
				return "", false, dispatchRoleCauseNone, false
			}
			if ve.status == http.StatusForbidden && ve.reason != "" {
				logAuthzDenial(r, identity, agentCreateResource(projectID), ActionCreate, ve.reason)
			}
			if ve.deniedBy != "" {
				writeForbiddenDenialCause(w, ve.message, ve.deniedBy, ve.cause)
				return "", false, dispatchRoleCauseNone, false
			}
			writeError(w, ve.status, ve.code, ve.message, ve.details)
			return "", false, dispatchRoleCauseNone, false
		}
		slog.ErrorContext(ctx, "trigger dispatch_agent authoring failed", "project_id", projectID, "error", err)
		InternalError(w)
		return "", false, dispatchRoleCauseNone, false
	}

	if spec.AckComment != nil {
		reg, ok := LookupTriggerSourceHub(sourceKind)
		if !ok || reg.AckComment == nil || reg.AckComment.AuthorizeAuthoring == nil {
			Forbidden(w)
			return "", false, dispatchRoleCauseNone, false
		}
		if !reg.AckComment.AuthorizeAuthoring(w, r, s, projectID) {
			return "", false, dispatchRoleCauseNone, false
		}
	}

	return normalized, roleChanged, roleChangeCause, true
}

// authorizeTriggerExecAuthoring validates a Stage 2 P8 exec trigger action
// (ptone/scion#8241):
//   - requires hub.exec_schedules and hub.conduit enabled;
//   - refuses subject mode "reuse";
//   - requires a replay-protected source (400 source_not_replay_protected);
//   - refuses any non-exec action fields and any "${" in command (400 templating_not_allowed_in_argv);
//   - checks caller's effect ceiling allows agent.attach;
//   - delegates target resolution, no-existence-oracle 404, live agent.attach,
//     managed-runtime 422, and authoring rate limit to authorizeScheduledExecAuthoringOpts
//     with checkQuota=false (trigger exec uses its own per-trigger caps, never
//     the exec-schedule quotas).
func (s *Server) authorizeTriggerExecAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	subjectMode string,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
) (string, string, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return "", "", false
	}
	if !s.execSchedulesEnabled() {
		writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
			"exec triggers require hub.exec_schedules and hub.conduit experiments to be enabled", nil)
		return "", "", false
	}
	if subjectMode == "reuse" {
		ValidationError(w, "subject mode reuse is not supported for exec triggers", nil)
		return "", "", false
	}
	if !trigger.SourceReplayProtected(sourceKind, ep) {
		writeError(w, http.StatusBadRequest, "source_not_replay_protected",
			"exec triggers require a replay-protected source", nil)
		return "", "", false
	}
	// Allow-list of TriggerActionSpec fields valid on exec triggers: zeroing
	// only the allowed fields must leave the rest of the struct empty so any
	// future field added to TriggerActionSpec is rejected by default.
	stripped := *spec
	stripped.Type = ""
	stripped.AgentID = ""
	stripped.AgentName = ""
	stripped.Command = nil
	stripped.TimeoutSeconds = 0
	stripped.ContextAttributes = nil
	if !reflect.ValueOf(stripped).IsZero() {
		ValidationError(w, "exec triggers take agentId or agentName, command, timeoutSeconds, and contextAttributes only", nil)
		return "", "", false
	}
	if idx, ok := validateTriggerExecCommandNoTemplates(spec.Command); !ok {
		writeError(w, http.StatusBadRequest, "templating_not_allowed_in_argv",
			"template placeholders are not allowed in exec command argv",
			map[string]any{"field": "action.command", "index": idx})
		return "", "", false
	}
	p := &scheduledExecPayload{
		AgentID:           spec.AgentID,
		AgentName:         spec.AgentName,
		Command:           append([]string(nil), spec.Command...),
		TimeoutSeconds:    spec.TimeoutSeconds,
		Wake:              spec.Wake,
		ContextAttributes: append([]string(nil), spec.ContextAttributes...),
	}
	if err := p.Validate(); err != nil {
		ValidationError(w, err.Error(), nil)
		return "", "", false
	}
	if p.Wake {
		ValidationError(w, "wake is not supported for exec triggers", nil)
		return "", "", false
	}
	if !EffectCeilingAllows(
		uatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling),
		scheduledExecPermission,
		false,
	) {
		writeForbiddenDenial(w, "caller's delegation ceiling does not allow agent.attach", DeniedByDelegationCeiling)
		return "", "", false
	}
	if _, ok := s.authorizeScheduledExecAuthoringOpts(w, r, projectID, p, "", false); !ok {
		return "", "", false
	}
	encoded, err := p.Encode()
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return "", "", false
	}
	spec.AgentID = p.AgentID
	spec.AgentName = p.AgentName
	return encoded, p.AgentID, true
}

var (
	errTriggerExecProjectCapExceeded = errors.New("project active exec trigger limit exceeded")
	errTriggerExecTargetCapExceeded  = errors.New("target agent active exec trigger limit exceeded")
)

// checkTriggerExecCapsInTx enforces P8's per-trigger-exec authoring caps
// inside WithTx under LockTriggerQuota, independent of exec-schedule quotas.
// Caps count per exec action row across active triggers (action-arrays §4);
// excludeTriggerID omits the trigger currently being updated or resumed so its
// previous actions are not double-counted.
func checkTriggerExecCapsInTx(
	ctx context.Context,
	tx store.Store,
	projectID string,
	newActions []store.TriggerAction,
	excludeTriggerID string,
) error {
	newProjExecs := 0
	newTargetExecs := make(map[string]int)
	for _, act := range newActions {
		if act.Type != store.TriggerActionExec {
			continue
		}
		newProjExecs++
		if tid := execPayloadTarget(act.Payload); tid != "" {
			newTargetExecs[tid]++
		}
	}
	if newProjExecs == 0 {
		return nil
	}

	existingProjExecs := 0
	existingTargetExecs := make(map[string]int)
	cursor := ""
	for {
		page, err := tx.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:   projectID,
			ActionTypes: []string{store.TriggerActionExec},
			Status:      store.TriggerStatusActive,
		}, store.ListOptions{
			Limit:          store.MaxTriggersPerProject,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return err
		}
		for _, tr := range page.Items {
			if excludeTriggerID != "" && tr.ID == excludeTriggerID {
				continue
			}
			acts, aErr := triggerActions(tr)
			if aErr != nil {
				// O3 / O-d: count a corrupt active row as a floor of one exec when
				// its scalar action_type or raw actions column matched the exec
				// filter (a corrupt list could have held up to MaxTriggerActions).
				if tr.ActionType == store.TriggerActionExec || tr.ActionsCorrupt {
					existingProjExecs++
					if tid := execPayloadTarget(tr.ActionPayload); tid != "" {
						existingTargetExecs[tid]++
					}
				}
				continue
			}
			for _, act := range acts {
				if act.Type != store.TriggerActionExec {
					continue
				}
				existingProjExecs++
				if tid := execPayloadTarget(act.Payload); tid != "" {
					existingTargetExecs[tid]++
				}
			}
		}
		if page.NextCursor == "" || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	if existingProjExecs+newProjExecs > triggerExecMaxActivePerProject {
		return errTriggerExecProjectCapExceeded
	}
	for tid, add := range newTargetExecs {
		if existingTargetExecs[tid]+add > triggerExecMaxActivePerTarget {
			return errTriggerExecTargetCapExceeded
		}
	}
	return nil
}

// triggerEventAccess is the outcome of triggerEventAccessDecision.
type triggerEventAccess struct {
	allowed           bool
	reason            string
	byPolicy          bool
	notVisibleToAgent bool
	wrongProject      bool
	storeErr          error
}

// triggerEventAccessDecision decides whether the identity in ctx may list or
// read trigger events in projectID (§10.2, F1):
//   - Users are decided via trigger.list / trigger.read.
//   - Agents are admitted at the project-level gate (ev == nil) for list/read,
//     and on a specific event row (ev != nil) only when either:
//     1. ev's webhook endpoint passes webhookEndpointAccessDecision(read) for
//     the agent, OR
//     2. a trigger_fires row joins ev to a trigger currently held by the agent
//     (AgentHasFiredTriggerForEvent).
func (s *Server) triggerEventAccessDecision(ctx context.Context, projectID string, action Action, ev *store.TriggerEvent) triggerEventAccess {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return triggerEventAccess{reason: "no identity"}
	}
	switch identity.Type() {
	case "agent":
		if action != ActionList && action != ActionRead {
			return triggerEventAccess{reason: "agent callers may only list or read trigger events"}
		}
		if ev == nil {
			return triggerEventAccess{allowed: true}
		}
		if ev.ProjectID != projectID {
			return triggerEventAccess{
				reason:            "trigger event does not belong to project",
				notVisibleToAgent: true,
			}
		}
		if ev.SourceKind == store.TriggerSourceKindWebhook && ev.SourceID != "" {
			ep, err := s.store.GetWebhookEndpoint(ctx, ev.SourceID)
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
				return triggerEventAccess{
					reason:   "webhook endpoint lookup failed",
					storeErr: err,
				}
			}
			if err == nil && ep != nil && ep.ProjectID == projectID {
				if s.webhookEndpointAccessDecision(ctx, projectID, ActionRead, ep).allowed {
					return triggerEventAccess{allowed: true}
				}
			}
		}
		fired, err := s.store.AgentHasFiredTriggerForEvent(ctx, ev.ID, identity.ID())
		if err != nil && !errors.Is(err, store.ErrInvalidInput) {
			return triggerEventAccess{
				reason:   "trigger fire visibility lookup failed",
				storeErr: err,
			}
		}
		if fired {
			return triggerEventAccess{allowed: true}
		}
		dispatched, err := s.store.EventHasTriggerFireForResultRef(ctx, ev.ID, identity.ID())
		if err != nil && !errors.Is(err, store.ErrInvalidInput) {
			return triggerEventAccess{
				reason:   "trigger fire result_ref visibility lookup failed",
				storeErr: err,
			}
		}
		if dispatched {
			return triggerEventAccess{allowed: true}
		}
		return triggerEventAccess{
			reason:            "trigger event is not visible to agent",
			notVisibleToAgent: true,
		}

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok {
			return triggerEventAccess{reason: "invalid user identity"}
		}
		if s.authzService == nil {
			return triggerEventAccess{reason: "authorization service is uninitialized"}
		}
		permissionID := "trigger." + string(action)
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   triggerResource(projectID),
			Action:     action,
			Permission: permissionID,
		})
		if !decision.Allowed {
			return triggerEventAccess{reason: decision.Reason, byPolicy: true}
		}
		if ev != nil && ev.ProjectID != projectID {
			return triggerEventAccess{
				reason:       "trigger event does not belong to project",
				wrongProject: true,
			}
		}
		return triggerEventAccess{allowed: true}

	default:
		return triggerEventAccess{reason: "identity type may not access trigger events"}
	}
}

func (s *Server) authorizeTriggerEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action Action) bool {
	return s.authorizeTriggerEventRow(w, r, projectID, action, nil)
}

// authorizeTriggerEventRow decides action on one trigger event row (nil for the
// project-level gate). It always enforces ev.ProjectID == projectID for every
// caller kind (writing 404 on mismatch) so callers cannot accidentally leak
// cross-project events. When an agent addresses an event it neither received on
// its own endpoint nor fired through a trigger it holds, it also writes 404
// identical to a missing event so event IDs cannot be probed (§10.2, §16.7).
func (s *Server) authorizeTriggerEventRow(w http.ResponseWriter, r *http.Request, projectID string, action Action, ev *store.TriggerEvent) bool {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return false
	}
	if ev != nil && ev.ProjectID != projectID {
		logAuthzDenial(r, identity, triggerResource(projectID), action, "trigger event does not belong to project")
		NotFound(w, "Trigger event")
		return false
	}
	if ev != nil && identity.Type() != "agent" {
		return true
	}
	d := s.triggerEventAccessDecision(r.Context(), projectID, action, ev)
	if d.allowed {
		return true
	}
	if d.storeErr != nil {
		slog.ErrorContext(r.Context(), "trigger event authorization lookup failed",
			"project_id", projectID, "error", d.storeErr)
		InternalError(w)
		return false
	}
	logAuthzDenial(r, identity, triggerResource(projectID), action, d.reason)
	if d.notVisibleToAgent || d.wrongProject {
		NotFound(w, "Trigger event")
	} else if d.byPolicy {
		writeForbidden(w, "You don't have permission to access triggers in this project")
	} else {
		writeForbidden(w, "")
	}
	return false
}
