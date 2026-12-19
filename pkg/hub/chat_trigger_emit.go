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
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// chatTriggerEmitInput carries the authenticated principal, persisted message
// identity/body ([D2]), conversation ID, mentions, and delivery metadata for
// the single group-conversation post-persist emission adapter (R4-1 §3.4,
// triggers-arch GO #5).
type chatTriggerEmitInput struct {
	ProjectID       string
	ConversationID  string
	MessageID       string
	CreatedAt       time.Time
	MessageType     string
	Body            string // persisted storeMsg.Msg [D2]
	HasChoices      bool
	Urgent          bool
	AttachmentCount int
	ArtifactCount   int

	// Authenticated principal ONLY (R1 §0b: never from untrusted request fields).
	SenderKind      string // "user" | "agent"
	SenderID        string
	SenderSlug      string
	SenderName      string
	SenderProjectID string
	SenderAgent     *store.Agent
	// IsBridgeSender MUST be set ONLY from hub-verified broker HMAC identity,
	// never from request fields or metadata (v1 §3.3a, arch-go-v1 pin (c)).
	IsBridgeSender bool

	// Optional recipient for #9950 self-delivery check and single-recipient
	// event.target projection (arch-go-v1: RecipientAgent is populated iff the
	// delivery unit has exactly ONE recipient principal).
	RecipientKind  string
	RecipientID    string
	RecipientAgent *store.Agent
	Delegated      bool
	// SelfDelivery carries a pre-computed #9950 self-delivery classification
	// on the delivery unit (e.g. scheduledMessageSelfDelivery); checked before
	// any store read.
	SelfDelivery bool

	// Delivery routing metadata.
	DeliverySurface string
	DeliveryVia     string
	Copy            bool

	// Dedup metadata: FanoutCopy=true skips emission before any store read when
	// the primary row already emitted for this conversation; DedupKey optionally
	// overrides MessageID as the canonical (source_kind, source_id, dedup_key) key.
	FanoutCopy bool
	DedupKey   string

	// Resolved mention IDs.
	MentionAgentIDs []string
	MentionUserIDs  []string

	// Optional structured reaction metadata (A4).
	Reaction *rulefacts.ReactionInput
}

// chatTriggerRateLimiter enforces per-conversation, per-agent (direct DMs), and
// per-project token-bucket rate limits on chat trigger event emission.
type chatTriggerRateLimiter struct {
	mu           sync.Mutex
	convBuckets  map[string]*chatTokenBucket
	agentBuckets map[string]*chatTokenBucket
	projBuckets  map[string]*chatTokenBucket
	lastPrune    time.Time
}

type chatTokenBucket struct {
	tokens    float64
	lastCheck time.Time
	rate      float64
	burst     int
}

func (b *chatTokenBucket) previewRefill(now time.Time) (tokens float64, lastCheck time.Time, ok bool) {
	if b.burst < 1 {
		return 0, b.lastCheck, false
	}
	if b.lastCheck.IsZero() {
		return float64(b.burst), now, true
	}
	tokens = b.tokens
	lastCheck = b.lastCheck
	if elapsed := now.Sub(b.lastCheck).Seconds(); elapsed > 0 {
		tokens += elapsed * b.rate
		if tokens > float64(b.burst) {
			tokens = float64(b.burst)
		}
		lastCheck = now
	}
	return tokens, lastCheck, tokens >= 1.0
}

