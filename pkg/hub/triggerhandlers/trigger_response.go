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
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// Fail-closed response serializers for webhook endpoints, triggers, and
// trigger fires (ptone/scion#8028).
//
// WebhookEndpointResponse never carries the signing secret; only
// WebhookEndpointCreatedResponse (written once on POST /webhook-endpoints)
// includes it. TriggerResponse never embeds store.Trigger and never exposes
// stored initiator attribution, credential snapshots, frozen authority
// ceilings, or fixture provenance stamps.

// WebhookEndpointBoundAgent identifies the agent an endpoint is bound to (§4.1).
type WebhookEndpointBoundAgent struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// WebhookEndpointRateLimitSpec configures per-endpoint ingress token-bucket
// limits bounded by hub constants (Stage 2 §7.4). Zero values mean hub defaults.
type WebhookEndpointRateLimitSpec struct {
	PerSecond int `json:"perSecond,omitempty"`
	Burst     int `json:"burst,omitempty"`
}

// WebhookEndpointTestInfo describes dry-run / live test capabilities and
// editable sample payloads for a webhook endpoint (returned on GET only).
type WebhookEndpointTestInfo struct {
	Live    bool            `json:"live"`
	Samples []source.Sample `json:"samples"`
}

// WebhookEndpointResponse is the API representation of a webhook endpoint on
// GET and LIST routes. It never includes the signing secret.
type WebhookEndpointResponse struct {
	ID                  string                        `json:"id"`
	ProjectID           string                        `json:"projectId"`
	Name                string                        `json:"name"`
	Description         string                        `json:"description,omitempty"`
	URL                 string                        `json:"url"`
	AuthMode            string                        `json:"auth"`
	AllowProjectAgents  bool                          `json:"allowProjectAgents,omitempty"`
	SignatureMode       string                        `json:"signatureMode"`
	RoutingHints        *store.WebhookRoutingHints    `json:"routingHints,omitempty"`
	MaxBodyBytes        int                           `json:"maxBodyBytes"`
	RateLimit           *WebhookEndpointRateLimitSpec `json:"rateLimit,omitempty"`
	ReplayWindowSeconds int                           `json:"replayWindowSeconds"`
	SecretVersion       int                           `json:"secretVersion"`
	SecretRotatedAt     *time.Time                    `json:"secretRotatedAt,omitempty"`
	ConfigVersion       int                           `json:"configVersion"`
	Status              string                        `json:"status"`
	BoundAgent          *WebhookEndpointBoundAgent    `json:"boundAgent,omitempty"`
	BoundLifetime       string                        `json:"boundLifetime,omitempty"`
	LastReceivedAt      *time.Time                    `json:"lastReceivedAt,omitempty"`
	ReceiveCount        int                           `json:"receiveCount"`
	RejectCount         int                           `json:"rejectCount"`
	CreatedBy           string                        `json:"createdBy,omitempty"`
	CreatedAt           time.Time                     `json:"createdAt"`
	UpdatedAt           time.Time                     `json:"updatedAt"`
	Test                *WebhookEndpointTestInfo      `json:"test,omitempty"`
}

// WebhookEndpointCreatedResponse is returned once on POST /webhook-endpoints.
// When defaultTrigger was supplied, TriggerID and Trigger describe the default
// message trigger created in the same transaction.
type WebhookEndpointCreatedResponse struct {
	WebhookEndpointResponse
	Secret    string           `json:"secret,omitempty"`
	TriggerID string           `json:"triggerId,omitempty"`
	Trigger   *TriggerResponse `json:"trigger,omitempty"`
}

// WebhookEndpointRotatedResponse is returned once on POST /webhook-endpoints/{id}/rotate-secret.
type WebhookEndpointRotatedResponse struct {
	WebhookEndpointResponse
	Secret             string    `json:"secret"`
	GraceWindowExpires time.Time `json:"graceWindowExpires,omitzero"`
}

// ListWebhookEndpointsResponse is the paginated response of GET /webhook-endpoints.
type ListWebhookEndpointsResponse struct {
	Scope      string                    `json:"scope,omitempty"`
	Endpoints  []WebhookEndpointResponse `json:"endpoints"`
	NextCursor string                    `json:"nextCursor,omitempty"`
	TotalCount int                       `json:"totalCount"`
	ServerTime time.Time                 `json:"serverTime"`
}

// TriggerSourceSpec identifies the event source of a trigger.
type TriggerSourceSpec struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// TriggerMatchRuleSpec is one dialect-tagged rule element in a trigger's ordered match list.
type TriggerMatchRuleSpec struct {
	Dialect string `json:"dialect"`
	Expr    string `json:"expr"`
}

// TriggerMatchSpec holds the event-type filter and ordered match rule list.
// On requests, scalar Dialect/Expr is sugar for a single-element Rules list;
// on responses, Rules is always populated ([] when empty) and Dialect/Expr are
// mirrored only when len(Rules) == 1 (mixed-rule-arrays §2.2). RulesBroken is
// a content-free response-only flag set when stored match_rules is corrupt.
type TriggerMatchSpec struct {
	Types       []string               `json:"types,omitempty"`
	Dialect     string                 `json:"dialect,omitempty"`
	Expr        string                 `json:"expr,omitempty"`
	Rules       []TriggerMatchRuleSpec `json:"rules"`
	Form        json.RawMessage        `json:"form,omitempty"`
	RulesBroken bool                   `json:"rulesBroken,omitempty"`
}

