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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	triggerReactAsAgentPermission = "trigger.react_as_agent"

	// MaxReactAddressees bounds per-fire reaction fan-out (Addendum C).
	// Addressees beyond this cap are refused individually with
	// reactRefusalAddresseeLimitExceeded rather than failing the whole fire.
	MaxReactAddressees = 8

	// MaxReactByAnswerEntries caps react action by_answer map entries to the
	// curated allowlist size (len(webchat.AllowedReactionEmojis()) == 12).
	MaxReactByAnswerEntries = 12

	// reactTriggerNameMaxRunes bounds the trigger display name included in
	// reaction history rows.
	reactTriggerNameMaxRunes = 64
	// reactTriggerShortIDRunes is the fallback prefix length of DefinitionID
	// used when the trigger cannot be loaded or its reduced display name is empty.
	reactTriggerShortIDRunes = 8

	reactRefusalReactionsDisabled       = "reactions_disabled"
	reactRefusalUnsupportedSource       = "unsupported_source"
	reactRefusalUnsupportedSurface      = "unsupported_surface"
	reactRefusalNoAddressee             = "no_addressee"
	reactRefusalAddresseeNotParticipant = "addressee_not_participant"
	reactRefusalAddresseeInactive       = "addressee_inactive"
	reactRefusalAddresseeLimitExceeded  = "addressee_limit_exceeded"
	reactRefusalNotAuthorized           = "not_authorized"
	reactRefusalNoMatchAnswer           = "no_match_answer"
	reactRefusalUnmappedAnswer          = "unmapped_answer"
	reactRefusalInvalidPayload          = "invalid react payload"
	reactFallbackError                  = "react failed"
)

// reactByAnswerKeyRE matches closed system_one choice option IDs
// (pkg/systemone/spec/validate.go).
var reactByAnswerKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func init() {
	trigger.RegisterActionPolicy(store.TriggerActionReact, trigger.ActionPolicy{
		SubjectToPreFireGuards: true,
	})
}

type reactActionPayload struct {
	Emoji     string            `json:"emoji,omitempty"`
	EmojiName string            `json:"emojiName,omitempty"`
	ByAnswer  map[string]string `json:"by_answer,omitempty"`
}

func decodeReactActionPayload(raw string) (reactActionPayload, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var p reactActionPayload
	if err := dec.Decode(&p); err != nil {
		return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
	}
	return normalizeReactActionPayload(p)
}

func normalizeReactActionPayload(p reactActionPayload) (reactActionPayload, error) {
	var out reactActionPayload
	if strings.TrimSpace(p.Emoji) != "" {
		glyph, name, ok := webchat.NormalizeReactionEmoji(p.Emoji)
		if !ok {
			return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
		}
		if p.EmojiName != "" && p.EmojiName != name {
			return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
		}
		out.Emoji = glyph
		out.EmojiName = name
	} else if p.EmojiName != "" {
		return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
	}

	if len(p.ByAnswer) > MaxReactByAnswerEntries {
		return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
	}
	if len(p.ByAnswer) > 0 {
		out.ByAnswer = make(map[string]string, len(p.ByAnswer))
		for k, v := range p.ByAnswer {
			if !reactByAnswerKeyRE.MatchString(k) {
				return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
			}
			glyph, _, ok := webchat.NormalizeReactionEmoji(v)
			if !ok {
				return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
			}
			out.ByAnswer[k] = glyph
		}
	}

	if out.Emoji == "" && len(out.ByAnswer) == 0 {
		return reactActionPayload{}, errors.New(reactRefusalInvalidPayload)
	}
	return out, nil
}

