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

package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/google/uuid"
)

// Compile-time assertion that PresetCatalog implements source.Presets.
var _ source.Presets = (*PresetCatalog)(nil)

// Preset schema version and canonical chat preset identifiers (ptone/scion#10797, #12066).
const (
	PresetVersion          = 1
	PresetAutoReactVersion = 2

	PresetContentRouter = "chat.content_router"
	PresetAutoReact     = "chat.auto_react"
)

// Preset field types.
const (
	FieldTypeString = "string"
	FieldTypeEnum   = "enum"
)

// Supported trigger event types, actions, and subject modes emitted by chat presets.
const (
	EventTypeMessageText = "chat.message.text"
	EventTypeMessageAny  = "chat.message.*"

	ActionKindMessage       = "message"
	ActionKindDispatchAgent = "dispatch_agent"
	ActionKindReact         = "react"

	SubjectModeReuse = "reuse"
	SubjectModeSkip  = "skip"
	SubjectModeNew   = "new"

	ReactionsSetCore          = "core"
	ReactionsSetCoreCelebrate = "core_celebrate"
	ReactionsSetCoreLooking   = "core_looking"
	ReactionsSetAll           = "all"

	ConversationKindAny    = "any"
	ConversationKindGroup  = "group"
	ConversationKindDirect = "direct"

	DialectCEL       = "cel"
	DialectSystemOne = "system_one"

	// MaxCompiledRuleBytes mirrors triggerrule.MaxMatchRuleBytes without adding
	// an in-module dependency to this leaf package.
	MaxCompiledRuleBytes = 4096

	maxPresetFieldKeyBytes      = 64
	maxPresetPatternBytes       = 256
	maxPresetBindingBytes       = 128
	maxPresetUnknownFieldErrors = 10

	autoReactQuestionID   = "reaction_kind"
	autoReactInstructions = "Choose at most one quick emoji reaction for the addressed assistant to place on this user message, or choose 'none' to stay silent. React selectively: choose 'none' whenever the message is a question, complaint, error report, ambiguous, or does not clearly fit a single category."
)

var (
	eventTypeEnumValues        = []string{EventTypeMessageText, EventTypeMessageAny}
	subjectModeEnumValues      = []string{SubjectModeReuse, SubjectModeSkip, SubjectModeNew}
	reactionsEnumValues        = []string{ReactionsSetCore, ReactionsSetCoreCelebrate, ReactionsSetCoreLooking, ReactionsSetAll}
	conversationKindEnumValues = []string{ConversationKindAny, ConversationKindGroup, ConversationKindDirect}
	boolEnumValues             = []string{"false", "true"}
	defaultActionKinds         = []string{ActionKindMessage, ActionKindDispatchAgent}
	autoReactActionKinds       = []string{ActionKindReact}
	autoReactInputs            = []string{"event.message.body", "event.message.context.conversation.kind"}
)

// Preset describes a server-side chat trigger rule preset schema.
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

// SuggestedAction holds a chat preset's suggested action specification.
type SuggestedAction struct {
	Type          string            `json:"type"`
	Message       string            `json:"message,omitempty"`
	Wake          bool              `json:"wake,omitempty"`
	UntrustedVars []string          `json:"untrustedVars,omitempty"`
	ByAnswer      map[string]string `json:"by_answer,omitempty"`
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

// PresetCatalog implements source.Presets for the conversation chat source.
type PresetCatalog struct{}

// List returns the provider-neutral preset catalog for the chat source.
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
		if len(compiled.SuggestedAction.UntrustedVars) > 0 {
			suggestedFields["untrustedVars"] = append([]string(nil), compiled.SuggestedAction.UntrustedVars...)
		}
		if len(compiled.SuggestedAction.ByAnswer) > 0 {
			byAnswer := make(map[string]string, len(compiled.SuggestedAction.ByAnswer))
			for k, v := range compiled.SuggestedAction.ByAnswer {
				byAnswer[k] = v
			}
			suggestedFields["by_answer"] = byAnswer
		}
		suggested = source.SuggestedAction{
			Type:   compiled.SuggestedAction.Type,
			Fields: suggestedFields,
		}
	}
	return match, suggested, nil
}

