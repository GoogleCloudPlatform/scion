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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// Closed reason tokens returned by GET /api/v1/projects/{project}/triggers/dialects
// when a dialect is not admitted for authoring new trigger match rules
// (mixed-rule-arrays §11 item 2; ptone/scion#9930).
const (
	TriggerDialectReasonNotGranted       = "not_granted"
	TriggerDialectReasonExperimentOff    = "experiment_off"
	TriggerDialectReasonNoUsableInstance = "no_usable_instance"
)

// publishedTriggerDialects is the closed, ordered set of dialects advertised by
// GET /api/v1/projects/{project}/triggers/dialects (ptone/scion#10063).
// Consumer-local dialects registered on s.rules for other consumers (such as
// system_one_synthetic for message_policy_test) are intentionally omitted.
var publishedTriggerDialects = []string{
	ruleengine.DialectCEL,
	systemone.DialectName,
}

// TriggerDialectCapability is the closed-shape, content-free item returned by
// GET /api/v1/projects/{project}/triggers/dialects.
type TriggerDialectCapability struct {
	Dialect  string `json:"dialect"`
	Admitted bool   `json:"admitted"`
	Reason   string `json:"reason,omitempty"`
}

// TriggerDialectCapabilities computes the admitted-dialect capability list for
// consumer "trigger" in projectID over publishedTriggerDialects by reusing
// ruleengine's DialectFor admission decision, the hub's experiment state, and
// (for system_one) the project's allowlisted enabled instances without external
// network I/O.
func (svc Service) TriggerDialectCapabilities(ctx context.Context, projectID string) ([]TriggerDialectCapability, error) {
	if svc.d == nil {
		return nil, ErrTriggerRuleEngineNotInitialized
	}
	rules := svc.d.RuleEngine()
	if rules == nil {
		return nil, ErrTriggerRuleEngineNotInitialized
	}
	caps := make([]TriggerDialectCapability, 0, len(publishedTriggerDialects))
	for _, name := range publishedTriggerDialects {
		if _, err := rules.DialectFor(triggerrule.ConsumerName, name); err != nil {
			caps = append(caps, TriggerDialectCapability{
				Dialect:  name,
				Admitted: false,
				Reason:   TriggerDialectReasonNotGranted,
			})
			continue
		}
		if name == systemone.DialectName {
			if !svc.d.ExperimentEnabled(experiments.SystemOne) {
				caps = append(caps, TriggerDialectCapability{
					Dialect:  name,
					Admitted: false,
					Reason:   TriggerDialectReasonExperimentOff,
				})
				continue
			}
			usable, err := svc.HasUsableProjectSystemOneInstance(ctx, projectID)
			if err != nil {
				return nil, err
			}
			if !usable {
				caps = append(caps, TriggerDialectCapability{
					Dialect:  name,
					Admitted: false,
					Reason:   TriggerDialectReasonNoUsableInstance,
				})
				continue
			}
		}
		caps = append(caps, TriggerDialectCapability{
			Dialect:  name,
			Admitted: true,
		})
	}
	return caps, nil
}

// HasUsableProjectSystemOneInstance reports whether projectID has at least one
// allowlisted System One provider instance that currently exists and is enabled.
// It uses local store lookups only (no outbound provider I/O or secret reads).
func (svc Service) HasUsableProjectSystemOneInstance(ctx context.Context, projectID string) (bool, error) {
	if svc.d == nil {
		return false, nil
	}
	st := svc.d.Store()
	if st == nil {
		return false, nil
	}
	allowed, err := st.GetProjectSystemOneInstances(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	for _, instName := range allowed {
		inst, err := st.GetSystemOneInstanceByName(ctx, instName)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return false, err
		}
		if inst != nil && inst.Enabled {
			return true, nil
		}
	}
	return false, nil
}