func marshalReactActionPayload(p reactActionPayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// resolveReactEmoji selects the canonical emoji glyph and shortcode for a react
// fire from the normalized payload and req.Match provenance (feature-design
// Addendum F §2, C4 Addendum A). It never interpolates Match.Answer into any
// refusal reason.
func resolveReactEmoji(p reactActionPayload, req hubfire.FireRequest) (glyph, emojiName, refusal string) {
	if len(p.ByAnswer) == 0 {
		if p.Emoji != "" {
			return p.Emoji, p.EmojiName, ""
		}
		return "", "", reactRefusalNoMatchAnswer
	}

	// Retry safety (C4 Addendum A): when by_answer is configured and Match
	// provenance is absent on a retry, fail closed with no fallback so retries
	// cannot drift to the fallback emoji and add a second reaction.
	if req.Attempts > 1 && req.Match == nil {
		return "", "", reactRefusalNoMatchAnswer
	}

	hasAnswer := req.Match != nil &&
		req.Match.Dialect == "system_one" &&
		req.Match.Class == "success" &&
		req.Match.Answer != ""
	if !hasAnswer {
		if p.Emoji != "" {
			return p.Emoji, p.EmojiName, ""
		}
		return "", "", reactRefusalNoMatchAnswer
	}

	if mapped, ok := p.ByAnswer[req.Match.Answer]; ok {
		g, name, normOK := webchat.NormalizeReactionEmoji(mapped)
		if !normOK {
			return "", "", reactRefusalInvalidPayload
		}
		return g, name, ""
	}
	if p.Emoji != "" {
		return p.Emoji, p.EmojiName, ""
	}
	return "", "", reactRefusalUnmappedAnswer
}

// reactAction implements FireAction for chat trigger emoji reactions attributed
// to the hub-resolved addressee agent (ptone/scion#12066).
type reactAction struct {
	srv *Server
}

var (
	_ FireAction            = (*reactAction)(nil)
	_ FirePayloadValidator  = (*reactAction)(nil)
	_ FirePreauthorizer     = (*reactAction)(nil)
	_ FireErrorSanitizer    = (*reactAction)(nil)
	_ FirePreFireGuarded    = (*reactAction)(nil)
	_ FireDeliveryGateOwner = (*reactAction)(nil)
)

type authorizedReactTarget struct {
	agent             *store.Agent
	addresseeIdentity Identity
}

type authorizedReactFire struct {
	glyph           string
	emojiName       string
	projectID       string
	conv            *store.Conversation
	conversationKey string
	targetMsg       *store.Message
	targets         []authorizedReactTarget
	refusedReasons  []string
	wcs             webchat.WebChatStore
}

func (a *reactAction) Type() string { return store.TriggerActionReact }

func (a *reactAction) Permission() string { return triggerReactAsAgentPermission }

func (a *reactAction) Detaches(hubfire.FireRequest) bool { return false }

func (a *reactAction) OwnsBeforeDelivery() bool { return false }

func (a *reactAction) SubjectToPreFireGuards() bool { return true }

func (a *reactAction) SanitizedReasons() ([]string, string) {
	return []string{
		reactRefusalReactionsDisabled,
		reactRefusalUnsupportedSource,
		reactRefusalUnsupportedSurface,
		reactRefusalNoAddressee,
		reactRefusalAddresseeNotParticipant,
		reactRefusalAddresseeInactive,
		reactRefusalAddresseeLimitExceeded,
		reactRefusalNotAuthorized,
		reactRefusalNoMatchAnswer,
		reactRefusalUnmappedAnswer,
		reactRefusalInvalidPayload,
	}, reactFallbackError
}

func (a *reactAction) ValidatePayload(req hubfire.FireRequest) error {
	_, err := decodeReactActionPayload(req.Payload)
	return err
}

func (a *reactAction) Validate(ctx context.Context, caller Identity, projectID string, payload string) (string, error) {
	if a == nil || a.srv == nil {
		return "", errors.New("react action: server not configured")
	}
	if !a.srv.experimentEnabled(experiments.ChatReactions) || !a.srv.chatTriggersEnabled() {
		return "", errors.New(reactRefusalReactionsDisabled)
	}
	if caller == nil {
		return "", errors.New(reactRefusalNotAuthorized)
	}
	switch caller.Type() {
	case "user", "dev", "federated_user":
		userIdent, ok := caller.(UserIdentity)
		if !ok || a.srv.authzService == nil {
			return "", errors.New(reactRefusalNotAuthorized)
		}
		decision := a.srv.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource: Resource{
				Type:       permissions.ResourceTrigger,
				ID:         projectID,
				ParentType: permissions.ResourceProject,
				ParentID:   projectID,
			},
			Action:     Action(permissions.ActionReactAsAgent),
			Permission: triggerReactAsAgentPermission,
		})
		if !decision.Allowed {
			return "", errors.New(reactRefusalNotAuthorized)
		}
	default:
		// Agents and unknown principal kinds cannot author react triggers in Phase 1.
		return "", errors.New(reactRefusalNotAuthorized)
	}
	p, err := decodeReactActionPayload(payload)
	if err != nil {
		return "", err
	}
	return marshalReactActionPayload(p)
}

