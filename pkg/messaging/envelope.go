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

package messaging

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// ---------- MessageKind ----------

// MessageKind distinguishes text, lifecycle events, and chat reactions.
type MessageKind string

const (
	KindText     MessageKind = "text"
	KindEvent    MessageKind = "event"
	KindReaction MessageKind = "reaction"
)

// validMessageKinds enumerates all accepted MessageKind values.
var validMessageKinds = map[MessageKind]bool{
	KindText:     true,
	KindEvent:    true,
	KindReaction: true,
}

// ValidateMessageKind returns an error if k is not a recognised kind.
func ValidateMessageKind(k MessageKind) error {
	if !validMessageKinds[k] {
		return fmt.Errorf("invalid message kind %q: must be one of: text, event, reaction", k)
	}
	return nil
}

// ---------- TextIntent ----------

// TextIntent captures what the sender wants from the recipient.
type TextIntent string

const (
	IntentInform   TextIntent = "inform"
	IntentRequest  TextIntent = "request"
	IntentQuestion TextIntent = "question"
)

// validTextIntents enumerates all accepted TextIntent values.
var validTextIntents = map[TextIntent]bool{
	IntentInform:   true,
	IntentRequest:  true,
	IntentQuestion: true,
}

// ValidateTextIntent returns an error if i is not a recognised intent.
func ValidateTextIntent(i TextIntent) error {
	if !validTextIntents[i] {
		return fmt.Errorf("invalid text intent %q: must be one of: inform, request, question", i)
	}
	return nil
}

// ---------- EventType ----------

// EventType is a closed enum of lifecycle events.
type EventType string

const (
	EventAgentStateChanged            EventType = "agent.state-changed"
	EventAgentInputNeeded             EventType = "agent.input-needed"
	EventDeliveryFailed               EventType = "delivery.failed"
	EventScheduleFired                EventType = "schedule.fired"
	EventPortExposed                  EventType = "port.exposed"
	EventArtifactReview               EventType = "artifact.review"
	EventArtifactOwnershipTransferred EventType = "artifact.ownership-transferred"
	EventWebhookReceived              EventType = "webhook.received"
	EventTriggerFired                 EventType = "trigger.fired"
)

// validEventTypes enumerates all accepted EventType values.
var validEventTypes = map[EventType]bool{
	EventAgentStateChanged:            true,
	EventAgentInputNeeded:             true,
	EventDeliveryFailed:               true,
	EventScheduleFired:                true,
	EventPortExposed:                  true,
	EventArtifactReview:               true,
	EventArtifactOwnershipTransferred: true,
	EventWebhookReceived:              true,
	EventTriggerFired:                 true,
}

// ValidateEventType returns an error if t is not a recognised event type.
func ValidateEventType(t EventType) error {
	if !validEventTypes[t] {
		return fmt.Errorf("invalid event type %q: must be one of: agent.state-changed, agent.input-needed, delivery.failed, schedule.fired, port.exposed, artifact.review, artifact.ownership-transferred, webhook.received, trigger.fired", t)
	}
	return nil
}

// ---------- PrincipalRef ----------

// PrincipalRef identifies the sender or an addressee.
// Format: "user:<id>", "agent:<id>", or "system:<component>".
type PrincipalRef string

// validPrincipalPrefixes lists the allowed prefix kinds for a PrincipalRef.
var validPrincipalPrefixes = map[string]bool{
	"user":   true,
	"agent":  true,
	"system": true,
}

// MaxPrincipalRefLength is the maximum allowed length for a PrincipalRef.
const MaxPrincipalRefLength = 512

// ValidatePrincipalRef returns an error if ref is not well-formed.
func ValidatePrincipalRef(ref PrincipalRef) error {
	s := string(ref)
	if len(s) > MaxPrincipalRefLength {
		return fmt.Errorf("principal ref exceeds maximum length of %d characters",
			MaxPrincipalRefLength)
	}
	idx := strings.IndexByte(s, ':')
	if idx < 1 {
		return fmt.Errorf("invalid principal ref %q: must be kind:id (e.g. user:alice)", ref)
	}
	prefix := s[:idx]
	id := s[idx+1:]
	if !validPrincipalPrefixes[prefix] {
		return fmt.Errorf("invalid principal ref prefix %q in %q: must be one of: user, agent, system", prefix, ref)
	}
	if id == "" {
		return fmt.Errorf("invalid principal ref %q: id part must not be empty", ref)
	}
	return nil
}

// PrincipalKind returns the kind portion of a PrincipalRef (e.g. "user").
func (p PrincipalRef) PrincipalKind() string {
	s := string(p)
	idx := strings.IndexByte(s, ':')
	if idx < 0 {
		return s
	}
	return s[:idx]
}

