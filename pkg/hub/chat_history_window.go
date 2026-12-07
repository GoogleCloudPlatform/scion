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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Chat trigger history window bounds and audit constants (ptone/scion#10794, H1;
// 994-rescope §6.7 / §6.11).
const (
	MaxTriggerChatHistoryMessages  = 50
	MaxTriggerChatHistorySince     = 24 * time.Hour
	TriggerChatHistoryReserveBytes = 4 * 1024

	// Closed-set content-free reason_class values for trigger.chat.history_denied.
	chatHistoryDeniedNotParticipant = "not_participant"
	chatHistoryDeniedReadDenied     = "read_denied"
	chatHistoryDeniedStoreError     = "store_error"
)

// validateMessageHistorySpec validates an authored MessageHistorySpec for a
// trigger message action. Returns a normalized copy or a validation error.
func validateMessageHistorySpec(spec *MessageHistorySpec, sourceKind string) (*MessageHistorySpec, error) {
	if spec == nil {
		return nil, nil
	}
	if sourceKind != store.TriggerSourceKindChat {
		return nil, fmt.Errorf("action.history is only supported for chat-source triggers")
	}
	sinceStr := strings.TrimSpace(spec.Since)
	if spec.Messages == 0 && sinceStr == "" {
		return nil, fmt.Errorf("action.history must specify messages (1..%d) and/or since (<= %s)", MaxTriggerChatHistoryMessages, MaxTriggerChatHistorySince)
	}
	if spec.Messages < 0 || spec.Messages > MaxTriggerChatHistoryMessages {
		return nil, fmt.Errorf("action.history.messages must be between 1 and %d", MaxTriggerChatHistoryMessages)
	}
	if sinceStr != "" {
		d, err := time.ParseDuration(sinceStr)
		if err != nil {
			return nil, fmt.Errorf("invalid action.history.since duration %q: %w", sinceStr, err)
		}
		if d <= 0 || d > MaxTriggerChatHistorySince {
			return nil, fmt.Errorf("action.history.since must be > 0 and <= %s", MaxTriggerChatHistorySince)
		}
	}
	return &MessageHistorySpec{
		Messages: spec.Messages,
		Since:    sinceStr,
	}, nil
}

// emitChatHistoryDeniedAudit logs a content-free trigger.chat.history_denied
// WARN record carrying closed-set reason_class and identifiers only (never
// message body text).
func emitChatHistoryDeniedAudit(ctx context.Context, reasonClass, eventID, fireID, convID, targetAgentID string) {
	slog.WarnContext(ctx, "trigger.chat.history_denied",
		"event", "trigger.chat.history_denied",
		"reason_class", reasonClass,
		"event_id", eventID,
		"fire_id", fireID,
		"conversation_id", convID,
		"target_agent_id", targetAgentID,
	)
}

// auditOfflineStartHistoryDenied emits the content-free
// trigger.chat.history_denied audit with reason_class=not_participant when an
// offline:start message action with a configured history window starts a new
// agent on a chat-source event (ptone/scion#10794, arch §6.14 / sec10794 Info
// pin). Named without the word "Trigger" so action_message.go satisfies
// TestFireCoreContainment.
func auditOfflineStartHistoryDenied(
	ctx context.Context,
	payload MessageEventPayload,
	req hubfire.FireRequest,
	targetAgentID string,
) {
	if payload.History == nil || req.Event == nil || req.Event.SourceKind != store.TriggerSourceKindChat {
		return
	}
	emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedNotParticipant, req.Event.ID, req.Authority.FireID, req.Event.SourceID, targetAgentID)
}

// extractTriggerChatMessageID reads message.id from the stored TriggerChat
// facts snapshot JSON when present.
func extractTriggerChatMessageID(factsJSON []byte) string {
	if len(factsJSON) == 0 {
		return ""
	}
	var parsed struct {
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	if err := json.Unmarshal(factsJSON, &parsed); err != nil {
		return ""
	}
	return parsed.Message.ID
}

// parseChatHistorySender splits a persisted store.Message.Sender ("user:alice",
// "agent:helper", etc.) into (sender_kind, sender_slug) without exposing
// principal IDs.
func parseChatHistorySender(sender string) (kind, slug string) {
	if idx := strings.IndexByte(sender, ':'); idx > 0 {
		return sender[:idx], sender[idx+1:]
	}
	if sender != "" {
		return "unknown", sender
	}
	return "unknown", ""
}

// collectHistoryAttachmentNames extracts unique attachment names only (never
// IDs, paths, or artifact refs) from a store.Message populated via
// noteMessageAttachments / appendLegacyMessageAttachments.
func collectHistoryAttachmentNames(msg store.Message) []string {
	if len(msg.Attachments) == 0 && len(msg.DeferredAttachments) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(msg.Attachments)+len(msg.DeferredAttachments))
	var names []string
	for _, a := range msg.Attachments {
		if a.Name == "" {
			continue
		}
		if _, ok := seen[a.Name]; !ok {
			seen[a.Name] = struct{}{}
			names = append(names, a.Name)
		}
	}
	for _, da := range msg.DeferredAttachments {
		if da.Name == "" {
			continue
		}
		if _, ok := seen[da.Name]; !ok {
			seen[da.Name] = struct{}{}
			names = append(names, da.Name)
		}
	}
	return names
}

