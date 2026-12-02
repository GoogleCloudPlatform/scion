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
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
)

// brokerCallbackTimeout bounds how long a broker subscription callback may
// spend on persistence and dispatch. Subscription callbacks run asynchronously
// from the publisher and must NOT use the publisher's context (typically an
// HTTP request context) because it may already be canceled by the time the
// callback fires.
const brokerCallbackTimeout = 30 * time.Second

// MessageBrokerProxy bridges the message broker with the Hub's agent lifecycle
// and dispatch infrastructure. It:
//   - Subscribes to broker topics on behalf of agents (agents don't have direct broker access)
//   - Dispatches received messages to agents via the existing DispatchAgentMessage path
//   - Manages subscriptions based on agent lifecycle events (created/deleted)
//   - Handles broadcast fan-out from a single broker publish to individual agent deliveries
type MessageBrokerProxy struct {
	bus           eventbus.EventBus
	store         store.Store
	events        EventPublisher
	getDispatcher func() AgentDispatcher
	log           *slog.Logger
	messageLog    *slog.Logger
	// webChatStore is used for the two things that need the store-assigned
	// message ID: stamping the DM watermark and linking the message's
	// attachments. Neither can happen in the web channel spoke, because the ID
	// does not exist until deliverToUser runs. Nil-safe.
	webChatStore WebChatStore
	// memberFanout, when non-nil, fans a stored web thread message out to
	// the thread's members on their user subjects (see
	// Server.fanOutThreadMessageToMembersAsync).
	memberFanout func(ctx context.Context, msg *store.Message, attachments []AttachmentRef, artifactRefs []artifacts.MessageRef, opts ...ChatEventOption)

	// messageAuthorizer, when non-nil, is called by deliverToAgent to
	// reauthorize cross-project messages at delivery/retry time (Phase 2, D5).
	// The callback receives the sender identity, target agent, and returns a
	// MessageDecision. A denied message is NOT persisted to recipient-visible
	// history. Nil means no reauthorization (legacy same-project behavior).
	messageAuthorizer func(ctx context.Context, senderID string, targetAgent *store.Agent) *MessageDecision

	// recordArtifactRefs, when non-nil, persists the admitted artifact
	// references of a user message deliverToUser stored (ptone/scion#3222).
	recordArtifactRefs func(ctx context.Context, messageID string, refs []artifacts.MessageRef) []artifacts.MessageRef

	// recordHumanMentions, when non-nil, records per-recipient mention rows
	// for human project members @mentioned in a thread message deliverToUser
	// stored, before its SSE event is published.
	recordHumanMentions func(ctx context.Context, conversationKey, messageID string, userIDs []string)

	// recordMessageRecipient, when non-nil, records agent routing recipients
	// in webchat_message_recipient for reaction push scoping (ptone/scion#1039).
	recordMessageRecipient func(ctx context.Context, messageID, agentID, via string)

	// holdOrDispatch, when non-nil, runs the server's awaiting_session hold
	// gate before dispatching a persisted broker message (ptone/scion#7881).
	holdOrDispatch func(ctx context.Context, agent *store.Agent, messageID string, storeMsg *store.Message, dispatchFn func() error) (bool, error)

	// idleSuspendGate, when non-nil, reports whether lifecycle.idle_suspend is
	// enabled (marking deliveries whenever the experiment is on, while active
	// row claims are always honoured regardless of setting). Nil means off on
	// unclaimed rows (AC 8).
	idleSuspendGate func() bool

	mu                  sync.Mutex
	subscriptions       map[string][]eventbus.Subscription // projectID -> active subscriptions
	pluginSubscriptions map[string]eventbus.Subscription   // pattern -> plugin-initiated subscription
	globalSubscription  eventbus.Subscription              // global broadcast subscription; Stop removes it
	subscribedTopics    map[string]bool                    // dedup guard for project-level subscriptions
	runningSeen         map[string]bool                    // agent IDs whose running status already ensured subscriptions
	stopped             bool                               // set by Stop; no subscription is registered afterwards
	// pluginSubMu serializes RequestSubscription and CancelSubscription across
	// bus Subscribe/Unsubscribe calls so concurrent duplicate requests never
	// double-subscribe and unsubscribe a pattern-keyed plugin spoke. Never
	// taken by delivery paths or Stop (lock order: pluginSubMu before mu).
	pluginSubMu sync.Mutex
	// userSubLocks holds one mutex per broker topic (guarded by mu; entries are
	// never removed). A topic's mutex is held across its first Subscribe, so a
	// caller that is told "subscribed" knows Subscribe has returned, concurrent
	// callers never double-subscribe, and first subscriptions for other topics
	// proceed independently (ptone/scion#1906, ptone/scion#10603).
	userSubLocks map[string]*sync.Mutex
	stopCh       chan struct{}
	stopOnce     sync.Once
	wg           sync.WaitGroup
}

// NewMessageBrokerProxy creates a new MessageBrokerProxy.
func NewMessageBrokerProxy(
	b eventbus.EventBus,
	s store.Store,
	events EventPublisher,
	getDispatcher func() AgentDispatcher,
	log *slog.Logger,
) *MessageBrokerProxy {
	return &MessageBrokerProxy{
		bus:                 b,
		store:               s,
		events:              events,
		getDispatcher:       getDispatcher,
		log:                 log,
		subscriptions:       make(map[string][]eventbus.Subscription),
		pluginSubscriptions: make(map[string]eventbus.Subscription),
		subscribedTopics:    make(map[string]bool),
		runningSeen:         make(map[string]bool),
		userSubLocks:        make(map[string]*sync.Mutex),
		stopCh:              make(chan struct{}),
	}
}

// Start subscribes to agent lifecycle events and sets up broker subscriptions
// for existing running agents.
func (p *MessageBrokerProxy) Start() {
	// Listen for agent lifecycle events to manage broker subscriptions dynamically
	ch, unsubscribe := p.events.Subscribe(
		"project.>.agent.created",
		"project.>.agent.status",
		"project.>.agent.deleted",
	)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer unsubscribe()
		for {
			select {
			case evt, ok := <-ch:
				if !ok {
					return
				}
				p.handleLifecycleEvent(evt)
			case <-p.stopCh:
				return
			}
		}
	}()

	// Subscribe to global broadcasts
	p.subscribeGlobalBroadcast()

	// Bootstrap subscriptions for projects that already have running agents.
	// Without this, messages published before the next agent.created lifecycle
	// event would be silently dropped by the broker.
	p.bootstrapExistingProjects()

	p.log.Info("Message broker proxy started")
}

// bootstrapExistingProjects sets up broker subscriptions for all projects that
// already have running agents at startup time.
func (p *MessageBrokerProxy) bootstrapExistingProjects() {
	ctx := context.Background()
	result, err := p.store.ListAgents(ctx, store.AgentFilter{
		Phase: "running",
	}, store.ListOptions{})
	if err != nil {
		p.log.Error("Failed to list running agents for bootstrap", "error", err)
		return
	}

	projects := make(map[string]bool)
	for _, agent := range result.Items {
		if !projects[agent.ProjectID] {
			projects[agent.ProjectID] = true
			if err := p.EnsureProjectSubscriptions(ctx, agent.ProjectID); err != nil {
				p.log.Error("Failed to bootstrap project subscriptions",
					"project_id", agent.ProjectID, "error", err)
			}
		}
	}

	if len(projects) > 0 {
		p.log.Info("Bootstrapped broker subscriptions for existing projects", "count", len(projects))
	}
}

// Stop signals the proxy to shut down and waits for goroutines to finish.
func (p *MessageBrokerProxy) Stop() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopped = true
		p.mu.Unlock()
		close(p.stopCh)
		p.wg.Wait()

		// Snapshot and clear all broker subscriptions under p.mu, then
		// unsubscribe outside the lock. Each in-process Unsubscribe waits for
		// its subscriber queue to drain, and an in-flight delivery can take
		// p.mu (e.g. via idleSuspendGateActive), which would deadlock if p.mu
		// were held across Unsubscribe.
		p.mu.Lock()
		var toUnsubscribe []eventbus.Subscription
		for projectID, subs := range p.subscriptions {
			toUnsubscribe = append(toUnsubscribe, subs...)
			delete(p.subscriptions, projectID)
		}
		for pattern, sub := range p.pluginSubscriptions {
			toUnsubscribe = append(toUnsubscribe, sub)
			delete(p.pluginSubscriptions, pattern)
		}
		if p.globalSubscription != nil {
			toUnsubscribe = append(toUnsubscribe, p.globalSubscription)
			p.globalSubscription = nil
		}
		p.subscribedTopics = make(map[string]bool)
		p.runningSeen = make(map[string]bool)
		p.mu.Unlock()

		for _, sub := range toUnsubscribe {
			if sub != nil {
				_ = sub.Unsubscribe()
			}
		}

		p.log.Info("Message broker proxy stopped")
	})
}

// RequestSubscription handles a plugin's request to subscribe to a topic
// pattern. Messages matching the pattern are routed to the plugin via the
// broker's Publish method. Plugin-initiated subscriptions coexist with
// proxy-managed subscriptions; duplicate patterns are no-ops.
func (p *MessageBrokerProxy) RequestSubscription(pattern string) error {
	p.pluginSubMu.Lock()
	defer p.pluginSubMu.Unlock()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return eventbus.ErrEventBusClosed
	}
	if _, exists := p.pluginSubscriptions[pattern]; exists {
		p.mu.Unlock()
		p.log.Debug("Plugin subscription already exists", "pattern", pattern)
		return nil
	}
	p.mu.Unlock()

	// With FanOutBroker, all plugin spokes receive Publish() calls directly
	// for every message. Re-publishing via p.bus.Publish() here would
	// loop back through InProcessBroker's own subscribers, creating a
	// feedback storm. The subscription is tracked for accounting only.
	sub, err := p.bus.Subscribe(pattern, func(_ context.Context, _ string, _ *messages.StructuredMessage) {})
	if err != nil {
		return fmt.Errorf("failed to subscribe for plugin pattern %q: %w", pattern, err)
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = sub.Unsubscribe()
		return eventbus.ErrEventBusClosed
	}
	p.pluginSubscriptions[pattern] = sub
	p.mu.Unlock()

	p.log.Info("Plugin-initiated subscription created", "pattern", pattern)
	return nil
}

// CancelSubscription handles a plugin's request to cancel a previously
// requested subscription. If Unsubscribe fails, the entry is restored (unless
// Stop has already run) so a retry or Stop can still clean it up.
func (p *MessageBrokerProxy) CancelSubscription(pattern string) error {
	p.pluginSubMu.Lock()
	defer p.pluginSubMu.Unlock()

	p.mu.Lock()
	sub, exists := p.pluginSubscriptions[pattern]
	if !exists {
		p.mu.Unlock()
		return nil
	}
	delete(p.pluginSubscriptions, pattern)
	p.mu.Unlock()

	if err := sub.Unsubscribe(); err != nil {
		p.mu.Lock()
		if !p.stopped {
			p.pluginSubscriptions[pattern] = sub
		}
		p.mu.Unlock()
		return fmt.Errorf("failed to unsubscribe plugin pattern %q: %w", pattern, err)
	}

	p.log.Info("Plugin-initiated subscription cancelled", "pattern", pattern)
	return nil
}

