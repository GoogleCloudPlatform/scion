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

package voiceproto

import (
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// TypeAnswerSource is the server-to-client envelope that attributes a spoken
// direct answer to the verified Hub records it was grounded on. It is
// additive: a client receives it only after negotiating
// SubprotocolV1Recall.
const TypeAnswerSource MessageType = "answer.source"

// SubprotocolV1Recall is the WebSocket subprotocol a client advertises to
// accept answer.source and to let the Hub declare the read-only recall tool to
// the provider. It implies everything SubprotocolV1FeedTimeZone implies. A Hub
// that does not grant it (experiment off, provider without recall support)
// selects an older subprotocol; the recall tool is then never declared and no
// answer.source is ever sent.
const SubprotocolV1Recall = "scion.voice.v1.recall"

// Bounds for answer.source fields.
const (
	MaxAnswerSources       = 5
	MaxSourceLabelLen      = 200
	MaxSourceMentions      = 8
	MaxSourceMentionLen    = 80
	MaxSourceLifecycleLen  = 64
	maxAnswerSourceRefLen  = 32
	maxAnswerSourceNameLen = 128
)

// AnswerSourceState is the verification state of an answer's sources.
type AnswerSourceState string

// Answer source states. checking is the only non-terminal state; a terminal
// state is idempotent per utterance_id and a late checking after a terminal
// state must be ignored by the client.
const (
	AnswerSourceChecking           AnswerSourceState = "checking"
	AnswerSourceVerified           AnswerSourceState = "verified"
	AnswerSourceUnverifiedFallback AnswerSourceState = "unverified_fallback"
	AnswerSourceUnavailable        AnswerSourceState = "unavailable"
	AnswerSourceUnavailableHere    AnswerSourceState = "unavailable_here"
	AnswerSourceReadFailed         AnswerSourceState = "read_failed"
	AnswerSourceAmbiguous          AnswerSourceState = "ambiguous"
	AnswerSourceAccessChanged      AnswerSourceState = "access_changed"
	AnswerSourceLookupTimeout      AnswerSourceState = "lookup_timeout"
)

// Valid reports whether s is a defined state.
func (s AnswerSourceState) Valid() bool {
	switch s {
	case AnswerSourceChecking, AnswerSourceVerified, AnswerSourceUnverifiedFallback,
		AnswerSourceUnavailable, AnswerSourceUnavailableHere, AnswerSourceReadFailed,
		AnswerSourceAmbiguous, AnswerSourceAccessChanged, AnswerSourceLookupTimeout:
		return true
	}
	return false
}

// Terminal reports whether s ends the checking sequence.
func (s AnswerSourceState) Terminal() bool { return s.Valid() && s != AnswerSourceChecking }

// CarriesSources reports whether a message in state s may list sources.
// Unavailable, access-changed and timeout states never carry source details,
// so a revoked or unreadable source cannot be enumerated through them.
func (s AnswerSourceState) CarriesSources() bool {
	return s == AnswerSourceVerified || s == AnswerSourceUnverifiedFallback
}

// AnswerKind classifies what an answer was grounded on.
type AnswerKind string

// Answer kinds.
const (
	AnswerKindRecall   AnswerKind = "recall"
	AnswerKindStatus   AnswerKind = "status"
	AnswerKindMixed    AnswerKind = "mixed"
	AnswerKindDirect   AnswerKind = "direct"
	AnswerKindProjects AnswerKind = "projects"
	// AnswerKindInbox is a Scion Inbox summary. It is sent only to clients
	// that negotiated CapabilityInboxReadV1.
	AnswerKindInbox AnswerKind = "inbox"
)

// Valid reports whether k is a defined kind.
func (k AnswerKind) Valid() bool {
	return k == AnswerKindRecall || k == AnswerKindStatus || k == AnswerKindMixed ||
		k == AnswerKindDirect || k == AnswerKindProjects || k == AnswerKindInbox
}

// AnswerReason refines an unavailable answer.source. It is a closed,
// content-free enum.
type AnswerReason string

// Answer reasons.
const (
	// AnswerReasonUnavailableHere: the read is not offered to this caller here
	// (feature off, wrong credential, old client, reply queue mismatch).
	AnswerReasonUnavailableHere AnswerReason = "unavailable_here"
	// AnswerReasonReadFailed: the read was allowed but could not be completed.
	AnswerReasonReadFailed AnswerReason = "read_failed"
	// AnswerReasonAmbiguous: the request needs a clarification before a read.
	AnswerReasonAmbiguous AnswerReason = "ambiguous"
)

// Valid reports whether r is a defined reason.
func (r AnswerReason) Valid() bool {
	return r == AnswerReasonUnavailableHere || r == AnswerReasonReadFailed || r == AnswerReasonAmbiguous
}

// InboxGroupCount is one group of an Inbox answer.
type InboxGroupCount struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Count  int    `json:"count"`
	Capped bool   `json:"capped"`
}

