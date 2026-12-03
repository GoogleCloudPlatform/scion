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
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const reactionTargetExcerptMaxRunes = 120

type mentionParentMsgIDKey struct{}

func withMentionParentMessageID(ctx context.Context, messageID string) context.Context {
	if messageID == "" {
		return ctx
	}
	return context.WithValue(ctx, mentionParentMsgIDKey{}, messageID)
}

func mentionParentMessageIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(mentionParentMsgIDKey{}).(string); ok {
		return v
	}
	return ""
}

// recordMessageRecipient records an agent recipient of a native-conversation
// message in webchat_message_recipient while web.chat_reactions is enabled
// (design §3.9). Best-effort: errors are logged and never fail the send.
func (s *Server) recordMessageRecipient(ctx context.Context, messageID, agentID, via string) {
	if s == nil || messageID == "" || agentID == "" || !s.experimentEnabled(experiments.ChatReactions) {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	rs := messageReactionStoreFrom(wcs)
	if rs == nil {
		return
	}
	if err := rs.RecordMessageRecipients(ctx, messageID, []webchat.MessageRecipient{
		{MessageID: messageID, AgentID: agentID, Via: via},
	}); err != nil {
		slog.WarnContext(ctx, "recordMessageRecipient: failed to record recipient",
			"message_id", messageID, "agent_id", agentID, "via", via, "error", err)
	}
}

// reactionPushedEntry reports one notice recipient. State is the state at
// response time: "pending" for a notice delivered in the background after the
// response, "failed" for an unreachable (stopped/suspended) agent, and
// "unauthorized"/"throttled" for filtered recipients.
type reactionPushedEntry struct {
	Agent string `json:"agent"`
	State string `json:"state"`
}

type reactionChangeResponse struct {
	Changed          bool                   `json:"changed"`
	Reactions        store.MessageReactions `json:"reactions"`
	HistoryMessageID string                 `json:"historyMessageId,omitempty"`
	Pushed           []reactionPushedEntry  `json:"pushed"`
}

func reactionWriterFrom(s store.Store) store.ReactionWriter {
	if rw, ok := s.(store.ReactionWriter); ok {
		return rw
	}
	return nil
}

// isReactionRowType reports whether t is a hub-minted reaction history or
// reaction notice message type.
func isReactionRowType(t string) bool {
	return t == messages.TypeReaction || t == messages.TypeReactionNotice
}

// handleConversationMessageReaction handles:
//   - PUT    /api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}
//   - DELETE /api/v1/conversations/{id}/messages/{messageId}/reactions/{emoji}
//
// Gated behind web.chat_reactions. Both human and agent principals may react
// (design §3.1 D2). Push notices are added in P4b.
func (s *Server) handleConversationMessageReaction(w http.ResponseWriter, r *http.Request, conversationID, messageID, emojiSeg string) {
	var op store.ReactionOp
	switch r.Method {
	case http.MethodPut:
		op = store.ReactionOpAdd
	case http.MethodDelete:
		op = store.ReactionOpRemove
	default:
		MethodNotAllowed(w, http.MethodPut, http.MethodDelete)
		return
	}

	if !s.experimentEnabled(experiments.ChatReactions) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			experiments.ChatReactions+" is off; chat reactions are not enabled on this hub", nil)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	user := GetUserIdentityFromContext(ctx)
	if agentIdent == nil && user == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	var agent *store.Agent
	if agentIdent != nil {
		var err error
		agent, err = s.store.GetAgent(ctx, agentIdent.ID())
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				Forbidden(w)
				return
			}
			writeErrorFromErr(w, err, "Message")
			return
		}
	}
	rlKind, rlID := "user", ""
	if user != nil {
		rlID = user.ID()
	} else {
		rlKind = "agent"
		rlID = agent.ID
	}
	if !s.enforceReactionWriteRateLimit(w, rlKind, rlID) {
		return
	}

	rw := reactionWriterFrom(s.store)
	if rw == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Reactions are not available", nil)
		return
	}

	// Resolve conversation and enforce read + react authorization.
	// Missing, soft-deleted, or unreadable conversations collapse to 404 Message not found.
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Message")
			return
		}
		writeErrorFromErr(w, err, "Message")
		return
	}
	if conv.DeletedAt != nil {
		NotFound(w, "Message")
		return
	}

	var (
		conversationKey string
		projectID       string
	)
	switch conv.Kind {
	case "direct":
		if agent != nil {
			if !authorizeDMRead(conv, "agent", agent.ID) {
				NotFound(w, "Message")
				return
			}
			if serr := s.authorizeAgentDMPeer(ctx, agentIdent, agent, conv.ExternalRef); serr != nil {
				serr.write(w)
				return
			}
		} else {
			if !authorizeDMRead(conv, "user", user.ID()) {
				NotFound(w, "Message")
				return
			}
			if serr := s.authorizeDMPeer(ctx, user, conv.ExternalRef); serr != nil {
				serr.write(w)
				return
			}
			if cls == inboxCredentialToken && !(&conversationLifecycle{s: s}).authorizeTokenConversationWrite(w, r, token, conv) {
				return
			}
		}
		conversationKey = conv.ExternalRef
		if conv.ProjectID != nil {
			projectID = *conv.ProjectID
		}
	case "group":
		if agent != nil {
			if readErr := s.checkGroupConversationAccess(ctx, agentIdent, conv, ActionRead); readErr != nil {
				var denial *convReadDenial
				if errors.As(readErr, &denial) && denial.storeErr != nil {
					writeErrorFromErr(w, denial.storeErr, "Message")
					return
				}
				NotFound(w, "Message")
				return
			}
			access, policyErr := s.agentThreadPostPolicy(ctx, agent, conv.ID)
			if policyErr != nil {
				writeErrorFromErr(w, policyErr, "Message")
				return
			}
			if !access.Can(ChatActionReact) {
				writeGroupModeDenied(w, access.postDenial.Reason, agent.MessageMode)
				return
			}
			if conv.ProjectID != nil {
				projectID = *conv.ProjectID
			}
		} else {
			if conv.ProjectID == nil || *conv.ProjectID == "" {
				NotFound(w, "Message")
				return
			}
			project, projErr := s.store.GetProject(ctx, *conv.ProjectID)
			if projErr != nil {
				NotFound(w, "Message")
				return
			}
			if cls == inboxCredentialToken && !s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
				return
			}
			if !s.requireChatThreadAction(w, r, user, chatThreadRef{
				Project:        project,
				ConversationID: conv.ID,
			}, "Message", ChatActionReact) {
				return
			}
			projectID = project.ID
		}
		if _, topicID, parseErr := messaging.ParseThreadConversationExternalRef(conv.ExternalRef); parseErr == nil && topicID != "" {
			conversationKey = topicID
		} else {
			conversationKey = conv.ExternalRef
		}
	default:
		NotFound(w, "Message")
		return
	}

	// Verify target message exists and is live in this conversation before
	// checking surface or emoji, so nonexistent/deleted targets consistently
	// collapse to 404 Message not found.
	targetMsg, err := s.store.GetMessage(ctx, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Message")
			return
		}
		writeErrorFromErr(w, err, "Message")
		return
	}
	if targetMsg == nil || targetMsg.ConversationID != conv.ID {
		NotFound(w, "Message")
		return
	}
	if agent != nil && conv.Kind == "direct" {
		if !s.enforceCrossProjectReadGate(w, r, conv, targetMsg) {
			return
		}
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs != nil {
		ext, extErr := wcs.GetMessageExt(ctx, targetMsg.ID)
		if extErr != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to check message state", nil)
			return
		}
		if ext != nil && ext.DeletedAt != nil {
			NotFound(w, "Message")
			return
		}
	}

	// Non-native surface check (409 unsupported_surface).
	if conv.Surface != "native" {
		writeError(w, http.StatusConflict, "unsupported_surface",
			"reactions are only supported on native conversations", nil)
		return
	}

	// For native project threads, verify the linked webchat_topic is still live
	// before validating emoji so a deleted topic collapses to 404.
	if wcs != nil && conversationKey != "" && !strings.HasPrefix(conversationKey, "dm:") {
		topic, tErr := wcs.GetTopic(ctx, conversationKey)
		if tErr != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to check conversation state", nil)
			return
		}
		if topic == nil {
			NotFound(w, "Message")
			return
		}
	}

	// Curated emoji allowlist validation (400 invalid_emoji).
	glyph, emojiName, validEmoji := webchat.NormalizeReactionEmoji(emojiSeg)
	if !validEmoji {
		writeError(w, http.StatusBadRequest, "invalid_emoji",
			"emoji is not in the allowed reaction set", nil)
		return
	}

	var (
		actor        store.ReactionActor
		displayActor string
	)
	if agent != nil {
		agentSnap := agent.Slug
		if agentSnap == "" {
			agentSnap = agent.Name
		}
		if agentSnap == "" {
			agentSnap = agent.ID
		}
		actor = store.ReactionActor{
			Kind: "agent",
			ID:   agent.ID,
			Ref:  "agent:" + agentSnap,
		}
		displayActor = agent.Name
		if displayActor == "" {
			displayActor = agentSnap
		}
	} else {
		actorRef := "user:" + user.Email()
		if user.Email() == "" {
			actorRef = "user:" + user.ID()
		}
		actor = store.ReactionActor{
			Kind: "user",
			ID:   user.ID(),
			Ref:  actorRef,
		}
		displayActor = user.DisplayName()
		if displayActor == "" {
			displayActor = user.Email()
		}
		if displayActor == "" {
			displayActor = actorRef
		}
	}
	var historyBody string
	if op == store.ReactionOpAdd {
		historyBody = fmt.Sprintf("%s reacted %s (%s)", displayActor, glyph, emojiName)
	} else {
		historyBody = fmt.Sprintf("%s removed %s (%s)", displayActor, glyph, emojiName)
	}

	var callerIdentity Identity
	if agentIdent != nil {
		callerIdentity = agentIdent
	} else {
		callerIdentity = user
	}
	noticeRecipients, recipientAgents, unauthorizedPushed := s.computeReactionNoticeRecipients(
		ctx, callerIdentity, actor, op, displayActor, glyph, emojiName, targetMsg, wcs,
	)

	change, err := rw.ApplyReaction(ctx, store.ApplyReactionInput{
		Op:               op,
		MessageID:        messageID,
		ConversationID:   conv.ID,
		ConversationKey:  conversationKey,
		ProjectID:        projectID,
		Emoji:            glyph,
		EmojiName:        emojiName,
		Actor:            actor,
		HistoryMsgBody:   historyBody,
		NoticeRecipients: noticeRecipients,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			NotFound(w, "Message")
		case errors.Is(err, store.ErrReactionUnsupportedSurface):
			writeError(w, http.StatusConflict, "unsupported_surface",
				"reactions are only supported on native conversations", nil)
		case errors.Is(err, store.ErrReactionInvalidTarget):
			writeError(w, http.StatusBadRequest, "invalid_target",
				"cannot react to a reaction message", nil)
		default:
			writeErrorFromErr(w, err, "Message")
		}
		return
	}

	var noticeJobs []reactionNoticeJob
	pushed := make([]reactionPushedEntry, 0, len(unauthorizedPushed)+len(change.ThrottledRecipients)+len(change.NoticeRows))
	if change.Changed {
		pushed = append(pushed, unauthorizedPushed...)
		for _, throttledID := range change.ThrottledRecipients {
			pushed = append(pushed, reactionPushedEntry{
				Agent: reactionAgentLabel(recipientAgents[throttledID], throttledID),
				State: "throttled",
			})
		}
		for _, noticeRow := range change.NoticeRows {
			s.logMessageEnteredPending(pendingPathReactionNotice, noticeRow)
			ag := recipientAgents[noticeRow.RecipientID]
			state := store.MessageDispatchPending
			// A user-stopped or user-suspended recipient is refused here, as
			// an ordinary chat send refuses it; an agent the hub can wake is
			// not refused. The refusal is synchronous so pushed[] reports it.
			if unreachable, why := s.isAgentUnreachable(ag); unreachable && !s.canAutoWakeActionAsker(ctx, ag) {
				fctx, fcancel := finalizationContext(ctx)
				if mfErr := s.markFailed(fctx, noticeRow.ID, agentUnreachableReason(why)); mfErr != nil {
					slog.WarnContext(ctx, "reactions: mark unreachable notice failed",
						"message_id", noticeRow.ID, "error", mfErr)
				}
				fcancel()
				state = store.MessageDispatchFailed
			} else {
				noticeJobs = append(noticeJobs, reactionNoticeJob{
					agent: ag,
					row:   noticeRow,
					event: &webchat.ReactionEventRecord{
						MessageID:       noticeRow.ID,
						EventID:         change.HistoryMessageID,
						TargetMessageID: targetMsg.ID,
						Emoji:           glyph,
						Op:              string(op),
						ActorKind:       actor.Kind,
						ActorID:         actor.ID,
					},
				})
			}
			pushed = append(pushed, reactionPushedEntry{
				Agent: reactionAgentLabel(ag, noticeRow.RecipientID),
				State: state,
			})
		}
	}

	s.enrichReactionSummaries(ctx, []*store.MessageReactions{&change.Summary})

	// Publish live SSE update after commit, only when the reaction state changed
	// (design §3.5). Reactions omits per-viewer Mine; clients resolve Mine locally.
	if change.Changed {
		s.events.PublishChatMessageReactions(ctx, projectID, conversationKey, ChatMessageReactionsEvent{
			ConversationKey: conversationKey,
			ConversationID:  conv.ID,
			MessageID:       messageID,
			Rev:             change.Rev,
			Op:              string(op),
			Emoji:           glyph,
			Actor: &ChatReactionEventActor{
				Kind: actor.Kind,
				ID:   actor.ID,
				Name: displayActor,
			},
			Reactions: change.Summary.WithoutMine(),
		})
	}

	resp := reactionChangeResponse{
		Changed:          change.Changed,
		Reactions:        change.Summary,
		HistoryMessageID: change.HistoryMessageID,
		Pushed:           pushed,
	}
	writeJSON(w, http.StatusOK, resp)

	// Notices are delivered after the response: a slow or unreachable broker
	// must not delay the committed write's response or its SSE update. The
	// rows are already persisted pending; a hub that cannot start the work
	// (shutting down) leaves them for the stuck-pending sweep.
	s.dispatchReactionNoticesAsync(conv, noticeJobs)
}