// translateConversationForBroker translates a stored conversation row into the
// surface-native Conversation attached to outbound broker messages (Phase 11 / P5).
//
// Hub-derived internal keys ("thread:<project>:<ref>", "dm:...") are never
// emitted as Conversation.ExternalRef:
//   - Conversations on an external surface whose ExternalRef has the canonical
//     "thread:<project>:<ref>" form emit the translated surface-native <ref>
//     along with Surface, ParentRef, DisplayName, and Kind.
//   - Native conversations, direct/dm:* conversations, and any ref that cannot
//     be translated safely emit {Surface: "native", Kind, DisplayName} with
//     empty ExternalRef and ParentRef so Conversation is always present when
//     ConversationID resolves and hub keys never cross the wire.
func translateConversationForBroker(conv *store.Conversation) *messages.Conversation {
	if conv == nil {
		return nil
	}
	nativeFallback := func() *messages.Conversation {
		return &messages.Conversation{
			Surface:     "native",
			DisplayName: conv.DisplayName,
			Kind:        conv.Kind,
		}
	}
	if conv.Surface == "" || conv.Surface == "native" {
		// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
		// Google Chat thread conversations created via user-authenticated
		// /agents/{id}/message with thread_ref are stored with Surface:"native",
		// Kind:"group", ExternalRef:"thread:<project>:spaces/.../threads/...".
		// Emit Surface:"gchat" with the stripped surface-native thread name so
		// scion-chat-app posts in the right Google Chat thread while other
		// plugins ignore gchat-surface copies and hub keys never cross the wire.
		if nativeRef, ok := isNativeGoogleChatThreadConversation(conv); ok {
			return &messages.Conversation{
				Surface:     "gchat",
				ExternalRef: nativeRef,
				DisplayName: conv.DisplayName,
				Kind:        conv.Kind,
			}
		}
		return nativeFallback()
	}
	if conv.Kind == "direct" || strings.HasPrefix(conv.ExternalRef, "dm:") {
		return nativeFallback()
	}
	if conv.ExternalRef == "" {
		return nativeFallback()
	}
	extRef := conv.ExternalRef
	if strings.HasPrefix(extRef, "thread:") {
		_, nativeRef, err := messaging.ParseThreadConversationExternalRef(extRef)
		if err != nil || nativeRef == "" {
			return nativeFallback()
		}
		extRef = nativeRef
	}
	return &messages.Conversation{
		Surface:     conv.Surface,
		ExternalRef: extRef,
		ParentRef:   conv.ParentRef,
		DisplayName: conv.DisplayName,
		Kind:        conv.Kind,
	}
}

// deriveBrokerInboundThreadKey maps a plugin-supplied surface-native
// external_ref onto the canonical "thread:<projectID>:<externalRef>" key
// derived by the outbound thread path (messaging.DeriveConversationKey), so
// inbound and outbound messages on the same external thread share one
// conversation row. Already-canonical "thread:" refs are returned as-is;
// "dm:" refs are rejected because 1:1 DMs resolve via Phase 5 instead.
func deriveBrokerInboundThreadKey(projectID, externalRef string) (string, error) {
	if strings.HasPrefix(externalRef, "thread:") {
		return externalRef, nil
	}
	key, kind, _, err := messaging.DeriveConversationKey(messaging.KeyInputs{
		ThreadID:  externalRef,
		ProjectID: projectID,
	})
	if err != nil {
		return "", err
	}
	if kind != "group" {
		return "", fmt.Errorf("external_ref %q resolved to %q conversation, expected group thread", externalRef, kind)
	}
	return key, nil
}

// resolveBrokerInboundConversation resolves or creates a Phase 11 external
// thread conversation under the canonical key thread:<projectID>:<externalRef>.
//
// Pre-P4 continuity (read-only fallback):
//  1. If a conversation already exists under the new key (surface, newKey),
//     the new key wins.
//  2. Otherwise, check read-only whether a pre-P4 Phase-5 row exists under
//     legacy keys derived from legacyThreadID/legacyChannel (Slack
//     thread:<p>:<ts>, Teams thread:<p>:<replyToId> and stripped parent
//     thread:<p>:<parentRef>, Telegram forum thread:<p>:<topic>). If found and
//     owned by projectID (and not deleted), reuse it without creating any row.
//  3. When neither exists (or when the new key exists), resolve-or-create
//     under the new key.
func (s *Server) resolveBrokerInboundConversation(
	ctx context.Context,
	log *slog.Logger,
	projectID, surface, externalRef, parentRef, displayName, defaultAgentID string,
	legacyChannel, legacyRef, legacyThreadID string,
) (*messaging.ConversationResult, error) {
	newKey, keyErr := deriveBrokerInboundThreadKey(projectID, externalRef)
	if keyErr != nil {
		return nil, keyErr
	}

	// Step 1 & 2: Check whether the new key already exists. Only when it does
	// NOT exist do we attempt a read-only lookup for pre-P4 Phase-5 rows.
	existingNew, lookupErr := s.store.GetConversationByExternalRef(ctx, surface, newKey)
	if lookupErr != nil && !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, lookupErr
	}
	if errors.Is(lookupErr, store.ErrNotFound) || existingNew == nil {
		if legacyConv, err := s.lookupLegacyPhase5Conversation(ctx, log, projectID, surface, externalRef, parentRef, newKey, legacyChannel, legacyRef, legacyThreadID); err != nil {
			return nil, err
		} else if legacyConv != nil {
			return &messaging.ConversationResult{
				ConversationID: legacyConv.ID,
				ExternalRef:    legacyConv.ExternalRef,
				Kind:           legacyConv.Kind,
				Surface:        legacyConv.Surface,
				DisplayName:    legacyConv.DisplayName,
			}, nil
		}
	}

	// Step 3: Resolve or create under the canonical new key.
	var keyOpts []messaging.ConversationByKeyOption
	keyOpts = append(keyOpts, messaging.WithSurface(surface))
	if parentRef != "" {
		keyOpts = append(keyOpts, messaging.WithParentRef(parentRef))
	}
	if displayName != "" {
		keyOpts = append(keyOpts, messaging.WithDisplayName(displayName))
	}
	if defaultAgentID != "" {
		aid := defaultAgentID
		keyOpts = append(keyOpts, messaging.WithDefaultAgentID(&aid))
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs != nil {
		keyOpts = append(keyOpts, messaging.WithKeyTopicLookup(wcs))
	}
	return messaging.ResolveOrCreateConversationByKey(
		ctx, s.store, log, newKey, "group", &projectID, keyOpts...)
}

// isContainerScopedLegacyThreadID reports whether legacyThreadID identifies
// the parent container (channel/chat) rather than a specific thread. Reusing a
// container-scoped pre-P4 row for a post-upgrade thread or root post would
// fold distinct threads into one channel-wide conversation (e.g. a Teams root
// post whose legacy ThreadID is the stripped channel ID, or a Slack/Telegram
// legacy key equal to the channel/chat ID).
func isContainerScopedLegacyThreadID(externalRef, parentRef, legacyThreadID string) bool {
	if legacyThreadID == "" {
		return false
	}
	if parentRef != "" && legacyThreadID == parentRef {
		return true
	}
	if idx := strings.Index(externalRef, ";messageid="); idx > 0 {
		if legacyThreadID == externalRef[:idx] {
			return true
		}
	}
	if idx := strings.IndexByte(externalRef, ':'); idx > 0 {
		if legacyThreadID == externalRef[:idx] {
			return true
		}
	}
	return false
}

