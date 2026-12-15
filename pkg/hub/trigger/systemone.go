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

package trigger

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// Trigger System One content environment v1 field names and bounds
// (t2-p2-trigger-binding-amendment.md §2.1).
const (
	SystemOneEnvVersion           = 1
	SystemOneEnvMaxTotalBytes     = 32 * 1024
	SystemOneFieldEventType       = "event.type"
	SystemOneFieldEventSourceKind = "event.source_kind"
	SystemOneFieldEventSubject    = "event.subject"
	SystemOneFieldEventAttributes = "event.attributes"
	SystemOneFieldEventPayload    = "event.payload"
	SystemOneMaxEventTypeBytes    = 128
	SystemOneMaxSourceKindBytes   = 32
	SystemOneMaxEventSubjectBytes = 256
	SystemOneMaxAttributesBytes   = 8192
	SystemOneMaxEventPayloadBytes = 24576

	// Chat-scoped System One content environment ("trigger_chat") v1 field names
	// and bounds, mirroring the rulefacts ScopeTriggerChat CEL paths verbatim
	// (ptone/scion#11605). Untrusted display names (event.actor.attributes.name,
	// conversation name) are intentionally omitted.
	SystemOneFieldMessageBody      = "event.message.body"
	SystemOneFieldMessageKind      = "event.message.kind"
	SystemOneFieldMessageType      = "event.message.type"
	SystemOneFieldConversationID   = "event.message.context.conversation.id"
	SystemOneFieldConversationKind = "event.message.context.conversation.kind"
	SystemOneFieldActorKind        = "event.actor.kind"
	SystemOneFieldActorID          = "event.actor.id"
	SystemOneFieldActorSlug        = "event.actor.slug"
	SystemOneFieldMentions         = "event.message.context.mentions"

	SystemOneMaxMessageBodyBytes      = rulefacts.MaxBodyBytes // 16 KiB
	SystemOneMaxMessageKindBytes      = 32
	SystemOneMaxMessageTypeBytes      = 32
	SystemOneMaxConversationIDBytes   = 64
	SystemOneMaxConversationKindBytes = 32
	SystemOneMaxActorKindBytes        = 32
	SystemOneMaxActorIDBytes          = 64
	SystemOneMaxActorSlugBytes        = 128
	SystemOneMaxMentionsBytes         = 2048

	// Agent-lifecycle-scoped System One content environment ("trigger_agent") v1
	// field names and bounds, mirroring rulefacts ScopeTriggerAgent CEL paths
	// verbatim (ptone/scion#11882). All values are hub-derived and trusted;
	// event.cause.depth is serialized as canonical base-10 text (default "0")
	// because spec.FieldKind has only text and json.
	SystemOneFieldAgentID               = "event.agent.id"
	SystemOneFieldAgentSlug             = "event.agent.slug"
	SystemOneFieldAgentTemplate         = "event.agent.template"
	SystemOneFieldAgentParentID         = "event.agent.parent_id"
	SystemOneFieldAgentStage            = "event.agent.stage"
	SystemOneFieldAgentTransition       = "event.agent.transition"
	SystemOneFieldAgentActivity         = "event.agent.activity"
	SystemOneFieldAgentPreviousActivity = "event.agent.previous_activity"
	SystemOneFieldAgentStopKind         = "event.agent.stop_kind"
	SystemOneFieldAgentErrorCode        = "event.agent.error_code"
	SystemOneFieldAgentDeleteMode       = "event.agent.delete_mode"
	SystemOneFieldCauseDepth            = "event.cause.depth"
	SystemOneFieldCauseFireID           = "event.cause.fire_id"
	SystemOneFieldCauseTriggerID        = "event.cause.trigger_id"

	SystemOneMaxAgentIDBytes               = 128
	SystemOneMaxAgentSlugBytes             = 128
	SystemOneMaxAgentTemplateBytes         = 128
	SystemOneMaxAgentParentIDBytes         = 128
	SystemOneMaxAgentStageBytes            = 32
	SystemOneMaxAgentTransitionBytes       = 32
	SystemOneMaxAgentActivityBytes         = 32
	SystemOneMaxAgentPreviousActivityBytes = 32
	SystemOneMaxAgentStopKindBytes         = 32
	SystemOneMaxAgentErrorCodeBytes        = 32
	SystemOneMaxAgentDeleteModeBytes       = 32
	SystemOneMaxCauseDepthBytes            = 8
	SystemOneMaxCauseFireIDBytes           = 128
	SystemOneMaxCauseTriggerIDBytes        = 128

	ErrFireAgentSystemOneNotAllow = "agent not allowed to evaluate system_one rules"
	AuditReasonAgentNotAllowed    = "agent_not_allowed"
)

