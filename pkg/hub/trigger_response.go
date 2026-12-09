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
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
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
	Type               string                   `json:"type"`
	AgentID            string                   `json:"agentId,omitempty"`
	AgentName          string                   `json:"agentName,omitempty"`
	Message            string                   `json:"message,omitempty"`
	Interrupt          bool                     `json:"interrupt,omitempty"`
	Plain              bool                     `json:"plain,omitempty"`
	Wake               bool                     `json:"wake,omitempty"`
	Offline            string                   `json:"offline,omitempty"`
	QueueTTLSeconds    int                      `json:"queueTtlSeconds,omitempty"`
	History            *MessageHistorySpec      `json:"history,omitempty"`
	NameConflict       string                   `json:"nameConflict,omitempty"`
	Template           string                   `json:"template,omitempty"`
	Task               string                   `json:"task,omitempty"`
	Branch             string                   `json:"branch,omitempty"`
	Labels             map[string]string        `json:"labels,omitempty"`
	Ephemeral          bool                     `json:"ephemeral,omitempty"`
	GithubToken        string                   `json:"githubToken,omitempty"`
	AgentRole          string                   `json:"agentRole,omitempty"`
	AgentRoleSource    string                   `json:"agentRoleSource,omitempty"`
	EffectiveAgentRole string                   `json:"effectiveAgentRole,omitempty"`
	ReuseMessage       string                   `json:"reuseMessage,omitempty"`
	AckComment         *DispatchAgentAckComment `json:"ackComment,omitempty"`
	UntrustedVars      []string                 `json:"untrustedVars,omitempty"`
	NoAuth             bool                     `json:"noAuth,omitempty"`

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
	Warnings                []TriggerLintWarning `json:"warnings,omitempty"`
	CreatedBy               string               `json:"createdBy,omitempty"`
	CreatedAt               time.Time            `json:"createdAt"`
	UpdatedAt               time.Time            `json:"updatedAt"`
}

// ListTriggersResponse is the paginated response of GET /triggers.
type ListTriggersResponse struct {
	Scope      string            `json:"scope,omitempty"`
	Triggers   []TriggerResponse `json:"triggers"`
	NextCursor string            `json:"nextCursor,omitempty"`
	TotalCount int               `json:"totalCount"`
	ServerTime time.Time         `json:"serverTime"`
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
	ID               string            `json:"id"`
	TriggerID        string            `json:"triggerId"`
	EventID          string            `json:"eventId"`
	ProjectID        string            `json:"projectId"`
	ActionIndex      int               `json:"actionIndex"`
	Subject          string            `json:"subject,omitempty"`
	ActionType       string            `json:"actionType,omitempty"`
	Status           string            `json:"status"`
	ResultRef        string            `json:"resultRef,omitempty"`
	DeliveredVia     string            `json:"deliveredVia,omitempty"`
	TargetAgentID    string            `json:"targetAgentId,omitempty"`
	WaitUntil        *time.Time        `json:"waitUntil,omitempty"`
	Attempts         int               `json:"attempts,omitempty"`
	Error            string            `json:"error,omitempty"`
	MatchedThrough   string            `json:"matchedThrough,omitempty"`
	DecidedDialect   string            `json:"decidedDialect,omitempty"`
	RuleTrace        *TriggerRuleTrace `json:"ruleTrace,omitempty"`
	NotBefore        *time.Time        `json:"notBefore,omitempty"`
	DeferredAt       *time.Time        `json:"deferredAt,omitempty"`
	ExecSummary      *ExecSummary      `json:"execSummary,omitempty"`
	Facts            json.RawMessage   `json:"facts,omitempty"`
	HistoryIncluded  int               `json:"historyIncluded,omitempty"`
	HistoryBytes     int               `json:"historyBytes,omitempty"`
	HistoryTruncated bool              `json:"historyTruncated,omitempty"`
	StartedAt        time.Time         `json:"startedAt"`
	FinishedAt       *time.Time        `json:"finishedAt,omitempty"`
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
	Headers map[string]string `json:"headers,omitempty"`
	Payload json.RawMessage   `json:"payload,omitempty"`
	Facts   json.RawMessage   `json:"facts,omitempty"`
}

