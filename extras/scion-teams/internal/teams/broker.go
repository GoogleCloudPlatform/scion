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

package teams

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

const (
	// OriginMarkerKey is the metadata key injected into outbound messages
	// to identify messages originating from the hub.
	OriginMarkerKey = "scion_origin"

	// OriginMarkerValue is the marker value for hub-originated messages.
	OriginMarkerValue = "hub"
)

// Config holds the parsed configuration for the Teams broker.
type Config struct {
	// Phase 1: Azure credentials and local settings.
	AppID          string
	AppSecret      string
	TenantID       string
	ListenAddress  string
	DBPath         string
	DBType         string // "sqlite" (default) or "postgres"
	DBDSN          string // PostgreSQL DSN (required when DBType=postgres)
	DBMaxOpenConns int    // PostgreSQL MaxOpenConns cap (<=0 uses DefaultPostgresMaxOpenConns)
	MentionRouting bool

	// Phase 2: Hub connection.
	HubURL                 string
	HMACKey                string
	BrokerID               string
	HubInboundConversation bool
	SendQueueSize          int
	SendMinDelay           time.Duration
}

// TeamsBroker implements plugin.MessageBrokerPluginInterface for Microsoft Teams.
type TeamsBroker struct {
	log    *slog.Logger
	config *Config

	tokenProvider *TokenProvider
	jwtValidator  *JWTValidator
	webhookServer *WebhookServer
	hubClient     *HubClient

	// Outbound messaging (Phase 2).
	sender    *Sender
	sendQueue *SendQueue

	// Persistent store (Phase 3).
	store Store

	// Command and callback handlers (Phase 4).
	commandHandler  *CommandHandler
	callbackHandler *CallbackHandler

	// HA advisory lock for outbound publish singleton (Phase 6).
	publishLock *PublishLockLoop // non-nil in standalone HA mode

	configured bool
	closed     bool // guarded by mu; true after Close()
	phase      int  // 1 or 2

	mu sync.Mutex

	// lastAskCleanup is when expired ask-user requests were last deleted.
	// Guarded by mu.
	lastAskCleanup time.Time

	// Subscription tracking.
	subscriptions map[string]bool
	serverRunning bool
}

// NewBroker creates a new TeamsBroker instance.
func NewBroker(log *slog.Logger) *TeamsBroker {
	return &TeamsBroker{
		log:           log,
		subscriptions: make(map[string]bool),
	}
}

