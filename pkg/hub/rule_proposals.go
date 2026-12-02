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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
)

const (
	ruleProposalsChatKeyPrefix = "rule-proposals:"
	ruleProposalChoiceApprove  = "approve"
	ruleProposalChoiceReject   = "reject"

	ErrCodeProposalStale           = "proposal_stale"
	ErrCodeProposalExpired         = "proposal_expired"
	ErrCodeProposalNotPending      = "proposal_not_pending"
	ErrCodeTooManyPendingProposals = "too_many_pending_proposals"

	mutationTypeRuleProposalApprove  = "rule_proposal_approve"
	mutationTypeRuleProposalReject   = "rule_proposal_reject"
	mutationTypeRuleProposalWithdraw = "rule_proposal_withdraw"
)

func ruleProposalChatKey(projectID string) string {
	return ruleProposalsChatKeyPrefix + projectID
}

func isRuleProposalChatKey(chatKey string) (string, bool) {
	if !strings.HasPrefix(chatKey, ruleProposalsChatKeyPrefix) {
		return "", false
	}
	pid := strings.TrimPrefix(chatKey, ruleProposalsChatKeyPrefix)
	if pid == "" {
		return "", false
	}
	return pid, true
}

func ruleProposalDecisionKey(proposalID string) string {
	short := strings.ReplaceAll(proposalID, "-", "")
	if len(short) > 12 {
		short = short[:12]
	}
	return "rp-" + short
}

// ruleProposalBaseBinding binds an existing-target proposal to the exact
// target trigger state at submission time (authorization_revision for the
// apply-time CAS plus a canonical SHA-256 projection digest that also detects
// non-revision-bumping edits such as name, description, and pause/resume).
type ruleProposalBaseBinding struct {
	AuthorizationRevision int64  `json:"authorization_revision"`
	TargetDigest          string `json:"target_digest"`
}

// ruleProposalContentEnvelope wraps existing-target proposal payloads
// (update, delete, enable) together with the base projection binding while
// preserving Payload verbatim as json.RawMessage.
type ruleProposalContentEnvelope struct {
	Base    *ruleProposalBaseBinding `json:"base,omitempty"`
	Payload json.RawMessage          `json:"payload"`
}

type ruleProposalEnablePayload struct {
	Enabled bool `json:"enabled"`
}

type ruleProposalDeletePayload struct {
	Action string `json:"action"`
}

type triggerCanonicalAction struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

type triggerCanonicalProjection struct {
	Name                    string                     `json:"name"`
	Description             string                     `json:"description"`
	Status                  string                     `json:"status"`
	SourceKind              string                     `json:"source_kind"`
	SourceID                string                     `json:"source_id"`
	MatchTypes              []string                   `json:"match_types"`
	MatchRules              []triggerrule.Rule         `json:"match_rules"`
	MatchForm               string                     `json:"match_form"`
	SubjectDialect          string                     `json:"subject_dialect"`
	SubjectRule             string                     `json:"subject_rule"`
	SubjectMode             string                     `json:"subject_mode"`
	CoalesceWindowSeconds   int                        `json:"coalesce_window_seconds"`
	Actions                 []triggerCanonicalAction   `json:"actions"`
	Notify                  *store.TriggerNotifyPolicy `json:"notify,omitempty"`
	MaxFiresPerMinute       int                        `json:"max_fires_per_minute"`
	MaxConcurrentDispatches int                        `json:"max_concurrent_dispatches"`
	AuthorizationRevision   int                        `json:"authorization_revision"`
}

// computeTriggerTargetDigest computes the canonical SHA-256 projection digest
// over all user-visible and execution-relevant fields of tr (name, description,
// status, source, match, subject, actions incl. role fields, notify, limits,
// and authorization_revision).
func computeTriggerTargetDigest(tr *store.Trigger) (string, error) {
	if tr == nil {
		return "", errors.New("nil trigger")
	}
	rules, err := triggerMatchRules(*tr)
	if err != nil {
		return "", err
	}
	actions, err := triggerActions(*tr)
	if err != nil {
		return "", err
	}
	canonActions := make([]triggerCanonicalAction, len(actions))
	for i, a := range actions {
		var parsed any
		if strings.TrimSpace(a.Payload) != "" {
			if err := json.Unmarshal([]byte(a.Payload), &parsed); err != nil {
				parsed = a.Payload
			}
		}
		canonActions[i] = triggerCanonicalAction{
			Type:    a.Type,
			Payload: parsed,
		}
	}
	var matchTypes []string
	if len(tr.MatchTypes) > 0 {
		matchTypes = append([]string(nil), tr.MatchTypes...)
	}
	proj := triggerCanonicalProjection{
		Name:                    tr.Name,
		Description:             tr.Description,
		Status:                  tr.Status,
		SourceKind:              tr.SourceKind,
		SourceID:                tr.SourceID,
		MatchTypes:              matchTypes,
		MatchRules:              rules,
		MatchForm:               tr.MatchForm,
		SubjectDialect:          tr.SubjectDialect,
		SubjectRule:             tr.SubjectRule,
		SubjectMode:             tr.SubjectMode,
		CoalesceWindowSeconds:   tr.CoalesceWindowSeconds,
		Actions:                 canonActions,
		Notify:                  tr.Notify,
		MaxFiresPerMinute:       tr.MaxFiresPerMinute,
		MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
		AuthorizationRevision:   tr.AuthorizationRevision,
	}
	raw, err := json.Marshal(proj)
	if err != nil {
		return "", err
	}
	return store.ComputeRuleProposalDigest(raw), nil
}

func (s *Server) ruleProposalsEnabled() bool {
	return s != nil && s.experimentEnabled(experiments.RuleProposals)
}

