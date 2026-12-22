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

package messages

import (
	"encoding/json"
	"strings"
)

// DeliveryIntro is the intro line prepended before the message envelope
// delimiters when delivering structured messages to agents.
const DeliveryIntro = "You are receiving a message from the orchestration system (read the scion-messaging skill before replying):"

// FirstDeliveryPreamble is prepended before DeliveryIntro on the first
// structured message ever delivered to an agent record, stating that the
// scion-messaging skill is required for operating in this environment and
// must be read before replying.
const FirstDeliveryPreamble = "IMPORTANT: This is your first message in this Scion environment. The scion-messaging skill is required for operating here and must be read before replying."

const (
	beginDelimiter = "---BEGIN SCION MESSAGE---"
	endDelimiter   = "---END SCION MESSAGE---"
)

// Hub-set sender metadata keys for a message from a project visitor (a user
// of a trusted external issuer, ptone/scion#4603). Only the hub sets them:
// the hub strips any client-supplied value (messaging.StripReservedMetadata)
// and sets all of them on a visitor's message, so the recipient agent can
// tell a visitor from a local user. The visitor's address (the message
// sender) is its account ID; these keys name the person.
const (
	// MetadataSenderVisitor is "true" on a message whose sender is a
	// project visitor.
	MetadataSenderVisitor = "sender_visitor"
	// MetadataSenderEmail is the visitor's email as verified by its issuer.
	MetadataSenderEmail = "sender_email"
	// MetadataSenderIssuer is the display name of the visitor's issuer.
	MetadataSenderIssuer = "sender_issuer"
	// MetadataSenderDisplay is the visitor's display label, as in
	// "alice@corp.example (visitor via idp.example)".
	MetadataSenderDisplay = "sender_display"
	// MetadataSenderWorkload is the workload class ("service" or "agent") on
	// a message whose sender is a linked federated workload account
	// (ptone/scion#10377). Absent on person visitors and local users.
	MetadataSenderWorkload = "sender_workload"
	// MetadataSenderKind is a Hub-stamped presentation-only metadata key
	// identifying a personal live-agent delegate sender ("live_agent",
	// ptone/scion#12181). Stripped at ingress on all client, agent, and
	// broker send paths; has zero authorization effect.
	MetadataSenderKind  = "sender_kind"
	SenderKindLiveAgent = "live_agent"
	// MetadataOnBehalfOf is Hub-stamped alongside MetadataSenderKind on a
	// personal-delegate message: the owning user's visible address
	// ("user:<name>", ptone/scion#12514). Stripped at ingress on all client,
	// agent, and broker send paths; has zero authorization effect.
	MetadataOnBehalfOf = "on_behalf_of"
)

// MetadataSenderTimezone is the IANA time zone name for a human sender, so
// the recipient agent can read times the sender mentions in the sender's own
// zone. Only the hub sets it: the hub strips any client-supplied value
// (messaging.StripReservedMetadata) and sets it from the sender's pinned user
// profile time zone, or — when no zone is pinned — from a validated IANA zone
// supplied by the sending client (in which case MetadataSenderTimezoneSource
// is set to SenderTimezoneSourceAuto). It is absent when neither is available
// and when the sender is not a human user.
const (
	MetadataSenderTimezone       = "sender_timezone"
	MetadataSenderTimezoneSource = "sender_timezone_source"
	SenderTimezoneSourceAuto     = "auto"
)

// Decision response metadata (design choices v4, 4.4): the hub sets these on
// the decision-response message it delivers to the asking agent and strips
// any client-supplied value (messaging.StripReservedMetadata).
const (
	MetadataDecisionKey        = "decision_key"
	MetadataDecisionVersion    = "decision_version"
	MetadataChoiceID           = "choice_id"
	MetadataDecisionProvenance = "decision_provenance"
	MetadataDecisionOtherText  = "decision_other_text"
	MetadataDecisionComment    = "decision_comment"
	// MetadataDecisionBatch and MetadataDecisionAnswers are set instead of the
	// five keys above on the response of a set submit (design choices v5,
	// 5.1): the batch id and a compact key@version=choiceId list (or JSON
	// entries on a dismissal, alongside MetadataDecisionDismissReason).
	MetadataDecisionBatch         = "decision_batch"
	MetadataDecisionAnswers       = "decision_answers"
	MetadataDecisionDismissReason = "decision_dismiss_reason"
	// MetadataDecisionOriginalAskerID and MetadataDecisionOriginalAskerName
	// are set when a decision-response for a deleted child agent is routed to
	// a supervising ancestor (ptone/scion#10983).
	MetadataDecisionOriginalAskerID   = "decision_original_asker_id"
	MetadataDecisionOriginalAskerName = "decision_original_asker_name"
)

// Reaction notice metadata (ptone/scion#1039, design §3.7): the hub sets these
// on pushed TypeReactionNotice deliveries and strips any client-supplied value
// (messaging.StripReservedMetadata).
const (
	MetadataReactionOp       = "reaction_op"
	MetadataReactionEmoji    = "reaction_emoji"
	MetadataReactionName     = "reaction_name"
	MetadataReactionTargetID = "reaction_target_id"
	MetadataReactionEventID  = "reaction_event_id"
)