// webhookEndpointIngressURL returns the externally reachable ingress URL for
// endpointID. Only HMAC-authenticated endpoints advertise PublicIngress;
// hub_token endpoints require authenticated Scion credentials (which are
// stripped on public_ingress) and stay on Public (falling back to Operator).
func (s *Server) webhookEndpointIngressURL(endpointID, authMode string) string {
	var base string
	if authMode == store.WebhookAuthModeHubToken {
		eps := s.HubEndpoints()
		base = eps.Public
		if base == "" {
			base = eps.Operator
		}
	} else {
		base = s.HubEndpointFor(HubEndpointForWebhooks)
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	return base + "/api/v1/hooks/" + endpointID
}

func (s *Server) resolveBoundAgentName(ctx context.Context, agentID string, cache map[string]string) string {
	if agentID == "" || s == nil || s.store == nil {
		return ""
	}
	if cache != nil {
		if name, ok := cache[agentID]; ok {
			return name
		}
	}
	var name string
	if ag, err := s.store.GetAgent(ctx, agentID); err == nil && ag != nil {
		name = ag.Name
	}
	if cache != nil {
		cache[agentID] = name
	}
	return name
}

func (s *Server) buildWebhookEndpointResponseWithCache(ctx context.Context, ep store.WebhookEndpoint, agentNames map[string]string) WebhookEndpointResponse {
	var boundAgent *WebhookEndpointBoundAgent
	if ep.BoundAgentID != "" {
		boundAgent = &WebhookEndpointBoundAgent{
			ID:   ep.BoundAgentID,
			Name: s.resolveBoundAgentName(ctx, ep.BoundAgentID, agentNames),
		}
	}
	authMode := ep.AuthMode
	if authMode == "" {
		authMode = store.WebhookAuthModeHMAC
	}
	maxBody := ep.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = store.DefaultWebhookMaxBodyBytes
	}
	replayWin := ep.ReplayWindowSeconds
	if replayWin <= 0 {
		replayWin = store.DefaultWebhookReplayWindowSeconds
	}
	cfgVer := ep.ConfigVersion
	if cfgVer <= 0 {
		cfgVer = 1
	}
	var rateLimit *WebhookEndpointRateLimitSpec
	if ep.RatePerSecond > 0 || ep.RateBurst > 0 {
		rateLimit = &WebhookEndpointRateLimitSpec{
			PerSecond: ep.RatePerSecond,
			Burst:     ep.RateBurst,
		}
	}
	return WebhookEndpointResponse{
		ID:                  ep.ID,
		ProjectID:           ep.ProjectID,
		Name:                ep.Name,
		Description:         ep.Description,
		URL:                 s.webhookEndpointIngressURL(ep.ID, authMode),
		AuthMode:            authMode,
		AllowProjectAgents:  ep.AllowProjectAgents,
		SignatureMode:       ep.SignatureMode,
		RoutingHints:        ep.RoutingHints,
		MaxBodyBytes:        maxBody,
		RateLimit:           rateLimit,
		ReplayWindowSeconds: replayWin,
		SecretVersion:       ep.SecretVersion,
		SecretRotatedAt:     ep.SecretRotatedAt,
		ConfigVersion:       cfgVer,
		Status:              ep.Status,
		BoundAgent:          boundAgent,
		BoundLifetime:       ep.BoundLifetime,
		LastReceivedAt:      ep.LastReceivedAt,
		ReceiveCount:        ep.ReceiveCount,
		RejectCount:         ep.RejectCount,
		CreatedBy:           ep.CreatedBy,
		CreatedAt:           ep.CreatedAt,
		UpdatedAt:           ep.UpdatedAt,
	}
}

func (s *Server) buildWebhookEndpointResponse(ctx context.Context, ep store.WebhookEndpoint) WebhookEndpointResponse {
	return s.buildWebhookEndpointResponseWithCache(ctx, ep, nil)
}

func (s *Server) buildWebhookEndpointResponses(ctx context.Context, endpoints []store.WebhookEndpoint) []WebhookEndpointResponse {
	out := make([]WebhookEndpointResponse, len(endpoints))
	agentNames := make(map[string]string)
	for i := range endpoints {
		out[i] = s.buildWebhookEndpointResponseWithCache(ctx, endpoints[i], agentNames)
	}
	return out
}

