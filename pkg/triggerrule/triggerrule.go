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

// Package triggerrule defines the Stage 1 trigger rule environment (§7.1),
// once-per-event JSON activation builder, match/subject rule compilation and
// evaluation via pkg/ruleengine (§7.2), subject derivation bounds (§4.4/F6),
// outcome skip-reason mapping (§6.3), and match_types prefiltering (§7.3).
package triggerrule

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

// Trigger rule consumer and environment identifiers.
const (
	ConsumerName            = "trigger"
	EnvironmentName         = "trigger"
	ChatEnvironmentName     = "trigger_chat"
	AgentEnvironmentName    = "trigger_agent"
	EnvironmentVersion      = 4
	AgentEnvironmentVersion = 2
	// SourceKindChat and SourceKindAgentLifecycle match store.TriggerSourceKind*
	// without importing pkg/store so pkg/triggerrule remains a leaf package
	// (see TestLeafImports).
	SourceKindChat           = "chat"
	SourceKindAgentLifecycle = "agent_lifecycle"
)

// EventObjectTypeName is the declared CEL object type name for the top-level
// `event` root in trigger env v3 (R4 Amendment A2: "trigger.Event", keeping
// "trigger_chat.Event" intact for nested event.message.event).
var EventObjectTypeName = rulefacts.EnvTypeName(EnvironmentName, "Event")

// AgentEventObjectTypeName is the declared CEL object type name for the
// top-level `event` root in the agent_lifecycle CEL environment
// ("trigger_agent.Event", ptone/scion#11882).
var AgentEventObjectTypeName = rulefacts.EnvTypeName(AgentEnvironmentName, "Event")

// Stage 1 trigger rule limits (§7.2, §4.2, §4.4, §8.1; mixed-rule-arrays §2.1, §6).
const (
	MaxMatchRuleBytes      = 4096
	MaxMatchRules          = 8
	MaxMatchRulesJSONBytes = 16 * 1024
	MaxRuleDialectBytes    = 32
	MaxSubjectRuleBytes    = 1024
	MaxDerivedSubjectBytes = 256
	MaxPayloadBytes        = 64 * 1024
	// MaxAttributesBytes is the Stage 1 8 KiB serialized attributes ceiling (§7.2,
	// §8.1). Event ingress enforces this bound on serialized attribute bytes before
	// persisting the event; NewEventActivation accepts the already-admitted map.
	MaxAttributesBytes = 8 * 1024
	MaxRuleTraceBytes  = 4 * 1024
	EventRuleBudget    = time.Second
	EventCompileBudget = time.Second

	Stage1CacheMaxEntries = celengine.DefaultCacheMaxEntries // 1024 global entries (stage1-design rev 8.3)
	Stage1CacheMaxBytes   = celengine.DefaultCacheMaxBytes   // 1 MiB global program weight (stage1-design rev 8.3)
	// A 200-trigger project with up to 8 match_rules elements + 1 subject_rule
	// can author up to 1,800 distinct programs; capping any single project at
	// 1/4 of the global 1,024-entry / 1 MiB cache prevents one rule-heavy
	// project from evicting other projects' warm working sets (3a F2).
	Stage1CacheMaxPerProject      = 256       // 1/4 of DefaultCacheMaxEntries
	Stage1CacheMaxBytesPerProject = 256 << 10 // 256 KiB (1/4 of DefaultCacheMaxBytes)
)

// MatchResult outcome classes (§3.1; dry-run simulate §3.1).
const (
	MatchClassMatched      = "matched"
	MatchClassFalse        = "false"
	MatchClassUncertain    = "uncertain"
	MatchClassFailed       = "failed"
	MatchClassBudget       = "budget"
	MatchClassNotEvaluated = "not_evaluated"
)

// Closed content-free MatchResult.Reason codes (separate from MatchResult.Class
// and from the human-facing SkipReason strings stored in trigger_fires.error).
const (
	MatchReasonBudgetExhausted        = "budget_exhausted"
	MatchReasonCompileBudgetExhausted = "compile_budget_exhausted"
	MatchReasonCorruptRules           = "corrupt_rules"
	MatchReasonUncertain              = "uncertain"
	MatchReasonEvalFailed             = "eval_failed"
	MatchReasonCompileError           = "compile_error"
	MatchReasonUnsupportedDialect     = "unsupported_dialect"
	MatchReasonNotEvaluated           = "not_evaluated"
)

// Dialect-level FailedError / UncertainError reason codes mirrored here so
// pkg/triggerrule remains a leaf package (see TestLeafImports) without
// importing dialect implementation packages such as pkg/systemone.
const (
	// pkg/ruleengine internal Compiled guard reasons (engine.go, cel_dialect.go).
	reasonUninitializedProgram   = "uninitialized_program"
	reasonInvalidCompiledProgram = "invalid_compiled_program"

	// System One uncertainty and provider failure reasons (mixed-rule-arrays §5,
	// pkg/systemone/provider).
	reasonSystemOneAbstain             = "abstain"
	reasonSystemOneAbstained           = "abstained"
	reasonSystemOneTie                 = "tie"
	reasonSystemOneBelowThreshold      = "below_threshold"
	reasonSystemOneNoEligibleInstance  = "no_eligible_instance"
	reasonSystemOneCapacity            = "capacity"
	reasonSystemOneCircuitOpen         = "circuit_open"
	reasonSystemOneUnavailable         = "unavailable"
	reasonSystemOneInputTooLarge       = "input_too_large"
	reasonSystemOneAuth                = "auth"
	reasonSystemOneEgressRefused       = "egress_refused"
	reasonSystemOneMalformedResponse   = "malformed_response"
	reasonSystemOneProviderRefused     = "provider_refused"
	reasonSystemOneContentBlocked      = "content_blocked"
	reasonSystemOneModelMismatch       = "model_mismatch"
	reasonSystemOneThresholdUnval      = "threshold_unvalidated"
	reasonSystemOneProviderError       = "provider_error"
	reasonSystemOneProviderUnavailable = "provider_unavailable"
	reasonSystemOneRateLimited         = "rate_limited"
	reasonSystemOneUnsupported         = "unsupported"
	reasonSystemOneInvalidRequest      = "invalid_request"
	reasonSystemOneInternal            = "internal"
	reasonSystemOneDialectDisabled     = "dialect_disabled"
)

var allowedMatchReasons = map[string]bool{
	celengine.ReasonMissingInput:           true,
	celengine.ReasonInvalidActivation:      true,
	celengine.ReasonCostLimit:              true,
	celengine.ReasonTimeout:                true,
	celengine.ReasonCanceled:               true,
	celengine.ReasonRuntime:                true,
	celengine.ReasonType:                   true,
	celengine.CategorySize:                 true,
	celengine.CategorySyntax:               true,
	celengine.CategoryUnknownVariable:      true,
	celengine.CategoryUnknownFunction:      true,
	celengine.CategoryResultType:           true,
	celengine.CategoryRegexLiteralRequired: true,
	ruleengine.ReasonEmptyConsumer:         true,
	ruleengine.ReasonConsumerNotRegistered: true,
	ruleengine.ReasonDialectNotAllowed:     true,
	ruleengine.ReasonIONotAllowed:          true,
	ruleengine.ReasonUnknownDialect:        true,
	MatchReasonBudgetExhausted:             true,
	MatchReasonCompileBudgetExhausted:      true,
	MatchReasonCorruptRules:                true,
	MatchReasonUncertain:                   true,
	MatchReasonEvalFailed:                  true,
	MatchReasonCompileError:                true,
	MatchReasonUnsupportedDialect:          true,
	MatchReasonNotEvaluated:                true,
	reasonUninitializedProgram:             true,
	reasonInvalidCompiledProgram:           true,
	reasonSystemOneAbstain:                 true,
	reasonSystemOneAbstained:               true,
	reasonSystemOneTie:                     true,
	reasonSystemOneBelowThreshold:          true,
	reasonSystemOneNoEligibleInstance:      true,
	reasonSystemOneCapacity:                true,
	reasonSystemOneCircuitOpen:             true,
	reasonSystemOneUnavailable:             true,
	reasonSystemOneInputTooLarge:           true,
	reasonSystemOneAuth:                    true,
	reasonSystemOneEgressRefused:           true,
	reasonSystemOneMalformedResponse:       true,
	reasonSystemOneProviderRefused:         true,
	reasonSystemOneContentBlocked:          true,
	reasonSystemOneModelMismatch:           true,
	reasonSystemOneThresholdUnval:          true,
	reasonSystemOneProviderError:           true,
	reasonSystemOneProviderUnavailable:     true,
	reasonSystemOneRateLimited:             true,
	reasonSystemOneUnsupported:             true,
	reasonSystemOneInvalidRequest:          true,
	reasonSystemOneInternal:                true,
	reasonSystemOneDialectDisabled:         true,
}

