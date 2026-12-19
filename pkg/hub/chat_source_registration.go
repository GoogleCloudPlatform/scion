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
		b, err := srv.store.GetChatTriggerBinding(ctx, ev.ProjectID, ev.SourceID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if b == nil || b.ProjectID != ev.ProjectID || b.ConversationID != ev.SourceID {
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
		optIn, err := srv.store.GetChatTriggerDirectOptIn(ctx, ev.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return false, nil
			}
			return false, err
		}
		if optIn == nil || optIn.ProjectID != ev.ProjectID {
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

func authorizeChatTriggerSource(w http.ResponseWriter, r *http.Request, srv *Server, projectID, reqSourceID string) (string, bool) {
	if srv == nil || !srv.chatTriggersEnabled() {
		ValidationError(w, "Chat triggers require the "+experiments.ChatTriggers+" experiment to be enabled", nil)
		return "", false
	}
	id := normalizeChatSourceID(reqSourceID)
	if id == "" {
		return "", true
	}
	if _, err := uuid.Parse(id); err != nil {
		ValidationError(w, "source.id for chat triggers must be a valid conversation UUID or empty", nil)
		return "", false
	}
	b, err := srv.store.GetChatTriggerBinding(r.Context(), projectID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			// 994-rescope §6.5 (ptone/scion#10797): NEVER bind implicitly for any
			// principal. Refuse with the exact status/shape `trigger chat bind`
			// produces for this principal, and print the bind hint when a human
			// participant could bind the conversation.
			userIdent, ok := validateChatTriggerBindPrincipal(w, r)
			if !ok {
				return "", false
			}
			if _, ok := srv.validateChatTriggerBindConversation(w, r, projectID, id, userIdent); !ok {
				return "", false
			}
			bindCmd := "scion trigger chat bind " + id
			ValidationError(w, "conversation is not bound as a chat trigger source in this project; bind it first with: "+bindCmd, map[string]any{
				"conversationId": id,
				"bindCommand":    bindCmd,
			})
			return "", false
		}
		writeErrorFromErr(w, err, "")
		return "", false
	}
	return b.ConversationID, true
}

func authorizeChatTriggerCreate(w http.ResponseWriter, r *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	return authorizeChatTriggerSource(w, r, srv, project.ID, reqSourceID)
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
	return authorizeChatTriggerSource(w, r, srv, projectID, reqSourceID)
}

func reauthorizeChatTriggerStored(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	_, ok := authorizeChatTriggerSource(w, r, srv, projectID, tr.SourceID)
	return ok
}

func authorizeChatTriggerResume(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	_, ok := authorizeChatTriggerSource(w, r, srv, projectID, tr.SourceID)
	return ok
}

func chatTriggerSourceLimitMessage() string {
	return fmt.Sprintf("Chat trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}