// TriggerActionSpec holds the action executed when a trigger matches.
type TriggerActionSpec struct {
	Type               string                               `json:"type"`
	AgentID            string                               `json:"agentId,omitempty"`
	AgentName          string                               `json:"agentName,omitempty"`
	Message            string                               `json:"message,omitempty"`
	Interrupt          bool                                 `json:"interrupt,omitempty"`
	Plain              bool                                 `json:"plain,omitempty"`
	Wake               bool                                 `json:"wake,omitempty"`
	Offline            string                               `json:"offline,omitempty"`
	QueueTTLSeconds    int                                  `json:"queueTtlSeconds,omitempty"`
	History            *firepayload.MessageHistorySpec      `json:"history,omitempty"`
	NameConflict       string                               `json:"nameConflict,omitempty"`
	Template           string                               `json:"template,omitempty"`
	Task               string                               `json:"task,omitempty"`
	Branch             string                               `json:"branch,omitempty"`
	Labels             map[string]string                    `json:"labels,omitempty"`
	Ephemeral          bool                                 `json:"ephemeral,omitempty"`
	GithubToken        string                               `json:"githubToken,omitempty"`
	AgentRole          string                               `json:"agentRole,omitempty"`
	AgentRoleSource    string                               `json:"agentRoleSource,omitempty"`
	EffectiveAgentRole string                               `json:"effectiveAgentRole,omitempty"`
	ReuseMessage       string                               `json:"reuseMessage,omitempty"`
	AckComment         *firepayload.DispatchAgentAckComment `json:"ackComment,omitempty"`
	UntrustedVars      []string                             `json:"untrustedVars,omitempty"`
	NoAuth             bool                                 `json:"noAuth,omitempty"`

	// github.comment action fields (Stage 3 §7.1).
	Body          string `json:"body,omitempty"`
	Target        string `json:"target,omitempty"`
	ReplyInThread bool   `json:"replyInThread,omitempty"`

	// exec action fields (Stage 2 P8, ptone/scion#8241).
	// Command is revealed ONLY to callers holding live agent.attach on the
	// target agent; otherwise CommandRedacted is true with Argc and CommandSHA256.
	Command           []string `json:"command,omitempty"`
	TimeoutSeconds    int      `json:"timeoutSeconds,omitempty"`
	ContextAttributes []string `json:"contextAttributes,omitempty"`
	CommandRedacted   bool     `json:"commandRedacted,omitempty"`
	Argc              int      `json:"argc,omitempty"`
	CommandSHA256     string   `json:"commandSha256,omitempty"`

	// react action fields (ptone/scion#12066).
	Emoji     string            `json:"emoji,omitempty"`
	EmojiName string            `json:"emojiName,omitempty"`
	ByAnswer  map[string]string `json:"by_answer,omitempty"`

	// unknownFields records any unrecognised JSON keys present when decoding a
	// react action so validateActionSpecFields enforces a strict allowlist at
	// the HTTP authoring boundary.
	unknownFields []string
}

// UnmarshalJSON decodes TriggerActionSpec and, for react actions, records any
// unknown top-level JSON keys so authoring rejects them with 400.
func (s *TriggerActionSpec) UnmarshalJSON(data []byte) error {
	type alias TriggerActionSpec
	var dec alias
	if err := json.Unmarshal(data, &dec); err != nil {
		return err
	}
	*s = TriggerActionSpec(dec)
	if s.Type == store.TriggerActionReact {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err == nil {
			for k := range raw {
				if k != "type" && k != "emoji" && k != "emojiName" && k != "by_answer" {
					s.unknownFields = append(s.unknownFields, k)
				}
			}
			sort.Strings(s.unknownFields)
		}
	}
	return nil
}

// TriggerSubjectSpec configures per-subject handling for a trigger.
type TriggerSubjectSpec struct {
	Dialect        string `json:"dialect,omitempty"`
	Expr           string `json:"expr,omitempty"`
	Mode           string `json:"mode,omitempty"`
	CoalesceWindow string `json:"coalesce_window,omitempty"`
}

// TriggerNotifySpec configures failure notifications on a trigger definition
// (Stage 2 §10, matching web/src/components/triggers/types.ts TriggerNotifySpec).
type TriggerNotifySpec struct {
	OnOutcomes []string `json:"onOutcomes,omitempty"`
	UserNotice *bool    `json:"userNotice,omitempty"`
	AgentID    string   `json:"agentId,omitempty"`
	AgentName  string   `json:"agentName,omitempty"`
}

// TriggerLintWarning is an advisory (non-blocking) authoring warning returned
// on trigger create/update responses (e.g. dyn() on a declared object type,
// ptone/scion#10022). It never prevents a trigger from being saved or run.
type TriggerLintWarning struct {
	Slot    string `json:"slot"`
	Element int    `json:"element,omitempty"`
	Code    string `json:"code"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message"`
}

