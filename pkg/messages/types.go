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

// Package messages defines structured message types for the Scion messaging system.
package messages

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"
)

// Schema version for the structured message format.
const Version = 1

// Maximum length of the Msg field in characters for outbound messages.
const MaxMessageLength = 16000

// Maximum size of the Msg field in bytes.
const MaxMsgSize = 64 * 1024 // 64KB

// Maximum number of attachments.
const MaxAttachments = 10

// Maximum number of metadata entries.
const MaxMetadataEntries = 32

// Maximum size of a single metadata key in bytes.
const MaxMetadataKeySize = 256

// Maximum size of a single metadata value in bytes.
const MaxMetadataValueSize = 4 * 1024 // 4KB

// AttachmentsMetadataKey is the StructuredMessage.Metadata key carrying the
// JSON-encoded attachment refs of a message's attachments. It is used by
// pkg/hub for internal transport and must be stripped before logging.
const AttachmentsMetadataKey = "attachments"

// Maximum length of the Channel field.
const MaxChannelLength = 64

// channelRegexp validates that a channel name contains only alphanumeric characters and hyphens.
var channelRegexp = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)

// IsValidChannel returns true if the channel name matches the channel regex.
func IsValidChannel(ch string) bool {
	return channelRegexp.MatchString(ch)
}

// Message type constants (closed enum).
//
// TypeAssistantReply is retired: it was the harness's automatic end-of-turn
// transcript mirror. It stays valid so historical rows keep validating and
// rendering; the hub drops new outbound sends of it.
const (
	TypeInstruction    = "instruction"
	TypeInputNeeded    = "input-needed"
	TypeStateChange    = "state-change"
	TypeAssistantReply = "assistant-reply" // retired; see above
	TypeGroupSet       = "group-set"
	TypeMention        = "mention"
	TypeSystem         = "system"

	// TypeChat is used for human-to-human messages in shared threads and DMs.
	// These messages are persisted with recipient "thread:<topicUUID>" or
	// "user:<email>" and are never dispatched to an agent.
	//
	// type:chat audit (W2 checklist):
	//   (a) Dispatch path: the broker inbound handler (handlers_broker_inbound.go)
	//       routes by topic (project+agent slug), not by type. deliverToAgent and
	//       deliverToUser in messagebroker.go pass type through without switching
	//       on it. Human-to-human messages use recipient prefix "thread:" or
	//       "user:", never "agent:", so they never enter the agent dispatch path.
	//   (b) Visibility: the message-envelope visibility field has been removed
	//       (all messages are now shown unconditionally).
	//   (c) Plugin Publish/Validate: broker plugins (broker_plugin.go) relay
	//       StructuredMessage via RPC without checking the Type field. The only
	//       type validation is in StructuredMessage.Validate(), and chat is now
	//       in validTypes. No plugin Publish or Validate method rejects unknown types.
	TypeChat = "chat"

	// TypeReply is used when a user replies to a specific message. It carries
	// reply-to metadata (e.g. RE-to) so that agents can see the context of
	// what was replied to. Mapped to text/request in the envelope taxonomy
	// (same as TypeInstruction — a reply to an agent is still a request).
	TypeReply = "reply"

	// TypeDecisionPrompt is an agent message that carries one or more
	// decisions (choices.go). TypeDecisionResponse records an answer to one
	// of them. Both are hub-minted: see IsHubMintedType.
	TypeDecisionPrompt   = "decision-prompt"
	TypeDecisionResponse = "decision-response"

	// TypeSecretRequest is an agent message asking a user to supply one or
	// more agent-scoped secrets. TypeSecretResponse notifies the agent when
	// a request is fulfilled or dismissed. Both are hub-minted: see
	// IsHubMintedType.
	TypeSecretRequest  = "secret-request"
	TypeSecretResponse = "secret-response"

	// TypeCommandRequest is an agent message proposing a command for a named
	// human to approve and run in their execution container. TypeCommandResponse
	// delivers the run outcome back to the requesting agent. Both are hub-minted:
	// see IsHubMintedType.
	TypeCommandRequest  = "command-request"
	TypeCommandResponse = "command-response"

	// TypeReaction is a hub-minted conversation history entry recording an
	// emoji reaction add or remove on a native chat message (ptone/scion#1039).
	// Hub-minted: see IsHubMintedType.
	TypeReaction = "reaction"

	// TypeReactionNotice is a hub-minted per-recipient agent notice recording
	// an emoji reaction add or remove on a message the recipient sent or got
	// (ptone/scion#1039). Hub-minted: see IsHubMintedType.
	TypeReactionNotice = "reaction-notice"
)