func (s *Server) ruleProposalsConfig(ctx context.Context) opsettings.EffectiveRuleProposalsConfig {
	def := opsettings.DefaultRuleProposalsConfig()
	if s == nil || s.store == nil {
		return def
	}
	row, err := s.store.GetHubSetting(ctx, opsettings.RuleProposalsSectionName)
	if err != nil || row == nil || len(bytes.TrimSpace(row.Value)) == 0 {
		return def
	}
	doc, err := opsettings.ParseRuleProposalsDoc(row.Value)
	if err != nil {
		slog.WarnContext(ctx, "rule_proposals: invalid operational settings document; falling back to defaults", "error", err)
		return def
	}
	eff, err := doc.Resolve()
	if err != nil {
		slog.WarnContext(ctx, "rule_proposals: failed to resolve operational settings; falling back to defaults", "error", err)
		return def
	}
	return eff
}

// resolveAgentIDInProject resolves an agent target specified by agentID and/or
// agentName within projectID without authorization side effects. Returns ("", false)
// if missing, soft-deleted, ambiguous, or in another project (fail-closed).
func (s *Server) resolveAgentIDInProject(ctx context.Context, projectID, agentID, agentName string) (string, bool) {
	if s == nil || s.store == nil {
		return "", false
	}
	agentID = strings.TrimSpace(agentID)
	agentName = strings.TrimSpace(agentName)
	if agentID == "" && agentName == "" {
		return "", false
	}
	if agentID != "" {
		ag, err := s.store.GetAgent(ctx, agentID)
		if err != nil || ag == nil || !ag.DeletedAt.IsZero() || ag.ProjectID != projectID {
			return "", false
		}
		if agentName != "" && !strings.EqualFold(ag.Slug, agentName) && !strings.EqualFold(ag.Name, agentName) {
			return "", false
		}
		return ag.ID, true
	}
	ag, err := s.store.GetAgentBySlug(ctx, projectID, agentName)
	if err != nil || ag == nil || !ag.DeletedAt.IsZero() || ag.ProjectID != projectID {
		return "", false
	}
	return ag.ID, true
}

// classifyTriggerKeepDirect is the fail-closed server-side classifier for the
// agent self-message authoring carve-out (design §3.7(3)).
//
// Returns true ONLY iff:
//  1. identity is a non-delegated AgentIdentity with a non-empty ID;
//  2. every match rule is CEL (no system_one or other non-CEL dialect);
//  3. there is at least one action and EVERY action is "message" resolving to
//     the authoring agent itself within projectID (any unresolvable target,
//     non-message action, or other agent returns false);
//  4. if notify specifies an agent sink, it also resolves to the authoring agent.
func (s *Server) classifyTriggerKeepDirect(
	ctx context.Context,
	projectID string,
	identity Identity,
	matchRules []store.TriggerMatchRule,
	actionSpecs []TriggerActionSpec,
	notifySpec *TriggerNotifySpec,
) bool {
	if identity == nil || isNilIdentity(identity) || isDelegatedAgentIdentity(identity) {
		return false
	}
	agentIdent, ok := identity.(AgentIdentity)
	if !ok || strings.TrimSpace(agentIdent.ID()) == "" {
		return false
	}
	selfID := agentIdent.ID()

	for _, r := range matchRules {
		if normalizedTriggerRuleDialect(r.Dialect) != ruleengine.DialectCEL {
			return false
		}
	}

	if len(actionSpecs) == 0 {
		return false
	}
	for _, spec := range actionSpecs {
		if strings.TrimSpace(spec.Type) != store.TriggerActionMessage {
			return false
		}
		resolvedID, resolved := s.resolveAgentIDInProject(ctx, projectID, spec.AgentID, spec.AgentName)
		if !resolved || resolvedID != selfID {
			return false
		}
	}

	if notifySpec != nil && (strings.TrimSpace(notifySpec.AgentID) != "" || strings.TrimSpace(notifySpec.AgentName) != "") {
		resolvedID, resolved := s.resolveAgentIDInProject(ctx, projectID, notifySpec.AgentID, notifySpec.AgentName)
		if !resolved || resolvedID != selfID {
			return false
		}
	}

	return true
}

// classifyStoredTriggerKeepDirect classifies an existing stored trigger under
// the keep_direct carve-out. Fails closed on corrupt rules/actions or non-self
// targets.
func (s *Server) classifyStoredTriggerKeepDirect(ctx context.Context, projectID string, identity Identity, tr *store.Trigger) bool {
	if tr == nil {
		return false
	}
	rules, err := triggerMatchRules(*tr)
	if err != nil {
		return false
	}
	matchRules := make([]store.TriggerMatchRule, len(rules))
	for i, r := range rules {
		matchRules[i] = store.TriggerMatchRule{Dialect: r.Dialect, Expr: r.Expr}
	}
	actions, err := triggerActions(*tr)
	if err != nil || len(actions) == 0 {
		return false
	}
	specs := make([]TriggerActionSpec, len(actions))
	for i, a := range actions {
		specs[i] = buildTriggerActionSpecRaw(a.Type, a.Payload)
	}
	var notifySpec *TriggerNotifySpec
	if tr.Notify != nil {
		notifySpec = &TriggerNotifySpec{
			OnOutcomes: tr.Notify.OnOutcomes,
			UserNotice: tr.Notify.UserNotice,
			AgentID:    tr.Notify.AgentID,
			AgentName:  tr.Notify.AgentName,
		}
	}
	return s.classifyTriggerKeepDirect(ctx, projectID, identity, matchRules, specs, notifySpec)
}

