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
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventstreams"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// EventPublisher defines the interface for publishing Hub events.
// Implementations fan out events to subscribers by subject pattern.
type EventPublisher interface {
	PublishAgentStatus(ctx context.Context, agent *store.Agent)
	PublishAgentCreated(ctx context.Context, agent *store.Agent)
	// PublishAgentRestored publishes agent.created for a restored
	// (un-soft-deleted) agent, marked with RestoredAt (ptone/scion#2951).
	// It is a second created publisher: a wrapper or recorder that
	// intercepts PublishAgentCreated must wrap this method too.
	PublishAgentRestored(ctx context.Context, agent *store.Agent, restoredAt time.Time)
	PublishAgentDeleted(ctx context.Context, agentID, projectID string)
	PublishProjectCreated(ctx context.Context, project *store.Project)
	PublishProjectUpdated(ctx context.Context, project *store.Project)
	PublishProjectDeleted(ctx context.Context, projectID string)
	PublishBrokerConnected(ctx context.Context, brokerID, brokerName string, projectIDs []string)
	PublishBrokerDisconnected(ctx context.Context, brokerID string, projectIDs []string)
	PublishBrokerStatus(ctx context.Context, brokerID, status string)
	// PublishNotification emits a notification addressed to one user on
	// user.<subscriberID>.notification. A notification with no SubscriberID
	// is dropped.
	PublishNotification(ctx context.Context, notif *store.Notification)
	// PublishUserNotification emits a non-chat notification addressed to one
	// user (for example SCHEDULE_BLOCKED) on user.<subscriberID>.notification
	// and nowhere else. A notification with no SubscriberID is dropped.
	PublishUserNotification(ctx context.Context, notif *store.Notification)
	// PublishUserMessage publishes a stored message. opts add to the
	// payload of its chat subjects only (see ChatEventOption).
	PublishUserMessage(ctx context.Context, msg *store.Message, attachments []AttachmentRef, artifactRefs []artifacts.MessageRef, opts ...ChatEventOption)
	PublishAgentPorts(ctx context.Context, agent *store.Agent)
	PublishAllowListChanged(ctx context.Context, action string, email string)
	// PublishInviteChanged emits admin.invite.changed carrying only the
	// invite id and the action. No part of the invite code is included; the
	// admin UI reads the code prefix from the invite row.
	PublishInviteChanged(ctx context.Context, action string, inviteID string)
	// PublishDispatchDone emits a slim completion event on
	// broker.dispatch.<dispatchID>.done so the originator's subscription wakes
	// and reads the result from the dispatch row (design §6.3).
	PublishDispatchDone(ctx context.Context, dispatchID string)
	// PublishChatTopicEvent publishes a topic lifecycle event (created, updated,
	// deleted) on project.<projectID>.chat.topic so SSE subscribers can
	// update the space rail in real time.
	PublishChatTopicEvent(ctx context.Context, projectID string, action string, topic WebChatTopic)
	// PublishChatThreadGroupEvent publishes a thread group lifecycle event
	// (created, updated, deleted) on project.<projectID>.chat.thread_group so
	// SSE subscribers can update the space rail in real time (ptone/scion#4424).
	PublishChatThreadGroupEvent(ctx context.Context, projectID string, action string, group ThreadGroupResponse)
	// PublishChatParticipantEvent publishes a group conversation participant
	// change event (added, removed, left) on project.<projectID>.chat.participant
	// so open clients can refresh participant state in real time.
	PublishChatParticipantEvent(ctx context.Context, projectID string, evt ChatParticipantEvent)
	// PublishChatReadStateEvent publishes a read-watermark advance to the other
	// participants of a DM on user.<peerID>.chat.read-state so the sender can
	// render "seen" without polling.
	PublishChatReadStateEvent(ctx context.Context, conversationKey, userID, messageID string)
	// PublishChatOwnReadStateEvent publishes a watermark change to the
	// caller's OWN other sessions on user.<userID>.chat.read-state — the same
	// event and subject convention as PublishChatReadStateEvent, just
	// addressed to the reader instead of a DM peer. Used ONLY by "mark
	// unread" so a user's other open tabs learn their own conversation went
	// unread; it always sets the event's Unread field, which the client uses
	// as the sole discriminator for "this is a mark-unread notification",
	// distinct from a userId match alone. Unlike PublishChatReadStateEvent it fires for
	// topic keys too: a self-notification has no "no peer, so no audience"
	// case to exclude.
	PublishChatOwnReadStateEvent(ctx context.Context, conversationKey, userID, messageID string)
	// PublishChatOwnStateChanged tells the caller's own sessions, on
	// user.<userID>.chat.read-state, that their read watermark advanced
	// (messageID set) or that they muted or unmuted the conversation
	// (muted set), so unread counts can refresh. The event's Unread field
	// is always false.
	PublishChatOwnStateChanged(ctx context.Context, conversationKey, userID, messageID string, muted *bool)
	// PublishChatMemberMessage publishes a thread message to each user in
	// userIDs on user.<id>.chat.message. Callers pass only current members
	// of the thread's conversation who can read its project; see
	// fanOutThreadMessageToMembers.
	PublishChatMemberMessage(ctx context.Context, msg *store.Message, attachments []AttachmentRef, artifactRefs []artifacts.MessageRef, userIDs []string, opts ...ChatEventOption)
	// PublishChatMessageEdited publishes a message-edited event so SSE
	// subscribers can update the message content in real time.
	PublishChatMessageEdited(ctx context.Context, projectID, conversationKey string, evt ChatMessageEditedEvent)
	// PublishChatMessageDeleted publishes a message-deleted event so SSE
	// subscribers can show the "[deleted]" placeholder in real time.
	PublishChatMessageDeleted(ctx context.Context, projectID, conversationKey string, evt ChatMessageDeletedEvent)
	// PublishChatMessageReactions publishes a message-reactions event so SSE
	// subscribers update reaction chips in real time (ptone/scion#1039, design §3.5).
	PublishChatMessageReactions(ctx context.Context, projectID, conversationKey string, evt ChatMessageReactionsEvent)
	// PublishDMPromotedEvent publishes a DM-promoted event to each user
	// participant of the DM on user.<id>.chat.dm.promoted so the client
	// can close the DM view and navigate to the new thread.
	PublishDMPromotedEvent(ctx context.Context, dmKey string, topic WebChatTopic)
	// PublishChatDMLifecycleEvent publishes a DM lifecycle event (deleted,
	// archived, unarchived) to each user participant on
	// user.<id>.chat.dm.lifecycle.
	PublishChatDMLifecycleEvent(ctx context.Context, dmKey, action, conversationID string)
	// PublishChatScheduledEvent publishes a change to one of a user's
	// scheduled chat messages on user.<id>.chat.scheduled. Only the
	// sender is ever told about a scheduled message.
	PublishChatScheduledEvent(ctx context.Context, userID string, evt ChatScheduledEvent)
	// PublishChatStarsChanged tells the user's own sessions, on
	// user.<id>.chat.stars, that their starred messages changed. The
	// payload is a content-free invalidation ({"action":"changed"}):
	// clients refetch current state. Only the owner is ever told.
	PublishChatStarsChanged(ctx context.Context, userID string)
	// PublishVoiceMemoryChanged publishes a content-free invalidation on
	// user.<userID>.voice.memory whenever the owner's voice memory entries or
	// pause state change (ptone/scion#12551). Only the owner is ever told.
	PublishVoiceMemoryChanged(ctx context.Context, userID string, memoryVersion int64, reason string)
	// PublishUserInboxHint publishes a content-free invalidation hint on
	// user.<userID>.inbox when an inbox category changes. Only the owner is
	// ever told.
	PublishUserInboxHint(ctx context.Context, userID string, hint InboxHint)
	// PublishChatSendProgress publishes a transient auto-resume progress
	// update ("resuming" or "sending") to the sending user only, on
	// user.<id>.send-progress.
	PublishChatSendProgress(ctx context.Context, userID string, evt ChatSendProgressEvent)
	// Subscribe returns a channel that receives events matching the given
	// subject patterns, along with an unsubscribe function. Patterns use
	// NATS-style wildcards: '*' matches a single token, '>' matches the
	// remainder. The returned channel is buffered; implementations drop
	// events on a full buffer (backpressure) and never evict or close the
	// channel because of a full buffer — it is closed only when Close() is
	// called on the publisher. Long-lived internal background workers
	// (NotificationDispatcher, LifecycleHookEvaluator, MessageBrokerProxy,
	// trigger dispatch, webhook cache invalidation, operational settings,
	// conduit receivers) MUST use Subscribe so transient stalls drop events
	// rather than permanently shutting down the worker.
	//
	// Request-scoped streaming handlers (SSE endpoints whose clients
	// reconnect and resync on EOF) may opt into stalled-subscriber eviction
	// via EvictableEventPublisher.SubscribeEvictable (see subscribeEvictable).
	Subscribe(patterns ...string) (<-chan Event, func())
	PublishRaw(subject string, data interface{})
	Close()
}

// EvictableEventPublisher is an optional interface implemented by
// EventPublisher backends that support evicting stalled request-scoped
// subscribers (such as ChannelEventPublisher).
//
// Callers should prefer subscribeEvictable, which uses SubscribeEvictable when
// supported and falls back to drop-only Subscribe otherwise.
type EvictableEventPublisher interface {
	// SubscribeEvictable registers a subscription that may be evicted (removed
	// and its channel closed) if its buffer remains full past the publisher's
	// backpressure thresholds. Only request-scoped stream handlers whose
	// clients reconnect and resync should opt in.
	//
	// wasEvicted reports whether ch was closed due to stalled-subscriber
	// eviction (as opposed to publisher shutdown). It is safe to call after
	// observing !ok on ch.
	SubscribeEvictable(patterns ...string) (ch <-chan Event, wasEvicted func() bool, unsubscribe func())
}

// subscribeEvictable subscribes with stalled-subscriber eviction enabled when
// ep implements EvictableEventPublisher, and falls back to drop-only Subscribe
// (with wasEvicted returning false) otherwise.
func subscribeEvictable(ep EventPublisher, patterns ...string) (<-chan Event, func() bool, func()) {
	if ev, ok := ep.(EvictableEventPublisher); ok {
		return ev.SubscribeEvictable(patterns...)
	}
	ch, unsub := ep.Subscribe(patterns...)
	return ch, func() bool { return false }, unsub
}

// noopEventPublisher is a zero-value EventPublisher where all methods are no-ops.
// The Server initializes events to this so handlers never need nil checks.
type noopEventPublisher struct{}

