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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sessionstall"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
)

// handleMessages handles GET /api/v1/messages.
// Lists messages for the authenticated user.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}
	if cls == inboxCredentialToken && !s.authorizeInboxToken(w, r, token, permInboxRead) {
		return
	}

	q := r.URL.Query()

	filter := store.MessageFilter{
		RecipientID: user.ID(),
	}
	if q.Get("unread") == "true" {
		filter.OnlyUnread = true
	}
	if projectID := q.Get("project"); projectID != "" {
		filter.ProjectID = projectID
	}
	// A project-boundary token lists only messages of its boundary
	// project; naming another project lists nothing.
	if cls == inboxCredentialToken {
		if boundaryProject := tokenBoundaryProject(token); boundaryProject != "" {
			if filter.ProjectID != "" && filter.ProjectID != boundaryProject {
				writeJSON(w, http.StatusOK, &store.ListResult[store.Message]{Items: []store.Message{}})
				return
			}
			filter.ProjectID = boundaryProject
		}
	}
	agentID := q.Get("agent")
	if agentID != "" {
		filter.AgentID = agentID
	}
	if msgType := q.Get("type"); msgType != "" {
		filter.Type = msgType
	}

	// When an agent filter is provided, resolve the DM conversation and add
	// ConversationID to the filter so reads use the conversation model.
	// R-9: agentID is client-supplied and may be a slug. Resolve to UUID
	// before the DM key derivation.
	if agentID != "" {
		if resolvedAgent, lookupErr := s.store.GetAgent(r.Context(), agentID); lookupErr == nil && resolvedAgent != nil {
			convResult, resolveErr := messaging.ResolveDMConversationForRead(r.Context(), s.store, s.messageLog, "agent", resolvedAgent.ID, "user", user.ID())
			if resolveErr != nil {
				// DEF-127a: infrastructure error — return 500, not 409.
				slog.Error("read-switch: DM conversation lookup failed",
					"agent_id", resolvedAgent.ID, "user_id", user.ID(), "error", resolveErr)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to look up conversation", nil)
				return
			}
			if convResult != nil {
				filter.ConversationID = convResult.ConversationID
			} else {
				// DEF-127: a never-used DM is normal. Return empty 200.
				messaging.DMAbsentMetrics.Inc()
				slog.Warn("read-switch: DM conversation absent for agent message list, returning empty",
					"agent_id", resolvedAgent.ID, "user_id", user.ID())
				writeJSON(w, http.StatusOK, &store.ListResult[store.Message]{Items: []store.Message{}})
				return
			}
		}
	}

	opts := store.ListOptions{}
	if limitStr := q.Get("limit"); limitStr != "" {
		if n, err := strconv.Atoi(limitStr); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	if cursor := q.Get("cursor"); cursor != "" {
		opts.Cursor = cursor
	}

	result, err := s.store.ListMessages(r.Context(), filter, opts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if cls == inboxCredentialToken {
		// The store filter already holds a project token to its boundary
		// project; the row check keeps the response to rows the token may
		// see should the store return any other.
		check := s.newSelfScopeCheck(r.Context(), token, permInboxRead)
		visible := filterSelfScopedRows(check, result.Items, func(m store.Message) string { return m.ProjectID })
		if len(visible) != len(result.Items) {
			result.TotalCount -= len(result.Items) - len(visible)
			result.Items = visible
		}
	}

	writeJSON(w, http.StatusOK, result)
}

// handleMessageRoutes handles requests under /api/v1/messages/.
// Routes:
//   - GET  /api/v1/messages/{id}          — Get a single message
//   - GET  /api/v1/messages/{id}/delivery — Get body-free delivery status (experiment-gated)
//   - POST /api/v1/messages/{id}/read     — Mark a message as read
//   - POST /api/v1/messages/read-all      — Mark all messages as read
func (s *Server) handleMessageRoutes(w http.ResponseWriter, r *http.Request) {
	id, action := extractAction(r, "/api/v1/messages")

	// GET /api/v1/messages/{id}/delivery (experiment-gated; user and agent tokens allowed).
	if action == "delivery" {
		s.requireExperiment(experiments.MessageDeliveryStatus, func(w http.ResponseWriter, r *http.Request) {
			s.handleGetMessageDelivery(w, r, id)
		})(w, r)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// POST /api/v1/messages/read-all
	if id == "read-all" && action == "" && r.Method == http.MethodPost {
		if cls == inboxCredentialToken {
			if !s.authorizeInboxToken(w, r, token, permInboxWrite) {
				return
			}
			if tokenBoundaryProject(token) != "" {
				// A project token marks read only the unread messages it
				// may see: those of its boundary project.
				if err := s.markVisibleMessagesRead(r.Context(), token, user.ID()); err != nil {
					writeErrorFromErr(w, err, "")
					return
				}
				slog.Info("Visible messages marked as read", "userID", user.ID(), "projectID", tokenBoundaryProject(token))
				writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
				return
			}
		}
		if err := s.store.MarkAllMessagesRead(r.Context(), user.ID()); err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		slog.Info("All messages marked as read", "userID", user.ID())
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	if id == "" {
		NotFound(w, "Message")
		return
	}

	// POST /api/v1/messages/{id}/read
	if action == "read" && r.Method == http.MethodPost {
		// Verify the message is addressed to this user before marking read.
		msg, err := s.store.GetMessage(r.Context(), id)
		if err != nil {
			writeStoreErr(w, err, "Message")
			return
		}
		if msg.RecipientID != user.ID() {
			Forbidden(w)
			return
		}
		if cls == inboxCredentialToken && !s.authorizeSelfScoped(w, r, permInboxWrite, msg.ProjectID) {
			return
		}
		if err := s.store.MarkMessageRead(r.Context(), id); err != nil {
			writeStoreErr(w, err, "Message")
			return
		}
		slog.Info("Message marked as read", "messageID", id, "userID", user.ID())
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	// GET /api/v1/messages/{id}
	if action == "" && r.Method == http.MethodGet {
		msg, err := s.store.GetMessage(r.Context(), id)
		if err != nil {
			writeStoreErr(w, err, "Message")
			return
		}
		// Only allow access to messages addressed to this user.
		if msg.RecipientID != user.ID() {
			Forbidden(w)
			return
		}
		if cls == inboxCredentialToken && !s.authorizeSelfScoped(w, r, permInboxRead, msg.ProjectID) {
			return
		}
		items := []store.Message{*msg}
		s.noteMessageAttachments(r.Context(), items)
		s.appendLegacyMessageAttachments(r.Context(), items)
		*msg = items[0]
		writeJSON(w, http.StatusOK, msg)
		return
	}

	if action == "read" {
		MethodNotAllowed(w, http.MethodPost)
	} else {
		MethodNotAllowed(w, http.MethodGet)
	}
}

// appendLegacyMessageAttachments appends any attachments linked to each message
// in items in the legacy WebChatStore that are not already present on
// item.Attachments (ptone/scion#3672). Legacy entries leave SHA256 and Ref
// empty because they are not backed by the artifact service (not downloadable
// via the conversation attachment download route and not resolvable by
// `scion artifact publish`). Lookup errors are logged and do not fail the read.
func (s *Server) appendLegacyMessageAttachments(ctx context.Context, items []store.Message) {
	if len(items) == 0 {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return
	}
	ids := make([]string, 0, len(items))
	for i := range items {
		if items[i].ID != "" {
			ids = append(ids, items[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	byMsg, err := wcs.GetAttachmentsByMessages(ctx, ids)
	if err != nil {
		s.messageLog.Error("Failed to list legacy message attachments", "error", err)
		return
	}
	if len(byMsg) == 0 {
		return
	}
	for i := range items {
		atts := byMsg[items[i].ID]
		if len(atts) == 0 {
			continue
		}
		seen := make(map[string]struct{}, len(items[i].Attachments))
		for _, existing := range items[i].Attachments {
			seen[existing.ID] = struct{}{}
		}
		for _, a := range atts {
			if _, dup := seen[a.ID]; dup {
				continue
			}
			if _, dup := seen[artifacts.BackfillAttachmentArtifactID(a.ID, items[i].ID)]; dup {
				continue
			}
			items[i].Attachments = append(items[i].Attachments, store.MessageAttachment{
				ID:          a.ID,
				Name:        a.Filename,
				Size:        a.Size,
				ContentType: a.MimeType,
				Source:      "legacy",
			})
		}
	}
}

// messageDeliveryStatusResponse is the body-free projection returned by
// GET /api/v1/messages/{id}/delivery (design §3.7).
type messageDeliveryStatusResponse struct {
	ID             string                 `json:"id"`
	ConversationID string                 `json:"conversationId,omitempty"`
	RecipientID    string                 `json:"recipientId,omitempty"`
	RecipientKind  string                 `json:"recipientKind,omitempty"`
	DeliveryStatus string                 `json:"deliveryStatus"`
	DispatchState  string                 `json:"dispatchState"`
	Verified       *bool                  `json:"verified,omitempty"`
	AcceptedAt     time.Time              `json:"acceptedAt"`
	DispatchedAt   *time.Time             `json:"dispatchedAt,omitempty"`
	DeliveredAt    *time.Time             `json:"deliveredAt,omitempty"`
	Outcome        *store.DeliveryOutcome `json:"outcome,omitempty"`
	FailureReason  *string                `json:"failureReason"`
	Held           bool                   `json:"held"`
}

// handleGetMessageDelivery handles GET /api/v1/messages/{id}/delivery.
// Gated by experiments.MessageDeliveryStatus. Allows user and agent tokens.
// Authorized for the message's sender, recipient, or a reader of the message's
// conversation; any other caller receives 404 so message IDs are not leaked.
func (s *Server) handleGetMessageDelivery(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if id == "" {
		NotFound(w, "Message")
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}
	var scopedToken *ScopedUserIdentity
	if cls == inboxCredentialToken {
		scopedToken = token
	}

	msg, err := s.store.GetMessage(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Message")
			return
		}
		writeStoreErr(w, err, "Message")
		return
	}

	if !s.canReadMessageDelivery(ctx, identity, scopedToken, msg) {
		NotFound(w, "Message")
		return
	}

	recipientKind := ""
	switch {
	case strings.HasPrefix(msg.Recipient, "agent:"):
		recipientKind = "agent"
	case strings.HasPrefix(msg.Recipient, "user:"):
		recipientKind = "user"
	}

	var verified *bool
	if msg.DeliveryOutcome != nil && msg.DeliveryOutcome.Verified != nil {
		v := *msg.DeliveryOutcome.Verified
		verified = &v
	}

	status := msg.DeliveryStatus
	if status == "" {
		status = store.DeriveMessageDeliveryStatus(msg.Type, msg.DispatchState)
	}

	resp := messageDeliveryStatusResponse{
		ID:             msg.ID,
		ConversationID: msg.ConversationID,
		RecipientID:    msg.RecipientID,
		RecipientKind:  recipientKind,
		DeliveryStatus: status,
		DispatchState:  msg.DispatchState,
		Verified:       verified,
		AcceptedAt:     msg.CreatedAt,
		DispatchedAt:   msg.DispatchedAt,
		DeliveredAt:    msg.DeliveredAt,
		Outcome:        msg.DeliveryOutcome,
		FailureReason:  msg.DispatchFailureReason,
		Held:           msg.DispatchState == store.MessageDispatchAwaitingSession,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) canReadMessageDelivery(ctx context.Context, identity Identity, token *ScopedUserIdentity, msg *store.Message) bool {
	if identity == nil || msg == nil {
		return false
	}
	callerID := identity.ID()
	isParticipant := (msg.SenderID != "" && msg.SenderID == callerID) ||
		(msg.RecipientID != "" && msg.RecipientID == callerID)

	if isParticipant {
		if token != nil {
			ok, _ := s.newSelfScopeCheck(ctx, token, permInboxRead).Decide(msg.ProjectID)
			return ok
		}
		return true
	}

	// Schedule creator visibility (ptone/scion#13099): scheduled messages keep
	// Sender="scheduler" / SenderID="SCHEDULER" on the wire and have no
	// conversation, so allow the scheduled event's creator in the same project
	// to read the body-free delivery projection.
	if s.experimentEnabled(experiments.SessionStartStallDetection) &&
		msg.Sender == "scheduler" && msg.SenderID == "SCHEDULER" &&
		msg.ScheduledEventID != "" && msg.ProjectID != "" && callerID != "" {
		evt, err := s.store.GetScheduledEvent(ctx, msg.ScheduledEventID)
		if err == nil && evt != nil &&
			evt.ProjectID != "" && evt.ProjectID == msg.ProjectID &&
			sessionstall.IsScheduleEventCreator(evt, identity.Type(), callerID) {
			if identity.Type() == "agent" {
				agentIdent, ok := identity.(AgentIdentity)
				if !ok || agentIdent.ProjectID() != msg.ProjectID {
					return false
				}
			}
			if token != nil {
				ok, _ := s.newSelfScopeCheck(ctx, token, permInboxRead).Decide(msg.ProjectID)
				return ok
			}
			return true
		}
	}

	if msg.ConversationID == "" {
		return false
	}
	conv, err := s.store.GetConversation(ctx, msg.ConversationID)
	if err != nil || conv == nil {
		return false
	}
	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, identity.Type(), callerID) {
			return false
		}
		if err := s.checkCrossProjectReadGate(ctx, conv, msg); err != nil {
			return false
		}
	} else {
		if err := s.checkGroupConversationAccess(ctx, identity, conv, ActionRead); err != nil {
			return false
		}
	}
	if token != nil {
		ok, err := s.tokenMayReadConversation(ctx, token, s.newSelfScopeCheck(ctx, token, permInboxRead), conv)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// markVisibleMessagesReadPageSize is the page size markVisibleMessagesRead
// reads unread messages with.
const markVisibleMessagesReadPageSize = 200

// markVisibleMessagesRead marks read every unread message addressed to
// userID that a project-boundary token may see: the messages of its
// boundary project that pass the self-scope row check. It collects the IDs
// first and then marks them, so marking does not move the pages it reads.
func (s *Server) markVisibleMessagesRead(ctx context.Context, token *ScopedUserIdentity, userID string) error {
	check := s.newSelfScopeCheck(ctx, token, permInboxWrite)
	filter := store.MessageFilter{RecipientID: userID, ProjectID: tokenBoundaryProject(token), OnlyUnread: true}
	var ids []string
	cursor := ""
	for {
		page, err := s.store.ListMessages(ctx, filter, store.ListOptions{Limit: markVisibleMessagesReadPageSize, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return err
		}
		for _, m := range filterSelfScopedRows(check, page.Items, func(m store.Message) string { return m.ProjectID }) {
			ids = append(ids, m.ID)
		}
		if page.NextCursor == "" || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	for _, id := range ids {
		if err := s.store.MarkMessageRead(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// handleAgentMessages handles GET /api/v1/agents/{id}/messages.
// Returns messages involving the specified agent, filtered by the caller's
// permission level. Callers holding agent.attach on the agent see all
// messages; other users see only messages where they are a participant (sender or recipient), preserving privacy across users
// who share read access to the same agent.
func (s *Server) handleAgentMessages(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if !checkAgentReadScope(w, r) {
		return
	}

	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "hub.message.list")
	defer span.End()
	// Note: HTTP error status is recorded by the otelhttp parent span.
	span.SetAttributes(
		attribute.String("scion.agent.id", agentID),
	)
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Full history requires agent.attach on this agent; agent.read alone
	// gives participant-filtered history.
	res := agentResource(agent)
	fullHistory := s.agentFullHistoryDecision(ctx, user, agent)
	if !fullHistory.Allowed {
		decision := s.authzService.CheckAccess(ctx, user, res, ActionRead)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Access denied", nil)
			return
		}
	}

	q := r.URL.Query()
	opts := store.ListOptions{}
	if limitStr := q.Get("limit"); limitStr != "" {
		if n, err := strconv.Atoi(limitStr); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	if cursor := q.Get("cursor"); cursor != "" {
		opts.Cursor = cursor
	}

	// Callers holding agent.attach on the agent see all messages including
	// those from chat integrations. Other users only see messages where they
	// are a participant, preserving privacy.
	filter := store.MessageFilter{
		AgentID: agentID,
	}
	if !fullHistory.Allowed {
		filter.ParticipantID = user.ID()
	}

	// Optional query params for chat filtering.
	channel := q.Get("channel")
	if channel != "" {
		filter.Channel = channel
	}
	// Intentionally ignore parse errors on "before" — an invalid value is
	// silently dropped, matching the convention used by "limit" above and
	// other query params in the codebase.
	if beforeStr := q.Get("before"); beforeStr != "" {
		if t, err := time.Parse(time.RFC3339, beforeStr); err == nil {
			filter.Before = t
		}
	}

	// Resolve the conversation and add ConversationID to the filter. For agent
	// messages with a web channel, the conversation is a DM between the agent
	// and the requesting user. For thread-scoped queries, resolve via the
	// thread key. Non-web channels without thread_id skip conversation scoping.
	threadID := q.Get("thread_id")
	// G3-f: threadID is the primary discriminator. A thread request must
	// never fall through to the DM branch — that serves wrong data with a
	// 200 and no signal.
	if threadID != "" {
		if agent.ProjectID == "" || agent.ProjectID == uuid.Nil.String() {
			slog.Warn("read-switch: thread query on project-less agent",
				"thread_id", threadID, "agent_id", agent.ID)
			writeError(w, http.StatusConflict, ErrCodeThreadProjectRequired,
				"Thread conversation cannot be resolved: this agent has no project",
				nil)
			return
		}
		var readOpts []messaging.ReadThreadOption
		if s.webChatStore != nil {
			readOpts = append(readOpts, messaging.WithReadTopicLookup(s.webChatStore))
		}
		if channel != "" {
			readOpts = append(readOpts, messaging.WithReadSurface(s.channelToSurface(channel, s.messageLog)))
		}
		convResult := messaging.ResolveThreadConversationForRead(ctx, s.store, s.messageLog, threadID, agent.ProjectID, readOpts...)
		if convResult != nil {
			filter.ConversationID = convResult.ConversationID
		} else {
			slog.Warn("read-switch: thread conversation not resolved for agent messages",
				"thread_id", threadID, "project_id", agent.ProjectID, "agent_id", agent.ID)
			writeError(w, http.StatusConflict, ErrCodeConversationNotResolved,
				"Conversation could not be resolved for this thread; no matching conversation record exists",
				nil)
			return
		}
	} else if channel == "web" || channel == "" {
		// Default: DM conversation between agent and current user.
		// R-1: Use agent.ID (UUID) not agentID (raw handler param, may be a slug).
		// The resolved agent is already in scope from GetAgent above.
		convResult, resolveErr := messaging.ResolveDMConversationForRead(ctx, s.store, s.messageLog, "agent", agent.ID, "user", user.ID())
		if resolveErr != nil {
			// DEF-127a: infrastructure error — return 500, not 409.
			slog.Error("read-switch: DM conversation lookup failed",
				"agent_id", agent.ID, "user_id", user.ID(), "error", resolveErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to look up conversation", nil)
			return
		}
		if convResult != nil {
			filter.ConversationID = convResult.ConversationID
		} else {
			// DEF-127: a never-used DM is normal. Return empty 200.
			messaging.DMAbsentMetrics.Inc()
			slog.Warn("read-switch: DM conversation absent for agent messages, returning empty",
				"agent_id", agent.ID, "user_id", user.ID())
			writeJSON(w, http.StatusOK, &store.ListResult[store.Message]{Items: []store.Message{}})
			return
		}
	}

	result, err := s.store.ListMessages(ctx, filter, opts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// handleAgentMessagesStream handles GET /api/v1/agents/{id}/messages/stream.
// Streams new messages involving a specific agent in real time. Callers
// holding agent.attach on the agent see all messages; others see only their
// own. With the conversation setting on, both see only their own DM
// conversation with the agent, matching the REST default path. A stream
// opened with a user access token ends once the token stops validating or
// loses the permission that admitted it (streamTokenStillAuthorized).
// Unlike /message-logs/stream this does not depend on Cloud Logging: it
// subscribes to the in-process event bus that handleAgentOutboundMessage
// and handleAgentMessage already publish to, so it works on any hub
// deployment with no additional configuration.
func (s *Server) handleAgentMessagesStream(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Real-time streaming requires a subscription-capable EventPublisher
	// (ChannelEventPublisher or PostgresEventPublisher). The no-op publisher
	// returns a nil channel, so fail fast before hitting the store to avoid a
	// wasted DB roundtrip on hubs without a configured publisher.
	if _, isNoop := s.events.(noopEventPublisher); isNoop || s.events == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"Real-time message streaming is not available on this hub", nil)
		return
	}
	ep := s.events

	// The stream also ends when the server begins shutting down, so it
	// does not hold the HTTP drain (ptone/scion#5054).
	ctx, endStream := s.shutdownMark.streamContext(r)
	defer endStream()
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}
	// A membership change of the caller re-checks the stream for every
	// credential, sessions included (ptone/scion#7494). Only the caller's
	// own per-user subject is subscribed, and it is subscribed BEFORE the
	// authorization below: a change published while the stream is being set
	// up is queued and re-checked when the loop starts, instead of being
	// missed. The deferred unsubscribe releases it on every return.
	membershipCh, unsubscribeMembership := subscribeMembershipChanged(ep, user.ID())
	defer unsubscribeMembership()

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Full history requires agent.attach on this agent; agent.read alone
	// gives participant-filtered history.
	res := agentResource(agent)
	fullHistory := s.agentFullHistoryDecision(ctx, user, agent)
	if !fullHistory.Allowed {
		decision := s.authzService.CheckAccess(ctx, user, res, ActionRead)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, ErrCodeForbidden, "Access denied", nil)
			return
		}
	}
	if streamAuthorizedHook != nil {
		streamAuthorizedHook(streamKindAgentMessages)
	}

	// REST's default path (no thread_id, channel web or unset — the only form
	// this stream has) limits history to the DM conversation between the agent
	// and the caller, for attach holders too. The stream applies the same limit
	// by conversation id. A DM that does not exist yet is looked up again when
	// the first message the caller takes part in arrives.
	conv := agentStreamConversation{
		agentID: agent.ID,
		userID:  user.ID(),
		resolve: func() (string, error) {
			res, err := messaging.ResolveDMConversationForRead(ctx, s.store, s.messageLog, "agent", agent.ID, "user", user.ID())
			if err != nil || res == nil {
				return "", err
			}
			return res.ConversationID, nil
		},
	}
	id, err := conv.resolve()
	if err != nil {
		slog.Error("read-switch: DM conversation lookup failed",
			"agent_id", agent.ID, "user_id", user.ID(), "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to look up conversation", nil)
		return
	}
	conv.id = id

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Clear the server's write deadline for this long-lived connection —
	// without this the global WriteTimeout will kill the stream and cause
	// reconnection churn, matching the pattern in web.go's SSE handler.
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		slog.Debug("Failed to clear write deadline for messages stream", "error", err)
	}

	// Install the message subscription before flushing headers, as the web
	// events stream does: a client that publishes as soon as it sees the
	// stream open must not race the subscribe. Opt into stalled-subscriber
	// eviction so a hung SSE reader is closed and can reconnect.
	ch, _, unsubscribe := subscribeEvictable(ep, "agent."+agent.ID+".message")
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()

	// Callers holding agent.attach on the agent see all messages; others
	// only see messages where they are a participant.
	userID := user.ID()
	filterStream := !fullHistory.Allowed

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	// A token stream is re-checked on the permission that admitted it.
	recheckAction, recheckPermission := ActionRead, "agent.read"
	if fullHistory.Allowed {
		recheckAction, recheckPermission = ActionAttach, "agent.attach"
	}
	recheck, stopRecheck := streamTokenRecheck(ctx)
	defer stopRecheck()

	// Server-side timeout matching handlers_logs.go: tell the client to
	// reconnect after 10 minutes so long-lived connections don't accumulate.
	timeout := time.NewTimer(10 * time.Minute)
	defer timeout.Stop()

	// recheckMembership handles one membership-changed event; it reports
	// whether the stream must end.
	recheckMembership := func(mevt Event, ok bool) bool {
		if !ok {
			return true
		}
		if !membershipChangedNames(mevt, userID) {
			return false
		}
		if membershipChangedReason(mevt) == membershipChangedReasonUserMerged {
			endStreamForCredential(ctx, w, flusher)
			return true
		}
		if unlinkedID, ok := membershipChangedUnlinkedIdentity(mevt); ok && userIdentityLoginID(user) != "" && userIdentityLoginID(user) == unlinkedID {
			endStreamForCredential(ctx, w, flusher)
			return true
		}
		if !s.streamTokenStillAuthorized(ctx, res, recheckAction, recheckPermission) ||
			!s.agentMessagesStreamStillAuthorized(ctx, user, agent.ID, fullHistory.Allowed) {
			endStreamForCredential(ctx, w, flusher)
			return true
		}
		return false
	}
	// drainMembership handles every membership-changed event already
	// queued, without blocking, before a message is written: a membership
	// change published before the message is re-checked first, rather than
	// left to select's random choice among ready cases.
	drainMembership := func() bool {
		for {
			select {
			case mevt, ok := <-membershipCh:
				if recheckMembership(mevt, ok) {
					return true
				}
			default:
				return false
			}
		}
	}

	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return
			}
			if drainMembership() {
				return
			}
			var payload UserMessageEvent
			if err := json.Unmarshal(evt.Data, &payload); err != nil {
				continue
			}
			participant := payload.SenderID == userID || payload.RecipientID == userID
			if filterStream && !participant {
				continue
			}
			if !conv.includes(payload.ConversationID, participant) {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", evt.Data)
			flusher.Flush()
		case <-heartbeat.C:
			_, _ = fmt.Fprintf(w, ":heartbeat %d\n\n", time.Now().UnixMilli())
			flusher.Flush()
		case <-recheck:
			if !s.streamTokenStillAuthorized(ctx, res, recheckAction, recheckPermission) {
				endStreamForCredential(ctx, w, flusher)
				return
			}
		case mevt, ok := <-membershipCh:
			if recheckMembership(mevt, ok) {
				return
			}
		case <-timeout.C:
			_, _ = fmt.Fprintf(w, "event: timeout\ndata: {\"message\":\"stream timeout, please reconnect\"}\n\n")
			flusher.Flush()
			return
		case <-ctx.Done():
			return
		}
	}
}

// agentStreamConversation limits the agent messages stream to the caller's
// DM conversation with the agent.
type agentStreamConversation struct {
	id      string
	resolve func() (string, error)
	// agentID and userID are for logging only.
	agentID, userID string
}

// includes reports whether a message in conversation msgConvID belongs on
// the stream. participant says whether the caller sent or received it;
// only then can it be the first message of a DM not resolved yet.
func (c *agentStreamConversation) includes(msgConvID string, participant bool) bool {
	if c.id == "" && participant && msgConvID != "" {
		id, err := c.resolve()
		if err != nil {
			slog.Warn("read-switch: DM conversation lookup failed on messages stream",
				"agent_id", c.agentID, "user_id", c.userID, "error", err)
		}
		c.id = id
	}
	return c.id != "" && msgConvID == c.id
}

// agentMessagesStreamStillAuthorized re-runs the check that admitted an
// agent messages stream, after a membership change of its caller
// (ptone/scion#7494): agent.attach for a full-history stream, agent.read
// otherwise, on the agent as stored now. A lookup error fails the check.
func (s *Server) agentMessagesStreamStillAuthorized(ctx context.Context, user UserIdentity, agentID string, fullHistory bool) bool {
	if s.authzService == nil || s.store == nil {
		return false
	}
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil || agent == nil {
		return false
	}
	if fullHistory {
		return s.agentFullHistoryDecision(ctx, user, agent).Allowed
	}
	return s.authzService.CheckAccess(ctx, user, agentResource(agent), ActionRead).Allowed
}