// extractMatchRulesForClassify extracts raw TriggerMatchRule entries from a
// TriggerMatchSpec for classification without running authoring admission.
func extractMatchRulesForClassify(spec *TriggerMatchSpec) []store.TriggerMatchRule {
	if spec == nil {
		return nil
	}
	if spec.Rules != nil {
		out := make([]store.TriggerMatchRule, len(spec.Rules))
		for i, r := range spec.Rules {
			out[i] = store.TriggerMatchRule{
				Dialect: normalizedTriggerRuleDialect(r.Dialect),
				Expr:    r.Expr,
			}
		}
		return out
	}
	if spec.Expr != "" || strings.TrimSpace(spec.Dialect) != "" {
		return []store.TriggerMatchRule{{
			Dialect: normalizedTriggerRuleDialect(spec.Dialect),
			Expr:    spec.Expr,
		}}
	}
	return nil
}

// readRawTriggerRequestJSON reads up to maxTriggerRequestBodyBytes from r.Body,
// returning the exact raw bytes and unmarshaling into v.
func readRawTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool) {
	if r.Body == nil {
		BadRequest(w, "Invalid JSON body: empty body")
		return nil, false
	}
	limited := http.MaxBytesReader(w, r.Body, maxTriggerRequestBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		if isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
				fmt.Sprintf("request body exceeds %d byte limit", maxTriggerRequestBodyBytes), nil)
			return nil, false
		}
		BadRequest(w, "Invalid JSON body: "+err.Error())
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(trimmed) {
		BadRequest(w, "Invalid JSON body: expected UTF-8 JSON object")
		return nil, false
	}
	if err := json.Unmarshal(trimmed, v); err != nil {
		BadRequest(w, "Invalid JSON body: "+err.Error())
		return nil, false
	}
	return trimmed, true
}

// validateTriggerMatchSubmissionOnly validates trigger match syntax, schema,
// element bounds, CEL compile, and System One spec shape WITHOUT any authority,
// D1 allowlist, D2 agent-exclusion, or provider I/O checks (design §3.6.2(2)).
func (s *Server) validateTriggerMatchSubmissionOnly(
	w http.ResponseWriter,
	ctx context.Context,
	spec *TriggerMatchSpec,
	defaultTypes bool,
) bool {
	var types []string
	if spec != nil {
		types = spec.Types
	}
	if len(types) == 0 {
		if !defaultTypes {
			ValidationError(w, "match.types must contain at least 1 entry", nil)
			return false
		}
		types = []string{defaultWebhookMatchType}
	}
	if err := triggerrule.ValidateMatchTypes(types); err != nil {
		ValidationError(w, err.Error(), nil)
		return false
	}
	if spec != nil && spec.Rules != nil && hasAmbiguousScalarWithRules(spec.Dialect, spec.Expr) {
		writeAmbiguousTriggerMatchError(w)
		return false
	}

	var rawRules []TriggerMatchRuleSpec
	switch {
	case spec == nil:
		rawRules = nil
	case spec.Rules != nil:
		rawRules = spec.Rules
	default:
		if spec.Expr == "" {
			if strings.TrimSpace(spec.Dialect) != "" {
				ValidationError(w, "match.dialect requires a non-empty match.expr", nil)
				return false
			}
			rawRules = nil
		} else {
			rawRules = []TriggerMatchRuleSpec{{Dialect: spec.Dialect, Expr: spec.Expr}}
		}
	}

	if len(rawRules) == 0 {
		return true
	}
	if len(rawRules) > triggerrule.MaxMatchRules {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule,
			fmt.Sprintf("match.rules exceeds maximum of %d elements (got %d)", triggerrule.MaxMatchRules, len(rawRules)),
			map[string]any{"field": "match", "category": "size", "max_elements": triggerrule.MaxMatchRules, "count": len(rawRules)})
		return false
	}

	normalized := make([]store.TriggerMatchRule, len(rawRules))
	for i, elem := range rawRules {
		normalized[i] = store.TriggerMatchRule{
			Dialect: normalizedTriggerRuleDialect(elem.Dialect),
			Expr:    elem.Expr,
		}
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if len(encoded) > triggerrule.MaxMatchRulesJSONBytes {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule,
			fmt.Sprintf("encoded match.rules length %d exceeds maximum of %d bytes", len(encoded), triggerrule.MaxMatchRulesJSONBytes),
			map[string]any{"field": "match", "category": "size", "max_bytes": triggerrule.MaxMatchRulesJSONBytes, "bytes": len(encoded)})
		return false
	}

	var failures []triggerElementFailure
	for i, elem := range normalized {
		elemNum := i + 1
		if err := validateTriggerDialectName(elem.Dialect); err != nil {
			failures = append(failures, triggerElementFailure{
				entry:   map[string]any{"element": elemNum, "category": "dialect", "message": err.Error(), "line": 1, "column": 1},
				summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				kind:    ruleengine.KindFilter,
			})
			continue
		}
		if err := validateTriggerRuleExpr("match.expr", elem.Expr); err != nil {
			failures = append(failures, triggerElementFailure{
				entry:   map[string]any{"element": elemNum, "category": "control_characters", "message": err.Error(), "line": 1, "column": 1},
				summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				kind:    ruleengine.KindFilter,
			})
			continue
		}
		if elem.Expr == "" {
			msg := "match rule expression must not be empty"
			failures = append(failures, triggerElementFailure{
				entry:   map[string]any{"element": elemNum, "category": "empty", "message": msg, "line": 1, "column": 1},
				summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, msg),
				kind:    ruleengine.KindFilter,
			})
			continue
		}
		if len(elem.Expr) > triggerrule.MaxMatchRuleBytes {
			msg := fmt.Sprintf("rule length %d exceeds maximum of %d bytes", len(elem.Expr), triggerrule.MaxMatchRuleBytes)
			failures = append(failures, triggerElementFailure{
				entry:   map[string]any{"element": elemNum, "category": "size", "message": msg, "line": 1, "column": 1},
				summary: fmt.Sprintf("invalid match rule [element %d] at line 1, column 1 (size): %s", elemNum, msg),
				kind:    ruleengine.KindFilter,
			})
			continue
		}

		switch elem.Dialect {
		case ruleengine.DialectCEL:
			if err := s.compileTriggerMatchRule(ctx, ruleengine.DialectCEL, elem.Expr); err != nil {
				var ce *celengine.CompileError
				if errors.As(err, &ce) {
					failures = append(failures, triggerElementFailure{
						entry: map[string]any{
							"element": elemNum, "category": ce.Category, "message": ce.Message, "line": ce.Line, "column": ce.Column,
						},
						summary: fmt.Sprintf("invalid match rule [element %d] at line %d, column %d (%s): %s",
							elemNum, ce.Line, ce.Column, ce.Category, ce.Message),
						kind: ruleengine.Kind(ce.Kind),
					})
					continue
				}
				writeErrorFromErr(w, err, "")
				return false
			}
		case systemone.DialectName:
			// Syntax/spec-shape validation only: no D1 allowlist, no D2 check, no provider I/O.
			if _, err := systemonespec.ParseEnvelope([]byte(elem.Expr)); err != nil {
				var soCE *systemonespec.CompileError
				if errors.As(err, &soCE) {
					entry := map[string]any{
						"element": elemNum, "dialect": elem.Dialect, "category": string(soCE.Category), "message": soCE.Message, "line": 1, "column": 1,
					}
					if soCE.Path != "" {
						entry["path"] = soCE.Path
					}
					failures = append(failures, triggerElementFailure{
						entry:   entry,
						summary: fmt.Sprintf("invalid match rule [element %d] (%s): %s", elemNum, soCE.Category, soCE.Message),
						kind:    ruleengine.KindFilter,
					})
					continue
				}
				failures = append(failures, triggerElementFailure{
					entry:   map[string]any{"element": elemNum, "dialect": elem.Dialect, "category": "syntax", "message": err.Error(), "line": 1, "column": 1},
					summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
					kind:    ruleengine.KindFilter,
				})
				continue
			}
		default:
			failures = append(failures, triggerElementFailure{
				entry:    map[string]any{"element": elemNum, "dialect": elem.Dialect, "reason": "dialect_not_allowed", "category": "dialect_not_allowed"},
				summary:  fmt.Sprintf("unsupported match dialect %q [element %d]: dialect_not_allowed", elem.Dialect, elemNum),
				consumer: triggerrule.ConsumerName,
			})
		}
	}

	if len(failures) > 0 {
		writeTriggerMatchElementErrors(w, failures)
		return false
	}
	return true
}