// Presets returns a fresh copy of the static chat trigger preset catalog.
func Presets() []Preset {
	return []Preset{
		{
			ID:          PresetContentRouter,
			Source:      "chat",
			Version:     PresetVersion,
			Title:       "Chat Content Router",
			Description: "Route messages matching a regular expression from bound group conversations to an agent.",
			Fields: []PresetField{
				{
					Name:     "pattern",
					Type:     FieldTypeString,
					Required: true,
					Help:     "RE2 regular expression matched against event.message.body (literal pattern, <= 256 bytes).",
				},
				{
					Name:     "conversation_id",
					Type:     FieldTypeString,
					Required: false,
					Help:     "Optional bound conversation UUID (or conv:<uuid>) to restrict matching to one bound conversation via event.message.context.conversation.id; omit to match any bound conversation in the project.",
				},
				{
					Name:     "event_type",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), eventTypeEnumValues...),
					Default:  EventTypeMessageText,
					Required: false,
					Help:     "Chat event type filter (default chat.message.text).",
				},
				{
					Name:     "subject_mode",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), subjectModeEnumValues...),
					Default:  SubjectModeReuse,
					Required: false,
					Help:     "Concurrency policy for events sharing the same conversation subject (default reuse).",
				},
			},
			ActionKinds: append([]string(nil), defaultActionKinds...),
		},
		{
			ID:          PresetAutoReact,
			Source:      "chat",
			Version:     PresetAutoReactVersion,
			Title:       "Auto-React (System One)",
			Description: "Classify addressed user messages in enabled project chat conversations and react with a curated emoji per category, abstaining when no reaction fits.",
			Fields: []PresetField{
				{
					Name:     "instance",
					Type:     FieldTypeString,
					Required: false,
					Help:     "Project-configured System One instance name (list available instances with 'scion admin system-one instance list'; required unless pool is set; mutually exclusive with pool).",
				},
				{
					Name:     "pool",
					Type:     FieldTypeString,
					Required: false,
					Help:     "Project-configured System One pool name (required unless instance is set; mutually exclusive with instance).",
				},
				{
					Name:     "reactions",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), reactionsEnumValues...),
					Default:  ReactionsSetCore,
					Required: false,
					Help:     "Named reaction category set (default core: ack/agree/humor; core_celebrate adds celebrate; core_looking adds looking; all includes both). 'none' (abstain) is always appended.",
				},
				{
					Name:     "conversation_id",
					Type:     FieldTypeString,
					Required: false,
					Help:     "Optional conversation UUID (or conv:<uuid>) to restrict matching to one conversation; omit to match any enabled conversation in the project.",
				},
				{
					Name:     "conversation_kind",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), conversationKindEnumValues...),
					Default:  ConversationKindAny,
					Required: false,
					Help:     "Filter by conversation kind: any (default, matches both group and direct conversations), group, or direct.",
				},
				{
					Name:     "strict_direct_address",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), boolEnumValues...),
					Default:  "false",
					Required: false,
					Help:     "When \"true\", require mention_user_count == \"0\" in the CEL prefilter so messages also mentioning humans are skipped (default \"false\").",
				},
				{
					Name:     "subject_mode",
					Type:     FieldTypeEnum,
					Enum:     append([]string(nil), subjectModeEnumValues...),
					Default:  SubjectModeReuse,
					Required: false,
					Help:     "Concurrency policy for events sharing the same conversation subject (default reuse).",
				},
			},
			ActionKinds: append([]string(nil), autoReactActionKinds...),
		},
	}
}

// CompilePreset validates req and deterministically compiles a chat preset
// into typed env v3 CEL match rules, subject expression, canonical form state,
// and a suggested message action. Pure function: performs zero I/O.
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

	var spec *Preset
	for _, p := range Presets() {
		if p.ID == presetID {
			cp := p
			spec = &cp
			break
		}
	}
	if spec == nil {
		return nil, &PresetCompileError{
			Message: "preset validation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "unknown_preset",
				Message: "unknown chat trigger preset",
			}},
		}
	}

	allowed := make(map[string]PresetField, len(spec.Fields))
	for _, f := range spec.Fields {
		allowed[f.Name] = f
	}

	var fieldErrs []PresetFieldError
	if len(req.Fields) > 0 {
		unknownKeys := make([]string, 0)
		for k := range req.Fields {
			if _, ok := allowed[k]; !ok {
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

	switch spec.ID {
	case PresetContentRouter:
		return compileContentRouterPreset(req.Fields, allowed, fieldErrs)
	case PresetAutoReact:
		return compileAutoReactPreset(req.Fields, allowed, fieldErrs)
	default:
		return nil, &PresetCompileError{
			Message: "preset validation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "unknown_preset",
				Message: "unknown chat trigger preset",
			}},
		}
	}
}