// TriggerResponse is the API representation of a trigger definition.
type TriggerResponse struct {
	ID                      string               `json:"id"`
	ProjectID               string               `json:"projectId"`
	Name                    string               `json:"name"`
	Description             string               `json:"description,omitempty"`
	Source                  TriggerSourceSpec    `json:"source"`
	Match                   TriggerMatchSpec     `json:"match"`
	Action                  TriggerActionSpec    `json:"action,omitzero"`
	Actions                 []TriggerActionSpec  `json:"actions"`
	ActionsBroken           bool                 `json:"actionsBroken,omitempty"`
	Subject                 TriggerSubjectSpec   `json:"subject"`
	MaxFiresPerMinute       int                  `json:"maxFiresPerMinute,omitempty"`
	MaxConcurrentDispatches int                  `json:"maxConcurrentDispatches,omitempty"`
	MaxEventAgeSeconds      int                  `json:"maxEventAgeSeconds,omitempty"`
	IncludeAgentMessages    bool                 `json:"includeAgentMessages,omitempty"`
	Notify                  *TriggerNotifySpec   `json:"notify,omitempty"`
	Status                  string               `json:"status"`
	StatusReason            string               `json:"statusReason,omitempty"`
	Revision                int64                `json:"revision"`
	AuthorizationRevision   int                  `json:"authorizationRevision"`
	LastFireAt              *time.Time           `json:"lastFireAt,omitempty"`
	LastFireStatus          string               `json:"lastFireStatus,omitempty"`
	LastFireError           string               `json:"lastFireError,omitempty"`
	FireCount               int                  `json:"fireCount"`
	ErrorCount              int                  `json:"errorCount"`
	ConsecutiveErrorCount   int                  `json:"consecutiveErrorCount"`
	ConsecutiveErrorSince   *time.Time           `json:"consecutiveErrorSince,omitempty"`
	Warnings                []TriggerLintWarning `json:"warnings,omitempty"`
	CreatedBy               string               `json:"createdBy,omitempty"`
	CreatedAt               time.Time            `json:"createdAt"`
	UpdatedAt               time.Time            `json:"updatedAt"`
}

// ListTriggersResponse is the paginated response of GET /triggers.
type ListTriggersResponse struct {
	Scope        string              `json:"scope,omitempty"`
	Triggers     []TriggerResponse   `json:"triggers"`
	NextCursor   string              `json:"nextCursor,omitempty"`
	TotalCount   int                 `json:"totalCount"`
	ServerTime   time.Time           `json:"serverTime"`
	Capabilities *authz.Capabilities `json:"_capabilities,omitempty"`
}

