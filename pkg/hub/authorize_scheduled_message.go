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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
)

// messageAuthoringCaller identifies which hub authoring surface is invoking
// the shared HTTP-free message target rule (Stage 1 §5.3, rev 8.35 / L24,
// ptone/scion#8588). It is unexported and derived strictly from the caller kind
// inside the hub—never from request input.
//
// The zero value is the strictest mode (messageAuthoringCallerTrigger) so an
// unset caller kind fails closed.
type messageAuthoringCaller int

const (
	// messageAuthoringCallerTrigger is the strict trigger authoring mode used
	// by messageAction.Validate and trigger CRUD handlers: unresolved targets
	// return 404, unreadable targets are masked as 404 (byte-identical to
	// nonexistent), and cross-project targets are audited.
	messageAuthoringCallerTrigger messageAuthoringCaller = iota
	// messageAuthoringCallerSchedule is the strict schedule and scheduled-event
	// authoring mode (ptone/scion#8588): it enforces the same target resolution
	// and masking rule as triggers while preserving schedule payload validation,
	// schedule error texts, and scheduled_author audit records.
	messageAuthoringCallerSchedule
)

// messageAuthoringError is the HTTP-free denial returned by
// validateMessageAuthoringTarget so HTTP adapters (schedule and trigger
// handlers) map it to exact status codes and response bodies without
// duplicating target-resolution or masking logic.
type messageAuthoringError struct {
	httpStatus        int
	code              string
	message           string
	details           map[string]interface{}
	notFoundResource  string
	authzDenialReason string
	authzDenialTarget *store.Agent
}

func (e *messageAuthoringError) Error() string {
	if e == nil {
		return ""
	}
	if e.notFoundResource != "" {
		return e.notFoundResource + " not found"
	}
	return e.message
}

// writeMessageAuthoringError maps an error returned by
// validateMessageAuthoringTarget (or messageAction.Validate) onto the exact
// HTTP error response expected by schedule and trigger callers.
func writeMessageAuthoringError(w http.ResponseWriter, r *http.Request, identity Identity, err error) {
	var authErr *messageAuthoringError
	if !errors.As(err, &authErr) {
		InternalError(w)
		return
	}
	if authErr.authzDenialTarget != nil && authErr.authzDenialReason != "" && r != nil && identity != nil {
		logAuthzDenial(r, identity, agentResource(authErr.authzDenialTarget), ActionMessage, authErr.authzDenialReason)
	}
	if authErr.notFoundResource != "" {
		NotFound(w, authErr.notFoundResource)
		return
	}
	switch authErr.httpStatus {
	case http.StatusUnauthorized:
		Unauthorized(w)
	case http.StatusInternalServerError:
		if authErr.message != "" {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, authErr.message, nil)
		} else {
			InternalError(w)
		}
	default:
		code := authErr.code
		if code == "" {
			code = ErrCodeValidationError
		}
		writeError(w, authErr.httpStatus, code, authErr.message, authErr.details)
	}
}

// authorizeScheduledMessageAuthoring validates a scheduled-message event at
// authoring time (create, dispatch-changing update, or resume). It resolves
// the target agent from convenience fields or raw payload and rejects when:
//   - the request's credential may not author scheduled work
//     (authorizeScheduleAuthoringCredential), checked before the target is
//     resolved,
//   - the target agent cannot be resolved (not found, deleted, or conflicting
//     agentId/agentName) -> 404,
//   - the target agent is unreadable and not messageable -> masked 404
//     byte-identical to not-found,
//   - the target agent is readable, in a different project from projectID, and
//     cross-project messaging is disabled -> 403, or
//   - the target agent is readable and the caller is not currently authorized
//     to message it -> 403 (fail-fast preview; the definitive check runs again
//     at fire time).
//
// An admitted revision records its author's ceiling, and each fire
// re-checks the recorded authority under resolveRecordedAuthority
// (authorizeMessageFire).
//
// Returns true when authoring is allowed; writes the HTTP error response and
// returns false when denied.
func (s *Server) authorizeScheduledMessageAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	rawPayload string,
	agentID string,
	agentName string,
) bool {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return false
	}
	// The credential gate runs before the target is resolved, so a refused
	// credential is refused whether or not the target exists.
	if !authorizeScheduleAuthoringCredential(w, r) {
		return false
	}

	if _, err := s.validateMessageAuthoringTarget(ctx, identity, projectID, messageAuthoringCallerSchedule, rawPayload, agentID, agentName); err != nil {
		writeMessageAuthoringError(w, r, identity, err)
		return false
	}
	return true
}