func compileContentRouterPreset(fields map[string]any, allowed map[string]PresetField, fieldErrs []PresetFieldError) (*CompiledPreset, error) {
	pattern, pErrs := readPatternField(fields)
	fieldErrs = append(fieldErrs, pErrs...)

	convID, cErrs := readOptionalConversationID(fields)
	fieldErrs = append(fieldErrs, cErrs...)

	eventType, eErrs := readEnumField(fields, allowed["event_type"])
	fieldErrs = append(fieldErrs, eErrs...)

	subjectMode, sErrs := readEnumField(fields, allowed["subject_mode"])
	fieldErrs = append(fieldErrs, sErrs...)

	if len(fieldErrs) > 0 {
		return nil, &PresetCompileError{
			Message: "preset field validation failed",
			Fields:  fieldErrs,
		}
	}

	var expr string
	if convID != "" {
		expr = fmt.Sprintf(
			"event.message.context.conversation.id == %s && event.message.body.matches(%s)",
			celStringLiteral(convID),
			celStringLiteral(pattern),
		)
	} else {
		expr = fmt.Sprintf("event.message.body.matches(%s)", celStringLiteral(pattern))
	}

	if len(expr) > MaxCompiledRuleBytes {
		return nil, &PresetCompileError{
			Message: "preset compilation failed",
			Fields: []PresetFieldError{{
				Field:   "pattern",
				Code:    "rule_too_large",
				Message: fmt.Sprintf("compiled CEL rule exceeds %d bytes", MaxCompiledRuleBytes),
			}},
		}
	}

	canonicalFields := map[string]any{
		"pattern":      pattern,
		"event_type":   eventType,
		"subject_mode": subjectMode,
	}
	if convID != "" {
		canonicalFields["conversation_id"] = convID
	}

	suggested := &SuggestedAction{
		Type:    ActionKindMessage,
		Message: "Matched chat message in ${event.subject}",
		Wake:    true,
	}

	return &CompiledPreset{
		Match: CompiledMatch{
			Types: []string{eventType},
			Rules: []CompiledRule{{
				Dialect: DialectCEL,
				Expr:    expr,
			}},
		},
		Subject: CompiledSubject{
			Mode: subjectMode,
			Expr: "event.subject",
		},
		Form: CompiledForm{
			Preset:  PresetContentRouter,
			Version: PresetVersion,
			Fields:  canonicalFields,
		},
		SuggestedAction:  suggested,
		SuggestedActions: []SuggestedAction{*suggested},
	}, nil
}