// Configure implements MessageBrokerPluginInterface.Configure.
// It supports two-phase configuration:
//   - Phase 1: Azure credentials (app_id, app_secret, tenant_id) + local settings
//   - Phase 2: Hub connection (hub_url, hmac_key, broker_id)
func (b *TeamsBroker) Configure(config map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.config == nil {
		b.config = &Config{
			ListenAddress:  ":3978",
			DBPath:         "teams.db",
			MentionRouting: true,
		}
	}

	// Parse Phase 1 keys.
	if v, ok := config["app_id"]; ok {
		b.config.AppID = v
	}
	if v, ok := config["app_secret"]; ok {
		b.config.AppSecret = v
	}
	if v, ok := config["tenant_id"]; ok {
		b.config.TenantID = v
	}
	if v, ok := config["listen_address"]; ok {
		b.config.ListenAddress = v
	}
	if v, ok := config["db_path"]; ok {
		b.config.DBPath = v
	}
	if v, ok := config["db_type"]; ok {
		b.config.DBType = v
	}
	if v, ok := config["db_dsn"]; ok {
		b.config.DBDSN = v
	}
	if v, ok := config["database_max_open_conns"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			b.config.DBMaxOpenConns = n
		}
	} else if v, ok := config["db_max_open_conns"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			b.config.DBMaxOpenConns = n
		}
	}
	if v, ok := config["mention_routing"]; ok {
		b.config.MentionRouting = v != "false"
	}

	// Phase 1 requires Azure credentials.
	// NOTE: Re-calling Configure with different Phase 1 credentials does not
	// recreate the TokenProvider or JWTValidator — a process restart is required.
	// This is acceptable for Phase 1 but should be improved for production.
	if b.config.AppID != "" && b.config.AppSecret != "" && b.config.TenantID != "" {
		if b.phase < 1 {
			b.tokenProvider = NewTokenProvider(b.config.AppID, b.config.AppSecret, b.config.TenantID)
			b.jwtValidator = NewJWTValidator(b.config.AppID)

			// Initialize persistence store.
			var storeErr error
			if b.config.DBType == "postgres" {
				if b.config.DBDSN == "" {
					return fmt.Errorf("db_dsn is required when db_type=postgres")
				}
				b.store, storeErr = NewPostgresStoreWithMaxConns(b.config.DBDSN, b.config.DBMaxOpenConns)
			} else {
				b.store, storeErr = NewSQLiteStore(b.config.DBPath)
			}
			if storeErr != nil {
				return fmt.Errorf("initialize store: %w", storeErr)
			}

			// Set up advisory lock for HA mode when using PostgreSQL.
			if b.config.DBType == "postgres" && b.store != nil {
				if locker, ok := b.store.(AdvisoryLocker); ok {
					b.publishLock = NewPublishLockLoop(locker, 0x5C10000A, b.log)
					b.publishLock.OnAcquired = func() error {
						b.log.Info("Acquired publish lock, this instance is primary")
						return nil
					}
					b.publishLock.OnLost = func() {
						b.log.Warn("Lost publish lock, this instance is now standby")
					}
				}
			}

			b.phase = 1
			b.log.Info("Phase 1 configuration complete",
				"app_id", b.config.AppID,
				"tenant_id", b.config.TenantID,
				"listen_address", b.config.ListenAddress,
				"db_type", b.config.DBType,
			)
		}
	}

	// Parse Phase 2 keys.
	if v, ok := config["hub_url"]; ok {
		b.config.HubURL = v
	}
	if v, ok := config["hmac_key"]; ok {
		b.config.HMACKey = v
	}
	if v, ok := config["broker_id"]; ok {
		b.config.BrokerID = v
	}
	if _, ok := config[plugin.ConfigKeyHubInboundConversation]; ok {
		b.config.HubInboundConversation = plugin.HubSupportsInboundConversation(config)
		if b.hubClient != nil {
			b.hubClient.SetHubInboundConversation(b.config.HubInboundConversation)
		}
	}
	if v, ok := config["send_queue_size"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			b.config.SendQueueSize = n
		}
	}
	if v, ok := config["send_min_delay"]; ok {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			b.config.SendMinDelay = d
		}
	}

	// Phase 2 requires hub connection details AND phase 1 to be complete.
	if b.config.HubURL != "" && b.config.HMACKey != "" && b.config.BrokerID != "" {
		if b.phase == 1 {
			b.hubClient = NewHubClient(b.config.HubURL, b.config.HMACKey, b.config.BrokerID, b.log)
			b.hubClient.SetHubInboundConversation(b.config.HubInboundConversation)

			// Initialize outbound messaging components.
			b.sender = NewSender(b.tokenProvider, b.log)
			b.sendQueue = NewSendQueue(b.sender, b.config.SendQueueSize, b.config.SendMinDelay, b.log)

			// Initialize command and callback handlers (Phase 4).
			b.commandHandler = NewCommandHandler(b, b.log)
			b.callbackHandler = NewCallbackHandler(b, b.log)

			b.phase = 2
			b.configured = true
			b.log.Info("Phase 2 configuration complete",
				"hub_url", b.config.HubURL,
				"broker_id", b.config.BrokerID,
			)
		} else if b.phase < 1 {
			b.log.Warn("Hub connection keys provided but Azure credentials not yet configured; deferring phase 2")
		}
	}

	return nil
}

// Subscribe implements MessageBrokerPluginInterface.Subscribe.
// Starts the webhook HTTP server if not already running.
func (b *TeamsBroker) Subscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.phase < 1 {
		return fmt.Errorf("broker not configured (phase 1 required)")
	}

	b.subscriptions[pattern] = true

	if b.serverRunning {
		b.log.Debug("Webhook server already running, added subscription", "pattern", pattern)
		return nil
	}

	// Create and start the webhook server.
	b.webhookServer = NewWebhookServer(b.config.ListenAddress, b.jwtValidator, b, b.log)

	go func() {
		if err := b.webhookServer.Start(); err != nil {
			b.log.Error("Webhook server error", "error", err)
		}
	}()

	b.serverRunning = true
	b.log.Info("Webhook server started", "pattern", pattern, "addr", b.config.ListenAddress)
	return nil
}

// Unsubscribe implements MessageBrokerPluginInterface.Unsubscribe.
// Stops the webhook server if no active subscriptions remain.
func (b *TeamsBroker) Unsubscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.subscriptions, pattern)

	if len(b.subscriptions) == 0 && b.serverRunning && b.webhookServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := b.webhookServer.Stop(ctx); err != nil {
			b.log.Warn("Error stopping webhook server", "error", err)
		}
		b.serverRunning = false
		b.log.Info("Webhook server stopped, no active subscriptions")
	}

	return nil
}