// IsHubMintedType reports whether t is a message type only the hub may set.
// Every client send path must reject a caller-supplied type for which it
// returns true.
func IsHubMintedType(t string) bool {
	return t == TypeDecisionPrompt || t == TypeDecisionResponse ||
		t == TypeSecretRequest || t == TypeSecretResponse ||
		t == TypeCommandRequest || t == TypeCommandResponse ||
		t == TypeReaction || t == TypeReactionNotice
}

// System message category constants identify the origin of a system message.
const (
	SystemCategoryScheduler      = "scheduler"
	SystemCategoryPortForward    = "port-forward"
	SystemCategoryDeliveryFailed = "delivery-failed"
	// SystemCategoryDeliveryDeferred marks the notice sent to an agent
	// sender when the migration gate (design agent-reincarnate §3.7)
	// deferred their message instead of dispatching it — distinct from
	// SystemCategoryDeliveryFailed: the message was saved, not dropped.
	SystemCategoryDeliveryDeferred = "delivery-deferred"
	// SystemCategoryDeliveryUnconfirmed marks the notice sent to an agent
	// sender when a message row expired in dispatch_state="pending" without
	// dispatch confirmation (ptone/scion#7405): delivery may already have
	// occurred, so the sender should check before resending.
	SystemCategoryDeliveryUnconfirmed = "delivery-unconfirmed"
	// SystemCategoryArtifactReview marks the notice sent to an artifact's
	// owner when a review version of the artifact was published.
	SystemCategoryArtifactReview = "artifact-review"
	// SystemCategoryArtifactOwnershipTransferred marks the notice sent to an
	// artifact's new and former owner agents when its ownership is transferred.
	SystemCategoryArtifactOwnershipTransferred = "artifact-ownership-transferred"
	// SystemCategoryTrigger marks a system event delivered by an event trigger.
	SystemCategoryTrigger = "trigger"
)

// validTypes is the set of valid message types.
var validTypes = map[string]bool{
	TypeInstruction:      true,
	TypeInputNeeded:      true,
	TypeStateChange:      true,
	TypeAssistantReply:   true,
	TypeGroupSet:         true,
	TypeMention:          true,
	TypeSystem:           true,
	TypeChat:             true,
	TypeReply:            true,
	TypeDecisionPrompt:   true,
	TypeDecisionResponse: true,
	TypeSecretRequest:    true,
	TypeSecretResponse:   true,
	TypeCommandRequest:   true,
	TypeCommandResponse:  true,
	TypeReaction:         true,
	TypeReactionNotice:   true,
}