// reactionNoticeJob is one persisted pending notice row awaiting delivery.
type reactionNoticeJob struct {
	agent *store.Agent
	row   *store.Message
	event *webchat.ReactionEventRecord
}

// dispatchReactionNoticesAsync delivers each notice on its own tracked
// background goroutine (joined at shutdown with the auto-wake work), so
// recipients behind an unreachable broker do not wait on one another.
func (s *Server) dispatchReactionNoticesAsync(conv *store.Conversation, jobs []reactionNoticeJob) {
	for _, job := range jobs {
		started := s.autoWakeWork.goTracked(func(ctx context.Context) {
			// Delivery is best effort: a panic must not take the hub down.
			defer func() {
				if r := recover(); r != nil {
					slog.Error("reactions: panic delivering reaction notice",
						"message_id", job.row.ID, "panic_type", fmt.Sprintf("%T", r))
				}
			}()
			s.deliverReactionNotice(ctx, conv, job.agent, job.row, job.event)
		})
		if !started {
			slog.Warn("reactions: hub shutting down; notice left pending", "message_id", job.row.ID)
		}
	}
}

// authorizeAgentDMPeer mirrors authorizeDMPeer for an agent caller in a direct
// conversation: refuses suspended or missing user peers, refuses agent callers
// with MessageModeNone, and checks authorizeAgentMessage for agent peers.
func (s *Server) authorizeAgentDMPeer(ctx context.Context, agentIdent AgentIdentity, agent *store.Agent, key string) *chatSendError {
	kindA, idA, kindB, idB, err := messages.ParseDMKey(key)
	if err != nil {
		return chatSendBadRequest("invalid DM key format")
	}
	if canonical, cerr := messages.DMConversationKey(kindA, idA, kindB, idB); cerr != nil || canonical != key {
		return chatSendBadRequest("invalid DM key format")
	}
	peerKind, peerID := kindA, idA
	if kindA == "agent" && idA == agent.ID {
		peerKind, peerID = kindB, idB
	}

	switch peerKind {
	case "user":
		peer, err := s.store.GetUser(ctx, peerID)
		if err != nil || peer == nil {
			if err == nil || errors.Is(err, store.ErrNotFound) {
				return chatSendRefusedAsNotFound("Message")
			}
			slog.WarnContext(ctx, "reaction agent DM peer user lookup failed", "error", err)
			return newChatSendError(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		}
		if peer.Status == store.UserStatusSuspended {
			return chatSendRefusedAsNotFound("Message")
		}
		if agent.MessageMode == store.MessageModeNone {
			return agentReactionMessageDenied("agent messaging is disabled", agent, nil)
		}
		return nil
	case "agent":
		peerAgent, err := s.store.GetAgent(ctx, peerID)
		if err != nil || peerAgent == nil {
			if err == nil || errors.Is(err, store.ErrNotFound) {
				return chatSendRefusedAsNotFound("Message")
			}
			slog.WarnContext(ctx, "reaction agent DM peer agent lookup failed", "error", err)
			return newChatSendError(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		}
		allowed, reason, _ := s.authorizeAgentMessage(ctx, agentIdent, peerAgent, false)
		if !allowed {
			return agentReactionMessageDenied(reason, agent, peerAgent)
		}
		return nil
	default:
		return chatSendRefusedAsNotFound("Message")
	}
}

func agentReactionMessageDenied(reason string, senderAgent, peerAgent *store.Agent) *chatSendError {
	details := map[string]interface{}{
		"reason": mapReasonToCode(reason),
	}
	if senderAgent != nil {
		details["senderMode"] = senderAgent.MessageMode
	}
	if peerAgent != nil {
		details["recipientMode"] = peerAgent.MessageMode
	}
	return newChatSendError(http.StatusForbidden, ErrCodeMessageDenied, "Message delivery denied", details)
}

// handleGetConversationMessageReactions handles:
//   - GET /api/v1/conversations/{id}/messages/{messageId}/reactions
//
// Returns the full, uncapped reaction breakdown (every actor per emoji with
// reactedAt) for the target message. Gated behind web.chat_reactions; read
// authorization uses authorizeConversationMessageRead.
func (s *Server) handleGetConversationMessageReactions(w http.ResponseWriter, r *http.Request, conversationID, messageID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if !s.experimentEnabled(experiments.ChatReactions) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			experiments.ChatReactions+" is off; chat reactions are not enabled on this hub", nil)
		return
	}

	_, msg, ok := s.authorizeConversationMessageRead(w, r, conversationID, messageID)
	if !ok {
		return
	}
	if msg.Type == messages.TypeReactionNotice {
		NotFound(w, "Message")
		return
	}

	ctx := r.Context()
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	rs := messageReactionStoreFrom(wcs)
	if rs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Reactions are not available", nil)
		return
	}

	var viewerKind, viewerID string
	if identity := GetIdentityFromContext(ctx); identity != nil {
		viewerKind = normalizeFeedPrincipalKind(identity.Type())
		viewerID = identity.ID()
	}

	detail, err := rs.GetMessageReactionDetail(ctx, msg.ID, viewerKind, viewerID)
	if err != nil {
		writeErrorFromErr(w, err, "Message")
		return
	}
	if detail.Items == nil {
		detail.Items = []store.ReactionSummary{}
	}
	s.enrichReactionSummaries(ctx, []*store.MessageReactions{&detail})
	writeJSON(w, http.StatusOK, detail)
}

