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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	maxTriggerNameLen          = 128
	MaxTriggerDescriptionLen   = 1024
	MaxTriggerRequestBodyBytes = 64 * 1024
	DefaultWebhookMatchType    = "webhook.received"
	DefaultChatMatchType       = "chat.message.text"

	TriggerMessageOfflineStart    = "start"
	TriggerReuseWakePermission    = "agent.lifecycle"
	TriggerReuseMessagePermission = "agent.message"
	TriggerMutationTypePause      = "trigger_pause"
	TriggerMutationTypeDelete     = "trigger_delete"
	TriggerDispatchPairByIndex    = 0
)

var (
	ErrTriggerProjectLimitExceeded     = errors.New("project trigger limit exceeded")
	ErrTriggerSourceLimitExceeded      = errors.New("source active trigger limit exceeded")
	errTriggerWebhookSourceNotFound    = errors.New("trigger webhook endpoint source not found")
	errTriggerSourceNotReplayProtected = errors.New("trigger source is not replay protected")
)

func TriggerActions(tr store.Trigger) ([]store.TriggerAction, error) {
	return trigger.Actions(tr)
}

func ActionSpecIsDispatchClass(s TriggerActionSpec) bool {
	switch strings.TrimSpace(s.Type) {
	case store.TriggerActionDispatchAgent:
		return true
	case store.TriggerActionMessage:
		return strings.TrimSpace(s.Offline) == TriggerMessageOfflineStart
	default:
		return false
	}
}

func ActionSpecsHaveDispatchClass(specs []TriggerActionSpec) bool {
	for _, s := range specs {
		if ActionSpecIsDispatchClass(s) {
			return true
		}
	}
	return false
}

func ActionsRequireReplayProtection(actions []store.TriggerAction) bool {
	return trigger.ActionsRequireReplayProtection(actions)
}

func actionsHasReusableAction(actions []store.TriggerAction) bool {
	return trigger.ActionsHaveDispatchClass(actions)
}

func actionSpecsHasReusableAction(specs []TriggerActionSpec) bool {
	return ActionSpecsHaveDispatchClass(specs)
}

func actionsHasType(actions []store.TriggerAction, actionType string) bool {
	for _, a := range actions {
		if a.Type == actionType {
			return true
		}
	}
	return false
}

func IsZeroTriggerActionSpec(s TriggerActionSpec) bool {
	return s.Type == "" &&
		s.AgentID == "" &&
		s.AgentName == "" &&
		s.Message == "" &&
		!s.Interrupt &&
		!s.Plain &&
		!s.Wake &&
		s.Offline == "" &&
		s.QueueTTLSeconds == 0 &&
		s.NameConflict == "" &&
		s.Template == "" &&
		s.Task == "" &&
		s.Branch == "" &&
		len(s.Labels) == 0 &&
		!s.Ephemeral &&
		s.GithubToken == "" &&
		s.AgentRole == "" &&
		s.ReuseMessage == "" &&
		s.AckComment == nil &&
		len(s.UntrustedVars) == 0 &&
		!s.NoAuth &&
		s.Body == "" &&
		s.Target == "" &&
		!s.ReplyInThread &&
		len(s.Command) == 0 &&
		s.TimeoutSeconds == 0 &&
		len(s.ContextAttributes) == 0 &&
		!s.CommandRedacted &&
		s.Argc == 0 &&
		s.CommandSHA256 == ""
}

func ValidateTriggerLimits(hasDispatchAgent bool, maxFiresPerMinute, maxConcurrentDispatches int) error {
	if maxFiresPerMinute < 0 || maxFiresPerMinute > store.MaxTriggerFiresPerMinute {
		return fmt.Errorf("maxFiresPerMinute must be between 0 and %d", store.MaxTriggerFiresPerMinute)
	}
	if maxConcurrentDispatches < 0 || maxConcurrentDispatches > store.MaxTriggerConcurrentDispatches {
		return fmt.Errorf("maxConcurrentDispatches must be between 0 and %d", store.MaxTriggerConcurrentDispatches)
	}
	if maxConcurrentDispatches > 0 && !hasDispatchAgent {
		return errors.New("maxConcurrentDispatches is only supported for dispatch_agent triggers")
	}
	return nil
}

// ValidateTriggerMaxEventAge validates the per-trigger maxEventAgeSeconds
// override: 0 means the default window; explicit values must be in [60, 86400].
func ValidateTriggerMaxEventAge(maxEventAgeSeconds int) error {
	if maxEventAgeSeconds == 0 {
		return nil
	}
	if maxEventAgeSeconds < store.MinTriggerEventAgeSeconds || maxEventAgeSeconds > store.MaxTriggerEventAgeSeconds {
		return fmt.Errorf("maxEventAgeSeconds must be 0 or between %d and %d", store.MinTriggerEventAgeSeconds, store.MaxTriggerEventAgeSeconds)
	}
	return nil
}

func writeAmbiguousTriggerActionsError(w http.ResponseWriter) {
	apierr.WriteError(
		w,
		http.StatusBadRequest,
		apierr.ErrCodeInvalidAction,
		"trigger cannot specify both action and actions",
		map[string]any{
			"field":    "actions",
			"category": "ambiguous_actions",
		},
	)
}

func writeCorruptTriggerActionsError(w http.ResponseWriter) {
	apierr.WriteError(
		w,
		http.StatusBadRequest,
		apierr.ErrCodeInvalidAction,
		"stored trigger actions data is corrupt; replace actions before updating or resuming",
		map[string]any{
			"field":    "actions",
			"category": "corrupt_storage",
		},
	)
}

func validateEncodedTriggerActionsSize(actions []store.TriggerAction) error {
	type encodedElem struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	elems := make([]encodedElem, len(actions))
	for i, a := range actions {
		p := strings.TrimSpace(a.Payload)
		if p == "" {
			p = "{}"
		}
		elems[i] = encodedElem{Type: a.Type, Payload: json.RawMessage(p)}
	}
	raw, err := json.Marshal(elems)
	if err != nil {
		return fmt.Errorf("encoding actions: %w", err)
	}
	if len(raw) > store.MaxTriggerActionsBytes {
		return fmt.Errorf("encoded actions exceeds %d byte limit", store.MaxTriggerActionsBytes)
	}
	return nil
}

// ResolveRequestTriggerActions normalizes a create or update request's scalar
// action and list actions fields into an ordered slice of TriggerActionSpec.
// Mixing both returns 400 invalid_action {category: "ambiguous_actions"}.
func ResolveRequestTriggerActions(w http.ResponseWriter, scalar *TriggerActionSpec, list *[]TriggerActionSpec, required bool) ([]TriggerActionSpec, bool, bool) {
	hasScalar := scalar != nil
	hasList := list != nil
	if hasScalar && hasList {
		writeAmbiguousTriggerActionsError(w)
		return nil, false, false
	}
	if !hasScalar && !hasList {
		if required {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidAction, "at least one action is required", map[string]any{
				"field": "actions",
			})
			return nil, false, false
		}
		return nil, false, true
	}
	if hasScalar {
		return []TriggerActionSpec{*scalar}, true, true
	}
	specs := *list
	if len(specs) == 0 {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidAction, "actions must contain between 1 and 8 elements", map[string]any{
			"field":    "actions",
			"category": "size",
		})
		return nil, false, false
	}
	if len(specs) > store.MaxTriggerActions {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidAction,
			fmt.Sprintf("actions exceeds maximum of %d elements", store.MaxTriggerActions),
			map[string]any{
				"field":    "actions",
				"category": "size",
			})
		return nil, false, false
	}
	out := make([]TriggerActionSpec, len(specs))
	copy(out, specs)
	return out, true, true
}

// AuthorizeTriggerActionSpecs validates and authorizes every action element in
// specs in order under the caller's identity, ceiling, and provenance.
//
// Security inventory (action-arrays-design §4, §6):
//   - Authoring create (POST /triggers), update (PATCH /triggers/{id}), and
//     resume (POST /triggers/{id}/resume) authorize EVERY element; agent-mode
//     callers are refused if ANY element exceeds their rights.
//   - Replay-protected-source rule applies if ANY action is dispatch_agent or
//     exec (enforced here and re-verified inside WithTx via verifyActiveWebhookSourceInTx).
//   - Encoded actions list is bounded to 1..8 elements and <= 64 KiB.
//   - Per-element exec argv redaction is enforced in BuildTriggerResponse.
//   - Schedules refuse actions on POST/PATCH /schedules until Stage 4.
func (svc Service) AuthorizeTriggerActionSpecs(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	prevSourceKind string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	matchTypes []string,
	subjectMode string,
	specs []TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
	prevActions ...store.TriggerAction,
) ([]store.TriggerAction, []TriggerDispatchRoleChangeRecord, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, nil, false
	}
	pairings, ok := svc.d.PairDispatchActions(w, prevActions, specs)
	if !ok {
		return nil, nil, false
	}

	sourcePolicy, hasSourcePolicy := trigger.LookupSourceKind(sourceKind)
	out := make([]store.TriggerAction, 0, len(specs))
	var roleChanges []TriggerDispatchRoleChangeRecord
	for i := range specs {
		spec := specs[i]
		actionType := strings.TrimSpace(spec.Type)
		if hasSourcePolicy && sourcePolicy.NonDispatchMessageOnly {
			if actionType != store.TriggerActionMessage {
				apierr.ValidationError(w, fmt.Sprintf("%s triggers only support non-dispatch message actions", sourceKind), map[string]any{
					"field":      "actions",
					"actionType": actionType,
				})
				return nil, nil, false
			}
			if ActionSpecIsDispatchClass(spec) || spec.Wake {
				apierr.ValidationError(w, fmt.Sprintf("%s triggers do not allow dispatch-class or wake message actions", sourceKind), map[string]any{
					"field":      "actions",
					"actionType": actionType,
				})
				return nil, nil, false
			}
		}
		if !ValidateTriggerActionCrossFields(w, actionType, &spec) {
			return nil, nil, false
		}
		var (
			actionPayload string
			ok            bool
		)
		switch actionType {
		case store.TriggerActionMessage:
			pairing := pairings[i]
			var changed bool
			var cause string
			actionPayload, changed, cause, ok = svc.d.AuthorizeTriggerMessageAuthoring(
				w, r, projectID, prevSourceKind, sourceKind, ep, &spec, ceiling, prov, pairing.Prev, pairing.Mode,
			)
			if ok && ActionSpecIsDispatchClass(spec) {
				roleChanges = append(roleChanges, TriggerDispatchRoleChangeRecord{
					ActionIndex: i,
					Prev:        pairing.Prev,
					Mode:        pairing.Mode,
					Changed:     changed,
					Cause:       cause,
				})
			}
		case store.TriggerActionDispatchAgent:
			pairing := pairings[i]
			var changed bool
			var cause string
			actionPayload, changed, cause, ok = svc.d.AuthorizeTriggerDispatchAgentAuthoring(
				w, r, projectID, prevSourceKind, sourceKind, ep, &spec, ceiling, prov, pairing.Prev, pairing.Mode,
			)
			if ok {
				roleChanges = append(roleChanges, TriggerDispatchRoleChangeRecord{
					ActionIndex: i,
					Prev:        pairing.Prev,
					Mode:        pairing.Mode,
					Changed:     changed,
					Cause:       cause,
				})
			}
		case store.TriggerActionExec:
			actionPayload, _, ok = svc.d.AuthorizeTriggerExecAuthoring(w, r, projectID, sourceKind, ep, subjectMode, &spec, ceiling, prov)
		case store.TriggerActionGitHubComment:
			actionPayload, ok = svc.d.AuthorizeTriggerGitHubCommentAuthoring(w, r, projectID, sourceKind, matchTypes, &spec)
		case store.TriggerActionReact:
			actionPayload, ok = svc.d.AuthorizeTriggerReactAuthoring(w, r, projectID, sourceKind, &spec)
		default:
			apierr.ValidationError(w, fmt.Sprintf("unsupported action type %q (supported: %s, %s, %s, %s, %s)",
				actionType, store.TriggerActionMessage, store.TriggerActionDispatchAgent, store.TriggerActionExec, store.TriggerActionGitHubComment, store.TriggerActionReact), nil)
			return nil, nil, false
		}
		if !ok {
			return nil, nil, false
		}
		out = append(out, store.TriggerAction{
			Type:    actionType,
			Payload: actionPayload,
		})
	}
	if err := validateEncodedTriggerActionsSize(out); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidAction, err.Error(), map[string]any{
			"field":    "actions",
			"category": "size",
		})
		return nil, nil, false
	}
	return out, roleChanges, true
}

