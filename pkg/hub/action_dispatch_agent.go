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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"go.opentelemetry.io/otel/metric"
)

const (
	dispatchAgentPermission = "agent.create"

	// DispatchAgentNameConflictSuffix appends "-<4 hex>" on agent name collision (default).
	DispatchAgentNameConflictSuffix = "suffix"
	// DispatchAgentNameConflictSkip skips the fire when the agent name is already in use.
	DispatchAgentNameConflictSkip = "skip"

	// DispatchAgentGitHubTokenUserPreferred keeps today's user-preferred token precedence.
	DispatchAgentGitHubTokenUserPreferred = firepayload.DispatchAgentGitHubTokenUserPreferred
	// DispatchAgentGitHubTokenInstallation drops user PATs in favor of the GitHub App installation token (P1c-3).
	DispatchAgentGitHubTokenInstallation = firepayload.DispatchAgentGitHubTokenInstallation

	// AgentRoleSource values recorded on dispatch_agent trigger payloads (ptone/scion#9837).
	AgentRoleSourceExplicit            = firepayload.AgentRoleSourceExplicit
	AgentRoleSourceInstallationDefault = firepayload.AgentRoleSourceInstallationDefault
	AgentRoleSourceLadder              = firepayload.AgentRoleSourceLadder

	// Hub-applied trigger provenance labels (§5.4). Reserved at authoring; hub wins at fire.
	triggerLabelKeyTrigger       = firepayload.TriggerLabelKeyTrigger
	triggerLabelKeyTriggerEvent  = firepayload.TriggerLabelKeyTriggerEvent
	triggerLabelKeyTriggerSource = firepayload.TriggerLabelKeyTriggerSource

	hubAppliedTriggerLabelCount = firepayload.HubAppliedTriggerLabelCount
	maxNameCollisionRetries     = 3

	githubAccessUnavailableNote = "GitHub access is not available for this run."
)

var reservedTriggerLabelKeys = map[string]bool{
	triggerLabelKeyTrigger:        true,
	triggerLabelKeyTriggerEvent:   true,
	triggerLabelKeyTriggerSource:  true,
	githubTokenSourceProjectLabel: true,
}

var errDispatchAgentProjectLookup = errors.New("dispatch_agent project lookup failed")

type dispatchAgentProjectNotFoundError struct {
	projectID string
}

func (e *dispatchAgentProjectNotFoundError) Error() string {
	return fmt.Sprintf("project %q no longer exists", e.projectID)
}

// dispatchAgentValidationError carries a structured authoring-time error from
// dispatchAgentAction.Validate so HTTP handlers can emit the exact §5.1 error
// code, details, and denial attribution without echoing sensitive values.
type dispatchAgentValidationError struct {
	status   int
	code     string
	message  string
	reason   string
	deniedBy DeniedBy
	cause    DenyCause
	details  map[string]any
}

func (e *dispatchAgentValidationError) Error() string {
	return e.message
}

type dispatchAgentAuthoringOpts struct {
	sourceKind     string
	prevSourceKind string
	endpoint       *store.WebhookEndpoint
	ceiling        *store.EffectCeiling
	provenance     *store.AuthorityProvenance
	prevPayload    *DispatchAgentEventPayload
	pairingMode    dispatchActionPairingMode
	outChanged     *bool
	outCause       *dispatchRoleChangeCause
}

type dispatchAgentAuthoringOptsKey struct{}

func withDispatchAgentAuthoringOpts(ctx context.Context, opts dispatchAgentAuthoringOpts) context.Context {
	return context.WithValue(ctx, dispatchAgentAuthoringOptsKey{}, opts)
}

func dispatchAgentAuthoringOptsFromContext(ctx context.Context) dispatchAgentAuthoringOpts {
	if ctx == nil {
		return dispatchAgentAuthoringOpts{}
	}
	if opts, ok := ctx.Value(dispatchAgentAuthoringOptsKey{}).(dispatchAgentAuthoringOpts); ok {
		return opts
	}
	return dispatchAgentAuthoringOpts{}
}

// dispatchAgentAction implements FireAction and FirePayloadValidator for
// deferred "dispatch_agent" fires executed through createAgentHeadless.
type dispatchAgentAction struct {
	srv *Server
}

type dispatchAgentAuthorized struct {
	payload        DispatchAgentEventPayload
	auth           FireAuthority
	identity       Identity
	creatorName    string
	edgeCeiling    store.EffectCeiling
	edgeProvenance store.AuthorityProvenance
	resolvedRole   headlessResolvedRole
	roleSource     string
	project        *store.Project
	projectName    string
	sourceName     string
	signatureMode  string
}

func (a *dispatchAgentAction) Type() string {
	return "dispatch_agent"
}

func (a *dispatchAgentAction) Permission() string {
	return dispatchAgentPermission
}

func (a *dispatchAgentAction) Detaches(_ hubfire.FireRequest) bool {
	return false
}

// Validate parses, validates, authorizes, and normalizes a trigger
// dispatch_agent payload at authoring time (Stage 2 design §5.1, §5.1a, §5.5,
// §7.3). It is self-sufficient: it runs replay-protected-source, github-source
// experiment, payload/template/label, authorizeAgentCreateDecision (including
// agent-project equality, identity default-deny, and agentStanding), role caps,
// CanDelegate, and caller UAT-hop ceiling checks through the single
// validateForAuthoring entry point. Callers without a replay-protected source
// in context fail closed with source_not_replay_protected. Schedule authoring
// handlers continue authorizing through authorizeScheduledDispatchAgentAuthoring.
func (a *dispatchAgentAction) Validate(ctx context.Context, caller Identity, projectID string, rawPayload string) (string, error) {
	return a.validateForAuthoring(ctx, caller, projectID, rawPayload, dispatchAgentAuthoringOptsFromContext(ctx))
}