func (a *reactAction) authorizeAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	sourceKind string,
	spec *TriggerActionSpec,
) (string, bool) {
	if a == nil || a.srv == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Trigger service unavailable", nil)
		return "", false
	}
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return "", false
	}
	if sourceKind != store.TriggerSourceKindChat {
		ValidationError(w, "react action requires a chat trigger source", map[string]any{
			"field": "action.type",
		})
		return "", false
	}
	if !a.srv.experimentEnabled(experiments.ChatReactions) {
		writeError(w, http.StatusNotFound, "reactions_disabled", "chat reactions are not enabled", nil)
		return "", false
	}
	if !a.srv.chatTriggersEnabled() {
		writeError(w, http.StatusNotFound, "chat_triggers_disabled", "chat triggers are not enabled", nil)
		return "", false
	}

	res := Resource{
		Type:       permissions.ResourceTrigger,
		ID:         projectID,
		ParentType: permissions.ResourceProject,
		ParentID:   projectID,
	}
	switch identity.Type() {
	case "user", "dev", "federated_user":
		userIdent, ok := identity.(UserIdentity)
		if !ok || a.srv.authzService == nil {
			writeForbidden(w, "You don't have permission to react as an agent through triggers in this project")
			return "", false
		}
		decision := a.srv.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   res,
			Action:     Action(permissions.ActionReactAsAgent),
			Permission: triggerReactAsAgentPermission,
		})
		if !decision.Allowed {
			logAuthzDenial(r, identity, res, Action(permissions.ActionReactAsAgent), decision.Reason)
			writeForbidden(w, "You don't have permission to react as an agent through triggers in this project")
			return "", false
		}
	case "agent":
		logAuthzDenial(r, identity, res, Action(permissions.ActionReactAsAgent), "agent callers cannot author react triggers")
		writeForbidden(w, "Agent callers cannot author react triggers")
		return "", false
	default:
		logAuthzDenial(r, identity, res, Action(permissions.ActionReactAsAgent), "identity type may not author react triggers")
		writeForbidden(w, "")
		return "", false
	}

	if spec == nil || (strings.TrimSpace(spec.Emoji) == "" && len(spec.ByAnswer) == 0) {
		ValidationError(w, "action.emoji or action.by_answer is required for react actions", map[string]any{
			"field": "action.emoji",
		})
		return "", false
	}

	var p reactActionPayload
	if strings.TrimSpace(spec.Emoji) != "" {
		glyph, emojiName, ok := webchat.NormalizeReactionEmoji(spec.Emoji)
		if !ok {
			ValidationError(w, "action.emoji is not in the allowed reaction set", map[string]any{
				"field": "action.emoji",
			})
			return "", false
		}
		if spec.EmojiName != "" && spec.EmojiName != emojiName {
			ValidationError(w, "action.emojiName does not match action.emoji", map[string]any{
				"field": "action.emojiName",
			})
			return "", false
		}
		p.Emoji = glyph
		p.EmojiName = emojiName
	} else if spec.EmojiName != "" {
		ValidationError(w, "action.emojiName requires action.emoji", map[string]any{
			"field": "action.emojiName",
		})
		return "", false
	}

	if len(spec.ByAnswer) > MaxReactByAnswerEntries {
		ValidationError(w, fmt.Sprintf("action.by_answer must contain at most %d entries", MaxReactByAnswerEntries), map[string]any{
			"field": "action.by_answer",
		})
		return "", false
	}
	if len(spec.ByAnswer) > 0 {
		keys := make([]string, 0, len(spec.ByAnswer))
		for k := range spec.ByAnswer {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		p.ByAnswer = make(map[string]string, len(spec.ByAnswer))
		for _, k := range keys {
			if !reactByAnswerKeyRE.MatchString(k) {
				ValidationError(w, "action.by_answer keys must match ^[a-z0-9][a-z0-9_-]{0,63}$", map[string]any{
					"field": "action.by_answer",
				})
				return "", false
			}
			glyph, _, ok := webchat.NormalizeReactionEmoji(spec.ByAnswer[k])
			if !ok {
				ValidationError(w, "action.by_answer values must be in the allowed reaction set", map[string]any{
					"field": "action.by_answer",
				})
				return "", false
			}
			p.ByAnswer[k] = glyph
		}
	}

	normalized, err := marshalReactActionPayload(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to encode react action payload", nil)
		return "", false
	}
	return normalized, true
}