func (svc Service) AuthorizeStoredTriggerActions(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	prevSourceKind string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	matchTypes []string,
	subjectMode string,
	stored []store.TriggerAction,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
) ([]store.TriggerAction, []TriggerDispatchRoleChangeRecord, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, nil, false
	}
	if len(stored) == 0 || len(stored) > store.MaxTriggerActions {
		writeCorruptTriggerActionsError(w)
		return nil, nil, false
	}
	out := make([]store.TriggerAction, 0, len(stored))
	var roleChanges []TriggerDispatchRoleChangeRecord
	for i, act := range stored {
		normalizedPayload, rec, ok := svc.AuthorizeStoredTriggerAction(
			w, r, projectID, prevSourceKind, sourceKind, ep, matchTypes, subjectMode,
			act.Type, act.Payload, ceiling, prov,
		)
		if !ok {
			return nil, nil, false
		}
		if rec != nil {
			rec.ActionIndex = i
			roleChanges = append(roleChanges, *rec)
		}
		out = append(out, store.TriggerAction{
			Type:    act.Type,
			Payload: normalizedPayload,
		})
	}
	if err := validateEncodedTriggerActionsSize(out); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidAction, err.Error(), map[string]any{
			"field":    "actions",
			"category": "size",
		})
		return nil, nil, false
	}
	return out, roleChanges, true
}

// verifyActiveWebhookSourceInTx re-reads the resolved webhook endpoint inside
// WithTx (after LockTriggerQuota) so a concurrent DELETE, status disable, or
// PATCH dropping replay protection cannot leave an active trigger pointing at
// an invalid endpoint.
func verifyActiveWebhookSourceInTx(ctx context.Context, tx store.Store, projectID, endpointID string, requireReplayProtected bool) error {
	ep, err := tx.GetWebhookEndpoint(ctx, endpointID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return errTriggerWebhookSourceNotFound
		}
		return err
	}
	if ep == nil || ep.ProjectID != projectID || ep.Status != store.WebhookEndpointStatusActive {
		return errTriggerWebhookSourceNotFound
	}
	if requireReplayProtected && !trigger.SourceReplayProtected(store.TriggerSourceKindWebhook, ep) {
		return errTriggerSourceNotReplayProtected
	}
	return nil
}

// CreateTriggerRequest is the request body for POST /triggers.
type CreateTriggerRequest struct {
	Name                    string               `json:"name"`
	Description             string               `json:"description,omitempty"`
	Source                  TriggerSourceSpec    `json:"source"`
	Match                   *TriggerMatchSpec    `json:"match,omitempty"`
	Action                  TriggerActionSpec    `json:"action,omitzero"`
	Actions                 *[]TriggerActionSpec `json:"actions,omitempty"`
	Subject                 *TriggerSubjectSpec  `json:"subject,omitempty"`
	MaxFiresPerMinute       int                  `json:"maxFiresPerMinute,omitempty"`
	MaxConcurrentDispatches int                  `json:"maxConcurrentDispatches,omitempty"`
	MaxEventAgeSeconds      *int                 `json:"maxEventAgeSeconds,omitempty"`
	IncludeAgentMessages    bool                 `json:"includeAgentMessages,omitempty"`
	Notify                  *TriggerNotifySpec   `json:"notify,omitempty"`
}

// TriggerMatchFormPatch tracks explicit presence of match.form in PATCH
// requests so {"form": null} is distinguished from an omitted "form" field.
type TriggerMatchFormPatch struct {
	Set bool
	Raw json.RawMessage
}

// IsZero reports whether the form patch field was omitted.
func (p TriggerMatchFormPatch) IsZero() bool {
	return !p.Set
}

// UnmarshalJSON records that match.form was explicitly present in the request,
// including when its JSON value is null.
func (p *TriggerMatchFormPatch) UnmarshalJSON(data []byte) error {
	p.Set = true
	p.Raw = append(p.Raw[:0], data...)
	return nil
}

// MarshalJSON encodes an explicitly set match.form value (defaulting to null
// when Set is true and Raw is empty).
func (p TriggerMatchFormPatch) MarshalJSON() ([]byte, error) {
	if !p.Set || len(p.Raw) == 0 {
		return []byte("null"), nil
	}
	return p.Raw, nil
}

// TriggerMatchPatchSpec holds partial updates to a trigger's match block.
type TriggerMatchPatchSpec struct {
	Types   *[]string               `json:"types,omitempty"`
	Dialect *string                 `json:"dialect,omitempty"`
	Expr    *string                 `json:"expr,omitempty"`
	Rules   *[]TriggerMatchRuleSpec `json:"rules,omitempty"`
	Form    TriggerMatchFormPatch   `json:"form,omitzero"`
}

// TriggerSubjectPatchSpec holds partial updates to a trigger's subject block.
type TriggerSubjectPatchSpec struct {
	Dialect        *string `json:"dialect,omitempty"`
	Expr           *string `json:"expr,omitempty"`
	Mode           *string `json:"mode,omitempty"`
	CoalesceWindow *string `json:"coalesce_window,omitempty"`
}

// authorizeTriggerReuseSubject enforces Stage 3 §6.2: authoring a reuse trigger
// with a reusable action (dispatch_agent) requires wake authority
// (agent.lifecycle) in the author's hop ceiling, and for user principals also
// requires message authority (agent.message) in the hop ceiling, returning
// HTTP 400 when absent. Non-dispatch actions (message, github.comment) never
// wake via reuse, so they do not require either permission here.
func authorizeTriggerReuseSubject(
	w http.ResponseWriter,
	subjectMode string,
	hasDispatchAgent bool,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
) bool {
	if subjectMode != store.TriggerSubjectModeReuse || !hasDispatchAgent {
		return true
	}
	if !authz.EffectCeilingAllows(
		authz.UatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling),
		TriggerReuseWakePermission,
		false,
	) {
		apierr.ValidationError(w, "reuse requires wake authority", nil)
		return false
	}
	if prov.SourcePrincipalKind == store.DelegationPrincipalUser && !authz.EffectCeilingAllows(
		authz.UatHopEffectCeiling(prov.SourcePrincipalKind, prov.SourcePrincipalID, prov, ceiling),
		TriggerReuseMessagePermission,
		false,
	) {
		apierr.ValidationError(w, "reuse requires message authority", nil)
		return false
	}
	return true
}

// TriggerNotifyPatchSpec holds partial updates to a trigger's notify block.
type TriggerNotifyPatchSpec struct {
	OnOutcomes *[]string `json:"onOutcomes,omitempty"`
	UserNotice *bool     `json:"userNotice,omitempty"`
	AgentID    *string   `json:"agentId,omitempty"`
	AgentName  *string   `json:"agentName,omitempty"`
}

// UpdateTriggerRequest is the request body for PATCH /triggers/{id}.
type UpdateTriggerRequest struct {
	Name                    *string                  `json:"name,omitempty"`
	Description             *string                  `json:"description,omitempty"`
	Source                  *TriggerSourceSpec       `json:"source,omitempty"`
	Match                   *TriggerMatchPatchSpec   `json:"match,omitempty"`
	Action                  *TriggerActionSpec       `json:"action,omitempty"`
	Actions                 *[]TriggerActionSpec     `json:"actions,omitempty"`
	Subject                 *TriggerSubjectPatchSpec `json:"subject,omitempty"`
	MaxFiresPerMinute       *int                     `json:"maxFiresPerMinute,omitempty"`
	MaxConcurrentDispatches *int                     `json:"maxConcurrentDispatches,omitempty"`
	MaxEventAgeSeconds      *int                     `json:"maxEventAgeSeconds,omitempty"`
	IncludeAgentMessages    *bool                    `json:"includeAgentMessages,omitempty"`
	Notify                  *TriggerNotifyPatchSpec  `json:"notify,omitempty"`
	ExpectedRevision        *int64                   `json:"expectedRevision,omitempty"`
}

// HandleTriggers routes requests under
// /api/v1/projects/{projectId}/triggers[/{id}[/{action}]].
func (svc Service) HandleTriggers(w http.ResponseWriter, r *http.Request, projectID, triggerPath string) {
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

	pathParts := strings.SplitN(triggerPath, "/", 2)
	var authzAction authzkernel.Action
	authoring := false
	switch triggerPath {
	case "":
		switch r.Method {
		case http.MethodGet:
			authzAction = authzkernel.ActionList
		case http.MethodPost:
			authzAction = authzkernel.ActionCreate
			authoring = true
		default:
			apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
	case "dialects":
		if r.Method != http.MethodGet {
			apierr.MethodNotAllowed(w, http.MethodGet)
			return
		}
		authzAction = authzkernel.ActionRead
	case "simulate":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, http.MethodPost)
			return
		}
		authzAction = authzkernel.ActionRead
	case "validate":
		if r.Method != http.MethodPost {
			apierr.MethodNotAllowed(w, http.MethodPost)
			return
		}
		authzAction = authzkernel.ActionRead
	default:
		subAction := ""
		if len(pathParts) > 1 {
			subAction = pathParts[1]
		}
		switch subAction {
		case "":
			switch r.Method {
			case http.MethodGet:
				authzAction = authzkernel.ActionRead
			case http.MethodPatch:
				authzAction = authzkernel.ActionUpdate
				authoring = true
			case http.MethodDelete:
				authzAction = authzkernel.ActionDelete
			default:
				apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
				return
			}
		case "pause", "resume":
			if r.Method != http.MethodPost {
				apierr.MethodNotAllowed(w, http.MethodPost)
				return
			}
			authzAction = authzkernel.ActionUpdate
			authoring = subAction == "resume"
		case "history":
			if r.Method != http.MethodGet {
				apierr.MethodNotAllowed(w, http.MethodGet)
				return
			}
			authzAction = authzkernel.ActionRead
		case "render":
			if r.Method != http.MethodPost {
				apierr.MethodNotAllowed(w, http.MethodPost)
				return
			}
			authzAction = authzkernel.ActionRead
		default:
			apierr.NotFound(w, "Trigger action")
			return
		}
	}

	// Baseline agent floor (Stage 2 §4.3, ptone/scion#8065):
	// Agent callers below baseline (e.g. readonly, which lacks
	// agentAuthoringFloorScope) are refused on routes that create or widen
	// trigger authority:
	//   - POST  /triggers              (create, incl. preset apply)
	//   - PATCH /triggers/{id}         (update)
	//   - POST  /triggers/{id}/resume  (re-enable)
	// Reads (GET list/get/history, POST render) and authority-reducing routes
	// (POST pause, DELETE) stay at project:read.
	// When hub.rule_proposals is enabled for an agent caller, defer the
	// baseline authoring floor and deferred-credential checks to the direct
	// carve-out branch inside CreateTrigger/ResumeTrigger so readonly and
	// delegated agents can submit proposals (design §7.3 Q5, §3.7).
	deferAgentAuthoringChecks := svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(r.Context())
	if authoring && !deferAgentAuthoringChecks && !svc.d.CheckAgentAuthoringFloor(w, r) {
		return
	}
	if authoring && !deferAgentAuthoringChecks && !svc.d.AuthorizeDeferredAuthoringCredential(w, r) {
		return
	}
	if !svc.d.AuthorizeTriggerAccess(w, r, projectID, authzAction) {
		return
	}

	if triggerPath == "" {
		switch r.Method {
		case http.MethodGet:
			svc.ListTriggers(w, r, projectID)
		case http.MethodPost:
			svc.CreateTrigger(w, r, projectID)
		}
		return
	}
	if triggerPath == "dialects" {
		svc.listTriggerDialects(w, r, projectID)
		return
	}
	if triggerPath == "simulate" {
		svc.SimulateTriggers(w, r, projectID)
		return
	}
	if triggerPath == "validate" {
		svc.ValidateTriggerMatch(w, r, projectID)
		return
	}

	triggerID := pathParts[0]
	subAction := ""
	if len(pathParts) > 1 {
		subAction = pathParts[1]
	}
	switch subAction {
	case "":
		switch r.Method {
		case http.MethodGet:
			svc.GetTrigger(w, r, projectID, triggerID)
		case http.MethodPatch:
			svc.UpdateTrigger(w, r, projectID, triggerID)
		case http.MethodDelete:
			svc.DeleteTrigger(w, r, projectID, triggerID)
		}
	case "pause":
		svc.PauseTrigger(w, r, projectID, triggerID)
	case "resume":
		svc.ResumeTrigger(w, r, projectID, triggerID)
	case "history":
		svc.GetTriggerHistory(w, r, projectID, triggerID)
	case "render":
		svc.RenderTrigger(w, r, projectID, triggerID)
	}
}

