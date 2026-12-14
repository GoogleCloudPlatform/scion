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

package lifecycle

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// Compile-time assertion that PresetCatalog implements source.Presets.
var _ source.Presets = (*PresetCatalog)(nil)

// Preset schema version and canonical agent_lifecycle preset identifiers
// (ptone/scion#8606 P2).
const (
	PresetVersion = 1

	PresetAgentStalled = "agent_lifecycle.agent_stalled"
	PresetAgentErrored = "agent_lifecycle.agent_errored"
	PresetAgentStopped = "agent_lifecycle.agent_stopped"
)

// Preset field types.
const (
	FieldTypeString = "string"
)

// Supported trigger action kinds, subject defaults, and validation bounds.
const (
	ActionKindMessage       = "message"
	ActionKindDispatchAgent = "dispatch_agent"

	SubjectModeReuse = "reuse"

	DialectCEL = "cel"

	// MaxCompiledRuleBytes mirrors triggerrule.MaxMatchRuleBytes without adding
	// an in-module dependency to this leaf package.
	MaxCompiledRuleBytes = 4096

	// MaxAgentSlugBytes mirrors pkg/api.MaxSlugLength (63) without importing
	// pkg/api into this leaf package; pinned by a parity test in pkg/hub.
	MaxAgentSlugBytes = 63

	maxPresetFieldKeyBytes      = 64
	maxPresetLabelBytes         = 128
	maxPresetUnknownFieldErrors = 10

	defaultSuggestedMessage = "Agent ${event.attributes.agent_slug?} (${event.attributes.agent_id}) entered stage ${event.attributes.stage}"
)

var (
	// agentSlugPattern mirrors pkg/api/slug.go:isAlreadySlug (lowercase ASCII
	// alphanumeric segments separated by single dashes, no leading/trailing dash).
	agentSlugPattern   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	defaultActionKinds = []string{ActionKindMessage, ActionKindDispatchAgent}
)

// IsValidAgentSlug reports whether s is a valid canonical agent slug matching
// pkg/api/slug.go:isAlreadySlug (non-empty, <= MaxAgentSlugBytes, lowercase
// ASCII alphanumeric with non-consecutive single dashes).
func IsValidAgentSlug(s string) bool {
	if len(s) == 0 || len(s) > MaxAgentSlugBytes {
		return false
	}
	return agentSlugPattern.MatchString(s)
}