func validateTriggerActionSpecsSubmissionOnly(w http.ResponseWriter, specs []TriggerActionSpec) bool {
	for _, spec := range specs {
		actionType := strings.TrimSpace(spec.Type)
		if !validateTriggerActionCrossFields(w, actionType, &spec) {
			return false
		}
		switch actionType {
		case store.TriggerActionMessage,
			store.TriggerActionDispatchAgent,
			store.TriggerActionExec,
			store.TriggerActionGitHubComment:
		default:
			ValidationError(w, fmt.Sprintf("unsupported action type %q (supported: %s, %s, %s, %s)",
				actionType, store.TriggerActionMessage, store.TriggerActionDispatchAgent, store.TriggerActionExec, store.TriggerActionGitHubComment), nil)
			return false
		}
	}
	return true
}

func validateTriggerNotifySubmissionOnly(w http.ResponseWriter, spec *TriggerNotifySpec) bool {
	if spec == nil {
		return true
	}
	for _, raw := range spec.OnOutcomes {
		switch strings.TrimSpace(raw) {
		case store.TriggerFireStatusFailed,
			store.TriggerFireStatusRefused,
			store.TriggerFireStatusExpired,
			store.TriggerFireStatusSkipped:
		default:
			ValidationError(w, fmt.Sprintf("invalid notify.onOutcomes value %q (supported: failed, refused, expired, skipped)", raw), map[string]any{
				"field": "notify.onOutcomes",
			})
			return false
		}
	}
	return true
}

// validateTriggerCreateProposalSubmission performs submission-only validation
// for an agent's trigger create proposal (design §3.6.2(2)).
func (s *Server) validateTriggerCreateProposalSubmission(w http.ResponseWriter, r *http.Request, req *CreateTriggerRequest) bool {
	ctx := r.Context()
	if _, err := validateTriggerName(req.Name); err != nil {
		ValidationError(w, err.Error(), nil)
		return false
	}
	if err := validateTriggerResourceDescription(req.Description, maxTriggerDescriptionLen); err != nil {
		ValidationError(w, err.Error(), nil)
		return false
	}
	sourceKind := strings.TrimSpace(req.Source.Kind)
	sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
	if !ok || !sourcePolicy.AuthoringSupported {
		unsupportedTriggerSourceKindError(w, sourceKind)
		return false
	}
	if sourceKind == store.TriggerSourceKindWebhook && strings.TrimSpace(req.Source.ID) == "" {
		BadRequest(w, "source.id is required")
		return false
	}
	if !s.validateTriggerMatchSubmissionOnly(w, ctx, req.Match, sourceKind == store.TriggerSourceKindWebhook) {
		return false
	}
	if req.Match != nil && len(req.Match.Form) > 0 {
		if _, err := validateTriggerMatchForm(req.Match.Form); err != nil {
			ValidationError(w, err.Error(), nil)
			return false
		}
	}
	explicitSubjectDialect := req.Subject != nil && strings.TrimSpace(req.Subject.Dialect) != ""
	if _, _, _, _, ok := s.writeAndValidateTriggerSubject(w, ctx, req.Subject, explicitSubjectDialect); !ok {
		return false
	}
	var scalarAction *TriggerActionSpec
	if !isZeroTriggerActionSpec(req.Action) {
		scalarAction = &req.Action
	}
	actionSpecs, _, ok := resolveRequestTriggerActions(w, scalarAction, req.Actions, true)
	if !ok {
		return false
	}
	if !validateTriggerActionSpecsSubmissionOnly(w, actionSpecs) {
		return false
	}
	if err := validateTriggerLimits(actionSpecsHasType(actionSpecs, store.TriggerActionDispatchAgent), req.MaxFiresPerMinute, req.MaxConcurrentDispatches); err != nil {
		ValidationError(w, err.Error(), nil)
		return false
	}
	if !validateTriggerNotifySubmissionOnly(w, req.Notify) {
		return false
	}
	return true
}

