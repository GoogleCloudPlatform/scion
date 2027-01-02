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

package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"golang.org/x/sync/singleflight"
)

const (
	defaultAgentCacheTTL = 5 * time.Minute
	defaultDBPath        = "telegram_v2.db"
	askUserExpiry        = 30 * time.Minute
)

// TelegramBrokerV2 implements plugin.MessageBrokerPluginInterface with
// dynamic group-link routing, inline keyboard support, and persistent
// SQLite state. It wires together the v2 component handlers (commands,
// callbacks, registration, mentions) into a complete broker.
type TelegramBrokerV2 struct {
	mu     sync.RWMutex
	closed bool
	log    *slog.Logger

	// disableOutboundAttachments, set by the disable_outbound_attachments
	// config key, makes Publish deliver only the text of a message that
	// carries an attachment.
	disableOutboundAttachments bool

	api     *TelegramAPIClient
	botInfo *BotUser

	hubURL                 string
	registerBaseURL        string
	hmacKey                string
	brokerID               string
	pluginName             string
	hubInboundConversation bool
	httpClient             *http.Client

	store Store

	// gen counts the handlers that may still use the store and send queue
	// of the current configuration. A reconfigure closes the previous
	// store and send queue once the previous generation's handlers finish.
	gen *configGen
	// retiring tracks the goroutines that shut down resources of earlier
	// configurations.
	retiring sync.WaitGroup
	// lastRetired is closed when the most recent retirement has finished.
	// Each retirement waits for the one before it, so a configuration's
	// resources outlive the handlers of every older configuration.
	lastRetired chan struct{}

	hubClient HubClient

	subs map[string]bool

	// pollCancel stops the running poll loop; nil when none runs. pollDone
	// is closed when the most recent poll loop has exited. It is kept after
	// that loop is stopped: the next loop waits for it before polling, so
	// two loops never run at once.
	pollCancel context.CancelFunc
	pollDone   chan struct{}
	// lastOffsets maps a bot ID to the last update ID handled for that bot.
	// Update IDs are per bot, so each bot resumes from its own offset. Only
	// the running poll loop reads or writes it; loops never overlap, and
	// each starts after the previous one has exited.
	lastOffsets map[int64]int64

	sentIDs   map[string]time.Time
	sentIDsMu sync.Mutex

	sendQueue *SendQueue

	agentCacheTTL  time.Duration
	projectSlugMap map[string]string // injected by hub: projectID → slug
	// notifyFilter limits, per project, the notification statuses sent to
	// Telegram (project_notify_statuses). Nil sends every status.
	notifyFilter projectNotifyFilter
	// mode ("main", "lead" or "") and leadTemplates are the /new bot mode
	// from the plugin config keys mode and lead_templates.
	mode          string
	leadTemplates string
	// leadTplCache holds per-project agent templates for the lead/main
	// notification split (see notify_lead_filter.go).
	leadTplMu    sync.Mutex
	leadTplCache map[string]leadTplEntry
	leadTplWarn  map[string]bool

	// Webhook mode fields.
	inboundMode   string // "poll" (default) or "webhook"
	webhookServer *WebhookServer
	// webhookURL and webhookSecret are the webhook settings of the current
	// configuration. RegisterWebhook registers them.
	webhookURL    string
	webhookSecret string
	// webhookRegistered is set while this instance holds the webhook
	// registration made by RegisterWebhook (standalone HA lock holder), so
	// a reconfigure registers the new webhook settings too.
	webhookRegistered bool
	// webhookMu serialises Configure, RegisterWebhook and DeregisterWebhook,
	// so the registration always carries the current webhook settings. It
	// is taken before b.mu, and RegisterWebhook makes its network call
	// without holding b.mu.
	webhookMu sync.Mutex

	InboundHandler func(topic string, msg *messages.StructuredMessage)

	hostCallbacks plugin.HostCallbacks

	errorCooldown           map[string]time.Time // key: "chatID:threadID:errorType" → last sent time
	errorCooldownMu         sync.Mutex
	errorCooldownCheckCount int

	// userProjects caches, per linked-user principal, the project IDs that
	// user can read (or that the list failed). Used to scope notification
	// DMs. userProjectsGroup makes concurrent misses for one user share a
	// single hub call.
	userProjects      map[string]userProjectsEntry
	userProjectsMu    sync.Mutex
	userProjectsGroup singleflight.Group

	// agentListRefusals caches, per sender and project, a recent hub refusal
	// (403) of an agent-list request so repeated group messages from a
	// refused sender do not repeat the hub call on every message.
	agentListRefusals   map[agentListRefusalKey]agentListRefusalEntry
	agentListRefusalsMu sync.Mutex

	// dmLastTarget maps a Telegram user ID to the agent they last talked to
	// in their DM with the bot (see dm_routing.go).
	dmLastTarget sync.Map
}

// configGen is one successful configuration. Handlers hold the generation
// that was current when they started until they finish, and use its API
// client, store, hub client, agent cache TTL and component handlers
// throughout, so a reconfigure does not switch a running handler to another
// client, bot or configuration snapshot.
//
// The fields below active are set under b.mu before b.mu is released by
// the Configure that created the generation, and are not changed after.
// Some are set after the poll loop or webhook server has started, so
// handlers must obtain g under b.mu, through acquireGen, acquireGenLocked
// or acquireGenIfCurrent, and may then read these fields without b.mu. The
// poll loop receives g from startPolling under b.mu and reads only api and
// botID before it acquires g.
type configGen struct {
	active sync.WaitGroup

	api           *TelegramAPIClient
	botID         int64
	store         Store
	hubClient     HubClient
	agentCacheTTL time.Duration
	commands      *CommandHandler
	callbacks     *CallbackHandler
	registration  *RegistrationHandler

	// groupMentionOnly and dmOwnAgentsOnly are the routing settings of this
	// configuration (group_mention_only, dm_own_agents_only).
	groupMentionOnly bool
	dmOwnAgentsOnly  bool
}

// acquireGen registers a handler with the current configuration and returns
// it (nil when the broker is not configured) and the function that releases
// it. Callers must not hold b.mu.
func (b *TelegramBrokerV2) acquireGen() (g *configGen, release func()) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.acquireGenLocked()
}

// acquireGenLocked is acquireGen for callers that hold b.mu.
func (b *TelegramBrokerV2) acquireGenLocked() (g *configGen, release func()) {
	g = b.gen
	if g == nil {
		return nil, func() {}
	}
	g.active.Add(1)
	return g, g.active.Done
}

// acquireGenIfCurrent registers a handler with g if g is still the current
// configuration and reports whether it did. A generation that a reconfigure
// has replaced is not acquired: its retirement may already be waiting for
// its handlers to finish.
func (b *TelegramBrokerV2) acquireGenIfCurrent(g *configGen) (release func(), ok bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if g == nil || b.gen != g {
		return nil, false
	}
	g.active.Add(1)
	return g.active.Done, true
}

// retiredConfig holds the resources a reconfigure replaced. Nil fields are
// skipped.
type retiredConfig struct {
	webhookServer *WebhookServer
	gen           *configGen
	sendQueue     *SendQueue
	store         Store
	// pollDone is closed when the poll loop a switch to webhook mode
	// stopped has exited. Configure waits for it after releasing b.mu.
	pollDone <-chan struct{}
	// prev is closed when the previous retirement has finished; done is
	// closed when this one has.
	prev <-chan struct{}
	done chan struct{}
}

// handlerWaitWarnAfter is how long a wait for running handlers lasts before
// it logs a warning (and again each time this period passes). Tests shorten it.
var handlerWaitWarnAfter = 30 * time.Second

// waitForHandlers waits for the handlers counted in g to finish, logging a
// warning while they take longer than handlerWaitWarnAfter. It does not give
// up: closing the store or send queue under a running handler is the failure
// this wait exists to prevent. Handlers are bounded by their HTTP client and
// context timeouts.
func waitForHandlers(g *configGen, log *slog.Logger, what string) {
	finished := make(chan struct{})
	go func() {
		g.active.Wait()
		close(finished)
	}()
	start := time.Now()
	for {
		select {
		case <-finished:
			return
		case <-time.After(handlerWaitWarnAfter):
			log.Warn("Still waiting for running handlers before closing "+what,
				"waited", time.Since(start).Round(time.Second))
		}
	}
}

// shutdown stops the replaced webhook server, waits for the previous
// retirement and for the handlers of the replaced configuration to finish,
// then closes its send queue (messages still queued are sent first) and its
// store.
//
// Handlers keep their configuration's API client, store, hub client,
// agent cache TTL and component handlers, so waiting for this
// configuration's handlers keeps its store open until they have finished.
// Waiting for the previous retirement keeps resource shutdown ordered
// across consecutive reconfigures.
func (r *retiredConfig) shutdown(log *slog.Logger) {
	if r.done != nil {
		defer close(r.done)
	}
	if r.webhookServer != nil {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := r.webhookServer.Stop(stopCtx); err != nil {
			log.Warn("Failed to stop the previous webhook server", "error", err)
		}
		stopCancel()
	}
	if r.prev != nil {
		<-r.prev
	}
	if r.gen != nil {
		waitForHandlers(r.gen, log, "the previous store and send queue")
	}
	if r.sendQueue != nil {
		r.sendQueue.Close()
	}
	if r.store != nil {
		if err := r.store.Close(); err != nil {
			log.Warn("Failed to close the previous store", "error", err)
		}
	}
}

type userProjectsEntry struct {
	ids       map[string]bool
	failed    bool
	fetchedAt time.Time
}

// ttl returns how long the entry is reused.
func (e userProjectsEntry) ttl() time.Duration {
	if e.failed {
		return userProjectsFailureTTL
	}
	return userProjectsCacheTTL
}

// userProjectsCacheTTL bounds how long a user's readable-project set is
// reused for notification DMs.
const userProjectsCacheTTL = time.Minute

// userProjectsFailureTTL bounds how long a failed project list is
// remembered; notification DMs for that user are not sent meanwhile.
const userProjectsFailureTTL = time.Minute

// NewV2 creates a new TelegramBrokerV2 with the given logger.
func NewV2(log *slog.Logger) *TelegramBrokerV2 {
	if log == nil {
		log = slog.Default()
	}
	return &TelegramBrokerV2{
		subs:          make(map[string]bool),
		sentIDs:       make(map[string]time.Time),
		log:           log,
		pluginName:    "telegram",
		httpClient:    &http.Client{Timeout: 10 * time.Second},
		agentCacheTTL: defaultAgentCacheTTL,
		errorCooldown: make(map[string]time.Time),
	}
}

// SetHostCallbacks implements plugin.HostCallbacksAware, allowing the
// host to inject a reverse-channel for dynamic subscription management.
func (b *TelegramBrokerV2) SetHostCallbacks(hc plugin.HostCallbacks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hostCallbacks = hc
}

// Configure sets up the v2 Telegram broker from the provided config map.
//
// The whole config is validated before any Telegram API call, so a
// misconfigured plugin fails fast. Every error return happens before the
// broker is changed, so a failed reconfigure leaves the running store, API
// client, settings and webhook server in place.
//
// A successful reconfigure shuts down the resources it replaced (store, send
// queue, webhook server) in the background, after the handlers that started
// under the previous configuration have finished.
//
// Configure returns an error once the broker is closed.
func (b *TelegramBrokerV2) Configure(config map[string]string) error {
	b.webhookMu.Lock()
	defer b.webhookMu.Unlock()

	b.mu.Lock()
	retired, err := b.configureLocked(config)
	if retired != nil {
		b.retiring.Add(1)
	}
	b.mu.Unlock()

	// The poll loop's handlers take b.mu, so wait for it only now.
	if retired != nil && retired.pollDone != nil {
		<-retired.pollDone
	}
	if retired != nil {
		// Read the logger here: the goroutine outlives Configure and must
		// not read mutable broker fields.
		log := b.log
		go func() {
			defer b.retiring.Done()
			retired.shutdown(log)
		}()
	}
	return err
}

