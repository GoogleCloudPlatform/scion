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

package rulefacts

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// MessageInput carries the in-flight envelope fields needed by FromMessage
// without importing pkg/messages, pkg/messaging, or pkg/store.
//
// Origin trust invariant (contract v1 §3.3a): callers MUST populate Sender,
// SenderID, and IsBridgeSender from the authenticated principal or hub-stamped
// row, NEVER from untrusted request fields.
//
// Body invariant (contract v1 §3.2a): for policy units, callers MUST pass the
// UNTRUNCATED evaluated input (the composite intro+prompt for E1/E2, or the
// delivered copy body for mention copies) together with BodySource set;
// FromMessage and Project compute message.bytes and message.body_truncated
// against MaxBodyBytes (16 KiB). Callers build pre-persist policy Facts
// (empty ID, BodySourceEvaluatedInput or BodySourceCopyBody) and post-persist
// trigger Facts (non-empty ID, BodySourcePersisted) separately, because
// BodySource belongs to Facts rather than to the projection scope.
type MessageInput struct {
	// Persisted identity (present for post-persist trigger_chat; empty for pre-persist policy scopes).
	ID        string
	CreatedAt time.Time

	// Legacy StructuredMessage envelope fields.
	// Sender and SenderID MUST come from the authenticated principal or hub-stamped row (v1 §3.3a).
	Type        string
	Sender      string
	SenderID    string
	Recipient   string
	Broadcasted bool
	Status      string
	// Body is the untruncated evaluated input / copy body / persisted body (v1 §3.2a).
	Body       string
	HasChoices bool
	Urgent     bool
	Metadata   map[string]string
	EventJSON  []byte

	// Derived counts & source metadata.
	BodySource       BodySource
	AttachmentCount  int
	ArtifactCount    int
	InteractionCount int
	// IsBridgeSender MUST be set only from hub-verified bridge identity, never request fields (v1 §3.3a).
	IsBridgeSender bool

	// Pre-built ends and mentions (no I/O inside pkg/rulefacts).
	SenderEnd    *End
	RecipientEnd *End
	Mentions     MentionsFacts

	// Reaction carries structured reaction metadata for Type == "reaction"
	// (and "reaction-notice" when P4 lands; Amendment A4 §1.1, §1.3).
	Reaction *ReactionInput

	// Addressee carries the hub-resolved addressee for a chat trigger message.
	// Resolution lives in the hub emitter; rulefacts validates Basis and carries the struct.
	Addressee *AddresseeFacts
}

// ReactionInput carries structured reaction metadata extracted by the caller
// from a hub-minted reaction entry (Amendment A4 §1.1, §1.3).
type ReactionInput struct {
	Type            ReactionType
	Emoji           string
	EmojiName       string
	TargetMessageID string
}

// ConversationInfo carries already-loaded conversation metadata for FromMessage.
//
// C4 (working copy §0a): pass nil to FromMessage for notification-style
// deliveries with no conversation row; the conversation block is then omitted
// in every scope. When non-nil, Kind MUST be a closed ent enum value ("direct"
// | "group") and Surface MUST be a closed ent surface enum value; empty or
// unknown values return an error.
//
// ProjectID invariant (A2/F-1): callers MUST populate ProjectID from the
// CONVERSATION row, NEVER from the message row. Direct-message conversations
// are global (empty ProjectID); on agent-to-agent DMs the message row can carry
// the target's project ID, which would recreate the A2 cross_project leak.
type ConversationInfo struct {
	Ref string
	ID  string
	// Kind is a closed enum ("direct" | "group", matching pkg/ent/schema/conversation.go).
	// rulefacts performs no normalisation or case folding; mapping hub spellings is the hub adapter's job (R2/R4).
	Kind                  string
	Surface               string // closed enum: "native" | "discord" | "slack" | "telegram" | "gchat" | "teams"
	ProjectID             string
	ThreadID              string
	DefaultAgentID        string
	AgentCount            int
	UserCount             int
	AgentParticipantIDs   []string
	UserParticipantIDs    []string
	UnmentionedAgentSlugs []string
}