func sanitizeMatchReason(code, fallback string) string {
	if allowedMatchReasons[code] {
		return code
	}
	return fallback
}

// SafeDialectName validates that d matches ^[a-z][a-z0-9_]*$ within
// MaxRuleDialectBytes (32B), returning "unknown" otherwise so corrupt stored
// dialect strings never overflow columns or metric cardinality.
func SafeDialectName(d string) string {
	d = strings.TrimSpace(d)
	if len(d) == 0 || len(d) > MaxRuleDialectBytes {
		return "unknown"
	}
	for i := 0; i < len(d); i++ {
		b := d[i]
		if i == 0 {
			if b < 'a' || b > 'z' {
				return "unknown"
			}
			continue
		}
		if (b < 'a' || b > 'z') && (b < '0' || b > '9') && b != '_' {
			return "unknown"
		}
	}
	return d
}

// RuleTraceElement records the content-free evaluation outcome of a single
// match_rules element (§5).
type RuleTraceElement struct {
	Index          int            `json:"i"`
	Dialect        string         `json:"dialect"`
	Class          string         `json:"class"`
	Reason         string         `json:"reason,omitempty"`
	DurationMs     int64          `json:"duration_ms"`
	Provenance     string         `json:"provenance,omitempty"`
	ProvenanceData map[string]any `json:"-"`
	Elapsed        time.Duration  `json:"-"`
}

// MarshalJSON serializes RuleTraceElement, emitting ProvenanceData as a JSON
// object under "provenance" when present and otherwise preserving legacy string
// Provenance for exact byte parity with Stage 1 traces.
func (e RuleTraceElement) MarshalJSON() ([]byte, error) {
	type wire struct {
		Index      int    `json:"i"`
		Dialect    string `json:"dialect"`
		Class      string `json:"class"`
		Reason     string `json:"reason,omitempty"`
		DurationMs int64  `json:"duration_ms"`
		Provenance any    `json:"provenance,omitempty"`
	}
	w := wire{
		Index:      e.Index,
		Dialect:    e.Dialect,
		Class:      e.Class,
		Reason:     e.Reason,
		DurationMs: e.DurationMs,
	}
	if len(e.ProvenanceData) > 0 {
		w.Provenance = e.ProvenanceData
	} else if e.Provenance != "" {
		w.Provenance = e.Provenance
	}
	return json.Marshal(w)
}

