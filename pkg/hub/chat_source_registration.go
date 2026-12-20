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
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	trigchat "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/chat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

func init() {
	registerChatTriggerSource()
}

// registerChatTriggerSource registers the conversation `chat` source kind's
// SourceKindPolicy and hub-layer sibling hooks (ptone/scion#10048, R4-1).
func registerChatTriggerSource() {
	trigger.RegisterSourceKind(store.TriggerSourceKindChat, trigger.SourceKindPolicy{
		ExperimentName:            experiments.ChatTriggers,
		RequiredExperiments:       []string{experiments.Triggers, experiments.ChatTriggers},
		RequiresAssociationAuth:   true,
		MatchesAnySourceID:        true,
		ReplayProtected:           true,
		MetricsLabel:              store.TriggerSourceKindChat,
		AuthoringSupported:        true,
		DisplayName:               "Chat",
		FrameSourceLabel:          "Chat Conversation",
		AgentCallerSelfTargetOnly: true,
	})

	RegisterTriggerSourceHub(store.TriggerSourceKindChat, TriggerSourceHubRegistration{
		Authorizer: authorizeChatEventSource,
		Authoring: &TriggerSourceAuthoringHooks{
			ValidateCreate:             validateChatTriggerCreate,
			AuthorizeCreate:            authorizeChatTriggerCreate,
			ValidateAndAuthorizeUpdate: validateAndAuthorizeChatTriggerUpdate,
			ReauthorizeStored:          reauthorizeChatTriggerStored,
			AuthorizeResume:            authorizeChatTriggerResume,
			SourceLimitMessage:         chatTriggerSourceLimitMessage,
		},
		Presets: &TriggerSourcePresetProvider{
			Catalog: &trigchat.PresetCatalog{},
			Compile: compileChatTriggerPreset,
		},
		SettingsHandler: handleProjectChatTriggerSources,
	})
}

func compileChatTriggerPreset(presetID string, fields map[string]any) (any, *TriggerPresetCompileError) {
	compiled, err := trigchat.CompilePreset(trigchat.CompilePresetRequest{
		Preset: presetID,
		Fields: fields,
	})
	if err != nil {
		var cErr *trigchat.PresetCompileError
		if errors.As(err, &cErr) {
			fieldErrs := make([]TriggerPresetFieldError, len(cErr.Fields))
			for i, f := range cErr.Fields {
				fieldErrs[i] = TriggerPresetFieldError{
					Field:   f.Field,
					Code:    f.Code,
					Message: f.Message,
				}
			}
			return nil, &TriggerPresetCompileError{
				Message: cErr.Message,
				Fields:  fieldErrs,
			}
		}
		return nil, &TriggerPresetCompileError{
			Message: "preset compilation failed",
		}
	}
	return compiled, nil
}

func (s *Server) chatTriggersEnabled() bool {
	if s == nil {
		return false
	}
	return s.experimentEnabled(experiments.Triggers) && s.experimentEnabled(experiments.ChatTriggers)
}

func chatDirectTriggersEnabled(s *Server) bool {
	if s == nil {
		return false
	}
	return s.chatTriggersEnabled() && s.experimentEnabled(experiments.ChatTriggersDirect)
}

func normalizeChatSourceID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	return strings.TrimPrefix(trimmed, "conv:")
}

// authorizeChatEventSource checks at fire time that the event's conversation
// is still authorized for the event's project:
//   - group conversations: active chat_trigger_bindings row + matching conv.ProjectID
//     (triggers-arch GO #3 / H2 ruling).
//   - direct conversations: hub.chat_triggers_direct enabled, native surface,
//     canonical dm:agent:<id>:user:<id> key, active project opt-in, and live
//     peer agent in ev.ProjectID (ptone/scion#12066 Q4 / SEC3-6.1).
func authorizeChatEventSource(ctx context.Context, srv *Server, ev *store.TriggerEvent) (bool, error) {
	if ev == nil || ev.SourceKind != store.TriggerSourceKindChat {
		return true, nil
	}
	if srv == nil || srv.store == nil || !srv.chatTriggersEnabled() {
		return false, nil
	}
	if strings.TrimSpace(ev.SourceID) == "" || strings.TrimSpace(ev.ProjectID) == "" {
		return false, nil
	}
	// triggers-arch H2 ruling + Q4: load the conversation first and refuse when
	// missing or soft-deleted, then branch on conversation kind.
	conv, err := srv.store.GetConversation(ctx, ev.SourceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}
	if conv == nil || conv.DeletedAt != nil {
		return false, nil
	}

	switch mapHubConversationKind(conv.Kind) {
	case "group":
		if conv.ProjectID == nil || *conv.ProjectID != ev.ProjectID {
			return false, nil
		}
		src, err := srv.store.GetChatTriggerProjectSource(ctx, ev.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if src == nil || !src.GroupEnabled {
			return false, nil
		}
		return true, nil
	case "direct":
		if !chatDirectTriggersEnabled(srv) {
			return false, nil
		}
		if mapHubConversationSurface(conv.Surface) != "native" {
			return false, nil
		}
		if conv.ProjectID != nil && *conv.ProjectID != ev.ProjectID {
			return false, nil
		}
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		if parseErr != nil || kindA != "agent" || kindB != "user" {
			return false, nil
		}
		if canonical, cErr := messages.DMConversationKey(kindA, idA, kindB, idB); cErr != nil || canonical != conv.ExternalRef {
			return false, nil
		}
		src, err := srv.store.GetChatTriggerProjectSource(ctx, ev.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if src == nil || !src.DirectEnabled {
			return false, nil
		}
		agent, err := srv.store.GetAgent(ctx, idA)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if agent == nil || !agent.DeletedAt.IsZero() || agent.ProjectID != ev.ProjectID {
			return false, nil
		}
		return true, nil
	default:
		return false, nil
	}
}

func validateChatTriggerCreate(w http.ResponseWriter, _ *http.Request, _ *Server, reqSourceID string) bool {
	id := normalizeChatSourceID(reqSourceID)
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			ValidationError(w, "source.id for chat triggers must be a valid conversation UUID or empty", nil)
			return false
		}
	}
	return true
}