// PrincipalID returns the id portion of a PrincipalRef (e.g. "alice").
func (p PrincipalRef) PrincipalID() string {
	s := string(p)
	idx := strings.IndexByte(s, ':')
	if idx < 0 {
		return ""
	}
	return s[idx+1:]
}

// ---------- AddressedVia ----------

// AddressedVia records how an addressee was selected.
type AddressedVia string

const (
	ViaExplicit     AddressedVia = "explicit"      // --to flag
	ViaBodyMention  AddressedVia = "body-mention"  // @mention in body
	ViaDefaultAgent AddressedVia = "default-agent" // conversation's default agent
	ViaDirect       AddressedVia = "direct"        // other participant in DM
)

// validAddressedVia enumerates all accepted AddressedVia values.
var validAddressedVia = map[AddressedVia]bool{
	ViaExplicit:     true,
	ViaBodyMention:  true,
	ViaDefaultAgent: true,
	ViaDirect:       true,
}

// ValidateAddressedVia returns an error if v is not a recognised value.
func ValidateAddressedVia(v AddressedVia) error {
	if !validAddressedVia[v] {
		return fmt.Errorf("invalid addressed-via %q: must be one of: explicit, body-mention, default-agent, direct", v)
	}
	return nil
}

// ---------- DeliveryState ----------

// DeliveryState tracks per-addressee delivery.
type DeliveryState string

const (
	DeliveryPending   DeliveryState = "pending"
	DeliveryDelivered DeliveryState = "delivered"
	DeliveryFailed    DeliveryState = "failed"
)

// validDeliveryStates enumerates all accepted DeliveryState values.
var validDeliveryStates = map[DeliveryState]bool{
	DeliveryPending:   true,
	DeliveryDelivered: true,
	DeliveryFailed:    true,
}

// ValidateDeliveryState returns an error if s is not a recognised state.
func ValidateDeliveryState(s DeliveryState) error {
	if !validDeliveryStates[s] {
		return fmt.Errorf("invalid delivery state %q: must be one of: pending, delivered, failed", s)
	}
	return nil
}

// ---------- EventBody ----------

// MaxExternalPayloadInlineBytes bounds inline external payload content carried
// in the agent delivery envelope (16 KiB, §8.3). Larger payloads are truncated
// to valid UTF-8 on a rune boundary with Truncated=true.
const MaxExternalPayloadInlineBytes = 16 * 1024

// EventSource identifies the source of an event in an EventBody (§8.3).
type EventSource struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// EventTriggerRef identifies the trigger definition that delivered an event (§8.3).
type EventTriggerRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// EventScheduleRef identifies the schedule that delivered a schedule.fired event (§8.3, §8.4).
type EventScheduleRef struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	EventID string `json:"event_id,omitempty"`
	FireAt  string `json:"fire_at,omitempty"`
}

// EventReplyTo identifies the originating chat conversation, optional thread,
// and message projected from a chat trigger event's stored facts snapshot so
// the recipient agent can reply through normal messaging (T1, #10796).
type EventReplyTo struct {
	ConversationID string `json:"conversation_id"`
	ThreadID       string `json:"thread_id,omitempty"`
	MessageID      string `json:"message_id"`
}

// Canonical integrity-verification labels for ExternalPayload.Verified (§8.1a, §8.3; Stage 3 §4.3).
const (
	ExternalVerifiedScionV1                   = "scion-v1"
	ExternalVerifiedHubToken                  = "hub-token"
	ExternalVerifiedGitHubV1                  = "github-v1"
	ExternalVerifiedStripeV1                  = "stripe-v1"
	ExternalVerifiedHMACSHA256Body            = "hmac-sha256-body"
	ExternalVerifiedGitHubHMACSHA256Projected = "github-hmac-sha256+projected"
	ExternalVerifiedJiraHMACSHA256            = "jira-hmac-sha256"
	ExternalVerifiedUnverified                = "unverified"
)

// ChatHistoryEntry is one preceding conversation message carried in
// ExternalPayload.History for chat-source triggers (ptone/scion#10794, H1).
// Carries trigger_chat-scope fields only: no message_id and no principal IDs.
type ChatHistoryEntry struct {
	SenderKind  string   `json:"sender_kind"`
	SenderSlug  string   `json:"sender_slug"`
	CreatedAt   string   `json:"created_at"`
	Body        string   `json:"body"`
	Attachments []string `json:"attachments,omitempty"`
}

