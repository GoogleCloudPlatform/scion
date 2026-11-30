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

package chatapp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/extras/scion-chat-app/internal/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// outboundEmailRe matches scion user emails in outbound messages, with optional "user:" prefix.
var outboundEmailRe = regexp.MustCompile(`(?:user:)?[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)

// NotificationRelay routes agent notifications to chat spaces as rich cards.
type NotificationRelay struct {
	store     *state.Store
	messenger Messenger
	sendQueue *SendQueue
	log       *slog.Logger
}

// NewNotificationRelay creates a new notification relay.
func NewNotificationRelay(store *state.Store, messenger Messenger, log *slog.Logger) *NotificationRelay {
	return &NotificationRelay{
		store:     store,
		messenger: messenger,
		log:       log,
	}
}

// SetSendQueue attaches a send queue to route outbound messages through
// per-space workers instead of sending directly via the messenger.
func (n *NotificationRelay) SetSendQueue(sq *SendQueue) {
	n.sendQueue = sq
}

// HandleBrokerMessage processes a message received via the broker plugin's Publish() path.
// User-targeted messages are always relayed. Agent-to-agent messages and state
// changes are relayed only when observe mode / state notifications are enabled
// on the space link.
//
// Expected topics:
//
//	scion.project.<projectID>.user.<userID>.messages  — user-targeted message
//	scion.project.<projectID>.agent.<agentID>.messages — agent-targeted message
func (n *NotificationRelay) HandleBrokerMessage(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil {
		n.log.Debug("ignoring unrecognized topic", "topic", topic, "error", err)
		return nil
	}
	projectID := parsed.ProjectID

	// Classify the message for filtering.
	isAgentToAgent := msg != nil &&
		strings.HasPrefix(msg.Sender, "agent:") &&
		strings.HasPrefix(msg.Recipient, "agent:")
	isStateChange := msg != nil && msg.Type == messages.TypeStateChange

	// User-targeted messages are always relayed (they were explicitly
	// sent to a specific user and bypass observe/filter settings).
	if parsed.Kind == projectkeys.TopicKindUser {
		return n.handleUserMessage(ctx, projectID, msg)
	}

	// Agent-to-agent and state change messages require observe filtering.
	if isAgentToAgent || isStateChange {
		return n.handleFilteredMessage(ctx, projectID, msg, isAgentToAgent, isStateChange)
	}

	n.log.Debug("ignoring non-user-targeted topic", "topic", topic)
	return nil
}

// handleFilteredMessage relays agent-to-agent or state change messages to
// linked spaces, applying per-space observe mode and state change filters.
func (n *NotificationRelay) handleFilteredMessage(ctx context.Context, projectID string, msg *messages.StructuredMessage, isAgentToAgent, isStateChange bool) error {
	links, err := n.store.ListSpaceLinks()
	if err != nil {
		return fmt.Errorf("listing space links: %w", err)
	}

	for _, link := range links {
		if link.ProjectID != projectID {
			continue
		}

		if isAgentToAgent && !link.ShowAgentToAgent {
			n.log.Debug("observe mode disabled, filtering agent-to-agent message",
				"space_id", link.SpaceID)
			continue
		}
		if isStateChange && !link.ShowStateChanges {
			n.log.Debug("state change notifications disabled, filtering",
				"space_id", link.SpaceID)
			continue
		}

		// Route to the appropriate renderer.
		if isAgentToAgent {
			card := n.renderObservedMessage(msg)
			if _, err := n.messenger.SendCard(ctx, link.SpaceID, card); err != nil {
				n.log.Error("failed to send observed message",
					"space_id", link.SpaceID,
					"error", err,
				)
			}
		} else {
			// State change notification — use the existing card renderer.
			card := n.renderNotificationCard(msg)
			mentions := n.getSubscriberMentions(msg, link)
			if mentions != "" {
				card.Sections = append(card.Sections, CardSection{
					Widgets: []Widget{
						{Type: WidgetText, Content: mentions},
					},
				})
			}
			if _, err := n.messenger.SendCard(ctx, link.SpaceID, card); err != nil {
				n.log.Error("failed to send state change notification",
					"space_id", link.SpaceID,
					"error", err,
				)
			}
		}
	}
	return nil
}

// renderObservedMessage creates a card for an observed agent-to-agent message,
// visually distinct from direct user messages.
func (n *NotificationRelay) renderObservedMessage(msg *messages.StructuredMessage) Card {
	senderSlug := msg.Sender
	if idx := strings.Index(senderSlug, ":"); idx >= 0 {
		senderSlug = senderSlug[idx+1:]
	}
	recipientSlug := msg.Recipient
	if idx := strings.Index(recipientSlug, ":"); idx >= 0 {
		recipientSlug = recipientSlug[idx+1:]
	}

	body := n.resolveOutboundMentions(msg.Msg)
	if len(body) > 500 {
		body = body[:500] + fmt.Sprintf("\n[%d chars truncated]", len(body)-500)
	}

	return Card{
		Header: CardHeader{
			Title:    fmt.Sprintf("%s → %s", senderSlug, recipientSlug),
			Subtitle: "Agent-to-agent message (observe mode)",
		},
		Sections: []CardSection{
			{
				Widgets: []Widget{
					{Type: WidgetText, Content: body},
				},
			},
		},
	}
}

// handleAgentNotification renders an agent status notification as a card in linked spaces.
func (n *NotificationRelay) handleAgentNotification(ctx context.Context, projectID string, msg *messages.StructuredMessage) error {
	// Find all spaces linked to this project
	links, err := n.store.ListSpaceLinks()
	if err != nil {
		return fmt.Errorf("listing space links: %w", err)
	}

	for _, link := range links {
		if link.ProjectID != projectID {
			continue
		}

		// Determine notification style from message type and content
		card := n.renderNotificationCard(msg)

		// Find subscribers for @mentions
		mentions := n.getSubscriberMentions(msg, link)

		// Add mentions to the card text if any
		if mentions != "" {
			card.Sections = append(card.Sections, CardSection{
				Widgets: []Widget{
					{Type: WidgetText, Content: mentions},
				},
			})
		}

		var sendErr error
		if n.sendQueue != nil {
			_, sendErr = n.sendQueue.Send(ctx, SendMessageRequest{
				SpaceID: link.SpaceID,
				Card:    &card,
			})
		} else if n.messenger != nil {
			_, sendErr = n.messenger.SendCard(ctx, link.SpaceID, card)
		} else {
			n.log.Warn("no messenger or send queue configured, skipping notification",
				"space_id", link.SpaceID,
				"project_id", projectID,
			)
			continue
		}
		if sendErr != nil {
			n.log.Error("failed to send notification card",
				"space_id", link.SpaceID,
				"project_id", projectID,
				"error", sendErr,
			)
			// Continue to other spaces
		}
	}

	return nil
}

// isAgentDirectMessageType reports whether msgType should be delivered as an
// agent message card (with direct @mention and thread routing) rather than
// broadcast through handleAgentNotification.
func isAgentDirectMessageType(msgType string) bool {
	return msgType == messages.TypeInstruction || msgType == messages.TypeDecisionPrompt
}

// isThreadConversationMessage reports whether msg addresses a group/thread
// conversation rather than a single Hub user. It matches both messages with an
// empty RecipientID that carry thread/conversation addressing and hub-populated
// thread:/conv: recipients whose RecipientID holds a thread or conversation ID.
func isThreadConversationMessage(msg *messages.StructuredMessage, convTarget plugin.ConversationTarget) bool {
	if msg == nil {
		return false
	}
	if strings.HasPrefix(msg.Recipient, "thread:") || strings.HasPrefix(msg.Recipient, "conv:") {
		return true
	}
	if msg.RecipientID != "" {
		return false
	}
	if convTarget.Kind == "group" {
		return true
	}
	if convTarget.Kind == "direct" {
		return false
	}
	if resolveChatAppThreadID(msg, convTarget) != "" {
		return true
	}
	return msg.ConversationID != ""
}

// handleUserMessage relays a user-targeted or thread-addressed message to chat.
// For direct user messages, it maps the Hub user ID (RecipientID) back to a chat
// platform user and delivers the message with an @mention; unmapped users are
// skipped. For thread/group conversation messages (no direct user recipient),
// it delivers to the mapped Google Chat space and thread, or to all linked
// spaces for the project when no specific space is identified.
func (n *NotificationRelay) handleUserMessage(ctx context.Context, projectID string, msg *messages.StructuredMessage) error {
	if msg == nil {
		return nil
	}

	// The retired end-of-turn assistant-reply mirror is one user's turn
	// text. An older hub may still forward it; discard it rather than let
	// it fall through to the notification path, which posts to every
	// space linked to the project.
	if msg.Type == messages.TypeAssistantReply {
		n.log.Debug("discarding retired assistant-reply message", "sender", msg.Sender)
		return nil
	}

	convTarget := plugin.ResolveConversationTarget(msg)
	isThread := isThreadConversationMessage(msg, convTarget)

	if msg.RecipientID == "" && !isThread {
		n.log.Debug("user message has no recipient ID, skipping relay")
		return nil
	}

	if !isAgentDirectMessageType(msg.Type) {
		n.log.Debug("routing non-instruction user message to notification path",
			"type", msg.Type,
			"sender", msg.Sender,
			"recipient_id", msg.RecipientID,
		)
		return n.handleAgentNotification(ctx, projectID, msg)
	}

	// Look up the chat platform user for direct user messages.
	var mapping *state.UserMapping
	if !isThread {
		var err error
		mapping, err = n.store.GetUserMappingByHubID(msg.RecipientID)
		if err != nil {
			return fmt.Errorf("looking up user mapping: %w", err)
		}
		if mapping == nil {
			n.log.Debug("no chat platform mapping for hub user, skipping relay",
				"hub_user_id", msg.RecipientID,
			)
			return nil
		}
	}

	// Extract agent identity from sender
	agentSlug := msg.Sender
	if idx := strings.Index(agentSlug, ":"); idx >= 0 {
		agentSlug = agentSlug[idx+1:]
	}

	// Resolve outbound mentions (replace hub emails with @mentions).
	body := n.resolveOutboundMentions(msg.Msg)

	// Find spaces linked to the project from the message topic
	links, err := n.store.ListSpaceLinks()
	if err != nil {
		return fmt.Errorf("listing space links: %w", err)
	}

	threadID, threadKey := resolveChatAppThreadRouting(msg, convTarget)
	targetSpaceID := resolveChatAppSpaceID(convTarget, threadID)
	platform := ""
	recipientPlatformID := ""
	if mapping != nil {
		platform = mapping.Platform
		recipientPlatformID = mapping.PlatformUserID
	}

	// Filter links to the spaces targeted by this message.
	var targetLinks []state.SpaceLink
	for _, link := range links {
		if link.ProjectID != projectID {
			continue
		}
		if platform != "" && link.Platform != platform {
			continue
		}
		if targetSpaceID != "" && link.SpaceID != targetSpaceID {
			continue
		}
		targetLinks = append(targetLinks, link)
	}
	if len(targetLinks) == 0 {
		return nil
	}

	// Resolve outbound attachments from agent-side paths.
	var attachments []Attachment
	if len(msg.Attachments) > 0 {
		projectSlug := targetLinks[0].ProjectSlug
		attachments = ResolveOutboundAttachments(n.log, msg.Attachments, projectSlug, projectID)

		// Check for oversized files and send error cards to the same target spaces and thread.
		if projectSlug != "" {
			n.sendOversizeErrorCards(ctx, msg.Attachments, projectSlug, projectID, platform, targetSpaceID, threadID, threadKey, targetLinks)
		}
	}

	for _, link := range targetLinks {

		card := Card{
			Header: CardHeader{
				Title: fmt.Sprintf("\U0001F916 %s", agentSlug),
			},
			Sections: []CardSection{
				{
					Widgets: []Widget{
						{Type: WidgetText, Content: body},
					},
				},
			},
		}

		// @mentions go in the text body (not inside card widgets) so the
		// Chat API renders them as interactive user pills.
		mentions := n.buildMentions(recipientPlatformID, agentSlug, link)

		sendReq := SendMessageRequest{
			SpaceID:     link.SpaceID,
			ThreadID:    threadID,
			ThreadKey:   threadKey,
			Text:        mentions,
			Card:        &card,
			Attachments: attachments,
		}
		var sendErr error
		if n.sendQueue != nil {
			_, sendErr = n.sendQueue.Send(ctx, sendReq)
		} else if n.messenger != nil {
			_, sendErr = n.messenger.SendMessage(ctx, sendReq)
		} else {
			n.log.Warn("no messenger or send queue configured, skipping user message relay",
				"space_id", link.SpaceID,
				"recipient", msg.RecipientID,
			)
			continue
		}
		if sendErr != nil {
			n.log.Error("failed to relay user message",
				"space_id", link.SpaceID,
				"recipient", msg.RecipientID,
				"error", sendErr,
			)
		}
	}

	return nil
}

// resolveChatAppThreadRouting maps conversation addressing onto Google Chat's
// thread.name (ThreadID, for "spaces/.../threads/..." resource names) or
// thread.threadKey (ThreadKey, for native topic/conversation identifiers).
func resolveChatAppThreadRouting(msg *messages.StructuredMessage, convTarget plugin.ConversationTarget) (threadID, threadKey string) {
	raw := resolveChatAppThreadID(msg, convTarget)
	if raw != "" {
		if strings.HasPrefix(raw, "spaces/") {
			return raw, ""
		}
		return "", raw
	}
	if msg != nil && msg.ConversationID != "" && (convTarget.Kind == "group" || strings.HasPrefix(msg.Recipient, "conv:")) {
		return "", msg.ConversationID
	}
	return "", ""
}

// resolveChatAppSpaceID extracts the target Google Chat space resource name
// (e.g. "spaces/AAQAx") from conversation metadata or a Google Chat thread
// resource name ("spaces/<space>/threads/<thread>"). Returns "" when the
// conversation is not bound to a specific Google Chat space.
func resolveChatAppSpaceID(convTarget plugin.ConversationTarget, threadID string) string {
	if strings.HasPrefix(convTarget.ParentRef, "spaces/") {
		return convTarget.ParentRef
	}
	if strings.HasPrefix(threadID, "spaces/") {
		if idx := strings.Index(threadID, "/threads/"); idx > 0 {
			return threadID[:idx]
		}
	}
	return ""
}

// resolveChatAppThreadID selects the Google Chat thread name for an outbound
// user-targeted message.
//
// Documented P5b exception: scion-chat-app delivers inbound messages via the
// user-authenticated /api/v1/agents/{id}/message endpoint (not broker HMAC
// ingress), so the hub stores Google Chat thread conversations with
// Surface:"native", Kind:"group". After P5a, enrichConversation emits
// Conversation{Surface:"native", Kind:"group"} with an empty ExternalRef.
// Until scion-chat-app migrates to broker-authenticated ingress, fall back to
// msg.ThreadID for non-direct conversations when ExternalRef is empty so
// replies continue posting in the existing Google Chat thread.
//
// Direct conversations (Kind:"direct" or pre-P5a "dm:" ThreadIDs) always
// return "" so DMs post unthreaded rather than passing a hub-internal "dm:"
// key to the Google Chat API.
func resolveChatAppThreadID(msg *messages.StructuredMessage, convTarget plugin.ConversationTarget) string {
	if convTarget.Kind == "direct" {
		return ""
	}
	if convTarget.ExternalRef != "" {
		if strings.HasPrefix(convTarget.ExternalRef, "dm:") {
			return ""
		}
		return convTarget.ExternalRef
	}
	if msg != nil && msg.ThreadID != "" && !strings.HasPrefix(msg.ThreadID, "dm:") {
		return msg.ThreadID
	}
	return ""
}

// renderNotificationCard creates a card for an agent notification.
func (n *NotificationRelay) renderNotificationCard(msg *messages.StructuredMessage) Card {
	// Extract agent slug from sender (e.g., "agent:deploy-agent" -> "deploy-agent")
	agentSlug := msg.Sender
	if idx := strings.Index(agentSlug, ":"); idx >= 0 {
		agentSlug = agentSlug[idx+1:]
	}

	// Determine card style based on message type and content
	activity := extractActivity(msg)
	header, style := notificationStyle(activity)

	card := Card{
		Header: CardHeader{
			Title:    fmt.Sprintf("%s %s", style.icon, agentSlug),
			Subtitle: fmt.Sprintf("%s | %s", activity, header),
		},
		Sections: []CardSection{
			{
				Widgets: []Widget{
					{Type: WidgetText, Content: msg.Msg},
				},
			},
		},
	}

	// Add action buttons based on activity
	switch activity {
	case "COMPLETED":
		card.Actions = []CardAction{
			{Label: "View Logs", ActionID: fmt.Sprintf("agent.logs.%s", agentSlug)},
		}
	case "WAITING_FOR_INPUT":
		card.Sections = append(card.Sections, CardSection{
			Header: "Respond",
			Widgets: []Widget{
				{Type: WidgetInput, Label: "Your response", ActionID: fmt.Sprintf("agent.respond.%s", agentSlug)},
			},
		})
		card.Actions = []CardAction{
			{Label: "View Logs", ActionID: fmt.Sprintf("agent.logs.%s", agentSlug)},
		}
	case "ERROR":
		card.Actions = []CardAction{
			{Label: "View Logs", ActionID: fmt.Sprintf("agent.logs.%s", agentSlug)},
			{Label: "Restart", ActionID: fmt.Sprintf("agent.start.%s", agentSlug), Style: "primary"},
		}
	case "STALLED":
		card.Actions = []CardAction{
			{Label: "View Logs", ActionID: fmt.Sprintf("agent.logs.%s", agentSlug)},
			{Label: "Restart", ActionID: fmt.Sprintf("agent.start.%s", agentSlug), Style: "primary"},
			{Label: "Stop", ActionID: fmt.Sprintf("agent.stop.%s", agentSlug), Style: "danger"},
		}
	case "LIMITS_EXCEEDED":
		card.Actions = []CardAction{
			{Label: "View Logs", ActionID: fmt.Sprintf("agent.logs.%s", agentSlug)},
			{Label: "Stop", ActionID: fmt.Sprintf("agent.stop.%s", agentSlug), Style: "danger"},
		}
	case "DELETED":
		// No actions for deleted agents
	}

	return card
}

// notificationStyleInfo holds visual style for a notification type.
type notificationStyleInfo struct {
	icon string
}

// notificationStyle returns the header text and style for a given activity.
func notificationStyle(activity string) (string, notificationStyleInfo) {
	switch activity {
	case "COMPLETED":
		return "Completed", notificationStyleInfo{icon: "\u2705"}
	case "WAITING_FOR_INPUT":
		return "Waiting on Parent", notificationStyleInfo{icon: "\u231b"}
	case "ERROR":
		return "Error", notificationStyleInfo{icon: "\u274c"}
	case "STALLED":
		return "Stalled", notificationStyleInfo{icon: "\u26a0\ufe0f"}
	case "LIMITS_EXCEEDED":
		return "Limits Exceeded", notificationStyleInfo{icon: "\u26a0\ufe0f"}
	case "DELETED":
		return "Deleted", notificationStyleInfo{icon: "\U0001F5D1\ufe0f"}
	default:
		return activity, notificationStyleInfo{icon: "\u2139\ufe0f"}
	}
}

// extractActivity determines the activity type from a message.
func extractActivity(msg *messages.StructuredMessage) string {
	if msg.Status != "" {
		return strings.ToUpper(msg.Status)
	}

	// Legacy fallback: infer activity from message content for messages
	// that pre-date the structured Status field.
	content := strings.ToUpper(msg.Msg)

	activities := []string{"COMPLETED", "WAITING_FOR_INPUT", "LIMITS_EXCEEDED", "STALLED", "ERROR", "DELETED"}
	for _, a := range activities {
		if strings.Contains(content, a) {
			return a
		}
	}

	switch msg.Type {
	case messages.TypeInputNeeded:
		return "WAITING_FOR_INPUT"
	case messages.TypeStateChange:
		return "STATE_CHANGE"
	case messages.TypeSystem:
		return "SYSTEM"
	default:
		return "INFO"
	}
}

// getSubscriberMentions returns a formatted string of @mentions for users
// subscribed to the given agent's notifications.
func (n *NotificationRelay) getSubscriberMentions(msg *messages.StructuredMessage, link state.SpaceLink) string {
	agentSlug := msg.Sender
	if idx := strings.Index(agentSlug, ":"); idx >= 0 {
		agentSlug = agentSlug[idx+1:]
	}

	subs, err := n.store.ListAgentSubscriptions(agentSlug, link.ProjectID)
	if err != nil {
		n.log.Error("listing agent subscriptions", "error", err)
		return ""
	}

	activity := extractActivity(msg)
	var mentions []string

	for _, sub := range subs {
		if sub.Platform != link.Platform {
			continue
		}

		// Check activity filter
		if sub.Activities != "" {
			allowed := strings.Split(sub.Activities, ",")
			matched := false
			for _, a := range allowed {
				if strings.TrimSpace(strings.ToUpper(a)) == activity {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		// Format platform-specific mention
		mentions = append(mentions, fmt.Sprintf("<users/%s>", sub.PlatformUserID))
	}

	if len(mentions) == 0 {
		return ""
	}
	return "CC: " + strings.Join(mentions, " ")
}

// resolveOutboundMentions scans text for scion user emails (with optional
// "user:" prefix) and replaces them with Google Chat @mentions when the user
// has a mapping in the store. Emails embedded in URL paths (preceded by '/'
// or ':' or followed by '/') are left untouched.
func (n *NotificationRelay) resolveOutboundMentions(text string) string {
	if text == "" {
		return text
	}

	matches := outboundEmailRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}

	var b strings.Builder
	b.Grow(len(text))
	prev := 0

	for _, loc := range matches {
		start, end := loc[0], loc[1]

		// Skip emails embedded in URL paths or mailto links.
		if start > 0 {
			if text[start-1] == '/' {
				continue
			}
			if text[start-1] == ':' {
				preceding := text[:start]
				if strings.HasSuffix(preceding, "mailto:") || strings.HasSuffix(preceding, "http:") || strings.HasSuffix(preceding, "https:") {
					continue
				}
			}
		}
		if end < len(text) && text[end] == '/' {
			continue
		}

		email := text[start:end]
		if strings.HasPrefix(email, "user:") {
			email = strings.TrimPrefix(email, "user:")
		}

		mapping, err := n.store.GetUserMappingByHubEmail(email)
		if err != nil || mapping == nil {
			continue
		}

		// Write everything before this match, then the replacement.
		b.WriteString(text[prev:start])
		fmt.Fprintf(&b, "<users/%s>", mapping.PlatformUserID)
		prev = end
	}

	// If no replacements were made, return original text.
	if prev == 0 {
		return text
	}

	b.WriteString(text[prev:])
	return b.String()
}

// sendOversizeErrorCards checks agent-side attachment paths for files exceeding
// the size limit and sends error cards to the relevant spaces and thread.
func (n *NotificationRelay) sendOversizeErrorCards(ctx context.Context, attachPaths []string, projectSlug, projectID, platform, targetSpaceID, threadID, threadKey string, links []state.SpaceLink) {
	for _, agentPath := range attachPaths {
		if agentPath == "" {
			continue
		}
		hostPath, err := resolveAgentPath(agentPath, projectSlug, projectID)
		if err != nil {
			n.log.Warn("cannot resolve attachment path for size check",
				"agent_path", agentPath, "error", err)
			continue
		}
		if hostPath == "" {
			continue
		}
		fi, err := os.Stat(hostPath)
		if err != nil {
			continue
		}
		if fi.Size() > MaxAttachmentSize {
			errCard := SizeLimitErrorCard(fi.Name(), fi.Size())
			for _, link := range links {
				if link.ProjectID != projectID {
					continue
				}
				if platform != "" && link.Platform != platform {
					continue
				}
				if targetSpaceID != "" && link.SpaceID != targetSpaceID {
					continue
				}
				req := SendMessageRequest{
					SpaceID:   link.SpaceID,
					ThreadID:  threadID,
					ThreadKey: threadKey,
					Card:      &errCard,
				}
				var sendErr error
				if n.sendQueue != nil {
					_, sendErr = n.sendQueue.Send(ctx, req)
				} else if n.messenger != nil {
					_, sendErr = n.messenger.SendMessage(ctx, req)
				} else {
					continue
				}
				if sendErr != nil {
					n.log.Error("failed to send size limit error card",
						"space_id", link.SpaceID, "error", sendErr)
				}
			}
		}
	}
}

// buildMentions returns a formatted @mention string for a user-targeted or
// thread-addressed message. When recipientPlatformID is non-empty, it always
// includes the direct recipient and appends any subscribers to the agent in
// that space, deduplicating against the recipient.
func (n *NotificationRelay) buildMentions(recipientPlatformID, agentSlug string, link state.SpaceLink) string {
	seen := map[string]bool{}
	var mentions []string
	if recipientPlatformID != "" {
		seen[recipientPlatformID] = true
		mentions = append(mentions, fmt.Sprintf("<%s>", recipientPlatformID))
	}

	// Add subscribers for this agent/project, skipping the recipient to avoid duplication
	subs, err := n.store.ListAgentSubscriptions(agentSlug, link.ProjectID)
	if err != nil {
		n.log.Error("listing agent subscriptions for mentions", "error", err)
		return strings.Join(mentions, " ")
	}

	for _, sub := range subs {
		if sub.Platform != link.Platform || seen[sub.PlatformUserID] {
			continue
		}
		seen[sub.PlatformUserID] = true
		mentions = append(mentions, fmt.Sprintf("<users/%s>", sub.PlatformUserID))
	}

	return strings.Join(mentions, " ")
}