func (noopEventPublisher) PublishAgentStatus(_ context.Context, _ *store.Agent)                {}
func (noopEventPublisher) PublishAgentCreated(_ context.Context, _ *store.Agent)               {}
func (noopEventPublisher) PublishAgentRestored(_ context.Context, _ *store.Agent, _ time.Time) {}
func (noopEventPublisher) PublishAgentDeleted(_ context.Context, _, _ string)                  {}
func (noopEventPublisher) PublishProjectCreated(_ context.Context, _ *store.Project)           {}
func (noopEventPublisher) PublishProjectUpdated(_ context.Context, _ *store.Project)           {}
func (noopEventPublisher) PublishProjectDeleted(_ context.Context, _ string)                   {}
func (noopEventPublisher) PublishBrokerConnected(_ context.Context, _, _ string, _ []string)   {}
func (noopEventPublisher) PublishBrokerDisconnected(_ context.Context, _ string, _ []string)   {}
func (noopEventPublisher) PublishBrokerStatus(_ context.Context, _, _ string)                  {}
func (noopEventPublisher) PublishNotification(_ context.Context, _ *store.Notification)        {}
func (noopEventPublisher) PublishUserNotification(_ context.Context, _ *store.Notification)    {}
func (noopEventPublisher) PublishUserMessage(_ context.Context, _ *store.Message, _ []AttachmentRef, _ []artifacts.MessageRef, _ ...ChatEventOption) {
}
func (noopEventPublisher) PublishAgentPorts(_ context.Context, _ *store.Agent)    {}
func (noopEventPublisher) PublishAllowListChanged(_ context.Context, _, _ string) {}
func (noopEventPublisher) PublishInviteChanged(_ context.Context, _, _ string)    {}
func (noopEventPublisher) PublishDispatchDone(_ context.Context, _ string)        {}
func (noopEventPublisher) PublishChatTopicEvent(_ context.Context, _ string, _ string, _ WebChatTopic) {
}
func (noopEventPublisher) PublishChatParticipantEvent(_ context.Context, _ string, _ ChatParticipantEvent) {
}
func (noopEventPublisher) PublishChatReadStateEvent(_ context.Context, _, _, _ string)    {}
func (noopEventPublisher) PublishChatOwnReadStateEvent(_ context.Context, _, _, _ string) {}
func (noopEventPublisher) PublishChatOwnStateChanged(_ context.Context, _, _, _ string, _ *bool) {
}
func (noopEventPublisher) PublishChatMemberMessage(_ context.Context, _ *store.Message, _ []AttachmentRef, _ []artifacts.MessageRef, _ []string, _ ...ChatEventOption) {
}
func (noopEventPublisher) PublishChatMessageEdited(_ context.Context, _ string, _ string, _ ChatMessageEditedEvent) {
}
func (noopEventPublisher) PublishChatMessageDeleted(_ context.Context, _ string, _ string, _ ChatMessageDeletedEvent) {
}
func (noopEventPublisher) PublishChatMessageReactions(_ context.Context, _ string, _ string, _ ChatMessageReactionsEvent) {
}
func (noopEventPublisher) PublishDMPromotedEvent(_ context.Context, _ string, _ WebChatTopic) {}
func (noopEventPublisher) PublishChatDMLifecycleEvent(_ context.Context, _, _, _ string)      {}
func (noopEventPublisher) PublishRaw(_ string, _ interface{})                                 {}
func (noopEventPublisher) Close()                                                             {}

func (noopEventPublisher) PublishChatScheduledEvent(_ context.Context, _ string, _ ChatScheduledEvent) {
}
func (noopEventPublisher) PublishChatStarsChanged(_ context.Context, _ string) {}
func (noopEventPublisher) PublishVoiceMemoryChanged(_ context.Context, _ string, _ int64, _ string) {
}
func (noopEventPublisher) PublishUserInboxHint(_ context.Context, _ string, _ InboxHint) {}
func (noopEventPublisher) PublishChatSendProgress(_ context.Context, _ string, _ ChatSendProgressEvent) {
}

// Subscribe on the no-op publisher returns a nil channel (which blocks forever
// on receive) and a no-op unsubscribe. Callers that need real subscriptions
// must wire a ChannelEventPublisher or PostgresEventPublisher.
func (noopEventPublisher) Subscribe(_ ...string) (<-chan Event, func()) {
	return nil, func() {}
}

// Event is a published event with a subject and JSON-encoded data.
type Event struct {
	Subject string
	Data    []byte
}

// AgentDetail provides freeform context about the current activity in SSE events.
type AgentDetail struct {
	ToolName string `json:"toolName,omitempty"`
	// Message has no omitempty (ptone/scion#4415): an explicit "" tells the
	// web's delta merge that the status message was cleared, the same way
	// Deletion (null) and ProvisionedOnly (false) clear merged values.
	Message     string `json:"message"`
	TaskSummary string `json:"taskSummary,omitempty"`

	// Limits tracking — included so the frontend can update counters in real-time.
	CurrentTurns      int    `json:"currentTurns,omitempty"`
	CurrentModelCalls int    `json:"currentModelCalls,omitempty"`
	StartedAt         string `json:"startedAt,omitempty"`
}

// AgentStatusEvent is published when an agent's status changes.
type AgentStatusEvent struct {
	AgentID           string             `json:"agentId"`
	ProjectID         string             `json:"projectId"`
	Phase             string             `json:"phase,omitempty"`
	Activity          string             `json:"activity"`      // always sent, so a cleared Activity reaches the web as ""
	SuspendReason     string             `json:"suspendReason"` // always sent, so a resume clears a reason the web merged earlier (see state.SuspendReason)
	Detail            *AgentDetail       `json:"detail"`        // always sent, so a cleared Message reaches the web as "" (ptone/scion#4415)
	ContainerStatus   string             `json:"containerStatus,omitempty"`
	LastActivityEvent string             `json:"lastActivityEvent,omitempty"`
	Launch            *store.AgentLaunch `json:"launch,omitempty"` // design §3.2; a snapshot taken at publish time
	// Deletion is the delete view (design ptone/scion#2483 §2.2), a
	// snapshot taken at publish time. Always present on the wire: an
	// explicit null when no delete is active or failed, so the web's delta
	// merge clears it. It is always the generic view, without code, error
	// or claim (ptone/scion#3122; see PublishAgentStatus).
	Deletion *store.DeletionInfo `json:"deletion"`
	// ProvisionedOnly is the computed provisionedOnly view (ptone/scion#2929).
	// No omitempty: false must reach the web to clear a merged true.
	ProvisionedOnly bool `json:"provisionedOnly"`
	// Harness, HarnessVendor and ModelSize are the agent list's badge fields,
	// with the same names and values (see agentEventBadges).
	// Harness and HarnessVendor are omitempty: the harness cannot change after
	// create, and an event cannot resolve the harness of an older agent that
	// names its harness only through a harness-config reference, so an omitted
	// key keeps the value merged from a list fetch.
	// ModelSize has no omitempty: a model PATCH or a reincarnation can
	// change or clear it, and it is always known from the record, so ""
	// must reach the web to clear a merged size.
	Harness       string `json:"harness,omitempty"`
	HarnessVendor string `json:"harnessVendor,omitempty"`
	ModelSize     string `json:"modelSize"`
	// Forced is true when this status event records a forced manual suspend
	// that overrode an active never-suspend policy.
	Forced bool `json:"forced,omitempty"`
	// SuppressIdleSuspendStopped is true when this status event records an
	// intermediate stopped phase during a Hub-initiated idle auto-suspend of an
	// agent whose pre-stop activity was completed or idle. NotificationDispatcher
	// skips STOPPED notifications for such events while SSE and lifecycle hooks
	// still observe the phase transition.
	SuppressIdleSuspendStopped bool `json:"suppressIdleSuspendStopped,omitempty"`
}

// AgentCreatedEvent is published when an agent is created.
// Unlike status deltas this carries the full agent snapshot so that
// subscribers can render a complete row without an extra REST fetch.
type AgentCreatedEvent struct {
	AgentID         string   `json:"agentId"`
	ProjectID       string   `json:"projectId"`
	ProjectSlug     string   `json:"projectSlug,omitempty"`
	Name            string   `json:"name"`
	Slug            string   `json:"slug"`
	Template        string   `json:"template,omitempty"`
	Phase           string   `json:"phase,omitempty"`
	Activity        string   `json:"activity,omitempty"`
	ContainerStatus string   `json:"containerStatus,omitempty"`
	Image           string   `json:"image,omitempty"`
	Runtime         string   `json:"runtime,omitempty"`
	RuntimeBrokerID string   `json:"runtimeBrokerId,omitempty"`
	CreatedBy       string   `json:"createdBy,omitempty"`
	TaskSummary     string   `json:"taskSummary,omitempty"`
	Created         string   `json:"created,omitempty"`
	Ancestry        []string `json:"ancestry,omitempty"`
	// Launch is the async-launch view (design §3.2), nil when the agent has
	// no launch (e.g. a synchronous create, or before any dispatch path
	// starts one).
	Launch *store.AgentLaunch `json:"launch,omitempty"`
	// RestoredAt is set only when the event announces a restore of a
	// soft-deleted agent (same ID). Clients that tombstoned the ID on
	// deleted may bring it back only on a created that carries it; an
	// unmarked created for a tombstoned ID is stale (ptone/scion#2951).
	RestoredAt string `json:"restoredAt,omitempty"`
	// ProvisionedOnly mirrors the agent's computed provisionedOnly view
	// (ptone/scion#2929), so a browser shows a provision-only create as
	// "provisioned, not started" without a refetch. No omitempty, as on
	// the status event: a false must clear a value merged onto an existing row.
	ProvisionedOnly bool `json:"provisionedOnly"`
	// Harness, HarnessVendor and ModelSize are the agent list's badge fields,
	// so a new row shows its badges without a refetch (see agentEventBadges).
	Harness       string `json:"harness,omitempty"`
	HarnessVendor string `json:"harnessVendor,omitempty"`
	ModelSize     string `json:"modelSize,omitempty"`
}

// agentEventBadges returns the harness identifier, harness vendor, and model
// size an agent event carries. Events are built from the agent record alone,
// with no store access, so the harness comes from storedAgentHarness: an agent
// created before the harness was stamped, naming its harness only through a
// harness-config reference, gets no harness or vendor here (the keys are
// omitted, so merged values from a list fetch are kept).
func agentEventBadges(agent *store.Agent) (harnessName, vendor, size string) {
	h := storedAgentHarness(agent)
	return h, harness.Vendor(h), effectiveAgentModelSize(agent, h)
}

// AgentDeletedEvent is published when an agent is deleted.
type AgentDeletedEvent struct {
	AgentID   string `json:"agentId"`
	ProjectID string `json:"projectId"`
}

// AgentPortsEvent is published when an agent's exposed ports change.
type AgentPortsEvent struct {
	AgentID   string              `json:"agentId"`
	ProjectID string              `json:"projectId"`
	Ports     []store.ExposedPort `json:"ports"`
}

// ProjectCreatedEvent is published when a project is created.
type ProjectCreatedEvent struct {
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Slug      string `json:"slug"`
}

// ProjectUpdatedEvent is published when a project is updated.
type ProjectUpdatedEvent struct {
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
}

// ProjectDeletedEvent is published when a project is deleted.
type ProjectDeletedEvent struct {
	ProjectID string `json:"projectId"`
}