// configureLocked applies config with b.mu held. On success it returns the
// resources of the previous configuration for the caller to shut down.
func (b *TelegramBrokerV2) configureLocked(config map[string]string) (*retiredConfig, error) {
	// Close has shut down (or is shutting down) the current resources; a
	// configuration committed now would retire them a second time and
	// leave its own resources open.
	if b.closed {
		return nil, fmt.Errorf("telegram v2 broker is closed")
	}

	if err := checkRemovedTemplateProfiles(config); err != nil {
		return nil, err
	}

	botToken := config["bot_token"]
	if f := config["bot_token_file"]; f != "" {
		// A second bot instance keeps its token in a file. The file wins over
		// bot_token (the Hub may fill that from the main bot's env secret)
		// and an unreadable, empty or malformed file fails closed.
		tok, err := readBotTokenFile(f, b.log)
		if err != nil {
			return nil, err
		}
		botToken = tok
	}
	if botToken == "" {
		return nil, fmt.Errorf("bot_token is required")
	}

	// Validate hub_url up front so a missing or malformed Hub URL fails fast
	// without mutating the running broker. Phase 1 startup (before hub
	// credentials are injected) omits hub_url, broker_id, and hmac_key.
	nextHubURL := b.hubURL
	if rawHubURL, hasHubURL := config["hub_url"]; hasHubURL {
		validated, err := validateHubURL(rawHubURL)
		if err != nil {
			return nil, err
		}
		nextHubURL = validated
	} else if nextHubURL == "" && (strings.TrimSpace(config["broker_id"]) != "" || strings.TrimSpace(config["hmac_key"]) != "") {
		return nil, fmt.Errorf("hub_url is required when hub credentials (broker_id or hmac_key) are configured")
	}

	// Parse optional agent cache TTL.
	agentCacheTTL := b.agentCacheTTL
	if v, ok := config["agent_cache_ttl"]; ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid agent_cache_ttl: %w", err)
		}
		if d < 0 {
			b.log.Warn("agent_cache_ttl is negative; using the default",
				"agent_cache_ttl", d, "default", defaultAgentCacheTTL)
			d = defaultAgentCacheTTL
		}
		if d > maxAgentCacheTTL {
			b.log.Warn("agent_cache_ttl is longer than the agent-cache retention allows; clamping",
				"agent_cache_ttl", d, "max", maxAgentCacheTTL)
			d = maxAgentCacheTTL
		}
		agentCacheTTL = d
	}

	// Parse inbound mode: "poll" (default) or "webhook".
	inboundMode := "poll"
	if v, ok := config["inbound_mode"]; ok && v != "" {
		switch v {
		case "poll", "webhook":
			inboundMode = v
		default:
			return nil, fmt.Errorf("invalid inbound_mode %q: must be \"poll\" or \"webhook\"", v)
		}
	}

	notifyFilter, err := parseProjectNotifyFilter(config[configKeyProjectNotifyStatuses])
	if err != nil {
		return nil, err
	}
	if unknown := notifyFilter.unknownStatuses(); len(unknown) > 0 {
		b.log.Warn("Unrecognized status in "+configKeyProjectNotifyStatuses+": notifications with it are sent only if the Hub uses this exact status",
			"statuses", strings.Join(unknown, ","))
	}

	// disable_outbound_attachments guards host files, so a value that is not
	// a boolean fails Configure instead of silently leaving it off.
	disableOutboundAttachments := false
	if v := strings.TrimSpace(config[configKeyDisableOutboundAttachments]); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid %s %q: must be true or false", configKeyDisableOutboundAttachments, v)
		}
		disableOutboundAttachments = on
	}

	botMode, leadTemplates, err := resolveBotMode(config)
	if err != nil {
		return nil, err
	}
	groupMentionOnly, err := configBool(config, configKeyGroupMentionOnly, envGroupMentionOnly)
	if err != nil {
		return nil, err
	}
	dmOwnAgentsOnly, err := configBool(config, configKeyDMOwnAgentsOnly, envDMOwnAgentsOnly)
	if err != nil {
		return nil, err
	}
	if botMode != "" && strings.TrimSpace(leadTemplates) == "" {
		b.log.Warn("mode is set but lead_templates is empty: the lead bot starts no agents, the main bot refuses none",
			"mode", botMode)
	}

	webhookURL := config["webhook_url"]
	webhookSecret := config["webhook_secret"]
	if inboundMode == "webhook" {
		if webhookURL == "" {
			return nil, fmt.Errorf("webhook_url is required when inbound_mode is \"webhook\"")
		}
		// The webhook listener verifies every inbound request against this
		// secret, so it is required in webhook mode, including standalone HA
		// mode (skip_set_webhook=true).
		if webhookSecret == "" {
			return nil, fmt.Errorf("webhook_secret is required when inbound_mode is \"webhook\"")
		}
	}

	// Open the store and check the bot token with a new API client. Neither
	// replaces the running ones until the Telegram calls below succeed.
	api := NewAPIClient(botToken, config["api_base_url"])

	// Initialize store: Postgres if database_url is set, otherwise SQLite.
	var store Store
	if databaseURL, ok := config["database_url"]; ok && databaseURL != "" {
		s, err := NewPostgresStoreWithMaxConns(databaseURL, parsePostgresMaxOpenConns(config))
		if err != nil {
			return nil, fmt.Errorf("init postgres store: %w", err)
		}
		store = s
	} else {
		dbPath := config["db_path"]
		if dbPath == "" {
			dbPath = defaultDBPath
		}
		s, err := openSQLiteStore(dbPath)
		if err != nil {
			return nil, fmt.Errorf("init store: %w", err)
		}
		store = s
	}

	// Validate bot token.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bot, err := api.GetMe(ctx)
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("failed to validate bot token: %w", err)
	}

	// Bind a new webhook listener before setWebhook and before changing the
	// broker, so an unavailable address fails with nothing changed. When the
	// running server already listens on the configured address (Configure is
	// called twice: first with plugin config, then with hub credentials), it
	// keeps serving and only its secret is updated below.
	var newWebhookServer *WebhookServer
	if inboundMode == "webhook" {
		webhookListen := config["webhook_listen"]
		if webhookListen == "" {
			webhookListen = ":9094"
		}
		if b.webhookServer == nil || b.webhookServer.listenAddr != webhookListen {
			newWebhookServer = NewWebhookServer(webhookListen, webhookSecret, b.handleWebhookUpdate, b.log)
			if _, err := newWebhookServer.Listen(); err != nil {
				store.Close()
				return nil, fmt.Errorf("failed to start webhook server: %w", err)
			}
		}
	}

	// In standalone HA mode, skip_set_webhook=true means this instance
	// should start the HTTP listener but NOT call setWebhook. Only the
	// lock holder calls RegisterWebhook() separately; once it has, a
	// reconfigure registers the new webhook settings here.
	if inboundMode == "webhook" && (config["skip_set_webhook"] != "true" || b.webhookRegistered) {
		if err := api.SetWebhook(ctx, webhookURL, webhookSecret); err != nil {
			if newWebhookServer != nil {
				_ = newWebhookServer.Stop(ctx)
			}
			store.Close()
			return nil, fmt.Errorf("failed to set webhook: %w", err)
		}
	}

	// Leaving webhook mode: remove the webhook registration, or getUpdates
	// fails with a conflict and polling cannot start.
	//
	// For the same bot (also when its credential was rotated, which revokes
	// the old one), delete through the new client; a failure fails the
	// reconfigure. When the new configuration uses a different bot, the
	// old bot's webhook does not block this bot's polling, so remove it
	// through the old client on a best-effort basis.
	if inboundMode != "webhook" && b.inboundMode == "webhook" {
		if b.botInfo != nil && b.botInfo.ID != bot.ID {
			if err := b.api.DeleteWebhook(ctx); err != nil {
				b.log.Warn("Failed to delete the previous bot's webhook", "error", err)
			}
		} else if err := api.DeleteWebhook(ctx); err != nil {
			store.Close()
			return nil, fmt.Errorf("failed to delete webhook: %w", err)
		}
	}

	prevHubURL := b.hubURL
	b.hubURL = nextHubURL
	if prevHubURL != b.hubURL {
		b.clearUserProjectsCache()
	}
	b.registerBaseURL = resolveRegisterBaseURL(config, b.hubURL)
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

	// Commit. The previous store, send queue and generation are retired;
	// the webhook server is added below if it is replaced or no longer used.
	retired := &retiredConfig{
		gen: b.gen, sendQueue: b.sendQueue, store: b.store,
		prev: b.lastRetired, done: make(chan struct{}),
	}
	b.lastRetired = retired.done
	b.gen = &configGen{
		api:              api,
		botID:            bot.ID,
		store:            store,
		agentCacheTTL:    agentCacheTTL,
		groupMentionOnly: groupMentionOnly,
		dmOwnAgentsOnly:  dmOwnAgentsOnly,
	}

	b.clearDMTargets("")
	b.clearLeadTemplates()

	b.api = api
	b.store = store
	b.botInfo = bot
	b.agentCacheTTL = agentCacheTTL
	b.notifyFilter = notifyFilter
	b.mode = botMode
	b.leadTemplates = leadTemplates
	b.inboundMode = inboundMode
	b.webhookURL = webhookURL
	b.webhookSecret = webhookSecret
	if inboundMode != "webhook" {
		b.webhookRegistered = false
	}

	// Initialize send queue with rate limiting.
	sqSize := 0
	if v, ok := config["send_queue_size"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			sqSize = n
		}
	}
	var sqDelay time.Duration
	if v, ok := config["send_min_delay"]; ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			sqDelay = d
		}
	}
	b.sendQueue = NewSendQueue(b.api, b.log, sqSize, sqDelay)

	b.disableOutboundAttachments = disableOutboundAttachments

	// downloads_path is retired: inbound attachments go through the hub.
	if v, ok := config["downloads_path"]; ok && v != "" {
		b.log.Warn("The downloads_path setting is no longer supported and is ignored; " +
			"inbound attachments are delivered through the hub. Remove it from the plugin configuration.")
	}

	if !bot.CanReadAllGroupMessages {
		b.log.Warn("Bot has privacy mode enabled (can_read_all_group_messages=false). " +
			"Group members must use /commands or reply to bot messages. " +
			"Regular @mentions will NOT be delivered. " +
			"Disable via BotFather: /mybots → Bot Settings → Group Privacy → Turn OFF.")
	}

	b.registerBotCommands(ctx)

	// Switch the webhook server: serve the listener bound above in place of
	// the old server, or keep the running server with the new credential. In
	// poll mode a running webhook server is no longer used. A replaced
	// server is stopped after b.mu is released.
	if inboundMode == "webhook" {
		if newWebhookServer != nil {
			retired.webhookServer = b.webhookServer
			// Listen succeeded above, so Serve cannot fail here.
			if err := newWebhookServer.Serve(); err != nil {
				b.log.Error("Failed to serve webhook listener", "error", err)
			}
			b.webhookServer = newWebhookServer
		} else {
			b.webhookServer.SetSecretToken(webhookSecret)
		}
	} else if b.webhookServer != nil {
		retired.webhookServer = b.webhookServer
		b.webhookServer = nil
	}

	// Switch inbound delivery: stop the running poll loop, which polls with
	// the previous client. Webhook mode waits for it to exit (Configure
	// does so after releasing b.mu). Poll mode starts a new loop with the
	// new client for the existing subscriptions; the new loop waits for the
	// old one to exit before it polls, so Configure need not wait for a
	// running handler.
	pollDone := b.stopPollingLocked()
	if inboundMode == "webhook" {
		retired.pollDone = pollDone
	} else if len(b.subs) > 0 {
		b.startPolling()
	}

	// Resolve transport auth for IAP-protected hub endpoints.
	// Uses the same ResolveBrokerTransport pattern as the runtime broker.
	transportMode := config["transport_mode"]
	transportAudience := config["transport_audience"]
	src, mode, tErr := resolveBrokerTransport(transportMode, transportAudience, nil)
	if tErr != nil {
		b.log.Warn("Failed to resolve transport auth, continuing without IAP tokens", "error", tErr)
	}
	// Build a new client from the default transport (nil) each time, so
	// transport auth wraps it once however often the broker is
	// reconfigured, and handlers of the previous configuration keep the
	// client they started with.
	var transport http.RoundTripper
	if src != nil {
		transport = transportauth.Wrap(transport, src, mode)
		b.log.Info("Transport auth configured for Telegram v2 broker",
			"mode", transportMode, "audience", transportAudience)
	}
	b.httpClient = &http.Client{Timeout: 10 * time.Second, Transport: transport}

	// Create hub client, sharing the broker's (possibly wrapped) httpClient.
	b.hubClient = NewHTTPHubClient(b.hubURL, b.hmacKey, b.brokerID, b.httpClient)
	b.gen.hubClient = b.hubClient

	// Create component handlers.
	b.gen.commands = NewCommandHandler(b.store, b.api, b.hubClient, bot.Username, b.log)
	b.gen.commands.rememberDM = b.rememberDMConversation
	// Background creates hold the generation like any handler, so the store
	// stays open until they finish. Called from a handler that already holds
	// the generation, so the count is never zero here.
	gen := b.gen
	b.gen.commands.track = func() func() {
		gen.active.Add(1)
		return gen.active.Done
	}
	b.gen.commands.templateBrokers = config["template_brokers"]
	b.gen.commands.mode, b.gen.commands.leadTemplates = b.mode, b.leadTemplates
	b.gen.callbacks = NewCallbackHandler(b.store, b.api, b.hubClient, b.log)
	b.gen.registration = NewRegistrationHandler(b.store, b.api, b.hubURL, b.registerBaseURL, b.hmacKey, b.brokerID, b.httpClient, b.log)
	b.gen.registration.onLinkChange = func(telegramUserID string) {
		b.clearAgentListRefusals(telegramUserID)
		b.clearDMTargets(telegramUserID)
	}

	// Handle v1 migration: import chat routes as group links.
	if routesJSON, ok := config["v1_chat_routes"]; ok && routesJSON != "" {
		b.importV1ChatRoutes(ctx, routesJSON)
	} else if routesJSON, ok := config["chat_routes"]; ok && routesJSON != "" {
		b.importV1ChatRoutes(ctx, routesJSON)
	}

	// Handle v1 migration: import user mappings.
	if mappingsJSON, ok := config["user_mappings"]; ok && mappingsJSON != "" {
		b.importV1UserMappings(ctx, mappingsJSON)
	}

	// Parse hub-injected project slug map (projectID → slug).
	if slugMapJSON, ok := config["project_slug_map"]; ok && slugMapJSON != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(slugMapJSON), &m); err == nil {
			b.projectSlugMap = m

			projects := make([]ProjectOption, 0, len(m))
			for id, slug := range m {
				projects = append(projects, ProjectOption{ID: id, Slug: slug})
			}
			b.gen.commands.SetProjects(projects)
			b.gen.callbacks.SetProjects(projects)
		}
	}

	// After hub credentials are available, resolve any group link slugs that
	// were stored as UUIDs during the first Configure() call (before hub_url
	// was injected). Run synchronously so errors are visible in startup logs.
	if b.hubURL != "" && len(b.projectSlugMap) > 0 {
		slugCtx, slugCancel := context.WithTimeout(context.Background(), 15*time.Second)
		b.resolveStaleGroupSlugs(slugCtx)
		slugCancel()
	}

	storeBackend := "sqlite"
	if _, ok := config["database_url"]; ok && config["database_url"] != "" {
		storeBackend = "postgres"
	}
	if b.hubURL == "" {
		b.log.Warn("Telegram v2 broker configured without hub_url; Hub API calls and DM project checks will fail until hub_url is configured")
	}
	b.log.Info("Telegram v2 broker configured",
		"bot_username", bot.Username,
		"bot_id", bot.ID,
		"hub_url", b.hubURL,
		"broker_id", b.brokerID,
		"store_backend", storeBackend,
		"inbound_mode", b.inboundMode,
	)
	return retired, nil
}

// validateHubURL checks that raw is a non-empty absolute http(s) URL with a host.
func validateHubURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("hub_url must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid hub_url %q: must be an absolute http(s) URL with scheme and host", raw)
	}
	return trimmed, nil
}