// allow checks all applicable buckets in order (conv -> agent -> project)
// before consuming any token (R-P3-4 / SEC3-5.1). Group events pass agentID == ""
// and never touch agentBuckets. On denial, returns (false, scope) with zero
// tokens consumed from any bucket.
func (l *chatTriggerRateLimiter) allow(convID, agentID, projectID string, now time.Time) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.convBuckets == nil {
		l.convBuckets = make(map[string]*chatTokenBucket)
		l.agentBuckets = make(map[string]*chatTokenBucket)
		l.projBuckets = make(map[string]*chatTokenBucket)
		l.lastPrune = now
	}
	if now.Sub(l.lastPrune) >= trigger.LimiterMaxAge {
		for k, b := range l.convBuckets {
			if now.Sub(b.lastCheck) >= trigger.LimiterMaxAge {
				delete(l.convBuckets, k)
			}
		}
		for k, b := range l.agentBuckets {
			if now.Sub(b.lastCheck) >= trigger.LimiterMaxAge {
				delete(l.agentBuckets, k)
			}
		}
		for k, b := range l.projBuckets {
			if now.Sub(b.lastCheck) >= trigger.LimiterMaxAge {
				delete(l.projBuckets, k)
			}
		}
		l.lastPrune = now
	}

	// Phase 1: check all applicable buckets without consuming or inserting.
	cb := l.convBuckets[convID]
	cbNew := false
	if cb == nil {
		if len(l.convBuckets) >= trigger.LimiterMaxEntries {
			return false, "conversation"
		}
		cb = &chatTokenBucket{rate: trigger.PerEndpointRatePerSecond, burst: trigger.PerEndpointBurst}
		cbNew = true
	}
	cbTokens, cbCheck, ok := cb.previewRefill(now)
	if !ok {
		return false, "conversation"
	}

	var (
		ab       *chatTokenBucket
		abNew    bool
		abTokens float64
		abCheck  time.Time
	)
	if agentID != "" {
		ab = l.agentBuckets[agentID]
		if ab == nil {
			if len(l.agentBuckets) >= trigger.LimiterMaxEntries {
				return false, "agent"
			}
			ab = &chatTokenBucket{rate: trigger.PerAgentChatDirectRatePerSecond, burst: trigger.PerAgentChatDirectBurst}
			abNew = true
		}
		abTokens, abCheck, ok = ab.previewRefill(now)
		if !ok {
			return false, "agent"
		}
	}

	pb := l.projBuckets[projectID]
	pbNew := false
	if pb == nil {
		if len(l.projBuckets) >= trigger.LimiterMaxEntries {
			return false, "project"
		}
		pb = &chatTokenBucket{rate: trigger.PerProjectVerifiedRatePerSecond, burst: trigger.PerProjectVerifiedBurst}
		pbNew = true
	}
	pbTokens, pbCheck, ok := pb.previewRefill(now)
	if !ok {
		return false, "project"
	}

	// Phase 2: all applicable buckets allow; commit insertions and consume 1 token each.
	if cbNew {
		l.convBuckets[convID] = cb
	}
	cb.tokens = cbTokens - 1.0
	cb.lastCheck = cbCheck

	if agentID != "" {
		if abNew {
			l.agentBuckets[agentID] = ab
		}
		ab.tokens = abTokens - 1.0
		ab.lastCheck = abCheck
	}

	if pbNew {
		l.projBuckets[projectID] = pb
	}
	pb.tokens = pbTokens - 1.0
	pb.lastCheck = pbCheck

	return true, ""
}

// mapHubConversationKind maps hub conversation kind spellings (e.g. "dm") to
// the closed rulefacts contract enum ("direct" | "group") per R1 §0b.
func mapHubConversationKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "dm", "direct":
		return "direct"
	case "group", "topic", "thread":
		return "group"
	default:
		return strings.TrimSpace(raw)
	}
}

func mapHubConversationSurface(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "web" {
		return "native"
	}
	return s
}

