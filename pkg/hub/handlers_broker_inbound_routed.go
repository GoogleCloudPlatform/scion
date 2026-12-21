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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// routedInboundRequest is the JSON body for POST /api/v1/broker/inbound/routed.
type routedInboundRequest struct {
	ProjectID    string                      `json:"project_id"`
	DefaultAgent string                      `json:"default_agent,omitempty"` // slug, not UUID
	Surface      string                      `json:"surface,omitempty"`
	ExternalRef  string                      `json:"external_ref,omitempty"`
	ParentRef    string                      `json:"parent_ref,omitempty"`
	DisplayName  string                      `json:"display_name,omitempty"`
	LegacyRef    string                      `json:"legacy_ref,omitempty"`
	Message      *messages.StructuredMessage `json:"message"`

	// AttachmentIDs is not supported on this route yet; a request naming
	// any is refused (codeAttachmentsUnsupportedOnRoute) rather than
	// delivered without them.
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
}

// codeAttachmentsUnsupportedOnRoute is the error code of the 400 for
// attachment_ids on the routed broker inbound route.
const codeAttachmentsUnsupportedOnRoute = "attachments_unsupported_on_route"

// routedInboundResponse is returned from POST /api/v1/broker/inbound/routed.
type routedInboundResponse struct {
	Delivered          bool                   `json:"delivered"`
	PrimaryAgent       string                 `json:"primary_agent"`
	Results            []routedDeliveryResult `json:"results"`
	UnresolvedMentions []string               `json:"unresolved_mentions,omitempty"`
	MentionErrors      []routedMentionError   `json:"mention_errors,omitempty"`
}

// routedStatusHoldLookupFailed is the result status of a recipient whose
// hold could not be read (ptone/scion#6859): the send is refused, and a
// primary recipient answers 500 like the other send paths.
const (
	routedStatusHoldLookupFailed = "hold_lookup_failed"
	routedStatusNotMessageable   = "not_messageable"
)

type routedDeliveryResult struct {
	AgentSlug               string `json:"agent_slug"`
	Type                    string `json:"type"`   // "message" or "mention"
	Status                  string `json:"status"` // delivered, unauthorized, not_running, not_messageable, hold_lookup_failed, conversation_not_resolved, error, not_attempted
	MessageID               string `json:"message_id,omitempty"`
	Error                   string `json:"error,omitempty"`
	PersistenceWarning      string `json:"persistence_warning,omitempty"`
	persistedConversationID string
}

type routedMentionError struct {
	Slug  string `json:"slug"`
	Error string `json:"error"`
}