func isDisallowedTriggerNameRune(r rune) bool {
	return r == '/' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func isDisallowedTriggerDescriptionRune(r rune) bool {
	if r == '\n' || r == '\r' || r == '\t' {
		return false
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func ValidateTriggerResourceName(raw string, maxLen int) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsFunc(raw, isDisallowedTriggerNameRune) {
		return "", errors.New("name must not contain '/' or control or format characters")
	}
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("name is required")
	}
	if len(name) > maxLen {
		return "", fmt.Errorf("name exceeds maximum length of %d characters", maxLen)
	}
	return name, nil
}

func ValidateTriggerResourceDescription(desc string, maxLen int) error {
	if len(desc) > maxLen {
		return fmt.Errorf("description exceeds maximum length of %d characters", maxLen)
	}
	if !utf8.ValidString(desc) || strings.ContainsFunc(desc, isDisallowedTriggerDescriptionRune) {
		return errors.New("description must not contain control or format characters")
	}
	return nil
}

func ValidateTriggerName(raw string) (string, error) {
	return ValidateTriggerResourceName(raw, maxTriggerNameLen)
}

func writeTriggerWebhookEndpointNotFound(w http.ResponseWriter) {
	apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeNotFound, "webhook endpoint not found", nil)
}

func TriggerSourceLimitMessage(d Deps, sourceKind string) string {
	if d != nil {
		if msg := d.TriggerSourceLimitMessage(sourceKind); msg != "" {
			return msg
		}
	}
	if policy, ok := trigger.LookupSourceKind(sourceKind); ok && policy.DisplayName != "" {
		return fmt.Sprintf("%s trigger source has reached the maximum of %d active triggers", policy.DisplayName, store.MaxActiveTriggersPerSource)
	}
	return fmt.Sprintf("webhook endpoint has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}

const maxReflectedSourceKindBytes = 64

func truncateReflectedSourceKind(sourceKind string) string {
	if len(sourceKind) <= maxReflectedSourceKindBytes {
		return sourceKind
	}
	cut := maxReflectedSourceKindBytes
	for cut > 0 && cut > maxReflectedSourceKindBytes-utf8.UTFMax && !utf8.RuneStart(sourceKind[cut]) {
		cut--
	}
	if cut == 0 || !utf8.RuneStart(sourceKind[cut]) {
		cut = maxReflectedSourceKindBytes
	}
	return sourceKind[:cut] + "..."
}

func UnsupportedTriggerSourceKindError(w http.ResponseWriter, sourceKind string) {
	apierr.ValidationError(w, fmt.Sprintf("unsupported source kind %q (supported: %s)",
		truncateReflectedSourceKind(sourceKind), strings.Join(trigger.SupportedAuthoringSourceKinds(), ", ")), nil)
}

func setTriggerETag(w http.ResponseWriter, rev int64) {
	w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprintf("%d", rev)))
}

// parseTriggerIfMatchRevision parses the If-Match header value as a positive
// integer revision number. Accepts formats: "42", `"42"` (quoted).
func parseTriggerIfMatchRevision(ifMatch string) (int64, error) {
	v := strings.Trim(ifMatch, `"`)
	v = strings.TrimSpace(v)
	if v == "" || v == "*" {
		return 0, fmt.Errorf("revision number required")
	}
	rev, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid revision number: %w", err)
	}
	if rev <= 0 {
		return 0, fmt.Errorf("revision must be a positive integer")
	}
	return rev, nil
}

// resolveTriggerExpectedRevision parses an optional If-Match header as a
// positive integer revision. When absent, it returns ownReadRevision so the
// handler keeps own-read CAS. When malformed, it writes 400 Bad Request and
// returns ok=false.
func resolveTriggerExpectedRevision(w http.ResponseWriter, r *http.Request, ownReadRevision int64) (int64, bool) {
	rawIfMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if rawIfMatch == "" {
		return ownReadRevision, true
	}
	expected, err := parseTriggerIfMatchRevision(rawIfMatch)
	if err != nil {
		apierr.BadRequest(w, "invalid If-Match header; expected integer revision")
		return 0, false
	}
	return expected, true
}

// WriteTriggerRevisionConflict writes a 409 revision_conflict response with
// currentRevision populated from a fresh post-rollback read of the trigger row
// (R-6). If the row was deleted concurrently or does not belong to projectID,
// it responds 404 Not Found. If the caller no longer has read access to the
// re-read row, it responds 409 without currentRevision.
func (svc Service) WriteTriggerRevisionConflict(w http.ResponseWriter, ctx context.Context, projectID, triggerID, message string) {
	var details map[string]interface{}
	if svc.d != nil {
		if st := svc.d.Store(); st != nil {
			cur, err := st.GetTrigger(ctx, triggerID)
			if errors.Is(err, store.ErrNotFound) {
				apierr.NotFound(w, "Trigger")
				return
			}
			if err == nil && cur != nil {
				if cur.ProjectID != projectID {
					apierr.NotFound(w, "Trigger")
					return
				}
				if svc.d.TriggerAccessDecision(ctx, projectID, authzkernel.ActionRead, cur) {
					details = map[string]interface{}{"currentRevision": cur.Revision}
				}
			}
		}
	}
	apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeRevisionConflict, message, details)
}

// ValidateTriggerActionCrossFields refuses action payloads carrying fields
// that do not belong to actionType rather than silently dropping them
// (P1c-1 rev-3 N2). Unknown action types return true here so the caller's
// action-type switch reports the unsupported action type error.
func ValidateTriggerActionCrossFields(w http.ResponseWriter, actionType string, spec *TriggerActionSpec) bool {
	if spec == nil {
		return true
	}
	var badField string
	switch actionType {
	case store.TriggerActionMessage:
		isOfflineStart := strings.TrimSpace(spec.Offline) == TriggerMessageOfflineStart
		switch {
		case spec.NameConflict != "":
			badField = "nameConflict"
		case spec.Template != "" && !isOfflineStart:
			badField = "template"
		case spec.Task != "":
			badField = "task"
		case spec.Branch != "":
			badField = "branch"
		case len(spec.Labels) > 0:
			badField = "labels"
		case spec.Ephemeral:
			badField = "ephemeral"
		case spec.GithubToken != "" && !isOfflineStart:
			badField = "githubToken"
		case spec.AgentRole != "" && !isOfflineStart:
			badField = "agentRole"
		case spec.AgentRoleSource != "" && !isOfflineStart:
			badField = "agentRoleSource"
		case spec.ReuseMessage != "":
			badField = "reuseMessage"
		case spec.AckComment != nil:
			badField = "ackComment"
		case spec.NoAuth && !isOfflineStart:
			badField = "noAuth"
		case spec.Body != "":
			badField = "body"
		case spec.Target != "":
			badField = "target"
		case spec.ReplyInThread:
			badField = "replyInThread"
		case spec.Emoji != "":
			badField = "emoji"
		case spec.EmojiName != "":
			badField = "emojiName"
		case spec.ByAnswer != nil:
			badField = "by_answer"
		}
	case store.TriggerActionDispatchAgent:
		if spec.History != nil {
			apierr.WriteError(w, http.StatusBadRequest, "history_unsupported_for_action",
				"action.history is not supported for dispatch_agent actions: history requires the target agent to already be a conversation participant",
				map[string]any{"field": "action.history"})
			return false
		}
		switch {
		case spec.AgentID != "":
			badField = "agentId"
		case spec.Message != "":
			badField = "message"
		case spec.Interrupt:
			badField = "interrupt"
		case spec.Plain:
			badField = "plain"
		case spec.Wake:
			badField = "wake"
		case spec.Offline != "":
			badField = "offline"
		case spec.QueueTTLSeconds != 0:
			badField = "queueTtlSeconds"
		case spec.Body != "":
			badField = "body"
		case spec.Target != "":
			badField = "target"
		case spec.ReplyInThread:
			badField = "replyInThread"
		case spec.Emoji != "":
			badField = "emoji"
		case spec.EmojiName != "":
			badField = "emojiName"
		case spec.ByAnswer != nil:
			badField = "by_answer"
		}
	case store.TriggerActionGitHubComment:
		switch {
		case spec.AgentID != "":
			badField = "agentId"
		case spec.AgentName != "":
			badField = "agentName"
		case spec.Message != "":
			badField = "message"
		case spec.Interrupt:
			badField = "interrupt"
		case spec.Plain:
			badField = "plain"
		case spec.Wake:
			badField = "wake"
		case spec.Offline != "":
			badField = "offline"
		case spec.QueueTTLSeconds != 0:
			badField = "queueTtlSeconds"
		case spec.History != nil:
			badField = "history"
		case spec.NameConflict != "":
			badField = "nameConflict"
		case spec.Template != "":
			badField = "template"
		case spec.Task != "":
			badField = "task"
		case spec.Branch != "":
			badField = "branch"
		case len(spec.Labels) > 0:
			badField = "labels"
		case spec.Ephemeral:
			badField = "ephemeral"
		case spec.GithubToken != "":
			badField = "githubToken"
		case spec.AgentRole != "":
			badField = "agentRole"
		case spec.AgentRoleSource != "":
			badField = "agentRoleSource"
		case spec.ReuseMessage != "":
			badField = "reuseMessage"
		case spec.AckComment != nil:
			badField = "ackComment"
		case spec.NoAuth:
			badField = "noAuth"
		case spec.Emoji != "":
			badField = "emoji"
		case spec.EmojiName != "":
			badField = "emojiName"
		case spec.ByAnswer != nil:
			badField = "by_answer"
		}
	case store.TriggerActionReact:
		switch {
		case spec.AgentID != "":
			badField = "agentId"
		case spec.AgentName != "":
			badField = "agentName"
		case spec.Message != "":
			badField = "message"
		case spec.Interrupt:
			badField = "interrupt"
		case spec.Plain:
			badField = "plain"
		case spec.Wake:
			badField = "wake"
		case spec.Offline != "":
			badField = "offline"
		case spec.QueueTTLSeconds != 0:
			badField = "queueTtlSeconds"
		case spec.History != nil:
			badField = "history"
		case spec.NameConflict != "":
			badField = "nameConflict"
		case spec.Template != "":
			badField = "template"
		case spec.Task != "":
			badField = "task"
		case spec.Branch != "":
			badField = "branch"
		case len(spec.Labels) > 0:
			badField = "labels"
		case spec.Ephemeral:
			badField = "ephemeral"
		case spec.GithubToken != "":
			badField = "githubToken"
		case spec.AgentRole != "":
			badField = "agentRole"
		case spec.AgentRoleSource != "":
			badField = "agentRoleSource"
		case spec.EffectiveAgentRole != "":
			badField = "effectiveAgentRole"
		case spec.ReuseMessage != "":
			badField = "reuseMessage"
		case spec.AckComment != nil:
			badField = "ackComment"
		case len(spec.UntrustedVars) > 0:
			badField = "untrustedVars"
		case spec.NoAuth:
			badField = "noAuth"
		case spec.Body != "":
			badField = "body"
		case spec.Target != "":
			badField = "target"
		case spec.ReplyInThread:
			badField = "replyInThread"
		case len(spec.Command) > 0:
			badField = "command"
		case spec.TimeoutSeconds != 0:
			badField = "timeoutSeconds"
		case len(spec.ContextAttributes) > 0:
			badField = "contextAttributes"
		case spec.CommandRedacted:
			badField = "commandRedacted"
		case spec.Argc != 0:
			badField = "argc"
		case spec.CommandSHA256 != "":
			badField = "commandSha256"
		case spec.EmojiName != "":
			badField = "emojiName"
		case len(spec.unknownFields) > 0:
			badField = spec.unknownFields[0]
		}
	default:
		return true
	}
	if badField != "" {
		apierr.ValidationError(w, fmt.Sprintf("action.%s is not supported for action type %q", badField, actionType), map[string]any{
			"field":      "action." + badField,
			"actionType": actionType,
		})
		return false
	}
	return true
}

func isTriggerMaxBytesError(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.Is(err, http.ErrBodyReadAfterClose) || errors.As(err, &maxBytesErr)
}