// resolveChatTriggerAddressee computes the authoritative addressee list for a
// chat trigger event from stored conversation/participant rows and resolved
// mentions (single decision point for multi-mention policy: all active
// mentioned agents in mention order, deduplicated; otherwise default_agent if
// active participant; otherwise none).
func resolveChatTriggerAddressee(
	mappedKind string,
	recipientKind, recipientID string,
	mentionAgentIDs []string,
	activeAgentIDs []string,
	defaultAgentID string,
) *rulefacts.AddresseeFacts {
	if mappedKind == "direct" {
		if recipientKind == "agent" && recipientID != "" {
			return &rulefacts.AddresseeFacts{
				AgentIDs: []string{recipientID},
				Basis:    rulefacts.AddresseeBasisDMPeer,
			}
		}
		return &rulefacts.AddresseeFacts{AgentIDs: []string{}, Basis: rulefacts.AddresseeBasisNone}
	}

	activeAgents := make(map[string]struct{}, len(activeAgentIDs))
	for _, id := range activeAgentIDs {
		if id != "" {
			activeAgents[id] = struct{}{}
		}
	}

	seenMentions := make(map[string]struct{}, len(mentionAgentIDs))
	uniqueMentions := make([]string, 0, len(mentionAgentIDs))
	activeMentions := make([]string, 0, len(mentionAgentIDs))
	for _, id := range mentionAgentIDs {
		if id == "" {
			continue
		}
		if _, dup := seenMentions[id]; dup {
			continue
		}
		seenMentions[id] = struct{}{}
		uniqueMentions = append(uniqueMentions, id)
		if _, active := activeAgents[id]; active {
			activeMentions = append(activeMentions, id)
		}
	}

	if len(uniqueMentions) > 0 {
		if len(activeMentions) > 0 {
			const maxChatTriggerMentionAddressees = 1 + messages.MaxMentionRecipients
			if len(activeMentions) > maxChatTriggerMentionAddressees {
				activeMentions = activeMentions[:maxChatTriggerMentionAddressees]
			}
			return &rulefacts.AddresseeFacts{
				AgentIDs: activeMentions,
				Basis:    rulefacts.AddresseeBasisMention,
			}
		}
		return &rulefacts.AddresseeFacts{AgentIDs: []string{}, Basis: rulefacts.AddresseeBasisNone}
	}

	if defaultAgentID != "" {
		if _, active := activeAgents[defaultAgentID]; active {
			return &rulefacts.AddresseeFacts{
				AgentIDs: []string{defaultAgentID},
				Basis:    rulefacts.AddresseeBasisDefaultAgent,
			}
		}
	}
	return &rulefacts.AddresseeFacts{AgentIDs: []string{}, Basis: rulefacts.AddresseeBasisNone}
}