func (a *dispatchAgentAction) validateForAuthoring(
	ctx context.Context,
	caller Identity,
	projectID string,
	rawPayload string,
	opts dispatchAgentAuthoringOpts,
) (string, error) {
	if a == nil || a.srv == nil {
		return "", errors.New("dispatch_agent action: server not configured")
	}
	if caller == nil {
		return "", &dispatchAgentValidationError{
			status:  http.StatusUnauthorized,
			code:    ErrCodeUnauthorized,
			message: "authentication required",
		}
	}
	if policy, ok := trigger.LookupSourceKind(opts.sourceKind); ok && !a.srv.sourceKindPolicyEnabled(ctx, policy) {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeExperimentDisabled,
			message: policy.ExperimentDisabledMessage(opts.sourceKind),
		}
	}
	if !trigger.SourceReplayProtected(opts.sourceKind, opts.endpoint) {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "source_not_replay_protected",
			message: "dispatch_agent triggers require a replay-protected source",
		}
	}

	var payload DispatchAgentEventPayload
	if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: "invalid dispatch_agent payload",
		}
	}

	// Template is literal only (S1 §5.8 rule 1, S2 §5.1).
	if strings.Contains(payload.Template, "${") {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_template",
			message: "template must be a literal template name and cannot contain template placeholders",
			details: map[string]any{
				"slot":    "template",
				"offset":  strings.Index(payload.Template, "${"),
				"message": "template placeholders are not allowed in template",
			},
		}
	}
	if !templateRefAllowed(payload.Template) {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: templateRefRefusal,
		}
	}

	// Task <= 16 KiB before rendering (§5.1).
	if len(payload.Task) > triggertemplate.MaxTaskBytes {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: fmt.Sprintf("action.task exceeds maximum length of %d bytes", triggertemplate.MaxTaskBytes),
		}
	}

	// NameConflict enum (§5.1, §5.3).
	switch payload.NameConflict {
	case "", DispatchAgentNameConflictSuffix, DispatchAgentNameConflictSkip:
	default:
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_value",
			message: fmt.Sprintf("unsupported nameConflict %q (supported: suffix, skip)", payload.NameConflict),
			details: map[string]any{"field": "nameConflict"},
		}
	}

	// Ephemeral capability gate (§5.5).
	if payload.Ephemeral {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "ephemeral_unsupported",
			message: "ephemeral agents are not yet supported",
		}
	}

	// GitHubToken enum and authoring-time default resolution (Stage 2 §5.1a).
	// Resolved value is stored so a later default change cannot re-point an
	// existing rule: "" -> "installation" for github sources, "user_preferred"
	// otherwise.
	switch payload.GithubToken {
	case "":
		if reg, ok := LookupTriggerSourceHub(opts.sourceKind); ok && reg.Dispatch != nil && reg.Dispatch.DefaultCredentialModeOnAuthoring != "" {
			payload.GithubToken = reg.Dispatch.DefaultCredentialModeOnAuthoring
		} else {
			payload.GithubToken = DispatchAgentGitHubTokenUserPreferred
		}
	case DispatchAgentGitHubTokenUserPreferred, DispatchAgentGitHubTokenInstallation:
	default:
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_value",
			message: fmt.Sprintf("unsupported githubToken %q (supported: %s, %s)", payload.GithubToken, DispatchAgentGitHubTokenInstallation, DispatchAgentGitHubTokenUserPreferred),
			details: map[string]any{"field": "githubToken"},
		}
	}

	// AgentRole syntax validation (§5.1, rev 2.2).
	if payload.AgentRole != "" && !ValidAgentRole(AgentRole(payload.AgentRole)) {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_value",
			message: fmt.Sprintf("invalid agentRole %q", payload.AgentRole),
			details: map[string]any{"field": "agentRole"},
		}
	}
	if payload.NoAuth && payload.AgentRole != "" && AgentRole(payload.AgentRole) != AgentRoleNone {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_value",
			message: fmt.Sprintf("cannot request agentRole %q together with noAuth", payload.AgentRole),
			details: map[string]any{"field": "agentRole"},
		}
	}

	// Validate and deduplicate untrustedVars entries when supplied (§5.1, §5.2,
	// untrusted_optin v1). When omitted (nil), the union of Template.Untrusted()
	// across every slot is derived and stored on payload.UntrustedVars below.
	untrustedSupplied := payload.UntrustedVars != nil
	if len(payload.UntrustedVars) > 0 {
		deduped, err := validateUntrustedVars(payload.UntrustedVars)
		if err != nil {
			return "", err
		}
		payload.UntrustedVars = deduped
	}

	// Validate labels: reserved keys, count <= 16 including 3 hub labels,
	// key syntax via pkg/labels, and values as label-slot templates (§5.1, §5.4).
	if len(payload.Labels)+hubAppliedTriggerLabelCount > labels.MaxLabels {
		return "", &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    ErrCodeValidationError,
			message: fmt.Sprintf("too many labels: at most %d author labels allowed (%d reserved for hub provenance)", labels.MaxLabels-hubAppliedTriggerLabelCount, hubAppliedTriggerLabelCount),
		}
	}
	labelKeys := make([]string, 0, len(payload.Labels))
	for k := range payload.Labels {
		labelKeys = append(labelKeys, k)
	}
	slices.Sort(labelKeys)
	labelTmpls := make([]*triggertemplate.Template, 0, len(labelKeys))
	for _, k := range labelKeys {
		if reservedTriggerLabelKeys[k] {
			return "", &dispatchAgentValidationError{
				status:  http.StatusBadRequest,
				code:    "reserved_label_key",
				message: fmt.Sprintf("label key %q is reserved for hub trigger provenance", k),
				details: map[string]any{"key": k},
			}
		}
		if err := labels.Validate(map[string]string{k: "x"}); err != nil {
			return "", &dispatchAgentValidationError{
				status:  http.StatusBadRequest,
				code:    ErrCodeValidationError,
				message: fmt.Sprintf("invalid label key %q: %v", k, err),
			}
		}
		lblTmpl, err := parseTemplateSlot(payload.Labels[k], triggertemplate.SlotLabel)
		if err != nil {
			return "", err
		}
		labelTmpls = append(labelTmpls, lblTmpl)
	}

	// Parse all template slots (§5.1, §5.2).
	taskTmpl, err := parseTemplateSlot(payload.Task, triggertemplate.SlotTask)
	if err != nil {
		return "", err
	}
	var nameTmpl *triggertemplate.Template
	if payload.AgentName != "" {
		nameTmpl, err = parseTemplateSlot(payload.AgentName, triggertemplate.SlotName)
		if err != nil {
			return "", err
		}
		// When agentName is a literal (no placeholders), run the same create-path
		// name checks at authoring so reserved or non-canonical names fail early.
		if len(nameTmpl.Placeholders()) == 0 {
			rendered, _, rErr := nameTmpl.Render(nil, nil)
			if rErr != nil {
				return "", &dispatchAgentValidationError{
					status:  http.StatusBadRequest,
					code:    "invalid_value",
					message: fmt.Sprintf("invalid literal agentName: %v", rErr),
					details: map[string]any{"field": "agentName"},
				}
			}
			if _, dErr := api.ValidateDisplayName(rendered); dErr != nil {
				return "", &dispatchAgentValidationError{
					status:  http.StatusBadRequest,
					code:    "invalid_value",
					message: fmt.Sprintf("invalid literal agentName: %v", dErr),
					details: map[string]any{"field": "agentName"},
				}
			}
			slug, aErr := api.ValidateAgentName(rendered)
			if aErr != nil || slug != rendered {
				return "", &dispatchAgentValidationError{
					status:  http.StatusBadRequest,
					code:    "invalid_value",
					message: "invalid literal agentName: must already be in canonical slug form",
					details: map[string]any{"field": "agentName"},
				}
			}
		}
	}
	var branchTmpl *triggertemplate.Template
	if payload.Branch != "" {
		branchTmpl, err = parseTemplateSlot(payload.Branch, triggertemplate.SlotBranch)
		if err != nil {
			return "", err
		}
	}
	var reuseTmpl *triggertemplate.Template
	if payload.ReuseMessage != "" {
		reuseTmpl, err = parseTemplateSlot(payload.ReuseMessage, triggertemplate.SlotMessage)
		if err != nil {
			return "", err
		}
	}
	var ackTmpl *triggertemplate.Template
	if payload.AckComment != nil {
		reg, ok := LookupTriggerSourceHub(opts.sourceKind)
		if !ok || reg.AckComment == nil || reg.AckComment.ParsePayload == nil {
			return "", &dispatchAgentValidationError{
				status:  http.StatusBadRequest,
				code:    "ack_comment_requires_github_source",
				message: "ackComment is only supported on github triggers",
			}
		}
		ackTmpl, err = reg.AckComment.ParsePayload(payload.AckComment)
		if err != nil {
			return "", err
		}
	}

	// Collect all parsed templates in canonical slot order (task, agentName,
	// branch, sorted labels, reuseMessage, ackComment.body) for derivation
	// and coverage checking.
	slotTmpls := make([]*triggertemplate.Template, 0, 5+len(labelTmpls))
	slotTmpls = append(slotTmpls, taskTmpl)
	if nameTmpl != nil {
		slotTmpls = append(slotTmpls, nameTmpl)
	}
	if branchTmpl != nil {
		slotTmpls = append(slotTmpls, branchTmpl)
	}
	slotTmpls = append(slotTmpls, labelTmpls...)
	if reuseTmpl != nil {
		slotTmpls = append(slotTmpls, reuseTmpl)
	}
	if ackTmpl != nil {
		slotTmpls = append(slotTmpls, ackTmpl)
	}

	if !untrustedSupplied {
		derived := deriveUntrustedVarsUnion(slotTmpls...)
		if len(derived) > triggertemplate.MaxPlaceholders {
			return "", &dispatchAgentValidationError{
				status: http.StatusBadRequest,
				code:   "invalid_untrusted_var",
				message: fmt.Sprintf(
					"derived untrustedVars across action slots exceeds maximum of %d entries; supply an explicit untrustedVars list with trailing \".*\" prefixes (e.g. \"event.payload.*\")",
					triggertemplate.MaxPlaceholders,
				),
			}
		}
		if len(derived) > 0 {
			deduped, uErr := validateUntrustedVars(derived)
			if uErr != nil {
				return "", uErr
			}
			payload.UntrustedVars = deduped
		}
	} else {
		for _, tmpl := range slotTmpls {
			if err := checkTemplateSlotUntrusted(tmpl, payload.UntrustedVars); err != nil {
				return "", err
			}
		}
	}

	// Single authority for stored agentRole and agentRoleSource (ptone/scion#9837 §8).
	// nextDispatchRole is the ONLY writer of payload.AgentRole and
	// payload.AgentRoleSource in authoring/re-authoring; non-author paths
	// (resume, echo, match-only PATCH, empty-role preservation) pass prev
	// through verbatim.
	prevSourceKind := opts.prevSourceKind
	if prevSourceKind == "" {
		prevSourceKind = opts.sourceKind
	}
	_, _, changed, cause, err := a.srv.nextDispatchRole(
		ctx,
		opts.prevPayload,
		&payload,
		opts.pairingMode,
		prevSourceKind,
		opts.sourceKind,
		caller,
		projectID,
		opts.ceiling,
		opts.provenance,
	)
	if err != nil {
		return "", err
	}
	if opts.outChanged != nil {
		*opts.outChanged = changed
	}
	if opts.outCause != nil {
		*opts.outCause = cause
	}

	normalized, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal dispatch_agent payload: %w", err)
	}
	return string(normalized), nil
}

// dispatchRoleChangeCause identifies the structural reason a stored
// dispatch_agent role or source was written by nextDispatchRole.
type dispatchRoleChangeCause string

const (
	dispatchRoleCauseNone          dispatchRoleChangeCause = ""
	dispatchRoleCauseCreate        dispatchRoleChangeCause = "create"
	dispatchRoleCauseExplicitSet   dispatchRoleChangeCause = "explicit_set"
	dispatchRoleCauseClear         dispatchRoleChangeCause = "clear"
	dispatchRoleCauseTokenChange   dispatchRoleChangeCause = "token_change"
	dispatchRoleCauseNoAuthDropped dispatchRoleChangeCause = "noauth_dropped"
)

// dispatchActionPairingMode describes how a submitted dispatch_agent action was
// paired against previous dispatch_agent actions by pairDispatchActions.
type dispatchActionPairingMode int

const (
	// dispatchPairByIndex is the default/zero value for direct single-action
	// callers (e.g. authorizeStoredTriggerAction) and unchanged count+order
	// multi-action PATCHes: pair against prev at the same index (or create
	// when prev == nil).
	dispatchPairByIndex dispatchActionPairingMode = iota
	// dispatchPairCreate indicates prev had no dispatch_agent actions at all.
	dispatchPairCreate
	// dispatchPairExplicitSet indicates positional-unsafe pairing where every
	// submitted dispatch_agent action carries an explicit role (never takes
	// create; audited with paired=false and empty before-fields).
	dispatchPairExplicitSet
)

type dispatchActionInput struct {
	ActionIndex     int
	Template        string
	Task            string
	AgentName       string
	Branch          string
	GithubToken     string
	AgentRole       string
	AgentRoleSource string
	NoAuth          bool
	Payload         *DispatchAgentEventPayload
}

type dispatchActionPairing struct {
	Mode dispatchActionPairingMode
	Prev *DispatchAgentEventPayload
}

// dispatchRoleChangeRecord carries the single-pass pairing and nextDispatchRole
// outcome from authorizeTriggerActionSpecs/authorizeStoredTriggerActions to
// emitTriggerAgentRoleChangeAudits so the emitter never re-pairs or re-derives
// causes (ptone/scion#9837 RQ5-1).
type dispatchRoleChangeRecord struct {
	ActionIndex int
	Prev        *DispatchAgentEventPayload
	Mode        dispatchActionPairingMode
	Changed     bool
	Cause       dispatchRoleChangeCause
}

type dispatchActionContentKey struct {
	template  string
	task      string
	agentName string
	branch    string
}

func contentKeyOfDispatchAction(a dispatchActionInput) dispatchActionContentKey {
	return dispatchActionContentKey{
		template:  a.Template,
		task:      a.Task,
		agentName: a.AgentName,
		branch:    a.Branch,
	}
}

func dispatchInputsFromTriggerActions(actions []store.TriggerAction) []dispatchActionInput {
	var out []dispatchActionInput
	for i, act := range actions {
		if !trigger.ActionIsDispatchClass(act) {
			continue
		}
		in := dispatchActionInput{ActionIndex: i}
		var p DispatchAgentEventPayload
		if json.Unmarshal([]byte(act.Payload), &p) == nil {
			in.Template = p.Template
			in.Task = p.Task
			in.AgentName = p.AgentName
			in.Branch = p.Branch
			in.GithubToken = p.GithubToken
			in.AgentRole = p.AgentRole
			in.AgentRoleSource = p.AgentRoleSource
			in.NoAuth = p.NoAuth
			in.Payload = &p
		}
		if strings.TrimSpace(act.Type) == store.TriggerActionMessage {
			var mp MessageEventPayload
			if json.Unmarshal([]byte(act.Payload), &mp) == nil {
				in.Task = mp.Message
			}
		}
		out = append(out, in)
	}
	return out
}