var (
	ErrTriggerRuleEngineNotInitialized = errors.New("trigger rule engine is not initialized")
	ruleDialectNameRE                  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

const (
	MaxTriggerMatchFormBytes                   = 16 * 1024
	TriggerDialectSystemOne                    = "system_one"
	TriggerReasonAgentNotAllowed               = "agent_not_allowed"
	TriggerCategoryAgentSystemOnePrefixChanged = "agent_system_one_prefix_changed"
	TriggerCategorySystemOneAuthority          = "system_one_authority"
	TriggerMsgSystemOneReattributionRequires   = "re-attributing this trigger requires trigger.create (System One elements present)"
)

type triggerMatchRuleKey struct {
	dialect string
	expr    string
}

// DefaultMatchTypeForSourceKind returns the default match event type when
// match.types is omitted for the given trigger source kind, or "" when the
// source kind requires explicit match.types.
func DefaultMatchTypeForSourceKind(sourceKind string) string {
	switch strings.TrimSpace(sourceKind) {
	case store.TriggerSourceKindWebhook:
		return DefaultWebhookMatchType
	case store.TriggerSourceKindChat:
		return DefaultChatMatchType
	default:
		return ""
	}
}

// TriggerMatchValidationOpts configures authoring-time trigger match rule validation.
type TriggerMatchValidationOpts struct {
	DefaultType           string
	ExplicitScalarDialect bool
	// SourceKind identifies the trigger's source kind (e.g. "chat", "webhook")
	// so non-CEL rules compile against the matching content environment
	// ("trigger_chat" for chat triggers, "trigger" otherwise).
	SourceKind string
	// AllowStoredAdmissionSkip is true on same-kind PATCH only (never create,
	// resume, or cross-kind PATCH; mixed-rule-arrays-design.md §11.3,
	// ptone/scion#9916). When true, elements matching StoredRules under the
	// caller's identity rule carry through without re-admission (still running
	// shape, size, and control-char checks).
	AllowStoredAdmissionSkip bool
	// StoredRules holds the trigger's previously persisted match rules on every
	// PATCH (both same-kind and cross-kind; nil on create and resume). It
	// drives D2 agent system_one prefix enforcement independently of
	// AllowStoredAdmissionSkip, and supplies the baseline for unchanged-element
	// matching when AllowStoredAdmissionSkip is true.
	StoredRules []triggerrule.Rule
}

// ValidateTriggerMatchForm validates and compacts an opaque Match.Form JSON
// object (Stage 3 §9.2). Empty or JSON null clears the form and returns ("", nil).
func ValidateTriggerMatchForm(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if len(trimmed) > MaxTriggerMatchFormBytes {
		return "", fmt.Errorf("match.form exceeds maximum of %d bytes", MaxTriggerMatchFormBytes)
	}
	if !utf8.Valid(trimmed) {
		return "", errors.New("match.form must be valid UTF-8 JSON")
	}
	if trimmed[0] != '{' {
		return "", errors.New("match.form must be a JSON object")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return "", fmt.Errorf("invalid match.form JSON: %v", err)
	}
	if compact.Len() > MaxTriggerMatchFormBytes {
		return "", fmt.Errorf("match.form exceeds maximum of %d bytes", MaxTriggerMatchFormBytes)
	}
	return compact.String(), nil
}

// Trigger rule registration, authoring validation, and engine seam
// (Stage 1 §7.0, §7.0a, §7.1, §7.2; ptone/scion#8030).
//
// Security L1 seam note (ptone/scion#8030): ruleengine.Evaluate derives a context
// deadline for the dialect call and budget tracker, but does not itself discard a
// Decision returned after that deadline if a dialect ignores context cancellation.
// Consumer "trigger" is admitted exclusively to the pure, no-I/O "cel" dialect,
// which is safe because celengine.Program.Eval enforces a post-return wall-clock
// backstop (Elapsed > EvalTimeout returns EvalError{Reason: "timeout"}, never a
// decision). Stage 1 3b-2 dispatch relies on CEL's backstop; admitting any second
// dialect to "trigger" requires either a dialect-level post-return deadline
// backstop or an engine-level post-return check in ruleengine.Evaluate.

func (svc Service) CompileTriggerMatchRule(ctx context.Context, dialect, expr string) error {
	return svc.CompileTriggerMatchRuleForSource(ctx, "", dialect, expr)
}

func (svc Service) CompileTriggerMatchRuleForSource(ctx context.Context, sourceKind, dialect, expr string) error {
	if svc.d == nil {
		return ErrTriggerRuleEngineNotInitialized
	}
	if trRules := svc.d.TriggerRules(); trRules != nil {
		return trRules.CompileMatch(ctx, triggerrule.Rule{
			Dialect: dialect,
			Expr:    expr,
		}, triggerrule.WithCompileSourceKind(sourceKind))
	}
	if rules := svc.d.RuleEngine(); rules != nil {
		d := strings.TrimSpace(dialect)
		if d == "" {
			d = ruleengine.DialectCEL
		}
		if _, err := rules.DialectFor(triggerrule.ConsumerName, d); err != nil {
			return err
		}
	}
	return ErrTriggerRuleEngineNotInitialized
}

func (svc Service) CompileTriggerSubjectRule(ctx context.Context, dialect, expr string) error {
	return svc.CompileTriggerSubjectRuleForSource(ctx, "", dialect, expr)
}

func (svc Service) CompileTriggerSubjectRuleForSource(ctx context.Context, sourceKind, dialect, expr string) error {
	if svc.d == nil {
		return ErrTriggerRuleEngineNotInitialized
	}
	if trRules := svc.d.TriggerRules(); trRules != nil {
		return trRules.CompileSubject(ctx, triggerrule.Rule{
			Dialect: dialect,
			Expr:    expr,
		}, triggerrule.WithCompileSourceKind(sourceKind))
	}
	if rules := svc.d.RuleEngine(); rules != nil {
		d := strings.TrimSpace(dialect)
		if d == "" {
			d = ruleengine.DialectCEL
		}
		if _, err := rules.DialectFor(triggerrule.ConsumerName, d); err != nil {
			return err
		}
	}
	return ErrTriggerRuleEngineNotInitialized
}

// LintStoredTriggerRules runs non-blocking advisory lint checks (such as dyn()
// on declared object types, ptone/scion#10022) across a trigger's match rules
// and subject expression. It never fails authoring or returns an error.
func (svc Service) LintStoredTriggerRules(ctx context.Context, tr store.Trigger) []TriggerLintWarning {
	if svc.d == nil {
		return nil
	}
	trRules := svc.d.TriggerRules()
	if trRules == nil {
		return nil
	}
	var out []TriggerLintWarning
	rules, err := TriggerMatchRules(tr)
	if err == nil {
		for i, elem := range rules {
			warns, lErr := trRules.LintMatch(ctx, elem, triggerrule.WithCompileSourceKind(tr.SourceKind))
			if lErr != nil {
				continue
			}
			for _, w := range warns {
				out = append(out, TriggerLintWarning{
					Slot:    "match",
					Element: i + 1,
					Code:    w.Code,
					Line:    w.Line,
					Column:  w.Column,
					Message: w.Message,
				})
			}
		}
	}
	if tr.SubjectRule != "" {
		warns, lErr := trRules.LintSubject(ctx, triggerrule.Rule{
			Dialect: tr.SubjectDialect,
			Expr:    tr.SubjectRule,
		}, triggerrule.WithCompileSourceKind(tr.SourceKind))
		if lErr == nil {
			for _, w := range warns {
				out = append(out, TriggerLintWarning{
					Slot:    "subject",
					Code:    w.Code,
					Line:    w.Line,
					Column:  w.Column,
					Message: w.Message,
				})
			}
		}
	}
	return out
}

func isDisallowedTriggerRuleExprRune(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

func ValidateTriggerRuleExpr(field, expr string) error {
	if !utf8.ValidString(expr) || strings.ContainsFunc(expr, isDisallowedTriggerRuleExprRune) {
		return fmt.Errorf("%s must not contain control or format characters", field)
	}
	return nil
}

func ValidateTriggerDialectName(dialect string) error {
	if len(dialect) > triggerrule.MaxRuleDialectBytes || !ruleDialectNameRE.MatchString(dialect) {
		return fmt.Errorf("invalid dialect name (must match ^[a-z][a-z0-9_]*$ and be at most %d bytes)", triggerrule.MaxRuleDialectBytes)
	}
	return nil
}

// TriggerMatchRules normalizes a stored Trigger's match rules on read
// (mixed-rule-arrays §2.1). Normalization fails closed: if MatchRulesCorrupt is
// set, it returns errCorruptTriggerMatchRules so a corrupt column never
// degrades to a Types-only ("no rule") match. Otherwise non-empty MatchRules
// wins; else a defensive non-empty scalar MatchRule normalizes to a one-element
// slice with MatchDialect (defaulting to "cel"); else (nil, nil).
func TriggerMatchRules(tr store.Trigger) ([]triggerrule.Rule, error) {
	return trigger.MatchRules(tr)
}

func HasAmbiguousScalarWithRules(dialect, expr string) bool {
	return strings.TrimSpace(dialect) != "" || strings.TrimSpace(expr) != ""
}

func WriteCorruptTriggerMatchRulesError(w http.ResponseWriter) {
	const msg = "stored match_rules data is corrupt; replace match.rules before updating dispatch fields"
	WriteTriggerMatchElementErrors(w, []TriggerElementFailure{{
		Entry: map[string]any{
			"element":  1,
			"category": "corrupt_storage",
			"message":  msg,
		},
		Summary: "invalid match rule [element 1]: " + msg,
		Kind:    ruleengine.KindFilter,
	}})
}

func triggerRulesToSpecs(rules []triggerrule.Rule) []TriggerMatchRuleSpec {
	out := make([]TriggerMatchRuleSpec, len(rules))
	for i, r := range rules {
		out[i] = TriggerMatchRuleSpec{
			Dialect: r.Dialect,
			Expr:    r.Expr,
		}
	}
	return out
}

func WriteAmbiguousTriggerMatchError(w http.ResponseWriter) {
	apierr.WriteError(
		w,
		http.StatusBadRequest,
		apierr.ErrCodeInvalidRule,
		"match cannot specify both rules and scalar dialect/expr",
		map[string]any{
			"field":    "match",
			"category": "ambiguous_match",
		},
	)
}

// TriggerElementFailure is an internal diagnostic for a failing trigger match rule element.
type TriggerElementFailure struct {
	Entry    map[string]any
	Summary  string
	Kind     ruleengine.Kind
	Consumer string
}

func WriteTriggerMatchElementErrors(w http.ResponseWriter, failures []TriggerElementFailure) {
	elements := make([]map[string]any, len(failures))
	summaries := make([]string, len(failures))
	for i, f := range failures {
		elements[i] = f.Entry
		summaries[i] = f.Summary
	}
	first := failures[0]
	details := map[string]any{
		"field":    "match",
		"elements": elements,
	}
	if elem, hasElem := first.Entry["element"]; hasElem {
		details["element"] = elem
	}
	if cat, hasCat := first.Entry["category"]; hasCat {
		if first.Kind != "" {
			details["kind"] = first.Kind
		}
		details["category"] = cat
		if msg, ok := first.Entry["message"]; ok {
			details["message"] = msg
		}
		if line, ok := first.Entry["line"]; ok {
			details["line"] = line
		}
		if col, ok := first.Entry["column"]; ok {
			details["column"] = col
		}
	}
	if dialect, hasDialect := first.Entry["dialect"]; hasDialect {
		details["dialect"] = dialect
		if first.Consumer != "" {
			details["consumer"] = first.Consumer
		}
		if reason, ok := first.Entry["reason"]; ok && reason != "" {
			details["reason"] = reason
		}
	}
	apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, strings.Join(summaries, "; "), details)
}

func makeUnsupportedDialectFailure(elemNum int, unsup *ruleengine.UnsupportedDialectError) TriggerElementFailure {
	msg := fmt.Sprintf("unsupported match dialect %q [element %d]", unsup.Dialect, elemNum)
	if unsup.Reason != "" {
		msg += ": " + unsup.Reason
	}
	entry := map[string]any{
		"element": elemNum,
		"dialect": unsup.Dialect,
		"reason":  unsup.Reason,
	}
	if unsup.Reason != "" {
		entry["category"] = unsup.Reason
	}
	return TriggerElementFailure{
		Entry:    entry,
		Summary:  msg,
		Consumer: unsup.Consumer,
	}
}

func makeAgentSystemOneNotAllowedFailure(elemNum int) TriggerElementFailure {
	return TriggerElementFailure{
		Entry: map[string]any{
			"element":  elemNum,
			"dialect":  TriggerDialectSystemOne,
			"reason":   TriggerReasonAgentNotAllowed,
			"category": TriggerReasonAgentNotAllowed,
		},
		Summary:  fmt.Sprintf("unsupported match dialect %q [element %d]: %s", TriggerDialectSystemOne, elemNum, TriggerReasonAgentNotAllowed),
		Consumer: triggerrule.ConsumerName,
	}
}

func makeAgentSystemOnePrefixChangedFailure(elemNum int, dialect string) TriggerElementFailure {
	return TriggerElementFailure{
		Entry: map[string]any{
			"element":  elemNum,
			"dialect":  dialect,
			"reason":   TriggerReasonAgentNotAllowed,
			"category": TriggerCategoryAgentSystemOnePrefixChanged,
		},
		Summary:  fmt.Sprintf("invalid match rule [element %d]: agents cannot modify rules in the prefix through the last system_one element", elemNum),
		Consumer: triggerrule.ConsumerName,
	}
}

// NormalizedTriggerRuleDialect canonicalizes a rule dialect name for authoring
// and comparison: trim whitespace, defaulting empty to "cel".
func NormalizedTriggerRuleDialect(dialect string) string {
	d := strings.TrimSpace(dialect)
	if d == "" {
		return ruleengine.DialectCEL
	}
	return d
}

// lastStoredSystemOneIndex returns the largest 0-based index of a system_one
// element in stored, or -1 if stored contains no system_one element.
func lastStoredSystemOneIndex(stored []triggerrule.Rule) int {
	last := -1
	for i, s := range stored {
		if NormalizedTriggerRuleDialect(s.Dialect) == TriggerDialectSystemOne {
			last = i
		}
	}
	return last
}

// unchangedMatchElements identifies which elements of normalized carry over
// unchanged from stored on PATCH (mixed-rule-arrays-design.md §11.3,
// ptone/scion#9916).
//
// Normalization on both sides: Dialect is trimmed with "" defaulting to "cel";
// Expr is compared byte-for-byte without trimming.
//
// Identity rules:
//   - Users (non-agent callers): bounded multiset content identity. Each stored
//     {Dialect, Expr} may be consumed at most once regardless of index, so
//     reordering or removing elements is allowed while duplicating, editing, or
//     adding a non-admitted element is refused.
//   - Agent callers (D2 carve-out): the ordered rule prefix from index 0
//     through and including the last stored system_one element must be
//     byte-identical (count, order, dialect, expr) to stored; only elements in
//     that identical prefix carry through without re-admission, and CEL rows
//     strictly after the last system_one remain agent-editable.
func unchangedMatchElements(normalized []store.TriggerMatchRule, stored []triggerrule.Rule, isAgent bool) []bool {
	unchanged := make([]bool, len(normalized))
	if len(stored) == 0 {
		return unchanged
	}
	if isAgent {
		lastS1 := lastStoredSystemOneIndex(stored)
		if lastS1 < 0 {
			return unchanged
		}
		for i := 0; i <= lastS1 && i < len(normalized); i++ {
			if normalized[i].Dialect == NormalizedTriggerRuleDialect(stored[i].Dialect) && normalized[i].Expr == stored[i].Expr {
				unchanged[i] = true
			}
		}
		return unchanged
	}
	remaining := make(map[triggerMatchRuleKey]int, len(stored))
	for _, s := range stored {
		remaining[triggerMatchRuleKey{
			dialect: NormalizedTriggerRuleDialect(s.Dialect),
			expr:    s.Expr,
		}]++
	}
	for i, elem := range normalized {
		key := triggerMatchRuleKey{dialect: elem.Dialect, expr: elem.Expr}
		if remaining[key] > 0 {
			remaining[key]--
			unchanged[i] = true
		}
	}
	return unchanged
}

// validateAgentSystemOnePrefix enforces the D2 agent PATCH invariant
// (mixed-rule-arrays-design.md §11.3): for an agent caller, the ordered rule
// prefix from index 0 through and including the last stored system_one element
// must be byte-identical to stored (count, order, dialect, expr), and no
// system_one element may be added after that prefix. CEL rows strictly after
// the last system_one remain agent-editable.
func validateAgentSystemOnePrefix(normalized []store.TriggerMatchRule, stored []triggerrule.Rule, alreadyFailed map[int]bool) []TriggerElementFailure {
	var failures []TriggerElementFailure
	lastS1 := lastStoredSystemOneIndex(stored)
	for i := 0; i <= lastS1; i++ {
		elemNum := i + 1
		if alreadyFailed[elemNum] {
			continue
		}
		sd := NormalizedTriggerRuleDialect(stored[i].Dialect)
		if i < len(normalized) && normalized[i].Dialect == sd && normalized[i].Expr == stored[i].Expr {
			continue
		}
		if sd == TriggerDialectSystemOne {
			failures = append(failures, makeAgentSystemOneNotAllowedFailure(elemNum))
			continue
		}
		actualDialect := sd
		if i < len(normalized) && normalized[i].Dialect != "" {
			actualDialect = normalized[i].Dialect
		}
		failures = append(failures, makeAgentSystemOnePrefixChangedFailure(elemNum, actualDialect))
	}
	return failures
}

// AuthorizeTriggerSystemOneReattribution enforces mixed-rule-arrays-design.md
// §11.6 on any trigger revision re-attribution (UpdateTrigger PATCH and
// ResumeTrigger POST /resume) when the resulting match rules contain any
// system_one element:
//   - Agent callers are refused with 400 invalid_rule (agent_not_allowed, D2).
//   - Non-agent callers whose effective ceiling lacks trigger.create in
//     projectID (e.g., a trigger:update-only UAT) are refused with 400
//     invalid_rule {category: "system_one_authority"}.
//   - CEL-only / Types-only triggers (no system_one elements) are unaffected.
//
// Called via ReattributeTriggerRevision before WithTx (no I/O inside tx).
func (svc Service) AuthorizeTriggerSystemOneReattribution(
	w http.ResponseWriter,
	ctx context.Context,
	projectID string,
	resultingRules []triggerrule.Rule,
) bool {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return false
	}
	firstS1Elem := 0
	for i, r := range resultingRules {
		if NormalizedTriggerRuleDialect(r.Dialect) == TriggerDialectSystemOne {
			firstS1Elem = i + 1
			break
		}
	}
	if firstS1Elem == 0 {
		return true
	}
	if svc.isAgentCaller(ctx) {
		if !svc.d.RuleProposalsEnabled() {
			WriteTriggerMatchElementErrors(w, []TriggerElementFailure{makeAgentSystemOneNotAllowedFailure(firstS1Elem)})
			return false
		}
		if svc.d.AgentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.create") {
			return true
		}
		if svc.d.AgentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.update") {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, TriggerMsgSystemOneReattributionRequires, map[string]any{
				"field":    "match",
				"category": TriggerCategorySystemOneAuthority,
				"message":  TriggerMsgSystemOneReattributionRequires,
				"element":  firstS1Elem,
				"dialect":  TriggerDialectSystemOne,
			})
			return false
		}
		WriteTriggerMatchElementErrors(w, []TriggerElementFailure{makeAgentSystemOneNotAllowedFailure(firstS1Elem)})
		return false
	}
	// Live Decide over the same principal/credential source as the frozen ceiling.
	if !svc.d.TriggerAccessDecision(ctx, projectID, authzkernel.ActionCreate, nil) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, TriggerMsgSystemOneReattributionRequires, map[string]any{
			"field":    "match",
			"category": TriggerCategorySystemOneAuthority,
			"message":  TriggerMsgSystemOneReattributionRequires,
			"element":  firstS1Elem,
			"dialect":  TriggerDialectSystemOne,
		})
		return false
	}
	return true
}

