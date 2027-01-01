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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
)

// sanitizeCrossProjectObserver strips body and attachment content from an
// observer StructuredMessage so that cross-project broker publications do not
// leak payload to unrelated project members. Metadata keys unrelated to
// attachments and artifact references are preserved.
func sanitizeCrossProjectObserver(msg *messages.StructuredMessage) {
	msg.Msg = ""
	msg.Attachments = nil
	msg.ArtifactRefsAdmitted = false
	msg.AttachmentDeliveries = nil
	msg.AttachmentPlan = nil
	if msg.Metadata != nil {
		sanitized := make(map[string]string, len(msg.Metadata))
		for k, v := range msg.Metadata {
			if k != attachmentsMetadataKey && k != artifacts.MessageMetadataKey {
				sanitized[k] = v
			}
		}
		msg.Metadata = sanitized
	}
}

// OutboundMessageRequest is the request body for POST /api/v1/agents/{id}/outbound-message.
type OutboundMessageRequest struct {
	Recipient   string            `json:"recipient,omitempty"`
	RecipientID string            `json:"recipient_id,omitempty"`
	Msg         string            `json:"msg"`
	Type        string            `json:"type,omitempty"`
	Urgent      bool              `json:"urgent,omitempty"`
	Attachments []string          `json:"attachments,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`

	// AttachmentIDs names attachments stored as artifacts that the sending
	// agent uploaded (POST /api/v1/chat/attachments), by id
	// (ptone/scion#4596). They are bound to the stored message and
	// delivered to agent recipients. Attachments keeps meaning hub-local
	// paths.
	AttachmentIDs []string `json:"attachment_ids,omitempty"`

	// ConversationID is an explicit conversation assertion from the caller.
	// When set, the hub authorizes the agent for this conversation and
	// persists the message into it, bypassing the DeriveConversationKey
	// derivation. When empty, derivation from ThreadID or sender/recipient
	// principals applies as before. See DEF-138 §3.1 rules 1-3.
	ConversationID string `json:"conversation_id,omitempty"`
	// ConversationRef is a human-readable conversation reference (DEF-142).
	// Accepted forms: conv:<uuid>, @<agent-slug>, @<email>, #<thread-name>.
	// Mutually exclusive with ConversationID — setting both is a 400.
	// When set, the hub resolves the reference to a ConversationID via
	// messaging.Resolve, then routes through the existing DEF-138 path.
	ConversationRef string `json:"conversation_ref,omitempty"`

	// ReplyToMessageID is an optional explicit parent message ID (UUID) that
	// this outbound message replies to (e.g. an accepted outbound personal
	// delegate DM message ID; ptone/scion#12406). Validated fail-closed
	// against the authenticated replying agent, delegate owner, conversation,
	// direction, and project access. When omitted, stored as NULL.
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`

	// Wake requests that a suspended target agent be resumed before
	// message delivery (#1691). Only meaningful for agent-to-agent DMs;
	// ignored for user and group recipients (zero resumes invoked).
	Wake bool `json:"wake,omitempty"`

	// Decisions makes the message a decision prompt: one or more decisions
	// for a user or a conversation (design choices v4, 4.3). Gated by the
	// web.decisions experiment; the hub validates and normalizes them,
	// stores them with the message, and renders Msg (the optional intro)
	// followed by a markdown fallback of the decisions.
	Decisions []messages.DecisionInput `json:"decisions,omitempty"`
	// DecisionsUpdate allows Decisions to replace decisions whose keys already
	// exist (a new version each). Valid only with Decisions.
	DecisionsUpdate bool `json:"decisions_update,omitempty"`

	// SecretRequests makes the message a secret request prompt asking a user to
	// supply one or more agent-scoped secrets (ptone/scion#8747). Gated by the
	// hub.agent_secrets experiment.
	SecretRequests []messages.SecretRequestInput `json:"secret_requests,omitempty"`
	// SecretRequestsUpdate allows SecretRequests to replace pending secret
	// requests for the named keys (a new version each). Valid only with
	// SecretRequests.
	SecretRequestsUpdate bool `json:"secret_requests_update,omitempty"`

	// CommandRequest makes the message a command-execution proposal asking a
	// named human to approve running one script in their execution container
	// (ptone/scion#9278). Gated by the hub.command_requests experiment.
	CommandRequest *messages.CommandRequestInput `json:"command_request,omitempty"`
	// CommandRequestUpdate allows CommandRequest to replace a pending command
	// request for the same key (creating the next version). Valid only with
	// CommandRequest.
	CommandRequestUpdate bool `json:"command_request_update,omitempty"`

	// Update carries the typed proactive update payload when addressing
	// voice-delegate:<user-id> (ptone/scion#12549).
	Update *hubvoice.ProactiveUpdateInput `json:"update,omitempty"`
	// This outbound path never accepted a raw field. A "raw" member in the
	// request body is an unknown field and is ignored by JSON decoding; it
	// is not a message-raw ingress (see .design/agent-keys-raw-inventory.md).
}

// deliveryPath identifies how an outbound message should be persisted and dispatched.
type deliveryPath int

const (
	// deliveryAgentDM: agent-to-agent direct message (DEF-164 path).
	// Persists via CreateMessage, dispatches via managedAgentMessage or runtime broker,
	// publishes observer-only event to MessageBrokerProxy.
	deliveryAgentDM deliveryPath = iota

	// deliveryUserBroker: user message routed through MessageBrokerProxy.
	// Persistence and SSE publishing handled by the broker's deliverToUser callback.
	deliveryUserBroker

	// deliveryUserDirect: user message persisted and dispatched directly.
	// Persists via CreateMessage, publishes SSE via events.PublishUserMessage,
	// dispatches via ChannelRegistry. Used when MessageBrokerProxy is unavailable.
	deliveryUserDirect
	deliveryDelegateDirect
	deliveryProactiveUpdate
)

// routingResult captures all addressing, conversation, and transport decisions
// made by resolveOutboundRouting. The handler uses this result to build the
// message envelope, persist, and dispatch.
type routingResult struct {
	// Recipient addressing (S1 output, or S5 DEF-152 derivation).
	Recipient   string // Wire format: "user:<name>" or "agent:<slug>"
	RecipientID string // UUID

	// Conversation (S3 + S4 output).
	ConversationID string
	// Asserted is true only when the caller supplied an explicit conversation_id
	// and it was authorized (DEF-138 Rule 1). False for derived conversations (Rules 2/3).
	Asserted bool
	// ConvResult holds the full conversation metadata when S4 resolved or
	// created a conversation. Nil if conversation resolution was skipped.
	ConvResult *messaging.ConversationResult

	// Transport (S2 + S6 output).
	Channel  string
	ThreadID string

	// Delivery path selector.
	DeliveryPath deliveryPath

	// Agent-to-agent specific (DEF-164). Non-nil only when DeliveryPath == deliveryAgentDM.
	TargetAgent *store.Agent

	// Personal delegate specific (ptone/scion#12181). Non-empty only when
	// DeliveryPath == deliveryDelegateDirect.
	DelegateID string

	// Proactive update specific (ptone/scion#12549). Non-empty only when
	// DeliveryPath == deliveryProactiveUpdate.
	ProactiveOwnerUserID string

	// Pre-validated reply / cross-conversation source reference (ptone/scion#13359).
	// Populated by resolveProactiveOutboundRouting before any conversation row
	// is created so unauthorized references leave zero persisted rows.
	ReplyRefPrevalidated bool
	SameConvReplyToID    string
	SourceConversationID string
	SourceMessageID      string

	// Group addressing metadata (S6 DEF-160).
	// Recipients is the JSON-encoded map of participant IDs for group messages.
	Recipients string
	GroupID    string

	// Provenance flags for downstream logic.
	// ConvRefResolved tracks whether the request entered via conversation_ref (DEF-160).
	ConvRefResolved bool
	// Def152DerivedRecipient tracks whether S5 derived the addressee from the conversation.
	Def152DerivedRecipient bool
	// UserResolved tracks whether RecipientID came from user resolution (GetUser/GetUserByEmail).
	UserResolved bool
	// ExplicitUserRecipient records that S1 resolved a caller-supplied user
	// recipient, even if S6 later overwrote Recipient/UserResolved for group routing.
	ExplicitUserRecipient bool
}

// outboundThreadState is the result of outboundThreadConversationState.
type outboundThreadState int

const (
	// outboundThreadMissing: nothing the resolver would reuse exists, so it
	// would mint a new, participant-less group conversation.
	outboundThreadMissing outboundThreadState = iota
	// outboundThreadExists: a live webchat topic or a native conversation
	// with the thread's external_ref exists and will be reused.
	outboundThreadExists
	// outboundThreadDeleted: the thread is a webchat topic that has been
	// soft-deleted. The resolver would reuse its conversation, but nobody can
	// see it any more.
	outboundThreadDeleted
)

// outboundThreadConversationState reports whether a free-text thread key
// (extRef = "thread:<project>:<threadID>") names a conversation that
// ResolveOrCreateConversationByKey would reuse rather than mint, and whether
// that conversation is still visible:
//
//   - a live webchat topic for threadID in projectID (when tl is set): exists. A topic that
//     has no conversation_id yet also counts; the resolver refuses to mint
//     for it and reports its own error.
//   - a soft-deleted webchat topic for threadID in projectID: deleted. This is stricter
//     than the resolver, which reuses a deleted topic's conversation.
//   - otherwise, a native conversation whose external_ref is extRef: exists.
//   - otherwise: missing.
//
// Lookup failures other than "not found" are returned as errors.
//
// The check and the resolver's upsert are not atomic: if the conversation is
// deleted in between, the resolver mints a fresh row. The window is tiny and
// needs a concurrent deletion, so it is accepted.
func outboundThreadConversationState(
	ctx context.Context,
	cr messaging.ConversationReader,
	tl messaging.TopicConversationLookup,
	projectID, extRef, threadID string,
) (outboundThreadState, error) {
	if tl != nil {
		// Topics are looked up within the sender's project: a topic of
		// another project is answered exactly like a missing one.
		_, err := tl.GetTopicConversationIDInProject(ctx, projectID, threadID)
		if err == nil {
			return outboundThreadExists, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return outboundThreadMissing, fmt.Errorf("topic lookup: %w", err)
		}
		_, err = tl.GetTopicConversationIDIncludingDeletedInProject(ctx, projectID, threadID)
		if err == nil {
			return outboundThreadDeleted, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return outboundThreadMissing, fmt.Errorf("topic lookup (including deleted): %w", err)
		}
	}
	if _, err := cr.GetConversationByExternalRef(ctx, "native", extRef); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return outboundThreadMissing, nil
		}
		return outboundThreadMissing, fmt.Errorf("conversation lookup: %w", err)
	}
	return outboundThreadExists, nil
}

// resolveOutboundRouting consolidates recipient resolution, conversation
// authorization, and transport selection into a single routing decision.
// Returns a routingResult that the handler uses to build the message envelope
// and select the dispatch path, or an error with an HTTP status code.
//
// Encapsulates stages S1-S6 from the original inline implementation:
//
//	S1: Recipient resolution (UUID/email lookup)
//	S2: Channel affinity + validation
//	S3: ConversationRef resolution (DEF-142)
//	S4: Conversation authorization (DEF-138)
//	S5: Addressee derivation (DEF-152)
//	S6: Group/direct routing fixups (DEF-160/161/158)
func (s *Server) resolveOutboundRouting(
	ctx context.Context,
	w http.ResponseWriter,
	req *OutboundMessageRequest,
	agent *store.Agent,
) (*routingResult, error) {
	result := &routingResult{}

	// ─────────────────────────────────────────────────────────────────────────
	// S1: Recipient Resolution (UUID/email lookup)
	// ─────────────────────────────────────────────────────────────────────────
	recipientID := req.RecipientID
	recipient := req.Recipient
	userResolved := false
	explicitUserRecipient := false

	if recipientID == "" && recipient != "" {
		if strings.HasPrefix(recipient, hubvoice.ProactiveRecipientPrefix) {
			return resolveProactiveOutboundRouting(ctx, s, w, req, agent)
		}
		// Explicit recipient string provided without an ID — resolve the user.
		// Accept "user:<identifier>" or bare "<identifier>".
		identifier := strings.TrimPrefix(recipient, "user:")

		// Exact resolution only — UUID or email (DEF-126 P2).
		// Display-name substring matching is removed.
		if _, parseErr := uuid.Parse(identifier); parseErr == nil {
			// Token is a UUID — direct lookup by primary key.
			u, err := s.store.GetUser(ctx, identifier)
			if err == nil {
				// A project visitor this agent may not send to is
				// answered as an unknown user (visitorRecipientRefusal).
				err = s.visitorRecipientRefusal(ctx, agent, u)
			}
			if err == nil {
				recipientID = u.ID
				recipient = "user:" + userAddressName(u)
				userResolved = true
				explicitUserRecipient = true
			} else if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
					fmt.Sprintf("user:%s is not a valid addressee. No user exists with that ID.", identifier), nil)
				return nil, err
			} else {
				s.messageLog.Error("user lookup by ID failed", "identifier", identifier, "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"user lookup failed due to an internal error", nil)
				return nil, err
			}
		} else if strings.Contains(identifier, "@") {
			// Token contains @ — exact email lookup, case-folded (checks primary + verified linked Google emails).
			u, err := s.resolveUserByEmail(ctx, identifier)
			if err == nil {
				recipientID = u.ID
				name := u.Email
				if name == "" {
					name = u.ID
				}
				recipient = "user:" + name
				userResolved = true
				explicitUserRecipient = true
			} else if errors.Is(err, store.ErrNotSingular) {
				writeError(w, http.StatusBadRequest, ErrCodeAddrAmbiguous,
					fmt.Sprintf("user:%s is not a valid addressee. Multiple users match that email; resolve the duplicate before sending.", identifier), nil)
				return nil, err
			} else if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
					fmt.Sprintf("user:%s is not a valid addressee. No user exists with that email.", identifier), nil)
				return nil, err
			} else {
				s.messageLog.Error("user lookup by email failed", "identifier", identifier, "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"user lookup failed due to an internal error", nil)
				return nil, err
			}
		} else {
			// Token is neither a UUID nor an email — refuse.
			err := fmt.Errorf("malformed address")
			writeError(w, http.StatusBadRequest, ErrCodeAddrMalformed,
				fmt.Sprintf("user:%s is not a valid addressee. Address a user by exact email (user:name@example.com) or by id. Names are not unique and cannot be resolved.", identifier), nil)
			return nil, err
		}
	} else if recipientID != "" && req.ConversationID == "" && req.ConversationRef == "" {
		// A25.8 R1 (p2a-u2 review): a caller-supplied recipient_id is raw
		// payload, never resolved by the UUID/email branch above (which only
		// runs when recipientID starts empty). Left unvalidated, it flows
		// straight into DeriveConversationKey as RecipientKind:"user" (Rules
		// 2/3 below) and then into the new A25.6/A25.7 participant
		// registration — an agent could supply another agent's UUID as
		// recipient_id and the hub would write a "user:<that-agent's-uuid>"
		// participant row for a principal that was never a user. Resolve it
		// with GetUser before any key derivation or write, exactly like the
		// UUID arm above.
		//
		// Scoped to skip when ConversationID/ConversationRef is set (DEF-138
		// Rule 1, A25.9 spec correction to A25.8 R1): recipientID is never
		// used to derive a key, create a conversation, or register
		// participants on this path; the asserted conversation is
		// authorized independently in S4. recipientID can legitimately be
		// an agent's ID there (TestOutboundDMAuthz_ConversationID_
		// Allowed_Persisted for ConversationID; TestHandleAgentOutboundMessage_
		// A259_R1_ConversationRef_AgentPeer_Allowed for ConversationRef),
		// and requiring it to be a user would break those paths for no
		// security benefit.
		u, err := s.store.GetUser(ctx, recipientID)
		if err == nil {
			// A project visitor this agent may not send to is answered
			// as an unknown user (visitorRecipientRefusal).
			err = s.visitorRecipientRefusal(ctx, agent, u)
		}
		if err == nil {
			recipientID = u.ID
			if recipient == "" {
				recipient = "user:" + userAddressName(u)
			}
			userResolved = true
			explicitUserRecipient = true
		} else if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
				fmt.Sprintf("recipient_id %s is not a valid addressee. No user exists with that ID.", recipientID), nil)
			return nil, err
		} else {
			s.messageLog.Error("user lookup by recipient_id failed", "recipient_id", recipientID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"user lookup failed due to an internal error", nil)
			return nil, err
		}
	}

	// DEF-152: relax the guard so that a request carrying a conversation_ref
	// (but no explicit recipient) can reach the resolver. The resolver derives
	// the addressing from the conversation itself. Requests with NEITHER a
	// recipient NOR a conversation_ref are still rejected.
	if recipientID == "" && recipient == "" && req.ConversationRef == "" {
		err := fmt.Errorf("recipient required")
		ValidationError(w, "recipient is required — use 'user:<email>' or 'user:<id>' for a user, '@<agent>' for an agent, or 'conv:<id>' for a conversation", nil)
		return nil, err
	}

	// ─────────────────────────────────────────────────────────────────────────
	// S2: Channel Affinity + Validation
	// ─────────────────────────────────────────────────────────────────────────
	// Reply affinity: when the agent sends an untagged reply (no conversation_ref),
	// check webchat_conversation_context for the (recipient, project, agent) triple.
	// If a row exists, route to the channel the user last spoke from.
	var channel string
	var threadKey string
	s.mu.RLock()
	wcsAffinity := s.webChatStore
	s.mu.RUnlock()
	if req.ConversationRef == "" && recipientID != "" && wcsAffinity != nil && s.GetMessageBrokerProxy() != nil {
		if lastCh, err := wcsAffinity.GetLastChannel(ctx, recipientID, agent.ProjectID, agent.ID); err != nil {
			s.messageLog.Error("Failed to look up reply affinity",
				"recipient_id", recipientID, "agent_id", agent.ID, "error", err)
			// Non-fatal: fall through to fan-out-to-all behavior.
		} else if lastCh != "" {
			channel = lastCh
		}
	}

	// Validate channel against registered channels.
	if !s.validateChannelRegistered(w, channel) {
		return nil, fmt.Errorf("channel validation failed")
	}

	// Validate the message envelope after S1-S2 resolution but before
	// conversation resolution (DEF-16: validation must run before creating
	// a conversation row). We validate using the S1-resolved recipient values.
	validationMsg := &messages.StructuredMessage{
		Sender:         "agent:" + agent.Slug,
		SenderID:       agent.ID,
		Recipient:      recipient,
		RecipientID:    recipientID,
		Msg:            req.Msg,
		Type:           req.Type,
		Urgent:         req.Urgent,
		Attachments:    req.Attachments,
		Channel:        channel,
		Metadata:       stripClientAttachmentRefs(req.Metadata),
		ConversationID: req.ConversationID,
	}
	if err := messaging.ValidateStructured(validationEnvelopeWithAttachmentIDs(validationMsg, req.AttachmentIDs)); err != nil {
		ValidationError(w, err.Error(), nil)
		return nil, err
	}

	// Reject the reserved in-process channel before conversation resolution
	// (S3/S4) so a refused send never creates an orphaned DM conversation
	// (ptone/scion#7043).
	if channel == eventbus.InProcessBusName {
		s.messageLog.Warn("Outbound message names a reserved channel",
			"agent_id", agent.ID, "channel", channel)
		ValidationError(w, fmt.Sprintf("channel %q is reserved for internal use", channel), nil)
		return nil, fmt.Errorf("%w: %q", eventbus.ErrReservedChannel, channel)
	}

	// ─────────────────────────────────────────────────────────────────────────
	// S3: ConversationRef Resolution (DEF-142)
	// ─────────────────────────────────────────────────────────────────────────
	// Resolve ConversationRef → ConversationID before the DEF-138 routing block.
	// The resolved ID then flows through the existing explicit authorization path.
	convRefResolved := false
	if req.ConversationRef != "" {
		authKind, authID := authenticatedSender(ctx)
		if authKind == "" || authID == "" {
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"authenticated identity required for conversation_ref", nil)
			return nil, fmt.Errorf("authentication required")
		}
		var resolveOpts []messaging.ResolveOption
		if wcsAffinity != nil {
			resolveOpts = append(resolveOpts, messaging.WithResolveTopicLookup(wcsAffinity))
		}
		resolveResult, resolveErr := messaging.Resolve(ctx, s.store, req.ConversationRef, messaging.ResolveContext{
			SenderPrincipalKind: authKind,
			SenderPrincipalID:   authID,
			ProjectID:           agent.ProjectID, // from the authenticated agent, NOT from the request
		}, resolveOpts...)
		if resolveErr != nil {
			var resErr *messaging.ResolutionError
			if errors.As(resolveErr, &resErr) {
				// DEF-142 AC-3: disclosure decision delegates to the allowlist.
				if disclosableResolutionReason(resErr.Reason) {
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
						"conversation_ref resolution failed: "+resErr.Error(), nil)
				} else {
					s.messageLog.Info("DEF-142: conversation_ref resolution denied",
						"conversation_ref", req.ConversationRef,
						"reason", resErr.Reason,
					)
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
						"conversation_ref could not be resolved: not a member of this conversation or it does not exist; message the agent by name (@<agent-name>) or user (@<email>) instead", nil)
				}
				return nil, resolveErr
			}
			// ParseReference returns store.ErrInvalidInput for malformed refs.
			if errors.Is(resolveErr, store.ErrInvalidInput) {
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					"conversation_ref resolution failed: "+resolveErr.Error(), nil)
				return nil, resolveErr
			}
			s.messageLog.Error("DEF-142: Resolve failed for conversation_ref",
				"conversation_ref", req.ConversationRef,
				"error", resolveErr,
			)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"conversation reference resolution failed", nil)
			return nil, resolveErr
		}
		// Promote to ConversationID so the existing DEF-138 authorization
		// block handles it identically to a caller-supplied UUID.
		req.ConversationID = resolveResult.ConversationID
		convRefResolved = true
	}

	// ─────────────────────────────────────────────────────────────────────────
	// S4: Conversation Authorization (DEF-138)
	// ─────────────────────────────────────────────────────────────────────────
	// DEF-138 §3.1 conversation routing rules:
	//   Rule 1: Caller named a conversation → authorize it, then use it.
	//   Rule 2: Caller named a thread       → derive thread:{project}:{thread}.
	//   Rule 3: Caller named only principals → derive dm:{kind}:{id}:{kind}:{id}.
	var convResult *messaging.ConversationResult
	var asserted bool
	if req.ConversationID != "" {
		// Rule 1: explicit conversation assertion from the caller.
		authKind, authID := authenticatedSender(ctx)
		if authKind == "" || authID == "" {
			writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
				"authenticated identity required for caller-supplied conversation_id", nil)
			return nil, fmt.Errorf("authentication required")
		}

		conv, convErr := s.store.GetConversation(ctx, req.ConversationID)
		if convErr != nil {
			if errors.Is(convErr, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					"caller-supplied conversation_id does not exist", nil)
				return nil, convErr
			}
			s.messageLog.Error("DEF-138: GetConversation failed for caller-supplied conversation_id",
				"conversation_id", req.ConversationID,
				"error", convErr,
			)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"conversation lookup failed", nil)
			return nil, convErr
		}
		if conv == nil {
			err := fmt.Errorf("conversation not found")
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"caller-supplied conversation_id does not exist", nil)
			return nil, err
		}

		// Authority differs by conversation kind. The DM key IS the ACL
		// for direct conversations; group conversations are scoped by
		// project containment.
		switch conv.Kind {
		case "direct":
			if err := messages.CheckDMParticipantKey(conv.Kind, conv.ExternalRef, authKind, authID); err != nil {
				s.messageLog.Warn("DEF-138: direct conversation authorization failed (outbound)",
					"conversation_id", conv.ID,
					"auth_kind", authKind,
					"auth_id", authID,
					"error", err,
				)
				writeConversationIDNotFound(ctx, w, "/api/v1/agents/"+agent.ID+"/outbound-message", "sender is not a participant of the direct conversation", authKind, authID)
				return nil, err
			}
		case "group":
			// Deny when either project ID is unset (empty or zero UUID).
			const zeroUUID = "00000000-0000-0000-0000-000000000000"
			convProjUnset := conv.ProjectID == nil || *conv.ProjectID == "" || *conv.ProjectID == zeroUUID
			agentProjUnset := agent.ProjectID == "" || agent.ProjectID == zeroUUID
			if convProjUnset || agentProjUnset || *conv.ProjectID != agent.ProjectID {
				s.messageLog.Warn("DEF-138: group conversation project mismatch or unset project (outbound)",
					"conversation_id", conv.ID,
					"conv_project_id", conv.ProjectID,
					"agent_project_id", agent.ProjectID,
				)
				writeConversationIDNotFound(ctx, w, "/api/v1/agents/"+agent.ID+"/outbound-message", "group conversation is not in the sending agent's project", authKind, authID)
				return nil, fmt.Errorf("project mismatch")
			}

			// The sender's message mode applies to group posts
			// (group_message_mode.go).
			decision, ok := s.checkAgentGroupPost(ctx, w, agent, conv.ID)
			if !ok {
				return nil, fmt.Errorf("group post refused: %s", decision.Reason)
			}

			// Auto-register sender as participant (listing concern, non-fatal)
			// when its message mode allows joining by posting.
			if authKind, authID := authenticatedSender(ctx); authID != "" && decision.MayJoin {
				if ensureErr := s.store.EnsureParticipant(ctx, &store.ConversationParticipant{
					ConversationID: req.ConversationID,
					PrincipalKind:  authKind,
					PrincipalID:    authID,
					Role:           "member",
				}); ensureErr != nil {
					s.messageLog.Warn("auto-register sender as participant failed (listing gap, not access)",
						"conversation_id", req.ConversationID,
						"principal_kind", authKind,
						"principal_id", authID,
						"error", ensureErr)
				}
			}
		default:
			// Unknown conversation kind — fail closed.
			s.messageLog.Warn("DEF-138: unknown conversation kind, denying (outbound)",
				"conversation_id", conv.ID,
				"kind", conv.Kind,
			)
			writeConversationIDNotFound(ctx, w, "/api/v1/agents/"+agent.ID+"/outbound-message", "unsupported conversation kind", authKind, authID)
			return nil, fmt.Errorf("unknown kind")
		}

		// Authorization passed — honour the caller's assertion.
		asserted = true
		convResult = &messaging.ConversationResult{
			ConversationID: req.ConversationID,
			ExternalRef:    conv.ExternalRef,
			Kind:           conv.Kind,
			Surface:        conv.Surface,
			DisplayName:    conv.DisplayName,
		}
	} else {
		// Rules 2/3: derive DM conversation from the sender/recipient principal pair.
		extRef, kind, projID, deriveErr := messaging.DeriveConversationKey(messaging.KeyInputs{
			ProjectID:     agent.ProjectID,
			SenderKind:    "agent",
			SenderID:      agent.ID,
			RecipientKind: "user",
			RecipientID:   recipientID,
		})
		if deriveErr != nil {
			messaging.WriteDenialMetrics.Inc("outbound.derive")
			writeError(w, http.StatusConflict, ErrCodeConversationNotResolved,
				"conversation key derivation failed: "+deriveErr.Error(), nil)
			return nil, deriveErr
		} else {
			var keyOpts []messaging.ConversationByKeyOption
			s.mu.RLock()
			wcs := s.webChatStore
			s.mu.RUnlock()
			if wcs != nil {
				keyOpts = append(keyOpts, messaging.WithKeyTopicLookup(wcs))
			}
			// A25.6 F1/F3: register both DM principals as participants so
			// the conversation is discoverable via `conversation list`.
			keyOpts = append(keyOpts, messaging.WithParticipants(s.store))
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateConversationByKey(ctx, s.store, s.messageLog, extRef, kind, projID, keyOpts...)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc("outbound.resolve")
				s.messageLog.Error("conversation resolution failed", "error", convErr)
				writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
				return nil, convErr
			} else {
				// A thread conversation is a group conversation: the
				// sender's message mode applies (group_message_mode.go).
				// Posting by thread key never registers the sender.
				if convResult.Kind == "group" {
					if decision, ok := s.checkAgentGroupPost(ctx, w, agent, convResult.ConversationID); !ok {
						return nil, fmt.Errorf("group post refused: %s", decision.Reason)
					}
				}
				if err := messaging.ValidateAttributed(convResult.ConversationID); err != nil {
					messaging.WriteDenialMetrics.Inc("outbound.validate")
					writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, err.Error(), nil)
					return nil, err
				}
			}
		}
	}

	// ─────────────────────────────────────────────────────────────────────────
	// S5: Addressee Derivation (DEF-152)
	// ─────────────────────────────────────────────────────────────────────────
	// When a conversation_ref resolved without an explicit recipient, derive the
	// addressee from the resolved conversation.
	def152DerivedRecipient := false
	var targetAgent *store.Agent
	var delegateID string
	if recipientID == "" && recipient == "" && convResult != nil {
		switch convResult.Kind {
		case "direct":
			// Parse the DM key to identify the other participant.
			kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(convResult.ExternalRef)
			if parseErr != nil {
				s.messageLog.Error("DEF-152: cannot parse DM key for addressee derivation",
					"external_ref", convResult.ExternalRef, "error", parseErr)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"failed to derive addressee from direct conversation", nil)
				return nil, parseErr
			}
			// The authenticated sender is one side of the DM; the other is the addressee.
			addrKind, addrID, ok := nonSenderDMSide(ctx, kindA, idA, kindB, idB)
			if !ok {
				// Sender is not named in the DM key.
				senderKind, senderID := authenticatedSender(ctx)
				s.messageLog.Error("DEF-152: authenticated sender not found in DM key",
					"auth_kind", senderKind, "auth_id", senderID,
					"external_ref", convResult.ExternalRef)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"failed to derive addressee: sender not found in conversation", nil)
				return nil, fmt.Errorf("sender not in DM key")
			}
			if addrKind == "agent" {
				// DEF-164: agent-to-agent delivery.
				// Look up the target and signal deliveryAgentDM path.
				var agentLookupErr error
				targetAgent, agentLookupErr = s.store.GetAgent(ctx, addrID)
				if agentLookupErr != nil {
					s.messageLog.Error("DEF-164: target agent lookup failed",
						"addr_id", addrID, "error", agentLookupErr)
					writeErrorFromErr(w, agentLookupErr, "")
					return nil, agentLookupErr
				}
				recipient = "agent:" + targetAgent.Slug
				recipientID = targetAgent.ID
				def152DerivedRecipient = true
			} else if addrKind == "delegate" {
				del, valErr := validateDelegateDMReply(ctx, s, w, convResult, addrID, agent, asserted, convRefResolved)
				if valErr != nil {
					return nil, valErr
				}
				delegateID = del.ID
				recipientID = del.ID
				recipient = "delegate:" + del.ID
				def152DerivedRecipient = true
			} else if addrKind != "user" {
				// The other participant is neither a user nor an agent — fail closed.
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					"conversation_ref resolved to a non-user addressee; "+
						"this endpoint delivers to users only", nil)
				return nil, fmt.Errorf("non-user addressee")
			} else {
				// addrKind == "user"
				u, lookupErr := s.store.GetUser(ctx, addrID)
				if lookupErr != nil {
					s.messageLog.Error("DEF-152: user lookup for derived addressee failed",
						"addr_id", addrID, "error", lookupErr)
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
						"failed to look up derived addressee", nil)
					return nil, lookupErr
				}
				recipientID = u.ID
				name := u.Email
				if name == "" {
					name = u.ID
				}
				recipient = "user:" + name
				def152DerivedRecipient = true
				userResolved = true
			}
		case "group":
			// Group conversations have no single recipient. Fall through to S6
			// which will set up thread-based addressing.
		default:
			// Unknown conversation kind with no explicit recipient — fail
			// closed rather than guessing.
			err := fmt.Errorf("cannot derive addressee for conversation of kind %q", convResult.Kind)
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
			return nil, err
		}
	}

	// ─────────────────────────────────────────────────────────────────────────
	// S6: Group/Direct Routing Fixups (DEF-160/161/158)
	// ─────────────────────────────────────────────────────────────────────────
	// This stage handles the conv-ref path's transport selection and recipient
	// patching for group and direct conversations.
	var recipients string // JSON-encoded map for group messages
	var groupID string

	if convRefResolved {
		if convResult == nil {
			// ConversationRef was resolved (S3), but no conversation result
			// was produced (S4). Log and continue — downstream persistence
			// will also skip.
			s.messageLog.Warn("DEF-160: conv-ref resolved but conversation not resolved; skipping S6 fixups")
		} else {
			switch convResult.Kind {
			case "group":
				// DEF-160/161: group conv-ref routing. Three cases:
				//  1. "thread:"-prefixed ExternalRef → legacy group conversation
				//     with a thread key derived from the external ref.
				//  2. Empty ExternalRef → native group conversation (created via
				//     the conversation API); route by ConversationID alone.
				//  3. Any other non-empty ExternalRef → unexpected format; fail
				//     closed rather than silently misrouting.
				if strings.HasPrefix(convResult.ExternalRef, "thread:") {
					// Legacy path: parse the external ref to extract the thread ID.
					_, threadID, parseErr := messaging.ParseThreadConversationExternalRef(convResult.ExternalRef)
					if parseErr != nil {
						s.messageLog.Error("DEF-160: cannot parse thread external_ref",
							"external_ref", convResult.ExternalRef, "error", parseErr)
						writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
							"conversation has unparseable external_ref", nil)
						return nil, parseErr
					}

					// DEF-161 (group half): if caller supplied a user recipient, log and
					// discard it. The thread key is the address, not a user.
					if recipient != "" || recipientID != "" {
						s.messageLog.Info("DEF-161: discarding caller-supplied recipient on group conv-ref — thread key is the address",
							"supplied_recipient", recipient, "supplied_recipient_id", recipientID,
							"thread_key", threadID, "conversation_id", convResult.ConversationID)
					}

					// Overwrite recipient with the thread key.
					recipient = "thread:" + threadID
					recipientID = threadID
					userResolved = false
					threadKey = threadID
				} else if convResult.ExternalRef == "" {
					// Native path: the conversation was created via the native
					// conversation API and has no legacy thread key. Routing is
					// by ConversationID (already set in S4). Discard any
					// caller-supplied user recipient — the conversation is the
					// address, same as the legacy path (DEF-161).
					if recipient != "" || recipientID != "" {
						s.messageLog.Info("DEF-161: discarding caller-supplied recipient on native group conv-ref — conversation is the address",
							"supplied_recipient", recipient, "supplied_recipient_id", recipientID,
							"conversation_id", convResult.ConversationID)
					}
					// Set the recipient to the conversation ID. The persistence
					// layer requires a non-empty recipient (ent schema: NotEmpty),
					// and for native group conversations the conversation itself
					// is the address — mirroring "thread:<id>" for legacy groups.
					recipient = "conv:" + convResult.ConversationID
					recipientID = convResult.ConversationID
					userResolved = false
				} else {
					// Unexpected ExternalRef format — fail closed rather than
					// silently misrouting to the native path.
					s.messageLog.Error("DEF-160: unexpected group external_ref format",
						"external_ref", convResult.ExternalRef, "conversation_id", convResult.ConversationID)
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
						"conversation has unexpected external_ref format", nil)
					return nil, fmt.Errorf("unexpected external_ref format: %s", convResult.ExternalRef)
				}

				// Derive channel from surface when empty (DEF-158).
				// This runs for both legacy and native group conversations.
				if channel == "" {
					// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
					// Native group rows created via scion-chat-app's user-authenticated
					// /agents/{id}/message with thread_ref carry a Google Chat thread
					// name in external_ref; route outbound replies to the registered
					// chat-app spoke instead of "web" so FanOutEventBus reaches chat-app.
					if _, isGChat := parseNativeGoogleChatThreadRef(convResult.Surface, convResult.Kind, convResult.ExternalRef); isGChat {
						if gchatCh := s.registeredGChatSpokeChannel(); gchatCh != "" {
							channel = gchatCh
						}
					}
				}
				if channel == "" {
					derivedCh, derivErr := messaging.SurfaceToChannel(convResult.Surface)
					if derivErr != nil {
						s.messageLog.Error("DEF-158: cannot map surface to channel",
							"surface", convResult.Surface, "error", derivErr)
						writeError(w, http.StatusServiceUnavailable, "channel_derivation_failed",
							"cannot determine delivery channel: conversation surface is unknown or empty", nil)
						return nil, derivErr
					}
					channel = derivedCh
				}

			case "direct":
				threadKey = convResult.ExternalRef

				// DEF-161 (direct half): an explicit recipient must match the DM
				// key's non-sender participant; do NOT silently overwrite it.
				explicitRecipient := (req.Recipient != "" || req.RecipientID != "") && !def152DerivedRecipient
				addrKind, err := s.checkDirectRecipientMatchesDMKey(ctx, w, convResult.ConversationID, convResult.ExternalRef, recipient, recipientID, explicitRecipient)
				if err != nil {
					return nil, err
				}
				if explicitRecipient && addrKind == "user" && !userResolved {
					resolvedRecipient, resolvedID, resolveErr := s.resolveAssertedDirectUserRecipient(ctx, w, recipient, recipientID)
					if resolveErr != nil {
						return nil, resolveErr
					}
					recipient = resolvedRecipient
					recipientID = resolvedID
					userResolved = true
				}
				if explicitRecipient && addrKind == "delegate" {
					del, valErr := validateDelegateDMReply(ctx, s, w, convResult, recipientID, agent, asserted, convRefResolved)
					if valErr != nil {
						return nil, valErr
					}
					delegateID = del.ID
					recipientID = del.ID
					recipient = "delegate:" + del.ID
				}

				// DEF-168: The affinity re-run that was here (DEF-158) has been
				// removed. When a conv-ref is resolved, the conversation's own
				// surface is authoritative — affinity can disagree and cause
				// misrouting (live bug: native DM routed to discord because
				// affinity said "discord" for an unrelated context).

				// A native DM that the user last wrote to from another registered
				// channel (e.g. Telegram) is answered on that channel. This does
				// not reintroduce DEF-168: the channel is read from the user's
				// last message in this same conversation, never from the
				// per-(user, project, agent) affinity row, which may come from
				// an unrelated context.
				if channel == "" && convResult.Surface == "native" && strings.HasPrefix(recipient, "user:") {
					channel = dmLastUserChannel(ctx, s.messageLog, s.store, s.GetMessageBrokerProxy(), convResult.ConversationID, recipientID)
				}

				// Fall back to surface → channel mapping.
				if channel == "" {
					derivedCh, derivErr := messaging.SurfaceToChannel(convResult.Surface)
					if derivErr != nil {
						s.messageLog.Error("DEF-158: cannot map surface to channel",
							"surface", convResult.Surface, "error", derivErr)
						writeError(w, http.StatusServiceUnavailable, "channel_derivation_failed",
							"cannot determine delivery channel: conversation surface is unknown or empty", nil)
						return nil, derivErr
					}
					channel = derivedCh
				}
			}
		}
	}

	// DEF-161 (raw conversation_id path): the direct-half recipient check
	// above only ran when the conversation was named via a resolved
	// conversation_ref (convRefResolved). Apply the identical check when the
	// caller instead asserted a direct conversation directly by
	// conversation_id (Rule 1), so both ways of naming the same conversation
	// enforce the same recipient consistency.
	//
	// convResult != nil is not checked here: asserted is only ever set true
	// together with convResult (see the Rule 1 branch above), so the two are
	// never observed apart. def152DerivedRecipient is not checked either:
	// it is only ever set when the caller supplied no explicit recipient,
	// but this path requires one (a raw conversation_id with no recipient
	// and no conversation_ref is rejected earlier), so it is always false
	// here.
	if !convRefResolved && asserted && convResult.Kind == "direct" {
		explicitRecipient := req.Recipient != "" || req.RecipientID != ""
		addrKind, err := s.checkDirectRecipientMatchesDMKey(ctx, w, convResult.ConversationID, convResult.ExternalRef, recipient, recipientID, explicitRecipient)
		if err != nil {
			return nil, err
		}
		if explicitRecipient && addrKind == "user" && !userResolved {
			resolvedRecipient, resolvedID, resolveErr := s.resolveAssertedDirectUserRecipient(ctx, w, recipient, recipientID)
			if resolveErr != nil {
				return nil, resolveErr
			}
			recipient = resolvedRecipient
			recipientID = resolvedID
			userResolved = true
		}
		if explicitRecipient && addrKind == "delegate" {
			del, valErr := validateDelegateDMReply(ctx, s, w, convResult, recipientID, agent, asserted, convRefResolved)
			if valErr != nil {
				return nil, valErr
			}
			delegateID = del.ID
			recipientID = del.ID
			recipient = "delegate:" + del.ID
		}
	}

	// Fail-closed safety net: a direct conversation naming a delegate peer must
	// never fall through to deliveryUserBroker or deliveryUserDirect.
	if convResult != nil && convResult.Kind == "direct" && strings.HasPrefix(convResult.ExternalRef, "dm:") {
		if kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(convResult.ExternalRef); parseErr == nil {
			if addrKind, addrID, ok := nonSenderDMSide(ctx, kindA, idA, kindB, idB); ok && addrKind == "delegate" && delegateID == "" {
				del, valErr := validateDelegateDMReply(ctx, s, w, convResult, addrID, agent, asserted, convRefResolved)
				if valErr != nil {
					return nil, valErr
				}
				delegateID = del.ID
				recipientID = del.ID
				recipient = "delegate:" + del.ID
			}
		}
	}

	if convResult != nil && convResult.Kind == "group" {
		userResolved = false
	}

	// Propagate recipients and group_id from metadata for group-set messages.
	if req.Metadata != nil {
		if r, ok := req.Metadata["recipients"]; ok {
			recipients = r
		}
		if gid, ok := req.Metadata["group_id"]; ok {
			groupID = gid
		}
	}

	// Determine delivery path.
	var deliveryPath deliveryPath
	if targetAgent != nil {
		// DEF-164: agent-to-agent message.
		deliveryPath = deliveryAgentDM
	} else if delegateID != "" {
		// Containerless personal delegate reply (ptone/scion#12181).
		deliveryPath = deliveryDelegateDirect
	} else if s.GetMessageBrokerProxy() != nil {
		deliveryPath = deliveryUserBroker
	} else {
		deliveryPath = deliveryUserDirect
	}

	// Populate and return the routing result.
	result.Recipient = recipient
	result.RecipientID = recipientID
	if convResult != nil {
		result.ConversationID = convResult.ConversationID
	}
	result.Asserted = asserted
	result.ConvResult = convResult
	result.Channel = channel
	result.ThreadID = threadKey
	result.DeliveryPath = deliveryPath
	result.TargetAgent = targetAgent
	result.DelegateID = delegateID
	result.Recipients = recipients
	result.GroupID = groupID
	result.ConvRefResolved = convRefResolved
	result.Def152DerivedRecipient = def152DerivedRecipient
	result.UserResolved = userResolved
	result.ExplicitUserRecipient = explicitUserRecipient

	return result, nil
}

// validateDelegateDMReply enforces all Phase 1 security invariants for an
// agent reply to a personal delegate DM regardless of whether the agent omitted
// recipient (S5 derivation) or supplied an explicit recipient/recipient_id (S6):
//   - hub.voice_mode experiment enabled (404 when off)
//   - existing asserted/resolved conversation only (403 on unsolicited DM)
//   - at least one prior delegate-sent message in the conversation (403)
//   - delegate exists and owning user standing + live agent access pass (403)
func validateDelegateDMReply(
	ctx context.Context,
	s *Server,
	w http.ResponseWriter,
	convResult *messaging.ConversationResult,
	delegateID string,
	agent *store.Agent,
	asserted bool,
	convRefResolved bool,
) (*store.PersonalDelegate, error) {
	if convResult == nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"conversation is required", nil)
		return nil, fmt.Errorf("nil conversation result")
	}
	if !s.experimentEnabled(experiments.VoiceMode) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return nil, fmt.Errorf("voice mode disabled")
	}
	if !asserted && !convRefResolved {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"unsolicited agent-initiated delegate DMs are not permitted", nil)
		return nil, fmt.Errorf("unsolicited delegate DM rejected")
	}
	hasDelegateMsg, hasErr := s.store.ConversationHasDelegateMessage(ctx, convResult.ConversationID, delegateID)
	if hasErr != nil {
		s.messageLog.Error("delegate reply-only check failed",
			"conversation_id", convResult.ConversationID, "delegate_id", delegateID, "error", hasErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to verify delegate conversation origin", nil)
		return nil, hasErr
	}
	if !hasDelegateMsg {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Phase 1 delegate DMs are reply-only to existing delegate-initiated conversations", nil)
		return nil, fmt.Errorf("unsolicited delegate DM rejected")
	}
	del, delErr := s.store.GetPersonalDelegate(ctx, delegateID)
	if delErr != nil {
		if errors.Is(delErr, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"delegate principal no longer exists", nil)
			return nil, delErr
		}
		s.messageLog.Error("delegate lookup for addressee failed",
			"addr_id", delegateID, "error", delErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to look up delegate addressee", nil)
		return nil, delErr
	}
	if _, ok, reason := s.delegateArea().CheckOwnerStandingForAgent(ctx, del.OwnerUserID, agent); !ok {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"delegate owner no longer authorized for this agent: "+reason, nil)
		return nil, fmt.Errorf("delegate owner standing denied: %s", reason)
	}
	return del, nil
}

// nonSenderDMSide returns the DM key participant that is NOT the
// authenticated sender. This is the canonical "who is the other side of this
// DM" selection: it is used by S5 addressee derivation to pick the addressee,
// and reused below so the direct-conversation recipient check agrees with
// derivation on which half of the key is "the recipient". ok is false when
// the authenticated sender is not named in the key at all (should not happen
// once S4 has authorized the conversation; callers fail closed on !ok).
func nonSenderDMSide(ctx context.Context, kindA, idA, kindB, idB string) (addrKind, addrID string, ok bool) {
	senderKind, senderID := authenticatedSender(ctx)
	switch {
	case kindA == senderKind && idA == senderID:
		return kindB, idB, true
	case kindB == senderKind && idB == senderID:
		return kindA, idA, true
	default:
		return "", "", false
	}
}

// checkDirectRecipientMatchesDMKey applies the ptone/scion#2212 direct-conversation
// recipient check: when the caller supplied an explicit recipient alongside
// an asserted direct conversation, that recipient must match the DM key's
// non-sender participant by ID, and by kind when the recipient carries one —
// the same participant S5 addressee derivation would have picked (see
// nonSenderDMSide). For direct conversations the DM key IS the ACL and is
// derivable — a mismatch is an authorization-shaped error, not a shape
// mismatch. This is shared by both ways a caller can assert a direct
// conversation: a resolved conversation_ref and a raw conversation_id, so the
// two behave identically.
func (s *Server) checkDirectRecipientMatchesDMKey(ctx context.Context, w http.ResponseWriter, conversationID, externalRef, recipient, recipientID string, explicitRecipientSupplied bool) (string, error) {
	if !explicitRecipientSupplied {
		return "", nil
	}
	kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(externalRef)
	if parseErr != nil {
		s.messageLog.Error("DEF-161: cannot parse DM key for recipient validation",
			"external_ref", externalRef, "conversation_id", conversationID, "error", parseErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"conversation has an invalid DM key; cannot validate recipient", nil)
		return "", parseErr
	}
	addrKind, addrID, ok := nonSenderDMSide(ctx, kindA, idA, kindB, idB)
	if !ok {
		s.messageLog.Error("DEF-161: authenticated sender not found in DM key for recipient validation",
			"external_ref", externalRef, "conversation_id", conversationID)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"cannot validate recipient: sender not found in conversation", nil)
		return "", fmt.Errorf("sender not in DM key")
	}
	// The supplied recipient must match the non-sender participant by ID,
	// and by kind when a kind was supplied — not merely appear somewhere in
	// the key — otherwise a caller could supply their own ID (always "in"
	// the key) or the right ID under the wrong kind, and both would
	// incorrectly read as consistent. A recipient with no kind (recipient_id
	// only) carries no kind to compare, so it cannot be "the wrong kind";
	// the ID comparison alone still rejects the sender's own ID.
	recipientKind, hasKind := messages.PrincipalKindFromAddress(recipient)
	if (hasKind && recipientKind != addrKind) || recipientID != addrID {
		s.messageLog.Warn("DEF-161: supplied recipient does not match the direct conversation's non-sender participant",
			"recipient_kind", recipientKind, "recipient_id", recipientID,
			"dm_key_addr_kind", addrKind, "dm_key_addr_id", addrID,
			"external_ref", externalRef)
		// Both call sites share this single body; do not fork it per path.
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"a recipient may not be supplied with a direct conversation — "+
				"the conversation is the address; remove the recipient and retry", nil)
		return "", fmt.Errorf("recipient does not match DM key non-sender participant")
	}
	return addrKind, nil
}

// resolveAssertedDirectUserRecipient resolves a caller-supplied recipient_id on
// an asserted direct agent<->user conversation (which skipped S1 user lookup so
// agent<->agent DMs can pass agent IDs). Ensuring GetUser runs here guarantees
// every user DM recipient ID came from user resolution.
func (s *Server) resolveAssertedDirectUserRecipient(ctx context.Context, w http.ResponseWriter, recipient, recipientID string) (string, string, error) {
	u, err := s.store.GetUser(ctx, recipientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
				fmt.Sprintf("recipient_id %s is not a valid addressee. No user exists with that ID.", recipientID), nil)
			return "", "", err
		}
		s.messageLog.Error("user lookup by recipient_id failed", "recipient_id", recipientID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"user lookup failed due to an internal error", nil)
		return "", "", err
	}
	if recipient == "" {
		recipient = "user:" + userAddressName(u)
	}
	return recipient, u.ID, nil
}

// validateConversationReplyTo validates a caller-supplied reply_to_message_id
// against the already-authorized conversationID. It writes the HTTP error
// response and returns false when the ID is malformed, no conversation was
// resolved, the parent does not exist or belongs to a different conversation,
// or the parent is a reaction row.
func validateConversationReplyTo(ctx context.Context, st store.Store, w http.ResponseWriter, conversationID, replyToMessageID string) bool {
	if _, parseErr := uuid.Parse(replyToMessageID); parseErr != nil {
		ValidationError(w, "reply_to_message_id must be a valid UUID", map[string]any{"field": "reply_to_message_id"})
		return false
	}
	if conversationID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"reply_to_message_id requires a resolved conversation", nil)
		return false
	}
	parentMsg, parentErr := st.GetMessage(ctx, replyToMessageID)
	if parentErr != nil || parentMsg == nil || parentMsg.ConversationID == "" || parentMsg.ConversationID != conversationID {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"reply_to_message_id is not authorized for this conversation", nil)
		return false
	}
	if parentMsg.Type == messages.TypeReaction || parentMsg.Type == messages.TypeReactionNotice {
		ValidationError(w, "cannot reply to a reaction", map[string]any{"field": "reply_to_message_id"})
		return false
	}
	return true
}

// deriveNativeSourceChatKey validates that conv is a non-deleted native chat
// conversation (either a non-delegate direct DM or a project space thread) and
// returns its canonical kind ("thread" | "dm"), native chat key, and projectID
// (populated for threads; empty for DMs).
func deriveNativeSourceChatKey(conv *store.Conversation) (kind, key, projectID string, ok bool) {
	if conv == nil || (conv.DeletedAt != nil && !conv.DeletedAt.IsZero()) {
		return "", "", "", false
	}
	if conv.Surface != "" && conv.Surface != "native" {
		return "", "", "", false
	}
	switch conv.Kind {
	case "direct":
		if !strings.HasPrefix(conv.ExternalRef, "dm:") {
			return "", "", "", false
		}
		kA, _, kB, _, err := messages.ParseDMKey(conv.ExternalRef)
		if err != nil || kA == "delegate" || kB == "delegate" {
			return "", "", "", false
		}
		return sourceref.KindDM, conv.ExternalRef, "", true
	case "group":
		projID, topicID, err := messaging.ParseThreadConversationExternalRef(conv.ExternalRef)
		if err != nil || projID == "" || topicID == "" {
			return "", "", "", false
		}
		return sourceref.KindThread, topicID, projID, true
	default:
		return "", "", "", false
	}
}

// resolveOutboundReplyReference validates req.ReplyToMessageID for an outbound
// agent message. Same-conversation references preserve existing behavior and
// return sameConvReplyTo != "". On Live targets (deliveryDelegateDirect and
// deliveryProactiveUpdate), cross-conversation references to an authorized
// native non-delegate chat message return (sourceConvID, sourceMsgID) with
// sameConvReplyTo == "". On any refusal, writes the HTTP error response and
// returns ok == false with zero writes performed.
func resolveOutboundReplyReference(
	ctx context.Context,
	s *Server,
	w http.ResponseWriter,
	path deliveryPath,
	conversationID string,
	delegateID string,
	proactiveOwnerUserID string,
	agent *store.Agent,
	replyToMessageID string,
) (sameConvReplyTo, sourceConvID, sourceMsgID string, ok bool) {
	isLiveTarget := path == deliveryDelegateDirect || path == deliveryProactiveUpdate
	denyMsg := "reply_to_message_id is not authorized for this conversation"
	if isLiveTarget {
		denyMsg = "reply_to_message_id is not authorized for this reply"
	}

	if _, parseErr := uuid.Parse(replyToMessageID); parseErr != nil {
		ValidationError(w, "reply_to_message_id must be a valid UUID", map[string]any{"field": "reply_to_message_id"})
		return "", "", "", false
	}
	if !isLiveTarget && conversationID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"reply_to_message_id requires a resolved conversation", nil)
		return "", "", "", false
	}
	if path == deliveryDelegateDirect && conversationID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}

	sourceMsg, sourceErr := s.store.GetMessage(ctx, replyToMessageID)
	if sourceErr != nil || sourceMsg == nil || sourceMsg.ConversationID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}
	if sourceMsg.Type == messages.TypeReaction || sourceMsg.Type == messages.TypeReactionNotice {
		ValidationError(w, "cannot reply to a reaction", map[string]any{"field": "reply_to_message_id"})
		return "", "", "", false
	}

	// Same-conversation branch: preserve exact existing behavior.
	if conversationID != "" && sourceMsg.ConversationID == conversationID {
		if path == deliveryDelegateDirect {
			del, delErr := s.store.GetPersonalDelegate(ctx, delegateID)
			if delErr != nil || del == nil {
				writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
				return "", "", "", false
			}
			if valErr := s.delegateArea().ValidateReplyParent(ctx, del, conversationID, agent, replyToMessageID); valErr != nil {
				if errors.Is(valErr, hubdelegate.ErrInvalidReplyParent) {
					ValidationError(w, "reply_to_message_id must be a valid UUID", map[string]any{"field": "reply_to_message_id"})
					return "", "", "", false
				}
				writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
				return "", "", "", false
			}
		}
		return sourceMsg.ID, "", "", true
	}

	// Cross-conversation branch: permitted only on Live targets.
	if !isLiveTarget {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}

	// Fail closed on soft-deleted source messages (or store errors).
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs != nil {
		ext, extErr := wcs.GetMessageExt(ctx, sourceMsg.ID)
		if extErr != nil || (ext != nil && ext.DeletedAt != nil) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
			return "", "", "", false
		}
	}

	// Source conversation must exist, be non-deleted, and be a native
	// non-delegate chat conversation (project space thread or DM).
	sourceConv, convErr := s.store.GetConversation(ctx, sourceMsg.ConversationID)
	if convErr != nil || sourceConv == nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}
	if _, _, _, nativeOK := deriveNativeSourceChatKey(sourceConv); !nativeOK {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}

	// Sender (agent) must have read access to the source conversation.
	if !s.recipientCanReadConversation(ctx, sourceConv, agent) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}

	// Recipient (owning human) must be active and authorized to read the source message.
	ownerUserID := proactiveOwnerUserID
	if path == deliveryDelegateDirect {
		del, delErr := s.store.GetPersonalDelegate(ctx, delegateID)
		if delErr != nil || del == nil {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
			return "", "", "", false
		}
		ownerUserID = del.OwnerUserID
	}
	if ownerUserID == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}
	owner, ownerErr := s.store.GetUser(ctx, ownerUserID)
	if ownerErr != nil || owner == nil || owner.Status != store.UserStatusActive {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}
	ownerIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "")
	if !s.canUserReadMessage(ctx, ownerIdent, sourceMsg) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, denyMsg, nil)
		return "", "", "", false
	}

	return "", sourceConv.ID, sourceMsg.ID, true
}

// handleAgentOutboundMessage handles POST /api/v1/agents/{id}/outbound-message.
// Agents use this to send messages to human inboxes. Authenticated via agent
// token (self-access only). An explicit addressee is required — a recipient,
// recipient_id, or conversation_ref; there is no default recipient, and a
// request naming none is rejected with 400 (see resolveOutboundRouting).
func (s *Server) handleAgentOutboundMessage(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only send outbound messages as themselves", nil)
		return
	}
	if s.rejectLegacyMessageFields(w, r, legacyPolicyOutboundMessage, apierr.DefaultMaxJSONBodyBytes) {
		return
	}

	var payload struct {
		OutboundMessageRequest
		LegacyChannel       string         `json:"channel"`
		LegacyThreadID      string         `json:"thread_id"`
		LegacyChoices       jsonKeyPresent `json:"choices"`
		LegacyChoicesUpdate jsonKeyPresent `json:"choices_update"`
	}
	if err := readJSON(r, &payload); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	if payload.LegacyChannel != "" {
		writeLegacyMessageFieldError(w, "channel", legacyReplacementChannel)
		return
	}
	if payload.LegacyThreadID != "" {
		writeLegacyMessageFieldError(w, "thread_id", legacyReplacementThreadID)
		return
	}
	if rejectLegacyChoicesFields(w, bool(payload.LegacyChoices), bool(payload.LegacyChoicesUpdate)) {
		return
	}
	req := payload.OutboundMessageRequest
	rawReqType := req.Type

	// decision-prompt and decision-response are minted by the hub only.
	if rejectHubMintedType(w, req.Type) {
		return
	}
	decisionSend, ok := s.prepareDecisionPromptSend(w, &req)
	if !ok {
		return
	}
	if decisionSend != nil {
		req.Type = messages.TypeDecisionPrompt
	}
	secretRequestSend, ok := s.prepareSecretRequestSend(w, ctx, id, &req)
	if !ok {
		return
	}
	if secretRequestSend != nil {
		req.Type = messages.TypeSecretRequest
	}
	commandRequestSend, ok := s.prepareCommandRequestSend(w, &req)
	if !ok {
		return
	}
	if commandRequestSend != nil {
		req.Type = messages.TypeCommandRequest
	}

	if req.Type == "" {
		req.Type = "input-needed"
	}

	// The end-of-turn assistant-reply mirror is retired: sciontool no
	// longer sends it, but agents running an older sciontool still do on
	// every turn. Accept and discard it so those agents see success, and
	// nothing is persisted, routed to a channel, or shown in chat.
	if req.Type == messages.TypeAssistantReply {
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "dropped"})
		return
	}

	// With decisions, secret requests, command requests, or proactive updates
	// the body is optional (for proactive updates it defaults to the summary).
	// Attachment-id-only sends may omit text; attachment_ids are resolved
	// and authorized after routing (ptone/scion#6154).
	if req.Msg == "" && req.Update != nil {
		req.Msg = strings.TrimSpace(req.Update.Summary)
	}
	if req.Msg == "" && decisionSend == nil && secretRequestSend == nil && commandRequestSend == nil && len(req.AttachmentIDs) == 0 {
		ValidationError(w, "msg is required", nil)
		return
	}
	if msgLen := utf8.RuneCountInString(req.Msg); msgLen > messages.MaxMessageLength {
		ValidationError(w, fmt.Sprintf("message exceeds %d character limit (current: %d chars). Consider splitting into multiple messages using multiple scion message invocations", messages.MaxMessageLength, msgLen), nil)
		return
	}
	// Rewrite agent-prefixed mentions once, here, so every branch below
	// (agent DM, mention fan-out, human mentions, the stored row) sees the
	// same body.
	req.Msg = rewriteIncomingAgentMentions(req.Msg)
	if decisionSend != nil {
		// The intro is the body after that rewrite, as the stored row is.
		decisionSend.intro = req.Msg
	}
	if secretRequestSend != nil {
		secretRequestSend.intro = req.Msg
	}
	if commandRequestSend != nil {
		commandRequestSend.intro = req.Msg
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// DEF-142: mutual exclusion check — both ref and id is a client error.
	if req.ConversationRef != "" && req.ConversationID != "" {
		ValidationError(w, "conversation_ref and conversation_id are mutually exclusive — set one or neither", nil)
		return
	}

	// Reject conflicting addressing fields and unsupported companion payloads
	// for proactive updates before routing or any DB writes.
	if strings.HasPrefix(req.Recipient, hubvoice.ProactiveRecipientPrefix) {
		if req.RecipientID != "" || req.ConversationID != "" || req.ConversationRef != "" {
			ValidationError(w, "voice-delegate recipient cannot be combined with recipient_id, conversation_id, or conversation_ref", nil)
			return
		}
		if decisionSend != nil || secretRequestSend != nil || commandRequestSend != nil ||
			len(req.AttachmentIDs) > 0 || len(req.Attachments) > 0 ||
			(rawReqType != "" && rawReqType != "input-needed") {
			ValidationError(w, "proactive updates cannot carry inline decisions, secret requests, command requests, attachments, or a custom message type; use update.decision_id to reference an existing pending decision", nil)
			return
		}
	}

	// Call resolveOutboundRouting to handle all routing decisions (S1-S6).
	result, err := s.resolveOutboundRouting(ctx, w, &req, agent)
	if err != nil {
		// resolveOutboundRouting already wrote the error response.
		return
	}
	if result.DeliveryPath == deliveryProactiveUpdate {
		if decisionSend != nil || secretRequestSend != nil || commandRequestSend != nil ||
			len(req.AttachmentIDs) > 0 || len(req.Attachments) > 0 ||
			(rawReqType != "" && rawReqType != "input-needed") {
			ValidationError(w, "proactive updates cannot carry inline decisions, secret requests, command requests, attachments, or a custom message type; use update.decision_id to reference an existing pending decision", nil)
			return
		}
	}

	replyToMessageID := strings.TrimSpace(req.ReplyToMessageID)
	var (
		sourceConversationID string
		sourceMessageID      string
	)
	if result.ReplyRefPrevalidated {
		replyToMessageID = result.SameConvReplyToID
		sourceConversationID = result.SourceConversationID
		sourceMessageID = result.SourceMessageID
	} else if replyToMessageID != "" {
		sameConvReplyTo, srcConvID, srcMsgID, refOK := resolveOutboundReplyReference(
			ctx, s, w, result.DeliveryPath, result.ConversationID,
			result.DelegateID, result.ProactiveOwnerUserID, agent, replyToMessageID,
		)
		if !refOK {
			return
		}
		replyToMessageID = sameConvReplyTo
		sourceConversationID = srcConvID
		sourceMessageID = srcMsgID
	}

	// ── Agent DM path: delegate to shared operation (#1688) ─────────────
	// When routing identified an agent-to-agent DM, or the conversation's DM
	// key names two agents and the recipientID matches, delegate to the
	// shared ExecuteAgentDM operation. This consolidates rate limiting,
	// authorization, attachment rejection, persistence, dispatch, and
	// observer publication into one code path.
	var outboundTargetAgentID string
	if result.DeliveryPath == deliveryAgentDM && result.TargetAgent != nil {
		// Case (a): conversation_ref path — target already resolved.
		outboundTargetAgentID = result.TargetAgent.ID
	} else if result.ConvResult != nil && result.ConvResult.Kind == "direct" &&
		strings.HasPrefix(result.ConvResult.ExternalRef, "dm:") {
		// Case (b): check if the DM key names two agents and the
		// recipientID matches the non-sender side.
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(result.ConvResult.ExternalRef)
		if parseErr == nil {
			if kindA == "agent" && kindB == "agent" {
				if idA == agent.ID && idB == result.RecipientID {
					outboundTargetAgentID = idB
				} else if idB == agent.ID && idA == result.RecipientID {
					outboundTargetAgentID = idA
				}
			}
		}
	}

	// A decision prompt is for humans: a recipient that routing resolved to
	// an agent or personal delegate is refused.
	if decisionSend != nil && (outboundTargetAgentID != "" || result.DeliveryPath == deliveryAgentDM || result.DeliveryPath == deliveryDelegateDirect) {
		ValidationError(w, "decisions can be sent only to a user or a conversation, not to an agent or delegate",
			map[string]interface{}{"field": "recipient"})
		return
	}
	if secretRequestSend != nil && (outboundTargetAgentID != "" || result.DeliveryPath == deliveryAgentDM || result.DeliveryPath == deliveryDelegateDirect) {
		ValidationError(w, "secret requests can be sent only to a user or a conversation, not to an agent or delegate",
			map[string]interface{}{"field": "recipient"})
		return
	}
	if commandRequestSend != nil {
		if outboundTargetAgentID != "" || result.DeliveryPath == deliveryAgentDM || result.DeliveryPath == deliveryDelegateDirect {
			ValidationError(w, "command requests can be sent only to a user or a conversation, not to an agent or delegate",
				map[string]interface{}{"field": "recipient"})
			return
		}
		if !s.resolveCommandRequestApprover(ctx, w, commandRequestSend, result) {
			return
		}
	}

	// Attachments stored as artifacts named by id (ptone/scion#4596): the
	// sender must be an agent that may send; the ids must be its own unsent
	// uploads; a send that can reach an agent (target, group post or agent
	// mention) must fit the delivery budget.
	ctx = withStandingMemo(ctx)
	// Decision prompts are addressed to humans and never fan out to agents
	// or wake a group's default agent, so their attachments do not trigger
	// the agent-delivery budget.
	reachesAgents := len(req.AttachmentIDs) > 0 && decisionSend == nil && s.agentSendReachesAgents(ctx, agent, outboundTargetAgentID != "",
		result.ConvResult != nil && result.ConvResult.Kind == "group", req.Msg)
	artifactAttachments, attachmentMsg, mayAttach := s.validateAgentSendAttachments(ctx, agentIdent, agent,
		req.AttachmentIDs, req.Attachments, reachesAgents, "outbound-message")
	if !mayAttach {
		Forbidden(w)
		return
	}
	if attachmentMsg != "" {
		ValidationError(w, attachmentMsg, nil)
		return
	}

	if outboundTargetAgentID != "" {
		// Re-read the target agent to get its current mode. The record
		// from S5 may come from the same request, but using the fresh
		// store record ensures the mode is current at decision time.
		freshTarget, targetErr := s.store.GetAgent(ctx, outboundTargetAgentID)
		if targetErr != nil {
			s.messageLog.Error("outbound DM: target agent re-read failed",
				"target_id", outboundTargetAgentID, "error", targetErr)
			writeErrorFromErr(w, targetErr, "")
			return
		}

		// Delegate to the shared agent DM operation (#1688).
		dmResult, dmErr := s.ExecuteAgentDM(ctx, &AgentDMInput{
			SenderAgent:      agent,
			SenderIdentity:   agentIdent,
			TargetAgent:      freshTarget,
			Msg:              req.Msg,
			Type:             req.Type,
			Urgent:           req.Urgent,
			Attachments:      req.Attachments,
			AttachRefs:       artifactAttachments,
			Metadata:         stripClientAttachmentRefs(req.Metadata),
			ConversationID:   result.ConversationID,
			ConvResult:       result.ConvResult,
			Asserted:         result.Asserted,
			Channel:          result.Channel,
			ThreadID:         result.ThreadID,
			ProjectID:        agent.ProjectID,
			GroupID:          result.GroupID,
			ReplyToMessageID: replyToMessageID,
			Wake:             req.Wake,
			BeforeWake:       func() { s.extendWriteDeadlineForDMWake(ctx, w) },
		})
		if dmErr != nil {
			WriteAgentDMError(w, dmErr)
			return
		}
		defer dmResult.copyAdmission.Close()

		// Agent-authored @mention fan-out: the DM branch's primary is
		// freshTarget. Fan-out consumes the single pre-resolved plan and
		// derived admission from ExecuteAgentDM without re-resolving (Contract §6).
		mentionResults := s.deliverResolvedAgentMentions(ctx, agentMentionFanoutInput{
			Sender:                  agent,
			SenderIdent:             agentIdent,
			Primary:                 freshTarget,
			Msg:                     req.Msg,
			Type:                    req.Type,
			ParentMessageID:         dmResult.MessageID,
			ParentAttachments:       dmResult.BoundAttachments,
			ParentInlineAttachments: req.Attachments,
			Channel:                 result.Channel,
			CopyAdmission:           dmResult.copyAdmission,
		}, dmResult.copyPlan)
		WriteAgentDMResult(w, dmResult, mentionResults)
		return
	}

	// ── Non-agent-DM paths: rate limit, then build and dispatch ─────────
	// Rate limiting for user delivery paths (agent DMs are rate limited
	// inside ExecuteAgentDM above).
	if !s.allowChatSend(w, agentIdent.ID(), chatSenderAgent) {
		return
	}

	// H2 outbound message policy gate (ptone/scion#8047): runs after the
	// rate-limit charge (which stands on rejection) and before any message
	// persistence, DM participant registration, attachment ingestion, thread
	// membership write, mention fan-out, default-agent wake, or channel
	// dispatch. No-op when hub.message_policies is off.
	var (
		policyDecisions      []messages.Decision
		policySecretRequests []messages.SecretRequest
		policyCommandRequest *messages.CommandRequest
	)
	if decisionSend != nil {
		policyDecisions = decisionSend.decisions
	}
	if secretRequestSend != nil {
		policySecretRequests = secretRequestSend.requests
	}
	if commandRequestSend != nil {
		policyCommandRequest = commandRequestSend.request
	}
	promptText := messagepolicy.PolicyPromptText(policyDecisions, policySecretRequests, policyCommandRequest)

	outboundMessageID := api.NewUUID()

	// Single pre-effect copy-target resolution for E2-origin @mentions and
	// group default-agent wake (Contract §6): resolved ONCE before the H2
	// message policy gate and handed to both the gate and post-persist delivery.
	var (
		resolvedMentions    *resolvedMentionPlan
		resolvedDefaultWake *resolvedDefaultWakePlan
		h2CopyTargets       []resolvedCopyTarget
	)
	isGroupPost := result.ConvResult != nil && result.ConvResult.Kind == "group"
	if decisionSend == nil && secretRequestSend == nil && commandRequestSend == nil {
		resolvedMentions = s.resolveMentionCopyTargets(ctx, agentMentionFanoutInput{
			Sender:                  agent,
			SenderIdent:             agentIdent,
			Primary:                 nil,
			Msg:                     req.Msg,
			Type:                    req.Type,
			ParentConv:              result.ConvResult,
			ParentConvVerified:      result.Asserted,
			ParentInlineAttachments: req.Attachments,
			Channel:                 result.Channel,
			HasPendingAttachments:   len(artifactAttachments) > 0,
		})
		if resolvedMentions != nil && len(resolvedMentions.AuthorizedOrdered) > 0 {
			h2CopyTargets = append(h2CopyTargets, resolvedMentions.AuthorizedOrdered...)
		}
		hasMentionResults := resolvedMentions != nil && len(resolvedMentions.Results) > 0
		if isGroupPost && !hasMentionResults {
			addressedToHuman := s.isGroupPostAddressedToHuman(ctx, &req, result, nil)
			resolvedDefaultWake = s.resolveDefaultWakeCopyTarget(ctx, agent, agentIdent, result.ConvResult, req.Msg, req.Type, false, addressedToHuman, nil)
			if resolvedDefaultWake != nil && resolvedDefaultWake.Target != nil {
				h2CopyTargets = append(h2CopyTargets, *resolvedDefaultWake.Target)
			}
		}
	}

	h2PolicyRes, h2Allowed := s.evaluateH2MessagePolicies(ctx, w, &h2PolicyInput{
		sendID:              outboundMessageID,
		agent:               agent,
		senderIdent:         agentIdent,
		req:                 &req,
		routing:             result,
		hasChoices:          decisionSend != nil,
		promptText:          promptText,
		artifactAttachments: len(artifactAttachments),
		copyTargets:         h2CopyTargets,
		copyBody:            req.Msg,
	})
	if !h2Allowed {
		return
	}
	defer h2PolicyRes.releaseCopyAdmission()

	// Agent-authored @mention fan-out extracts mentions from the ORIGINAL
	// body, before translateMentionsInbound rewrites @email tokens to
	// @firstname-lastname for human-facing display below.
	originalMsgForMentions := req.Msg

	// Translate @email mentions to @firstname-lastname for user-facing
	// messages. Resolved once here (reusing H2's lookup when H2 already loaded
	// it) and handed to fan-out below too — both need the same project
	// human-member list, and it costs one member-list query plus one GetUser
	// per member, so resolving it twice on the same request would double that
	// cost for no benefit.
	humanMembers := h2PolicyRes.humanMembers
	var projectAgentSlugs []string
	var projectAgentSlugsLoaded bool
	resolveAgentSlugs := func() []string {
		if !projectAgentSlugsLoaded {
			projectAgentSlugsLoaded = true
			projectAgentSlugs = s.resolveProjectAgentSlugs(ctx, agent.ProjectID)
		}
		return projectAgentSlugs
	}
	if agent.ProjectID != "" {
		if !h2PolicyRes.humanMembersLoaded {
			humanMembers = s.resolveProjectHumanMembers(ctx, agent.ProjectID)
		}
		if len(humanMembers) > 0 && strings.Contains(req.Msg, "@") {
			req.Msg = translateMentionsInboundWithAgents(req.Msg, humanMembers, resolveAgentSlugs(), s.mentionOptions())
		}
	}

	// Build storeMsg and structuredMsg from the routing result.
	// deliveryUserDirect below persists this row as the dispatch itself;
	// Ent defaults dispatch_state to "pending" if left unset (nc-promote-busy).
	// A no-op on the deliveryUserBroker path, which persists its own row.
	storeMsg := &store.Message{
		ID:                   outboundMessageID,
		ProjectID:            agent.ProjectID,
		Sender:               "agent:" + agent.Slug,
		SenderID:             agent.ID,
		Recipient:            result.Recipient,
		RecipientID:          result.RecipientID,
		Msg:                  req.Msg,
		Type:                 req.Type,
		Urgent:               req.Urgent,
		AgentID:              agent.ID,
		Channel:              result.Channel,
		ConversationID:       result.ConversationID,
		GroupID:              result.GroupID,
		DispatchState:        store.MessageDispatchDispatched,
		ReplyToMessageID:     replyToMessageID,
		SourceConversationID: sourceConversationID,
		SourceMessageID:      sourceMessageID,
		CreatedAt:            time.Now(),
	}

	// ptone/scion#2100: stamp Version and the row's CreatedAt (RFC3339 UTC)
	// so observers and the legacy envelope see real values, as
	// ExecuteAgentDM does.
	structuredMsg := &messages.StructuredMessage{
		Version:                 messages.Version,
		Timestamp:               storeMsg.CreatedAt.UTC().Format(time.RFC3339),
		Sender:                  storeMsg.Sender,
		SenderID:                storeMsg.SenderID,
		Recipient:               storeMsg.Recipient,
		RecipientID:             storeMsg.RecipientID,
		Msg:                     storeMsg.Msg,
		Type:                    storeMsg.Type,
		Urgent:                  storeMsg.Urgent,
		Attachments:             req.Attachments,
		Channel:                 result.Channel,
		Metadata:                stripClientAttachmentRefs(req.Metadata),
		ConversationID:          result.ConversationID,
		ConversationAsserted:    result.Asserted,
		Recipients:              result.Recipients,
		PersistReplyToMessageID: replyToMessageID,
	}

	// Backfill native-chat side-effects for agent→user DM messages.
	// When DeriveConversationKey produced a dm: key from the principal pair,
	// default Channel to "web" (when not set by reply affinity) and register
	// webchat_dm participant rows so the DM appears in the native-chat rail.
	outboundThreadKey := result.ThreadID
	if result.ConvResult != nil && strings.HasPrefix(result.ConvResult.ExternalRef, "dm:") {
		extRef := result.ConvResult.ExternalRef
		if outboundThreadKey == "" {
			outboundThreadKey = extRef
		}

		if storeMsg.Channel == "" {
			storeMsg.Channel = "web"
			structuredMsg.Channel = "web"
		}

		// Create webchat_dm registry rows so the DM appears in the
		// native-chat rail listing (ListDMs query).
		s.mu.RLock()
		dmWcs := s.webChatStore
		s.mu.RUnlock()
		if dmWcs != nil {
			registerDMParticipants(ctx, dmWcs, extRef)
		}
	}

	// Artifact references (ptone/scion#3222): keep only those the sending
	// agent can read under its own request credential. The flag lets
	// deliverToUser record them on the broker path.
	outboundArtifactRefs, outboundArtifactWarning := []artifacts.MessageRef(nil), ""
	structuredMsg.Metadata, outboundArtifactRefs, outboundArtifactWarning = s.admitMessageArtifacts(ctx, structuredMsg.Metadata,
		directUserRecipient(result, agent.ID))
	structuredMsg.ArtifactRefsAdmitted = len(outboundArtifactRefs) > 0

	// Process attachments.
	attachmentRefs, attachmentWarnings := s.ingestAgentAttachments(ctx, agent.ProjectID, agent.ID, req.Attachments)
	if encoded, ok := attachmentRefsMetadata(attachmentRefs); ok {
		if structuredMsg.Metadata == nil {
			structuredMsg.Metadata = make(map[string]string, 1)
		}
		structuredMsg.Metadata[attachmentsMetadataKey] = encoded
	}

	// Human members @mentioned in an agent → group (thread)
	// message, matched against the member list resolved above.
	var mentionedHumans []string
	if outboundThreadKey != "" && !strings.HasPrefix(outboundThreadKey, "dm:") && !strings.HasPrefix(outboundThreadKey, "agent:") {
		if names := messages.ExtractProseWrappedMentionsWithOptions(req.Msg, s.mentionOptions()); len(names) > 0 {
			mentionedHumans = mentionedHumanIDsWithAgents(humanMembers, resolveAgentSlugs(), names, "")
		}
	}

	// storeOutboundRow persists storeMsg, records its mentions, attachments
	// and artifacts, and emits the SSE event. It does not dispatch to
	// channel spokes. Every store and publish call uses storeCtx, so the
	// caller decides whether request cancellation can cut it short.
	var boundAttachments []AttachmentRef
	// stampWatermarks, when armed on the broker stored-first path (decision
	// D2), delegates watermark stamping to the broker proxy; otherwise
	// storeOutboundRow stamps watermarks directly via s.webChatStore before
	// publishing SSE (covering deliveryUserDirect and the !persisting broker
	// fallback, ptone/scion#9641).
	var stampWatermarks func(context.Context, *store.Message)
	postPersistOutboundRow := func(storeCtx context.Context) {
		// Attachments stored as artifacts are bound now that the row exists
		// (ptone/scion#4596); one that cannot be bound is left out and
		// reported back to the sender in attachment_warnings (ptone/scion#6766).
		var bindWarnings []AttachmentWarning
		boundAttachments, bindWarnings = s.bindChatAttachments(storeCtx, artifacts.PrincipalKindAgent, agent.ID, storeMsg.ID,
			s.bindProject(storeCtx, storeMsg, artifactAttachments), artifactAttachments)
		if len(bindWarnings) > 0 {
			attachmentWarnings = append(attachmentWarnings, bindWarnings...)
		}
		// Record mention rows before publish: clients refetch the thread
		// list and its mention dots on the SSE event.
		s.recordHumanMentions(storeCtx, outboundThreadKey, storeMsg.ID, mentionedHumans)
		// W7: Link before publishing so a client that refetches on the SSE
		// event already sees the attachments.
		s.mu.RLock()
		wcs := s.webChatStore
		s.mu.RUnlock()
		linkAttachmentRefs(storeCtx, wcs, storeMsg.ID, attachmentRefs, s.messageLog)
		if storeMsg.ReplyToMessageID != "" && wcs != nil {
			if err := wcs.SetMessageReplyTo(storeCtx, storeMsg.ID, storeMsg.ReplyToMessageID); err != nil {
				s.messageLog.Error("outbound message: failed to store reply_to_id",
					"message_id", storeMsg.ID, "reply_to_id", storeMsg.ReplyToMessageID, "error", err)
			}
		}
		recordedRefs := s.recordMessageArtifacts(storeCtx, storeMsg.ID, outboundArtifactRefs)
		if stampWatermarks != nil {
			stampWatermarks(storeCtx, storeMsg)
		} else {
			stampUserMessageWatermarks(storeCtx, wcs, s.store, storeMsg, s.messageLog)
		}
		publishRefs := append(append([]AttachmentRef(nil), attachmentRefs...), boundAttachments...)
		var chatOpts []ChatEventOption
		if decisionSend != nil {
			// The chat events of a decision prompt carry its decisions.
			chatOpts = append(chatOpts, withDecisionEvent(&decisionEventPayload{Prompt: s.decisionPromptViewOf(storeCtx, storeMsg)}))
		}
		s.events.PublishUserMessage(storeCtx, storeMsg, publishRefs, recordedRefs, chatOpts...)
		s.fanOutThreadMessageToMembersAsync(storeCtx, storeMsg, publishRefs, recordedRefs, chatOpts...)
		if decisionSend != nil {
			// Open cards of the versions this send replaced (--update).
			s.publishReplacedDecisions(storeCtx, decisionSend.result)
			s.enqueueDecisionBellEvent(storeMsg.ProjectID, outboundThreadKey, "")
		}
		if secretRequestSend != nil {
			s.publishReplacedSecretRequests(storeCtx, secretRequestSend.result)
			s.emitSecretRequestSendAudit(storeCtx, secretRequestSend.result)
		}
		if commandRequestSend != nil {
			s.publishReplacedCommandRequest(storeCtx, commandRequestSend.result)
			s.emitCommandRequestSendAudit(storeCtx, commandRequestSend.result)
		}
	}
	storeOutboundRow := func(storeCtx context.Context) error {
		if decisionSend != nil {
			// The message and its decisions in one transaction.
			if err := s.storeDecisionPrompt(storeCtx, decisionSend, agent, storeMsg, structuredMsg, outboundArtifactRefs); err != nil {
				return err
			}
		} else if secretRequestSend != nil {
			// The message and its secret requests in one transaction.
			if err := s.storeSecretRequestPrompt(storeCtx, secretRequestSend, agent, storeMsg, structuredMsg); err != nil {
				return err
			}
		} else if commandRequestSend != nil {
			// The message and its command request in one transaction.
			if err := s.storeCommandRequestPrompt(storeCtx, commandRequestSend, agent, storeMsg, structuredMsg); err != nil {
				return err
			}
		} else if err := s.store.CreateMessage(storeCtx, storeMsg); err != nil {
			return err
		}
		postPersistOutboundRow(storeCtx)
		return nil
	}

	// Thread membership: human project members an agent @mentions in a
	// thread become members of it. Written before the message is stored
	// and published on either path (the broker path stores and fans out in
	// deliverToUser, after this), so the member fan-out includes them.
	// Best effort, bounded, and not cut short by the request ending.
	//
	// A message naming the reserved inprocess channel is refused by the
	// broker before anything is published, so it writes no members. A
	// later store or broker failure (the 500, 502 and 503 answers below)
	// can still leave the members written without the message; that window
	// is accepted, since the agent could make the same members with a
	// message that succeeds.
	if len(mentionedHumans) > 0 && structuredMsg.Channel != eventbus.InProcessBusName {
		m := threadMembership{
			ProjectID:        agent.ProjectID,
			ThreadKey:        outboundThreadKey,
			MentionedUserIDs: mentionedHumans,
		}
		if result.ConvResult != nil && result.ConvResult.Kind == "group" {
			m.ConversationID = result.ConversationID
		}
		memberCtx, cancelMembers := context.WithTimeout(context.WithoutCancel(ctx), threadMembershipTimeout)
		s.recordThreadMembers(memberCtx, m)
		cancelMembers()
	}

	// recordLogged reports that the delivery path wrote this message's
	// record to the message log ("user message delivered via broker").
	recordLogged := false
	persistedMessageID := storeMsg.ID
	// primaryPersisted is true only when this handler synchronously persisted
	// storeMsg into result.ConvResult.ConversationID; fan-out copies use it to
	// decide whether they may stamp FanoutCopy=true (ptone/scion#8303).
	primaryPersisted := false
	primaryInParentConv := func() bool {
		return storeMsg.ConversationID != "" && result.ConvResult != nil && storeMsg.ConversationID == result.ConvResult.ConversationID
	}

	var proactiveOutcome *hubvoice.ProactiveUpdateOutcome

	// Dispatch based on delivery path.
	switch result.DeliveryPath {
	case deliveryUserBroker:
		// Broker path: PublishUserMessage handles persistence and SSE.
		if bp := s.GetMessageBrokerProxy(); bp != nil {
			// Group posts with same-conversation copy fan-out (verified group
			// @mentions or default-agent wake) persist synchronously before
			// broker publish so the primary row is proven persisted before
			// copies stamp FanoutCopy=true (ptone/scion#8303).
			hasGroupCopyFanout := (result.ConvResult != nil && result.ConvResult.Kind == "group" && result.Asserted &&
				resolvedMentions != nil && len(resolvedMentions.AuthorizedOrdered) > 0) ||
				(isGroupPost && resolvedDefaultWake != nil && resolvedDefaultWake.Target != nil && resolvedDefaultWake.Target.Agent != nil)
			if len(artifactAttachments) > 0 || decisionSend != nil || secretRequestSend != nil || commandRequestSend != nil || hasGroupCopyFanout {
				// A decision prompt is stored with its decisions by this
				// handler, so it takes the same stored-first path.
				// Decision D2 (ptone/scion#4596): a message that carries
				// attachments stored as artifacts is stored by this handler,
				// so they can be bound to the stored row; deliverToUser then
				// runs only its post-persist steps (StoredMessageID).
				stampWatermarks = bp.afterUserMessagePersisted
				stored, logged := s.storeOutboundBeforeBroker(ctx, w, bp, agent, storeMsg, structuredMsg, storeOutboundRow)
				if !stored {
					return
				}
				primaryPersisted = primaryInParentConv()
				recordLogged = logged
				break
			}
			// Ensure the persisting user-message subscription first, as the
			// notification path does: it is otherwise only created on agent
			// lifecycle events.
			persisting := bp.subscribeProjectUserMessages(agent.ProjectID)
			recordLogged = persisting
			// The persisting subscriber stores the row under the id and
			// creation time already used for the receipt (message_id) and
			// the published Timestamp.
			structuredMsg.PersistMessageID = storeMsg.ID
			structuredMsg.PersistCreatedAt = storeMsg.CreatedAt
			structuredMsg.MentionedUserIDs = mentionedHumans
			err := bp.PublishUserMessage(ctx, agent.ProjectID, result.RecipientID, structuredMsg)
			if errors.Is(err, eventbus.ErrReservedChannel) {
				// Nothing was published or stored: the request named a
				// channel the hub keeps for itself.
				s.messageLog.Warn("Outbound message names a reserved channel",
					"agent_id", agent.ID, "channel", structuredMsg.Channel)
				ValidationError(w, fmt.Sprintf("channel %q is reserved for internal use", structuredMsg.Channel), nil)
				return
			}
			if err != nil && persisting && !errors.Is(err, eventbus.ErrSubscriberBufferFull) && !inProcessPublishFailed(err) {
				// The inprocess spoke queued the persisting deliverToUser, so
				// the message is stored; only channel spoke delivery failed (a
				// non-observer spoke returned an error, or no spoke is
				// registered for the channel). Reporting failure would make
				// the sender retry and duplicate the row and the plugin card
				// (ptone/scion#2757). Without the persisting subscription
				// nothing was stored, so the error is still returned.
				s.messageLog.Warn("Outbound message stored; channel spoke delivery failed",
					"agent_id", agent.ID, "recipient_id", result.RecipientID,
					"project_id", agent.ProjectID, "error", err)
				err = nil
			}
			if err != nil {
				s.messageLog.Error("Failed to dispatch outbound message through broker",
					"agent_id", agent.ID, "recipient_id", result.RecipientID,
					"project_id", agent.ProjectID, "persisting", persisting, "error", err)
				if errors.Is(err, eventbus.ErrSubscriberBufferFull) {
					// The in-process bus could not queue this delivery for at
					// least one matching subscriber, normally the per-project
					// persistence subscriber, so hub persistence most likely did
					// not happen. At-least-once caveats (ptone/scion#2311): other
					// fan-out spokes (e.g. an external chat channel) may already
					// have the message, so a retry can duplicate it there; if the
					// drop hit a non-delivering pattern subscriber, the message may
					// in fact be persisted; attachments ingested above are
					// re-ingested on retry.
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
						"Message delivery failed: recipient is temporarily overloaded, retry later", nil)
					return
				}
				// The cause stays in the log line above: it can carry a
				// channel spoke's own error text.
				writeError(w, http.StatusBadGateway, ErrCodeDeliveryFailed,
					"Message delivery failed", nil)
				return
			}
			if !persisting {
				// No persisting subscriber received the publish, so only
				// the channel spokes have the message. Store the row and
				// emit the SSE event here, as the notification path does,
				// without dispatching to the spokes a second time. The
				// spokes already delivered it, so a store failure is
				// logged rather than reported back for a retry. The
				// spokes already have the message, so a cancelled request
				// must not stop the store and SSE event either.
				if err := storeOutboundRow(context.WithoutCancel(ctx)); err != nil {
					persistedMessageID = ""
					s.messageLog.Error("Failed to persist outbound message after broker publish",
						"agent_id", agent.ID, "recipient_id", result.RecipientID,
						"project_id", agent.ProjectID, "error", err)
				} else {
					primaryPersisted = primaryInParentConv()
				}
			}
			s.messageLog.Info("Outbound message dispatched through broker",
				"agent_id", agent.ID, "recipient_id", result.RecipientID, "project_id", agent.ProjectID)
		} else {
			persistedMessageID = ""
		}

	case deliveryUserDirect:
		// Direct path: persist, link attachments, publish SSE, dispatch to channels.
		if err := storeOutboundRow(ctx); err != nil {
			if writeDecisionStoreError(w, err) || s.writeSecretRequestStoreError(w, ctx, agent, err) || s.writeCommandRequestStoreError(w, ctx, agent, err) {
				return
			}
			s.messageLog.Error("Failed to persist outbound message", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to persist message", nil)
			return
		}
		primaryPersisted = primaryInParentConv()
		cr := s.currentChannelRegistry()
		delete(structuredMsg.Metadata, attachmentsMetadataKey) // strip internal transport key
		if cr != nil && cr.Len() > 0 {
			cr.Dispatch(ctx, structuredMsg)
		}

	case deliveryProactiveUpdate:
		subRes, ok := deliverProactiveUpdateCore(ctx, s, w, agent, &req, result, storeMsg)
		if !ok {
			return
		}
		if subRes.Outcome.Status == "duplicate" {
			respBody := map[string]interface{}{
				"message_id":     subRes.MessageID,
				"status":         "sent",
				"recipient":      result.Recipient,
				"recipient_id":   result.RecipientID,
				"update_outcome": subRes.Outcome,
			}
			if result.ConversationID != "" {
				respBody["conversation_id"] = result.ConversationID
			}
			writeJSON(w, http.StatusOK, respBody)
			return
		}
		persistedMessageID = subRes.MessageID
		storeMsg.ID = subRes.MessageID
		proactiveOutcome = &subRes.Outcome
		primaryPersisted = primaryInParentConv()
		postPersistOutboundRow(ctx)

	case deliveryDelegateDirect:
		// Containerless durable delivery to a user's personal delegate
		// (ptone/scion#12181): DeliverReply atomically persists the message,
		// addressee, and pending reply row in a single transaction BEFORE
		// notifying any active session, leaving zero orphaned rows on denial or
		// queue-full rejection, with zero Runtime Broker, container,
		// ChannelRegistry, or webchat_dm dispatch.
		if _, err := s.delegateArea().DeliverReply(ctx, hubdelegate.DeliverReplyInput{
			DelegateID:     result.DelegateID,
			ConversationID: result.ConversationID,
			Message:        storeMsg,
			SenderAgent:    agent,
		}); err != nil {
			switch {
			case errors.Is(err, store.ErrDelegateReplyQueueFull):
				writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited,
					"Delegate pending reply queue is full", nil)
			case errors.Is(err, hubdelegate.ErrDeliveryDenied):
				writeError(w, http.StatusForbidden, ErrCodeForbidden,
					"Delegate reply delivery denied", nil)
			default:
				s.messageLog.Error("Failed to enqueue delegate pending reply", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to enqueue delegate reply", nil)
			}
			return
		}
		primaryPersisted = primaryInParentConv()
	}

	s.recordAdmittedH2PolicyDecisions(ctx, &h2PolicyRes, persistedMessageID)

	if isGroupPost && primaryPersisted && storeMsg.ConversationID != "" && agent.ProjectID != "" {
		var mentionAgentIDs []string
		if resolvedMentions != nil && len(resolvedMentions.AuthorizedOrdered) > 0 {
			mentionAgentIDs = make([]string, 0, len(resolvedMentions.AuthorizedOrdered))
			for _, ct := range resolvedMentions.AuthorizedOrdered {
				if ct.Agent != nil && ct.Agent.ID != "" {
					mentionAgentIDs = append(mentionAgentIDs, ct.Agent.ID)
				}
			}
		}
		s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID:       agent.ProjectID,
			ConversationID:  storeMsg.ConversationID,
			MessageID:       storeMsg.ID,
			CreatedAt:       storeMsg.CreatedAt,
			MessageType:     storeMsg.Type,
			Body:            storeMsg.Msg, // [D2]: persisted Msg
			HasChoices:      decisionSend != nil,
			Urgent:          req.Urgent,
			AttachmentCount: len(req.Attachments),
			ArtifactCount:   len(boundAttachments),
			SenderKind:      "agent",
			SenderID:        agent.ID,
			SenderSlug:      agent.Slug,
			SenderName:      agent.Name,
			SenderProjectID: agent.ProjectID,
			SenderAgent:     agent,
			MentionUserIDs:  mentionedHumans,
			MentionAgentIDs: mentionAgentIDs,
			DeliverySurface: "agent_to_conversation",
			DeliveryVia:     "explicit",
		})
	}

	// Agent-authored @mention fan-out: the primary already succeeded (both
	// delivery-path branches above return early on failure), so fan-out
	// now. Primary is nil — a user/group-conversation
	// recipient has no single agent primary to exclude.
	//
	// ParentConvVerified is result.Asserted (DEF-138 Rule 1): true only
	// when the caller referenced this group conversation by an existing,
	// already-authorized ID. A group conversation derived from the
	// caller's own free-text thread_id (Rules 2/3) is minted on demand, so
	// its external_ref embeds whatever the caller chose to send; fan-out
	// treats that the same as no group context at all.
	//
	// A decision prompt, secret request, or command request is addressed to humans and fans out to no agent.
	var mentionResults []messages.MentionResult
	if decisionSend == nil && secretRequestSend == nil && commandRequestSend == nil {
		mentionResults = s.deliverResolvedAgentMentions(ctx, agentMentionFanoutInput{
			Sender:                  agent,
			SenderIdent:             agentIdent,
			Primary:                 nil,
			Msg:                     originalMsgForMentions,
			Type:                    req.Type,
			ParentConv:              result.ConvResult,
			ParentConvVerified:      result.Asserted,
			ParentMessageID:         storeMsg.ID,
			ReplyToMessageID:        replyToMessageID,
			PrimaryPersisted:        primaryPersisted,
			ParentAttachments:       boundAttachments,
			ParentInlineAttachments: req.Attachments,
			Channel:                 result.Channel,
			HumanMembers:            humanMembers,
			CopyAdmission:           h2PolicyRes.copyAdmission,
		}, resolvedMentions)
	}

	// A group post that @mentions no agent and neither addresses nor
	// @mentions a human goes to the conversation's default agent. The
	// sender's agentGroupPostDecision already allowed the post in
	// resolveOutboundRouting; wakeGroupDefaultAgent consumes the
	// pre-resolved default agent and derived admission without
	// re-resolving (Contract §6).
	var defaultAgentResult *messages.MentionResult
	if isGroupPost && decisionSend == nil && secretRequestSend == nil && commandRequestSend == nil {
		defaultAgentResult = s.wakeGroupDefaultAgent(ctx, groupDefaultWakeInput{
			Sender:                  agent,
			SenderIdent:             agentIdent,
			Conv:                    result.ConvResult,
			Msg:                     originalMsgForMentions,
			Type:                    req.Type,
			MentionResults:          mentionResults,
			AddressedToHuman:        s.isGroupPostAddressedToHuman(ctx, &req, result, humanMembers),
			HumanMembers:            humanMembers,
			ParentMessageID:         storeMsg.ID,
			ReplyToMessageID:        replyToMessageID,
			PrimaryPersisted:        primaryPersisted,
			ParentAttachments:       boundAttachments,
			ParentInlineAttachments: req.Attachments,
			Channel:                 result.Channel,
			Resolved:                resolvedDefaultWake,
			CopyAdmission:           h2PolicyRes.copyAdmission,
		})
	}

	// One message record per message: when the delivery path already
	// wrote it, this line is a lifecycle entry; otherwise it is the record.
	outboundLogAttrs := []any{
		"agent_id", agent.ID,
		"agent_name", agent.Name,
		"project_id", agent.ProjectID,
	}
	if recordLogged || commandRequestSend != nil {
		outboundLogAttrs = append(outboundLogAttrs,
			logging.AttrLogKind, logging.LogKindEvent,
			logging.AttrSender, structuredMsg.Sender,
			logging.AttrSenderID, structuredMsg.SenderID,
			logging.AttrRecipient, structuredMsg.Recipient,
			logging.AttrRecipientID, result.RecipientID,
			logging.AttrMsgType, req.Type,
		)
		if result.ConversationID != "" {
			outboundLogAttrs = append(outboundLogAttrs, "conversation_id", result.ConversationID)
		}
	} else {
		outboundLogAttrs = append(outboundLogAttrs, structuredMsg.LogAttrs()...)
	}
	if client := logging.RequestClientFromContext(ctx); client != "" {
		outboundLogAttrs = append(outboundLogAttrs, logging.AttrClient, client)
	}
	s.logMessage("outbound message sent", outboundLogAttrs...)

	respBody := map[string]interface{}{
		"message_id":   storeMsg.ID,
		"status":       "sent",
		"recipient":    result.Recipient,
		"recipient_id": result.RecipientID,
	}
	// #2026: report the conversation the message landed in, so a caller
	// that addressed a thread or a user can tell where it went.
	if result.ConversationID != "" {
		respBody["conversation_id"] = result.ConversationID
	}
	if len(mentionResults) > 0 {
		respBody["mention_results"] = mentionResults
	}
	// Which agents a group post reached, and an explicit flag when none.
	// Types that never reach an agent (outside mentionFanoutTypes) report
	// neither.
	if isGroupPost && mentionFanoutTypes[req.Type] {
		if defaultAgentResult != nil {
			respBody["default_agent_result"] = defaultAgentResult
		}
		if woken := wokenAgentSlugs(mentionResults, defaultAgentResult); len(woken) > 0 {
			respBody["woken_agents"] = woken
		} else {
			respBody["no_agent_woken"] = true
		}
	}
	// ptone/scion#3667: attachments the hub could not record. Additive: the
	// message was still sent, and the status is unchanged.
	if len(attachmentWarnings) > 0 {
		respBody["attachment_warnings"] = attachmentWarnings
	}
	if outboundArtifactWarning != "" {
		respBody["artifact_warning"] = outboundArtifactWarning
	}
	if decisionSend != nil {
		respBody["decisions"] = decisionSendResults(agent.ID, decisionSend.result)
		if decisionSend.update {
			if notice := s.decisionUpdateDroppedArtifactsNotice(ctx, decisionSend.result, outboundArtifactRefs); notice != "" {
				respBody["decision_artifact_notice"] = notice
			}
		}
	}
	if secretRequestSend != nil {
		respBody["secret_requests"] = secretRequestSendResults(secretRequestSend.result)
	}
	if commandRequestSend != nil {
		respBody["command_request"] = commandRequestSendResult(commandRequestSend.result)
	}
	if proactiveOutcome != nil {
		respBody["update_outcome"] = proactiveOutcome
	}
	writeJSON(w, http.StatusOK, respBody)
}

// handleAgentGitHubTokenRefresh handles POST /api/v1/agents/{id}/refresh-token.
// An agent can request a fresh GitHub App installation token when its current
// token is nearing expiry. This is a self-access operation: the agent must
// present a valid Hub auth token whose subject matches the target agent ID.
func (s *Server) handleAgentGitHubTokenRefresh(w http.ResponseWriter, r *http.Request, id string) {
	agentIdent := GetAgentIdentityFromContext(r.Context())
	if agentIdent == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
			"agent authentication required for GitHub token refresh", nil)
		return
	}

	// Enforce self-access: agents can only refresh their own GitHub token
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"agents can only refresh their own GitHub token", nil)
		return
	}

	// Require the token refresh scope
	if !agentIdent.HasScope(ScopeAgentTokenRefresh) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"missing required scope: agent:token:refresh", nil)
		return
	}

	ctx := r.Context()

	// Look up the agent to get its project
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Execution containers (shell harness) never receive project GitHub App
	// tokens (ptone/scion#8812 §14).
	if isShellAgent(agent) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"execution containers cannot refresh project GitHub App tokens", nil)
		return
	}

	if agent.ProjectID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"agent has no project associated", nil)
		return
	}

	// No external token for an agent that is not in good standing
	// (ptone/scion#3433); a lookup fault refuses.
	if s.agentStandingForbidden(ctx, w, agent.ID) {
		return
	}

	project, err := s.store.GetProject(ctx, agent.ProjectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Resolve the token source exactly as agent create does: the agent's
	// own project, or a token-source project label only when the agent's
	// source user is authorized for it. The mint below re-verifies the
	// resolved project's installation association, so a refresh can never
	// reach an installation a create would not.
	mintProject := resolveGitHubMintProject(ctx, s.store, s, s.projectsLogger(), agent, project)
	// Optional provider-neutral scope body (e.g. {"scope": {"purpose": "extra_read", "repo": "owner/name"}}).
	// No body / no scope preserves primary-token refresh behaviour byte-identically.
	var refreshReq struct {
		Scope *struct {
			Purpose string `json:"purpose"`
			Repo    string `json:"repo"`
		} `json:"scope,omitempty"`
	}
	if r.Body != nil {
		bodyBytes, readErr := io.ReadAll(io.LimitReader(r.Body, 16*1024))
		if readErr != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "failed to read request body", nil)
			return
		}
		if len(bytes.TrimSpace(bodyBytes)) > 0 {
			if err := json.Unmarshal(bodyBytes, &refreshReq); err != nil {
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
				return
			}
		}
	}

	if refreshReq.Scope != nil {
		if refreshReq.Scope.Purpose != "extra_read" {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				fmt.Sprintf("unsupported refresh-token scope purpose %q", refreshReq.Scope.Purpose), nil)
			return
		}
		if mintProject == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrCodeNotExtraRepo})
			return
		}
		reqRepo := strings.TrimSpace(refreshReq.Scope.Repo)
		if reqRepo == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrCodeNotExtraRepo})
			return
		}
		// Check whether the requested repo is configured on mintProject before
		// minting so an unknown repo never triggers an unnecessary mint call.
		configured := false
		for _, entry := range mintProject.GitHubExtraRepos {
			if strings.EqualFold(entry.Repo, reqRepo) && entry.RemovedFromInstallationAt == nil {
				configured = true
				break
			}
		}
		if !configured {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrCodeNotExtraRepo})
			return
		}

		token, expiry, repos, err := s.MintGitHubAppExtraReadToken(ctx, mintProject)
		if err != nil {
			if errors.Is(err, ErrExtraReposDisabled) || errors.Is(err, ErrNoExtraRepos) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrCodeNotExtraRepo})
				return
			}
			statusCode := http.StatusBadGateway
			errCode := ErrCodeRuntimeError
			message := "failed to mint GitHub extra-read token"
			if mintErr, ok := err.(*githubapp.TokenMintError); ok {
				message = "failed to mint GitHub extra-read token: " + mintErr.Message
				switch mintErr.ErrorCode {
				case githubapp.ErrCodePrivateKeyInvalid, githubapp.ErrCodeAppNotFound:
					statusCode = http.StatusBadGateway
					errCode = ErrCodeRuntimeError
				case githubapp.ErrCodeInstallationRevoked, githubapp.ErrCodeInstallationSuspended:
					statusCode = http.StatusUnprocessableEntity
					errCode = ErrCodeUnprocessable
				case githubapp.ErrCodePermissionDenied, githubapp.ErrCodeRepoNotAccessible:
					statusCode = http.StatusForbidden
					errCode = ErrCodeForbidden
				}
			}
			writeError(w, statusCode, errCode, message, nil)
			return
		}
		// Confirm the requested repo survived installation/owner filtering.
		matched := false
		for _, r := range repos {
			if strings.EqualFold(r, reqRepo) {
				matched = true
				break
			}
		}
		if !matched {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrCodeNotExtraRepo})
			return
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"token":      token,
			"expires_at": expiry,
			"purpose":    "extra_read",
			"repos":      repos,
		})
		return
	}

	if mintProject == nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"project has no GitHub App installation", nil)
		return
	}

	token, expiry, err := s.MintGitHubAppTokenForProject(ctx, mintProject)
	if err != nil {
		// Classify the error to return an appropriate status code.
		// Configuration errors (bad key, wrong app_id) are 502 (upstream auth failed),
		// not 500 (our server is broken).
		statusCode := http.StatusBadGateway
		errCode := ErrCodeRuntimeError
		// The client gets fixed text: the TokenMintError's Message is fixed
		// per code; any other error answers a generic line. The error and
		// GitHub's text are logged once, rendered, by mintGitHubAppToken,
		// the choke point every mint passes (ptone/scion#7498).
		message := "failed to mint GitHub token"
		if mintErr, ok := err.(*githubapp.TokenMintError); ok {
			message = "failed to mint GitHub token: " + mintErr.Message
			switch mintErr.ErrorCode {
			case githubapp.ErrCodePrivateKeyInvalid, githubapp.ErrCodeAppNotFound:
				statusCode = http.StatusBadGateway
				errCode = ErrCodeRuntimeError
			case githubapp.ErrCodeInstallationRevoked, githubapp.ErrCodeInstallationSuspended:
				statusCode = http.StatusUnprocessableEntity
				errCode = ErrCodeUnprocessable
			case githubapp.ErrCodePermissionDenied, githubapp.ErrCodeRepoNotAccessible:
				statusCode = http.StatusForbidden
				errCode = ErrCodeForbidden
			}
		}
		writeError(w, statusCode, errCode, message, nil)
		return
	}

	if token == "" {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"GitHub App not configured on Hub", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"token":      token,
		"expires_at": expiry,
	})
}

// restoreAgent restores a soft-deleted agent.
func (s *Server) restoreAgent(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if agent.DeletedAt.IsZero() {
		BadRequest(w, "Agent is not in deleted state")
		return
	}

	// Delete in progress (design ptone/scion#2483 §2.1): a soft-deleted row
	// must not come back while deleteBlocksStart holds. Authz already ran in
	// the caller.
	if ref := s.startGate(ctx, agent, startEntryRestore); ref.refuses() {
		ref.write(w)
		return
	}

	// Identity-key rows persist through soft-delete (only a hard delete or
	// purge frees them -- see composite.go's DeleteAgent/DeleteProject/
	// PurgeDeletedAgents), so restoring an agent should normally find its own
	// keys already reserved and in place. But an agent soft-deleted before
	// this invariant existed, or before a backfill of it, may have no key
	// rows at all, leaving a window where another agent could since have
	// taken its slug or display-name key. restoreAgentTx re-asserts the keys
	// in the same transaction as the restore, turning that window into a
	// defensive revalidation: a genuine collision surfaces as the same
	// store.ErrIdentityKeyConflict (409) a create or rename would get, rather
	// than silently restoring an agent whose key now belongs to someone else.
	// The same transaction checks that every delegator of the edges the soft
	// delete deactivated is live (otherwise a 409, or a 503 when the lookup
	// fails), reactivates those edges (a conflicting active edge is a 409)
	// and writes the agent_restore audit record. It also refuses an agent
	// whose guard user (its owner, ancestry root or, for a scheduled agent,
	// the principal of its schedule's latest revision) does not exist,
	// normally a deleted user but possibly a purged legacy root agent
	// (ptone/scion#2769; errAgentOwnerUserMissing, see
	// lockAgentGuardUserTx).
	if err := s.restoreAgentTx(ctx, agent, auditActorFromContext(ctx)); err != nil {
		if errors.Is(err, store.ErrQuotaExceeded) {
			message, details := quotaRefusal(store.LimitMaxNeverSuspendAgentsPerProject, err)
			writeError(w, http.StatusConflict, ErrCodeQuotaExceeded, message, details)
			return
		}
		if errors.Is(err, ErrQuotaLockContention) {
			writeError(w, http.StatusTooManyRequests, ErrCodeQuotaExceeded,
				"quota check temporarily unavailable, please retry", nil)
			return
		}
		if errors.Is(err, errAgentNotSoftDeleted) {
			BadRequest(w, "Agent is not in deleted state")
			return
		}
		if errors.Is(err, errAgentOwnerUserMissing) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"cannot restore the agent: the user or agent it belongs to no longer exists", nil)
			return
		}
		if errors.Is(err, errAgentOwnerUserDeleting) {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"cannot restore the agent: the user it belongs to is being deleted", nil)
			return
		}
		if errors.Is(err, errAgentGuardUserLookup) {
			slog.ErrorContext(ctx, "restore: guard user lookup failed", "agent_id", agent.ID, "error", err)
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Could not verify the agent's owner; retry the restore", nil)
			return
		}
		if errors.Is(err, errRestoreEdgeConflict) {
			Conflict(w, "The agent already has an active delegation that conflicts with the one being restored")
			return
		}
		if errors.Is(err, errRestoreDelegatorNotLive) {
			Conflict(w, "A principal that delegated to this agent is not active, so its delegation cannot be restored")
			return
		}
		if errors.Is(err, errRestoreDelegatorLookup) {
			slog.Error("restore: delegator lookup failed", "agent_id", agent.ID, "error", err)
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Could not verify the agent's delegators; retry the restore", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Marked as a restore so web clients that tombstoned the ID on deleted
	// bring it back (ptone/scion#2951). restoreAgentTx stamps the restored
	// row's Updated with the restore time, so that is the marker.
	s.enrichAgentRuntime(ctx, agent)
	s.enrichAgentProjectSlug(ctx, agent)
	s.events.PublishAgentRestored(ctx, agent, agent.Updated)

	// Answer with the same enriched shape as GET /agents/{id}, so the
	// restored agent carries its deletion view (null) and project/broker
	// names like every other agent response. The restore has committed, so a
	// TZ read error omits the timezone fields rather than answering 503.
	s.writeAgentResponseAfterWrite(w, r, agent)
}

// MessageRequest is the request body for sending a message to an agent.
type MessageRequest struct {
	// Plain text message (legacy field, used for backwards compatibility).
	Message string `json:"message,omitempty"`

	// Structured message (new field, used by default).
	StructuredMessage *messages.StructuredMessage `json:"structured_message,omitempty"`

	// There is no raw field: a request carrying "raw" (top level or inside
	// structured_message) is rejected with raw_input_removed before it is
	// decoded (rejectRetiredRawMessageBody in raw_tombstone.go).

	// Plain delivers the message as plain text without ---BEGIN SCION MESSAGE---
	// envelope formatting. Merged onto StructuredMessage when set.
	Plain bool `json:"plain,omitempty"`

	// Interrupt the harness before sending.
	Interrupt bool `json:"interrupt,omitempty"`

	// Notify subscribes the sender to status notifications for this agent
	// (COMPLETED, WAITING_FOR_INPUT, LIMITS_EXCEEDED, STALLED, ERROR,
	// HARNESS_ERROR, QUOTA_EXHAUSTED, DEGENERATE_OUTPUT, HALTED, STOPPED).
	Notify bool `json:"notify,omitempty"`

	// Wake resumes a suspended agent before delivering the message.
	Wake bool `json:"wake,omitempty"`

	// AttachmentIDs names attachments stored as artifacts that the sender
	// uploaded, by id (ptone/scion#4596). They are bound to the stored
	// message and delivered to the agent. StructuredMessage.Attachments
	// keeps meaning hub-local paths. Refused on group sends.
	AttachmentIDs []string `json:"attachment_ids,omitempty"`

	// Mentions lists agent slugs to receive mention notifications (max 10).
	// The primary recipient is automatically excluded from mention fan-out.
	Mentions []string `json:"mentions,omitempty"`

	// ReplyToMessageID is an optional explicit parent message ID (UUID) in
	// the same conversation that this message replies to. Validated
	// fail-closed against the resolved conversation before persistence or
	// dispatch.
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`

	// ClientTimezone is an optional IANA time zone name auto-detected by the
	// sending client (CLI or browser). Used as a fallback for sender_timezone
	// (marked auto-detected) only when the human sender has no pinned profile
	// time zone (ptone/scion#10366).
	ClientTimezone string `json:"client_timezone,omitempty"`

	// Conversation resolution fields (Phase 11).
	// When Surface and ExternalRef are set, the hub resolves (or creates) a
	// conversation before dispatching the message.
	Surface     string `json:"surface,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	ParentRef   string `json:"parent_ref,omitempty"`
	LegacyRef   string `json:"legacy_ref,omitempty"`

	// ThreadRef carries a Google Chat thread resource name
	// ("spaces/<space>/threads/<thread>") on user-authenticated requests from
	// scion-chat-app so Google Chat threads keep working after P5d deletes
	// StructuredMessage.ThreadID.
	// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
	ThreadRef string `json:"thread_ref,omitempty"`
}

func (s *Server) handleAgentMessage(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	messaging.RecordStep(ctx, "handle_agent_message_enter")

	rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
	w = rw
	var (
		plainMessage  string
		structuredMsg *messages.StructuredMessage
		resolvedAgent *store.Agent
		senderStamped bool
		admitted      bool
	)
	defer func() {
		if admitted || rw.statusCode < 400 || rw.statusCode >= 500 {
			return
		}
		s.logAgentMessageRefused(ctx, rw.statusCode, id, resolvedAgent, structuredMsg, senderStamped)
	}()

	if s.rejectLegacyMessageFields(w, r, legacyPolicyAgentMessage, rawTombstonePreAuthMaxBodyBytes) {
		return
	}

	var req MessageRequest
	if !readBoundedAgentJSON(w, r, maxSettingsBodySize, &req) {
		return
	}
	if rejectDecodedLegacyMessageFields(w, req.Plain, req.StructuredMessage) {
		return
	}
	messaging.RecordStep(ctx, "request_parsed")

	// A project visitor sends a direct text message only
	// (visitorMessageRequestRefusal); every other field is refused before
	// anything is looked up or written. The hub sets the timestamp.
	if visitor, ok := GetIdentityFromContext(ctx).(*VisitorIdentity); ok && visitor != nil {
		if field := visitorMessageRequestRefusal(&req); field != "" {
			ValidationError(w, field+" is not available to visitors", map[string]interface{}{"field": field})
			return
		}
		if req.StructuredMessage != nil {
			req.StructuredMessage.Timestamp = ""
		}
	}

	// An agent delegated credential sends a direct text message to the
	// route's own agent only (delegatedMessageRequestRefusal); every other
	// field is refused before anything is looked up or written. The hub
	// sets the timestamp.
	if delegated := delegatedAgentIdentityFromContext(ctx); delegated != nil {
		if field := delegatedMessageRequestRefusal(&req); field != "" {
			ValidationError(w, field+" is not available to a delegated credential", map[string]interface{}{"field": field})
			return
		}
		if req.StructuredMessage != nil {
			req.StructuredMessage.Timestamp = ""
		}
		// A delegated send is an agent send: it is charged to the actor
		// agent's send budget (AC-2), the same budget ExecuteAgentDM
		// charges for the agent's own sends, before anything is written.
		if !s.allowChatSend(w, delegated.ID(), chatSenderAgent) {
			return
		}
	}

	// The retired end-of-turn assistant-reply type is dropped here too, as
	// in handleAgentOutboundMessage: accepted with 200 so a caller sees
	// success, but never persisted, dispatched or published.
	if req.StructuredMessage != nil && req.StructuredMessage.Type == messages.TypeAssistantReply {
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "dropped"})
		return
	}
	if req.StructuredMessage != nil && isReservedSystemChannel(req.StructuredMessage.Channel) {
		ValidationError(w, fmt.Sprintf("channel %q is reserved for internal use", req.StructuredMessage.Channel), nil)
		return
	}

	// External chat references name conversations owned by chat
	// integrations, which authenticate as brokers. Any other caller is
	// refused before anything is looked up or written.
	if (req.Surface != "" || req.ExternalRef != "" || req.ParentRef != "" || req.LegacyRef != "") && GetBrokerIdentityFromContext(ctx) == nil {
		logReferenceRefused(ctx, logging.RequestPath(r), "external chat reference from a caller that is not a chat integration", GetIdentityFromContext(ctx))
		ValidationError(w, "surface, external_ref, parent_ref and legacy_ref are set by chat integrations", nil)
		return
	}

	// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
	// Narrow scion-chat-app shim: thread_ref is accepted only from
	// user-authenticated callers, strictly in Google Chat thread format
	// ("spaces/<space>/threads/<thread>", <=1024 bytes), and is mutually
	// exclusive with conversation_id and broker inbound fields.
	if req.ThreadRef != "" {
		if GetUserIdentityFromContext(ctx) == nil {
			ValidationError(w, "thread_ref is only accepted from user-authenticated callers", map[string]interface{}{"field": "thread_ref"})
			return
		}
		if req.Surface != "" || req.ExternalRef != "" || req.ParentRef != "" || req.LegacyRef != "" {
			ValidationError(w, "thread_ref cannot be combined with surface, external_ref, parent_ref, or legacy_ref", map[string]interface{}{"field": "thread_ref"})
			return
		}
		if req.StructuredMessage != nil && req.StructuredMessage.ConversationID != "" {
			ValidationError(w, "thread_ref cannot be combined with conversation_id", map[string]interface{}{"field": "thread_ref"})
			return
		}
		if !isGoogleChatThreadRef(req.ThreadRef) {
			ValidationError(w, "thread_ref must be a valid Google Chat thread resource name (spaces/<space>/threads/<thread>)", map[string]interface{}{"field": "thread_ref"})
			return
		}
	}

	// Determine the message content and structured message to forward
	if req.StructuredMessage != nil {
		structuredMsg = req.StructuredMessage
		// Conversation is hub-populated for hub→plugin outbound delivery only;
		// strip any client-supplied value so callers cannot spoof external
		// surface routing. Broker-authenticated callers supply top-level
		// Surface/ExternalRef/ParentRef on MessageRequest instead.
		structuredMsg.Conversation = nil
		plainMessage = req.StructuredMessage.Msg
		if req.Plain {
			structuredMsg.Plain = true
		}
		// B5 SECURITY FIX: ALWAYS derive sender identity from the
		// authenticated context. Client-supplied Sender and SenderID are
		// untrusted inputs that must never be used as conversation key
		// inputs — the DM key IS the access authority for direct
		// conversations and there is no second check to catch a wrong one.
		//
		// This also fixes the downstream broker path: the broker receives
		// the published message and inherits these (now auth-derived) fields.
		structuredMsg.Sender = "user:unknown"
		structuredMsg.SenderID = ""
		if user := GetUserIdentityFromContext(ctx); user != nil {
			structuredMsg.SenderID = user.ID()
			structuredMsg.Sender = userSenderAddress(user)
		} else if delegated := delegatedAgentIdentityFromContext(ctx); delegated != nil {
			structuredMsg.Sender, structuredMsg.SenderID = s.delegatedSenderAddress(ctx, delegated)
		} else if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			structuredMsg.SenderID = agentIdent.ID()
			senderSlug := agentIdent.ID() // fallback to UUID
			if senderAgent, err := s.store.GetAgent(ctx, agentIdent.ID()); err == nil {
				senderSlug = senderAgent.Slug
			} else {
				s.messageLog.Warn("failed to resolve agent slug for sender, using UUID fallback",
					"agent_id", agentIdent.ID(), "error", err)
			}
			structuredMsg.Sender = "agent:" + senderSlug
		}
		senderStamped = true
		defaultInboundStructured(structuredMsg)
		// decision-prompt and decision-response are minted by the hub only.
		if rejectHubMintedType(w, structuredMsg.Type) {
			return
		}
		messaging.RecordStep(ctx, "sender_identity_extracted")
	} else if req.Message != "" || len(req.AttachmentIDs) > 0 {
		plainMessage = req.Message
		// Build a structured message from the plain text so that downstream
		// logging and the broker receive a fully-populated payload.
		sender := "user:unknown"
		senderID := ""
		if user := GetUserIdentityFromContext(ctx); user != nil {
			senderID = user.ID()
			sender = userSenderAddress(user)
		} else if delegated := delegatedAgentIdentityFromContext(ctx); delegated != nil {
			sender, senderID = s.delegatedSenderAddress(ctx, delegated)
		} else if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			senderID = agentIdent.ID()
			senderSlug := agentIdent.ID() // fallback to UUID
			if senderAgent, err := s.store.GetAgent(ctx, agentIdent.ID()); err == nil {
				senderSlug = senderAgent.Slug
			} else {
				s.messageLog.Warn("failed to resolve agent slug for sender, using UUID fallback",
					"agent_id", agentIdent.ID(), "error", err)
			}
			sender = "agent:" + senderSlug
		}
		structuredMsg = messages.NewInstruction(sender, "agent:"+id, plainMessage)
		structuredMsg.SenderID = senderID
		structuredMsg.Plain = req.Plain
		senderStamped = true
		messaging.RecordStep(ctx, "sender_identity_extracted")
	} else {
		ValidationError(w, "message or structured_message is required", nil)
		return
	}

	// Rewrite agent-prefixed mentions once, before validation, so the group,
	// direct and mention fan-out paths below all see the same body.
	structuredMsg.Msg = rewriteIncomingAgentMentions(structuredMsg.Msg)
	plainMessage = structuredMsg.Msg

	// Validate the assembled message through the new envelope choke point.
	// The structuredMsg is still the primary type during the transition;
	// ValidateStructured converts internally and validates both old and
	// new invariants (Phase 7, AC-8).
	if err := messaging.ValidateStructured(validationEnvelopeWithAttachmentIDs(structuredMsg, req.AttachmentIDs)); err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	messaging.RecordStep(ctx, "message_validated")

	// Cap mentions to avoid oversized responses and wasted server resources (R1).
	if len(req.Mentions) > messages.MaxMentionRecipients {
		req.Mentions = req.Mentions[:messages.MaxMentionRecipients]
	}

	// Validate optional reply_to_message_id syntax before any lookup or wake
	// so malformed values fail fast without waking a suspended target.
	replyToMessageID := strings.TrimSpace(req.ReplyToMessageID)
	if replyToMessageID != "" {
		if _, parseErr := uuid.Parse(replyToMessageID); parseErr != nil {
			ValidationError(w, "reply_to_message_id must be a valid UUID", map[string]any{"field": "reply_to_message_id"})
			return
		}
	}

	// Detect group[] recipient for multi-target fan-out.
	if structuredMsg != nil && messages.IsGroupRecipient(structuredMsg.Recipient) {
		// attachment_ids are not accepted on a hub group send
		// (ptone/scion#4596): each attachment binds to one message.
		if len(req.AttachmentIDs) > 0 {
			ValidationError(w, "attachment_ids are not accepted on group sends; send to each recipient", nil)
			return
		}
		if replyToMessageID != "" {
			ValidationError(w, "reply_to_message_id is not accepted on group sends; send to each recipient", map[string]any{"field": "reply_to_message_id"})
			return
		}
		s.handleGroupMessage(w, r.WithContext(withClientTimezone(ctx, req.ClientTimezone)), id, structuredMsg, plainMessage, req.Interrupt)
		return
	}

	// R-7: Hoist GetAgent before the mentions block so we don't call it twice.
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	resolvedAgent = agent
	messaging.RecordStep(ctx, "agent_loaded")

	// A chat reference (surface and external_ref) resolves a conversation
	// whose default agent is set to the recipient, so the recipient must be
	// live. A soft-deleted recipient gets exactly this handler's answer for
	// an unknown agent, before anything is dispatched or written.
	if req.Surface != "" && req.ExternalRef != "" && (agent == nil || !agent.DeletedAt.IsZero()) {
		writeErrorFromErr(w, store.ErrNotFound, "")
		return
	}

	// Ownership check: verify the DM key IDs match the actual participants.
	// The sender of a post with no conversation_id is decided here, by the
	// conversation key the request derives: after the recipient is loaded
	// (its project decides) and before the wake, the phase answers, the
	// broker availability answer, the chat integration reference and any row
	// (decideKeyedPostSender).
	if structuredMsg.ConversationID == "" && !s.decideKeyedPostSender(w, r, req.ThreadRef, agent) {
		return
	}

	// Attachments stored as artifacts named by id (ptone/scion#4596): an
	// agent sender must pass agentMaySend; a user sender must be one
	// attachmentWriterKind admits. The ids must be the sender's own unsent
	// uploads, and the send must fit the delivery budget (the recipient is
	// an agent).
	var attachRefs []AttachmentRef
	if len(req.AttachmentIDs) > 0 {
		ctx = withStandingMemo(ctx)
		var paths []string
		if structuredMsg != nil {
			paths = structuredMsg.Attachments
		}
		refs, msg, ok := s.validateMessageAttachments(ctx, agent, req.AttachmentIDs, paths)
		if !ok {
			Forbidden(w)
			return
		}
		if msg != "" {
			ValidationError(w, msg, nil)
			return
		}
		attachRefs = refs
	}

	// Old-CLI skew dedup gate. Placed here, before any conversation
	// resolution runs, rather than immediately before ExecuteAgentDM, so a
	// deduplicated POST cannot mint a conversation for a send that turns out
	// not to happen. An old CLI still fans out @mentions client-side by
	// POSTing its own Type=mention message to each mentioned agent
	// (cmd/message.go sendMentionMessages). Against a new hub,
	// fanOutAgentMentions has (synchronously, on the primary request)
	// already delivered that same mention. Detect the duplicate by content
	// match within a short window and short-circuit before this handler's
	// conversation-resolution block runs at all — a deduplicated POST must
	// not create a conversation (e.g. a fresh sender<->recipient DM) for a
	// send that turns out not to happen, and must not log divergence
	// data for a message that is never persisted.
	if structuredMsg != nil && structuredMsg.Type == messages.TypeMention {
		if senderAgentIdent := GetAgentIdentityFromContext(ctx); senderAgentIdent != nil {
			if existing, found := s.recentDuplicateMention(ctx, senderAgentIdent.ID(), agent.ID, plainMessage); found {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(MessageDeliveryResponse{
					MessageID:      existing.ID,
					Status:         "deduplicated",
					Agent:          agent.Slug,
					AgentPhase:     agent.Phase,
					ConversationID: existing.ConversationID,
				})
				return
			}
		}
	}

	// Resuming a suspended agent to deliver a message requires the
	// lifecycle permission that starting the agent requires. The check runs
	// before conversation resolution, persistence and dispatch, so a refused
	// request resumes nothing and stores nothing. A migrating recipient is
	// never resumed (see the migration gate below), so the rule does not
	// apply to it.
	//
	// An agent the hub suspended (shouldAutoWake, ptone/scion#7826) is woken
	// without --wake and without that permission: the delivery
	// authorization suffices.
	if req.Wake && !reincarnationInFlight(agent) && s.autoWakeModeOf(agent) == autoWakeNone {
		if denial := s.wakeResumeDenial(ctx, GetIdentityFromContext(ctx), agent); denial != nil {
			WriteAgentDMError(w, denial)
			return
		}
	}

	// ── Foreign attachment rejection (#1687) — inbound path ──────────────
	// When the authenticated sender is an agent in a different project,
	// reject any attachments before persistence, dispatch, or publication.
	if structuredMsg != nil && len(structuredMsg.Attachments) > 0 {
		if senderAgent := GetAgentIdentityFromContext(ctx); senderAgent != nil {
			if senderAgent.ProjectID() != "" && senderAgent.ProjectID() != agent.ProjectID {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeUnsupportedCapability,
					"cross-project attachment transfer is not supported; send text-only messages across projects",
					map[string]interface{}{
						"reason": string(MessageDenialCrossProjectAttachUnsupported),
					})
				return
			}
		}
	}

	// AC-33 + Phase 5 D1: Cross-project mention check with fan-out support.
	// For same-project mentions, validate all agents belong to the same project.
	// For project-qualified mentions (@project/agent), evaluate per-recipient
	// cross-project policy independently.
	if len(req.Mentions) > 0 {
		senderIdentity := GetIdentityFromContext(ctx)
		var qualifiedRefs []QualifiedAgentRef
		var sameProjectMentions []messaging.Addressee

		// Include the primary recipient agent in same-project validation.
		sameProjectMentions = append(sameProjectMentions, messaging.Addressee{
			PrincipalKind: "agent",
			PrincipalID:   agent.ID,
		})

		for _, slug := range req.Mentions {
			ref, refErr := ParseQualifiedAgentRef(slug)
			if refErr != nil {
				s.messageLog.Debug("ignoring non-agent mention reference", "slug", slug, "error", refErr)
				continue
			}
			if ref.ProjectSlug != "" {
				// Project-qualified reference: evaluate cross-project policy per-target.
				qualifiedRefs = append(qualifiedRefs, ref)
			} else {
				// Same-project mention: add to batch validation.
				if mentionAgent, lookupErr := s.store.GetAgentBySlug(ctx, agent.ProjectID, slug); lookupErr == nil && mentionAgent != nil {
					sameProjectMentions = append(sameProjectMentions, messaging.Addressee{
						PrincipalKind: "agent",
						PrincipalID:   mentionAgent.ID,
					})
				}
			}
		}

		// Validate same-project mentions.
		if crossErr := messaging.ValidateCrossProjectAddressees(ctx, s.store, sameProjectMentions); crossErr != nil {
			ValidationError(w, crossErr.Error(), nil)
			return
		}

		// Evaluate cross-project qualified mentions per-target.
		if len(qualifiedRefs) > 0 {
			targets, resolveErr := s.ResolveFanOutTargets(ctx, qualifiedRefs, agent.ProjectID)
			if resolveErr != nil {
				ValidationError(w, resolveErr.Error(), nil)
				return
			}
			result := s.EvaluateFanOutTargets(ctx, senderIdentity, targets)
			// Log denied fan-out targets for audit (D7). Skip targets whose
			// project did not exist (ProjectID == ""): those are typically
			// non-mention prose tokens like @playwright/test rather than
			// genuine cross-project policy denials (ptone/scion#7476).
			for _, t := range result.Targets {
				if !t.Decision.Allowed && t.ProjectID != "" {
					LogCrossProjectDecision(CrossProjectAuditEntry{
						Timestamp:        time.Now(),
						Action:           "deny",
						SenderID:         agent.ID,
						SenderProjectID:  agent.ProjectID,
						RecipientID:      t.AgentSlug,
						RecipientProject: t.ProjectID,
						DecisionCode:     t.DenialCode,
						Reason:           t.Decision.Reason,
						CrossProject:     true,
						Surface:          "mention_fanout",
					})
				}
			}
		}
	}

	// Phase 11: Conversation resolution for chat integrations using the SDK
	// path (e.g. Google Chat). Same logic as handleBrokerInbound. Only
	// broker-authenticated callers reach this block with a surface or
	// external_ref set (checked when the request is parsed).
	if req.ExternalRef != "" && req.Surface == "" {
		ValidationError(w, "external_ref requires surface to be set", nil)
		return
	}
	if req.ParentRef != "" && req.ExternalRef == "" {
		ValidationError(w, "parent_ref requires external_ref to be set", nil)
		return
	}

	// A held target (ptone/scion#3433) is refused for a user send, with or
	// without wake, with the refusal an agent send gets (ptone/scion#6859).
	// It runs after request validation and the resume-permission check
	// (the same order as an agent send on this route, whose hold check is
	// in ExecuteAgentDM), and before conversation resolution, persistence
	// and any wake, so a refused send writes and resumes nothing. Delegated
	// sends get it in delegatedDeliveryRefusal. A migrating recipient is
	// deferred, not refused (see the migration gate below).
	if GetAgentIdentityFromContext(ctx) == nil && delegatedAgentIdentityFromContext(ctx) == nil && !reincarnationInFlight(agent) {
		if dmErr := s.heldTargetRefusal(ctx, agent); dmErr != nil {
			WriteAgentDMError(w, dmErr)
			return
		}
	}

	var phase11ConvResult *messaging.ConversationResult
	if req.Surface != "" && req.ExternalRef != "" {
		if _, keyErr := deriveBrokerInboundThreadKey(agent.ProjectID, req.ExternalRef); keyErr != nil {
			messaging.WriteDenialMetrics.Inc("agent_msg.phase11")
			ValidationError(w, "invalid external_ref for thread conversation", nil)
			return
		}
		convResult, convErr := s.resolveBrokerInboundConversation(
			ctx, s.messageLog, agent.ProjectID,
			req.Surface, req.ExternalRef, req.ParentRef, "", agent.ID,
			structuredMsg.Channel, req.LegacyRef, "",
		)
		if convErr != nil {
			if externalRefOfOtherProject(convErr) {
				logReferenceRefused(ctx, logging.RequestPath(r), reasonExternalRefOfOtherProject, GetIdentityFromContext(ctx))
				writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
				return
			}
			messaging.WriteDenialMetrics.Inc("agent_msg.phase11")
			s.messageLog.Error("conversation resolution failed", "error", convErr)
			writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
			return
		} else {
			phase11ConvResult = convResult
			if structuredMsg.Metadata == nil {
				structuredMsg.Metadata = make(map[string]string)
			}
			structuredMsg.Metadata["conversation_id"] = convResult.ConversationID
		}
	}

	// Wake handling: if requested, resume a suspended agent before message delivery.
	// For agent-to-agent DMs, wake is handled by ExecuteAgentDM after admission
	// checks so that denied requests cannot resume an agent (#1691 AC-2).
	// For user-to-agent messages, wake is handled inline here using the shared helper.
	senderIsAgent := GetAgentIdentityFromContext(ctx) != nil

	// Migration gate (design agent-reincarnate §3.7, Amendment A25 2a.2):
	// while the recipient is mid-`scion reincarnate`, skip both the wake
	// attempt and the phase-conflict check below — a migrating agent is
	// necessarily non-"running" for most of the migration, and neither
	// waking it nor rejecting the sender with an ordinary 409 is correct.
	// The message is still persisted below and the deferred short-circuit
	// right before dispatch takes over.
	// deferDelivery keeps the message without dispatching it: set for a
	// migrating recipient, or when a wake finds another start in progress.
	deferDelivery := reincarnationInFlight(agent)

	// Shell execution containers refuse all message delivery, including from
	// the owner and with --wake (ptone/scion#8812 §3.4 S5).
	if isShellAgent(agent) {
		WriteAgentDMError(w, shellAgentNotMessageableError(agent))
		return
	}

	// A delegated send is an agent send: before anything is written, it
	// gets the delivery checks ExecuteAgentDM applies to the actor agent's
	// own send (dispatch availability, the target's hold and its phase),
	// with the same refusals, in place of the user checks below. A
	// delegated request never carries wake.
	delegatedSender := delegatedAgentIdentityFromContext(ctx) != nil
	var delegatedPolicyRes h2PolicyOutcome
	if delegatedSender {
		if dmErr := s.delegatedDeliveryRefusal(ctx, agent, deferDelivery); dmErr != nil {
			WriteAgentDMError(w, dmErr)
			return
		}
		// E3c delegated agent DM message policy gate (M3 Slice B, Contract §6):
		// runs strictly after delegatedDeliveryRefusal and before persistence.
		if s.experimentEnabled(experiments.MessagePolicies) {
			delegated := delegatedAgentIdentityFromContext(ctx)
			var actorAgent *store.Agent
			if st := delegatedStateFromContext(ctx); st != nil && st.Identity() == delegated && st.Agent() != nil && st.Agent().ID == delegated.ID() {
				actorAgent = st.Agent()
			}
			if actorAgent == nil {
				var actorErr error
				actorAgent, actorErr = s.store.GetAgent(ctx, delegated.ID())
				if actorErr != nil {
					s.messageLog.Error("delegated DM: actor agent lookup failed",
						"actor_id", delegated.ID(), "error", actorErr)
					writeErrorFromErr(w, actorErr, "")
					return
				}
			}
			originSnap := h2FactSnapshot{
				surface:         messagepolicy.SurfaceAgentDM,
				projectID:       actorAgent.ProjectID,
				senderID:        actorAgent.ID,
				senderSlug:      actorAgent.Slug,
				recipientKind:   "agent",
				recipientID:     agent.ID,
				recipientSlug:   agent.Slug,
				msgType:         structuredMsg.Type,
				introBody:       plainMessage,
				msgBody:         plainMessage,
				urgent:          structuredMsg.Urgent,
				attachmentCount: len(structuredMsg.Attachments) + len(attachRefs),
				convKind:        "direct",
			}
			var rej *originPolicyRejection
			delegatedPolicyRes, rej = s.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
				sender:                 actorAgent,
				senderIdent:            delegated,
				requireActorCrossCheck: true,
				originSnap:             originSnap,
			})
			if rej != nil {
				rej.writeHTTP(w)
				return
			}
		}
	}

	// A user or delegated send to an agent the hub suspended wakes it as --wake
	// does (auto_wake.go); an agent sender's is woken by ExecuteAgentDM.
	// A target the hub suspended is resumed, and one whose hub wake is
	// already in flight (starting) is waited for (autoWakeModeOf).
	autoWakeUser := s.autoWakeModeOf(agent) != autoWakeNone
	userWake := req.Wake || autoWakeUser
	wakeStillInitializing := false
	holdSuspended := false
	holdStarting := false
	if autoWakeUser && !senderIsAgent && !deferDelivery {
		if ctx.Err() != nil {
			WriteAgentDMError(w, requestEndedRefusal().dmError())
			return
		}
		// The hub's own wakes are routine and the sender cannot know about
		// them: a start already in progress is waited for and delivered
		// to, instead of keeping the message deferred (wakeOrAwaitStart).
		// The wait fits in the same write budget as a resume.
		s.extendWriteDeadlineForDMWake(ctx, w)
		// Detach from client cancellation so a sender that disconnects during
		// a slow resume does not drop the message after the agent wakes
		// (ptone/scion#9757).
		var cancelWakeSend context.CancelFunc
		ctx, cancelWakeSend = detachDMWakeSend(ctx)
		defer cancelWakeSend()
		endWakeDelivery := s.beginWakeDelivery(agent.ID)
		defer endWakeDelivery()
		wakeCtx := withWakeResumeCause(ctx, WakeResumeCause{Sender: wakeSenderLabel(GetIdentityFromContext(ctx))})
		stillInit, dmErr, awaitErr := s.wakeOrAwaitStart(wakeCtx, agent)
		if dmErr != nil {
			WriteAgentDMError(w, dmErr)
			return
		}
		if awaitErr != nil {
			WriteAgentDMError(w, startInProgressDMError(agent, awaitErr))
			return
		}
		if stillInit {
			wakeStillInitializing = true
		}
	} else if userWake && !senderIsAgent && !delegatedSender && !deferDelivery {
		if ctx.Err() != nil {
			WriteAgentDMError(w, requestEndedRefusal().dmError())
			return
		}
		// The response waits on the resume and the readiness wait: extend
		// this request's write deadline to cover them (ptone/scion#4178).
		s.extendWriteDeadlineForDMWake(ctx, w)
		// Detach from client cancellation so a sender that disconnects during
		// a slow resume does not drop the message after the agent wakes
		// (ptone/scion#9757).
		var cancelWakeSend context.CancelFunc
		ctx, cancelWakeSend = detachDMWakeSend(ctx)
		defer cancelWakeSend()
		endWakeDelivery := s.beginWakeDelivery(agent.ID)
		defer endWakeDelivery()
		wakeCtx := withWakeResumeCause(ctx, WakeResumeCause{Sender: wakeSenderLabel(GetIdentityFromContext(ctx))})
		wakeResult, wakeErr := s.wakeAgentForDMAuthorized(wakeCtx, agent, s.explicitWakeAuthorize(wakeCtx, GetIdentityFromContext(ctx)))
		if wakeErr != nil {
			WriteAgentDMError(w, wakeErr)
			return
		}
		// Phase mutation is applied in place on the agent record. When
		// another start is already in progress, the message is kept,
		// deferred, exactly as for a migrating recipient.
		if wakeResult != nil && wakeResult.Outcome == WakeDeferred {
			deferDelivery = true
		}
		if wakeResult != nil && wakeResult.StillInitializing {
			wakeStillInitializing = true
		}
	}

	// Reject messages to non-running agents when --wake is not set, except
	// suspended agents which durably queue messages until resume (ptone/scion#8363)
	// and starting/provisioning agents which hold messages until ready (ptone/scion#11698).
	// For agent-to-agent DMs, phase validation is handled by ExecuteAgentDM.
	if !userWake && !senderIsAgent && !delegatedSender && !deferDelivery {
		if s.canQueueForSuspendedAgent(ctx, agent) {
			holdSuspended = true
		} else if canQueueForStartingAgent(ctx, s, agent) {
			holdStarting = true
		} else if s.isHubAutoSuspending(agent) {
			writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
				fmt.Sprintf("Agent %q is suspending. Use --wake to resume and deliver.", agent.Slug), nil)
			return
		} else {
			rest := store.EffectiveRestingPhase(agent)
			switch state.Phase(rest) {
			case state.PhaseRunning:
				// OK — proceed to deliver
			case state.PhaseSuspended:
				writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
					fmt.Sprintf("Agent %q is suspended. Use --wake to resume and deliver.", agent.Slug), nil)
				return
			case state.PhaseStopped:
				writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
					fmt.Sprintf("Agent %q is stopped. Use 'scion resume' to restart it with its previous state.", agent.Slug), nil)
				return
			case state.PhaseHalted:
				writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
					fmt.Sprintf("Agent %q is halted. Use 'scion resume' to restart it.", agent.Slug), nil)
				return
			case state.PhaseError:
				writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
					fmt.Sprintf("Agent %q is in error state. Use 'scion resume --force' to best-effort resume its previous session, or 'scion start' for a fresh one.", agent.Slug), nil)
				return
			default:
				writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
					fmt.Sprintf("Agent %q is not yet running (phase: %s). Wait for it to reach running state.", agent.Slug, rest), nil)
				return
			}
		}
	}

	// Populate recipient slug and ID from the resolved agent.
	structuredMsg.Recipient = "agent:" + agent.Slug
	structuredMsg.RecipientID = agent.ID
	messaging.RecordStep(ctx, "recipient_stamped")

	// Default the channel to "web" for messages sent through the web UI.
	// Only tag as "web" when the authenticated user's client type is
	// actually "web" — CLI and API callers should not be tagged.
	if structuredMsg.Channel == "" {
		if req.ThreadRef != "" {
			// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
			// Stamp hub-derived channel provenance from the registered Google Chat
			// spoke so stored messages retain their "via" badge and decision surface.
			if gchatCh := s.registeredGChatSpokeChannel(); gchatCh != "" {
				structuredMsg.Channel = gchatCh
			}
		} else if user := GetUserIdentityFromContext(ctx); user != nil {
			if au, ok := user.(*AuthenticatedUser); ok && au.ClientType() == "web" {
				structuredMsg.Channel = "web"
			}
		}
	}

	if !s.checkBrokerAvailability(w, r, agent) {
		return
	}

	// logReceivedForDelivery writes the inbound message record to the
	// dedicated message log once request validation (including conversation
	// authorization and, for agent senders, ExecuteAgentDM admission/phase
	// checks) has passed, before persistence and the migration-gate decision
	// below (A25.6 O6, ptone/scion#4650).
	logReceivedForDelivery := func(convID string) {
		if admitted {
			return
		}
		admitted = true
		logAttrs := []any{
			"agent_id", agent.ID,
			"agent_name", agent.Name,
			"project_id", agent.ProjectID,
		}
		if structuredMsg != nil {
			logged := *structuredMsg
			if convID != "" {
				logged.ConversationID = convID
			}
			logAttrs = append(logAttrs, logged.LogAttrs()...)
		}
		if client := logging.RequestClientFromContext(ctx); client != "" {
			logAttrs = append(logAttrs, logging.AttrClient, client)
		}
		s.logMessage("message received for delivery", logAttrs...)
	}

	// Persist to message store before delivery attempt. Set dispatch_state
	// to "dispatched" (no new pending rows per delivery policy).
	var persistedMsgID string
	// persistedConversationID is the conversation the persisted message
	// landed in; the response reports it to every sender.
	var persistedConversationID string
	// persistedCursor is the opaque eventfeed cursor positioned at the
	// persisted message's conversation_seq, allocated atomically on insert.
	var persistedCursor string
	// artifactWarning reports artifact references not attached on the
	// non-agent-sender path below (admitMessageArtifacts).
	var artifactWarning string
	// userAttachWarnings reports named artifact attachments that could not be
	// bound on the non-agent-sender path below (ptone/scion#6766).
	var userAttachWarnings []AttachmentWarning
	// dispatchMsg (#2257, design auto-offload-large-dm §4.4) is the object
	// actually rendered a second time and dispatched below; it defaults to
	// today's structuredMsg (possibly nil) and is only replaced with an
	// offloaded copy on the human/broker-sender branch, after persistence
	// and the unchanged first render. Nothing derived after dispatch
	// (mention fan-out, observers, the HTTP response) may read it — those
	// keep using structuredMsg / plainMessage.
	dispatchMsg := structuredMsg
	// F2b (design doc §3.3): the resolved conversation's ID when it is a
	// group conversation, hoisted above the conversation-resolution block
	// (like persistedMsgID) so every processMentions call site below —
	// including branches outside that block's scope — can register
	// dispatched mention recipients as participants. Empty for direct
	// conversations (a mention target is by definition not a DM
	// participant, invariant D-1) or when nothing resolved.
	var groupConversationID string
	// mentionParticipantGroupID is groupConversationID, but only when the
	// group came from an existing, caller-referenced conversation. It is what
	// processMentions actually registers mentioned agents into, kept
	// separate from groupConversationID (which registerGroupPrimary still
	// uses unconditionally for the PRIMARY recipient).
	var mentionParticipantGroupID string
	var boundUserAttachments []AttachmentRef
	if structuredMsg != nil {
		// Migration gate: a human-sender message to a migrating recipient
		// (reincarnating, computed above) is persisted with DispatchState
		// "deferred" and short-circuits before dispatch below, instead of
		// the pre-existing optimistic "dispatched" value.
		humanMsgDispatchState := store.MessageDispatchDispatched
		if deferDelivery {
			humanMsgDispatchState = store.MessageDispatchDeferred
		}
		storeMsg := &store.Message{
			ID:            api.NewUUID(),
			ProjectID:     agent.ProjectID,
			Sender:        structuredMsg.Sender,
			SenderID:      structuredMsg.SenderID,
			Recipient:     structuredMsg.Recipient,
			RecipientID:   structuredMsg.RecipientID,
			Msg:           structuredMsg.Msg,
			Type:          structuredMsg.Type,
			Urgent:        structuredMsg.Urgent,
			Broadcasted:   structuredMsg.Broadcasted,
			AgentID:       agent.ID,
			Channel:       structuredMsg.Channel,
			DispatchState: humanMsgDispatchState,
			CreatedAt:     time.Now(),
		}

		// Phase 2 D4: stamp server-derived cross-project provenance.
		// RecipientProjectID is always the target agent's project.
		recipientProjectID := agent.ProjectID
		storeMsg.RecipientProjectID = &recipientProjectID
		// SenderProjectID is derived from the authenticated sender.
		// For human senders, SenderProjectID remains nil (no project-level provenance).
		// A delegated send is an agent-sender row too: the actor agent's
		// project, like every other agent-to-agent row.
		if senderProjID, ok := senderAgentProject(ctx); ok {
			storeMsg.SenderProjectID = &senderProjID
		}
		// A delegated send also names the issuer and the grant.
		stampDelegatedMessageAttribution(ctx, storeMsg)

		// Phase 5 dual-write: resolve-or-create conversation for user/agent → agent messages.
		// If the CLI already resolved a conversation_id (S4 conversation references),
		// use it directly instead of re-resolving.
		var convResult *messaging.ConversationResult
		// assertedConvRow holds the *store.Conversation row looked up below
		// when the caller supplied an authorized conversation_id (design
		// auto-offload-large-dm §4.3, r4 #6). The offload check after
		// dispatch-text rendering reuses this row instead of a second
		// lookup; for every other conversation source (ConversationRef, the
		// derived path, or none held) it stays nil and the offload check
		// falls back to GetConversation(storeMsg.ConversationID) itself,
		// only when the body actually qualifies.
		var assertedConvRow *store.Conversation
		// groupConvIsExistingReference is true only when the group
		// conversation came from the caller referencing an
		// already-existing conversation by ID (looked up and checked below,
		// never minted). The other branch derives a conversation key from
		// free-text thread_id and creates the conversation on demand if it
		// doesn't exist yet, which means its external_ref embeds whatever
		// text the caller chose to send — not a property that can identify
		// a conversation the mentioned agent already belongs to. Only the
		// looked-up case is used to key a mention row's thread identity.
		groupConvIsExistingReference := false
		// threadPostSender is the agent sender's record, read once when it
		// posts by thread key, for the message mode checks below.
		var threadPostSender *store.Agent
		if structuredMsg.ConversationID != "" {
			// DEF-49 SECURITY: authorize the caller-supplied conversation_id
			// against the authenticated sender before honouring it.
			// The else branch below derives the conversation key from the
			// authenticated context (B5); this branch must verify the caller's
			// assertion is consistent with that identity.
			authKind, authID := authenticatedSender(ctx)
			if authKind == "" || authID == "" {
				writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized,
					"authenticated identity required for caller-supplied conversation_id", nil)
				return
			}

			conv, convErr := s.store.GetConversation(ctx, structuredMsg.ConversationID)
			if convErr != nil {
				if errors.Is(convErr, store.ErrNotFound) {
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
						"caller-supplied conversation_id does not exist", nil)
					return
				}
				s.messageLog.Error("DEF-49: GetConversation failed for caller-supplied conversation_id",
					"conversation_id", structuredMsg.ConversationID,
					"error", convErr,
				)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"conversation lookup failed", nil)
				return
			}
			if conv == nil {
				// Defensive: GetConversation should not return (nil, nil),
				// but if it does, fail closed.
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					"caller-supplied conversation_id does not exist", nil)
				return
			}
			assertedConvRow = conv

			// Authority differs by conversation kind. Direct conversations
			// have ProjectID == nil (global), so project scoping cannot be
			// the universal check. The DM key IS the ACL for direct rows.
			//
			// `agent` is the recipient agent (resolved from the URL path at
			// :668), not the sender. The group case is therefore a containment
			// check — "the conversation belongs to the addressed agent's
			// project" — not a sender-participation check.
			switch conv.Kind {
			case "direct":
				if err := messages.CheckDMParticipantKey(conv.Kind, conv.ExternalRef, authKind, authID); err != nil {
					s.messageLog.Warn("DEF-49: direct conversation authorization failed",
						"conversation_id", conv.ID,
						"auth_kind", authKind,
						"error", err,
					)
					writeConversationIDNotFound(ctx, w, logging.RequestPath(r), "sender is not a participant of the direct conversation", authKind, authID)
					return
				}
			case "group":
				// Deny when either project ID is unset (empty or zero UUID).
				// Two unset IDs comparing equal would authorize a request
				// that has no project context — the same class of bug that
				// isUnsetProjectID (validate.go:136) guards against.
				const zeroUUID = "00000000-0000-0000-0000-000000000000"
				convProjUnset := conv.ProjectID == nil || *conv.ProjectID == "" || *conv.ProjectID == zeroUUID
				agentProjUnset := agent.ProjectID == "" || agent.ProjectID == zeroUUID
				if convProjUnset || agentProjUnset || *conv.ProjectID != agent.ProjectID {
					s.messageLog.Warn("DEF-49: group conversation project mismatch or unset project",
						"conversation_id", conv.ID,
						"conv_project_id", conv.ProjectID,
						"agent_project_id", agent.ProjectID,
					)
					writeConversationIDNotFound(ctx, w, logging.RequestPath(r), "group conversation is not in the recipient agent's project", authKind, authID)
					return
				}
				// The sender must be able to read the group conversation
				// (an agent only within its own project), checked before
				// any participant row is written.
				if !s.senderCanReadGroup(ctx, *conv.ProjectID) {
					writeConversationIDNotFound(ctx, w, logging.RequestPath(r), "sender cannot read the group conversation's project", authKind, authID)
					return
				}

				// An agent sender's message mode applies to group posts
				// (group_message_mode.go). A user sender is unchanged.
				senderMayJoin := true
				if authKind == "agent" {
					decision, ok := s.checkInboundAgentGroupPost(ctx, w, authID, conv.ID)
					if !ok {
						return
					}
					senderMayJoin = decision.MayJoin
				}

				// Auto-register the sender (when its mode allows joining by
				// posting) and the recipient (when the sender may add it) as
				// participants.
				if authKind, authID := authenticatedSender(ctx); authID != "" && senderMayJoin {
					if ensureErr := s.store.EnsureParticipant(ctx, &store.ConversationParticipant{
						ConversationID: structuredMsg.ConversationID,
						PrincipalKind:  authKind,
						PrincipalID:    authID,
						Role:           "member",
					}); ensureErr != nil {
						s.messageLog.Warn("auto-register sender as participant failed (listing gap)",
							"conversation_id", structuredMsg.ConversationID,
							"principal_kind", authKind,
							"principal_id", authID,
							"error", ensureErr)
					}
				}
				// The primary recipient agent is registered post-dispatch by
				// registerGroupPrimary once policy, authz, persistence, and
				// delivery succeed.
				groupConvIsExistingReference = true
			default:
				// Unknown conversation kind — fail closed.
				s.messageLog.Warn("DEF-49: unknown conversation kind, denying",
					"conversation_id", conv.ID,
					"kind", conv.Kind,
				)
				writeConversationIDNotFound(ctx, w, logging.RequestPath(r), "unsupported conversation kind", authKind, authID)
				return
			}

			// Authorization passed — honour the caller's assertion.
			storeMsg.ConversationID = structuredMsg.ConversationID
			convResult = &messaging.ConversationResult{
				ConversationID: structuredMsg.ConversationID,
				ExternalRef:    conv.ExternalRef,
				Kind:           conv.Kind,
				Surface:        conv.Surface,
				DisplayName:    conv.DisplayName,
			}
		} else if phase11ConvResult != nil {
			// Broker-authenticated Phase 11 resolution already resolved or created
			// the project-scoped external thread conversation (new key or read-only
			// legacy_ref/thread_id fallback); persist that conversation_id directly
			// instead of falling through to Phase-5 derivation.
			convResult = phase11ConvResult
			storeMsg.ConversationID = phase11ConvResult.ConversationID
		} else {
			// B5 SECURITY: derive sender identity for the conversation key
			// from the authenticated context, never from the message payload.
			// authenticatedSender is the B5 choke point — the always-override
			// at the top of handleAgentMessage already stamped structuredMsg
			// fields, but using authenticatedSender here makes the invariant
			// locally visible and satisfies the security-marker gate.
			authKind, authID := authenticatedSender(ctx)
			extRef, kind, projID, deriveErr := messaging.DeriveConversationKey(messaging.KeyInputs{
				// TODO(#9690): remove ThreadID: req.ThreadRef once scion-chat-app moves to broker-authenticated inbound.
				ThreadID:      req.ThreadRef,
				ProjectID:     agent.ProjectID,
				SenderKind:    authKind,
				SenderID:      authID,
				RecipientKind: "agent",
				RecipientID:   agent.ID,
			})
			if deriveErr != nil {
				messaging.WriteDenialMetrics.Inc("agent_msg.derive")
				writeError(w, http.StatusConflict, ErrCodeConversationNotResolved,
					"conversation key derivation failed: "+deriveErr.Error(), nil)
				return
			} else {
				// An agent sender's message mode is checked before the
				// thread conversation is resolved, so a refused post writes
				// no row (group_message_mode.go). Every other sender of a
				// thread post was decided by decideKeyedPostSender.
				if kind == "group" {
					if authKind == "agent" {
						sender, ok := s.loadGroupPostSender(ctx, w, authID)
						if !ok {
							return
						}
						threadPostSender = sender
						if !s.precheckThreadGroupPost(ctx, w, sender, agent.ProjectID, extRef, "", "") {
							return
						}
					}
				}
				var keyOpts []messaging.ConversationByKeyOption
				s.mu.RLock()
				wcs := s.webChatStore
				s.mu.RUnlock()
				if wcs != nil {
					keyOpts = append(keyOpts, messaging.WithKeyTopicLookup(wcs))
				}
				// A25.6 F1/F3: register both DM principals as participants so
				// the conversation is discoverable via `conversation list`
				// (this is handleAgentMessage's no-ConversationID branch,
				// covering user->agent and agent->agent 1:1 sends,
				// report-7-gteam-2a cases (a) and (b)). O3 (A25.7): despite
				// the old name for this branch, it is NOT limited to a
				// server-derived key — Case 1 of DeriveConversationKey (a
				// caller-supplied "dm:" ThreadID) is reachable here too. That
				// is safe only because the ownership check above (R2, A25.7)
				// already verified the key names the authenticated sender
				// (by kind AND id) and the target agent before this point.
				keyOpts = append(keyOpts, messaging.WithParticipants(s.store))
				var convErr error
				convResult, convErr = messaging.ResolveOrCreateConversationByKey(ctx, s.store, s.messageLog, extRef, kind, projID, keyOpts...)
				if convErr != nil {
					messaging.WriteDenialMetrics.Inc("agent_msg.resolve")
					s.messageLog.Error("conversation resolution failed", "error", convErr)
					writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
					return
				}
			}
		}
		if convResult != nil && storeMsg.ConversationID == "" {
			storeMsg.ConversationID = convResult.ConversationID
		}
		// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
		// Record reply affinity to the server-registered chat-app spoke (never
		// from client input) so subsequent agent user-DM replies route back to
		// scion-chat-app.
		if req.ThreadRef != "" {
			if user := GetUserIdentityFromContext(ctx); user != nil {
				if gchatCh := s.registeredGChatSpokeChannel(); gchatCh != "" {
					s.mu.RLock()
					wcsAff := s.webChatStore
					s.mu.RUnlock()
					if wcsAff != nil {
						if err := wcsAff.RecordChannel(ctx, user.ID(), agent.ProjectID, agent.ID, gchatCh, storeMsg.CreatedAt); err != nil {
							s.messageLog.Warn("Failed to record chat-app reply affinity",
								"user_id", user.ID(), "agent_id", agent.ID, "channel", gchatCh, "error", err)
						}
					}
				}
			}
		}
		messaging.RecordStep(ctx, "conversation_resolved")
		if convResult != nil {
			if err := messaging.ValidateAttributed(storeMsg.ConversationID); err != nil {
				messaging.WriteDenialMetrics.Inc("agent_msg.validate")
				writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, err.Error(), nil)
				return
			}
		}
		// A thread conversation is a group conversation: an agent
		// sender's message mode applies (group_message_mode.go). Posting
		// by thread key never registers the sender. The caller-supplied
		// conversation_id branch above already decided this.
		if convResult != nil && convResult.Kind == "group" && !groupConvIsExistingReference {
			if threadPostSender != nil {
				if _, ok := s.checkAgentGroupPost(ctx, w, threadPostSender, convResult.ConversationID); !ok {
					return
				}
			} else if authKind, authID := authenticatedSender(ctx); authKind == "agent" {
				// Defensive fallback: the pre-check above sets
				// threadPostSender for every agent thread post.
				if _, ok := s.checkInboundAgentGroupPost(ctx, w, authID, convResult.ConversationID); !ok {
					return
				}
			}
		}
		if convResult != nil && convResult.Kind == "group" {
			groupConversationID = convResult.ConversationID
			if groupConvIsExistingReference {
				mentionParticipantGroupID = convResult.ConversationID
			}
		}
		// Always log divergence — even when convResult is nil, that is a divergence signal.
		oldRouting := messaging.OldRoutingFromMessage(structuredMsg.SenderID, agent.ID, req.ThreadRef)
		convID := ""
		actualRef := ""
		if convResult != nil {
			convID = convResult.ConversationID
			actualRef = convResult.ExternalRef
		}
		// DEF-49: lookupFailed was removed — both lookup-failure cases now
		// deny before reaching this point, so the "conv-lookup-failed"
		// divergence entry is unreachable dead code. Removed per AC-D-7.
		match, reason := messaging.ComputeDivergenceMatch(oldRouting, actualRef, convID)
		messaging.LogDivergence(s.messageLog, messaging.DivergenceEntry{
			MessageID:  storeMsg.ID,
			OldRouting: oldRouting,
			NewRouting: messaging.NewRoutingStr(convID),
			Match:      match,
			Reason:     reason,
		})
		messaging.RecordStep(ctx, "divergence_logged")
		// Propagate GroupID from metadata so CLI-originated group[] messages
		// preserve correlation in the store.
		groupID := ""
		if structuredMsg.Metadata != nil {
			if gid, ok := structuredMsg.Metadata["group_id"]; ok {
				storeMsg.GroupID = gid
				groupID = gid
			}
		}

		// Validate optional reply_to_message_id against the resolved
		// conversation before any persistence or dispatch.
		if replyToMessageID != "" {
			if !validateConversationReplyTo(ctx, s.store, w, storeMsg.ConversationID, replyToMessageID) {
				return
			}
			storeMsg.ReplyToMessageID = replyToMessageID
		}

		// ── Agent DM fork (#1688) ────────────────────────────────────────
		// When the sender is an agent, delegate to the shared ExecuteAgentDM
		// operation. This consolidates rate limiting, authorization,
		// persistence, dispatch, and observer publication into one code path
		// shared with the outbound handler.
		if senderAgentIdent := GetAgentIdentityFromContext(ctx); senderAgentIdent != nil {
			senderAgentRec, senderErr := s.store.GetAgent(ctx, senderAgentIdent.ID())
			if senderErr != nil {
				s.messageLog.Error("agent DM: sender agent lookup failed",
					"sender_id", senderAgentIdent.ID(), "error", senderErr)
				writeErrorFromErr(w, senderErr, "")
				return
			}

			var groupConv *messaging.ConversationResult
			if convResult != nil && convResult.Kind == "group" {
				groupConv = convResult
			}
			dmResult, dmErr := s.ExecuteAgentDM(ctx, &AgentDMInput{
				SenderAgent:      senderAgentRec,
				SenderIdentity:   senderAgentIdent,
				TargetAgent:      agent,
				Msg:              plainMessage,
				Type:             structuredMsg.Type,
				Plain:            structuredMsg.Plain,
				Urgent:           structuredMsg.Urgent,
				Interrupt:        req.Interrupt,
				Attachments:      structuredMsg.Attachments,
				AttachRefs:       attachRefs,
				Metadata:         structuredMsg.Metadata,
				ConversationID:   storeMsg.ConversationID,
				ConvResult:       convResult,
				Asserted:         structuredMsg.ConversationID != "" && storeMsg.ConversationID == structuredMsg.ConversationID,
				Channel:          structuredMsg.Channel,
				ThreadID:         req.ThreadRef,
				ProjectID:        agent.ProjectID,
				GroupID:          groupID,
				ReplyToMessageID: replyToMessageID,
				Wake:             req.Wake,
				BeforeWake:       func() { s.extendWriteDeadlineForDMWake(ctx, w) },
				// Written once ExecuteAgentDM's admission and phase checks pass.
				OnAdmitted:                func() { logReceivedForDelivery(storeMsg.ConversationID) },
				RecordLogged:              true,
				mentionExplicit:           req.Mentions,
				mentionParentConv:         groupConv,
				mentionParentConvVerified: groupConvIsExistingReference,
			})
			if dmErr != nil {
				WriteAgentDMError(w, dmErr)
				return
			}
			defer dmResult.copyAdmission.Close()
			messaging.RecordStep(ctx, "agent_dm_executed")

			// Review round 2 finding #2 (see registerGroupPrimary): the
			// primary recipient `agent` was dispatched above via
			// ExecuteAgentDM and must be registered on a group
			// conversation — this is the agent-sender path.
			if s.registerGroupPrimary(ctx, groupConversationID, agent) {
				dmResult.copyAdmission.RecordAcknowledgedRegistration(agent.ID)
			}

			// Post-delivery adapter concerns: notification subscription
			// and mention processing stay outside the core operation.
			if req.Notify {
				var notifySubscriberType, notifySubscriberID, createdBy string
				createdBy = senderAgentIdent.ID()
				notifySubscriberType = store.SubscriberTypeAgent
				notifySubscriberID = senderAgentRec.Slug
				s.createNotifySubscription(ctx, agent.ID, agent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
			}

			// Agent-authored @mention fan-out: consumes the single pre-resolved
			// mention plan and derived admission from ExecuteAgentDM without
			// re-resolving (Contract §6).
			mentionResults := s.deliverResolvedAgentMentions(ctx, agentMentionFanoutInput{
				Sender:                  senderAgentRec,
				SenderIdent:             senderAgentIdent,
				Primary:                 agent,
				Msg:                     plainMessage,
				Type:                    structuredMsg.Type,
				Explicit:                req.Mentions,
				ParentConv:              groupConv,
				ParentConvVerified:      groupConvIsExistingReference,
				ParentMessageID:         dmResult.MessageID,
				ReplyToMessageID:        replyToMessageID,
				PrimaryPersisted:        groupConv != nil && storeMsg.ConversationID != "" && storeMsg.ConversationID == groupConv.ConversationID && dmResult.MessageID != "",
				ParentAttachments:       dmResult.BoundAttachments,
				ParentInlineAttachments: structuredMsg.Attachments,
				Channel:                 structuredMsg.Channel,
				CopyAdmission:           dmResult.copyAdmission,
			}, dmResult.copyPlan)

			// Use "dispatched" for accepted, "ambiguous" for ambiguous (#1689),
			// "deferred" while the recipient is mid-migration (design
			// agent-reincarnate §3.7). API wording does not promise harness
			// consumption (AC-1).
			deliveryStatus := "dispatched"
			httpStatus := http.StatusOK
			var deferredNote string
			switch dmResult.Outcome {
			case AgentDMAmbiguous:
				deliveryStatus = "ambiguous"
				httpStatus = http.StatusAccepted
			case AgentDMDeferred:
				deliveryStatus = "deferred"
				httpStatus = http.StatusAccepted
				deferredNote = s.deferredReason(agent)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(httpStatus)
			_ = json.NewEncoder(w).Encode(MessageDeliveryResponse{
				MessageID:      dmResult.MessageID,
				Status:         deliveryStatus,
				Held:           dmResult.Held,
				Agent:          agent.Slug,
				AgentPhase:     agent.Phase,
				MentionResults: mentionResults,
				Deferred:       deferredNote,
				ConversationID: dmResult.ConversationID,
				// ptone/scion#3667: attachments the hub could not record.
				AttachmentWarnings: dmResult.AttachmentWarnings,
				ArtifactWarning:    dmResult.ArtifactWarning,
			})
			return
		}

		// Refuse before persisting if the hub began shutting down while the
		// request was in flight (auth, conversation resolution, wake), so the
		// caller gets a retryable 503 with no persisted row instead of
		// persisting a row that dispatchShutdownGate would reject.
		if s.ShuttingDown() {
			writeShuttingDown(w)
			return
		}

		logReceivedForDelivery(storeMsg.ConversationID)

		// #2257 P1 (design auto-offload-large-dm §4.2 item 1): strip
		// hub-reserved offload metadata keys before persist/render/dispatch,
		// so a client cannot spoof body_offloaded/body_chars/body_sha256.
		// admitMessageArtifacts performs that strip, then re-adds only the
		// artifact references the sender can read under its own request
		// credential (ptone/scion#3222).
		var artifactRefs, recordedRefs []artifacts.MessageRef
		structuredMsg.Metadata, artifactRefs, artifactWarning = s.admitMessageArtifacts(ctx, structuredMsg.Metadata,
			directAgentRecipient(agent, groupID))
		structuredMsg.ArtifactRefsAdmitted = len(artifactRefs) > 0
		// A project visitor's message carries the hub-set visitor sender
		// metadata (the strip above removed any client value), so the
		// envelope rendered below tells the agent that a project visitor
		// sent it.
		structuredMsg.Metadata = stampVisitorSender(structuredMsg.Metadata, GetIdentityFromContext(ctx))
		// A human sender's time zone (pinned profile zone or validated client zone)
		// travels with the message.
		structuredMsg.Metadata = s.stampSenderTimezone(ctx, structuredMsg.Metadata, structuredMsg.Sender, structuredMsg.SenderID, req.ClientTimezone)

		if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
			s.messageLog.Error("Failed to persist message", "error", err)
			if delegatedSender {
				// As for the agent's own send (ExecuteAgentDM, AC-3), a
				// delegated send that could not be stored is not dispatched.
				WriteAgentDMError(w, persistFailedDMError())
				return
			}
		} else {
			persistedMsgID = storeMsg.ID
			persistedConversationID = storeMsg.ConversationID
			s.recordMessageRecipient(ctx, storeMsg.ID, agent.ID, "direct")
			if storeMsg.ConversationID != "" && storeMsg.ConversationSeq > 0 {
				persistedCursor = string(eventfeed.EncodeCursor(storeMsg.ConversationID, storeMsg.ConversationSeq))
			}
			if delegatedSender {
				s.recordAdmittedH2PolicyDecisions(ctx, &delegatedPolicyRes, persistedMsgID)
			}
			recordedRefs = s.recordMessageArtifacts(ctx, storeMsg.ID, artifactRefs)
			// Attachments stored as artifacts the user named are bound to the
			// stored message and delivered into the agent's home
			// (ptone/scion#4596). An unpersisted message binds nothing.
			if user := GetUserIdentityFromContext(ctx); user != nil {
				if len(attachRefs) > 0 {
					boundUserAttachments, userAttachWarnings = s.bindChatAttachments(ctx, artifacts.PrincipalKindUser, user.ID(), storeMsg.ID,
						s.bindProject(ctx, storeMsg, attachRefs), attachRefs)
					structuredMsg.AttachmentDeliveries = attachmentDeliveries(storeMsg.ID, boundUserAttachments)
				}
				// Emit direct user->agent DM trigger event on the CLI/API path with the
				// same emitter gates as web chat. In the rulefacts delivery.surface enum,
				// "web_chat" means native human-sent chat irrespective of client;
				// origin="user" carries the trust classification.
				if !delegatedSender && convResult != nil && mapHubConversationKind(convResult.Kind) == "direct" && agent.ProjectID != "" && storeMsg.ConversationID != "" {
					s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
						ProjectID:       agent.ProjectID,
						ConversationID:  storeMsg.ConversationID,
						MessageID:       storeMsg.ID,
						CreatedAt:       storeMsg.CreatedAt,
						MessageType:     storeMsg.Type,
						Body:            storeMsg.Msg,
						Urgent:          structuredMsg.Urgent,
						AttachmentCount: len(attachRefs),
						ArtifactCount:   len(recordedRefs),
						SenderKind:      "user",
						SenderID:        user.ID(),
						SenderSlug:      user.Email(),
						SenderName:      user.DisplayName(),
						SenderProjectID: agent.ProjectID,
						RecipientKind:   "agent",
						RecipientID:     agent.ID,
						RecipientAgent:  agent,
						DeliverySurface: "web_chat",
						DeliveryVia:     "explicit",
					})
				}
			}
		}
		messaging.RecordStep(ctx, "message_persisted")
		// B11/B13: only publish when persistence succeeded — publishing an
		// unpersisted message is not legal.
		if persistedMsgID != "" {
			if storeMsg.ReplyToMessageID != "" {
				s.mu.RLock()
				replyWcs := s.webChatStore
				s.mu.RUnlock()
				if replyWcs != nil {
					if err := replyWcs.SetMessageReplyTo(ctx, storeMsg.ID, storeMsg.ReplyToMessageID); err != nil {
						s.messageLog.Error("agent message: failed to store reply_to_id",
							"message_id", storeMsg.ID, "reply_to_id", storeMsg.ReplyToMessageID, "error", err)
					}
				}
			}
			// Publish SSE event so connected browser clients can update the
			// per-agent conversation view in real time — mirrors the agent→user
			// publish path in handleAgentOutboundMessage.
			var chatOpts []ChatEventOption
			if convResult != nil && convResult.Kind != "" {
				chatOpts = append(chatOpts, WithChatConversationKind(convResult.Kind))
			}
			s.events.PublishUserMessage(ctx, storeMsg, boundUserAttachments, recordedRefs, chatOpts...)
			messaging.RecordStep(ctx, "sse_published")
		}

		// Render the delivery envelope from the persisted row and
		// conversation result.
		// The attachments delivered with this message are planned for the
		// agent once, before any render (ptone/scion#4596).
		s.applyAttachmentPlan(ctx, agent, structuredMsg)
		firstDelivery := false
		if persistedMsgID != "" {
			firstDelivery = isFirstDeliveryForAgent(ctx, s.store, agent, storeMsg.ID)
			structuredMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
				MessageID:     storeMsg.ID,
				ConvResult:    convResult,
				Msg:           structuredMsg,
				CreatedAt:     storeMsg.CreatedAt,
				ReplyToID:     storeMsg.ReplyToMessageID,
				Plan:          structuredMsg.AttachmentPlan,
				FirstDelivery: firstDelivery,
			})
		}

		// #2257 (design auto-offload-large-dm §4.4): offload an
		// over-threshold body onto the DISPATCHED copy. The persisted row
		// and the DeliveryText rendered just above keep the full body.
		// persistedMsgID == "" (CreateMessage failed) means Qualifies'
		// MessageID guard never offloads — the body is delivered inline, as
		// today.
		pol := s.offloadPolicy()
		if messaging.Qualifies(storeMsg.Msg, structuredMsg.Plain, pol) {
			convRow := assertedConvRow
			if convRow == nil && storeMsg.ConversationID != "" {
				convRow, _ = s.store.GetConversation(ctx, storeMsg.ConversationID)
			}
			canRead := convRow != nil && s.recipientCanReadConversation(ctx, convRow, agent)

			deliverMsg, off := messaging.OffloadForDelivery(messaging.OffloadInput{
				Msg:                  structuredMsg,
				PersistedBody:        storeMsg.Msg,
				MessageID:            persistedMsgID,
				ConversationID:       storeMsg.ConversationID,
				RecipientCanReadConv: canRead,
				FetchByID:            false, // P1/P2: literal false (design §8.1, §10 P1/P2).
			}, pol)
			if off.Offloaded {
				deliverMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
					MessageID:     storeMsg.ID,
					ConvResult:    convResult,
					Msg:           deliverMsg,
					CreatedAt:     storeMsg.CreatedAt,
					ReplyToID:     storeMsg.ReplyToMessageID,
					Plan:          deliverMsg.AttachmentPlan,
					FirstDelivery: firstDelivery,
				})
				dispatchMsg = deliverMsg
			}
		}
	}

	// Migration gate (design agent-reincarnate §3.7, Amendment A25 2a.2/R2
	// p2a-r1 review): the recipient is mid-`scion reincarnate` and
	// persistence itself failed above — the message is neither saved nor
	// dispatched, so the sender must NOT be told it is safe on catch-up.
	// This must be checked before any dispatch attempt below.
	if deferDelivery && persistedMsgID == "" {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to persist message; agent is reincarnating, retry", nil)
		return
	}

	// deliveryStatus is set by whichever dispatch branch below runs; unused
	// (left "") when reincarnating, since that response always says "deferred".
	var deliveryStatus string

	// Migration gate (design agent-reincarnate §3.7, Amendment A25 2a.2):
	// skip the actual dispatch attempt while the recipient is mid-`scion
	// reincarnate` — the message is already persisted above (visible in
	// conversation history for the new generation's catch-up). R1 (p2a-r1
	// review): post-delivery adapter work (notify subscription, @mention
	// fan-out) below is NOT gated by `reincarnating` — a mentioned agent is
	// a different, very likely non-migrating recipient, and the sender's
	// notify subscription is independent of whether this specific message
	// reached the migrating primary. Gating them here silently dropped both
	// with no way for the sender to tell.
	var heldDelivery bool
	if !deferDelivery {
		// Managed agent path: deliver message directly via backend, bypass broker.
		if isManagedAgentRuntime(agent.Runtime) {
			if err := s.managedAgentMessage(ctx, agent, plainMessage, req.Interrupt); err != nil {
				if persistedMsgID != "" {
					if markErr := s.markFailed(ctx, persistedMsgID, err.Error()); markErr != nil {
						s.messageLog.Error("Failed to mark message as failed", "id", persistedMsgID, "error", markErr)
					}
				}
				RuntimeError(w, "Failed to send message to managed agent: "+err.Error())
				return
			}

			preDeliveryActivity := agent.Activity
			agent.Phase = string(state.PhaseRunning)
			agent.Activity = "working"
			var statusResult store.AgentStatusResult
			_ = s.store.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{
				Phase:    agent.Phase,
				Activity: agent.Activity,
				Result:   &statusResult,
			})
			priorActivity := statusResult.PriorActivity
			if priorActivity == "" {
				priorActivity = preDeliveryActivity
			}
			// Publish from a re-read: a delete that claimed the row meanwhile
			// must not be painted over (design ptone/scion#2483 note F).
			s.publishAgentStatusFresh(ctx, agent, priorActivity)

			// B11/B13: reflect persistence failure in the response status.
			// The request still succeeds (dispatch worked), but the caller
			// should know the message was not persisted.
			deliveryStatus = "delivered"
			if persistedMsgID == "" {
				deliveryStatus = "delivered_not_persisted"
			}
		} else {
			// If a dispatcher is available, dispatch the message to the runtime broker.
			// When holdSuspended or holdStarting is true, the message is durably queued
			// in the store for resume/readiness redrive without needing an active broker
			// dispatcher or assigned runtime broker.
			dispatcher := s.GetDispatcher()
			if !holdSuspended && !holdStarting {
				if dispatcher == nil {
					ServiceNotReady(w, "Message dispatch is not available yet — the server may still be starting up")
					return
				}
				if agent.RuntimeBrokerID == "" {
					ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
					return
				}
			}

			// Synchronous delivery with 30s retry deadline for transient broker failures.
			// ptone/scion#1839: carry the persisted message ID so a broker
			// that accepts (buffers) the message and later fails to flush it
			// can report the failure back against this row, as the
			// agent-to-agent (ExecuteAgentDM) and web chat paths do.
			dispatchCtx := ctx
			if persistedMsgID != "" {
				dispatchCtx = withDispatchMessageID(ctx, persistedMsgID)
				// The request was admitted before shutdown and its row is
				// already persisted; allow this in-flight dispatch to finish
				// during HTTP drain rather than failing at dispatchShutdownGate.
				dispatchCtx = withShutdownDrainDispatch(dispatchCtx)
			} else if s.ShuttingDown() {
				writeShuttingDown(w)
				return
			}
			retryCtx, retryCancel := context.WithTimeout(dispatchCtx, 30*time.Second)
			defer retryCancel()

			var retryOpts []dispatchRetryOption
			retryOpts = append(retryOpts, withSyncAutoWakeHook(func(_ context.Context, target *store.Agent) (context.Context, context.CancelFunc, error) {
				s.extendWriteDeadlineForDMWake(ctx, w)
				wctx, wcancel := dispatchContext(ctx, scheduledWakeBudget)
				defer wcancel()
				wctx = withWakeResumeCause(wctx, WakeResumeCause{
					MessageID: persistedMsgID,
					Sender:    wakeSenderLabel(GetIdentityFromContext(ctx)),
				})
				endWakeDelivery := s.beginWakeDelivery(target.ID)
				if err := s.syncWakeForDM(wctx, target, req.Wake, GetIdentityFromContext(ctx)); err != nil {
					if errors.Is(err, errWakeStillInitializing) {
						if persistedMsgID != "" {
							holdCtx, holdCancel := dispatchContext(dispatchCtx, 30*time.Second)
							heldAfterWake, holdErr := s.holdMessageAwaitingReady(holdCtx, target, persistedMsgID, nil)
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
				newCtx, newCancel := dispatchContext(dispatchCtx, 30*time.Second)
				if err := s.refreshHoldLaunchAfterWake(newCtx, target, persistedMsgID, nil); err != nil {
					newCancel()
					endWakeDelivery()
					return nil, nil, err
				}
				return newCtx, func() {
					newCancel()
					endWakeDelivery()
				}, nil
			}))

			var dispatchErr error
			if holdSuspended && persistedMsgID != "" {
				heldDelivery, dispatchErr = s.holdMessageAwaitingResume(retryCtx, agent, persistedMsgID, nil)
			} else if (wakeStillInitializing || holdStarting) && persistedMsgID != "" {
				heldDelivery, dispatchErr = s.holdMessageAwaitingReady(retryCtx, agent, persistedMsgID, nil)
			}
			if !heldDelivery && dispatchErr == nil {
				if dispatcher == nil {
					ServiceNotReady(w, "Message dispatch is not available yet — the server may still be starting up")
					return
				}
				if agent.RuntimeBrokerID == "" {
					ServiceNotReady(w, "Agent has no runtime broker assigned — the server may still be starting up")
					return
				}
				heldDelivery, dispatchErr = s.holdOrDispatch(retryCtx, agent, persistedMsgID, nil, func() error {
					return dispatchWithBrokerRetry(retryCtx, s.deliveryMarker(), nil, dispatcher, agent, dispatchMsg.Msg, req.Interrupt, dispatchMsg, retryOpts...)
				})
			}
			if dispatchErr != nil && !holdSuspended && !userWake && persistedMsgID != "" {
				var raceIdleErr *errAgentIdleSuspending
				if isBrokerAgentNotFound(dispatchErr) || errors.As(dispatchErr, &raceIdleErr) {
					if fresh, gerr := s.store.GetAgent(retryCtx, agent.ID); gerr == nil && fresh != nil &&
						!s.shouldQueueAutoWake(fresh) && s.canQueueForSuspendedAgent(retryCtx, fresh) {
						heldRace, holdErr := s.holdMessageAwaitingResume(retryCtx, fresh, persistedMsgID, nil)
						if holdErr != nil {
							dispatchErr = holdErr
						} else if heldRace {
							heldDelivery = true
							dispatchErr = nil
						}
					}
				}
			}
			if err := dispatchErr; err != nil {
				if isHoldQueueLimitErr(err) {
					qErr := s.agentMessageQueueFullError(agent, err)
					if persistedMsgID != "" {
						if markErr := s.markFailed(ctx, persistedMsgID, qErr.Message); markErr != nil {
							s.messageLog.Error("Failed to mark message as failed", "id", persistedMsgID, "error", markErr)
						}
					}
					WriteAgentDMError(w, qErr)
					return
				}
				var wakeRefused *errAutoWakeRefused
				if errors.As(err, &wakeRefused) && wakeRefused.dmErr != nil {
					if persistedMsgID != "" {
						if markErr := s.markFailed(ctx, persistedMsgID, wakeRefused.dmErr.Message); markErr != nil {
							s.messageLog.Error("Failed to mark message as failed", "id", persistedMsgID, "error", markErr)
						}
					}
					WriteAgentDMError(w, wakeRefused.dmErr)
					return
				}
				var idleErr *errAgentIdleSuspending
				if errors.As(err, &idleErr) {
					dmErr := s.validateAgentDeliverable(idleErr.asSuspendedAgent())
					if dmErr == nil {
						dmErr = &AgentDMError{
							Code:       ErrCodeAgentNotRunning,
							Message:    fmt.Sprintf("Agent %q is suspended.", agent.Slug),
							HTTPStatus: http.StatusConflict,
						}
					}
					if persistedMsgID != "" {
						if markErr := s.markFailed(ctx, persistedMsgID, dmErr.Message); markErr != nil {
							s.messageLog.Error("Failed to mark message as failed", "id", persistedMsgID, "error", markErr)
						}
					}
					WriteAgentDMError(w, dmErr)
					return
				}
				if persistedMsgID != "" {
					if markErr := s.markFailed(ctx, persistedMsgID, err.Error()); markErr != nil {
						s.messageLog.Error("Failed to mark message as failed", "id", persistedMsgID, "error", markErr)
					}
				}
				if errors.Is(err, ErrHubShuttingDown) {
					writeShuttingDownWithMessageID(w, persistedMsgID)
				} else if errors.Is(err, ErrBrokerTimeout) {
					GatewayTimeout(w, "Broker unreachable after 30s deadline")
				} else if isBrokerAgentNotFound(err) {
					// The broker answered that the agent has no running
					// container: a state conflict, not a broker failure.
					writeError(w, http.StatusConflict, ErrCodeAgentNotRunning,
						"Agent has no running container; the message was not delivered", nil)
				} else if writeBrokerRuntimeUnavailable(w, err, agent.Runtime) {
					// Written: the agent's runtime is not available on its
					// broker right now, a retryable 503 (ptone/scion#2748).
					s.messageLog.Warn("Message not delivered: agent's runtime not available on broker",
						"agent_id", agent.ID, "runtime", agent.Runtime)
				} else if req.Wake {
					RuntimeError(w, "Agent resumed successfully but message delivery failed: "+err.Error())
				} else {
					RuntimeError(w, "Failed to send message to runtime broker: "+err.Error())
				}
				return
			}
			messaging.RecordStep(ctx, "broker_dispatched")

			// Publish agent-to-agent messages through the broker so plugin observers
			// (Telegram, broker-log) can see them. ObserverOnly prevents the hub's own
			// subscription from re-dispatching.
			//
			// #1687: For cross-project DMs, strip body and attachment metadata from
			// the observer message so unrelated project members receive no content
			// through the broker publication sink.
			if strings.HasPrefix(structuredMsg.Sender, "agent:") &&
				strings.HasPrefix(structuredMsg.Recipient, "agent:") {
				if bp := s.GetMessageBrokerProxy(); bp != nil {
					observerMsg := *structuredMsg
					observerMsg.ObserverOnly = true
					senderProjectID := senderAgentProjectID(ctx)
					isCrossProjectObs := senderProjectID != "" && senderProjectID != agent.ProjectID
					if isCrossProjectObs {
						sanitizeCrossProjectObserver(&observerMsg)
					}
					if err := bp.PublishMessage(ctx, agent.ProjectID, &observerMsg); err != nil {
						s.messageLog.Error("Failed to publish agent-to-agent observer message",
							"agent_id", agent.ID, "error", err)
					}
				}
			}

			// B11/B13: reflect persistence failure in the response status.
			deliveryStatus = "delivered"
			if persistedMsgID == "" {
				deliveryStatus = "delivered_not_persisted"
			}
		}
	}

	// Create notification subscription if requested. Not gated by
	// `reincarnating` (R1, p2a-r1 review): this subscribes the sender to
	// the AGENT's future status changes, independent of whether this one
	// message was dispatched or deferred.
	if req.Notify {
		var notifySubscriberType, notifySubscriberID, createdBy string
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			createdBy = agentIdent.ID()
			if creatorAgent, err := s.store.GetAgent(ctx, agentIdent.ID()); err == nil {
				notifySubscriberType = store.SubscriberTypeAgent
				notifySubscriberID = creatorAgent.Slug
			}
		} else if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
			createdBy = userIdent.ID()
			notifySubscriberType = store.SubscriberTypeUser
			notifySubscriberID = userIdent.ID()
		}
		s.createNotifySubscription(ctx, agent.ID, agent.ProjectID, notifySubscriberType, notifySubscriberID, createdBy)
	}

	// Review round 2 finding #2 (see registerGroupPrimary): the
	// dispatched path's primary must also be registered on a thread-derived
	// group. Skipped when deferred (R1, p2a-r1 review, accepted as-is):
	// registerGroupPrimary's semantics are "participant = dispatched", and
	// a deferred message was never dispatched to this primary.
	if !deferDelivery {
		s.registerGroupPrimary(ctx, groupConversationID, agent)
	}

	// Process @mentions: validate slugs, fan out mention messages to
	// resolved agents. Not gated by `reincarnating` (R1, p2a-r1 review): a
	// mentioned agent is a different recipient from the primary and is very
	// likely not itself migrating; processMentions (R3, p2a-r1 review)
	// applies its own migration gate per mentioned recipient.
	var mentionResults []messages.MentionResult
	if len(req.Mentions) > 0 && structuredMsg != nil {
		mentionCtx := withClientTimezone(ctx, req.ClientTimezone)
		if persistedMsgID != "" {
			mentionCtx = withMentionParentMessageID(mentionCtx, persistedMsgID)
		}
		mentionResults = s.processMentions(mentionCtx, req.Mentions, agent, structuredMsg, mentionParticipantGroupID, mentionParentAttachments{
			messageID:   persistedMsgID,
			attachments: boundUserAttachments,
		})
	}

	// Every sender learns the conversation its message landed in, so it
	// can reply there. A project visitor also learns its DM key, which the
	// visitor DM read routes take.
	visitorConvKey := visitorDMKey(GetIdentityFromContext(ctx), agent)

	if deferDelivery {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(MessageDeliveryResponse{
			MessageID:          persistedMsgID,
			Status:             "deferred",
			Agent:              agent.Slug,
			AgentPhase:         agent.Phase,
			MentionResults:     mentionResults,
			Deferred:           s.deferredReason(agent),
			AttachmentWarnings: userAttachWarnings,
			ArtifactWarning:    artifactWarning,
			ConversationID:     persistedConversationID,
			Cursor:             persistedCursor,
			ConversationKey:    visitorConvKey,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(MessageDeliveryResponse{
		MessageID:          persistedMsgID,
		Status:             deliveryStatus,
		Held:               heldDelivery,
		Agent:              agent.Slug,
		AgentPhase:         agent.Phase,
		MentionResults:     mentionResults,
		AttachmentWarnings: userAttachWarnings,
		ArtifactWarning:    artifactWarning,
		ConversationID:     persistedConversationID,
		Cursor:             persistedCursor,
		ConversationKey:    visitorConvKey,
	})
}

// MessageDeliveryResponse is the JSON response for a successful agent message delivery.
type MessageDeliveryResponse struct {
	MessageID      string                   `json:"message_id"`
	Status         string                   `json:"status"`
	Held           bool                     `json:"held,omitempty"`
	Agent          string                   `json:"agent"`
	AgentPhase     string                   `json:"agent_phase"`
	MentionResults []messages.MentionResult `json:"mention_results,omitempty"`
	// Deferred is set (design agent-reincarnate §3.7) when Status is
	// "deferred": the recipient is mid-`scion reincarnate`, the message was
	// saved to conversation history, and dispatch was deliberately skipped.
	// The CLI keys on this field to print its deferred notice.
	Deferred string `json:"deferred,omitempty"`
	// AttachmentWarnings lists attachments the hub could not record on this
	// message (ptone/scion#3667). The message was still delivered without
	// them. Omitted when every attachment was recorded.
	AttachmentWarnings []AttachmentWarning `json:"attachment_warnings,omitempty"`
	// ArtifactWarning is set when artifact references the request named
	// were not attached (ptone/scion#3222).
	ArtifactWarning string `json:"artifact_warning,omitempty"`
	// ConversationID is the conversation the message was persisted in, so
	// the sender can reply into it. Omitted only when the message was not
	// recorded in a conversation.
	ConversationID string `json:"conversation_id,omitempty"`
	// Cursor is the opaque eventfeed cursor positioned at this message's
	// conversation_seq, allocated atomically with persistence.
	Cursor string `json:"cursor,omitempty"`
	// ConversationKey is set only for a project visitor sender
	// (ptone/scion#4603): the visitor's DM key with the agent
	// (dm:agent:<agentId>:user:<visitorId>), which the visitor DM read
	// routes take. Omitted for every other sender.
	ConversationKey string `json:"conversation_key,omitempty"`
}

// GroupMessageRecipientResult represents the delivery status for one recipient in a group[] delivery.
type GroupMessageRecipientResult struct {
	Recipient string `json:"recipient"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
}

// GroupMessageResponse is the JSON response for a group[] message delivery.
type GroupMessageResponse struct {
	GroupID   string                        `json:"group_id"`
	Delivered int                           `json:"delivered"`
	Failed    int                           `json:"failed"`
	Results   []GroupMessageRecipientResult `json:"results"`
	// Deferred counts recipients whose message was saved for catch-up but
	// not dispatched because they are mid-`scion reincarnate` (design
	// agent-reincarnate §3.7). F4 (p2a-r2 review): additive field, kept out
	// of Failed so a truthfully deferred recipient is not reported as a
	// failure.
	Deferred int `json:"deferred,omitempty"`
}

// logGroupMemberRecord writes the hub's message record for one group[]
// member (see logMessageRecord for the rule).
func (s *Server) logGroupMemberRecord(projectID, groupID, messageID string, persisted bool, msg *messages.StructuredMessage) {
	attrs := []any{"project_id", projectID, "group_id", groupID}
	if persisted {
		attrs = append(attrs, "message_id", messageID)
	}
	attrs = append(attrs, msg.LogAttrs()...)
	s.recordLog().Info("set message handed to member", attrs...)
}

// handleGroupMessage fans out a structured message to multiple recipients parsed from group[].
func (s *Server) handleGroupMessage(w http.ResponseWriter, r *http.Request, anchorID string, msg *messages.StructuredMessage, plainMessage string, interrupt bool) {
	ctx := r.Context()

	// #2257 P2 (design auto-offload-large-dm §4.2 item 1): strip hub-reserved
	// offload metadata keys before any recipient copy is rendered or
	// dispatched. Every `agentMsg := *msg` copy below aliases msg.Metadata's
	// map, so stripping it once here covers all of them.
	msg.Metadata = messaging.StripReservedMetadata(msg.Metadata)
	// A human sender's time zone (pinned profile zone or validated client zone)
	// travels with every member's copy.
	msg.Metadata = s.stampSenderTimezone(ctx, msg.Metadata, msg.Sender, msg.SenderID, clientTimezoneFromContext(ctx))

	recipients, err := messages.ParseGroupRecipient(msg.Recipient)
	if err != nil {
		ValidationError(w, "invalid group[] recipient: "+err.Error(), nil)
		return
	}

	// Resolve the anchor agent for project context.
	anchorAgent, err := s.store.GetAgent(ctx, anchorID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	projectID := anchorAgent.ProjectID

	// Phase 5 D2: Reject cross-project group/broadcast/plugin forwarding
	// BEFORE any effects. Group messages retain project boundaries — each
	// agent recipient must be in the anchor agent's project.
	for _, recip := range recipients {
		if recip.Kind == messages.RecipientAgent {
			ref, refErr := ParseQualifiedAgentRef(recip.Name)
			if refErr != nil {
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					fmt.Sprintf("malformed agent reference %q: %v", recip.Name, refErr), nil)
				return
			}
			if ref.ProjectSlug != "" {
				// Project-qualified reference in a group context: resolve the
				// slug to a project ID so the boundary check compares the same
				// type (ID vs ID) on both sides. A reference to any project
				// other than the anchor agent's gets the same answer as an
				// unknown project; the reason is logged.
				refProject, refErr := s.store.GetProjectBySlug(ctx, ref.ProjectSlug)
				if refErr != nil || refProject == nil {
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
						fmt.Sprintf("project %q not found", ref.ProjectSlug), nil)
					return
				}
				if boundary := ValidateCrossProjectGroupBoundary(projectID, refProject.ID, "group message"); boundary != nil {
					logReferenceRefused(ctx, logging.RequestPath(r), "group reference names another project: "+boundary.Reason, GetIdentityFromContext(ctx))
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
						fmt.Sprintf("project %q not found", ref.ProjectSlug), nil)
					return
				}
			}
		}
	}

	recipientStrs := make([]string, len(recipients))
	for i, r := range recipients {
		recipientStrs[i] = r.String()
	}
	recipientsSet := messages.FormatGroupRecipients(msg.Sender, recipientStrs)

	if s.ShuttingDown() {
		writeShuttingDown(w)
		return
	}

	groupID := api.NewUUID()
	results := make([]GroupMessageRecipientResult, len(recipients))
	delivered := 0

	dispatcher := s.GetDispatcher()

	// Phase 3 msg-authz: extract sender identity once for per-recipient checks.
	senderIdentity := GetIdentityFromContext(ctx)

	// Note: retries are sequential — large groups with unreachable members
	// may block for up to N × 30s. Future work: parallel dispatch.
	for i, recip := range recipients {
		recipStr := recip.String()

		switch recip.Kind {
		case messages.RecipientAgent:
			agent, err := s.store.GetAgentBySlug(ctx, projectID, api.Slugify(recip.Name))
			if err != nil {
				results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: "agent not found: " + recip.Name}
				continue
			}

			// Phase 3 msg-authz: Check message authorization per group recipient.
			allowed, _, _ := s.authorizeAgentMessage(ctx, senderIdentity, agent, false)
			if !allowed {
				results[i] = GroupMessageRecipientResult{
					Recipient: recipStr,
					Status:    "unauthorized",
					Error:     "message delivery denied",
				}
				continue
			}

			// Migration gate (design agent-reincarnate §3.7, R3 p2a-r1
			// review): a group[] agent recipient is gated the same as any
			// other delivery path — persist as deferred, skip dispatch,
			// report "deferred" rather than dispatching into a stopped or
			// absent container and claiming "delivered".
			recipDeferred := reincarnationInFlight(agent)
			recipDispatchState := store.MessageDispatchDispatched
			if recipDeferred {
				recipDispatchState = store.MessageDispatchDeferred
			}

			// A held member (ptone/scion#3433) is refused, like a direct
			// send (ptone/scion#6859): nothing is stored or dispatched for
			// it, and the other members still get the message. A lookup
			// fault refuses that member. A deferred (reincarnating) member
			// is saved for catch-up instead.
			if !recipDeferred {
				if dmErr := s.heldTargetRefusal(ctx, agent); dmErr != nil {
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: dmErr.Message}
					continue
				}
			}

			// ptone/scion#1839: per-member deliverability gate, mirroring
			// the phase gate on direct sends (handleAgentMessage,
			// ExecuteAgentDM, deliverToAgent). A non-running member cannot
			// receive terminal input; dispatching would leave a
			// "dispatched" row the broker then silently drops. Evaluated
			// before the row is built so it is persisted already failed
			// (one write; the SSE event carries the true state) and stays
			// visible in history. Deferred (reincarnating) members are
			// exempt: they are saved for catch-up instead. A missing
			// dispatcher or runtime broker is known here too, so those rows
			// are also persisted already failed rather than published as
			// "dispatched" and marked failed afterwards. All reasons are
			// hub-generated, so they are safe to return to the caller.
			var gateReason *string
			recipHoldSuspended := false
			recipHoldStarting := false
			if !recipDeferred {
				if s.canQueueForSuspendedAgent(ctx, agent) {
					recipHoldSuspended = true
					recipDispatchState = store.MessageDispatchPending
				} else if canQueueForStartingAgent(ctx, s, agent) {
					recipHoldStarting = true
					recipDispatchState = store.MessageDispatchPending
				} else {
					var reason string
					if gateErr := s.groupMemberDeliverableError(agent); gateErr != nil {
						reason = gateErr.Message
					} else if dispatcher == nil {
						reason = "dispatcher not available"
					} else if agent.RuntimeBrokerID == "" {
						reason = "agent has no runtime broker"
					}
					if reason != "" {
						recipDispatchState = store.MessageDispatchFailed
						gateReason = &reason
					}
				}
			}

			agentMsg := *msg
			agentMsg.Type = messages.TypeGroupSet
			agentMsg.Recipient = "agent:" + agent.Slug
			agentMsg.RecipientID = agent.ID
			agentMsg.Recipients = recipientsSet

			storeMsg := &store.Message{
				ID:            api.NewUUID(),
				ProjectID:     projectID,
				Sender:        agentMsg.Sender,
				SenderID:      agentMsg.SenderID,
				Recipient:     agentMsg.Recipient,
				RecipientID:   agentMsg.RecipientID,
				Msg:           agentMsg.Msg,
				Type:          agentMsg.Type,
				Urgent:        agentMsg.Urgent,
				AgentID:       agent.ID,
				GroupID:       groupID,
				DispatchState: recipDispatchState,
				CreatedAt:     time.Now(),

				DispatchFailureReason: gateReason,
			}
			// Phase 5 dual-write: resolve-or-create conversation for group set message.
			// B5 SECURITY: derive sender from authenticated context, never payload.
			var convResult *messaging.ConversationResult
			if agent.ID != "" {
				if authKind, authID := authenticatedSender(ctx); authID != "" {
					var convErr error
					convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, authKind, authID, "agent", agent.ID)
					if convErr != nil {
						messaging.WriteDenialMetrics.Inc("group.agent_recipient")
						s.messageLog.Error("conversation resolution failed", "error", convErr)
						results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: "conversation resolution failed"}
						continue
					} else {
						storeMsg.ConversationID = convResult.ConversationID
					}
				}
			}
			// Always log divergence — even when convResult is nil, that is a divergence signal.
			oldRouting := messaging.OldRoutingFromMessage(agentMsg.SenderID, agent.ID, "")
			convID := ""
			actualRef := ""
			if convResult != nil {
				convID = convResult.ConversationID
				actualRef = convResult.ExternalRef
			}
			match, reason := messaging.ComputeDivergenceMatch(oldRouting, actualRef, convID)
			messaging.LogDivergence(s.messageLog, messaging.DivergenceEntry{
				MessageID:  storeMsg.ID,
				OldRouting: oldRouting,
				NewRouting: messaging.NewRoutingStr(convID),
				Match:      match,
				Reason:     reason,
			})
			persisted := false
			if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
				s.messageLog.Error("Failed to persist set message", "recipient", recipStr, "error", err)
			} else {
				persisted = true
				s.recordMessageRecipient(ctx, storeMsg.ID, agent.ID, "direct")
				// B11/B13: only publish when persistence succeeded.
				s.events.PublishUserMessage(ctx, storeMsg, nil, nil)
			}
			// The hub's message record for this member, written before the
			// outcome so deferred and failed members keep theirs; the
			// summary line below is a lifecycle entry.
			s.logGroupMemberRecord(projectID, groupID, storeMsg.ID, persisted, &agentMsg)

			// Phase 9e: render the delivery envelope for group[] agent
			// recipients. Gated on persistence success (matching the
			// processMentions pattern, not the looser broadcastDirect one)
			// so unpersisted messages never carry fabricated envelope data.
			// Stamped before dispatch so the agent receives the new format.
			//
			// The observer copy below (`observerMsg := agentMsg`) inherits
			// DeliveryText, which newly exposes the per-recipient DM
			// conversation identity (id, kind, surface, display name) to
			// project-scoped plugin observers. This is acceptable because
			// those observers already receive the message body itself via
			// bp.PublishMessage — conversation metadata discloses strictly
			// less than the content they already hold. Across a group[]
			// fan-out to N agent recipients, observers receive N envelopes,
			// each naming a different DM conversation.
			if persisted {
				agentMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
					MessageID:     storeMsg.ID,
					ConvResult:    convResult,
					Msg:           &agentMsg,
					CreatedAt:     storeMsg.CreatedAt,
					FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, agent, storeMsg.ID),
				})
			}

			// Migration gate: the row is already persisted above as
			// deferred; skip dispatch and report it as such. F1 (p2a-r2
			// review): "deferred" means saved for catch-up — if persistence
			// itself failed above, report failure instead, never deferred.
			if recipDeferred {
				if !persisted {
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed",
						Error: "failed to persist message; agent is reincarnating, retry"}
					continue
				}
				results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "deferred"}
				continue
			}

			// ptone/scion#1839: the row was persisted already failed by the
			// gate above (phase, no dispatcher, or no runtime broker).
			if gateReason != nil {
				results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: *gateReason}
				continue
			}

			// ptone/scion#8363 / #11698: durably queue for suspended or starting group member.
			if recipHoldSuspended || recipHoldStarting {
				if !persisted {
					stateWord := "suspended"
					if recipHoldStarting {
						stateWord = "starting"
					}
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed",
						Error: fmt.Sprintf("failed to persist message; agent is %s, retry", stateWord)}
					continue
				}
				var held bool
				var holdErr error
				if recipHoldSuspended {
					held, holdErr = s.holdMessageAwaitingResume(ctx, agent, storeMsg.ID, storeMsg)
				} else {
					held, holdErr = s.holdMessageAwaitingReady(ctx, agent, storeMsg.ID, storeMsg)
				}
				if holdErr != nil {
					reason := holdErr.Error()
					if isHoldQueueLimitErr(holdErr) {
						reason = s.agentMessageQueueFullError(agent, holdErr).Message
					}
					if markErr := s.markFailed(ctx, storeMsg.ID, reason); markErr != nil {
						s.messageLog.Error("Failed to mark set message as failed", "id", storeMsg.ID, "error", markErr)
					}
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: reason}
					continue
				}
				if held {
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "held"}
					continue
				}
				if dispatcher == nil || agent.RuntimeBrokerID == "" {
					reason := "dispatcher not available"
					if dispatcher != nil {
						reason = "agent has no runtime broker"
					}
					if markErr := s.markFailed(ctx, storeMsg.ID, reason); markErr != nil {
						s.messageLog.Error("Failed to mark set message as failed", "id", storeMsg.ID, "error", markErr)
					}
					results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: reason}
					continue
				}
			}

			// ptone/scion#1839: carry the per-member persisted message ID
			// (RecipientID = agent.ID, Recipient = "agent:<slug>") so a
			// post-acceptance broker failure is reported against this row.
			groupDispatchCtx := ctx
			if persisted {
				groupDispatchCtx = withShutdownDrainDispatch(withDispatchMessageID(ctx, storeMsg.ID))
			}
			retryCtx, retryCancel := context.WithTimeout(groupDispatchCtx, 30*time.Second)
			groupMsgID := ""
			var groupStoreMsg *store.Message
			if persisted {
				groupMsgID = storeMsg.ID
				groupStoreMsg = storeMsg
			}
			if _, err := s.holdOrDispatch(retryCtx, agent, groupMsgID, groupStoreMsg, func() error {
				return dispatchWithBrokerRetry(retryCtx, s.deliveryMarker(), nil, dispatcher, agent, plainMessage, interrupt, &agentMsg)
			}); err != nil {
				retryCancel()
				var idleErr *errAgentIdleSuspending
				// Race recovery (ptone/scion#8363): if the member suspended mid-dispatch,
				// durably queue the persisted row for resume instead of marking it failed.
				if persisted && (isBrokerAgentNotFound(err) || errors.As(err, &idleErr)) {
					if fresh, gerr := s.store.GetAgent(ctx, agent.ID); gerr == nil && fresh != nil &&
						s.canQueueForSuspendedAgent(ctx, fresh) {
						heldRace, holdErr := s.holdMessageAwaitingResume(ctx, fresh, storeMsg.ID, storeMsg)
						if holdErr != nil {
							reason := holdErr.Error()
							if isHoldQueueLimitErr(holdErr) {
								reason = s.agentMessageQueueFullError(fresh, holdErr).Message
							}
							if markErr := s.markFailed(ctx, storeMsg.ID, reason); markErr != nil {
								s.messageLog.Error("Failed to mark set message as failed", "id", storeMsg.ID, "error", markErr)
							}
							results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: reason}
							continue
						}
						if heldRace {
							results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "held"}
							continue
						}
					}
				}
				reason := err.Error()
				if isHoldQueueLimitErr(err) {
					reason = s.agentMessageQueueFullError(agent, err).Message
				} else if errors.As(err, &idleErr) {
					reason = "agent is not running"
					if dmErr := s.groupMemberDeliverableError(idleErr.asSuspendedAgent()); dmErr != nil {
						reason = dmErr.Message
					}
				}
				if persisted {
					if markErr := s.markFailed(ctx, storeMsg.ID, reason); markErr != nil {
						s.messageLog.Error("Failed to mark set message as failed", "id", storeMsg.ID, "error", markErr)
					}
				}
				results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: reason}
				continue
			}
			retryCancel()

			// Publish agent-to-agent messages through the broker for plugin observers.
			if strings.HasPrefix(agentMsg.Sender, "agent:") {
				if bp := s.GetMessageBrokerProxy(); bp != nil {
					observerMsg := agentMsg
					observerMsg.ObserverOnly = true
					if err := bp.PublishMessage(ctx, projectID, &observerMsg); err != nil {
						s.messageLog.Error("Failed to publish group[] observer message",
							"recipient", recipStr, "error", err)
					}
				}
			}

			results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "delivered"}
			delivered++

		case messages.RecipientUser:
			userRecip := "user:" + recip.Name
			userID := ""

			// DEF-126 P2: exact resolution only — UUID or email.
			// Display-name substring matching removed (no uniqueness constraint).
			// OQ-A2: any member that fails to resolve refuses the whole send.
			identifier := recip.Name
			if _, parseErr := uuid.Parse(identifier); parseErr == nil {
				u, lookupErr := s.store.GetUser(ctx, identifier)
				if lookupErr == nil {
					userID = u.ID
					name := u.Email
					if name == "" {
						name = u.ID
					}
					userRecip = "user:" + name
				} else if errors.Is(lookupErr, store.ErrNotFound) {
					writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
						fmt.Sprintf("user:%s is not a valid addressee. No user exists with that ID.", identifier), nil)
					return
				} else {
					s.messageLog.Error("user lookup by ID failed", "identifier", identifier, "error", lookupErr)
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
						"user lookup failed due to an internal error", nil)
					return
				}
			} else if strings.Contains(identifier, "@") {
				u, lookupErr := s.resolveUserByEmail(ctx, identifier)
				if lookupErr == nil {
					userID = u.ID
					name := u.Email
					if name == "" {
						name = u.ID
					}
					userRecip = "user:" + name
				} else if errors.Is(lookupErr, store.ErrNotSingular) {
					writeError(w, http.StatusBadRequest, ErrCodeAddrAmbiguous,
						fmt.Sprintf("user:%s is not a valid addressee. Multiple users match that email; resolve the duplicate before sending.", identifier), nil)
					return
				} else if errors.Is(lookupErr, store.ErrNotFound) {
					writeError(w, http.StatusBadRequest, ErrCodeAddrUnknown,
						fmt.Sprintf("user:%s is not a valid addressee. No user exists with that email.", identifier), nil)
					return
				} else {
					s.messageLog.Error("user lookup by email failed", "identifier", identifier, "error", lookupErr)
					writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
						"user lookup failed due to an internal error", nil)
					return
				}
			} else {
				writeError(w, http.StatusBadRequest, ErrCodeAddrMalformed,
					fmt.Sprintf("user:%s is not a valid addressee. Address a user by exact email (user:name@example.com) or by id. Names are not unique and cannot be resolved.", identifier), nil)
				return
			}

			userMsg := *msg
			userMsg.Type = messages.TypeGroupSet
			userMsg.Recipient = userRecip
			userMsg.RecipientID = userID
			userMsg.Recipients = recipientsSet

			storeMsg := &store.Message{
				ID:          api.NewUUID(),
				ProjectID:   projectID,
				Sender:      userMsg.Sender,
				SenderID:    userMsg.SenderID,
				Recipient:   userMsg.Recipient,
				RecipientID: userMsg.RecipientID,
				Msg:         userMsg.Msg,
				Type:        userMsg.Type,
				Urgent:      userMsg.Urgent,
				AgentID:     anchorAgent.ID,
				GroupID:     groupID,
				// This persist *is* the delivery; Ent defaults
				// dispatch_state to "pending" if left unset (nc-promote-busy).
				DispatchState: store.MessageDispatchDispatched,
				CreatedAt:     time.Now(),
			}
			// Phase 5 dual-write: resolve-or-create conversation for group set message to user.
			// B5 SECURITY: derive sender from authenticated context, never payload.
			var convResult *messaging.ConversationResult
			if userID != "" {
				if authKind, authID := authenticatedSender(ctx); authID != "" {
					var convErr error
					convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, authKind, authID, "user", userID)
					if convErr != nil {
						messaging.WriteDenialMetrics.Inc("group.user_recipient")
						s.messageLog.Error("conversation resolution failed", "error", convErr)
						results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "failed", Error: "conversation resolution failed"}
						continue
					} else {
						storeMsg.ConversationID = convResult.ConversationID
					}
				}
			}
			// Always log divergence — even when convResult is nil, that is a divergence signal.
			oldRouting := messaging.OldRoutingFromMessage(userMsg.SenderID, userID, "")
			convID := ""
			actualRef := ""
			if convResult != nil {
				convID = convResult.ConversationID
				actualRef = convResult.ExternalRef
			}
			match, reason := messaging.ComputeDivergenceMatch(oldRouting, actualRef, convID)
			messaging.LogDivergence(s.messageLog, messaging.DivergenceEntry{
				MessageID:  storeMsg.ID,
				OldRouting: oldRouting,
				NewRouting: messaging.NewRoutingStr(convID),
				Match:      match,
				Reason:     reason,
			})
			persisted := true
			if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
				persisted = false
				s.messageLog.Error("Failed to persist set message", "recipient", recipStr, "error", err)
			} else {
				// B11/B13: only publish when persistence succeeded.
				s.events.PublishUserMessage(ctx, storeMsg, nil, nil)
			}
			s.logGroupMemberRecord(projectID, groupID, storeMsg.ID, persisted, &userMsg)

			results[i] = GroupMessageRecipientResult{Recipient: recipStr, Status: "delivered"}
			delivered++
		}
	}

	// F4 (p2a-r2 review): count failures explicitly (status "failed" or
	// "unauthorized") instead of "everything that isn't delivered", so a
	// truthfully deferred recipient is never counted as a failure.
	var failedCount, deferredCount int
	for _, r := range results {
		switch r.Status {
		case "failed", "unauthorized":
			failedCount++
		case "deferred":
			deferredCount++
		}
	}

	s.logMessage("set message dispatched",
		logging.AttrLogKind, logging.LogKindEvent,
		logging.AttrSender, msg.Sender,
		logging.AttrRecipient, msg.Recipient,
		"project_id", projectID,
		"group_id", groupID,
		"total", len(recipients),
		"delivered", delivered,
		"failed", failedCount,
		"deferred", deferredCount,
	)

	resp := GroupMessageResponse{
		GroupID:   groupID,
		Delivered: delivered,
		Failed:    failedCount,
		Deferred:  deferredCount,
		Results:   results,
	}
	writeJSON(w, http.StatusOK, resp)
}

// clearInboundClientEvent strips hub-minted trigger envelope markers
// (StructuredMessage.Event and Metadata["system_category"]="trigger") on every
// client-, agent-, and broker-supplied inbound path without prematurely
// stripping artifacts.MessageMetadataKey before admitMessageArtifacts runs.
// Full reserved-key stripping (messaging.StripReservedMetadata) still runs at
// admitMessageArtifacts and every dispatch site.
func clearInboundClientEvent(msg *messages.StructuredMessage) {
	if msg != nil {
		msg.Event = nil
		msg.Metadata = messaging.StripTriggerSystemCategory(msg.Metadata)
	}
}

// defaultInboundStructured fills Version, Timestamp (RFC3339 UTC) and Type
// when a client-supplied structured message omits them (e.g. the web UI
// sends a minimal structured_message), so everything the hub publishes
// carries them (ptone/scion#2100). Client-supplied values are kept, except
// hub-only carriers such as Event which are unconditionally cleared.
func defaultInboundStructured(msg *messages.StructuredMessage) {
	clearInboundClientEvent(msg)
	if msg.Version == 0 {
		msg.Version = messages.Version
	}
	if msg.Timestamp == "" {
		msg.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if msg.Type == "" {
		msg.Type = messages.TypeInstruction
	}
}

// processMentions validates mention slugs against project agents, fans out
// NewMention messages to each valid recipient, and returns per-slug results.
// The primary recipient (the agent the message was sent to) is excluded.
//
// groupConversationID, when non-empty, names a group conversation that the
// dispatched mention recipients should be recorded as participants of
// (design doc §3.3, F2b). Pass "" to skip participant registration (direct
// conversations, no conversation resolved, or a group conversation that was
// not an existing, caller-referenced one). The primary recipient is registered
// separately by handleAgentMessage's callers — either the caller-supplied
// conversation_id case's own pre-dispatch registration, or (for a
// thread-derived group) registerGroupPrimary, called at each dispatch path
// right before it calls this function.
//
// mentionParentAttachments carries the parent message's persisted ID and
// artifact attachments into processMentions so each mention copy can deliver
// them to its target agent and record an addressee row on the parent
// (ptone/scion#6151).
type mentionParentAttachments struct {
	messageID   string
	attachments []AttachmentRef
}

func (s *Server) processMentions(ctx context.Context, mentionSlugs []string, primaryAgent *store.Agent, originalMsg *messages.StructuredMessage, groupConversationID string, parent ...mentionParentAttachments) []messages.MentionResult {
	if len(mentionSlugs) == 0 {
		return nil
	}

	var parentMessageID string
	var parentAttachments []AttachmentRef
	if len(parent) > 0 {
		parentMessageID = parent[0].messageID
		parentAttachments = parent[0].attachments
	}

	// #2257 P2 (design auto-offload-large-dm §4.2 item 1): strip hub-reserved
	// offload metadata keys on originalMsg before any copy is derived from
	// it. messages.NewMention below builds each mention's own fresh
	// metadata map (not copied from originalMsg), so this is currently a
	// defence-in-depth no-op for the mention copies themselves — it is kept
	// here (rather than relying only on the caller's own strip) so this
	// function's behaviour does not depend on caller discipline.
	originalMsg.Metadata = messaging.StripReservedMetadata(originalMsg.Metadata)

	// List every project agent for resolution, walking all pages so a
	// mention of an agent beyond the first page still resolves.
	projectAgents, err := listAllProjectAgents(ctx, s.store, primaryAgent.ProjectID)
	if err != nil {
		// Report every mention as failed rather than dropping them: the
		// caller must be able to tell "lookup failed" from "no such agent".
		s.messageLog.Error("Failed to list project agents for mention resolution",
			"project_id", primaryAgent.ProjectID, "error", err)
		// With no known agents, ResolveMentions applies its usual
		// de-duplication and primary-recipient skip and reports every
		// remaining mention as not_found; drop human mentions before
		// relabeling remaining agent mentions as errors.
		failed := messages.ResolveMentions(mentionSlugs, nil, primaryAgent.Slug)
		failed = s.dropHumanMentionResults(ctx, primaryAgent.ProjectID, groupConversationID, failed, nil)
		for i := range failed {
			failed[i].Status, failed[i].Error = "error", "mention resolution unavailable"
		}
		return failed
	}

	// Build the AgentInfo slice and a slug-to-agent map for dispatch.
	agentInfos := make([]messages.AgentInfo, 0, len(projectAgents))
	agentBySlug := make(map[string]*store.Agent, len(projectAgents))
	for i := range projectAgents {
		a := &projectAgents[i]
		agentInfos = append(agentInfos, messages.AgentInfo{Slug: a.Slug, Name: a.Name})
		agentBySlug[strings.ToLower(a.Slug)] = a
	}

	// Resolve mentions using the shared package, then drop "not_found"
	// entries that actually address a human (project member, active
	// verified conversation participant, or raw email).
	results := messages.ResolveMentions(mentionSlugs, agentInfos, primaryAgent.Slug)
	results = s.dropHumanMentionResults(ctx, primaryAgent.ProjectID, groupConversationID, results, nil)

	// A mention copy carries the text plus the parent's attachments (artifact
	// deliveries and inline paths, ptone/scion#6151). A message with neither
	// text nor attachments would reach the mentioned agents empty, so it is
	// not copied; each resolved mention reports why.
	deliveries := attachmentDeliveries(parentMessageID, parentAttachments)
	hasArtifactDeliveries := parentMessageID != "" && len(deliveries) > 0
	hasInlineAttachments := len(originalMsg.Attachments) > 0
	if originalMsg.Msg == "" && !hasArtifactDeliveries && !hasInlineAttachments {
		for i := range results {
			if results[i].Status == "delivered" {
				results[i].Status, results[i].Error = "error", errMentionCopyNeedsText
			}
		}
		return results
	}

	// Phase 3 msg-authz: extract sender identity once for per-mention checks.
	senderIdentity := GetIdentityFromContext(ctx)

	// Aggregate timeout for all mention dispatches (O1): 30s total to avoid
	// blocking the HTTP response for up to N × 10s in the worst case.
	aggregateCtx, aggregateCancel := context.WithTimeout(ctx, 30*time.Second)
	defer aggregateCancel()

	// Fan out mention messages for each delivered slug.
	for i, r := range results {
		if r.Status != "delivered" {
			continue
		}

		// Check aggregate timeout before starting each dispatch.
		if aggregateCtx.Err() != nil {
			results[i].Status = "timeout"
			results[i].Error = "aggregate mention dispatch timeout exceeded"
			continue
		}

		mentionAgent, ok := agentBySlug[strings.ToLower(r.Slug)]
		if !ok {
			results[i].Status = "error"
			results[i].Error = "agent resolved but not found for dispatch"
			continue
		}

		// Phase 3 msg-authz: Check message authorization per mention recipient.
		mentionAllowed, _, _ := s.authorizeAgentMessage(ctx, senderIdentity, mentionAgent, false)
		if !mentionAllowed {
			results[i].Status = "unauthorized"
			results[i].Error = "message delivery denied"
			continue
		}
		if isShellAgent(mentionAgent) {
			results[i].Status = "skipped"
			results[i].Error = shellAgentNotMessageableError(mentionAgent).Message
			continue
		}

		mentionMsg := messages.NewMention(originalMsg.Sender, "agent:"+r.Slug, originalMsg.Msg, originalMsg.Recipient)
		mentionMsg.SenderID = originalMsg.SenderID
		mentionMsg.RecipientID = mentionAgent.ID
		mentionMsg.Channel = originalMsg.Channel
		if len(originalMsg.Attachments) > 0 {
			mentionMsg.Attachments = append([]string(nil), originalMsg.Attachments...)
		}
		if parentMessageID != "" {
			if mentionMsg.Metadata == nil {
				mentionMsg.Metadata = make(map[string]string)
			}
			mentionMsg.Metadata["mention_of"] = parentMessageID
		}
		// #2257 P2: strip on this copy too (U5(a) row), even though
		// NewMention's own metadata never carries client input today.
		mentionMsg.Metadata = messaging.StripReservedMetadata(mentionMsg.Metadata)
		mentionMsg.Metadata = s.stampSenderTimezone(ctx, mentionMsg.Metadata, mentionMsg.Sender, mentionMsg.SenderID, clientTimezoneFromContext(ctx))

		// Migration gate (design agent-reincarnate §3.7, R3 p2a-r1 review):
		// a mentioned agent is a recipient in its own right, independent of
		// the primary. If IT is mid-`scion reincarnate`, persist the
		// mention as deferred and skip its dispatch, rather than dispatching
		// into a stopped/absent container and reporting "delivered".
		mentionDeferred := reincarnationInFlight(mentionAgent)
		mentionDispatchState := store.MessageDispatchDispatched
		if mentionDeferred {
			mentionDispatchState = store.MessageDispatchDeferred
		}

		// A held mentioned agent (ptone/scion#3433) is refused, like a
		// direct send (ptone/scion#6859): nothing is stored or dispatched
		// for it, and the primary send is unaffected. An agent-send
		// mention of a held agent is kept deferred by ExecuteAgentDM
		// instead (ptone/scion#3433). A lookup fault refuses that mention.
		// A deferred (reincarnating) agent is saved for catch-up instead.
		if !mentionDeferred {
			if dmErr := s.heldTargetRefusal(ctx, mentionAgent); dmErr != nil {
				results[i].Status = "error"
				results[i].Error = dmErr.Message
				continue
			}
		}

		// F3 (p2a-r2 review, A25.2 option (a)): a deferred mention has no
		// conversation by default (Phase 9b, see the comment below) — the
		// preamble tells the new generation "messages ... were saved to
		// your conversations", which would be false for a mention with no
		// conversation to find. Give a deferred mention the sender <->
		// mentioned-agent DM conversation, the same move group[] makes for
		// its agent recipients. This does not disclose the parent
		// conversation (D-1 holds): it is a new/existing DM between the
		// original sender and the mentioned agent, not the primary's
		// conversation. Non-deferred mentions are unchanged.
		//
		// If resolution fails, F1's rule applies: report error, never
		// deferred — a mention we cannot make reachable by catch-up must
		// not claim to be saved for it. No row is persisted for this case,
		// matching every other pre-persist rejection in this loop.
		var mentionConvID string
		if mentionDeferred {
			authKind, authID := authenticatedSender(ctx)
			if authID == "" {
				results[i].Status = "error"
				results[i].Error = "agent is reincarnating and no authenticated sender to link a catch-up conversation"
				continue
			}
			convResult, convErr := messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, authKind, authID, "agent", mentionAgent.ID)
			if convErr != nil {
				s.messageLog.Error("processMentions: failed to resolve DM conversation for deferred mention",
					"slug", r.Slug, "error", convErr)
				results[i].Status = "error"
				results[i].Error = "agent is reincarnating and the catch-up conversation could not be resolved"
				continue
			}
			mentionConvID = convResult.ConversationID
		}

		// The primary's attachments stored as artifacts go with this copy
		// into the mentioned agent's home (ptone/scion#4596, #6151), which is
		// recorded as an addressee of the primary for them: after the
		// per-mention authorization, hold and deferred-conversation checks,
		// and before the copy is planned and dispatched. A deferred copy is
		// never dispatched, so it records nothing.
		mentionAddressee := ""
		if hasArtifactDeliveries && !mentionDeferred {
			mentionAddressee = s.recordAttachmentAddressee(ctx, parentMessageID, mentionAgent.ID, "body-mention")
			mentionMsg.AttachmentDeliveries = deliveries
		}

		// Persist the mention message.
		storeMsg := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      primaryAgent.ProjectID,
			Sender:         mentionMsg.Sender,
			SenderID:       mentionMsg.SenderID,
			Recipient:      mentionMsg.Recipient,
			RecipientID:    mentionMsg.RecipientID,
			Msg:            mentionMsg.Msg,
			Type:           mentionMsg.Type,
			AgentID:        mentionAgent.ID,
			Channel:        mentionMsg.Channel,
			ConversationID: mentionConvID,
			DispatchState:  mentionDispatchState,
			CreatedAt:      time.Now(),
		}
		if mentionMsg.Metadata != nil {
			storeMsg.GroupID = mentionMsg.Metadata["group_id"]
		}
		var persisted bool
		if createErr := s.store.CreateMessage(ctx, storeMsg); createErr != nil {
			s.messageLog.Error("Failed to persist mention message", "slug", r.Slug, "error", createErr)
		} else {
			persisted = true
			if parentMsgID := mentionParentMessageIDFromContext(ctx); parentMsgID != "" {
				s.recordMessageRecipient(ctx, parentMsgID, mentionAgent.ID, "mention")
			}
		}
		// B11/B13: only publish when persistence succeeded.
		if persisted {
			s.events.PublishUserMessage(ctx, storeMsg, parentAttachments, nil)
		}

		// Phase 9b(ii): render the delivery envelope for this mention
		// recipient. The parent conversation IS resolved (convResult is
		// live in the calling handleAgentMessage scope), but it is
		// deliberately NOT propagated here: the mention target is not
		// necessarily a participant in the parent conversation. For a
		// direct conversation, the mention target is by definition not a
		// participant (invariant D-1). Stamping the parent's conversation
		// ID onto a delivery to a non-participant would disclose the
		// identity of a conversation that agent has no access to.
		// The group case (where the target IS a participant) is an open
		// question — it requires a participant check and is out of scope
		// for Phase 9b.
		s.applyAttachmentPlan(ctx, mentionAgent, mentionMsg)
		if persisted {
			mentionMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
				MessageID:     storeMsg.ID,
				ConvResult:    nil,
				Msg:           mentionMsg,
				CreatedAt:     storeMsg.CreatedAt,
				Plan:          mentionMsg.AttachmentPlan,
				FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, mentionAgent, storeMsg.ID),
			})
		}

		// Migration gate: skip dispatch and report the mention as deferred
		// rather than "delivered" — unless persistence itself failed above,
		// in which case F1 (p2a-r2 review) applies: the message is neither
		// saved nor dispatched, so it must be reported as an error, never
		// as deferred (which promises catch-up will find it).
		if mentionDeferred {
			if !persisted {
				results[i].Status = "error"
				results[i].Error = "failed to persist message; agent is reincarnating, retry"
				continue
			}
			results[i].Status = "deferred"
			continue
		}

		// Dispatch to the mentioned agent's runtime.
		dispatcher := s.GetDispatcher()
		if persisted && dispatcher != nil && mentionAgent.RuntimeBrokerID != "" &&
			s.shouldQueueAutoWake(mentionAgent) && !s.agentHeldOrUnknown(ctx, mentionAgent.ID) &&
			s.queueAutoWake(mentionAgent, s.chatSecondaryAutoWakeItemWithLog(storeMsg.ID, mentionAddressee, mentionMsg.Msg, mentionMsg, s.recordLog())) {
			if groupConversationID != "" {
				if joinOK, _ := s.groupAgentJoinAllowed(ctx, senderIdentity, mentionAgent); joinOK {
					ensureGroupParticipantsWithActor(ctx, s, groupConversationID, []*store.Agent{mentionAgent}, senderIdentity, true)
				}
			}
			continue
		}

		// ptone/scion#8363: durably queue for non-auto-waking suspended mention target.
		if !s.shouldQueueAutoWake(mentionAgent) && s.canQueueForSuspendedAgent(ctx, mentionAgent) {
			if !persisted {
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New("failed to persist message; agent is suspended, retry"))
				results[i].Status = "error"
				results[i].Error = "failed to persist message; agent is suspended, retry"
				continue
			}
			held, holdErr := s.holdMessageAwaitingResume(ctx, mentionAgent, storeMsg.ID, storeMsg)
			if holdErr != nil {
				errMsg := holdErr.Error()
				if isHoldQueueLimitErr(holdErr) {
					errMsg = s.agentMessageQueueFullError(mentionAgent, holdErr).Message
				}
				if markErr := s.markFailed(ctx, storeMsg.ID, errMsg); markErr != nil {
					s.messageLog.Error("Failed to mark mention message as failed", "id", storeMsg.ID, "error", markErr)
				}
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
				results[i].Status = "error"
				results[i].Error = errMsg
				continue
			}
			if held {
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)
				results[i].Status = "held"
				if groupConversationID != "" {
					if joinOK, _ := s.groupAgentJoinAllowed(ctx, senderIdentity, mentionAgent); joinOK {
						ensureGroupParticipantsWithActor(ctx, s, groupConversationID, []*store.Agent{mentionAgent}, senderIdentity, true)
					}
				}
				continue
			}
		}

		if dispatcher == nil {
			s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New("dispatch not available"))
			results[i].Status = "error"
			results[i].Error = "dispatch not available"
			continue
		}
		if mentionAgent.RuntimeBrokerID == "" {
			s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New("agent has no runtime broker"))
			results[i].Status = "error"
			results[i].Error = "agent has no runtime broker"
			continue
		}

		// Per-dispatch timeout is the lesser of 10s or the remaining aggregate budget.
		// ptone/scion#1839: carry the persisted mention row's ID
		// (RecipientID = mentionAgent.ID) so a post-acceptance broker
		// failure is reported against it.
		mentionDispatchParent := aggregateCtx
		if persisted {
			mentionDispatchParent = withDispatchMessageID(aggregateCtx, storeMsg.ID)
		}
		dispatchCtx, cancel := context.WithTimeout(mentionDispatchParent, 10*time.Second)
		mentionMsgID := ""
		var mentionStorePtr *store.Message
		if persisted {
			mentionMsgID = storeMsg.ID
			mentionStorePtr = storeMsg
		}
		if _, dispatchErr := s.holdOrDispatch(dispatchCtx, mentionAgent, mentionMsgID, mentionStorePtr, func() error {
			return dispatchWithBrokerRetry(dispatchCtx, s.deliveryMarker(), s.recordLog(), dispatcher, mentionAgent, mentionMsg.Msg, false, mentionMsg)
		}); dispatchErr != nil {
			cancel()
			var idleErr *errAgentIdleSuspending
			if errors.As(dispatchErr, &idleErr) && persisted &&
				s.shouldQueueAutoWake(mentionAgent) && !s.agentHeldOrUnknown(ctx, mentionAgent.ID) &&
				s.queueAutoWake(mentionAgent, s.chatSecondaryAutoWakeItemWithLog(storeMsg.ID, mentionAddressee, mentionMsg.Msg, mentionMsg, s.recordLog())) {
				if groupConversationID != "" {
					if joinOK, _ := s.groupAgentJoinAllowed(ctx, senderIdentity, mentionAgent); joinOK {
						ensureGroupParticipantsWithActor(ctx, s, groupConversationID, []*store.Agent{mentionAgent}, senderIdentity, true)
					}
				}
				continue
			}
			// Race recovery (ptone/scion#8363): if the target suspended mid-dispatch,
			// durably queue the persisted copy for resume instead of marking it failed.
			if persisted && (isBrokerAgentNotFound(dispatchErr) || errors.As(dispatchErr, &idleErr)) {
				if fresh, gerr := s.store.GetAgent(ctx, mentionAgent.ID); gerr == nil && fresh != nil &&
					!s.shouldQueueAutoWake(fresh) && s.canQueueForSuspendedAgent(ctx, fresh) {
					heldRace, holdErr := s.holdMessageAwaitingResume(ctx, fresh, storeMsg.ID, storeMsg)
					if holdErr != nil {
						errMsg := holdErr.Error()
						if isHoldQueueLimitErr(holdErr) {
							errMsg = s.agentMessageQueueFullError(fresh, holdErr).Message
						}
						if markErr := s.markFailed(ctx, storeMsg.ID, errMsg); markErr != nil {
							s.messageLog.Error("Failed to mark mention message as failed", "id", storeMsg.ID, "error", markErr)
						}
						s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
						results[i].Status = "error"
						results[i].Error = errMsg
						continue
					}
					if heldRace {
						s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)
						results[i].Status = "held"
						if groupConversationID != "" {
							if joinOK, _ := s.groupAgentJoinAllowed(ctx, senderIdentity, mentionAgent); joinOK {
								ensureGroupParticipantsWithActor(ctx, s, groupConversationID, []*store.Agent{mentionAgent}, senderIdentity, true)
							}
						}
						continue
					}
				}
			}
			if isHoldQueueLimitErr(dispatchErr) {
				errMsg := s.agentMessageQueueFullError(mentionAgent, dispatchErr).Message
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
				results[i].Status = "error"
				results[i].Error = errMsg
				if persisted {
					if markErr := s.markFailed(ctx, storeMsg.ID, errMsg); markErr != nil {
						s.messageLog.Error("Failed to mark mention message as failed", "id", storeMsg.ID, "error", markErr)
					}
				}
				continue
			}
			s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, dispatchErr)
			if aggregateCtx.Err() != nil {
				results[i].Status = "timeout"
				results[i].Error = "aggregate mention dispatch timeout exceeded"
			} else {
				results[i].Status = "error"
				results[i].Error = "dispatch failed: " + dispatchErr.Error()
			}
			if persisted {
				if markErr := s.markFailed(ctx, storeMsg.ID, dispatchErr.Error()); markErr != nil {
					s.messageLog.Error("Failed to mark mention message as failed", "id", storeMsg.ID, "error", markErr)
				}
			}
			continue
		}
		cancel()
		s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)

		// F2b (design doc §3.3): the mention target was actually dispatched
		// into a group conversation — record it as a participant. Best
		// effort, never affects the response (AC-12).
		// The sender must be allowed to add the mentioned agent under its
		// message mode (group_message_mode.go).
		if groupConversationID != "" {
			if joinOK, joinReason := s.groupAgentJoinAllowed(ctx, senderIdentity, mentionAgent); joinOK {
				ensureGroupParticipantsWithActor(ctx, s, groupConversationID, []*store.Agent{mentionAgent}, senderIdentity, true)
			} else {
				s.messageLog.Info("mention target not registered as group participant: message mode",
					"conversation_id", groupConversationID, "agent_id", mentionAgent.ID, "reason", joinReason)
			}
		}
	}

	return results
}

// decideKeyedPostSender decides whether the sender of a post with no
// conversation_id may post by the conversation key the request derives
// (messaging.DeriveConversationKey, with the same inputs the conversation
// resolution uses). A direct key is decided by the DM key ownership check.
// For a group (thread) key, a user must be able to read the recipient
// agent's project and post in its chat (decideUserThreadPost, the decision
// of a chat send); an agent goes on, and its message mode decides before
// the thread conversation is resolved (precheckThreadGroupPost); any other
// sender is refused. A key kind with no rule here is refused. A refusal is
// written to w and ok is false.
//
// It runs before every other answer that depends on the recipient, so a
// refused sender cannot tell this agent from an unknown one by the answer.
func (s *Server) decideKeyedPostSender(w http.ResponseWriter, r *http.Request, threadID string, agent *store.Agent) bool {
	ctx := r.Context()
	authKind, authID := authenticatedSender(ctx)
	_, kind, _, err := messaging.DeriveConversationKey(messaging.KeyInputs{
		ThreadID:      threadID,
		ProjectID:     agent.ProjectID,
		SenderKind:    authKind,
		SenderID:      authID,
		RecipientKind: "agent",
		RecipientID:   agent.ID,
	})
	if err != nil {
		// A thread key fails derivation when the recipient agent has no
		// project (DeriveErrThreadNoProject). That is defended here, and
		// unreachable through the ent store, where project_id is a
		// required edge of the agent schema. Such a thread post is refused
		// for every sender kind, without evaluating the empty project. Any
		// other failure is a direct key (the sender and recipient pair),
		// which is not a post into a project's conversation and is refused
		// during conversation resolution.
		if threadID != "" && !strings.HasPrefix(threadID, "dm:") {
			s.refuseKeyedPostAsNotFound(w, r, agent.ProjectID, "thread post: conversation key not derived")
			return false
		}
		return true
	}
	switch kind {
	case "direct":
		return true
	case "group":
		switch authKind {
		case "user":
			// The same decision point as a chat send (chatThreadAccess):
			// a user who cannot read the project gets the unknown-agent
			// answer; one who reads it but may not post gets 403
			// chat_post_denied. Both come before any row or wake.
			return s.decideUserThreadPost(w, r, agent.ProjectID)
		case "agent":
			return true
		default:
			s.refuseKeyedPostAsNotFound(w, r, agent.ProjectID, "thread post: unsupported sender kind")
			return false
		}
	default:
		s.refuseKeyedPostAsNotFound(w, r, agent.ProjectID, "post by key: unsupported conversation kind")
		return false
	}
}

// decideUserThreadPost decides, with chatThreadAccess, whether the user
// sender of a post by thread key may post into a thread of projectID, the
// recipient agent's project. A sender who may not read the project, and a
// project that cannot be loaded, get the unknown-agent answer
// (refuseKeyedPostAsNotFound) with the reason logged. A sender who reads
// the project but may not post gets 403 chat_post_denied with reason
// read_only; the denial is logged.
// ok reports whether the post may go on.
func (s *Server) decideUserThreadPost(w http.ResponseWriter, r *http.Request, projectID string) bool {
	refuseAsNotFound := func(reason string) { s.refuseKeyedPostAsNotFound(w, r, projectID, reason) }
	ctx := r.Context()
	user := GetUserIdentityFromContext(ctx)
	if user == nil || projectID == "" {
		refuseAsNotFound("thread post: no user sender or no project")
		return false
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil || project == nil {
		reason := "thread post: project not found"
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			reason = "thread post: project lookup failed: " + err.Error()
		}
		refuseAsNotFound(reason)
		return false
	}
	// The thread conversation may not exist yet; a user is decided by the
	// project alone. The token-scope step is skipped: in Phase 1 a user
	// access token on this route keeps the route's own checks (design
	// section 8.3 item 4), and only the post decision is added. Phase 2
	// decides whether to unify it with chat sends (ptone/scion#5519).
	access, err := s.chatThreadAccess(ctx, user, chatThreadRef{Project: project, skipTokenScope: true})
	if err != nil {
		// An internal caller error or a store fault: the common 500.
		writeErrorFromErr(w, err, "")
		return false
	}
	if !access.Can(ChatActionRead) {
		refuseAsNotFound("thread post: sender cannot read the project")
		return false
	}
	if !access.Can(ChatActionPost) {
		logAuthzDenial(r, user, projectResource(project), ActionChatPost, access.postDenial.Reason)
		chatSendPostDenied(access.Reason).write(w)
		return false
	}
	return true
}

// refuseKeyedPostAsNotFound refuses a post by conversation key from a sender
// who may not post into projectID's conversations. The answer is the one an
// unknown recipient agent gets (404), so the refusal says nothing about the
// agent or its project; the reason is logged as an authorization denial.
// A visitor gets the one visitor refusal, its answer for an unknown agent.
func (s *Server) refuseKeyedPostAsNotFound(w http.ResponseWriter, r *http.Request, projectID, reason string) {
	identity := GetIdentityFromContext(r.Context())
	logAuthzDenial(r, identity, Resource{Type: "project", ID: projectID}, ActionRead, reason)
	if isVisitorIdentity(identity) {
		writeVisitorRefusal(w)
		return
	}
	writeErrorFromErr(w, store.ErrNotFound, "")
}

// authenticatedSender returns the principal kind ("user" or "agent") and ID
// from the request's authenticated context. Returns ("", "") when no
// authenticated identity is present.
//
// B5 SECURITY: DM conversation key inputs MUST come from the authenticated
// context, never from the client-supplied message payload. The key IS the
// access control list for direct conversations — any guess on any input to
// the key derivation is a guess on the ACL.
func authenticatedSender(ctx context.Context) (kind, id string) {
	if user := GetUserIdentityFromContext(ctx); user != nil {
		return "user", user.ID()
	}
	if agent := GetAgentIdentityFromContext(ctx); agent != nil {
		return "agent", agent.ID()
	}
	// An agent delegated credential sends as its actor agent
	// (.design/agent-delegation.md §14.5). Its request shape is limited to
	// a direct message to the route's agent (delegatedMessageRequestRefusal).
	if delegated := delegatedAgentIdentityFromContext(ctx); delegated != nil {
		return "agent", delegated.ID()
	}
	return "", ""
}

// disclosableResolutionReason reports whether a ResolutionError reason is safe
// to return to the caller in full. This is the single artefact every reason
// passes through; unknown reasons are collapsed by default (safe).
//
// DEF-142 AC-3 ALLOWLIST: only "ambiguous" and "no-shared-project" are
// disclosed. Ambiguity candidates are group conversations scoped to the
// caller's own project (contained by ResolveContext.ProjectID being
// server-derived, never from request JSON), and no-shared-project is a
// caller-side configuration error. Everything else — including any future
// reason added to ResolutionError — collapses into one generic response.
// A new reason is collapsed until someone deliberately decides it is safe
// to disclose and adds it here.
func disclosableResolutionReason(reason string) bool {
	switch reason {
	case "ambiguous", "no-shared-project":
		return true
	default:
		return false
	}
}

// validateChannelRegistered checks that `channel` is registered with the
// message broker. It writes an HTTP error and returns false when:
//   - channel is empty (no-op, returns true — caller decides whether empty is OK)
//   - the broker proxy is unavailable (503)
//   - the channel is not in the broker's registered list (422)
//
// Extracted from the inline validation at the original call site so the
// DEF-158 post-affinity re-run uses the same rule (DRY). Both call sites
// must remain — the original guards the happy path; the DEF-158 site guards
// the conv-ref path where Channel is set after the first check.
func (s *Server) validateChannelRegistered(w http.ResponseWriter, channel string) bool {
	if channel == "" {
		return true
	}
	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		writeError(w, http.StatusServiceUnavailable, "broker_unavailable",
			"cannot validate channel: message broker is not available", nil)
		return false
	}
	// Match on the routing key FanOutEventBus.Publish uses (ChannelID,
	// else Name), so a channel that passes here has a spoke to reach.
	channels := bp.ListChannels()
	for _, ch := range channels {
		if ch.RoutingKey() == channel {
			return true
		}
	}
	available := make([]string, len(channels))
	for i, ch := range channels {
		available[i] = ch.RoutingKey()
	}
	if len(available) == 0 {
		ValidationError(w, fmt.Sprintf("channel %q is not registered; no channels are currently available", channel), nil)
	} else {
		ValidationError(w, fmt.Sprintf("channel %q is not registered; available channels: %s", channel, strings.Join(available, ", ")), nil)
	}
	return false
}

// dmLastUserChannel returns the channel of the newest message sent by userID
// in conversation convID, or "" when there is none, it is "web", or no spoke
// is registered for it. Errors are logged and treated as "no channel".
func dmLastUserChannel(ctx context.Context, log *slog.Logger, st store.Store, bp *MessageBrokerProxy, convID, userID string) string {
	if log == nil {
		log = slog.Default()
	}
	if st == nil || bp == nil || convID == "" || userID == "" {
		return ""
	}
	res, err := st.ListMessages(ctx, store.MessageFilter{ConversationID: convID, SenderID: userID},
		store.ListOptions{Limit: 1, SkipTotalCount: true})
	if err != nil {
		log.Error("Failed to look up last user channel in DM", "conversation_id", convID, "error", err)
		return ""
	}
	if res == nil || len(res.Items) == 0 {
		return ""
	}
	last := res.Items[0].Channel
	if last == "" || last == "web" {
		return ""
	}
	for _, ch := range bp.ListChannels() {
		if ch.RoutingKey() == last {
			return last
		}
	}
	return ""
}

// logAgentMessageRefused logs a 4xx validation or authorization refusal of a
// handleAgentMessage request as a body-free event entry (logging.LogKindEvent),
// so refused requests never appear as accepted message records (ptone/scion#4650).
func (s *Server) logAgentMessageRefused(ctx context.Context, status int, targetID string, agent *store.Agent, msg *messages.StructuredMessage, senderStamped bool) {
	attrs := []any{
		logging.AttrLogKind, logging.LogKindEvent,
		"status", status,
	}
	if agent != nil {
		attrs = append(attrs,
			"agent_id", agent.ID,
			"agent_name", agent.Name,
			"project_id", agent.ProjectID,
			logging.AttrRecipient, "agent:"+agent.Slug,
			logging.AttrRecipientID, agent.ID,
		)
	} else if targetID != "" {
		attrs = append(attrs, "target_id", targetID)
	}
	if senderStamped && msg != nil {
		attrs = append(attrs, logging.AttrSender, msg.Sender)
		if msg.SenderID != "" {
			attrs = append(attrs, logging.AttrSenderID, msg.SenderID)
		}
		if msg.Type != "" {
			attrs = append(attrs, logging.AttrMsgType, messages.LogType(msg.Type))
		}
	} else if authKind, authID := authenticatedSender(ctx); authKind != "" && authID != "" {
		attrs = append(attrs,
			logging.AttrSender, authKind+":"+authID,
			logging.AttrSenderID, authID,
		)
	}
	s.recordLog().Warn("agent message request refused", attrs...)
}