// lookupLegacyPhase5Conversation performs a strictly read-only lookup for a
// pre-P4 Phase-5 conversation row. It reads legacyRef (top-level legacy_ref)
// first, falling back to legacyThreadID (message.thread_id) only when
// legacyRef is empty. It never creates a row and skips container-scoped legacy
// keys (where the chosen legacy key equals parentRef or the container portion
// of externalRef).
func (s *Server) lookupLegacyPhase5Conversation(
	ctx context.Context,
	log *slog.Logger,
	projectID, surface, externalRef, parentRef, newKey, legacyChannel, legacyRef, legacyThreadID string,
) (*store.Conversation, error) {
	effectiveLegacyRef := legacyRef
	if effectiveLegacyRef == "" {
		effectiveLegacyRef = legacyThreadID
	}
	if isContainerScopedLegacyThreadID(externalRef, parentRef, effectiveLegacyRef) {
		return nil, nil
	}
	type candidate struct {
		surface string
		key     string
	}
	var candidates []candidate
	seen := map[candidate]bool{}
	addCandidate := func(surf, threadID string) {
		if surf == "" || threadID == "" || strings.HasPrefix(threadID, "dm:") {
			return
		}
		key, err := messaging.ThreadConversationExternalRef(projectID, threadID)
		if err != nil || key == newKey {
			return
		}
		c := candidate{surface: surf, key: key}
		if !seen[c] {
			seen[c] = true
			candidates = append(candidates, c)
		}
	}

	legacySurface := surface
	if legacyChannel != "" {
		if mapped := s.channelToSurface(legacyChannel, log); mapped != "" {
			legacySurface = mapped
		}
	}
	if effectiveLegacyRef != "" {
		addCandidate(legacySurface, effectiveLegacyRef)
		if legacySurface != surface {
			addCandidate(surface, effectiveLegacyRef)
		}
	}

	for _, c := range candidates {
		conv, err := s.store.GetConversationByExternalRef(ctx, c.surface, c.key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if conv == nil || conv.DeletedAt != nil {
			continue
		}
		if conv.ProjectID != nil && *conv.ProjectID == projectID {
			return conv, nil
		}
	}
	return nil, nil
}

// enrichConversation populates msg.Conversation from the conversations table
// when msg.ConversationID resolves. It always overwrites any pre-existing
// Conversation from the authoritative store row (translating external thread
// keys to surface-native refs, or emitting {Surface: "native", Kind, DisplayName}
// with empty refs for native/direct/untranslatable rows), clears any pre-set
// Conversation when ConversationID is empty or the lookup fails, returns a
// shallow copy so callers' structs are never mutated, and preserves
// ConversationID and legacy fields untouched for older plugin binaries.
func (p *MessageBrokerProxy) enrichConversation(ctx context.Context, msg *messages.StructuredMessage) *messages.StructuredMessage {
	if msg == nil {
		return nil
	}
	if msg.ConversationID == "" || p.store == nil {
		if msg.Conversation == nil {
			return msg
		}
		cp := *msg
		cp.Conversation = nil
		return &cp
	}
	conv, err := p.store.GetConversation(ctx, msg.ConversationID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && p.log != nil {
			p.log.Warn("failed to load conversation for broker publish",
				"conversation_id", msg.ConversationID, "error", err)
		}
		if msg.Conversation == nil {
			return msg
		}
		cp := *msg
		cp.Conversation = nil
		return &cp
	}
	cp := *msg
	cp.Conversation = translateConversationForBroker(conv)
	return &cp
}

// PublishMessage publishes a message to the appropriate broker topic based on
// the message's recipient. This is the entry point for Hub handlers to route
// messages through the broker instead of direct dispatch.
func (p *MessageBrokerProxy) PublishMessage(ctx context.Context, projectID string, msg *messages.StructuredMessage) error {
	topic := eventbus.TopicAgentMessages(projectID, recipientSlug(msg.Recipient))
	return p.bus.Publish(ctx, topic, p.enrichConversation(ctx, msg))
}

// PublishBroadcast publishes a broadcast message to the project or global broadcast topic.
func (p *MessageBrokerProxy) PublishBroadcast(ctx context.Context, projectID string, msg *messages.StructuredMessage) error {
	msg = p.enrichConversation(ctx, msg)
	if projectID == "" {
		return p.bus.Publish(ctx, eventbus.TopicGlobalBroadcast(), msg)
	}
	return p.bus.Publish(ctx, eventbus.TopicProjectBroadcast(projectID), msg)
}

// PublishUserMessage publishes a message to the user-targeted broker topic.
// Local delivery (DB persistence + SSE) is handled by the InProcessBroker
// subscription in subscribeProjectUserMessages — do not call deliverToUser()
// here to avoid double-delivery.
func (p *MessageBrokerProxy) PublishUserMessage(ctx context.Context, projectID, userID string, msg *messages.StructuredMessage) error {
	topic := eventbus.TopicUserMessages(projectID, userID)
	return p.bus.Publish(ctx, topic, p.enrichConversation(ctx, msg))
}

// PublishToGroup fans out a message to a parsed set of recipients, delegating
// to PublishMessage for agents and PublishUserMessage for users.
func (p *MessageBrokerProxy) PublishToGroup(ctx context.Context, projectID string, recipients []messages.GroupRecipient, msg *messages.StructuredMessage) map[string]error {
	errs := make(map[string]error, len(recipients))
	for _, r := range recipients {
		recipMsg := *msg
		recipMsg.Recipient = r.String()

		switch r.Kind {
		case messages.RecipientAgent:
			recipMsg.Recipient = "agent:" + r.Name
			if err := p.PublishMessage(ctx, projectID, &recipMsg); err != nil {
				errs[r.String()] = err
			}
		case messages.RecipientUser:
			recipMsg.Recipient = "user:" + r.Name
			if err := p.PublishUserMessage(ctx, projectID, r.Name, &recipMsg); err != nil {
				errs[r.String()] = err
			}
		}
	}
	return errs
}

// EnsureProjectSubscriptions sets up broker subscriptions for all running agents
// in the specified project. Called when a project becomes active or a broker reconnects.
func (p *MessageBrokerProxy) EnsureProjectSubscriptions(ctx context.Context, projectID string) error {
	result, err := p.store.ListAgents(ctx, store.AgentFilter{
		ProjectID: projectID,
		Phase:     "running",
	}, store.ListOptions{})
	if err != nil {
		return err
	}

	for _, agent := range result.Items {
		p.subscribeAgent(projectID, agent.Slug)
	}

	// Also subscribe to project broadcast and user messages
	p.subscribeProjectBroadcast(projectID)
	p.subscribeProjectUserMessages(projectID)

	return nil
}

// handleLifecycleEvent processes agent lifecycle events to manage subscriptions.
func (p *MessageBrokerProxy) handleLifecycleEvent(evt Event) {
	switch {
	case containsSuffix(evt.Subject, ".agent.created"):
		var created AgentCreatedEvent
		if err := json.Unmarshal(evt.Data, &created); err != nil {
			p.log.Error("Failed to unmarshal agent created event", "error", err)
			return
		}
		if !p.createdAgentLive(created) {
			return
		}
		p.subscribeAgent(created.ProjectID, created.Slug)
		p.subscribeProjectBroadcast(created.ProjectID)
		p.subscribeProjectUserMessages(created.ProjectID)

	case containsSuffix(evt.Subject, ".agent.status"):
		var status AgentStatusEvent
		if err := json.Unmarshal(evt.Data, &status); err != nil {
			p.log.Error("Failed to unmarshal agent status event", "error", err)
			return
		}
		// Subscriptions are per-agent and persist through status changes, but
		// they are only created at startup (for agents already running) and on
		// agent.created. An agent that was not running when the hub started
		// and is later started or resumed never gets them, so its outbound
		// replies to users (published on the project user-message topic) find
		// no subscriber and are silently dropped. Ensure them the first time
		// each agent reports running.
		if status.Phase == "running" && status.ProjectID != "" && status.AgentID != "" {
			p.ensureSubscriptionsForRunningAgent(status.ProjectID, status.AgentID)
		}

	case containsSuffix(evt.Subject, ".agent.deleted"):
		var deleted AgentDeletedEvent
		if err := json.Unmarshal(evt.Data, &deleted); err != nil {
			p.log.Error("Failed to unmarshal agent deleted event", "error", err)
			return
		}
		p.mu.Lock()
		delete(p.runningSeen, deleted.AgentID)
		p.mu.Unlock()
		// Agent subscriptions are cleaned up when the project's subscriptions
		// are rebuilt. Individual cleanup is handled by the broker's
		// Unsubscribe mechanism if needed.
		p.log.Debug("Agent deleted, broker subscriptions will be cleaned on next project rebuild",
			"agent_id", deleted.AgentID, "project_id", deleted.ProjectID)
	}
}

// createdAgentLive reports whether an agent.created event still names a live
// agent, by the same rule publishAgentCreatedIfLive applies before it
// publishes (ptone/scion#2972): the row exists, is not soft-deleted, and no
// delete claim holds it. A stale created (one that lost the publish's
// residual window, or a replay) must not subscribe a deleted agent's slug,
// because agent.deleted does not remove subscriptions (ptone/scion#3056).
// The row is looked up by ID, so a stale created never matches a same-slug
// successor. A read error other than not-found subscribes, as before: the
// subscribe helpers are idempotent and a missed subscription drops messages.
// A delete that later fails leaves the agent unsubscribed until it reports
// running (ensureSubscriptionsForRunningAgent).
func (p *MessageBrokerProxy) createdAgentLive(created AgentCreatedEvent) bool {
	if created.AgentID == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
	defer cancel()
	agent, err := p.store.GetAgent(ctx, created.AgentID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		p.log.Debug("Skipping subscriptions for created event: agent deleted", "agent_id", created.AgentID)
		return false
	case err != nil:
		p.log.Warn("Failed to read created agent for broker subscriptions; subscribing",
			"agent_id", created.AgentID, "error", err)
		return true
	}
	if deletedOrDeleteHeld(agent) {
		p.log.Debug("Skipping subscriptions for created event: agent deleted or being deleted",
			"agent_id", created.AgentID, "deletion_state", agent.DeletionState)
		return false
	}
	return true
}

// ensureSubscriptionsForRunningAgent subscribes a running agent's topic and
// its project's broadcast and user-message topics, once per agent ID per
// proxy lifetime. The agent is read back first so that a status event that
// is already stale (the agent stopped again) does not mark it as handled.
// The subscribe helpers are idempotent; the runningSeen guard only avoids a
// store read on every later status event of the same agent.
func (p *MessageBrokerProxy) ensureSubscriptionsForRunningAgent(projectID, agentID string) {
	p.mu.Lock()
	seen := p.runningSeen[agentID]
	p.mu.Unlock()
	if seen {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
	defer cancel()
	agent, err := p.store.GetAgent(ctx, agentID)
	if err != nil {
		p.log.Error("Failed to read running agent for broker subscriptions",
			"project_id", projectID, "agent_id", agentID, "error", err)
		return
	}
	if agent.Phase != "running" || agent.ProjectID != projectID {
		return
	}

	agentOK := p.subscribeAgent(projectID, agent.Slug)
	bcastOK := p.subscribeProjectBroadcast(projectID)
	userOK := p.subscribeProjectUserMessages(projectID)
	if !agentOK || !bcastOK || !userOK {
		return
	}

	p.mu.Lock()
	if !p.stopped {
		p.runningSeen[agentID] = true
	}
	p.mu.Unlock()
}

// subscribeTopic subscribes topic on p.bus if it is not already subscribed,
// serializing concurrent callers for the same topic via a per-topic mutex so
// no caller observes the topic as subscribed before bus.Subscribe completes
// and concurrent callers never double-subscribe (ptone/scion#1906,
// ptone/scion#10603).
//
// It returns (true, newlySubscribed, nil) when the subscription is active on
// return, (false, false, nil) when the proxy is stopped, and (false, false, err)
// when bus.Subscribe fails (leaving subscribedTopics[topic] unset so a later
// call retries).
func (p *MessageBrokerProxy) subscribeTopic(projectID, topic string, handler eventbus.EventHandler) (subscribed bool, newlySubscribed bool, err error) {
	// Fast path, without the topic lock: the flag is only set after
	// Subscribe has returned, so an already-subscribed topic never waits
	// behind another caller's (possibly slow, plugin-backed) Subscribe.
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return false, false, nil
	}
	if p.subscribedTopics[topic] {
		p.mu.Unlock()
		return true, false, nil
	}
	topicMu := p.userSubLocks[topic]
	if topicMu == nil {
		topicMu = &sync.Mutex{}
		p.userSubLocks[topic] = topicMu
	}
	p.mu.Unlock()

	// Serialize callers for this topic across Subscribe: a concurrent
	// caller (e.g. the lifecycle goroutine and EnsureProjectSubscriptions or
	// the notifier reacting to the same status event) must not see the topic
	// as subscribed before it is, and must not double-subscribe. Re-check
	// under the lock: another caller may have finished.
	topicMu.Lock()
	defer topicMu.Unlock()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return false, false, nil
	}
	if p.subscribedTopics[topic] {
		p.mu.Unlock()
		return true, false, nil
	}
	p.mu.Unlock()

	sub, err := p.bus.Subscribe(topic, handler)
	if err != nil {
		return false, false, err
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = sub.Unsubscribe()
		return false, false, nil
	}
	p.subscribedTopics[topic] = true
	p.subscriptions[projectID] = append(p.subscriptions[projectID], sub)
	p.mu.Unlock()

	return true, true, nil
}