// ReattributeTriggerRevision performs trigger revision re-attribution together
// with the §11.6 System One authority check (mixed-rule-arrays-design.md §11.6,
// ptone/scion#9916). Every trigger re-attribution site (UpdateTrigger and
// ResumeTrigger) MUST go through this helper before WithTx (no I/O inside tx);
// enforced structurally by hack/check-trigger-reattribution.sh (hack/checktriggerreattribution).
func (svc Service) ReattributeTriggerRevision(
	w http.ResponseWriter,
	ctx context.Context,
	projectID string,
	tr *store.Trigger,
	resultingRules []triggerrule.Rule,
	ceiling store.EffectCeiling,
) (store.InitiatorAttribution, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return store.InitiatorAttribution{}, false
	}
	if !svc.AuthorizeTriggerSystemOneReattribution(w, ctx, projectID, resultingRules) {
		return store.InitiatorAttribution{}, false
	}
	attr := svc.d.ReattributeInitiator(ctx, tr.InitiatorAttribution)
	tr.InitiatorAttribution = attr
	tr.AuthorityCeiling = ceiling
	return attr, true
}

// makeSystemOneAuthorityFailure builds the 400 invalid_rule element failure
// returned when a caller lacks trigger.create authority for a System One rule.
func makeSystemOneAuthorityFailure(elemNum int) TriggerElementFailure {
	return TriggerElementFailure{
		Entry: map[string]any{
			"element":  elemNum,
			"dialect":  TriggerDialectSystemOne,
			"category": TriggerCategorySystemOneAuthority,
			"message":  TriggerMsgSystemOneReattributionRequires,
			"line":     1,
			"column":   1,
		},
		Summary: fmt.Sprintf("invalid match rule [element %d] (%s): %s", elemNum, TriggerCategorySystemOneAuthority, TriggerMsgSystemOneReattributionRequires),
		Kind:    ruleengine.KindFilter,
	}
}