// Publish implements MessageBrokerPluginInterface.Publish.
// Routes outbound messages to Teams conversations using the priority chain:
//  1. Resolved Conversation ExternalRef (or ParentRef / legacy ThreadID) match — look up conversation reference.
//  2. Metadata teams_conversation_id — explicit target.
//  3. ConversationContext — last context for sender+project+agent.
//  4. ChannelLinks broadcast — all channels linked to the project.
func (b *TeamsBroker) Publish(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	if msg == nil {
		return fmt.Errorf("message is nil")
	}

	// Echo prevention: skip messages with scion_origin marker.
	if msg.Metadata != nil {
		if origin, ok := msg.Metadata[OriginMarkerKey]; ok && origin == OriginMarkerValue {
			b.log.Debug("Skipping echo (scion_origin marker)",
				"topic", topic)
			return nil
		}
	}

	// Surface filtering: if the message targets a specific surface that
	// isn't ours (including "native" / "web"), skip it.
	if !plugin.MatchesSurface(msg, "teams") {
		return nil
	}

	b.mu.Lock()
	sendQueue := b.sendQueue
	publishLock := b.publishLock
	b.mu.Unlock()

	// In HA mode, only the primary instance may publish.
	if publishLock != nil && !publishLock.Active() {
		return fmt.Errorf("not primary instance, publish lock not held")
	}

	if sendQueue == nil {
		b.log.Debug("Publish called but send queue not initialized", "topic", topic)
		return nil
	}

	// Mark outbound messages with origin to prevent echo loops.
	if msg.Metadata == nil {
		msg.Metadata = make(map[string]string)
	}
	msg.Metadata[OriginMarkerKey] = OriginMarkerValue

	// Extract project and agent from topic.
	projectID, agentSlug := parsePublishTopic(topic)
	if msg.Metadata["project_id"] == "" && projectID != "" {
		msg.Metadata["project_id"] = projectID
	}

	// Ask-user cards need a request ID so button clicks can be matched to
	// the stored request.
	if msg.Type == messages.TypeInputNeeded && msg.Metadata["request_id"] == "" {
		msg.Metadata["request_id"] = newAskRequestID()
	}

	// Format the message into a Teams Activity.
	activity, err := formatStructuredMessage(msg)
	if err != nil {
		return fmt.Errorf("format message: %w", err)
	}

	// Resolve target conversations via priority chain.
	type sendTarget struct {
		conversationID string
		serviceURL     string
		replyToID      string
	}
	var targets []sendTarget

	b.mu.Lock()
	store := b.store
	b.mu.Unlock()

	// Priority 1: Resolved conversation target (Conversation.ExternalRef /
	// ParentRef, falling back to legacy ThreadID when Conversation is nil).
	convTarget := plugin.ResolveConversationTarget(msg)
	// Direct user conversations and any native-surface user-addressed
	// conversation (direct or group) are strictly recipient-routed and must
	// never broadcast to project-linked channels. Against a pre-P5a hub
	// (Conversation == nil), a "dm:" ExternalRef for a user recipient is also
	// treated as recipient-only. Agent-to-agent observer copies
	// (Recipient: "agent:...") remain eligible for channel-link delivery.
	isUserRecipient := strings.HasPrefix(msg.Recipient, "user:")
	isNativeSurface := msg.Conversation != nil && msg.Conversation.Surface == "native"
	isPreP5aDM := msg.Conversation == nil && strings.HasPrefix(convTarget.ExternalRef, "dm:")
	recipientOnly := isUserRecipient && (convTarget.Kind == "direct" || isNativeSurface || isPreP5aDM)

	if convTarget.Kind != "direct" && convTarget.ExternalRef != "" && store != nil {
		ref, err := store.GetConversationReference(ctx, convTarget.ExternalRef)
		if err != nil {
			b.log.Warn("Error looking up conversation reference", "external_ref", convTarget.ExternalRef, "error", err)
		}
		if ref == nil && convTarget.ParentRef != "" && convTarget.ParentRef != convTarget.ExternalRef {
			ref, err = store.GetConversationReference(ctx, convTarget.ParentRef)
			if err != nil {
				b.log.Warn("Error looking up parent conversation reference", "parent_ref", convTarget.ParentRef, "error", err)
			}
		}
		if ref != nil {
			targets = append(targets, sendTarget{
				conversationID: ref.ConversationID,
				serviceURL:     ref.ServiceURL,
			})
		}
	}

	// Priority 2: Metadata teams_conversation_id.
	if len(targets) == 0 && msg.Metadata != nil {
		if convID, ok := msg.Metadata["teams_conversation_id"]; ok && convID != "" {
			serviceURL := msg.Metadata["teams_service_url"]
			if serviceURL == "" && store != nil {
				ref, err := store.GetConversationReference(ctx, convID)
				if err != nil {
					b.log.Warn("Error looking up conversation reference", "conversation_id", convID, "error", err)
				}
				if ref != nil {
					serviceURL = ref.ServiceURL
				}
			}
			if serviceURL != "" {
				targets = append(targets, sendTarget{
					conversationID: convID,
					serviceURL:     serviceURL,
					replyToID:      msg.Metadata["teams_reply_to_id"],
				})
			}
		}
	}

	// Priority 3: ConversationContext — last context for recipient+project+agent.
	if len(targets) == 0 && msg.Recipient != "" && projectID != "" && store != nil {
		ccSlug := agentSlug
		if ccSlug == "" && strings.HasPrefix(msg.Sender, "agent:") {
			ccSlug = strings.TrimPrefix(msg.Sender, "agent:")
		}

		// Inbound messages save the context under the Teams user ID. Agent
		// replies address the linked hub user (user:<email>), so resolve
		// that to the linked Teams user before the lookup.
		recipientID := msg.RecipientID
		if recipientID == "" {
			recipientID = msg.Recipient
		}
		if email, ok := strings.CutPrefix(msg.Recipient, "user:"); ok && email != "" {
			mapping, err := store.GetUserMappingByEmail(ctx, email)
			if err != nil {
				b.log.Warn("Error looking up user mapping for conversation context", "error", err)
			} else if mapping != nil && mapping.TeamsUserID != "" {
				recipientID = mapping.TeamsUserID
			}
		}

		cc, err := store.GetConversationContext(ctx, recipientID, projectID, ccSlug)
		if err != nil {
			b.log.Warn("Error looking up conversation context", "error", err)
		}
		if cc != nil && cc.LastConversationID != "" {
			ref, err := store.GetConversationReference(ctx, cc.LastConversationID)
			if err != nil {
				b.log.Warn("Error looking up conversation reference for context", "error", err)
			}
			if ref != nil && ref.ServiceURL != "" {
				targets = append(targets, sendTarget{
					conversationID: cc.LastConversationID,
					serviceURL:     ref.ServiceURL,
					replyToID:      cc.LastActivityID,
				})
			}
		}
	}

	// Priority 4: ChannelLinks broadcast.
	if len(targets) == 0 && !recipientOnly && projectID != "" && store != nil {
		links, err := store.GetChannelLinksForProject(ctx, projectID)
		if err != nil {
			b.log.Warn("Error looking up channel links", "project_id", projectID, "error", err)
		}
		for _, link := range links {
			if link.Active {
				ref, err := store.GetConversationReference(ctx, link.ConversationID)
				if err != nil {
					b.log.Warn("Error looking up conversation reference for link", "conversation_id", link.ConversationID, "error", err)
					continue
				}
				if ref != nil && ref.ServiceURL != "" {
					targets = append(targets, sendTarget{
						conversationID: link.ConversationID,
						serviceURL:     ref.ServiceURL,
					})
				}
			}
		}
	}

	if len(targets) == 0 {
		b.log.Debug("No Teams conversation for topic, dropping message", "topic", topic)
		return nil
	}

	// Store ask-user requests before the card is sent so button clicks can
	// be answered. Plain-text messages have no buttons and need no request.
	// If the request cannot be stored, send the question without buttons and
	// ask for a reply message instead.
	if msg.Type == messages.TypeInputNeeded && len(activity.Attachments) > 0 {
		var storeErr error
		if store == nil {
			storeErr = fmt.Errorf("store not initialized")
		} else {
			b.cleanupExpiredAskUsers(ctx, store)
			storeErr = b.storePendingAskUser(ctx, store, msg, projectID, agentSlug, targets[0].conversationID)
		}
		if storeErr != nil {
			b.log.Error("Failed to store pending ask-user request, sending question without buttons",
				"request_id", msg.Metadata["request_id"], "error", storeErr)
			activity = askUserWithoutButtons(msg, askAgentSlug(msg, agentSlug))
		}
	}

	// TODO(Phase 3): Add dedup guard before sending. Discord has dedup
	// protection via message nonces; Teams should get equivalent protection
	// when the Store layer is integrated in Phase 3.

	// Send to each target via the SendQueue.
	// Shallow-copy the activity per target to avoid a data race: the worker
	// goroutine reads the Activity while this loop mutates ReplyToID.
	var sendErrors []error
	for _, target := range targets {
		a := *activity // shallow copy
		if target.replyToID != "" {
			a.ReplyToID = target.replyToID
		} else {
			a.ReplyToID = "" // explicitly clear
		}
		_, sendErr := sendQueue.Enqueue(ctx, target.conversationID, target.serviceURL, &a)
		if sendErr != nil {
			b.log.Error("Failed to send to conversation",
				"conversation_id", target.conversationID,
				"error", sendErr,
			)
			sendErrors = append(sendErrors, sendErr)
		}
	}

	if len(sendErrors) > 0 {
		return fmt.Errorf("failed to send to %d/%d targets", len(sendErrors), len(targets))
	}
	return nil
}