// DeliveryInfo carries delivery routing metadata for FromMessage.
type DeliveryInfo struct {
	Surface      string // closed enum: agent_to_user | agent_to_conversation | agent_dm | group_post | group_set | mention_fanout | mention_delivery | web_chat | broadcast
	Via          string // closed enum: explicit | body-mention | default-agent | direct
	Copy         bool
	CrossProject bool
	Delegated    bool
}

// AgentInput carries already-loaded agent row fields for EndFromAgentWithLookup (no pkg/store import).
type AgentInput struct {
	ID            string
	Slug          string
	Name          string
	ProjectID     string
	CreatedByKind string
	CreatedByID   string
	RootUserID    string
	Labels        map[string]string
}

// AppliedConfigInput carries already-loaded AgentAppliedConfig provenance fields.
type AppliedConfigInput struct {
	TemplateID   string
	TemplateHash string
}

// UserInput carries already-loaded user row fields for EndFromUser (no pkg/store import).
type UserInput struct {
	ID          string
	Slug        string
	DisplayName string
	ProjectID   string
	Labels      map[string]string
}

// EndFromAgentWithLookup constructs a typed End from already-loaded agent data
// and a live template slug lookup callback that distinguishes
// TemplateLookupOK, TemplateLookupNotFound, and TemplateLookupError (v1 §3.3b).
//
// When lookup is nil, Attributes.Template is left unset and
// Attributes.TemplateLookup is set to TemplateLookupError so provenance never
// falsely claims not_found when no lookup was performed.
func EndFromAgentWithLookup(a AgentInput, applied *AppliedConfigInput, lookup func() (string, TemplateLookupStatus)) End {
	end := End{
		Kind:       EndKindAgent,
		ID:         a.ID,
		Slug:       a.Slug,
		ProjectID:  a.ProjectID,
		RootUserID: a.RootUserID,
		Attributes: EndAttributes{
			Name:   a.Name,
			Labels: cloneStringMap(a.Labels),
		},
	}
	if a.CreatedByKind != "" || a.CreatedByID != "" {
		end.CreatedBy = &PrincipalRef{
			Kind: a.CreatedByKind,
			ID:   a.CreatedByID,
		}
	}
	if applied != nil {
		end.Attributes.TemplateID = applied.TemplateID
		end.Attributes.TemplateVersion = applied.TemplateHash
	}
	if lookup == nil {
		end.Attributes.TemplateLookup = TemplateLookupError
	} else {
		slug, status := lookup()
		switch status {
		case TemplateLookupOK:
			if slug == "" {
				end.Attributes.TemplateLookup = TemplateLookupNotFound
			} else {
				end.Attributes.Template = slug
				end.Attributes.TemplateLookup = TemplateLookupOK
			}
		case TemplateLookupNotFound:
			end.Attributes.TemplateLookup = TemplateLookupNotFound
		default:
			end.Attributes.TemplateLookup = TemplateLookupError
		}
	}
	return end
}

// EndFromUser constructs a typed End from already-loaded user data (v1 §4.1).
func EndFromUser(u UserInput) End {
	return End{
		Kind:      EndKindUser,
		ID:        u.ID,
		Slug:      u.Slug,
		ProjectID: u.ProjectID,
		Attributes: EndAttributes{
			Name:   u.DisplayName,
			Labels: cloneStringMap(u.Labels),
		},
	}
}

// TruncateBodyUTF8 truncates body to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune, returning the truncated string, original byte length,
// and whether truncation occurred.
func TruncateBodyUTF8(body string, maxBytes int) (string, int, bool) {
	origBytes := len(body)
	if maxBytes < 0 {
		maxBytes = 0
	}
	if origBytes <= maxBytes {
		return body, origBytes, false
	}
	end := maxBytes
	start := end
	for start > 0 && end-start < utf8.UTFMax && !utf8.RuneStart(body[start]) {
		start--
	}
	if start < end {
		r, size := utf8.DecodeRuneInString(body[start:])
		if r != utf8.RuneError && start+size > maxBytes {
			end = start
		}
	}
	return body[:end], origBytes, true
}