func compileAutoReactPreset(fields map[string]any, allowed map[string]PresetField, fieldErrs []PresetFieldError) (*CompiledPreset, error) {
	instance, iErrs := readOptionalBindingField(fields, "instance")
	fieldErrs = append(fieldErrs, iErrs...)

	pool, pErrs := readOptionalBindingField(fields, "pool")
	fieldErrs = append(fieldErrs, pErrs...)

	if len(iErrs) == 0 && len(pErrs) == 0 {
		switch {
		case instance == "" && pool == "":
			fieldErrs = append(fieldErrs, PresetFieldError{
				Field:   "instance",
				Code:    "binding_required",
				Message: "instance or pool is required",
			})
		case instance != "" && pool != "":
			fieldErrs = append(fieldErrs, PresetFieldError{
				Field:   "pool",
				Code:    "binding_conflict",
				Message: "specify instance or pool, not both",
			})
		}
	}

	reactions, rErrs := readEnumField(fields, allowed["reactions"])
	fieldErrs = append(fieldErrs, rErrs...)

	convID, cErrs := readOptionalConversationID(fields)
	fieldErrs = append(fieldErrs, cErrs...)

	convKind, ckErrs := readEnumField(fields, allowed["conversation_kind"])
	fieldErrs = append(fieldErrs, ckErrs...)

	strictDirect, strictErrs := readEnumField(fields, allowed["strict_direct_address"])
	fieldErrs = append(fieldErrs, strictErrs...)

	subjectMode, subjErrs := readEnumField(fields, allowed["subject_mode"])
	fieldErrs = append(fieldErrs, subjErrs...)

	if len(fieldErrs) > 0 {
		return nil, &PresetCompileError{
			Message: "preset field validation failed",
			Fields:  fieldErrs,
		}
	}

	includeCelebrate := reactions == ReactionsSetCoreCelebrate || reactions == ReactionsSetAll
	includeLooking := reactions == ReactionsSetCoreLooking || reactions == ReactionsSetAll

	// Element 0: CEL prefilter (cost & loop guard).
	celClauses := make([]string, 0, 8)
	if convID != "" {
		celClauses = append(celClauses, fmt.Sprintf("event.message.context.conversation.id == %s", celStringLiteral(convID)))
	}
	if convKind != ConversationKindAny {
		celClauses = append(celClauses, fmt.Sprintf("event.message.context.conversation.kind == %s", celStringLiteral(convKind)))
	}
	celClauses = append(celClauses,
		`event.type == "chat.message.text"`,
		`event.attributes.origin == "user"`,
		`event.attributes.addressee_basis != "none"`,
		`size(event.message.body) >= 2`,
		`size(event.message.body) <= 4000`,
	)
	if strictDirect == "true" {
		celClauses = append(celClauses, `event.attributes.mention_user_count == "0"`)
	}
	celExpr := strings.Join(celClauses, " && ")

	// Element 1: system_one choice question + abstain (no uncertain_if in Phase 2a).
	options := []spec.Option{
		{
			ID:          "ack",
			Description: "Clear task assignment, direct instruction, explicit go-ahead ('ship it', 'go ahead'), or concise status update where a 👍 acknowledgement fits naturally.",
		},
		{
			ID:          "agree",
			Description: "Warm thanks, appreciation, or strong positive endorsement of the assistant's work ('thanks!', 'love this', 'worked great') where ❤️ fits naturally.",
		},
		{
			ID:          "humor",
			Description: "Unmistakable joke, pun, or lighthearted playful banter directed at the assistant where 😄 fits naturally (not sarcasm or frustrated dry humor).",
		},
	}
	matchIDs := []string{"ack", "agree", "humor"}
	byAnswer := map[string]string{
		"ack":   "\U0001F44D",   // 👍
		"agree": "\u2764\uFE0F", // ❤️
		"humor": "\U0001F604",   // 😄
	}
	if includeCelebrate {
		options = append(options, spec.Option{
			ID:          "celebrate",
			Description: "User announces a shipped milestone, merged PR, or resolved outage where 🎉 fits naturally.",
		})
		matchIDs = append(matchIDs, "celebrate")
		byAnswer["celebrate"] = "\U0001F389" // 🎉
	}
	if includeLooking {
		options = append(options, spec.Option{
			ID:          "looking",
			Description: "User drops a link, PR, or issue for the assistant to inspect or triage without an explicit command where 👀 fits naturally.",
		})
		matchIDs = append(matchIDs, "looking")
		byAnswer["looking"] = "\U0001F440" // 👀
	}
	options = append(options, spec.Option{
		ID:          "none",
		Description: "No reaction. Use for questions, debugging/logs, technical debate, negative/frustrated tone, ambiguous replies, or any message where reacting would be noisy or tone-deaf.",
		Abstain:     true,
	})

	env := spec.Envelope{
		Dialect:    DialectSystemOne,
		Inputs:     append([]string(nil), autoReactInputs...),
		OnOversize: spec.OversizeReject,
		Spec: spec.Spec{
			Version: spec.CurrentVersion,
			Form:    spec.FormPortable,
			Binding: spec.Binding{
				Instance: instance,
				Pool:     pool,
			},
			Questions: []spec.Question{{
				ID:           autoReactQuestionID,
				Type:         spec.PrimitiveChoice,
				Instructions: autoReactInstructions,
				Options:      options,
			}},
			Output: &spec.Output{
				Question: autoReactQuestionID,
				Match:    matchIDs,
			},
		},
	}
	envBytes, err := json.Marshal(env)
	if err != nil {
		return nil, &PresetCompileError{
			Message: "preset compilation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "encode_failed",
				Message: "failed to encode system_one rule envelope",
			}},
		}
	}
	sysOneExpr := string(envBytes)
	if len(celExpr) > MaxCompiledRuleBytes || len(sysOneExpr) > MaxCompiledRuleBytes {
		return nil, &PresetCompileError{
			Message: "preset compilation failed",
			Fields: []PresetFieldError{{
				Field:   "preset",
				Code:    "rule_too_large",
				Message: fmt.Sprintf("compiled rule exceeds %d bytes", MaxCompiledRuleBytes),
			}},
		}
	}

	canonicalFields := map[string]any{
		"reactions":             reactions,
		"strict_direct_address": strictDirect,
		"subject_mode":          subjectMode,
	}
	if instance != "" {
		canonicalFields["instance"] = instance
	}
	if pool != "" {
		canonicalFields["pool"] = pool
	}
	if convID != "" {
		canonicalFields["conversation_id"] = convID
	}
	if convKind != ConversationKindAny {
		canonicalFields["conversation_kind"] = convKind
	}

	// Fail-closed: SuggestedAction carries by_answer and NO emoji fallback.
	suggested := &SuggestedAction{
		Type:     ActionKindReact,
		ByAnswer: byAnswer,
	}

	return &CompiledPreset{
		Match: CompiledMatch{
			Types: []string{EventTypeMessageText},
			Rules: []CompiledRule{
				{
					Dialect: DialectCEL,
					Expr:    celExpr,
				},
				{
					Dialect: DialectSystemOne,
					Expr:    sysOneExpr,
				},
			},
		},
		Subject: CompiledSubject{
			Mode: subjectMode,
			Expr: "event.subject",
		},
		Form: CompiledForm{
			Preset:  PresetAutoReact,
			Version: PresetAutoReactVersion,
			Fields:  canonicalFields,
		},
		SuggestedAction:  suggested,
		SuggestedActions: []SuggestedAction{*suggested},
	}, nil
}