// StructuredMessage represents a formatted Scion message.
type StructuredMessage struct {
	Version     int    `json:"version"`
	Timestamp   string `json:"timestamp"`
	Sender      string `json:"sender"`
	SenderID    string `json:"sender_id,omitempty"`
	Recipient   string `json:"recipient,omitempty"`
	RecipientID string `json:"recipient_id,omitempty"`
	// Recipients is hub-internal group fan-out bookkeeping; never serialized
	// on the wire or accepted from client JSON.
	Recipients  string `json:"-"`
	Msg         string `json:"msg"`
	Type        string `json:"type"`
	Plain       bool   `json:"plain,omitempty"`
	Urgent      bool   `json:"urgent,omitempty"`
	Broadcasted bool   `json:"broadcasted,omitempty"`
	// ObserverOnly is hub-internal loop prevention for observer copies; never
	// serialized on the wire or accepted from client JSON.
	ObserverOnly bool              `json:"-"`
	Status       string            `json:"status,omitempty"`
	Attachments  []string          `json:"attachments,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	// Channel is the hub-computed delivery channel (target spoke ID, including
	// reply affinity). Never client-set on agent/user message ingress.
	Channel        string `json:"channel,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	// Conversation carries the resolved conversation metadata for broker
	// plugin routing (surface, external_ref, parent_ref, display_name, kind).
	Conversation *Conversation `json:"conversation,omitempty"`

	// ConversationAsserted records that ConversationID was NAMED BY THE CALLER
	// and authorized, rather than derived by the hub from message fields.
	// Hub-internal provenance: it is never rendered into the agent envelope and
	// never accepted from request JSON. Consumers must branch on this, never on
	// ConversationID != "" — non-emptiness only means "already resolved upstream".
	ConversationAsserted bool `json:"-"`

	// ArtifactRefsAdmitted records that the hub's admission step set the
	// "artifacts" metadata value (ptone/scion#3222): the references were
	// checked against the sender's own credential. Hub-internal like
	// ConversationAsserted: never rendered, never accepted from request
	// JSON. A consumer that persists references must require it and drop
	// the value otherwise.
	ArtifactRefsAdmitted bool `json:"-"`

	// StoredMessageID, when set, is the id of the row the sending handler
	// already stored for this message (ptone/scion#4596, decision D2): the
	// persisting subscriber then runs only its post-persist steps and stores
	// no second row. Hub-internal like ConversationAsserted: never rendered,
	// never accepted from request JSON. Empty means the subscriber persists
	// the message as before.
	StoredMessageID string `json:"-"`

	// PersistMessageID and PersistCreatedAt, when set, are the id and the
	// creation time the sending handler chose for the row the persisting
	// subscriber stores for this message. The handler has already reported
	// them to the sender and to observers (the receipt's message_id, the
	// published Timestamp), so the stored row must carry the same values.
	// Hub-internal like StoredMessageID: never rendered, never accepted from
	// request JSON. Empty or zero means the subscriber picks its own.
	PersistMessageID string    `json:"-"`
	PersistCreatedAt time.Time `json:"-"`

	// PersistReplyToMessageID, when set, is the validated parent message ID
	// (UUID in the same conversation) that the sending handler authorized for
	// this message, handed to the persisting broker subscriber so the stored
	// row and web chat extension preserve the reply link. Hub-internal like
	// PersistMessageID: never rendered, never accepted from request JSON.
	PersistReplyToMessageID string `json:"-"`

	// MentionedUserIDs, when set, are the resolved human project member IDs
	// @mentioned in a thread message that the sending handler already computed
	// so the persisting subscriber can record mention rows before publishing
	// SSE without re-querying project members. Hub-internal like
	// PersistMessageID: never rendered, never accepted from request JSON.
	MentionedUserIDs []string `json:"-"`

	// AttachmentDeliveries are the attachments stored as artifacts, bound to
	// a stored message, that the hub delivers into the recipient agent's
	// home with this dispatch (ptone/scion#4596). Set by the hub's send path
	// after binding, from references it built itself; never read from a
	// request, never serialized, and cleared on observer copies.
	AttachmentDeliveries []AttachmentDelivery `json:"-"`

	// AttachmentPlan is the per-recipient plan of AttachmentDeliveries,
	// set by the hub at the render site; the dispatcher issues download
	// capabilities from it (ptone/scion#4596). Hub-internal, never
	// serialized.
	AttachmentPlan []AttachmentPlanEntry `json:"-"`

	// AttachmentMounts names, for an entry of Attachments that is a
	// container path inside a shared dir (a legacy attachment staged into
	// the scratchpad, ptone/scion#5827), the shared dir it is in,
	// keyed by that path. The rendered envelope tags such an entry with its
	// mount, so a recipient can tell a path in a shared dir from one in its
	// home. Set by the hub's send path only; never read from a request,
	// never serialized.
	AttachmentMounts map[string]string `json:"-"`

	// Event carries the structured EventBody JSON for TypeSystem deliveries
	// (such as trigger fires) through the legacy StructuredMessage path.
	Event json.RawMessage `json:"event,omitempty"`

	// DeliveryText is the fully rendered agent-facing envelope, produced by
	// the hub. When set, the broker delivers it verbatim and performs no
	// formatting. Phase 13 deletes this field along with the rest of
	// StructuredMessage.
	DeliveryText string `json:"delivery_text,omitempty"`
}

// Conversation carries the resolved conversation metadata on a
// StructuredMessage for broker plugin routing (Phase 11).
type Conversation struct {
	Surface     string `json:"surface,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	ParentRef   string `json:"parent_ref,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
}

// LogTypeOther is what LogType returns for a type outside the closed enum.
const LogTypeOther = "other"