func dispatchInputsFromTriggerActionSpecs(specs []TriggerActionSpec) []dispatchActionInput {
	var out []dispatchActionInput
	for i, spec := range specs {
		if !actionSpecIsDispatchClass(spec) {
			continue
		}
		task := spec.Task
		if strings.TrimSpace(spec.Type) == store.TriggerActionMessage {
			task = spec.Message
		}
		out = append(out, dispatchActionInput{
			ActionIndex:     i,
			Template:        spec.Template,
			Task:            task,
			AgentName:       spec.AgentName,
			Branch:          spec.Branch,
			GithubToken:     spec.GithubToken,
			AgentRole:       spec.AgentRole,
			AgentRoleSource: spec.AgentRoleSource,
			NoAuth:          spec.NoAuth,
		})
	}
	return out
}

// pairDispatchActions pairs submitted dispatch_agent actions against previous
// dispatch_agent actions (ptone/scion#9837 §8 pre-selected fallback). It is
// called ONCE in authorizeTriggerActionSpecs before nextDispatchRole, and its
// per-action result is carried to emitTriggerAgentRoleChangeAudits.
//
// Rules:
//  1. If prev is empty -> create.
//  2. If dispatch_agent actions' count and order are unchanged -> pair by index.
//  3. Otherwise (positional-unsafe), accept ONLY if EVERY submitted
//     dispatch_agent action carries an explicit agentRole (non-empty agentRole
//     or noAuth, with agentRoleSource "" or "explicit") -> explicit_set
//     (audited with paired=false and empty before-fields); otherwise refuse
//     400 invalid_rule {category: agent_role_pairing}.
//
// It NEVER takes the create branch for a non-empty prev list.
func pairDispatchActions(prev, submitted []dispatchActionInput) (map[int]dispatchActionPairing, *dispatchAgentValidationError) {
	out := make(map[int]dispatchActionPairing, len(submitted))
	if len(submitted) == 0 {
		return out, nil
	}
	if len(prev) == 0 {
		for _, s := range submitted {
			out[s.ActionIndex] = dispatchActionPairing{Mode: dispatchPairCreate}
		}
		return out, nil
	}

	sameCountAndOrder := len(prev) == len(submitted)
	if sameCountAndOrder {
		for k := range prev {
			if prev[k].ActionIndex != submitted[k].ActionIndex {
				sameCountAndOrder = false
				break
			}
		}
	}
	if sameCountAndOrder && len(prev) > 1 {
		// Detect a reorder or delete+insert where an existing action moved to a
		// different slot, while allowing pure in-place content edits (P9).
		for k := range submitted {
			subKey := contentKeyOfDispatchAction(submitted[k])
			if subKey == contentKeyOfDispatchAction(prev[k]) {
				continue
			}
			for j := range prev {
				if j != k && contentKeyOfDispatchAction(prev[j]) == subKey {
					sameCountAndOrder = false
					break
				}
			}
			if !sameCountAndOrder {
				break
			}
		}
	}
	if sameCountAndOrder {
		for k := range submitted {
			out[submitted[k].ActionIndex] = dispatchActionPairing{
				Mode: dispatchPairByIndex,
				Prev: prev[k].Payload,
			}
		}
		return out, nil
	}

	// Positional-unsafe pairing with a non-empty prev list: accept ONLY if every
	// submitted dispatch_agent action carries an explicit role (ptone/scion#9837 §8 fallback).
	for _, s := range submitted {
		carriesExplicit := (s.AgentRole != "" || s.NoAuth) &&
			(s.AgentRoleSource == "" || s.AgentRoleSource == AgentRoleSourceExplicit)
		if !carriesExplicit {
			return nil, &dispatchAgentValidationError{
				status:  http.StatusBadRequest,
				code:    ErrCodeInvalidRule,
				message: "set agentRole explicitly on each dispatch_agent action, or reorder in a separate PATCH",
				details: map[string]any{"category": "agent_role_pairing"},
			}
		}
		out[s.ActionIndex] = dispatchActionPairing{
			Mode: dispatchPairExplicitSet,
		}
	}
	return out, nil
}

// nextDispatchRole is the SINGLE writer of DispatchAgentEventPayload.AgentRole
// and AgentRoleSource across authoring and re-authoring (ptone/scion#9837 §8,
// enforced by hack/checkdispatchrole).
//
// Allowed causes for changing the stored role or source:
//   - create (prev == nil)
//   - explicit author set or clear of agentRole
//   - real effective-token switch (via resolveEffectiveDispatchGitHubToken)
//   - dropping noAuth (true -> false) on a legacy row with stored agentRole == "" (noauth_dropped)
//
// Every other path (resume, unrelated/match-only PATCH, echo including
// githubToken: "" on an unchanged effective token) passes prev through
// verbatim — including an empty stored role ("" = resolve at fire, RQ-C).
func (s *Server) nextDispatchRole(
	ctx context.Context,
	prev *DispatchAgentEventPayload,
	submitted *DispatchAgentEventPayload,
	pairingMode dispatchActionPairingMode,
	prevSourceKind string,
	sourceKind string,
	caller Identity,
	projectID string,
	ceiling *store.EffectCeiling,
	prov *store.AuthorityProvenance,
) (role string, source string, changed bool, cause dispatchRoleChangeCause, err error) {
	nextEffTok := resolveEffectiveDispatchGitHubToken(submitted.GithubToken, sourceKind)

	// Positional-unsafe explicit set from pairDispatchActions: NEVER takes the
	// create branch when prev list was non-empty.
	if pairingMode == dispatchPairExplicitSet {
		resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, AgentRole(submitted.AgentRole), submitted.NoAuth, nextEffTok, AgentRoleSourceExplicit, ceiling, prov,
		)
		if vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		role = string(resolvedRole)
		source = AgentRoleSourceExplicit
		submitted.AgentRole = role
		submitted.AgentRoleSource = source
		return role, source, true, dispatchRoleCauseExplicitSet, nil
	}

	// Case 1: Create (prev == nil or explicit dispatchPairCreate).
	if pairingMode == dispatchPairCreate || prev == nil {
		roleOmitted := submitted.AgentRole == "" && !submitted.NoAuth
		resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, AgentRole(submitted.AgentRole), submitted.NoAuth, nextEffTok, "", ceiling, prov,
		)
		if vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		role = string(resolvedRole)
		if roleOmitted {
			if nextEffTok == DispatchAgentGitHubTokenInstallation {
				source = AgentRoleSourceInstallationDefault
			} else {
				source = AgentRoleSourceLadder
			}
		} else {
			source = AgentRoleSourceExplicit
		}
		submitted.AgentRole = role
		submitted.AgentRoleSource = source
		return role, source, true, dispatchRoleCauseCreate, nil
	}

	if prevSourceKind == "" {
		prevSourceKind = sourceKind
	}
	prevEffTok := resolveEffectiveDispatchGitHubToken(prev.GithubToken, prevSourceKind)
	tokenChanged := nextEffTok != prevEffTok
	prevIsDefaulted := prev.AgentRoleSource == AgentRoleSourceInstallationDefault ||
		prev.AgentRoleSource == AgentRoleSourceLadder

	// Case 2: NoAuth action.
	if submitted.NoAuth {
		resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, AgentRole(submitted.AgentRole), true, nextEffTok, "", ceiling, prov,
		)
		if vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		if prev.NoAuth && prev.AgentRole == submitted.AgentRole {
			submitted.AgentRole = prev.AgentRole
			submitted.AgentRoleSource = prev.AgentRoleSource
			return prev.AgentRole, prev.AgentRoleSource, false, dispatchRoleCauseNone, nil
		}
		role = string(resolvedRole)
		source = AgentRoleSourceExplicit
		changed = role != prev.AgentRole || source != prev.AgentRoleSource
		if changed {
			cause = dispatchRoleCauseExplicitSet
		}
		submitted.AgentRole = role
		submitted.AgentRoleSource = source
		return role, source, changed, cause, nil
	}

	// Case 2b: Author dropped noAuth (true -> false) on a legacy row whose
	// stored agentRole is "" (ptone/scion#10412 L1). Even though both prev and
	// submitted carry agentRole == "", the effective role moves from none to
	// the ladder default; resolve and store it with cause noauth_dropped so
	// exactly one trigger_agent_role_change audit is emitted.
	if prev.NoAuth && !submitted.NoAuth && prev.AgentRole == "" && submitted.AgentRole == "" {
		resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, "", false, nextEffTok, "", ceiling, prov,
		)
		if vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		role = string(resolvedRole)
		if nextEffTok == DispatchAgentGitHubTokenInstallation {
			source = AgentRoleSourceInstallationDefault
		} else {
			source = AgentRoleSourceLadder
		}
		changed = role != prev.AgentRole || source != prev.AgentRoleSource
		if changed {
			cause = dispatchRoleCauseNoAuthDropped
		}
		submitted.AgentRole = role
		submitted.AgentRoleSource = source
		return role, source, changed, cause, nil
	}

	// Case 3: Role unchanged AND effective token unchanged (resume, unrelated or
	// match-only PATCH, echo including githubToken: "" on unchanged effective token).
	// Pass prev through VERBATIM, including empty prev.AgentRole (RQ-C).
	if submitted.AgentRole == prev.AgentRole && !tokenChanged {
		if prev.AgentRole == "" {
			// Still verify caller authoring authority, standing, and ceiling.
			if _, vErr := s.validateDispatchAgentAuthoringAuthority(
				ctx, caller, projectID, "", false, nextEffTok, "", ceiling, prov,
			); vErr != nil {
				return "", "", false, dispatchRoleCauseNone, vErr
			}
			submitted.AgentRole = ""
			submitted.AgentRoleSource = prev.AgentRoleSource
			return "", prev.AgentRoleSource, false, dispatchRoleCauseNone, nil
		}
		// O-a: pass stored prev.AgentRoleSource so defaulted roles survive lowered
		// caps without refusal (capped at fire per O2), while explicit/legacy-explicit
		// roles still refuse (403) above the cap.
		if _, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, AgentRole(prev.AgentRole), false, nextEffTok, prev.AgentRoleSource, ceiling, prov,
		); vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		submitted.AgentRole = prev.AgentRole
		submitted.AgentRoleSource = prev.AgentRoleSource
		return prev.AgentRole, prev.AgentRoleSource, false, dispatchRoleCauseNone, nil
	}

	// Case 4: Real effective-token switch with role echoed verbatim.
	if tokenChanged && submitted.AgentRole == prev.AgentRole {
		if prevIsDefaulted || prev.AgentRole == "" {
			resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
				ctx, caller, projectID, "", false, nextEffTok, "", ceiling, prov,
			)
			if vErr != nil {
				return "", "", false, dispatchRoleCauseNone, vErr
			}
			role = string(resolvedRole)
			if nextEffTok == DispatchAgentGitHubTokenInstallation {
				source = AgentRoleSourceInstallationDefault
			} else {
				source = AgentRoleSourceLadder
			}
			changed = role != prev.AgentRole || source != prev.AgentRoleSource
			if changed {
				cause = dispatchRoleCauseTokenChange
			}
			submitted.AgentRole = role
			submitted.AgentRoleSource = source
			return role, source, changed, cause, nil
		}
		// Explicit (or legacy-explicit with empty source) role survives a token switch.
		if _, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, AgentRole(prev.AgentRole), false, nextEffTok, AgentRoleSourceExplicit, ceiling, prov,
		); vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		submitted.AgentRole = prev.AgentRole
		submitted.AgentRoleSource = prev.AgentRoleSource
		return prev.AgentRole, prev.AgentRoleSource, false, dispatchRoleCauseNone, nil
	}

	// Case 5: Author explicitly cleared agentRole (submitted == "", prev != "").
	if submitted.AgentRole == "" {
		resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
			ctx, caller, projectID, "", false, nextEffTok, "", ceiling, prov,
		)
		if vErr != nil {
			return "", "", false, dispatchRoleCauseNone, vErr
		}
		role = string(resolvedRole)
		if nextEffTok == DispatchAgentGitHubTokenInstallation {
			source = AgentRoleSourceInstallationDefault
		} else {
			source = AgentRoleSourceLadder
		}
		changed = role != prev.AgentRole || source != prev.AgentRoleSource
		if changed {
			cause = dispatchRoleCauseClear
		}
		submitted.AgentRole = role
		submitted.AgentRoleSource = source
		return role, source, changed, cause, nil
	}

	// Case 6: Author explicitly set a new agentRole (submitted != "", submitted != prev).
	resolvedRole, vErr := s.validateDispatchAgentAuthoringAuthority(
		ctx, caller, projectID, AgentRole(submitted.AgentRole), false, nextEffTok, AgentRoleSourceExplicit, ceiling, prov,
	)
	if vErr != nil {
		return "", "", false, dispatchRoleCauseNone, vErr
	}
	role = string(resolvedRole)
	source = AgentRoleSourceExplicit
	changed = role != prev.AgentRole || source != prev.AgentRoleSource
	if changed {
		cause = dispatchRoleCauseExplicitSet
	}
	submitted.AgentRole = role
	submitted.AgentRoleSource = source
	return role, source, changed, cause, nil
}