// AuthorizeNewOrChangedTriggerMatchElement is the authoring authorization hook
// for NEW or CHANGED match elements only (never called for unchanged stored
// elements carried through a PATCH). Runs on create, PATCH (new/changed), and
// resume (full re-admission).
//
// T2 hook (ptone/scion#8051 / #8045): when System One trigger authoring lands,
// T2's D1 per-project instance allowlist check and D2 user-only authoring check
// plug in here so they automatically apply only to new or changed elements and
// never re-check unchanged byte-identical elements on PATCH.
func (svc Service) AuthorizeNewOrChangedTriggerMatchElement(ctx context.Context, projectID string, elemNum int, elem store.TriggerMatchRule, isAgent bool) *TriggerElementFailure {
	if isAgent && elem.Dialect == TriggerDialectSystemOne && (svc.d == nil || !svc.d.AgentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.create")) {
		if svc.d != nil && svc.d.AgentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.update") {
			f := makeSystemOneAuthorityFailure(elemNum)
			return &f
		}
		f := makeAgentSystemOneNotAllowedFailure(elemNum)
		return &f
	}
	return nil
}

// WriteAndValidateTriggerMatch normalizes and compiles a trigger's match block
// at authoring time (create, PATCH, or resume; mixed-rule-arrays §2, §4, §11.3).
// Scalar dialect/expr is accepted as sugar for a one-element list; mixing both
// rules and scalar dialect/expr returns 400 invalid_rule (ambiguous_match).
// Every element is validated and compiled, and ALL failing elements are
// reported together in details.elements[].
//
// Authoring-admission invariant inventory (ptone/scion#9916):
//   - POST /triggers (CreateTrigger) & default webhook trigger creation:
//     allowStoredAdmissionSkip=false -> full admission on every element.
//   - PATCH /triggers/{id} (UpdateTrigger, with or without req.Match):
//     allowStoredAdmissionSkip=true -> unchanged elements matched against
//     storedRules skip dialect admission and T2's D1/D2 hook while still running
//     shape, size, control-character, and CEL compile checks. Users match by
//     bounded multiset content identity (each stored element consumed at most
//     once); agents must keep the ordered rule prefix from index 0 through the
//     last stored system_one element byte-identical (D2 carve-out; CEL rows
//     strictly after the last system_one remain agent-editable).
//   - POST /triggers/{id}/resume (ResumeTrigger):
//     allowStoredAdmissionSkip=false -> full re-admission on all stored elements,
//     returning 400 invalid_rule {element, category: dialect_not_allowed, ...}.
//     Both UpdateTrigger (on changesFutureDispatch) and ResumeTrigger also
//     enforce §11.6 re-attribution authority via ReattributeTriggerRevision.
//   - Fire-time evaluation (triggerrule.MatchAllWithTrace): unchanged; engine
//     deny-by-default refuses any non-granted dialect with 0 provider calls.
func (svc Service) WriteAndValidateTriggerMatch(
	w http.ResponseWriter,
	ctx context.Context,
	projectID string,
	spec *TriggerMatchSpec,
	opts TriggerMatchValidationOpts,
) ([]string, []store.TriggerMatchRule, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, nil, false
	}
	defaultType := strings.TrimSpace(opts.DefaultType)
	explicitScalarDialect := opts.ExplicitScalarDialect
	isAgent := svc.isAgentCaller(ctx)
	compileCtx := ctx
	if strings.TrimSpace(projectID) != "" {
		compileCtx = systemone.WithProjectID(ctx, projectID)
	}
	var types []string
	if spec != nil {
		types = spec.Types
	}
	if len(types) == 0 {
		if defaultType == "" {
			apierr.ValidationError(w, "match.types must contain at least 1 entry", nil)
			return nil, nil, false
		}
		types = []string{defaultType}
	}
	if err := triggerrule.ValidateMatchTypes(types); err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return nil, nil, false
	}

	if spec != nil && spec.Rules != nil && HasAmbiguousScalarWithRules(spec.Dialect, spec.Expr) {
		WriteAmbiguousTriggerMatchError(w)
		return nil, nil, false
	}

	var rawRules []TriggerMatchRuleSpec
	switch {
	case spec == nil:
		rawRules = nil
	case spec.Rules != nil:
		rawRules = spec.Rules
	default:
		scalarDialect := strings.TrimSpace(spec.Dialect)
		if spec.Expr == "" {
			if explicitScalarDialect {
				if err := ValidateTriggerDialectName(scalarDialect); err != nil {
					WriteTriggerMatchElementErrors(w, []TriggerElementFailure{{
						Entry: map[string]any{
							"element":  1,
							"category": "dialect",
							"message":  err.Error(),
							"line":     1,
							"column":   1,
						},
						Summary: fmt.Sprintf("invalid match rule [element 1]: %s", err.Error()),
						Kind:    ruleengine.KindFilter,
					}})
					return nil, nil, false
				}
				if authzFailure := svc.AuthorizeNewOrChangedTriggerMatchElement(ctx, projectID, 1, store.TriggerMatchRule{Dialect: scalarDialect}, isAgent); authzFailure != nil {
					WriteTriggerMatchElementErrors(w, []TriggerElementFailure{*authzFailure})
					return nil, nil, false
				}
				if err := svc.CompileTriggerMatchRuleForSource(compileCtx, opts.SourceKind, scalarDialect, ""); err != nil {
					var unsup *ruleengine.UnsupportedDialectError
					if errors.As(err, &unsup) {
						WriteTriggerMatchElementErrors(w, []TriggerElementFailure{makeUnsupportedDialectFailure(1, unsup)})
						return nil, nil, false
					}
					WriteTriggerRuleError(w, "match", err)
					return nil, nil, false
				}
				apierr.ValidationError(w, "match.dialect requires a non-empty match.expr", nil)
				return nil, nil, false
			}
			rawRules = nil
		} else {
			rawRules = []TriggerMatchRuleSpec{{
				Dialect: spec.Dialect,
				Expr:    spec.Expr,
			}}
		}
	}

	copiedTypes := make([]string, len(types))
	copy(copiedTypes, types)

	// Q3 (ptone/scion#10466, design §3.6.3(3)(ii)): for an agent holding
	// rule.author_direct + trigger.create while hub.rule_proposals is on,
	// bypass the D2 byte-identical prefix rule and use multiset content
	// identity (with full D1 re-admission on every new/changed S1 element).
	// Evaluated lazily only when storedRules actually contain a system_one
	// element so CEL-only and flag-off paths make zero permission lookups.
	hasStoredRules := len(opts.StoredRules) > 0
	enforceAgentPrefix := isAgent
	if isAgent && hasStoredRules && lastStoredSystemOneIndex(opts.StoredRules) >= 0 {
		if svc.d.AgentHoldsDirectRuleAuthoring(ctx, projectID, "trigger.create") {
			enforceAgentPrefix = false
		}
	}

	if len(rawRules) == 0 {
		if enforceAgentPrefix && hasStoredRules {
			if removedFailures := validateAgentSystemOnePrefix(nil, opts.StoredRules, nil); len(removedFailures) > 0 {
				WriteTriggerMatchElementErrors(w, removedFailures)
				return nil, nil, false
			}
		}
		// Verify the trigger rule engine is initialized and consumer "trigger" is admitted.
		if err := svc.CompileTriggerMatchRuleForSource(compileCtx, opts.SourceKind, ruleengine.DialectCEL, ""); err != nil {
			WriteTriggerRuleError(w, "match", err)
			return nil, nil, false
		}
		return copiedTypes, nil, true
	}

	if len(rawRules) > triggerrule.MaxMatchRules {
		apierr.WriteError(
			w,
			http.StatusBadRequest,
			apierr.ErrCodeInvalidRule,
			fmt.Sprintf("match.rules exceeds maximum of %d elements (got %d)", triggerrule.MaxMatchRules, len(rawRules)),
			map[string]any{
				"field":        "match",
				"category":     "size",
				"max_elements": triggerrule.MaxMatchRules,
				"count":        len(rawRules),
			},
		)
		return nil, nil, false
	}

	normalized := make([]store.TriggerMatchRule, len(rawRules))
	for i, elem := range rawRules {
		d := strings.TrimSpace(elem.Dialect)
		if d == "" {
			d = ruleengine.DialectCEL
		}
		normalized[i] = store.TriggerMatchRule{
			Dialect: d,
			Expr:    elem.Expr,
		}
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return nil, nil, false
	}
	if len(encoded) > triggerrule.MaxMatchRulesJSONBytes {
		apierr.WriteError(
			w,
			http.StatusBadRequest,
			apierr.ErrCodeInvalidRule,
			fmt.Sprintf("encoded match.rules length %d exceeds maximum of %d bytes", len(encoded), triggerrule.MaxMatchRulesJSONBytes),
			map[string]any{
				"field":     "match",
				"category":  "size",
				"max_bytes": triggerrule.MaxMatchRulesJSONBytes,
				"bytes":     len(encoded),
			},
		)
		return nil, nil, false
	}

	var unchanged []bool
	if opts.AllowStoredAdmissionSkip {
		unchanged = unchangedMatchElements(normalized, opts.StoredRules, enforceAgentPrefix)
	}

	var failures []TriggerElementFailure
	agentFailedElems := make(map[int]bool)

	for i, elem := range normalized {
		elemNum := i + 1
		d := elem.Dialect
		isUnchanged := len(unchanged) > i && unchanged[i]
		if err := ValidateTriggerDialectName(d); err != nil {
			failures = append(failures, TriggerElementFailure{
				Entry: map[string]any{
					"element":  elemNum,
					"category": "dialect",
					"message":  err.Error(),
				},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if err := ValidateTriggerRuleExpr("match.expr", elem.Expr); err != nil {
			failures = append(failures, TriggerElementFailure{
				Entry: map[string]any{
					"element":  elemNum,
					"category": "control_characters",
					"message":  err.Error(),
					"line":     1,
					"column":   1,
				},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}

		// For new or changed elements (including all elements on create and
		// resume, where unchanged is nil), enforce T2 authoring hooks (D2 agent
		// carve-out on system_one, and D1 allowlist via compileCtx below).
		if !isUnchanged {
			if authzFailure := svc.AuthorizeNewOrChangedTriggerMatchElement(ctx, projectID, elemNum, elem, isAgent); authzFailure != nil {
				failures = append(failures, *authzFailure)
				agentFailedElems[elemNum] = true
				continue
			}
		}

		// Check dialect admission and engine initialization first so ungranted
		// dialects surface dialect_not_allowed even when expr is empty or oversize,
		// and an uninitialized engine returns HTTP 500 without leaking details.
		// Unchanged stored elements on PATCH skip UnsupportedDialectError admission
		// failures while still running empty/size checks below.
		admissionSkipped := false
		if err := svc.CompileTriggerMatchRuleForSource(compileCtx, opts.SourceKind, d, ""); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				apierr.WriteErrorFromErr(w, err, "")
				return nil, nil, false
			}
			var unsup *ruleengine.UnsupportedDialectError
			if errors.As(err, &unsup) {
				if isUnchanged {
					admissionSkipped = true
				} else {
					failures = append(failures, makeUnsupportedDialectFailure(elemNum, unsup))
					continue
				}
			} else {
				apierr.WriteErrorFromErr(w, err, "")
				return nil, nil, false
			}
		}

		if elem.Expr == "" {
			msg := "match rule expression must not be empty"
			failures = append(failures, TriggerElementFailure{
				Entry: map[string]any{
					"element":  elemNum,
					"category": "empty",
					"message":  msg,
					"line":     1,
					"column":   1,
				},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, msg),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if len(elem.Expr) > triggerrule.MaxMatchRuleBytes {
			msg := fmt.Sprintf("rule length %d exceeds maximum of %d bytes", len(elem.Expr), triggerrule.MaxMatchRuleBytes)
			failures = append(failures, TriggerElementFailure{
				Entry: map[string]any{
					"element":  elemNum,
					"category": "size",
					"message":  msg,
					"line":     1,
					"column":   1,
				},
				Summary: fmt.Sprintf("invalid match rule [element %d] at line 1, column 1 (size): %s", elemNum, msg),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}

		// Unchanged non-CEL elements (e.g. system_one) carry through without
		// re-admission or dialect compilation (0 provider calls; D1 not re-checked).
		// CEL elements always compile so broken stored CEL rules are still caught.
		if admissionSkipped || (isUnchanged && d != ruleengine.DialectCEL) {
			continue
		}

		if err := svc.CompileTriggerMatchRuleForSource(compileCtx, opts.SourceKind, d, elem.Expr); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				apierr.WriteErrorFromErr(w, err, "")
				return nil, nil, false
			}
			var ce *celengine.CompileError
			if errors.As(err, &ce) {
				entry := map[string]any{
					"element":  elemNum,
					"category": ce.Category,
					"message":  ce.Message,
					"line":     ce.Line,
					"column":   ce.Column,
				}
				if ce.Path != "" {
					entry["path"] = ce.Path
				}
				failures = append(failures, TriggerElementFailure{
					Entry: entry,
					Summary: fmt.Sprintf("invalid match rule [element %d] at line %d, column %d (%s): %s",
						elemNum, ce.Line, ce.Column, ce.Category, ce.Message),
					Kind: ruleengine.Kind(ce.Kind),
				})
				continue
			}
			var soCE *systemonespec.CompileError
			if errors.As(err, &soCE) {
				entry := map[string]any{
					"element":  elemNum,
					"dialect":  d,
					"category": string(soCE.Category),
					"message":  soCE.Message,
					"line":     1,
					"column":   1,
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
			var unsup *ruleengine.UnsupportedDialectError
			if errors.As(err, &unsup) {
				failures = append(failures, makeUnsupportedDialectFailure(elemNum, unsup))
				continue
			}
			apierr.WriteErrorFromErr(w, err, "")
			return nil, nil, false
		}
	}

	if enforceAgentPrefix && hasStoredRules {
		failures = append(failures, validateAgentSystemOnePrefix(normalized, opts.StoredRules, agentFailedElems)...)
	}

	if len(failures) > 0 {
		WriteTriggerMatchElementErrors(w, failures)
		return nil, nil, false
	}

	return copiedTypes, normalized, true
}

func FormatTriggerCoalesceWindow(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	return (time.Duration(seconds) * time.Second).String()
}

func parseTriggerCoalesceWindow(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || s == "0s" {
		return 0, nil
	}
	maxDur := time.Duration(store.MaxTriggerCoalesceWindowSeconds) * time.Second
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 || d > maxDur || d%time.Second != 0 {
		return 0, errors.New("subject.coalesce_window must be a whole-second duration between 0s and 10m")
	}
	return int(d / time.Second), nil
}

// WriteAndValidateTriggerSubject normalizes and compiles a trigger's subject
// block at authoring time (create, PATCH, or resume). When explicitDialect is
// true, an empty expr is refused as a malformed request.
func (svc Service) WriteAndValidateTriggerSubject(w http.ResponseWriter, ctx context.Context, spec *TriggerSubjectSpec, explicitDialect bool) (string, string, string, int, bool) {
	return svc.WriteAndValidateTriggerSubjectForSource(w, ctx, "", spec, explicitDialect)
}

// WriteAndValidateTriggerSubjectForSource is like WriteAndValidateTriggerSubject
// but compiles the subject rule in the source-scoped environment for sourceKind.
func (svc Service) WriteAndValidateTriggerSubjectForSource(w http.ResponseWriter, ctx context.Context, sourceKind string, spec *TriggerSubjectSpec, explicitDialect bool) (string, string, string, int, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return "", "", "", 0, false
	}
	dialect := ruleengine.DialectCEL
	expr := ""
	mode := store.TriggerSubjectModeNew
	rawCoalesce := ""
	if spec != nil {
		if d := strings.TrimSpace(spec.Dialect); d != "" {
			dialect = d
		}
		expr = spec.Expr
		if m := strings.TrimSpace(spec.Mode); m != "" {
			mode = m
		}
		rawCoalesce = spec.CoalesceWindow
	}
	switch mode {
	case store.TriggerSubjectModeNew, store.TriggerSubjectModeSkip, store.TriggerSubjectModeReuse:
	default:
		apierr.ValidationError(w, fmt.Sprintf("unsupported subject mode %q (supported: %s, %s, %s)",
			mode, store.TriggerSubjectModeNew, store.TriggerSubjectModeSkip, store.TriggerSubjectModeReuse), nil)
		return "", "", "", 0, false
	}
	coalesceSeconds, err := parseTriggerCoalesceWindow(rawCoalesce)
	if err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return "", "", "", 0, false
	}
	if err := ValidateTriggerDialectName(dialect); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, "invalid subject dialect: "+err.Error(), map[string]any{
			"field":    "subject",
			"category": "dialect",
			"message":  err.Error(),
		})
		return "", "", "", 0, false
	}
	if err := ValidateTriggerRuleExpr("subject.expr", expr); err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return "", "", "", 0, false
	}
	if err := svc.CompileTriggerSubjectRuleForSource(ctx, sourceKind, dialect, expr); err != nil {
		WriteTriggerRuleError(w, "subject", err)
		return "", "", "", 0, false
	}
	if explicitDialect && expr == "" {
		apierr.ValidationError(w, "subject.dialect requires a non-empty subject.expr", nil)
		return "", "", "", 0, false
	}
	return dialect, expr, mode, coalesceSeconds, true
}

// WriteTriggerRuleError maps authoring-time rule compilation and dialect-admission
// errors to HTTP 400 ErrCodeInvalidRule responses carrying structured CompileError
// or UnsupportedDialectError details. Unexpected internal errors (such as an
// uninitialized rule engine) fall through to writeErrorFromErr, which logs the
// cause and returns a generic HTTP 500 without echoing internal error text.
func WriteTriggerRuleError(w http.ResponseWriter, slot string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	var ce *celengine.CompileError
	if errors.As(err, &ce) {
		msg := fmt.Sprintf("invalid %s rule at line %d, column %d (%s): %s", slot, ce.Line, ce.Column, ce.Category, ce.Message)
		details := map[string]any{
			"field":    slot,
			"kind":     ce.Kind,
			"category": ce.Category,
			"message":  ce.Message,
			"line":     ce.Line,
			"column":   ce.Column,
		}
		if ce.Path != "" {
			details["path"] = ce.Path
		}
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, msg, details)
		return
	}

	var soCE *systemonespec.CompileError
	if errors.As(err, &soCE) {
		msg := fmt.Sprintf("invalid %s rule (%s): %s", slot, soCE.Category, soCE.Message)
		details := map[string]any{
			"field":    slot,
			"category": string(soCE.Category),
			"message":  soCE.Message,
		}
		if soCE.Path != "" {
			details["path"] = soCE.Path
		}
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, msg, details)
		return
	}

	var unsup *ruleengine.UnsupportedDialectError
	if errors.As(err, &unsup) {
		details := map[string]any{
			"field":   slot,
			"dialect": unsup.Dialect,
		}
		if unsup.Consumer != "" {
			details["consumer"] = unsup.Consumer
		}
		if unsup.Reason != "" {
			details["reason"] = unsup.Reason
		}
		msg := fmt.Sprintf("unsupported %s dialect %q", slot, unsup.Dialect)
		if unsup.Reason != "" {
			msg += ": " + unsup.Reason
		}
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule, msg, details)
		return
	}

	apierr.WriteErrorFromErr(w, err, "")
}