// AnswerInbox is the closed Inbox projection carried by an answer.source with
// answer_kind "inbox". It has no field for ids, previews or links.
type AnswerInbox struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Partial     bool              `json:"partial"`
	Complete    bool              `json:"complete"`
	Total       int               `json:"total"`
	TotalCapped bool              `json:"total_capped"`
	Href        string            `json:"href"`
	Groups      []InboxGroupCount `json:"groups"`
}

func (a AnswerInbox) validate() error {
	if a.GeneratedAt.IsZero() {
		return errors.New("generated_at is required")
	}
	if a.Href != recall.InboxHref {
		return errors.New("invalid href")
	}
	if a.Total < 0 || a.Total > recall.MaxInboxCount {
		return errors.New("total out of range")
	}
	ids := recall.InboxGroupIDs()
	if len(a.Groups) != len(ids) {
		return fmt.Errorf("groups must hold exactly %d entries", len(ids))
	}
	for i, g := range a.Groups {
		if g.ID != string(ids[i]) {
			return fmt.Errorf("groups[%d]: unexpected id", i)
		}
		if !recall.InboxGroupState(g.State).Valid() {
			return fmt.Errorf("groups[%d]: invalid state", i)
		}
		if g.Count < 0 || g.Count > recall.MaxInboxCount {
			return fmt.Errorf("groups[%d]: count out of range", i)
		}
		if g.State != string(recall.InboxStateOK) && (g.Count != 0 || g.Capped) {
			return fmt.Errorf("groups[%d]: a group that was not checked carries no count", i)
		}
	}
	return nil
}

// SourceKind is the record type behind one answer source.
type SourceKind string

// Source kinds.
const (
	SourceKindReply     SourceKind = "reply"
	SourceKindSent      SourceKind = "sent"
	SourceKindLifecycle SourceKind = "lifecycle"
	SourceKindAssistant SourceKind = "assistant"
	SourceKindHub       SourceKind = "hub"
)

// Heard states for a reply source.
const (
	HeardPlayed         = "played"
	HeardUnheard        = "unheard"
	HeardDismissed      = "dismissed"
	HeardExpiredUnheard = "expired_unheard"
)

// Delivery states for a sent source.
const (
	DeliverySent             = "sent"
	DeliveryFailed           = "failed"
	DeliveryPending          = "pending"
	DeliveryUnknownNoReceipt = "unknown_no_receipt"
)