// askUserTTL is how long an ask-user card can be answered.
const askUserTTL = 24 * time.Hour

// newAskRequestID returns a random ask-user request ID.
func newAskRequestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("ask-%d", time.Now().UnixNano())
	}
	return "ask-" + hex.EncodeToString(b)
}

// askUserCleanupInterval is the minimum time between deletions of expired
// ask-user requests.
const askUserCleanupInterval = time.Hour

// cleanupExpiredAskUsers deletes expired ask-user requests, at most once per
// askUserCleanupInterval.
func (b *TeamsBroker) cleanupExpiredAskUsers(ctx context.Context, store Store) {
	b.mu.Lock()
	due := time.Since(b.lastAskCleanup) >= askUserCleanupInterval
	if due {
		b.lastAskCleanup = time.Now()
	}
	b.mu.Unlock()
	if !due {
		return
	}
	if n, err := store.DeleteExpiredAskUsers(ctx); err != nil {
		b.log.Warn("Failed to delete expired ask-user requests", "error", err)
	} else if n > 0 {
		b.log.Debug("Deleted expired ask-user requests", "count", n)
	}
}

// askAgentSlug returns the agent asking the question: the "agent:<slug>"
// sender, or the agent from the topic.
func askAgentSlug(msg *messages.StructuredMessage, topicAgentSlug string) string {
	if strings.HasPrefix(msg.Sender, "agent:") {
		return strings.TrimPrefix(msg.Sender, "agent:")
	}
	return topicAgentSlug
}