// attachDispatchedChatHistory resolves the preceding conversation history
// window at fire/redrive time under the target agent's own read visibility +
// conversation participation (ptone/scion#10794, H1; 994-rescope §6.11),
// attaches it to structuredMsg.Event's external_payload.history[], and returns
// content-free metrics (included, bytes, truncated) for the fire row.
//
// Named without the word "Trigger" so action_message.go satisfies
// TestFireCoreContainment.
func attachDispatchedChatHistory(
	ctx context.Context,
	s *Server,
	target *store.Agent,
	payload MessageEventPayload,
	req hubfire.FireRequest,
	structuredMsg *messages.StructuredMessage,
) (included int, historyBytes int, truncated bool) {
	if payload.History == nil || req.Event == nil || req.Event.SourceKind != store.TriggerSourceKindChat {
		return 0, 0, false
	}
	if s == nil || s.store == nil || target == nil || structuredMsg == nil || len(structuredMsg.Event) == 0 {
		return 0, 0, false
	}

	ev := req.Event
	convID := ev.SourceID
	fireID := req.Authority.FireID
	if convID == "" {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}

	// 1. Load conversation.
	conv, err := s.store.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		} else {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
		}
		return 0, 0, false
	}
	if conv == nil || conv.DeletedAt != nil {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}

	// 2. Guard deleted target, strip any caller authz memo from ctx
	//    (maskAllAuthzMemo), construct target agent's Identity from the
	//    persisted agent record (never from request context), and check BOTH
	//    read authorization and conversation participation (§6.11 Ruling 1(a)).
	if !target.DeletedAt.IsZero() {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}
	if s.authzService == nil {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}
	cleanCtx := maskAllAuthzMemo(ctx)
	scopes, scopeErr := s.authzService.CeilingFilteredAgentScopes(cleanCtx, target, s.authzService.MintCandidateScopes(target))
	if scopeErr != nil {
		if _, structural := ceilingDenyCauseForError(scopeErr); structural {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		} else {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
		}
		return 0, 0, false
	}
	ancestry := make([]string, len(target.Ancestry))
	copy(ancestry, target.Ancestry)
	targetIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: target.ID},
		ProjectID: target.ProjectID,
		Scopes:    scopes,
		Ancestry:  ancestry,
	}}
	targetCtx := contextWithIdentity(cleanCtx, targetIdent)

	if authErr := s.authorizeConversationReadChecked(targetCtx, targetIdent, inboxCredentialAgent, nil, conv); authErr != nil {
		var denial *convReadDenial
		if errors.As(authErr, &denial) && denial.storeErr != nil {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
		} else {
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedReadDenied, ev.ID, fireID, convID, target.ID)
		}
		return 0, 0, false
	}

	isPart, partErr := isConversationParticipant(targetCtx, s.store, conv.ID, "agent", target.ID)
	if partErr != nil {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}
	if !isPart {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedNotParticipant, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}

	// 3. Single conversation-scoped ListMessages read with message-list exclusions.
	maxCount := payload.History.Messages
	if maxCount <= 0 || maxCount > MaxTriggerChatHistoryMessages {
		maxCount = MaxTriggerChatHistoryMessages
	}
	cutoff := ev.OccurredAt
	if cutoff.IsZero() {
		cutoff = time.Now().UTC()
	}

	// Message-list parity notes (994-rescope §6.12 N1):
	//   - Policy-rejected messages are refused pre-persist (422) and never stored.
	//   - store.Message has no soft-deletion marker; deleted messages are hard-deleted.
	//   - Held rows (HoldKind) are real messages in conversation listings; we
	//     intentionally exclude all awaiting_session rows in-memory below (covering
	//     all hold kinds: session, ready, and suspended) so undelivered held
	//     messages do not appear prematurely, making this exclusion set a superset
	//     of both handleConvListMessages and chat-v2 handleConversationHistory.
	//   - Reaction (TypeReaction), reaction-notice (TypeReactionNotice), system
	//     (TypeSystem), and fanout-copy rows are excluded.
	filter := store.MessageFilter{
		ConversationID:      conv.ID,
		ExcludeTypes:        []string{messages.TypeReaction, messages.TypeReactionNotice, messages.TypeSystem},
		ExcludeFanoutCopies: true,
		Before:              cutoff.Add(time.Microsecond),
	}
	if payload.History.Since != "" {
		d, dErr := time.ParseDuration(payload.History.Since)
		if dErr != nil || d <= 0 || d > MaxTriggerChatHistorySince {
			// Fail closed on corrupt/out-of-range stored history.since; never fall back to maxCount (sec L3).
			emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
			return 0, 0, false
		}
		filter.After = cutoff.Add(-d)
	}

	// Fetch a small buffer above maxCount in ONE read to absorb up to a few
	// in-memory exclusions (triggering message at same microsecond, held rows)
	// without issuing a second store read.
	listRes, listErr := s.store.ListMessages(targetCtx, filter, store.ListOptions{
		Limit:          maxCount + 10,
		SkipTotalCount: true,
	})
	if listErr != nil {
		emitChatHistoryDeniedAudit(ctx, chatHistoryDeniedStoreError, ev.ID, fireID, convID, target.ID)
		return 0, 0, false
	}

	trigMsgID := extractTriggerChatMessageID(ev.FactsJSON)
	eligible := make([]store.Message, 0, len(listRes.Items))
	for _, m := range listRes.Items {
		if trigMsgID != "" && m.ID == trigMsgID {
			continue
		}
		if !cutoff.IsZero() && m.CreatedAt.After(cutoff) {
			continue
		}
		if m.Type == messages.TypeSystem || m.Type == messages.TypeReaction || m.Type == messages.TypeReactionNotice || m.FanoutCopy {
			continue
		}
		if m.DispatchState == store.MessageDispatchAwaitingSession {
			continue
		}
		eligible = append(eligible, m)
	}

	var omitted int
	if len(eligible) > maxCount {
		// When only `since` was set (no explicit messages limit) and the window
		// exceeded MaxTriggerChatHistoryMessages, record truncation.
		if payload.History.Messages == 0 {
			omitted += len(eligible) - maxCount
			truncated = true
		}
		eligible = eligible[:maxCount]
	}

	// Populate attachment names under targetCtx (respecting target read visibility).
	if len(eligible) > 0 {
		s.noteMessageAttachments(targetCtx, eligible)
		s.appendLegacyMessageAttachments(targetCtx, eligible)
	}

	// 4. Budget calculation (§6.11 Ruling 3):
	//    history_budget = maxHeadlessEventFileBytes - bytes(envelope+facts) - 4 KiB (floor 0)
	var body messaging.EventBody
	if err := json.Unmarshal(structuredMsg.Event, &body); err != nil {
		return 0, 0, false
	}
	baseBytes := len(structuredMsg.Event)
	historyBudget := maxHeadlessEventFileBytes - baseBytes - TriggerChatHistoryReserveBytes
	if historyBudget < 0 {
		historyBudget = 0
	}

	// Fill newest-first (eligible is already newest-first from ListMessages desc)
	// and drop oldest-first once the budget is reached.
	keptNewestFirst := make([]messaging.ChatHistoryEntry, 0, len(eligible))
	usedBytes := 2 // JSON array brackets "[]"
	for i, m := range eligible {
		senderKind, senderSlug := parseChatHistorySender(m.Sender)
		truncBody, _, _ := rulefacts.TruncateBodyUTF8(m.Msg, rulefacts.MaxBodyBytes)
		entry := messaging.ChatHistoryEntry{
			SenderKind:  senderKind,
			SenderSlug:  senderSlug,
			CreatedAt:   m.CreatedAt.UTC().Format(time.RFC3339),
			Body:        truncBody,
			Attachments: collectHistoryAttachmentNames(m),
		}
		entryJSON, mErr := json.Marshal(entry)
		if mErr != nil {
			continue
		}
		addBytes := len(entryJSON)
		if len(keptNewestFirst) > 0 {
			addBytes++ // comma
		}
		if usedBytes+addBytes <= historyBudget {
			keptNewestFirst = append(keptNewestFirst, entry)
			usedBytes += addBytes
		} else {
			omitted += len(eligible) - i
			truncated = true
			break
		}
	}

	// Reverse to chronological order (oldest -> newest).
	kept := make([]messaging.ChatHistoryEntry, len(keptNewestFirst))
	for i := range keptNewestFirst {
		kept[len(keptNewestFirst)-1-i] = keptNewestFirst[i]
	}

	if body.External == nil {
		body.External = &messaging.ExternalPayload{
			Verified: verifiedLabelForFireEvent(ev),
		}
	}
	body.External.History = &kept
	if truncated {
		body.External.Truncated = true
		body.External.HistoryOmittedCount = omitted
	}

	updatedEvent, mErr := json.Marshal(body)
	if mErr != nil {
		return 0, 0, false
	}
	structuredMsg.Event = updatedEvent

	if len(kept) > 0 {
		if histJSON, hErr := json.Marshal(kept); hErr == nil {
			historyBytes = len(histJSON)
		}
	}
	return len(kept), historyBytes, truncated
}