// noteMessageReactions populates Reactions and ReactionEvent on read routes
// (canonical conversation list/get and web chat history). It is a no-op when
// web.chat_reactions is off.
func (s *Server) noteMessageReactions(ctx context.Context, viewer Identity, items []store.Message) {
	if !s.experimentEnabled(experiments.ChatReactions) || len(items) == 0 {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	rs := messageReactionStoreFrom(wcs)
	if rs == nil {
		return
	}

	var viewerKind, viewerID string
	if viewer != nil {
		viewerKind = normalizeFeedPrincipalKind(viewer.Type())
		viewerID = viewer.ID()
	}

	msgIDs := make([]string, 0, len(items))
	reactionRowIDs := make([]string, 0)
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		if item.Type == messages.TypeReaction {
			reactionRowIDs = append(reactionRowIDs, item.ID)
		} else {
			msgIDs = append(msgIDs, item.ID)
		}
	}

	if len(msgIDs) > 0 {
		summaries, err := rs.ListMessageReactions(ctx, msgIDs, viewerKind, viewerID)
		if err != nil {
			slog.WarnContext(ctx, "noteMessageReactions: list message reactions failed", "error", err)
		} else if len(summaries) > 0 {
			ptrs := make([]*store.MessageReactions, 0, len(summaries))
			for i := range items {
				if sum, ok := summaries[items[i].ID]; ok {
					cp := sum
					items[i].Reactions = &cp
					ptrs = append(ptrs, items[i].Reactions)
				}
			}
			s.enrichReactionSummaries(ctx, ptrs)
		}
	}

	if len(reactionRowIDs) > 0 {
		events, err := rs.ListReactionEvents(ctx, reactionRowIDs)
		if err != nil {
			slog.WarnContext(ctx, "noteMessageReactions: list reaction events failed", "error", err)
			return
		}
		if len(events) == 0 {
			return
		}

		targetIDs := make([]string, 0, len(events))
		seenTarget := make(map[string]struct{}, len(events))
		for _, ev := range events {
			if ev.TargetMessageID == "" {
				continue
			}
			if _, ok := seenTarget[ev.TargetMessageID]; !ok {
				seenTarget[ev.TargetMessageID] = struct{}{}
				targetIDs = append(targetIDs, ev.TargetMessageID)
			}
		}

		var targets map[string]*store.Message
		if len(targetIDs) > 0 {
			var err error
			targets, err = s.store.GetMessagesByIDs(ctx, targetIDs)
			if err != nil {
				slog.WarnContext(ctx, "noteMessageReactions: load target messages failed", "error", err)
			}
		}
		var exts map[string]*WebChatMessageExt
		extsOK := false
		if len(targetIDs) > 0 && wcs != nil {
			var err error
			exts, err = wcs.GetMessageExts(ctx, targetIDs)
			if err != nil {
				slog.WarnContext(ctx, "noteMessageReactions: load target message extensions failed", "error", err)
			} else {
				extsOK = true
			}
		}

		userNames := &reactionUserNameCache{ctx: ctx, s: s}
		for i := range items {
			ev, ok := events[items[i].ID]
			if !ok {
				continue
			}
			view := &store.ReactionEventView{
				Op:              ev.Op,
				Emoji:           ev.Emoji,
				Name:            webchat.ReactionEmojiName(ev.Emoji),
				TargetMessageID: ev.TargetMessageID,
			}
			// Only expose target sender & excerpt if the target exists in the
			// same conversation (caller already authorized for this conversation)
			// and its extension lookup confirmed it is not soft-deleted (fail closed).
			if tMsg := targets[ev.TargetMessageID]; tMsg != nil &&
				tMsg.ConversationID == items[i].ConversationID &&
				extsOK && (exts[ev.TargetMessageID] == nil || exts[ev.TargetMessageID].DeletedAt == nil) {
				view.TargetSender = tMsg.Sender
				if strings.HasPrefix(tMsg.Sender, "user:") && tMsg.SenderID != "" {
					view.TargetSenderName = userNames.name(tMsg.SenderID)
				}
				view.TargetExcerpt = truncateReactionExcerpt(tMsg.Msg, reactionTargetExcerptMaxRunes)
			}
			items[i].ReactionEvent = view
		}
	}
}