// askUserNoButtonsNote is appended when an ask-user question is sent
// without buttons.
func askUserNoButtonsNote(agentSlug string) string {
	if agentSlug == "" {
		return "_Buttons are unavailable for this question. To answer, reply in a linked channel._"
	}
	return fmt.Sprintf("_Buttons are unavailable for this question. To answer, @-mention %s in a linked channel._", agentSlug)
}

// askUserWithoutButtons returns a plain-text activity for an ask-user
// question from agentSlug, listing the choices and how to answer.
func askUserWithoutButtons(msg *messages.StructuredMessage, agentSlug string) *Activity {
	var sb strings.Builder
	if agentSlug != "" {
		fmt.Fprintf(&sb, "[%s] ", agentSlug)
	}
	sb.WriteString(msg.Msg)
	if choices := askUserMetadataChoices(msg); len(choices) > 0 {
		fmt.Fprintf(&sb, "\n\nChoices: %s", strings.Join(choices, ", "))
	}
	sb.WriteString("\n\n" + askUserNoButtonsNote(agentSlug))
	return &Activity{Type: "message", Text: sb.String()}
}

// storePendingAskUser records an ask-user request posted to conversationID.
// An existing request with the same ID is left unchanged. It returns an
// error when the project or agent is unknown, because the answer could not
// be delivered.
func (b *TeamsBroker) storePendingAskUser(ctx context.Context, store Store, msg *messages.StructuredMessage, projectID, topicAgentSlug, conversationID string) error {
	agentSlug := askAgentSlug(msg, topicAgentSlug)
	if projectID == "" {
		projectID = msg.Metadata["project_id"]
	}
	pending := &PendingAskUser{
		RequestID:      msg.Metadata["request_id"],
		ConversationID: stripThreadSuffix(conversationID),
		AgentSlug:      agentSlug,
		ProjectID:      projectID,
		Choices:        askUserChoices(msg),
		ExpiresAt:      time.Now().Add(askUserTTL),
	}
	if pending.ProjectID == "" || pending.AgentSlug == "" {
		return fmt.Errorf("ask-user message without project (%q) or agent (%q)", pending.ProjectID, pending.AgentSlug)
	}
	return store.CreatePendingAskUser(ctx, pending)
}

// parsePublishTopic extracts projectID and agentSlug from a topic string.
// Canonical topics (scion.project.<id>.agent.<slug>.messages) are parsed
// with projectkeys; other topics use the "project.agent.event" form.
func parsePublishTopic(topic string) (projectID, agentSlug string) {
	if parsed, err := projectkeys.ParseTopic(topic); err == nil {
		if parsed.Kind == projectkeys.TopicKindAgent {
			agentSlug = parsed.Actor
		}
		return parsed.ProjectID, agentSlug
	}
	parts := strings.SplitN(topic, ".", 3)
	if len(parts) >= 1 {
		projectID = parts[0]
	}
	if len(parts) >= 2 {
		agentSlug = parts[1]
	}
	return
}

// SetConversationContext persists the conversation context via the store.
func (b *TeamsBroker) SetConversationContext(cc *ConversationContext) error {
	b.mu.Lock()
	store := b.store
	b.mu.Unlock()

	if store != nil {
		if err := store.SetConversationContext(context.Background(), cc); err != nil {
			b.log.Warn("Failed to persist conversation context", "error", err)
			return fmt.Errorf("persist conversation context: %w", err)
		}
	}
	return nil
}

// AddChannelLink creates or updates a channel link via the store.
func (b *TeamsBroker) AddChannelLink(link *ChannelLink) error {
	b.mu.Lock()
	store := b.store
	b.mu.Unlock()

	if store != nil {
		if err := store.CreateChannelLink(context.Background(), link); err != nil {
			b.log.Warn("Failed to persist channel link", "error", err)
			return fmt.Errorf("persist channel link: %w", err)
		}
	}
	return nil
}