// resolveRegisterBaseURL selects the base URL for user-facing /register links
// with precedence: register_url → public_url → fallbackHubURL.
func resolveRegisterBaseURL(config map[string]string, fallbackHubURL string) string {
	if v := strings.TrimSpace(config["register_url"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(config["public_url"]); v != "" {
		return v
	}
	return strings.TrimSpace(fallbackHubURL)
}

// openSQLiteStore opens the SQLite store in Configure. Tests replace it to
// observe the store a Configure call opens.
var openSQLiteStore = NewSQLiteStore

// resolveBrokerTransport resolves transport auth in Configure. Tests replace
// it to supply a token source.
var resolveBrokerTransport = transportauth.ResolveBrokerTransport

// callbackHandleTimeout bounds the handling of one callback query, received
// by webhook or by long polling.
const callbackHandleTimeout = 10 * time.Second

// handleWebhookUpdate dispatches an update received by the webhook server,
// with the configuration current when it arrives.
func (b *TelegramBrokerV2) handleWebhookUpdate(update Update) {
	g, release := b.acquireGen()
	defer release()
	if g == nil {
		return
	}
	if update.CallbackQuery != nil {
		cbCtx, cbCancel := context.WithTimeout(context.Background(), callbackHandleTimeout)
		defer cbCancel()
		b.handleCallbackQuery(cbCtx, g, update.CallbackQuery)
	}
	if update.Message != nil {
		b.handleIncomingMessageV2(g, update.Message)
	}
}

// RegisterWebhook calls the Telegram setWebhook API to register the webhook
// URL and credential of the current configuration. In standalone HA mode,
// only the lock holder should call this. Until DeregisterWebhook, each
// reconfigure registers its webhook settings as well.
//
// webhookMu keeps a concurrent reconfigure from changing the settings while
// they are registered; b.mu is not held during the call, so handlers keep
// running.
func (b *TelegramBrokerV2) RegisterWebhook() error {
	b.webhookMu.Lock()
	defer b.webhookMu.Unlock()

	b.mu.RLock()
	api, mode := b.api, b.inboundMode
	webhookURL, webhookSecret := b.webhookURL, b.webhookSecret
	b.mu.RUnlock()

	if api == nil {
		return fmt.Errorf("broker not configured")
	}
	if mode != "webhook" {
		return fmt.Errorf("broker is not in webhook mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := api.SetWebhook(ctx, webhookURL, webhookSecret); err != nil {
		return err
	}

	b.mu.Lock()
	b.webhookRegistered = true
	b.mu.Unlock()
	return nil
}

// DeregisterWebhook calls the Telegram deleteWebhook API to remove the
// webhook registration. Called when the lock holder loses the lock.
func (b *TelegramBrokerV2) DeregisterWebhook() error {
	b.webhookMu.Lock()
	defer b.webhookMu.Unlock()

	b.mu.Lock()
	api := b.api
	b.webhookRegistered = false
	b.mu.Unlock()

	if api == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return api.DeleteWebhook(ctx)
}

// registerBotCommands sets the bot's command menu in Telegram for autocomplete.
// It registers separate command lists for private chats and group chats.
func (b *TelegramBrokerV2) registerBotCommands(ctx context.Context) {
	privateCommands := []BotCommand{
		{Command: "register", Description: "Link your Telegram account to your scion hub identity"},
		{Command: "unregister", Description: "Remove your Telegram account link"},
		{Command: "restart", Description: "Restart an agent: /restart <project> <agent>"},
		{Command: "projects", Description: "List the projects you can use"},
		{Command: "new", Description: newCommandDescription(b.mode, false)},
		{Command: "status", Description: "Show linked groups and registration status"},
		{Command: "notifications", Description: "Manage agent notification subscriptions"},
		{Command: "help", Description: "Show available commands"},
	}
	groupCommands := []BotCommand{
		{Command: "setup", Description: "Link this group to a scion project"},
		{Command: "agents", Description: "List agents in the linked project"},
		{Command: "restart", Description: "Restart an agent: /restart <agent>"},
		{Command: "new", Description: newCommandDescription(b.mode, true)},
		{Command: "default", Description: "Set the default agent"},
		{Command: "settings", Description: "Configure group settings (observer mode, notifications)"},
		{Command: "unlink", Description: "Unlink this group from its project"},
		{Command: "help", Description: "Show available commands"},
	}

	if err := b.api.SetMyCommands(ctx, privateCommands, &BotCommandScope{Type: "all_private_chats"}); err != nil {
		b.log.Warn("failed to register private chat commands", "error", err)
	}
	if err := b.api.SetMyCommands(ctx, groupCommands, &BotCommandScope{Type: "all_group_chats"}); err != nil {
		b.log.Warn("failed to register group chat commands", "error", err)
	}
}

// resolveStaleGroupSlugs updates GroupLinks where ProjectSlug equals ProjectID
// (i.e., slug was not resolved during initial import). Called after hub credentials
// become available on the second Configure() call.
func (b *TelegramBrokerV2) resolveStaleGroupSlugs(ctx context.Context) {
	// Use the project slug map injected by the hub at configure time.
	// This avoids needing user-level API access from broker credentials.
	if len(b.projectSlugMap) == 0 {
		b.log.Debug("Slug resolution skipped: no project_slug_map injected by hub")
		return
	}
	slugByID := b.projectSlugMap
	b.log.Debug("Slug resolution: using hub-injected project slug map", "count", len(slugByID))

	links, err := b.store.GetAllGroupLinks(ctx)
	if err != nil {
		b.log.Warn("Could not list group links for slug resolution", "error", err)
		return
	}
	for _, link := range links {
		if link.ProjectSlug == link.ProjectID {
			if slug, ok := slugByID[link.ProjectID]; ok {
				link.ProjectSlug = slug
				if err := b.store.SaveGroupLink(ctx, link); err != nil {
					b.log.Warn("Failed to update group link slug", "chat_id", link.ChatID, "error", err)
				} else {
					b.log.Info("Resolved group link project slug", "chat_id", link.ChatID, "project_id", link.ProjectID, "slug", slug)
				}
			}
		}
	}
}

// importV1ChatRoutes parses v1-format chat_routes JSON and creates GroupLinks.
func (b *TelegramBrokerV2) importV1ChatRoutes(ctx context.Context, routesJSON string) {
	var raw map[string]string
	if err := json.Unmarshal([]byte(routesJSON), &raw); err != nil {
		b.log.Warn("Failed to parse v1 chat_routes for migration", "error", err)
		return
	}

	// The broker's project list is fetched at most once per import, and
	// only when a route needs it.
	var (
		projects       []ProjectOption
		projectsLoaded bool
	)
	brokerProjects := func() []ProjectOption {
		if projectsLoaded || b.hubClient == nil {
			return projects
		}
		projectsLoaded = true
		var err error
		if projects, err = b.hubClient.ListProjectsFresh(ctx); err != nil {
			b.log.Warn("Could not list broker projects for v1 route import", "error", err)
		}
		return projects
	}

	imported := 0
	for chatIDStr, topic := range raw {
		chatID, err := strconv.ParseInt(chatIDStr, 10, 64)
		if err != nil {
			b.log.Warn("Invalid chat ID in v1 migration", "chat_id", chatIDStr, "error", err)
			continue
		}

		existing, err := b.store.GetGroupLink(ctx, chatID)
		if err != nil {
			b.log.Warn("Failed to check existing group link", "chat_id", chatID, "error", err)
			continue
		}
		if existing != nil {
			continue
		}

		projectID, agentSlug := parseTopicComponents(normalizeV1RouteTopic(topic))
		// Resolve the project slug from the broker's project list, falling
		// back to the project ID if the hub is unavailable during migration.
		projectSlug := projectID
		for _, p := range brokerProjects() {
			if p.ID == projectID {
				if p.Slug != "" {
					projectSlug = p.Slug
				} else if p.Name != "" {
					projectSlug = p.Name
				}
				break
			}
		}
		link := &GroupLink{
			ChatID:       chatID,
			ProjectID:    projectID,
			ProjectSlug:  projectSlug,
			DefaultAgent: agentSlug,
			LinkedBy:     "v1-migration",
			LinkedAt:     time.Now(),
			Active:       true,
		}
		if err := b.store.SaveGroupLink(ctx, link); err != nil {
			b.log.Warn("Failed to import v1 chat route", "chat_id", chatID, "error", err)
			continue
		}
		imported++
	}
	if imported > 0 {
		b.log.Info("Imported v1 chat routes as group links", "imported", imported)
	}
}

// importV1UserMappings parses v1-format user_mappings JSON and imports them.
func (b *TelegramBrokerV2) importV1UserMappings(ctx context.Context, mappingsJSON string) {
	var raw map[string]string
	if err := json.Unmarshal([]byte(mappingsJSON), &raw); err != nil {
		b.log.Warn("Failed to parse v1 user_mappings for migration", "error", err)
		return
	}
	if err := b.gen.registration.ImportV1Mappings(ctx, raw); err != nil {
		b.log.Warn("V1 user mapping import had errors", "error", err)
	}
}

// parseTopicComponents extracts projectID and agentSlug from a broker topic.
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

// v1LegacyRouteTopicPrefix is the topic prefix used by v1 chat-route exports.
// v1 exports are an immutable snapshot format, so this is the only place
// that recognizes it: normalizeV1RouteTopic rewrites it to the canonical
// prefix before the route is parsed.
const v1LegacyRouteTopicPrefix = "scion.grove."

// normalizeV1RouteTopic rewrites a v1 chat-route export's topic string to use
// the canonical topic prefix, if it still uses the frozen v1 prefix.
func normalizeV1RouteTopic(topic string) string {
	if rest, ok := strings.CutPrefix(topic, v1LegacyRouteTopicPrefix); ok {
		return projectkeys.CanonicalTopicPrefix + "." + rest
	}
	return topic
}

// --- Publish (outbound: Hub → Telegram) ---

// Publish sends a message to Telegram chats using dynamic routing.
func (b *TelegramBrokerV2) Publish(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return fmt.Errorf("telegram v2 broker is closed")
	}
	api := b.api
	store := b.store
	hubClient := b.hubClient
	sq := b.sendQueue
	notifyFilter := b.notifyFilter
	disableOutboundAttachments := b.disableOutboundAttachments
	mode, leadTemplates := b.mode, b.leadTemplates
	g, release := b.acquireGenLocked()
	if g != nil {
		api = g.api
		store = g.store
		hubClient = g.hubClient
	}
	b.mu.RUnlock()
	defer release()

	if api == nil {
		return fmt.Errorf("telegram v2 broker not configured")
	}

	// Telegram v2 relays all messages (no channel filter, matching pre-P4 behavior).

	// Dedup check.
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

	// Determine the project and agent from the topic.
	projectID, agentSlug := parseTopicComponents(topic)

	// Notification statuses the project does not send to Telegram
	// (project_notify_statuses) stay in the Hub's web inbox only.
	if b.notifySuppressed(ctx, store, notifyFilter, msg, projectID, agentSlug) {
		return nil
	}

	// Lead and main bots share a project: a lead agent's notifications go
	// to the lead bot only.
	if b.notifyOtherBot(ctx, store, hubClient, mode, leadTemplates, msg, projectID, agentSlug) {
		return nil
	}

	// Route system messages to linked groups (similar to state-change
	// with notify_in_group). System messages are operational notices and
	// do not need DM routing.
	if msg != nil && msg.Type == messages.TypeSystem {
		if store != nil && projectID != "" {
			links, _ := store.GetGroupLinksForProject(ctx, projectID)
			for _, link := range links {
				if link.Active && link.NotifyInGroup {
					text := FormatSystemCard(msg)
					if text != "" {
						if sq != nil {
							if _, err := sq.Send(ctx, link.ChatID, text, "HTML", nil, 0); err != nil {
								b.log.Warn("Failed to send system message group notification",
									"chat_id", link.ChatID, "error", err)
							}
						} else if _, err := api.SendMessage(ctx, link.ChatID, text, "HTML"); err != nil {
							b.log.Warn("Failed to send system message group notification",
								"chat_id", link.ChatID, "error", err)
						}
					}
				}
			}
		}
		return nil
	}

	// Route state-change notifications to the user's personal DM
	// instead of the group chat.
	if msg != nil && msg.Type == messages.TypeStateChange {
		// Route state changes to the recipient's personal DM AND to any
		// linked groups that have notify_in_group enabled.
		dmErr := b.publishStateChangeDM(ctx, api, sq, store, hubClient, msg, projectID, agentSlug)
		if store != nil && projectID != "" {
			links, _ := store.GetGroupLinksForProject(ctx, projectID)
			for _, link := range links {
				if link.Active && link.NotifyInGroup {
					text := FormatStateChangeCard(msg, agentSlug)
					if text != "" {
						if sq != nil {
							if _, err := sq.Send(ctx, link.ChatID, text, "HTML", nil, 0); err != nil {
								b.log.Warn("Failed to send state-change group notification",
									"chat_id", link.ChatID, "error", err)
							}
						} else if _, err := api.SendMessage(ctx, link.ChatID, text, "HTML"); err != nil {
							b.log.Warn("Failed to send state-change group notification",
								"chat_id", link.ChatID, "error", err)
						}
					}
				}
			}
		}
		return dmErr
	}

	// Route input-needed prompts to the recipient user's personal DM when
	// the recipient is a known user. Falls through to normal chat routing
	// when there is no user recipient (e.g. metadata-based routing).
	if msg != nil && msg.Type == messages.TypeInputNeeded &&
		strings.HasPrefix(msg.Recipient, "user:") {
		dmErr := b.publishInputNeededDM(ctx, api, sq, store, hubClient, msg, projectID, agentSlug)
		if store != nil && projectID != "" {
			links, _ := store.GetGroupLinksForProject(ctx, projectID)
			for _, link := range links {
				if link.Active && link.NotifyInGroup {
					if err := b.publishInputNeeded(ctx, api, sq, store, []int64{link.ChatID}, msg, agentSlug, projectID); err != nil {
						b.log.Warn("Failed to send input-needed group notification",
							"chat_id", link.ChatID, "error", err)
					}
				}
			}
		}
		return dmErr
	}

	// Collect target chat IDs via dynamic routing.
	var chatIDs []int64

	// Priority 0: Conversation external_ref (Phase 11).
	// When a store and projectID are present, only post to the conversation's
	// chat if it is still an active GroupLink for this project; otherwise fall
	// back to the pre-P4 routing path so unlinking a group stops replies into
	// existing forum-topic conversations. When refused, zero convThreadID so
	// the refused chat's forum topic ID is never attached to a fallback chat (L1).
	convTarget := plugin.ResolveConversationTarget(msg)
	isRecipientRouted := msg != nil &&
		(convTarget.Kind == "direct" ||
			(msg.Conversation != nil && msg.Conversation.Surface == "native") ||
			(msg.Conversation == nil && strings.HasPrefix(convTarget.ExternalRef, "dm:"))) &&
		strings.HasPrefix(msg.Recipient, "user:")

	convChatID, hasConvChatID, convThreadID := parseTelegramConversationTarget(msg)
	if hasConvChatID {
		allowConvChat := true
		if store != nil && projectID != "" {
			link, err := store.GetGroupLink(ctx, convChatID)
			if err != nil {
				b.log.Warn("Failed to verify group link for conversation chat", "chat_id", convChatID, "error", err)
				allowConvChat = false
			} else if link == nil || !link.Active || link.ProjectID != projectID {
				allowConvChat = false
			}
		}
		if allowConvChat {
			chatIDs = append(chatIDs, convChatID)
		} else {
			convThreadID = 0
		}
	}

	// dmChats are the chats found through the recipient's link; after a
	// successful send to a private one, the agent becomes the user's DM target.
	var dmChats []int64
	var dmSlug string
	rememberSent := func(chatID int64) {
		if chatID <= 0 {
			return
		}
		for _, c := range dmChats {
			if c == chatID {
				b.rememberDMTarget(strconv.FormatInt(chatID, 10), projectID, dmSlug)
				return
			}
		}
	}

	// Priority 1: Direct chat ID from metadata.
	if len(chatIDs) == 0 && msg != nil && msg.Metadata != nil {
		if chatIDStr, ok := msg.Metadata["telegram_chat_id"]; ok {
			if chatID, err := strconv.ParseInt(chatIDStr, 10, 64); err == nil {
				chatIDs = append(chatIDs, chatID)
			}
		}
	}

	// Priority 2: Look up via ConversationContext for the recipient.
	if len(chatIDs) == 0 && msg != nil && msg.Recipient != "" && store != nil {
		ccSlug := agentSlug
		if ccSlug == "" && strings.HasPrefix(msg.Sender, "agent:") {
			ccSlug = strings.TrimPrefix(msg.Sender, "agent:")
		}
		var denied bool
		chatIDs, denied = b.resolveRecipientChats(ctx, store, hubClient, msg.Recipient, msg.RecipientID, projectID, ccSlug)
		if denied {
			// The recipient is a linked user who cannot read the project
			// (or the check failed): drop rather than broadcast. The reason
			// was logged by resolveRecipientChats.
			return nil
		}
		// Private chats (positive IDs) resolved here are remembered as the
		// user's DM target once a message has been sent to them.
		dmChats = append(dmChats, chatIDs...)
		dmSlug = ccSlug
	}

	// Priority 3: Broadcast to all GroupLinks for the project. Never broadcast
	// direct or native-surface messages addressed to a user.
	if len(chatIDs) == 0 && !isRecipientRouted && projectID != "" && store != nil {
		links, err := store.GetGroupLinksForProject(ctx, projectID)
		if err != nil {
			b.log.Warn("Failed to get group links for broadcast", "project_id", projectID, "error", err)
		}
		for _, link := range links {
			if link.Active {
				chatIDs = append(chatIDs, link.ChatID)
			}
		}
	}

	if len(chatIDs) == 0 {
		b.log.Debug("No Telegram chat for topic, dropping message", "topic", topic)
		return nil
	}

	// Observer mode: filter agent-to-agent messages per group link setting.
	if msg != nil && !msg.Broadcasted &&
		strings.HasPrefix(msg.Sender, "agent:") &&
		strings.HasPrefix(msg.Recipient, "agent:") {
		filtered := make([]int64, 0, len(chatIDs))
		for _, chatID := range chatIDs {
			link, err := store.GetGroupLink(ctx, chatID)
			if err != nil {
				b.log.Warn("Failed to load group link for observer check", "chat_id", chatID, "error", err)
				filtered = append(filtered, chatID)
				continue
			}
			if link == nil || link.ShowAgentToAgent {
				filtered = append(filtered, chatID)
				continue
			}
			b.log.Debug("Suppressed agent-to-agent message (observer mode off)",
				"chat_id", chatID, "sender", msg.Sender, "recipient", msg.Recipient)
		}
		chatIDs = filtered
		if len(chatIDs) == 0 {
			return nil
		}
	}

	// Discard the retired end-of-turn assistant-reply mirror; an older hub
	// may still forward it.
	if msg != nil && msg.Type == messages.TypeAssistantReply {
		b.log.Debug("Discarding retired assistant-reply message", "sender", msg.Sender)
		return nil
	}

	// Handle InputNeeded messages with inline keyboards.
	if msg != nil && msg.Type == messages.TypeInputNeeded {
		err := b.publishInputNeeded(ctx, api, sq, store, chatIDs, msg, agentSlug, projectID)
		if err == nil {
			for _, c := range chatIDs {
				rememberSent(c)
			}
		}
		return err
	}

	// Determine thread ID for Telegram forum topics.
	var threadOpts []SendOption
	if convThreadID != 0 {
		threadOpts = append(threadOpts, SendOption{MessageThreadID: convThreadID})
	}

	// File attachment: check msg.Attachments (scion CLI --attach flag convention)
	// first, then fall back to telegram_attachment_path metadata key.
	attachPath := ""
	if msg != nil {
		if len(msg.Attachments) > 0 {
			attachPath = msg.Attachments[0]
		} else if msg.Metadata != nil {
			attachPath = msg.Metadata["telegram_attachment_path"]
		}
	}
	if attachPath != "" && disableOutboundAttachments {
		// disable_outbound_attachments: the plugin would otherwise read a file of
		// the Hub host and send it to Telegram past the Hub's own guards, which
		// see only the path in the message body. The text is still delivered.
		b.log.Warn("Outbound attachment dropped (disable_outbound_attachments is set)",
			"project_id", projectID, "agent", agentSlug)
		if strings.TrimSpace(msg.Msg) == "" {
			// Say so instead of sending only the agent header.
			m := *msg
			m.Msg = outboundAttachmentOmitted
			msg = &m
		}
	} else if attachPath != "" {
		// Translate /workspace/<file> → /home/scion/.scion/projects/<projectSlug>/<file>
		// Agent containers mount the hub's project directory as /workspace.
		resolved, err := b.resolveAttachmentPath(ctx, store, attachPath, projectID)
		if err != nil {
			// Never open the unresolved path on this host; deliver the
			// message text without the attachment.
			b.log.Error("Skipping attachment that could not be resolved",
				"attach_path", attachPath, "project_id", projectID, "error", err)
		} else {
			err := b.publishAttachment(ctx, api, chatIDs, msg, agentSlug, resolved, threadOpts...)
			if err == nil {
				for _, c := range chatIDs {
					rememberSent(c)
				}
			}
			return err
		}
	}

	// Resolve recipient's Telegram @username for the message header.
	// Try msg.Recipient first, then fall back to extracting user ID from the topic.
	recipientUsername := ""
	if msg != nil && strings.HasPrefix(msg.Sender, "agent:") && store != nil {
		if strings.HasPrefix(msg.Recipient, "user:") {
			recipientUsername = b.resolveRecipientUsername(ctx, store, msg.Recipient)
		}
		// Fallback: extract user ID from topic (scion.project.<id>.user.<userid>.messages)
		if recipientUsername == "" {
			if userID := extractUserIDFromTopic(topic); userID != "" {
				recipientUsername = b.resolveRecipientUsername(ctx, store, "user:"+userID)
			}
		}
		b.log.Debug("Resolved recipient username for outbound header",
			"recipient", msg.Recipient, "topic", topic, "username", recipientUsername)
	}

	// Replace scion user emails with Telegram @mentions in the message body.
	if msg != nil && store != nil {
		msg.Msg = resolveOutboundMentions(ctx, store, msg.Msg)
	}

	// Format the message for Telegram.
	text := FormatMessageV2(msg, agentSlug, recipientUsername)
	if text == "" {
		return nil
	}

	// Determine reply-to if available.
	var replyToMsgID int64
	if msg != nil && msg.Metadata != nil {
		if v, ok := msg.Metadata["telegram_message_id"]; ok {
			replyToMsgID, _ = strconv.ParseInt(v, 10, 64)
		}
	}

	var errs []error
	for _, chatID := range chatIDs {
		var err error
		if sq != nil {
			var keyboard *InlineKeyboardMarkup
			if replyToMsgID > 0 {
				_, err = sq.Send(ctx, chatID, text, "", keyboard, replyToMsgID, threadOpts...)
			} else {
				_, err = sq.Send(ctx, chatID, text, "", nil, 0, threadOpts...)
			}
		} else if replyToMsgID > 0 {
			_, err = api.SendMessageWithKeyboard(ctx, chatID, text, "", nil, replyToMsgID, threadOpts...)
		} else {
			_, err = api.SendMessage(ctx, chatID, text, "", threadOpts...)
		}
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
				b.log.Warn("Rate-limited by Telegram API, dropping message",
					"chat_id", chatID, "topic", topic,
					"code", apiErr.Code, "retry_after_sec", apiErr.RetryAfterSec,
					"error", err)
				continue
			}
			if errors.As(err, &apiErr) && apiErr.IsMigrated() {
				newChatID := apiErr.MigrateToChatID
				b.log.Info("Group upgraded to supergroup, migrating",
					"old_chat_id", chatID, "new_chat_id", newChatID)
				if store != nil {
					if merr := store.MigrateGroupLink(ctx, chatID, newChatID); merr != nil {
						b.log.Error("Failed to migrate group_link", "error", merr)
					}
				}
				// Retry send with the new chat_id.
				if sq != nil {
					var keyboard *InlineKeyboardMarkup
					if replyToMsgID > 0 {
						_, err = sq.Send(ctx, newChatID, text, "", keyboard, replyToMsgID, threadOpts...)
					} else {
						_, err = sq.Send(ctx, newChatID, text, "", nil, 0, threadOpts...)
					}
				} else if replyToMsgID > 0 {
					_, err = api.SendMessageWithKeyboard(ctx, newChatID, text, "", nil, replyToMsgID, threadOpts...)
				} else {
					_, err = api.SendMessage(ctx, newChatID, text, "", threadOpts...)
				}
				if err != nil {
					b.log.Error("Retry after migration failed", "chat_id", newChatID, "error", err)
					errs = append(errs, err)
				}
				continue
			}
			b.log.Error("Failed to send Telegram message",
				"chat_id", chatID, "error", err)
			errs = append(errs, err)
			continue
		}
		rememberSent(chatID)
	}
	return errors.Join(errs...)
}