// reactionUserNameCache resolves user display names once per distinct user
// within one read.
type reactionUserNameCache struct {
	ctx   context.Context
	s     *Server
	names map[string]string
}

func (c *reactionUserNameCache) name(userID string) string {
	if n, ok := c.names[userID]; ok {
		return n
	}
	if c.names == nil {
		c.names = make(map[string]string)
	}
	n := ""
	if u, err := c.s.store.GetUser(c.ctx, userID); err == nil && u != nil {
		n = u.DisplayName
	}
	c.names[userID] = n
	return n
}

// enrichReactionSummaries fills shortcode names and resolves live display names
// for actors (falling back to the stored actor_ref snapshot).
func (s *Server) enrichReactionSummaries(ctx context.Context, summaries []*store.MessageReactions) {
	if len(summaries) == 0 {
		return
	}
	userIDSet := make(map[string]struct{})
	agentIDSet := make(map[string]struct{})
	for _, sum := range summaries {
		if sum == nil {
			continue
		}
		for i := range sum.Items {
			if sum.Items[i].Name == "" {
				sum.Items[i].Name = webchat.ReactionEmojiName(sum.Items[i].Emoji)
			}
			for _, a := range sum.Items[i].Actors {
				switch a.Kind {
				case "user":
					if a.ID != "" {
						userIDSet[a.ID] = struct{}{}
					}
				case "agent":
					if a.ID != "" {
						agentIDSet[a.ID] = struct{}{}
					}
				}
			}
		}
	}

	var users map[string]*store.User
	if len(userIDSet) > 0 {
		ids := make([]string, 0, len(userIDSet))
		for id := range userIDSet {
			ids = append(ids, id)
		}
		var err error
		if users, err = s.store.GetUsersByIDs(ctx, ids); err != nil {
			slog.WarnContext(ctx, "enrichReactionSummaries: user lookup failed", "error", err)
		}
	}
	var agents map[string]*store.Agent
	if len(agentIDSet) > 0 {
		ids := make([]string, 0, len(agentIDSet))
		for id := range agentIDSet {
			ids = append(ids, id)
		}
		var err error
		if agents, err = s.store.GetAgentsByIDs(ctx, ids); err != nil {
			slog.WarnContext(ctx, "enrichReactionSummaries: agent lookup failed", "error", err)
		}
	}

	for _, sum := range summaries {
		if sum == nil {
			continue
		}
		for i := range sum.Items {
			for j := range sum.Items[i].Actors {
				a := &sum.Items[i].Actors[j]
				switch a.Kind {
				case "user":
					if u := users[a.ID]; u != nil {
						if u.DisplayName != "" {
							a.Name = u.DisplayName
						} else if u.Email != "" {
							a.Name = u.Email
						}
					}
				case "agent":
					if ag := agents[a.ID]; ag != nil {
						if ag.Name != "" {
							a.Name = ag.Name
						} else if ag.Slug != "" {
							a.Name = ag.Slug
						}
					}
				}
			}
		}
	}
}