// validateTriggerUpdateProposalSubmission performs submission-only validation
// for an agent's trigger PATCH proposal (design §3.6.2(2)).
func (s *Server) validateTriggerUpdateProposalSubmission(w http.ResponseWriter, r *http.Request, tr *store.Trigger, req *UpdateTriggerRequest) bool {
	ctx := r.Context()
	if req.Name != nil {
		if _, err := validateTriggerName(*req.Name); err != nil {
			ValidationError(w, err.Error(), nil)
			return false
		}
	}
	if req.Description != nil {
		if err := validateTriggerResourceDescription(*req.Description, maxTriggerDescriptionLen); err != nil {
			ValidationError(w, err.Error(), nil)
			return false
		}
	}
	if req.Source != nil {
		sourceKind := strings.TrimSpace(req.Source.Kind)
		sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
		if !ok || !sourcePolicy.AuthoringSupported {
			unsupportedTriggerSourceKindError(w, sourceKind)
			return false
		}
		if sourceKind == store.TriggerSourceKindWebhook && strings.TrimSpace(req.Source.ID) == "" {
			BadRequest(w, "source.id is required")
			return false
		}
	}
	if req.Match != nil {
		var patchDialect, patchExpr string
		if req.Match.Dialect != nil {
			patchDialect = *req.Match.Dialect
		}
		if req.Match.Expr != nil {
			patchExpr = *req.Match.Expr
		}
		if req.Match.Rules != nil && hasAmbiguousScalarWithRules(patchDialect, patchExpr) {
			writeAmbiguousTriggerMatchError(w)
			return false
		}
		merged := TriggerMatchSpec{Types: tr.MatchTypes}
		if req.Match.Types != nil {
			if len(*req.Match.Types) == 0 {
				ValidationError(w, "match.types must contain at least 1 entry", nil)
				return false
			}
			merged.Types = *req.Match.Types
		}
		switch {
		case req.Match.Rules != nil:
			merged.Rules = *req.Match.Rules
		case req.Match.Expr != nil || strings.TrimSpace(patchDialect) != "":
			merged.Dialect = patchDialect
			merged.Expr = patchExpr
		}
		if !s.validateTriggerMatchSubmissionOnly(w, ctx, &merged, false) {
			return false
		}
		if req.Match.Form.Set {
			if _, err := validateTriggerMatchForm(req.Match.Form.Raw); err != nil {
				ValidationError(w, err.Error(), nil)
				return false
			}
		}
	}
	if req.Subject != nil {
		merged := TriggerSubjectSpec{
			Dialect:        tr.SubjectDialect,
			Expr:           tr.SubjectRule,
			Mode:           tr.SubjectMode,
			CoalesceWindow: formatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
		}
		if req.Subject.Dialect != nil {
			merged.Dialect = *req.Subject.Dialect
		}
		if req.Subject.Expr != nil {
			merged.Expr = *req.Subject.Expr
		}
		if req.Subject.Mode != nil {
			merged.Mode = *req.Subject.Mode
		}
		if req.Subject.CoalesceWindow != nil {
			merged.CoalesceWindow = *req.Subject.CoalesceWindow
		}
		explicitSubjectDialect := req.Subject.Dialect != nil && strings.TrimSpace(*req.Subject.Dialect) != ""
		if _, _, _, _, ok := s.writeAndValidateTriggerSubject(w, ctx, &merged, explicitSubjectDialect); !ok {
			return false
		}
	}
	reqActionSpecs, updatingActions, ok := resolveRequestTriggerActions(w, req.Action, req.Actions, false)
	if !ok {
		return false
	}
	if updatingActions {
		if !validateTriggerActionSpecsSubmissionOnly(w, reqActionSpecs) {
			return false
		}
	}
	if req.MaxFiresPerMinute != nil || req.MaxConcurrentDispatches != nil || updatingActions {
		maxFires := tr.MaxFiresPerMinute
		if req.MaxFiresPerMinute != nil {
			maxFires = *req.MaxFiresPerMinute
		}
		maxConc := tr.MaxConcurrentDispatches
		if req.MaxConcurrentDispatches != nil {
			maxConc = *req.MaxConcurrentDispatches
		}
		hasDispatch := false
		if updatingActions {
			hasDispatch = actionSpecsHasType(reqActionSpecs, store.TriggerActionDispatchAgent)
		} else if oldActs, err := triggerActions(*tr); err == nil {
			hasDispatch = actionsHasType(oldActs, store.TriggerActionDispatchAgent)
		}
		if err := validateTriggerLimits(hasDispatch, maxFires, maxConc); err != nil {
			ValidationError(w, err.Error(), nil)
			return false
		}
	}
	if req.Notify != nil && req.Notify.OnOutcomes != nil {
		if !validateTriggerNotifySubmissionOnly(w, &TriggerNotifySpec{OnOutcomes: *req.Notify.OnOutcomes}) {
			return false
		}
	}
	return true
}