// Preset describes a server-side agent_lifecycle trigger rule preset schema.
type Preset struct {
	ID          string        `json:"id"`
	Source      string        `json:"source"`
	Version     int           `json:"version"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	Fields      []PresetField `json:"fields"`
	ActionKinds []string      `json:"action_kinds"`
}

// PresetField describes one configurable field in a Preset's form schema.
type PresetField struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Enum     []string `json:"enum,omitempty"`
	Default  any      `json:"default,omitempty"`
	Required bool     `json:"required"`
	Help     string   `json:"help"`
}

// CompilePresetRequest is the input to CompilePreset.
type CompilePresetRequest struct {
	Preset string         `json:"preset"`
	Fields map[string]any `json:"fields,omitempty"`
}

// CompiledPreset is the compiled output of CompilePreset, mirroring the shared
// HTTP JSON response shape consumed by hubclient.CompiledTriggerPreset.
type CompiledPreset struct {
	Match            CompiledMatch     `json:"match"`
	Subject          CompiledSubject   `json:"subject"`
	Form             CompiledForm      `json:"form"`
	SuggestedAction  *SuggestedAction  `json:"suggested_action,omitempty"`
	SuggestedActions []SuggestedAction `json:"suggested_actions,omitempty"`
}

// CompiledMatch holds the event-type prefilter and ordered match rules.
type CompiledMatch struct {
	Types []string       `json:"types"`
	Rules []CompiledRule `json:"rules"`
}

// CompiledRule is one dialect-tagged rule element in CompiledMatch.Rules.
type CompiledRule struct {
	Dialect string `json:"dialect"`
	Expr    string `json:"expr"`
}

// CompiledSubject holds the compiled subject policy.
type CompiledSubject struct {
	Mode           string `json:"mode"`
	CoalesceWindow string `json:"coalesce_window,omitempty"`
	Expr           string `json:"expr,omitempty"`
}

// CompiledForm is the canonicalized form state stored as Match.Form.
type CompiledForm struct {
	Preset  string         `json:"preset"`
	Version int            `json:"version"`
	Fields  map[string]any `json:"fields"`
}

// SuggestedAction holds a lifecycle preset's suggested message action
// specification. It carries only content-free identifiers (slug, id, stage).
type SuggestedAction struct {
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
	Wake    bool   `json:"wake,omitempty"`
}

// PresetFieldError reports one structured validation error on a preset field.
type PresetFieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PresetCompileError aggregates structured validation errors from CompilePreset.
type PresetCompileError struct {
	Message string             `json:"message"`
	Fields  []PresetFieldError `json:"fields"`
}

func (e *PresetCompileError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Fields) == 0 {
		return e.Message
	}
	return fmt.Sprintf("%s: %s (%s)", e.Message, e.Fields[0].Field, e.Fields[0].Message)
}

// PresetCatalog implements source.Presets for the agent_lifecycle source.
type PresetCatalog struct{}

// List returns the provider-neutral preset catalog for the agent_lifecycle source.
func (*PresetCatalog) List() []source.Preset {
	all := Presets()
	out := make([]source.Preset, len(all))
	for i, p := range all {
		fields := make([]source.PresetField, len(p.Fields))
		for j, f := range p.Fields {
			fields[j] = source.PresetField{
				Name:     f.Name,
				Type:     f.Type,
				Enum:     append([]string(nil), f.Enum...),
				Default:  f.Default,
				Required: f.Required,
				Help:     f.Help,
			}
		}
		out[i] = source.Preset{
			ID:          p.ID,
			Source:      p.Source,
			Version:     p.Version,
			Title:       p.Title,
			Description: p.Description,
			Fields:      fields,
			ActionKinds: append([]string(nil), p.ActionKinds...),
		}
	}
	return out
}

// Compile implements source.Presets by delegating to CompilePreset.
func (*PresetCatalog) Compile(preset source.Preset, fields map[string]any) (source.CompiledMatch, source.SuggestedAction, error) {
	compiled, err := CompilePreset(CompilePresetRequest{
		Preset: preset.ID,
		Fields: fields,
	})
	if err != nil {
		return source.CompiledMatch{}, source.SuggestedAction{}, err
	}
	rules := make([]source.CompiledRule, len(compiled.Match.Rules))
	for i, r := range compiled.Match.Rules {
		rules[i] = source.CompiledRule{
			Dialect: r.Dialect,
			Expr:    r.Expr,
		}
	}
	match := source.CompiledMatch{
		Types: append([]string(nil), compiled.Match.Types...),
		Rules: rules,
	}
	var suggested source.SuggestedAction
	if compiled.SuggestedAction != nil {
		suggestedFields := map[string]any{}
		if compiled.SuggestedAction.Message != "" {
			suggestedFields["message"] = compiled.SuggestedAction.Message
		}
		if compiled.SuggestedAction.Wake {
			suggestedFields["wake"] = true
		}
		suggested = source.SuggestedAction{
			Type:   compiled.SuggestedAction.Type,
			Fields: suggestedFields,
		}
	}
	return match, suggested, nil
}

func commonLifecyclePresetFields() []PresetField {
	return []PresetField{
		{
			Name:     "agent_slug",
			Type:     FieldTypeString,
			Required: false,
			Help:     "Optional canonical agent slug (lowercase ASCII alphanumeric and single dashes, <= 63 bytes) to match via event.attributes[\"agent_slug\"].",
		},
		{
			Name:     "label",
			Type:     FieldTypeString,
			Required: false,
			Help:     "Optional exact key=value label to match via event.lists.labels.",
		},
	}
}

// Presets returns a fresh copy of the static agent_lifecycle trigger preset catalog.
func Presets() []Preset {
	return []Preset{
		{
			ID:          PresetAgentStalled,
			Source:      SourceKind,
			Version:     PresetVersion,
			Title:       "Agent Stalled",
			Description: "Fire when an agent in this project transitions to the stalled activity state (agent.stalled).",
			Fields:      commonLifecyclePresetFields(),
			ActionKinds: append([]string(nil), defaultActionKinds...),
		},
		{
			ID:          PresetAgentErrored,
			Source:      SourceKind,
			Version:     PresetVersion,
			Title:       "Agent Errored",
			Description: "Fire when an agent in this project stops with an error or fails to launch (agent.errored).",
			Fields:      commonLifecyclePresetFields(),
			ActionKinds: append([]string(nil), defaultActionKinds...),
		},
		{
			ID:          PresetAgentStopped,
			Source:      SourceKind,
			Version:     PresetVersion,
			Title:       "Agent Stopped",
			Description: "Fire when an agent in this project stops, is superseded, or halts (agent.stopped).",
			Fields:      commonLifecyclePresetFields(),
			ActionKinds: append([]string(nil), defaultActionKinds...),
		},
	}
}

func presetStage(presetID string) (string, bool) {
	switch presetID {
	case PresetAgentStalled:
		return "stalled", true
	case PresetAgentErrored:
		return "errored", true
	case PresetAgentStopped:
		return "stopped", true
	default:
		return "", false
	}
}

// CompilePreset validates req and deterministically compiles an agent_lifecycle
// preset into CEL match rules over the P1 attribute/list contract, subject
// policy, canonical form state, and a content-free suggested message action.
// Pure function: performs zero I/O.
func CompilePreset(req CompilePresetRequest) (*CompiledPreset, error) {
	presetID := strings.TrimSpace(req.Preset)
	if presetID == "" {
		return nil, &PresetCompileError{
			Message: "preset validation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "required",
				Message: "preset identifier is required",
			}},
		}
	}

	stage, ok := presetStage(presetID)
	if !ok {
		return nil, &PresetCompileError{
			Message: "preset validation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "unknown_preset",
				Message: "unknown agent_lifecycle trigger preset",
			}},
		}
	}

	allowed := map[string]struct{}{
		"agent_slug": {},
		"label":      {},
	}

	var fieldErrs []PresetFieldError
	if len(req.Fields) > 0 {
		unknownKeys := make([]string, 0)
		for k := range req.Fields {
			if _, known := allowed[k]; !known {
				unknownKeys = append(unknownKeys, k)
			}
		}
		sort.Strings(unknownKeys)
		for i, k := range unknownKeys {
			if i >= maxPresetUnknownFieldErrors {
				fieldErrs = append(fieldErrs, PresetFieldError{
					Field:   "fields",
					Code:    "too_many_unknown_fields",
					Message: fmt.Sprintf("%d additional unknown fields omitted", len(unknownKeys)-maxPresetUnknownFieldErrors),
				})
				break
			}
			displayKey := k
			if len(displayKey) > maxPresetFieldKeyBytes {
				displayKey = displayKey[:maxPresetFieldKeyBytes]
			}
			fieldErrs = append(fieldErrs, PresetFieldError{
				Field:   displayKey,
				Code:    "unknown_field",
				Message: "field is not supported by this preset",
			})
		}
	}

	agentSlug, slugErrs := readOptionalAgentSlug(req.Fields)
	fieldErrs = append(fieldErrs, slugErrs...)

	label, labelErrs := readOptionalLabel(req.Fields)
	fieldErrs = append(fieldErrs, labelErrs...)

	if len(fieldErrs) > 0 {
		return nil, &PresetCompileError{
			Message: "preset field validation failed",
			Fields:  fieldErrs,
		}
	}

	var parts []string
	parts = append(parts, fmt.Sprintf(`event.attributes["stage"] == %s`, celStringLiteral(stage)))
	if agentSlug != "" {
		parts = append(parts, fmt.Sprintf(`has(event.attributes.agent_slug) && event.attributes["agent_slug"] == %s`, celStringLiteral(agentSlug)))
	}
	if label != "" {
		parts = append(parts, fmt.Sprintf(`has(event.lists.labels) && %s in event.lists.labels`, celStringLiteral(label)))
	}
	expr := strings.Join(parts, " && ")

	if len(expr) > MaxCompiledRuleBytes {
		return nil, &PresetCompileError{
			Message: "preset compilation failed",
			Fields: []PresetFieldError{{
				Field:   "label",
				Code:    "rule_too_large",
				Message: fmt.Sprintf("compiled CEL rule exceeds %d bytes", MaxCompiledRuleBytes),
			}},
		}
	}

	canonicalFields := map[string]any{}
	if agentSlug != "" {
		canonicalFields["agent_slug"] = agentSlug
	}
	if label != "" {
		canonicalFields["label"] = label
	}

	suggested := &SuggestedAction{
		Type:    ActionKindMessage,
		Message: defaultSuggestedMessage,
		Wake:    true,
	}

	return &CompiledPreset{
		Match: CompiledMatch{
			Types: []string{"agent." + stage},
			Rules: []CompiledRule{{
				Dialect: DialectCEL,
				Expr:    expr,
			}},
		},
		Subject: CompiledSubject{
			Mode: SubjectModeReuse,
			Expr: "event.subject",
		},
		Form: CompiledForm{
			Preset:  presetID,
			Version: PresetVersion,
			Fields:  canonicalFields,
		},
		SuggestedAction:  suggested,
		SuggestedActions: []SuggestedAction{*suggested},
	}, nil
}

func readOptionalAgentSlug(fields map[string]any) (string, []PresetFieldError) {
	raw, exists := fields["agent_slug"]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   "agent_slug",
			Code:    "invalid_type",
			Message: "agent_slug must be a string",
		}}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", nil
	}
	if !IsValidAgentSlug(trimmed) {
		return "", []PresetFieldError{{
			Field:   "agent_slug",
			Code:    "invalid_format",
			Message: fmt.Sprintf("agent_slug must be a canonical lowercase ASCII slug (<= %d bytes, [a-z0-9] and single dashes)", MaxAgentSlugBytes),
		}}
	}
	return trimmed, nil
}

func readOptionalLabel(fields map[string]any) (string, []PresetFieldError) {
	raw, exists := fields["label"]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   "label",
			Code:    "invalid_type",
			Message: "label must be a string",
		}}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxPresetLabelBytes {
		return "", []PresetFieldError{{
			Field:   "label",
			Code:    "too_long",
			Message: fmt.Sprintf("label exceeds maximum length of %d bytes", maxPresetLabelBytes),
		}}
	}
	if !utf8.ValidString(trimmed) || hasControlChars(trimmed) {
		return "", []PresetFieldError{{
			Field:   "label",
			Code:    "invalid_format",
			Message: "label must be valid UTF-8 without control characters",
		}}
	}
	k, _, hasEq := strings.Cut(trimmed, "=")
	if !hasEq || strings.TrimSpace(k) == "" {
		return "", []PresetFieldError{{
			Field:   "label",
			Code:    "invalid_format",
			Message: "label must be in key=value format with a non-empty key",
		}}
	}
	return trimmed, nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// celStringLiteral returns a double-quoted CEL string literal with backslash,
// quote, and control-character escaping matching pkg/hub/trigger/chat/presets.go.
func celStringLiteral(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