// resolveRecipientUsername looks up the Telegram username for a recipient
// string of the form "user:email" or "user:uuid". Returns "" if the
// recipient cannot be resolved.
func (b *TelegramBrokerV2) resolveRecipientUsername(ctx context.Context, store Store, recipient string) string {
	if store == nil || !strings.HasPrefix(recipient, "user:") {
		return ""
	}
	val := strings.TrimPrefix(recipient, "user:")
	if val == "" {
		return ""
	}
	var mapping *TelegramUserMapping
	if strings.Contains(val, "@") {
		mapping, _ = store.GetUserMappingByEmail(ctx, val)
	} else {
		mapping, _ = store.GetUserMappingByScionUserID(ctx, val)
	}
	if mapping != nil && mapping.TelegramUsername != "" {
		return mapping.TelegramUsername
	}
	return ""
}

var outboundEmailRe = regexp.MustCompile(`(?:user:)?[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)

// resolveOutboundMentions scans text for scion user emails (with optional
// "user:" prefix) and replaces them with Telegram @mentions when the user
// is registered and has a username.
func resolveOutboundMentions(ctx context.Context, store Store, text string) string {
	if store == nil || text == "" {
		return text
	}

	matches := outboundEmailRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}

	for i := len(matches) - 1; i >= 0; i-- {
		start, end := matches[i][0], matches[i][1]

		if start > 0 {
			prev := text[start-1]
			if prev == '/' || prev == ':' {
				continue
			}
		}
		if end < len(text) && text[end] == '/' {
			continue
		}

		match := text[start:end]
		email := match
		if strings.HasPrefix(email, "user:") {
			email = strings.TrimPrefix(email, "user:")
		}

		mapping, err := store.GetUserMappingByEmail(ctx, email)
		if err != nil || mapping == nil || mapping.TelegramUsername == "" {
			continue
		}

		text = text[:start] + "@" + mapping.TelegramUsername + text[end:]
	}

	return text
}

// resolveRecipientChats looks up target chats for a specific recipient.
// It first attempts email-based lookup via GetUserMappingByEmail; if that fails
// (e.g. because the hub rewrote the recipient to a display name), it falls back
// to looking up the scion user UUID via GetUserMappingByScionUserID.
//
// denied is true when the recipient is a linked user who cannot read the
// project (or the check failed); the message must then not be sent to any
// chat for that recipient.
func (b *TelegramBrokerV2) resolveRecipientChats(ctx context.Context, store Store, hubClient HubClient, recipient, recipientID, projectID, agentSlug string) (chats []int64, denied bool) {
	// Extract email from "user:email@example.com" format.
	email := strings.TrimPrefix(recipient, "user:")
	if email == recipient {
		return nil, false
	}

	mapping, err := store.GetUserMappingByEmail(ctx, email)
	if err != nil {
		b.log.Error("Failed to look up user mapping by email", "email", email, "error", err)
	}

	// Fallback: try scion user ID lookup (handles display-name recipients).
	if (err != nil || mapping == nil) && recipientID != "" {
		var fallbackErr error
		mapping, fallbackErr = store.GetUserMappingByScionUserID(ctx, recipientID)
		if fallbackErr != nil {
			b.log.Error("Failed to look up user mapping by scion user ID", "recipientID", recipientID, "error", fallbackErr)
			err = fallbackErr
		} else {
			err = nil
		}
	}

	if err != nil || mapping == nil {
		return nil, false
	}

	if ok, reason := b.recipientCanReadProject(ctx, hubClient, mapping, projectID); !ok {
		b.logReadDenial("Not routing to recipient's chat", reason, projectID)
		return nil, true
	}

	cc, err := store.GetConversationContext(ctx, mapping.TelegramUserID, projectID, agentSlug)
	if err != nil || cc == nil {
		// No remembered chat: the user's direct message with the bot. A
		// Telegram user ID is also the ID of that private chat.
		dm, perr := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
		if perr != nil {
			return nil, false
		}
		return []int64{dm}, false
	}

	return []int64{cc.LastChatID}, false
}

// publishInputNeeded sends an InputNeeded message with an inline keyboard.
func (b *TelegramBrokerV2) publishInputNeeded(ctx context.Context, api *TelegramAPIClient, sq *SendQueue, store Store, chatIDs []int64, msg *messages.StructuredMessage, agentSlug, projectID string) error {
	recipientUsername := ""
	if msg != nil && strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "user:") {
		recipientUsername = b.resolveRecipientUsername(ctx, store, msg.Recipient)
	}
	text := FormatMessageV2(msg, agentSlug, recipientUsername)
	if text == "" {
		return nil
	}

	// Parse choices from metadata.
	var choices []string
	if msg.Metadata != nil {
		if choicesJSON, ok := msg.Metadata["choices"]; ok && choicesJSON != "" {
			json.Unmarshal([]byte(choicesJSON), &choices)
		}
	}

	requestID := generateRequestID()

	var errs []error
	for _, chatID := range chatIDs {
		keyboard := buildAskUserKeyboard(requestID, choices)
		var sent *TGMessage
		var err error
		if sq != nil {
			sent, err = sq.Send(ctx, chatID, text, "", keyboard, 0)
		} else if keyboard == nil {
			sent, err = api.SendMessage(ctx, chatID, text, "")
		} else {
			sent, err = api.SendMessageWithKeyboard(ctx, chatID, text, "", keyboard, 0)
		}
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
				b.log.Warn("Rate-limited sending input-needed",
					"chat_id", chatID, "error", err)
				continue
			}
			if errors.As(err, &apiErr) && apiErr.IsMigrated() {
				newChatID := apiErr.MigrateToChatID
				b.log.Info("Group upgraded to supergroup, migrating",
					"old_chat_id", chatID, "new_chat_id", newChatID)
				if store != nil {
					if merr := store.MigrateGroupLink(ctx, chatID, newChatID); merr != nil {
						b.log.Error("Failed to migrate group_link", "error", merr)
					}
				}
				// Retry send with the new chat_id.
				keyboard = buildAskUserKeyboard(requestID, choices)
				if sq != nil {
					sent, err = sq.Send(ctx, newChatID, text, "", keyboard, 0)
				} else if keyboard == nil {
					sent, err = api.SendMessage(ctx, newChatID, text, "")
				} else {
					sent, err = api.SendMessageWithKeyboard(ctx, newChatID, text, "", keyboard, 0)
				}
				if err != nil {
					b.log.Error("Retry after migration failed", "chat_id", newChatID, "error", err)
					errs = append(errs, err)
					continue
				}
				// Save PendingAskUser with the new chat_id.
				pending := &PendingAskUser{
					RequestID: requestID,
					MessageID: sent.MessageID,
					ChatID:    newChatID,
					AgentSlug: agentSlug,
					ProjectID: projectID,
					Choices:   choices,
					ExpiresAt: time.Now().Add(askUserExpiry),
				}
				if store != nil {
					if perr := store.SavePendingAskUser(ctx, pending); perr != nil {
						b.log.Error("Failed to save pending ask user after migration", "error", perr)
					}
				}
				continue
			}
			b.log.Error("Failed to send input-needed message",
				"chat_id", chatID, "error", err)
			errs = append(errs, err)
			continue
		}

		// Save PendingAskUser so the callback handler can match the response.
		pending := &PendingAskUser{
			RequestID: requestID,
			MessageID: sent.MessageID,
			ChatID:    chatID,
			AgentSlug: agentSlug,
			ProjectID: projectID,
			Choices:   choices,
			ExpiresAt: time.Now().Add(askUserExpiry),
		}
		if store != nil {
			if err := store.SavePendingAskUser(ctx, pending); err != nil {
				b.log.Error("Failed to save pending ask user", "error", err)
			}
		}
	}
	return errors.Join(errs...)
}

// publishStateChangeDM sends a state-change notification to the recipient
// user's personal Telegram DM (private chat). The DM chat ID equals the
// user's Telegram user ID. If the recipient cannot be resolved to a
// Telegram user, the message is silently dropped.
func (b *TelegramBrokerV2) publishStateChangeDM(ctx context.Context, api *TelegramAPIClient, sq *SendQueue, store Store, hubClient HubClient, msg *messages.StructuredMessage, projectID, agentSlug string) error {
	if store == nil {
		return nil
	}

	recipientVal := strings.TrimPrefix(msg.Recipient, "user:")
	if recipientVal == msg.Recipient || recipientVal == "" {
		b.log.Debug("State-change recipient is not a user, dropping", "recipient", msg.Recipient)
		return nil
	}

	// Hub may pass recipient as email OR as UUID; try both lookups.
	var mapping *TelegramUserMapping
	var err error
	if strings.Contains(recipientVal, "@") {
		mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
	} else {
		mapping, err = store.GetUserMappingByScionUserID(ctx, recipientVal)
		if err == nil && mapping == nil {
			mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
		}
	}
	if err != nil {
		b.log.Warn("Failed to look up user mapping for state-change DM", "recipient", recipientVal, "error", err)
		return nil
	}
	if mapping == nil {
		b.log.Debug("No user mapping for state-change recipient, dropping", "recipient", recipientVal)
		return nil
	}

	// Respect per-user notification preferences: if the user explicitly
	// disabled notifications for this agent, skip the DM.
	if projectID != "" && agentSlug != "" {
		pref, prefErr := store.GetNotificationPref(ctx, mapping.TelegramUserID, projectID, agentSlug)
		if prefErr != nil {
			b.log.Warn("Failed to check notification pref", "error", prefErr)
		}
		if pref != nil && !pref.Enabled {
			b.log.Debug("User disabled notifications for agent, skipping DM",
				"recipient", recipientVal, "project", projectID, "agent", agentSlug)
			return nil
		}
	}

	if ok, reason := b.recipientCanReadProject(ctx, hubClient, mapping, projectID); !ok {
		b.logReadDenial("Dropping state-change DM", reason, projectID)
		return nil
	}

	tgUserID, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
	if err != nil {
		b.log.Warn("Invalid Telegram user ID in mapping", "telegram_user_id", mapping.TelegramUserID, "error", err)
		return nil
	}

	text := FormatStateChangeCard(msg, agentSlug)
	if text == "" {
		return nil
	}

	if sq != nil {
		_, err = sq.Send(ctx, tgUserID, text, "HTML", nil, 0)
	} else {
		_, err = api.SendMessage(ctx, tgUserID, text, "HTML")
	}
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
			b.log.Warn("Rate-limited sending state-change DM",
				"telegram_user_id", tgUserID, "error", err)
			return nil
		}
		b.log.Error("Failed to send state-change DM",
			"telegram_user_id", tgUserID, "error", err)
		return err
	}

	return nil
}

// publishInputNeededDM sends an InputNeeded prompt to the recipient user's
// personal Telegram DM. When the message has structured choices, inline
// keyboard buttons are shown; otherwise Telegram's ForceReply markup is used
// to pre-focus the reply input. A PendingAskUser record is saved so the
// callback handler can route the user's response back.
func (b *TelegramBrokerV2) publishInputNeededDM(ctx context.Context, api *TelegramAPIClient, sq *SendQueue, store Store, hubClient HubClient, msg *messages.StructuredMessage, projectID, agentSlug string) error {
	if store == nil {
		return nil
	}

	recipientVal := strings.TrimPrefix(msg.Recipient, "user:")
	if recipientVal == msg.Recipient || recipientVal == "" {
		b.log.Debug("InputNeeded recipient is not a user, dropping", "recipient", msg.Recipient)
		return nil
	}

	var mapping *TelegramUserMapping
	var err error
	if strings.Contains(recipientVal, "@") {
		mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
	} else {
		mapping, err = store.GetUserMappingByScionUserID(ctx, recipientVal)
		if err == nil && mapping == nil {
			mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
		}
	}
	if err != nil {
		b.log.Warn("Failed to look up user mapping for input-needed DM", "recipient", recipientVal, "error", err)
		return nil
	}
	if mapping == nil {
		b.log.Debug("No user mapping for input-needed recipient, dropping", "recipient", recipientVal)
		return nil
	}

	if ok, reason := b.recipientCanReadProject(ctx, hubClient, mapping, projectID); !ok {
		b.logReadDenial("Dropping input-needed DM", reason, projectID)
		return nil
	}

	tgUserID, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
	if err != nil {
		b.log.Warn("Invalid Telegram user ID in mapping", "telegram_user_id", mapping.TelegramUserID, "error", err)
		return nil
	}

	text := FormatInputNeededCard(msg, agentSlug)
	if text == "" {
		return nil
	}

	var choices []string
	if msg.Metadata != nil {
		if choicesJSON, ok := msg.Metadata["choices"]; ok && choicesJSON != "" {
			json.Unmarshal([]byte(choicesJSON), &choices)
		}
	}

	requestID := generateRequestID()
	keyboard := buildAskUserKeyboard(requestID, choices)

	var sent *TGMessage
	if keyboard != nil {
		if sq != nil {
			sent, err = sq.Send(ctx, tgUserID, text, "HTML", keyboard, 0)
		} else {
			sent, err = api.SendMessageWithKeyboard(ctx, tgUserID, text, "HTML", keyboard, 0)
		}
	} else {
		sent, err = api.SendMessageWithForceReply(ctx, tgUserID, text, "HTML", nil)
	}
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
			b.log.Warn("Rate-limited sending input-needed DM",
				"telegram_user_id", tgUserID, "error", err)
			return nil
		}
		b.log.Error("Failed to send input-needed DM",
			"telegram_user_id", tgUserID, "error", err)
		return err
	}

	b.rememberDMTarget(mapping.TelegramUserID, projectID, agentSlug)
	pending := &PendingAskUser{
		RequestID: requestID,
		MessageID: sent.MessageID,
		ChatID:    tgUserID,
		AgentSlug: agentSlug,
		ProjectID: projectID,
		Choices:   choices,
		ExpiresAt: time.Now().Add(askUserExpiry),
	}
	if err := store.SavePendingAskUser(ctx, pending); err != nil {
		b.log.Error("Failed to save pending ask user for DM", "error", err)
	}

	return nil
}

// resolveAttachmentPath translates agent-side paths to host-side paths.
//
// Supported container-side paths:
//   - /workspace/<file>  → ~/.scion/projects/<slug>/<file>
//   - /scion-volumes/<name>/<file> → ~/.scion/project-configs/<slug>__<shortUUID>/shared-dirs/<name>/<file>
//   - /workspace/.scion-volumes/<name>/<file> → same as /scion-volumes/<name>/<file>
//
// Also accepts bare relative paths and "workspace/" without leading slash.
// Any path that cannot be translated (one that climbs out of the
// workspace, another absolute path, a project with no known slug, or a
// result outside the project directory) returns an error and no path, as
// does a shared dir path that cannot be resolved: the container path must
// never be opened on this host.
func (b *TelegramBrokerV2) resolveAttachmentPath(ctx context.Context, store Store, attachPath, projectID string) (string, error) {
	originalPath := attachPath

	// Handle /scion-volumes/<name>/... container-internal shared dir paths.
	if strings.HasPrefix(attachPath, "/scion-volumes/") || attachPath == "/scion-volumes" {
		return b.resolveSharedDirAttachmentPath(ctx, store, attachPath, projectID)
	}

	var relPath string
	switch {
	case strings.HasPrefix(attachPath, "/workspace/"):
		relPath = strings.TrimPrefix(attachPath, "/workspace/")
	case attachPath == "/workspace":
		relPath = "."
	case strings.HasPrefix(attachPath, "workspace/"):
		relPath = strings.TrimPrefix(attachPath, "workspace/")
	case attachPath == "workspace":
		relPath = "."
	case !strings.HasPrefix(attachPath, "/"):
		relPath = attachPath
	default:
		return "", fmt.Errorf("attachment path %q is not a workspace or shared dir path", attachPath)
	}

	relPath = filepath.Clean(relPath)
	if strings.HasPrefix(relPath, "..") || (filepath.IsAbs(relPath) && relPath != ".") {
		return "", fmt.Errorf("attachment path %q is outside the workspace", attachPath)
	}

	// In-workspace shared dirs are mounted at /workspace/.scion-volumes/<name>
	// inside containers. Redirect to shared dir resolution.
	if strings.HasPrefix(relPath, ".scion-volumes/") {
		containerPath := "/scion-volumes/" + strings.TrimPrefix(relPath, ".scion-volumes/")
		return b.resolveSharedDirAttachmentPath(ctx, store, containerPath, projectID)
	}
	if relPath == ".scion-volumes" {
		return "", fmt.Errorf("attachment path %q names the shared dirs root, not a shared dir", attachPath)
	}

	slug := b.resolveProjectSlug(ctx, store, projectID)
	if slug == "" {
		return "", fmt.Errorf("attachment path %q: no project slug found for project %q", attachPath, projectID)
	}

	projectDir := filepath.Join("/home/scion/.scion/projects", slug)
	var hostPath string
	if relPath == "." {
		hostPath = projectDir
	} else {
		hostPath = filepath.Join(projectDir, relPath)
		if !strings.HasPrefix(hostPath, projectDir+"/") {
			return "", fmt.Errorf("attachment path %q resolves outside the project directory", attachPath)
		}
	}

	b.log.Debug("Resolved attachment path", "original", originalPath, "resolved", hostPath)
	return hostPath, nil
}

// resolveSharedDirAttachmentPath translates a container-internal shared dir
// path (/scion-volumes/<name>/...) to the host-side path under
// ~/.scion/project-configs/<slug>__<shortUUID>/shared-dirs/<name>/ (or the
// nfs-backed directory, per the shared dir's storage backend). It returns
// an error, and no path, whenever the path is unsafe or cannot be
// resolved; the caller must skip the attachment rather than open the
// container path on this host.
func (b *TelegramBrokerV2) resolveSharedDirAttachmentPath(ctx context.Context, store Store, attachPath, projectID string) (string, error) {
	trimmed := strings.TrimPrefix(attachPath, "/scion-volumes/")
	if trimmed == "" || trimmed == attachPath {
		return "", fmt.Errorf("invalid shared dir attachment path %q", attachPath)
	}

	parts := strings.SplitN(trimmed, "/", 2)
	sharedDirName := parts[0]
	if sharedDirName == "" || sharedDirName == "." || sharedDirName == ".." {
		return "", fmt.Errorf("invalid shared dir name %q in attachment path %q", sharedDirName, attachPath)
	}
	relPath := ""
	if len(parts) > 1 {
		relPath = filepath.Clean(parts[1])
		if strings.HasPrefix(relPath, "..") || filepath.IsAbs(relPath) {
			return "", fmt.Errorf("shared dir attachment path %q leaves its shared dir", attachPath)
		}
	}

	slug := b.resolveProjectSlug(ctx, store, projectID)
	if slug == "" || projectID == "" {
		return "", fmt.Errorf("no project slug or ID for shared dir attachment path %q", attachPath)
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir for shared dir path: %w", err)
	}

	sharedDirBase, err := resolveSharedDirHostPath(home, slug, projectID, sharedDirName)
	if err != nil {
		return "", fmt.Errorf("resolve shared dir %q: %w", sharedDirName, err)
	}
	var hostPath string
	if relPath == "" || relPath == "." {
		hostPath = sharedDirBase
	} else {
		hostPath = filepath.Join(sharedDirBase, relPath)
		if !strings.HasPrefix(hostPath, sharedDirBase+string(filepath.Separator)) {
			return "", fmt.Errorf("shared dir attachment path %q leaves its shared dir", attachPath)
		}
	}

	b.log.Debug("Resolved shared dir attachment path",
		"original", attachPath, "resolved", hostPath)
	return hostPath, nil
}

// resolveProjectSlug looks up the project slug from the store (group links)
// or the hub-injected slug map.
func (b *TelegramBrokerV2) resolveProjectSlug(ctx context.Context, store Store, projectID string) string {
	slug := ""
	if store != nil && projectID != "" {
		links, err := store.GetGroupLinksForProject(ctx, projectID)
		if err == nil && len(links) > 0 && links[0].ProjectSlug != "" {
			slug = links[0].ProjectSlug
		}
	}
	if slug == "" && projectID != "" {
		// Configure replaces projectSlugMap under b.mu; callers run without it.
		b.mu.RLock()
		slug = b.projectSlugMap[projectID]
		b.mu.RUnlock()
	}
	return slug
}

// publishAttachment reads a file from the local filesystem and sends it to
// each target chat via Telegram's sendDocument API. The message body is used
// as the document caption.
//
// This reads from telegram_attachment_path on the local filesystem, which
// requires the plugin process to share a volume mount with the agent that
// wrote the file. This is valid in single-VM / shared-dir setups but will
// NOT work when agents and the plugin run in separate GKE pods with isolated
// volumes. A future telegram_attachment_url metadata key should support
// fetching the file from a URL (e.g. GCS signed URL) instead.
func (b *TelegramBrokerV2) publishAttachment(ctx context.Context, api *TelegramAPIClient, chatIDs []int64, msg *messages.StructuredMessage, agentSlug, attachPath string, opts ...SendOption) error {
	f, err := openAttachmentFile(attachPath)
	if err != nil {
		b.log.Error("Failed to open attachment file",
			"path", attachPath, "error", err)
		return fmt.Errorf("open attachment %q: %w", attachPath, err)
	}
	defer f.Close()

	filename := filepath.Base(strings.ReplaceAll(attachPath, "\\", "/"))
	if name, ok := msg.Metadata["telegram_attachment_name"]; ok && name != "" {
		filename = name
	}

	caption := truncateMessage(FormatMessageV2(msg, agentSlug))
	// Telegram caption limit is 1024 characters.
	if len(caption) > 1024 {
		caption = caption[:1021] + "..."
	}

	var errs []error
	for i, chatID := range chatIDs {
		// Rewind the file reader for each send after the first.
		if i > 0 {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				errs = append(errs, fmt.Errorf("seek attachment for chat %d: %w", chatID, err))
				continue
			}
		}

		_, err := api.SendDocument(ctx, chatID, filename, f, caption, "", opts...)
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
				b.log.Warn("Rate-limited sending attachment",
					"chat_id", chatID, "error", err)
				continue
			}
			b.log.Error("Failed to send attachment",
				"chat_id", chatID, "path", attachPath, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// --- Subscribe / Unsubscribe / Close ---

func (b *TelegramBrokerV2) Subscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return fmt.Errorf("telegram v2 broker is closed")
	}

	if b.subs[pattern] {
		return nil
	}

	wasEmpty := len(b.subs) == 0
	b.subs[pattern] = true

	if wasEmpty && b.api != nil {
		b.startPolling()
	}

	b.log.Debug("Subscription registered", "pattern", pattern)
	return nil
}

func (b *TelegramBrokerV2) Unsubscribe(pattern string) error {
	b.mu.Lock()

	if !b.subs[pattern] {
		b.mu.Unlock()
		return nil
	}

	delete(b.subs, pattern)
	shouldStop := len(b.subs) == 0

	b.mu.Unlock()

	if shouldStop {
		b.stopPolling()
	}

	b.log.Debug("Subscription removed", "pattern", pattern)
	return nil
}

// Close shuts the broker down: it waits for earlier configurations to finish
// retiring, stops inbound delivery, waits for running handlers, then closes
// the send queue and the store. The waits for handlers have no deadline (a
// warning is logged while they run long); handlers are bounded by their HTTP
// client and context timeouts. Configure fails once Close has started.
func (b *TelegramBrokerV2) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.subs = make(map[string]bool)
	store := b.store
	api := b.api
	webhookSrv := b.webhookServer
	inboundMode := b.inboundMode
	sendQueue := b.sendQueue
	gen := b.gen
	b.mu.Unlock()

	// Let earlier configurations finish shutting down first.
	b.retiring.Wait()

	// Shut down inbound transport. The poll loop is stopped in either mode.
	b.stopPolling()
	if inboundMode == "webhook" {
		// Remove the webhook registration from Telegram.
		if api != nil {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := api.DeleteWebhook(shutCtx); err != nil {
				b.log.Warn("Failed to delete webhook on close", "error", err)
			}
			shutCancel()
		}
		// Stop the local HTTP server.
		if webhookSrv != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := webhookSrv.Stop(stopCtx); err != nil {
				b.log.Warn("Failed to stop webhook server", "error", err)
			}
			stopCancel()
		}
	}

	// Handlers still running must finish before the store is closed.
	if gen != nil {
		// Cancel creates in flight; they would otherwise hold the store open
		// for up to createAgentTimeout.
		if gen.commands != nil {
			gen.commands.Shutdown()
		}
		waitForHandlers(gen, b.log, "the store and send queue")
	}

	if sendQueue != nil {
		sendQueue.Close()
	}

	if store != nil {
		store.Close()
	}

	b.log.Info("Telegram v2 broker closed")
	return nil
}

func (b *TelegramBrokerV2) GetInfo() (*plugin.PluginInfo, error) {
	return &plugin.PluginInfo{
		Name:         "telegram",
		Version:      "2.0.0",
		Capabilities: []string{"echo-filter", "long-polling", "telegram-bot-api", "user-registration", "inline-keyboards", "group-links", "mention-routing"},
	}, nil
}

func (b *TelegramBrokerV2) HealthCheck() (*plugin.HealthStatus, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.closed {
		return &plugin.HealthStatus{
			Status:  "unhealthy",
			Message: "broker is closed",
		}, nil
	}

	if b.api == nil || b.botInfo == nil {
		return &plugin.HealthStatus{
			Status:  "degraded",
			Message: "broker not configured",
		}, nil
	}

	details := map[string]string{
		"version":       "v2",
		"subscriptions": fmt.Sprintf("%d", len(b.subs)),
		"bot_username":  "@" + b.botInfo.Username,
		"bot_id":        strconv.FormatInt(b.botInfo.ID, 10),
	}
	if b.hubURL != "" {
		details["hub_url"] = b.hubURL
	}

	return &plugin.HealthStatus{
		Status:  "healthy",
		Message: "telegram v2 bot operational",
		Details: details,
	}, nil
}

// --- Long polling ---

// startPolling starts the poll loop with the current API client unless one
// runs or the broker is in webhook mode. Must be called with b.mu held.
func (b *TelegramBrokerV2) startPolling() {
	if b.inboundMode == "webhook" {
		return // webhook mode handles inbound via HTTP
	}
	if b.pollCancel != nil || b.gen == nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	prev := b.pollDone
	done := make(chan struct{})
	b.pollCancel = cancel
	b.pollDone = done

	go b.pollLoop(ctx, b.gen, prev, done)
	b.log.Info("Telegram v2 polling started")
}

// stopPollingLocked cancels the running poll loop, if any, and returns a
// channel that is closed once the most recent loop has exited (nil if none
// was ever started). Must be called with b.mu held; the caller waits on the
// channel after releasing b.mu, because the loop's handlers take b.mu.
func (b *TelegramBrokerV2) stopPollingLocked() <-chan struct{} {
	if b.pollCancel != nil {
		b.pollCancel()
		b.pollCancel = nil
	}
	return b.pollDone
}

// stopPolling stops the poll loop and waits for it to exit. Callers must not
// hold b.mu.
func (b *TelegramBrokerV2) stopPolling() {
	b.mu.Lock()
	done := b.stopPollingLocked()
	b.mu.Unlock()

	if done != nil {
		<-done
	}
}

// pollLoop long-polls Telegram with the client of configuration g until ctx
// is cancelled, then closes done. It first waits for the previous loop
// (prev) to exit. A reconfigure replaces the configuration under b.mu and
// restarts the loop; updates this loop fetched are handled with g only.
//
// The update offset is kept per bot: the loop resumes from the last update
// handled for its bot (also with a rotated credential), and from the start
// for a bot not polled before. Carrying another bot's offset would make
// this bot's earlier updates look confirmed. Keeping the offset of a bot
// that was switched away from means its handled but not yet confirmed
// updates are not handled again when it returns.
func (b *TelegramBrokerV2) pollLoop(ctx context.Context, g *configGen, prev <-chan struct{}, done chan struct{}) {
	defer close(done)
	if prev != nil {
		<-prev
	}
	if b.lastOffsets == nil {
		b.lastOffsets = make(map[int64]int64)
	}

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		updates, err := b.getUpdatesV2(ctx, g.api, b.lastOffsets[g.botID]+1, longPollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.log.Error("getUpdates failed", "error", err)
			select {
			case <-time.After(defaultPollBackoff):
			case <-ctx.Done():
				return
			}
			continue
		}

		// Stop between updates once cancelled or once g is no longer the
		// current configuration: the next loop fetches the rest of the batch
		// again (for the same bot), as its offset has not passed them. An
		// update being handled when the loop is stopped (for example by a
		// reconfigure) still finishes with g; see handlePolledUpdate.
		for _, update := range updates {
			if ctx.Err() != nil {
				return
			}
			release, ok := b.acquireGenIfCurrent(g)
			if !ok {
				return
			}
			b.lastOffsets[g.botID] = update.UpdateID
			b.handlePolledUpdate(ctx, g, update)
			release()
		}
	}
}

// handlePolledUpdate dispatches an update received by long polling with the
// configuration g that polled it; the caller holds g. ctx is the poll loop's
// context. A callback is handled with a context that stopping the loop does
// not cancel, so it finishes, but that is bounded by callbackHandleTimeout
// like the webhook path, so Close and a switch to webhook mode, which wait
// for the loop, stay bounded.
func (b *TelegramBrokerV2) handlePolledUpdate(ctx context.Context, g *configGen, update Update) {
	if update.CallbackQuery != nil {
		cbCtx, cbCancel := context.WithTimeout(context.WithoutCancel(ctx), callbackHandleTimeout)
		defer cbCancel()
		b.handleCallbackQuery(cbCtx, g, update.CallbackQuery)
	}
	if update.Message != nil {
		b.handleIncomingMessageV2(g, update.Message)
	}
}

// getUpdatesV2 calls GetUpdates with both "message" and "callback_query"
// in allowed_updates, extending the v1 behavior.
func (b *TelegramBrokerV2) getUpdatesV2(ctx context.Context, api *TelegramAPIClient, offset int64, timeout int) ([]Update, error) {
	body := getUpdatesRequest{
		Offset:         offset,
		Timeout:        timeout,
		AllowedUpdates: []string{"message", "callback_query"},
	}

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal getUpdates request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", api.methodURL("getUpdates"), bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("create getUpdates request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := api.pollClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getUpdates request failed: %w", api.redactToken(err))
	}
	defer resp.Body.Close()

	var apiResp apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("decode getUpdates response: %w", err)
	}

	if !apiResp.OK {
		return nil, fmt.Errorf("getUpdates failed: %s (code %d)", apiResp.Description, apiResp.ErrorCode)
	}

	var updates []Update
	if err := json.Unmarshal(apiResp.Result, &updates); err != nil {
		return nil, fmt.Errorf("unmarshal getUpdates result: %w", err)
	}

	return updates, nil
}

// --- Inbound message handling ---

// handleIncomingMessageV2 handles a message with the API client and
// component handlers of configuration g.
func (b *TelegramBrokerV2) handleIncomingMessageV2(g *configGen, tgMsg *TGMessage) {
	if tgMsg == nil {
		return
	}
	hasAttachment := tgMsg.Photo != nil || tgMsg.Document != nil || tgMsg.Audio != nil || tgMsg.Video != nil
	hasSkippedAttachment := tgMsg.Sticker != nil || tgMsg.Animation != nil

	if tgMsg.Text == "" && tgMsg.Caption == "" && !hasAttachment {
		if hasSkippedAttachment {
			b.log.Debug("Skipping unsupported attachment type (sticker/animation)",
				"message_id", tgMsg.MessageID,
				"has_sticker", tgMsg.Sticker != nil,
				"has_animation", tgMsg.Animation != nil)
		}
		return
	}

	// Use caption as text fallback for photo/document/audio/video messages.
	if tgMsg.Text == "" && tgMsg.Caption != "" {
		tgMsg.Text = tgMsg.Caption
	}

	// Echo filtering.
	b.mu.RLock()
	botInfo := b.botInfo
	b.mu.RUnlock()

	if botInfo != nil && tgMsg.From != nil && tgMsg.From.ID == botInfo.ID {
		b.log.Debug("Filtered echo message from bot", "message_id", tgMsg.MessageID)
		return
	}

	// Command handling.
	if strings.HasPrefix(tgMsg.Text, "/") {
		if b.handleCommandV2(g, tgMsg) {
			return
		}
	}

	chatID := tgMsg.Chat.ID

	// DM handling: route text to the user's agent.
	if chatID > 0 {
		b.handleDirectMessage(g, tgMsg)
		return
	}

	// Group message — @-mention routing.
	b.handleGroupMessage(g, tgMsg)
}

// handleCommandV2 dispatches commands to the appropriate handler.
func (b *TelegramBrokerV2) handleCommandV2(g *configGen, tgMsg *TGMessage) bool {
	text := strings.TrimSpace(tgMsg.Text)
	cmd := text
	if idx := strings.Index(cmd, " "); idx != -1 {
		cmd = cmd[:idx]
	}
	if idx := strings.Index(cmd, "@"); idx != -1 {
		cmd = cmd[:idx]
	}

	switch cmd {
	case "/register":
		if strings.Contains(text, "confirm") {
			g.registration.HandleRegisterConfirm(tgMsg)
		} else {
			g.registration.HandleRegister(tgMsg)
		}
		return true
	case "/unregister":
		g.registration.HandleUnregister(tgMsg)
		return true
	}

	return g.commands.HandleCommand(tgMsg)
}

// handleGroupMessage processes a group message through @-mention routing,
// replying through the API client of configuration g.
func (b *TelegramBrokerV2) handleGroupMessage(g *configGen, tgMsg *TGMessage) {
	api := g.api
	chatID := tgMsg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Look up group link.
	link, err := g.store.GetGroupLink(ctx, chatID)
	if err != nil {
		b.log.Error("Failed to get group link", "chat_id", chatID, "error", err)
		return
	}
	if link == nil || !link.Active {
		return
	}

	b.mu.RLock()
	botUsername := ""
	botID := int64(0)
	if b.botInfo != nil {
		botUsername = b.botInfo.Username
		botID = b.botInfo.ID
	}
	b.mu.RUnlock()

	// Resolve effective default agent: topic-level override first, then chat-level.
	effectiveDefault := link.DefaultAgent
	if tgMsg.MessageThreadID != 0 {
		if topicDefault, err := g.store.GetTopicDefault(ctx, chatID, tgMsg.MessageThreadID); err != nil {
			b.log.Error("Failed to get topic default", "error", err)
		} else if topicDefault != "" {
			effectiveDefault = topicDefault
		}
	}

	// Resolve the sender's link before any agent-cache access: a sender
	// the plugin cannot act as is never routed nor served cached data.
	senderLookup := b.lookupSender(ctx, g.store, tgMsg.From)
	if senderLookup.err != nil {
		b.log.Debug("Message from unresolved sender not routed", "chat_id", chatID, "reason", senderLookup.err)
		unresolvedDefault := effectiveDefault
		if g.groupMentionOnly {
			// Unaddressed text reaches no agent in mention-only mode, so it
			// gets no reply either.
			unresolvedDefault = ""
		}
		b.replyUnresolvedSender(ctx, api, tgMsg, botUsername, unresolvedDefault, senderLookup.err)
		return
	}

	// Get project agents (cached per user, refreshed as the sender).
	agents, agentsErr := b.getProjectAgents(ctx, g, link.ProjectID, senderLookup)
	listUnavailable := func(replyTo int64) {
		b.replyAgentListUnavailable(ctx, api, chatID, replyTo, agentsErr, senderLookup.email(), link.ProjectSlug)
	}
	// replyDenied tells a sender the hub denies why their message was not
	// routed, at most once per suppression window.
	replyDenied := func() {
		if b.shouldSuppressError(chatID, int(tgMsg.MessageThreadID), agentListSuppressKey(agentsErr, tgMsg.From)) {
			return
		}
		listUnavailable(tgMsg.MessageID)
	}

	// Resolve target agents from @-mentions.
	targets, isAll := resolveTargetAgents(tgMsg, botUsername, effectiveDefault, agents)

	// Fallback 1: reply-to-bot-message — extract the agent from the replied-to message.
	if len(targets) == 0 && tgMsg.ReplyToMessage != nil && !isForumTopicStub(tgMsg) {
		replyFromID := int64(0)
		if tgMsg.ReplyToMessage.From != nil {
			replyFromID = tgMsg.ReplyToMessage.From.ID
		}
		b.log.Debug("Fallback1: checking reply-to message", "reply_from_id", replyFromID, "bot_id", botID)
		replyBody := tgMessageTextOrCaption(tgMsg.ReplyToMessage)
		replyText := replyBody
		if len([]rune(replyText)) > 100 {
			replyText = string([]rune(replyText)[:100])
		}
		b.log.Debug("Fallback1: reply-to message text sample", "text_prefix", replyText)
		if b.isReplyToBot(tgMsg) {
			slug := extractAgentFromBotMessage(replyBody)
			b.log.Debug("Fallback1: extractAgentFromBotMessage result", "slug", slug)
			if slug != "" {
				// Trust the extracted slug — it came from a message the bot sent.
				// Skip knownAgents validation: the agent may not be in the cached
				// list (e.g., created after the last cache refresh, or not running).
				targets = []string{slug}
			}
		}
	}

	// Fallback 2: most recent conversation context for this user+project.
	if len(targets) == 0 && tgMsg.ReplyToMessage != nil && !isForumTopicStub(tgMsg) {
		b.log.Debug("Fallback1: failed - trying conversation context")
		if b.isReplyToBot(tgMsg) {
			if tgMsg.From != nil {
				senderIDStr := strconv.FormatInt(tgMsg.From.ID, 10)
				cc, err := g.store.GetLatestConversationContext(ctx, senderIDStr, link.ProjectID)
				ccSlug := ""
				if err == nil && cc != nil {
					ccSlug = cc.AgentSlug
				}
				b.log.Debug("Fallback2: conversation context result", "agent_slug", ccSlug, "err", err)
				if ccSlug != "" && slices.Contains(agents, ccSlug) {
					targets = []string{ccSlug}
				}
			}
		}
	}

	// Fallback 3: unaddressed plain text or file attachment → default agent.
	// Skip when the message leads with (offset=0) an @mention of another
	// Telegram user — that's a user-to-user message. Mentions embedded
	// later (offset>0) do not block default routing; resolveUserMentions
	// injects the resolved scion identity for those.
	// Skipped in mention-only mode (groupMentionOnly): unaddressed text is
	// then ignored without a reply.
	if len(targets) == 0 && effectiveDefault != "" && !g.groupMentionOnly {
		hasAttachment := tgMsg.Photo != nil || tgMsg.Document != nil || tgMsg.Audio != nil || tgMsg.Video != nil
		text := strings.TrimSpace(tgMsg.Text)
		textRoutes := text != "" && !strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "@") && !hasNonBotUserMention(tgMsg, botUsername, agents)
		if textRoutes || hasAttachment {
			// Validate default agent against the cached agent list before routing.
			if !slices.Contains(agents, effectiveDefault) {
				threadID := 0
				if tgMsg.MessageThreadID != 0 {
					threadID = int(tgMsg.MessageThreadID)
				}
				errorType := "default_agent_not_found"
				if agentsErr != nil {
					errorType = agentListSuppressKey(agentsErr, tgMsg.From)
				}
				if !b.shouldSuppressError(chatID, threadID, errorType) {
					if agentsErr != nil {
						listUnavailable(tgMsg.MessageID)
					} else {
						errMsg := fmt.Sprintf("Default agent %q is no longer available. Use /agents to see available agents, or /default to change the default.", effectiveDefault)
						api.SendMessageWithKeyboard(ctx, chatID, errMsg, "", nil, tgMsg.MessageID) //nolint:errcheck
					}
				}
				return
			}
			b.log.Debug("Using default agent", "agent", effectiveDefault)
			targets = []string{effectiveDefault}
		}
	}

	if len(targets) == 0 {
		// If the bot was explicitly mentioned but no agent matched, tell the user.
		if isBotMentioned(tgMsg, botUsername) {
			unresolved := extractUnresolvedMentions(tgMsg.Text, botUsername, agents)
			if len(unresolved) > 0 {
				if isForbiddenHubError(agentsErr) {
					replyDenied()
					return
				}
				if agentsErr != nil {
					listUnavailable(0)
					return
				}
				errMsg := fmt.Sprintf("No agent named %q found in this project. Use /agents to see available agents.", unresolved[0])
				api.SendMessage(ctx, chatID, errMsg, "") //nolint:errcheck
			} else if isForbiddenHubError(agentsErr) {
				// The bot was addressed by a sender the hub denies.
				replyDenied()
			}
		} else {
			// Check for @tokens not matching any known agent. Filter out
			// real Telegram user mentions (those have a "mention" entity
			// from the Bot API) so we only flag likely agent-name typos.
			unresolved := extractUnresolvedMentions(tgMsg.Text, botUsername, agents)
			if len(unresolved) > 0 {
				entityMentions := entityMentionSet(tgMsg)
				var typos []string
				for _, name := range unresolved {
					if !entityMentions[strings.ToLower(name)] {
						typos = append(typos, "@"+name)
					}
				}
				if len(typos) > 0 && isForbiddenHubError(agentsErr) {
					replyDenied()
				} else if len(typos) > 0 && agentsErr != nil {
					listUnavailable(0)
				} else if len(typos) > 0 {
					errMsg := fmt.Sprintf("Unknown agent(s): %s. Use /agents to see available agents.", strings.Join(typos, ", "))
					api.SendMessage(ctx, chatID, errMsg, "") //nolint:errcheck
				}
			}
		}
		return
	}

	// A sender the hub denies (including a link it no longer accepts) is
	// never routed. The message resolved to a target (e.g. a reply to a bot
	// message), so the sender is told why instead of it being delivered.
	// Messages that resolve to no target were answered or ignored above.
	if isForbiddenHubError(agentsErr) {
		replyDenied()
		return
	}

	// Sender identity. senderID stays the raw Telegram numeric ID since it
	// keys ConversationContext.TelegramUserID below; hubSenderID carries
	// the resolved Hub user UUID for the outbound
	// StructuredMessage.SenderID. Without this split, the Hub's
	// reply-affinity lookup (webchat_conversation_context, keyed by Hub user
	// ID) never matches what gets recorded here, so an agent's reply falls
	// back to whatever channel that Hub user last used elsewhere (e.g. the
	// web dashboard) instead of routing back to Telegram.
	senderID := strconv.FormatInt(tgMsg.From.ID, 10)
	sender := senderLookup.principal
	hubSenderID := senderID
	if senderLookup.mapping.ScionUserID != "" {
		hubSenderID = senderLookup.mapping.ScionUserID
	}

	// Resolve @username mentions to scion user identities and replace
	// text_mention display names with "user:email" in the message text.
	resolvedText, resolvedMentionsJSON := b.resolveUserMentions(ctx, g.store, tgMsg)

	// Classify mentions by position (start vs. body) for mention notifications.
	// Skip classification for @all broadcasts — those are handled by existing logic.
	// Run on resolvedText so body-mention recipients get resolved user identities.
	var classified ClassifiedMentions
	if !isAll {
		classified = classifyMentions(resolvedText, botUsername, agents, func(username string) (string, bool) {
			// User resolver: for now return not-found. Unresolvable @chatUser
			// mentions are dropped per the design doc.
			return "", false
		})
	}

	// Strip only start-mention agent slugs (not body mentions) so body mentions
	// remain in the delivered text. For @all or fallback routing (no classifyMentions
	// result), fall back to stripping all targets.
	stripSlugs := targets
	if !isAll && len(classified.StartMentions) > 0 {
		stripSlugs = make([]string, 0, len(classified.StartMentions))
		for _, m := range classified.StartMentions {
			if m.Kind == "agent" {
				stripSlugs = append(stripSlugs, m.Name)
			}
		}
	}
	// Filter targets to only start-mention agents, or exclude body-mention agents if no start-mentions exist.
	// Body-mention agents will be handled by the TypeMention delivery loop.
	if !isAll {
		if len(classified.StartMentions) > 0 {
			startMentionSet := make(map[string]bool, len(classified.StartMentions))
			for _, sm := range classified.StartMentions {
				if sm.Kind == "agent" {
					startMentionSet[strings.ToLower(sm.Name)] = true
				}
			}
			filteredTargets := make([]string, 0, len(targets))
			for _, t := range targets {
				if startMentionSet[strings.ToLower(t)] {
					filteredTargets = append(filteredTargets, t)
				}
			}
			targets = filteredTargets
		} else {
			// No start mentions: don't strip any agents from text (body mentions stay visible).
			stripSlugs = nil

			if len(classified.BodyMentions) > 0 {
				bodyMentionSet := make(map[string]bool, len(classified.BodyMentions))
				for _, bm := range classified.BodyMentions {
					if bm.Kind == "agent" {
						bodyMentionSet[strings.ToLower(bm.Name)] = true
					}
				}
				filteredTargets := make([]string, 0, len(targets))
				for _, t := range targets {
					if !bodyMentionSet[strings.ToLower(t)] {
						filteredTargets = append(filteredTargets, t)
					}
				}
				targets = filteredTargets
			}
		}

		// If body-mention filter emptied targets, restore default agent so instruction is delivered.
		if len(targets) == 0 && len(classified.StartMentions) == 0 && effectiveDefault != "" && !g.groupMentionOnly {
			hasAttachment := tgMsg.Photo != nil || tgMsg.Document != nil || tgMsg.Audio != nil || tgMsg.Video != nil
			text := strings.TrimSpace(tgMsg.Text)
			textRoutes := text != "" && !strings.HasPrefix(text, "/") && !hasNonBotUserMention(tgMsg, botUsername, agents)
			if (textRoutes || hasAttachment) && slices.Contains(agents, effectiveDefault) {
				targets = []string{effectiveDefault}
			}
		}
	}

	cleanText := stripMentions(resolvedText, botUsername, stripSlugs)
	cleanText = strings.TrimSpace(cleanText)

	// File attachments (photos/documents/audio/video): the hub decides,
	// before anything is downloaded or written, whether and how the file
	// goes to the recipients (the targets and the body-mentioned agents).
	var attachment *inboundAttachment
	var placeholder string
	if _, ok := telegramAttachmentOf(tgMsg); ok {
		plan := b.prepareInboundAttachment(ctx, api, tgMsg, link, sender,
			inboundRecipients(targets, classified, isAll), cleanText != "")
		if plan.refused {
			return
		}
		attachment = plan.attachment
		if attachment != nil {
			placeholder = attachment.att.placeholder()
		}
		// A staged entry no recipient accepted is removed after the sends.
		defer b.finishInboundAttachment(attachment)
	}

	// Build final message text: clean text + attachment placeholder.
	msgText := cleanText
	if placeholder != "" {
		if msgText != "" {
			msgText = msgText + "\n" + placeholder
		} else {
			msgText = placeholder
		}
	}
	if msgText == "" {
		return
	}

	replyContext := b.formatReplyContext(tgMsg)

	// Determine message type: multi-agent @mentions (not @all) use group-set;
	// explicit replies carrying reply context use reply.
	msgType := messages.TypeInstruction
	if !isAll && len(targets) > 1 {
		msgType = messages.TypeGroupSet
	} else if replyContext != "" {
		msgType = messages.TypeReply
	}

	// Build the recipients group string for group messages.
	var recipientsSet string
	if msgType == messages.TypeGroupSet {
		prefixed := make([]string, len(targets))
		for i, slug := range targets {
			prefixed[i] = "agent:" + slug
		}
		recipientsSet = messages.FormatGroupRecipients(sender, prefixed)
	}

	// Deliver to each target agent.
	for _, agentSlug := range targets {
		// Update conversation context.
		if senderID != "" {
			cc := &ConversationContext{
				TelegramUserID: senderID,
				ProjectID:      link.ProjectID,
				AgentSlug:      agentSlug,
				LastChatID:     chatID,
				LastMessageAt:  time.Now(),
			}
			if err := g.store.SaveConversationContext(ctx, cc); err != nil {
				b.log.Warn("Failed to save conversation context", "error", err)
			}
		}

		topic := projectkeys.AgentTopic(link.ProjectID, agentSlug)
		recipient := "agent:" + agentSlug

		msg := &messages.StructuredMessage{
			Version:    messages.Version,
			Timestamp:  time.Unix(tgMsg.Date, 0).UTC().Format(time.RFC3339),
			Sender:     sender,
			SenderID:   hubSenderID,
			Recipient:  recipient,
			Recipients: recipientsSet,
			Msg:        msgText,
			Type:       msgType,
			Channel:    "telegram",
			Metadata: map[string]string{
				"telegram_chat_id":    strconv.FormatInt(chatID, 10),
				"telegram_message_id": strconv.FormatInt(tgMsg.MessageID, 10),
				"project_id":          link.ProjectID,
			},
		}

		if tgMsg.MessageThreadID != 0 {
			msg.Metadata["telegram_thread_id"] = strconv.FormatInt(tgMsg.MessageThreadID, 10)
		}

		if resolvedMentionsJSON != "" {
			msg.Metadata["resolved_mentions"] = resolvedMentionsJSON
		}

		if replyContext != "" {
			msg.Metadata["RE-to"] = replyContext
		}

		if isEcho(msg) {
			b.log.Debug("Filtered echo message via origin marker", "topic", topic)
			continue
		}

		b.log.Debug("Delivering inbound message",
			"topic", topic, "sender", sender, "agent", agentSlug)

		statusCode, deliveryErr, _ := b.sendInbound(ctx, api, tgMsg, link.ProjectID, agentSlug, topic, msg, attachment)
		if statusCode >= 400 && deliveryErr != "" {
			threadID := 0
			if tgMsg.MessageThreadID != 0 {
				threadID = int(tgMsg.MessageThreadID)
			}
			errorType := "delivery_error"
			if statusCode == http.StatusNotFound {
				errorType = "agent_not_found"
			} else if statusCode == http.StatusForbidden {
				errorType = "permission_denied"
			}
			if !b.shouldSuppressError(chatID, threadID, errorType) {
				api.SendMessageWithKeyboard(ctx, chatID, "Message delivery failed: "+deliveryErr, "", nil, tgMsg.MessageID) //nolint:errcheck
			}
		}
	}

	// Deliver TypeMention messages for body mentions (agents referenced
	// inline in the message body, not as primary recipients).
	if !isAll && len(classified.BodyMentions) > 0 {
		// Build the mention source: the primary recipient identity.
		var mentionSource string
		if recipientsSet != "" {
			mentionSource = recipientsSet
		} else if len(targets) == 1 {
			mentionSource = "agent:" + targets[0]
		}

		// Use StrippedBody (start mentions removed, body mentions preserved)
		// as the message text for mention recipients.
		mentionText := classified.StrippedBody
		if placeholder != "" {
			if mentionText != "" {
				mentionText = mentionText + "\n" + placeholder
			} else {
				mentionText = placeholder
			}
		}

		// Build a set of primary targets for dedup.
		targetSet := make(map[string]bool, len(targets))
		for _, slug := range targets {
			targetSet[strings.ToLower(slug)] = true
		}

		for _, mention := range classified.BodyMentions {
			if mention.Kind != "agent" {
				continue
			}
			// Skip if the agent is already a primary target (dedup).
			if targetSet[strings.ToLower(mention.Name)] {
				continue
			}
			if mentionText == "" {
				continue
			}

			mentionRecipient := "agent:" + mention.Name
			mentionTopic := projectkeys.AgentTopic(link.ProjectID, mention.Name)

			mentionMsg := messages.NewMention(sender, mentionRecipient, mentionText, mentionSource)
			mentionMsg.SenderID = senderID
			mentionMsg.Channel = "telegram"
			mentionMsg.Metadata["telegram_chat_id"] = strconv.FormatInt(chatID, 10)
			mentionMsg.Metadata["telegram_message_id"] = strconv.FormatInt(tgMsg.MessageID, 10)
			mentionMsg.Metadata["project_id"] = link.ProjectID

			if tgMsg.MessageThreadID != 0 {
				mentionMsg.Metadata["telegram_thread_id"] = strconv.FormatInt(tgMsg.MessageThreadID, 10)
			}

			if resolvedMentionsJSON != "" {
				mentionMsg.Metadata["resolved_mentions"] = resolvedMentionsJSON
			}

			if replyContext != "" {
				mentionMsg.Metadata["RE-to"] = replyContext
			}

			b.log.Debug("Delivering mention notification",
				"topic", mentionTopic, "sender", sender, "mentioned_agent", mention.Name,
				"mention_source", mentionSource)

			b.sendInbound(ctx, api, tgMsg, link.ProjectID, mention.Name, mentionTopic, mentionMsg, attachment) //nolint:errcheck
		}
	}
}

// maxTelegramFileSize is the largest file the Bot API lets a bot download.
const maxTelegramFileSize = 20 * 1024 * 1024 // 20 MB

// inboundRecipients returns every agent a group message is sent to: the
// targets, then the body-mentioned agents that are not targets.
func inboundRecipients(targets []string, classified ClassifiedMentions, isAll bool) []string {
	out := append([]string(nil), targets...)
	if isAll {
		return out
	}
	seen := make(map[string]bool, len(targets))
	for _, t := range targets {
		seen[strings.ToLower(t)] = true
	}
	for _, m := range classified.BodyMentions {
		if m.Kind != "agent" || seen[strings.ToLower(m.Name)] {
			continue
		}
		seen[strings.ToLower(m.Name)] = true
		out = append(out, m.Name)
	}
	return out
}

// resolveUserMentions extracts @username and text_mention entities from a
// Telegram message, looks each up in the user_mappings store, and returns:
//   - modifiedText: the message text with text_mention display names (offset>0)
//     replaced by "user:email" for registered users, and "code"/"pre" entity
//     spans re-wrapped in backticks (Telegram strips backticks from the text
//     field and stores the formatting as entities)
//   - resolvedJSON: a JSON string mapping display names → "user:email" for all
//     resolved mentions (empty string if none resolve)
func (b *TelegramBrokerV2) resolveUserMentions(ctx context.Context, store Store, tgMsg *TGMessage) (string, string) {
	if len(tgMsg.Entities) == 0 {
		return tgMsg.Text, ""
	}

	resolved := make(map[string]string)

	type textReplacement struct {
		offset      int
		length      int
		replacement string
	}
	var replacements []textReplacement

	for _, ent := range tgMsg.Entities {
		switch ent.Type {
		case "mention":
			mention, ok := utf16Extract(tgMsg.Text, ent.Offset, ent.Length)
			if !ok {
				continue
			}
			// Skip if the entity is a partial match — Telegram may truncate
			// at a hyphen in agent names like "@agent-dev", creating an entity
			// covering only "@agent". Replacing partial text would corrupt the
			// message (e.g., "user:email-dev" instead of "@agent-dev").
			if isPartialMentionEntity(tgMsg.Text, ent.Offset, ent.Length) {
				continue
			}
			username := strings.TrimPrefix(mention, "@")
			if username == "" {
				continue
			}
			mapping, err := store.GetUserMappingByUsername(ctx, username)
			if err != nil {
				b.log.Warn("Failed to look up mention username", "username", username, "error", err)
				continue
			}
			if mapping == nil || mapping.ScionEmail == "" {
				continue
			}
			scionIdentity := "user:" + mapping.ScionEmail
			resolved[mention] = scionIdentity
			if ent.Offset > 0 {
				replacements = append(replacements, textReplacement{
					offset:      ent.Offset,
					length:      ent.Length,
					replacement: scionIdentity,
				})
			}
		case "text_mention":
			if ent.User == nil {
				continue
			}
			tgUserID := strconv.FormatInt(ent.User.ID, 10)
			mapping, err := store.GetUserMapping(ctx, tgUserID)
			if err != nil {
				b.log.Warn("Failed to look up text_mention user", "telegram_user_id", tgUserID, "error", err)
				continue
			}
			if mapping == nil || mapping.ScionEmail == "" {
				continue
			}
			displayName := ent.User.FirstName
			if ent.User.Username != "" {
				displayName = ent.User.Username
			}
			scionIdentity := "user:" + mapping.ScionEmail
			resolved["@"+displayName] = scionIdentity
			if ent.Offset > 0 {
				replacements = append(replacements, textReplacement{
					offset:      ent.Offset,
					length:      ent.Length,
					replacement: scionIdentity,
				})
			}
		case "code":
			span, ok := utf16Extract(tgMsg.Text, ent.Offset, ent.Length)
			if !ok {
				continue
			}
			replacements = append(replacements, textReplacement{
				offset:      ent.Offset,
				length:      ent.Length,
				replacement: "`" + span + "`",
			})
		case "pre":
			span, ok := utf16Extract(tgMsg.Text, ent.Offset, ent.Length)
			if !ok {
				continue
			}
			prefix := "```"
			if ent.Language != "" {
				prefix += ent.Language
			}
			replacements = append(replacements, textReplacement{
				offset:      ent.Offset,
				length:      ent.Length,
				replacement: prefix + "\n" + span + "\n```",
			})
		}
	}

	modifiedText := tgMsg.Text
	if len(replacements) > 0 {
		slices.SortFunc(replacements, func(a, b textReplacement) int {
			return b.offset - a.offset
		})
		for _, r := range replacements {
			start, end, ok := utf16ByteRange(modifiedText, r.offset, r.length)
			if !ok {
				continue
			}
			modifiedText = modifiedText[:start] + r.replacement + modifiedText[end:]
		}
	}

	if len(resolved) == 0 {
		return modifiedText, ""
	}

	data, err := json.Marshal(resolved)
	if err != nil {
		b.log.Warn("Failed to marshal resolved mentions", "error", err)
		return modifiedText, ""
	}
	return modifiedText, string(data)
}