func parseTemplateSlot(raw, slot string) (*triggertemplate.Template, error) {
	tmpl, err := triggertemplate.Parse(raw, slot)
	if err == nil {
		return tmpl, nil
	}
	return nil, mapTemplateSlotError(err)
}

func checkTemplateSlotUntrusted(tmpl *triggertemplate.Template, allowed []string) error {
	if tmpl == nil {
		return nil
	}
	if err := tmpl.CheckUntrustedAllowed(allowed); err != nil {
		return mapTemplateSlotError(err)
	}
	return nil
}

func deriveUntrustedVarsUnion(tmpls ...*triggertemplate.Template) []string {
	var (
		out  []string
		seen map[string]bool
	)
	for _, tmpl := range tmpls {
		if tmpl == nil {
			continue
		}
		for _, p := range tmpl.Untrusted() {
			if seen == nil {
				seen = make(map[string]bool)
			}
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

func validateTemplateSlot(raw, slot string, allowed []string) (*triggertemplate.Template, error) {
	tmpl, err := triggertemplate.ValidateSlot(raw, slot, allowed)
	if err == nil {
		return tmpl, nil
	}
	return nil, mapTemplateSlotError(err)
}

func mapTemplateSlotError(err error) error {
	var pe *triggertemplate.ParseError
	if errors.As(err, &pe) {
		return &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_template",
			message: pe.Error(),
			details: map[string]any{
				"slot":    pe.Slot,
				"offset":  pe.Offset,
				"message": pe.Message,
			},
		}
	}
	var ue *triggertemplate.UntrustedVarError
	if errors.As(err, &ue) {
		return &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "untrusted_var_not_allowed",
			message: ue.Error(),
			details: map[string]any{
				"slot": ue.Slot,
				"path": ue.Path,
			},
		}
	}
	return &dispatchAgentValidationError{
		status:  http.StatusBadRequest,
		code:    ErrCodeValidationError,
		message: err.Error(),
	}
}

// validateUntrustedVars verifies that every entry in raw is a valid untrusted
// placeholder path or trailing ".*" prefix under an untrusted namespace, caps
// the list at triggertemplate.MaxPlaceholders (64), and removes duplicates in
// first-appearance order.
func validateUntrustedVars(raw []string) ([]string, error) {
	if len(raw) > triggertemplate.MaxPlaceholders {
		return nil, &dispatchAgentValidationError{
			status:  http.StatusBadRequest,
			code:    "invalid_untrusted_var",
			message: fmt.Sprintf("untrustedVars exceeds maximum of %d entries", triggertemplate.MaxPlaceholders),
		}
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		if !isValidUntrustedVarPattern(entry) {
			return nil, &dispatchAgentValidationError{
				status:  http.StatusBadRequest,
				code:    "invalid_untrusted_var",
				message: fmt.Sprintf("invalid untrustedVars entry %q: must be an untrusted variable path or trailing \".*\" prefix", entry),
				details: map[string]any{"path": entry},
			}
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out, nil
}

func isValidUntrustedVarPattern(pattern string) bool {
	if pattern == "" {
		return false
	}
	if prefix, ok := strings.CutSuffix(pattern, ".*"); ok {
		if prefix == "" || strings.ContainsAny(prefix, "*?") {
			return false
		}
		if prefix == "event.attributes" || prefix == "event.payload" {
			return true
		}
		if strings.HasPrefix(prefix, "event.payload.") || strings.HasPrefix(prefix, "event.payload[") {
			cls, err := triggertemplate.Classify(prefix)
			return err == nil && cls == triggertemplate.ClassUntrusted
		}
		return false
	}
	if strings.ContainsAny(pattern, "*?") {
		return false
	}
	cls, err := triggertemplate.Classify(pattern)
	return err == nil && cls == triggertemplate.ClassUntrusted
}

func (s *Server) validateDispatchAgentAuthoringAuthority(
	ctx context.Context,
	caller Identity,
	projectID string,
	requestedRole AgentRole,
	noAuth bool,
	githubToken string,
	roleSource string,
	ceiling *store.EffectCeiling,
	prov *store.AuthorityProvenance,
) (AgentRole, error) {
	if d := s.authorizeAgentCreateDecision(ctx, caller, projectID); d != nil {
		code := ErrCodeForbidden
		if d.Status() == http.StatusUnauthorized {
			code = ErrCodeUnauthorized
		}
		msg := d.Message()
		if msg == "" && d.Status() == http.StatusForbidden {
			msg = agentCreateDenyMessage
		}
		return "", &dispatchAgentValidationError{
			status:   d.Status(),
			code:     code,
			message:  msg,
			reason:   d.Reason(),
			deniedBy: d.DeniedBy(),
			cause:    d.Cause(),
		}
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", &dispatchAgentValidationError{
				status:  http.StatusNotFound,
				code:    ErrCodeNotFound,
				message: "project not found",
			}
		}
		return "", fmt.Errorf("resolve project %q: %w", projectID, err)
	}

	auth := FireAuthority{
		PrincipalKind: principalKindForIdentity(caller),
		PrincipalID:   caller.ID(),
	}
	preCapRole, roleExplicit, _, _, err := s.resolveHeadlessPreCapRoleForToken(ctx, project, auth, requestedRole, noAuth, githubToken, roleSource)
	if err != nil {
		return "", &dispatchAgentValidationError{
			status:  http.StatusForbidden,
			code:    ErrCodeForbidden,
			message: err.Error(),
		}
	}

	resolvedCeiling, resolvedProv, err := s.resolveDispatchAgentAuthoringCeiling(ctx, caller, ceiling, prov)
	if err != nil {
		return "", err
	}

	// Enforce the caller's hop effect ceiling against both explicit and
	// omitted (default-ladder) agentRole (mirrors interactive create's
	// applyCreateEffectCeiling; §5.1).
	effectiveRole, cause, fits := childRoleWithinCeiling(
		uatHopEffectCeiling(resolvedProv.SourcePrincipalKind, resolvedProv.SourcePrincipalID, resolvedProv, resolvedCeiling),
		preCapRole,
		roleExplicit,
	)
	if !fits {
		msg := "requested agentRole exceeds caller's delegation ceiling: " + string(cause)
		if !roleExplicit {
			msg = "no agent role fits caller's delegation ceiling: " + string(cause)
		}
		return "", &dispatchAgentValidationError{
			status:   http.StatusForbidden,
			code:     ErrCodeForbidden,
			message:  msg,
			reason:   msg,
			deniedBy: DeniedByDelegationCeiling,
		}
	}

	if s.authzService != nil {
		delegateDecision := s.authzService.CanDelegate(ctx, caller, GrantDescriptor{
			Type:      GrantTypeAgentDelegation,
			AgentRole: string(effectiveRole),
			ProjectID: projectID,
			ScopeType: store.RoleScopeProject,
			ScopeID:   projectID,
		})
		if !delegateDecision.Allowed {
			return "", &dispatchAgentValidationError{
				status:  http.StatusForbidden,
				code:    ErrCodeForbidden,
				message: fmt.Sprintf("cannot delegate agent role %q: %s", effectiveRole, delegateDecision.Reason),
			}
		}
	}

	return effectiveRole, nil
}

// mutationTypeTriggerAgentRoleChange is emitted whenever a PATCH token switch
// re-resolves and changes a dispatch_agent action's stored role (ptone/scion#9837 Condition B).
const mutationTypeTriggerAgentRoleChange = "trigger_agent_role_change"

type triggerAgentRoleChangeAuditSummary struct {
	TriggerID             string `json:"trigger_id"`
	ProjectID             string `json:"project_id"`
	ActionIndex           int    `json:"action_index"`
	Paired                bool   `json:"paired"`
	AgentRoleBefore       string `json:"agent_role_before"`
	AgentRoleAfter        string `json:"agent_role_after"`
	AgentRoleSourceBefore string `json:"agent_role_source_before"`
	AgentRoleSourceAfter  string `json:"agent_role_source_after"`
	Cause                 string `json:"cause"`
}

func (s *Server) emitTriggerAgentRoleChangeAudits(
	ctx context.Context,
	projectID, triggerID string,
	newActions []store.TriggerAction,
	records []dispatchRoleChangeRecord,
) {
	if s == nil {
		return
	}
	for _, rec := range records {
		// Consume authorize's single-pass pairing and nextDispatchRole outcome
		// directly: never re-pair and never re-derive causes (RQ5-1, O5-1).
		if !rec.Changed {
			continue
		}
		if rec.ActionIndex < 0 || rec.ActionIndex >= len(newActions) {
			continue
		}
		if !trigger.ActionIsDispatchClass(newActions[rec.ActionIndex]) {
			continue
		}
		var nextP DispatchAgentEventPayload
		if json.Unmarshal([]byte(newActions[rec.ActionIndex].Payload), &nextP) != nil {
			continue
		}
		var (
			paired       bool
			roleBefore   string
			sourceBefore string
		)
		switch rec.Mode {
		case dispatchPairByIndex:
			if rec.Prev == nil {
				continue
			}
			if rec.Prev.AgentRole == nextP.AgentRole && rec.Prev.AgentRoleSource == nextP.AgentRoleSource {
				continue
			}
			paired = true
			roleBefore = rec.Prev.AgentRole
			sourceBefore = rec.Prev.AgentRoleSource
		case dispatchPairExplicitSet:
			// O5-1: unpaired action with an explicit role in a positional-unsafe
			// PATCH emits 1 audit with paired=false and empty before-fields.
			paired = false
		default:
			// dispatchPairCreate emits 0 role-change audits.
			continue
		}
		summaryBytes, _ := json.Marshal(triggerAgentRoleChangeAuditSummary{
			TriggerID:             triggerID,
			ProjectID:             projectID,
			ActionIndex:           rec.ActionIndex,
			Paired:                paired,
			AgentRoleBefore:       roleBefore,
			AgentRoleAfter:        nextP.AgentRole,
			AgentRoleSourceBefore: sourceBefore,
			AgentRoleSourceAfter:  nextP.AgentRoleSource,
			Cause:                 string(rec.Cause),
		})
		audit := newTriggerAudit(ctx, mutationTypeTriggerAgentRoleChange, triggerID)
		audit.CanDelegateResult = "allow"
		audit.AfterSummary = string(summaryBytes)
		s.emitMutationAuditSync(ctx, audit)
	}
}

func principalKindForIdentity(identity Identity) string {
	if identity == nil {
		return ""
	}
	if identity.Type() == "agent" {
		return store.DelegationPrincipalAgent
	}
	return store.DelegationPrincipalUser
}

func unmarshalDispatchAgentFirePayload(raw, definitionKind string) (DispatchAgentEventPayload, error) {
	var payload DispatchAgentEventPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return DispatchAgentEventPayload{}, fmt.Errorf("invalid dispatch_agent payload: %w", err)
	}
	if definitionKind != hubfire.DefinitionKindTrigger && payload.AgentName == "" {
		return DispatchAgentEventPayload{}, fmt.Errorf("dispatch_agent payload: agentName is required")
	}
	if definitionKind == hubfire.DefinitionKindTrigger && strings.Contains(payload.Template, "${") {
		return DispatchAgentEventPayload{}, fmt.Errorf("dispatch_agent payload: template cannot contain placeholders")
	}
	if !templateRefAllowed(payload.Template) {
		return DispatchAgentEventPayload{}, fmt.Errorf("dispatch_agent payload: %s", templateRefRefusal)
	}
	return payload, nil
}