// Closed-enum validation tables (contract v1 §3.1, §3.2, §3.2a, §3.3b).
var (
	validMessageKinds = map[MessageKind]bool{
		KindText:     true,
		KindEvent:    true,
		KindReaction: true,
	}

	validReactionTypes = map[ReactionType]bool{
		ReactionTypeAdded:   true,
		ReactionTypeRemoved: true,
		ReactionTypeNotice:  true,
	}

	validAddresseeBases = map[string]bool{
		AddresseeBasisDMPeer:       true,
		AddresseeBasisMention:      true,
		AddresseeBasisDefaultAgent: true,
		AddresseeBasisNone:         true,
	}

	validMessageTypes = map[string]bool{
		"instruction":       true,
		"input-needed":      true,
		"state-change":      true,
		"assistant-reply":   true,
		"group-set":         true,
		"mention":           true,
		"system":            true,
		"chat":              true,
		"reply":             true,
		"decision-prompt":   true,
		"decision-response": true,
		"secret-request":    true,
		"secret-response":   true,
		"command-request":   true,
		"command-response":  true,
		"reaction":          true,
		"reaction-notice":   true,
	}

	validConversationKinds = map[string]bool{
		"direct": true,
		"group":  true,
	}

	validConversationSurfaces = map[string]bool{
		"native":   true,
		"discord":  true,
		"slack":    true,
		"telegram": true,
		"gchat":    true,
		"teams":    true,
	}

	validDeliverySurfaces = map[string]bool{
		"agent_to_user":         true,
		"agent_to_conversation": true,
		"agent_dm":              true,
		"group_post":            true,
		"group_set":             true,
		"mention_fanout":        true,
		"mention_delivery":      true,
		"web_chat":              true,
		"broadcast":             true,
	}

	validDeliveryVias = map[string]bool{
		"explicit":      true,
		"body-mention":  true,
		"default-agent": true,
		"direct":        true,
	}

	validBodySources = map[BodySource]bool{
		BodySourceEvaluatedInput: true,
		BodySourceCopyBody:       true,
		BodySourcePersisted:      true,
	}

	validSystemCategories = map[string]bool{
		"scheduler":                      true,
		"port-forward":                   true,
		"delivery-failed":                true,
		"delivery-deferred":              true,
		"delivery-unconfirmed":           true,
		"artifact-review":                true,
		"artifact-ownership-transferred": true,
		"trigger":                        true,
	}

	validEndKinds = map[EndKind]bool{
		EndKindAgent:        true,
		EndKindUser:         true,
		EndKindSystem:       true,
		EndKindConversation: true,
	}

	validTemplateLookupStatuses = map[TemplateLookupStatus]bool{
		TemplateLookupOK:       true,
		TemplateLookupNotFound: true,
		TemplateLookupError:    true,
	}

	validTextIntents = map[TextIntent]bool{
		IntentInform:   true,
		IntentRequest:  true,
		IntentQuestion: true,
	}

	validInteractionKinds = map[InteractionKind]bool{
		InteractionDecisionPrompt:   true,
		InteractionDecisionResponse: true,
		InteractionSecretRequest:    true,
		InteractionSecretResponse:   true,
		InteractionCommandRequest:   true,
		InteractionCommandResponse:  true,
	}
)

func validateEnd(label string, e *End) error {
	if e == nil {
		return nil
	}
	if !validEndKinds[e.Kind] {
		return fmt.Errorf("rulefacts: %s.Kind %q is not a recognised end kind", label, e.Kind)
	}
	if e.Kind == EndKindAgent {
		if !validTemplateLookupStatuses[e.Attributes.TemplateLookup] {
			return fmt.Errorf("rulefacts: %s.Attributes.TemplateLookup %q is not a recognised template lookup status", label, e.Attributes.TemplateLookup)
		}
	} else if e.Attributes.TemplateLookup != "" && !validTemplateLookupStatuses[e.Attributes.TemplateLookup] {
		return fmt.Errorf("rulefacts: %s.Attributes.TemplateLookup %q is not a recognised template lookup status", label, e.Attributes.TemplateLookup)
	}
	return nil
}