// TriggerRuleTraceElement is one executed element in a trigger fire's
// content-free rule evaluation trace (mixed-rule-arrays §5).
type TriggerRuleTraceElement struct {
	Index      int    `json:"i"`
	Dialect    string `json:"dialect"`
	Class      string `json:"class"`
	Reason     string `json:"reason,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Provenance string `json:"provenance,omitempty"`
}

// TriggerRuleTrace is the fail-closed API projection of trigger_fires.rule_trace
// (mixed-rule-arrays §5). Decoding into explicit typed fields prevents unknown
// JSON keys from passing through the serializer.
type TriggerRuleTrace struct {
	Elements          []TriggerRuleTraceElement `json:"elements"`
	Unexecuted        []int                     `json:"unexecuted,omitempty"`
	BudgetRemainingMs *int64                    `json:"budget_remaining_ms,omitempty"`
}

// TriggerFireResponse is the API representation of a trigger fire record.
type TriggerFireResponse struct {
	ID               string                   `json:"id"`
	TriggerID        string                   `json:"triggerId"`
	EventID          string                   `json:"eventId"`
	ProjectID        string                   `json:"projectId"`
	ActionIndex      int                      `json:"actionIndex"`
	Subject          string                   `json:"subject,omitempty"`
	ActionType       string                   `json:"actionType,omitempty"`
	Status           string                   `json:"status"`
	ResultRef        string                   `json:"resultRef,omitempty"`
	DeliveredVia     string                   `json:"deliveredVia,omitempty"`
	TargetAgentID    string                   `json:"targetAgentId,omitempty"`
	WaitUntil        *time.Time               `json:"waitUntil,omitempty"`
	Attempts         int                      `json:"attempts,omitempty"`
	Error            string                   `json:"error,omitempty"`
	MatchedThrough   string                   `json:"matchedThrough,omitempty"`
	DecidedDialect   string                   `json:"decidedDialect,omitempty"`
	RuleTrace        *TriggerRuleTrace        `json:"ruleTrace,omitempty"`
	NotBefore        *time.Time               `json:"notBefore,omitempty"`
	DeferredAt       *time.Time               `json:"deferredAt,omitempty"`
	ExecSummary      *firepayload.ExecSummary `json:"execSummary,omitempty"`
	Facts            json.RawMessage          `json:"facts,omitempty"`
	HistoryIncluded  int                      `json:"historyIncluded,omitempty"`
	HistoryBytes     int                      `json:"historyBytes,omitempty"`
	HistoryTruncated bool                     `json:"historyTruncated,omitempty"`
	// Test is an informational badge only; an absent Test must not be treated as proof of a real delivery.
	Test       bool       `json:"test,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// ListTriggerFiresResponse is the paginated response of GET /triggers/{id}/history
// and GET /trigger-fires.
type ListTriggerFiresResponse struct {
	Scope      string                `json:"scope,omitempty"`
	Fires      []TriggerFireResponse `json:"fires"`
	NextCursor string                `json:"nextCursor,omitempty"`
	TotalCount int                   `json:"totalCount"`
	ServerTime time.Time             `json:"serverTime"`
}

// TriggerEventSummaryResponse is the API representation of a trigger event row
// on GET /trigger-events. It intentionally omits payload and headers (§10.1).
type TriggerEventSummaryResponse struct {
	ID           string              `json:"id"`
	ProjectID    string              `json:"projectId"`
	Source       TriggerSourceSpec   `json:"source"`
	Type         string              `json:"type"`
	Subject      string              `json:"subject"`
	DedupKey     string              `json:"dedupKey"`
	OccurredAt   time.Time           `json:"occurredAt"`
	ReceivedAt   time.Time           `json:"receivedAt"`
	Attributes   map[string]string   `json:"attributes,omitempty"`
	Lists        map[string][]string `json:"lists,omitempty"`
	PayloadRef   string              `json:"payloadRef,omitempty"`
	PayloadBytes int                 `json:"payloadBytes"`
	Status       string              `json:"status"`
	MatchCount   int                 `json:"matchCount"`
	FireCount    int                 `json:"fireCount"`
	Error        string              `json:"error,omitempty"`
	ProcessedAt  *time.Time          `json:"processedAt,omitempty"`
	CreatedAt    time.Time           `json:"createdAt"`
}

// ListTriggerEventsResponse is the paginated response of GET /trigger-events.
type ListTriggerEventsResponse struct {
	Scope      string                        `json:"scope,omitempty"`
	Events     []TriggerEventSummaryResponse `json:"events"`
	NextCursor string                        `json:"nextCursor,omitempty"`
	TotalCount int                           `json:"totalCount"`
	ServerTime time.Time                     `json:"serverTime"`
}

// TriggerEventDetailResponse is the API representation of GET /trigger-events/{id},
// including allow-listed headers and the raw JSON payload (§4.3, §10.1).
type TriggerEventDetailResponse struct {
	TriggerEventSummaryResponse
	Headers map[string]string       `json:"headers,omitempty"`
	Payload json.RawMessage         `json:"payload,omitempty"`
	Facts   json.RawMessage         `json:"facts,omitempty"`
	NoMatch *trigger.NoMatchSummary `json:"noMatch,omitempty"`
}

// BuildTriggerActionSpecRaw decodes a stored trigger action payload without
// redacting exec argv. For internal re-authoring only (PATCH/resume); NEVER
// write its output to an HTTP response.
func BuildTriggerActionSpecRaw(actionType, rawPayload string) TriggerActionSpec {
	spec := buildTriggerActionSpec(nil, actionType, rawPayload)
	if actionType == store.TriggerActionExec && rawPayload != "" {
		var p firepayload.ScheduledExecPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.AgentID = p.AgentID
			spec.AgentName = p.AgentName
			spec.Command = append([]string(nil), p.Command...)
			spec.TimeoutSeconds = p.TimeoutSeconds
			spec.Wake = p.Wake
			if len(p.ContextAttributes) > 0 {
				spec.ContextAttributes = append([]string(nil), p.ContextAttributes...)
			}
			spec.CommandRedacted = false
			spec.Argc = 0
			spec.CommandSHA256 = ""
		}
	}
	return spec
}