func (a *dispatchAgentAction) ValidatePayload(req hubfire.FireRequest) error {
	_, err := unmarshalDispatchAgentFirePayload(req.Payload, req.Authority.DefinitionKind)
	return err
}

func (a *dispatchAgentAction) Preauthorize(ctx context.Context, req hubfire.FireRequest) (*FireRefusal, error) {
	if req.Authority.DefinitionKind != hubfire.DefinitionKindTrigger || a == nil || a.srv == nil {
		return nil, nil
	}
	// Defence in depth for callers invoking fireAction directly (bypassing
	// trigger.Dispatcher's PreFireRefuser hook).
	act := store.TriggerAction{Type: req.ActionType, Payload: req.Payload}
	if isFirstFireAdmission(req) {
		if reason, _, refused := a.srv.preFireRefusal(ctx, req.Authority.DefinitionID, act, req.Event); refused {
			return &FireRefusal{Reason: reason, Skip: trigger.IsEventTooOldReason(reason)}, nil
		}
		return nil, nil
	}
	if refusal, _ := a.srv.githubBotSenderRefusal(ctx, req.Event); refusal != nil {
		return &FireRefusal{Reason: refusal.Reason}, nil
	}
	return nil, nil
}

func dispatchAgentRefusalReason(req hubfire.FireRequest, err error) *FireRefusal {
	reason := "dispatch_agent refused"
	var projNotFound *dispatchAgentProjectNotFoundError
	if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule ||
		req.Authority.DefinitionKind == hubfire.DefinitionKindScheduledEvent ||
		errors.As(err, &projNotFound) {
		reason = err.Error()
	}
	return &FireRefusal{
		Reason: reason,
		Cause:  err,
	}
}

// authorizeDispatchAgentFire verifies live agent.create authorization,
// ScopeAgentCreate (for agent principals), and CanDelegate under the resolved
// revision identity, returning the resolved pre-cap role tuple approved by
// CanDelegate so Fire never re-resolves project or parent role defaults.
func (s *Server) authorizeDispatchAgentFire(
	ctx context.Context,
	projectID string,
	fireID string,
	definitionKind string,
	auth FireAuthority,
	identity Identity,
	requestedRole AgentRole,
	noAuth bool,
	githubToken string,
	roleSource string,
) (headlessResolvedRole, *store.Project, error) {
	// Mirror authorizeAgentCreate's identity rules at fire time (P1c-5b
	// security L2): reject nil, enforce agent project equality + ScopeAgentCreate,
	// validate user/dev interface, and default-deny every other identity type
	// (e.g. federated_user, broker, hub).
	if identity == nil {
		return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal %s %q: unauthenticated", auth.PrincipalKind, auth.PrincipalID)
	}
	switch identity.Type() {
	case "agent":
		agentIdent, ok := identity.(AgentIdentity)
		if !ok {
			return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal agent %q: invalid agent identity", auth.PrincipalID)
		}
		if !agentIdent.HasScope(ScopeAgentCreate) {
			return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal agent %q missing required scope: %s", auth.PrincipalID, ScopeAgentCreate)
		}
		if projectID == "" || agentIdent.ProjectID() != projectID {
			return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal agent %q belongs to project %q, cannot create agents in project %q",
				auth.PrincipalID, agentIdent.ProjectID(), projectID)
		}
	case "user", "dev":
		if _, ok := identity.(UserIdentity); !ok {
			return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal %s %q: invalid user identity", auth.PrincipalKind, auth.PrincipalID)
		}
	default:
		return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal %s %q: identity type %q may not create agents",
			auth.PrincipalKind, auth.PrincipalID, identity.Type())
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return headlessResolvedRole{}, nil, &dispatchAgentProjectNotFoundError{projectID: projectID}
		}
		return headlessResolvedRole{}, nil, fmt.Errorf("%w: failed to resolve project %q: %w", errDispatchAgentProjectLookup, projectID, err)
	}
	preCapRole, roleExplicit, parentMessageMode, capSource, err := s.resolveHeadlessPreCapRoleForToken(ctx, project, auth, requestedRole, noAuth, githubToken, roleSource)
	if err != nil {
		return headlessResolvedRole{}, nil, err
	}

	if decision := s.agentCreateDecision(ctx, identity, projectID); !decision.Allowed {
		return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal %s %q is not authorized to create agents in project %q: %s",
			auth.PrincipalKind, auth.PrincipalID, projectID, decision.Reason)
	}

	targetType := "scheduled_dispatch"
	if definitionKind == hubfire.DefinitionKindTrigger {
		targetType = "trigger_dispatch"
	}
	delegateDecision := s.authzService.CanDelegate(ctx, identity, GrantDescriptor{
		Type:      GrantTypeAgentDelegation,
		AgentRole: string(preCapRole),
		ProjectID: projectID,
		ScopeType: store.RoleScopeProject,
		ScopeID:   projectID,
	})
	if !delegateDecision.Allowed {
		if !isDryRunPreview(ctx) {
			s.emitMutationAudit(ctx, &store.MutationAuditRecord{
				MutationType:       mutationTypeAgentDelegation,
				ActorPrincipalKind: auth.PrincipalKind,
				ActorPrincipalID:   auth.PrincipalID,
				TargetType:         targetType,
				TargetID:           fireID,
				CanDelegateResult:  "deny",
				CanDelegateReason:  delegateDecision.Reason,
			})
		}
		return headlessResolvedRole{}, nil, fmt.Errorf("scheduled dispatch principal %s %q failed CanDelegate at fire time: %s",
			auth.PrincipalKind, auth.PrincipalID, delegateDecision.Reason)
	}
	return headlessResolvedRole{
		preCapRole:        preCapRole,
		roleExplicit:      roleExplicit,
		parentMessageMode: parentMessageMode,
		capSource:         capSource,
	}, project, nil
}

// triggerInstallationRoleFallbackMetric is the exported cumulative count of
// fire-time installation-ladder fallbacks for legacy empty-role triggers.
const triggerInstallationRoleFallbackMetric = "scion.hub.trigger.installation_role_fallback_total"

// TriggerInstallationRoleFallbackCount returns the number of times
// dispatchAgentAction.Authorize resolved an empty agentRole on an installation-
// token trigger via the fire-time installation-ladder fallback (ptone/scion#9837).
func (s *Server) TriggerInstallationRoleFallbackCount() int64 {
	if s == nil {
		return 0
	}
	return s.triggerInstallationRoleFallbackCount.Load()
}

// RegisterTriggerInstallationRoleFallbackMetrics registers
// scion.hub.trigger.installation_role_fallback_total as an OTel observable
// counter, mirroring RegisterConversionPlanMetrics (ptone/scion#9837).
func (s *Server) RegisterTriggerInstallationRoleFallbackMetrics(mp metric.MeterProvider) error {
	if mp == nil {
		return errors.New("trigger installation role fallback metrics: nil MeterProvider")
	}
	_, err := mp.Meter(instrumentationScope).Int64ObservableCounter(triggerInstallationRoleFallbackMetric,
		metric.WithUnit("{fire}"),
		metric.WithDescription("Cumulative count of dispatch_agent trigger fires that resolved an empty agentRole via the installation-default fire-time fallback"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(s.triggerInstallationRoleFallbackCount.Load())
			return nil
		}))
	return err
}