// FromMessage builds typed, unprojected Facts from an in-flight message
// envelope and already-loaded conversation/delivery metadata (v1 §3.2, §4.1).
//
// It validates every closed-enum input at the boundary (failing closed on
// unknown, empty, or mis-cased values, with no normalisation or case folding)
// and mirrors pkg/messaging.EnvelopeFromStructured's kind/intent/event mapping and
// hub-minted sender guards.
//
// C4 (working copy §0a) closed list of neutral fallbacks (absence):
//   - conv == nil -> Facts.Conversation is nil (conversation block absent in every scope);
//     a non-nil conv with empty or unknown Kind or Surface returns an error.
//   - attributes.template -> absent when TemplateLookup != ok (§3.3b).
//   - RecipientEnd == nil -> recipient absent (conversation posts).
//   - MessageInput.ID / CreatedAt -> absent pre-persist.
//   - Metadata["system_category"] -> empty when type != "system".
func FromMessage(in MessageInput, conv *ConversationInfo, deliv DeliveryInfo) (Facts, error) {
	if !validMessageTypes[in.Type] {
		return Facts{}, fmt.Errorf("rulefacts: MessageInput.Type %q is not a recognised message type", in.Type)
	}
	if conv != nil {
		if !validConversationKinds[conv.Kind] {
			return Facts{}, fmt.Errorf("rulefacts: ConversationInfo.Kind %q must be \"direct\" or \"group\"", conv.Kind)
		}
		if !validConversationSurfaces[conv.Surface] {
			return Facts{}, fmt.Errorf("rulefacts: ConversationInfo.Surface %q is not a recognised conversation surface", conv.Surface)
		}
	}
	if !validDeliverySurfaces[deliv.Surface] {
		return Facts{}, fmt.Errorf("rulefacts: DeliveryInfo.Surface %q is not a recognised delivery surface", deliv.Surface)
	}
	if !validDeliveryVias[deliv.Via] {
		return Facts{}, fmt.Errorf("rulefacts: DeliveryInfo.Via %q is not a recognised delivery via", deliv.Via)
	}
	isReactionType := in.Type == "reaction" || in.Type == "reaction-notice"
	if isReactionType {
		if in.BodySource != "" && !validBodySources[in.BodySource] {
			return Facts{}, fmt.Errorf("rulefacts: MessageInput.BodySource %q is not a recognised body source", in.BodySource)
		}
	} else if !validBodySources[in.BodySource] {
		return Facts{}, fmt.Errorf("rulefacts: MessageInput.BodySource %q is not a recognised body source", in.BodySource)
	}
	if err := validateEnd("SenderEnd", in.SenderEnd); err != nil {
		return Facts{}, err
	}
	if err := validateEnd("RecipientEnd", in.RecipientEnd); err != nil {
		return Facts{}, err
	}
	var addressee *AddresseeFacts
	if in.Addressee != nil {
		if !validAddresseeBases[in.Addressee.Basis] {
			return Facts{}, fmt.Errorf("rulefacts: MessageInput.Addressee.Basis %q is not a recognised addressee basis", in.Addressee.Basis)
		}
		cp := AddresseeFacts{
			AgentIDs: slices.Clone(in.Addressee.AgentIDs),
			Basis:    in.Addressee.Basis,
		}
		addressee = &cp
	}

	hasAddressee := in.Recipient != "" && !in.Broadcasted
	isHubTrigger := isHubMintedTriggerSender(in)
	isHubScheduler := isHubMintedSchedulerSender(in)

	// Neutralize forged system_category="trigger" from non-trigger senders
	// (contract v1 §3.2, C6 working copy §0a, mirrors pkg/messaging/envelope_compat.go:212-215).
	// C6: EqualFold/TrimSpace folding is permitted ONLY on this neutralisation
	// branch; hub-minted tuples (isHubMintedTriggerSender / isHubMintedSchedulerSender)
	// remain strictly byte-exact. For type == "system", any other category —
	// including empty or missing (R-1 / C4) — fails closed.
	systemCategory := ""
	if in.Metadata != nil {
		systemCategory = in.Metadata["system_category"]
	}
	if strings.EqualFold(strings.TrimSpace(systemCategory), "trigger") && !isHubTrigger {
		systemCategory = ""
	} else if in.Type == "system" && !validSystemCategories[systemCategory] {
		return Facts{}, fmt.Errorf("rulefacts: Metadata[system_category] %q is not a recognised system category", systemCategory)
	}

	kind, intent, ev := mapLegacyType(in.Type, systemCategory, hasAddressee)

	// Human-to-human replies are inform, not request (envelope_compat.go:246-249).
	if in.Type == "reply" && !strings.HasPrefix(in.Recipient, "agent:") &&
		(in.RecipientEnd == nil || in.RecipientEnd.Kind != EndKindAgent) {
		intent = IntentInform
	}

	// Honor EventJSON ONLY for hub-minted trigger or scheduler senders
	// (envelope_compat.go:225-241). Client/agent/user messages never override
	// EventFacts or inject Trigger/Schedule/External/Source/TemplatedVars.
	if kind == KindEvent && len(in.EventJSON) > 0 {
		if isHubTrigger {
			if parsed, ok := parseHubEventJSON(in.EventJSON, false); ok {
				ev = parsed
			}
		} else if isHubScheduler {
			if parsed, ok := parseHubEventJSON(in.EventJSON, true); ok {
				ev = parsed
			}
		}
	}

	// Enrich event body from envelope fields (envelope_compat.go:252-260).
	if ev != nil {
		if in.Status != "" && ev.Status == "" {
			ev.Status = in.Status
		}
		if ev.Type == "agent.state-changed" && in.Sender != "" && ev.Subject == "" {
			ev.Subject = in.Sender
		}
	}

	convSurface := ""
	if conv != nil {
		convSurface = conv.Surface
	}
	origin, err := deriveOrigin(in, convSurface, isHubTrigger, isHubScheduler)
	if err != nil {
		return Facts{}, err
	}

	// Body truncation & body_source (validated above).
	// Amendment A4 §1.2: kind == "reaction" is content-free (body, bytes,
	// body_truncated, body_source, interaction cleared; Reaction required with
	// a closed ReactionType).
	var (
		truncBody    string
		origBytes    int
		wasTruncated bool
		bodySource   BodySource
		rxFacts      *ReactionFacts
	)
	if kind == KindReaction {
		if in.Reaction == nil || !validReactionTypes[in.Reaction.Type] {
			var gotType ReactionType
			if in.Reaction != nil {
				gotType = in.Reaction.Type
			}
			return Facts{}, fmt.Errorf("rulefacts: MessageInput.Reaction.Type %q is not a recognised reaction type", gotType)
		}
		rxFacts = &ReactionFacts{
			Type:            in.Reaction.Type,
			Emoji:           in.Reaction.Emoji,
			EmojiName:       in.Reaction.EmojiName,
			TargetMessageID: in.Reaction.TargetMessageID,
		}
	} else {
		truncBody, origBytes, wasTruncated = TruncateBodyUTF8(in.Body, MaxBodyBytes)
		bodySource = in.BodySource
	}

	var interaction *InteractionFacts
	if kind != KindReaction {
		if ik, ok := mapInteractionKind(in.Type); ok {
			interaction = &InteractionFacts{
				Kind:  ik,
				Count: int64(in.InteractionCount),
			}
		}
	}

	var sysFacts *SystemFacts
	if in.Type == "system" && systemCategory != "" {
		sysFacts = &SystemFacts{Category: systemCategory}
	}

	var convFacts *ConversationFacts
	if conv != nil {
		convRef := conv.Ref
		if convRef == "" && conv.Kind == "group" {
			convRef = conv.ID
		}
		agentCount := int64(conv.AgentCount)
		if agentCount == 0 && len(conv.AgentParticipantIDs) > 0 {
			agentCount = int64(len(conv.AgentParticipantIDs))
		}
		userCount := int64(conv.UserCount)
		if userCount == 0 && len(conv.UserParticipantIDs) > 0 {
			userCount = int64(len(conv.UserParticipantIDs))
		}
		convFacts = &ConversationFacts{
			Ref:                   convRef,
			ID:                    conv.ID,
			Kind:                  conv.Kind,
			Surface:               conv.Surface,
			ProjectID:             conv.ProjectID,
			ThreadID:              conv.ThreadID,
			DefaultAgentID:        conv.DefaultAgentID,
			AgentCount:            agentCount,
			UserCount:             userCount,
			AgentParticipantIDs:   slices.Clone(conv.AgentParticipantIDs),
			UserParticipantIDs:    slices.Clone(conv.UserParticipantIDs),
			UnmentionedAgentSlugs: slices.Clone(conv.UnmentionedAgentSlugs),
		}
	}

	mentionAgentCount := in.Mentions.AgentCount
	if mentionAgentCount == 0 && len(in.Mentions.AgentIDs) > 0 {
		mentionAgentCount = int64(len(in.Mentions.AgentIDs))
	}
	mentionUserCount := in.Mentions.UserCount
	if mentionUserCount == 0 && len(in.Mentions.UserIDs) > 0 {
		mentionUserCount = int64(len(in.Mentions.UserIDs))
	}

	crossProject := deliv.CrossProject
	if !crossProject && in.SenderEnd != nil && in.RecipientEnd != nil &&
		in.SenderEnd.ProjectID != "" && in.RecipientEnd.ProjectID != "" &&
		in.SenderEnd.ProjectID != in.RecipientEnd.ProjectID {
		crossProject = true
	}

	return Facts{
		Message: MessageFacts{
			ID:              in.ID,
			CreatedAt:       in.CreatedAt,
			Kind:            kind,
			Intent:          intent,
			Type:            in.Type,
			Origin:          origin,
			Body:            truncBody,
			Bytes:           int64(origBytes),
			BodyTruncated:   wasTruncated,
			BodySource:      bodySource,
			HasChoices:      in.HasChoices,
			Urgent:          in.Urgent,
			AttachmentCount: int64(in.AttachmentCount),
			ArtifactCount:   int64(in.ArtifactCount),
			Event:           ev,
			Interaction:     interaction,
			System:          sysFacts,
			Reaction:        rxFacts,
			Addressee:       addressee,
		},
		Sender:       cloneEnd(in.SenderEnd),
		Recipient:    cloneEnd(in.RecipientEnd),
		Conversation: convFacts,
		Mentions: MentionsFacts{
			AgentCount: mentionAgentCount,
			UserCount:  mentionUserCount,
			AgentIDs:   slices.Clone(in.Mentions.AgentIDs),
			UserIDs:    slices.Clone(in.Mentions.UserIDs),
		},
		Delivery: DeliveryFacts{
			Surface:      deliv.Surface,
			Via:          deliv.Via,
			Copy:         deliv.Copy,
			CrossProject: crossProject,
			Delegated:    deliv.Delegated,
		},
	}, nil
}