// subscribeAgent creates a broker subscription for an individual agent's message topic.
func (p *MessageBrokerProxy) subscribeAgent(projectID, agentSlug string) bool {
	topic := eventbus.TopicAgentMessages(projectID, agentSlug)

	ok, added, err := p.subscribeTopic(projectID, topic, func(_ context.Context, t string, msg *messages.StructuredMessage) {
		ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
		defer cancel()
		p.deliverToAgent(ctx, projectID, agentSlug, msg)
	})
	if err != nil {
		p.log.Error("Failed to subscribe for agent messages",
			"projectID", projectID, "agentSlug", agentSlug, "error", err)
		return false
	}
	if added {
		p.log.Debug("Subscribed to agent messages", "topic", topic, "agentSlug", agentSlug)
	}
	return ok
}

// subscribeProjectBroadcast creates a broker subscription for project-wide broadcasts
// that fans out to all running agents in the project.
func (p *MessageBrokerProxy) subscribeProjectBroadcast(projectID string) bool {
	topic := eventbus.TopicProjectBroadcast(projectID)

	ok, added, err := p.subscribeTopic(projectID, topic, func(_ context.Context, t string, msg *messages.StructuredMessage) {
		ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
		defer cancel()
		p.fanOutToProject(ctx, projectID, msg)
	})
	if err != nil {
		p.log.Error("Failed to subscribe for project broadcast",
			"projectID", projectID, "error", err)
		return false
	}
	if added {
		p.log.Debug("Subscribed to project broadcast", "topic", topic)
	}
	return ok
}

// subscribeProjectUserMessages creates a broker subscription for all user-targeted
// messages in a project. When a message arrives, it is persisted to the message
// store and published as a user.message SSE event for connected browser clients.
// The subscription uses a wildcard to cover all users in the project.
//
// It reports whether the persisting subscription is in place when it
// returns (ptone/scion#1906): true only once Subscribe has returned
// successfully, so a caller that publishes next is guaranteed a subscriber.
// It returns false after Stop, when Subscribe fails (the topic is left
// unmarked so a later call retries), or when the bus has no inprocess spoke
// (handlers would never run). Callers that need the message persisted fall
// back to writing it themselves on false.
func (p *MessageBrokerProxy) subscribeProjectUserMessages(projectID string) bool {
	topic := eventbus.TopicAllUserMessages(projectID)

	if hs, ok := p.bus.(interface{ HasSpoke(string) bool }); ok && !hs.HasSpoke(eventbus.InProcessBusName) {
		return false
	}

	ok, added, err := p.subscribeTopic(projectID, topic, func(hctx context.Context, t string, msg *messages.StructuredMessage) {
		ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
		defer cancel()
		// Carry only the notification ID and already-recorded marker from the
		// publisher's ctx; delivery keeps its own lifetime.
		ctx = withNotificationID(ctx, notificationIDFromContext(hctx))
		if userRecordLoggedFromContext(hctx) {
			ctx = withUserRecordLogged(ctx)
		}
		p.deliverToUser(ctx, projectID, t, msg)
	})
	if err != nil {
		p.log.Error("Failed to subscribe for project user messages",
			"projectID", projectID, "error", err)
		return false
	}
	if added {
		p.log.Debug("Subscribed to project user messages", "topic", topic)
	}
	return ok
}

// notificationIDKey carries a notification ID from the notifier's publish
// into deliverToUser, in process only, so a lost inbox row can be logged
// against the notification it came from.
type notificationIDKey struct{}

func withNotificationID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, notificationIDKey{}, id)
}

func notificationIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(notificationIDKey{}).(string)
	return id
}

// userRecordLoggedKey marks an in-process user-message publish whose message
// record was already written by the caller (e.g. createInboxMessage for a
// non-UUID federated subscriber), so deliverToUser's early-return defer does
// not write a duplicate record.
type userRecordLoggedKey struct{}

func withUserRecordLogged(ctx context.Context) context.Context {
	return context.WithValue(ctx, userRecordLoggedKey{}, true)
}

func userRecordLoggedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	logged, _ := ctx.Value(userRecordLoggedKey{}).(bool)
	return logged
}

// canPersistUserDM reports whether deliverToUser can persist a DM addressed
// to recipientID. A DM row needs a resolved conversation, and DM conversation
// keys only accept canonical UUIDs (messages.DMConversationKey), so a
// federated or otherwise non-canonical principal cannot be persisted there.
// deliverToUser applies it only when both principal kinds are determined (it
// persists undetermined-kind DMs without a conversation); notifications always
// have determined kinds (agent:<slug> to user:<id>). Shared with the notifier's
// persistsViaInbox so the two cannot drift.
func canPersistUserDM(recipientID string) bool {
	u, err := uuid.Parse(recipientID)
	return err == nil && u.String() == recipientID
}

// deliverToUser handles a broker message addressed to a human user by persisting
// it to the message store and publishing a user.message SSE event.
func (p *MessageBrokerProxy) deliverToUser(ctx context.Context, projectID, topic string, msg *messages.StructuredMessage) {
	// One message record per message: the success path below writes it;
	// an early return (conversation or persist failure) writes it here so
	// the message still appears once, unless the caller already logged it.
	recorded := userRecordLoggedFromContext(ctx)
	defer func() {
		if recorded || p.messageLog == nil {
			return
		}
		attrs := []any{"project_id", projectID, "topic", topic, "source", "broker", "persisted", false}
		attrs = append(attrs, msg.LogAttrs()...)
		p.messageLog.Info("user message handed to delivery", attrs...)
	}()

	// Persist to message store (write-through; non-fatal if store fails).
	// AgentID is the sender's agent ID when an agent sends to a user.
	agentID := ""
	if strings.HasPrefix(msg.Sender, "agent:") {
		agentID = msg.SenderID
	}

	// The row takes the id and creation time the sending handler already
	// reported (PersistMessageID, PersistCreatedAt), so the receipt's
	// message_id and the published Timestamp name this row.
	storeID := msg.StoredMessageID
	if storeID == "" {
		storeID = msg.PersistMessageID
	}
	if storeID == "" {
		storeID = api.NewUUID()
	}
	createdAt := msg.PersistCreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	storeMsg := &store.Message{
		ID:          storeID,
		ProjectID:   projectID,
		Sender:      msg.Sender,
		SenderID:    msg.SenderID,
		Recipient:   msg.Recipient,
		RecipientID: msg.RecipientID,
		Msg:         msg.Msg,
		Type:        msg.Type,
		Urgent:      msg.Urgent,
		Broadcasted: msg.Broadcasted,
		AgentID:     agentID,
		Channel:     msg.Channel,
		// This delivery *is* the dispatch; Ent defaults dispatch_state to
		// "pending" if left unset (nc-promote-busy).
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     createdAt,
	}
	// A message the sending handler already stored (StoredMessageID,
	// ptone/scion#4596 decision D2): the handler resolved its conversation,
	// stored, linked and bound its attachments, stamped the watermarks and
	// published the SSE event. Only the message record runs here, so no
	// second row and no second event exist; msg is shared with the bus's
	// other subscribers and is left unchanged (ptone/scion#5504).
	if msg.StoredMessageID != "" {
		if msg.ConversationID != "" {
			storeMsg.ConversationID = msg.ConversationID
		}
		p.logUserMessageDelivered(projectID, topic, storeMsg, msg)
		recorded = true
		return
	}
	if !p.resolveUserMessageConversation(ctx, projectID, storeMsg, msg) {
		return
	}
	if err := p.store.CreateMessage(ctx, storeMsg); err != nil {
		p.log.Error("Failed to persist user message from broker", "topic", topic, "error", err)
		if notifID := notificationIDFromContext(ctx); notifID != "" {
			// ptone/scion#1906: this subscriber is the notification's only
			// persister, so the inbox row is lost; nothing retries.
			p.log.Warn("User notification inbox row lost: broker persist failed",
				"notification_id", notifID, "topic", topic, "error", err)
		}
		return
	}

	// Attachments on this re-publish path (ptone/scion#4596, ptone/scion#5504;
	// W7). msg is shared with the bus's other subscribers: nothing here
	// modifies it, its metadata (transport key included) or the maps it holds.
	// The AttachmentStore refs parsed from the transport metadata are linked
	// to the row created here, the only place their message ID exists, before
	// the SSE event, so a client refetching on it already sees them. A ref is
	// linked only after it passes the AttachmentStore lookup and the sender
	// ownership check (linkSenderOwnedAttachmentRefs), and the SSE event and
	// the member fan-out carry exactly the linked refs, the files history
	// lists. A linked file downloads for the message's readers, so naming it
	// to them discloses nothing they may not read. An attachment stored as an
	// artifact is not an AttachmentStore file, so an artifact id that appears
	// in transport metadata fails the lookup and is dropped: this path never
	// binds or publishes one (artifact references come only from the admitted
	// references below). Pinned by
	// TestDeliverToUser_RepublishCarriesNoArtifactAttachments.
	linkedRefs := linkSenderOwnedAttachmentRefs(ctx, p.webChatStore, storeMsg.ID, projectID, msg.SenderID, parseAttachmentRefs(msg.Metadata), p.log)

	// Artifact references are recorded only when the hub's admission step
	// set them on this in-process message. Any other value is ignored: it
	// is never recorded, and nothing below reads it. The live chat event
	// carries exactly the references recorded here.
	var artifactRefs []artifacts.MessageRef
	if msg.ArtifactRefsAdmitted && p.recordArtifactRefs != nil {
		if refs, _ := artifacts.ParseMessageRefs(msg.Metadata[artifacts.MessageMetadataKey]); len(refs) > 0 {
			artifactRefs = p.recordArtifactRefs(ctx, storeMsg.ID, refs)
		}
	}

	if len(msg.MentionedUserIDs) > 0 {
		if p.recordHumanMentions != nil {
			p.recordHumanMentions(ctx, storeMsg.ThreadID, storeMsg.ID, msg.MentionedUserIDs)
		} else if p.webChatStore != nil && storeMsg.ThreadID != "" &&
			!strings.HasPrefix(storeMsg.ThreadID, "dm:") && !strings.HasPrefix(storeMsg.ThreadID, "agent:") {
			if err := p.webChatStore.RecordMentions(ctx, storeMsg.ThreadID, storeMsg.ID, msg.MentionedUserIDs); err != nil {
				p.log.Warn("chat: failed to record mentions",
					"conversation_key", storeMsg.ThreadID, "message_id", storeMsg.ID, "error", err)
			}
		}
	}

	p.afterUserMessagePersisted(ctx, storeMsg)

	// Publish SSE event so connected browser clients receive real-time inbox updates.
	p.events.PublishUserMessage(ctx, storeMsg, linkedRefs, artifactRefs)
	if p.memberFanout != nil {
		p.memberFanout(ctx, storeMsg, linkedRefs, artifactRefs)
	}

	p.logUserMessageDelivered(projectID, topic, storeMsg, msg)
	recorded = true
}