// ReadTriggerRequestJSON caps trigger and webhook-endpoint write request bodies
// at MaxTriggerRequestBodyBytes (64 KiB) via http.MaxBytesReader and maps
// *http.MaxBytesError to 413 payload_too_large.
func ReadTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, MaxTriggerRequestBodyBytes)
	}
	if err := apierr.ReadJSON(r, v); err != nil {
		if isTriggerMaxBytesError(err) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
				fmt.Sprintf("request body exceeds %d byte limit", MaxTriggerRequestBodyBytes), nil)
			return false
		}
		apierr.BadRequest(w, "Invalid JSON body: "+err.Error())
		return false
	}
	if r.Body != nil {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			if isTriggerMaxBytesError(err) {
				apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
					fmt.Sprintf("request body exceeds %d byte limit", MaxTriggerRequestBodyBytes), nil)
				return false
			}
			apierr.BadRequest(w, "Invalid JSON body: "+err.Error())
			return false
		}
	}
	return true
}

// TriggerAuditCause optionally attaches proposal/decision provenance to
// trigger mutation audits emitted during rule-proposal approval.
type TriggerAuditCause struct {
	ProposalID  string
	DecisionRef string
}

// TriggerTxHooks lets rule-proposal approval reuse the exact trigger authoring
// cores (create/update/pause/resume/delete) while wrapping proposal-specific
// in-tx checks (approver permission re-check, pending/expiry/digest, base
// revision + target projection digest), atomic single-use CAS transition, and
// proposal audit inside the same database transaction.
type TriggerTxHooks struct {
	BeforeTx    func(ctx context.Context)
	BeforeWrite func(tx store.Store) error
	AfterWrite  func(tx store.Store, triggerID string) error
	HandleTxErr func(w http.ResponseWriter, err error) bool
	AuditCause  *TriggerAuditCause
}

func (svc Service) CreateTrigger(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()
	identity := svc.identityFromContext(ctx)
	if identity == nil {
		apierr.Unauthorized(w)
		return
	}

	var (
		req     CreateTriggerRequest
		rawBody []byte
	)
	if svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(ctx) {
		var ok bool
		rawBody, ok = svc.d.ReadRawTriggerRequestJSON(w, r, &req)
		if !ok {
			return
		}
	} else {
		if !ReadTriggerRequestJSON(w, r, &req) {
			return
		}
	}

	tr, ok := svc.CreateTriggerCore(w, r, projectID, &req, rawBody, nil)
	if !ok {
		return
	}

	setTriggerETag(w, tr.Revision)
	resp := BuildTriggerResponse(svc.d.NewTriggerRevealer(ctx), *tr)
	warnings := svc.LintStoredTriggerRules(ctx, *tr)
	warnings = append(warnings, svc.d.TriggerSourceAuthoringWarnings(tr.SourceKind, tr.MatchTypes)...)
	resp.Warnings = warnings
	apierr.WriteJSON(w, http.StatusCreated, resp)
}

func (svc Service) CreateTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	req *CreateTriggerRequest,
	rawBody []byte,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	ctx := r.Context()
	identity := svc.identityFromContext(ctx)
	if identity == nil {
		apierr.Unauthorized(w)
		return nil, false
	}

	// Agent rule proposals flip (ptone/scion#10465, design §3.5–§3.7, §7):
	// Every create path passes through the single AgentAuthoringFlip gate.
	if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
		ProjectID:          projectID,
		Verb:               store.RuleProposalVerbCreate,
		RawPayload:         rawBody,
		CreateReq:          req,
		RequireCreateCheck: true,
		DeferredDirectAuth: true,
	}) == AgentAuthoringFlipHandled {
		return nil, false
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}

	name, err := ValidateTriggerName(req.Name)
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return nil, false
	}
	if err := ValidateTriggerResourceDescription(req.Description, MaxTriggerDescriptionLen); err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return nil, false
	}

	project, err := st.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "Project")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}

	sourceKind := strings.TrimSpace(req.Source.Kind)
	sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
	if !ok || !sourcePolicy.AuthoringSupported {
		UnsupportedTriggerSourceKindError(w, sourceKind)
		return nil, false
	}
	if !svc.d.SourceKindPolicyEnabled(ctx, sourcePolicy) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeExperimentDisabled,
			sourcePolicy.ExperimentDisabledMessage(sourceKind), nil)
		return nil, false
	}
	if !svc.d.ValidateTriggerSourceCreate(w, r, sourceKind, req.Source.ID) {
		return nil, false
	}

	explicitMatchDialect := req.Match != nil && req.Match.Rules == nil && strings.TrimSpace(req.Match.Dialect) != ""
	matchTypes, matchRules, ok := svc.WriteAndValidateTriggerMatch(w, ctx, projectID, req.Match, TriggerMatchValidationOpts{
		DefaultType:           DefaultMatchTypeForSourceKind(sourceKind),
		ExplicitScalarDialect: explicitMatchDialect,
		SourceKind:            sourceKind,
	})
	if !ok {
		return nil, false
	}
	var matchForm string
	if req.Match != nil && len(req.Match.Form) > 0 {
		matchForm, err = ValidateTriggerMatchForm(req.Match.Form)
		if err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return nil, false
		}
	}
	explicitSubjectDialect := req.Subject != nil && strings.TrimSpace(req.Subject.Dialect) != ""
	subjectDialect, subjectRule, subjectMode, coalesceSeconds, ok := svc.WriteAndValidateTriggerSubject(w, ctx, sourceKind, req.Subject, explicitSubjectDialect)
	if !ok {
		return nil, false
	}

	var resolvedSourceID string
	var ep *store.WebhookEndpoint
	if sourceKind == store.TriggerSourceKindWebhook {
		var ok bool
		ep, ok = svc.d.ResolveTriggerWebhookSource(w, r, projectID, req.Source.ID)
		if !ok {
			return nil, false
		}
		resolvedSourceID = ep.ID
	} else {
		var ok bool
		var createReactOnly bool
		if req.Actions != nil && len(*req.Actions) > 0 {
			createReactOnly = true
			for _, a := range *req.Actions {
				if strings.TrimSpace(a.Type) != store.TriggerActionReact {
					createReactOnly = false
					break
				}
			}
		} else if !IsZeroTriggerActionSpec(req.Action) {
			createReactOnly = strings.TrimSpace(req.Action.Type) == store.TriggerActionReact
		}
		authReq := r.WithContext(trigger.WithAuthoringActionsOnlyReact(r.Context(), createReactOnly))
		resolvedSourceID, ok = svc.d.AuthorizeTriggerSourceCreate(w, authReq, sourceKind, project, req.Source.ID)
		if !ok {
			return nil, false
		}
	}

	ceiling, prov, ok := svc.d.TriggerRevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionCreate)
	if !ok {
		return nil, false
	}

	var scalarAction *TriggerActionSpec
	if !IsZeroTriggerActionSpec(req.Action) {
		scalarAction = &req.Action
	}
	actionSpecs, _, ok := ResolveRequestTriggerActions(w, scalarAction, req.Actions, true)
	if !ok {
		return nil, false
	}
	if !authorizeTriggerReuseSubject(w, subjectMode, actionSpecsHasReusableAction(actionSpecs), ceiling, prov) {
		return nil, false
	}
	actions, _, ok := svc.AuthorizeTriggerActionSpecs(w, r, projectID, "", sourceKind, ep, matchTypes, subjectMode, actionSpecs, ceiling, prov)
	if !ok {
		return nil, false
	}
	if err := ValidateTriggerLimits(actionsHasReusableAction(actions), req.MaxFiresPerMinute, req.MaxConcurrentDispatches); err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return nil, false
	}
	maxEventAgeSeconds := 0
	if req.MaxEventAgeSeconds != nil {
		maxEventAgeSeconds = *req.MaxEventAgeSeconds
	}
	if err := ValidateTriggerMaxEventAge(maxEventAgeSeconds); err != nil {
		apierr.ValidationError(w, err.Error(), map[string]any{"field": "maxEventAgeSeconds"})
		return nil, false
	}
	notifyPolicy, ok := svc.d.AuthorizeTriggerNotifyAuthoring(w, r, projectID, sourceKind, req.Notify)
	if !ok {
		return nil, false
	}

	tr := store.Trigger{
		ID:                      api.NewUUID(),
		ProjectID:               projectID,
		Name:                    name,
		Description:             req.Description,
		SourceKind:              sourceKind,
		SourceID:                resolvedSourceID,
		MatchTypes:              matchTypes,
		MatchRules:              matchRules,
		MatchForm:               matchForm,
		Actions:                 actions,
		SubjectDialect:          subjectDialect,
		SubjectRule:             subjectRule,
		SubjectMode:             subjectMode,
		CoalesceWindowSeconds:   coalesceSeconds,
		MaxFiresPerMinute:       req.MaxFiresPerMinute,
		MaxConcurrentDispatches: req.MaxConcurrentDispatches,
		MaxEventAgeSeconds:      maxEventAgeSeconds,
		IncludeAgentMessages:    req.IncludeAgentMessages,
		Notify:                  notifyPolicy,
		Status:                  store.TriggerStatusActive,
		CreatedBy:               identity.ID(),
		InitiatorAttribution:    svc.d.NewInitiatorAttribution(ctx),
		AuthorityCeiling:        ceiling,
	}

	if hooks != nil && hooks.BeforeTx != nil {
		hooks.BeforeTx(ctx)
	}

	err = st.WithTx(ctx, func(tx store.Store) error {
		if hooks != nil && hooks.BeforeWrite != nil {
			if bErr := hooks.BeforeWrite(tx); bErr != nil {
				return bErr
			}
		}
		if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
			return lErr
		}
		if tr.SourceKind == store.TriggerSourceKindWebhook {
			if vErr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, tr.SourceID, ActionsRequireReplayProtection(tr.Actions)); vErr != nil {
				return vErr
			}
		}
		if sErr := svc.d.StampTrigger(ctx, tx, &tr); sErr != nil {
			return sErr
		}
		projCount, cErr := tx.CountTriggers(ctx, store.TriggerFilter{ProjectID: projectID})
		if cErr != nil {
			return cErr
		}
		if projCount >= store.MaxTriggersPerProject {
			return ErrTriggerProjectLimitExceeded
		}
		srcCount, cErr := tx.CountTriggers(ctx, store.TriggerFilter{
			ProjectID:  projectID,
			SourceKind: tr.SourceKind,
			SourceID:   tr.SourceID,
			Status:     store.TriggerStatusActive,
		})
		if cErr != nil {
			return cErr
		}
		if srcCount >= store.MaxActiveTriggersPerSource {
			return ErrTriggerSourceLimitExceeded
		}
		if actionsHasType(tr.Actions, store.TriggerActionExec) {
			if capErr := svc.d.CheckTriggerExecCapsInTx(ctx, tx, projectID, tr.Actions, ""); capErr != nil {
				return capErr
			}
		}
		if cErr := tx.CreateTrigger(ctx, &tr); cErr != nil {
			return cErr
		}
		var auditCause *TriggerAuditCause
		if hooks != nil {
			auditCause = hooks.AuditCause
		}
		if aErr := WriteTriggerAuthoringAudit(ctx, tx, TriggerMutationTypeCreate, svc.auditActorApplier(), TriggerAuthoringAuditInput{
			Trigger:        &tr,
			ChangedFields:  ChangedFieldsForCreate(&tr),
			RevisionBefore: 0,
			RevisionAfter:  tr.Revision,
			Reattributed:   false,
			AuditCause:     auditCause,
		}); aErr != nil {
			return aErr
		}
		if hooks != nil && hooks.AfterWrite != nil {
			if aErr := hooks.AfterWrite(tx, tr.ID); aErr != nil {
				return aErr
			}
		}
		return nil
	})
	if err != nil {
		if hooks != nil && hooks.HandleTxErr != nil && hooks.HandleTxErr(w, err) {
			return nil, false
		}
		if svc.d.WriteFixtureRootError(w, err) {
			return nil, false
		}
		switch {
		case errors.Is(err, errTriggerWebhookSourceNotFound):
			writeTriggerWebhookEndpointNotFound(w)
		case errors.Is(err, errTriggerSourceNotReplayProtected):
			apierr.WriteError(w, http.StatusBadRequest, "source_not_replay_protected",
				"dispatch_agent triggers require a replay-protected source", nil)
		case errors.Is(err, ErrTriggerProjectLimitExceeded):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d triggers", store.MaxTriggersPerProject), nil)
		case errors.Is(err, ErrTriggerSourceLimitExceeded):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				TriggerSourceLimitMessage(svc.d, tr.SourceKind), nil)
		case errors.Is(err, ErrTriggerExecProjectCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerProject), nil)
		case errors.Is(err, ErrTriggerExecTargetCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("target agent has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerTarget), nil)
		case errors.Is(err, store.ErrAlreadyExists):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"a trigger with this name already exists in this project", nil)
		default:
			apierr.WriteErrorFromErr(w, err, "")
		}
		return nil, false
	}

	return &tr, true
}