func (a *dispatchAgentAction) Authorize(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
) (FireAuthorized, *FireRefusal, error) {
	if a == nil || a.srv == nil {
		return nil, nil, errors.New("dispatch_agent action: server not configured")
	}
	s := a.srv
	payload, err := unmarshalDispatchAgentFirePayload(req.Payload, req.Authority.DefinitionKind)
	if err != nil {
		return nil, nil, err
	}

	var (
		sourceName    string
		signatureMode string
	)
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		if payload.Ephemeral {
			return nil, &FireRefusal{Reason: "ephemeral agents are not yet supported"}, nil
		}
		switch payload.GithubToken {
		case "", DispatchAgentGitHubTokenUserPreferred, DispatchAgentGitHubTokenInstallation:
		default:
			return nil, &FireRefusal{Reason: "unsupported githubToken mode"}, nil
		}
		if req.Event != nil {
			ep, replayRefusal, replayErr := s.checkTriggerFireReplaySafety(ctx, req.Event)
			if replayErr != nil {
				return nil, nil, replayErr
			}
			if replayRefusal != nil {
				return nil, replayRefusal, nil
			}
			if ep != nil {
				sourceName = ep.Name
			}
			if req.Event.SourceKind == store.TriggerSourceKindWebhook {
				signatureMode = trigger.WebhookEventVerificationMode(req.Event.Attributes, ep)
			}
			// Stage 3 §4.4 defense-in-depth: refuse stale events from replay-protected sources.
			if req.Event.Attributes["stale"] == "true" {
				return nil, &FireRefusal{Reason: trigger.ErrFireStaleEvent}, nil
			}
		}
	}

	fireID := req.Authority.FireID
	var (
		requestedRole        AgentRole
		payloadGitHubToken   string
		effectiveGitHubToken string
		roleSource           string
	)
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		requestedRole = AgentRole(payload.AgentRole)
		evSourceKind := ""
		if req.Event != nil {
			evSourceKind = req.Event.SourceKind
		}
		payloadGitHubToken = resolveEffectiveDispatchGitHubToken(payload.GithubToken, evSourceKind)
	}
	parentUsesInst, err := s.parentAgentUsesInstallationGitHubToken(ctx, auth)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s: %w", errAgentCreatorUnreadable, auth.PrincipalID, err)
	}
	// ptone/scion#10412 L3: classify by the effective token at fire time.
	// When parentUsesInst injects the installation token, apply the installation
	// default ladder (baseline) instead of the general ladder.
	injected := parentUsesInst && payloadGitHubToken != DispatchAgentGitHubTokenInstallation
	effectiveGitHubToken = payloadGitHubToken
	tokenSource := tokenSourcePayload
	if payloadGitHubToken == DispatchAgentGitHubTokenInstallation || injected {
		effectiveGitHubToken = DispatchAgentGitHubTokenInstallation
		if injected {
			tokenSource = tokenSourceParentInjection
		}
	}
	roleLadder := roleLadderGeneral
	if effectiveGitHubToken == DispatchAgentGitHubTokenInstallation {
		roleLadder = roleLadderInstallation
	}
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		roleSource = payload.AgentRoleSource
		if roleSource == "" {
			if payload.NoAuth || payload.AgentRole != "" {
				roleSource = AgentRoleSourceExplicit
			} else if effectiveGitHubToken == DispatchAgentGitHubTokenInstallation {
				roleSource = AgentRoleSourceInstallationDefault
			} else {
				roleSource = AgentRoleSourceLadder
			}
		}
	}
	resolvedRole, project, err := s.authorizeDispatchAgentFire(
		ctx,
		req.ProjectID,
		fireID,
		req.Authority.DefinitionKind,
		auth,
		identity,
		requestedRole,
		payload.NoAuth,
		effectiveGitHubToken,
		roleSource,
	)
	if err != nil {
		if errors.Is(err, errDispatchAgentProjectLookup) {
			return nil, nil, err
		}
		if !isDryRunPreview(ctx) {
			slog.Warn("Scheduler: dispatch_agent refused at fire time",
				"eventID", fireID,
				"definitionKind", req.Authority.DefinitionKind,
				"definitionID", req.Authority.DefinitionID,
				"projectID", req.ProjectID,
				"principal_kind", auth.PrincipalKind,
				"principal_id", auth.PrincipalID,
				"authorization_revision", auth.Revision,
				"error", err)
		}
		return nil, dispatchAgentRefusalReason(req, err), nil
	}
	resolvedRole.roleLadder = roleLadder
	resolvedRole.tokenSource = tokenSource
	resolvedRole.parentUsesInst = parentUsesInst
	resolvedRole.parentInstDecided = true
	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger &&
		payload.AgentRole == "" &&
		!payload.NoAuth &&
		effectiveGitHubToken == DispatchAgentGitHubTokenInstallation {
		s.triggerInstallationRoleFallbackCount.Add(1)
		slog.Info("Trigger dispatch_agent: resolved empty agentRole via installation-default fire fallback",
			"trigger_id", req.Authority.DefinitionID,
			"fire_id", fireID,
			"project_id", req.ProjectID,
			"resolved_role", string(resolvedRole.preCapRole))
	}

	edgeCeiling, edgeProvenance, err := s.fireEffectCeiling(ctx, auth)
	if err != nil {
		if errors.Is(err, errScheduledAuthorityDenied) {
			if !isDryRunPreview(ctx) {
				slog.Warn("Scheduler: dispatch_agent ceiling denied at fire time",
					"eventID", fireID,
					"definitionKind", req.Authority.DefinitionKind,
					"definitionID", req.Authority.DefinitionID,
					"projectID", req.ProjectID,
					"error", err)
			}
			return nil, dispatchAgentRefusalReason(req, err), nil
		}
		return nil, nil, err
	}

	if err := s.fireStanding(ctx, auth, nil); err != nil {
		return nil, dispatchAgentRefusalReason(req, err), nil
	}

	var projectName string
	if project != nil {
		projectName = project.Name
	}
	return &dispatchAgentAuthorized{
		payload:        payload,
		auth:           auth,
		identity:       identity,
		creatorName:    fireCreatorName(auth),
		edgeCeiling:    edgeCeiling,
		edgeProvenance: edgeProvenance,
		resolvedRole:   resolvedRole,
		roleSource:     roleSource,
		project:        project,
		projectName:    projectName,
		sourceName:     sourceName,
		signatureMode:  signatureMode,
	}, nil, nil
}

func (a *dispatchAgentAction) Fire(ctx context.Context, req hubfire.FireRequest, authorized FireAuthorized) (hubfire.FireOutcome, error) {
	if a == nil || a.srv == nil {
		return hubfire.FireOutcome{}, errors.New("dispatch_agent action: server not configured")
	}
	da, ok := authorized.(*dispatchAgentAuthorized)
	if !ok || da == nil {
		return hubfire.FireOutcome{}, errors.New("dispatch_agent action: missing authorized state")
	}

	if req.Authority.DefinitionKind == hubfire.DefinitionKindTrigger {
		return a.fireTriggerDispatchAgent(ctx, req, da)
	}

	staleness := time.Since(req.FireAt)
	if !req.FireAt.IsZero() && staleness > 1*time.Minute {
		slog.Warn("Scheduler: firing stale dispatch_agent event",
			"eventID", req.Authority.FireID,
			"agentName", da.payload.AgentName,
			"scheduledFor", req.FireAt.UTC().Format(time.RFC3339),
			"staleness", staleness.Truncate(time.Second).String())
	}

	resolvedRole := da.resolvedRole
	agent, err := a.srv.createAgentHeadless(ctx, HeadlessCreate{
		ProjectID:      req.ProjectID,
		Authority:      da.auth,
		Identity:       da.identity,
		CreatorName:    da.creatorName,
		EdgeCeiling:    da.edgeCeiling,
		EdgeProvenance: da.edgeProvenance,
		NoAuth:         da.payload.NoAuth,
		resolvedRole:   &resolvedRole,
		Name:           da.payload.AgentName,
		Template:       da.payload.Template,
		Task:           da.payload.Task,
		Branch:         da.payload.Branch,
		Detached:       true,
		NotifyBlocked: func(ctx context.Context, existing *store.Agent, placementRefused bool) {
			a.srv.notifyFireBlocked(ctx, req, existing, placementRefused)
		},
	})
	if err != nil {
		return hubfire.FireOutcome{}, err
	}
	var resultRef string
	if agent != nil {
		resultRef = agent.ID
	}
	return hubfire.FireOutcome{
		Status:    hubfire.FireStatusFired,
		ResultRef: resultRef,
	}, nil
}

// payloadErrorVars returns a PayloadValueError only when a template actually
// attempts to look up an event.payload.* path, so non-JSON event bodies do not
// fail triggers that never reference event.payload.*.
type payloadErrorVars struct {
	err error
}

func (p payloadErrorVars) Lookup(path string) (string, bool, error) {
	if strings.HasPrefix(path, "event.payload.") || strings.HasPrefix(path, "event.payload[") {
		return "", false, p.err
	}
	return "", false, nil
}

func buildDispatchTemplateVars(req hubfire.FireRequest, da *dispatchAgentAuthorized) triggertemplate.Vars {
	ev := req.Event
	triggerID := req.Authority.DefinitionID
	triggerName := ""
	if ev.Trigger != nil {
		if ev.Trigger.ID != "" {
			triggerID = ev.Trigger.ID
		}
		triggerName = ev.Trigger.Name
	}

	// Hub-assigned trusted values are placed FIRST in ChainVars so event-derived
	// data can never answer or shadow a trusted path (§5.2, §5.3).
	trusted := triggertemplate.MapVars{
		"event.id":          ev.ID,
		"event.source.kind": ev.SourceKind,
		"event.source.id":   ev.SourceID,
		"event.received_at": ev.ReceivedAt.UTC().Format(time.RFC3339),
		"trigger.id":        triggerID,
		"trigger.name":      triggerName,
		"project.id":        req.ProjectID,
		"project.name":      da.projectName,
	}
	if da.sourceName != "" {
		trusted["event.source.name"] = da.sourceName
	}

	untrusted := triggertemplate.MapVars{
		"event.type":    ev.Type,
		"event.subject": ev.Subject,
	}
	if !ev.OccurredAt.IsZero() {
		untrusted["event.occurred_at"] = ev.OccurredAt.UTC().Format(time.RFC3339)
	}
	for k, v := range ev.Attributes {
		untrusted["event.attributes."+k] = v
	}

	var payloadVars triggertemplate.Vars
	if ev.PayloadRef != "" {
		payloadVars = payloadErrorVars{err: triggertemplate.ErrPayloadOutOfLine}
	} else if len(ev.Payload) > 0 && len(ev.Payload) <= trigger.MaxPayloadBytes {
		pv, err := triggertemplate.NewPayloadVars(ev.Payload)
		if err != nil {
			payloadVars = payloadErrorVars{err: err}
		} else {
			payloadVars = pv
		}
	}

	return triggertemplate.ChainVars(trusted, untrusted, payloadVars)
}