// afterUserMessagePersisted runs the watermark steps of a stored user
// message, with its stored id, before its SSE event is published: the DM or
// topic watermark, then the cross-channel DM watermark. deliverToUser runs
// it, and so does a sending handler that stores the message itself
// (ptone/scion#4596, decision D2), so a client that refetches the rail on
// the event already sees the new last_message_id.
func (p *MessageBrokerProxy) afterUserMessagePersisted(ctx context.Context, storeMsg *store.Message) {
	stampUserMessageWatermarks(ctx, p.webChatStore, storeMsg, p.log)
}

// stampUserMessageWatermarks updates the webchat topic or DM watermarks
// (last_message_id and last_activity_at) for a stored user message before its
// SSE event is published. Shared by MessageBrokerProxy.afterUserMessagePersisted,
// handleAgentOutboundMessage's storeOutboundRow (deliveryUserDirect and the
// !persisting broker fallback), and NotificationDispatcher.createInboxMessage
// so unread badges and rail state update even when the message broker is
// disabled (ptone/scion#9641).
func stampUserMessageWatermarks(ctx context.Context, wcs WebChatStore, storeMsg *store.Message, log *slog.Logger) {
	if wcs == nil || storeMsg == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}

	// Stamp the DM watermark with the store-assigned message ID. The web
	// channel spoke already registered the participant rows and bumped
	// last_activity_at, but it runs before the ID exists — without this the
	// unread indicator (last_message_id != last_read_message_id) never fires
	// for agent replies.
	if storeMsg.ThreadID != "" {
		switch {
		case strings.HasPrefix(storeMsg.ThreadID, "dm:"):
			registerDMParticipants(ctx, wcs, storeMsg.ThreadID)
			if err := wcs.TouchDMActivity(ctx, storeMsg.ThreadID, storeMsg.ID); err != nil {
				log.Error("Failed to stamp DM watermark",
					"thread_id", storeMsg.ThreadID, "error", err)
			}
		case !strings.HasPrefix(storeMsg.ThreadID, "agent:"):
			// Space topic. Same reasoning as DMs: the topic's unread dot is
			// driven by last_message_id, and the spoke stamped only the
			// activity timestamp.
			if err := wcs.TouchTopicActivity(ctx, storeMsg.ThreadID, storeMsg.ID); err != nil {
				log.Error("Failed to stamp topic watermark",
					"thread_id", storeMsg.ThreadID, "error", err)
			}
		}
	}

	// Cross-channel DM fix: when a message arrives from a non-web channel
	// (e.g. Discord), its ThreadID is not a DM key, so TouchDMActivity above
	// is never called. Build the canonical DM key from the sender and
	// recipient and touch it explicitly so the web chat's unread indicator
	// tracks per-conversation, not per-channel.
	//
	// Guard: skip @mention fan-out copies. When a user is @mentioned in a
	// space thread, the routed copy also has SenderID + RecipientID set, but
	// it is NOT a DM — touching DM activity for it would create phantom
	// unread indicators for conversations that don't exist.
	if storeMsg.SenderID != "" && storeMsg.RecipientID != "" &&
		!strings.HasPrefix(storeMsg.ThreadID, "dm:") &&
		storeMsg.Type != messages.TypeMention {
		senderKind, sOK := messages.PrincipalKindFromAddress(storeMsg.Sender)
		recipientKind, rOK := messages.PrincipalKindFromAddress(storeMsg.Recipient)
		if sOK && rOK {
			dmKey, err := messages.DMConversationKey(senderKind, storeMsg.SenderID, recipientKind, storeMsg.RecipientID)
			if err == nil {
				registerDMParticipants(ctx, wcs, dmKey)
				if touchErr := wcs.TouchDMActivity(ctx, dmKey, storeMsg.ID); touchErr != nil {
					log.Error("Failed to stamp cross-channel DM watermark",
						"dm_key", dmKey, "thread_id", storeMsg.ThreadID, "error", touchErr)
				}
			}
		}
	}
}

// logUserMessageDelivered writes the message record of a user message
// delivered through the broker.
func (p *MessageBrokerProxy) logUserMessageDelivered(projectID, topic string, storeMsg *store.Message, msg *messages.StructuredMessage) {
	// Log to dedicated message audit log
	if p.messageLog != nil {
		logAttrs := []any{
			"project_id", projectID,
			"topic", topic,
			"source", "broker",
		}
		// A shallow copy, so ConversationID can be set for the record: msg is
		// shared with the bus's other subscribers. Metadata is the same map as
		// msg's; do not modify it here.
		logged := *msg
		if storeMsg.ConversationID != "" {
			logged.ConversationID = storeMsg.ConversationID
		}
		logAttrs = append(logAttrs, logged.LogAttrs()...)
		p.messageLog.Info("user message delivered via broker", logAttrs...)
	}
}

// resolveUserMessageConversation resolves or creates the conversation of a
// user message before it is stored (Phase 5 dual-write), sets
// storeMsg.ConversationID, logs the routing classification and runs the
// DEF-3 consistency check. Broadcasts are skipped: they are ephemeral and
// belong to no conversation. It reports false when the message must not be
// stored (conversation resolution failed). deliverToUser and a
// sending handler that stores the message itself (ptone/scion#4596,
// decision D2) share it.
func (p *MessageBrokerProxy) resolveUserMessageConversation(ctx context.Context, projectID string, storeMsg *store.Message, msg *messages.StructuredMessage) bool {
	if msg.Broadcasted {
		return true
	}
	var convResult *messaging.ConversationResult

	// DEF-138 P-3: honour a pre-resolved ConversationID from the
	// upstream handler instead of re-deriving. The handler resolved
	// and stamped structuredMsg before publishing to the broker.
	// Re-deriving here produced the inbound/outbound conversation
	// split: the handler resolved a thread conversation, then the
	// broker re-derived a DM because the agent's reply carries no
	// ThreadID. Note: non-emptiness means "already resolved upstream"
	// — it does NOT mean "the caller asserted this". Provenance is
	// carried by ConversationAsserted (DEF-141).
	if msg.ConversationID != "" {
		storeMsg.ConversationID = msg.ConversationID
		// Build a minimal ConversationResult for divergence logging.
		// We do not re-fetch the conversation row — the handler
		// already looked it up (explicit path) or created it
		// (derivation path), and re-querying would add latency for
		// information we have.
		convResult = &messaging.ConversationResult{
			ConversationID: msg.ConversationID,
		}
	} else if msg.SenderID != "" && msg.RecipientID != "" {
		senderKind, sOK := messages.PrincipalKindFromAddress(msg.Sender)
		recipientKind, rOK := messages.PrincipalKindFromAddress(msg.Recipient)
		if sOK && rOK {
			// Only here, where DM key derivation would fail anyway: the
			// undetermined-kind branch below persists without a
			// conversation, as before.
			if !canPersistUserDM(msg.RecipientID) {
				messaging.WriteDenialMetrics.Inc("mb.user.dm")
				p.log.Error("DM recipient is not a canonical UUID, message not persisted",
					"notification_id", notificationIDFromContext(ctx))
				return false
			}
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, p.store, p.store, p.log, senderKind, msg.SenderID, recipientKind, msg.RecipientID)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc("mb.user.dm")
				p.log.Error("conversation resolution failed, message not persisted", "error", convErr)
				return false
			}
		} else {
			p.log.Warn("cannot resolve DM conversation: principal kind undetermined",
				"sender", msg.Sender, "sender_ok", sOK, "recipient", msg.Recipient, "recipient_ok", rOK)
		}
	}
	if convResult != nil && storeMsg.ConversationID == "" {
		storeMsg.ConversationID = convResult.ConversationID
	}
	// P5d keeps writing store.Message.ThreadID (stopping DB writes is P5e) even
	// though StructuredMessage.ThreadID is gone from the wire. Agent lifecycle
	// notifications (TypeStateChange or Status != "", e.g. WAITING_FOR_INPUT)
	// intentionally leave ThreadID empty so subscribers like scion-a2a-bridge
	// can distinguish agent-wide status notifications from direct replies.
	if storeMsg.ThreadID == "" && msg.Type != messages.TypeStateChange && msg.Type != messages.TypeMention && msg.Status == "" {
		switch {
		case msg.Conversation != nil && msg.Conversation.Kind == "direct":
			if senderKind, sOK := messages.PrincipalKindFromAddress(msg.Sender); sOK {
				if recipientKind, rOK := messages.PrincipalKindFromAddress(msg.Recipient); rOK && msg.SenderID != "" && msg.RecipientID != "" {
					if dmKey, err := messages.DMConversationKey(senderKind, msg.SenderID, recipientKind, msg.RecipientID); err == nil {
						storeMsg.ThreadID = dmKey
					}
				}
			}
		case msg.Conversation != nil && msg.Conversation.ExternalRef != "":
			storeMsg.ThreadID = msg.Conversation.ExternalRef
		case convResult != nil && convResult.ExternalRef != "" && msg.Type != messages.TypeMention:
			storeMsg.ThreadID = convResult.ExternalRef
		case storeMsg.ConversationID != "" && p.store != nil:
			if conv, err := p.store.GetConversation(ctx, storeMsg.ConversationID); err == nil && conv != nil {
				if conv.Kind == "direct" {
					storeMsg.ThreadID = conv.ExternalRef
				} else if conv.ExternalRef != "" {
					if _, nativeRef, pErr := messaging.ParseThreadConversationExternalRef(conv.ExternalRef); pErr == nil {
						storeMsg.ThreadID = nativeRef
					} else {
						storeMsg.ThreadID = conv.ExternalRef
					}
				}
			}
		}
	}
	if msg.Channel == "web" && storeMsg.ConversationID == "" {
		messaging.WriteDenialMetrics.Inc("mb.user.unresolved")
		p.log.Error("native web message conversation could not be resolved, message not persisted",
			"sender", msg.Sender, "sender_id", msg.SenderID,
			"recipient", msg.Recipient, "recipient_id", msg.RecipientID)
		return false
	}
	// DEF-141: Classification is a three-way decision on provenance,
	// separated from the honouring block above. Honouring is gated on
	// non-emptiness (P-3, must not regress). Classification branches on
	// ConversationAsserted — never on ConversationID != "".
	switch {
	case msg.ConversationAsserted:
		// Caller named a conversation and the handler authorized it.
		messaging.LogExplicitRouting(p.log, storeMsg.ID, storeMsg.ConversationID)

	case msg.ConversationID != "":
		// Handler-derived and propagated. Deliberately NOT compared:
		// ComputeDivergenceMatch would take both sides from the same input
		// fields in the same request, so the verdict is tautological (DEF-139,
		// [^72]/[^73]). Counting it as a "match" would inflate the board with
		// confirmations that confirm nothing. CheckConversationConsistency
		// below is the independent check and runs on every path regardless.
		messaging.LogDerivedRouting(p.log, storeMsg.ID, storeMsg.ConversationID)

	default:
		// No pre-resolved conversation — compare old-model vs new-model routing.
		oldRouting := messaging.OldRoutingFromMessage(msg.SenderID, msg.RecipientID, storeMsg.ThreadID)
		convID := ""
		actualRef := ""
		if convResult != nil {
			convID = convResult.ConversationID
			actualRef = convResult.ExternalRef
		}
		match, reason := messaging.ComputeDivergenceMatch(oldRouting, actualRef, convID)
		messaging.LogDivergence(p.log, messaging.DivergenceEntry{
			MessageID:  storeMsg.ID,
			OldRouting: oldRouting,
			NewRouting: messaging.NewRoutingStr(convID),
			Match:      match,
			Reason:     reason,
		})
	}
	// DEF-3: Independent consistency check against prior messages, run off
	// the delivery path with its own deadline.
	consistencyThreadID := storeMsg.ThreadID
	if strings.HasPrefix(consistencyThreadID, "dm:") {
		consistencyThreadID = ""
	}
	messaging.GoConsistencyCheck(messaging.ConsistencyInput{
		Store: p.store, Log: p.log, MessageID: storeMsg.ID, ConversationID: storeMsg.ConversationID,
		ThreadID: consistencyThreadID, SenderID: msg.SenderID, RecipientID: msg.RecipientID,
	}, func(ctx context.Context, in messaging.ConsistencyInput) {
		if consistent := messaging.CheckConversationConsistency(ctx, in.Store, in.MessageID, in.ConversationID, in.ThreadID, in.SenderID, in.RecipientID, in.Log); !consistent {
			in.Log.Warn("DEF-3: conversation consistency mismatch (user message from broker)",
				"message_id", in.MessageID, "conversation_id", in.ConversationID)
		}
	})
	return true
}