// SystemOneContentEnv returns the v1 System One ContentEnvironment for the
// "trigger" consumer (t2-p2-trigger-binding-amendment.md §2.1).
//
// Dynamic choice sets are omitted (P2 refuses them). Nothing from the trigger
// definition, endpoint secret, action payload, or authority is exposed.
//
// Note on event.attributes (L2): event.attributes contains hub-set transport
// and sender metadata, including the client IP (`remote_ip`) and sender
// attribution (for example `sender: agent:<id>` on hub_token endpoints). When
// a System One element selects `event.attributes` in its `inputs`, those values
// are sent to the external model provider.
func SystemOneContentEnv() spec.ContentEnvironment {
	return spec.ContentEnvironment{
		Name:    triggerrule.EnvironmentName,
		Version: SystemOneEnvVersion,
		Fields: []spec.FieldDecl{
			{
				Name:     SystemOneFieldEventType,
				Kind:     spec.FieldKindText,
				MaxBytes: SystemOneMaxEventTypeBytes,
				Trust:    spec.TrustUntrusted,
			},
			{
				Name:     SystemOneFieldEventSourceKind,
				Kind:     spec.FieldKindText,
				MaxBytes: SystemOneMaxSourceKindBytes,
				Trust:    spec.TrustTrusted,
			},
			{
				Name:     SystemOneFieldEventSubject,
				Kind:     spec.FieldKindText,
				MaxBytes: SystemOneMaxEventSubjectBytes,
				Trust:    spec.TrustUntrusted,
			},
			{
				Name:     SystemOneFieldEventAttributes,
				Kind:     spec.FieldKindJSON,
				MaxBytes: SystemOneMaxAttributesBytes,
				Trust:    spec.TrustUntrusted,
			},
			{
				Name:     SystemOneFieldEventPayload,
				Kind:     spec.FieldKindJSON,
				MaxBytes: SystemOneMaxEventPayloadBytes,
				Trust:    spec.TrustUntrusted,
			},
		},
		MaxTotalBytes: SystemOneEnvMaxTotalBytes,
	}
}

// SystemOneChatContentEnv returns the v1 System One ContentEnvironment for
// chat-sourced triggers ("trigger_chat", owned by consumer "trigger"). It is a
// superset of SystemOneContentEnv() adding curated, bounded chat facts whose
// names mirror the rulefacts ScopeTriggerChat CEL paths verbatim
// (ptone/scion#11605).
func SystemOneChatContentEnv() spec.ContentEnvironment {
	base := SystemOneContentEnv()
	chatFields := []spec.FieldDecl{
		{
			Name:     SystemOneFieldMessageBody,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxMessageBodyBytes,
			Trust:    spec.TrustUntrusted,
		},
		{
			Name:     SystemOneFieldMessageKind,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxMessageKindBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldMessageType,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxMessageTypeBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldConversationID,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxConversationIDBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldConversationKind,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxConversationKindBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldActorKind,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxActorKindBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldActorID,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxActorIDBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldActorSlug,
			Kind:     spec.FieldKindText,
			MaxBytes: SystemOneMaxActorSlugBytes,
			Trust:    spec.TrustTrusted,
		},
		{
			Name:     SystemOneFieldMentions,
			Kind:     spec.FieldKindJSON,
			MaxBytes: SystemOneMaxMentionsBytes,
			Trust:    spec.TrustTrusted,
		},
	}
	fields := make([]spec.FieldDecl, 0, len(base.Fields)+len(chatFields))
	fields = append(fields, base.Fields...)
	fields = append(fields, chatFields...)
	return spec.ContentEnvironment{
		Name:          triggerrule.ChatEnvironmentName,
		Version:       SystemOneEnvVersion,
		Fields:        fields,
		MaxTotalBytes: SystemOneEnvMaxTotalBytes,
	}
}