// LogType returns t when it is in the closed enum and LogTypeOther
// otherwise. A message type can arrive as caller free text (the outbound DM
// path only defaults an empty one), so log lines carry LogType(t) to keep
// the value bounded and caller-independent (ptone/scion#4827).
func LogType(t string) string {
	if validTypes[t] {
		return t
	}
	return LogTypeOther
}

// ValidateType returns an error if the message type is not in the closed enum.
func ValidateType(t string) error {
	if !validTypes[t] {
		return fmt.Errorf("invalid message type %q: must be one of: instruction, input-needed, state-change, assistant-reply, group-set, mention, system", t)
	}
	return nil
}

// Validate checks the structured message for correctness.
func (m *StructuredMessage) Validate() error {
	if m.Version != Version {
		return fmt.Errorf("unsupported message version %d (expected %d)", m.Version, Version)
	}
	if m.Msg == "" {
		return fmt.Errorf("msg field is required")
	}
	if len([]rune(m.Msg)) > MaxMessageLength {
		return fmt.Errorf("message exceeds %d character limit (current: %d chars). Consider splitting into multiple messages using multiple scion message invocations", MaxMessageLength, len([]rune(m.Msg)))
	}
	if len(m.Msg) > MaxMsgSize {
		return fmt.Errorf("msg exceeds maximum size of %d bytes", MaxMsgSize)
	}
	if err := ValidateType(m.Type); err != nil {
		return err
	}
	if m.Sender == "" {
		return fmt.Errorf("sender is required")
	}
	if m.Recipient == "" {
		return fmt.Errorf("recipient is required")
	}
	if len(m.Attachments) > MaxAttachments {
		return fmt.Errorf("too many attachments: %d (max %d)", len(m.Attachments), MaxAttachments)
	}
	if len(m.Metadata) > MaxMetadataEntries {
		return fmt.Errorf("too many metadata entries: %d (max %d)", len(m.Metadata), MaxMetadataEntries)
	}
	for k, v := range m.Metadata {
		if len(k) > MaxMetadataKeySize {
			return fmt.Errorf("metadata key %q... exceeds maximum size of %d bytes", k[:32], MaxMetadataKeySize)
		}
		if len(v) > MaxMetadataValueSize {
			return fmt.Errorf("metadata value for key %q exceeds maximum size of %d bytes", k, MaxMetadataValueSize)
		}
	}
	if m.Channel != "" {
		if len(m.Channel) > MaxChannelLength {
			return fmt.Errorf("channel exceeds maximum length of %d characters", MaxChannelLength)
		}
		if !channelRegexp.MatchString(m.Channel) {
			return fmt.Errorf("channel %q contains invalid characters: must be alphanumeric or hyphens", m.Channel)
		}
	}
	return nil
}

// NewGroupSet creates a group-set message delivered to each member of a group.
func NewGroupSet(sender, recipient, msg, recipients string) *StructuredMessage {
	m := &StructuredMessage{
		Version:    Version,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Sender:     sender,
		Recipient:  recipient,
		Msg:        msg,
		Type:       TypeGroupSet,
		Recipients: recipients,
	}
	return m
}

// NewInstruction creates a new instruction message with standard defaults.
func NewInstruction(sender, recipient, msg string) *StructuredMessage {
	return &StructuredMessage{
		Version:   Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    sender,
		Recipient: recipient,
		Msg:       msg,
		Type:      TypeInstruction,
	}
}

// NewNotification creates a new notification message (state-change or input-needed).
func NewNotification(sender, recipient, msg, msgType string) *StructuredMessage {
	return &StructuredMessage{
		Version:   Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    sender,
		Recipient: recipient,
		Msg:       msg,
		Type:      msgType,
	}
}

// NewMention creates a mention notification message.
// mentionSource identifies who the primary recipient of the original message was
// (e.g., "agent:agent-a" or "group[sender,agent:a,agent:b]").
func NewMention(sender, recipient, msg, mentionSource string) *StructuredMessage {
	return &StructuredMessage{
		Version:   Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    sender,
		Recipient: recipient,
		Msg:       msg,
		Type:      TypeMention,
		Metadata: map[string]string{
			"mention_source":   mentionSource,
			"mention_position": "body",
		},
	}
}

// NewSystemMessage creates a new system-originated message with a category.
// The category is stored in metadata["system_category"] for downstream consumers.
func NewSystemMessage(sender, recipient, msg, category string) *StructuredMessage {
	return &StructuredMessage{
		Version:   Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    sender,
		Recipient: recipient,
		Msg:       msg,
		Type:      TypeSystem,
		Metadata:  map[string]string{"system_category": category},
	}
}