// BrokerProjectEvent is published when a broker connects or disconnects,
// with one event per project the broker serves.
type BrokerProjectEvent struct {
	BrokerID   string `json:"brokerId"`
	BrokerName string `json:"brokerName,omitempty"`
	ProjectID  string `json:"projectId"`
	Status     string `json:"status"` // "online" or "offline"
}

// BrokerStatusEvent is published for general broker status changes.
type BrokerStatusEvent struct {
	BrokerID string `json:"brokerId"`
	Status   string `json:"status"`
}

// UserMessageEvent is published when a message involving a human user is
// persisted — either an agent→user reply or a user→agent instruction.
type UserMessageEvent struct {
	ID          string `json:"id"`
	ProjectID   string `json:"projectId"`
	Sender      string `json:"sender"`
	SenderID    string `json:"senderId"`
	Recipient   string `json:"recipient"`
	RecipientID string `json:"recipientId"`
	Msg         string `json:"msg"`
	Type        string `json:"type"`
	Urgent      bool   `json:"urgent,omitempty"`
	Broadcasted bool   `json:"broadcasted,omitempty"`
	AgentID     string `json:"agentId"`
	CreatedAt   string `json:"createdAt"`
	Channel     string `json:"channel,omitempty"`
	ThreadID    string `json:"threadId,omitempty"`
	GroupID     string `json:"groupId,omitempty"`
	// ConversationID mirrors the stored message (and the REST message
	// JSON). The agent messages stream filters on it when the conversation
	// setting is on.
	ConversationID string `json:"conversationId,omitempty"`
	// ReplyToMessageID is the validated parent message ID (UUID) when this
	// message replies to a specific message in the same conversation.
	ReplyToMessageID string `json:"replyToMessageId,omitempty"`
	// Cursor is the per-conversation eventfeed cursor for this message
	// (v1.<conversationID>.<seq>), populated when ConversationID and
	// ConversationSeq are known at publish time so best-effort inbox
	// stream consumers can reconcile via conversation watch/read.
	Cursor        string          `json:"cursor,omitempty"`
	Read          bool            `json:"read"`
	DispatchState string          `json:"dispatchState,omitempty"`
	Attachments   []AttachmentRef `json:"attachments,omitempty"`

	// DispatchFailureReason and DispatchFailureCode carry the same failure
	// detail as chatMessageResponse (nc-delivery-unreachable review R2), so
	// live SSE viewers — including the sending tab, when the SSE echo
	// resolves before the HTTP response — see "Agent unreachable" instead of
	// a bare "Failed". Populated only for a failed row whose reason was
	// already known at publish time (see PublishUserMessage); the
	// synchronous dispatch_error branch publishes before that reason is set,
	// which is pre-existing ordering, unchanged here.
	DispatchFailureReason string `json:"dispatchFailureReason,omitempty"`
	DispatchFailureCode   string `json:"dispatchFailureCode,omitempty"`

	// Metadata carries the message's artifact references
	// (metadata.artifacts, ptone/scion#3758) on the chat subjects only;
	// see withChatArtifactRefs.
	Metadata *UserMessageEventMetadata `json:"metadata,omitempty"`

	// Decisions and DecisionIntro are set on a decision-prompt row, and
	// DecisionResponse on a decision-response row, on the chat subjects only
	// (design choices v4, 4.4); see withChatDecisionPayload. Only the
	// handlers of the web.decisions experiment set them.
	Decisions        []DecisionView        `json:"decisions,omitempty"`
	DecisionIntro    string                `json:"decisionIntro,omitempty"`
	DecisionResponse *DecisionResponseView `json:"decisionResponse,omitempty"`
	// AnswerMode is set with Decisions, and DecisionResponseSet on the
	// response row of a set submit (design choices v5, 5.1 and 5.2).
	AnswerMode          string                   `json:"answerMode,omitempty"`
	DecisionResponseSet *DecisionResponseSetView `json:"decisionResponseSet,omitempty"`
}

// UserMessageEventMetadata is the message metadata a live chat event
// carries.
type UserMessageEventMetadata struct {
	// Artifacts is the canonical reference list recorded for the message
	// (artifacts.EncodeMessageRefs): artifact ids and pinned versions only,
	// never a title, version or owner. Clients resolve what they may see
	// of each through chat history, under their own credential.
	Artifacts string `json:"artifacts,omitempty"`
}