func isHubMintedTriggerSender(in MessageInput) bool {
	return in.Type == "system" &&
		in.Sender == "trigger" &&
		in.SenderID == "TRIGGER" &&
		in.Metadata != nil &&
		in.Metadata["system_category"] == "trigger"
}

func isHubMintedSchedulerSender(in MessageInput) bool {
	return in.Type == "system" &&
		in.Sender == "scheduler" &&
		in.SenderID == "SCHEDULER" &&
		in.Metadata != nil &&
		in.Metadata["system_category"] == "scheduler"
}

func deriveOrigin(in MessageInput, convSurface string, isHubTrigger, isHubScheduler bool) (MessageOrigin, error) {
	if isHubTrigger {
		return OriginTrigger, nil
	}
	if isHubScheduler {
		return OriginScheduler, nil
	}
	// Real hub delivery/artifact notices (messages.NewSystemMessage("system", ...))
	// carry bare Sender="system", empty SenderID, and Type="system". Narrowly admit
	// that exact tuple; any other bare "system" shape fails closed below.
	if in.Sender == "system" && in.Type == "system" && in.SenderID == "" {
		return OriginSystem, nil
	}
	switch {
	case strings.HasPrefix(in.Sender, "user:"):
		if in.SenderEnd != nil && in.SenderEnd.Kind != EndKindUser {
			return "", fmt.Errorf("rulefacts: sender prefix \"user:\" disagrees with SenderEnd.Kind %q", in.SenderEnd.Kind)
		}
		// Bridge origin requires a user:-prefixed sender principal in addition to
		// hub-verified IsBridgeSender and a non-native conversation surface
		// (ptone/scion#11120; mirrors hub adapter SenderKind=="user" gate).
		if in.IsBridgeSender && convSurface != "" && convSurface != "native" {
			return OriginBridge, nil
		}
		return OriginUser, nil
	case strings.HasPrefix(in.Sender, "agent:"):
		if in.SenderEnd != nil && in.SenderEnd.Kind != EndKindAgent {
			return "", fmt.Errorf("rulefacts: sender prefix \"agent:\" disagrees with SenderEnd.Kind %q", in.SenderEnd.Kind)
		}
		return OriginAgent, nil
	case strings.HasPrefix(in.Sender, "system:"):
		if in.SenderEnd != nil && in.SenderEnd.Kind != EndKindSystem {
			return "", fmt.Errorf("rulefacts: sender prefix \"system:\" disagrees with SenderEnd.Kind %q", in.SenderEnd.Kind)
		}
		return OriginSystem, nil
	}
	return "", fmt.Errorf("rulefacts: unrecognised sender %q", in.Sender)
}