func buildTriggerActionSpec(rev TriggerRevealer, actionType, rawPayload string) TriggerActionSpec {
	spec := TriggerActionSpec{Type: actionType}
	if rawPayload == "" {
		if actionType == store.TriggerActionExec {
			spec.CommandRedacted = true
		}
		return spec
	}
	// Fail-closed exec argv redaction: any row whose actionType is exec OR
	// whose stored payload carries exec content ("command"/"timeoutSeconds")
	// redacts argv unless rev confirms live agent.attach on the stored target.
	if actionType == store.TriggerActionExec || firepayload.PayloadHasExecContent(rawPayload) {
		var p firepayload.ScheduledExecPayload
		if err := json.Unmarshal([]byte(rawPayload), &p); err != nil {
			spec.CommandRedacted = true
			return spec
		}
		spec.AgentID = p.AgentID
		spec.AgentName = p.AgentName
		spec.TimeoutSeconds = p.TimeoutSeconds
		if len(p.ContextAttributes) > 0 {
			spec.ContextAttributes = append([]string(nil), p.ContextAttributes...)
		}
		if rev != nil && rev.Reveals(p.AgentID) {
			if len(p.Command) > 0 {
				spec.Command = append([]string(nil), p.Command...)
			}
		} else {
			spec.CommandRedacted = true
			spec.Argc = len(p.Command)
			spec.CommandSHA256 = agentcontrol.ExecArgvDigest(p.Command)
		}
		return spec
	}
	switch actionType {
	case store.TriggerActionMessage:
		var p firepayload.MessageEventPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.AgentID = p.AgentID
			spec.AgentName = p.AgentName
			spec.Message = p.Message
			spec.Interrupt = p.Interrupt
			spec.Plain = p.Plain
			spec.Wake = p.Wake
			spec.Offline = p.Offline
			spec.QueueTTLSeconds = p.QueueTTLSeconds
			spec.Template = p.Template
			spec.GithubToken = p.GithubToken
			spec.AgentRole = p.AgentRole
			spec.AgentRoleSource = p.AgentRoleSource
			spec.NoAuth = p.NoAuth
			if len(p.UntrustedVars) > 0 {
				spec.UntrustedVars = append([]string(nil), p.UntrustedVars...)
			}
			if p.History != nil {
				cp := *p.History
				spec.History = &cp
			}
		}
	case store.TriggerActionDispatchAgent:
		var p firepayload.DispatchAgentEventPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.AgentName = p.AgentName
			spec.NameConflict = p.NameConflict
			spec.Template = p.Template
			spec.Task = p.Task
			spec.Branch = p.Branch
			spec.Labels = copyTriggerStringMap(p.Labels)
			spec.Ephemeral = p.Ephemeral
			spec.GithubToken = p.GithubToken
			spec.AgentRole = p.AgentRole
			spec.AgentRoleSource = p.AgentRoleSource
			spec.ReuseMessage = p.ReuseMessage
			if p.AckComment != nil {
				cp := *p.AckComment
				spec.AckComment = &cp
			}
			if len(p.UntrustedVars) > 0 {
				spec.UntrustedVars = append([]string(nil), p.UntrustedVars...)
			}
			spec.NoAuth = p.NoAuth
		}
	case store.TriggerActionGitHubComment:
		var p github.CommentActionPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.Body = p.Body
			spec.Target = p.Target
			spec.ReplyInThread = p.ReplyInThread
			if len(p.UntrustedVars) > 0 {
				spec.UntrustedVars = append([]string(nil), p.UntrustedVars...)
			}
		}
	case store.TriggerActionReact:
		var p struct {
			Emoji     string            `json:"emoji,omitempty"`
			EmojiName string            `json:"emojiName,omitempty"`
			ByAnswer  map[string]string `json:"by_answer,omitempty"`
		}
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.Emoji = p.Emoji
			spec.EmojiName = p.EmojiName
			if len(p.ByAnswer) > 0 {
				spec.ByAnswer = make(map[string]string, len(p.ByAnswer))
				for k, v := range p.ByAnswer {
					spec.ByAnswer[k] = v
				}
			}
		}
	}
	return spec
}

func BuildTriggerResponse(rev TriggerRevealer, tr store.Trigger) TriggerResponse {
	if rev == nil {
		rev = NoOpTriggerRevealer{}
	}
	types := make([]string, len(tr.MatchTypes))
	copy(types, tr.MatchTypes)
	normRules, rulesErr := TriggerMatchRules(tr)
	respRules := make([]TriggerMatchRuleSpec, len(normRules))
	for i, r := range normRules {
		respRules[i] = TriggerMatchRuleSpec{
			Dialect: r.Dialect,
			Expr:    r.Expr,
		}
	}
	matchSpec := TriggerMatchSpec{
		Types:       types,
		Rules:       respRules,
		RulesBroken: rulesErr != nil,
	}
	if trimmedForm := bytes.TrimSpace([]byte(tr.MatchForm)); len(trimmedForm) > 0 && trimmedForm[0] == '{' && json.Valid(trimmedForm) {
		matchSpec.Form = json.RawMessage(trimmedForm)
	}
	if rulesErr == nil && len(respRules) == 1 {
		matchSpec.Dialect = respRules[0].Dialect
		matchSpec.Expr = respRules[0].Expr
	}
	normActions, actionsErr := TriggerActions(tr)
	respActions := make([]TriggerActionSpec, len(normActions))
	for i, a := range normActions {
		spec := buildTriggerActionSpec(rev, a.Type, a.Payload)
		if ActionSpecIsDispatchClass(spec) {
			// Condition A (ptone/scion#9837): the Hub is the single source of
			// truth for githubToken normalization; GET/LIST/POST/PATCH/resume
			// return the effective token so clients echo verbatim.
			spec.GithubToken = rev.ResolveEffectiveDispatchGitHubToken(spec.GithubToken, tr.SourceKind)
			// O-a (ptone/scion#9837): expose the live effective role (min of
			// stored role and live caps for defaulted roles) beside the stored
			// role so lowered caps are visible without rewriting stored state.
			spec.EffectiveAgentRole = rev.EffectiveDispatchAgentRole(tr, spec)
		}
		respActions[i] = spec
	}
	var mirroredAction TriggerActionSpec
	if actionsErr == nil && len(respActions) == 1 {
		mirroredAction = respActions[0]
	} else if actionsErr != nil && (tr.ActionType == store.TriggerActionExec || firepayload.PayloadHasExecContent(tr.ActionPayload)) {
		mirroredAction = TriggerActionSpec{
			Type:            tr.ActionType,
			CommandRedacted: true,
		}
	}
	var coalesceWindow string
	if tr.CoalesceWindowSeconds > 0 {
		coalesceWindow = (time.Duration(tr.CoalesceWindowSeconds) * time.Second).String()
	}
	var notifySpec *TriggerNotifySpec
	if tr.Notify != nil && !tr.Notify.IsEmpty() {
		ns := &TriggerNotifySpec{
			AgentID:   tr.Notify.AgentID,
			AgentName: tr.Notify.AgentName,
		}
		if len(tr.Notify.OnOutcomes) > 0 {
			ns.OnOutcomes = append([]string(nil), tr.Notify.OnOutcomes...)
		}
		if tr.Notify.UserNotice != nil {
			v := *tr.Notify.UserNotice
			ns.UserNotice = &v
		}
		notifySpec = ns
	}
	return TriggerResponse{
		ID:          tr.ID,
		ProjectID:   tr.ProjectID,
		Name:        tr.Name,
		Description: tr.Description,
		Source: TriggerSourceSpec{
			Kind: tr.SourceKind,
			ID:   tr.SourceID,
		},
		Match:         matchSpec,
		Action:        mirroredAction,
		Actions:       respActions,
		ActionsBroken: actionsErr != nil,
		Subject: TriggerSubjectSpec{
			Dialect:        tr.SubjectDialect,
			Expr:           tr.SubjectRule,
			Mode:           tr.SubjectMode,
			CoalesceWindow: coalesceWindow,
		},
		MaxFiresPerMinute:       tr.MaxFiresPerMinute,
		MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
		MaxEventAgeSeconds:      tr.MaxEventAgeSeconds,
		IncludeAgentMessages:    tr.IncludeAgentMessages,
		Notify:                  notifySpec,
		Status:                  tr.Status,
		StatusReason:            tr.StatusReason,
		Revision:                tr.Revision,
		AuthorizationRevision:   tr.AuthorizationRevision,
		LastFireAt:              tr.LastFireAt,
		LastFireStatus:          tr.LastFireStatus,
		LastFireError:           tr.LastFireError,
		FireCount:               tr.FireCount,
		ErrorCount:              tr.ErrorCount,
		ConsecutiveErrorCount:   tr.ConsecutiveErrorCount,
		ConsecutiveErrorSince:   tr.ConsecutiveErrorSince,
		CreatedBy:               tr.CreatedBy,
		CreatedAt:               tr.CreatedAt,
		UpdatedAt:               tr.UpdatedAt,
	}
}

