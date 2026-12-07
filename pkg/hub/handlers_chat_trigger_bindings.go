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
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// CreateChatTriggerBindingRequest is the request body for
// POST /api/v1/projects/{projectId}/trigger-sources/chat/bindings.
type CreateChatTriggerBindingRequest struct {
	ConversationID string `json:"conversationId"`
}

// ChatTriggerBindingResponse is the JSON representation of a conversation
// trigger binding.
type ChatTriggerBindingResponse struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"projectId"`
	ConversationID string    `json:"conversationId"`
	BoundBy        string    `json:"boundBy"`
	CreatedAt      time.Time `json:"createdAt"`
}

// ListChatTriggerBindingsResponse is the response body for
// GET /api/v1/projects/{projectId}/trigger-sources/chat/bindings.
type ListChatTriggerBindingsResponse struct {
	Bindings []ChatTriggerBindingResponse `json:"bindings"`
}

func chatTriggerBindingToResponse(b store.ChatTriggerBinding) ChatTriggerBindingResponse {
	return ChatTriggerBindingResponse{
		ID:             b.ID,
		ProjectID:      b.ProjectID,
		ConversationID: b.ConversationID,
		BoundBy:        b.BoundBy,
		CreatedAt:      b.CreatedAt,
	}
}

// handleChatTriggerBindings handles:
//   - GET    /api/v1/projects/{projectId}/trigger-sources/chat/bindings
//   - POST   /api/v1/projects/{projectId}/trigger-sources/chat/bindings
//   - DELETE /api/v1/projects/{projectId}/trigger-sources/chat/bindings/{id}
//
// All routes are gated by hub.triggers + hub.chat_triggers (404 when off).
func (s *Server) handleChatTriggerBindings(w http.ResponseWriter, r *http.Request, projectID, tail string) {
	if !s.chatTriggersEnabled() {
		NotFound(w, "route")
		return
	}
	tail = strings.Trim(tail, "/")
	if tail == "" {
		switch r.Method {
		case http.MethodGet:
			s.listChatTriggerBindings(w, r, projectID)
		case http.MethodPost:
			s.createChatTriggerBinding(w, r, projectID)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		}
		return
	}
	if strings.Contains(tail, "/") {
		NotFound(w, "Chat trigger binding")
		return
	}
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}
	s.deleteChatTriggerBinding(w, r, projectID, tail)
}

func (s *Server) isActiveUserConversationParticipant(ctx context.Context, conversationID, userID string) (bool, error) {
	participants, err := s.store.ListParticipants(ctx, conversationID)
	if err != nil {
		return false, err
	}
	for _, p := range participants {
		if p.PrincipalKind == "user" && p.PrincipalID == userID && p.LeftAt == nil {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) listChatTriggerBindings(w http.ResponseWriter, r *http.Request, projectID string) {
	// sec10048 H1 + triggers-arch ruling: mirror handleTriggers / handleTriggerEvents
	// by enforcing agent read scope and same-project isolation before triggerAccessDecision.
	if !checkAgentReadScope(w, r) {
		return
	}
	if agentIdent := GetAgentIdentityFromContext(r.Context()); agentIdent != nil {
		if agentIdent.ProjectID() != projectID {
			Forbidden(w)
			return
		}
	}
	if !s.authorizeTriggerAccess(w, r, projectID, ActionRead) {
		return
	}
	bindings, err := s.store.ListChatTriggerBindings(r.Context(), projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	resp := ListChatTriggerBindingsResponse{
		Bindings: make([]ChatTriggerBindingResponse, 0, len(bindings)),
	}
	for _, b := range bindings {
		resp.Bindings = append(resp.Bindings, chatTriggerBindingToResponse(b))
	}
	writeJSON(w, http.StatusOK, resp)
}

// validateChatTriggerBindPrincipal enforces the principal boundary for binding
// a conversation as a chat trigger source: agents and non-user principals are
// refused with 403. Shared by createChatTriggerBinding and unbound-conversation
// refusal in authorizeChatTriggerSource so both return the identical status and
// error body for every principal without writing any binding row.
func validateChatTriggerBindPrincipal(w http.ResponseWriter, r *http.Request) (UserIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return nil, false
	}
	// triggers-arch GO #3: bind/unbind refuses agent principals with 403.
	if identity.Type() == "agent" {
		writeForbidden(w, "Agents cannot bind conversations as trigger sources")
		return nil, false
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		writeForbidden(w, "Only authenticated users can bind conversations as trigger sources")
		return nil, false
	}
	return userIdent, true
}

// validateChatTriggerBindConversation verifies the read-only conversation
// preconditions for binding convID in projectID (active user participation
// before existence/kind checks, group kind, and project ownership). Shared by
// createChatTriggerBinding and authorizeChatTriggerSource (unbound refusal).
func (s *Server) validateChatTriggerBindConversation(
	w http.ResponseWriter,
	r *http.Request,
	projectID, convID string,
	userIdent UserIdentity,
) (*store.Conversation, bool) {
	// sec10048 M1 + triggers-arch ruling: check conversation participation BEFORE
	// revealing conversation kind (direct 409) or project membership (400), and
	// answer 404 for both missing and unauthorized-on-existing conversations so
	// POST is never an existence or kind oracle.
	isParticipant, err := s.isActiveUserConversationParticipant(r.Context(), convID, userIdent.ID())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if !isParticipant {
		NotFound(w, "Conversation")
		return nil, false
	}

	conv, err := s.store.GetConversation(r.Context(), convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Conversation")
			return nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if conv.DeletedAt != nil {
		NotFound(w, "Conversation")
		return nil, false
	}
	// Amendment A1.1 + rev10048 O2: only group/topic conversations can be bound
	// in R4 (refuse direct, dm, or any non-group kind with 409).
	if mapHubConversationKind(conv.Kind) != "group" {
		writeError(w, http.StatusConflict, "conversation_not_bindable",
			"only group conversations can be bound as trigger sources", nil)
		return nil, false
	}
	// [D3]: binding project must equal conversation.project_id from the conversation row.
	if conv.ProjectID == nil || *conv.ProjectID != projectID {
		writeError(w, http.StatusBadRequest, "conversation_project_mismatch",
			"conversation does not belong to this project", nil)
		return nil, false
	}
	return conv, true
}

func (s *Server) createChatTriggerBinding(w http.ResponseWriter, r *http.Request, projectID string) {
	userIdent, ok := validateChatTriggerBindPrincipal(w, r)
	if !ok {
		return
	}
	if !s.authorizeTriggerAccess(w, r, projectID, ActionCreate) {
		return
	}

	var req CreateChatTriggerBindingRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}
	convID := normalizeChatSourceID(req.ConversationID)
	if _, err := uuid.Parse(convID); err != nil {
		ValidationError(w, "conversationId must be a valid conversation UUID", nil)
		return
	}

	conv, ok := s.validateChatTriggerBindConversation(w, r, projectID, convID, userIdent)
	if !ok {
		return
	}

	binding := &store.ChatTriggerBinding{
		ProjectID:      projectID,
		ConversationID: conv.ID,
		BoundBy:        userIdent.ID(),
	}
	if err := s.store.CreateChatTriggerBinding(r.Context(), binding); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeError(w, http.StatusConflict, "binding_already_exists",
				"conversation is already bound as a trigger source in this project", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.InfoContext(r.Context(), "trigger.chat.binding.created",
		"event", "trigger.chat.binding.created",
		"project_id", projectID,
		"conversation_id", conv.ID,
		"binding_id", binding.ID,
		"bound_by", userIdent.ID(),
	)

	writeJSON(w, http.StatusCreated, chatTriggerBindingToResponse(*binding))
}

func (s *Server) deleteChatTriggerBinding(w http.ResponseWriter, r *http.Request, projectID, targetID string) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	// triggers-arch GO #3: bind/unbind refuses agent principals with 403.
	if identity.Type() == "agent" {
		writeForbidden(w, "Agents cannot unbind conversations as trigger sources")
		return
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		writeForbidden(w, "Only authenticated users can unbind conversations as trigger sources")
		return
	}

	// sec10048 M1 + triggers-arch GO #3 & ruling: project-level authz BEFORE
	// binding lookup so callers lacking trigger.delete and trigger.create receive
	// 403 identically for existing and missing targets (no existence oracle).
	delDec := s.triggerAccessDecision(r.Context(), projectID, ActionDelete, nil)
	createDec := s.triggerAccessDecision(r.Context(), projectID, ActionCreate, nil)
	if !delDec.allowed && !createDec.allowed {
		writeForbidden(w, "You don't have permission to unbind conversations in this project")
		return
	}

	cleanTarget := normalizeChatSourceID(targetID)
	binding, err := s.store.GetChatTriggerBinding(r.Context(), projectID, cleanTarget)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Chat trigger binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Callers who hold trigger.create (not trigger.delete) must be an active
	// participant of the bound conversation; unauthorized-on-existing answers 404
	// identically to missing (no existence oracle).
	if !delDec.allowed {
		isPart, pErr := s.isActiveUserConversationParticipant(r.Context(), binding.ConversationID, userIdent.ID())
		if pErr != nil {
			writeErrorFromErr(w, pErr, "")
			return
		}
		if !isPart {
			NotFound(w, "Chat trigger binding")
			return
		}
	}

	if err := s.store.DeleteChatTriggerBinding(r.Context(), projectID, binding.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Chat trigger binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.InfoContext(r.Context(), "trigger.chat.binding.deleted",
		"event", "trigger.chat.binding.deleted",
		"project_id", projectID,
		"conversation_id", binding.ConversationID,
		"binding_id", binding.ID,
		"bound_by", binding.BoundBy,
		"unbound_by", userIdent.ID(),
	)

	w.WriteHeader(http.StatusNoContent)
}