// UnmarshalJSON decodes RuleTraceElement, accepting either a legacy string
// "provenance" or a structured JSON object "provenance".
func (e *RuleTraceElement) UnmarshalJSON(data []byte) error {
	type wire struct {
		Index      int             `json:"i"`
		Dialect    string          `json:"dialect"`
		Class      string          `json:"class"`
		Reason     string          `json:"reason,omitempty"`
		DurationMs int64           `json:"duration_ms"`
		Provenance json.RawMessage `json:"provenance,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	e.Index = w.Index
	e.Dialect = w.Dialect
	e.Class = w.Class
	e.Reason = w.Reason
	e.DurationMs = w.DurationMs
	e.Provenance = ""
	e.ProvenanceData = nil
	if trimmed := bytes.TrimSpace(w.Provenance); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		switch trimmed[0] {
		case '"':
			if err := json.Unmarshal(trimmed, &e.Provenance); err != nil {
				return err
			}
		case '{':
			if err := json.Unmarshal(trimmed, &e.ProvenanceData); err != nil {
				return err
			}
		}
	}
	return nil
}

// RuleTrace records the content-free per-element trace and unexecuted element
// indices for a MatchAll evaluation (§5, §9b).
type RuleTrace struct {
	Elements          []RuleTraceElement `json:"elements"`
	Unexecuted        []int              `json:"unexecuted,omitempty"`
	BudgetRemainingMs *int64             `json:"budget_remaining_ms,omitempty"`
}

func sanitizeTraceProvenance(s string) string {
	if s == "" {
		return ""
	}
	const maxProvenanceBytes = 256
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxProvenanceBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// EncodeRuleTrace serializes trace to bounded content-free JSON (<= 4 KiB, §5).
// Returns "" when trace carries no elements, unexecuted indices, or budget metadata.
func EncodeRuleTrace(trace RuleTrace) string {
	if len(trace.Elements) == 0 && len(trace.Unexecuted) == 0 && trace.BudgetRemainingMs == nil {
		return ""
	}
	work := RuleTrace{
		Elements:          make([]RuleTraceElement, len(trace.Elements)),
		Unexecuted:        append([]int(nil), trace.Unexecuted...),
		BudgetRemainingMs: trace.BudgetRemainingMs,
	}
	for i, el := range trace.Elements {
		el.Dialect = SafeDialectName(el.Dialect)
		el.Provenance = sanitizeTraceProvenance(el.Provenance)
		if len(el.ProvenanceData) > 0 {
			cp := make(map[string]any, len(el.ProvenanceData))
			maps.Copy(cp, el.ProvenanceData)
			el.ProvenanceData = cp
		}
		if el.Reason != "" && !allowedMatchReasons[el.Reason] {
			if el.Class == MatchClassUncertain {
				el.Reason = MatchReasonUncertain
			} else {
				el.Reason = MatchReasonEvalFailed
			}
		}
		work.Elements[i] = el
	}
	if raw, err := json.Marshal(work); err == nil && len(raw) <= MaxRuleTraceBytes {
		return string(raw)
	}
	for i := range work.Elements {
		work.Elements[i].Provenance = ""
		work.Elements[i].ProvenanceData = nil
		if raw, err := json.Marshal(work); err == nil && len(raw) <= MaxRuleTraceBytes {
			return string(raw)
		}
	}
	for len(work.Elements) > 1 {
		work.Elements = work.Elements[1:]
		if raw, err := json.Marshal(work); err == nil && len(raw) <= MaxRuleTraceBytes {
			return string(raw)
		}
	}
	return `{"elements":[]}`
}

// MatchResult describes the outcome of evaluating an ordered match-rule list
// with short-circuit AND semantics (§3.1).
type MatchResult struct {
	Matched bool
	Through int    // elements evaluated (1-based index of the deciding element; == len(rules) on a full match)
	Dialect string // dialect of the deciding element
	Class   string // "matched" | "false" | "uncertain" | "failed" | "budget"
	Reason  string // closed content-free reason token (empty on matched/false)
}

// Generic history reasons recorded on skipped trigger fires (§6.3, §7.0a, §7.2).
const (
	SkipReasonEvalFailed             = "rule evaluation failed"
	SkipReasonRuleUncertain          = "rule uncertain"
	SkipReasonNoLongerCompiles       = "rule no longer compiles"
	SkipReasonBudgetExhausted        = "rule budget exhausted"
	SkipReasonCompileBudgetExhausted = "rule compile budget exhausted"
)

// ErrCompileBudgetExhausted is returned when a cache-miss rule compilation is
// skipped because the per-event compile budget is already exhausted (SEC-3b2-01).
var ErrCompileBudgetExhausted = errors.New("triggerrule: rule compile budget exhausted")

// ErrCorruptMatchRules is the sentinel error returned when a stored trigger's
// match_rules column cannot be parsed as a JSON rule array or violates stored
// size/count bounds. Normalization fails closed with this error (never
// degrading to an empty Types-only rule list), and SkipReason maps it to
// SkipReasonEvalFailed ("rule evaluation failed") for 3b-2 dispatch history
// recording.
var ErrCorruptMatchRules = errors.New("triggerrule: stored match_rules is corrupt")

type corruptRuleSizeError struct {
	detail string
}

func (e *corruptRuleSizeError) Error() string { return ErrCorruptMatchRules.Error() + ": " + e.detail }
func (e *corruptRuleSizeError) Unwrap() error { return ErrCorruptMatchRules }

// Rule pairs a dialect tag (empty defaults to "cel") with a rule expression.
type Rule struct {
	Dialect string
	Expr    string
}

func (r Rule) normalizedDialect() string {
	d := strings.TrimSpace(r.Dialect)
	if d == "" {
		return ruleengine.DialectCEL
	}
	return d
}

// Env returns the load-bearing trigger CEL Environment (Version 3, R4-1 + A1 + A2):
// `event` is declared as the typed object `trigger.Event` reusing
// rulefacts.TypeSet(ScopeTriggerChat) verbatim, while `trigger` remains map(string, dyn).
func Env() celengine.Environment {
	types := append([]celengine.ObjectTypeDecl(nil), rulefacts.TypeSet(rulefacts.ScopeTriggerChat)...)
	types = append(types, celengine.ObjectTypeDecl{
		Name: EventObjectTypeName,
		Fields: map[string]celengine.Type{
			"id":          celengine.String(),
			"type":        celengine.String(),
			"subject":     celengine.String(),
			"occurred_at": celengine.Timestamp(),
			"received_at": celengine.Timestamp(),
			"source":      celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "EventSource")),
			"attributes":  celengine.Map(celengine.String(), celengine.String()),
			"lists":       celengine.Map(celengine.String(), celengine.List(celengine.String())),
			"payload":     celengine.Map(celengine.String(), celengine.Dyn()),
			"message":     celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "Message")),
			"actor":       celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "End")),
			"target":      celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "End")),
		},
	})
	slices.SortFunc(types, func(a, b celengine.ObjectTypeDecl) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return celengine.Environment{
		Name:    EnvironmentName,
		Version: EnvironmentVersion,
		Types:   types,
		Variables: []celengine.Variable{
			{Name: "event", Type: celengine.Object(EventObjectTypeName)},
			{Name: "trigger", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
}

// AgentEnv returns the agent_lifecycle trigger CEL Environment (Version 1,
// ptone/scion#11882): `event` is declared as `trigger_agent.Event`, which is a
// strict superset of `trigger.Event` v3 carrying every v3 field verbatim plus
// `agent` (trigger_agent.Agent) and `cause` (trigger_agent.Cause) derived from
// rulefacts.TypeSet(ScopeTriggerAgent).
func AgentEnv() celengine.Environment {
	base := Env()
	var baseEventFields map[string]celengine.Type
	types := make([]celengine.ObjectTypeDecl, 0, len(base.Types)+len(rulefacts.TypeSet(rulefacts.ScopeTriggerAgent)))
	for _, td := range base.Types {
		if td.Name == EventObjectTypeName {
			baseEventFields = td.Fields
			continue
		}
		types = append(types, td)
	}
	types = append(types, rulefacts.TypeSet(rulefacts.ScopeTriggerAgent)...)

	agentEventFields := make(map[string]celengine.Type, len(baseEventFields)+2)
	maps.Copy(agentEventFields, baseEventFields)
	agentEventFields["agent"] = celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerAgent, "Agent"))
	agentEventFields["cause"] = celengine.Object(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerAgent, "Cause"))

	types = append(types, celengine.ObjectTypeDecl{
		Name:   AgentEventObjectTypeName,
		Fields: agentEventFields,
	})
	slices.SortFunc(types, func(a, b celengine.ObjectTypeDecl) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return celengine.Environment{
		Name:    AgentEnvironmentName,
		Version: AgentEnvironmentVersion,
		Types:   types,
		Variables: []celengine.Variable{
			{Name: "event", Type: celengine.Object(AgentEventObjectTypeName)},
			{Name: "trigger", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
}

// Stage1Limits returns the Stage 1 CEL engine ceiling Limits for triggers.
func Stage1Limits() celengine.Limits {
	return celengine.DefaultLimits()
}

// Stage1CacheConfig returns the Stage 1 compiled-program cache configuration
// for triggers, including per-project residency bounds (3a security F1/F2,
// ptone/scion#8030).
func Stage1CacheConfig() celengine.CacheConfig {
	return celengine.CacheConfig{
		MaxEntries:         Stage1CacheMaxEntries,
		MaxBytes:           Stage1CacheMaxBytes,
		MaxPerProject:      Stage1CacheMaxPerProject,
		MaxBytesPerProject: Stage1CacheMaxBytesPerProject,
	}
}

// Rules evaluates and validates trigger match and subject rules over a shared
// *ruleengine.Engine. It holds no cel.Env or program cache of its own.
type Rules struct {
	engine *ruleengine.Engine
}

// Engine aliases Rules for callers referencing *triggerrule.Engine (§11).
type Engine = Rules

// New wraps a shared *ruleengine.Engine. The CEL dialect (with the "trigger"
// environment registered when backed by *ruleengine.CELDialect) must be
// permitted for ConsumerName ("trigger") on engine.
func New(engine *ruleengine.Engine) (*Rules, error) {
	if engine == nil {
		return nil, errors.New("triggerrule: nil ruleengine.Engine")
	}
	d, err := engine.DialectFor(ConsumerName, ruleengine.DialectCEL)
	if err != nil {
		return nil, fmt.Errorf("triggerrule: engine does not support dialect %q for consumer %q: %w", ruleengine.DialectCEL, ConsumerName, err)
	}
	if cd, isCEL := d.(*ruleengine.CELDialect); isCEL {
		if _, hasEnv := cd.CELEngine(EnvironmentName); !hasEnv {
			return nil, fmt.Errorf("triggerrule: CEL dialect is missing environment %q", EnvironmentName)
		}
	}
	return &Rules{engine: engine}, nil
}

// NewDefault builds a standalone *Rules backed by a new *ruleengine.Engine with
// the Stage 1 CEL dialect registered over Env() and AgentEnv(), Stage1Limits(),
// and Stage1CacheConfig().
func NewDefault() (*Rules, error) {
	celEng, err := celengine.New(Env(), Stage1Limits(), Stage1CacheConfig())
	if err != nil {
		return nil, err
	}
	agentCELEng, err := celengine.New(AgentEnv(), Stage1Limits(), Stage1CacheConfig())
	if err != nil {
		return nil, err
	}
	celDialect, err := ruleengine.NewCELDialect(celEng, agentCELEng)
	if err != nil {
		return nil, err
	}
	re := ruleengine.NewEngine()
	if err := re.Register(celDialect); err != nil {
		return nil, err
	}
	if err := re.AllowConsumerDialects(ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)); err != nil {
		return nil, err
	}
	return New(re)
}

// CompileOption configures authoring-time compile and lint calls on *Rules.
type CompileOption func(*compileConfig)

type compileConfig struct {
	sourceKind string
}

// WithCompileSourceKind selects the scoped environment for sourceKind when
// compiling trigger rules: non-CEL rules compile against
// EnvironmentNameForSourceKind(sourceKind) (for example System One elements on
// chat triggers compile against ChatEnvironmentName "trigger_chat" and on
// agent_lifecycle triggers against AgentEnvironmentName "trigger_agent"); CEL
// rules compile against AgentEnvironmentName ("trigger_agent") for
// agent_lifecycle triggers and EnvironmentName ("trigger") otherwise.
func WithCompileSourceKind(sourceKind string) CompileOption {
	return func(c *compileConfig) {
		c.sourceKind = sourceKind
	}
}

func applyCompileOpts(opts []CompileOption) compileConfig {
	var cfg compileConfig
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}

// EnvironmentNameForSourceKind returns the scoped trigger environment name for
// sourceKind: ChatEnvironmentName ("trigger_chat") for chat triggers,
// AgentEnvironmentName ("trigger_agent") for agent_lifecycle triggers, and
// EnvironmentName ("trigger") otherwise.
func EnvironmentNameForSourceKind(sourceKind string) string {
	switch strings.TrimSpace(sourceKind) {
	case SourceKindChat:
		return ChatEnvironmentName
	case SourceKindAgentLifecycle:
		return AgentEnvironmentName
	default:
		return EnvironmentName
	}
}

func formatScopeForSourceKind(sourceKind string) rulefacts.Scope {
	if strings.TrimSpace(sourceKind) == SourceKindAgentLifecycle {
		return rulefacts.ScopeTriggerAgent
	}
	return rulefacts.ScopeTriggerChat
}

func envRefFor(dialect, sourceKind string, maxRuleBytes int) ruleengine.EnvironmentRef {
	envName := EnvironmentName
	if dialect != ruleengine.DialectCEL {
		envName = EnvironmentNameForSourceKind(sourceKind)
	} else if strings.TrimSpace(sourceKind) == SourceKindAgentLifecycle {
		envName = AgentEnvironmentName
	}
	return ruleengine.EnvironmentRef{
		Consumer:     ConsumerName,
		Name:         envName,
		MaxRuleBytes: maxRuleBytes,
	}
}

func envVersionForName(envName string) int {
	if envName == AgentEnvironmentName {
		return AgentEnvironmentVersion
	}
	return EnvironmentVersion
}

func matchChainElementSource(
	rawDialect string,
	sourceKind string,
	scope celengine.CacheScope,
	expr string,
	compileTracker *ruleengine.BudgetTracker,
	onMiss func(string),
) *ruleengine.ChainElementSource {
	envRef := matchEnvRefFor(rawDialect, sourceKind)
	return &ruleengine.ChainElementSource{
		Expr:          expr,
		Scope:         scope,
		Kind:          ruleengine.KindFilter,
		EnvRef:        envRef,
		EnvVersion:    envVersionForName(envRef.Name),
		CompileBudget: compileTracker,
		OnCompileMiss: onMiss,
	}
}

func matchEnvRefFor(dialect, sourceKind string) ruleengine.EnvironmentRef {
	return envRefFor(dialect, sourceKind, MaxMatchRuleBytes)
}

func subjectEnvRefFor(dialect, sourceKind string) ruleengine.EnvironmentRef {
	return envRefFor(dialect, sourceKind, MaxSubjectRuleBytes)
}

// CompileMatch validates rule for the trigger match slot (<= 4096 bytes, bool).
// An empty Expr with a supported dialect is valid (unconditional match).
func (r *Rules) CompileMatch(ctx context.Context, rule Rule, opts ...CompileOption) error {
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return err
	}
	if rule.Expr == "" {
		return nil
	}
	cfg := applyCompileOpts(opts)
	_, err := r.engine.Compile(ctx, dialect, rule.Expr, ruleengine.KindFilter, matchEnvRefFor(dialect, cfg.sourceKind))
	if err != nil && dialect == ruleengine.DialectCEL {
		return rulefacts.FormatCompileError(formatScopeForSourceKind(cfg.sourceKind), err)
	}
	return err
}

// CompileSubject validates rule for the trigger subject slot (<= 1024 bytes, string).
// An empty Expr with a supported dialect is valid (Subject returns ("", nil) and
// DeriveSubject substitutes the fallback event.subject).
func (r *Rules) CompileSubject(ctx context.Context, rule Rule, opts ...CompileOption) error {
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return err
	}
	if rule.Expr == "" {
		return nil
	}
	cfg := applyCompileOpts(opts)
	_, err := r.engine.Compile(ctx, dialect, rule.Expr, ruleengine.KindSubject, subjectEnvRefFor(dialect, cfg.sourceKind))
	if err != nil && dialect == ruleengine.DialectCEL {
		return rulefacts.FormatCompileError(formatScopeForSourceKind(cfg.sourceKind), err)
	}
	return err
}

// LintMatch runs non-blocking advisory lint checks (such as dyn() erasure on
// declared object types, ptone/scion#10022) against a match rule. It returns
// compile errors only if the rule itself fails to compile; advisory findings
// are returned in the warnings slice and never as an error.
func (r *Rules) LintMatch(ctx context.Context, rule Rule, opts ...CompileOption) ([]celengine.LintWarning, error) {
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return nil, err
	}
	if rule.Expr == "" || dialect != ruleengine.DialectCEL {
		return nil, nil
	}
	cfg := applyCompileOpts(opts)
	compiled, err := r.engine.Compile(ctx, dialect, rule.Expr, ruleengine.KindFilter, matchEnvRefFor(dialect, cfg.sourceKind))
	if err != nil {
		return nil, rulefacts.FormatCompileError(formatScopeForSourceKind(cfg.sourceKind), err)
	}
	prog, ok := compiled.Rep().(celengine.Program)
	if !ok {
		return nil, nil
	}
	return prog.LintDynOnDeclaredObject(), nil
}

// LintSubject runs non-blocking advisory lint checks against a subject rule.
// Advisory findings are returned in the warnings slice and never as an error.
func (r *Rules) LintSubject(ctx context.Context, rule Rule, opts ...CompileOption) ([]celengine.LintWarning, error) {
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return nil, err
	}
	if rule.Expr == "" || dialect != ruleengine.DialectCEL {
		return nil, nil
	}
	cfg := applyCompileOpts(opts)
	compiled, err := r.engine.Compile(ctx, dialect, rule.Expr, ruleengine.KindSubject, subjectEnvRefFor(dialect, cfg.sourceKind))
	if err != nil {
		return nil, rulefacts.FormatCompileError(formatScopeForSourceKind(cfg.sourceKind), err)
	}
	prog, ok := compiled.Rep().(celengine.Program)
	if !ok {
		return nil, nil
	}
	return prog.LintDynOnDeclaredObject(), nil
}

// Invalidate removes cached compiled programs for scope in dialect across the
// generic, chat-scoped, and agent_lifecycle-scoped trigger environments.
func (r *Rules) Invalidate(dialect string, scope celengine.CacheScope) {
	if scope.Consumer == "" {
		scope.Consumer = ConsumerName
	}
	r.engine.Invalidate(dialect, EnvironmentName, scope)
	r.engine.Invalidate(dialect, ChatEnvironmentName, scope)
	r.engine.Invalidate(dialect, AgentEnvironmentName, scope)
}

// IsRegisteredDialect reports whether dialect is registered on the underlying
// ruleengine.Engine, allowing metrics callers to restrict dialect labels to the
// finite server-registered dialect set.
func (r *Rules) IsRegisteredDialect(dialect string) bool {
	if r == nil || r.engine == nil {
		return false
	}
	return slices.Contains(r.engine.Dialects(), strings.TrimSpace(dialect))
}

// Activation holds the pre-parsed typed event object so multiple candidate
// trigger rules share one JSON parse per event (§6.3, F5; R4-1 env v3).
type Activation struct {
	eventID    string
	projectID  string
	sourceKind string
	eventObj   *rulefacts.Object
	trigMap    map[string]any
}

// NewEventActivation parses ev.Payload once (when non-empty valid JSON) and
// constructs a base Activation carrying a typed trigger.Event object that can
// be rebound per candidate trigger via WithTrigger. Per §7.1, if ev.Payload is
// empty or is not valid JSON, event.payload is omitted from the activation so
// has(event.payload) is false. When ev.FactsJSON is populated (for chat
// events), the stored ProjectObjects(trigger_chat) snapshot is hydrated into
// typed trigger_chat.{Message,End} objects on event.{message,actor,target}.
func NewEventActivation(ev hubfire.FireEvent) (Activation, error) {
	if len(ev.Payload) > MaxPayloadBytes {
		return Activation{}, fmt.Errorf("triggerrule: payload length %d exceeds maximum %d bytes", len(ev.Payload), MaxPayloadBytes)
	}

	attrs := make(map[string]string, len(ev.Attributes))
	maps.Copy(attrs, ev.Attributes)

	lists := make(map[string][]string, len(ev.Lists))
	for k, vals := range ev.Lists {
		cp := make([]string, len(vals))
		copy(cp, vals)
		lists[k] = cp
	}

	sourceFields := map[string]any{
		"kind": ev.SourceKind,
		"id":   ev.SourceID,
	}
	if name := strings.TrimSpace(attrs["endpoint_name"]); name != "" {
		sourceFields["name"] = name
	}
	sourceObj := rulefacts.NewObject(rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "EventSource"), sourceFields)

	eventFields := map[string]any{
		"id":          ev.ID,
		"type":        ev.Type,
		"source":      sourceObj,
		"subject":     ev.Subject,
		"occurred_at": ev.OccurredAt.UTC(),
		"received_at": ev.ReceivedAt.UTC(),
		"attributes":  attrs,
		"lists":       lists,
	}

	if trimmed := bytes.TrimSpace(ev.Payload); len(trimmed) > 0 {
		if parsedPayload, err := parseJSONPayload(trimmed); err == nil {
			if m, ok := parsedPayload.(map[string]any); ok {
				eventFields["payload"] = m
			}
		}
	}

	if len(ev.FactsJSON) > 0 {
		snapshotObjs, err := rulefacts.UnmarshalTriggerChatSnapshot(ev.FactsJSON, ev.MaxFactsBytes)
		if err != nil {
			return Activation{}, fmt.Errorf("triggerrule: invalid chat facts snapshot: %w", err)
		}
		for k, obj := range snapshotObjs {
			eventFields[k] = obj
		}
	}

	eventTypeName := EventObjectTypeName
	if strings.TrimSpace(ev.SourceKind) == SourceKindAgentLifecycle {
		agentObj, causeObj := rulefacts.HydrateTriggerAgentObjects(attrs)
		eventFields["agent"] = agentObj
		eventFields["cause"] = causeObj
		eventTypeName = AgentEventObjectTypeName
	}

	var tr hubfire.FireTriggerRef
	if ev.Trigger != nil {
		tr = *ev.Trigger
	}
	return Activation{
		eventID:    ev.ID,
		projectID:  ev.ProjectID,
		sourceKind: ev.SourceKind,
		eventObj:   rulefacts.NewObject(eventTypeName, eventFields),
	}.WithTrigger(tr), nil
}

// NewActivation parses ev.Payload once and binds trigger metadata tr. To reuse
// the parsed payload across multiple candidate triggers on the same event, call
// act.WithTrigger(nextTrigger).
func NewActivation(ev hubfire.FireEvent, tr hubfire.FireTriggerRef) (Activation, error) {
	base, err := NewEventActivation(ev)
	if err != nil {
		return Activation{}, err
	}
	return base.WithTrigger(tr), nil
}

// WithTrigger returns a shallow copy of a sharing the already-parsed event
// object while binding trigger.{id, name, project_id} to tr.
func (a Activation) WithTrigger(tr hubfire.FireTriggerRef) Activation {
	return Activation{
		eventID:    a.eventID,
		projectID:  a.projectID,
		sourceKind: a.sourceKind,
		eventObj:   a.eventObj,
		trigMap: map[string]any{
			"id":         tr.ID,
			"name":       tr.Name,
			"project_id": a.projectID,
		},
	}
}

func (a Activation) toMap() map[string]any {
	return map[string]any{
		"event":   a.eventObj,
		"trigger": a.trigMap,
	}
}

func parseJSONPayload(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return normalizeJSONNumbers(val)
}

func normalizeJSONNumbers(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := x.Int64(); err == nil {
				return i, nil
			}
		}
		f, err := x.Float64()
		if err != nil {
			return nil, err
		}
		return f, nil
	case map[string]any:
		for k, elem := range x {
			nv, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			x[k] = nv
		}
		return x, nil
	case []any:
		for i, elem := range x {
			nv, err := normalizeJSONNumbers(elem)
			if err != nil {
				return nil, err
			}
			x[i] = nv
		}
		return x, nil
	default:
		return v, nil
	}
}

// EvalOption configures per-call options on Match, Subject, and DeriveSubject.
type EvalOption func(*evalConfig)

type evalConfig struct {
	tracker         *ruleengine.BudgetTracker
	compileTracker  *ruleengine.BudgetTracker
	onCompileMiss   func(dialect string)
	payload         any
	evalCompileCtx  func(context.Context) context.Context
	errorProvenance func(error) map[string]any
	sourceKind      string
	dryRun          bool
	now             func() time.Time
}

// WithEvalSourceKind overrides the source kind used to select the content
// environment for non-CEL rules during evaluation (defaulting to the
// Activation's event source kind when unset).
func WithEvalSourceKind(sourceKind string) EvalOption {
	return func(c *evalConfig) {
		c.sourceKind = sourceKind
	}
}

func effectiveSourceKind(cfg evalConfig, act Activation) string {
	if strings.TrimSpace(cfg.sourceKind) != "" {
		return cfg.sourceKind
	}
	return act.sourceKind
}

// WithNow injects a clock for rule evaluation and budget accounting. When nil,
// time.Now is used.
func WithNow(fn func() time.Time) EvalOption {
	return func(c *evalConfig) {
		c.now = fn
	}
}

// WithPayload attaches a typed dialect payload (for example a systemone.Request
// carrying the trigger-authorized ProjectID and bounded event Input) to
// ruleengine.Input.Payload for I/O dialects evaluated inside MatchAllWithTrace.
func WithPayload(payload any) EvalOption {
	return func(c *evalConfig) {
		c.payload = payload
	}
}

// WithEvalCompileContext supplies a context wrapper used when compiling I/O
// dialect elements during MatchAllWithTrace (for example systemone.WithEvalCompile
// so live instance/allowlist checks execute during EvaluatePending with full
// provenance rather than failing inside Compile).
func WithEvalCompileContext(fn func(context.Context) context.Context) EvalOption {
	return func(c *evalConfig) {
		c.evalCompileCtx = fn
	}
}

// WithErrorProvenance supplies an optional extractor that recovers compact,
// content-free structured provenance from dialect evaluation errors (for
// example systemone.EvaluationFrom -> CompactRuleTraceProvenance).
func WithErrorProvenance(fn func(error) map[string]any) EvalOption {
	return func(c *evalConfig) {
		c.errorProvenance = fn
	}
}

// WithDryRun evaluates match rules in dry-run mode: foreign/IO dialects (such
// as system_one or any dialect declaring PerformsIO) are never compiled or
// invoked; if reached after earlier elements pass, evaluation stops with
// MatchClassNotEvaluated ("not_evaluated") and marks remaining elements
// unexecuted.
func WithDryRun() EvalOption {
	return func(c *evalConfig) {
		c.dryRun = true
	}
}

// WithBudget attaches an aggregate per-event BudgetTracker (see NewEventBudget).
func WithBudget(tracker *ruleengine.BudgetTracker) EvalOption {
	return func(c *evalConfig) {
		c.tracker = tracker
	}
}

// WithCompileBudget attaches a separate per-event compile BudgetTracker charged
// only on cache misses, never on cache hits and never shared with the eval
// budget (SEC-3b2-01, F2).
func WithCompileBudget(tracker *ruleengine.BudgetTracker) EvalOption {
	return func(c *evalConfig) {
		c.compileTracker = tracker
	}
}

// WithCompileMissObserver invokes fn with the sanitized dialect name whenever
// a cache miss triggers compilation (3b-2 C2).
func WithCompileMissObserver(fn func(dialect string)) EvalOption {
	return func(c *evalConfig) {
		c.onCompileMiss = fn
	}
}

// NewEventBudget creates a 1s aggregate per-event rule budget tracker (§6.3, F5).
func NewEventBudget() *ruleengine.BudgetTracker {
	return ruleengine.NewBudgetTracker(EventRuleBudget)
}

// NewEventCompileBudget creates a 1s per-event rule compile budget tracker (SEC-3b2-01).
func NewEventCompileBudget() *ruleengine.BudgetTracker {
	return ruleengine.NewBudgetTracker(EventCompileBudget)
}

func (r *Rules) cachedCompileWithBudget(
	ctx context.Context,
	dialect string,
	scope celengine.CacheScope,
	expr string,
	kind ruleengine.Kind,
	env ruleengine.EnvironmentRef,
	cfg evalConfig,
) (ruleengine.Compiled, error) {
	var beforeCompile func() error
	if cfg.compileTracker != nil {
		beforeCompile = func() error {
			if cfg.compileTracker.Exhausted() {
				return ErrCompileBudgetExhausted
			}
			return nil
		}
	}
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	compileStart := nowFn()
	compiled, hit, err := r.engine.CachedCompileWithGate(ctx, dialect, scope, expr, kind, env, beforeCompile)
	if !hit && err != ErrCompileBudgetExhausted {
		if cfg.compileTracker != nil {
			cfg.compileTracker.Charge(max(nowFn().Sub(compileStart), time.Duration(0)))
		}
		if cfg.onCompileMiss != nil {
			cfg.onCompileMiss(SafeDialectName(dialect))
		}
	}
	return compiled, err
}

func applyEvalOpts(opts []EvalOption) evalConfig {
	var cfg evalConfig
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}

func normalizeTriggerScope(scope celengine.CacheScope, projectID string) celengine.CacheScope {
	if scope.Consumer == "" {
		scope.Consumer = ConsumerName
	}
	if scope.ProjectID == "" && scope.ID != "" && projectID != "" {
		scope.ProjectID = projectID
	}
	return scope
}

// Match evaluates rule for the trigger filter slot using the engine's program
// cache. An empty rule.Expr returns (true, nil). Compile time on a cache miss
// is never charged to the shared per-event BudgetTracker (O2 / 3a F2).
func (r *Rules) Match(ctx context.Context, scope celengine.CacheScope, rule Rule, act Activation, opts ...EvalOption) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, &ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: err}
		}
	}
	cfg := applyEvalOpts(opts)
	if cfg.tracker != nil && cfg.tracker.Exhausted() {
		return false, ruleengine.ErrBudgetExhausted
	}
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return false, err
	}
	if rule.Expr == "" {
		return true, nil
	}
	scope = normalizeTriggerScope(scope, act.projectID)

	compiled, err := r.cachedCompileWithBudget(ctx, dialect, scope, rule.Expr, ruleengine.KindFilter, matchEnvRefFor(dialect, effectiveSourceKind(cfg, act)), cfg)
	if err != nil {
		return false, err
	}

	dec, err := r.engine.Evaluate(ctx, compiled, ruleengine.Input{Activation: act.toMap()}, ruleengine.Budget{
		Tracker: cfg.tracker,
		Now:     cfg.now,
	})
	if err != nil {
		return false, err
	}
	return dec.Bool, nil
}

// MatchAll evaluates rules in strict author order with short-circuit AND
// semantics (§3.1). See MatchAllWithTrace for per-element trace output.
func (r *Rules) MatchAll(
	ctx context.Context,
	scope celengine.CacheScope,
	rules []Rule,
	act Activation,
	opts ...EvalOption,
) (MatchResult, error) {
	res, _, err := r.MatchAllWithTrace(ctx, scope, rules, act, opts...)
	return res, err
}

func unexecutedIndices(after, total int) []int {
	if after >= total {
		return nil
	}
	out := make([]int, 0, total-after)
	for k := after + 1; k <= total; k++ {
		out = append(out, k)
	}
	return out
}

func budgetRemainingMsPtr(tracker *ruleengine.BudgetTracker) *int64 {
	if tracker == nil {
		return nil
	}
	ms := tracker.Remaining().Milliseconds()
	if ms < 0 {
		ms = 0
	}
	return &ms
}

type storedMatchRuleJSON struct {
	Dialect string `json:"dialect"`
	Expr    string `json:"expr"`
}

func encodedMatchRulesLength(rules []Rule) int {
	if len(rules) == 0 {
		return 2
	}
	rawBytes := 0
	for _, r := range rules {
		rawBytes += len(r.normalizedDialect()) + len(r.Expr)
	}
	// In encoding/json, each byte expands to at most 6 bytes (\uXXXX) plus 25
	// structural bytes per element and '['. Skip allocating when worst-case
	// escaping cannot exceed MaxMatchRulesJSONBytes.
	if 1+25*len(rules)+6*rawBytes <= MaxMatchRulesJSONBytes {
		return 1 + 25*len(rules) + rawBytes
	}
	wire := make([]storedMatchRuleJSON, len(rules))
	for i, r := range rules {
		wire[i] = storedMatchRuleJSON{
			Dialect: r.normalizedDialect(),
			Expr:    r.Expr,
		}
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return MaxMatchRulesJSONBytes + 1
	}
	return len(raw)
}

// MatchAllWithTrace evaluates rules in strict author order with short-circuit
// AND semantics (§3.1, §5), returning both the summary MatchResult and the
// content-free per-element RuleTrace.
//
// Implemented as the trigger adapter over pkg/ruleengine's shared ChainRun
// primitive (shared-rule-chain-design v1 §3.8, Amendment A1 §3/P8): both Inline
// and IO domains share the caller context and per-event BudgetTracker, using
// DefaultANDPolicy, NoopEnricher, and no reserved names, with explicit class
// mapping back to MatchResult and RuleTrace.
func (r *Rules) MatchAllWithTrace(
	ctx context.Context,
	scope celengine.CacheScope,
	rules []Rule,
	act Activation,
	opts ...EvalOption,
) (MatchResult, RuleTrace, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			fErr := &ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: err}
			dialect := ""
			through := 0
			if len(rules) > 0 {
				dialect = SafeDialectName(rules[0].normalizedDialect())
				through = 1
			}
			return MatchResult{
				Matched: false,
				Through: through,
				Dialect: dialect,
				Class:   MatchClassFailed,
				Reason:  celengine.ReasonCanceled,
			}, RuleTrace{}, fErr
		}
	}
	if len(rules) == 0 {
		return MatchResult{
			Matched: true,
			Through: 0,
			Class:   MatchClassMatched,
		}, RuleTrace{}, nil
	}

	cfg := applyEvalOpts(opts)

	// Evaluation-time list count and 16 KiB list-total caps (SEC-3b1rw-01, O3).
	if len(rules) > MaxMatchRules {
		dialect := SafeDialectName(rules[0].normalizedDialect())
		err := &corruptRuleSizeError{detail: fmt.Sprintf("rule list count %d exceeds maximum %d", len(rules), MaxMatchRules)}
		trace := RuleTrace{
			Elements: []RuleTraceElement{{
				Index:   1,
				Dialect: dialect,
				Class:   MatchClassFailed,
				Reason:  celengine.CategorySize,
			}},
			BudgetRemainingMs: budgetRemainingMsPtr(cfg.tracker),
		}
		return MatchResult{
			Matched: false,
			Through: 1,
			Dialect: dialect,
			Class:   MatchClassFailed,
			Reason:  celengine.CategorySize,
		}, trace, err
	}
	if encodedBytes := encodedMatchRulesLength(rules); encodedBytes > MaxMatchRulesJSONBytes {
		dialect := SafeDialectName(rules[0].normalizedDialect())
		err := &corruptRuleSizeError{detail: fmt.Sprintf("encoded rule list length %d exceeds maximum %d bytes", encodedBytes, MaxMatchRulesJSONBytes)}
		trace := RuleTrace{
			Elements: []RuleTraceElement{{
				Index:   1,
				Dialect: dialect,
				Class:   MatchClassFailed,
				Reason:  celengine.CategorySize,
			}},
			BudgetRemainingMs: budgetRemainingMsPtr(cfg.tracker),
		}
		return MatchResult{
			Matched: false,
			Through: 1,
			Dialect: dialect,
			Class:   MatchClassFailed,
			Reason:  celengine.CategorySize,
		}, trace, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	scope = normalizeTriggerScope(scope, act.projectID)
	input := ruleengine.Input{
		Activation: act.toMap(),
		Payload:    cfg.payload,
	}

	// Build the Chain for the valid prefix of rules. Any trigger-level defect
	// (empty expr, >MaxMatchRuleBytes, or un-admitted dialect) at index k stops
	// prefix construction so elements 0..k-1 still run in strict author order
	// through ChainRun and the defect at k is surfaced only if all earlier
	// elements pass (preserving exact short-circuit and trace parity).
	type prefixDefect struct {
		index        int
		dialect      string
		err          error
		notEvaluated bool
	}
	var defect *prefixDefect

	onMiss := func(d string) {
		if cfg.onCompileMiss != nil {
			cfg.onCompileMiss(SafeDialectName(d))
		}
	}

	elements := make([]ruleengine.ChainElement, 0, len(rules))
	for i, elem := range rules {
		through := i + 1
		rawDialect := elem.normalizedDialect()
		dialect := SafeDialectName(rawDialect)

		if strings.TrimSpace(elem.Expr) == "" {
			defect = &prefixDefect{index: through, dialect: dialect, err: ErrCorruptMatchRules}
			break
		}
		if len(elem.Expr) > MaxMatchRuleBytes {
			defect = &prefixDefect{
				index:   through,
				dialect: dialect,
				err:     &corruptRuleSizeError{detail: fmt.Sprintf("element %d length %d exceeds maximum %d", through, len(elem.Expr), MaxMatchRuleBytes)},
			}
			break
		}
		if cfg.dryRun && rawDialect == "system_one" {
			// Dry run never compiles or invokes System One elements (test-events-and-simulate-design §2, §3.1).
			defect = &prefixDefect{index: through, dialect: dialect, notEvaluated: true}
			break
		}
		d, err := r.engine.DialectFor(ConsumerName, rawDialect)
		if err != nil {
			defect = &prefixDefect{index: through, dialect: dialect, err: err}
			break
		}
		if d.Declares().PerformsIO {
			if cfg.dryRun {
				// Dry run never compiles or invokes IO/foreign dialects (test-events-and-simulate-design §3.1).
				defect = &prefixDefect{index: through, dialect: dialect, notEvaluated: true}
				break
			}
			// IO elements are pre-compiled in pure spec form (A1 §4 / P18) and
			// execute synchronously via EvaluatePending on reach. Live instance,
			// allowlist, enabled, and admission checks run in EvaluatePending.
			compileCtx := ctx
			if cfg.evalCompileCtx != nil {
				compileCtx = cfg.evalCompileCtx(ctx)
			}
			compiled, cErr := r.cachedCompileWithBudget(compileCtx, rawDialect, scope, elem.Expr, ruleengine.KindFilter, matchEnvRefFor(rawDialect, effectiveSourceKind(cfg, act)), cfg)
			if cErr != nil {
				defect = &prefixDefect{index: through, dialect: dialect, err: cErr}
				break
			}
			elements = append(elements, ruleengine.ChainElement{
				Index:    through,
				Dialect:  rawDialect,
				Kind:     ruleengine.KindFilter,
				Compiled: compiled,
			})
			continue
		}
		elements = append(elements, ruleengine.ChainElement{
			Index:   through,
			Dialect: rawDialect,
			Kind:    ruleengine.KindFilter,
			Source:  matchChainElementSource(rawDialect, effectiveSourceKind(cfg, act), scope, elem.Expr, cfg.compileTracker, onMiss),
		})
	}

	dom := ruleengine.Domain{
		Ctx:    ctx,
		Budget: ruleengine.Budget{Tracker: cfg.tracker, Now: cfg.now},
	}
	run, err := r.engine.NewChainRun(
		ruleengine.ChainDomains{Inline: dom, IO: dom},
		ruleengine.Chain{Elements: elements},
		input,
		ruleengine.ChainLimits{MaxElements: MaxMatchRules, MaxTraceBytes: MaxRuleTraceBytes},
		ruleengine.DefaultANDPolicy,
		ruleengine.NoopEnricher{},
		nil,
	)
	if err != nil {
		dialect := SafeDialectName(rules[0].normalizedDialect())
		cls, reason := classifyMatchError(err)
		trace := RuleTrace{
			Elements: []RuleTraceElement{{
				Index:   1,
				Dialect: dialect,
				Class:   cls,
				Reason:  reason,
			}},
			Unexecuted:        unexecutedIndices(1, len(rules)),
			BudgetRemainingMs: budgetRemainingMsPtr(cfg.tracker),
		}
		return MatchResult{
			Matched: false,
			Through: 1,
			Dialect: dialect,
			Class:   cls,
			Reason:  reason,
		}, trace, err
	}

	for {
		_, pend, done, nextErr := run.Next()
		if nextErr != nil {
			dialect := SafeDialectName(rules[0].normalizedDialect())
			cls, reason := classifyMatchError(nextErr)
			return MatchResult{
				Matched: false,
				Through: 1,
				Dialect: dialect,
				Class:   cls,
				Reason:  reason,
			}, RuleTrace{}, nextErr
		}
		if pend != nil {
			if evalErr := r.engine.EvaluatePending(pend); evalErr != nil {
				dialect := SafeDialectName(pend.Dialect())
				cls, reason := classifyMatchError(evalErr)
				return MatchResult{
					Matched: false,
					Through: pend.Index(),
					Dialect: dialect,
					Class:   cls,
					Reason:  reason,
				}, RuleTrace{}, evalErr
			}
			if _, resErr := run.Resume(); resErr != nil {
				dialect := SafeDialectName(pend.Dialect())
				cls, reason := classifyMatchError(resErr)
				return MatchResult{
					Matched: false,
					Through: pend.Index(),
					Dialect: dialect,
					Class:   cls,
					Reason:  reason,
				}, RuleTrace{}, resErr
			}
			continue
		}
		if done {
			break
		}
	}

	chainRes, _ := run.Result()
	trace := RuleTrace{
		Elements: make([]RuleTraceElement, 0, len(rules)),
	}
	lastDialect := ""
	var decidingErr error
	var decidingCls, decidingReason string

	for _, step := range chainRes.Steps {
		safeDialect := SafeDialectName(step.Dialect)
		cls, reason, stepErr := mapStepOutcomeToTrigger(step)
		var provData map[string]any
		if step.Err != nil && cfg.errorProvenance != nil {
			provData = cfg.errorProvenance(step.Err)
		}
		if len(provData) == 0 && len(step.Provenance) > 0 {
			provData = projectChainStepProvenance(step.Provenance)
		}
		trace.Elements = append(trace.Elements, RuleTraceElement{
			Index:          step.Index,
			Dialect:        safeDialect,
			Class:          cls,
			Reason:         reason,
			DurationMs:     max(step.Elapsed.Milliseconds(), int64(0)),
			Provenance:     sanitizeTraceProvenance(step.RawTrace),
			ProvenanceData: provData,
			Elapsed:        max(step.Elapsed, time.Duration(0)),
		})
		lastDialect = safeDialect
		decidingCls = cls
		decidingReason = reason
		decidingErr = stepErr
	}

	if chainRes.Stopped {
		through := chainRes.Deciding.Index
		trace.Unexecuted = unexecutedIndices(through, len(rules))
		trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
		return MatchResult{
			Matched: false,
			Through: through,
			Dialect: lastDialect,
			Class:   decidingCls,
			Reason:  decidingReason,
		}, trace, decidingErr
	}

	if defect != nil {
		// Preserve pre-element cancel/budget check precedence before surfacing
		// the element defect at defect.index.
		if ctxErr := ctx.Err(); ctxErr != nil {
			fErr := &ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: ctxErr}
			trace.Elements = append(trace.Elements, RuleTraceElement{
				Index:   defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassFailed,
				Reason:  celengine.ReasonCanceled,
			})
			trace.Unexecuted = unexecutedIndices(defect.index, len(rules))
			trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
			return MatchResult{
				Matched: false,
				Through: defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassFailed,
				Reason:  celengine.ReasonCanceled,
			}, trace, fErr
		}
		if cfg.tracker != nil && cfg.tracker.Exhausted() {
			trace.Elements = append(trace.Elements, RuleTraceElement{
				Index:   defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassBudget,
				Reason:  MatchReasonBudgetExhausted,
			})
			trace.Unexecuted = unexecutedIndices(defect.index, len(rules))
			trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
			return MatchResult{
				Matched: false,
				Through: defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassBudget,
				Reason:  MatchReasonBudgetExhausted,
			}, trace, ruleengine.ErrBudgetExhausted
		}

		if defect.notEvaluated {
			trace.Elements = append(trace.Elements, RuleTraceElement{
				Index:   defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassNotEvaluated,
				Reason:  MatchReasonNotEvaluated,
			})
			trace.Unexecuted = unexecutedIndices(defect.index, len(rules))
			trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
			return MatchResult{
				Matched: false,
				Through: defect.index,
				Dialect: defect.dialect,
				Class:   MatchClassNotEvaluated,
				Reason:  MatchReasonNotEvaluated,
			}, trace, nil
		}

		cls, reason := classifyMatchError(defect.err)
		trace.Elements = append(trace.Elements, RuleTraceElement{
			Index:   defect.index,
			Dialect: defect.dialect,
			Class:   cls,
			Reason:  reason,
		})
		trace.Unexecuted = unexecutedIndices(defect.index, len(rules))
		trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
		return MatchResult{
			Matched: false,
			Through: defect.index,
			Dialect: defect.dialect,
			Class:   cls,
			Reason:  reason,
		}, trace, defect.err
	}

	trace.BudgetRemainingMs = budgetRemainingMsPtr(cfg.tracker)
	return MatchResult{
		Matched: true,
		Through: len(rules),
		Dialect: lastDialect,
		Class:   MatchClassMatched,
	}, trace, nil
}

// projectChainStepProvenance adapts engine-validated typed ChainRun step
// provenance fields into the trigger rule_trace compact projection shape
// (mapping answer_bool/answer_label -> answer and p_top_bps -> p_top).
func projectChainStepProvenance(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "answer_bool":
			out["answer"] = v
		case "answer_label":
			out["answer"] = v
		case "p_top_bps":
			if bps, ok := v.(int64); ok {
				out["p_top"] = float64(bps) / 10000.0
			}
		default:
			out[k] = v
		}
	}
	return out
}

// mapStepOutcomeToTrigger explicitly maps engine-owned ruleengine.StepClass
// values to trigger consumer MatchClass/Reason/error tuples (v1 §3.8).
func mapStepOutcomeToTrigger(step ruleengine.StepOutcome) (class, reason string, err error) {
	switch step.Class {
	case ruleengine.StepClassPass:
		return MatchClassMatched, "", nil
	case ruleengine.StepClassFail:
		return MatchClassFalse, "", nil
	case ruleengine.StepClassUncertain:
		if step.Err != nil {
			cls, rsn := classifyMatchError(step.Err)
			return cls, rsn, step.Err
		}
		return MatchClassUncertain, sanitizeMatchReason(step.Reason, MatchReasonUncertain), &ruleengine.UncertainError{Reason: step.Reason}
	case ruleengine.StepClassBudget:
		if step.Reason == ruleengine.ReasonCompileBudgetExhausted {
			return MatchClassBudget, MatchReasonCompileBudgetExhausted, ErrCompileBudgetExhausted
		}
		if step.Err != nil {
			return MatchClassBudget, MatchReasonBudgetExhausted, step.Err
		}
		return MatchClassBudget, MatchReasonBudgetExhausted, ruleengine.ErrBudgetExhausted
	case ruleengine.StepClassCanceled:
		if step.Err != nil {
			return MatchClassFailed, celengine.ReasonCanceled, step.Err
		}
		return MatchClassFailed, celengine.ReasonCanceled, &ruleengine.FailedError{Reason: celengine.ReasonCanceled}
	default:
		if step.Err != nil {
			cls, rsn := classifyMatchError(step.Err)
			return cls, rsn, step.Err
		}
		return MatchClassFailed, sanitizeMatchReason(step.Reason, MatchReasonEvalFailed), &ruleengine.FailedError{Reason: step.Reason}
	}
}

func classifyMatchError(err error) (class, reason string) {
	if cls, rsn, matched := classifyMatchErrorTopDown(err); matched {
		return cls, rsn
	}
	if errors.Is(err, context.Canceled) {
		return MatchClassFailed, celengine.ReasonCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return MatchClassFailed, celengine.ReasonTimeout
	}
	return MatchClassFailed, MatchReasonEvalFailed
}

func classifyMatchErrorTopDown(err error) (class, reason string, matched bool) {
	if err == nil {
		return "", "", false
	}
	if err == ruleengine.ErrBudgetExhausted {
		return MatchClassBudget, MatchReasonBudgetExhausted, true
	}
	if err == ErrCompileBudgetExhausted {
		return MatchClassBudget, MatchReasonCompileBudgetExhausted, true
	}
	if _, isSize := err.(*corruptRuleSizeError); isSize {
		return MatchClassFailed, celengine.CategorySize, true
	}
	if err == ErrCorruptMatchRules {
		return MatchClassFailed, MatchReasonCorruptRules, true
	}
	switch e := err.(type) {
	case *ruleengine.UncertainError:
		return MatchClassUncertain, sanitizeMatchReason(e.Reason, MatchReasonUncertain), true
	case *ruleengine.FailedError:
		return MatchClassFailed, sanitizeMatchReason(e.Reason, MatchReasonEvalFailed), true
	case *celengine.EvalError:
		return MatchClassFailed, sanitizeMatchReason(e.Reason, MatchReasonEvalFailed), true
	case *celengine.CompileError:
		return MatchClassFailed, sanitizeMatchReason(e.Category, MatchReasonCompileError), true
	case *ruleengine.UnsupportedDialectError:
		return MatchClassFailed, sanitizeMatchReason(e.Reason, MatchReasonUnsupportedDialect), true
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range multi.Unwrap() {
			if c, r, m := classifyMatchErrorTopDown(sub); m {
				return c, r, true
			}
		}
		return "", "", false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return classifyMatchErrorTopDown(single.Unwrap())
	}
	return "", "", false
}

// Subject evaluates rule for the trigger subject slot using the engine's
// program cache. An empty rule.Expr returns ("", nil); callers that apply the
// fallback event.subject and Stage 1 subject output bounds use DeriveSubject.
// Compile time on a cache miss is never charged to cfg.tracker (O2 / 3a F2).
func (r *Rules) Subject(ctx context.Context, scope celengine.CacheScope, rule Rule, act Activation, opts ...EvalOption) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", &ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: err}
		}
	}
	cfg := applyEvalOpts(opts)
	if cfg.tracker != nil && cfg.tracker.Exhausted() {
		return "", ruleengine.ErrBudgetExhausted
	}
	dialect := rule.normalizedDialect()
	if _, err := r.engine.DialectFor(ConsumerName, dialect); err != nil {
		return "", err
	}
	if rule.Expr == "" {
		return "", nil
	}
	scope = normalizeTriggerScope(scope, act.projectID)

	compiled, err := r.cachedCompileWithBudget(ctx, dialect, scope, rule.Expr, ruleengine.KindSubject, subjectEnvRefFor(dialect, effectiveSourceKind(cfg, act)), cfg)
	if err != nil {
		return "", err
	}

	dec, err := r.engine.Evaluate(ctx, compiled, ruleengine.Input{Activation: act.toMap()}, ruleengine.Budget{
		Tracker: cfg.tracker,
		Now:     cfg.now,
	})
	if err != nil {
		return "", err
	}
	return dec.String, nil
}

// DeriveSubject evaluates rule when non-empty and validates the derived string
// against Stage 1 bounds (non-empty, <= 256 bytes, printable UTF-8; §4.4, §6.3,
// F6). On empty rule, evaluation error, or invalid derived output, it returns
// fallback (logging a content-free warning via logger when non-nil on failure).
func (r *Rules) DeriveSubject(
	ctx context.Context,
	scope celengine.CacheScope,
	rule Rule,
	act Activation,
	fallback string,
	logger *slog.Logger,
	opts ...EvalOption,
) string {
	if rule.Expr == "" {
		return fallback
	}
	derived, err := r.Subject(ctx, scope, rule, act, opts...)
	if err != nil {
		if logger != nil {
			reason, ok := SkipReason(err)
			if !ok {
				reason = celengine.ReasonCanceled
			}
			logger.Warn("trigger subject_rule failed; falling back to event subject",
				"trigger_id", scope.ID,
				"event_id", act.eventID,
				"reason", reason,
			)
		}
		return fallback
	}
	if vErr := ValidateDerivedSubject(derived); vErr != nil {
		if logger != nil {
			logger.Warn("trigger subject_rule output invalid; falling back to event subject",
				"trigger_id", scope.ID,
				"event_id", act.eventID,
				"reason", vErr.Error(),
			)
		}
		return fallback
	}
	return derived
}

// ValidateDerivedSubject checks that s is non-empty, at most 256 bytes, valid
// UTF-8, and consists solely of printable runes (F6). Errors are content-free.
func ValidateDerivedSubject(s string) error {
	if s == "" {
		return errors.New("derived subject is empty")
	}
	if len(s) > MaxDerivedSubjectBytes {
		return fmt.Errorf("derived subject length %d exceeds %d bytes", len(s), MaxDerivedSubjectBytes)
	}
	if !IsPrintableSubject(s) {
		return errors.New("derived subject contains non-printable or invalid UTF-8 characters")
	}
	return nil
}

// IsPrintableSubject reports whether s is valid UTF-8 and every rune satisfies unicode.IsPrint.
func IsPrintableSubject(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// SkipReason maps a terminal Match/Subject rule error to the generic history
// reason recorded on a skipped trigger_fires row (§6.3, §7.0a, §7.2). It returns
// ("", false) when err is nil or when evaluation was aborted by caller context
// cancellation or deadline (for example hub shutdown or lost lease), so callers
// do not record transient infrastructure aborts as terminal rule skips.
func SkipReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if reason, ok, matched := classifyRuleErrorTopDown(err); matched {
		return reason, ok
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", false
	}
	return "", false
}

func classifyRuleErrorTopDown(err error) (reason string, isSkip bool, matched bool) {
	if err == nil {
		return "", false, false
	}
	// Check direct sentinel equality on the current node only — do NOT use
	// errors.Is(err, ruleengine.ErrBudgetExhausted) here. errors.Is walks the
	// entire Unwrap tree at the root call, which would let a deeper
	// ErrBudgetExhausted override an outer classification in the switch below
	// (for example &ruleengine.FailedError{Reason: ReasonCanceled, Cause: ...}
	// when caller cancellation wraps a dialect error). Wrapped sentinels are
	// still reached in outermost-first order by the Unwrap recursion below.
	if err == ruleengine.ErrBudgetExhausted {
		return SkipReasonBudgetExhausted, true, true
	}
	if err == ErrCompileBudgetExhausted {
		return SkipReasonCompileBudgetExhausted, true, true
	}
	if err == ErrCorruptMatchRules {
		return SkipReasonEvalFailed, true, true
	}
	switch e := err.(type) {
	case *ruleengine.FailedError:
		if e.Reason == celengine.ReasonCanceled {
			return "", false, true
		}
		return SkipReasonEvalFailed, true, true
	case *ruleengine.UncertainError:
		return SkipReasonRuleUncertain, true, true
	case *celengine.CompileError:
		return SkipReasonNoLongerCompiles, true, true
	case *ruleengine.UnsupportedDialectError:
		return SkipReasonEvalFailed, true, true
	case *celengine.EvalError:
		if e.Reason == celengine.ReasonCanceled {
			return "", false, true
		}
		return SkipReasonEvalFailed, true, true
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range multi.Unwrap() {
			if r, s, m := classifyRuleErrorTopDown(sub); m {
				return r, s, true
			}
		}
		return "", false, false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return classifyRuleErrorTopDown(single.Unwrap())
	}
	return "", false, false
}