func buildTriggerResponses(rev TriggerRevealer, triggers []store.Trigger) []TriggerResponse {
	out := make([]TriggerResponse, len(triggers))
	for i := range triggers {
		out[i] = BuildTriggerResponse(rev, triggers[i])
	}
	return out
}

func decodeTriggerFireRuleTrace(raw string) *TriggerRuleTrace {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var parsed TriggerRuleTrace
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	if parsed.Elements == nil {
		parsed.Elements = []TriggerRuleTraceElement{}
	}
	for i := range parsed.Elements {
		parsed.Elements[i].Dialect = triggerrule.SafeDialectName(parsed.Elements[i].Dialect)
	}
	return &parsed
}

func BuildTriggerFireResponse(tf store.TriggerFire) TriggerFireResponse {
	return buildTriggerFireResponseWithRun(tf, nil)
}

func buildTriggerFireResponseWithRun(tf store.TriggerFire, run *store.ScheduledExecRun) TriggerFireResponse {
	decidedDialect := ""
	if tf.DecidedDialect != "" {
		decidedDialect = triggerrule.SafeDialectName(tf.DecidedDialect)
	}
	resp := TriggerFireResponse{
		ID:               tf.ID,
		TriggerID:        tf.TriggerID,
		EventID:          tf.EventID,
		ProjectID:        tf.ProjectID,
		ActionIndex:      tf.ActionIndex,
		Subject:          tf.Subject,
		ActionType:       tf.ActionType,
		Status:           tf.Status,
		ResultRef:        tf.ResultRef,
		DeliveredVia:     tf.DeliveredVia,
		TargetAgentID:    tf.TargetAgentID,
		WaitUntil:        tf.WaitUntil,
		Attempts:         tf.Attempts,
		Error:            tf.Error,
		MatchedThrough:   tf.MatchedThrough,
		DecidedDialect:   decidedDialect,
		RuleTrace:        decodeTriggerFireRuleTrace(tf.RuleTrace),
		NotBefore:        tf.NotBefore,
		DeferredAt:       tf.DeferredAt,
		HistoryIncluded:  tf.HistoryIncluded,
		HistoryBytes:     tf.HistoryBytes,
		HistoryTruncated: tf.HistoryTruncated,
		StartedAt:        tf.StartedAt,
		FinishedAt:       tf.FinishedAt,
	}
	if run != nil && tf.ActionType == store.TriggerActionExec {
		resp.ExecSummary = &firepayload.ExecSummary{
			Outcome:     run.Outcome,
			ExitCode:    run.ExitCode,
			DurationMS:  run.DurationMS,
			OutputBytes: run.OutputBytes,
			StartedAt:   run.StartedAt,
			FinishedAt:  run.FinishedAt,
		}
	}
	return resp
}

func (svc Service) BuildTriggerFireResponses(ctx context.Context, fires []store.TriggerFire) []TriggerFireResponse {
	return svc.buildTriggerFireResponsesWithFacts(ctx, fires, true)
}