// --- Callback query handling ---

// handleCallbackQuery handles a callback query with the callback handler of
// configuration g.
func (b *TelegramBrokerV2) handleCallbackQuery(ctx context.Context, g *configGen, cb *CallbackQuery) {
	resp, err := g.callbacks.HandleCallback(ctx, cb)
	if err != nil {
		b.log.Error("Callback handling failed", "error", err, "data", cb.Data)
		return
	}

	if resp == nil {
		return
	}

	// Deliver the ask-user response to the hub.
	topic := projectkeys.AgentTopic(resp.ProjectID, resp.AgentSlug)

	// Determine sender identity from the callback user.
	sender := "telegram:unknown"
	senderID := ""
	if cb.From != nil {
		senderID = strconv.FormatInt(cb.From.ID, 10)
		if cb.From.Username != "" {
			sender = "telegram:" + cb.From.Username
		} else {
			sender = "telegram:" + senderID
		}

		mapping, mErr := g.store.GetUserMapping(ctx, senderID)
		if mErr == nil && mapping != nil {
			if mapping.ScionEmail != "" {
				sender = "user:" + mapping.ScionEmail
			}
			if mapping.ScionUserID != "" {
				senderID = mapping.ScionUserID
			}
		}
	}

	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    sender,
		SenderID:  senderID,
		Recipient: "agent:" + resp.AgentSlug,
		Msg:       resp.Response,
		Type:      messages.TypeInstruction,
		Channel:   "telegram",
		Metadata: map[string]string{
			"telegram_chat_id": strconv.FormatInt(resp.ChatID, 10),
			"ask_request_id":   resp.RequestID,
			"project_id":       resp.ProjectID,
		},
	}

	b.deliverInbound(topic, msg)
}