// NotificationCreatedEvent is published when a user notification is created.
type NotificationCreatedEvent struct {
	ID        string `json:"id"`
	AgentID   string `json:"agentId"`
	ProjectID string `json:"projectId"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	CreatedAt string `json:"createdAt"`
}

// UserNotificationEvent is the payload for a notification addressed to a
// single user (PublishUserNotification). SubscriberID is the client's second
// gate; the subject already scopes delivery.
//
// Kind, ResourceType, and ResourceID are optional fields on this event and
// are omitted for notifications that do not set them.
type UserNotificationEvent struct {
	NotificationCreatedEvent
	SubscriberID string `json:"subscriberId"`
	Kind         string `json:"kind,omitempty"`
	ResourceType string `json:"resourceType,omitempty"`
	ResourceID   string `json:"resourceId,omitempty"`
	// Excerpt is the notification's text from another principal
	// (store.Notification.Excerpt), on this event only for the same
	// reason; empty and omitted for every kind but review summaries/mentions.
	Excerpt string `json:"excerpt,omitempty"`
	// VersionSeq and CommentIndex are optional deep-link coordinates for
	// artifact review mention notifications.
	VersionSeq   *int `json:"versionSeq,omitempty"`
	CommentIndex *int `json:"commentIndex,omitempty"`
	// Acknowledged is true when an in-place hub notice transitions to
	// acknowledged (for example decisions_waiting clearing at N = 0 or
	// updating quietly after Mark read). Omitted when false so existing
	// unacknowledged event payloads stay byte-for-byte identical.
	Acknowledged bool `json:"acknowledged,omitempty"`
}

// AllowListChangedEvent is published when the allow list is modified.
type AllowListChangedEvent struct {
	Action string `json:"action"` // "added", "removed", "bulk_added"
	Email  string `json:"email,omitempty"`
}

// InviteChangedEvent is published when an invite code is created, redeemed,
// revoked, or deleted. It carries identifiers only: no hub event channel
// carries credential material, so no part of the invite code is included.
// Consumers read the code prefix from the invite row.
type InviteChangedEvent struct {
	Action   string `json:"action"` // "created", "redeemed", "revoked", "deleted"
	InviteID string `json:"inviteId"`
}

// DispatchDoneEvent is a slim completion event emitted by the owner when a
// broker_dispatch reaches terminal state (done/failed). The originator
// subscribes to broker.dispatch.<id>.done BEFORE writing intent and reads the
// result from the dispatch row on wake (design §6.3).
type DispatchDoneEvent struct {
	DispatchID string `json:"dispatchId"`
}

// eventBuilder holds the EventPublisher Publish* method implementations shared
// by every publisher backend. Each method marshals a typed event struct and
// hands the (subject, event) pair to sink, which the embedding publisher wires
// to its own delivery mechanism (in-process fan-out for ChannelEventPublisher,
// Postgres NOTIFY for PostgresEventPublisher). Keeping the subject taxonomy in
// one place guarantees both backends publish identical subjects and payloads.
type eventBuilder struct {
	sink func(subject string, event interface{})
	// published counts scion.hub.events.published; the embedding
	// publisher calls it once per event it publishes.
	published eventstreams.PublishCounter
	// inboxHintEnabled, when set, gates user.<userID>.inbox waiting hints
	// emitted by PublishAgentStatus (design §5.2). Stored atomically so
	// SetInboxHintEnabled is race-free with concurrent publishes.
	inboxHintEnabled atomic.Pointer[func() bool]
	// inboxWaitingRecipients, when set, resolves the user IDs that should
	// receive waiting inbox hints for an agent in projectID owned by ownerID
	// (owner plus project members, ptone/scion#9300).
	inboxWaitingRecipients atomic.Pointer[func(ctx context.Context, projectID, ownerID string) []string]
	// conversationResolver, when set, resolves a conversation's kind and
	// native web chat projection key ("dm:..." or topic UUID) from its
	// conversation ID for PublishUserMessage / PublishChatMemberMessage.
	conversationResolver atomic.Pointer[func(ctx context.Context, conversationID string) (kind, chatKey string)]
	// waitingMu guards waitingAgents, which tracks agent IDs whose last
	// published status had activity == waiting_for_input as a fallback when a
	// caller does not supply the pre-transition activity via
	// withPriorAgentActivity. When prior activity is supplied on ctx,
	// PublishAgentStatus uses it directly so leave-waiting hints are stateless
	// and safe across Hub restarts and multi-replica Hubs.
	waitingMu     sync.Mutex
	waitingAgents map[string]struct{}
}

// inboxHintEnabledSetter is implemented by event publishers backed by
// eventBuilder so Server.SetEventPublisher can wire the inbox experiment gate.
type inboxHintEnabledSetter interface {
	SetInboxHintEnabled(fn func() bool)
}

// inboxWaitingRecipientsSetter is implemented by event publishers backed by
// eventBuilder so Server.SetEventPublisher can wire project-member hint fanout.
type inboxWaitingRecipientsSetter interface {
	SetInboxWaitingRecipients(fn func(ctx context.Context, projectID, ownerID string) []string)
}

// conversationResolverSetter is implemented by event publishers backed by
// eventBuilder so Server.SetEventPublisher can wire conversation-based SSE
// subject fan-out and projection keys.
type conversationResolverSetter interface {
	SetConversationResolver(fn func(ctx context.Context, conversationID string) (kind, chatKey string))
}

// SetInboxHintEnabled sets the gate checked by PublishAgentStatus before
// emitting user.<userID>.inbox waiting hints. Passing nil disables hints.
func (p *eventBuilder) SetInboxHintEnabled(fn func() bool) {
	if fn == nil {
		p.inboxHintEnabled.Store(nil)
		return
	}
	p.inboxHintEnabled.Store(&fn)
}

// SetInboxWaitingRecipients sets the resolver used by PublishAgentStatus to
// determine which users receive waiting inbox hints. Passing nil falls back to
// owner-only delivery.
func (p *eventBuilder) SetInboxWaitingRecipients(fn func(ctx context.Context, projectID, ownerID string) []string) {
	if fn == nil {
		p.inboxWaitingRecipients.Store(nil)
		return
	}
	p.inboxWaitingRecipients.Store(&fn)
}

// SetConversationResolver sets the resolver used by PublishUserMessage and
// PublishChatMemberMessage to derive conversation kind and native chat key
// from store.Message.ConversationID.
func (p *eventBuilder) SetConversationResolver(fn func(ctx context.Context, conversationID string) (kind, chatKey string)) {
	if fn == nil {
		p.conversationResolver.Store(nil)
		return
	}
	p.conversationResolver.Store(&fn)
}

func (p *eventBuilder) resolveConversation(ctx context.Context, conversationID string) (kind, chatKey string) {
	if conversationID == "" {
		return "", ""
	}
	fn := p.conversationResolver.Load()
	if fn == nil {
		return "", ""
	}
	return (*fn)(ctx, conversationID)
}

func (p *eventBuilder) shouldEmitInboxHint() bool {
	fn := p.inboxHintEnabled.Load()
	return fn != nil && (*fn)()
}

func (p *eventBuilder) resolveInboxWaitingRecipients(ctx context.Context, projectID, ownerID string) []string {
	if fn := p.inboxWaitingRecipients.Load(); fn != nil {
		return (*fn)(ctx, projectID, ownerID)
	}
	if ownerID == "" {
		return nil
	}
	return []string{ownerID}
}

// trackAgentWaiting records whether agentID is currently waiting_for_input and
// reports whether its previously published status was waiting_for_input.
func (p *eventBuilder) trackAgentWaiting(agentID string, isWaiting bool) bool {
	if agentID == "" {
		return false
	}
	p.waitingMu.Lock()
	defer p.waitingMu.Unlock()
	_, wasWaiting := p.waitingAgents[agentID]
	if isWaiting {
		if p.waitingAgents == nil {
			p.waitingAgents = make(map[string]struct{})
		}
		p.waitingAgents[agentID] = struct{}{}
	} else if wasWaiting {
		delete(p.waitingAgents, agentID)
	}
	return wasWaiting
}

// clearAgentWaiting drops any tracked waiting state for a deleted agent.
func (p *eventBuilder) clearAgentWaiting(agentID string) {
	if agentID == "" {
		return
	}
	p.waitingMu.Lock()
	delete(p.waitingAgents, agentID)
	p.waitingMu.Unlock()
}

// SetPublishMetrics wires the scion.hub.events.published counter
// (ptone/scion#5228). Nil disables it.
func (p *eventBuilder) SetPublishMetrics(rec ssemetrics.Recorder) {
	p.published.SetMetrics(rec)
}

const (
	// DefaultSubscriberBufferSize is the channel buffer capacity for each
	// ChannelEventPublisher subscriber.
	DefaultSubscriberBufferSize = 64
	// DefaultMaxConsecutiveDrops is the number of consecutive dropped events
	// before a stalled subscriber is evicted and its channel closed. At 4x the
	// 64-slot buffer, transient bursts can recover while a truly stalled
	// subscriber under heavy event traffic is evicted promptly.
	DefaultMaxConsecutiveDrops = 256
	// DefaultMaxFullDuration is how long a subscriber's buffer may remain
	// continuously full (receiving drops without draining) before the
	// subscriber is evicted and its channel closed. Matches the 30s SSE
	// heartbeat interval so low-traffic stalled subscribers are still evicted
	// and reconnect to resync.
	DefaultMaxFullDuration = 30 * time.Second
	// DefaultDropLogInterval is the minimum interval between aggregated drop
	// summary log lines for a single subscriber.
	DefaultDropLogInterval = 30 * time.Second
)

// ChannelEventPublisherOption configures a ChannelEventPublisher.
type ChannelEventPublisherOption func(*ChannelEventPublisher)

// WithMaxConsecutiveDrops sets the consecutive dropped-event threshold for
// evicting a stalled subscriber. Non-positive values use DefaultMaxConsecutiveDrops.
func WithMaxConsecutiveDrops(n int) ChannelEventPublisherOption {
	return func(p *ChannelEventPublisher) {
		if n > 0 {
			p.maxConsecutiveDrops = n
		}
	}
}

// WithMaxFullDuration sets how long a subscriber's buffer may stay continuously
// full before eviction. Non-positive values use DefaultMaxFullDuration.
func WithMaxFullDuration(d time.Duration) ChannelEventPublisherOption {
	return func(p *ChannelEventPublisher) {
		if d > 0 {
			p.maxFullDuration = d
		}
	}
}

// WithDropLogInterval sets the minimum interval between aggregated drop log
// summaries per subscriber. Non-positive values use DefaultDropLogInterval.
func WithDropLogInterval(d time.Duration) ChannelEventPublisherOption {
	return func(p *ChannelEventPublisher) {
		if d > 0 {
			p.dropLogInterval = d
		}
	}
}

// channelSubscriber holds the channel and backpressure tracking state for one
// Subscribe registration on ChannelEventPublisher.
type channelSubscriber struct {
	ch       chan Event
	patterns []string

	// evictable opts this subscription into stalled-subscriber eviction.
	// Immutable after construction.
	evictable bool

	// evicted is set to true immediately before closing ch during eviction so
	// stream handlers can distinguish eviction from publisher shutdown.
	evicted atomic.Bool

	// dropping is true when consecutiveDrops > 0, allowing the healthy send
	// fast path to skip dropMu.
	dropping atomic.Bool

	// dropMu guards drop-tracking fields updated under p.mu.RLock (where
	// concurrent publishes may deliver to the same subscriber).
	// Lock ordering: always acquire p.mu before dropMu; never acquire p.mu
	// while holding dropMu.
	dropMu           sync.Mutex
	consecutiveDrops int
	fullSince        time.Time
	pendingLogDrops  int
	lastDropLog      time.Time

	// removed and closed are guarded exclusively by ChannelEventPublisher.mu.
	removed bool
	closed  bool
}

type evictionCandidate struct {
	sub    *channelSubscriber
	reason string
}

type evictionLog struct {
	patterns         []string
	reason           string
	consecutiveDrops int
	fullDuration     time.Duration
}

// ChannelEventPublisher is an in-process event publisher that fans out events
// to Go channel subscribers using NATS-style subject matching.
type ChannelEventPublisher struct {
	eventBuilder
	mu                  sync.RWMutex
	subscribers         map[string][]*channelSubscriber
	closed              bool
	log                 *slog.Logger
	maxConsecutiveDrops int
	maxFullDuration     time.Duration
	dropLogInterval     time.Duration
	nowFn               func() time.Time
}

// logger returns the events subsystem logger, falling back to slog.Default()
// when the field is nil (e.g. in tests that construct ChannelEventPublisher
// directly).
func (p *ChannelEventPublisher) logger() *slog.Logger {
	if p.log != nil {
		return p.log
	}
	return slog.Default()
}

func (p *ChannelEventPublisher) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *ChannelEventPublisher) effectiveMaxConsecutiveDrops() int {
	if p.maxConsecutiveDrops > 0 {
		return p.maxConsecutiveDrops
	}
	return DefaultMaxConsecutiveDrops
}

func (p *ChannelEventPublisher) effectiveMaxFullDuration() time.Duration {
	if p.maxFullDuration > 0 {
		return p.maxFullDuration
	}
	return DefaultMaxFullDuration
}

func (p *ChannelEventPublisher) effectiveDropLogInterval() time.Duration {
	if p.dropLogInterval > 0 {
		return p.dropLogInterval
	}
	return DefaultDropLogInterval
}

// NewChannelEventPublisher creates a new ChannelEventPublisher with default
// subscriber buffer and eviction thresholds.
func NewChannelEventPublisher() *ChannelEventPublisher {
	return NewChannelEventPublisherWithOptions()
}

// NewChannelEventPublisherWithOptions creates a new ChannelEventPublisher with
// the supplied options applied.
func NewChannelEventPublisherWithOptions(opts ...ChannelEventPublisherOption) *ChannelEventPublisher {
	p := &ChannelEventPublisher{
		subscribers:         make(map[string][]*channelSubscriber),
		log:                 logging.Subsystem("hub.events"),
		maxConsecutiveDrops: DefaultMaxConsecutiveDrops,
		maxFullDuration:     DefaultMaxFullDuration,
		dropLogInterval:     DefaultDropLogInterval,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.sink = p.publish
	return p
}

// Subscribe returns a channel that receives events matching the given patterns,
// and an unsubscribe function. The channel is buffered with capacity
// DefaultSubscriberBufferSize (64). Events are dropped when the buffer is full
// (with aggregated drop logs and metrics), and the channel is never evicted on
// backpressure — it is closed only when Close() is called on the publisher.
// Patterns use NATS-style wildcards: * matches a single token, > matches the remainder.
func (p *ChannelEventPublisher) Subscribe(patterns ...string) (<-chan Event, func()) {
	ch, _, unsub := p.subscribe(false, patterns...)
	return ch, unsub
}

// SubscribeEvictable registers a subscription that opts into stalled-subscriber
// eviction: if its buffer remains full past the consecutive-drop or
// full-duration thresholds, the subscriber is removed and its channel is
// closed. Only request-scoped stream handlers whose clients reconnect and
// resync should use this method.
//
// wasEvicted reports whether ch was closed due to eviction (as opposed to
// publisher Close()). It is safe to call after observing !ok on ch.
func (p *ChannelEventPublisher) SubscribeEvictable(patterns ...string) (<-chan Event, func() bool, func()) {
	return p.subscribe(true, patterns...)
}

func (p *ChannelEventPublisher) subscribe(evictable bool, patterns ...string) (<-chan Event, func() bool, func()) {
	ch := make(chan Event, DefaultSubscriberBufferSize)
	copiedPatterns := append([]string(nil), patterns...)
	sub := &channelSubscriber{
		ch:        ch,
		patterns:  copiedPatterns,
		evictable: evictable,
	}

	p.mu.Lock()
	if p.closed {
		sub.removed = true
		sub.closed = true
		close(ch)
		p.mu.Unlock()
		return ch, func() bool { return false }, func() {}
	}
	if p.subscribers == nil {
		p.subscribers = make(map[string][]*channelSubscriber)
	}
	for _, pattern := range copiedPatterns {
		p.subscribers[pattern] = append(p.subscribers[pattern], sub)
	}
	p.mu.Unlock()

	p.logger().Info("subscriber added", "patterns", copiedPatterns)

	unsubscribe := func() {
		p.mu.Lock()
		if sub.removed {
			p.mu.Unlock()
			return
		}
		sub.removed = true
		p.removeSubscriberLocked(sub)
		p.mu.Unlock()
		p.logger().Info("subscriber removed", "patterns", copiedPatterns)
	}

	return ch, sub.evicted.Load, unsubscribe
}

// removeSubscriberLocked removes sub from every pattern slice it was
// registered under. Caller must hold p.mu.Lock().
func (p *ChannelEventPublisher) removeSubscriberLocked(sub *channelSubscriber) {
	for _, pattern := range sub.patterns {
		subs := p.subscribers[pattern]
		for i, s := range subs {
			if s == sub {
				copy(subs[i:], subs[i+1:])
				subs[len(subs)-1] = nil
				subs = subs[:len(subs)-1]
				if len(subs) == 0 {
					delete(p.subscribers, pattern)
				} else {
					p.subscribers[pattern] = subs
				}
				break
			}
		}
	}
}

// publish marshals the event to JSON and fans out to matching subscribers.
// Sends are non-blocking: events are dropped if a subscriber's buffer is full.
func (p *ChannelEventPublisher) publish(subject string, event interface{}) {
	data, err := json.Marshal(event)
	if err != nil {
		p.logger().Error("Failed to marshal event", "subject", subject, "error", err)
		return
	}

	evt := Event{Subject: subject, Data: data}

	matched, toEvict := p.fanOut(subject, evt)

	if len(toEvict) > 0 {
		p.evictSubscribers(toEvict)
	}

	if matched > 0 && !isAgentStatusSubject(subject) {
		p.logger().Debug("event published", "subject", subject, "subscribers", matched)
	}
}

// fanOut delivers evt to all matching subscribers under a defer-protected read
// lock and returns the number of delivered sends plus any opt-in subscribers
// that crossed eviction thresholds. Using a helper with defer p.mu.RUnlock()
// ensures a panic inside fan-out never leaks the read lock.
func (p *ChannelEventPublisher) fanOut(subject string, evt Event) (matched int, toEvict []evictionCandidate) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		return 0, nil
	}
	p.published.Count(subject, ssemetrics.TriggerChange)

	// Deduplicate multi-pattern subscribers so overlapping or repeated patterns
	// deliver each published event at most once and never inflate drop or
	// eviction counters. Single-pattern subscribers appear under only one key,
	// so the common path avoids allocating the visited set.
	var visited map[*channelSubscriber]struct{}
	for pattern, subs := range p.subscribers {
		if subjectMatchesPattern(pattern, subject) {
			for _, sub := range subs {
				if len(sub.patterns) > 1 {
					if visited == nil {
						visited = make(map[*channelSubscriber]struct{})
					} else if _, seen := visited[sub]; seen {
						continue
					}
					visited[sub] = struct{}{}
				}
				select {
				case sub.ch <- evt:
					matched++
					if sub.dropping.Load() {
						sub.dropMu.Lock()
						sub.consecutiveDrops = 0
						sub.fullSince = time.Time{}
						sub.dropping.Store(false)
						sub.dropMu.Unlock()
					}
				default:
					// Drop event on full buffer (backpressure); track stall
					// duration/count and aggregate drop logs. Never close
					// sub.ch under RLock: queue opt-in eviction for after RUnlock.
					now := p.now()
					var (
						evictReason     string
						shouldLogDrop   bool
						logDroppedCount int
						logConsecDrops  int
						logFullDuration time.Duration
					)
					sub.dropMu.Lock()
					sub.dropping.Store(true)
					if sub.fullSince.IsZero() {
						sub.fullSince = now
					}
					sub.consecutiveDrops++
					sub.pendingLogDrops++
					fullDuration := now.Sub(sub.fullSince)
					if sub.evictable {
						if sub.consecutiveDrops >= p.effectiveMaxConsecutiveDrops() {
							evictReason = ssemetrics.EvictReasonConsecutiveDrops
						} else if fullDuration >= p.effectiveMaxFullDuration() {
							evictReason = ssemetrics.EvictReasonFullDuration
						}
					}
					if evictReason == "" {
						if sub.lastDropLog.IsZero() || now.Sub(sub.lastDropLog) >= p.effectiveDropLogInterval() {
							shouldLogDrop = true
							logDroppedCount = sub.pendingLogDrops
							logConsecDrops = sub.consecutiveDrops
							logFullDuration = fullDuration
							sub.pendingLogDrops = 0
							sub.lastDropLog = now
						}
					}
					sub.dropMu.Unlock()

					p.published.CountDropped(subject)

					if evictReason != "" {
						toEvict = append(toEvict, evictionCandidate{sub: sub, reason: evictReason})
					} else if shouldLogDrop {
						p.logger().Debug("events dropped (subscriber buffer full)",
							"subject", subject,
							"pattern", pattern,
							"dropped", logDroppedCount,
							"consecutive_drops", logConsecDrops,
							"full_duration", logFullDuration,
						)
					}
				}
			}
		}
	}

	return matched, toEvict
}

// evictSubscribers removes stalled opt-in subscribers and closes their channels
// under the exclusive write lock so no concurrent publish can send to
// a closed channel and no concurrent unsubscribe/Close can double-close it.
// Each candidate is rechecked under the write lock so a subscriber that drained
// and recovered between RUnlock and Lock is not evicted.
func (p *ChannelEventPublisher) evictSubscribers(candidates []evictionCandidate) {
	var evicted []evictionLog

	p.mu.Lock()
	now := p.now()
	for _, c := range candidates {
		sub := c.sub
		if !sub.evictable || sub.removed || sub.closed {
			continue
		}

		sub.dropMu.Lock()
		consec := sub.consecutiveDrops
		var fullDur time.Duration
		if !sub.fullSince.IsZero() {
			fullDur = now.Sub(sub.fullSince)
		}
		stillOverThreshold := consec >= p.effectiveMaxConsecutiveDrops() ||
			(!sub.fullSince.IsZero() && fullDur >= p.effectiveMaxFullDuration())
		if !stillOverThreshold {
			sub.dropMu.Unlock()
			continue
		}
		sub.pendingLogDrops = 0
		sub.dropMu.Unlock()

		sub.removed = true
		sub.closed = true
		sub.evicted.Store(true)
		p.removeSubscriberLocked(sub)
		close(sub.ch)

		evicted = append(evicted, evictionLog{
			patterns:         sub.patterns,
			reason:           c.reason,
			consecutiveDrops: consec,
			fullDuration:     fullDur,
		})
	}
	p.mu.Unlock()

	for _, ev := range evicted {
		p.published.CountSubscriberEvicted(ev.reason)
		p.logger().Warn("evicted stalled event subscriber (buffer full)",
			"patterns", ev.patterns,
			"reason", ev.reason,
			"consecutive_drops", ev.consecutiveDrops,
			"full_duration", ev.fullDuration,
		)
	}
}

// isAgentStatusSubject reports whether subject is an agent status subject
// (agent.<id>.status or project.<id>.agent.status). These carry per-agent
// status and heartbeat events, which are not logged per event.
func isAgentStatusSubject(subject string) bool {
	tokens := strings.Split(subject, ".")
	switch len(tokens) {
	case 3:
		return tokens[0] == "agent" && tokens[2] == "status"
	case 4:
		return tokens[0] == "project" && tokens[2] == "agent" && tokens[3] == "status"
	}
	return false
}

// PublishRaw publishes an arbitrary event on the given subject.
func (p *ChannelEventPublisher) PublishRaw(subject string, data interface{}) {
	p.publish(subject, data)
}

// Close marks the publisher as closed and closes all subscriber channels.
func (p *ChannelEventPublisher) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true

	// Close all unique subscriber channels
	closedCount := 0
	for _, subs := range p.subscribers {
		for _, sub := range subs {
			if !sub.closed {
				sub.closed = true
				sub.removed = true
				close(sub.ch)
				closedCount++
			}
		}
	}
	p.subscribers = make(map[string][]*channelSubscriber)
	p.mu.Unlock()

	p.logger().Info("event publisher closed", "subscriber_channels", closedCount)
}

// agentStatusEvent builds the status event of agent, with the computed
// launch and deletion views taken at now.
func agentStatusEvent(agent *store.Agent, now time.Time) AgentStatusEvent {
	evt := AgentStatusEvent{
		AgentID:         agent.ID,
		ProjectID:       agent.ProjectID,
		Phase:           agent.Phase,
		Activity:        agent.Activity,
		SuspendReason:   agent.SuspendReason,
		ContainerStatus: agent.ContainerStatus,
		Launch:          store.ComputeAgentLaunch(agent, now),
		// The generic view for every subscriber (ptone/scion#3122): the
		// payload is marshaled once here and fanned out as bytes, and the
		// SSE stream has no user identity on its request context, so it
		// cannot be redacted per subscriber. Admins read the detail fields
		// from the REST agent.
		Deletion:        deletionViewForCaller(agent, now, false),
		ProvisionedOnly: store.ComputeAgentProvisionedOnly(agent),
	}
	evt.Harness, evt.HarnessVendor, evt.ModelSize = agentEventBadges(agent)
	if !agent.LastActivityEvent.IsZero() {
		evt.LastActivityEvent = agent.LastActivityEvent.UTC().Format("2006-01-02T15:04:05Z07:00")
	}

	detail := AgentDetail{
		ToolName:          agent.ToolName,
		Message:           agent.Message,
		TaskSummary:       agent.TaskSummary,
		CurrentTurns:      agent.CurrentTurns,
		CurrentModelCalls: agent.CurrentModelCalls,
	}
	if !agent.StartedAt.IsZero() {
		detail.StartedAt = agent.StartedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	// Always set, even when every field is zero (for example before
	// StartedAt during provisioning), so a cleared message is sent as "".
	evt.Detail = &detail
	return evt
}

// agentStatusVisiblyChanged reports whether after's status event differs
// from before's, both built at the same instant: whether a status write
// changed anything a subscriber sees. LastSeen and Updated are not in the
// event, so a write that only bumps them reports false (ptone/scion#5233).
// ContainerStatus is also excluded from the comparison: container runtimes
// rewrite uptime strings ("Up 1 minute" -> "Up 2 minutes", "Exited (0) 2
// minutes ago" -> "Exited (0) 3 minutes ago") on every broker heartbeat, and
// no SSE or notification subscriber acts on ContainerStatus alone
// (ptone/scion#10336). ContainerStatus is still carried on AgentStatusEvent
// whenever another visible field changes.
// A marshal failure reports true, so the event is published.
func agentStatusVisiblyChanged(before, after *store.Agent) bool {
	if before == nil || after == nil {
		return true
	}
	now := time.Now()
	evtBefore := agentStatusEvent(before, now)
	evtAfter := agentStatusEvent(after, now)
	evtBefore.ContainerStatus = ""
	evtAfter.ContainerStatus = ""
	a, errA := json.Marshal(evtBefore)
	b, errB := json.Marshal(evtAfter)
	return errA != nil || errB != nil || !bytes.Equal(a, b)
}

type priorAgentActivityKey struct{}

// withPriorAgentActivity attaches the agent's pre-transition activity to ctx
// so PublishAgentStatus can determine whether the transition left
// waiting_for_input without relying on process-local memory (safe across Hub
// restarts and multi-replica Hubs).
func withPriorAgentActivity(ctx context.Context, activity string) context.Context {
	return context.WithValue(ctx, priorAgentActivityKey{}, activity)
}

func priorAgentActivityFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(priorAgentActivityKey{}).(string)
	return v, ok
}

type suppressIdleSuspendStoppedKey struct{}

// withSuppressIdleSuspendStopped marks a PublishAgentStatus call as an
// intermediate stopped-phase event during a Hub-initiated idle auto-suspend of
// an agent whose pre-stop activity was completed or idle.
func withSuppressIdleSuspendStopped(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressIdleSuspendStoppedKey{}, true)
}

func suppressIdleSuspendStoppedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressIdleSuspendStoppedKey{}).(bool)
	return v
}

// shouldSuppressIdleSuspendStoppedNotification reports whether a status write's
// resulting AgentStatusEvent represents an intermediate PhaseStopped report
// during a Hub-initiated idle auto-suspend of a completed or idle agent.
//
// Because UpdateAgentStatus clears ActivityIdle to "" when writing PhaseStopped,
// the decision uses the locked row's pre-write activity and claim state captured
// in store.AgentStatusResult rather than re-reading the post-write row. Follow-up
// reports on an already-stopped row (e.g. a broker heartbeat backfilling exit
// metadata after the container's own stopped report already cleared idle) are
// also suppressed while the idle auto-suspend claim remains active.
func shouldSuppressIdleSuspendStoppedNotification(res store.AgentStatusResult, agent *store.Agent) bool {
	if agent == nil || !strings.EqualFold(agent.Phase, string(state.PhaseStopped)) {
		return false
	}
	if !res.IdleSuspendClaimActive || res.AutoSuspendClaimReason != state.SuspendReasonIdle {
		return false
	}
	if strings.EqualFold(res.PriorActivity, string(state.ActivityCompleted)) ||
		strings.EqualFold(res.PriorActivity, string(state.ActivityIdle)) {
		return true
	}
	return strings.EqualFold(res.PriorPhase, string(state.PhaseStopped)) && res.PriorActivity == ""
}

// PublishAgentStatus publishes an agent status event to both agent-specific
// and project-scoped subjects (dual-publish pattern).
func (p *eventBuilder) PublishAgentStatus(ctx context.Context, agent *store.Agent) {
	evt := agentStatusEvent(agent, time.Now())
	if lifecycleSuspendForcedFromContext(ctx) {
		evt.Forced = true
	}
	if suppressIdleSuspendStoppedFromContext(ctx) {
		evt.SuppressIdleSuspendStopped = true
	}
	p.sink("agent."+agent.ID+".status", evt)
	if agent.ProjectID != "" {
		p.sink("project."+agent.ProjectID+".agent.status", evt)
	}
	isWaiting := agent.Activity == string(state.ActivityWaitingForInput)
	trackedWasWaiting := p.trackAgentWaiting(agent.ID, isWaiting)
	priorActivity, hasPrior := priorAgentActivityFromContext(ctx)
	wasWaiting := trackedWasWaiting
	if hasPrior {
		wasWaiting = priorActivity == string(state.ActivityWaitingForInput)
	}
	if p.shouldEmitInboxHint() && (isWaiting || wasWaiting) {
		ownerHint := InboxHint{
			Category: InboxCategoryWaiting,
			AgentID:  agent.ID,
			Activity: agent.Activity,
		}
		// Project members receive a content-free invalidation hint (no
		// agentId or activity) so a member denied read on this agent never
		// learns agent IDs or transitions from the hint stream.
		memberHint := InboxHint{Category: InboxCategoryWaiting}
		for _, uid := range p.resolveInboxWaitingRecipients(ctx, agent.ProjectID, agent.OwnerID) {
			if uid == agent.OwnerID {
				p.PublishUserInboxHint(ctx, uid, ownerHint)
			} else {
				p.PublishUserInboxHint(ctx, uid, memberHint)
			}
		}
	}
}

// PublishAgentCreated publishes an agent created event to both agent-specific
// and project-scoped subjects (dual-publish pattern).
func (p *eventBuilder) PublishAgentCreated(_ context.Context, agent *store.Agent) {
	p.publishAgentCreated(newAgentCreatedEvent(agent))
}

// PublishAgentRestored publishes agent.created for a restored agent, with
// RestoredAt set, on the same subjects as PublishAgentCreated.
func (p *eventBuilder) PublishAgentRestored(_ context.Context, agent *store.Agent, restoredAt time.Time) {
	evt := newAgentCreatedEvent(agent)
	evt.RestoredAt = restoredAt.UTC().Format(time.RFC3339)
	p.publishAgentCreated(evt)
}

func newAgentCreatedEvent(agent *store.Agent) AgentCreatedEvent {
	evt := AgentCreatedEvent{
		AgentID:         agent.ID,
		ProjectID:       agent.ProjectID,
		ProjectSlug:     agent.ProjectSlug,
		Name:            agent.Name,
		Slug:            agent.Slug,
		Template:        agent.Template,
		Phase:           agent.Phase,
		Activity:        agent.Activity,
		ContainerStatus: agent.ContainerStatus,
		Image:           agent.Image,
		Runtime:         agent.Runtime,
		RuntimeBrokerID: agent.RuntimeBrokerID,
		CreatedBy:       agent.CreatedBy,
		TaskSummary:     agent.TaskSummary,
		Ancestry:        agent.Ancestry,
		Launch:          store.ComputeAgentLaunch(agent, time.Now()),
		ProvisionedOnly: store.ComputeAgentProvisionedOnly(agent),
	}
	evt.Harness, evt.HarnessVendor, evt.ModelSize = agentEventBadges(agent)
	if !agent.Created.IsZero() {
		evt.Created = agent.Created.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	return evt
}

func (p *eventBuilder) publishAgentCreated(evt AgentCreatedEvent) {
	p.sink("agent."+evt.AgentID+".created", evt)
	if evt.ProjectID != "" {
		p.sink("project."+evt.ProjectID+".agent.created", evt)
	}
}

// PublishAgentDeleted publishes an agent deleted event to both agent-specific
// and project-scoped subjects (dual-publish pattern).
func (p *eventBuilder) PublishAgentDeleted(_ context.Context, agentID, projectID string) {
	p.clearAgentWaiting(agentID)
	evt := AgentDeletedEvent{
		AgentID:   agentID,
		ProjectID: projectID,
	}
	p.sink("agent."+agentID+".deleted", evt)
	if projectID != "" {
		p.sink("project."+projectID+".agent.deleted", evt)
	}
}

// PublishAgentPorts publishes an agent ports event when the exposed ports change.
func (p *eventBuilder) PublishAgentPorts(_ context.Context, agent *store.Agent) {
	evt := AgentPortsEvent{
		AgentID:   agent.ID,
		ProjectID: agent.ProjectID,
		Ports:     agent.ExposedPorts,
	}
	p.sink("agent."+agent.ID+".ports", evt)
	if agent.ProjectID != "" {
		p.sink("project."+agent.ProjectID+".agent.ports", evt)
	}
}

// PublishProjectCreated publishes a project created event.
func (p *eventBuilder) PublishProjectCreated(_ context.Context, project *store.Project) {
	evt := ProjectCreatedEvent{
		ProjectID: project.ID,
		Name:      project.Name,
		Slug:      project.Slug,
	}
	p.sink("project."+project.ID+".created", evt)
}

// PublishProjectUpdated publishes a project updated event.
func (p *eventBuilder) PublishProjectUpdated(_ context.Context, project *store.Project) {
	evt := ProjectUpdatedEvent{
		ProjectID: project.ID,
		Name:      project.Name,
	}
	p.sink("project."+project.ID+".updated", evt)
}

// PublishProjectDeleted publishes a project deleted event.
func (p *eventBuilder) PublishProjectDeleted(_ context.Context, projectID string) {
	evt := ProjectDeletedEvent{
		ProjectID: projectID,
	}
	p.sink("project."+projectID+".deleted", evt)
}

// PublishBrokerConnected publishes broker connection events, one per project the broker serves.
func (p *eventBuilder) PublishBrokerConnected(_ context.Context, brokerID, brokerName string, projectIDs []string) {
	for _, pid := range projectIDs {
		evt := BrokerProjectEvent{
			BrokerID:   brokerID,
			BrokerName: brokerName,
			ProjectID:  pid,
			Status:     "online",
		}
		p.sink("project."+pid+".broker.status", evt)
	}
}

// PublishBrokerDisconnected publishes broker disconnection events, one per project the broker serves.
func (p *eventBuilder) PublishBrokerDisconnected(_ context.Context, brokerID string, projectIDs []string) {
	for _, pid := range projectIDs {
		evt := BrokerProjectEvent{
			BrokerID:  brokerID,
			ProjectID: pid,
			Status:    "offline",
		}
		p.sink("project."+pid+".broker.status", evt)
	}
}

// PublishBrokerStatus publishes a general broker status event.
func (p *eventBuilder) PublishBrokerStatus(_ context.Context, brokerID, status string) {
	evt := BrokerStatusEvent{
		BrokerID: brokerID,
		Status:   status,
	}
	p.sink("broker."+brokerID+".status", evt)
}

// PublishNotification publishes a notification on user.<subscriberID>.notification.
// Notifications without a SubscriberID are dropped.
func (p *eventBuilder) PublishNotification(ctx context.Context, notif *store.Notification) {
	p.PublishUserNotification(ctx, notif)
}

// PublishUserNotification publishes a non-chat notification addressed to one
// user on user.<subscriberID>.notification and on no other subject. It never
// uses notification.* or project.*: the message names the user's agents and
// schedules, and those subjects reach other sessions. A notification with
// no SubscriberID is dropped.
func (p *eventBuilder) PublishUserNotification(_ context.Context, notif *store.Notification) {
	if notif == nil || notif.SubscriberID == "" {
		return
	}
	evt := UserNotificationEvent{
		NotificationCreatedEvent: NotificationCreatedEvent{
			ID:        notif.ID,
			AgentID:   notif.AgentID,
			ProjectID: notif.ProjectID,
			Status:    notif.Status,
			Message:   notif.Message,
			CreatedAt: notif.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		},
		SubscriberID: notif.SubscriberID,
		Kind:         notif.Kind,
		ResourceType: notif.ResourceType,
		ResourceID:   notif.ResourceID,
		Excerpt:      notif.Excerpt,
		VersionSeq:   notif.VersionSeq,
		CommentIndex: notif.CommentIndex,
		Acknowledged: notif.Acknowledged,
	}
	p.sink("user."+notif.SubscriberID+".notification", evt)
}

// PublishAllowListChanged publishes an allow list change event.
// Email is intentionally omitted from the event to avoid PII leak via SSE.
func (p *eventBuilder) PublishAllowListChanged(_ context.Context, action, _ string) {
	evt := AllowListChangedEvent{
		Action: action,
	}
	p.sink("admin.allowlist.changed", evt)
}

// PublishInviteChanged publishes an invite code change event.
func (p *eventBuilder) PublishInviteChanged(_ context.Context, action, inviteID string) {
	evt := InviteChangedEvent{
		Action:   action,
		InviteID: inviteID,
	}
	p.sink("admin.invite.changed", evt)
}

// PublishUserMessage publishes a user.message event when a message involving
// a human user is persisted — either an agent→user reply (from
// handleAgentOutboundMessage) or a user→agent instruction (from
// handleAgentMessage). The event is fanned out to several subjects so
// different consumers can subscribe at the granularity they need:
//
//   - user.<recipientID>.message — inbox-tray for the message's addressee
//     (only when the recipient is a user, not an agent)
//   - project.<projectID>.user.message — project-level user-message feeds
//     (only when the recipient is a user)
//   - agent.<agentID>.message — per-agent conversation streams (both
//     directions; subscribers filter by user participation themselves)
//
// DM messages (a "dm:" thread id) on the agent and project subjects are
// delivered by the web events stream only to DM participants; see
// sseMessageViewer.visible and sseDMRuleAllows in web.go. Other messages on
// those subjects follow the agent message history rule
// (sseMessageViewer.visible).
//
// artifactRefs are the references recorded for msg (recordMessageArtifacts);
// they go only on the chat subjects (withChatArtifactRefs).
func (p *eventBuilder) PublishUserMessage(ctx context.Context, msg *store.Message, attachments []AttachmentRef, artifactRefs []artifacts.MessageRef, opts ...ChatEventOption) {
	// Attachments stored as artifacts (ptone/scion#4595) go only on the chat
	// subjects, which reach sessions only, the same audience their history
	// lists them to. agent.<id>.message, user.<id>.message and
	// project.<id>.user.message carry the AttachmentStore's attachments only:
	// the hub's agent messages stream, which a user access token may open,
	// reads agent.<id>.message (ptone/scion#4596).
	chatOpts := chatEventOptionsOf(opts)
	convKind := chatOpts.conversationKind
	var chatKey string
	if msg.ConversationID != "" {
		rKind, rKey := p.resolveConversation(ctx, msg.ConversationID)
		if convKind == "" {
			convKind = rKind
		}
		chatKey = rKey
	}
	evt := userMessageEvent(msg, legacyAttachmentRefs(attachments), chatKey)
	chatEvt := withChatDecisionPayload(withChatArtifactRefs(userMessageEvent(msg, attachments, chatKey), artifactRefs), chatOpts.decision)
	// Only fan out to user-inbox and project-level subjects when the
	// recipient is actually a human user. For user→agent messages the
	// RecipientID is the agent UUID, so publishing to user.<agentID>
	// would be a no-op (no subscriber) and project feeds would double-
	// count by mixing user→agent prompts with agent→user replies.
	recipientIsUser := strings.HasPrefix(msg.Recipient, "user:")
	if recipientIsUser && msg.RecipientID != "" {
		p.sink("user."+msg.RecipientID+".message", evt)
	}
	if recipientIsUser && msg.ProjectID != "" {
		p.sink("project."+msg.ProjectID+".user.message", evt)
	}
	// Fan out to per-agent message subjects for every involved agent (deduplicated).
	// On agent-to-agent DMs, msg.AgentID holds the sender while msg.RecipientID
	// holds the recipient; publishing to both ensures the recipient's stream
	// receives incoming DMs as well as user→agent messages.
	agentSubjects := make([]string, 0, 3)
	addAgentSubject := func(id string) {
		if id == "" {
			return
		}
		for _, s := range agentSubjects {
			if s == id {
				return
			}
		}
		agentSubjects = append(agentSubjects, id)
	}
	if strings.HasPrefix(msg.Sender, "agent:") {
		addAgentSubject(msg.SenderID)
	}
	if strings.HasPrefix(msg.Recipient, "agent:") {
		addAgentSubject(msg.RecipientID)
	}
	addAgentSubject(msg.AgentID)
	for _, subject := range agentSubjects {
		p.sink("agent."+subject+".message", evt)
	}
	// Fan out to project-scoped chat subject for web-channel native topic
	// conversations (not direct/DM). This enables shared-space SSE: all project
	// members see the message, not just the direct recipient. Wave-2 §4.4.
	if msg.Channel == "web" && msg.ProjectID != "" && chatKey != "" &&
		convKind != "direct" &&
		!strings.HasPrefix(chatKey, "dm:") &&
		!strings.HasPrefix(chatKey, "agent:") {
		p.sink("project."+msg.ProjectID+".chat.message", chatEvt)
	}
	// Fan out DM messages to user.<id>.chat.dm for both participants so the
	// v2 frontend (which subscribes to user.<self>.chat.>) receives real-time
	// DM updates. The wave-1 user.<id>.message subject above is kept for
	// backward compat. Wave-2 §4.4. Any channel: a DM answered on another
	// spoke (e.g. telegram) must still show in the web DM view.
	if convKind == "direct" || strings.HasPrefix(chatKey, "dm:") {
		if strings.HasPrefix(chatKey, "dm:") {
			// Publish to both participants extracted from the DM key.
			dmParts := strings.Split(chatKey, ":")
			if len(dmParts) >= 5 {
				id1, id2 := dmParts[2], dmParts[4]
				p.sink("user."+id1+".chat.dm", chatEvt)
				if id2 != id1 {
					p.sink("user."+id2+".chat.dm", chatEvt)
				}
			}
		} else if msg.ConversationID != "" &&
			msg.SenderID != "" && msg.RecipientID != "" &&
			(strings.HasPrefix(msg.Sender, "user:") || strings.HasPrefix(msg.Recipient, "user:")) {
			p.sink("user."+msg.SenderID+".chat.dm", chatEvt)
			if msg.RecipientID != msg.SenderID {
				p.sink("user."+msg.RecipientID+".chat.dm", chatEvt)
			}
		}
	}
}

// withChatArtifactRefs returns evt carrying refs as metadata.artifacts, for
// the chat subjects: project.<id>.chat.message, user.<id>.chat.dm and
// user.<id>.chat.message. Rule: an event carries the references on a
// subject only when the history behind that subject returns the same
// references to the same audience. Web chat history
// (handleConversationHistory) returns every viewer the id and version of
// each reference, readable or not (artifacts.Service.ResolveRefs), and its
// audience (project readers for a topic, participants for a DM) is the
// audience of those subjects. The agent message history behind
// agent.<id>.message, project.<id>.user.message and user.<id>.message
// returns no artifact references, so those subjects never carry them.
// TestPublishUserMessage_ArtifactRefsOnChatSubjectsOnly pins the subject set.
func withChatArtifactRefs(evt UserMessageEvent, refs []artifacts.MessageRef) UserMessageEvent {
	if len(refs) == 0 {
		return evt
	}
	evt.Metadata = &UserMessageEventMetadata{Artifacts: artifacts.EncodeMessageRefs(refs)}
	return evt
}

// ChatEventOption adds to the payload a published message carries on its
// chat subjects, explicitly, like artifactRefs: PublishUserMessage and
// PublishChatMemberMessage take it, and the member fan-out passes it on.
type ChatEventOption func(*chatEventOptions)

type chatEventOptions struct {
	// decision is a decision prompt's decisions or a decision response.
	decision *decisionEventPayload
	// conversationKind is the resolved conversation kind ("direct", "group",
	// etc.) when known by the caller.
	conversationKind string
}

// WithChatConversationKind records the resolved conversation kind on a
// PublishUserMessage call so DM SSE fan-out only fires for kind="direct".
func WithChatConversationKind(kind string) ChatEventOption {
	return func(o *chatEventOptions) {
		o.conversationKind = kind
	}
}

// chatEventOptionsOf applies opts.
func chatEventOptionsOf(opts []ChatEventOption) chatEventOptions {
	var o chatEventOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// withChatDecisionPayload returns evt carrying a decision prompt's decisions and
// intro, or a decision response, for the chat subjects (the subjects whose
// history returns the same views to the same audience).
func withChatDecisionPayload(evt UserMessageEvent, p *decisionEventPayload) UserMessageEvent {
	if p == nil {
		return evt
	}
	if p.Prompt != nil {
		evt.Decisions = p.Prompt.Decisions
		evt.DecisionIntro = p.Prompt.Intro
		evt.AnswerMode = p.Prompt.AnswerMode
	}
	evt.DecisionResponse = p.Response
	evt.DecisionResponseSet = p.ResponseSet
	return evt
}

// userMessageEvent builds the UserMessageEvent payload for msg.
func userMessageEvent(msg *store.Message, attachments []AttachmentRef, chatKey string) UserMessageEvent {
	evt := UserMessageEvent{
		ID:               msg.ID,
		ProjectID:        msg.ProjectID,
		Sender:           msg.Sender,
		SenderID:         msg.SenderID,
		Recipient:        msg.Recipient,
		RecipientID:      msg.RecipientID,
		Msg:              msg.Msg,
		Type:             msg.Type,
		Urgent:           msg.Urgent,
		Broadcasted:      msg.Broadcasted,
		AgentID:          msg.AgentID,
		CreatedAt:        msg.CreatedAt.UTC().Format(time.RFC3339Nano),
		Channel:          msg.Channel,
		ThreadID:         chatKey,
		GroupID:          msg.GroupID,
		ConversationID:   msg.ConversationID,
		ReplyToMessageID: msg.ReplyToMessageID,
		Read:             msg.Read,
		DispatchState:    msg.DispatchState,
		Attachments:      attachments,
	}
	if msg.ConversationID != "" && msg.ConversationSeq > 0 {
		evt.Cursor = string(eventfeed.EncodeCursor(msg.ConversationID, msg.ConversationSeq))
	}
	// nc-delivery-unreachable review R2: carry the failure reason/code onto
	// the event for a row that is already known to be failed at publish
	// time (the phase gate and the unreachable-default override both set
	// DispatchFailureReason before calling PublishUserMessage). The code is
	// derived from the reason the same way the frontend's history-row
	// fallback does, because store.Message has no dedicated code column.
	if msg.DispatchState == store.MessageDispatchFailed && msg.DispatchFailureReason != nil {
		evt.DispatchFailureReason = *msg.DispatchFailureReason
		evt.DispatchFailureCode = dispatchFailureCodeFromReason(*msg.DispatchFailureReason)
	}
	return evt
}

// PublishChatMemberMessage publishes msg to each user in userIDs on
// user.<id>.chat.message, with the same payload as PublishUserMessage. It
// adds no audience of its own: the caller has already narrowed userIDs to
// current members of the thread who can read its project.
func (p *eventBuilder) PublishChatMemberMessage(ctx context.Context, msg *store.Message, attachments []AttachmentRef, artifactRefs []artifacts.MessageRef, userIDs []string, opts ...ChatEventOption) {
	if msg == nil || len(userIDs) == 0 {
		return
	}
	chatOpts := chatEventOptionsOf(opts)
	var chatKey string
	if msg.ConversationID != "" {
		_, chatKey = p.resolveConversation(ctx, msg.ConversationID)
	}
	evt := withChatDecisionPayload(withChatArtifactRefs(userMessageEvent(msg, attachments, chatKey), artifactRefs), chatOpts.decision)
	seen := make(map[string]bool, len(userIDs))
	for _, id := range userIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		p.sink("user."+id+".chat.message", evt)
	}
}

// PublishChatTopicEvent publishes a topic lifecycle event on
// project.<projectID>.chat.topic.
func (p *eventBuilder) PublishChatTopicEvent(ctx context.Context, projectID string, action string, topic WebChatTopic) {
	if projectID == "" {
		return
	}
	evt := TopicEvent{
		Action: action,
		Topic:  topic,
	}
	if actor := topicEventActorFromContext(ctx); actor.Kind != "" || actor.ID != "" {
		evt.ActorKind = actor.Kind
		evt.ActorID = actor.ID
	}
	p.sink("project."+projectID+".chat.topic", evt)
}

// Chat participant event actions.
const (
	ChatParticipantActionAdded   = "added"
	ChatParticipantActionRemoved = "removed"
	ChatParticipantActionLeft    = "left"
)

// ChatParticipantEvent is published on project.<projectID>.chat.participant
// when a participant is added to, removed from, or leaves a project-scoped
// group conversation.
type ChatParticipantEvent struct {
	ConversationID string `json:"conversationId"`
	ProjectID      string `json:"projectId"`
	TopicKey       string `json:"topicKey,omitempty"`
	PrincipalKind  string `json:"principalKind"`
	PrincipalID    string `json:"principalId"`
	Action         string `json:"action"` // "added", "removed", "left"
}

// PublishChatParticipantEvent publishes a participant change event on
// project.<projectID>.chat.participant. An empty projectID publishes nothing.
func (p *eventBuilder) PublishChatParticipantEvent(_ context.Context, projectID string, evt ChatParticipantEvent) {
	if projectID == "" {
		return
	}
	p.sink("project."+projectID+".chat.participant", evt)
}

// PublishChatReadStateEvent fans a read-watermark advance out to the OTHER
// user participants of a DM on user.<peerID>.chat.read-state.
//
// Only DM keys are published. A thread watermark is per-user state that the
// rest of the space has no use for, so broadcasting it on the project subject
// would be pure noise — thread readers clear their own unread dot locally.
func (p *eventBuilder) PublishChatReadStateEvent(_ context.Context, conversationKey, userID, messageID string) {
	if !strings.HasPrefix(conversationKey, "dm:") {
		return
	}
	evt := ChatReadStateEvent{
		ConversationKey: conversationKey,
		UserID:          userID,
		MessageID:       messageID,
		ReadAt:          time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	for _, participantID := range dmUserParticipants(conversationKey) {
		if participantID == userID {
			continue
		}
		p.sink("user."+participantID+".chat.read-state", evt)
	}
}

// PublishChatOwnReadStateEvent fans a watermark change out to the CALLER's
// own other sessions on user.<userID>.chat.read-state. Used by "mark
// unread": the caller's other open tabs need to learn their own watermark
// moved, the same way a DM peer learns theirs did above — just addressed to
// the reader instead. It fires for both DM and topic keys; a topic watermark
// is per-user state with no peer to notify, but the reader's own other tabs
// are still an audience.
func (p *eventBuilder) PublishChatOwnReadStateEvent(_ context.Context, conversationKey, userID, messageID string) {
	evt := ChatReadStateEvent{
		ConversationKey: conversationKey,
		UserID:          userID,
		MessageID:       messageID,
		ReadAt:          time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		// Always true: this publisher exists only for mark-unread. If it is
		// ever reused for a different self-notification, that caller must
		// add its own way to say "not unread" rather than let this default
		// silently become ambiguous again.
		Unread: true,
	}
	p.sink("user."+userID+".chat.read-state", evt)
}

// PublishChatOwnStateChanged publishes the caller's own read watermark
// advance or mute change to their own sessions on
// user.<userID>.chat.read-state. Unread stays false, so clients do not take
// it for a mark-unread (see ChatReadStateEvent.Unread).
func (p *eventBuilder) PublishChatOwnStateChanged(_ context.Context, conversationKey, userID, messageID string, muted *bool) {
	if conversationKey == "" || userID == "" {
		return
	}
	evt := ChatReadStateEvent{
		ConversationKey: conversationKey,
		UserID:          userID,
		MessageID:       messageID,
		ReadAt:          time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Muted:           muted,
	}
	p.sink("user."+userID+".chat.read-state", evt)
}

// PublishChatMessageEdited publishes a message-edited event on the project and
// DM subjects so SSE subscribers can update the message content in real time.
func (p *eventBuilder) PublishChatMessageEdited(_ context.Context, projectID, conversationKey string, evt ChatMessageEditedEvent) {
	if strings.HasPrefix(conversationKey, "dm:") {
		for _, participantID := range dmUserParticipants(conversationKey) {
			p.sink("user."+participantID+".chat.message.edited", evt)
		}
	} else if projectID != "" {
		p.sink("project."+projectID+".chat.message.edited", evt)
	}
}

// PublishChatMessageDeleted publishes a message-deleted event on the project and
// DM subjects so SSE subscribers can show the "[deleted]" placeholder.
func (p *eventBuilder) PublishChatMessageDeleted(_ context.Context, projectID, conversationKey string, evt ChatMessageDeletedEvent) {
	if strings.HasPrefix(conversationKey, "dm:") {
		for _, participantID := range dmUserParticipants(conversationKey) {
			p.sink("user."+participantID+".chat.message.deleted", evt)
		}
	} else if projectID != "" {
		p.sink("project."+projectID+".chat.message.deleted", evt)
	}
}

// PublishChatMessageReactions publishes a message-reactions event on the
// project or DM user subjects so SSE subscribers can update reaction chips in
// real time (ptone/scion#1039, design §3.5).
func (p *eventBuilder) PublishChatMessageReactions(_ context.Context, projectID, conversationKey string, evt ChatMessageReactionsEvent) {
	if strings.HasPrefix(conversationKey, "dm:") {
		for _, participantID := range dmUserParticipants(conversationKey) {
			p.sink("user."+participantID+".chat.message.reactions", evt)
		}
	} else if projectID != "" {
		p.sink("project."+projectID+".chat.message.reactions", evt)
	}
}

// PublishDMPromotedEvent publishes a DM-promoted event to each user participant
// of the DM on user.<id>.chat.dm.promoted.
func (p *eventBuilder) PublishDMPromotedEvent(_ context.Context, dmKey string, topic WebChatTopic) {
	evt := DMPromotedEvent{
		OldConversationKey: dmKey,
		NewTopic:           topic,
	}
	for _, userID := range dmUserParticipants(dmKey) {
		p.sink("user."+userID+".chat.dm.promoted", evt)
	}
}

// PublishChatDMLifecycleEvent publishes a DM lifecycle event to each user
// participant of the DM on user.<id>.chat.dm.lifecycle.
func (p *eventBuilder) PublishChatDMLifecycleEvent(_ context.Context, dmKey, action, conversationID string) {
	evt := ChatDMLifecycleEvent{
		ConversationKey: dmKey,
		ConversationID:  conversationID,
		Action:          action,
	}
	for _, userID := range dmUserParticipants(dmKey) {
		p.sink("user."+userID+".chat.dm.lifecycle", evt)
	}
}

// PublishChatScheduledEvent publishes a scheduled chat message change to its
// sender only, on user.<userID>.chat.scheduled.
func (p *eventBuilder) PublishChatScheduledEvent(_ context.Context, userID string, evt ChatScheduledEvent) {
	if userID == "" {
		return
	}
	p.sink("user."+userID+".chat.scheduled", evt)
}

// ChatStarsEvent is the content-free invalidation published on
// user.<id>.chat.stars when the user's starred messages changed.
type ChatStarsEvent struct {
	// Action is always "changed".
	Action string `json:"action"`
}

// PublishChatStarsChanged publishes a starred-messages invalidation to its
// owner only, on user.<userID>.chat.stars.
func (p *eventBuilder) PublishChatStarsChanged(_ context.Context, userID string) {
	if userID == "" {
		return
	}
	p.sink("user."+userID+".chat.stars", ChatStarsEvent{Action: "changed"})
}

// VoiceMemoryEvent is the content-free invalidation published on
// user.<id>.voice.memory when the user's saved voice memory or pause state
// changes (ptone/scion#12551). It never includes entry keys, values, or text.
type VoiceMemoryEvent struct {
	UserID        string `json:"user_id"`
	MemoryVersion int64  `json:"memory_version"`
	Reason        string `json:"reason"`
}

// PublishVoiceMemoryChanged publishes a content-free voice memory invalidation
// to its owner only, on user.<userID>.voice.memory.
func (p *eventBuilder) PublishVoiceMemoryChanged(_ context.Context, userID string, memoryVersion int64, reason string) {
	if userID == "" {
		return
	}
	p.sink("user."+userID+".voice.memory", VoiceMemoryEvent{
		UserID:        userID,
		MemoryVersion: memoryVersion,
		Reason:        reason,
	})
}

// InboxHint is a content-free invalidation hint published on
// user.<userID>.inbox when an inbox category changes.
type InboxHint struct {
	Category string `json:"category"`
	AgentID  string `json:"agentId,omitempty"`
	Activity string `json:"activity,omitempty"`
}

// PublishUserInboxHint publishes an inbox invalidation hint to its owner only,
// on user.<userID>.inbox.
func (p *eventBuilder) PublishUserInboxHint(_ context.Context, userID string, hint InboxHint) {
	if userID == "" {
		return
	}
	p.sink("user."+userID+".inbox", hint)
}

// ChatSendProgressStage constants for ChatSendProgressEvent.Stage.
const (
	ChatSendProgressResuming = "resuming"
	ChatSendProgressSending  = "sending"
)

// ChatSendProgressEvent is published on user.<userID>.send-progress while
// a chat send is auto-resuming a suspended agent before broker dispatch.
type ChatSendProgressEvent struct {
	ConversationKey string `json:"conversationKey"`
	IdempotencyKey  string `json:"idempotencyKey"`
	Stage           string `json:"stage"`
}

// PublishChatSendProgress publishes a transient auto-resume progress update to
// the sending user only, on user.<userID>.send-progress (outside user.<id>.chat.>
// so older web bundles that subscribe only to user.<id>.chat.> ignore it without
// triggering extra refetches).
func (p *eventBuilder) PublishChatSendProgress(_ context.Context, userID string, evt ChatSendProgressEvent) {
	if userID == "" || evt.IdempotencyKey == "" || evt.Stage == "" {
		return
	}
	p.sink("user."+userID+".send-progress", evt)
}

// PublishDispatchDone emits a slim completion event when a broker_dispatch row
// reaches terminal state. The subject broker.dispatch.<id>.done is what the
// originator subscribes to before writing intent (design §6.3).
func (p *eventBuilder) PublishDispatchDone(_ context.Context, dispatchID string) {
	p.sink("broker.dispatch."+dispatchID+".done", DispatchDoneEvent{
		DispatchID: dispatchID,
	})
}

// PublishRaw publishes an arbitrary event on the given subject. It is used by
// workstation features (e.g. image-pull progress) that emit ad-hoc SSE events
// not modeled by the typed Publish* methods.
func (p *eventBuilder) PublishRaw(subject string, data interface{}) {
	p.sink(subject, data)
}

// subjectMatchesPattern checks if a subject matches a NATS-style pattern.
// '*' matches exactly one token, '>' matches one or more remaining tokens.
// Tokens are dot-separated.
func subjectMatchesPattern(pattern, subject string) bool {
	patternParts := strings.Split(pattern, ".")
	subjectParts := strings.Split(subject, ".")

	for i, pp := range patternParts {
		if pp == ">" {
			// '>' matches one or more remaining tokens
			return i < len(subjectParts)
		}
		if i >= len(subjectParts) {
			return false
		}
		if pp == "*" {
			continue
		}
		if pp != subjectParts[i] {
			return false
		}
	}

	return len(patternParts) == len(subjectParts)
}