// detectProposalGovernsProposer is a display-only heuristic (never used for
// authorization) that flags proposals loosening, disabling, or deleting a
// trigger that targets or references the proposing agent (design §3.6.2(2)(f)).
func detectProposalGovernsProposer(tr *store.Trigger, verb, proposerID string, rawPayload []byte) (bool, string) {
	if tr == nil || strings.TrimSpace(proposerID) == "" {
		return false, ""
	}
	targetsProposer := false
	if acts, err := triggerActions(*tr); err == nil {
		for _, a := range acts {
			if strings.Contains(a.Payload, proposerID) {
				targetsProposer = true
				break
			}
		}
	}
	if !targetsProposer && tr.Notify != nil && tr.Notify.AgentID == proposerID {
		targetsProposer = true
	}
	if !targetsProposer {
		if rules, err := triggerMatchRules(*tr); err == nil {
			for _, r := range rules {
				if strings.Contains(r.Expr, proposerID) {
					targetsProposer = true
					break
				}
			}
		}
	}
	if !targetsProposer {
		return false, ""
	}

	switch verb {
	case store.RuleProposalVerbDelete:
		return true, "proposes deleting a trigger that references the proposing agent"
	case store.RuleProposalVerbEnable:
		var ep ruleProposalEnablePayload
		if json.Unmarshal(rawPayload, &ep) == nil && !ep.Enabled {
			return true, "proposes disabling (pausing) a trigger that references the proposing agent"
		}
	case store.RuleProposalVerbUpdate:
		var upd UpdateTriggerRequest
		if json.Unmarshal(rawPayload, &upd) == nil {
			if upd.Match != nil && upd.Match.Rules != nil {
				oldRules, _ := triggerMatchRules(*tr)
				if len(*upd.Match.Rules) < len(oldRules) {
					return true, "proposes loosening match rules on a trigger that references the proposing agent"
				}
			}
			if upd.Action != nil || upd.Actions != nil {
				return true, "proposes modifying actions on a trigger that references the proposing agent"
			}
		}
	}
	return false, ""
}

// RuleProposalDiffView carries a lightweight before/after summary rendered
// from the stored proposal bytes for human review on updates/enables.
type RuleProposalDiffView struct {
	TargetName   string         `json:"targetName,omitempty"`
	TargetStatus string         `json:"targetStatus,omitempty"`
	Before       map[string]any `json:"before,omitempty"`
	After        map[string]any `json:"after,omitempty"`
}

// RuleProposalView is the HTTP representation of a rule proposal, rendered
// from the stored bytes with proposer status and review metadata.
type RuleProposalView struct {
	ID                    string                `json:"id"`
	ProjectID             string                `json:"projectId"`
	Consumer              string                `json:"consumer"`
	TargetID              *string               `json:"targetId,omitempty"`
	BaseRevision          *int64                `json:"baseRevision,omitempty"`
	BaseTargetDigest      string                `json:"baseTargetDigest,omitempty"`
	Verb                  string                `json:"verb"`
	Content               string                `json:"content"`
	ContentDigest         string                `json:"contentDigest"`
	ProposerPrincipalKind string                `json:"proposerPrincipalKind"`
	ProposerPrincipalID   string                `json:"proposerPrincipalId"`
	ProposerLabel         string                `json:"proposerLabel"`
	ProposerDeleted       bool                  `json:"proposerDeleted"`
	Status                string                `json:"status"`
	ApproverPrincipalKind *string               `json:"approverPrincipalKind,omitempty"`
	ApproverPrincipalID   *string               `json:"approverPrincipalId,omitempty"`
	DecisionRef           *string               `json:"decisionRef,omitempty"`
	DecidedAt             *time.Time            `json:"decidedAt,omitempty"`
	CreatedAt             time.Time             `json:"createdAt"`
	UpdatedAt             time.Time             `json:"updatedAt"`
	ExpiresAt             time.Time             `json:"expiresAt"`
	Summary               string                `json:"summary"`
	Diff                  *RuleProposalDiffView `json:"diff,omitempty"`
	GovernsProposer       bool                  `json:"governsProposer,omitempty"`
	GovernsProposerReason string                `json:"governsProposerReason,omitempty"`
}

// RuleProposalSubmitResponse is returned with HTTP 202 Accepted when an agent
// trigger mutation is routed to the proposal path.
type RuleProposalSubmitResponse struct {
	Proposed    bool             `json:"proposed"`
	Proposal    RuleProposalView `json:"proposal"`
	DecisionRef string           `json:"decisionRef,omitempty"`
}

func extractProposalEnvelope(proposal *store.RuleProposal) (base *ruleProposalBaseBinding, rawPayload []byte, err error) {
	if proposal.Verb == store.RuleProposalVerbCreate {
		return nil, []byte(proposal.Content), nil
	}
	var env ruleProposalContentEnvelope
	if err := json.Unmarshal([]byte(proposal.Content), &env); err != nil {
		return nil, nil, fmt.Errorf("invalid stored proposal envelope: %w", err)
	}
	if env.Base == nil || env.Base.TargetDigest == "" || env.Base.AuthorizationRevision < 1 {
		return nil, nil, errors.New("stored proposal envelope missing base projection binding")
	}
	return env.Base, env.Payload, nil
}