// validateMessageAuthoringTarget is the single HTTP-free message authoring
// target rule shared by schedule handlers (authorizeScheduledMessageTarget)
// and trigger authoring (messageAction.Validate). callerKind is derived inside
// the hub and never from request input (Stage 1 §5.3, rev 8.24 / rev 8.32).
func (s *Server) validateMessageAuthoringTarget(
	ctx context.Context,
	identity Identity,
	projectID string,
	callerKind messageAuthoringCaller,
	rawPayload string,
	agentID string,
	agentName string,
) (string, error) {
	if identity == nil {
		return "", &messageAuthoringError{httpStatus: http.StatusUnauthorized, message: "unauthorized"}
	}
	if s == nil || s.store == nil {
		return "", &messageAuthoringError{httpStatus: http.StatusInternalServerError, message: "server not configured"}
	}

	var isTrigger bool
	switch callerKind {
	case messageAuthoringCallerSchedule:
		isTrigger = false
	default:
		// Fail closed to the strictest trigger mode for messageAuthoringCallerTrigger
		// and any out-of-range value (S2C-I1).
		isTrigger = true
	}

	var (
		parsed          MessageEventPayload
		targetAgentID   string
		targetAgentName string
	)
	if isTrigger {
		if err := json.Unmarshal([]byte(rawPayload), &parsed); err != nil {
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       ErrCodeValidationError,
				message:    "invalid message action payload",
			}
		}
		if strings.TrimSpace(parsed.Message) == "" {
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       ErrCodeValidationError,
				message:    "action.message is required for message actions",
			}
		}
		if len(parsed.Message) > maxTriggerActionMessageBytes {
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       ErrCodeValidationError,
				message:    "action.message exceeds maximum length of 16384 bytes",
			}
		}
		// Validate offline policy (Stage 2 §6.1, ptone/scion#10795).
		switch parsed.Offline {
		case "", MessageOfflineSkip:
			if parsed.QueueTTLSeconds != 0 {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    "queueTtlSeconds is only valid when offline is \"queue\"",
					details:    map[string]interface{}{"field": "queueTtlSeconds"},
				}
			}
			if strings.TrimSpace(parsed.Template) != "" {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    "template is only valid when offline is \"start\"",
					details:    map[string]interface{}{"field": "template"},
				}
			}
		case MessageOfflineQueue:
			if parsed.QueueTTLSeconds == 0 {
				parsed.QueueTTLSeconds = store.DefaultMessageQueueTTLSeconds
			} else if parsed.QueueTTLSeconds < store.MinMessageQueueTTLSeconds || parsed.QueueTTLSeconds > store.MaxMessageQueueTTLSeconds {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("queueTtlSeconds must be between %d and %d", store.MinMessageQueueTTLSeconds, store.MaxMessageQueueTTLSeconds),
					details:    map[string]interface{}{"field": "queueTtlSeconds"},
				}
			}
			if strings.TrimSpace(parsed.Template) != "" {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    "template is only valid when offline is \"start\"",
					details:    map[string]interface{}{"field": "template"},
				}
			}
		case MessageOfflineStart:
			if parsed.QueueTTLSeconds != 0 {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    "queueTtlSeconds is only valid when offline is \"queue\"",
					details:    map[string]interface{}{"field": "queueTtlSeconds"},
				}
			}
			parsed.Template = strings.TrimSpace(parsed.Template)
			if parsed.Template == "" {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    "template is required when offline is \"start\"",
					details:    map[string]interface{}{"field": "template"},
				}
			}
			if strings.Contains(parsed.Template, "${") {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_template",
					message:    "template must be a literal template name and cannot contain template placeholders",
					details: map[string]interface{}{
						"slot":    "template",
						"offset":  strings.Index(parsed.Template, "${"),
						"message": "template placeholders are not allowed in template",
					},
				}
			}
			if !templateRefAllowed(parsed.Template) {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       ErrCodeValidationError,
					message:    templateRefRefusal,
				}
			}
			switch parsed.GithubToken {
			case "", DispatchAgentGitHubTokenUserPreferred, DispatchAgentGitHubTokenInstallation:
			default:
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("unsupported githubToken %q (supported: %s, %s)", parsed.GithubToken, DispatchAgentGitHubTokenInstallation, DispatchAgentGitHubTokenUserPreferred),
					details:    map[string]interface{}{"field": "githubToken"},
				}
			}
			if parsed.AgentRole != "" && !ValidAgentRole(AgentRole(parsed.AgentRole)) {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("invalid agentRole %q", parsed.AgentRole),
					details:    map[string]interface{}{"field": "agentRole"},
				}
			}
			if parsed.NoAuth && parsed.AgentRole != "" && AgentRole(parsed.AgentRole) != AgentRoleNone {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("cannot request agentRole %q together with noAuth", parsed.AgentRole),
					details:    map[string]interface{}{"field": "agentRole"},
				}
			}
		default:
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       "invalid_value",
				message:    fmt.Sprintf("unsupported offline policy %q (supported: %s, %s, %s)", parsed.Offline, MessageOfflineSkip, MessageOfflineQueue, MessageOfflineStart),
				details:    map[string]interface{}{"field": "offline"},
			}
		}

		// Validate untrustedVars and message-slot template (Stage 2 §5.7,
		// untrusted_optin v1). When untrustedVars is omitted (nil), derive it
		// from the message template's untrusted placeholders and store it on
		// the payload; when supplied (including []), enforce coverage as-is.
		untrustedSupplied := parsed.UntrustedVars != nil
		if len(parsed.UntrustedVars) > 0 {
			deduped, uErr := validateUntrustedVars(parsed.UntrustedVars)
			if uErr != nil {
				return "", dispatchToMessageAuthoringError(uErr)
			}
			parsed.UntrustedVars = deduped
		}
		msgTmpl, pErr := triggertemplate.Parse(parsed.Message, triggertemplate.SlotMessage)
		if pErr != nil {
			var pe *triggertemplate.ParseError
			if errors.As(pErr, &pe) {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_template",
					message:    pe.Error(),
					details: map[string]interface{}{
						"slot":    pe.Slot,
						"offset":  pe.Offset,
						"message": pe.Message,
					},
				}
			}
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       ErrCodeValidationError,
				message:    pErr.Error(),
			}
		}
		if parsed.Plain && len(msgTmpl.Untrusted()) > 0 {
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       "plain_with_untrusted",
				message:    "plain message delivery cannot be combined with untrusted event placeholders",
				details: map[string]interface{}{
					"slot":  triggertemplate.SlotMessage,
					"paths": msgTmpl.Untrusted(),
				},
			}
		}
		if !untrustedSupplied {
			if derived := msgTmpl.Untrusted(); len(derived) > 0 {
				deduped, uErr := validateUntrustedVars(derived)
				if uErr != nil {
					return "", dispatchToMessageAuthoringError(uErr)
				}
				parsed.UntrustedVars = deduped
			}
		}
		if _, vErr := validateTemplateSlot(parsed.Message, triggertemplate.SlotMessage, parsed.UntrustedVars); vErr != nil {
			return "", dispatchToMessageAuthoringError(vErr)
		}

		targetAgentID = strings.TrimSpace(parsed.AgentID)
		targetAgentName = strings.TrimSpace(parsed.AgentName)
		if targetAgentID == "" && targetAgentName == "" {
			return "", &messageAuthoringError{
				httpStatus: http.StatusBadRequest,
				code:       ErrCodeValidationError,
				message:    "action.agentId or action.agentName is required for message actions",
			}
		}
	} else {
		// Resolve the target from the raw payload first, since that is what gets
		// persisted and fired. Fall back to convenience fields only when the
		// payload is empty or does not contain a target. This matches the
		// storage priority in handlers_scheduled_events.go.
		if rawPayload != "" {
			var p MessageEventPayload
			if err := json.Unmarshal([]byte(rawPayload), &p); err == nil {
				targetAgentID = p.AgentID
				targetAgentName = p.AgentName
			}
		}
		if targetAgentID == "" && targetAgentName == "" {
			targetAgentID = agentID
			targetAgentName = agentName
		}
		// Reject conflicting representations: if both the payload and
		// convenience fields specify targets that disagree, the request is
		// ambiguous and must be denied. Validating one target while storing
		// another would create a false sense of authorization.
		if rawPayload != "" && (agentID != "" || agentName != "") {
			var p MessageEventPayload
			if err := json.Unmarshal([]byte(rawPayload), &p); err == nil {
				if (p.AgentID != "" && agentID != "" && p.AgentID != agentID) ||
					(p.AgentName != "" && agentName != "" && p.AgentName != agentName) {
					return "", &messageAuthoringError{
						httpStatus: http.StatusBadRequest,
						code:       ErrCodeValidationError,
						message:    "conflicting target: payload and convenience fields specify different agents",
					}
				}
			}
		}
	}

	// Resolve the target agent.
	var (
		agent *store.Agent
		err   error
	)
	if targetAgentID != "" {
		agent, err = s.store.GetAgent(ctx, targetAgentID)
	} else if targetAgentName != "" && projectID != "" {
		agent, err = s.store.GetAgentBySlug(ctx, projectID, targetAgentName)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		if isTrigger {
			slog.ErrorContext(ctx, "trigger message authoring: target lookup failed", "project_id", projectID, "error", err)
			return "", &messageAuthoringError{httpStatus: http.StatusInternalServerError}
		}
		return "", &messageAuthoringError{
			httpStatus: http.StatusInternalServerError,
			code:       ErrCodeInternalError,
			message:    "failed to resolve scheduled message target",
		}
	}

	if err != nil || agent == nil || !agent.DeletedAt.IsZero() ||
		(targetAgentID != "" && targetAgentName != "" && targetAgentName != agent.Slug) {
		// When offline="start" targets a named agent that does not exist yet
		// (absent target, ptone/scion#10795), allow authoring if agentName is a
		// valid canonical slug and agentId was not specified.
		if isTrigger && parsed.Offline == MessageOfflineStart && targetAgentID == "" && targetAgentName != "" &&
			(errors.Is(err, store.ErrNotFound) || agent == nil || !agent.DeletedAt.IsZero()) {
			if _, dErr := api.ValidateDisplayName(targetAgentName); dErr != nil {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("invalid agentName: %v", dErr),
					details:    map[string]interface{}{"field": "agentName"},
				}
			}
			slug, aErr := api.ValidateAgentName(targetAgentName)
			if aErr != nil {
				return "", &messageAuthoringError{
					httpStatus: http.StatusBadRequest,
					code:       "invalid_value",
					message:    fmt.Sprintf("invalid agentName: %v", aErr),
					details:    map[string]interface{}{"field": "agentName"},
				}
			}
			encoded, mErr := json.Marshal(MessageEventPayload{
				AgentName:       slug,
				Message:         parsed.Message,
				Interrupt:       parsed.Interrupt,
				Plain:           parsed.Plain,
				Wake:            parsed.Wake,
				Offline:         parsed.Offline,
				QueueTTLSeconds: parsed.QueueTTLSeconds,
				Template:        parsed.Template,
				GithubToken:     parsed.GithubToken,
				AgentRole:       parsed.AgentRole,
				AgentRoleSource: parsed.AgentRoleSource,
				NoAuth:          parsed.NoAuth,
				UntrustedVars:   parsed.UntrustedVars,
			})
			if mErr != nil {
				return "", &messageAuthoringError{httpStatus: http.StatusInternalServerError}
			}
			return string(encoded), nil
		}
		return "", &messageAuthoringError{httpStatus: http.StatusNotFound, notFoundResource: "Agent"}
	}

	// Cross-project messaging check and audit.
	isCrossProject := agent.ProjectID != projectID
	if isCrossProject {
		ops := s.GetOperationalSettings()
		if ops == nil || !ops.CrossProjectMessagingEnabled() {
			if !s.scheduledTargetReadable(ctx, identity, agent) {
				return "", &messageAuthoringError{httpStatus: http.StatusNotFound, notFoundResource: "Agent"}
			}
			msg := "cross-project scheduled messages require cross-project messaging to be enabled"
			if isTrigger {
				msg = "cross-project trigger messages require cross-project messaging to be enabled"
			}
			return "", &messageAuthoringError{
				httpStatus: http.StatusForbidden,
				code:       ErrCodeForbidden,
				message:    msg,
				details: map[string]interface{}{
					"code": string(MessageDenialCrossProjectScheduledDisabled),
				},
			}
		}
		auditAction := "scheduled_author"
		auditSurface := "scheduled_message"
		if isTrigger {
			auditAction = "trigger_author"
			auditSurface = "trigger_message"
		}
		LogCrossProjectDecision(CrossProjectAuditEntry{
			Timestamp:        time.Now(),
			Action:           auditAction,
			SenderID:         identity.ID(),
			SenderProjectID:  projectID,
			RecipientID:      agent.ID,
			RecipientProject: agent.ProjectID,
			CrossProject:     true,
			Surface:          auditSurface,
		})
	}

	// Fail-fast: preview whether the caller is authorized to message this
	// agent right now. The definitive check runs at fire time.
	allowed, reason, _ := s.authorizeAgentMessage(ctx, identity, agent, false)
	if !allowed {
		if !s.scheduledTargetReadable(ctx, identity, agent) {
			denialPrefix := "scheduled message authoring: "
			if isTrigger {
				denialPrefix = "trigger message authoring: "
			}
			return "", &messageAuthoringError{
				httpStatus:        http.StatusNotFound,
				notFoundResource:  "Agent",
				authzDenialReason: denialPrefix + reason,
				authzDenialTarget: agent,
			}
		}
		if isTrigger {
			slog.WarnContext(ctx, "trigger message authoring denied",
				"identity", identity.ID(), "identity_type", identity.Type(),
				"agent_id", agent.ID, "agent_slug", agent.Slug,
				"project_id", projectID, "reason", reason,
				"cross_project", isCrossProject)
		} else {
			slog.Warn("scheduled message authoring denied",
				"identity", identity.ID(), "identity_type", identity.Type(),
				"agent_id", agent.ID, "agent_slug", agent.Slug,
				"project_id", projectID, "reason", reason,
				"cross_project", isCrossProject)
		}
		return "", &messageAuthoringError{
			httpStatus: http.StatusForbidden,
			code:       ErrCodeForbidden,
			message:    "not authorized to message this agent",
			details: map[string]interface{}{
				"reason":     mapReasonToCode(reason),
				"agent_slug": agent.Slug,
			},
		}
	}

	if isShellAgent(agent) {
		dmErr := shellAgentNotMessageableError(agent)
		return "", &messageAuthoringError{
			httpStatus: dmErr.HTTPStatus,
			code:       dmErr.Code,
			message:    dmErr.Message,
		}
	}

	if isTrigger {
		encoded, err := json.Marshal(MessageEventPayload{
			AgentID:         agent.ID,
			AgentName:       agent.Slug,
			Message:         parsed.Message,
			Interrupt:       parsed.Interrupt,
			Plain:           parsed.Plain,
			Wake:            parsed.Wake,
			Offline:         parsed.Offline,
			QueueTTLSeconds: parsed.QueueTTLSeconds,
			Template:        parsed.Template,
			GithubToken:     parsed.GithubToken,
			AgentRole:       parsed.AgentRole,
			AgentRoleSource: parsed.AgentRoleSource,
			NoAuth:          parsed.NoAuth,
			UntrustedVars:   parsed.UntrustedVars,
			History:         parsed.History,
		})
		if err != nil {
			return "", &messageAuthoringError{httpStatus: http.StatusInternalServerError}
		}
		return string(encoded), nil
	}
	return rawPayload, nil
}