// --- Recipient project access ---

// recipientCanReadProject reports whether the linked user in mapping can
// read projectID, listing that user's projects as that user. Results and
// failures are cached briefly per user. It returns false when the user
// cannot be acted as or the list cannot be fetched, so notifications are
// not sent for projects the user may not be able to read.
func (b *TelegramBrokerV2) recipientCanReadProject(ctx context.Context, hubClient HubClient, mapping *TelegramUserMapping, projectID string) (bool, readDenial) {
	principal := linkedUserPrincipal(mapping)
	// Agent topics always carry a project; an empty one fails closed.
	if principal == "" || projectID == "" || hubClient == nil {
		return false, readDenialCheckFailed
	}

	entry, ok := b.cachedUserProjects(principal)
	if !ok {
		ch := b.userProjectsGroup.DoChan(principal, func() (interface{}, error) {
			// A caller arriving after a shared call finished finds its
			// result here instead of starting another call.
			if e, ok := b.cachedUserProjects(principal); ok {
				return e, nil
			}
			// The shared call runs on its own bounded context so it can
			// finish and fill the cache after any one caller stops waiting.
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userProjectsFetchTimeout)
			defer cancel()
			return b.fetchUserProjects(fetchCtx, hubClient, principal), nil
		})
		select {
		case res := <-ch:
			entry = res.Val.(userProjectsEntry)
		case <-ctx.Done():
			// The caller stopped waiting: treat as not readable.
			return false, readDenialCallerGaveUp
		}
	}
	if entry.failed {
		return false, readDenialCheckFailed
	}
	if !entry.ids[projectID] {
		return false, readDenialCannotRead
	}
	return true, ""
}