// handleBrokerInboundRouted handles POST /api/v1/broker/inbound/routed.
// This endpoint uses the shared recipient planner to resolve routing from
// message content, then dispatches to each recipient with per-agent
// authorization, conversation resolution, and structured results.
func (s *Server) handleBrokerInboundRouted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	// Require broker HMAC authentication.
	broker := GetBrokerIdentityFromContext(r.Context())
	if broker == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeBrokerAuthFailed,
			"broker HMAC authentication required", nil)
		return
	}

	pluginName := r.Header.Get("X-Scion-Plugin-Name")
	log := s.messageLog.With(
		"broker_id", broker.ID(),
		"plugin_name", pluginName,
		"endpoint", "broker.inbound.routed",
	)

	// Raw keystroke delivery through messages has been removed. A body
	// whose message (or top level) still carries the retired raw field is
	// rejected before decoding, so no sender identity is synthesized and no
	// routing, conversation, mention or dispatch work runs. Trusted
	// Hub-to-runtime-broker keys dispatch is a separate operation.
	if s.rejectRetiredRawMessageBody(w, r, rawIngressBrokerInboundRouted, agentKeysAuditTarget{}, "", rawTombstonePreAuthMaxBodyBytes, "message") {
		return
	}

	// Parse request body.
	var req routedInboundRequest
	if !decodeJSONWithLimit(w, r, maxBrokerSignedJSONBodySize, brokerSignedBodyTooLargeMsg, &req) {
		return
	}

	// --- Input validation ---
	if len(req.AttachmentIDs) > 0 {
		writeError(w, http.StatusBadRequest, codeAttachmentsUnsupportedOnRoute,
			"attachment_ids are not accepted on this route", nil)
		return
	}
	if req.ProjectID == "" {
		ValidationError(w, "project_id is required", map[string]interface{}{"field": "project_id"})
		return
	}
	if req.Message == nil {
		ValidationError(w, "message is required", map[string]interface{}{"field": "message"})
		return
	}
	if isReservedSystemChannel(req.Message.Channel) {
		ValidationError(w, fmt.Sprintf("channel %q is reserved for internal use", req.Message.Channel), nil)
		return
	}
	derivedChannel, ok := s.validateAndBindBrokerInboundSurface(
		r.Context(), w, broker,
		req.Surface, req.ExternalRef, req.ParentRef, req.DisplayName, req.LegacyRef,
		req.Message.Channel,
	)
	if !ok {
		return
	}
	// Hub derives channel from the authenticated plugin identity (P5-D3).
	req.Message.Channel = derivedChannel
	clearInboundClientEvent(req.Message)
	// Conversation is hub-populated for hub→plugin outbound delivery only;
	// inbound broker plugins supply top-level Surface/ExternalRef/ParentRef/DisplayName.
	req.Message.Conversation = nil
	if !strings.HasPrefix(req.Message.Sender, "user:") {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"sender must use user: prefix for mapped identity", nil)
		return
	}
	// Reject broadcasts on this endpoint.
	if req.Message.Broadcasted {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			"broadcasted messages must use legacy inbound", nil)
		return
	}

	// --- Resolve sender identity ---
	senderIdentity, senderRecord, refusal := s.resolveBrokerInboundSender(r.Context(), req.Message.Sender)
	if refusal != nil {
		log.Warn("routed inbound sender refused",
			"sender", req.Message.Sender, "refusal", brokerRefusalLogText(refusal))
		refusal.write(w)
		return
	}
	req.Message.SenderID = senderIdentity.ID()

	// --- Strip leading "!" interrupt prefix ---
	if trimmed := strings.TrimSpace(req.Message.Msg); strings.HasPrefix(trimmed, "!") {
		content := strings.TrimSpace(trimmed[1:])
		if content == "" {
			content = "interrupt"
		}
		req.Message.Msg = content
		req.Message.Urgent = true
	}
	// Rewrite agent-prefixed mentions before routing extracts mentions, so
	// the routed mentions and the stored body come from the same text.
	req.Message.Msg = rewriteIncomingAgentMentions(req.Message.Msg)

	// --- Resolve default agent ---
	var defaultAgent *store.Agent
	if req.DefaultAgent != "" {
		da, daErr := s.store.GetAgentBySlug(r.Context(), req.ProjectID, req.DefaultAgent)
		if daErr != nil || da == nil {
			// Missing configured default is treated as absent, with a diagnostic.
			log.Warn("configured default_agent not found",
				"slug", req.DefaultAgent, "project_id", req.ProjectID)
		} else if !da.DeletedAt.IsZero() {
			log.Warn("configured default_agent is deleted",
				"slug", req.DefaultAgent, "project_id", req.ProjectID)
		} else {
			defaultAgent = da
		}
	}

	// --- Resolve routing via shared planner ---
	plan, planErr := resolveRoutingAgentsWithOptions(r.Context(), s.store, req.ProjectID, req.Message.Msg, defaultAgent, s.mentionOptions())
	if planErr != nil {
		log.Error("agent routing resolution failed", "error", planErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to resolve routing agents", nil)
		return
	}
	if len(plan.Agents) == 0 {
		writeError(w, http.StatusUnprocessableEntity, "no_routing_recipient",
			"no routing recipient could be resolved", nil)
		return
	}

	// --- Validate message body/attachments ---
	// Build a synthetic message for validation (channel, thread_id are from the
	// adapter payload). The recipient will be set per-agent below.
	if req.Message.Msg == "" && len(req.Message.Attachments) == 0 {
		ValidationError(w, "message body or attachments required", nil)
		return
	}

	now := time.Now().UTC()
	primaryAgent := plan.Agents[0]

	// Build response structures.
	resp := routedInboundResponse{
		PrimaryAgent:       primaryAgent.Slug,
		UnresolvedMentions: plan.UnresolvedMentions,
	}
	results := make([]routedDeliveryResult, 0, len(plan.Agents))

	// Collect mention errors from resolution.
	for _, mr := range plan.MentionResults {
		if mr.Status == "error" {
			resp.MentionErrors = append(resp.MentionErrors, routedMentionError{
				Slug:  mr.Slug,
				Error: mr.Error,
			})
		}
	}

	// --- Remove incoming mention routing metadata ---
	// The hub owns mention_co_addressees and group recipient fields; remove
	// any client-supplied values before creating deliveries.
	if req.Message.Metadata != nil {
		delete(req.Message.Metadata, "mention_co_addressees")
		delete(req.Message.Metadata, "group_id")
		delete(req.Message.Metadata, "mention_source")
		delete(req.Message.Metadata, "mention_position")
	}

	// Build co-addressees for envelope rendering (when multiple recipients).
	var coAddressees []messaging.Addressee
	if len(plan.Agents) > 1 {
		coAddressees = groupCoAddressees(plan.Agents)
	}

	// --- Primary agent: authorize, resolve conversation, dispatch, persist ---
	beforeWake := func() { s.extendWriteDeadlineForDMWake(r.Context(), w) }
	primaryResult := s.dispatchRoutedRecipient(r.Context(), dispatchRoutedParams{
		agent:        primaryAgent,
		isPrimary:    true,
		sender:       senderIdentity,
		senderRecord: senderRecord,
		req:          &req,
		plan:         &plan,
		coAddressees: coAddressees,
		now:          now,
		beforeWake:   beforeWake,
	})
	results = append(results, primaryResult)

	if primaryResult.Status != "delivered" {
		// Primary dispatch failed; no secondaries.
		for _, agent := range plan.Agents[1:] {
			results = append(results, routedDeliveryResult{
				AgentSlug: agent.Slug,
				Type:      "mention",
				Status:    "not_attempted",
			})
		}
		resp.Delivered = false
		resp.Results = results

		// Determine error code from primary failure.
		switch primaryResult.Status {
		case "unauthorized":
			writeError(w, http.StatusForbidden, ErrCodeMessageDenied,
				"primary agent message authorization denied",
				map[string]interface{}{"agent_slug": primaryAgent.Slug, "results": results})
			return
		case "not_running":
			writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
				fmt.Sprintf("primary agent %q is not running", primaryAgent.Slug),
				map[string]interface{}{"results": results})
			return
		case routedStatusNotMessageable:
			writeError(w, http.StatusUnprocessableEntity, ErrCodeAgentNotMessageable,
				primaryResult.Error,
				map[string]interface{}{"results": results})
			return
		case routedStatusHoldLookupFailed:
			// A store fault, not a dispatch failure: the same 500 the other
			// send paths give when the target's hold cannot be read.
			dmErr := heldLookupFaultDMError()
			writeError(w, dmErr.HTTPStatus, dmErr.Code, dmErr.Message,
				map[string]interface{}{"results": results})
			return
		case "conversation_not_resolved":
			writeError(w, http.StatusConflict, ErrCodeConversationNotResolved,
				"conversation resolution failed for primary agent",
				map[string]interface{}{"results": results})
			return
		default:
			// Dispatch error.
			status := http.StatusBadGateway
			code := ErrCodeRuntimeError
			if primaryResult.Error == "no dispatcher available" {
				status = http.StatusServiceUnavailable
				code = ErrCodeUnavailable
			} else if primaryResult.Error != "" && strings.Contains(primaryResult.Error, "30s deadline") {
				status = http.StatusGatewayTimeout
				code = ErrCodeBrokerTimeout
			}
			writeError(w, status, code,
				"primary agent dispatch failed: "+primaryResult.Error,
				map[string]interface{}{"results": results})
			return
		}
	}

	// --- Secondary agents: authorize, resolve, dispatch, persist each ---
	for _, agent := range plan.Agents[1:] {
		result := s.dispatchRoutedRecipient(r.Context(), dispatchRoutedParams{
			agent:                        agent,
			isPrimary:                    false,
			sender:                       senderIdentity,
			senderRecord:                 senderRecord,
			req:                          &req,
			plan:                         &plan,
			coAddressees:                 coAddressees,
			now:                          now,
			beforeWake:                   beforeWake,
			primaryRecipient:             "agent:" + primaryAgent.Slug,
			primaryMessageID:             primaryResult.MessageID,
			primaryPersistedConversation: primaryResult.persistedConversationID,
		})
		results = append(results, result)
	}

	resp.Delivered = true
	resp.Results = results
	writeJSON(w, http.StatusOK, resp)
}