// SourceLifecycle is a Hub lifecycle observation for a lifecycle source. It
// says nothing about whether any report or task is finished.
type SourceLifecycle struct {
	Phase      string    `json:"phase"`
	Activity   string    `json:"activity,omitempty"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
	Stale      bool      `json:"stale,omitempty"`
}

// SourceCardRef names the feed card or caption span a source corresponds to.
// The client resolves it against its own feed; the Hub never supplies a link.
type SourceCardRef struct {
	MessageID string     `json:"message_id,omitempty"`
	SpanID    string     `json:"span_id,omitempty"`
	Kind      SourceKind `json:"kind"`
}

// AnswerSource is one verified record an answer was grounded on.
type AnswerSource struct {
	Ref        string           `json:"ref"`
	Kind       SourceKind       `json:"kind"`
	Label      string           `json:"label"`
	Agent      string           `json:"agent,omitempty"`
	Project    string           `json:"project,omitempty"`
	RecordedAt time.Time        `json:"recorded_at,omitzero"`
	Mentions   []string         `json:"mentions,omitempty"`
	Lifecycle  *SourceLifecycle `json:"lifecycle,omitempty"`
	Delivery   string           `json:"delivery,omitempty"`
	Heard      string           `json:"heard,omitempty"`
	// VerifiedLink is true when the reply was tied to the outbound request it
	// answers by the fail-closed parent check.
	VerifiedLink bool           `json:"verified_link,omitempty"`
	CardRef      *SourceCardRef `json:"card_ref,omitempty"`
}

// AnswerAskUpdate names the destination of the "Ask for an update" action.
// The client never supplies a destination back; the Hub holds it.
type AnswerAskUpdate struct {
	ActionID string `json:"action_id"`
	Label    string `json:"label"`
}

// AnswerSourceMessage attributes a direct answer to its verified sources. It
// is never a send receipt: tool.result stays send-only and a direct answer
// never produces a Sent or Accepted card.
type AnswerSourceMessage struct {
	V           int               `json:"v"`
	Type        MessageType       `json:"type"`
	Epoch       uint64            `json:"epoch"`
	UtteranceID string            `json:"utterance_id"`
	RequestID   string            `json:"request_id,omitempty"`
	State       AnswerSourceState `json:"state"`
	AnswerKind  AnswerKind        `json:"answer_kind,omitempty"`
	Sources     []AnswerSource    `json:"sources,omitempty"`
	MemoryUsed  []memory.UsedRef  `json:"memory_used,omitempty"`
	AskUpdate   *AnswerAskUpdate  `json:"ask_update,omitempty"`
	// Reason refines an unavailable state (additive; omitted otherwise).
	Reason AnswerReason `json:"reason,omitempty"`
	// Inbox is present only for answer_kind "inbox" in a state that carries
	// sources (additive; omitted otherwise).
	Inbox *AnswerInbox `json:"inbox,omitempty"`
	AsOf  time.Time    `json:"as_of,omitzero"`
}

func (m AnswerSourceMessage) MessageType() MessageType { return TypeAnswerSource }
func (m AnswerSourceMessage) Version() int             { return m.V }

func (m AnswerSourceMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeAnswerSource); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.UtteranceID == "" {
		return errors.New("utterance_id is required")
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id exceeds max length %d", MaxIdentifierLen)
	}
	if !m.State.Valid() {
		return fmt.Errorf("invalid answer source state %q", m.State)
	}
	if m.AnswerKind != "" && !m.AnswerKind.Valid() {
		return fmt.Errorf("invalid answer_kind %q", m.AnswerKind)
	}
	if m.Reason != "" {
		if !m.Reason.Valid() {
			return fmt.Errorf("invalid reason %q", m.Reason)
		}
		if m.State != AnswerSourceUnavailable {
			return fmt.Errorf("state %q must not carry a reason", m.State)
		}
	}
	if m.Inbox != nil {
		if m.AnswerKind != AnswerKindInbox || !m.State.CarriesSources() {
			return errors.New("inbox is only valid for a verified inbox answer")
		}
		if err := m.Inbox.validate(); err != nil {
			return fmt.Errorf("inbox: %w", err)
		}
	} else if m.AnswerKind == AnswerKindInbox && m.State.CarriesSources() {
		return errors.New("inbox answer requires an inbox object")
	}
	if m.State.Terminal() && m.AsOf.IsZero() {
		return errors.New("as_of is required for a terminal state")
	}
	if len(m.Sources) > MaxAnswerSources {
		return fmt.Errorf("sources exceeds max %d", MaxAnswerSources)
	}
	if len(m.Sources) > 0 && !m.State.CarriesSources() {
		return fmt.Errorf("state %q must not carry sources", m.State)
	}
	seen := make(map[string]bool, len(m.Sources))
	for i, s := range m.Sources {
		if err := s.validate(); err != nil {
			return fmt.Errorf("sources[%d]: %w", i, err)
		}
		if seen[s.Ref] {
			return fmt.Errorf("sources[%d]: duplicate ref %q", i, s.Ref)
		}
		seen[s.Ref] = true
	}
	if len(m.MemoryUsed) > memory.MaxUsedRefs {
		return fmt.Errorf("memory_used exceeds max %d", memory.MaxUsedRefs)
	}
	if len(m.MemoryUsed) > 0 && !m.State.CarriesSources() {
		return fmt.Errorf("state %q must not carry memory_used", m.State)
	}
	seenMem := make(map[string]bool, len(m.MemoryUsed))
	for i, mu := range m.MemoryUsed {
		if err := mu.Validate(); err != nil {
			return fmt.Errorf("memory_used[%d]: %w", i, err)
		}
		if seenMem[mu.EntryID] {
			return fmt.Errorf("memory_used[%d]: duplicate entry_id %q", i, mu.EntryID)
		}
		seenMem[mu.EntryID] = true
	}
	if m.AskUpdate != nil {
		if m.State == AnswerSourceChecking {
			return errors.New("ask_update is not allowed while checking")
		}
		if m.AskUpdate.ActionID == "" || len(m.AskUpdate.ActionID) > MaxIdentifierLen {
			return errors.New("ask_update.action_id is required and bounded")
		}
		if m.AskUpdate.Label == "" || len(m.AskUpdate.Label) > MaxSourceLabelLen {
			return errors.New("ask_update.label is required and bounded")
		}
	}
	return nil
}

func (s AnswerSource) validate() error {
	if s.Ref == "" || len(s.Ref) > maxAnswerSourceRefLen {
		return errors.New("ref is required and bounded")
	}
	switch s.Kind {
	case SourceKindReply, SourceKindSent, SourceKindLifecycle, SourceKindAssistant, SourceKindHub:
	default:
		return fmt.Errorf("invalid kind %q", s.Kind)
	}
	if s.Label == "" || len(s.Label) > MaxSourceLabelLen {
		return errors.New("label is required and bounded")
	}
	if len(s.Agent) > maxAnswerSourceNameLen || len(s.Project) > maxAnswerSourceNameLen {
		return errors.New("agent/project exceeds max length")
	}
	if s.Kind != SourceKindLifecycle && s.RecordedAt.IsZero() {
		return errors.New("recorded_at is required for non-lifecycle sources")
	}
	if len(s.Mentions) > MaxSourceMentions {
		return fmt.Errorf("mentions exceeds max %d", MaxSourceMentions)
	}
	for _, mention := range s.Mentions {
		if mention == "" || len(mention) > MaxSourceMentionLen {
			return errors.New("mention is required and bounded")
		}
	}
	if (s.Kind == SourceKindLifecycle) != (s.Lifecycle != nil) {
		return errors.New("lifecycle is required for, and only for, lifecycle sources")
	}
	if s.Lifecycle != nil {
		if s.Lifecycle.Phase == "" || len(s.Lifecycle.Phase) > MaxSourceLifecycleLen || len(s.Lifecycle.Activity) > MaxSourceLifecycleLen {
			return errors.New("lifecycle phase/activity invalid")
		}
	}
	switch s.Heard {
	case "", HeardPlayed, HeardUnheard, HeardDismissed, HeardExpiredUnheard:
	default:
		return fmt.Errorf("invalid heard %q", s.Heard)
	}
	if s.Heard != "" && s.Kind != SourceKindReply {
		return errors.New("heard is only valid for reply sources")
	}
	switch s.Delivery {
	case "", DeliverySent, DeliveryFailed, DeliveryPending, DeliveryUnknownNoReceipt:
	default:
		return fmt.Errorf("invalid delivery %q", s.Delivery)
	}
	if s.Delivery != "" && s.Kind != SourceKindSent {
		return errors.New("delivery is only valid for sent sources")
	}
	if s.VerifiedLink && s.Kind != SourceKindReply {
		return errors.New("verified_link is only valid for reply sources")
	}
	if s.CardRef != nil {
		switch s.CardRef.Kind {
		case SourceKindReply, SourceKindSent:
			if s.CardRef.MessageID == "" || len(s.CardRef.MessageID) > MaxIdentifierLen {
				return errors.New("card_ref.message_id is required and bounded")
			}
			if s.CardRef.SpanID != "" {
				return errors.New("card_ref.span_id is only valid for assistant sources")
			}
		case SourceKindAssistant:
			if s.CardRef.SpanID == "" || len(s.CardRef.SpanID) > MaxIdentifierLen {
				return errors.New("card_ref.span_id is required and bounded")
			}
			if s.CardRef.MessageID != "" {
				return errors.New("card_ref.message_id is not valid for assistant sources")
			}
		default:
			return fmt.Errorf("invalid card_ref.kind %q", s.CardRef.Kind)
		}
	}
	return nil
}