// subscribeGlobalBroadcast creates a broker subscription for global broadcasts.
func (p *MessageBrokerProxy) subscribeGlobalBroadcast() {
	topic := eventbus.TopicGlobalBroadcast()

	sub, err := p.bus.Subscribe(topic, func(_ context.Context, t string, msg *messages.StructuredMessage) {
		ctx, cancel := context.WithTimeout(context.Background(), brokerCallbackTimeout)
		defer cancel()
		p.fanOutGlobal(ctx, msg)
	})
	if err != nil {
		p.log.Error("Failed to subscribe for global broadcast", "error", err)
		return
	}
	// Keep the subscription so Stop can remove it. Dropping it left the
	// bus's dispatch goroutine, and the proxy it references, alive after
	// Stop.
	p.mu.Lock()
	stopped := p.stopped
	if !stopped {
		p.globalSubscription = sub
	}
	p.mu.Unlock()
	if stopped {
		_ = sub.Unsubscribe()
	}
}

// deliverToAgent dispatches a message to a specific agent via the existing
// DispatchAgentMessage path. ObserverOnly messages are skipped — they were
// already delivered directly and are only published for plugin observers.
//
// StructuredMessage has no raw field: raw keystroke delivery through messages
// has been removed, so nothing forwarded on this bus can request it.
func (p *MessageBrokerProxy) deliverToAgent(ctx context.Context, projectID, agentSlug string, msg *messages.StructuredMessage) {
	if msg.ObserverOnly {
		return
	}

	// msg may be a pointer shared across broker event-bus subscribers, so it
	// is never mutated in place — a private copy is made once here (cheap:
	// struct fields only, no deep copy needed unless a field below is
	// reassigned) and the inbound client-event clear (S4-6), the #2257 P2
	// metadata strip (design auto-offload-large-dm §4.2 item 1), and the "!"
	// rewrite apply to that copy.
	copied := *msg
	msg = &copied
	clearInboundClientEvent(msg)
	msg.Metadata = messaging.StripReservedMetadata(msg.Metadata)
	// Re-apply a hub-resolved sender time zone carried across the in-process
	// broker boundary (ptone/scion#6917). HubStampedSenderTimezone is json:"-"
	// so external/plugin traffic on the same bus cannot set it.
	if msg.HubStampedSenderTimezone != "" && strings.HasPrefix(msg.Sender, "user:") {
		msg.Metadata = applySenderTimezone(msg.Metadata, msg.HubStampedSenderTimezone, msg.HubStampedSenderTimezoneSource)
	}

	// A leading "!" in the message body acts as an inline interrupt signal:
	// strip the prefix and promote to urgent so the harness is interrupted
	// before delivery — equivalent to --interrupt on the CLI.
	if trimmed := strings.TrimSpace(msg.Msg); strings.HasPrefix(trimmed, "!") {
		content := strings.TrimSpace(trimmed[1:])
		if content == "" {
			content = "interrupt"
		}
		msg.Msg = content
		msg.Urgent = true
	}

	dispatcher := p.getDispatcher()
	if dispatcher == nil {
		p.log.Warn("No dispatcher available, cannot deliver broker message",
			"agentSlug", agentSlug)
		return
	}

	// Validate agent existence BEFORE persisting to avoid orphan message rows.
	agent, err := p.store.GetAgentBySlug(ctx, projectID, agentSlug)
	if err != nil {
		p.log.Warn("Agent not found for broker message delivery",
			"agentSlug", agentSlug, "projectID", projectID, "error", err)
		if errors.Is(err, store.ErrNotFound) {
			p.publishDeliveryFailed(ctx, projectID, agentSlug, msg, err)
		}
		return
	}

	if agent.RuntimeBrokerID == "" {
		p.log.Warn("Agent has no runtime broker, skipping broker message delivery",
			"agentSlug", agentSlug)
		return
	}

	// Phase 2 D5: reauthorize cross-project messages at delivery/retry time.
	// Policy may have changed since the message was enqueued. A denied retry
	// must NOT publish denied content to recipients through history/SSE.
	if p.messageAuthorizer != nil && msg.SenderID != "" {
		decision := p.messageAuthorizer(ctx, msg.SenderID, agent)
		if decision != nil && !decision.Allowed {
			p.log.Warn("broker delivery denied at retry/delivery time",
				"agentSlug", agentSlug,
				"projectID", projectID,
				"sender_id", msg.SenderID,
				"denial_code", decision.Code,
				"reason", decision.Reason,
			)
			// Do NOT persist to recipient-visible history.
			return
		}
	}

	// Migration gate (design agent-reincarnate §3.7, Amendment A25 2a.2):
	// while the recipient is mid-`scion reincarnate`, the message is
	// persisted (so it appears in conversation history for the new
	// generation's catch-up) but never dispatched — the old container may
	// already be stopped and the new one may not be listening yet. This
	// check runs BEFORE the #1820 phase gate below: a migrating agent is
	// necessarily non-"running" for most of the migration, and without this
	// ordering the #1820 gate would silently drop the message instead of
	// deferring it. Checked with the same reincarnationInFlight predicate
	// the worker uses (reincarnate_worker.go) — non-terminal states only;
	// once the migration completes or fails, ordinary delivery resumes.
	//
	// O2 (p2a-r1 review, accepted in part): broadcasts are excluded.
	// Broadcast rows are persisted without a conversation (see below,
	// `!msg.Broadcasted` on the conversation-resolution block) by design —
	// they are ephemeral, project-wide fan-out, not addressed 1:1 — so a
	// deferred broadcast could never be found by the new generation's
	// `scion conversation catch-up`. A broadcast to a migrating agent keeps
	// the pre-existing #1820 rejection instead of a silently-unreachable
	// deferred row.
	// Shell execution containers cannot receive messages, even while
	// reincarnating (so nothing is persisted for later redrive; §3.4 S5).
	if isShellAgent(agent) {
		p.log.Warn("Rejecting broker message to execution container",
			"agentSlug", agentSlug, "projectID", projectID)
		if !msg.Broadcasted {
			p.publishDeliveryFailed(ctx, projectID, agentSlug, msg, errors.New(shellAgentNotMessageableError(agent).Message))
		}
		return
	}

	deferred := reincarnationInFlight(agent) && !msg.Broadcasted

	// #1820: admission gate — mirror the phase check applied to direct
	// sends (handleAgentMessage for humans, ExecuteAgentDM for agents).
	// A non-running agent cannot receive terminal input; accepting the
	// message would persist a "dispatched" row that the broker then
	// silently drops. Reject before persistence and tell an agent sender.
	// Runs after reauthorization so a denied sender learns nothing about
	// the recipient's phase. Skipped for a migrating agent — the migration
	// gate above already decided this message is deferred, not dropped.
	if !deferred {
		if phaseErr := p.validateAgentDeliverable(agent); phaseErr != nil {
			p.log.Warn("Rejecting broker message to non-running agent",
				"agentSlug", agentSlug, "projectID", projectID, "phase", agent.Phase)
			p.publishDeliveryFailed(ctx, projectID, agentSlug, msg, errors.New(phaseErr.Message))
			return
		}
		// A held agent (ptone/scion#3433) is refused like a suspended one,
		// for a topic message and a broadcast alike (ptone/scion#6859); a
		// lookup fault refuses. The same predicate as Server.agentHeld.
		held, holdErr := p.store.HasActiveAgentHold(ctx, agent.ID)
		if holdErr != nil || held {
			refusal := heldTargetDMError(agent)
			if holdErr != nil {
				refusal = heldLookupFaultDMError()
			}
			p.log.Warn("Rejecting broker message to held agent",
				"agentSlug", agentSlug, "projectID", projectID, "error", holdErr)
			p.publishDeliveryFailed(ctx, projectID, agentSlug, msg, errors.New(refusal.Message))
			return
		}
	}

	// Persist to message store before delivery attempt (no pending rows).
	// DispatchState reflects the migration gate above: "deferred" for a
	// migrating recipient (never handed to a dispatcher, see below),
	// "dispatched" otherwise (the pre-existing optimistic value; a later
	// dispatch failure below still CASes it to "failed" via MarkMessageFailed).
	initialDispatchState := store.MessageDispatchDispatched
	if deferred {
		initialDispatchState = store.MessageDispatchDeferred
	}
	storeMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     projectID,
		Sender:        msg.Sender,
		SenderID:      msg.SenderID,
		Recipient:     msg.Recipient,
		RecipientID:   msg.RecipientID,
		Msg:           msg.Msg,
		Type:          msg.Type,
		Urgent:        msg.Urgent,
		Broadcasted:   msg.Broadcasted,
		AgentID:       agent.ID,
		DispatchState: initialDispatchState,
		CreatedAt:     time.Now(),
	}
	// Phase 5 dual-write: resolve-or-create conversation for broker-delivered agent messages.
	// Skip broadcasts — they are ephemeral and do not belong to a conversation.
	// convResult is declared here (not inside the block) so Phase 9b(ii)
	// rendering can read it after persistence.
	var convResult *messaging.ConversationResult
	if !msg.Broadcasted {
		if msg.ConversationID != "" {
			storeMsg.ConversationID = msg.ConversationID
			convResult = &messaging.ConversationResult{ConversationID: msg.ConversationID}
		} else if msg.SenderID != "" && agent.ID != "" {
			if senderKind, ok := messages.PrincipalKindFromAddress(msg.Sender); ok {
				var convErr error
				convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, p.store, p.store, p.log, senderKind, msg.SenderID, "agent", agent.ID)
				if convErr != nil {
					messaging.WriteDenialMetrics.Inc("mb.agent.dm")
					p.log.Error("conversation resolution failed, message not persisted", "error", convErr)
					return
				}
			} else if msg.Type != messages.TypeSystem {
				messaging.WriteDenialMetrics.Inc("mb.agent.dm")
				p.log.Error("cannot resolve DM conversation: sender kind undetermined, message not persisted",
					"sender", msg.Sender, "sender_id", msg.SenderID)
				return
			}
		}
		if convResult != nil && storeMsg.ConversationID == "" {
			storeMsg.ConversationID = convResult.ConversationID
		}
		if msg.Channel == "web" && storeMsg.ConversationID == "" {
			messaging.WriteDenialMetrics.Inc("mb.agent.unresolved")
			p.log.Error("native web message conversation could not be resolved, message not persisted",
				"sender", msg.Sender, "sender_id", msg.SenderID, "agent_id", agent.ID)
			return
		}
		// Always log divergence — even when convResult is nil, that is a divergence signal.
		oldRouting := messaging.OldRoutingFromMessage(msg.SenderID, agent.ID, storeMsg.ThreadID)
		convID := ""
		actualRef := ""
		if convResult != nil {
			convID = convResult.ConversationID
			actualRef = convResult.ExternalRef
		}
		match, reason := messaging.ComputeDivergenceMatch(oldRouting, actualRef, convID)
		messaging.LogDivergence(p.log, messaging.DivergenceEntry{
			MessageID:  storeMsg.ID,
			OldRouting: oldRouting,
			NewRouting: messaging.NewRoutingStr(convID),
			Match:      match,
			Reason:     reason,
		})
		// DEF-3: Independent consistency check against prior messages, run
		// off the delivery path with its own deadline.
		messaging.GoConsistencyCheck(messaging.ConsistencyInput{
			Store: p.store, Log: p.log, MessageID: storeMsg.ID, ConversationID: convID,
			ThreadID: storeMsg.ThreadID, SenderID: msg.SenderID, RecipientID: agent.ID,
		}, func(ctx context.Context, in messaging.ConsistencyInput) {
			if consistent := messaging.CheckConversationConsistency(ctx, in.Store, in.MessageID, in.ConversationID, in.ThreadID, in.SenderID, in.RecipientID, in.Log); !consistent {
				in.Log.Warn("DEF-3: conversation consistency mismatch (agent message from broker)",
					"message_id", in.MessageID, "conversation_id", in.ConversationID, "agent_id", in.RecipientID)
			}
		})
	}
	if err := p.store.CreateMessage(ctx, storeMsg); err != nil {
		p.log.Error("Failed to persist broker message to store", "agentSlug", agentSlug, "error", err)
		return
	}
	if p.recordMessageRecipient != nil && storeMsg.ConversationID != "" {
		p.recordMessageRecipient(ctx, storeMsg.ID, agent.ID, "direct")
	}

	// Render the delivery envelope from the persisted message row and
	// conversation result. The broker delivers DeliveryText verbatim.
	msg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:     storeMsg.ID,
		ConvResult:    convResult,
		Msg:           msg,
		CreatedAt:     storeMsg.CreatedAt,
		FirstDelivery: isFirstDeliveryForAgent(ctx, p.store, agent, storeMsg.ID),
	})

	// The hub's message record, written before the gate and the dispatch
	// outcome (see logMessageRecord). It is logged from a copy so the
	// dispatched message is unchanged.
	recordMsg := *msg
	if storeMsg.ConversationID != "" {
		recordMsg.ConversationID = storeMsg.ConversationID
	}
	logMessageRecord(p.messageLog, agent, &recordMsg)

	// Migration gate: the message is persisted above (visible on catch-up)
	// but must not be dispatched while the recipient is mid-migration — the
	// old container may already be gone and the new one may not exist yet.
	if deferred {
		if p.messageLog != nil {
			p.messageLog.Info("broker message deferred: recipient is reincarnating",
				"agent_id", agent.ID, "agent_name", agent.Name, "project_id", agent.ProjectID,
				"message_id", storeMsg.ID, "source", "broker",
				logging.AttrLogKind, logging.LogKindEvent)
		}
		// O2 (p2a-r1 review, accepted in part): tell an agent sender their
		// message was deferred, mirroring publishDeliveryFailed — §3.7's
		// "sender is told" holds on this path too, not just the two
		// synchronous (HTTP) paths.
		p.publishDeliveryDeferred(ctx, agentSlug, msg)
		return
	}

	// The 30s brokerCallbackTimeout is shared with pre-dispatch work above
	// (agent lookup, persistence), so retries get slightly less than 30s.
	if _, err := p.holdOrDispatchMessage(ctx, agent, storeMsg, func() error {
		return dispatchWithBrokerRetry(withDispatchMessageID(ctx, storeMsg.ID), p.deliveryMarker(), nil, dispatcher, agent, msg.Msg, msg.Urgent, msg)
	}); err != nil {
		p.log.Error("Failed to dispatch broker message to agent",
			"agentSlug", agentSlug, "error", err)
		if markErr := markMessageFailed(ctx, p.store, storeMsg.ID, err.Error()); markErr != nil {
			p.log.Error("Failed to mark broker message as failed", "id", storeMsg.ID, "error", markErr)
		}
		p.publishDeliveryFailed(ctx, projectID, agentSlug, msg, err)
		return
	}

	// Log to dedicated message audit log
	if p.messageLog != nil {
		logAttrs := []any{
			"agent_id", agent.ID,
			"agent_name", agent.Name,
			"project_id", agent.ProjectID,
			"source", "broker",
			logging.AttrLogKind, logging.LogKindEvent,
		}
		if storeMsg.ConversationID != "" {
			msg.ConversationID = storeMsg.ConversationID
		}
		logAttrs = append(logAttrs, msg.LogAttrs()...)
		p.messageLog.Info("broker message delivered", logAttrs...)
	}
}

