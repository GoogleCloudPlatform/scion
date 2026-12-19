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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const triggerChatManagePermission = "trigger.chat_manage"

const (
	mutationTypeChatTriggerSourcesUpdated = "trigger.chat.sources.updated"
	mutationTypeChatTriggerSourcesDeleted = "trigger.chat.sources.deleted"
)

// PutChatTriggerSourcesRequest is the full-replace request body for
// PUT /api/v1/projects/{projectId}/trigger-sources/chat.
type PutChatTriggerSourcesRequest struct {
	Group  bool `json:"group"`
	Direct bool `json:"direct"`
}

// ChatTriggerSourcesResponse is the JSON representation of the project-level
// chat trigger source switch (GET/PUT/DELETE .../trigger-sources/chat).
// UpdatedBy is strictly an opaque user UUID (omitted when no row exists).
type ChatTriggerSourcesResponse struct {
	Group     bool       `json:"group"`
	Direct    bool       `json:"direct"`
	UpdatedBy string     `json:"updatedBy,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

type chatTriggerSourcesAuditPayload struct {
	GroupBefore  bool `json:"group_before"`
	DirectBefore bool `json:"direct_before"`
	GroupAfter   bool `json:"group_after"`
	DirectAfter  bool `json:"direct_after"`
}

func chatTriggerSourcesToResponse(s *Server, src *store.ChatTriggerProjectSource) ChatTriggerSourcesResponse {
	if src == nil {
		return ChatTriggerSourcesResponse{
			Group:  false,
			Direct: false,
		}
	}
	direct := src.DirectEnabled && chatDirectTriggersEnabled(s)
	var updatedAt *time.Time
	if !src.UpdatedAt.IsZero() {
		ts := src.UpdatedAt
		updatedAt = &ts
	}
	return ChatTriggerSourcesResponse{
		Group:     src.GroupEnabled,
		Direct:    direct,
		UpdatedBy: src.UpdatedBy,
		UpdatedAt: updatedAt,
	}
}

func handleProjectChatTriggerSources(srv *Server, w http.ResponseWriter, r *http.Request, projectID string) {
	srv.handleChatTriggerSources(w, r, projectID)
}

// handleChatTriggerSources handles:
//   - GET    /api/v1/projects/{projectId}/trigger-sources/chat
//   - PUT    /api/v1/projects/{projectId}/trigger-sources/chat
//   - DELETE /api/v1/projects/{projectId}/trigger-sources/chat
//
// All routes are gated by hub.triggers + hub.chat_triggers (404 when off).
func (s *Server) handleChatTriggerSources(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.chatTriggersEnabled() {
		NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.getChatTriggerSources(w, r, projectID)
	case http.MethodPut:
		s.putChatTriggerSources(w, r, projectID)
	case http.MethodDelete:
		s.deleteChatTriggerSources(w, r, projectID)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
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

func authorizeChatTriggerManage(s *Server, w http.ResponseWriter, r *http.Request, projectID string) (UserIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return nil, false
	}
	if identity.Type() == "agent" {
		writeForbidden(w, "Agents cannot manage project chat trigger sources")
		return nil, false
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok || s.authzService == nil {
		writeForbidden(w, "Only authenticated users can manage project chat trigger sources")
		return nil, false
	}
	res := Resource{
		Type:       permissions.ResourceTrigger,
		ID:         projectID,
		ParentType: permissions.ResourceProject,
		ParentID:   projectID,
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(userIdent),
		Credential: credentialContextForIdentity(userIdent),
		Resource:   res,
		Action:     Action(permissions.ActionChatManage),
		Permission: triggerChatManagePermission,
	})
	if !decision.Allowed {
		logAuthzDenial(r, identity, res, Action(permissions.ActionChatManage), decision.Reason)
		writeForbidden(w, "You don't have permission to manage chat trigger sources in this project")
		return nil, false
	}
	return userIdent, true
}

func (s *Server) getChatTriggerSources(w http.ResponseWriter, r *http.Request, projectID string) {
	if !checkAgentReadScope(w, r) {
		return
	}
	if agentIdent := GetAgentIdentityFromContext(r.Context()); agentIdent != nil {
		if agentIdent.ProjectID() != projectID {
			Forbidden(w)
			return
		}
	}
	proj, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if !s.authorize(w, r, authz.ProjectResource(proj), ActionRead) {
		return
	}

	src, err := s.store.GetChatTriggerProjectSource(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, nil))
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, src))
}

func emitChatTriggerSourcesAudit(s *Server, ctx context.Context, mutationType, projectID string, beforeGroup, beforeDirect, afterGroup, afterDirect bool) {
	payloadBytes, _ := json.Marshal(chatTriggerSourcesAuditPayload{
		GroupBefore:  beforeGroup,
		DirectBefore: beforeDirect,
		GroupAfter:   afterGroup,
		DirectAfter:  afterDirect,
	})
	beforeBytes, _ := json.Marshal(map[string]bool{
		"group":  beforeGroup,
		"direct": beforeDirect,
	})
	record := &store.MutationAuditRecord{
		MutationType:  mutationType,
		TargetType:    permissions.ResourceProject,
		TargetID:      projectID,
		BeforeSummary: string(beforeBytes),
		AfterSummary:  string(payloadBytes),
		Timestamp:     time.Now(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	s.emitMutationAuditSync(ctx, record)
}

func (s *Server) putChatTriggerSources(w http.ResponseWriter, r *http.Request, projectID string) {
	userIdent, ok := authorizeChatTriggerManage(s, w, r, projectID)
	if !ok {
		return
	}

	if _, err := s.store.GetProject(r.Context(), projectID); err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	var req PutChatTriggerSourcesRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}
	if req.Direct && !chatDirectTriggersEnabled(s) {
		ValidationError(w, "Direct chat triggers require the "+experiments.ChatTriggersDirect+" experiment to be enabled", map[string]any{
			"experiment": experiments.ChatTriggersDirect,
		})
		return
	}

	existing, err := s.store.GetChatTriggerProjectSource(r.Context(), projectID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}
	var groupBefore, directBefore bool
	if existing != nil {
		groupBefore = existing.GroupEnabled
		directBefore = existing.DirectEnabled
	}

	// Ruling 2: a no-op PUT (same flags) returns 200 with no audit record and no purge.
	if groupBefore == req.Group && directBefore == req.Direct {
		writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, existing))
		return
	}

	updated := &store.ChatTriggerProjectSource{
		ProjectID:     projectID,
		GroupEnabled:  req.Group,
		DirectEnabled: req.Direct,
		UpdatedBy:     userIdent.ID(),
	}
	var (
		purgedEvents      int
		purgedFires       int
		purgedPayloadRefs []string
	)
	if err := s.store.WithTx(r.Context(), func(tx store.Store) error {
		if err := tx.UpsertChatTriggerProjectSource(r.Context(), updated); err != nil {
			return err
		}
		// Ruling 2: direct true -> false purges direct events, fires, and
		// payloadRefs atomically with the flag write; group true -> false does
		// NOT purge (group history stays to retention).
		if directBefore && !req.Direct {
			var pErr error
			purgedEvents, purgedFires, purgedPayloadRefs, pErr = tx.DeleteChatTriggerDirectDataForProject(r.Context(), projectID)
			if pErr != nil {
				return pErr
			}
		}
		return nil
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if len(purgedPayloadRefs) > 0 && s.storage != nil {
		trigger.PurgeOverflowObjects(r.Context(), s.storage, purgedPayloadRefs, slog.Default())
	}

	emitChatTriggerSourcesAudit(s, r.Context(), mutationTypeChatTriggerSourcesUpdated, projectID,
		groupBefore, directBefore, updated.GroupEnabled, updated.DirectEnabled)

	slog.InfoContext(r.Context(), mutationTypeChatTriggerSourcesUpdated,
		"event", mutationTypeChatTriggerSourcesUpdated,
		"project_id", projectID,
		"actor_id", userIdent.ID(),
		"group_before", groupBefore,
		"direct_before", directBefore,
		"group_after", updated.GroupEnabled,
		"direct_after", updated.DirectEnabled,
		"direct_events_purged", purgedEvents,
		"direct_fires_purged", purgedFires,
		"direct_payload_refs_purged", len(purgedPayloadRefs),
	)

	writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, updated))
}

func (s *Server) deleteChatTriggerSources(w http.ResponseWriter, r *http.Request, projectID string) {
	userIdent, ok := authorizeChatTriggerManage(s, w, r, projectID)
	if !ok {
		return
	}

	if _, err := s.store.GetProject(r.Context(), projectID); err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	existing, err := s.store.GetChatTriggerProjectSource(r.Context(), projectID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}
	if existing == nil {
		writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, nil))
		return
	}

	groupBefore := existing.GroupEnabled
	directBefore := existing.DirectEnabled
	var (
		purgedEvents      int
		purgedFires       int
		purgedPayloadRefs []string
	)
	if err := s.store.WithTx(r.Context(), func(tx store.Store) error {
		if err := tx.DeleteChatTriggerProjectSource(r.Context(), projectID); err != nil {
			return err
		}
		if directBefore {
			var pErr error
			purgedEvents, purgedFires, purgedPayloadRefs, pErr = tx.DeleteChatTriggerDirectDataForProject(r.Context(), projectID)
			if pErr != nil {
				return pErr
			}
		}
		return nil
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if len(purgedPayloadRefs) > 0 && s.storage != nil {
		trigger.PurgeOverflowObjects(r.Context(), s.storage, purgedPayloadRefs, slog.Default())
	}

	if groupBefore || directBefore {
		emitChatTriggerSourcesAudit(s, r.Context(), mutationTypeChatTriggerSourcesDeleted, projectID,
			groupBefore, directBefore, false, false)
	}

	slog.InfoContext(r.Context(), mutationTypeChatTriggerSourcesDeleted,
		"event", mutationTypeChatTriggerSourcesDeleted,
		"project_id", projectID,
		"actor_id", userIdent.ID(),
		"group_before", groupBefore,
		"direct_before", directBefore,
		"group_after", false,
		"direct_after", false,
		"direct_events_purged", purgedEvents,
		"direct_fires_purged", purgedFires,
		"direct_payload_refs_purged", len(purgedPayloadRefs),
	)

	writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, nil))
}