// Close implements MessageBrokerPluginInterface.Close.
// Close is idempotent: calling it more than once is safe.
func (b *TeamsBroker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.subscriptions = make(map[string]bool)
	sendQueue := b.sendQueue
	webhookServer := b.webhookServer
	serverRunning := b.serverRunning
	store := b.store
	publishLock := b.publishLock
	commandHandler := b.commandHandler
	b.serverRunning = false
	b.mu.Unlock()

	// Cancel pending polling goroutines in the command handler.
	if commandHandler != nil {
		commandHandler.Close()
	}

	// Release advisory lock first (orderly, no OnLost).
	if publishLock != nil {
		publishLock.ReleaseHandle()
	}

	// Close the send queue: closes per-conversation channels, lets workers
	// drain buffered items, and waits for all workers to finish.
	if sendQueue != nil {
		sendQueue.Close()
	}

	if webhookServer != nil && serverRunning {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := webhookServer.Stop(ctx); err != nil {
			b.log.Warn("Error stopping webhook server on close", "error", err)
		}
	}

	if store != nil {
		if err := store.Close(); err != nil {
			b.log.Warn("Error closing store", "error", err)
		}
	}

	b.log.Info("Teams broker closed")
	return nil
}

// GetInfo implements MessageBrokerPluginInterface.GetInfo.
func (b *TeamsBroker) GetInfo() (*plugin.PluginInfo, error) {
	return &plugin.PluginInfo{
		Name:            "teams",
		Version:         "0.1.0",
		MinScionVersion: "0.1.0",
		ChannelID:       "teams",
		Capabilities:    []string{"inbound", "outbound"},
	}, nil
}

// HealthCheck implements MessageBrokerPluginInterface.HealthCheck.
func (b *TeamsBroker) HealthCheck() (*plugin.HealthStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	details := map[string]string{
		"configured": fmt.Sprintf("%v", b.configured),
		"phase":      fmt.Sprintf("%d", b.phase),
	}

	// Include publish lock status.
	if b.publishLock != nil {
		if b.publishLock.Active() {
			details["publish_lock"] = "primary"
		} else {
			details["publish_lock"] = "standby"
		}
	} else {
		details["publish_lock"] = "disabled"
	}

	if b.sendQueue != nil {
		details["queue_depth"] = fmt.Sprintf("%d", b.sendQueue.Len())
	}

	if b.serverRunning {
		details["webhook_server"] = "running"
		return &plugin.HealthStatus{
			Status:  "healthy",
			Message: "webhook server running",
			Details: details,
		}, nil
	}

	if b.configured {
		details["webhook_server"] = "stopped"
		return &plugin.HealthStatus{
			Status:  "degraded",
			Message: "configured but webhook server not running",
			Details: details,
		}, nil
	}

	return &plugin.HealthStatus{
		Status:  "unhealthy",
		Message: "not fully configured",
		Details: details,
	}, nil
}

// HandleActivity implements the ActivityHandler interface.
// Dispatches activities by type.
func (b *TeamsBroker) HandleActivity(ctx context.Context, activity *Activity) (*InvokeResponse, error) {
	// Upsert conversation reference for every inbound activity.
	b.upsertConversationRef(activity)

	switch activity.Type {
	case "message":
		return nil, b.handleMessage(ctx, activity)
	case "conversationUpdate":
		handleConversationUpdate(activity, b.log)
		return nil, nil
	case "invoke":
		if b.callbackHandler != nil {
			return b.callbackHandler.HandleInvoke(ctx, activity)
		}
		b.log.Debug("Invoke activity received but no callback handler",
			"name", activity.Name,
			"conversation_id", activity.Conversation.ID,
		)
		return &InvokeResponse{Status: 200, Body: map[string]string{"status": "ok"}}, nil
	case "messageReaction":
		b.log.Debug("Message reaction received (ignored in Phase 1)",
			"activity_id", activity.ID,
		)
		return nil, nil
	default:
		b.log.Debug("Unknown activity type, acknowledging",
			"type", activity.Type,
			"activity_id", activity.ID,
		)
		return nil, nil
	}
}