// holdOrDispatchMessage routes a persisted message-broker delivery through
// Server.holdOrDispatch when wired, or invokes dispatchFn directly in tests.
func (p *MessageBrokerProxy) holdOrDispatchMessage(ctx context.Context, agent *store.Agent, storeMsg *store.Message, dispatchFn func() error) (bool, error) {
	if p != nil && p.holdOrDispatch != nil && storeMsg != nil {
		return p.holdOrDispatch(ctx, agent, storeMsg.ID, storeMsg, dispatchFn)
	}
	return false, dispatchFn()
}

// fanOutToProject dispatches a broadcast message to all running agents in a project.
func (p *MessageBrokerProxy) fanOutToProject(ctx context.Context, projectID string, msg *messages.StructuredMessage) {
	result, err := p.store.ListAgents(ctx, store.AgentFilter{
		ProjectID: projectID,
		Phase:     "running",
	}, store.ListOptions{})
	if err != nil {
		p.log.Error("Failed to list agents for project broadcast fan-out",
			"projectID", projectID, "error", err)
		return
	}

	p.log.Debug("Broadcasting to project agents", "project_id", projectID, "count", len(result.Items))

	// R3b: warn when a broadcast carries an agent-prefixed Sender but no
	// SenderID. Without SenderID the self-skip cannot fire and the sender
	// will silently receive its own broadcast. Do not guess from the slug —
	// that is the bug B5/R1 removed. Just make it loud so it is caught in
	// logs rather than silently regressing.
	// The Broadcasted flag is not checked: these functions are only reached
	// from broadcast subscriptions, and omitting the flag is exactly the
	// class of publisher error R3b guards against.
	if strings.HasPrefix(msg.Sender, "agent:") && msg.SenderID == "" {
		p.log.Warn("Broadcast has agent Sender but empty SenderID — self-skip not possible",
			"sender", msg.Sender, "projectID", projectID)
	}

	for _, agent := range result.Items {
		// B5/R1: skip the sender by ID, not by the display-label Sender field.
		// Sender is a display label that may be in UUID form after the B5
		// auth-derivation override; SenderID is the canonical identity.
		if msg.SenderID != "" && msg.SenderID == agent.ID {
			continue
		}
		// Broadcast fan-out silently skips shell execution containers (§3.4 S5).
		if isShellAgent(&agent) {
			continue
		}
		agentMsg := *msg // copy to set per-agent recipient
		agentMsg.Recipient = "agent:" + agent.Slug
		agentMsg.RecipientID = agent.ID
		p.deliverToAgent(ctx, projectID, agent.Slug, &agentMsg)
	}
}

// fanOutGlobal dispatches a global broadcast to all running agents across all projects.
func (p *MessageBrokerProxy) fanOutGlobal(ctx context.Context, msg *messages.StructuredMessage) {
	result, err := p.store.ListAgents(ctx, store.AgentFilter{
		Phase: "running",
	}, store.ListOptions{})
	if err != nil {
		p.log.Error("Failed to list agents for global broadcast fan-out", "error", err)
		return
	}

	p.log.Debug("Global broadcast to all agents", "count", len(result.Items))

	// R3b: same warning as fanOutToProject — see comment there.
	if strings.HasPrefix(msg.Sender, "agent:") && msg.SenderID == "" {
		p.log.Warn("Global broadcast has agent Sender but empty SenderID — self-skip not possible",
			"sender", msg.Sender)
	}

	for _, agent := range result.Items {
		// B5/R1: skip the sender by ID, not by the display-label Sender field.
		if msg.SenderID != "" && msg.SenderID == agent.ID {
			continue
		}
		// Global broadcast fan-out silently skips shell execution containers (§3.4 S5).
		if isShellAgent(&agent) {
			continue
		}
		agentMsg := *msg
		agentMsg.Recipient = "agent:" + agent.Slug
		agentMsg.RecipientID = agent.ID
		p.deliverToAgent(ctx, agent.ProjectID, agent.Slug, &agentMsg)
	}
}

// ListChannels returns the named bus channels when using a FanOutEventBus,
// or nil for single-bus configurations. Used by the message-channels API.
func (p *MessageBrokerProxy) ListChannels() []eventbus.BusChannel {
	if fb, ok := p.bus.(*eventbus.FanOutEventBus); ok {
		return fb.BusChannels()
	}
	return nil
}