// SystemOneAgentContentEnv returns the v1 System One ContentEnvironment for
// agent_lifecycle-sourced triggers ("trigger_agent", owned by consumer
// "trigger"). It is a superset of SystemOneContentEnv() adding curated,
// bounded, hub-derived agent and cause fields whose names mirror the rulefacts
// ScopeTriggerAgent CEL paths verbatim (ptone/scion#11882).
func SystemOneAgentContentEnv() spec.ContentEnvironment {
	base := SystemOneContentEnv()
	agentFields := []spec.FieldDecl{
		{Name: SystemOneFieldAgentID, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentIDBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentSlug, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentSlugBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentTemplate, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentTemplateBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentParentID, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentParentIDBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentStage, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentStageBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentTransition, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentTransitionBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentActivity, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentActivityBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentPreviousActivity, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentPreviousActivityBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentStopKind, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentStopKindBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentErrorCode, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentErrorCodeBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldAgentDeleteMode, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxAgentDeleteModeBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldCauseDepth, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxCauseDepthBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldCauseFireID, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxCauseFireIDBytes, Trust: spec.TrustTrusted},
		{Name: SystemOneFieldCauseTriggerID, Kind: spec.FieldKindText, MaxBytes: SystemOneMaxCauseTriggerIDBytes, Trust: spec.TrustTrusted},
	}
	fields := make([]spec.FieldDecl, 0, len(base.Fields)+len(agentFields))
	fields = append(fields, base.Fields...)
	fields = append(fields, agentFields...)
	return spec.ContentEnvironment{
		Name:          triggerrule.AgentEnvironmentName,
		Version:       SystemOneEnvVersion,
		Fields:        fields,
		MaxTotalBytes: SystemOneEnvMaxTotalBytes,
	}
}

// SystemOneContentEnvFor returns the System One ContentEnvironment for
// sourceKind using triggerrule.EnvironmentNameForSourceKind as the single
// source-kind predicate: SystemOneChatContentEnv() for chat triggers,
// SystemOneAgentContentEnv() for agent_lifecycle triggers, and
// SystemOneContentEnv() for all other sources.
func SystemOneContentEnvFor(sourceKind string) spec.ContentEnvironment {
	switch triggerrule.EnvironmentNameForSourceKind(sourceKind) {
	case triggerrule.ChatEnvironmentName:
		return SystemOneChatContentEnv()
	case triggerrule.AgentEnvironmentName:
		return SystemOneAgentContentEnv()
	default:
		return SystemOneContentEnv()
	}
}