// handleMessage processes an incoming message Activity:
// routes through command handler first, then converts to StructuredMessage
// and delivers it to the hub.
func (b *TeamsBroker) handleMessage(ctx context.Context, activity *Activity) error {
	// Echo prevention: skip messages from the bot itself.  Outbound
	// messages sent via Publish() are echoed back by the Teams platform
	// with activity.From.ID set to the bot's App ID, so comparing the
	// sender identity is the reliable inbound echo guard (design doc §5.6).
	if b.config != nil && activity.From.ID == b.config.AppID {
		b.log.Debug("Skipping message from self", "activity_id", activity.ID)
		return nil
	}

	// Route through command handler before default message handling.
	if b.commandHandler != nil {
		handled, err := b.commandHandler.Handle(ctx, activity)
		if err != nil {
			b.log.Error("Command handler error", "error", err)
		}
		if handled {
			return nil // command was processed, don't forward to hub
		}
	}

	botID := ""
	if b.config != nil {
		botID = b.config.AppID
	}

	msg := activityToStructuredMessage(activity, botID)

	// Apply entity-based mention stripping for more precision.
	if len(activity.Entities) > 0 && botID != "" {
		msg.Msg = stripBotMentionByEntity(activity.Text, botID, activity.Entities)
		if msg.Msg == "" {
			msg.Msg = strings.TrimSpace(activity.Text)
		}
	}

	// Tier 1 mention routing: check if message starts with an @-mention
	// of the bot followed by an agent name.
	if b.config != nil && b.config.MentionRouting {
		if recipient := extractMentionTarget(msg.Msg); recipient != "" {
			msg.Recipient = recipient
			// Strip the agent name from the message text.
			msg.Msg = strings.TrimSpace(strings.TrimPrefix(msg.Msg, recipient))
		}
	}

	b.log.Info("Processing inbound message",
		"from", msg.Sender,
		"sender_id", msg.SenderID,
		"text_length", len(msg.Msg),
		"conversation_id", activity.Conversation.ID,
	)

	if b.hubClient == nil {
		b.log.Warn("Hub client not configured, message not delivered")
		return nil
	}

	// Resolve the channel link so we can build the canonical topic.
	// Thread-based channels append ";messageid=..." to the conversation ID;
	// strip that suffix so we match the channel-level link stored during setup.
	convID := stripThreadSuffix(activity.Conversation.ID)

	b.mu.Lock()
	store := b.store
	b.mu.Unlock()

	var link *ChannelLink
	if store != nil {
		var err error
		link, err = store.GetChannelLink(ctx, convID)
		if err != nil {
			b.log.Warn("Error looking up channel link for topic routing", "error", err)
		}
	}

	if link == nil {
		b.log.Warn("No channel link found, cannot route message to hub",
			"conversation_id", activity.Conversation.ID,
		)
		return nil
	}

	// Determine the target agent slug: prefer mention-routed recipient, then
	// the channel's default agent.
	agentSlug := link.DefaultAgent
	if msg.Recipient != "" {
		slug := msg.Recipient
		if strings.HasPrefix(slug, "agent:") {
			slug = strings.TrimPrefix(slug, "agent:")
		}
		agentSlug = slug
	}

	if agentSlug == "" {
		b.log.Warn("No agent slug resolved for message, cannot build topic",
			"conversation_id", activity.Conversation.ID,
			"project_id", link.ProjectID,
		)
		return nil
	}

	// Ensure Recipient is set when routing via the channel's default agent
	// (no explicit @-mention).  This matches Discord's "agent:" + agentSlug.
	if msg.Recipient == "" && agentSlug != "" {
		msg.Recipient = "agent:" + agentSlug
	}

	// Deliver as the sender's linked Scion account. Unlinked senders get a
	// register hint instead of a silent drop.
	mapping, err := linkedUserByTeamsID(ctx, store, msg.SenderID)
	if problem := linkProblem(mapping, err, unlinkedInboundHint); problem != "" {
		if err != nil {
			b.log.Warn("Error looking up user mapping", "error", err, "teams_user_id", msg.SenderID)
		}
		b.replyText(ctx, activity, problem)
		return nil
	}
	msg.Sender = onBehalfOfUser(mapping)

	// Update conversation context for routing replies back.
	// Placed here (after link resolution) so link.ProjectID is available.
	if msg.SenderID != "" {
		ccSlug := agentSlug
		_ = b.SetConversationContext(&ConversationContext{
			TeamsUserID:        msg.SenderID,
			ProjectID:          link.ProjectID,
			AgentSlug:          ccSlug,
			LastConversationID: activity.Conversation.ID,
			LastActivityID:     activity.ID,
			LastMessageAt:      time.Now(),
		})
	}

	// Populate Channel on the structured message so the hub can correlate.
	msg.Channel = "teams"

	// Ensure ThreadID is set so the hub can route replies back to the
	// correct Teams conversation.  resolveThreadID only sets it for
	// thread replies (replyToId); for top-level messages we fall back to
	// the normalized conversation ID, matching Discord's pattern.
	if msg.ThreadID == "" {
		msg.ThreadID = convID
	}

	topic := projectkeys.AgentTopic(link.ProjectID, agentSlug)
	if err := b.hubClient.DeliverInbound(ctx, topic, msg); err != nil {
		b.log.Error("Failed to deliver message to hub",
			"error", err,
			"conversation_id", activity.Conversation.ID,
		)
		// The webhook has already acknowledged this activity, so report the
		// failure in the conversation.
		b.replyText(ctx, activity, inboundFailureText(err, mapping, link.ProjectSlug, agentSlug))
		return fmt.Errorf("deliver to hub: %w", err)
	}

	b.log.Debug("Message delivered to hub",
		"topic", topic,
		"sender", msg.Sender,
	)
	return nil
}