func mapLegacyType(oldType, systemCategory string, hasAddressee bool) (MessageKind, TextIntent, *EventFacts) {
	switch oldType {
	case "instruction", "reply", "mention", "group-set":
		return KindText, IntentRequest, nil
	case "chat", "assistant-reply", "decision-response", "secret-response", "command-response":
		return KindText, IntentInform, nil
	case "decision-prompt", "secret-request", "command-request":
		return KindText, IntentQuestion, nil
	case "input-needed":
		if hasAddressee {
			return KindText, IntentQuestion, nil
		}
		return KindEvent, "", &EventFacts{Type: "agent.input-needed"}
	case "state-change":
		return KindEvent, "", &EventFacts{Type: "agent.state-changed"}
	case "system":
		return KindEvent, "", mapSystemCategory(systemCategory)
	case "reaction", "reaction-notice":
		return KindReaction, "", nil
	default:
		return KindText, IntentInform, nil
	}
}

func mapSystemCategory(category string) *EventFacts {
	switch category {
	case "scheduler":
		return &EventFacts{Type: "schedule.fired"}
	case "trigger":
		return &EventFacts{Type: "trigger.fired"}
	case "port-forward":
		return &EventFacts{Type: "port.exposed"}
	case "artifact-review":
		return &EventFacts{Type: "artifact.review"}
	case "artifact-ownership-transferred":
		return &EventFacts{Type: "artifact.ownership-transferred"}
	case "delivery-failed":
		return &EventFacts{Type: "delivery.failed"}
	case "delivery-deferred":
		return &EventFacts{Type: "delivery.failed", Status: "DELIVERY_DEFERRED"}
	case "delivery-unconfirmed":
		return &EventFacts{Type: "delivery.failed", Status: "DELIVERY_UNCONFIRMED"}
	default:
		return &EventFacts{Type: "agent.state-changed"}
	}
}