// declaredSurface returns the valid declared surface for a registered channel
// (matching by RoutingKey first, then by spoke Name), or "" if none is declared.
// When a spoke owns channel as its RoutingKey, that spoke is authoritative even
// if it has no declared surface — we never fall through to a different spoke's
// Name.
func (p *MessageBrokerProxy) declaredSurface(channel string) string {
	if p == nil || channel == "" {
		return ""
	}
	channels := p.ListChannels()
	for _, ch := range channels {
		if ch.RoutingKey() == channel {
			if ch.Surface != "" && messaging.IsValidSurface(ch.Surface) {
				return ch.Surface
			}
			return ""
		}
	}
	for _, ch := range channels {
		if ch.Surface != "" && ch.Name == channel && messaging.IsValidSurface(ch.Surface) {
			return ch.Surface
		}
	}
	return ""
}

// ChannelToSurface maps channel to a conversation surface, consulting any
// explicitly declared surface on the registered broker plugin before falling
// back to messaging.ChannelToSurface.
func (p *MessageBrokerProxy) ChannelToSurface(channel string, log *slog.Logger) string {
	if s := p.declaredSurface(channel); s != "" {
		return s
	}
	return messaging.ChannelToSurface(channel, log)
}

// ChannelToSurfaceStrict maps channel to a conversation surface without falling
// back to "native" for unknown channels, consulting any explicitly declared
// surface on the registered broker plugin before falling back to
// messaging.ChannelToSurfaceStrict.
func (p *MessageBrokerProxy) ChannelToSurfaceStrict(channel string) (string, error) {
	if s := p.declaredSurface(channel); s != "" {
		return s, nil
	}
	return messaging.ChannelToSurfaceStrict(channel)
}

// channelToSurface resolves a channel name to its conversation surface,
// preferring any surface declared at broker plugin registration.
func (s *Server) channelToSurface(channel string, log *slog.Logger) string {
	if bp := s.GetMessageBrokerProxy(); bp != nil {
		return bp.ChannelToSurface(channel, log)
	}
	return messaging.ChannelToSurface(channel, log)
}

// channelToSurfaceStrict resolves a channel name to its conversation surface
// strictly, preferring any surface declared at broker plugin registration.
func (s *Server) channelToSurfaceStrict(channel string) (string, error) {
	if bp := s.GetMessageBrokerProxy(); bp != nil {
		return bp.ChannelToSurfaceStrict(channel)
	}
	return messaging.ChannelToSurfaceStrict(channel)
}

// recipientSlug extracts the slug from a recipient identity string.
// e.g. "agent:code-reviewer" -> "code-reviewer"
func recipientSlug(recipient string) string {
	for i, c := range recipient {
		if c == ':' {
			return recipient[i+1:]
		}
	}
	return recipient
}

// publishDeliveryFailed publishes a DELIVERY_FAILED notification event when
// a broker message cannot be delivered to an agent. If the sender is an agent,
// the notification is dispatched to the sender so it learns about the failure.
// When deliveryErr is a non-ErrNotFound error, the message includes the actual
// error; otherwise it reports the agent as not found.
func (p *MessageBrokerProxy) publishDeliveryFailed(ctx context.Context, projectID, agentSlug string, msg *messages.StructuredMessage, deliveryErr error) {
	if !strings.HasPrefix(msg.Sender, "agent:") || msg.SenderID == "" {
		return
	}
	// ptone/scion#1838: this notice is a post-dispatch finalization. Callers
	// often hold a dispatch ctx that has already expired (broker timeout) or
	// been cancelled, so detach from it with a bounded timeout rather than
	// silently dropping the sender's DELIVERY_FAILED. The notice dispatches
	// through the runtime broker, so it gets deliveryNoticeTimeout rather
	// than the 5s row-CAS budget.
	ctx, cancel := detachedContext(ctx, deliveryNoticeTimeout)
	defer cancel()
	senderAgent, err := p.store.GetAgent(ctx, msg.SenderID)
	if err != nil {
		p.log.Warn("Could not resolve sender agent for DELIVERY_FAILED notification",
			"senderID", msg.SenderID, "error", err)
		return
	}
	// A held sender gets no notice (ptone/scion#7145).
	if heldNoticeWithheld(ctx, p.store, noticeLogger(p.messageLog, p.log), senderAgent, heldNoticeDeliveryFailed) {
		return
	}

	var failMsg string
	if deliveryErr != nil && !errors.Is(deliveryErr, store.ErrNotFound) {
		// ptone/scion#1841: deliveryErr can carry a raw broker response
		// body; sanitize here so every DELIVERY_FAILED notice is covered
		// whichever path produced it.
		failMsg = fmt.Sprintf("Message delivery failed to agent %q: %s", agentSlug, sanitizeFailureReason(deliveryErr.Error()))
	} else {
		failMsg = fmt.Sprintf("Message delivery failed: agent %q not found in project", agentSlug)
	}
	structuredMsg := newDeliveryNotice(msg.Sender, senderAgent.ID, failMsg, "DELIVERY_FAILED", messages.SystemCategoryDeliveryFailed)

	dispatcher := p.getDispatcher()
	if dispatcher == nil {
		return
	}
	if err := dispatchMarkedAgentMessage(ctx, p.deliveryMarker(), p.messageLog, nil, dispatcher, senderAgent, failMsg, false, structuredMsg); err != nil {
		p.log.Warn("Failed to dispatch DELIVERY_FAILED notification",
			"senderID", msg.SenderID, "error", err)
	}
}

// newDeliveryNotice builds the system notice sent to an agent sender about the
// fate of its message (DELIVERY_FAILED, DELIVERY_DEFERRED,
// DELIVERY_UNCONFIRMED). It goes through messages.NewSystemMessage so every
// notice carries Version and an RFC3339 UTC Timestamp (ptone/scion#2100); new
// notice sites should use it rather than a StructuredMessage literal so they
// cannot drift.
func newDeliveryNotice(recipient, recipientID, text, status, category string) *messages.StructuredMessage {
	notice := messages.NewSystemMessage("system", recipient, text, category)
	notice.RecipientID = recipientID
	notice.Status = status
	return notice
}

// publishDeliveryUnconfirmed tells an agent sender that delivery to agentSlug
// could not be confirmed — either because a pending row expired past
// stuckMessageExpireTTL (ptone/scion#7405, e.g. AC-3 or an interrupted
// dispatch) or because a background auto-wake dispatch timed out or was
// cancelled with an unknown outcome. Because delivery may have occurred, the
// sender should check before resending rather than blindly duplicating the
// message.
func (p *MessageBrokerProxy) publishDeliveryUnconfirmed(ctx context.Context, agentSlug string, msg *messages.StructuredMessage) {
	if !strings.HasPrefix(msg.Sender, "agent:") || msg.SenderID == "" {
		return
	}
	ctx, cancel := detachedContext(ctx, deliveryNoticeTimeout)
	defer cancel()
	senderAgent, err := p.store.GetAgent(ctx, msg.SenderID)
	if err != nil {
		p.log.Warn("Could not resolve sender agent for DELIVERY_UNCONFIRMED notification",
			"senderID", msg.SenderID, "error", err)
		return
	}
	if heldNoticeWithheld(ctx, p.store, noticeLogger(p.messageLog, p.log), senderAgent, heldNoticeDeliveryUnconfirmed) {
		return
	}

	unconfirmedMsg := fmt.Sprintf("Message delivery to agent %q is unconfirmed: it may have been delivered; check before resending", agentSlug)
	structuredMsg := newDeliveryNotice(msg.Sender, senderAgent.ID, unconfirmedMsg, "DELIVERY_UNCONFIRMED", messages.SystemCategoryDeliveryUnconfirmed)

	dispatcher := p.getDispatcher()
	if dispatcher == nil {
		return
	}
	if err := dispatchMarkedAgentMessage(ctx, p.deliveryMarker(), p.messageLog, nil, dispatcher, senderAgent, unconfirmedMsg, false, structuredMsg); err != nil {
		p.log.Warn("Failed to dispatch DELIVERY_UNCONFIRMED notification",
			"senderID", msg.SenderID, "error", err)
	}
}

// publishDeliveryDeferred tells an agent sender that their message to
// agentSlug was deferred by the migration gate (design agent-reincarnate
// §3.7, O2 p2a-r1 review): the recipient is mid-`scion reincarnate`, so the
// message was persisted for catch-up but not dispatched. Mirrors
// publishDeliveryFailed structurally, with a distinct status so a sender
// cannot mistake this for a failure — the message is saved, not dropped.
// No-op for non-agent senders and for a nil dispatcher, same as
// publishDeliveryFailed; a sender that cannot be notified this way still
// has the persisted row available on its own next catch-up.
func (p *MessageBrokerProxy) publishDeliveryDeferred(ctx context.Context, agentSlug string, msg *messages.StructuredMessage) {
	if !strings.HasPrefix(msg.Sender, "agent:") || msg.SenderID == "" {
		return
	}
	senderAgent, err := p.store.GetAgent(ctx, msg.SenderID)
	if err != nil {
		p.log.Warn("Could not resolve sender agent for DELIVERY_DEFERRED notification",
			"senderID", msg.SenderID, "error", err)
		return
	}
	// A held sender gets no notice (ptone/scion#7145).
	if heldNoticeWithheld(ctx, p.store, noticeLogger(p.messageLog, p.log), senderAgent, heldNoticeDeliveryDeferred) {
		return
	}

	deferredMsg := fmt.Sprintf("agent %q is reincarnating; message saved to history and will be seen on catch-up", agentSlug)
	structuredMsg := newDeliveryNotice(msg.Sender, senderAgent.ID, deferredMsg, "DELIVERY_DEFERRED", messages.SystemCategoryDeliveryDeferred)

	dispatcher := p.getDispatcher()
	if dispatcher == nil {
		return
	}
	if err := dispatchMarkedAgentMessage(ctx, p.deliveryMarker(), p.messageLog, nil, dispatcher, senderAgent, deferredMsg, false, structuredMsg); err != nil {
		p.log.Warn("Failed to dispatch DELIVERY_DEFERRED notification",
			"senderID", msg.SenderID, "error", err)
	}
}

// SetIdleSuspendGate sets the callback reporting whether the idle-suspend
// delivery gate is active (lifecycle.idle_suspend enabled; active claims on
// target rows are always honoured regardless of auto_suspend_idle).
func (p *MessageBrokerProxy) SetIdleSuspendGate(fn func() bool) {
	p.mu.Lock()
	p.idleSuspendGate = fn
	p.mu.Unlock()
}

func (p *MessageBrokerProxy) idleSuspendGateActive() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	fn := p.idleSuspendGate
	p.mu.Unlock()
	return fn != nil && fn()
}

func (p *MessageBrokerProxy) deliveryMarker() agentDeliveryMarker {
	return gatedDeliveryMarker{store: p.store, gate: p.idleSuspendGateActive}
}

func (p *MessageBrokerProxy) validateAgentDeliverable(agent *store.Agent) *AgentDMError {
	return validateAgentDeliverable(agent)
}

// containsSuffix checks if a dot-separated subject string ends with the given suffix.
func containsSuffix(subject, suffix string) bool {
	return len(subject) >= len(suffix) && subject[len(subject)-len(suffix):] == suffix
}