func (svc Service) listTriggerDialects(w http.ResponseWriter, r *http.Request, projectID string) {
	caps, err := svc.TriggerDialectCapabilities(r.Context(), projectID)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	apierr.WriteJSON(w, http.StatusOK, caps)
}

func (svc Service) ListTriggers(w http.ResponseWriter, r *http.Request, projectID string) {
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
	filter := store.TriggerFilter{
		ProjectID:  projectID,
		Name:       strings.TrimSpace(query.Get("name")),
		SourceKind: sourceKind,
		SourceID:   strings.TrimSpace(query.Get("sourceId")),
		Status:     strings.TrimSpace(query.Get("status")),
	}
	scope := ""
	if svc.isAgentCaller(ctx) {
		identity := svc.identityFromContext(ctx)
		if identity == nil || identity.ID() == "" {
			apierr.Unauthorized(w)
			return
		}
		filter.InitiatorAgentID = identity.ID()
		scope = "caller"
	}

	result, err := st.ListTriggers(ctx, filter, svc.d.ListOptionsFromQuery(query))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	var scopeCap *authz.Capabilities
	if identity := svc.identityFromContext(ctx); identity != nil {
		if authz := svc.d.Authz(); authz != nil {
			scopeCap = authz.ComputeScopeCapabilities(ctx, identity, "project", projectID, "trigger")
		}
	}

	apierr.WriteJSON(w, http.StatusOK, ListTriggersResponse{
		Scope:        scope,
		Triggers:     buildTriggerResponses(svc.d.NewTriggerRevealer(ctx), result.Items),
		NextCursor:   result.NextCursor,
		TotalCount:   result.TotalCount,
		ServerTime:   time.Now().UTC(),
		Capabilities: scopeCap,
	})
}

func (svc Service) GetTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeTriggerTargetRead(w, r, projectID, tr) {
		return
	}
	setTriggerETag(w, tr.Revision)
	apierr.WriteJSON(w, http.StatusOK, BuildTriggerResponse(svc.d.NewTriggerRevealer(r.Context()), *tr))
}

func (svc Service) AuthorizeStoredTriggerAction(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	prevSourceKind string,
	sourceKind string,
	ep *store.WebhookEndpoint,
	matchTypes []string,
	subjectMode string,
	actionType string,
	rawPayload string,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
) (string, *TriggerDispatchRoleChangeRecord, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return "", nil, false
	}
	spec := BuildTriggerActionSpecRaw(actionType, rawPayload)
	if sourcePolicy, ok := trigger.LookupSourceKind(sourceKind); ok && sourcePolicy.NonDispatchMessageOnly {
		if actionType != store.TriggerActionMessage {
			apierr.ValidationError(w, fmt.Sprintf("%s triggers only support non-dispatch message actions", sourceKind), map[string]any{
				"field":      "actions",
				"actionType": actionType,
			})
			return "", nil, false
		}
		if trigger.ActionIsDispatchClass(store.TriggerAction{Type: actionType, Payload: rawPayload}) || spec.Wake {
			apierr.ValidationError(w, fmt.Sprintf("%s triggers do not allow dispatch-class or wake message actions", sourceKind), map[string]any{
				"field":      "actions",
				"actionType": actionType,
			})
			return "", nil, false
		}
	}
	switch actionType {
	case store.TriggerActionMessage:
		var prev *firepayload.DispatchAgentEventPayload
		if trigger.ActionIsDispatchClass(store.TriggerAction{Type: actionType, Payload: rawPayload}) {
			var p firepayload.DispatchAgentEventPayload
			if json.Unmarshal([]byte(rawPayload), &p) == nil {
				prev = &p
			}
		}
		payload, changed, cause, ok := svc.d.AuthorizeTriggerMessageAuthoring(
			w, r, projectID, prevSourceKind, sourceKind, ep, &spec, ceiling, prov, prev, TriggerDispatchPairByIndex,
		)
		if !ok {
			return "", nil, false
		}
		if prev == nil {
			return payload, nil, true
		}
		return payload, &TriggerDispatchRoleChangeRecord{
			Prev:    prev,
			Mode:    TriggerDispatchPairByIndex,
			Changed: changed,
			Cause:   cause,
		}, true
	case store.TriggerActionDispatchAgent:
		var prev *firepayload.DispatchAgentEventPayload
		var p firepayload.DispatchAgentEventPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			prev = &p
		}
		payload, changed, cause, ok := svc.d.AuthorizeTriggerDispatchAgentAuthoring(
			w, r, projectID, prevSourceKind, sourceKind, ep, &spec, ceiling, prov, prev, TriggerDispatchPairByIndex,
		)
		if !ok {
			return "", nil, false
		}
		return payload, &TriggerDispatchRoleChangeRecord{
			Prev:    prev,
			Mode:    TriggerDispatchPairByIndex,
			Changed: changed,
			Cause:   cause,
		}, true
	case store.TriggerActionExec:
		payload, _, ok := svc.d.AuthorizeTriggerExecAuthoring(w, r, projectID, sourceKind, ep, subjectMode, &spec, ceiling, prov)
		return payload, nil, ok
	case store.TriggerActionGitHubComment:
		payload, ok := svc.d.AuthorizeTriggerGitHubCommentAuthoring(w, r, projectID, sourceKind, matchTypes, &spec)
		return payload, nil, ok
	case store.TriggerActionReact:
		payload, ok := svc.d.AuthorizeTriggerReactAuthoring(w, r, projectID, sourceKind, &spec)
		return payload, nil, ok
	default:
		apierr.ValidationError(w, fmt.Sprintf("unsupported action type %q (supported: %s, %s, %s, %s, %s)",
			actionType, store.TriggerActionMessage, store.TriggerActionDispatchAgent, store.TriggerActionExec, store.TriggerActionGitHubComment, store.TriggerActionReact), nil)
		return "", nil, false
	}
}

