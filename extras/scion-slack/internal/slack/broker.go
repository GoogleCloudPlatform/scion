package slack

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

const (
	defaultDBPath = "slack.db"
	dedupTTL      = 5 * time.Minute
)

// SlackConfig holds Slack-specific configuration parsed from the plugin config map.
type SlackConfig struct {
	BotToken      string
	AppToken      string
	SigningSecret string
	SocketMode    bool
	ListenAddress string
	DBPath        string

	// RoutedInboundEnabled controls whether ordinary user messages use the
	// centralized /api/v1/broker/inbound/routed endpoint instead of legacy
	// /api/v1/broker/inbound. Default false; enable only against an upgraded hub.
	RoutedInboundEnabled bool
}

// inboundPayload is the JSON body sent to the hub API inbound endpoint.
type inboundPayload struct {
	Topic   string                      `json:"topic"`
	Message *messages.StructuredMessage `json:"message"`
	plugin.InboundConversation
}

// routedInboundPayload is the JSON body sent to the hub routed inbound endpoint.
type routedInboundPayload struct {
	ProjectID    string                      `json:"project_id"`
	DefaultAgent string                      `json:"default_agent,omitempty"`
	Message      *messages.StructuredMessage `json:"message"`
	plugin.InboundConversation
}

// routedInboundResult is the success response from the hub routed endpoint.
type routedInboundResult struct {
	Delivered    bool   `json:"delivered"`
	PrimaryAgent string `json:"primary_agent"`
}

// hubError represents a structured error returned by the hub API.
type hubError struct {
	StatusCode int
	Code       string `json:"code"`
	Message    string `json:"message"`
	// ResourceType and DeniedAction are set on a denied request when the hub
	// names what was denied (e.g. "agent" and "list").
	ResourceType string `json:"-"`
	DeniedAction string `json:"-"`
}

func (e *hubError) Error() string {
	return fmt.Sprintf("hub error %d (%s): %s", e.StatusCode, e.Code, e.Message)
}

// userFacingMessage returns the text shown for a failed message delivery.
// email is the sender's linked Scion account email, or "" when unknown.
func (e *hubError) userFacingMessage(email string) string {
	switch e.Code {
	case "agent_not_found":
		return "Target agent not found. Use `/scion agents` to see available agents."
	case "forbidden":
		if e.isStaleAccountLink() {
			return staleAccountLinkText
		}
		return "You don't have permission to message this agent."
	case "message_denied":
		if email == "" {
			return "Your Scion account doesn't have permission to message this agent. Ask a project owner."
		}
		return fmt.Sprintf("Your Scion account (%s) doesn't have permission to message this agent. Ask a project owner.", email)
	case "broker_auth_failed", "unauthorized":
		return "Authentication error — please contact an administrator."
	case "transport_error":
		return "Message delivery could not be confirmed — the service may be temporarily unavailable."
	case "local_error":
		return "Failed to prepare your message for delivery. Please try again or contact an administrator."
	default:
		return "Failed to deliver message. Please try again or contact an administrator."
	}
}