func (svc Service) buildTriggerFireResponsesWithFacts(ctx context.Context, fires []store.TriggerFire, hydrateChatFacts bool) []TriggerFireResponse {
	var st store.Store
	if svc.d != nil {
		st = svc.d.Store()
	}
	var execFireIDs []string
	for i := range fires {
		if fires[i].ActionType == store.TriggerActionExec {
			execFireIDs = append(execFireIDs, fires[i].ID)
		}
	}
	var runs map[string]store.ScheduledExecRun
	if len(execFireIDs) > 0 && st != nil {
		var err error
		if runs, err = st.ListScheduledExecRunsByFire(ctx, execFireIDs); err != nil {
			slog.WarnContext(ctx, "trigger fire response: exec run lookup failed", "error", err)
		}
	}
	out := make([]TriggerFireResponse, len(fires))
	// Hydrate TriggerFireResponse.Test via a single batch lookup when the store
	// implements store.TriggerEventTestMarkerStore (avoiding N+1 GetTriggerEvent
	// calls on non-chat trigger history). An absent Test (e.g. if the optional
	// batch lookup errors or is not implemented by a test fake) is informational
	// only — it controls UI/CLI TEST badge display and never gates authorization
	// or security decisions.
	var testEventIDs map[string]bool
	if ms, ok := st.(store.TriggerEventTestMarkerStore); ok && len(fires) > 0 {
		byProject := make(map[string][]string)
		seen := make(map[string]struct{}, len(fires))
		for i := range fires {
			if fires[i].EventID == "" || fires[i].ProjectID == "" {
				continue
			}
			if _, dup := seen[fires[i].EventID]; dup {
				continue
			}
			seen[fires[i].EventID] = struct{}{}
			byProject[fires[i].ProjectID] = append(byProject[fires[i].ProjectID], fires[i].EventID)
		}
		for projID, ids := range byProject {
			if marked, err := ms.ListTestTriggerEventIDs(ctx, projID, ids); err != nil {
				slog.WarnContext(ctx, "trigger fire response: test event batch lookup failed", "error", err)
			} else if len(marked) > 0 {
				if testEventIDs == nil {
					testEventIDs = make(map[string]bool, len(marked))
				}
				for id := range marked {
					testEventIDs[id] = true
				}
			}
		}
	}
	var eventsByID map[string]*store.TriggerEvent
	if hydrateChatFacts {
		eventsByID = make(map[string]*store.TriggerEvent)
	}
	warnedInvalidFacts := false
	for i := range fires {
		var runPtr *store.ScheduledExecRun
		if r, ok := runs[fires[i].ID]; ok {
			runCopy := r
			runPtr = &runCopy
		}
		resp := buildTriggerFireResponseWithRun(fires[i], runPtr)
		if testEventIDs[fires[i].EventID] {
			resp.Test = true
		}
		if hydrateChatFacts && fires[i].EventID != "" && st != nil {
			ev, cached := eventsByID[fires[i].EventID]
			if !cached {
				if loaded, err := st.GetTriggerEvent(ctx, fires[i].EventID); err == nil {
					ev = loaded
				}
				eventsByID[fires[i].EventID] = ev
			}
			if ev != nil && ev.ProjectID == fires[i].ProjectID {
				if ev.Attributes[trigger.WebhookAttrTest] == "true" {
					resp.Test = true
				}
				if ev.SourceKind == store.TriggerSourceKindChat && ev.Facts != "" &&
					svc.d.TriggerEventAccessDecision(ctx, fires[i].ProjectID, authzkernel.ActionRead, ev) {
					resp.Facts = validatedTriggerChatFactsJSON(*ev, !warnedInvalidFacts)
					if resp.Facts == nil {
						warnedInvalidFacts = true
					}
				}
			}
		}
		out[i] = resp
	}
	return out
}

func copyTriggerStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func CopyTriggerStringListMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		if v == nil {
			out[k] = []string{}
			continue
		}
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func BuildTriggerEventSummaryResponse(ev store.TriggerEvent) TriggerEventSummaryResponse {
	attrs := copyTriggerStringMap(ev.Attributes)
	if rawCT, hasCT := attrs["content_type"]; hasCT {
		attrs["content_type"] = SanitizeEventContentType(rawCT)
	}
	return TriggerEventSummaryResponse{
		ID:        ev.ID,
		ProjectID: ev.ProjectID,
		Source: TriggerSourceSpec{
			Kind: ev.SourceKind,
			ID:   ev.SourceID,
		},
		Type:         ev.Type,
		Subject:      ev.Subject,
		DedupKey:     ev.DedupKey,
		OccurredAt:   ev.OccurredAt,
		ReceivedAt:   ev.ReceivedAt,
		Attributes:   attrs,
		Lists:        CopyTriggerStringListMap(ev.Lists),
		PayloadRef:   ev.PayloadRef,
		PayloadBytes: ev.PayloadBytes,
		Status:       ev.Status,
		MatchCount:   ev.MatchCount,
		FireCount:    ev.FireCount,
		Error:        ev.Error,
		ProcessedAt:  ev.ProcessedAt,
		CreatedAt:    ev.CreatedAt,
	}
}

func buildTriggerEventSummaryResponses(events []store.TriggerEvent) []TriggerEventSummaryResponse {
	out := make([]TriggerEventSummaryResponse, len(events))
	for i := range events {
		out[i] = BuildTriggerEventSummaryResponse(events[i])
	}
	return out
}