func (svc Service) UpdateTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	var (
		req     UpdateTriggerRequest
		decoded bool
	)
	if svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(ctx) {
		// R2: proposals require read access to the target (same 403/404 as GET).
		if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
			return
		}
		rawBody, ok := svc.d.ReadRawTriggerRequestJSON(w, r, &req)
		if !ok {
			return
		}
		decoded = true
		if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
			ProjectID:  projectID,
			Verb:       store.RuleProposalVerbUpdate,
			Target:     tr,
			RawPayload: rawBody,
			UpdateReq:  &req,
		}) == AgentAuthoringFlipHandled {
			return
		}
	}
	if !svc.d.AuthorizeTriggerEditRow(w, r, projectID, authzkernel.ActionUpdate, tr) {
		return
	}

	if !decoded {
		if !ReadTriggerRequestJSON(w, r, &req) {
			return
		}
	}

	if rawIfMatch := strings.TrimSpace(r.Header.Get("If-Match")); rawIfMatch != "" {
		expected, pErr := parseTriggerIfMatchRevision(rawIfMatch)
		if pErr != nil {
			apierr.BadRequest(w, "invalid If-Match header; expected integer revision")
			return
		}
		if expected != tr.Revision {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeRevisionConflict,
				"trigger revision mismatch; refresh and retry",
				map[string]interface{}{"currentRevision": tr.Revision})
			return
		}
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != tr.Revision {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeRevisionConflict,
			"trigger revision mismatch; refresh and retry",
			map[string]interface{}{"currentRevision": tr.Revision})
		return
	}

	updated, ok := svc.UpdateTriggerCore(w, r, projectID, tr, &req, tr.Revision, nil)
	if !ok {
		return
	}

	setTriggerETag(w, updated.Revision)
	resp := BuildTriggerResponse(svc.d.NewTriggerRevealer(ctx), *updated)
	warnings := svc.LintStoredTriggerRules(ctx, *updated)
	if req.Match != nil {
		warnings = append(warnings, svc.d.TriggerSourceAuthoringWarnings(updated.SourceKind, updated.MatchTypes)...)
	}
	resp.Warnings = warnings
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (svc Service) UpdateTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	req *UpdateTriggerRequest,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	ctx := r.Context()
	// Defense-in-depth structural gate: every UpdateTrigger sink passes through
	// AgentAuthoringFlip (no-op for user callers and flag-off; refuses any
	// un-flipped flag-on agent caller).
	if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
		ProjectID:         projectID,
		Verb:              store.RuleProposalVerbUpdate,
		Target:            tr,
		RefuseIfNotDirect: true,
		RefuseField:       "trigger",
		RefuseMessage:     "submit trigger updates as a proposal via PATCH /triggers/{id}",
	}) == AgentAuthoringFlipHandled {
		return nil, false
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}

	triggerID := tr.ID
	prevAuthzRev := tr.AuthorizationRevision
	oldSourceID := tr.SourceID
	oldSourceKind := tr.SourceKind
	oldActions, oldActionsErr := TriggerActions(*tr)

	var fields store.TriggerFieldMask
	changesFutureDispatch := false
	var resolvedEP *store.WebhookEndpoint

	if req.Name != nil {
		name, err := ValidateTriggerName(*req.Name)
		if err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return nil, false
		}
		if name != tr.Name {
			tr.Name = name
			fields.Name = true
		}
	}
	if req.Description != nil {
		if err := ValidateTriggerResourceDescription(*req.Description, MaxTriggerDescriptionLen); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return nil, false
		}
		if *req.Description != tr.Description {
			tr.Description = *req.Description
			fields.Description = true
		}
	}
	if req.Source != nil {
		sourceKind := strings.TrimSpace(req.Source.Kind)
		if sourceKind == store.TriggerSourceKindWebhook {
			ep, ok := svc.d.ResolveTriggerWebhookSource(w, r, projectID, req.Source.ID)
			if !ok {
				return nil, false
			}
			resolvedEP = ep
			tr.SourceKind = store.TriggerSourceKindWebhook
			tr.SourceID = ep.ID
		} else {
			sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
			if !ok || !sourcePolicy.AuthoringSupported {
				UnsupportedTriggerSourceKindError(w, sourceKind)
				return nil, false
			}
			if !svc.d.SourceKindPolicyEnabled(ctx, sourcePolicy) {
				apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeExperimentDisabled,
					sourcePolicy.ExperimentDisabledMessage(sourceKind), nil)
				return nil, false
			}
			matchTypesProvided := req.Match != nil && req.Match.Types != nil && len(*req.Match.Types) > 0
			var updateReactOnly bool
			switch {
			case req.Actions != nil && len(*req.Actions) > 0:
				updateReactOnly = true
				for _, a := range *req.Actions {
					if strings.TrimSpace(a.Type) != store.TriggerActionReact {
						updateReactOnly = false
						break
					}
				}
			case req.Action != nil && !IsZeroTriggerActionSpec(*req.Action):
				updateReactOnly = strings.TrimSpace(req.Action.Type) == store.TriggerActionReact
			default:
				existingActions, actErr := trigger.Actions(*tr)
				updateReactOnly = actErr == nil && len(existingActions) > 0
				for _, a := range existingActions {
					if a.Type != store.TriggerActionReact {
						updateReactOnly = false
						break
					}
				}
			}
			authReq := r.WithContext(trigger.WithAuthoringActionsOnlyReact(r.Context(), updateReactOnly))
			resolvedSourceID, ok := svc.d.ValidateAndAuthorizeTriggerSourceUpdate(w, authReq, sourceKind, projectID, oldSourceKind, req.Source.ID, matchTypesProvided)
			if !ok {
				return nil, false
			}
			tr.SourceKind = sourceKind
			tr.SourceID = resolvedSourceID
		}
		fields.SourceKind = true
		fields.SourceID = true
		changesFutureDispatch = true
	}
	if req.Match != nil {
		var patchDialect, patchExpr string
		if req.Match.Dialect != nil {
			patchDialect = *req.Match.Dialect
		}
		if req.Match.Expr != nil {
			patchExpr = *req.Match.Expr
		}
		if req.Match.Rules != nil && HasAmbiguousScalarWithRules(patchDialect, patchExpr) {
			WriteAmbiguousTriggerMatchError(w)
			return nil, false
		}
		existingRules, existingRulesErr := TriggerMatchRules(*tr)
		merged := TriggerMatchSpec{
			Types: tr.MatchTypes,
		}
		if req.Match.Types != nil {
			if len(*req.Match.Types) == 0 {
				apierr.ValidationError(w, "match.types must contain at least 1 entry", nil)
				return nil, false
			}
			merged.Types = *req.Match.Types
			fields.MatchTypes = true
		}
		explicitMatchDialect := false
		updatingRules := false
		switch {
		case req.Match.Rules != nil:
			merged.Rules = *req.Match.Rules
			updatingRules = true
		case req.Match.Expr != nil || strings.TrimSpace(patchDialect) != "":
			updatingRules = true
			if existingRulesErr != nil {
				if req.Match.Expr == nil {
					WriteCorruptTriggerMatchRulesError(w)
					return nil, false
				}
			} else {
				if req.Match.Expr == nil && len(existingRules) > 1 {
					WriteAmbiguousTriggerMatchError(w)
					return nil, false
				}
				if len(existingRules) == 1 {
					merged.Dialect = existingRules[0].Dialect
					merged.Expr = existingRules[0].Expr
				}
			}
			if req.Match.Dialect != nil {
				merged.Dialect = *req.Match.Dialect
				explicitMatchDialect = strings.TrimSpace(*req.Match.Dialect) != ""
			}
			if req.Match.Expr != nil {
				merged.Expr = *req.Match.Expr
			}
		default:
			if existingRulesErr != nil {
				WriteCorruptTriggerMatchRulesError(w)
				return nil, false
			}
			merged.Rules = triggerRulesToSpecs(existingRules)
		}
		matchTypes, matchRules, ok := svc.WriteAndValidateTriggerMatch(w, ctx, projectID, &merged, TriggerMatchValidationOpts{
			ExplicitScalarDialect:    explicitMatchDialect,
			SourceKind:               tr.SourceKind,
			AllowStoredAdmissionSkip: tr.SourceKind == oldSourceKind,
			StoredRules:              existingRules,
		})
		if !ok {
			return nil, false
		}
		tr.MatchTypes = matchTypes
		if updatingRules {
			tr.MatchRules = matchRules
			tr.MatchRulesCorrupt = false
			tr.MatchDialect = ""
			tr.MatchRule = ""
			fields.MatchRules = true
			fields.MatchDialect = true
			fields.MatchRule = true
		}
		if req.Match.Form.Set {
			validatedForm, fErr := ValidateTriggerMatchForm(req.Match.Form.Raw)
			if fErr != nil {
				apierr.ValidationError(w, fErr.Error(), nil)
				return nil, false
			}
			tr.MatchForm = validatedForm
			fields.MatchForm = true
		} else if updatingRules || fields.MatchTypes {
			// Any hand edit to match rules or types clears the stored preset form (§9.2).
			tr.MatchForm = ""
			fields.MatchForm = true
		}
		if fields.MatchTypes || fields.MatchRules {
			changesFutureDispatch = true
		}
	}
	if req.Subject != nil {
		merged := TriggerSubjectSpec{
			Dialect:        tr.SubjectDialect,
			Expr:           tr.SubjectRule,
			Mode:           tr.SubjectMode,
			CoalesceWindow: FormatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
		}
		if req.Subject.Dialect != nil {
			merged.Dialect = *req.Subject.Dialect
			fields.SubjectDialect = true
		}
		if req.Subject.Expr != nil {
			merged.Expr = *req.Subject.Expr
			fields.SubjectRule = true
		}
		if req.Subject.Mode != nil {
			merged.Mode = *req.Subject.Mode
			fields.SubjectMode = true
		}
		if req.Subject.CoalesceWindow != nil {
			merged.CoalesceWindow = *req.Subject.CoalesceWindow
			fields.CoalesceWindowSeconds = true
		}
		explicitSubjectDialect := req.Subject.Dialect != nil && strings.TrimSpace(*req.Subject.Dialect) != ""
		subjectDialect, subjectRule, subjectMode, coalesceSeconds, ok := svc.WriteAndValidateTriggerSubject(w, ctx, tr.SourceKind, &merged, explicitSubjectDialect)
		if !ok {
			return nil, false
		}
		tr.SubjectDialect = subjectDialect
		tr.SubjectRule = subjectRule
		tr.SubjectMode = subjectMode
		tr.CoalesceWindowSeconds = coalesceSeconds
		if fields.SubjectDialect || fields.SubjectRule || fields.SubjectMode || fields.CoalesceWindowSeconds {
			changesFutureDispatch = true
		}
	}
	reqActionSpecs, updatingActions, ok := ResolveRequestTriggerActions(w, req.Action, req.Actions, false)
	if !ok {
		return nil, false
	}
	if updatingActions {
		for _, spec := range reqActionSpecs {
			actionType := strings.TrimSpace(spec.Type)
			if actionType != store.TriggerActionMessage &&
				actionType != store.TriggerActionDispatchAgent &&
				actionType != store.TriggerActionExec &&
				actionType != store.TriggerActionGitHubComment &&
				actionType != store.TriggerActionReact {
				apierr.ValidationError(w, fmt.Sprintf("unsupported action type %q (supported: %s, %s, %s, %s, %s)",
					actionType, store.TriggerActionMessage, store.TriggerActionDispatchAgent, store.TriggerActionExec, store.TriggerActionGitHubComment, store.TriggerActionReact), nil)
				return nil, false
			}
		}
		fields.Actions = true
		fields.ActionType = true
		fields.ActionPayload = true
		changesFutureDispatch = true
	}

	if req.MaxFiresPerMinute != nil {
		if *req.MaxFiresPerMinute != tr.MaxFiresPerMinute {
			tr.MaxFiresPerMinute = *req.MaxFiresPerMinute
			fields.MaxFiresPerMinute = true
		}
	}
	if req.MaxConcurrentDispatches != nil {
		if *req.MaxConcurrentDispatches != tr.MaxConcurrentDispatches {
			tr.MaxConcurrentDispatches = *req.MaxConcurrentDispatches
			fields.MaxConcurrentDispatches = true
		}
	}
	if req.MaxEventAgeSeconds != nil {
		if err := ValidateTriggerMaxEventAge(*req.MaxEventAgeSeconds); err != nil {
			apierr.ValidationError(w, err.Error(), map[string]any{"field": "maxEventAgeSeconds"})
			return nil, false
		}
		if *req.MaxEventAgeSeconds != tr.MaxEventAgeSeconds {
			tr.MaxEventAgeSeconds = *req.MaxEventAgeSeconds
			fields.MaxEventAgeSeconds = true
		}
	}
	if req.IncludeAgentMessages != nil {
		if *req.IncludeAgentMessages != tr.IncludeAgentMessages {
			tr.IncludeAgentMessages = *req.IncludeAgentMessages
			fields.IncludeAgentMessages = true
		}
	}
	if req.MaxFiresPerMinute != nil || req.MaxConcurrentDispatches != nil || updatingActions {
		hasDispatch := false
		if updatingActions {
			hasDispatch = actionSpecsHasReusableAction(reqActionSpecs)
		} else if oldActionsErr == nil {
			hasDispatch = actionsHasReusableAction(oldActions)
		}
		if err := ValidateTriggerLimits(hasDispatch, tr.MaxFiresPerMinute, tr.MaxConcurrentDispatches); err != nil {
			apierr.ValidationError(w, err.Error(), nil)
			return nil, false
		}
	}

	var mergedNotifySpec *TriggerNotifySpec
	if req.Notify != nil {
		merged := &TriggerNotifySpec{}
		if tr.Notify != nil {
			if len(tr.Notify.OnOutcomes) > 0 {
				merged.OnOutcomes = append([]string(nil), tr.Notify.OnOutcomes...)
			}
			if tr.Notify.UserNotice != nil {
				v := *tr.Notify.UserNotice
				merged.UserNotice = &v
			}
			merged.AgentID = tr.Notify.AgentID
			merged.AgentName = tr.Notify.AgentName
		}
		if req.Notify.OnOutcomes != nil {
			merged.OnOutcomes = append([]string(nil), (*req.Notify.OnOutcomes)...)
		}
		if req.Notify.UserNotice != nil {
			v := *req.Notify.UserNotice
			merged.UserNotice = &v
		}
		if req.Notify.AgentID != nil || req.Notify.AgentName != nil {
			var newID, newName string
			if req.Notify.AgentID != nil {
				newID = strings.TrimSpace(*req.Notify.AgentID)
			}
			if req.Notify.AgentName != nil {
				newName = strings.TrimSpace(*req.Notify.AgentName)
			}
			merged.AgentID = newID
			merged.AgentName = newName
		}
		mergedNotifySpec = merged
		fields.Notify = true
		changesFutureDispatch = true
	}

	var newAttr *store.InitiatorAttribution
	var roleChangeRecords []TriggerDispatchRoleChangeRecord
	if changesFutureDispatch {
		// Re-authorizing future dispatch requires the editor to hold access to
		// both the source and EVERY target action of the resulting trigger, and
		// re-validates stored match/subject rules not already compiled above.
		if req.Source == nil {
			if tr.SourceKind == store.TriggerSourceKindWebhook {
				ep, ok := svc.d.ResolveTriggerWebhookSource(w, r, projectID, tr.SourceID)
				if !ok {
					return nil, false
				}
				resolvedEP = ep
			} else {
				sourcePolicy, ok := trigger.LookupSourceKind(tr.SourceKind)
				if !ok || !sourcePolicy.AuthoringSupported {
					UnsupportedTriggerSourceKindError(w, tr.SourceKind)
					return nil, false
				}
				if !svc.d.ReauthorizeStoredTriggerSource(w, r, tr.SourceKind, projectID, tr) {
					return nil, false
				}
			}
		}
		if req.Match == nil {
			existingRules, rErr := TriggerMatchRules(*tr)
			if rErr != nil {
				WriteCorruptTriggerMatchRulesError(w)
				return nil, false
			}
			if _, _, ok := svc.WriteAndValidateTriggerMatch(w, ctx, projectID, &TriggerMatchSpec{
				Types: tr.MatchTypes,
				Rules: triggerRulesToSpecs(existingRules),
			}, TriggerMatchValidationOpts{
				SourceKind:               tr.SourceKind,
				AllowStoredAdmissionSkip: tr.SourceKind == oldSourceKind,
				StoredRules:              existingRules,
			}); !ok {
				return nil, false
			}
		}
		if req.Subject == nil {
			if _, _, _, _, ok := svc.WriteAndValidateTriggerSubject(w, ctx, tr.SourceKind, &TriggerSubjectSpec{
				Dialect:        tr.SubjectDialect,
				Expr:           tr.SubjectRule,
				Mode:           tr.SubjectMode,
				CoalesceWindow: FormatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
			}, false); !ok {
				return nil, false
			}
		}
		ceiling, prov, ok := svc.d.TriggerRevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionUpdate)
		if !ok {
			return nil, false
		}
		hasDispatchAgent := actionsHasReusableAction(oldActions)
		if updatingActions {
			hasDispatchAgent = actionSpecsHasReusableAction(reqActionSpecs)
		}
		if !authorizeTriggerReuseSubject(w, tr.SubjectMode, hasDispatchAgent, ceiling, prov) {
			return nil, false
		}
		if !updatingActions && oldActionsErr == nil {
			if !svc.d.ValidateTriggerSourceChangeWithoutActions(w, r, tr.SourceKind, oldSourceKind, tr, oldActions) {
				return nil, false
			}
		}
		if oldActionsErr == nil {
			for _, oldAct := range oldActions {
				if oldAct.Type != store.TriggerActionExec {
					continue
				}
				prevLive, ok := svc.d.AuthorizeStoredExecTargetForUpdate(w, r, projectID, firepayload.ExecPayloadTarget(oldAct.Payload))
				if !ok {
					return nil, false
				}
				if !prevLive {
					if !updatingActions {
						apierr.ValidationError(w, "retargeting an exec trigger whose previous target was deleted requires command", nil)
						return nil, false
					}
					for _, ns := range reqActionSpecs {
						if strings.TrimSpace(ns.Type) == store.TriggerActionExec && len(ns.Command) == 0 {
							apierr.ValidationError(w, "retargeting an exec trigger whose previous target was deleted requires command", nil)
							return nil, false
						}
					}
				}
			}
		} else if updatingActions {
			// L-1: fail closed when replacing corrupt stored actions. Re-authorize
			// agent.attach on the legacy ActionPayload exec target as a floor, and
			// refuse with 403 when no target can be determined.
			legacyTarget := firepayload.ExecPayloadTarget(tr.ActionPayload)
			if legacyTarget == "" {
				apierr.Forbidden(w)
				return nil, false
			}
			prevLive, ok := svc.d.AuthorizeStoredExecTargetForUpdate(w, r, projectID, legacyTarget)
			if !ok {
				return nil, false
			}
			if !prevLive {
				for _, ns := range reqActionSpecs {
					if strings.TrimSpace(ns.Type) == store.TriggerActionExec && len(ns.Command) == 0 {
						apierr.ValidationError(w, "retargeting an exec trigger whose previous target was deleted requires command", nil)
						return nil, false
					}
				}
			}
		}
		if updatingActions {
			var prevActions []store.TriggerAction
			if oldActionsErr == nil {
				prevActions = oldActions
			}
			newActions, records, ok := svc.AuthorizeTriggerActionSpecs(w, r, projectID, oldSourceKind, tr.SourceKind, resolvedEP, tr.MatchTypes, tr.SubjectMode, reqActionSpecs, ceiling, prov, prevActions...)
			if !ok {
				return nil, false
			}
			roleChangeRecords = records
			tr.Actions = newActions
			tr.ActionsCorrupt = false
			tr.ActionType = ""
			tr.ActionPayload = ""
		} else {
			if oldActionsErr != nil {
				writeCorruptTriggerActionsError(w)
				return nil, false
			}
			normalizedActions, records, ok := svc.AuthorizeStoredTriggerActions(w, r, projectID, oldSourceKind, tr.SourceKind, resolvedEP, tr.MatchTypes, tr.SubjectMode, oldActions, ceiling, prov)
			if !ok {
				return nil, false
			}
			roleChangeRecords = records
			tr.Actions = normalizedActions
			tr.ActionsCorrupt = false
			tr.ActionType = ""
			tr.ActionPayload = ""
			fields.Actions = true
			fields.ActionType = true
			fields.ActionPayload = true
		}
		if mergedNotifySpec != nil {
			normalizedNotify, ok := svc.d.AuthorizeTriggerNotifyAuthoring(w, r, projectID, tr.SourceKind, mergedNotifySpec)
			if !ok {
				return nil, false
			}
			tr.Notify = normalizedNotify
		} else if tr.Notify != nil && (tr.Notify.AgentID != "" || tr.Notify.AgentName != "") {
			storedSpec := &TriggerNotifySpec{
				OnOutcomes: tr.Notify.OnOutcomes,
				UserNotice: tr.Notify.UserNotice,
				AgentID:    tr.Notify.AgentID,
				AgentName:  tr.Notify.AgentName,
			}
			normalizedNotify, ok := svc.d.AuthorizeTriggerNotifyAuthoring(w, r, projectID, tr.SourceKind, storedSpec)
			if !ok {
				return nil, false
			}
			tr.Notify = normalizedNotify
			fields.Notify = true
		}
		resultingMatchRules, rErr := TriggerMatchRules(*tr)
		if rErr != nil {
			WriteCorruptTriggerMatchRulesError(w)
			return nil, false
		}
		attr, ok := svc.ReattributeTriggerRevision(w, ctx, projectID, tr, resultingMatchRules, ceiling)
		if !ok {
			return nil, false
		}
		newAttr = &attr
	}

	// No-op PATCH: no fields changed and no re-attribution needed. Skip the DB
	// write and emit no mutation audit record (ptone/scion#9827).
	if fields == (store.TriggerFieldMask{}) && newAttr == nil && hooks == nil {
		return tr, true
	}

	if hooks != nil && hooks.BeforeTx != nil {
		hooks.BeforeTx(ctx)
	}

	err := st.WithTx(ctx, func(tx store.Store) error {
		if changesFutureDispatch || hooks != nil {
			if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
				return lErr
			}
		}
		if hooks != nil && hooks.BeforeWrite != nil {
			if bErr := hooks.BeforeWrite(tx); bErr != nil {
				return bErr
			}
		}
		if changesFutureDispatch {
			if tr.SourceKind == store.TriggerSourceKindWebhook {
				if vErr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, tr.SourceID, ActionsRequireReplayProtection(tr.Actions)); vErr != nil {
					return vErr
				}
			}
			if tr.Status == store.TriggerStatusActive &&
				(tr.SourceID != oldSourceID || tr.SourceKind != oldSourceKind) {
				srcCount, cErr := tx.CountTriggers(ctx, store.TriggerFilter{
					ProjectID:  projectID,
					SourceKind: tr.SourceKind,
					SourceID:   tr.SourceID,
					Status:     store.TriggerStatusActive,
				})
				if cErr != nil {
					return cErr
				}
				if srcCount >= store.MaxActiveTriggersPerSource {
					return ErrTriggerSourceLimitExceeded
				}
			}
			if tr.Status == store.TriggerStatusActive && actionsHasType(tr.Actions, store.TriggerActionExec) {
				if capErr := svc.d.CheckTriggerExecCapsInTx(ctx, tx, projectID, tr.Actions, tr.ID); capErr != nil {
					return capErr
				}
			}
		}
		if uErr := tx.UpdateTrigger(ctx, tr, fields, expectedRevision, newAttr); uErr != nil {
			return uErr
		}
		var auditCause *TriggerAuditCause
		if hooks != nil {
			auditCause = hooks.AuditCause
		}
		if aErr := WriteTriggerAuthoringAudit(ctx, tx, TriggerMutationTypeUpdate, svc.auditActorApplier(), TriggerAuthoringAuditInput{
			Trigger:        tr,
			ChangedFields:  ChangedFieldsFromMask(fields),
			RevisionBefore: expectedRevision,
			RevisionAfter:  tr.Revision,
			Reattributed:   newAttr != nil,
			AuditCause:     auditCause,
		}); aErr != nil {
			return aErr
		}
		if hooks != nil && hooks.AfterWrite != nil {
			if aErr := hooks.AfterWrite(tx, tr.ID); aErr != nil {
				return aErr
			}
		}
		return nil
	})
	if err != nil {
		if hooks != nil && hooks.HandleTxErr != nil && hooks.HandleTxErr(w, err) {
			return nil, false
		}
		switch {
		case errors.Is(err, errTriggerWebhookSourceNotFound):
			writeTriggerWebhookEndpointNotFound(w)
		case errors.Is(err, errTriggerSourceNotReplayProtected):
			apierr.WriteError(w, http.StatusBadRequest, "source_not_replay_protected",
				"dispatch_agent triggers require a replay-protected source", nil)
		case errors.Is(err, store.ErrRevisionConflict):
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger was concurrently modified; refresh and retry")
		case errors.Is(err, ErrTriggerSourceLimitExceeded):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				TriggerSourceLimitMessage(svc.d, tr.SourceKind), nil)
		case errors.Is(err, ErrTriggerExecProjectCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerProject), nil)
		case errors.Is(err, ErrTriggerExecTargetCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("target agent has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerTarget), nil)
		case errors.Is(err, store.ErrAlreadyExists):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"a trigger with this name already exists in this project", nil)
		default:
			apierr.WriteErrorFromErr(w, err, "")
		}
		return nil, false
	}

	if changesFutureDispatch {
		if oldActionsErr == nil {
			svc.d.EmitTriggerAgentRoleChangeAudits(ctx, projectID, triggerID, tr.Actions, roleChangeRecords)
		}
		svc.d.InvalidateTriggerRuleCache(projectID, triggerID, int64(prevAuthzRev))
	}

	return tr, true
}