// deliveryMetadataAllowlist defines the metadata keys that are forwarded to
// agents during delivery. Platform-specific keys (e.g. telegram_chat_id) are
// excluded to avoid leaking implementation details.
//
// "channel" and "thread_id" duplicate first-class fields on deliveryMessage
// but are included here for completeness — callers may set them as metadata
// instead of (or in addition to) the top-level fields.
var deliveryMetadataAllowlist = map[string]bool{
	"RE-to":            true,
	"mention_source":   true,
	"mention_position": true,
	"channel":          true,
	"thread_id":        true,
	"system_category":  true,
	// ptone/scion#2257 (design auto-offload-large-dm §4.2 item 3): hub-set
	// only — messaging.OffloadForDelivery deletes any client-supplied value
	// and sets these itself only when it offloads. Adding them here lets the
	// switch-OFF (legacy) renderer show them; it does NOT add them to
	// internalMetadataKeys, which would hide them from the switch-ON hub
	// envelope instead.
	"body_offloaded": true,
	"body_chars":     true,
	"body_sha256":    true,
	// ptone/scion#4603: hub-set only (see MetadataSenderVisitor).
	MetadataSenderVisitor:  true,
	MetadataSenderEmail:    true,
	MetadataSenderIssuer:   true,
	MetadataSenderDisplay:  true,
	MetadataSenderWorkload: true,
	MetadataSenderKind:     true,
	MetadataOnBehalfOf:     true,
	// Hub-set only (see MetadataSenderTimezone).
	MetadataSenderTimezone:       true,
	MetadataSenderTimezoneSource: true,
	// Hub-set only (see MetadataDecisionKey).
	MetadataDecisionKey:               true,
	MetadataDecisionVersion:           true,
	MetadataChoiceID:                  true,
	MetadataDecisionProvenance:        true,
	MetadataDecisionOtherText:         true,
	MetadataDecisionComment:           true,
	MetadataDecisionBatch:             true,
	MetadataDecisionAnswers:           true,
	MetadataDecisionDismissReason:     true,
	MetadataDecisionOriginalAskerID:   true,
	MetadataDecisionOriginalAskerName: true,
	// Hub-set only (see MetadataReactionOp).
	MetadataReactionOp:       true,
	MetadataReactionEmoji:    true,
	MetadataReactionName:     true,
	MetadataReactionTargetID: true,
	MetadataReactionEventID:  true,
}

// deliveryMessage is the subset of StructuredMessage fields delivered to the agent.
// The recipient and version fields are stripped to save tokens.
type deliveryMessage struct {
	Timestamp   string            `json:"timestamp"`
	MessageID   string            `json:"message_id,omitempty"`
	Sender      string            `json:"sender"`
	Recipients  string            `json:"recipients,omitempty"`
	Msg         string            `json:"msg"`
	Type        string            `json:"type"`
	Urgent      bool              `json:"urgent,omitempty"`
	Broadcasted bool              `json:"broadcasted,omitempty"`
	Attachments []string          `json:"attachments,omitempty"`
	Channel     string            `json:"channel,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// FormatForDelivery formats a structured message for delivery to an agent via tmux.
// If the message has plain=true, only the raw msg text is returned.
// The recipient and version fields are stripped before delivery.
func FormatForDelivery(msg *StructuredMessage) string {
	if msg.Plain {
		return msg.Msg
	}

	allowTriggerCategory := msg.Type == TypeSystem && msg.Sender == "trigger" && msg.SenderID == "TRIGGER"
	dm := deliveryMessage{
		Timestamp:   msg.Timestamp,
		MessageID:   msg.StoredMessageID,
		Sender:      msg.Sender,
		Recipients:  msg.Recipients,
		Msg:         msg.Msg,
		Type:        msg.Type,
		Urgent:      msg.Urgent,
		Broadcasted: msg.Broadcasted,
		Attachments: msg.Attachments,
		Channel:     msg.Channel,
		Metadata:    filterMetadataForDelivery(msg.Metadata, allowTriggerCategory),
	}

	jsonBytes, err := json.MarshalIndent(dm, "", "  ")
	if err != nil {
		// Fallback to plain text if JSON marshaling fails
		return msg.Msg
	}

	return DeliveryIntro + "\n\n" + beginDelimiter + "\n" + string(jsonBytes) + "\n" + endDelimiter
}

// filterMetadata returns a copy of m containing only the keys in
// deliveryMetadataAllowlist (excluding hub-minted system_category="trigger").
// Returns nil when no keys match.
func filterMetadata(m map[string]string) map[string]string {
	return filterMetadataForDelivery(m, false)
}

func filterMetadataForDelivery(m map[string]string, allowTriggerCategory bool) map[string]string {
	var filtered map[string]string
	for k, v := range m {
		if !deliveryMetadataAllowlist[k] {
			continue
		}
		if k == "system_category" && strings.EqualFold(strings.TrimSpace(v), SystemCategoryTrigger) && !allowTriggerCategory {
			continue
		}
		if filtered == nil {
			filtered = make(map[string]string)
		}
		filtered[k] = v
	}
	return filtered
}