func (s *Server) renderDispatchReuseMessage(ctx context.Context, req hubfire.FireRequest) (string, *hubfire.FireOutcome, error) {
	if s == nil || s.store == nil || req.Event == nil {
		return "", nil, nil
	}
	payload, err := unmarshalDispatchAgentFirePayload(req.Payload, req.Authority.DefinitionKind)
	if err != nil {
		return "", nil, err
	}
	if strings.TrimSpace(payload.ReuseMessage) == "" {
		return "", nil, nil
	}
	var projectName, sourceName, signatureMode string
	if proj, pErr := s.store.GetProject(ctx, req.ProjectID); pErr == nil && proj != nil {
		projectName = proj.Name
	}
	if req.Event.SourceKind == store.TriggerSourceKindWebhook {
		var ep *store.WebhookEndpoint
		if req.Event.SourceID != "" {
			if loaded, epErr := s.store.GetWebhookEndpoint(ctx, req.Event.SourceID); epErr == nil && loaded != nil {
				ep = loaded
				sourceName = loaded.Name
			}
		}
		signatureMode = trigger.WebhookEventVerificationMode(req.Event.Attributes, ep)
	}
	da := &dispatchAgentAuthorized{
		payload:       payload,
		projectName:   projectName,
		sourceName:    sourceName,
		signatureMode: signatureMode,
	}
	vars := buildDispatchTemplateVars(req, da)
	rendered, rErr := renderTemplateSlot(payload.ReuseMessage, triggertemplate.SlotMessage, vars, payload.UntrustedVars)
	if rErr != nil {
		refusal := (&dispatchAgentAction{srv: s}).refuseTemplateRender(ctx, req, triggertemplate.SlotMessage, rErr)
		return "", &refusal, nil
	}
	return rendered, nil, nil
}

func renderTemplateSlot(raw, slot string, vars triggertemplate.Vars, allowed []string, opts ...triggertemplate.RenderOption) (string, error) {
	tmpl, err := triggertemplate.Parse(raw, slot)
	if err != nil {
		return "", err
	}
	rendered, _, err := tmpl.Render(vars, allowed, opts...)
	if err != nil {
		return "", err
	}
	return rendered, nil
}

// resolveEffectiveDispatchGitHubToken normalizes a stored dispatch_agent
// githubToken value for sourceKind: "" resolves to "installation" for github
// sources and "user_preferred" otherwise; non-empty values are returned as-is.
// Every hub comparison or decision on dispatch_agent githubToken uses this
// single helper so legacy empty-token rows behave identically to normalized rows.
func resolveEffectiveDispatchGitHubToken(stored, sourceKind string) string {
	if stored != "" {
		return stored
	}
	if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.Dispatch != nil && reg.Dispatch.DefaultCredentialModeAtRuntime != "" {
		return reg.Dispatch.DefaultCredentialModeAtRuntime
	}
	return DispatchAgentGitHubTokenUserPreferred
}

// hasProjectGitHubMintInstallation reports whether project itself has a
// configured GitHub App installation and the hub dispatcher has a minter wired.
// Unlike hasGitHubMintProjectForHeadless, this check is authority-free (it does
// not resolve FireAuthority or evaluate cross-project token-source labels) and
// is used by the read-only trigger render preview.
func (s *Server) hasProjectGitHubMintInstallation(project *store.Project) bool {
	if s == nil || project == nil || project.GitHubInstallationID == nil {
		return false
	}
	disp, ok := s.GetDispatcher().(*HTTPAgentDispatcher)
	return ok && disp != nil && isGitHubAppMinterConfigured(disp.githubAppMinter)
}

// buildDispatchFrameContext constructs the triggertemplate.FrameContext shared
// by both dispatch_agent fire execution and trigger render preview so the
// framing trailer's Source line and GitHub-unavailable note always agree.
func buildDispatchFrameContext(
	sourceKind string,
	sourceName string,
	signatureMode string,
	eventID string,
	githubAccessUnavailable bool,
) triggertemplate.FrameContext {
	fc := triggertemplate.FrameContext{
		EndpointName:  sourceName,
		SignatureMode: signatureMode,
		EventID:       eventID,
	}
	if policy, ok := trigger.LookupSourceKind(sourceKind); ok && policy.FrameSourceLabel != "" {
		fc.Source = policy.FrameSourceLabel
	}
	if githubAccessUnavailable {
		fc.Notes = append(fc.Notes, githubAccessUnavailableNote)
	}
	return fc
}

func (a *dispatchAgentAction) refuseTemplateRender(ctx context.Context, req hubfire.FireRequest, fallbackSlot string, err error) hubfire.FireOutcome {
	slot := fallbackSlot
	path := ""
	reason := string(triggertemplate.KindValueRejected)

	var re *triggertemplate.RenderError
	var ue *triggertemplate.UntrustedVarError
	var pe *triggertemplate.ParseError
	switch {
	case errors.As(err, &re):
		if re.Slot != "" {
			slot = re.Slot
		}
		path = re.Path
		if re.Reason == triggertemplate.ErrPayloadOutOfLine.Error() {
			reason = triggertemplate.ErrPayloadOutOfLine.Error()
		} else if re.Kind != "" {
			reason = string(re.Kind)
		}
	case errors.As(err, &ue):
		if ue.Slot != "" {
			slot = ue.Slot
		}
		path = ue.Path
	case errors.As(err, &pe):
		if pe.Slot != "" {
			slot = pe.Slot
		}
	}

	eventID := ""
	if req.Event != nil {
		eventID = req.Event.ID
	}
	// Never log expanded values or rendered output (§5.2, §5.3).
	a.srv.triggerTemplateRefusalAudit().RecordTemplateRefusal(ctx, trigger.TemplateRefusalAuditRecord{
		ProjectID: req.ProjectID,
		TriggerID: req.Authority.DefinitionID,
		EventID:   eventID,
		FireID:    req.Authority.FireID,
		Slot:      slot,
		Path:      path,
		Reason:    reason,
	})
	return hubfire.FireOutcome{
		Status: hubfire.FireStatusRefused,
		Error:  reason,
	}
}