// emitChatTriggerEvent is the single R4-1 post-persist emission adapter for
// group conversation posts (v1 §3.4, triggers-arch GO #2/#5):
//   - Checks hub.triggers + hub.chat_triggers FIRST (zero store reads when off).
//   - Enforces #9950 self-delivery skip from authenticated principals.
//   - Checks active conversation binding ([D3]: project == conversation.project_id,
//     kind == group).
//   - Enforces per-conversation and per-project rate limits (S1 §4 constants).
//   - Builds rulefacts.Facts via FromMessage (fail-closed + content-free audit on error).
//   - Persists bounded ProjectObjects(trigger_chat) snapshot ([D1]) + persisted
//     Msg body ([D2]) + principal-derived origin into trigger_events and enqueues.
func (s *Server) emitChatTriggerEvent(ctx context.Context, in chatTriggerEmitInput) {
	// Binding requirement #2: check experiment gate BEFORE any store read.
	if s == nil || !s.chatTriggersEnabled() || s.store == nil {
		return
	}
	// Dedup & #9950 self-delivery pre-checks BEFORE any store read.
	if in.FanoutCopy || in.SelfDelivery {
		return
	}
	if in.ConversationID == "" || in.ProjectID == "" || in.MessageID == "" || in.SenderID == "" {
		return
	}

	// #9950 self-delivery skip: computed once from authenticated principals, never from facts.
	if in.RecipientKind != "" && in.RecipientID != "" {
		senderRef := messaging.PrincipalRef(in.SenderKind + ":" + in.SenderID)
		recipientRef := messaging.PrincipalRef(in.RecipientKind + ":" + in.RecipientID)
		if messaging.IsSelfDelivery(senderRef, recipientRef, in.Delegated) {
			return
		}
	}

	// Q3 binding-first with fall-through: check conversation binding first.
	// - Binding found -> existing group path unchanged (2 reads).
	// - Binding absent -> if hub.chat_triggers_direct is off, return (1 read).
	// - Binding absent & hub.chat_triggers_direct on -> load conversation; only
	//   native user->agent direct conversations enter the DM opt-in branch.
	var (
		conv           *store.Conversation
		mappedKind     string
		limiterAgentID string
	)
	binding, err := s.store.GetChatTriggerBindingByConversation(ctx, in.ConversationID)
	if err == nil && binding != nil {
		if binding.ProjectID != in.ProjectID {
			return
		}
		conv, err = s.store.GetConversation(ctx, in.ConversationID)
		if err != nil || conv == nil || conv.DeletedAt != nil {
			return
		}
		mappedKind = mapHubConversationKind(conv.Kind)
		if mappedKind != "group" {
			return
		}
	} else {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return
		}
		if !chatDirectTriggersEnabled(s) {
			return
		}
		conv, err = s.store.GetConversation(ctx, in.ConversationID)
		if err != nil || conv == nil || conv.DeletedAt != nil {
			return
		}
		mappedKind = mapHubConversationKind(conv.Kind)
		if mappedKind != "direct" {
			return
		}
		// Non-native / bridge DMs are excluded in Phase 3 (SEC3-2.2).
		if in.IsBridgeSender || mapHubConversationSurface(conv.Surface) != "native" {
			return
		}
		// Native user->agent canonical DM key only (excludes H2H, A2A, agent replies).
		if in.SenderKind != "user" || in.RecipientKind != "agent" || in.RecipientID == "" {
			return
		}
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		if parseErr != nil || kindA != "agent" || kindB != "user" || idA != in.RecipientID || idB != in.SenderID {
			return
		}
		if canonical, cErr := messages.DMConversationKey(kindA, idA, kindB, idB); cErr != nil || canonical != conv.ExternalRef {
			return
		}
		// Project-wide DM opt-in lookup (SEC3-2.3).
		optIn, optErr := s.store.GetChatTriggerDirectOptIn(ctx, in.ProjectID)
		if optErr != nil {
			if !errors.Is(optErr, store.ErrNotFound) && !errors.Is(optErr, store.ErrInvalidInput) {
				slog.WarnContext(ctx, "trigger.chat.direct_opt_in_lookup_failed",
					"project_id", in.ProjectID, "conversation_id", conv.ID, "message_id", in.MessageID)
			}
			return
		}
		if optIn == nil || optIn.ProjectID != in.ProjectID {
			return
		}
		// Load authoritative peer agent row fresh from store (SEC3-2.3, SEC3-2.4, SEC3-2.5).
		agent, agentErr := s.store.GetAgent(ctx, in.RecipientID)
		if agentErr != nil {
			if !errors.Is(agentErr, store.ErrNotFound) && !errors.Is(agentErr, store.ErrInvalidInput) {
				slog.WarnContext(ctx, "trigger.chat.direct_agent_lookup_failed",
					"project_id", in.ProjectID, "conversation_id", conv.ID, "agent_id", in.RecipientID, "message_id", in.MessageID)
			}
			return
		}
		if agent == nil || !agent.DeletedAt.IsZero() {
			return
		}
		if agent.MessageMode == store.MessageModeNone || (agent.MessageMode != "" && !store.IsValidMessageMode(agent.MessageMode)) {
			return
		}
		if agent.ProjectID == "" || agent.ProjectID != in.ProjectID {
			return
		}
		if s.evaluateAgentRowStanding(ctx, agent, false) != nil {
			return
		}
		in.RecipientAgent = agent
		limiterAgentID = agent.ID
	}

	// [D3]: group conversations must carry matching conv.ProjectID; global DMs
	// have conv.ProjectID == nil, and any project-scoped DM must match in.ProjectID.
	if mappedKind == "group" && conv.ProjectID == nil {
		return
	}
	if conv.ProjectID != nil && *conv.ProjectID != in.ProjectID {
		return
	}

	now := time.Now().UTC()
	if allowed, limitScope := s.chatTriggerLimiter.allow(conv.ID, limiterAgentID, in.ProjectID, now); !allowed {
		logAttrs := []any{
			"event", "trigger.chat.rate_limited",
			"scope", limitScope,
			"project_id", in.ProjectID,
			"conversation_id", conv.ID,
			"message_id", in.MessageID,
		}
		if limiterAgentID != "" {
			logAttrs = append(logAttrs, "agent_id", limiterAgentID)
		}
		slog.WarnContext(ctx, "trigger.chat.rate_limited", logAttrs...)
		return
	}

	// Build conversation participant counts/IDs from active participants.
	participants, err := s.store.ListParticipants(ctx, conv.ID)
	if err != nil {
		s.auditChatFactsUnavailable(ctx, in.ProjectID, conv.ID, in.MessageID, "participants_lookup_error")
		return
	}
	var agentIDs, userIDs []string
	for _, p := range participants {
		if p.LeftAt != nil {
			continue
		}
		switch p.PrincipalKind {
		case "agent":
			agentIDs = append(agentIDs, p.PrincipalID)
		case "user":
			userIDs = append(userIDs, p.PrincipalID)
		}
	}

	// Build authenticated SenderEnd (R1 §0b: never from untrusted request fields).
	var senderEnd *rulefacts.End
	var canonicalSender string
	switch in.SenderKind {
	case "user":
		canonicalSender = "user:" + in.SenderID
		senderEnd = &rulefacts.End{
			Kind:      rulefacts.EndKindUser,
			ID:        in.SenderID,
			Slug:      in.SenderSlug,
			ProjectID: in.ProjectID,
			Attributes: rulefacts.EndAttributes{
				Name: in.SenderName,
			},
		}
	case "agent":
		canonicalSender = "agent:" + in.SenderID
		agentIn := rulefacts.AgentInput{
			ID:        in.SenderID,
			Slug:      in.SenderSlug,
			Name:      in.SenderName,
			ProjectID: in.SenderProjectID,
		}
		if in.SenderAgent != nil {
			agentIn = rulefacts.AgentInput{
				ID:        in.SenderAgent.ID,
				Slug:      in.SenderAgent.Slug,
				Name:      in.SenderAgent.Name,
				ProjectID: in.SenderAgent.ProjectID,
				Labels:    in.SenderAgent.Labels,
			}
		}
		end := rulefacts.EndFromAgentWithLookup(agentIn, nil, nil)
		senderEnd = &end
	default:
		s.auditChatFactsUnavailable(ctx, in.ProjectID, conv.ID, in.MessageID, "unsupported_sender_kind")
		return
	}

	// Build optional single-recipient RecipientEnd (arch-go-v1: populated iff
	// the delivery unit has exactly ONE recipient principal; nil for group posts).
	var recipientEnd *rulefacts.End
	if in.RecipientAgent != nil {
		end := rulefacts.EndFromAgentWithLookup(rulefacts.AgentInput{
			ID:        in.RecipientAgent.ID,
			Slug:      in.RecipientAgent.Slug,
			Name:      in.RecipientAgent.Name,
			ProjectID: in.RecipientAgent.ProjectID,
			Labels:    in.RecipientAgent.Labels,
		}, nil, nil)
		recipientEnd = &end
	}

	msgType := strings.TrimSpace(in.MessageType)
	if msgType == "" {
		msgType = "chat"
	}
	createdAt := in.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}

	var canonicalRecipient string
	if in.RecipientKind != "" && in.RecipientID != "" {
		canonicalRecipient = in.RecipientKind + ":" + in.RecipientID
	}

	var defaultAgentID string
	if conv.DefaultAgentID != nil {
		defaultAgentID = strings.TrimSpace(*conv.DefaultAgentID)
	}
	addressee := resolveChatTriggerAddressee(
		mappedKind,
		in.RecipientKind, in.RecipientID,
		in.MentionAgentIDs,
		agentIDs,
		defaultAgentID,
	)

	msgInput := rulefacts.MessageInput{
		ID:              in.MessageID,
		CreatedAt:       createdAt.UTC(),
		Type:            msgType,
		Sender:          canonicalSender,
		SenderID:        in.SenderID,
		Recipient:       canonicalRecipient,
		HasChoices:      in.HasChoices,
		Urgent:          in.Urgent,
		AttachmentCount: in.AttachmentCount,
		ArtifactCount:   in.ArtifactCount,
		IsBridgeSender:  in.IsBridgeSender,
		SenderEnd:       senderEnd,
		RecipientEnd:    recipientEnd,
		Mentions: rulefacts.MentionsFacts{
			AgentCount: int64(len(in.MentionAgentIDs)),
			UserCount:  int64(len(in.MentionUserIDs)),
			AgentIDs:   in.MentionAgentIDs,
			UserIDs:    in.MentionUserIDs,
		},
		Reaction:  in.Reaction,
		Addressee: addressee,
	}
	// [D2] & A4: text/event messages carry persisted Msg with BodySourcePersisted;
	// reactions are content-free (no body, no body_source).
	if in.Reaction == nil && msgType != "reaction" {
		msgInput.Body = in.Body
		msgInput.BodySource = rulefacts.BodySourcePersisted
	}

	convSurface := mapHubConversationSurface(conv.Surface)
	convInfo := &rulefacts.ConversationInfo{
		Ref:                 "conv:" + conv.ID,
		ID:                  conv.ID,
		Kind:                mappedKind,
		Surface:             convSurface,
		ProjectID:           in.ProjectID, // verified == *conv.ProjectID for group, == agent.ProjectID for direct
		DefaultAgentID:      defaultAgentID,
		AgentCount:          len(agentIDs),
		UserCount:           len(userIDs),
		AgentParticipantIDs: agentIDs,
		UserParticipantIDs:  userIDs,
	}

	deliverySurface := in.DeliverySurface
	if deliverySurface == "" {
		if in.SenderKind == "agent" {
			deliverySurface = "agent_to_conversation"
		} else {
			deliverySurface = "web_chat"
		}
	}
	deliveryVia := in.DeliveryVia
	if deliveryVia == "" {
		deliveryVia = "explicit"
	}

	facts, err := rulefacts.FromMessage(msgInput, convInfo, rulefacts.DeliveryInfo{
		Surface:   deliverySurface,
		Via:       deliveryVia,
		Copy:      in.Copy,
		Delegated: in.Delegated,
	})
	if err != nil {
		// Fail closed: zero event emitted + one content-free audit record (v1 §3.3).
		s.auditChatFactsUnavailable(ctx, in.ProjectID, conv.ID, in.MessageID, "from_message_error")
		return
	}

	// [D1] + triggers-arch O4 FINAL ruling: persist serialized ProjectObjects(ScopeTriggerChat)
	// ONLY, bounded by store.MaxTriggerEventFactsBytes (64 KiB).
	factsBytes, err := rulefacts.MarshalTriggerChatSnapshot(facts, store.MaxTriggerEventFactsBytes)
	if err != nil {
		var tooLarge *rulefacts.SnapshotTooLargeError
		if errors.As(err, &tooLarge) {
			s.auditChatFactsUnavailableWithSize(ctx, in.ProjectID, conv.ID, in.MessageID, "snapshot_too_large", tooLarge.Size, tooLarge.MaxBytes)
		} else {
			s.auditChatFactsUnavailable(ctx, in.ProjectID, conv.ID, in.MessageID, "snapshot_marshal_error")
		}
		return
	}

	payloadMap := map[string]any{
		"attachments": in.AttachmentCount,
	}
	if facts.Message.Kind != rulefacts.KindReaction {
		// Q6 / SEC3-3.1: bound payload body to rulefacts.MaxBodyBytes (16 KiB)
		// matching facts.Message.Body for all chat trigger events.
		payloadMap["body"] = facts.Message.Body
	}
	payloadBytes, _ := json.Marshal(payloadMap)

	// Origin is strictly derived from authenticated principal + hub-verified
	// bridge identity + conversation row surface (never from facts or request fields).
	origin := in.SenderKind
	if in.SenderKind == "user" && in.IsBridgeSender && convSurface != "" && convSurface != "native" {
		origin = string(rulefacts.OriginBridge)
	}

	attrs := map[string]string{
		"kind":                string(facts.Message.Kind),
		"type":                facts.Message.Type,
		"origin":              origin,
		"conversation_id":     conv.ID,
		"conversation_kind":   mappedKind,
		"sender_kind":         in.SenderKind,
		"sender_slug":         in.SenderSlug,
		"mention_agent_count": strconv.Itoa(len(in.MentionAgentIDs)),
		"mention_user_count":  strconv.Itoa(len(in.MentionUserIDs)),
		"has_attachments":     strconv.FormatBool(in.AttachmentCount > 0 || in.ArtifactCount > 0),
		"addressee_basis":     addressee.Basis,
		"addressee_count":     strconv.Itoa(len(addressee.AgentIDs)),
	}

	dedupKey := in.DedupKey
	if dedupKey == "" {
		dedupKey = in.MessageID
	}

	storeEv := store.TriggerEvent{
		ID:           uuid.NewString(),
		ProjectID:    in.ProjectID,
		SourceKind:   store.TriggerSourceKindChat,
		SourceID:     conv.ID,
		Type:         "chat.message." + string(facts.Message.Kind),
		Subject:      "chat:" + conv.ID,
		DedupKey:     dedupKey,
		OccurredAt:   createdAt.UTC(),
		ReceivedAt:   now,
		Attributes:   attrs,
		Lists:        map[string][]string{},
		Headers:      map[string]string{},
		Payload:      string(payloadBytes),
		PayloadBytes: len(payloadBytes),
		Facts:        string(factsBytes),
		Origin:       origin, // strictly from authenticated principal (+ hub-verified bridge), never from facts
		Status:       store.TriggerEventStatusPending,
		CreatedAt:    now,
	}

	queue := s.TriggerEventQueue()
	if queue == nil {
		// If trigger queue is not started (e.g. lightweight unit test), persist the
		// trigger_events row directly so emission invariants remain observable.
		if cErr := s.store.CreateTriggerEvent(ctx, &storeEv); cErr != nil {
			if errors.Is(cErr, store.ErrAlreadyExists) {
				return
			}
			if errors.Is(cErr, store.ErrInvalidInput) && len(factsBytes) > store.MaxTriggerEventFactsBytes {
				s.auditChatFactsUnavailableWithSize(ctx, in.ProjectID, conv.ID, in.MessageID, "snapshot_too_large", len(factsBytes), store.MaxTriggerEventFactsBytes)
				return
			}
			slog.WarnContext(ctx, "trigger.chat.persist_failed",
				"project_id", in.ProjectID, "conversation_id", conv.ID, "message_id", in.MessageID, "error", cErr)
			return
		}
		serverTriggerMetrics{srv: s}.RecordChatEvent(storeEv.Origin, string(facts.Message.Kind))
		return
	}

	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		if lErr := tx.LockTriggerQuota(ctx, in.ProjectID); lErr != nil {
			return lErr
		}
		if txCounter, ok := tx.(store.DurableQueuePendingCounter); ok {
			pending, cErr := txCounter.CountDurableQueuePending(ctx, trigger.EventQueueKind, in.ProjectID)
			if cErr != nil {
				return cErr
			}
			if pending >= trigger.MaxPendingEventsPerProject {
				return errSourceProjectQueueFull
			}
		}
		_, enqErr := trigger.EnqueueEvent(ctx, tx, tx, queue, &storeEv)
		return enqErr
	})
	if txErr != nil {
		if errors.Is(txErr, store.ErrAlreadyExists) || errors.Is(txErr, errSourceProjectQueueFull) {
			return
		}
		if errors.Is(txErr, store.ErrInvalidInput) && len(factsBytes) > store.MaxTriggerEventFactsBytes {
			s.auditChatFactsUnavailableWithSize(ctx, in.ProjectID, conv.ID, in.MessageID, "snapshot_too_large", len(factsBytes), store.MaxTriggerEventFactsBytes)
			return
		}
		slog.WarnContext(ctx, "trigger.chat.enqueue_failed",
			"project_id", in.ProjectID, "conversation_id", conv.ID, "message_id", in.MessageID, "error", txErr)
		return
	}
	serverTriggerMetrics{srv: s}.RecordChatEvent(storeEv.Origin, string(facts.Message.Kind))
	queue.Wake(trigger.EventQueueKind)
}

func (s *Server) auditChatFactsUnavailable(ctx context.Context, projectID, convID, msgID, reasonClass string) {
	slog.WarnContext(ctx, "trigger.chat.facts_unavailable",
		"event", "trigger.chat.facts_unavailable",
		"project_id", projectID,
		"conversation_id", convID,
		"message_id", msgID,
		"reason", reasonClass,
	)
}

func (s *Server) auditChatFactsUnavailableWithSize(ctx context.Context, projectID, convID, msgID, reasonClass string, size, capBytes int) {
	slog.WarnContext(ctx, "trigger.chat.facts_unavailable",
		"event", "trigger.chat.facts_unavailable",
		"project_id", projectID,
		"conversation_id", convID,
		"message_id", msgID,
		"reason", reasonClass,
		"snapshot_bytes", size,
		"snapshot_cap", capBytes,
	)
}