func (a *reactAction) Preauthorize(_ context.Context, req hubfire.FireRequest) (*FireRefusal, error) {
	if a == nil || a.srv == nil {
		return nil, errors.New("react action: server not configured")
	}
	if !a.srv.experimentEnabled(experiments.ChatReactions) || !a.srv.chatTriggersEnabled() {
		return &FireRefusal{Reason: reactRefusalReactionsDisabled}, nil
	}
	if req.Event == nil || req.Event.SourceKind != store.TriggerSourceKindChat {
		return &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	if req.Event.Attributes["stale"] == "true" {
		return &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	if req.Event.Type != "chat.message.text" {
		return &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	if req.Event.Origin != string(rulefacts.OriginUser) {
		return &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	return nil, nil
}

func (a *reactAction) Authorize(
	ctx context.Context,
	req hubfire.FireRequest,
	auth FireAuthority,
	identity Identity,
) (FireAuthorized, *FireRefusal, error) {
	if a == nil || a.srv == nil || a.srv.store == nil {
		return nil, nil, errors.New("react action: server not configured")
	}
	payload, err := decodeReactActionPayload(req.Payload)
	if err != nil {
		return nil, &FireRefusal{Reason: reactRefusalInvalidPayload}, nil
	}

	// SEC-2.4: Recorded authority must be a user principal with trigger.react_as_agent
	// allowed by both the frozen effect ceiling and live authzService.Decide.
	if authErr := a.srv.authorizeProviderFire(
		ctx,
		req.ProjectID,
		store.TriggerActionReact,
		triggerReactAsAgentPermission,
		permissions.ResourceTrigger,
		Action(permissions.ActionReactAsAgent),
		auth,
		identity,
	); authErr != nil {
		if !isDryRunPreview(ctx) {
			slog.WarnContext(ctx, "react action fire refused at authorization",
				"fire_id", req.Authority.FireID,
				"trigger_id", req.Authority.DefinitionID,
				"project_id", req.ProjectID,
				"principal_kind", auth.PrincipalKind,
				"principal_id", auth.PrincipalID,
				"authorization_revision", auth.Revision,
				"error", authErr)
		}
		return nil, &FireRefusal{Reason: reactRefusalNotAuthorized}, nil
	}
	if err := a.srv.fireStanding(ctx, auth, nil); err != nil {
		return nil, &FireRefusal{Reason: reactRefusalNotAuthorized}, nil
	}

	glyph, emojiName, refusal := resolveReactEmoji(payload, req)
	if refusal != "" {
		return nil, &FireRefusal{Reason: refusal}, nil
	}

	// SEC-1.3 & SEC-6.1: Extract addressee, message ID, and conversation ID
	// exclusively from the persisted FactsJSON snapshot.
	if req.Event == nil || len(bytes.TrimSpace(req.Event.FactsJSON)) == 0 {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}
	objs, err := rulefacts.UnmarshalTriggerChatSnapshot(req.Event.FactsJSON, store.MaxTriggerEventFactsBytes)
	if err != nil {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}
	msgObj := objs["message"]
	if msgObj == nil {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}
	msgKind, _ := objectStringField(msgObj, "kind")
	msgType, _ := objectStringField(msgObj, "type")
	if msgKind != string(rulefacts.KindText) ||
		msgType == messages.TypeReaction ||
		msgType == messages.TypeReactionNotice {
		return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	messageID, _ := objectStringField(msgObj, "id")
	if messageID == "" {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}

	ctxObj, _ := objectNestedField(msgObj, "context")
	convObj, _ := objectNestedField(ctxObj, "conversation")
	convID, _ := objectStringField(convObj, "id")
	if convID == "" || convID != req.Event.SourceID {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}

	addrObj, _ := objectNestedField(msgObj, "addressee")
	addresseeAgentIDs, _ := objectStringSliceField(addrObj, "agent_ids")
	addresseeBasis, _ := objectStringField(addrObj, "basis")
	if len(addresseeAgentIDs) == 0 ||
		(addresseeBasis != rulefacts.AddresseeBasisMention &&
			addresseeBasis != rulefacts.AddresseeBasisDefaultAgent &&
			addresseeBasis != rulefacts.AddresseeBasisDMPeer) {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}
	if attrBasis, hasBasis := req.Event.Attributes["addressee_basis"]; hasBasis && attrBasis != addresseeBasis {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}
	if attrCount, hasCount := req.Event.Attributes["addressee_count"]; hasCount && attrCount != strconv.Itoa(len(addresseeAgentIDs)) {
		return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
	}

	// Verify live conversation liveness, kind, project equality, native surface,
	// and the project-level group or direct chat trigger source flag.
	conv, err := a.srv.store.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		return nil, nil, fmt.Errorf("react action: load conversation: %w", err)
	}
	if conv == nil || conv.DeletedAt != nil {
		return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}

	mappedKind := mapHubConversationKind(conv.Kind)
	var (
		conversationKey string
		dmUserID        string
	)
	switch mappedKind {
	case "group":
		if addresseeBasis == rulefacts.AddresseeBasisDMPeer {
			return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
		}
		if conv.ProjectID == nil || *conv.ProjectID != req.ProjectID {
			return nil, &FireRefusal{Reason: reactRefusalNotAuthorized}, nil
		}
		if conv.Surface != "native" {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSurface}, nil
		}
		src, sErr := a.srv.store.GetChatTriggerProjectSource(ctx, req.ProjectID)
		if sErr != nil {
			if errors.Is(sErr, store.ErrNotFound) || errors.Is(sErr, store.ErrInvalidInput) {
				return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
			}
			return nil, nil, fmt.Errorf("react action: load chat trigger project source: %w", sErr)
		}
		if src == nil || !src.GroupEnabled {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		if _, topicID, parseErr := messaging.ParseThreadConversationExternalRef(conv.ExternalRef); parseErr == nil && topicID != "" {
			conversationKey = topicID
		} else {
			conversationKey = conv.ExternalRef
		}
	case "direct":
		if !chatDirectTriggersEnabled(a.srv) {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		if addresseeBasis != rulefacts.AddresseeBasisDMPeer || len(addresseeAgentIDs) != 1 {
			return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
		}
		if conv.ProjectID != nil && *conv.ProjectID != req.ProjectID {
			return nil, &FireRefusal{Reason: reactRefusalNotAuthorized}, nil
		}
		if conv.Surface != "native" {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSurface}, nil
		}
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		if parseErr != nil || kindA != "agent" || kindB != "user" {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		if canonical, cErr := messages.DMConversationKey(kindA, idA, kindB, idB); cErr != nil || canonical != conv.ExternalRef {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		if strings.TrimSpace(addresseeAgentIDs[0]) != idA {
			return nil, &FireRefusal{Reason: reactRefusalNoAddressee}, nil
		}
		src, sErr := a.srv.store.GetChatTriggerProjectSource(ctx, req.ProjectID)
		if sErr != nil {
			if errors.Is(sErr, store.ErrNotFound) || errors.Is(sErr, store.ErrInvalidInput) {
				return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
			}
			return nil, nil, fmt.Errorf("react action: load chat trigger project source: %w", sErr)
		}
		if src == nil || !src.DirectEnabled {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		conversationKey = conv.ExternalRef
		// Assert canonical "dm:" key so SSE publishes strictly to
		// user.<dmUserID>.chat.message.reactions, never project SSE.
		if !strings.HasPrefix(conversationKey, "dm:") {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		dmUserID = idB
	default:
		return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}

	// Verify target message exists, belongs to conv, and is live.
	targetMsg, err := a.srv.store.GetMessage(ctx, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		return nil, nil, fmt.Errorf("react action: load target message: %w", err)
	}
	if targetMsg == nil || targetMsg.ConversationID != conv.ID {
		return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}
	if targetMsg.Type == messages.TypeReaction || targetMsg.Type == messages.TypeReactionNotice {
		return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
	}

	a.srv.mu.RLock()
	wcs := a.srv.webChatStore
	a.srv.mu.RUnlock()
	if wcs != nil {
		ext, extErr := wcs.GetMessageExt(ctx, targetMsg.ID)
		if extErr != nil {
			return nil, nil, fmt.Errorf("react action: load message ext: %w", extErr)
		}
		if ext != nil && ext.DeletedAt != nil {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
		if conversationKey != "" && !strings.HasPrefix(conversationKey, "dm:") {
			topic, tErr := wcs.GetTopic(ctx, conversationKey)
			if tErr != nil {
				return nil, nil, fmt.Errorf("react action: load topic: %w", tErr)
			}
			if topic == nil {
				return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
			}
		}
	}

	// SEC-3.4 / SEC3-6.2: Load active conversation participants once for per-agent checks.
	participants, err := a.srv.store.ListParticipants(ctx, conv.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("react action: list participants: %w", err)
	}
	activeAgentParticipants := make(map[string]struct{}, len(participants))
	activeUserParticipants := make(map[string]struct{}, len(participants))
	for _, p := range participants {
		if p.LeftAt != nil {
			continue
		}
		switch p.PrincipalKind {
		case "agent":
			activeAgentParticipants[p.PrincipalID] = struct{}{}
		case "user":
			activeUserParticipants[p.PrincipalID] = struct{}{}
		}
	}
	if mappedKind == "direct" {
		if _, userActive := activeUserParticipants[dmUserID]; !userActive {
			return nil, &FireRefusal{Reason: reactRefusalUnsupportedSource}, nil
		}
	}

	// Deduplicate addresseeAgentIDs in mention order, enforcing MaxReactAddressees
	// and per-agent SEC-3.3 / SEC-3.4 / SEC-9.2 checks. Overflow and per-agent
	// standing failures refuse only that agent, never the whole fire.
	seenAddressees := make(map[string]struct{}, len(addresseeAgentIDs))
	targets := make([]authorizedReactTarget, 0, min(len(addresseeAgentIDs), MaxReactAddressees))
	var refusedReasons []string
	admittedSlot := 0

	for _, rawID := range addresseeAgentIDs {
		aid := strings.TrimSpace(rawID)
		if aid == "" {
			refusedReasons = append(refusedReasons, reactRefusalNoAddressee)
			continue
		}
		if _, dup := seenAddressees[aid]; dup {
			continue
		}
		seenAddressees[aid] = struct{}{}

		if admittedSlot >= MaxReactAddressees {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeLimitExceeded)
			continue
		}
		admittedSlot++

		// SEC-3.3: Live addressee agent liveness, project equality, standing, phase, and message mode.
		agent, gErr := a.srv.store.GetAgent(ctx, aid)
		if gErr != nil {
			if errors.Is(gErr, store.ErrNotFound) || errors.Is(gErr, store.ErrInvalidInput) {
				refusedReasons = append(refusedReasons, reactRefusalAddresseeInactive)
				continue
			}
			return nil, nil, fmt.Errorf("react action: load addressee agent: %w", gErr)
		}
		if agent == nil || !agent.DeletedAt.IsZero() {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeInactive)
			continue
		}
		if agent.ProjectID != req.ProjectID {
			refusedReasons = append(refusedReasons, reactRefusalNotAuthorized)
			continue
		}
		if standingErr := a.srv.evaluateAgentRowStanding(ctx, agent, false); standingErr != nil {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeInactive)
			continue
		}
		if !isLiveTriggerAgentPhase(agent.Phase) {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeInactive)
			continue
		}

		// SEC-3.4: Live conversation participation check (LeftAt == nil).
		if _, isParticipant := activeAgentParticipants[agent.ID]; !isParticipant {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeNotParticipant)
			continue
		}

		// SEC-9.2: Construct addressee agent's own AgentIdentity (with live
		// CeilingFilteredAgentScopes and stored Ancestry) for policy/notice authorization.
		scopes, sErr := a.srv.authzService.CeilingFilteredAgentScopes(ctx, agent, a.srv.authzService.MintCandidateScopes(agent))
		if sErr != nil {
			refusedReasons = append(refusedReasons, reactRefusalAddresseeInactive)
			continue
		}
		ancestry := make([]string, len(agent.Ancestry))
		copy(ancestry, agent.Ancestry)
		addresseeIdentity := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: agent.ID},
			ProjectID: agent.ProjectID,
			Scopes:    scopes,
			Ancestry:  ancestry,
		}}

		if mappedKind == "direct" {
			// SEC3-6.2: Reuse authorizeAgentDMPeer (verifies non-suspended peer user
			// and refuses MessageModeNone).
			if dmErr := a.srv.authorizeAgentDMPeer(ctx, addresseeIdentity, agent, conv.ExternalRef); dmErr != nil {
				if dmErr.Status == http.StatusServiceUnavailable {
					return nil, nil, errors.New("react action: evaluate DM peer policy: service unavailable")
				}
				refusedReasons = append(refusedReasons, reactRefusalNotAuthorized)
				continue
			}
		} else {
			// SEC-3.3: Respect agent thread post policy (specifically refuses MessageModeNone).
			access, pErr := a.srv.agentThreadPostPolicy(ctx, agent, conv.ID)
			if pErr != nil {
				return nil, nil, fmt.Errorf("react action: evaluate thread post policy: %w", pErr)
			}
			if !access.Can(ChatActionReact) {
				refusedReasons = append(refusedReasons, reactRefusalNotAuthorized)
				continue
			}
		}

		targets = append(targets, authorizedReactTarget{
			agent:             agent,
			addresseeIdentity: addresseeIdentity,
		})
	}

	if len(targets) == 0 {
		reason := reactRefusalNoAddressee
		if len(refusedReasons) > 0 {
			reason = joinSanitizedReactReasons(refusedReasons)
		}
		return nil, &FireRefusal{Reason: reason}, nil
	}

	return &authorizedReactFire{
		glyph:           glyph,
		emojiName:       emojiName,
		projectID:       req.ProjectID,
		conv:            conv,
		conversationKey: conversationKey,
		targetMsg:       targetMsg,
		targets:         targets,
		refusedReasons:  refusedReasons,
		wcs:             wcs,
	}, nil, nil
}

func (a *reactAction) Fire(
	ctx context.Context,
	req hubfire.FireRequest,
	authorized FireAuthorized,
) (hubfire.FireOutcome, error) {
	if a == nil || a.srv == nil || a.srv.store == nil {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: reactFallbackError}, errors.New("react action: server not configured")
	}
	authz, ok := authorized.(*authorizedReactFire)
	if !ok || authz == nil || len(authz.targets) == 0 || authz.conv == nil || authz.targetMsg == nil {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: reactFallbackError}, errors.New("react action: invalid authorized payload")
	}

	rw, ok := a.srv.store.(store.ReactionWriter)
	if !ok {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: reactFallbackError}, errors.New("react action: store does not implement ReactionWriter")
	}

	var (
		source      string
		triggerName string
	)
	if defID := req.Authority.DefinitionID; defID != "" {
		source = "trigger:" + defID
		tr, trErr := a.srv.store.GetTrigger(ctx, defID)
		if trErr != nil {
			slog.DebugContext(ctx, "react action: trigger name lookup failed; falling back to short id",
				"fire_id", req.Authority.FireID,
				"trigger_id", defID,
				"project_id", authz.projectID,
				"error", trErr)
		} else if tr != nil && tr.ProjectID == authz.projectID {
			triggerName = tr.Name
		}
	}

	appliedCount := 0
	var (
		firstHistoryID string
		firstAgentID   string
		lastErr        error
		fireReasons    = append([]string(nil), authz.refusedReasons...)
	)

	for _, target := range authz.targets {
		agent := target.agent
		agentSnap := agent.Slug
		if agentSnap == "" {
			agentSnap = agent.Name
		}
		if agentSnap == "" {
			agentSnap = agent.ID
		}
		actor := store.ReactionActor{
			Kind: "agent",
			ID:   agent.ID,
			Ref:  "agent:" + agentSnap,
		}
		displayActor := agent.Name
		if displayActor == "" {
			displayActor = agentSnap
		}

		// SEC-4.5: Content-free history body (never includes target message text).
		historyBody := formatReactHistoryBody(displayActor, authz.glyph, authz.emojiName, req.Authority.DefinitionID, triggerName)

		// SEC-9.1 / SEC-9.2 / SEC-9.3 / Q5 (SEC3-6.4): On direct conversations,
		// suppress reaction notices completely (NoticeRecipients: nil) so
		// third-party @mentioned agents never receive DM notices; the DM user
		// receives updates solely via user.<dmUserID>.chat.message.reactions SSE.
		var (
			noticeRecipients []store.ReactionNoticeRecipient
			recipientAgents  map[string]*store.Agent
		)
		if mapHubConversationKind(authz.conv.Kind) != "direct" {
			noticeRecipients, recipientAgents, _ = a.srv.computeReactionNoticeRecipients(
				ctx, target.addresseeIdentity, actor, store.ReactionOpAdd, displayActor, authz.glyph, authz.emojiName, authz.targetMsg, authz.wcs,
			)
		}

		// SEC-4.1 / SEC-4.2 / SEC-5.1 / SEC-5.2 / SEC-5.3: Add-only, write-once
		// provenance, default flap throttle preserved (FlapThrottleLimit/Window = 0).
		change, err := rw.ApplyReaction(ctx, store.ApplyReactionInput{
			Op:               store.ReactionOpAdd,
			MessageID:        authz.targetMsg.ID,
			ConversationID:   authz.conv.ID,
			ConversationKey:  authz.conversationKey,
			ProjectID:        authz.projectID,
			Emoji:            authz.glyph,
			EmojiName:        authz.emojiName,
			Actor:            actor,
			Source:           source,
			HistoryMsgBody:   historyBody,
			NoticeRecipients: noticeRecipients,
		})
		if err != nil {
			switch {
			case errors.Is(err, store.ErrReactionUnsupportedSurface):
				fireReasons = append(fireReasons, reactRefusalUnsupportedSurface)
			case errors.Is(err, store.ErrReactionInvalidTarget):
				fireReasons = append(fireReasons, reactRefusalUnsupportedSource)
			default:
				slog.WarnContext(ctx, "react action: ApplyReaction failed",
					"fire_id", req.Authority.FireID,
					"trigger_id", req.Authority.DefinitionID,
					"project_id", authz.projectID,
					"conversation_id", authz.conv.ID,
					"message_id", authz.targetMsg.ID,
					"error", err)
				fireReasons = append(fireReasons, reactFallbackError)
				lastErr = err
			}
			continue
		}

		appliedCount++
		if firstAgentID == "" {
			firstAgentID = agent.ID
		}
		if firstHistoryID == "" && change.HistoryMessageID != "" {
			firstHistoryID = change.HistoryMessageID
		}

		// SEC-5.1 & SEC-9.1: Publish SSE and dispatch notices ONLY when Changed == true.
		if change.Changed {
			var noticeJobs []reactionNoticeJob
			for _, noticeRow := range change.NoticeRows {
				a.srv.logMessageEnteredPending(pendingPathReactionNotice, noticeRow)
				ag := recipientAgents[noticeRow.RecipientID]
				if unreachable, why := a.srv.isAgentUnreachable(ag); unreachable && !a.srv.canAutoWakeActionAsker(ctx, ag) {
					fctx, fcancel := finalizationContext(ctx)
					if mfErr := a.srv.markFailed(fctx, noticeRow.ID, agentUnreachableReason(why)); mfErr != nil {
						slog.WarnContext(ctx, "react action: mark unreachable notice failed",
							"message_id", noticeRow.ID, "error", mfErr)
					}
					fcancel()
				} else {
					noticeJobs = append(noticeJobs, reactionNoticeJob{
						agent: ag,
						row:   noticeRow,
						event: &webchat.ReactionEventRecord{
							MessageID:       noticeRow.ID,
							EventID:         change.HistoryMessageID,
							TargetMessageID: authz.targetMsg.ID,
							Emoji:           authz.glyph,
							Op:              string(store.ReactionOpAdd),
							ActorKind:       actor.Kind,
							ActorID:         actor.ID,
							Source:          source,
						},
					})
				}
			}

			a.srv.enrichReactionSummaries(ctx, []*store.MessageReactions{&change.Summary})
			if a.srv.events != nil {
				a.srv.events.PublishChatMessageReactions(ctx, authz.projectID, authz.conversationKey, ChatMessageReactionsEvent{
					ConversationKey: authz.conversationKey,
					ConversationID:  authz.conv.ID,
					MessageID:       authz.targetMsg.ID,
					Rev:             change.Rev,
					Op:              string(store.ReactionOpAdd),
					Emoji:           authz.glyph,
					Actor: &ChatReactionEventActor{
						Kind:   actor.Kind,
						ID:     actor.ID,
						Name:   displayActor,
						Source: source,
					},
					Reactions: change.Summary.WithoutMine(),
				})
			}
			a.srv.dispatchReactionNoticesAsync(authz.conv, noticeJobs)
		}
	}

	if appliedCount == 0 {
		if lastErr != nil {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: reactFallbackError}, lastErr
		}
		reason := reactFallbackError
		if len(fireReasons) > 0 {
			reason = joinSanitizedReactReasons(fireReasons)
		}
		return hubfire.FireOutcome{Status: hubfire.FireStatusRefused, Error: reason}, nil
	}

	targetAgentID := ""
	if len(authz.targets) == 1 {
		targetAgentID = firstAgentID
	}

	return hubfire.FireOutcome{
		Status:        hubfire.FireStatusFired,
		ResultRef:     firstHistoryID,
		TargetAgentID: targetAgentID,
		Error:         joinSanitizedReactReasons(fireReasons),
	}, nil
}