// BuildSystemOneInput constructs the bounded, once-per-event systemone.Input
// from ev exposing ONLY the v1 trigger content environment fields. The runtime
// selects only fields declared in each compiled element's inputs (and applies
// any payload_paths narrowing).
func BuildSystemOneInput(ev hubfire.FireEvent) systemone.Input {
	attrsJSON := "{}"
	if len(ev.Attributes) > 0 {
		if b, err := json.Marshal(ev.Attributes); err == nil {
			attrsJSON = string(b)
		}
	}
	fields := []provider.InputField{
		{
			Name:  SystemOneFieldEventType,
			Kind:  spec.FieldKindText,
			Value: ev.Type,
			Trust: spec.TrustUntrusted,
		},
		{
			Name:  SystemOneFieldEventSourceKind,
			Kind:  spec.FieldKindText,
			Value: ev.SourceKind,
			Trust: spec.TrustTrusted,
		},
		{
			Name:  SystemOneFieldEventSubject,
			Kind:  spec.FieldKindText,
			Value: ev.Subject,
			Trust: spec.TrustUntrusted,
		},
		{
			Name:  SystemOneFieldEventAttributes,
			Kind:  spec.FieldKindJSON,
			Value: attrsJSON,
			Trust: spec.TrustUntrusted,
		},
	}
	if trimmed := bytes.TrimSpace(ev.Payload); len(trimmed) > 0 {
		if canonical, ok := canonicalizeJSONBytes(trimmed); ok {
			fields = append(fields, provider.InputField{
				Name:  SystemOneFieldEventPayload,
				Kind:  spec.FieldKindJSON,
				Value: canonical,
				Trust: spec.TrustUntrusted,
			})
		}
	}
	switch triggerrule.EnvironmentNameForSourceKind(ev.SourceKind) {
	case triggerrule.ChatEnvironmentName:
		fields = appendChatSystemOneFields(fields, ev)
	case triggerrule.AgentEnvironmentName:
		fields = appendAgentSystemOneFields(fields, ev)
	}
	return systemone.Input{Fields: fields}
}

type systemOneChatMentions struct {
	AgentIDs []string `json:"agent_ids"`
	UserIDs  []string `json:"user_ids"`
}

func appendChatSystemOneFields(fields []provider.InputField, ev hubfire.FireEvent) []provider.InputField {
	if len(bytes.TrimSpace(ev.FactsJSON)) == 0 {
		slog.Warn("trigger: chat facts snapshot missing for system_one input; omitting chat fields",
			"event_id", ev.ID,
		)
		return fields
	}
	maxFacts := ev.MaxFactsBytes
	if maxFacts <= 0 {
		maxFacts = store.MaxTriggerEventFactsBytes
	}
	objs, err := rulefacts.UnmarshalTriggerChatSnapshot(ev.FactsJSON, maxFacts)
	if err != nil {
		reason := "snapshot_invalid"
		if errors.Is(err, rulefacts.ErrTriggerChatSnapshotTooLarge) {
			reason = "snapshot_too_large"
		}
		slog.Warn("trigger: chat facts snapshot rejected for system_one input; omitting chat fields",
			"event_id", ev.ID,
			"reason", reason,
			"bytes", len(ev.FactsJSON),
			"max_bytes", maxFacts,
		)
		return fields
	}

	if msgObj := objs["message"]; msgObj != nil {
		if body, ok := objectStringField(msgObj, "body"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldMessageBody, spec.FieldKindText, body, SystemOneMaxMessageBodyBytes, spec.TrustUntrusted)
		}
		if kind, ok := objectStringField(msgObj, "kind"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldMessageKind, spec.FieldKindText, kind, SystemOneMaxMessageKindBytes, spec.TrustTrusted)
		}
		if msgType, ok := objectStringField(msgObj, "type"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldMessageType, spec.FieldKindText, msgType, SystemOneMaxMessageTypeBytes, spec.TrustTrusted)
		}
		if ctxObj := objectSubObject(msgObj, "context"); ctxObj != nil {
			if convObj := objectSubObject(ctxObj, "conversation"); convObj != nil {
				if convID, ok := objectStringField(convObj, "id"); ok {
					fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldConversationID, spec.FieldKindText, convID, SystemOneMaxConversationIDBytes, spec.TrustTrusted)
				}
				if convKind, ok := objectStringField(convObj, "kind"); ok {
					fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldConversationKind, spec.FieldKindText, convKind, SystemOneMaxConversationKindBytes, spec.TrustTrusted)
				}
			}
			if mentionsObj := objectSubObject(ctxObj, "mentions"); mentionsObj != nil {
				agentIDs, _ := objectStringSliceField(mentionsObj, "agent_ids")
				userIDs, _ := objectStringSliceField(mentionsObj, "user_ids")
				if agentIDs == nil {
					agentIDs = []string{}
				}
				if userIDs == nil {
					userIDs = []string{}
				}
				if b, mErr := json.Marshal(systemOneChatMentions{
					AgentIDs: agentIDs,
					UserIDs:  userIDs,
				}); mErr == nil {
					fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldMentions, spec.FieldKindJSON, string(b), SystemOneMaxMentionsBytes, spec.TrustTrusted)
				}
			}
		}
	}

	if actorObj := objs["actor"]; actorObj != nil {
		if kind, ok := objectStringField(actorObj, "kind"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldActorKind, spec.FieldKindText, kind, SystemOneMaxActorKindBytes, spec.TrustTrusted)
		}
		if id, ok := objectStringField(actorObj, "id"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldActorID, spec.FieldKindText, id, SystemOneMaxActorIDBytes, spec.TrustTrusted)
		}
		if slug, ok := objectStringField(actorObj, "slug"); ok {
			fields = appendBoundedChatField(fields, ev.ID, SystemOneFieldActorSlug, spec.FieldKindText, slug, SystemOneMaxActorSlugBytes, spec.TrustTrusted)
		}
	}

	return fields
}