// routedRefusalError is the constant per-recipient error for a refused
// routed delivery, whatever the internal reason.
const routedRefusalError = "message delivery refused"

// routedInboundRoute is the route logged for refusals in routed inbound
// dispatch, which runs per recipient without the request at hand.
const routedInboundRoute = "/api/v1/broker/inbound/routed"

// routedStatusForDMError maps an AgentDMError from auto-wake to the routed
// inbound per-recipient status vocabulary.
func routedStatusForDMError(dmErr *AgentDMError) string {
	if dmErr == nil {
		return "error"
	}
	if dmErr.HTTPStatus == http.StatusInternalServerError && dmErr.Message == heldLookupFaultDMError().Message {
		return routedStatusHoldLookupFailed
	}
	if dmErr.HTTPStatus == http.StatusConflict {
		return "not_running"
	}
	return "error"
}

// dispatchRoutedParams holds parameters for a single recipient dispatch.
type dispatchRoutedParams struct {
	agent                        *store.Agent
	isPrimary                    bool
	sender                       Identity
	senderRecord                 *store.User // loaded once per request; avoids per-recipient GetUser (#7034)
	req                          *routedInboundRequest
	plan                         *RoutingPlan
	coAddressees                 []messaging.Addressee
	now                          time.Time
	beforeWake                   func() // extends HTTP write deadline before synchronous auto-wake
	primaryRecipient             string // "agent:<slug>" of primary, for mention metadata
	primaryMessageID             string // persisted primary message ID (T) for recipient recording
	primaryPersistedConversation string // primary's conversation ID only when primary persistence succeeded
}