func truncateReactionExcerpt(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

func reactionAgentLabel(ag *store.Agent, fallbackID string) string {
	if ag != nil {
		if ag.Slug != "" {
			return ag.Slug
		}
		if ag.Name != "" {
			return ag.Name
		}
		if ag.ID != "" {
			return ag.ID
		}
	}
	return fallbackID
}

func shortReactionTargetID(id string) string {
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}

func formatReactionNoticeBody(displayActor string, op store.ReactionOp, glyph, emojiName, targetID string, isTargetSender bool, excerpt string) string {
	verb, prep := "reacted", "to"
	if op == store.ReactionOpRemove {
		verb, prep = "removed", "from"
	}
	shortID := shortReactionTargetID(targetID)
	targetDesc := "a message you received " + shortID
	if isTargetSender {
		targetDesc = "your message " + shortID
	}
	body := fmt.Sprintf("%s %s %s (%s) %s %s", displayActor, verb, glyph, emojiName, prep, targetDesc)
	if excerpt != "" {
		body += fmt.Sprintf(" %q", excerpt)
	}
	return body
}

// computeReactionNoticeRecipients computes the push recipient set for a
// reaction on targetMsg per design §3.9 (F2):
//  1. targetMsg's sender, if it is an agent; plus
//  2. every agent recorded in webchat_message_recipient for targetMsg.ID
//     (falling back to targetMsg's agent Recipient for older messages);
//  3. minus the reactor, minus duplicates, minus agents the reactor may not
//     message (reported in unauthorizedPushed with state "unauthorized").
func (s *Server) computeReactionNoticeRecipients(
	ctx context.Context,
	callerIdentity Identity,
	actor store.ReactionActor,
	op store.ReactionOp,
	displayActor, glyph, emojiName string,
	targetMsg *store.Message,
	wcs WebChatStore,
) ([]store.ReactionNoticeRecipient, map[string]*store.Agent, []reactionPushedEntry) {
	if targetMsg == nil {
		return nil, nil, nil
	}

	candIDs := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	addCandidate := func(id string) {
		if id == "" {
			return
		}
		if actor.Kind == "agent" && id == actor.ID {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		candIDs = append(candIDs, id)
	}

	// 1. Target's agent sender.
	targetSenderIsAgent := strings.HasPrefix(targetMsg.Sender, "agent:") && targetMsg.SenderID != ""
	if targetSenderIsAgent {
		addCandidate(targetMsg.SenderID)
	}

	// 2. Agents that received targetMsg (recorded table, fallback to Recipient).
	var recorded []webchat.MessageRecipient
	if rs := messageReactionStoreFrom(wcs); rs != nil {
		var err error
		recorded, err = rs.ListMessageRecipients(ctx, targetMsg.ID)
		if err != nil {
			slog.WarnContext(ctx, "computeReactionNoticeRecipients: list message recipients failed",
				"message_id", targetMsg.ID, "error", err)
		}
	}
	if len(recorded) > 0 {
		for _, r := range recorded {
			addCandidate(r.AgentID)
		}
	} else if strings.HasPrefix(targetMsg.Recipient, "agent:") &&
		targetMsg.DispatchState != store.MessageDispatchFailed &&
		targetMsg.DispatchState != store.MessageDispatchNoRecipient {
		if targetMsg.RecipientID != "" {
			addCandidate(targetMsg.RecipientID)
		} else if targetMsg.AgentID != "" {
			addCandidate(targetMsg.AgentID)
		}
	}

	if len(candIDs) == 0 {
		return nil, nil, nil
	}

	agentsByID, err := s.store.GetAgentsByIDs(ctx, candIDs)
	if err != nil {
		slog.WarnContext(ctx, "computeReactionNoticeRecipients: get agents failed", "error", err)
		return nil, nil, nil
	}

	var (
		recipients         []store.ReactionNoticeRecipient
		unauthorizedPushed []reactionPushedEntry
		recipientAgents    = make(map[string]*store.Agent, len(candIDs))
	)
	for _, id := range candIDs {
		ag := agentsByID[id]
		if ag == nil || !ag.DeletedAt.IsZero() {
			continue
		}
		allowed, _, _ := s.authorizeAgentMessage(ctx, callerIdentity, ag, false)
		if !allowed {
			unauthorizedPushed = append(unauthorizedPushed, reactionPushedEntry{
				Agent: reactionAgentLabel(ag, id),
				State: "unauthorized",
			})
			continue
		}
		slug := ag.Slug
		if slug == "" {
			slug = ag.ID
		}
		isSender := targetSenderIsAgent && ag.ID == targetMsg.SenderID
		// Stored fallback body carries no target content (design §3.3.1, §4.10);
		// the delivery-time excerpt is added during dispatch/redrive.
		storedBody := formatReactionNoticeBody(displayActor, op, glyph, emojiName, targetMsg.ID, isSender, "")
		recipients = append(recipients, store.ReactionNoticeRecipient{
			AgentID:   ag.ID,
			Recipient: "agent:" + slug,
			Body:      storedBody,
		})
		recipientAgents[ag.ID] = ag
	}
	return recipients, recipientAgents, unauthorizedPushed
}

// deliverReactionNotice enriches and dispatches one persisted
// TypeReactionNotice row via holdOrDispatch (through dispatchActionResponse),
// returning its truthful dispatch state for ReactionChangeResponse.pushed.
func (s *Server) deliverReactionNotice(
	ctx context.Context,
	conv *store.Conversation,
	target *store.Agent,
	noticeRow *store.Message,
	ev *webchat.ReactionEventRecord,
) string {
	if target == nil || noticeRow == nil {
		return store.MessageDispatchFailed
	}
	_, sm, err := storedMessageDispatch(ctx, noticeRow)
	if err != nil {
		slog.WarnContext(ctx, "deliverReactionNotice: rebuild stored message failed",
			"message_id", noticeRow.ID, "error", err)
		_ = s.markFailed(ctx, noticeRow.ID, err.Error())
		return store.MessageDispatchFailed
	}
	if err := s.enrichReactionNoticeForDelivery(ctx, noticeRow, sm, ev); err != nil {
		slog.WarnContext(ctx, "deliverReactionNotice: enrich reaction notice failed",
			"message_id", noticeRow.ID, "error", err)
	}
	var convRes *messaging.ConversationResult
	if conv != nil {
		convRes = &messaging.ConversationResult{
			ConversationID: conv.ID,
			ExternalRef:    conv.ExternalRef,
			Kind:           conv.Kind,
			Surface:        conv.Surface,
			DisplayName:    conv.DisplayName,
		}
	}
	sm.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:     noticeRow.ID,
		ConvResult:    convRes,
		Msg:           sm,
		CreatedAt:     noticeRow.CreatedAt,
		FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, target, noticeRow.ID),
	})

	metaCopy := make(map[string]string, len(sm.Metadata))
	for k, v := range sm.Metadata {
		metaCopy[k] = v
	}
	held, derr := s.dispatchActionResponse(ctx, actionResponse{
		Asker:                   target,
		Message:                 noticeRow,
		Text:                    sm.Msg,
		Structured:              sm,
		MarkDispatchedOnSuccess: true,
		PopulateMeta: func(md map[string]string) {
			for k, v := range metaCopy {
				md[k] = v
			}
		},
		LogPrefix: "reactions",
		Label:     "reaction notice",
	})
	if derr != nil {
		return store.MessageDispatchFailed
	}
	if cur, gerr := s.store.GetMessage(ctx, noticeRow.ID); gerr == nil && cur != nil && cur.DispatchState != "" {
		return cur.DispatchState
	}
	if held {
		return store.MessageDispatchAwaitingSession
	}
	if s.GetDispatcher() == nil {
		return store.MessageDispatchPending
	}
	return store.MessageDispatchDispatched
}