func authorizeChatTriggerSource(w http.ResponseWriter, r *http.Request, srv *Server, projectID, reqSourceID string, reactOnly bool) (string, bool) {
	if srv == nil || !srv.chatTriggersEnabled() {
		ValidationError(w, "Chat triggers require the "+experiments.ChatTriggers+" experiment to be enabled", nil)
		return "", false
	}
	id := normalizeChatSourceID(reqSourceID)
	// Empty source.id is a dormant project-wide chat trigger allowed regardless of flags.
	if id == "" {
		return "", true
	}
	// Ruling 4 step 1: parse UUID (400).
	if _, err := uuid.Parse(id); err != nil {
		ValidationError(w, "source.id for chat triggers must be a valid conversation UUID or empty", nil)
		return "", false
	}

	// Ruling 4 step 2: load conversation and enforce active participant oracle guard
	// BEFORE revealing kind (409) or project ownership (400). Missing, soft-deleted,
	// or non-participant callers all receive uniform 404 Conversation.
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return "", false
	}
	conv, err := srv.store.GetConversation(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Conversation")
			return "", false
		}
		writeErrorFromErr(w, err, "")
		return "", false
	}
	if conv == nil || conv.DeletedAt != nil {
		NotFound(w, "Conversation")
		return "", false
	}
	mappedKind := mapHubConversationKind(conv.Kind)
	// When the project's group chat trigger source is already enabled for a
	// native group conversation belonging to this project, any caller who has
	// already passed trigger.create on projectID can read all project-scoped
	// group conversations (senderCanReadGroup) and may author triggers targeting
	// it without being a room-specific participant (preserving pre-Rev-4
	// bound-conversation authoring for project/hub/super admins).
	if mappedKind == "group" && mapHubConversationSurface(conv.Surface) == "native" &&
		conv.ProjectID != nil && *conv.ProjectID == projectID {
		src, sErr := srv.store.GetChatTriggerProjectSource(r.Context(), projectID)
		if sErr != nil && !errors.Is(sErr, store.ErrNotFound) {
			writeErrorFromErr(w, sErr, "")
			return "", false
		}
		if src != nil && src.GroupEnabled {
			return conv.ID, true
		}
	}

	switch ident := identity.(type) {
	case UserIdentity:
		isPart, pErr := srv.isActiveUserConversationParticipant(r.Context(), conv.ID, ident.ID())
		if pErr != nil {
			writeErrorFromErr(w, pErr, "")
			return "", false
		}
		if !isPart {
			NotFound(w, "Conversation")
			return "", false
		}
	case AgentIdentity:
		// For a DM the caller must be the DM's user participant (Ruling 4 step 2),
		// so agents always get uniform 404 for DMs. For groups, check active agent participation.
		if mappedKind == "direct" {
			NotFound(w, "Conversation")
			return "", false
		}
		participants, pErr := srv.store.ListParticipants(r.Context(), conv.ID)
		if pErr != nil {
			writeErrorFromErr(w, pErr, "")
			return "", false
		}
		isPart := false
		for _, p := range participants {
			if p.PrincipalKind == "agent" && p.PrincipalID == ident.ID() && p.LeftAt == nil {
				isPart = true
				break
			}
		}
		if !isPart {
			NotFound(w, "Conversation")
			return "", false
		}
	default:
		NotFound(w, "Conversation")
		return "", false
	}

	// Ruling 4 step 3: caller is an active participant, so specific kind/project errors
	// are not an oracle.
	if mapHubConversationSurface(conv.Surface) != "native" {
		writeError(w, http.StatusConflict, "conversation_not_bindable",
			"only native conversations can be used as chat trigger sources", nil)
		return "", false
	}

	switch mappedKind {
	case "group":
		if conv.ProjectID == nil || *conv.ProjectID != projectID {
			writeError(w, http.StatusBadRequest, "conversation_project_mismatch",
				"conversation does not belong to this project", nil)
			return "", false
		}
		src, sErr := srv.store.GetChatTriggerProjectSource(r.Context(), projectID)
		if sErr != nil && !errors.Is(sErr, store.ErrNotFound) {
			writeErrorFromErr(w, sErr, "")
			return "", false
		}
		if src == nil || !src.GroupEnabled {
			enableCmd := "scion trigger chat enable --group"
			ValidationError(w, "group chat trigger source is not enabled for this project; enable it first with: "+enableCmd, map[string]any{
				"conversationId": conv.ID,
				"enableCommand":  enableCmd,
			})
			return "", false
		}
		return conv.ID, true

	case "direct":
		if !reactOnly {
			writeError(w, http.StatusConflict, "conversation_not_bindable",
				"direct conversations can only be targeted by react-only triggers", nil)
			return "", false
		}
		kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		if parseErr != nil || kindA != "agent" || kindB != "user" {
			writeError(w, http.StatusConflict, "conversation_not_bindable",
				"only user-to-agent direct conversations can be used as chat trigger sources", nil)
			return "", false
		}
		if canonical, cErr := messages.DMConversationKey(kindA, idA, kindB, idB); cErr != nil || canonical != conv.ExternalRef {
			writeError(w, http.StatusConflict, "conversation_not_bindable",
				"only user-to-agent direct conversations can be used as chat trigger sources", nil)
			return "", false
		}
		// DM project ownership is the peer agent's agent.ProjectID (conv.ProjectID is nil).
		agent, aErr := srv.store.GetAgent(r.Context(), idA)
		if aErr != nil {
			if errors.Is(aErr, store.ErrNotFound) || errors.Is(aErr, store.ErrInvalidInput) {
				writeError(w, http.StatusBadRequest, "conversation_project_mismatch",
					"conversation does not belong to this project", nil)
				return "", false
			}
			writeErrorFromErr(w, aErr, "")
			return "", false
		}
		if agent == nil || !agent.DeletedAt.IsZero() || agent.ProjectID != projectID {
			writeError(w, http.StatusBadRequest, "conversation_project_mismatch",
				"conversation does not belong to this project", nil)
			return "", false
		}
		if !chatDirectTriggersEnabled(srv) {
			ValidationError(w, "Direct chat triggers require the "+experiments.ChatTriggersDirect+" experiment to be enabled", map[string]any{
				"experiment": experiments.ChatTriggersDirect,
			})
			return "", false
		}
		src, sErr := srv.store.GetChatTriggerProjectSource(r.Context(), projectID)
		if sErr != nil && !errors.Is(sErr, store.ErrNotFound) {
			writeErrorFromErr(w, sErr, "")
			return "", false
		}
		if src == nil || !src.DirectEnabled {
			enableCmd := "scion trigger chat enable --direct"
			ValidationError(w, "direct chat trigger source is not enabled for this project; enable it first with: "+enableCmd, map[string]any{
				"conversationId": conv.ID,
				"enableCommand":  enableCmd,
			})
			return "", false
		}
		return conv.ID, true

	default:
		writeError(w, http.StatusConflict, "conversation_not_bindable",
			"only group or direct conversations can be used as chat trigger sources", nil)
		return "", false
	}
}

