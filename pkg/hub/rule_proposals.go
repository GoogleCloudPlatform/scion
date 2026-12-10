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
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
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
// target trigger state at submission time (revision for the apply-time CAS
// plus a canonical SHA-256 projection digest as defense-in-depth).
type ruleProposalBaseBinding struct {
	Revision     int64  `json:"revision"`
	TargetDigest string `json:"target_digest"`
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

// ruleProposalCardReadable reports whether identity may read rule-proposal
// decision cards in projectID (hub.rule_proposals enabled and trigger.create
// granted). Shared across project decision listing, Intro hydration, and SSE
// chat.decision.updated filtering so the three gates cannot drift.
func (s *Server) ruleProposalCardReadable(ctx context.Context, identity Identity, projectID string) bool {
	if s == nil || identity == nil || !s.ruleProposalsEnabled() {
		return false
	}
	return s.triggerAccessDecisionForIdentity(ctx, identity, projectID, ActionCreate, nil).allowed
}

func (s *Server) ruleProposalsConfig(ctx context.Context) opsettings.EffectiveRuleProposalsConfig {
	def := opsettings.DefaultRuleProposalsConfig()
	if s == nil {
		return def
	}
	var raw []byte
	if ops := s.GetOperationalSettings(); ops != nil {
		ops.mu.RLock()
		if st, ok := ops.cache[opsettings.RuleProposalsSectionName]; ok && !st.Malformed && len(bytes.TrimSpace(st.Value)) > 0 {
			raw = append([]byte(nil), st.Value...)
		}
		ops.mu.RUnlock()
	}
	if len(raw) == 0 && s.store != nil {
		row, err := s.store.GetHubSetting(ctx, opsettings.RuleProposalsSectionName)
		if err == nil && row != nil && len(bytes.TrimSpace(row.Value)) > 0 {
			raw = row.Value
		}
	}
	if len(raw) == 0 {
		return def
	}
	doc, err := opsettings.ParseRuleProposalsDoc(raw)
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
//  2. every match rule AND subject dialect is CEL (no system_one or other non-CEL dialect);
//  3. there is at least one action and EVERY action is "message" resolving to
//     the authoring agent itself within projectID (any unresolvable target,
//     non-message action, or other agent returns false);
//  4. if notify specifies an agent sink, it also resolves to the authoring agent.
func (s *Server) classifyTriggerKeepDirect(
	ctx context.Context,
	projectID string,
	identity Identity,
	matchRules []store.TriggerMatchRule,
	subjectDialect string,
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

	// O-4: subject.dialect must also be CEL (empty defaults to cel).
	if normalizedTriggerRuleDialect(subjectDialect) != ruleengine.DialectCEL {
		return false
	}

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
	return s.classifyTriggerKeepDirect(ctx, projectID, identity, matchRules, tr.SubjectDialect, specs, notifySpec)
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

const maxProposalJSONNestingDepth = 128

// rejectDuplicateJSONKeys walks the JSON token stream of raw and rejects any
// duplicate object key at any nesting depth, excessive nesting depth, as well
// as any trailing tokens after the root JSON value (security review M-1).
func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := scanJSONValueNoDuplicateKeys(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing data after JSON value")
	}
	return nil
}

func scanJSONValueNoDuplicateKeys(dec *json.Decoder, depth int) error {
	if depth > maxProposalJSONNestingDepth {
		return errors.New("JSON nesting depth exceeds maximum")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected string object key, got %T", keyTok)
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate JSON object key %q", key)
			}
			seen[key] = struct{}{}
			if err := scanJSONValueNoDuplicateKeys(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim('}') {
			return fmt.Errorf("expected closing '}', got %v", endTok)
		}
	case '[':
		for dec.More() {
			if err := scanJSONValueNoDuplicateKeys(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim(']') {
			return fmt.Errorf("expected closing ']', got %v", endTok)
		}
	}
	return nil
}

var (
	rawMessageReflectType     = reflect.TypeOf(json.RawMessage{})
	triggerMatchFormPatchType = reflect.TypeOf(TriggerMatchFormPatch{})
)

func collectStructCanonicalJSONFields(t reflect.Type, out map[string]reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				collectStructCanonicalJSONFields(ft, out)
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
}

// validateCanonicalStructKeys walks a decoded generic JSON tree against
// targetType and rejects any object key that does not EXACTLY match a
// canonical json struct tag name (preventing encoding/json case-folding such
// as "Actions" or "ACTIONS" for json:"actions", security review M-1 / L-1).
func validateCanonicalStructKeys(val any, targetType reflect.Type) error {
	if val == nil || targetType == nil {
		return nil
	}
	for targetType.Kind() == reflect.Pointer {
		targetType = targetType.Elem()
	}
	if targetType == rawMessageReflectType || targetType == triggerMatchFormPatchType {
		// Opaque raw JSON (e.g. match.form): already checked for duplicate keys.
		return nil
	}
	switch targetType.Kind() {
	case reflect.Struct:
		obj, ok := val.(map[string]any)
		if !ok {
			return nil
		}
		allowed := make(map[string]reflect.Type, targetType.NumField())
		collectStructCanonicalJSONFields(targetType, allowed)
		for k, child := range obj {
			ft, ok := allowed[k]
			if !ok {
				return fmt.Errorf("non-canonical or unknown JSON key %q", k)
			}
			if err := validateCanonicalStructKeys(child, ft); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		arr, ok := val.([]any)
		if !ok {
			return nil
		}
		elemType := targetType.Elem()
		for _, elem := range arr {
			if err := validateCanonicalStructKeys(elem, elemType); err != nil {
				return err
			}
		}
	case reflect.Map:
		obj, ok := val.(map[string]any)
		if !ok {
			return nil
		}
		elemType := targetType.Elem()
		for _, child := range obj {
			if err := validateCanonicalStructKeys(child, elemType); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodeCanonicalProposalJSON strictly decodes raw JSON bytes into dst:
//  1. Rejects duplicate object keys at any nesting level (token stream scan).
//  2. Decodes with DisallowUnknownFields() so unknown fields fail closed.
//  3. Rejects case-variant keys that only match a struct tag via case-folding.
//
// Ensures the verbatim stored bytes, the decision card rendering, and the
// applied struct at approval are provably the exact same object (M-1 / L-1).
func decodeCanonicalProposalJSON(raw []byte, dst any) error {
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing data after JSON object")
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return err
	}
	return validateCanonicalStructKeys(generic, reflect.TypeOf(dst))
}

// readRawTriggerRequestJSON reads up to maxTriggerRequestBodyBytes from r.Body,
// enforces canonical JSON (no duplicate keys, no unknown or case-variant keys),
// and returns the exact raw bytes alongside the decoded struct v.
func readRawTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool) {
	if r.Body == nil {
		ValidationError(w, "Invalid JSON body: empty body", nil)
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
		ValidationError(w, "Invalid JSON body: "+err.Error(), nil)
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(trimmed) {
		ValidationError(w, "Invalid JSON body: expected UTF-8 JSON object", nil)
		return nil, false
	}
	if err := decodeCanonicalProposalJSON(trimmed, v); err != nil {
		ValidationError(w, "Invalid proposal JSON: "+err.Error(), nil)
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

	var failures []TriggerElementFailure
	for i, elem := range normalized {
		elemNum := i + 1
		if err := validateTriggerDialectName(elem.Dialect); err != nil {
			failures = append(failures, TriggerElementFailure{
				Entry:   map[string]any{"element": elemNum, "category": "dialect", "message": err.Error(), "line": 1, "column": 1},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if err := validateTriggerRuleExpr("match.expr", elem.Expr); err != nil {
			failures = append(failures, TriggerElementFailure{
				Entry:   map[string]any{"element": elemNum, "category": "control_characters", "message": err.Error(), "line": 1, "column": 1},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if elem.Expr == "" {
			msg := "match rule expression must not be empty"
			failures = append(failures, TriggerElementFailure{
				Entry:   map[string]any{"element": elemNum, "category": "empty", "message": msg, "line": 1, "column": 1},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, msg),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if len(elem.Expr) > triggerrule.MaxMatchRuleBytes {
			msg := fmt.Sprintf("rule length %d exceeds maximum of %d bytes", len(elem.Expr), triggerrule.MaxMatchRuleBytes)
			failures = append(failures, TriggerElementFailure{
				Entry:   map[string]any{"element": elemNum, "category": "size", "message": msg, "line": 1, "column": 1},
				Summary: fmt.Sprintf("invalid match rule [element %d] at line 1, column 1 (size): %s", elemNum, msg),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}

		switch elem.Dialect {
		case ruleengine.DialectCEL:
			if err := s.compileTriggerMatchRule(ctx, ruleengine.DialectCEL, elem.Expr); err != nil {
				var ce *celengine.CompileError
				if errors.As(err, &ce) {
					failures = append(failures, TriggerElementFailure{
						Entry: map[string]any{
							"element": elemNum, "category": ce.Category, "message": ce.Message, "line": ce.Line, "column": ce.Column,
						},
						Summary: fmt.Sprintf("invalid match rule [element %d] at line %d, column %d (%s): %s",
							elemNum, ce.Line, ce.Column, ce.Category, ce.Message),
						Kind: ruleengine.Kind(ce.Kind),
					})
					continue
				}
				writeErrorFromErr(w, err, "")
				return false
			}
		case systemone.DialectName:
			// Syntax, spec-shape, and static declared-field validation only:
			// no DialectFor/instance lookup, no authority, no D1 allowlist, no D2 check, no provider I/O.
			env, err := systemonespec.ParseEnvelope([]byte(elem.Expr))
			if err == nil {
				// Hard-codes the static "trigger" env; ptone/scion#11605 P2 widens this to envFor(sourceKind).
				err = systemonespec.ValidateInputs(env.Inputs, trigger.SystemOneContentEnv())
			}
			if err != nil {
				var soCE *systemonespec.CompileError
				if errors.As(err, &soCE) {
					entry := map[string]any{
						"element": elemNum, "dialect": elem.Dialect, "category": string(soCE.Category), "message": soCE.Message, "line": 1, "column": 1,
					}
					if soCE.Path != "" {
						entry["path"] = soCE.Path
					}
					failures = append(failures, TriggerElementFailure{
						Entry:   entry,
						Summary: fmt.Sprintf("invalid match rule [element %d] (%s): %s", elemNum, soCE.Category, soCE.Message),
						Kind:    ruleengine.KindFilter,
					})
					continue
				}
				failures = append(failures, TriggerElementFailure{
					Entry:   map[string]any{"element": elemNum, "dialect": elem.Dialect, "category": "syntax", "message": err.Error(), "line": 1, "column": 1},
					Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
					Kind:    ruleengine.KindFilter,
				})
				continue
			}
		default:
			failures = append(failures, TriggerElementFailure{
				Entry:    map[string]any{"element": elemNum, "dialect": elem.Dialect, "reason": "dialect_not_allowed", "category": "dialect_not_allowed"},
				Summary:  fmt.Sprintf("unsupported match dialect %q [element %d]: dialect_not_allowed", elem.Dialect, elemNum),
				Consumer: triggerrule.ConsumerName,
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
	if err := validateTriggerLimits(actionSpecsHaveDispatchClass(actionSpecs), req.MaxFiresPerMinute, req.MaxConcurrentDispatches); err != nil {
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
			hasDispatch = actionSpecsHaveDispatchClass(reqActionSpecs)
		} else if oldActs, err := triggerActions(*tr); err == nil {
			hasDispatch = trigger.ActionsHaveDispatchClass(oldActs)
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

var errProposalPredatesRevisionBinding = errors.New("proposal predates revision binding; re-submit")

func extractProposalEnvelope(proposal *store.RuleProposal) (base *ruleProposalBaseBinding, rawPayload []byte, err error) {
	if proposal.Verb == store.RuleProposalVerbCreate {
		return nil, []byte(proposal.Content), nil
	}
	var env ruleProposalContentEnvelope
	if err := json.Unmarshal([]byte(proposal.Content), &env); err != nil {
		return nil, nil, fmt.Errorf("invalid stored proposal envelope: %w", err)
	}
	if env.Base == nil || env.Base.TargetDigest == "" {
		return nil, nil, errors.New("stored proposal envelope missing base projection binding")
	}
	if env.Base.Revision < 1 {
		return nil, nil, errProposalPredatesRevisionBinding
	}
	return env.Base, env.Payload, nil
}

// agentAuthoringFlipOutcome reports whether a trigger write path may proceed
// directly or was already handled (proposed, refused, or errored) by the
// single agentAuthoringFlip gate.
type agentAuthoringFlipOutcome int

const (
	agentAuthoringFlipDirect agentAuthoringFlipOutcome = iota
	agentAuthoringFlipHandled
)

// agentAuthoringFlipRequest describes a trigger-mutating operation evaluated
// by the single (*Server).agentAuthoringFlip gate (ptone/scion#10465, design
// §3.5–§3.7, §7.5).
type agentAuthoringFlipRequest struct {
	Verb               string // store.RuleProposalVerb{Create,Update,Enable,Delete}
	Target             *store.Trigger
	RawPayload         []byte
	MatchRules         []store.TriggerMatchRule
	ActionSpecs        []TriggerActionSpec
	Notify             *TriggerNotifySpec
	CreateReq          *CreateTriggerRequest
	UpdateReq          *UpdateTriggerRequest
	EnableTarget       *bool
	RequireCreateCheck bool
	DeferredDirectAuth bool
	RefuseIfNotDirect  bool
	RefuseField        string
	RefuseMessage      string
}

// agentAuthoringFlip is the SINGLE structural gate every trigger write path in
// pkg/hub passes through (enforced by hack/checktriggerflip). When
// hub.rule_proposals is off or the caller is not an agent, it returns
// agentAuthoringFlipDirect immediately. When hub.rule_proposals is on and the
// caller is an agent:
//   - For create (and webhook-endpoint defaultTrigger): classifies via
//     classifyTriggerKeepDirect. If keep_direct holds, enforces deferred
//     direct-authoring checks (when requested) and returns Direct. Otherwise,
//     either refuses with 400 validation_error (RefuseIfNotDirect) or submits
//     a pending 202 proposal.
//   - For update: agents cannot directly PATCH triggers; submits a 202 proposal
//     (or refuses if RefuseIfNotDirect is set).
//   - For pause/resume/delete: checks agentHoldsScheduledRow &&
//     classifyStoredTriggerKeepDirect. If keep_direct holds, enforces deferred
//     direct-authoring checks (for resume) and returns Direct. Otherwise,
//     refuses (RefuseIfNotDirect) or validates status and submits a 202 proposal.
//
// isRuleProposalAgentCaller reports whether ctx carries an agent identity
// (either a direct AgentIdentity or a DelegatedAgentIdentity).
func isRuleProposalAgentCaller(ctx context.Context) bool {
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		return false
	}
	return identity.Type() == "agent" || isDelegatedAgentIdentity(identity)
}

// agentHoldsDirectRuleAuthoring reports whether ctx carries a non-delegated
// agent identity in projectID that holds BOTH rule.author_direct and opPerm
// in projectID while hub.rule_proposals is enabled (ptone/scion#10466).
// Returns false with zero permission lookups when hub.rule_proposals is off
// or for non-agent / delegated agent callers.
func (s *Server) agentHoldsDirectRuleAuthoring(ctx context.Context, projectID, opPerm string) bool {
	if s == nil || !s.ruleProposalsEnabled() {
		return false
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) || isDelegatedAgentIdentity(identity) {
		return false
	}
	if identity.Type() != "agent" {
		return false
	}
	agentIdent, ok := identity.(AgentIdentity)
	if !ok || agentIdent.ID() == "" || agentIdent.ProjectID() != projectID {
		return false
	}
	held, err := s.agentHasProjectPermissions(ctx, nil, agentIdent.ID(), projectID, permissionRuleAuthorDirect, opPerm)
	if err != nil {
		return false
	}
	return held
}

func (s *Server) agentAuthoringFlip(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	req agentAuthoringFlipRequest,
) agentAuthoringFlipOutcome {
	ctx := r.Context()
	if !s.ruleProposalsEnabled() || !isRuleProposalAgentCaller(ctx) {
		return agentAuthoringFlipDirect
	}
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return agentAuthoringFlipHandled
	}

	refuse := func() agentAuthoringFlipOutcome {
		msg := req.RefuseMessage
		if msg == "" {
			msg = "submit the trigger as a proposal via POST /triggers"
		}
		var details map[string]any
		if req.RefuseField != "" {
			details = map[string]any{"field": req.RefuseField}
		}
		ValidationError(w, msg, details)
		return agentAuthoringFlipHandled
	}

	switch req.Verb {
	case store.RuleProposalVerbCreate:
		actionSpecs := req.ActionSpecs
		matchRules := req.MatchRules
		subjectDialect := ""
		notify := req.Notify
		if req.CreateReq != nil {
			var scalarAction *TriggerActionSpec
			if !isZeroTriggerActionSpec(req.CreateReq.Action) {
				scalarAction = &req.CreateReq.Action
			}
			var ok bool
			actionSpecs, _, ok = resolveRequestTriggerActions(w, scalarAction, req.CreateReq.Actions, true)
			if !ok {
				return agentAuthoringFlipHandled
			}
			matchRules = extractMatchRulesForClassify(req.CreateReq.Match)
			if req.CreateReq.Subject != nil {
				subjectDialect = req.CreateReq.Subject.Dialect
			}
			notify = req.CreateReq.Notify
		}
		if s.agentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.create") ||
			s.classifyTriggerKeepDirect(ctx, projectID, identity, matchRules, subjectDialect, actionSpecs, notify) {
			if req.DeferredDirectAuth {
				if !checkAgentAuthoringFloor(w, r) {
					return agentAuthoringFlipHandled
				}
				if !authorizeDeferredAuthoringCredential(w, r) {
					return agentAuthoringFlipHandled
				}
			}
			return agentAuthoringFlipDirect
		}
		if req.RefuseIfNotDirect {
			return refuse()
		}
		if _, err := s.store.GetProject(ctx, projectID); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				NotFound(w, "Project")
				return agentAuthoringFlipHandled
			}
			writeErrorFromErr(w, err, "")
			return agentAuthoringFlipHandled
		}
		if req.RequireCreateCheck && req.CreateReq != nil {
			if !s.validateTriggerCreateProposalSubmission(w, r, req.CreateReq) {
				return agentAuthoringFlipHandled
			}
		}
		s.submitTriggerRuleProposal(w, r, projectID, store.RuleProposalVerbCreate, nil, req.RawPayload)
		return agentAuthoringFlipHandled

	case store.RuleProposalVerbUpdate:
		if req.Target != nil &&
			s.agentHoldsScheduledRow(identity, req.Target.InitiatorAttribution) &&
			s.agentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.update") {
			if !checkAgentAuthoringFloor(w, r) {
				return agentAuthoringFlipHandled
			}
			if !authorizeDeferredAuthoringCredential(w, r) {
				return agentAuthoringFlipHandled
			}
			return agentAuthoringFlipDirect
		}
		if req.RefuseIfNotDirect {
			return refuse()
		}
		if req.UpdateReq != nil {
			if !s.validateTriggerUpdateProposalSubmission(w, r, req.Target, req.UpdateReq) {
				return agentAuthoringFlipHandled
			}
		}
		s.submitTriggerRuleProposal(w, r, projectID, store.RuleProposalVerbUpdate, req.Target, req.RawPayload)
		return agentAuthoringFlipHandled

	case store.RuleProposalVerbEnable:
		if req.Target != nil &&
			s.agentHoldsScheduledRow(identity, req.Target.InitiatorAttribution) &&
			(s.agentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.update") ||
				s.classifyStoredTriggerKeepDirect(ctx, projectID, identity, req.Target)) {
			if req.DeferredDirectAuth {
				if !checkAgentAuthoringFloor(w, r) {
					return agentAuthoringFlipHandled
				}
				if !authorizeDeferredAuthoringCredential(w, r) {
					return agentAuthoringFlipHandled
				}
			}
			return agentAuthoringFlipDirect
		}
		if req.RefuseIfNotDirect {
			return refuse()
		}
		if req.Target != nil && req.EnableTarget != nil {
			if *req.EnableTarget && req.Target.Status != store.TriggerStatusPaused {
				ValidationError(w, "only paused triggers can be resumed", nil)
				return agentAuthoringFlipHandled
			}
			if !*req.EnableTarget && req.Target.Status != store.TriggerStatusActive {
				ValidationError(w, "only active triggers can be paused", nil)
				return agentAuthoringFlipHandled
			}
		}
		s.submitTriggerRuleProposal(w, r, projectID, store.RuleProposalVerbEnable, req.Target, req.RawPayload)
		return agentAuthoringFlipHandled

	case store.RuleProposalVerbDelete:
		if req.Target != nil &&
			s.agentHoldsScheduledRow(identity, req.Target.InitiatorAttribution) &&
			(s.agentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.delete") ||
				s.classifyStoredTriggerKeepDirect(ctx, projectID, identity, req.Target)) {
			return agentAuthoringFlipDirect
		}
		if req.RefuseIfNotDirect {
			return refuse()
		}
		s.submitTriggerRuleProposal(w, r, projectID, store.RuleProposalVerbDelete, req.Target, req.RawPayload)
		return agentAuthoringFlipHandled

	default:
		return refuse()
	}
}

// redactExecActionMapForDisplay applies the same agent.attach redaction used
// by live trigger read paths (newExecRevealer / redactExecPayload) to a
// decoded trigger action object for display only. Returns true if the map was
// modified.
func (s *Server) redactExecActionMapForDisplay(ctx context.Context, projectID string, actionMap map[string]any, revealer *execRevealer) bool {
	if actionMap == nil {
		return false
	}
	t, _ := actionMap["type"].(string)
	if strings.TrimSpace(t) != store.TriggerActionExec {
		return false
	}
	targetID := ""
	if rawID, ok := actionMap["agentId"].(string); ok && strings.TrimSpace(rawID) != "" {
		targetID = strings.TrimSpace(rawID)
	} else if rawName, ok := actionMap["agentName"].(string); ok && strings.TrimSpace(rawName) != "" && s != nil && s.store != nil {
		if ag, err := s.store.GetAgentBySlug(ctx, projectID, strings.TrimSpace(rawName)); err == nil && ag != nil && ag.DeletedAt.IsZero() {
			targetID = ag.ID
		}
	}
	if revealer != nil && targetID != "" && revealer.reveals(targetID) {
		return false
	}
	// Caller does not hold live agent.attach on the target (or target could not
	// be resolved): redact command argv, matching redactExecPayload semantics.
	var argv []string
	if rawCmd, ok := actionMap["command"].([]any); ok {
		argv = make([]string, 0, len(rawCmd))
		for _, elem := range rawCmd {
			if sv, ok := elem.(string); ok {
				argv = append(argv, sv)
			}
		}
	}
	delete(actionMap, "command")
	actionMap["commandRedacted"] = true
	if len(argv) > 0 {
		actionMap["argc"] = len(argv)
		actionMap["commandSha256"] = agentcontrol.ExecArgvDigest(argv)
	}
	return true
}

// redactTriggerPayloadMapForDisplay redacts exec argv in a decoded create or
// update trigger request map for display. Returns true if any action changed.
func (s *Server) redactTriggerPayloadMapForDisplay(ctx context.Context, projectID string, payload map[string]any, revealer *execRevealer) bool {
	if payload == nil {
		return false
	}
	changed := false
	if act, ok := payload["action"].(map[string]any); ok {
		if s.redactExecActionMapForDisplay(ctx, projectID, act, revealer) {
			changed = true
		}
	}
	if acts, ok := payload["actions"].([]any); ok {
		for _, elem := range acts {
			if act, ok := elem.(map[string]any); ok {
				if s.redactExecActionMapForDisplay(ctx, projectID, act, revealer) {
					changed = true
				}
			}
		}
	}
	return changed
}

// redactProposalContentForDisplay returns proposal.Content with exec action
// command argv redacted when revealer does not hold live agent.attach on the
// target. Stored bytes and content_digest are never mutated; when no exec
// action needs redaction, content is returned verbatim.
func (s *Server) redactProposalContentForDisplay(ctx context.Context, projectID, verb, content string, revealer *execRevealer) string {
	if verb != store.RuleProposalVerbCreate && verb != store.RuleProposalVerbUpdate {
		return content
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(content), &root); err != nil {
		return content
	}
	var changed bool
	if verb == store.RuleProposalVerbCreate {
		changed = s.redactTriggerPayloadMapForDisplay(ctx, projectID, root, revealer)
	} else {
		if payload, ok := root["payload"].(map[string]any); ok {
			changed = s.redactTriggerPayloadMapForDisplay(ctx, projectID, payload, revealer)
		}
	}
	if !changed {
		return content
	}
	b, err := json.Marshal(root)
	if err != nil {
		return content
	}
	return string(b)
}

func renderRuleProposalCardText(proposal *store.RuleProposal, displayContent, proposerLabel string, proposerDeleted bool, targetTr *store.Trigger, governsProposer bool, governsReason string) (question, intro string) {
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
	// Render directly from stored bytes (with exec argv redacted for shared card display).
	b.WriteString("\nStored proposal payload:\n```json\n")
	b.WriteString(displayContent)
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

	revealer := s.newExecRevealer(ctx)
	displayContent := s.redactProposalContentForDisplay(ctx, proposal.ProjectID, proposal.Verb, proposal.Content, revealer)

	governs, governsReason := detectProposalGovernsProposer(targetTr, proposal.Verb, proposal.ProposerPrincipalID, rawPayload)
	question, _ := renderRuleProposalCardText(proposal, displayContent, proposerLabel, proposerDeleted, targetTr, governs, governsReason)

	var diff *RuleProposalDiffView
	if targetTr != nil && (proposal.Verb == store.RuleProposalVerbUpdate || proposal.Verb == store.RuleProposalVerbEnable) {
		after := map[string]any{}
		_ = json.Unmarshal(rawPayload, &after)
		if proposal.Verb == store.RuleProposalVerbUpdate {
			s.redactTriggerPayloadMapForDisplay(ctx, proposal.ProjectID, after, revealer)
		}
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
		Content:               displayContent,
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

var errTooManyPendingRuleProposals = errors.New("too many pending rule proposals")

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
		if targetTr.Revision < 1 {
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
		rev := targetTr.Revision
		targetID = &tidStr
		baseRev = &rev
		env := ruleProposalContentEnvelope{
			Base: &ruleProposalBaseBinding{
				Revision:     rev,
				TargetDigest: targetDigest,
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
	// R5: shared decision cards always redact exec argv (callers with live
	// agent.attach can inspect full argv via GET /rule-proposals/{id}).
	cardContent := s.redactProposalContentForDisplay(ctx, projectID, verb, proposal.Content, s.noExecRevealer(ctx))
	question, intro := renderRuleProposalCardText(proposal, cardContent, proposerName, false, targetTr, governs, governsReason)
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
		// O2: enforce per-agent pending cap inside the creating tx under a lock.
		if lErr := tx.LockTriggerQuota(ctx, projectID); lErr != nil {
			return lErr
		}
		pendingCount, cErr := tx.CountPendingRuleProposalsByProposer(ctx, projectID, proposerID)
		if cErr != nil {
			return cErr
		}
		if pendingCount >= cfg.MaxPendingPerAgent {
			return errTooManyPendingRuleProposals
		}
		// Create linked decision card if proposerID is a valid UUID (standard agent ID).
		// O3: if the agent hit the pending-decisions cap, refuse the submission
		// with 409 rather than storing a card-less proposal.
		if _, parseErr := uuid.Parse(proposerID); parseErr == nil {
			msg := &store.Message{
				ID:            api.NewUUID(),
				ProjectID:     projectID,
				Sender:        "agent:" + proposerName,
				SenderID:      proposerID,
				Recipient:     "project:" + projectID,
				Msg:           intro,
				Type:          messages.TypeDecisionPrompt,
				DispatchState: store.MessageDispatchDispatched,
				CreatedAt:     now,
			}
			res, derr := tx.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
				Message:        msg,
				ChatKey:        ruleProposalChatKey(projectID),
				Intro:          intro,
				AskerAgentID:   proposerID,
				AskerAgentName: proposerName,
				Decisions:      normalizedDecs,
			})
			if derr != nil {
				return derr
			}
			if res != nil && len(res.Decisions) > 0 {
				decisionRowID = res.Decisions[0].RowID
				proposal.DecisionRef = &decisionRowID
			}
		}
		return tx.CreateRuleProposal(ctx, proposal)
	})
	if err != nil {
		switch {
		case errors.Is(err, errTooManyPendingRuleProposals):
			writeError(w, http.StatusConflict, ErrCodeTooManyPendingProposals,
				fmt.Sprintf("agent has reached the maximum of %d pending rule proposals in this project", cfg.MaxPendingPerAgent),
				map[string]any{"limit": cfg.MaxPendingPerAgent})
		case errors.Is(err, store.ErrTooManyPendingDecisions):
			writeError(w, http.StatusConflict, ErrCodeTooManyPendingProposals,
				"agent has reached the maximum number of pending decision cards; resolve existing cards before submitting new proposals", nil)
		default:
			writeErrorFromErr(w, err, "")
		}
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
// When the row transitions to withdrawn, it publishes chat.decision.updated so
// open web views close the card live. Callers must invoke this only after the
// proposal state write has committed.
func (s *Server) closeRuleProposalDecisionCard(ctx context.Context, proposal *store.RuleProposal, reason string) {
	if s == nil || s.store == nil || proposal == nil || proposal.DecisionRef == nil || *proposal.DecisionRef == "" {
		return
	}
	if _, err := uuid.Parse(proposal.ProposerPrincipalID); err != nil {
		return
	}
	decKey := ruleProposalDecisionKey(proposal.ID)
	res, err := s.store.WithdrawDecisions(ctx, &store.WithdrawDecisionsInput{
		AskerAgentID: proposal.ProposerPrincipalID,
		Keys:         []string{decKey},
		Reason:       reason,
	})
	if err != nil {
		// Ignore already-terminal or not-found errors.
		slog.DebugContext(ctx, "rule_proposals: close decision card skipped", "proposal_id", proposal.ID, "error", err)
		return
	}
	if res == nil {
		return
	}
	for _, d := range res.Withdrawn {
		if d == nil {
			continue
		}
		chatKey := d.ChatKey
		if chatKey == "" {
			chatKey = ruleProposalChatKey(proposal.ProjectID)
		}
		projectID := d.ProjectID
		if projectID == "" {
			projectID = proposal.ProjectID
		}
		s.publishDecisionUpdatedEventAt(projectID, d.MessageID, chatKey, s.decisionViewFor(ctx, d))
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