func (a *dispatchAgentAction) fireTriggerDispatchAgent(
	ctx context.Context,
	req hubfire.FireRequest,
	da *dispatchAgentAuthorized,
	beforeCreate ...func(context.Context) error,
) (hubfire.FireOutcome, error) {
	ev := req.Event
	if ev == nil {
		return hubfire.FireOutcome{}, errors.New("dispatch_agent trigger fire: missing event")
	}

	triggerID := req.Authority.DefinitionID
	triggerName := ""
	subjectMode := ""
	fireSubject := ""
	if ev.Trigger != nil {
		if ev.Trigger.ID != "" {
			triggerID = ev.Trigger.ID
		}
		triggerName = ev.Trigger.Name
		subjectMode = ev.Trigger.SubjectMode
		fireSubject = ev.Trigger.FireSubject
	}

	// Subject claim (§5.3, §5.6): mode "new" never claims; modes "skip" and
	// "reuse" claim atomically on the dispatcher's derived fire subject before
	// render/create, returning skipped "subject busy" if a live claim exists
	// (lazily releasing a claim whose agent is terminal/deleted via Live) — the
	// dispatcher treats "subject busy" as a terminal skip for "skip" mode and
	// defers non-terminally with RetryAt for "reuse" mode (ptone/scion#9135) —
	// bind in commitAgentCreate's transaction, and release explicitly only when
	// no Bind committed. Once Bind commits, later create errors (including
	// post-commit paths in createAgentHeadless where the agent row may survive:
	// ErrLaunchInvalidPhase, errStartingWrite, store.ErrClaimPredicate,
	// errStartClaimLost) leave the bound claim to Live, hourly maintenance, and
	// the agent deletion cascade.
	var (
		onCommitTx    func(ctx context.Context, tx store.Store, agentID string) error
		onCommitted   func(agentID string)
		bindCommitted bool
	)
	if subjectMode == store.TriggerSubjectModeSkip || subjectMode == store.TriggerSubjectModeReuse {
		claims := trigger.NewSubjectClaims(a.srv.store, a.srv.store, time.Now).WithMetrics(serverTriggerMetrics{srv: a.srv})
		claimSubject := fireSubject
		if claimSubject == "" {
			// Unreachable from the dispatcher (which sets FireSubject from deriveFireSubject); kept for non-dispatcher callers.
			claimSubject = ev.Subject
		}
		actionIndex := 0
		if ev.Trigger != nil {
			actionIndex = ev.Trigger.ActionIndex
		}
		claim, existing, cErr := claims.Claim(ctx, triggerID, actionIndex, claimSubject, ev.ID, req.Authority.FireID)
		if cErr != nil {
			return hubfire.FireOutcome{}, fmt.Errorf("claim trigger subject: %w", cErr)
		}
		if existing != nil {
			if existing.AgentID != "" {
				live, lErr := claims.Live(ctx, triggerID, actionIndex, claimSubject)
				if lErr != nil {
					return hubfire.FireOutcome{}, fmt.Errorf("check live trigger subject claim: %w", lErr)
				}
				if live == nil {
					claim, existing, cErr = claims.Claim(ctx, triggerID, actionIndex, claimSubject, ev.ID, req.Authority.FireID)
					if cErr != nil {
						return hubfire.FireOutcome{}, fmt.Errorf("re-claim trigger subject: %w", cErr)
					}
				}
			}
			if existing != nil {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusSkipped,
					Error:  trigger.ErrFireSubjectBusy,
				}, nil
			}
		}
		defer func() {
			if bindCommitted {
				return
			}
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if rErr := claims.Release(rctx, claim); rErr != nil {
				slog.Warn("trigger: failed to release subject claim",
					"trigger_id", triggerID,
					"claim_id", claim.ID,
					"fire_id", claim.FireID,
					"error", rErr)
			}
		}()
		onCommitTx = func(txCtx context.Context, tx store.Store, agentID string) error {
			txClaims := trigger.NewSubjectClaims(tx, tx, nil)
			if bErr := txClaims.Bind(txCtx, claim, agentID); bErr != nil {
				return fmt.Errorf("bind trigger subject claim: %w", bErr)
			}
			return nil
		}
		onCommitted = func(_ string) {
			bindCommitted = true
		}
	}

	vars := buildDispatchTemplateVars(req, da)

	// Render author labels in deterministic key order, then merge hub provenance
	// labels (hub wins) BEFORE rendering the task slot so the GitHub App mint
	// project check sees the final labels (e.g. token-source project label).
	mergedLabels := make(map[string]string, len(da.payload.Labels)+hubAppliedTriggerLabelCount)
	if len(da.payload.Labels) > 0 {
		keys := make([]string, 0, len(da.payload.Labels))
		for k := range da.payload.Labels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			// P1c-5b security L1: defense in depth for legacy trigger rows that
			// may predate authoring-time reserved-key rejection (e.g.
			// scion.dev/github-token-source-project). Drop reserved keys from
			// author labels before rendering or merging.
			if reservedTriggerLabelKeys[k] {
				slog.WarnContext(ctx, "trigger dispatch_agent: dropping reserved author label key at fire time",
					"project_id", req.ProjectID,
					"trigger_id", triggerID,
					"fire_id", req.Authority.FireID,
					"key", k)
				continue
			}
			val, rErr := renderTemplateSlot(da.payload.Labels[k], triggertemplate.SlotLabel, vars, da.payload.UntrustedVars)
			if rErr != nil {
				return a.refuseTemplateRender(ctx, req, triggertemplate.SlotLabel, rErr), nil
			}
			mergedLabels[k] = val
		}
	}
	mergedLabels[triggerLabelKeyTrigger] = triggerID
	mergedLabels[triggerLabelKeyTriggerEvent] = ev.ID
	mergedLabels[triggerLabelKeyTriggerSource] = ev.SourceKind
	if err := labels.Validate(mergedLabels); err != nil {
		return a.refuseTemplateRender(ctx, req, triggertemplate.SlotLabel, &triggertemplate.RenderError{
			Kind: triggertemplate.KindValueRejected,
			Slot: triggertemplate.SlotLabel,
		}), nil
	}

	effectiveGitHubToken := resolveEffectiveDispatchGitHubToken(da.payload.GithubToken, ev.SourceKind)
	parentUsesInst := da.resolvedRole.parentUsesInst
	if !da.resolvedRole.parentInstDecided {
		var err error
		parentUsesInst, err = a.srv.parentAgentUsesInstallationGitHubToken(ctx, da.auth)
		if err != nil {
			return hubfire.FireOutcome{}, fmt.Errorf("%w: %s: %w", errAgentCreatorUnreadable, da.auth.PrincipalID, err)
		}
	}
	if parentUsesInst {
		effectiveGitHubToken = DispatchAgentGitHubTokenInstallation
	}
	githubAccessUnavailable := effectiveGitHubToken == DispatchAgentGitHubTokenInstallation &&
		!a.srv.hasGitHubMintProjectForHeadless(ctx, da.project, da.auth, mergedLabels)
	frameOpt := triggertemplate.WithFrame(buildDispatchFrameContext(
		ev.SourceKind,
		da.sourceName,
		da.signatureMode,
		ev.ID,
		githubAccessUnavailable,
	))

	renderedTask, err := renderTemplateSlot(da.payload.Task, triggertemplate.SlotTask, vars, da.payload.UntrustedVars, frameOpt)
	if err != nil {
		return a.refuseTemplateRender(ctx, req, triggertemplate.SlotTask, err), nil
	}

	var renderedName string
	if da.payload.AgentName != "" {
		renderedName, err = renderTemplateSlot(da.payload.AgentName, triggertemplate.SlotName, vars, da.payload.UntrustedVars)
		if err != nil {
			return a.refuseTemplateRender(ctx, req, triggertemplate.SlotName, err), nil
		}
	}

	var renderedBranch string
	if da.payload.Branch != "" {
		renderedBranch, err = renderTemplateSlot(da.payload.Branch, triggertemplate.SlotBranch, vars, da.payload.UntrustedVars)
		if err != nil {
			return a.refuseTemplateRender(ctx, req, triggertemplate.SlotBranch, err), nil
		}
		// Strip an author's literal refs/heads/ prefix so downstream git
		// operations never double-prefix refs/heads/refs/heads/... (§5.3).
		if trimmed, ok := strings.CutPrefix(renderedBranch, "refs/heads/"); ok {
			if err := gitref.ValidBranch(trimmed); err != nil {
				return a.refuseTemplateRender(ctx, req, triggertemplate.SlotBranch, &triggertemplate.RenderError{
					Kind: triggertemplate.KindValueRejected,
					Slot: triggertemplate.SlotBranch,
				}), nil
			}
			renderedBranch = trimmed
		}
	}

	// Name resolution and normal create-path name checks (§5.3).
	baseName := renderedName
	if baseName == "" {
		var genErr error
		baseName, genErr = defaultTriggerAgentName(triggerName)
		if genErr != nil {
			return hubfire.FireOutcome{}, fmt.Errorf("generate default agent name: %w", genErr)
		}
	}
	if _, err := api.ValidateDisplayName(baseName); err != nil {
		return a.refuseTemplateRender(ctx, req, triggertemplate.SlotName, &triggertemplate.RenderError{
			Kind: triggertemplate.KindValueRejected,
			Slot: triggertemplate.SlotName,
		}), nil
	}
	baseSlug, err := api.ValidateAgentName(baseName)
	if err != nil {
		return a.refuseTemplateRender(ctx, req, triggertemplate.SlotName, &triggertemplate.RenderError{
			Kind: triggertemplate.KindValueRejected,
			Slot: triggertemplate.SlotName,
		}), nil
	}

	// Event-context injection (§5.4): 3 allow-listed env vars + home file.
	eventEnv := map[string]string{
		EventEnvKeyTriggerEventID:   ev.ID,
		EventEnvKeyTriggerID:        triggerID,
		EventEnvKeyTriggerEventFile: HeadlessEventFileContainerPath,
	}
	eventBody := buildDispatchedEventBody(ev)
	eventBody.FireID = req.Authority.FireID
	var eventFileBuf bytes.Buffer
	enc := json.NewEncoder(&eventFileBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(eventBody); err != nil {
		return hubfire.FireOutcome{}, fmt.Errorf("marshal trigger event file: %w", err)
	}
	eventFileBytes := bytes.TrimSuffix(eventFileBuf.Bytes(), []byte("\n"))
	if len(eventFileBytes) > maxHeadlessEventFileBytes {
		return hubfire.FireOutcome{
			Status: hubfire.FireStatusFailed,
			Error:  "event file too large",
		}, nil
	}

	nameConflict := da.payload.NameConflict
	if nameConflict == "" {
		nameConflict = DispatchAgentNameConflictSuffix
	}

	// Serialize concurrency, per-project live trigger-agent cap checks, and
	// the binding Q2 action-time M1/D2 re-check (ptone/scion#10466) inside
	// commitAgentCreate's transaction so revocation rolls back with zero effect.
	claimCommitTx := onCommitTx
	onCommitTx = func(txCtx context.Context, tx store.Store, agentID string) error {
		if refused, rErr := a.srv.recheckActionSystemOneAuthority(txCtx, tx, req); rErr != nil {
			return rErr
		} else if refused {
			return errActionRecordedAuthorityRefused
		}
		if lErr := a.srv.checkTriggerDispatchAgentLimitsInTx(txCtx, tx, req); lErr != nil {
			return lErr
		}
		if claimCommitTx != nil {
			return claimCommitTx(txCtx, tx, agentID)
		}
		return nil
	}

	if len(beforeCreate) > 0 && beforeCreate[0] != nil {
		if bdErr := beforeCreate[0](ctx); bdErr != nil {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusLeaseLost,
			}, nil
		}
	}

	resolvedRole := da.resolvedRole
	candidate := baseSlug
	for attempt := 0; ; attempt++ {
		agent, createErr := a.srv.createAgentHeadless(ctx, HeadlessCreate{
			ProjectID:       req.ProjectID,
			Authority:       da.auth,
			Identity:        da.identity,
			CreatorName:     da.creatorName,
			EdgeCeiling:     da.edgeCeiling,
			EdgeProvenance:  da.edgeProvenance,
			AgentRole:       AgentRole(da.payload.AgentRole),
			AgentRoleSource: da.roleSource,
			NoAuth:          da.payload.NoAuth,
			resolvedRole:    &resolvedRole,
			Name:            candidate,
			Template:        da.payload.Template,
			Task:            renderedTask,
			Branch:          renderedBranch,
			Labels:          maps.Clone(mergedLabels),
			GitHubToken:     effectiveGitHubToken,
			EventEnv:        eventEnv,
			EventFile:       eventFileBytes,
			Detached:        true,
			OnCommitTx:      onCommitTx,
			OnCommitted:     onCommitted,
		})
		if createErr == nil {
			var agentID string
			if agent != nil {
				agentID = agent.ID
			}
			// Single named exception (app-shaped-source-seams.md §2.1 Amendment,
			// enforced by TestAckCommentAfterRecordHookCallSiteGuard): only
			// (*dispatchAgentAction).fireTriggerDispatchAgent may invoke AckComment.AfterRecord.
			var afterRecord func(context.Context)
			if da.payload.AckComment != nil {
				if reg, ok := LookupTriggerSourceHub(ev.SourceKind); ok && reg.AckComment != nil && reg.AckComment.AfterRecord != nil {
					afterRecord = reg.AckComment.AfterRecord(a.srv, req, da, agent)
				}
			}
			return hubfire.FireOutcome{
				Status:        hubfire.FireStatusFired,
				ResultRef:     agentID,
				DeliveredVia:  store.TriggerFireDeliveredViaDispatchAgent,
				TargetAgentID: agentID,
				AfterRecord:   afterRecord,
			}, nil
		}
		if errors.Is(createErr, errActionRecordedAuthorityRefused) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusRefused,
				Error:  trigger.ErrFireRecordedAuthorityRefused,
			}, nil
		}
		var limitSkip *triggerLimitSkipError
		if errors.As(createErr, &limitSkip) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  limitSkip.reason,
			}, nil
		}
		if errors.Is(createErr, errHeadlessAgentExists) || errors.Is(createErr, store.ErrAlreadyExists) {
			if nameConflict == DispatchAgentNameConflictSkip {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusSkipped,
					Error:  "agent name in use",
				}, nil
			}
			if attempt >= maxNameCollisionRetries {
				return hubfire.FireOutcome{
					Status: hubfire.FireStatusFailed,
					Error:  "name exhausted",
				}, nil
			}
			suffixed, sErr := appendRandomHexSuffix(baseSlug)
			if sErr != nil {
				return hubfire.FireOutcome{}, fmt.Errorf("generate name collision suffix: %w", sErr)
			}
			candidate = suffixed
			continue
		}
		var held *store.ClaimHeldError
		if errors.As(createErr, &held) {
			return hubfire.FireOutcome{
				Status: hubfire.FireStatusSkipped,
				Error:  "agent start already in progress",
			}, nil
		}
		return hubfire.FireOutcome{}, createErr
	}
}

var triggerBase32Encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func defaultTriggerAgentName(triggerName string) (string, error) {
	prefix := api.Slugify(triggerName)
	if prefix == "" {
		prefix = "trigger"
	}
	const suffixLen = 6
	const maxPrefix = api.MaxSlugLength - 1 - suffixLen // 63 - 7 = 56
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if prefix == "" {
			prefix = "trigger"
		}
	}
	var raw [4]byte // 32 bits -> 7 base32 chars; take first 6
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	suffix := triggerBase32Encoding.EncodeToString(raw[:])[:suffixLen]
	return prefix + "-" + suffix, nil
}

func appendRandomHexSuffix(baseSlug string) (string, error) {
	const suffixLen = 4
	const maxPrefix = api.MaxSlugLength - 1 - suffixLen // 63 - 5 = 58
	prefix := baseSlug
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if prefix == "" {
			prefix = "agent"
		}
	}
	var raw [2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(raw[:]), nil
}