var systemOneAgentStringFields = []struct {
	attrKey   string
	fieldName string
	maxBytes  int
}{
	{attrKey: "agent_id", fieldName: SystemOneFieldAgentID, maxBytes: SystemOneMaxAgentIDBytes},
	{attrKey: "agent_slug", fieldName: SystemOneFieldAgentSlug, maxBytes: SystemOneMaxAgentSlugBytes},
	{attrKey: "template", fieldName: SystemOneFieldAgentTemplate, maxBytes: SystemOneMaxAgentTemplateBytes},
	{attrKey: "parent_agent_id", fieldName: SystemOneFieldAgentParentID, maxBytes: SystemOneMaxAgentParentIDBytes},
	{attrKey: "stage", fieldName: SystemOneFieldAgentStage, maxBytes: SystemOneMaxAgentStageBytes},
	{attrKey: "transition", fieldName: SystemOneFieldAgentTransition, maxBytes: SystemOneMaxAgentTransitionBytes},
	{attrKey: "activity", fieldName: SystemOneFieldAgentActivity, maxBytes: SystemOneMaxAgentActivityBytes},
	{attrKey: "previous_activity", fieldName: SystemOneFieldAgentPreviousActivity, maxBytes: SystemOneMaxAgentPreviousActivityBytes},
	{attrKey: "stop_kind", fieldName: SystemOneFieldAgentStopKind, maxBytes: SystemOneMaxAgentStopKindBytes},
	{attrKey: "error_code", fieldName: SystemOneFieldAgentErrorCode, maxBytes: SystemOneMaxAgentErrorCodeBytes},
	{attrKey: "delete_mode", fieldName: SystemOneFieldAgentDeleteMode, maxBytes: SystemOneMaxAgentDeleteModeBytes},
	{attrKey: "cause_fire_id", fieldName: SystemOneFieldCauseFireID, maxBytes: SystemOneMaxCauseFireIDBytes},
	{attrKey: "cause_trigger_id", fieldName: SystemOneFieldCauseTriggerID, maxBytes: SystemOneMaxCauseTriggerIDBytes},
}

func appendAgentSystemOneFields(fields []provider.InputField, ev hubfire.FireEvent) []provider.InputField {
	for _, specField := range systemOneAgentStringFields {
		if v := strings.TrimSpace(ev.Attributes[specField.attrKey]); v != "" {
			fields = appendBoundedTriggerField(fields, "agent_lifecycle", ev.ID, specField.fieldName, spec.FieldKindText, v, specField.maxBytes, spec.TrustTrusted)
		}
	}
	depthStr := strconv.FormatInt(rulefacts.ParseCauseDepth(ev.Attributes["cause_depth"]), 10)
	fields = appendBoundedTriggerField(fields, "agent_lifecycle", ev.ID, SystemOneFieldCauseDepth, spec.FieldKindText, depthStr, SystemOneMaxCauseDepthBytes, spec.TrustTrusted)
	return fields
}