func triggerIsReactOnly(tr *store.Trigger) bool {
	if tr == nil {
		return false
	}
	actions, err := trigger.Actions(*tr)
	if err != nil || len(actions) == 0 {
		return false
	}
	for _, a := range actions {
		if a.Type != store.TriggerActionReact {
			return false
		}
	}
	return true
}

func authorizeChatTriggerCreate(w http.ResponseWriter, r *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	return authorizeChatTriggerSource(w, r, srv, project.ID, reqSourceID, trigger.AuthoringActionsOnlyReact(r.Context()))
}

func validateAndAuthorizeChatTriggerUpdate(
	w http.ResponseWriter,
	r *http.Request,
	srv *Server,
	projectID, oldSourceKind, reqSourceID string,
	matchTypesProvided bool,
) (string, bool) {
	if oldSourceKind != store.TriggerSourceKindChat && !matchTypesProvided {
		ValidationError(w, "match.types is required when changing source.kind to chat", nil)
		return "", false
	}
	return authorizeChatTriggerSource(w, r, srv, projectID, reqSourceID, trigger.AuthoringActionsOnlyReact(r.Context()))
}

func reauthorizeChatTriggerStored(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	_, ok := authorizeChatTriggerSource(w, r, srv, projectID, tr.SourceID, triggerIsReactOnly(tr))
	return ok
}

func authorizeChatTriggerResume(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	_, ok := authorizeChatTriggerSource(w, r, srv, projectID, tr.SourceID, triggerIsReactOnly(tr))
	return ok
}

func chatTriggerSourceLimitMessage() string {
	return fmt.Sprintf("Chat trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}