func readOptionalBindingField(fields map[string]any, name string) (string, []PresetFieldError) {
	raw, exists := fields[name]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   name,
			Code:    "invalid_type",
			Message: name + " must be a string",
		}}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxPresetBindingBytes {
		return "", []PresetFieldError{{
			Field:   name,
			Code:    "too_long",
			Message: fmt.Sprintf("%s must be at most %d bytes", name, maxPresetBindingBytes),
		}}
	}
	if err := validateSafeText(trimmed); err != nil {
		return "", []PresetFieldError{{
			Field:   name,
			Code:    "invalid_characters",
			Message: err.Error(),
		}}
	}
	return trimmed, nil
}

func readPatternField(fields map[string]any) (string, []PresetFieldError) {
	raw, exists := fields["pattern"]
	if !exists || raw == nil {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "required",
			Message: "pattern is required",
		}}
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "invalid_type",
			Message: "pattern must be a string",
		}}
	}
	if strings.TrimSpace(s) == "" {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "required",
			Message: "pattern must not be empty",
		}}
	}
	if len(s) > maxPresetPatternBytes {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "too_long",
			Message: fmt.Sprintf("pattern must be at most %d bytes", maxPresetPatternBytes),
		}}
	}
	if err := validateSafeText(s); err != nil {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "invalid_characters",
			Message: err.Error(),
		}}
	}
	if _, err := regexp.Compile(s); err != nil {
		return "", []PresetFieldError{{
			Field:   "pattern",
			Code:    "invalid_regex",
			Message: "pattern must be a valid RE2 regular expression",
		}}
	}
	return s, nil
}

func readOptionalConversationID(fields map[string]any) (string, []PresetFieldError) {
	raw, exists := fields["conversation_id"]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   "conversation_id",
			Code:    "invalid_type",
			Message: "conversation_id must be a string",
		}}
	}
	trimmed := strings.TrimPrefix(strings.TrimSpace(s), "conv:")
	if trimmed == "" {
		return "", nil
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return "", []PresetFieldError{{
			Field:   "conversation_id",
			Code:    "invalid_uuid",
			Message: "conversation_id must be a valid conversation UUID (or conv:<uuid>)",
		}}
	}
	return parsed.String(), nil
}

func readEnumField(fields map[string]any, spec PresetField) (string, []PresetFieldError) {
	def, _ := spec.Default.(string)
	raw, exists := fields[spec.Name]
	if !exists || raw == nil {
		return def, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", []PresetFieldError{{
			Field:   spec.Name,
			Code:    "invalid_type",
			Message: spec.Name + " must be a string",
		}}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return def, nil
	}
	for _, allowed := range spec.Enum {
		if trimmed == allowed {
			return trimmed, nil
		}
	}
	return "", []PresetFieldError{{
		Field:   spec.Name,
		Code:    "invalid_enum",
		Message: fmt.Sprintf("%s must be one of: %s", spec.Name, strings.Join(spec.Enum, ", ")),
	}}
}

func validateSafeText(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("value must be valid UTF-8")
	}
	for _, r := range s {
		if r == 0 || !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return errors.New("value must contain only printable characters")
		}
	}
	return nil
}

// celStringLiteral encodes s as a double-quoted CEL string literal, escaping
// backslashes, quotes, and non-printable bytes deterministically.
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