func mapInteractionKind(msgType string) (InteractionKind, bool) {
	switch msgType {
	case "decision-prompt":
		return InteractionDecisionPrompt, true
	case "decision-response":
		return InteractionDecisionResponse, true
	case "secret-request":
		return InteractionSecretRequest, true
	case "secret-response":
		return InteractionSecretResponse, true
	case "command-request":
		return InteractionCommandRequest, true
	case "command-response":
		return InteractionCommandResponse, true
	default:
		return "", false
	}
}

var validEventTypes = map[string]bool{
	"agent.state-changed":            true,
	"agent.input-needed":             true,
	"delivery.failed":                true,
	"schedule.fired":                 true,
	"port.exposed":                   true,
	"artifact.review":                true,
	"artifact.ownership-transferred": true,
	"webhook.received":               true,
	"trigger.fired":                  true,
}

// wireEventBody mirrors pkg/messaging.EventBody JSON tags for deserialization
// without importing pkg/messaging. Attributes, Lists, URL, and External.JSON /
// External.Text are intentionally never copied into EventFacts (A1 §B.1, v1 §3.2).
type wireEventBody struct {
	Type          string              `json:"type"`
	Subject       string              `json:"subject,omitempty"`
	Status        string              `json:"status,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	EventID       string              `json:"event_id,omitempty"`
	FireID        string              `json:"fire_id,omitempty"`
	EventType     string              `json:"event_type,omitempty"`
	Source        *EventSource        `json:"source,omitempty"`
	Trigger       *EventTrigger       `json:"trigger,omitempty"`
	Schedule      *wireEventSchedule  `json:"schedule,omitempty"`
	TemplatedVars []string            `json:"templated_vars,omitempty"`
	External      *wireExternalHeader `json:"external_payload,omitempty"`
}

type wireEventSchedule struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	EventID string `json:"event_id,omitempty"`
	FireAt  string `json:"fire_at,omitempty"`
}

type wireExternalHeader struct {
	Verified  string `json:"verified"`
	Truncated bool   `json:"truncated,omitempty"`
	Bytes     int64  `json:"bytes"`
}

func parseHubEventJSON(raw []byte, schedulerOnly bool) (*EventFacts, bool) {
	var wire wireEventBody
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, false
	}
	if !validEventTypes[wire.Type] {
		return nil, false
	}
	if schedulerOnly {
		if wire.Type != "schedule.fired" || wire.External != nil || wire.Trigger != nil {
			return nil, false
		}
	}
	var sched *EventSchedule
	if wire.Schedule != nil {
		sched = &EventSchedule{
			ID:      wire.Schedule.ID,
			Name:    wire.Schedule.Name,
			EventID: wire.Schedule.EventID,
		}
		if wire.Schedule.FireAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, wire.Schedule.FireAt); err == nil {
				sched.FireAt = t.UTC()
			}
		}
	}
	ev := &EventFacts{
		Type:          wire.Type,
		EventType:     wire.EventType,
		EventID:       wire.EventID,
		FireID:        wire.FireID,
		Status:        wire.Status,
		Reason:        wire.Reason,
		Subject:       wire.Subject,
		Source:        cloneEventSource(wire.Source),
		Trigger:       cloneEventTrigger(wire.Trigger),
		Schedule:      sched,
		TemplatedVars: slices.Clone(wire.TemplatedVars),
	}
	if wire.External != nil {
		ev.External = &EventExternal{
			Present:   true,
			Verified:  wire.External.Verified,
			Bytes:     wire.External.Bytes,
			Truncated: wire.External.Truncated,
		}
	}
	return ev, true
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func cloneEnd(e *End) *End {
	if e == nil {
		return nil
	}
	cp := *e
	if e.CreatedBy != nil {
		cb := *e.CreatedBy
		cp.CreatedBy = &cb
	}
	cp.Attributes.Labels = cloneStringMap(e.Attributes.Labels)
	return &cp
}

func cloneEventSource(s *EventSource) *EventSource {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func cloneEventTrigger(t *EventTrigger) *EventTrigger {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