func validatedTriggerChatFactsJSON(ev store.TriggerEvent, warn bool) json.RawMessage {
	if ev.SourceKind != store.TriggerSourceKindChat || ev.Facts == "" {
		return nil
	}
	return ValidateTriggerChatFactsForDisplay([]byte(ev.Facts), store.MaxTriggerEventFactsBytes, ev.ID, warn)
}

func BuildTriggerEventDetailResponse(ev store.TriggerEvent) TriggerEventDetailResponse {
	var rawPayload json.RawMessage
	if ev.Payload != "" {
		if json.Valid([]byte(ev.Payload)) {
			rawPayload = json.RawMessage(ev.Payload)
		} else if encoded, err := json.Marshal(ev.Payload); err == nil {
			rawPayload = json.RawMessage(encoded)
		}
	}
	return TriggerEventDetailResponse{
		TriggerEventSummaryResponse: BuildTriggerEventSummaryResponse(ev),
		Headers:                     copyTriggerStringMap(ev.Headers),
		Payload:                     rawPayload,
		Facts:                       validatedTriggerChatFactsJSON(ev, true),
	}
}

const (
	NeutralEventContentType = "application/octet-stream"
	maxSafeContentTypeBytes = 128
)

var safeContentTypeParamMaxLen = map[string]int{
	"charset": 32,
	"version": 16,
}

func isSafeMediaTypeToken(s string, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && b != '.' && b != '_' && b != '+' && b != '-' {
			return false
		}
	}
	return true
}

func trimHTTPOWS(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// SanitizeEventContentType restricts an event's content_type attribute to a
// canonical lowercase media-type token ("type/subtype") plus an optional
// allowlisted token parameter subset (charset, version). Any malformed value,
// quoted string, comment, control byte, or unknown parameter is replaced with
// NeutralEventContentType while leaving the event body untouched.
func SanitizeEventContentType(raw string) string {
	if len(raw) == 0 || len(raw) > maxSafeContentTypeBytes {
		return NeutralEventContentType
	}
	for i := 0; i < len(raw); i++ {
		if (raw[i] < 0x20 && raw[i] != '\t') || raw[i] > 0x7e {
			return NeutralEventContentType
		}
	}
	trimmed := trimHTTPOWS(raw)
	if trimmed == "" {
		return NeutralEventContentType
	}
	parts := strings.Split(trimmed, ";")
	if len(parts) > 1+len(safeContentTypeParamMaxLen) {
		return NeutralEventContentType
	}
	media := trimHTTPOWS(parts[0])
	slash := strings.IndexByte(media, '/')
	if slash <= 0 || slash >= len(media)-1 || strings.IndexByte(media[slash+1:], '/') >= 0 {
		return NeutralEventContentType
	}
	mainType := media[:slash]
	subType := media[slash+1:]
	if !isSafeMediaTypeToken(mainType, 64) || !isSafeMediaTypeToken(subType, 64) {
		return NeutralEventContentType
	}

	var b strings.Builder
	b.Grow(len(trimmed))
	b.WriteString(strings.ToLower(mainType))
	b.WriteByte('/')
	b.WriteString(strings.ToLower(subType))

	var seenParams map[string]struct{}
	for _, rawParam := range parts[1:] {
		p := trimHTTPOWS(rawParam)
		if p == "" {
			return NeutralEventContentType
		}
		eq := strings.IndexByte(p, '=')
		if eq <= 0 || eq >= len(p)-1 || strings.IndexByte(p[eq+1:], '=') >= 0 {
			return NeutralEventContentType
		}
		k := strings.ToLower(p[:eq])
		v := p[eq+1:]
		maxValLen, allowed := safeContentTypeParamMaxLen[k]
		if !allowed || !isSafeMediaTypeToken(v, maxValLen) {
			return NeutralEventContentType
		}
		if seenParams == nil {
			seenParams = make(map[string]struct{}, len(parts)-1)
		}
		if _, dup := seenParams[k]; dup {
			return NeutralEventContentType
		}
		seenParams[k] = struct{}{}
		b.WriteString("; ")
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.ToLower(v))
	}
	return b.String()
}

// ValidateTriggerChatFactsForDisplay validates a stored trigger_events.facts
// snapshot against ScopeTriggerChat and maxBytes ([D1], O4). When validation
// fails and warn is true, it emits one content-free WARN
// trigger.chat.facts_unavailable carrying reason_class, event_id, snapshot_bytes,
// and snapshot_cap (never message body text).
func ValidateTriggerChatFactsForDisplay(raw []byte, maxBytes int, eventID string, warn bool) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = store.MaxTriggerEventFactsBytes
	}
	validated, err := rulefacts.ValidateTriggerChatSnapshot(raw, maxBytes)
	if err == nil {
		return json.RawMessage(validated)
	}
	if warn {
		reasonClass := "snapshot_invalid"
		size := len(raw)
		capBytes := maxBytes
		var tooLarge *rulefacts.SnapshotTooLargeError
		if errors.As(err, &tooLarge) {
			reasonClass = "snapshot_too_large"
			size = tooLarge.Size
			capBytes = tooLarge.MaxBytes
		}
		slog.Warn("trigger.chat.facts_unavailable",
			"event", "trigger.chat.facts_unavailable",
			"reason_class", reasonClass,
			"event_id", eventID,
			"snapshot_bytes", size,
			"snapshot_cap", capBytes,
		)
	}
	return nil
}