// logMetadataSkipKeys lists metadata keys that are internal transport
// mechanisms and should never appear in log output. Defense-in-depth:
// even if a new call site forgets to strip the key after consuming it,
// LogAttrs will not emit it.
var logMetadataSkipKeys = map[string]bool{
	AttachmentsMetadataKey:      true, // internal attachment-ref transport; see pkg/hub/attachments_agent.go
	"command_run_reason":        true, // private to approver and asking agent (design §4.9, §15)
	"command_run_output_status": true, // private to approver and asking agent (design §4.9, §15)
}

// MaxLogContentBytes bounds the message_content attribute emitted by LogAttrs
// so large message bodies never emit oversized log lines that stall log
// pipelines or exceed Cloud Logging entry limits (ptone/scion#10624).
const MaxLogContentBytes = 1024

// MaxLogAttrValueBytes bounds each non-content string attribute value emitted
// by LogAttrs (such as sender, recipient, recipients, channel, IDs, and meta_*
// values) so oversized fields cannot produce unbounded log lines
// (ptone/scion#10653).
const MaxLogAttrValueBytes = 256

// MaxLogAttrKeyBytes bounds each metadata key emitted as a meta_<key>
// attribute by LogAttrs (ptone/scion#10653).
const MaxLogAttrKeyBytes = 64

// MaxLogMetaTotalBytes bounds the combined byte length of all emitted meta_*
// attribute keys and values in a single LogAttrs call (ptone/scion#10653).
const MaxLogMetaTotalBytes = 1024

const (
	logContentTruncatedSuffix = "...[truncated]"
	logAttrKeyTruncatedSuffix = "_trunc"
)