// buildTriggerActionSpecRaw decodes a stored trigger action payload without
// redacting exec argv. For internal re-authoring only (PATCH/resume); NEVER
// write its output to an HTTP response.
func buildTriggerActionSpecRaw(actionType, rawPayload string) TriggerActionSpec {
	spec := buildTriggerActionSpec(nil, actionType, rawPayload)
	if actionType == store.TriggerActionExec && rawPayload != "" {
		var p scheduledExecPayload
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

func buildTriggerActionSpec(rev *execRevealer, actionType, rawPayload string) TriggerActionSpec {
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
	if actionType == store.TriggerActionExec || payloadHasExecContent(rawPayload) {
		var p scheduledExecPayload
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
		if rev != nil && rev.reveals(p.AgentID) {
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
		var p MessageEventPayload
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
		var p DispatchAgentEventPayload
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
		var p GitHubCommentActionPayload
		if json.Unmarshal([]byte(rawPayload), &p) == nil {
			spec.Body = p.Body
			spec.Target = p.Target
			spec.ReplyInThread = p.ReplyInThread
			if len(p.UntrustedVars) > 0 {
				spec.UntrustedVars = append([]string(nil), p.UntrustedVars...)
			}
		}
	}
	return spec
}

func buildTriggerResponse(rev *execRevealer, tr store.Trigger) TriggerResponse {
	types := make([]string, len(tr.MatchTypes))
	copy(types, tr.MatchTypes)
	normRules, rulesErr := triggerMatchRules(tr)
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
	normActions, actionsErr := triggerActions(tr)
	respActions := make([]TriggerActionSpec, len(normActions))
	for i, a := range normActions {
		spec := buildTriggerActionSpec(rev, a.Type, a.Payload)
		if actionSpecIsDispatchClass(spec) {
			// Condition A (ptone/scion#9837): the Hub is the single source of
			// truth for githubToken normalization; GET/LIST/POST/PATCH/resume
			// return the effective token so clients echo verbatim.
			spec.GithubToken = resolveEffectiveDispatchGitHubToken(spec.GithubToken, tr.SourceKind)
			// O-a (ptone/scion#9837): expose the live effective role (min of
			// stored role and live caps for defaulted roles) beside the stored
			// role so lowered caps are visible without rewriting stored state.
			spec.EffectiveAgentRole = rev.effectiveDispatchAgentRole(tr, spec)
		}
		respActions[i] = spec
	}
	var mirroredAction TriggerActionSpec
	if actionsErr == nil && len(respActions) == 1 {
		mirroredAction = respActions[0]
	} else if actionsErr != nil && (tr.ActionType == store.TriggerActionExec || payloadHasExecContent(tr.ActionPayload)) {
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
		CreatedBy:               tr.CreatedBy,
		CreatedAt:               tr.CreatedAt,
		UpdatedAt:               tr.UpdatedAt,
	}
}

func buildTriggerResponses(rev *execRevealer, triggers []store.Trigger) []TriggerResponse {
	out := make([]TriggerResponse, len(triggers))
	for i := range triggers {
		out[i] = buildTriggerResponse(rev, triggers[i])
	}
	return out
}

// effectiveDispatchAgentRole computes the live effective agentRole for a
// dispatch_agent action in GET/LIST/POST/PATCH/resume responses (ptone/scion#9837 O-a, RQ-C).
// For defaulted roles (installation_default or ladder) and empty stored roles
// ("" = resolved at fire), this returns min(base, project/hub max, parent-agent
// role, recorded delegation ceiling) so a lowered cap or fire-time ladder value
// is visible beside the unchanged stored role.
func (rev *execRevealer) effectiveDispatchAgentRole(tr store.Trigger, spec TriggerActionSpec) string {
	if spec.NoAuth {
		return string(AgentRoleNone)
	}
	stored := AgentRole(spec.AgentRole)
	isDefaulted := stored == "" ||
		spec.AgentRoleSource == AgentRoleSourceInstallationDefault ||
		spec.AgentRoleSource == AgentRoleSourceLadder
	if !isDefaulted || rev == nil || rev.s == nil || rev.s.store == nil {
		return string(stored)
	}
	ctx := rev.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if rev.projects == nil {
		rev.projects = map[string]*store.Project{}
	}
	proj, ok := rev.projects[tr.ProjectID]
	if !ok {
		if p, err := rev.s.store.GetProject(ctx, tr.ProjectID); err == nil {
			proj = p
		}
		rev.projects[tr.ProjectID] = proj
	}
	eff := stored
	if eff == "" {
		effTok := resolveEffectiveDispatchGitHubToken(spec.GithubToken, tr.SourceKind)
		if effTok == DispatchAgentGitHubTokenInstallation {
			eff = rev.s.projectDefaultInstallationAgentRole(proj)
		} else {
			eff = rev.s.projectDefaultAgentRole(proj)
		}
	}
	if proj != nil {
		eff = minRole(eff, rev.s.effectiveMaxAgentRole(proj))
	}
	if tr.InitiatorPrincipalKind == store.DelegationPrincipalAgent && tr.InitiatorPrincipalID != "" {
		if rev.agentRoleCeilings == nil {
			rev.agentRoleCeilings = map[string]AgentRole{}
		}
		parentRole, cached := rev.agentRoleCeilings[tr.InitiatorPrincipalID]
		if !cached {
			parentRole, _ = rev.s.callerAgentRoleCeiling(ctx, tr.InitiatorPrincipalID)
			rev.agentRoleCeilings[tr.InitiatorPrincipalID] = parentRole
		}
		eff = minRole(eff, parentRole)
	}
	if tr.AuthorityCeiling.Kind != store.EffectCeilingUnrecorded {
		if capped, _, fits := childRoleWithinCeiling(tr.AuthorityCeiling, eff, false); fits {
			eff = capped
		}
	}
	return string(eff)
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

func buildTriggerFireResponse(tf store.TriggerFire) TriggerFireResponse {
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
		resp.ExecSummary = &ExecSummary{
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

func (s *Server) buildTriggerFireResponses(ctx context.Context, fires []store.TriggerFire) []TriggerFireResponse {
	return s.buildTriggerFireResponsesWithFacts(ctx, fires, true)
}

func (s *Server) buildTriggerFireResponsesWithFacts(ctx context.Context, fires []store.TriggerFire, hydrateChatFacts bool) []TriggerFireResponse {
	var execFireIDs []string
	for i := range fires {
		if fires[i].ActionType == store.TriggerActionExec {
			execFireIDs = append(execFireIDs, fires[i].ID)
		}
	}
	var runs map[string]store.ScheduledExecRun
	if len(execFireIDs) > 0 && s != nil && s.store != nil {
		var err error
		if runs, err = s.store.ListScheduledExecRunsByFire(ctx, execFireIDs); err != nil {
			slog.WarnContext(ctx, "trigger fire response: exec run lookup failed", "error", err)
		}
	}
	out := make([]TriggerFireResponse, len(fires))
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
		if hydrateChatFacts && fires[i].EventID != "" && s != nil && s.store != nil {
			ev, cached := eventsByID[fires[i].EventID]
			if !cached {
				if loaded, err := s.store.GetTriggerEvent(ctx, fires[i].EventID); err == nil {
					ev = loaded
				}
				eventsByID[fires[i].EventID] = ev
			}
			if ev != nil && ev.ProjectID == fires[i].ProjectID &&
				ev.SourceKind == store.TriggerSourceKindChat && ev.Facts != "" &&
				s.triggerEventAccessDecision(ctx, fires[i].ProjectID, ActionRead, ev).allowed {
				resp.Facts = validatedTriggerChatFactsJSON(*ev, !warnedInvalidFacts)
				if resp.Facts == nil {
					warnedInvalidFacts = true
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

func copyTriggerStringListMap(in map[string][]string) map[string][]string {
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

func buildTriggerEventSummaryResponse(ev store.TriggerEvent) TriggerEventSummaryResponse {
	attrs := copyTriggerStringMap(ev.Attributes)
	if rawCT, hasCT := attrs["content_type"]; hasCT {
		attrs["content_type"] = sanitizeEventContentType(rawCT)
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
		Lists:        copyTriggerStringListMap(ev.Lists),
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
		out[i] = buildTriggerEventSummaryResponse(events[i])
	}
	return out
}

func validatedTriggerChatFactsJSON(ev store.TriggerEvent, warn bool) json.RawMessage {
	if ev.SourceKind != store.TriggerSourceKindChat || ev.Facts == "" {
		return nil
	}
	return validateTriggerChatFactsForDisplay([]byte(ev.Facts), store.MaxTriggerEventFactsBytes, ev.ID, warn)
}

func buildTriggerEventDetailResponse(ev store.TriggerEvent) TriggerEventDetailResponse {
	var rawPayload json.RawMessage
	if ev.Payload != "" {
		if json.Valid([]byte(ev.Payload)) {
			rawPayload = json.RawMessage(ev.Payload)
		} else if encoded, err := json.Marshal(ev.Payload); err == nil {
			rawPayload = json.RawMessage(encoded)
		}
	}
	return TriggerEventDetailResponse{
		TriggerEventSummaryResponse: buildTriggerEventSummaryResponse(ev),
		Headers:                     copyTriggerStringMap(ev.Headers),
		Payload:                     rawPayload,
		Facts:                       validatedTriggerChatFactsJSON(ev, true),
	}
}