// unlinkedInboundHint is sent when an unlinked user messages an agent.
const unlinkedInboundHint = "Your message was not delivered. Link your Teams account to Scion first with the `register` command."

// inboundDeliveryFailureText is sent when the hub rejects an inbound message.
func inboundDeliveryFailureText(agentSlug string) string {
	return fmt.Sprintf("Your message to **%s** could not be delivered. Please try again.", agentSlug)
}

// linkCheckFailedText is shown when the sender's account link cannot be read.
const linkCheckFailedText = "Couldn't check your account link. Please try again."

// linkedUserByTeamsID returns the Scion account linked to teamsUserID. It
// returns (nil, nil) when there is no link and an error when the link could
// not be read. Use linkProblem to check that the mapping is usable.
func linkedUserByTeamsID(ctx context.Context, store Store, teamsUserID string) (*TeamsUserMapping, error) {
	if store == nil {
		return nil, fmt.Errorf("store not initialized")
	}
	if teamsUserID == "" {
		return nil, nil
	}
	mapping, err := store.GetUserMapping(ctx, teamsUserID)
	if err != nil {
		return nil, err
	}
	return mapping, nil
}

// linkProblem returns the reply for a sender whose account link cannot be
// used, or "" when mapping is usable. unlinkedText is used when the sender
// has no link.
func linkProblem(mapping *TeamsUserMapping, err error, unlinkedText string) string {
	switch {
	case err != nil:
		return linkCheckFailedText
	case mapping == nil:
		return unlinkedText
	case mapping.ScionEmail == "":
		return staleLinkText
	}
	return ""
}

// replyText sends a plain-text message to the activity's conversation.
func (b *TeamsBroker) replyText(ctx context.Context, activity *Activity, text string) {
	if b.sender == nil {
		b.log.Warn("Sender not initialized, cannot send reply")
		return
	}
	reply := &Activity{Type: "message", Text: text}
	if _, err := b.sender.sendActivity(ctx, activity.ServiceURL, activity.Conversation.ID, reply); err != nil {
		b.log.Error("Failed to send reply", "error", err, "conversation_id", activity.Conversation.ID)
	}
}

// stripThreadSuffix removes the ";messageid=..." suffix that Teams appends to
// conversation IDs for thread-based replies. This lets us match the
// channel-level conversation ID stored during setup.
func stripThreadSuffix(conversationID string) string {
	if idx := strings.Index(conversationID, ";messageid="); idx != -1 {
		return conversationID[:idx]
	}
	return conversationID
}

// extractMentionTarget extracts an agent name from the beginning of
// a message, if present. Returns empty string if no target found.
// Expected format: "agent-name rest of message" or "@agent-name rest of message"
func extractMentionTarget(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}

	// Look for a leading word that looks like an agent slug.
	parts := strings.Fields(text)
	if len(parts) < 2 {
		return ""
	}

	candidate := parts[0]
	// Strip leading @ if present.
	candidate = strings.TrimPrefix(candidate, "@")

	// Agent slugs are typically lowercase with hyphens.
	if isValidAgentSlug(candidate) {
		return candidate
	}

	return ""
}

// isValidAgentSlug checks if a string looks like a valid agent slug.
func isValidAgentSlug(s string) bool {
	if len(s) < 2 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// upsertConversationRef persists the conversation reference via the store.
func (b *TeamsBroker) upsertConversationRef(activity *Activity) {
	ref := &ConversationReference{
		ConversationID:   activity.Conversation.ID,
		ServiceURL:       activity.ServiceURL,
		BotID:            activity.Recipient.ID,
		BotName:          activity.Recipient.Name,
		ConversationType: activity.Conversation.ConversationType,
		ChannelID:        activity.ChannelID,
		UpdatedAt:        time.Now(),
	}

	if activity.Conversation.TenantID != "" {
		ref.TenantID = activity.Conversation.TenantID
	} else if activity.ChannelData != nil && activity.ChannelData.Tenant != nil {
		ref.TenantID = activity.ChannelData.Tenant.ID
	}

	// Extract team ID from channel data.
	if activity.ChannelData != nil {
		if activity.ChannelData.TeamsTeamID != "" {
			ref.TeamID = activity.ChannelData.TeamsTeamID
		} else if activity.ChannelData.Team != nil && activity.ChannelData.Team.ID != "" {
			ref.TeamID = activity.ChannelData.Team.ID
		}
	}

	b.mu.Lock()
	store := b.store
	b.mu.Unlock()

	if store != nil {
		if err := store.UpsertConversationReference(context.Background(), ref); err != nil {
			b.log.Warn("Failed to upsert conversation reference",
				"conversation_id", ref.ConversationID,
				"error", err,
			)
		}
	}
}