// truncateLogWithSuffix returns s unchanged when len(s) <= maxBytes; otherwise
// it returns a UTF-8 rune-aligned prefix of s of at most maxBytes bytes (empty
// when maxBytes <= 0) followed by suffix.
func truncateLogWithSuffix(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return suffix
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// truncateLogContent returns s unchanged when len(s) <= maxBytes; otherwise it
// returns a UTF-8 rune-aligned prefix of s of at most maxBytes bytes (empty
// when maxBytes <= 0) followed by logContentTruncatedSuffix.
func truncateLogContent(s string, maxBytes int) string {
	return truncateLogWithSuffix(s, maxBytes, logContentTruncatedSuffix)
}

// truncateLogAttrKey bounds a metadata key name using an alphanumeric/underscore
// suffix so truncated slog field keys remain safe for structured logging
// backends (such as Cloud Logging, BigQuery, and Elasticsearch).
func truncateLogAttrKey(k string, maxBytes int) string {
	return truncateLogWithSuffix(k, maxBytes, logAttrKeyTruncatedSuffix)
}

// LogAttrs returns slog attributes for structured logging of this message.
func (m *StructuredMessage) LogAttrs() []any {
	// Pre-allocate for base attributes plus emitted metadata entries, capped
	// against MaxLogMetaTotalBytes so untrusted metadata maps cannot force an
	// unbounded slice allocation.
	const maxEmittedMetaEntries = MaxLogMetaTotalBytes / len("meta_")
	metaCap := 0
	if len(m.Metadata) > 0 {
		n := min(len(m.Metadata), maxEmittedMetaEntries)
		metaCap = n * 2
		if len(m.Metadata) > n {
			metaCap += 4 // meta_truncated + meta_omitted_count
		}
	}
	attrs := make([]any, 0, 18+metaCap)
	attrs = append(attrs,
		"sender", truncateLogContent(m.Sender, MaxLogAttrValueBytes),
		"recipient", truncateLogContent(m.Recipient, MaxLogAttrValueBytes),
		"msg_type", truncateLogContent(m.Type, MaxLogAttrValueBytes),
	)
	if m.Type == TypeCommandRequest || m.Type == TypeCommandResponse {
		// Command request messages embed the proposed script in their Markdown
		// fallback body, and command response messages may embed a shared
		// output tail; never emit either to slog (ptone/scion#9278 G7/S9/S12).
		attrs = append(attrs,
			"message_content_omitted", true,
			"message_content_len", len(m.Msg),
		)
	} else if len(m.Msg) > MaxLogContentBytes {
		attrs = append(attrs,
			"message_content", truncateLogContent(m.Msg, MaxLogContentBytes),
			"message_content_truncated", true,
			"message_content_len", len(m.Msg),
		)
	} else {
		attrs = append(attrs, "message_content", m.Msg)
	}
	attrs = append(attrs,
		"urgent", m.Urgent,
		"broadcasted", m.Broadcasted,
		"plain", m.Plain,
	)
	if m.SenderID != "" {
		attrs = append(attrs, "sender_id", truncateLogContent(m.SenderID, MaxLogAttrValueBytes))
	}
	if m.RecipientID != "" {
		attrs = append(attrs, "recipient_id", truncateLogContent(m.RecipientID, MaxLogAttrValueBytes))
	}
	if m.Recipients != "" {
		attrs = append(attrs, "recipients", truncateLogContent(m.Recipients, MaxLogAttrValueBytes))
	}
	if m.Channel != "" {
		attrs = append(attrs, "channel", truncateLogContent(m.Channel, MaxLogAttrValueBytes))
	}
	if m.ConversationID != "" {
		attrs = append(attrs, "conversation_id", truncateLogContent(m.ConversationID, MaxLogAttrValueBytes))
	}
	if len(m.Metadata) > 0 {
		metaKeys := make([]string, 0, len(m.Metadata))
		for k := range m.Metadata {
			if logMetadataSkipKeys[k] {
				continue
			}
			metaKeys = append(metaKeys, k)
		}
		slices.Sort(metaKeys)
		metaBytes := 0
		omitted := 0
		for i, k := range metaKeys {
			mk := "meta_" + truncateLogAttrKey(k, MaxLogAttrKeyBytes)
			mv := truncateLogContent(m.Metadata[k], MaxLogAttrValueBytes)
			entryBytes := len(mk) + len(mv)
			if metaBytes+entryBytes > MaxLogMetaTotalBytes {
				omitted = len(metaKeys) - i
				break
			}
			metaBytes += entryBytes
			attrs = append(attrs, mk, mv)
		}
		if omitted > 0 {
			attrs = append(attrs,
				"meta_truncated", true,
				"meta_omitted_count", omitted,
			)
		}
	}
	return attrs
}

// SenderPrefix returns the type prefix for a sender identity string.
// For example, "user:alice" returns "user", "agent:code-reviewer" returns "agent".
func SenderPrefix(identity string) string {
	for i, c := range identity {
		if c == ':' {
			return identity[:i]
		}
	}
	return identity
}

// AttachmentDelivery names one attachment stored as an artifact, bound to
// message MessageID, for delivery into a recipient agent's home
// (ptone/scion#4596). Hub-internal: it travels only in process.
type AttachmentDelivery struct {
	ArtifactID string
	MessageID  string
	Name       string
	MimeType   string
	Size       int64
	SHA256     string
}

// Attachment plan states (ptone/scion#4596): what the hub decided, for one
// recipient, about one attachment of a message it dispatches.
const (
	// AttachmentDeliverable: the recipient reads the attachment and its
	// broker can receive it; the envelope lists InboxPath.
	AttachmentDeliverable = "deliverable"
	// AttachmentUndeliverableRuntime: the recipient reads the attachment
	// but its broker cannot receive attachments; the envelope says so.
	AttachmentUndeliverableRuntime = "undeliverable_runtime"
	// AttachmentWithheld: the recipient may not read the attachment; it is
	// not mentioned to the recipient at all.
	AttachmentWithheld = "withheld"
)

// AttachmentPlanEntry is the hub's decision for one attachment and one
// recipient (ptone/scion#4596). Hub-internal: it travels only in process.
type AttachmentPlanEntry struct {
	Delivery AttachmentDelivery
	// InboxPath is where the file lands in the recipient's home,
	// ~/.scion/inbox/<message-id>/<name>, with the hub-reduced name. Set
	// for every state but withheld.
	InboxPath string
	// Name is the hub-reduced file name.
	Name  string
	State string
}

// WireAttachment is one attachment of a message request the hub sends to
// a broker (ptone/scion#4596): the file the broker downloads from URL,
// verifies (size, sha256) and writes to Path in the agent's home before it
// delivers the message text. An entry without URL is reported to the agent
// as not delivered.
type WireAttachment struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Mime   string `json:"mime,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Path   string `json:"path"`
	URL    string `json:"url,omitempty"`
}