// dispatchRoutedRecipient handles authorization, conversation resolution,
// message construction, dispatch, and persistence for a single recipient
// in the routed inbound flow.
func (s *Server) dispatchRoutedRecipient(
	ctx context.Context,
	params dispatchRoutedParams,
) routedDeliveryResult {
	agent := params.agent
	msgType := "mention"
	if params.isPrimary {
		msgType = "message"
	}

	result := routedDeliveryResult{
		AgentSlug: agent.Slug,
		Type:      msgType,
	}

	// --- Authorization ---
	allowed, reason, _ := s.authorizeAgentMessage(ctx, params.sender, agent, false)
	if !allowed {
		s.messageLog.Warn("routed inbound authorization denied",
			"agent_slug", agent.Slug, "reason", reason)
		result.Status = "unauthorized"
		// The response carries one constant public refusal; the internal
		// reason stays in the log above.
		result.Error = routedRefusalError
		return result
	}

	// --- Shell execution container check (S5) ---
	if isShellAgent(agent) {
		result.Status = routedStatusNotMessageable
		result.Error = shellAgentNotMessageableError(agent).Message
		return result
	}

	// --- Hold check ---
	// A held agent (ptone/scion#3433) is refused like a suspended one, with
	// the refusal the other send paths use (ptone/scion#6859); a lookup
	// fault refuses. Runs before auto-wake and conversation resolution, so a
	// held target is never woken and nothing is written.
	if dmErr := s.heldTargetRefusal(ctx, agent); dmErr != nil {
		result.Status = "not_running"
		if dmErr.HTTPStatus == http.StatusInternalServerError {
			result.Status = routedStatusHoldLookupFailed
		}
		result.Error = dmErr.Message
		return result
	}

	// --- Phase check / dispatcher availability ---
	// For non-auto-wake targets, the phase check runs before dispatcher
	// availability so a stopped or user-suspended target still answers 409
	// even when no dispatcher is set. Auto-wake targets defer the actual
	// wake until after message validation and conversation resolution below.
	var dispatcher AgentDispatcher
	autoWake := s.autoWakeModeOf(agent) != autoWakeNone
	if autoWake {
		dispatcher = s.GetDispatcher()
		if dispatcher == nil {
			result.Status = "error"
			result.Error = "no dispatcher available"
			return result
		}
	} else {
		if agent.IdleSuspendClaimActive {
			result.Status = "not_running"
			result.Error = "agent is suspended"
			return result
		}
		if phase := state.Phase(agent.Phase); phase != state.PhaseRunning {
			result.Status = "not_running"
			result.Error = fmt.Sprintf("agent is %s", agent.Phase)
			return result
		}
		// --- Dispatcher availability ---
		// Check before conversation resolution to avoid creating orphan
		// conversation rows when no dispatcher is available.
		dispatcher = s.GetDispatcher()
		if dispatcher == nil {
			result.Status = "error"
			result.Error = "no dispatcher available"
			return result
		}
	}

	// --- Build structured message ---
	var msg *messages.StructuredMessage
	if params.isPrimary {
		primaryType := messages.TypeInstruction
		if params.req.Message.Type == messages.TypeReply {
			primaryType = messages.TypeReply
		}
		msg = &messages.StructuredMessage{
			Version:     messages.Version,
			Timestamp:   params.now.UTC().Format(time.RFC3339),
			Sender:      params.req.Message.Sender,
			SenderID:    params.req.Message.SenderID,
			Recipient:   "agent:" + agent.Slug,
			RecipientID: agent.ID,
			Msg:         params.req.Message.Msg,
			Type:        primaryType,
			Urgent:      params.req.Message.Urgent,
			Channel:     params.req.Message.Channel,
		}
	} else {
		msg = messages.NewMention(
			params.req.Message.Sender,
			"agent:"+agent.Slug,
			params.req.Message.Msg,
			params.primaryRecipient,
		)
		// Override NewMention's time.Now() with the shared arrival timestamp
		// so all recipients see one consistent arrival time (design step 6).
		msg.Timestamp = params.now.UTC().Format(time.RFC3339)
		msg.SenderID = params.req.Message.SenderID
		msg.RecipientID = agent.ID
		msg.Urgent = params.req.Message.Urgent
		msg.Channel = params.req.Message.Channel
	}

	// Copy visibility, transport flags, and supported attachments.
	// Deep-copy the slice so recipients don't share the underlying array.
	if len(params.req.Message.Attachments) > 0 {
		msg.Attachments = make([]string, len(params.req.Message.Attachments))
		copy(msg.Attachments, params.req.Message.Attachments)
	}
	// Copy metadata but ensure hub-owned fields are excluded.
	if params.req.Message.Metadata != nil {
		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string)
		}
		for k, v := range params.req.Message.Metadata {
			switch k {
			case "mention_co_addressees", "group_id", "mention_source", "mention_position":
				continue
			}
			msg.Metadata[k] = v
		}
	}
	// #2257 P2 (design auto-offload-large-dm §4.2 item 1): strip hub-reserved
	// offload metadata keys — the switch above doesn't exclude them, so a
	// plugin could otherwise spoof body_offloaded/body_chars/body_sha256.
	msg.Metadata = messaging.StripReservedMetadata(msg.Metadata)
	// A human sender's profile time zone travels with the message. Reuse the
	// already-loaded user record when available (ptone/scion#7034).
	if params.senderRecord != nil {
		msg.Metadata = stampSenderTimezoneForUser(msg.Metadata, msg.Sender, params.senderRecord, "")
	} else {
		msg.Metadata = s.stampSenderTimezone(ctx, msg.Metadata, msg.Sender, msg.SenderID, "")
	}

	// --- Validate through envelope choke point ---
	if err := messaging.ValidateStructured(msg); err != nil {
		result.Status = "error"
		result.Error = "validation failed: " + err.Error()
		return result
	}

	// --- Conversation resolution ---
	// Phase 11 (explicit surface + external_ref) takes precedence over Phase 5.
	var effectiveConv *messaging.ConversationResult

	if params.req.Surface != "" && params.req.ExternalRef != "" {
		if _, keyErr := deriveBrokerInboundThreadKey(agent.ProjectID, params.req.ExternalRef); keyErr != nil {
			messaging.WriteDenialMetrics.Inc("broker.routed.phase11")
			result.Status = "conversation_not_resolved"
			result.Error = "invalid external_ref for thread conversation"
			return result
		}
		convResult, convErr := s.resolveBrokerInboundConversation(
			ctx, s.messageLog, agent.ProjectID,
			params.req.Surface, params.req.ExternalRef, params.req.ParentRef, params.req.DisplayName, agent.ID,
			params.req.Message.Channel, params.req.LegacyRef, "",
		)
		if convErr != nil {
			if externalRefOfOtherProject(convErr) {
				logReferenceRefused(ctx, routedInboundRoute, reasonExternalRefOfOtherProject, GetIdentityFromContext(ctx))
				result.Status = "conversation_not_resolved"
				result.Error = "conversation resolution failed"
				return result
			}
			messaging.WriteDenialMetrics.Inc("broker.routed.phase11")
			result.Status = "conversation_not_resolved"
			result.Error = "conversation resolution failed"
			return result
		} else {
			effectiveConv = convResult
		}
	}

	// Phase 5: inferred DM/thread conversation.
	senderUserID := params.req.Message.SenderID
	if effectiveConv == nil {
		convFromPhase5, convErr := s.resolvePhase5Conversation(ctx, senderUserID, agent.ID)
		if convErr != nil {
			messaging.WriteDenialMetrics.Inc("broker.routed.dm")
			result.Status = "conversation_not_resolved"
			result.Error = "conversation resolution failed"
			return result
		} else {
			effectiveConv = convFromPhase5
		}
	}

	// Validate attributed conversation.
	if effectiveConv != nil {
		if err := messaging.ValidateAttributed(effectiveConv.ConversationID); err != nil {
			messaging.WriteDenialMetrics.Inc("broker.routed.validate")
			result.Status = "conversation_not_resolved"
			result.Error = err.Error()
			return result
		}
	}

	// --- Auto-wake ---
	// Runs after authorization, hold check, structured validation, and
	// conversation resolution, immediately before delivery.
	wakeStillInitializing := false
	if autoWake {
		if ctx.Err() != nil {
			result.Status = "error"
			result.Error = requestEndedRefusal().dmError().Message
			return result
		}
		if params.beforeWake != nil {
			params.beforeWake()
		}
		var cancelWakeSend context.CancelFunc
		ctx, cancelWakeSend = detachDMWakeSend(ctx)
		defer cancelWakeSend()
		endWakeDelivery := s.beginWakeDelivery(agent.ID)
		defer endWakeDelivery()
		wakeCtx := withWakeResumeCause(ctx, WakeResumeCause{Sender: wakeSenderLabel(params.sender)})
		stillInit, dmErr, awaitErr := s.wakeOrAwaitStart(wakeCtx, agent)
		if dmErr != nil {
			result.Status = routedStatusForDMError(dmErr)
			result.Error = dmErr.Message
			return result
		}
		if awaitErr != nil {
			dmErr := startInProgressDMError(agent, awaitErr)
			result.Status = routedStatusForDMError(dmErr)
			result.Error = dmErr.Message
			return result
		}
		if stillInit {
			wakeStillInitializing = true
		}
	}

	// --- Allocate message UUID ---
	msgID := api.NewUUID()
	result.MessageID = msgID

	// --- Render delivery envelope ---
	renderInput := messaging.RenderDeliveryInput{
		MessageID:     msgID,
		ConvResult:    effectiveConv,
		Msg:           msg,
		CreatedAt:     params.now,
		IsMention:     !params.isPrimary,
		IsReply:       params.isPrimary && msg.Type == messages.TypeReply && strings.TrimSpace(msg.Metadata["RE-to"]) != "",
		FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, agent, msgID),
	}
	if len(params.coAddressees) > 0 {
		renderInput.CoAddressees = params.coAddressees
	}
	msg.DeliveryText = messaging.RenderDeliveryText(renderInput)

	// --- Persist before dispatch when hub.conduit_deliver is enabled (ptone/scion#7881, REQ-4) ---
	// Persisting before dispatch allows Conduit row binding (withDispatchMessageID)
	// and awaiting_session hold/re-drive, while preserving the non-fatal
	// PersistenceWarning fallback when CreateMessage fails. When hub.conduit_deliver
	// is off, preserve exact Phase A dispatch-first ordering.
	storeMsg := &store.Message{
		ID:            msgID,
		ProjectID:     params.req.ProjectID,
		Sender:        msg.Sender,
		SenderID:      senderUserID,
		Recipient:     msg.Recipient,
		RecipientID:   agent.ID,
		Msg:           msg.Msg,
		Type:          msg.Type,
		Urgent:        msg.Urgent,
		AgentID:       agent.ID,
		Channel:       msg.Channel,
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     params.now,
	}
	if storeMsg.Channel == "" && params.req.Surface != "" {
		if ch, chErr := messaging.SurfaceToChannel(params.req.Surface); chErr == nil {
			storeMsg.Channel = ch
		}
	}
	if effectiveConv != nil {
		storeMsg.ConversationID = effectiveConv.ConversationID
		if !params.isPrimary && effectiveConv.ConversationID != "" && effectiveConv.ConversationID == params.primaryPersistedConversation {
			storeMsg.FanoutCopy = true
			storeMsg.FanoutPrimaryID = params.primaryMessageID
		}
	}
	persisted := false
	var persistErr error
	persistRouted := func() error {
		err := s.store.CreateMessage(ctx, storeMsg)
		if err == nil {
			persisted = true
			result.persistedConversationID = storeMsg.ConversationID
			if params.req.Surface == "native" || (effectiveConv != nil && effectiveConv.Surface == "native") {
				targetMsgID := storeMsg.ID
				via := "primary"
				if params.isPrimary {
					if params.plan != nil && params.plan.PrimaryIsDefault {
						via = "default-agent"
					}
				} else {
					via = "mention"
					if params.primaryMessageID != "" {
						targetMsgID = params.primaryMessageID
					}
				}
				s.recordMessageRecipient(ctx, targetMsgID, agent.ID, via)
			}
		}
		return err
	}
	if s.conduitDeliverEnabled() {
		persistErr = persistRouted()
	}

	// --- Dispatch ---
	dispatchParent := ctx
	routedMsgID := ""
	var routedStorePtr *store.Message
	if persisted {
		dispatchParent = withDispatchMessageID(ctx, msgID)
		routedMsgID = msgID
		routedStorePtr = storeMsg
	}
	retryCtx, cancel := context.WithTimeout(dispatchParent, 30*time.Second)
	defer cancel()

	// The record is logged from a copy carrying the effective conversation,
	// before dispatch, so the dispatched message is unchanged.
	recordMsg := *msg
	if effectiveConv != nil {
		recordMsg.ConversationID = effectiveConv.ConversationID
	}
	logMessageRecord(s.recordLog(), agent, &recordMsg)
	retryOpts := []dispatchRetryOption{
		withSyncAutoWakeHook(func(_ context.Context, target *store.Agent) (context.Context, context.CancelFunc, error) {
			if params.beforeWake != nil {
				params.beforeWake()
			}
			wctx, wcancel := dispatchContext(ctx, scheduledWakeBudget)
			defer wcancel()
			wctx = withWakeResumeCause(wctx, WakeResumeCause{
				MessageID: routedMsgID,
				Sender:    wakeSenderLabel(params.sender),
			})
			endWakeDelivery := s.beginWakeDelivery(target.ID)
			if err := s.syncWakeForDM(wctx, target, false, params.sender); err != nil {
				if errors.Is(err, errWakeStillInitializing) {
					if persisted && routedMsgID != "" {
						holdCtx, holdCancel := dispatchContext(dispatchParent, 30*time.Second)
						heldAfterWake, holdErr := s.holdMessageAwaitingReady(holdCtx, target, routedMsgID, routedStorePtr)
						holdCancel()
						if holdErr != nil {
							endWakeDelivery()
							return nil, nil, holdErr
						}
						if heldAfterWake {
							endWakeDelivery()
							return nil, nil, errHeldAfterAutoWake
						}
					}
				} else {
					endWakeDelivery()
					return nil, nil, err
				}
			}
			newCtx, newCancel := dispatchContext(dispatchParent, 30*time.Second)
			if err := s.refreshHoldLaunchAfterWake(newCtx, target, routedMsgID, routedStorePtr); err != nil {
				newCancel()
				endWakeDelivery()
				return nil, nil, err
			}
			return newCtx, func() {
				newCancel()
				endWakeDelivery()
			}, nil
		}),
	}
	var dispatchErr error
	var heldDelivery bool
	if wakeStillInitializing && persisted && routedMsgID != "" {
		heldDelivery, dispatchErr = s.holdMessageAwaitingReady(retryCtx, agent, routedMsgID, routedStorePtr)
	}
	if !heldDelivery && dispatchErr == nil {
		_, dispatchErr = s.holdOrDispatch(retryCtx, agent, routedMsgID, routedStorePtr, func() error {
			return dispatchWithBrokerRetry(retryCtx, s.deliveryMarker(), nil, dispatcher, agent, msg.Msg, msg.Urgent, msg, retryOpts...)
		})
	}
	if errors.Is(dispatchErr, ErrBrokerTimeout) {
		if persisted {
			_ = s.markFailed(ctx, msgID, dispatchErr.Error())
		}
		result.Status = "error"
		result.Error = "broker unreachable after 30s deadline"
		return result
	} else if dispatchErr != nil {
		if isHoldQueueLimitErr(dispatchErr) {
			qErr := s.agentMessageQueueFullError(agent, dispatchErr)
			if persisted {
				_ = s.markFailed(ctx, msgID, qErr.Message)
			}
			result.Status = "error"
			result.Error = qErr.Message
			return result
		}
		var wakeRefused *errAutoWakeRefused
		if errors.As(dispatchErr, &wakeRefused) && wakeRefused.dmErr != nil {
			if persisted {
				_ = s.markFailed(ctx, msgID, wakeRefused.dmErr.Message)
			}
			result.Status = routedStatusForDMError(wakeRefused.dmErr)
			result.Error = wakeRefused.dmErr.Message
			return result
		}
		var idleErr *errAgentIdleSuspending
		if errors.As(dispatchErr, &idleErr) {
			susp := idleErr.asSuspendedAgent()
			phase := "suspended"
			if susp != nil && susp.Phase != "" {
				phase = susp.Phase
			}
			refusal := fmt.Sprintf("agent is %s", phase)
			if persisted {
				_ = s.markFailed(ctx, msgID, refusal)
			}
			result.Status = "not_running"
			result.Error = refusal
			return result
		}
		if persisted {
			_ = s.markFailed(ctx, msgID, dispatchErr.Error())
		}
		s.messageLog.Error("routed inbound dispatch failed",
			"agent_slug", agent.Slug, "error", dispatchErr)
		result.Status = "error"
		result.Error = "dispatch failed: " + dispatchErr.Error()
		return result
	}

	if !persisted && persistErr == nil {
		persistErr = persistRouted()
	}
	if persistErr != nil {
		s.messageLog.Error("Failed to persist routed inbound message",
			"error", persistErr, "message_id", msgID, "agent_slug", agent.Slug)
		// Persistence failure is nonfatal once dispatch succeeded.
		result.PersistenceWarning = "message dispatched but persistence failed: " + persistErr.Error()
	} else {
		s.events.PublishUserMessage(ctx, storeMsg, nil, nil)
	}

	// --- Reply affinity ---
	s.mu.RLock()
	wcsAffinity := s.webChatStore
	s.mu.RUnlock()
	if wcsAffinity != nil && msg.Channel != "" && senderUserID != "" {
		if err := wcsAffinity.RecordChannel(ctx, senderUserID, params.req.ProjectID, agent.ID, msg.Channel, params.now); err != nil {
			s.messageLog.Error("Failed to record channel for routed inbound",
				"user_id", senderUserID, "agent_id", agent.ID, "error", err)
		}
		if err := wcsAffinity.TouchThread(ctx, senderUserID, params.req.ProjectID, agent.ID, storeMsg.ID, params.now); err != nil {
			s.messageLog.Error("Failed to update thread watermark for routed inbound",
				"user_id", senderUserID, "agent_id", agent.ID, "error", err)
		}
	}

	// --- Audit log ---
	if s.dedicatedMessageLog != nil {
		logAttrs := []any{
			"agent_id", agent.ID,
			"agent_slug", agent.Slug,
			"project_id", params.req.ProjectID,
			"message_id", msgID,
			"source", "broker-inbound-routed",
			"type", msg.Type,
			// The record was written before dispatch; this is the outcome.
			logging.AttrLogKind, logging.LogKindEvent,
			logging.AttrSender, msg.Sender,
			logging.AttrRecipient, msg.Recipient,
		}
		if storeMsg.ConversationID != "" {
			logAttrs = append(logAttrs, "conversation_id", storeMsg.ConversationID)
		}
		s.dedicatedMessageLog.Info("routed inbound message delivered", logAttrs...)
	}

	// F2b (design doc §3.3): the agent was just dispatched and persisted
	// into a group conversation — record it as a participant (listing
	// index only, best-effort, never fails this response — AC-12).
	if effectiveConv != nil && effectiveConv.Kind == "group" {
		emitActivity := !params.isPrimary || (params.plan != nil && isMentionedAgentSlug(params.plan.MentionNames, agent.Slug))
		ensureGroupParticipantsWithActor(ctx, s, effectiveConv.ConversationID, []*store.Agent{agent}, params.sender, emitActivity)
		// List the posting user as a participant too, mirroring the native
		// group path, once their message is stored in the conversation.
		// Idempotent across the recipients of one post.
		if persisted {
			s.ensureGroupUserParticipant(ctx, effectiveConv.ConversationID, senderUserID)
			if senderUser, ok := params.sender.(*AuthenticatedUser); ok && senderUser != nil &&
				storeMsg.ConversationID != "" && params.req.ProjectID != "" {
				isCopy := !params.isPrimary
				delivSurface := "group_post"
				delivVia := "explicit"
				var mentionAgentIDs []string
				var recipAgent *store.Agent
				if isCopy {
					delivSurface = "mention_delivery"
					delivVia = "body-mention"
					recipAgent = agent // single-recipient mention copy (arch-go-v1)
				} else {
					if params.plan != nil && params.plan.PrimaryIsDefault {
						delivVia = "default-agent"
					}
					if params.plan != nil {
						for _, ag := range params.plan.Agents {
							if ag != nil && ag.ID != "" {
								mentionAgentIDs = append(mentionAgentIDs, ag.ID)
							}
						}
						if len(params.plan.Agents) == 1 {
							recipAgent = agent // single-recipient routed delivery (arch-go-v1)
						}
					}
				}
				s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
					ProjectID:       params.req.ProjectID,
					ConversationID:  storeMsg.ConversationID,
					MessageID:       storeMsg.ID,
					CreatedAt:       storeMsg.CreatedAt,
					MessageType:     storeMsg.Type,
					Body:            storeMsg.Msg, // [D2]: persisted Msg
					Urgent:          storeMsg.Urgent,
					AttachmentCount: len(msg.Attachments),
					SenderKind:      "user",
					SenderID:        senderUser.ID(),
					SenderSlug:      senderUser.Email(),
					SenderName:      senderUser.DisplayName(),
					SenderProjectID: params.req.ProjectID,
					// Hub-verified broker HMAC identity only (v1 §3.3a, arch-go-v1 pin (c)).
					IsBridgeSender:  GetBrokerIdentityFromContext(ctx) != nil,
					RecipientKind:   "agent",
					RecipientID:     agent.ID,
					RecipientAgent:  recipAgent,
					DeliverySurface: delivSurface,
					DeliveryVia:     delivVia,
					Copy:            isCopy,
					FanoutCopy:      storeMsg.FanoutCopy,
					DedupKey:        storeMsg.FanoutPrimaryID,
					MentionAgentIDs: mentionAgentIDs,
				})
			}
		}
	}

	result.Status = "delivered"
	return result
}