func renderRuleProposalCardText(proposal *store.RuleProposal, proposerLabel string, proposerDeleted bool, targetTr *store.Trigger, governsProposer bool, governsReason string) (question, intro string) {
	who := proposerLabel
	if proposerDeleted {
		who = proposerLabel + " (proposer deleted)"
	}
	targetDesc := ""
	if targetTr != nil {
		targetDesc = fmt.Sprintf(" %q (%s)", targetTr.Name, targetTr.ID)
	} else if proposal.TargetID != nil && *proposal.TargetID != "" {
		targetDesc = fmt.Sprintf(" (%s)", *proposal.TargetID)
	}
	question = fmt.Sprintf("Approve %s proposal for %s%s?", proposal.Verb, proposal.Consumer, targetDesc)

	var b strings.Builder
	fmt.Fprintf(&b, "Proposer: %s (%s)\n", who, proposal.ProposerPrincipalID)
	fmt.Fprintf(&b, "Verb: %s | Consumer: %s\n", proposal.Verb, proposal.Consumer)
	if proposal.BaseRevision != nil {
		fmt.Fprintf(&b, "Base revision: %d\n", *proposal.BaseRevision)
	}
	fmt.Fprintf(&b, "Content digest: %s\n", proposal.ContentDigest)
	if governsProposer {
		fmt.Fprintf(&b, "WARNING: %s\n", governsReason)
	}
	// Render directly from stored bytes.
	b.WriteString("\nStored proposal payload:\n```json\n")
	b.WriteString(proposal.Content)
	b.WriteString("\n```")
	return question, b.String()
}

func (s *Server) buildRuleProposalView(ctx context.Context, proposal *store.RuleProposal) RuleProposalView {
	proposerLabel := proposal.ProposerPrincipalID
	proposerDeleted := false
	if proposal.ProposerPrincipalKind == store.DelegationPrincipalAgent && s.store != nil {
		ag, err := s.store.GetAgent(ctx, proposal.ProposerPrincipalID)
		if err != nil || ag == nil || !ag.DeletedAt.IsZero() {
			proposerDeleted = true
			proposerLabel = "proposer deleted"
		} else if name := agentDisplayName(ag); name != "" {
			proposerLabel = name
		}
	}

	var targetTr *store.Trigger
	if proposal.TargetID != nil && *proposal.TargetID != "" && s.store != nil {
		if tr, err := s.store.GetTrigger(ctx, *proposal.TargetID); err == nil && tr != nil && tr.ProjectID == proposal.ProjectID {
			targetTr = tr
		}
	}

	base, rawPayload, _ := extractProposalEnvelope(proposal)
	baseTargetDigest := ""
	if base != nil {
		baseTargetDigest = base.TargetDigest
	}

	governs, governsReason := detectProposalGovernsProposer(targetTr, proposal.Verb, proposal.ProposerPrincipalID, rawPayload)
	question, _ := renderRuleProposalCardText(proposal, proposerLabel, proposerDeleted, targetTr, governs, governsReason)

	var diff *RuleProposalDiffView
	if targetTr != nil && (proposal.Verb == store.RuleProposalVerbUpdate || proposal.Verb == store.RuleProposalVerbEnable) {
		after := map[string]any{}
		_ = json.Unmarshal(rawPayload, &after)
		diff = &RuleProposalDiffView{
			TargetName:   targetTr.Name,
			TargetStatus: targetTr.Status,
			Before: map[string]any{
				"name":                  targetTr.Name,
				"description":           targetTr.Description,
				"status":                targetTr.Status,
				"authorizationRevision": targetTr.AuthorizationRevision,
			},
			After: after,
		}
	}

	return RuleProposalView{
		ID:                    proposal.ID,
		ProjectID:             proposal.ProjectID,
		Consumer:              proposal.Consumer,
		TargetID:              proposal.TargetID,
		BaseRevision:          proposal.BaseRevision,
		BaseTargetDigest:      baseTargetDigest,
		Verb:                  proposal.Verb,
		Content:               proposal.Content,
		ContentDigest:         proposal.ContentDigest,
		ProposerPrincipalKind: proposal.ProposerPrincipalKind,
		ProposerPrincipalID:   proposal.ProposerPrincipalID,
		ProposerLabel:         proposerLabel,
		ProposerDeleted:       proposerDeleted,
		Status:                proposal.Status,
		ApproverPrincipalKind: proposal.ApproverPrincipalKind,
		ApproverPrincipalID:   proposal.ApproverPrincipalID,
		DecisionRef:           proposal.DecisionRef,
		DecidedAt:             proposal.DecidedAt,
		CreatedAt:             proposal.CreatedAt,
		UpdatedAt:             proposal.UpdatedAt,
		ExpiresAt:             proposal.ExpiresAt,
		Summary:               question,
		Diff:                  diff,
		GovernsProposer:       governs,
		GovernsProposerReason: governsReason,
	}
}