func parseHubError(resp *http.Response) *hubError {
	he := &hubError{StatusCode: resp.StatusCode}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil || len(body) == 0 {
		he.Code = "unknown"
		he.Message = http.StatusText(resp.StatusCode)
		return he
	}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				ResourceType string `json:"resource_type"`
				DeniedAction string `json:"denied_action"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error.Code == "" {
		he.Code = "unknown"
		he.Message = http.StatusText(resp.StatusCode)
		return he
	}
	he.Code = envelope.Error.Code
	he.Message = envelope.Error.Message
	he.ResourceType = envelope.Error.Details.ResourceType
	he.DeniedAction = envelope.Error.Details.DeniedAction
	return he
}

// SlackBroker implements plugin.MessageBrokerPluginInterface with
// Slack Bot API, Socket Mode / HTTP webhooks, slash commands, interactive
// components, and persistent SQLite state.
type SlackBroker struct {
	mu     sync.RWMutex
	closed bool
	log    *slog.Logger

	client       *slackapi.Client
	socketClient *socketmode.Client
	botUserID    string

	hubURL                 string
	hmacKey                string
	brokerID               string
	pluginName             string
	hubInboundConversation bool
	httpClient             *http.Client

	store        Store
	hubClient    HubClient
	registration *RegistrationHandler

	subs map[string]bool

	sentIDs   map[string]time.Time
	sentIDsMu sync.Mutex

	events *eventServer

	projectSlugMap map[string]string

	config *SlackConfig

	hostCallbacks plugin.HostCallbacks
}

// NewBroker creates a new SlackBroker with the given logger.
func NewBroker(log *slog.Logger) *SlackBroker {
	if log == nil {
		log = slog.Default()
	}
	return &SlackBroker{
		subs:       make(map[string]bool),
		sentIDs:    make(map[string]time.Time),
		log:        log,
		pluginName: "slack",
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// SetHostCallbacks implements plugin.HostCallbacksAware.
func (b *SlackBroker) SetHostCallbacks(hc plugin.HostCallbacks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hostCallbacks = hc
}

// Configure sets up the Slack broker from the provided config map.
// Two-phase configuration:
//   - Phase 1 (bot_token present): Creates Slack client, inits SQLite store.
//   - Phase 2 (hub_url present): Sets hub credentials, creates HubClient.
func (b *SlackBroker) Configure(config map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if v, ok := config["hub_url"]; ok {
		b.hubURL = v
	}
	if v, ok := config["hmac_key"]; ok {
		b.hmacKey = v
	}
	if v, ok := config["broker_id"]; ok {
		b.brokerID = v
	}
	if v, ok := config["plugin_name"]; ok {
		b.pluginName = v
	}
	if _, ok := config[plugin.ConfigKeyHubInboundConversation]; ok {
		b.hubInboundConversation = plugin.HubSupportsInboundConversation(config)
	}

	botToken, hasBotToken := config["bot_token"]
	if hasBotToken && botToken != "" {
		cfg := &SlackConfig{
			BotToken:      botToken,
			AppToken:      config["app_token"],
			SigningSecret: config["signing_secret"],
			ListenAddress: config["listen_address"],
		}

		if cfg.ListenAddress == "" {
			cfg.ListenAddress = ":3000"
		}

		if v, ok := config["socket_mode"]; ok && (v == "true" || v == "1") {
			cfg.SocketMode = true
		}

		if !cfg.SocketMode && cfg.SigningSecret == "" {
			return fmt.Errorf("signing_secret is required when socket_mode is false")
		}

		cfg.DBPath = config["db_path"]
		if cfg.DBPath == "" {
			cfg.DBPath = defaultDBPath
		}
		b.config = cfg

		if b.client == nil {
			clientOpts := []slackapi.Option{}
			if cfg.AppToken != "" {
				clientOpts = append(clientOpts, slackapi.OptionAppLevelToken(cfg.AppToken))
			}
			b.client = slackapi.New(botToken, clientOpts...)
		}

		if b.socketClient == nil && cfg.SocketMode && cfg.AppToken != "" {
			b.socketClient = socketmode.New(b.client)
		}

		if b.store == nil {
			store, err := NewSQLiteStore(cfg.DBPath)
			if err != nil {
				return fmt.Errorf("init sqlite store: %w", err)
			}
			b.store = store
		}

		if v, ok := config["routed_inbound_enabled"]; ok {
			cfg.RoutedInboundEnabled = v == "true" || v == "1"
		}

		b.log.Info("Slack broker phase 1 configured",
			"socket_mode", cfg.SocketMode,
			"db_path", cfg.DBPath,
			"routed_inbound_enabled", cfg.RoutedInboundEnabled,
		)
	}

	if b.hubURL != "" && b.client != nil {
		b.hubClient = NewHTTPHubClient(b.hubURL, b.hmacKey, b.brokerID)
		b.registration = NewRegistrationHandler(b.store, b.hubURL, b.hmacKey, b.brokerID, b.log)

		if slugMapJSON, ok := config["project_slug_map"]; ok && slugMapJSON != "" {
			var m map[string]string
			if err := json.Unmarshal([]byte(slugMapJSON), &m); err == nil {
				b.projectSlugMap = m
			}
		}

		b.events = &eventServer{
			client:               b.client,
			socketClient:         b.socketClient,
			signingSecret:        b.config.SigningSecret,
			log:                  b.log,
			store:                b.store,
			hubClient:            b.hubClient,
			registration:         b.registration,
			deliverInbound:       b.deliverInbound,
			deliverRoutedInbound: b.deliverRoutedInbound,
			routedInboundEnabled: b.config.RoutedInboundEnabled,
			onBotUserID: func(id string) {
				b.mu.Lock()
				b.botUserID = id
				b.mu.Unlock()
			},
		}

		b.log.Info("Slack broker phase 2 configured",
			"hub_url", b.hubURL,
			"broker_id", b.brokerID,
		)

		go func() {
			for i := 0; i < 20; i++ {
				time.Sleep(500 * time.Millisecond)
				b.mu.RLock()
				hc := b.hostCallbacks
				b.mu.RUnlock()
				if hc == nil {
					continue
				}
				if err := hc.RequestSubscription(projectkeys.AllProjectsPattern()); err != nil {
					b.log.Warn("Failed to request bootstrap subscription", "error", err)
					continue
				}
				b.log.Info("Requested bootstrap subscription for Slack broker")
				return
			}
			b.log.Error("Bootstrap subscription timed out — host callbacks never became available")
		}()
	}

	return nil
}

// Subscribe records a subscription pattern and starts the event listener
// on the first subscribe call.
func (b *SlackBroker) Subscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return fmt.Errorf("slack broker is closed")
	}

	if b.subs[pattern] {
		return nil
	}

	wasEmpty := len(b.subs) == 0
	b.subs[pattern] = true

	if wasEmpty && b.events != nil {
		go b.startEventListener()
	}

	b.log.Debug("Subscription registered", "pattern", pattern)
	return nil
}

// Unsubscribe removes a subscription pattern.
func (b *SlackBroker) Unsubscribe(pattern string) error {
	b.mu.Lock()

	if !b.subs[pattern] {
		b.mu.Unlock()
		return nil
	}

	delete(b.subs, pattern)
	shouldStop := len(b.subs) == 0
	events := b.events

	b.mu.Unlock()

	if shouldStop && events != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := events.stop(ctx); err != nil {
			b.log.Warn("Failed to stop event listener", "error", err)
		}
	}

	b.log.Debug("Subscription removed", "pattern", pattern)
	return nil
}

// Publish sends a message to Slack channels using dynamic routing.
func (b *SlackBroker) Publish(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return fmt.Errorf("slack broker is closed")
	}
	client := b.client
	store := b.store
	b.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("slack broker not configured")
	}

	if msg == nil {
		return fmt.Errorf("message is nil")
	}

	if !plugin.MatchesSurface(msg, "slack") {
		return nil
	}

	dedupKey := msgDedupKey(msg)
	if dedupKey != "" {
		b.sentIDsMu.Lock()
		if t, ok := b.sentIDs[dedupKey]; ok && time.Since(t) < dedupTTL {
			b.sentIDsMu.Unlock()
			b.log.Debug("Skipping duplicate message", "topic", topic, "dedup_key", dedupKey)
			return nil
		}
		b.sentIDs[dedupKey] = time.Now()
		b.pruneSentIDsLocked()
		b.sentIDsMu.Unlock()
	}

	projectID, agentSlug := parseTopicComponents(topic)

	// Discard the retired end-of-turn assistant-reply mirror; an older hub
	// may still forward it.
	if msg.Type == messages.TypeAssistantReply {
		b.log.Debug("Discarding retired assistant-reply message")
		return nil
	}

	var channelIDs []string
	var threadTSs []string
	var fallbackThreadTS string

	convTarget := plugin.ResolveConversationTarget(msg)
	isRecipientRouted := (convTarget.Kind == "direct" ||
		(msg.Conversation != nil && msg.Conversation.Surface == "native") ||
		(msg.Conversation == nil && strings.HasPrefix(convTarget.ExternalRef, "dm:"))) &&
		strings.HasPrefix(msg.Recipient, "user:")
	if convTarget.Kind != "direct" && convTarget.ExternalRef != "" {
		parts := strings.SplitN(convTarget.ExternalRef, ":", 2)
		switch {
		case len(parts) == 2 && isSlackChannelID(parts[0]):
			channelIDs = append(channelIDs, parts[0])
			threadTSs = append(threadTSs, parts[1])
		case convTarget.ParentRef != "" && isSlackChannelID(convTarget.ParentRef):
			// Compose (ParentRef, ExternalRef) when ExternalRef is a bare thread_ts.
			channelIDs = append(channelIDs, convTarget.ParentRef)
			threadTSs = append(threadTSs, convTarget.ExternalRef)
		case isSlackChannelID(convTarget.ExternalRef):
			channelIDs = append(channelIDs, convTarget.ExternalRef)
			threadTSs = append(threadTSs, "")
		case isSlackTimestamp(convTarget.ExternalRef):
			// Legacy pre-P4 row stored bare thread_ts without a channel ID; never
			// post to the timestamp as a channel. Fall through to metadata /
			// recipient / project channel links and attach the thread_ts there.
			fallbackThreadTS = convTarget.ExternalRef
		}
	}

	if len(channelIDs) == 0 && msg.Metadata != nil {
		if chID, ok := msg.Metadata["slack_channel_id"]; ok && chID != "" {
			channelIDs = append(channelIDs, chID)
			ts := ""
			if threadTS, ok := msg.Metadata["slack_thread_ts"]; ok {
				ts = threadTS
			}
			threadTSs = append(threadTSs, ts)
		}
	}

	if len(channelIDs) == 0 && msg.Recipient != "" && store != nil {
		ccSlug := agentSlug
		if ccSlug == "" && strings.HasPrefix(msg.Sender, "agent:") {
			ccSlug = strings.TrimPrefix(msg.Sender, "agent:")
		}
		channelIDs, threadTSs = b.resolveRecipientChannels(ctx, msg.Recipient, projectID, ccSlug)
	}

	if len(channelIDs) == 0 && !isRecipientRouted && projectID != "" && store != nil {
		links, err := store.GetChannelLinksForProject(ctx, projectID)
		if err != nil {
			b.log.Warn("Failed to get channel links for broadcast", "project_id", projectID, "error", err)
		}
		for _, link := range links {
			if link.Active {
				channelIDs = append(channelIDs, link.ChannelID)
				threadTSs = append(threadTSs, "")
			}
		}
	}

	if fallbackThreadTS != "" {
		for i := range threadTSs {
			if threadTSs[i] == "" {
				threadTSs[i] = fallbackThreadTS
			}
		}
	}

	if len(channelIDs) == 0 {
		b.log.Debug("No Slack channel for topic, dropping message", "topic", topic)
		return nil
	}

	// Replace scion user emails with Slack @mentions in the message body.
	// Create a shallow copy to avoid mutating the shared msg pointer.
	if store != nil {
		resolvedMsg := resolveOutboundMentions(ctx, store, msg.Msg)
		if resolvedMsg != msg.Msg {
			msgCopy := *msg
			msgCopy.Msg = resolvedMsg
			msg = &msgCopy
		}
	}

	senderSlug := agentSlug
	if senderSlug == "" && strings.HasPrefix(msg.Sender, "agent:") {
		senderSlug = strings.TrimPrefix(msg.Sender, "agent:")
	}

	isAgentToAgent := strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "agent:")
	isStateChange := msg.Type == messages.TypeStateChange

	var errs []error
	for i, channelID := range channelIDs {
		if store != nil && (isAgentToAgent || isStateChange) {
			link, linkErr := store.GetChannelLink(ctx, channelID)
			if linkErr == nil && link != nil {
				if isAgentToAgent && !link.ShowAgentToAgent {
					continue
				}
				if isStateChange && !link.ShowStateChanges {
					continue
				}
			}
		}

		threadTS := ""
		if i < len(threadTSs) {
			threadTS = threadTSs[i]
		}

		if msg.Type == messages.TypeInputNeeded {
			requestID := generateRequestID()
			blocks := RenderInputNeededBlocks(msg, senderSlug, requestID)

			opts := []slackapi.MsgOption{slackapi.MsgOptionBlocks(blocks...)}
			if threadTS != "" {
				opts = append(opts, slackapi.MsgOptionTS(threadTS))
			}

			_, msgTS, err := client.PostMessage(channelID, opts...)
			if err != nil {
				b.log.Error("Failed to send input-needed message", "channel_id", channelID, "error", err)
				errs = append(errs, err)
				continue
			}

			if store != nil {
				pending := &PendingAskUser{
					RequestID: requestID,
					MessageTS: msgTS,
					ChannelID: channelID,
					AgentSlug: senderSlug,
					ProjectID: projectID,
					ExpiresAt: time.Now().Add(15 * time.Minute),
				}
				if err := store.CreatePendingAskUser(ctx, pending); err != nil {
					b.log.Warn("Failed to save pending ask-user", "error", err)
				}
			}
			continue
		}

		var text string
		if msg.Type == messages.TypeSystem {
			text = FormatSystemMessage(msg)
		} else if isStateChange {
			text = FormatStateChange(msg, agentSlug)
		} else {
			text = FormatWebhookMessage(msg)
		}
		if text == "" {
			continue
		}

		opts := []slackapi.MsgOption{
			slackapi.MsgOptionText(text, false),
		}

		if senderSlug != "" && !isStateChange {
			opts = append(opts, slackapi.MsgOptionUsername(senderSlug))
		}

		if threadTS != "" {
			opts = append(opts, slackapi.MsgOptionTS(threadTS))
		}

		_, _, err := client.PostMessage(channelID, opts...)
		if err != nil {
			b.log.Error("Failed to send Slack message", "channel_id", channelID, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close shuts down the Slack broker.
func (b *SlackBroker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.subs = make(map[string]bool)
	events := b.events
	store := b.store
	b.mu.Unlock()

	if b.registration != nil {
		b.registration.Stop()
	}

	if events != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := events.stop(ctx); err != nil {
			b.log.Warn("Failed to stop event listener", "error", err)
		}
	}

	if store != nil {
		store.Close()
	}

	b.log.Info("Slack broker closed")
	return nil
}

// GetInfo returns plugin metadata.
func (b *SlackBroker) GetInfo() (*plugin.PluginInfo, error) {
	return &plugin.PluginInfo{
		Name:      "slack",
		Version:   "1.0.0",
		ChannelID: "slack",
		Capabilities: []string{
			"echo-filter",
			"socket-mode",
			"http-webhooks",
			"slash-commands",
			"interactive-components",
			"channel-links",
			"user-registration",
		},
	}, nil
}

// HealthCheck returns the runtime health of the Slack broker.
func (b *SlackBroker) HealthCheck() (*plugin.HealthStatus, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.closed {
		return &plugin.HealthStatus{
			Status:  "unhealthy",
			Message: "broker is closed",
		}, nil
	}

	if b.client == nil {
		return &plugin.HealthStatus{
			Status:  "degraded",
			Message: "broker not configured",
		}, nil
	}

	details := map[string]string{
		"subscriptions": fmt.Sprintf("%d", len(b.subs)),
	}

	if b.botUserID != "" {
		details["bot_user_id"] = b.botUserID
	}
	if b.hubURL != "" {
		details["hub_url"] = b.hubURL
	}
	if b.config != nil {
		details["socket_mode"] = strconv.FormatBool(b.config.SocketMode)
	}

	return &plugin.HealthStatus{
		Status:  "healthy",
		Message: "slack bot operational",
		Details: details,
	}, nil
}

// --- Event listener ---

func (b *SlackBroker) startEventListener() {
	b.mu.RLock()
	events := b.events
	cfg := b.config
	b.mu.RUnlock()

	if events == nil || cfg == nil {
		return
	}

	if cfg.SocketMode {
		b.log.Info("Starting Slack Socket Mode listener")
		if err := events.startSocketMode(); err != nil {
			b.log.Error("Socket Mode listener failed", "error", err)
		}
	} else {
		b.log.Info("Starting Slack HTTP listener", "address", cfg.ListenAddress)
		if err := events.startHTTP(cfg.ListenAddress); err != nil && err != http.ErrServerClosed {
			b.log.Error("HTTP listener failed", "error", err)
		}
	}
}

// --- Hub delivery ---

// isSlackChannelID reports whether s looks like a Slack channel/DM/group ID
// (e.g. C0123ABC, G0123ABC, D0123ABC) rather than a bare thread timestamp or
// hub-internal key.
func isSlackChannelID(s string) bool {
	if len(s) < 2 {
		return false
	}
	switch s[0] {
	case 'C', 'G', 'D':
	default:
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// isSlackTimestamp reports whether s looks like a Slack message timestamp
// (digits.digits, e.g. "1700000000.000100").
func isSlackTimestamp(s string) bool {
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot == len(s)-1 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if i == dot {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// slackInboundConversation derives the Phase 11 / P5 top-level conversation
// addressing (surface, external_ref, parent_ref, legacy_ref) for an inbound
// Slack message. Surface is always set to "slack" when msg is non-nil, and
// slackInboundConversation derives the Phase 11 / P5 top-level conversation
// addressing (surface, external_ref, parent_ref, legacy_ref) for an inbound
// Slack message. Surface is always set to "slack" when msg is non-nil, and
// LegacyRef carries the exact pre-P4 message.thread_id value (thread_ts when
// present, otherwise channel_id).
func slackInboundConversation(msg *messages.StructuredMessage) plugin.InboundConversation {
	if msg == nil {
		return plugin.InboundConversation{}
	}
	var channelID, threadTS string
	if msg.Metadata != nil {
		channelID = msg.Metadata["slack_channel_id"]
		threadTS = msg.Metadata["slack_thread_ts"]
	}
	legacyRef := threadTS
	if legacyRef == "" {
		legacyRef = channelID
	}
	conv := plugin.InboundConversation{
		Surface:   "slack",
		LegacyRef: legacyRef,
	}
	if channelID != "" && threadTS != "" {
		conv.ExternalRef = channelID + ":" + threadTS
		conv.ParentRef = channelID
	} else if channelID != "" {
		conv.ExternalRef = channelID
	}
	return conv
}

func (b *SlackBroker) deliverInbound(topic string, msg *messages.StructuredMessage) *hubError {
	b.mu.RLock()
	hubURL := b.hubURL
	hmacKey := b.hmacKey
	brokerID := b.brokerID
	pluginName := b.pluginName
	hubInboundConv := b.hubInboundConversation
	b.mu.RUnlock()

	if hubURL == "" {
		b.log.Debug("No hub URL configured, dropping inbound message", "topic", topic)
		return nil
	}

	payload := inboundPayload{
		Topic:   topic,
		Message: msg,
	}
	if hubInboundConv {
		payload.InboundConversation = slackInboundConversation(msg)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.log.Error("Failed to marshal inbound message", "error", err)
		return nil
	}

	inboundURL := hubURL + "/api/v1/broker/inbound"
	req, err := http.NewRequest("POST", inboundURL, bytes.NewReader(body))
	if err != nil {
		b.log.Error("Failed to create inbound request", "error", err)
		return nil
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Plugin-Name", pluginName)

	if brokerID != "" && hmacKey != "" {
		if err := signInboundRequest(req, brokerID, hmacKey); err != nil {
			b.log.Error("Failed to sign inbound request", "error", err)
			return nil
		}
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		b.log.Error("Failed to deliver inbound message", "error", err, "topic", topic)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		he := parseHubError(resp)
		b.log.Error("Hub rejected inbound message",
			"status", resp.StatusCode, "code", he.Code, "message", he.Message, "topic", topic)
		return he
	}

	io.Copy(io.Discard, resp.Body)
	return nil
}

// deliverRoutedInbound sends a message to the hub's centralized routed inbound
// endpoint. This endpoint handles mention extraction and multi-agent dispatch
// on the hub side, replacing the legacy topic-based single-agent delivery.
func (b *SlackBroker) deliverRoutedInbound(projectID, defaultAgent string, msg *messages.StructuredMessage) (*routedInboundResult, *hubError) {
	b.mu.RLock()
	hubURL := b.hubURL
	hmacKey := b.hmacKey
	brokerID := b.brokerID
	pluginName := b.pluginName
	hubInboundConv := b.hubInboundConversation
	b.mu.RUnlock()

	if hubURL == "" {
		b.log.Debug("No hub URL configured, dropping routed inbound message",
			"project_id", projectID)
		return nil, nil
	}

	payload := routedInboundPayload{
		ProjectID:    projectID,
		DefaultAgent: defaultAgent,
		Message:      msg,
	}
	if hubInboundConv {
		payload.InboundConversation = slackInboundConversation(msg)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.log.Error("Failed to marshal routed inbound message", "error", err)
		return nil, &hubError{Code: "local_error", Message: "Failed to prepare message for delivery."}
	}

	routedURL := hubURL + "/api/v1/broker/inbound/routed"
	req, err := http.NewRequest("POST", routedURL, bytes.NewReader(body))
	if err != nil {
		b.log.Error("Failed to create routed inbound request", "error", err)
		return nil, &hubError{Code: "local_error", Message: "Failed to prepare message for delivery."}
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Plugin-Name", pluginName)

	if brokerID != "" && hmacKey != "" {
		if err := signInboundRequest(req, brokerID, hmacKey); err != nil {
			b.log.Error("Failed to sign routed inbound request", "error", err)
			return nil, &hubError{Code: "local_error", Message: "Failed to prepare message for delivery."}
		}
	}

	// Use a longer timeout for routed requests: the hub may fan out to up to
	// 11 recipients sequentially (30s each), plus preparation overhead.
	client := &http.Client{Timeout: 6 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		b.log.Error("Failed to deliver routed inbound message",
			"error", err, "project_id", projectID)
		// Surface transport failures to the user. Do NOT advise retry —
		// a timeout has uncertain delivery (the hub may have received and
		// processed the request before the client gave up).
		return nil, &hubError{Code: "transport_error", Message: "Message delivery could not be confirmed — the service may be temporarily unavailable."}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		he := parseHubError(resp)
		b.log.Error("Hub rejected routed inbound message",
			"status", resp.StatusCode, "code", he.Code, "message", he.Message,
			"project_id", projectID, "default_agent", defaultAgent)
		return nil, he
	}

	// Parse success response to extract primary_agent for context tracking.
	// Treat read or decode errors as uncertain delivery: return nil result
	// with an uncertain-result hubError so the caller never saves context
	// from a partially populated struct.
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if readErr != nil {
		b.log.Error("Failed to read routed inbound response body",
			"error", readErr, "project_id", projectID)
		return nil, &hubError{Code: "transport_error", Message: "Message delivery could not be confirmed — the service may be temporarily unavailable."}
	}
	var result routedInboundResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		b.log.Error("Failed to decode routed inbound response",
			"error", err, "project_id", projectID)
		return nil, &hubError{Code: "transport_error", Message: "Message delivery could not be confirmed — the service may be temporarily unavailable."}
	}
	return &result, nil
}

// --- Routing helpers ---

func (b *SlackBroker) resolveRecipientChannels(ctx context.Context, recipient, projectID, agentSlug string) ([]string, []string) {
	email := strings.TrimPrefix(recipient, "user:")
	if email == recipient {
		return nil, nil
	}

	b.mu.RLock()
	store := b.store
	b.mu.RUnlock()

	if store == nil {
		return nil, nil
	}

	mapping, err := store.GetUserMappingByEmail(ctx, email)
	if err != nil || mapping == nil {
		return nil, nil
	}

	if agentSlug != "" {
		cc, err := store.GetConversationContext(ctx, mapping.SlackUserID, projectID, agentSlug)
		if err == nil && cc != nil {
			return []string{cc.LastChannelID}, []string{cc.LastThreadTS}
		}
	}

	cc, err := store.GetLatestConversationContext(ctx, mapping.SlackUserID, projectID)
	if err == nil && cc != nil {
		return []string{cc.LastChannelID}, []string{cc.LastThreadTS}
	}

	return nil, nil
}

// --- Topic parsing ---

func parseTopicComponents(topic string) (projectID, agentSlug string) {
	parsed, err := projectkeys.ParseTopic(topic)
	if err == nil {
		projectID = parsed.ProjectID
		if parsed.Kind == projectkeys.TopicKindAgent {
			agentSlug = parsed.Actor
		}
	} else {
		parts := strings.Split(topic, ".")
		for i, part := range parts {
			if part == "project" && i+1 < len(parts) {
				projectID = parts[i+1]
			}
			if part == "agent" && i+1 < len(parts) {
				agentSlug = parts[i+1]
			}
		}
	}
	if projectID == "" {
		projectID = topic
	}
	return projectID, agentSlug
}

// --- Dedup helpers ---

func msgDedupKey(msg *messages.StructuredMessage) string {
	if msg == nil || msg.Msg == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(msg.Sender))
	h.Write([]byte("|"))
	h.Write([]byte(msg.Recipient))
	h.Write([]byte("|"))
	h.Write([]byte(msg.Timestamp))
	h.Write([]byte("|"))
	h.Write([]byte(msg.Type))
	h.Write([]byte("|"))
	h.Write([]byte(msg.Msg))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (b *SlackBroker) pruneSentIDsLocked() {
	if len(b.sentIDs) < 1000 {
		return
	}
	now := time.Now()
	for k, t := range b.sentIDs {
		if now.Sub(t) > dedupTTL {
			delete(b.sentIDs, k)
		}
	}
}

// --- Outbound mention resolution ---

var outboundEmailRe = regexp.MustCompile(`(?:user:)?[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)

// resolveOutboundMentions scans text for scion user emails (with optional
// "user:" prefix) and replaces them with Slack <@user_id> mentions when the
// user is registered.
func resolveOutboundMentions(ctx context.Context, store Store, text string) string {
	if store == nil || text == "" {
		return text
	}

	matches := outboundEmailRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}

	// Cache email→SlackUserID lookups within this call to avoid redundant
	// DB queries when the same email appears multiple times.
	emailCache := make(map[string]string)

	// Process in reverse order so indices remain valid after replacement.
	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]

		// Skip emails embedded in URLs (preceded by '/' or ':').
		if start > 0 {
			prev := text[start-1]
			if prev == '/' || prev == ':' {
				continue
			}
		}
		// Skip emails followed by '/' (URL path).
		if end < len(text) && text[end] == '/' {
			continue
		}

		match := text[start:end]
		email := match
		if strings.HasPrefix(email, "user:") {
			email = strings.TrimPrefix(email, "user:")
		}

		var slackUserID string
		if id, cached := emailCache[email]; cached {
			slackUserID = id
		} else {
			mapping, err := store.GetUserMappingByEmail(ctx, email)
			if err == nil && mapping != nil {
				slackUserID = mapping.SlackUserID
			}
			emailCache[email] = slackUserID
		}

		if slackUserID == "" {
			continue
		}

		text = text[:start] + "<@" + slackUserID + ">" + text[end:]
	}

	return text
}

// --- HMAC auth helpers ---

func signInboundRequest(req *http.Request, brokerID, hmacKey string) error {
	secretKey, err := decodeBase64(hmacKey)
	if err != nil {
		return fmt.Errorf("decode HMAC key: %w", err)
	}
	auth := &apiclient.HMACAuth{
		BrokerID:  brokerID,
		SecretKey: secretKey,
	}
	return auth.ApplyAuth(req)
}

func generateRequestID() string {
	b := make([]byte, 12)
	crand.Read(b)
	return hex.EncodeToString(b)
}