// readDenial says why recipientCanReadProject returned false.
type readDenial string

const (
	// readDenialCannotRead: the user's project list does not include the
	// project.
	readDenialCannotRead readDenial = "cannot read project"
	// readDenialCheckFailed: the check could not be made (no usable link,
	// no hub, or the project list failed); fails closed.
	readDenialCheckFailed readDenial = "project check failed"
	// readDenialCallerGaveUp: the caller's context ended while waiting;
	// fails closed.
	readDenialCallerGaveUp readDenial = "caller stopped waiting"
)

// logReadDenial logs a notification dropped by the project read check: a
// plain denial at Debug, a fail-closed drop at Warn.
func (b *TelegramBrokerV2) logReadDenial(msg string, reason readDenial, projectID string) {
	if reason == readDenialCannotRead {
		b.log.Debug(msg, "project_id", projectID, "reason", string(reason))
		return
	}
	b.log.Warn(msg, "project_id", projectID, "reason", string(reason))
}

// cachedUserProjects returns the unexpired cache entry for principal.
func (b *TelegramBrokerV2) cachedUserProjects(principal string) (userProjectsEntry, bool) {
	b.userProjectsMu.Lock()
	defer b.userProjectsMu.Unlock()
	e, ok := b.userProjects[principal]
	if !ok || time.Since(e.fetchedAt) >= e.ttl() {
		return userProjectsEntry{}, false
	}
	return e, true
}

// clearUserProjectsCache drops all cached recipient project entries.
func (b *TelegramBrokerV2) clearUserProjectsCache() {
	b.userProjectsMu.Lock()
	defer b.userProjectsMu.Unlock()
	clear(b.userProjects)
}

// userProjectsFetchTimeout bounds one shared recipient project-list call.
const userProjectsFetchTimeout = 10 * time.Second

// fetchUserProjects lists the user's projects as that user and caches the
// result or any failure (including a timeout), evicting expired entries.
// An unconfigured hub_url is not cached so that DMs succeed immediately once
// hub_url is configured.
func (b *TelegramBrokerV2) fetchUserProjects(ctx context.Context, hubClient HubClient, principal string) userProjectsEntry {
	entry := userProjectsEntry{fetchedAt: time.Now()}
	projects, err := hubClient.ListProjectsForUser(ctx, principal)
	if err != nil {
		if errors.Is(err, errHubURLNotConfigured) {
			b.log.Warn("Hub base URL is not configured; cannot list projects for notification recipient", "error", err)
			entry.failed = true
			return entry
		}
		b.log.Warn("Failed to list projects for notification recipient", "error", err)
		entry.failed = true
	} else {
		entry.ids = make(map[string]bool, len(projects))
		for _, p := range projects {
			entry.ids[p.ID] = true
		}
	}

	b.userProjectsMu.Lock()
	defer b.userProjectsMu.Unlock()
	if b.userProjects == nil {
		b.userProjects = make(map[string]userProjectsEntry)
	}
	for k, e := range b.userProjects {
		if time.Since(e.fetchedAt) >= e.ttl() {
			delete(b.userProjects, k)
		}
	}
	b.userProjects[principal] = entry
	return entry
}

// --- Agent cache ---

// errHubNotConfigured reports that no hub client is configured.
var errHubNotConfigured = errors.New("hub client not configured")

// errSenderNotLinked reports that the message sender is unknown or has no
// linked Scion account.
var errSenderNotLinked = errors.New("sender has no linked Scion account")

// errSenderLinkStale reports that the sender's link mapping has no Scion
// email, so the plugin cannot act as that user.
var errSenderLinkStale = errors.New("sender's linked Scion account has no email")

// errSenderLookupFailed reports that the sender's link mapping could not be
// read from the store.
var errSenderLookupFailed = errors.New("sender link lookup failed")

// senderLink is the result of looking up a message sender's link mapping.
type senderLink struct {
	mapping   *TelegramUserMapping
	principal string
	// err is errSenderNotLinked, errSenderLinkStale or errSenderLookupFailed
	// when the plugin cannot act as the sender.
	err error
}

// agentListRefusalTTL bounds how long a per-sender hub refusal (403) of an
// agent-list request is cached, avoiding repeated refused hub calls on every
// group message when the sender has no fresh agent cache.
const agentListRefusalTTL = time.Minute

type agentListRefusalKey struct {
	telegramUserID string
	projectID      string
}

type agentListRefusalEntry struct {
	err        error
	principal  string
	linkedAt   time.Time
	recordedAt time.Time
}

// email returns the sender's linked Scion email, or "" when unknown.
func (l *senderLink) email() string {
	if l == nil || l.mapping == nil {
		return ""
	}
	return l.mapping.ScionEmail
}

// telegramUserID returns the sender's Telegram user ID string, or "" when unknown.
func (l *senderLink) telegramUserID() string {
	if l == nil || l.mapping == nil {
		return ""
	}
	return l.mapping.TelegramUserID
}

// linkedAt returns when the sender's current link was recorded, or the zero
// time when unknown.
func (l *senderLink) linkedAt() time.Time {
	if l == nil || l.mapping == nil {
		return time.Time{}
	}
	return l.mapping.LinkedAt
}

func agentListRefusalCacheKey(projectID string, link *senderLink) agentListRefusalKey {
	senderID := link.telegramUserID()
	if senderID == "" {
		senderID = link.principal
	}
	return agentListRefusalKey{
		telegramUserID: senderID,
		projectID:      projectID,
	}
}

func (b *TelegramBrokerV2) cachedAgentListRefusal(projectID string, link *senderLink) (error, bool) {
	key := agentListRefusalCacheKey(projectID, link)
	b.agentListRefusalsMu.Lock()
	defer b.agentListRefusalsMu.Unlock()
	e, ok := b.agentListRefusals[key]
	if !ok {
		return nil, false
	}
	if time.Since(e.recordedAt) >= agentListRefusalTTL ||
		e.principal != link.principal ||
		!e.linkedAt.Equal(link.linkedAt()) {
		delete(b.agentListRefusals, key)
		return nil, false
	}
	return e.err, true
}

func (b *TelegramBrokerV2) cacheAgentListRefusal(projectID string, link *senderLink, err error) {
	key := agentListRefusalCacheKey(projectID, link)
	now := time.Now()
	b.agentListRefusalsMu.Lock()
	defer b.agentListRefusalsMu.Unlock()
	if b.agentListRefusals == nil {
		b.agentListRefusals = make(map[agentListRefusalKey]agentListRefusalEntry)
	}
	for k, e := range b.agentListRefusals {
		if now.Sub(e.recordedAt) >= agentListRefusalTTL {
			delete(b.agentListRefusals, k)
		}
	}
	b.agentListRefusals[key] = agentListRefusalEntry{
		err:        err,
		principal:  link.principal,
		linkedAt:   link.linkedAt(),
		recordedAt: now,
	}
}