// submitTriggerRuleProposal stores a pending rule_proposal and creates its
// linked decision card in one transaction, returning 202 Accepted.
func (s *Server) submitTriggerRuleProposal(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	verb string,
	targetTr *store.Trigger,
	rawPayload []byte,
) bool {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return false
	}
	proposerID := identity.ID()
	if proposerID == "" {
		Unauthorized(w)
		return false
	}
	if err := s.agentStanding(ctx, proposerID); err != nil {
		Forbidden(w)
		return false
	}

	// Verify target revision for existing-target verbs (design §7.1 Q2 & C1).
	var targetID *string
	var baseRev *int64
	var contentBytes []byte
	if verb == store.RuleProposalVerbCreate {
		contentBytes = rawPayload
	} else {
		if targetTr == nil {
			NotFound(w, "Trigger")
			return false
		}
		if targetTr.AuthorizationRevision < 1 {
			ValidationError(w, "target trigger has an unknown or uninitialized revision and cannot be proposed against", map[string]any{
				"field": "base_revision",
			})
			return false
		}
		targetDigest, err := computeTriggerTargetDigest(targetTr)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return false
		}
		tidStr := targetTr.ID
		rev := int64(targetTr.AuthorizationRevision)
		targetID = &tidStr
		baseRev = &rev
		env := ruleProposalContentEnvelope{
			Base: &ruleProposalBaseBinding{
				AuthorizationRevision: rev,
				TargetDigest:          targetDigest,
			},
			Payload: json.RawMessage(rawPayload),
		}
		contentBytes, err = json.Marshal(env)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return false
		}
	}

	if len(contentBytes) > store.MaxRuleProposalContentBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
			fmt.Sprintf("proposal content exceeds %d byte limit", store.MaxRuleProposalContentBytes), nil)
		return false
	}

	cfg := s.ruleProposalsConfig(ctx)
	pendingCount, err := s.store.CountPendingRuleProposalsByProposer(ctx, projectID, proposerID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if pendingCount >= cfg.MaxPendingPerAgent {
		writeError(w, http.StatusConflict, ErrCodeTooManyPendingProposals,
			fmt.Sprintf("agent has reached the maximum of %d pending rule proposals in this project", cfg.MaxPendingPerAgent),
			map[string]any{"limit": cfg.MaxPendingPerAgent})
		return false
	}

	proposerName := proposerID
	if ag, gerr := s.store.GetAgent(ctx, proposerID); gerr == nil && ag != nil {
		if n := agentDisplayName(ag); n != "" {
			proposerName = n
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	proposalID := api.NewUUID()
	proposal := &store.RuleProposal{
		ID:                    proposalID,
		ProjectID:             projectID,
		Consumer:              store.RuleProposalConsumerTrigger,
		TargetID:              targetID,
		BaseRevision:          baseRev,
		Verb:                  verb,
		Content:               string(contentBytes),
		ContentDigest:         store.ComputeRuleProposalDigest(contentBytes),
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   proposerID,
		Status:                store.RuleProposalStatusPending,
		CreatedAt:             now,
		ExpiresAt:             now.Add(cfg.ExpiryTTL),
	}

	governs, governsReason := detectProposalGovernsProposer(targetTr, verb, proposerID, rawPayload)
	question, intro := renderRuleProposalCardText(proposal, proposerName, false, targetTr, governs, governsReason)
	decKey := ruleProposalDecisionKey(proposalID)
	normalizedDecs, err := messages.NormalizeDecisions("decisions", []messages.DecisionInput{{
		ID:       decKey,
		Question: question,
		Choices: []messages.ChoiceInput{
			{ID: ruleProposalChoiceApprove, Label: "Approve"},
			{ID: ruleProposalChoiceReject, Label: "Reject"},
		},
	}})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}

	var decisionRowID string
	err = s.store.WithTx(ctx, func(tx store.Store) error {
		// Create linked decision card if proposerID is a valid UUID (standard agent ID).
		if _, parseErr := uuid.Parse(proposerID); parseErr == nil {
			msg := &store.Message{
				ID:        api.NewUUID(),
				ProjectID: projectID,
				ThreadID:  ruleProposalChatKey(projectID),
				Sender:    "agent:" + proposerName,
				SenderID:  proposerID,
				Recipient: "project:" + projectID,
				Msg:       intro,
				Type:      messages.TypeDecisionPrompt,
				CreatedAt: now,
			}
			res, derr := tx.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
				Message:        msg,
				Intro:          intro,
				AskerAgentID:   proposerID,
				AskerAgentName: proposerName,
				Decisions:      normalizedDecs,
			})
			if derr != nil {
				// Best-effort if agent hit the separate 50-pending decisions cap;
				// do not fail proposal storage when decision prompt creation is refused.
				if !errors.Is(derr, store.ErrTooManyPendingDecisions) {
					return derr
				}
			} else if res != nil && len(res.Decisions) > 0 {
				decisionRowID = res.Decisions[0].RowID
				proposal.DecisionRef = &decisionRowID
			}
		}
		return tx.CreateRuleProposal(ctx, proposal)
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}

	view := s.buildRuleProposalView(ctx, proposal)
	writeJSON(w, http.StatusAccepted, RuleProposalSubmitResponse{
		Proposed:    true,
		Proposal:    view,
		DecisionRef: decisionRowID,
	})
	return true
}

// closeRuleProposalDecisionCard best-effort withdraws the linked Decision row
// so expired, stale, withdrawn, rejected, or directly-approved proposals close
// their decision card and cannot be answered through the decisions surface.
func (s *Server) closeRuleProposalDecisionCard(ctx context.Context, proposal *store.RuleProposal, reason string) {
	if s == nil || s.store == nil || proposal == nil || proposal.DecisionRef == nil || *proposal.DecisionRef == "" {
		return
	}
	if _, err := uuid.Parse(proposal.ProposerPrincipalID); err != nil {
		return
	}
	decKey := ruleProposalDecisionKey(proposal.ID)
	_, err := s.store.WithdrawDecisions(ctx, &store.WithdrawDecisionsInput{
		AskerAgentID: proposal.ProposerPrincipalID,
		Keys:         []string{decKey},
		Reason:       reason,
	})
	if err != nil {
		// Ignore already-terminal or not-found errors.
		slog.DebugContext(ctx, "rule_proposals: close decision card skipped", "proposal_id", proposal.ID, "error", err)
	}
}

func newRuleProposalAudit(ctx context.Context, mutationType, proposalID string, payload map[string]any) *store.MutationAuditRecord {
	record := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   permissions.ResourceTrigger,
		TargetID:     proposalID,
		Timestamp:    time.Now().UTC(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	if raw, err := json.Marshal(payload); err == nil {
		record.AfterSummary = string(raw)
	}
	return record
}