func (svc Service) PauseTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(ctx) {
		// R2: proposals require read access to the target (same 403/404 as GET).
		if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
			return
		}
		en := false
		if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
			ProjectID:    projectID,
			Verb:         store.RuleProposalVerbEnable,
			Target:       tr,
			RawPayload:   []byte(`{"enabled":false}`),
			EnableTarget: &en,
		}) == AgentAuthoringFlipHandled {
			return
		}
	}
	if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionUpdate, tr) {
		return
	}
	expectedRevision, ok := resolveTriggerExpectedRevision(w, r, tr.Revision)
	if !ok {
		return
	}
	if tr.Status != store.TriggerStatusActive {
		if expectedRevision != tr.Revision {
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger revision mismatch; refresh and retry")
			return
		}
		apierr.ValidationError(w, "only active triggers can be paused", nil)
		return
	}

	paused, ok := svc.PauseTriggerCore(w, r, projectID, tr, expectedRevision, nil)
	if !ok {
		return
	}

	setTriggerETag(w, paused.Revision)
	apierr.WriteJSON(w, http.StatusOK, BuildTriggerResponse(svc.d.NewTriggerRevealer(ctx), *paused))
}

func (svc Service) PauseTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	ctx := r.Context()
	// Defense-in-depth structural gate: every UpdateTriggerStatus sink passes
	// through AgentAuthoringFlip (no-op for users, flag-off, and keep_direct).
	en := false
	if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
		ProjectID:         projectID,
		Verb:              store.RuleProposalVerbEnable,
		Target:            tr,
		EnableTarget:      &en,
		RefuseIfNotDirect: true,
		RefuseField:       "trigger",
		RefuseMessage:     "submit trigger pause as a proposal via POST /triggers/{id}/pause",
	}) == AgentAuthoringFlipHandled {
		return nil, false
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}

	triggerID := tr.ID
	audit := svc.d.NewTriggerAudit(ctx, TriggerMutationTypePause, triggerID)
	if audit == nil {
		apierr.InternalError(w)
		return nil, false
	}
	afterSummary := map[string]any{
		"project_id": projectID,
		"trigger_id": triggerID,
		"name":       tr.Name,
	}
	if hooks != nil && hooks.AuditCause != nil {
		if hooks.AuditCause.ProposalID != "" {
			afterSummary["proposal_id"] = hooks.AuditCause.ProposalID
		}
		if hooks.AuditCause.DecisionRef != "" {
			afterSummary["decision_ref"] = hooks.AuditCause.DecisionRef
		}
	}
	afterBytes, _ := json.Marshal(afterSummary)
	audit.AfterSummary = string(afterBytes)

	if hooks != nil && hooks.BeforeTx != nil {
		hooks.BeforeTx(ctx)
	}

	var newRevision int64
	if err := st.WithTx(ctx, func(tx store.Store) error {
		if hooks != nil {
			if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
				return lErr
			}
			if hooks.BeforeWrite != nil {
				if bErr := hooks.BeforeWrite(tx); bErr != nil {
					return bErr
				}
			}
		}
		rev, uErr := tx.UpdateTriggerStatus(ctx, triggerID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, expectedRevision)
		if uErr != nil {
			return uErr
		}
		newRevision = rev
		if aErr := tx.CreateMutationAudit(ctx, audit); aErr != nil {
			return aErr
		}
		if hooks != nil && hooks.AfterWrite != nil {
			if aErr := hooks.AfterWrite(tx, triggerID); aErr != nil {
				return aErr
			}
		}
		return nil
	}); err != nil {
		if hooks != nil && hooks.HandleTxErr != nil && hooks.HandleTxErr(w, err) {
			return nil, false
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger was concurrently modified; refresh and retry")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}

	tr.Status = store.TriggerStatusPaused
	tr.StatusReason = store.TriggerStatusReasonNone
	tr.Revision = newRevision
	return tr, true
}

func (svc Service) ResumeTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(ctx) {
		// R2: proposals require read access to the target (same 403/404 as GET).
		if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
			return
		}
		en := true
		if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
			ProjectID:          projectID,
			Verb:               store.RuleProposalVerbEnable,
			Target:             tr,
			RawPayload:         []byte(`{"enabled":true}`),
			EnableTarget:       &en,
			DeferredDirectAuth: true,
		}) == AgentAuthoringFlipHandled {
			return
		}
	}
	if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionUpdate, tr) {
		return
	}
	expectedRevision, ok := resolveTriggerExpectedRevision(w, r, tr.Revision)
	if !ok {
		return
	}
	if tr.Status != store.TriggerStatusPaused {
		if expectedRevision != tr.Revision {
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger revision mismatch; refresh and retry")
			return
		}
		apierr.ValidationError(w, "only paused triggers can be resumed", nil)
		return
	}

	resumed, ok := svc.ResumeTriggerCore(w, r, projectID, tr, expectedRevision, nil)
	if !ok {
		return
	}

	setTriggerETag(w, resumed.Revision)
	apierr.WriteJSON(w, http.StatusOK, BuildTriggerResponse(svc.d.NewTriggerRevealer(ctx), *resumed))
}