func (b *TelegramBrokerV2) clearAgentListRefusalForProject(projectID string, link *senderLink) {
	key := agentListRefusalCacheKey(projectID, link)
	b.agentListRefusalsMu.Lock()
	delete(b.agentListRefusals, key)
	b.agentListRefusalsMu.Unlock()
}

// clearAgentListRefusals drops all cached agent-list refusals for a Telegram
// user so a link change (register, re-link, or unregister) takes effect
// immediately.
func (b *TelegramBrokerV2) clearAgentListRefusals(telegramUserID string) {
	if telegramUserID == "" {
		return
	}
	b.agentListRefusalsMu.Lock()
	for k := range b.agentListRefusals {
		if k.telegramUserID == telegramUserID {
			delete(b.agentListRefusals, k)
		}
	}
	b.agentListRefusalsMu.Unlock()
}

// lookupSender looks up the sender's link mapping and the principal to act
// as.
func (b *TelegramBrokerV2) lookupSender(ctx context.Context, store Store, sender *TGUser) *senderLink {
	if sender == nil {
		return &senderLink{err: errSenderNotLinked}
	}
	mapping, err := store.GetUserMapping(ctx, strconv.FormatInt(sender.ID, 10))
	switch {
	case err != nil:
		b.log.Warn("Failed to look up sender mapping", "error", err)
		return &senderLink{err: errSenderLookupFailed}
	case mapping == nil:
		return &senderLink{err: errSenderNotLinked}
	}
	l := &senderLink{mapping: mapping, principal: linkedUserPrincipal(mapping)}
	if l.principal == "" {
		l.err = errSenderLinkStale
	}
	return l
}

// getProjectAgents returns the agent slugs of a project for routing a
// message from the resolved sender in link (link.err must be nil).
//
// The cache is kept per user and project: the sender is only served a list
// fetched as themselves. When their entry is stale the list is refreshed
// from the hub as the sender; a stale entry also covers a failed refresh,
// except when the hub denies the sender. A non-nil error is the hub error
// when no list is available.
func (b *TelegramBrokerV2) getProjectAgents(ctx context.Context, g *configGen, projectID string, link *senderLink) ([]string, error) {
	cached, cacheErr := g.store.GetProjectAgents(ctx, link.principal, projectID)
	if cacheErr != nil {
		b.log.Warn("Failed to read agent cache", "project_id", projectID, "error", cacheErr)
	}
	if cached != nil && time.Since(cached.RefreshedAt) < g.agentCacheTTL {
		return agentSlugs(cached.Agents), nil
	}

	if g.hubClient == nil {
		if cached != nil {
			return agentSlugs(cached.Agents), nil
		}
		return nil, errHubNotConfigured
	}

	if refusalErr, ok := b.cachedAgentListRefusal(projectID, link); ok {
		return nil, refusalErr
	}

	agents, err := g.hubClient.ListAgents(ctx, projectID, link.principal)
	if err != nil {
		b.log.Warn("Failed to refresh agent list from hub", "project_id", projectID, "error", err)
		if isForbiddenHubError(err) {
			b.cacheAgentListRefusal(projectID, link, err)
		}
		// A stale cache covers an unavailable hub, not a denial: when the
		// sender is denied (or their link is no longer accepted) the error
		// is returned so they are told why and nothing is delivered.
		if cached != nil && !isForbiddenHubError(err) {
			return agentSlugs(cached.Agents), nil
		}
		return nil, err
	}

	b.clearAgentListRefusalForProject(projectID, link)

	saveErr := g.store.SaveProjectAgents(ctx, &ProjectAgents{
		User:        link.principal,
		ProjectID:   projectID,
		Agents:      agents,
		RefreshedAt: time.Now(),
	})
	if saveErr != nil {
		b.log.Warn("Failed to cache agents", "project_id", projectID, "error", saveErr)
	}

	return agentSlugs(agents), nil
}

// replyUnresolvedSender answers a group message whose sender cannot be
// acted as (unknown sender, not linked, link without email, or lookup
// failure). Nothing derived from the agent cache is used. A sender who
// addresses the bot is told what to do. A sender with a link that needs
// re-registering, or whose link could not be read, is also told when the
// message would go to the default agent. Replies are throttled per sender
// and group using the same suppression window as hub refusals. Other
// messages are ignored.
func (b *TelegramBrokerV2) replyUnresolvedSender(ctx context.Context, api *TelegramAPIClient, tgMsg *TGMessage, botUsername, effectiveDefault string, lookupErr error) {
	addressed := isBotMentioned(tgMsg, botUsername) || b.isReplyToBot(tgMsg)
	text, kind, replyToDefault := registerHint, "not_linked", false
	switch {
	case errors.Is(lookupErr, errSenderLinkStale):
		text, kind, replyToDefault = staleLinkText, "stale_link", true
	case errors.Is(lookupErr, errSenderLookupFailed):
		text, kind, replyToDefault = "Something went wrong. Please try again.", "lookup_failed", true
	}
	if !addressed && (!replyToDefault || !defaultAgentApplies(tgMsg, botUsername, effectiveDefault)) {
		return
	}
	key := "unresolved_sender:" + kind
	if tgMsg.From != nil {
		key += ":" + strconv.FormatInt(tgMsg.From.ID, 10)
	}
	if b.shouldSuppressError(tgMsg.Chat.ID, int(tgMsg.MessageThreadID), key) {
		return
	}
	api.SendMessage(ctx, tgMsg.Chat.ID, text, "") //nolint:errcheck
}

// defaultAgentApplies reports whether an unaddressed message would go to
// the group's default agent: plain text or an attachment, not a command,
// not leading with an @mention. It does not use the agent list.
func defaultAgentApplies(tgMsg *TGMessage, botUsername, effectiveDefault string) bool {
	if effectiveDefault == "" {
		return false
	}
	if tgMsg.Photo != nil || tgMsg.Document != nil || tgMsg.Audio != nil || tgMsg.Video != nil {
		return true
	}
	text := strings.TrimSpace(tgMsg.Text)
	return text != "" && !strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "@") && !hasNonBotUserMention(tgMsg, botUsername, nil)
}

// isReplyToBot reports whether the message replies to a message the bot
// sent (excluding Telegram's implicit forum topic creation stubs).
func (b *TelegramBrokerV2) isReplyToBot(tgMsg *TGMessage) bool {
	if tgMsg == nil || tgMsg.ReplyToMessage == nil || tgMsg.ReplyToMessage.From == nil {
		return false
	}
	if isForumTopicStub(tgMsg) {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.botInfo != nil && b.botInfo.ID != 0 && tgMsg.ReplyToMessage.From.ID == b.botInfo.ID
}

// agentListSuppressKey returns the repeated-reply suppression key for an
// agent-list failure, keyed per error kind and sender so one user's reply
// does not suppress a different reply to another user.
func agentListSuppressKey(err error, sender *TGUser) string {
	key := "agent_list_unavailable:" + agentListErrorKind(err)
	if sender != nil {
		key += ":" + strconv.FormatInt(sender.ID, 10)
	}
	return key
}

// agentListErrorKind names the kind of agent-list failure, for keying
// repeated-reply suppression.
func agentListErrorKind(err error) string {
	switch {
	case isStaleLinkError(err):
		return "stale_link"
	case isForbiddenHubError(err):
		return "forbidden"
	default:
		return "unavailable"
	}
}

// replyAgentListUnavailable tells the sender why their message could not be
// routed when no agent list is available, instead of reporting the
// addressed agent as missing. A nonzero replyTo threads the reply to that
// message.
func (b *TelegramBrokerV2) replyAgentListUnavailable(ctx context.Context, api *TelegramAPIClient, chatID int64, replyTo int64, listErr error, email, project string) {
	text := hubErrorText(listErr, email, project, "Couldn't fetch the agent list for this project. Please try again later.")
	api.SendMessageWithKeyboard(ctx, chatID, text, "", nil, replyTo) //nolint:errcheck
}

// --- Hub delivery (reuses the same pattern as v1) ---

func (b *TelegramBrokerV2) deliverInbound(topic string, msg *messages.StructuredMessage) {
	b.mu.RLock()
	handler := b.InboundHandler
	hubURL := b.hubURL
	hmacKey := b.hmacKey
	brokerID := b.brokerID
	pluginName := b.pluginName
	hubInboundConv := b.hubInboundConversation
	client := b.httpClient
	b.mu.RUnlock()

	if handler != nil {
		handler(topic, msg)
		return
	}

	if hubURL == "" {
		b.log.Debug("No hub URL configured, dropping inbound message", "topic", topic)
		return
	}

	payload := inboundPayload{
		Topic:   topic,
		Message: stripPrivateMetadata(msg, "telegram_thread_id"),
	}
	if hubInboundConv {
		payload.InboundConversation = telegramInboundConversation(msg)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.log.Error("Failed to marshal inbound message", "error", err)
		return
	}

	inboundURL := hubURL + "/api/v1/broker/inbound"
	req, err := http.NewRequest("POST", inboundURL, bytes.NewReader(body))
	if err != nil {
		b.log.Error("Failed to create inbound request", "error", err)
		return
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Plugin-Name", pluginName)

	if brokerID != "" && hmacKey != "" {
		if err := signInboundRequest(req, brokerID, hmacKey); err != nil {
			b.log.Error("Failed to sign inbound request", "error", err)
			return
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		b.log.Error("Failed to deliver inbound message", "error", err, "topic", topic)
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode >= 400 {
		b.log.Error("Hub rejected inbound message",
			"status", resp.StatusCode, "topic", topic)
	}
}

const errorCooldownDuration = 5 * time.Minute

// shouldSuppressError checks whether an error of the given type was already
// reported to the given chat+thread within the cooldown window. If not, it
// records the current time and returns false (do not suppress).
func (b *TelegramBrokerV2) shouldSuppressError(chatID int64, threadID int, errorType string) bool {
	key := fmt.Sprintf("%d:%d:%s", chatID, threadID, errorType)

	b.errorCooldownMu.Lock()
	defer b.errorCooldownMu.Unlock()

	now := time.Now()

	b.errorCooldownCheckCount++
	if len(b.errorCooldown) > 1000 && b.errorCooldownCheckCount%100 == 0 {
		for k, v := range b.errorCooldown {
			if now.Sub(v) >= errorCooldownDuration {
				delete(b.errorCooldown, k)
			}
		}
	}

	if last, ok := b.errorCooldown[key]; ok && now.Sub(last) < errorCooldownDuration {
		return true
	}
	b.errorCooldown[key] = now
	return false
}

// deliverInboundWithFeedback delivers an inbound message to the Hub and
// returns the HTTP status code and parsed error message (if any) so the
// caller can report delivery failures back to the originating chat.
func (b *TelegramBrokerV2) deliverInboundWithFeedback(ctx context.Context, topic string, msg *messages.StructuredMessage) (statusCode int, errMsg string) {
	return b.deliverInboundWithAttachments(ctx, topic, msg, nil)
}

// deliverInboundWithAttachments is deliverInboundWithFeedback for a
// message that names the sender's hub uploads by id. A hub that could not
// be reached answers 502 here.
func (b *TelegramBrokerV2) deliverInboundWithAttachments(ctx context.Context, topic string, msg *messages.StructuredMessage, attachmentIDs []string) (statusCode int, errMsg string) {
	statusCode, errMsg, _ = b.deliverInboundOutcome(ctx, topic, msg, attachmentIDs)
	return statusCode, errMsg
}

// deliverInboundOutcome is deliverInboundWithAttachments that also reports
// whether the outcome is known: answered is false when the request may
// have reached the hub but no answer came back (a transport error, a
// timeout or a cancellation), so the hub may still deliver the message.
// It is true for a real hub answer, and for a request that was never sent.
func (b *TelegramBrokerV2) deliverInboundOutcome(ctx context.Context, topic string, msg *messages.StructuredMessage, attachmentIDs []string) (statusCode int, errMsg string, answered bool) {
	b.mu.RLock()
	handler := b.InboundHandler
	hubURL := b.hubURL
	hmacKey := b.hmacKey
	brokerID := b.brokerID
	pluginName := b.pluginName
	hubInboundConv := b.hubInboundConversation
	client := b.httpClient
	b.mu.RUnlock()

	if handler != nil {
		handler(topic, msg)
		return http.StatusOK, "", true
	}

	if hubURL == "" {
		b.log.Debug("No hub URL configured, dropping inbound message", "topic", topic)
		return http.StatusOK, "", true
	}

	payload := inboundPayload{
		Topic:         topic,
		Message:       stripPrivateMetadata(msg, "telegram_thread_id"),
		AttachmentIDs: attachmentIDs,
	}
	if hubInboundConv {
		payload.InboundConversation = telegramInboundConversation(msg)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.log.Error("Failed to marshal inbound message", "error", err)
		return http.StatusInternalServerError, "internal error", true
	}

	inboundURL := hubURL + "/api/v1/broker/inbound"
	req, err := http.NewRequestWithContext(ctx, "POST", inboundURL, bytes.NewReader(body))
	if err != nil {
		b.log.Error("Failed to create inbound request", "error", err)
		return http.StatusInternalServerError, "internal error", true
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Plugin-Name", pluginName)

	if brokerID != "" && hmacKey != "" {
		if err := signInboundRequest(req, brokerID, hmacKey); err != nil {
			b.log.Error("Failed to sign inbound request", "error", err)
			return http.StatusInternalServerError, "internal error", true
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		b.log.Error("Failed to deliver inbound message", "error", err, "topic", topic)
		return http.StatusBadGateway, "delivery failed", false
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b.log.Error("Hub rejected inbound message",
			"status", resp.StatusCode, "topic", topic)
		// Parse the Hub error response for a human-readable message.
		var hubErr struct {
			Error struct {
				Message string                 `json:"message"`
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details,omitempty"`
			} `json:"error"`
		}
		if decErr := json.NewDecoder(resp.Body).Decode(&hubErr); decErr == nil && hubErr.Error.Message != "" {
			errDetail := hubErr.Error.Message
			if rem, ok := hubErr.Error.Details["remediation"].(string); ok && rem != "" {
				errDetail += " " + rem
			}
			return resp.StatusCode, errDetail, true
		}
		return resp.StatusCode, fmt.Sprintf("delivery failed (HTTP %d)", resp.StatusCode), true
	}

	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, "", true
}

// signInboundRequest signs an HTTP request with HMAC auth.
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

// pruneSentIDsLocked removes dedup entries older than dedupTTL.
func (b *TelegramBrokerV2) pruneSentIDsLocked() {
	now := time.Now()
	for k, t := range b.sentIDs {
		if now.Sub(t) > dedupTTL {
			delete(b.sentIDs, k)
		}
	}
}

// --- Helpers ---

func generateRequestID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// FormatMessageV2 extends FormatMessage with v2-specific formatting.
// An optional recipientUsername (e.g. "bob585") appends " → @bob585" to the
// header when the message is agent-to-user, making the target clear in groups.
func FormatMessageV2(msg *messages.StructuredMessage, agentSlug string, recipientUsername ...string) string {
	if msg == nil {
		return ""
	}

	var b strings.Builder

	if msg.Urgent {
		b.WriteString("[URGENT] ")
	}
	if msg.Broadcasted {
		b.WriteString("[Broadcast] ")
	}

	// For agent-to-agent messages, show: "👀 🤖sender → 🤖recipient 👀"
	if strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "agent:") {
		senderSlug := strings.TrimPrefix(msg.Sender, "agent:")
		recipientSlug := strings.TrimPrefix(msg.Recipient, "agent:")
		fmt.Fprintf(&b, "👀 🤖 %s → 🤖 %s 👀", senderSlug, recipientSlug)
	} else if agentSlug != "" {
		fmt.Fprintf(&b, "🤖 %s", agentSlug)
		if len(recipientUsername) > 0 && recipientUsername[0] != "" &&
			strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "user:") {
			fmt.Fprintf(&b, " → @%s", recipientUsername[0])
		}
	} else if strings.HasPrefix(msg.Sender, "agent:") {
		slug := strings.TrimPrefix(msg.Sender, "agent:")
		fmt.Fprintf(&b, "🤖 %s", slug)
		if len(recipientUsername) > 0 && recipientUsername[0] != "" &&
			strings.HasPrefix(msg.Recipient, "user:") {
			fmt.Fprintf(&b, " → @%s", recipientUsername[0])
		}
	} else {
		b.WriteString(msg.Sender)
	}

	// No type qualifier — keep the header clean.

	if msg.Status != "" {
		fmt.Fprintf(&b, " [%s]", msg.Status)
	}

	b.WriteString("\n\n")
	b.WriteString(unescapeNewlines(msg.Msg))

	text := b.String()
	return truncateMessage(text)
}

// extractUserIDFromTopic extracts the user ID from a topic of the form
// scion.project.<id>.user.<userid>.messages.
func extractUserIDFromTopic(topic string) string {
	parts := strings.Split(topic, ".")
	for i, p := range parts {
		if p == "user" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// configKeyDisableOutboundAttachments names the config key that stops the
// plugin from reading files agents attach to messages and sending them to
// Telegram.
const configKeyDisableOutboundAttachments = "disable_outbound_attachments"

// outboundAttachmentOmitted replaces the empty text of a message whose only
// content was an attachment dropped by disable_outbound_attachments.
const outboundAttachmentOmitted = "[attachment not sent: outbound attachments are disabled]"