func appendBoundedChatField(
	fields []provider.InputField,
	eventID string,
	name string,
	kind spec.FieldKind,
	value string,
	maxBytes int,
	trust spec.TrustLabel,
) []provider.InputField {
	return appendBoundedTriggerField(fields, "chat", eventID, name, kind, value, maxBytes, trust)
}

func appendBoundedTriggerField(
	fields []provider.InputField,
	scopeLabel string,
	eventID string,
	name string,
	kind spec.FieldKind,
	value string,
	maxBytes int,
	trust spec.TrustLabel,
) []provider.InputField {
	if len(value) > maxBytes {
		slog.Warn("trigger: "+scopeLabel+" system_one input field exceeds max_bytes; omitting field",
			"event_id", eventID,
			"field", name,
			"bytes", len(value),
			"max_bytes", maxBytes,
		)
		return fields
	}
	return append(fields, provider.InputField{
		Name:  name,
		Kind:  kind,
		Value: value,
		Trust: trust,
	})
}

func objectStringField(obj *rulefacts.Object, name string) (string, bool) {
	if obj == nil {
		return "", false
	}
	v, ok := obj.Get(name)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func objectSubObject(obj *rulefacts.Object, name string) *rulefacts.Object {
	if obj == nil {
		return nil
	}
	v, ok := obj.Get(name)
	if !ok {
		return nil
	}
	sub, _ := v.(*rulefacts.Object)
	return sub
}

func objectStringSliceField(obj *rulefacts.Object, name string) ([]string, bool) {
	if obj == nil {
		return nil, false
	}
	v, ok := obj.Get(name)
	if !ok {
		return nil, false
	}
	switch xs := v.(type) {
	case []string:
		return xs, true
	case []any:
		out := make([]string, 0, len(xs))
		for _, elem := range xs {
			s, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func canonicalizeJSONBytes(raw []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	if dec.More() {
		return "", false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// BuildSystemOneRequest wraps in with the hub-owned trigger's authorized
// ProjectID, RuleID, and AuthorizationRevision (t2-p2-trigger-binding-amendment
// §2.2). ProjectID is ALWAYS taken from tr.ProjectID, never from event payload,
// attributes, endpoint input, or caller claims.
func BuildSystemOneRequest(in systemone.Input, tr *store.Trigger) systemone.Request {
	if tr == nil {
		return systemone.Request{Input: in}
	}
	return systemone.Request{
		Input:     in,
		ProjectID: tr.ProjectID,
		RuleID:    tr.ID,
		Revision:  int64(tr.AuthorizationRevision),
	}
}

// SystemOneErrorProvenance recovers the compact content-free provenance
// projection from a System One evaluation error via systemone.EvaluationFrom
// (t2-p2-trigger-binding-amendment §2.7).
func SystemOneErrorProvenance(err error) map[string]any {
	eval, ok := systemone.EvaluationFrom(err)
	if !ok || eval == nil {
		return nil
	}
	return systemone.CompactRuleTraceProvenance(eval)
}

// HasSystemOneMatchRule reports whether rules contains at least one element
// using the "system_one" dialect.
func HasSystemOneMatchRule(rules []triggerrule.Rule) bool {
	for _, r := range rules {
		if strings.TrimSpace(r.Dialect) == systemone.DialectName {
			return true
		}
	}
	return false
}

// IsAgentInitiatedTrigger reports whether tr's recorded authorizing principal
// is an agent (ptone decision D2: no agent-authored System One elements in v1).
func IsAgentInitiatedTrigger(tr *store.Trigger) bool {
	if tr == nil {
		return false
	}
	if tr.InitiatorCredentialKind == store.InitiatorCredentialKindAgent {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(tr.InitiatorPrincipalKind), "agent")
}

func anyMatchingCandidateHasSystemOne(candidates []store.Trigger, eventType string) bool {
	for i := range candidates {
		tr := &candidates[i]
		if !triggerrule.MatchTypes(tr.MatchTypes, eventType) {
			continue
		}
		rules, err := MatchRules(*tr)
		if err != nil {
			continue
		}
		if HasSystemOneMatchRule(rules) {
			return true
		}
	}
	return false
}