func dispatchToMessageAuthoringError(err error) *messageAuthoringError {
	var ve *dispatchAgentValidationError
	if errors.As(err, &ve) {
		var details map[string]interface{}
		if len(ve.details) > 0 {
			details = make(map[string]interface{}, len(ve.details))
			for k, v := range ve.details {
				details[k] = v
			}
		}
		return &messageAuthoringError{
			httpStatus: ve.status,
			code:       ve.code,
			message:    ve.message,
			details:    details,
		}
	}
	return &messageAuthoringError{
		httpStatus: http.StatusBadRequest,
		code:       ErrCodeValidationError,
		message:    err.Error(),
	}
}

// scheduledMessagePermission is the permission a deferred message fire
// exercises.
const scheduledMessagePermission = "agent.message"

// authorizeMessageFire authorizes a deferred message fire immediately before
// dispatch under auth and identity: the authority and identity
// resolveRecordedAuthority returned for the fire. CreatedBy is history only and
// is never read for authority.
//
// It refuses when the target agent is nil or deleted, when the target is in
// another project and cross-project messaging is disabled, when a user
// principal's revision ceiling does not allow agent.message, or when
// authorizeAgentMessage (isSystemPlane=false) denies identity the send. On a
// refusal the caller must refuse the fire with no dispatch.
//
// The revision ceiling is read for user principals only. agent.message is
// not covered by any agent scope, so an agent's bounded ceiling never lists
// it; an agent principal's send is decided by the agent message rule
// (authorizeAgentToAgent), as a live send by that agent is. For event
// triggers (DefinitionKindTrigger), an agent author must also still hold
// ScopeAgentNotify (baseline floor, Stage 2 §4.3, ptone/scion#8065) under its
// live role and ceiling; if downgraded below baseline, the fire is refused.
func (s *Server) authorizeMessageFire(
	ctx context.Context,
	projectID string,
	auth FireAuthority,
	identity Identity,
	agent *store.Agent,
) error {
	// Fail closed if the target agent was deleted between authoring and fire.
	if agent == nil {
		return fmt.Errorf("%s: target agent is nil; may have been deleted since scheduling",
			MessageDenialScheduledTargetDeleted)
	}
	if !agent.DeletedAt.IsZero() {
		return fmt.Errorf("%s: target agent %q has been deleted since scheduling",
			MessageDenialScheduledTargetDeleted, agent.ID)
	}

	// Phase 5 D3: Cross-project scheduled messages are allowed when the
	// Hub feature is enabled. projectID is the sender's project;
	// the target agent may be in a different project.
	if agent.ProjectID != projectID {
		ops := s.GetOperationalSettings()
		if ops == nil || !ops.CrossProjectMessagingEnabled() {
			return fmt.Errorf("%s: cross-project messaging is disabled; target agent %q is in project %q, event is in project %q",
				MessageDenialCrossProjectScheduledDisabled, agent.ID, agent.ProjectID, projectID)
		}
	}

	if identity == nil {
		return fmt.Errorf("%w: no resolved identity", errScheduledAuthorityDenied)
	}
	switch auth.PrincipalKind {
	case store.DelegationPrincipalUser:
		if !EffectCeilingAllows(auth.Ceiling, scheduledMessagePermission, false) {
			return fmt.Errorf("%w: revision ceiling does not allow %s", errScheduledAuthorityDenied, scheduledMessagePermission)
		}
	case store.DelegationPrincipalAgent:
		// Fail closed: apply the baseline authoring floor to every
		// agent-principal deferred fire except explicit schedule definitions
		// (DefinitionKindSchedule / DefinitionKindScheduledEvent), so an unset
		// or future definition kind cannot bypass the floor
		// (Stage 2 §4.3, ptone/scion#8065).
		if auth.Recorded.DefinitionKind != hubfire.DefinitionKindSchedule &&
			auth.Recorded.DefinitionKind != hubfire.DefinitionKindScheduledEvent {
			if _, ok := identity.(AgentIdentity); !ok {
				return fmt.Errorf("%w: agent principal missing agent identity", errScheduledAuthorityDenied)
			}
			if err := requireAgentAuthoringFloor(identity); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: unsupported principal kind %q", errScheduledAuthorityDenied, auth.PrincipalKind)
	}

	// The production messaging authorization choke point.
	// isSystemPlane=false: deferred messages are request-derived.
	allowed, reason, _ := s.authorizeAgentMessage(ctx, identity, agent, false)
	if !allowed {
		return fmt.Errorf("scheduled_message_denied: %s", reason)
	}
	return nil
}

// NOTE: markScheduledEventFailed was removed. Authorization denials now return
// errors directly from the handler, and the enclosing scheduler wrapper
// (fireEvent / executeSchedule) owns status recording — setting
// ScheduledEventFailed when the handler returns an error (R3 O-R3-1).
// This eliminates the dual-status-update race where markScheduledEventFailed
// set "failed" and the wrapper subsequently overwrote it (R2 O-R2-1).