// ValidateTriggerMatchSubmissionOnly validates trigger match syntax, schema,
// element bounds, CEL compile, System One spec shape, and static declared-field
// membership against the trigger content environment WITHOUT any authority,
// DialectFor/instance lookup, D1 allowlist, D2 agent-exclusion, or provider I/O
// checks (design §3.6.2(2)). Returns the validated match rule count and true on
// success; writes the structured HTTP 400 error response and returns (0, false)
// on failure.
func (svc Service) ValidateTriggerMatchSubmissionOnly(
	w http.ResponseWriter,
	ctx context.Context,
	spec *TriggerMatchSpec,
	sourceKind string,
	defaultType string,
) (int, bool) {
	var types []string
	if spec != nil {
		types = spec.Types
	}
	if len(types) == 0 {
		trimmedDefault := strings.TrimSpace(defaultType)
		if trimmedDefault == "" {
			apierr.ValidationError(w, "match.types must contain at least 1 entry", nil)
			return 0, false
		}
		types = []string{trimmedDefault}
	}
	if err := triggerrule.ValidateMatchTypes(types); err != nil {
		apierr.ValidationError(w, err.Error(), nil)
		return 0, false
	}
	if spec != nil && spec.Rules != nil && HasAmbiguousScalarWithRules(spec.Dialect, spec.Expr) {
		WriteAmbiguousTriggerMatchError(w)
		return 0, false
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
				apierr.ValidationError(w, "match.dialect requires a non-empty match.expr", nil)
				return 0, false
			}
			rawRules = nil
		} else {
			rawRules = []TriggerMatchRuleSpec{{Dialect: spec.Dialect, Expr: spec.Expr}}
		}
	}

	if len(rawRules) == 0 {
		return 0, true
	}
	if len(rawRules) > triggerrule.MaxMatchRules {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule,
			fmt.Sprintf("match.rules exceeds maximum of %d elements (got %d)", triggerrule.MaxMatchRules, len(rawRules)),
			map[string]any{"field": "match", "category": "size", "max_elements": triggerrule.MaxMatchRules, "count": len(rawRules)})
		return 0, false
	}

	normalized := make([]store.TriggerMatchRule, len(rawRules))
	for i, elem := range rawRules {
		normalized[i] = store.TriggerMatchRule{
			Dialect: NormalizedTriggerRuleDialect(elem.Dialect),
			Expr:    elem.Expr,
		}
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return 0, false
	}
	if len(encoded) > triggerrule.MaxMatchRulesJSONBytes {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRule,
			fmt.Sprintf("encoded match.rules length %d exceeds maximum of %d bytes", len(encoded), triggerrule.MaxMatchRulesJSONBytes),
			map[string]any{"field": "match", "category": "size", "max_bytes": triggerrule.MaxMatchRulesJSONBytes, "bytes": len(encoded)})
		return 0, false
	}

	var failures []TriggerElementFailure
	for i, elem := range normalized {
		elemNum := i + 1
		if err := ValidateTriggerDialectName(elem.Dialect); err != nil {
			failures = append(failures, TriggerElementFailure{
				Entry:   map[string]any{"element": elemNum, "category": "dialect", "message": err.Error(), "line": 1, "column": 1},
				Summary: fmt.Sprintf("invalid match rule [element %d]: %s", elemNum, err.Error()),
				Kind:    ruleengine.KindFilter,
			})
			continue
		}
		if err := ValidateTriggerRuleExpr("match.expr", elem.Expr); err != nil {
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
			if err := svc.CompileTriggerMatchRuleForSource(ctx, sourceKind, ruleengine.DialectCEL, elem.Expr); err != nil {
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
				apierr.WriteErrorFromErr(w, err, "")
				return 0, false
			}
		case systemone.DialectName:
			// Syntax, spec-shape, and static declared-field validation only:
			// no DialectFor/instance lookup, no authority, no D1 allowlist, no D2 check, no provider I/O.
			env, err := systemonespec.ParseEnvelope([]byte(elem.Expr))
			if err == nil {
				err = systemonespec.ValidateInputs(env.Inputs, trigger.SystemOneContentEnvFor(sourceKind))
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
		WriteTriggerMatchElementErrors(w, failures)
		return 0, false
	}
	return len(normalized), true
}