// enrichHeldReactionNotice reconstructs reaction_* metadata and the
// delivery-time target excerpt when a held/pending TypeReactionNotice row is
// redriven (design §3.7 & §3.9).
func (s *Server) enrichHeldReactionNotice(ctx context.Context, row *store.Message, sm *messages.StructuredMessage) error {
	return s.enrichReactionNoticeForDelivery(ctx, row, sm, nil)
}

// enrichReactionNoticeForDelivery populates reaction_* metadata and formats
// sm.Msg with a delivery-time target excerpt (omitted if the target was
// deleted or is unreadable). Shared by live dispatch and hold redrive.
func (s *Server) enrichReactionNoticeForDelivery(
	ctx context.Context,
	row *store.Message,
	sm *messages.StructuredMessage,
	preloaded *webchat.ReactionEventRecord,
) error {
	if row == nil || sm == nil {
		return nil
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	ev := preloaded
	if ev == nil {
		rs := messageReactionStoreFrom(wcs)
		if rs == nil {
			return nil
		}
		events, err := rs.ListReactionEvents(ctx, []string{row.ID})
		if err != nil {
			return fmt.Errorf("reaction event lookup: %w", err)
		}
		rec, ok := events[row.ID]
		if !ok {
			return nil
		}
		ev = &rec
	}

	emojiName := webchat.ReactionEmojiName(ev.Emoji)
	sm.Metadata = messaging.StripReservedMetadata(sm.Metadata)
	if sm.Metadata == nil {
		sm.Metadata = make(map[string]string, 5)
	}
	sm.Metadata[messages.MetadataReactionOp] = ev.Op
	sm.Metadata[messages.MetadataReactionEmoji] = ev.Emoji
	sm.Metadata[messages.MetadataReactionName] = emojiName
	sm.Metadata[messages.MetadataReactionTargetID] = ev.TargetMessageID
	sm.Metadata[messages.MetadataReactionEventID] = ev.EventID

	// Resolve live reactor display name (falling back to stored Sender ref).
	displayActor := strings.TrimPrefix(strings.TrimPrefix(row.Sender, "user:"), "agent:")
	switch ev.ActorKind {
	case "user":
		if ev.ActorID != "" {
			if u, uerr := s.store.GetUser(ctx, ev.ActorID); uerr == nil && u != nil {
				if u.DisplayName != "" {
					displayActor = u.DisplayName
				} else if u.Email != "" {
					displayActor = u.Email
				}
			}
		}
	case "agent":
		if ev.ActorID != "" {
			if ag, aerr := s.store.GetAgent(ctx, ev.ActorID); aerr == nil && ag != nil {
				if ag.Name != "" {
					displayActor = ag.Name
				} else if ag.Slug != "" {
					displayActor = ag.Slug
				}
			}
		}
	}

	// Compute delivery-time excerpt from the live target; omit if missing,
	// cross-conversation, or soft-deleted (fail closed on ext lookup error).
	var (
		isTargetSender bool
		excerpt        string
	)
	if ev.TargetMessageID != "" {
		tMsg, terr := s.store.GetMessage(ctx, ev.TargetMessageID)
		if terr != nil && !errors.Is(terr, store.ErrNotFound) {
			return fmt.Errorf("reaction target lookup: %w", terr)
		}
		if tMsg != nil && tMsg.ConversationID == row.ConversationID {
			isTargetSender = strings.HasPrefix(tMsg.Sender, "agent:") && tMsg.SenderID == row.RecipientID
			if wcs != nil {
				ext, extErr := wcs.GetMessageExt(ctx, tMsg.ID)
				if extErr != nil {
					return fmt.Errorf("reaction target ext lookup: %w", extErr)
				}
				if ext == nil || ext.DeletedAt == nil {
					excerpt = truncateReactionExcerpt(tMsg.Msg, reactionTargetExcerptMaxRunes)
				}
			} else {
				excerpt = truncateReactionExcerpt(tMsg.Msg, reactionTargetExcerptMaxRunes)
			}
		}
	}

	sm.Msg = formatReactionNoticeBody(
		displayActor,
		store.ReactionOp(ev.Op),
		ev.Emoji,
		emojiName,
		ev.TargetMessageID,
		isTargetSender,
		excerpt,
	)
	return nil
}