// reduceReactTriggerDisplayName reduces a trigger display name for reaction
// history provenance: strips control and format characters, collapses
// whitespace/newlines to single ASCII spaces, truncates to 64 runes, and falls
// back to the first 8 characters of definitionID if empty.
func reduceReactTriggerDisplayName(name, definitionID string) string {
	stripped := strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && !unicode.IsSpace(r)) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	cleaned := strings.Join(strings.Fields(stripped), " ")
	if utf8.RuneCountInString(cleaned) > reactTriggerNameMaxRunes {
		cleaned = string([]rune(cleaned)[:reactTriggerNameMaxRunes])
	}
	if cleaned != "" {
		return cleaned
	}
	runes := []rune(definitionID)
	if len(runes) > reactTriggerShortIDRunes {
		return string(runes[:reactTriggerShortIDRunes])
	}
	return definitionID
}

// formatReactHistoryBody formats the content-free reaction history row body.
// When definitionID is empty (no trigger authority), the trigger suffix is
// omitted and the body matches handlers_reactions.go verbatim.
func formatReactHistoryBody(displayActor, glyph, emojiName, definitionID, triggerName string) string {
	base := fmt.Sprintf("%s reacted %s (%s)", displayActor, glyph, emojiName)
	if definitionID == "" {
		return base
	}
	return fmt.Sprintf("%s via trigger %s", base, reduceReactTriggerDisplayName(triggerName, definitionID))
}

func joinSanitizedReactReasons(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(reasons))
	unique := make([]string, 0, len(reasons))
	for _, r := range reasons {
		if r == "" {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		unique = append(unique, r)
	}
	return strings.Join(unique, ",")
}

func objectStringSliceField(obj *rulefacts.Object, name string) ([]string, bool) {
	if obj == nil {
		return nil, false
	}
	v, ok := obj.Get(name)
	if !ok {
		return nil, false
	}
	ss, ok := v.([]string)
	return ss, ok
}

func objectStringField(obj *rulefacts.Object, name string) (string, bool) {
	if obj == nil {
		return "", false
	}
	v, ok := obj.Get(name)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func objectNestedField(obj *rulefacts.Object, name string) (*rulefacts.Object, bool) {
	if obj == nil {
		return nil, false
	}
	v, ok := obj.Get(name)
	if !ok {
		return nil, false
	}
	nested, ok := v.(*rulefacts.Object)
	return nested, ok
}