func (svc Service) ResumeTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	ctx := r.Context()
	// Defense-in-depth structural gate: every resume UpdateTrigger sink passes
	// through AgentAuthoringFlip (no-op for users, flag-off, and keep_direct).
	en := true
	if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
		ProjectID:         projectID,
		Verb:              store.RuleProposalVerbEnable,
		Target:            tr,
		EnableTarget:      &en,
		RefuseIfNotDirect: true,
		RefuseField:       "trigger",
		RefuseMessage:     "submit trigger resume as a proposal via POST /triggers/{id}/resume",
	}) == AgentAuthoringFlipHandled {
		return nil, false
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}

	triggerID := tr.ID
	prevAuthzRev := tr.AuthorizationRevision
	var ep *store.WebhookEndpoint
	if tr.SourceKind == store.TriggerSourceKindWebhook {
		var ok bool
		ep, ok = svc.d.ResolveTriggerWebhookSource(w, r, projectID, tr.SourceID)
		if !ok {
			return nil, false
		}
	} else {
		sourcePolicy, ok := trigger.LookupSourceKind(tr.SourceKind)
		if !ok || !sourcePolicy.AuthoringSupported {
			UnsupportedTriggerSourceKindError(w, tr.SourceKind)
			return nil, false
		}
		if !svc.d.AuthorizeTriggerSourceResume(w, r, tr.SourceKind, projectID, tr) {
			return nil, false
		}
	}
	existingRules, rErr := TriggerMatchRules(*tr)
	if rErr != nil {
		WriteCorruptTriggerMatchRulesError(w)
		return nil, false
	}
	if _, _, ok := svc.WriteAndValidateTriggerMatch(w, ctx, projectID, &TriggerMatchSpec{
		Types: tr.MatchTypes,
		Rules: triggerRulesToSpecs(existingRules),
	}, TriggerMatchValidationOpts{
		SourceKind: tr.SourceKind,
	}); !ok {
		return nil, false
	}
	if _, _, _, _, ok := svc.WriteAndValidateTriggerSubject(w, ctx, tr.SourceKind, &TriggerSubjectSpec{
		Dialect:        tr.SubjectDialect,
		Expr:           tr.SubjectRule,
		Mode:           tr.SubjectMode,
		CoalesceWindow: FormatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
	}, false); !ok {
		return nil, false
	}
	ceiling, prov, ok := svc.d.TriggerRevisionAuthorityCeiling(w, r, projectID, authzkernel.ActionUpdate)
	if !ok {
		return nil, false
	}
	storedActions, actErr := TriggerActions(*tr)
	if actErr != nil {
		writeCorruptTriggerActionsError(w)
		return nil, false
	}
	if !authorizeTriggerReuseSubject(w, tr.SubjectMode, actionsHasReusableAction(storedActions), ceiling, prov) {
		return nil, false
	}
	normalizedActions, _, ok := svc.AuthorizeStoredTriggerActions(w, r, projectID, tr.SourceKind, tr.SourceKind, ep, tr.MatchTypes, tr.SubjectMode, storedActions, ceiling, prov)
	if !ok {
		return nil, false
	}
	resumeFields := store.TriggerFieldMask{Status: true, Actions: true, ActionType: true, ActionPayload: true}
	if tr.Notify != nil && (tr.Notify.AgentID != "" || tr.Notify.AgentName != "") {
		storedSpec := &TriggerNotifySpec{
			OnOutcomes: tr.Notify.OnOutcomes,
			UserNotice: tr.Notify.UserNotice,
			AgentID:    tr.Notify.AgentID,
			AgentName:  tr.Notify.AgentName,
		}
		normalizedNotify, ok := svc.d.AuthorizeTriggerNotifyAuthoring(w, r, projectID, tr.SourceKind, storedSpec)
		if !ok {
			return nil, false
		}
		tr.Notify = normalizedNotify
		resumeFields.Notify = true
	}

	tr.Status = store.TriggerStatusActive
	tr.StatusReason = store.TriggerStatusReasonNone
	tr.Actions = normalizedActions
	tr.ActionsCorrupt = false
	tr.ActionType = ""
	tr.ActionPayload = ""
	newAttr, ok := svc.ReattributeTriggerRevision(w, ctx, projectID, tr, existingRules, ceiling)
	if !ok {
		return nil, false
	}

	if hooks != nil && hooks.BeforeTx != nil {
		hooks.BeforeTx(ctx)
	}

	fields := resumeFields
	err := st.WithTx(ctx, func(tx store.Store) error {
		if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
			return lErr
		}
		if hooks != nil && hooks.BeforeWrite != nil {
			if bErr := hooks.BeforeWrite(tx); bErr != nil {
				return bErr
			}
		}
		if tr.SourceKind == store.TriggerSourceKindWebhook {
			if vErr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, tr.SourceID, ActionsRequireReplayProtection(tr.Actions)); vErr != nil {
				return vErr
			}
		}
		srcCount, cErr := tx.CountTriggers(ctx, store.TriggerFilter{
			ProjectID:  projectID,
			SourceKind: tr.SourceKind,
			SourceID:   tr.SourceID,
			Status:     store.TriggerStatusActive,
		})
		if cErr != nil {
			return cErr
		}
		if srcCount >= store.MaxActiveTriggersPerSource {
			return ErrTriggerSourceLimitExceeded
		}
		if actionsHasType(tr.Actions, store.TriggerActionExec) {
			if capErr := svc.d.CheckTriggerExecCapsInTx(ctx, tx, projectID, tr.Actions, tr.ID); capErr != nil {
				return capErr
			}
		}
		if uErr := tx.UpdateTrigger(ctx, tr, fields, expectedRevision, &newAttr); uErr != nil {
			return uErr
		}
		var auditCause *TriggerAuditCause
		if hooks != nil {
			auditCause = hooks.AuditCause
		}
		if aErr := WriteTriggerAuthoringAudit(ctx, tx, TriggerMutationTypeResume, svc.auditActorApplier(), TriggerAuthoringAuditInput{
			Trigger:        tr,
			ChangedFields:  ChangedFieldsFromMask(fields),
			RevisionBefore: expectedRevision,
			RevisionAfter:  tr.Revision,
			Reattributed:   true,
			AuditCause:     auditCause,
		}); aErr != nil {
			return aErr
		}
		if hooks != nil && hooks.AfterWrite != nil {
			if aErr := hooks.AfterWrite(tx, tr.ID); aErr != nil {
				return aErr
			}
		}
		return nil
	})
	if err != nil {
		if hooks != nil && hooks.HandleTxErr != nil && hooks.HandleTxErr(w, err) {
			return nil, false
		}
		switch {
		case errors.Is(err, errTriggerWebhookSourceNotFound):
			writeTriggerWebhookEndpointNotFound(w)
		case errors.Is(err, errTriggerSourceNotReplayProtected):
			apierr.WriteError(w, http.StatusBadRequest, "source_not_replay_protected",
				"dispatch_agent triggers require a replay-protected source", nil)
		case errors.Is(err, store.ErrRevisionConflict):
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger was concurrently modified; refresh and retry")
		case errors.Is(err, ErrTriggerSourceLimitExceeded):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				TriggerSourceLimitMessage(svc.d, tr.SourceKind), nil)
		case errors.Is(err, ErrTriggerExecProjectCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerProject), nil)
		case errors.Is(err, ErrTriggerExecTargetCap):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeLimitExceeded,
				fmt.Sprintf("target agent has reached the maximum of %d active exec triggers", firepayload.TriggerExecMaxActivePerTarget), nil)
		default:
			apierr.WriteErrorFromErr(w, err, "")
		}
		return nil, false
	}

	svc.d.InvalidateTriggerRuleCache(projectID, triggerID, int64(prevAuthzRev))
	return tr, true
}

func (svc Service) DeleteTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	ctx := r.Context()
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if svc.d.RuleProposalsEnabled() && svc.d.IsRuleProposalAgentCaller(ctx) {
		// R2: proposals require read access to the target (same 403/404 as GET).
		if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionRead, tr) {
			return
		}
		if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
			ProjectID:  projectID,
			Verb:       store.RuleProposalVerbDelete,
			Target:     tr,
			RawPayload: []byte(`{"action":"delete"}`),
		}) == AgentAuthoringFlipHandled {
			return
		}
	}
	if !svc.d.AuthorizeTriggerRow(w, r, projectID, authzkernel.ActionDelete, tr) {
		return
	}
	expectedRevision, ok := resolveTriggerExpectedRevision(w, r, tr.Revision)
	if !ok {
		return
	}

	if !svc.DeleteTriggerCore(w, r, projectID, tr, expectedRevision, nil) {
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (svc Service) DeleteTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) bool {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return false
	}
	ctx := r.Context()
	// Defense-in-depth structural gate: every DeleteTrigger sink passes through
	// AgentAuthoringFlip (no-op for users, flag-off, and keep_direct).
	if svc.d.AgentAuthoringFlip(w, r, AgentAuthoringFlipRequest{
		ProjectID:         projectID,
		Verb:              store.RuleProposalVerbDelete,
		Target:            tr,
		RefuseIfNotDirect: true,
		RefuseField:       "trigger",
		RefuseMessage:     "submit trigger deletion as a proposal via DELETE /triggers/{id}",
	}) == AgentAuthoringFlipHandled {
		return false
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return false
	}

	triggerID := tr.ID
	audit := svc.d.NewTriggerAudit(ctx, TriggerMutationTypeDelete, triggerID)
	if audit == nil {
		apierr.InternalError(w)
		return false
	}
	beforeSummary := map[string]any{
		"trigger_id": triggerID,
		"project_id": projectID,
		"name":       tr.Name,
	}
	if hooks != nil && hooks.AuditCause != nil {
		if hooks.AuditCause.ProposalID != "" {
			beforeSummary["proposal_id"] = hooks.AuditCause.ProposalID
		}
		if hooks.AuditCause.DecisionRef != "" {
			beforeSummary["decision_ref"] = hooks.AuditCause.DecisionRef
		}
	}
	beforeBytes, _ := json.Marshal(beforeSummary)
	audit.BeforeSummary = string(beforeBytes)

	if hooks != nil && hooks.BeforeTx != nil {
		hooks.BeforeTx(ctx)
	}

	if err := st.WithTx(ctx, func(tx store.Store) error {
		if hooks != nil {
			if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
				return lErr
			}
			if hooks.BeforeWrite != nil {
				if bErr := hooks.BeforeWrite(tx); bErr != nil {
					return bErr
				}
			}
		}
		if dErr := tx.DeleteTrigger(ctx, triggerID, expectedRevision); dErr != nil {
			return dErr
		}
		if aErr := tx.CreateMutationAudit(ctx, audit); aErr != nil {
			return aErr
		}
		if hooks != nil && hooks.AfterWrite != nil {
			if aErr := hooks.AfterWrite(tx, triggerID); aErr != nil {
				return aErr
			}
		}
		return nil
	}); err != nil {
		if hooks != nil && hooks.HandleTxErr != nil && hooks.HandleTxErr(w, err) {
			return false
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			svc.WriteTriggerRevisionConflict(w, ctx, projectID, triggerID,
				"trigger was concurrently modified; refresh and retry")
			return false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}

	svc.d.InvalidateTriggerRuleCache(projectID, triggerID, 0)
	return true
}

// GetTriggerHistory handles GET /api/v1/projects/{projectId}/triggers/{id}/history.
func (svc Service) GetTriggerHistory(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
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
	tr, ok := svc.loadTriggerForProject(w, r, projectID, triggerID)
	if !ok {
		return
	}
	if !svc.d.AuthorizeTriggerTargetRead(w, r, projectID, tr) {
		return
	}

	result, err := st.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: projectID,
		TriggerID: tr.ID,
	}, svc.d.ListOptionsFromQuery(r.URL.Query()))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	apierr.WriteJSON(w, http.StatusOK, ListTriggerFiresResponse{
		Fires:      svc.buildTriggerFireResponsesWithFacts(ctx, result.Items, tr.SourceKind == store.TriggerSourceKindChat),
		NextCursor: result.NextCursor,
		TotalCount: result.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}