// ExternalPayload carries integrity-verified external data inside an EventBody (§8.3).
type ExternalPayload struct {
	Verified            string              `json:"verified"`
	Truncated           bool                `json:"truncated,omitempty"`
	Bytes               int                 `json:"bytes"`
	JSON                json.RawMessage     `json:"json,omitempty"`
	Text                string              `json:"text,omitempty"`
	History             *[]ChatHistoryEntry `json:"history,omitempty"`
	HistoryOmittedCount int                 `json:"history_omitted_count,omitempty"`
}

// NewExternalPayload constructs an ExternalPayload capped at
// MaxExternalPayloadInlineBytes (16 KiB). Bodies <= 16 KiB that are valid JSON
// are carried in JSON; bodies > 16 KiB set Truncated=true and carry the first
// 16 KiB cut on a valid UTF-8 rune boundary in Text.
func NewExternalPayload(verified string, body []byte) *ExternalPayload {
	ext := &ExternalPayload{
		Verified: verified,
		Bytes:    len(body),
	}
	if len(body) == 0 {
		return ext
	}
	if len(body) <= MaxExternalPayloadInlineBytes {
		if json.Valid(body) {
			cp := make(json.RawMessage, len(body))
			copy(cp, body)
			ext.JSON = cp
			return ext
		}
		ext.Text = truncateUTF8Bytes(body, MaxExternalPayloadInlineBytes)
		return ext
	}
	ext.Truncated = true
	ext.Text = truncateUTF8Bytes(body, MaxExternalPayloadInlineBytes)
	return ext
}

// NewTruncatedExternalPayload constructs an ExternalPayload for an overflow
// body stored out of line (§8): Truncated is always true, Bytes records the
// full original payload size (N), and Text carries up to the first 16 KiB
// (MaxExternalPayloadInlineBytes) cut on a valid UTF-8 rune boundary.
func NewTruncatedExternalPayload(verified string, prefix []byte, totalBytes int) *ExternalPayload {
	if totalBytes < len(prefix) {
		totalBytes = len(prefix)
	}
	return &ExternalPayload{
		Verified:  verified,
		Truncated: true,
		Bytes:     totalBytes,
		Text:      truncateUTF8Bytes(prefix, MaxExternalPayloadInlineBytes),
	}
}

func truncateUTF8Bytes(b []byte, maxBytes int) string {
	if maxBytes <= 0 || len(b) == 0 {
		return ""
	}
	if len(b) <= maxBytes && utf8.Valid(b) {
		return string(b)
	}
	limit := len(b)
	if limit > maxBytes {
		limit = maxBytes
		start := limit - 1
		for start > 0 && limit-start < utf8.UTFMax && !utf8.RuneStart(b[start]) {
			start--
		}
		if r, width := utf8.DecodeRune(b[start:limit]); r == utf8.RuneError && width == 1 && b[start] >= utf8.RuneSelf {
			limit = start
		}
	}
	s := string(b[:limit])
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
		for len(s) > maxBytes {
			_, size := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		}
	}
	return s
}

// EventBody carries the payload for an event-kind message.
type EventBody struct {
	Type    EventType `json:"type"`
	Subject string    `json:"subject,omitempty"` // e.g. "agent:builder"
	Status  string    `json:"status,omitempty"`  // e.g. "COMPLETED"
	Reason  string    `json:"reason,omitempty"`  // for delivery.failed
	URL     string    `json:"url,omitempty"`     // for port.exposed

	// Additive Stage 1 / Stage 2 / Stage 3 trigger and schedule event fields (§8.3, S2 §5.4, §5.7, Stage 3 §4.3):
	EventID       string              `json:"event_id,omitempty"`
	FireID        string              `json:"fire_id,omitempty"`
	EventType     string              `json:"event_type,omitempty"`
	Source        *EventSource        `json:"source,omitempty"`
	Trigger       *EventTriggerRef    `json:"trigger,omitempty"`
	Schedule      *EventScheduleRef   `json:"schedule,omitempty"`
	Attributes    map[string]string   `json:"attributes,omitempty"`
	Lists         map[string][]string `json:"lists,omitempty"`
	TemplatedVars []string            `json:"templated_vars,omitempty"`
	External      *ExternalPayload    `json:"external_payload,omitempty"`
	Facts         json.RawMessage     `json:"facts,omitempty"`
	ReplyTo       *EventReplyTo       `json:"reply_to,omitempty"`
}

// Validate checks that the EventBody has a valid Type.
func (e *EventBody) Validate() error {
	return ValidateEventType(e.Type)
}

// ---------- AttachmentRef ----------

// AttachmentRef identifies an attached file.
type AttachmentRef struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
	// Mount names the shared dir Path is in (for example "scratchpad"),
	// for a path that is valid only in a container that mounts that shared
	// dir. Empty for a path in the recipient's own home or workspace.
	Mount string `json:"mount,omitempty"`
}

// ---------- Message (new envelope) ----------

// Message is the new envelope format replacing StructuredMessage.
// It separates kind (text vs event) from intent (what the sender wants)
// and event type (what happened), fixing the mixed-concern type enum.
type Message struct {
	ID             string       `json:"id"`
	ConversationID string       `json:"conversation_id"`
	ReplyToID      *string      `json:"reply_to_id,omitempty"`
	From           PrincipalRef `json:"from"`
	Kind           MessageKind  `json:"kind"`

	// Exactly one populated per Kind.
	Intent *TextIntent `json:"intent,omitempty"` // Kind == text
	Event  *EventBody  `json:"event,omitempty"`  // Kind == event

	Body        string            `json:"body"`
	Attachments []AttachmentRef   `json:"attachments,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Urgent      bool              `json:"urgent,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
}

// validateStructural checks every Message invariant that does not depend on
// persistence identity: From, Kind, kind/intent mutual exclusivity.
// This is the shared core; Validate() adds the ID requirement on top.
func (m *Message) validateStructural() error {
	if err := ValidatePrincipalRef(m.From); err != nil {
		return fmt.Errorf("invalid from: %w", err)
	}
	if err := ValidateMessageKind(m.Kind); err != nil {
		return err
	}

	// Kind/intent mutual exclusivity.
	switch m.Kind {
	case KindText:
		if m.Intent == nil {
			return fmt.Errorf("text message must have intent set")
		}
		if err := ValidateTextIntent(*m.Intent); err != nil {
			return err
		}
		if m.Event != nil {
			return fmt.Errorf("text message must not have event body")
		}
	case KindEvent:
		if m.Event == nil {
			return fmt.Errorf("event message must have event body set")
		}
		if err := m.Event.Validate(); err != nil {
			return fmt.Errorf("invalid event body: %w", err)
		}
		if m.Intent != nil {
			return fmt.Errorf("event message must not have intent")
		}
	case KindReaction:
		if m.Intent != nil {
			return fmt.Errorf("reaction message must not have intent")
		}
		if m.Event != nil {
			return fmt.Errorf("reaction message must not have event body")
		}
	}

	// Validate metadata limits.
	if len(m.Metadata) > messages.MaxMetadataEntries {
		return fmt.Errorf("metadata exceeds maximum entries (%d > %d)", len(m.Metadata), messages.MaxMetadataEntries)
	}
	for k, v := range m.Metadata {
		if len(k) > messages.MaxMetadataKeySize {
			return fmt.Errorf("metadata key exceeds maximum size (%d > %d)", len(k), messages.MaxMetadataKeySize)
		}
		if len(v) > messages.MaxMetadataValueSize {
			return fmt.Errorf("metadata value exceeds maximum size (%d > %d)", len(v), messages.MaxMetadataValueSize)
		}
	}

	return nil
}

// Validate checks internal consistency of a Message, including that a
// persisted ID is set. This is the post-persistence entry point.
//
// NOTE: Validate() currently has zero non-test callers. The only call path
// through the structural checks is validateMessageContent →
// validateStructural. Validate is retained as the type's public contract
// for post-persistence contexts; its dead-code state is tracked.
func (m *Message) Validate() error {
	if m.ID == "" {
		return fmt.Errorf("message id is required")
	}
	return m.validateStructural()
}

// ---------- Addressee ----------

// Addressee records a resolved target for message delivery.
type Addressee struct {
	MessageID     string        `json:"message_id"`
	PrincipalKind string        `json:"principal_kind"` // "user" or "agent"
	PrincipalID   string        `json:"principal_id"`
	Via           AddressedVia  `json:"via"`
	DeliveryState DeliveryState `json:"delivery_state"`
	FailureReason *string       `json:"failure_reason,omitempty"`
}

// Validate checks that the Addressee has valid fields.
func (a *Addressee) Validate() error {
	if a.MessageID == "" {
		return fmt.Errorf("addressee message_id is required")
	}
	if a.PrincipalKind != "user" && a.PrincipalKind != "agent" && a.PrincipalKind != "delegate" {
		return fmt.Errorf("addressee principal_kind must be user, agent, or delegate, got %q", a.PrincipalKind)
	}
	if a.PrincipalID == "" {
		return fmt.Errorf("addressee principal_id is required")
	}
	if err := ValidateAddressedVia(a.Via); err != nil {
		return err
	}
	if err := ValidateDeliveryState(a.DeliveryState); err != nil {
		return err
	}
	return nil
}
