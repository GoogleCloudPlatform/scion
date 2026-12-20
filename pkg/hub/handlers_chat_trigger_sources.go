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

// PutChatTriggerSourcesRequest is the partial-update request body for
// PUT /api/v1/projects/{projectId}/trigger-sources/chat.
// Absent fields are left unchanged; an empty body (both absent) returns 400.
type PutChatTriggerSourcesRequest struct {
	Group  *bool `json:"group,omitempty"`
	Direct *bool `json:"direct,omitempty"`
}

// ChatTriggerSourcesResponse is the JSON representation of the project-level
// chat trigger source switch (GET/PUT/DELETE .../trigger-sources/chat).
// Group and Direct return the stored flags unmasked; DirectActive reports
// whether direct coverage is active (stored Direct && experiment enabled).
// UpdatedBy is strictly an opaque user UUID (omitted when no row exists).
type ChatTriggerSourcesResponse struct {
	Group        bool       `json:"group"`
	Direct       bool       `json:"direct"`
	DirectActive bool       `json:"directActive"`
	UpdatedBy    string     `json:"updatedBy,omitempty"`
	UpdatedAt    *time.Time `json:"updatedAt,omitempty"`
}

type chatTriggerSourcesAuditPayload struct {
	Group        *bool `json:"group,omitempty"`
	Direct       *bool `json:"direct,omitempty"`
	GroupBefore  bool  `json:"group_before"`
	DirectBefore bool  `json:"direct_before"`
	GroupAfter   bool  `json:"group_after"`
	DirectAfter  bool  `json:"direct_after"`
}

func chatTriggerSourcesToResponse(s *Server, src *store.ChatTriggerProjectSource) ChatTriggerSourcesResponse {
	if src == nil {
		return ChatTriggerSourcesResponse{
			Group:        false,
			Direct:       false,
			DirectActive: false,
		}
	}
	var updatedAt *time.Time
	if !src.UpdatedAt.IsZero() {
		ts := src.UpdatedAt
		updatedAt = &ts
	}
	return ChatTriggerSourcesResponse{
		Group:        src.GroupEnabled,
		Direct:       src.DirectEnabled,
		DirectActive: src.DirectEnabled && chatDirectTriggersEnabled(s),
		UpdatedBy:    src.UpdatedBy,
		UpdatedAt:    updatedAt,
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

func emitChatTriggerSourcesAudit(s *Server, ctx context.Context, mutationType, projectID string, reqGroup, reqDirect *bool, beforeGroup, beforeDirect, afterGroup, afterDirect bool) {
	payloadBytes, _ := json.Marshal(chatTriggerSourcesAuditPayload{
		Group:        reqGroup,
		Direct:       reqDirect,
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
	if req.Group == nil && req.Direct == nil {
		ValidationError(w, "At least one of group or direct must be specified", nil)
		return
	}
	if req.Direct != nil && *req.Direct && !chatDirectTriggersEnabled(s) {
		ValidationError(w, "Direct chat triggers require the "+experiments.ChatTriggersDirect+" experiment to be enabled", map[string]any{
			"experiment": experiments.ChatTriggersDirect,
		})
		return
	}

	var (
		groupBefore       bool
		directBefore      bool
		noOp              bool
		result            *store.ChatTriggerProjectSource
		purgedEvents      int
		purgedFires       int
		purgedPayloadRefs []string
	)
	if err := s.store.WithTx(r.Context(), func(tx store.Store) error {
		// Re-read the before-state inside the transaction so concurrent PUTs
		// compute accurate before/after values and purge transitions.
		existing, err := tx.GetChatTriggerProjectSource(r.Context(), projectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if existing != nil {
			groupBefore = existing.GroupEnabled
			directBefore = existing.DirectEnabled
		}

		nextGroup := groupBefore
		if req.Group != nil {
			nextGroup = *req.Group
		}
		nextDirect := directBefore
		if req.Direct != nil {
			nextDirect = *req.Direct
		}

		// A no-op PUT (resulting flags unchanged) returns 200 with no audit and no purge.
		if groupBefore == nextGroup && directBefore == nextDirect {
			noOp = true
			result = existing
			return nil
		}

		updated := &store.ChatTriggerProjectSource{
			ProjectID:     projectID,
			GroupEnabled:  nextGroup,
			DirectEnabled: nextDirect,
			UpdatedBy:     userIdent.ID(),
		}
		if err := tx.UpsertChatTriggerProjectSource(r.Context(), updated); err != nil {
			return err
		}
		// Disabling direct (stored true -> false) purges direct events, fires,
		// and overflow payloadRefs atomically with the flag write, regardless of
		// experiment state; disabling group does not purge historical group rows.
		if directBefore && !nextDirect {
			var pErr error
			purgedEvents, purgedFires, purgedPayloadRefs, pErr = tx.DeleteChatTriggerDirectDataForProject(r.Context(), projectID)
			if pErr != nil {
				return pErr
			}
		}
		result = updated
		return nil
	}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if noOp {
		writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, result))
		return
	}

	if len(purgedPayloadRefs) > 0 && s.storage != nil {
		trigger.PurgeOverflowObjects(r.Context(), s.storage, purgedPayloadRefs, slog.Default())
	}

	emitChatTriggerSourcesAudit(s, r.Context(), mutationTypeChatTriggerSourcesUpdated, projectID,
		req.Group, req.Direct, groupBefore, directBefore, result.GroupEnabled, result.DirectEnabled)

	slog.InfoContext(r.Context(), mutationTypeChatTriggerSourcesUpdated,
		"event", mutationTypeChatTriggerSourcesUpdated,
		"project_id", projectID,
		"actor_id", userIdent.ID(),
		"group_before", groupBefore,
		"direct_before", directBefore,
		"group_after", result.GroupEnabled,
		"direct_after", result.DirectEnabled,
		"direct_events_purged", purgedEvents,
		"direct_fires_purged", purgedFires,
		"direct_payload_refs_purged", len(purgedPayloadRefs),
	)

	writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, result))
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

	var (
		groupBefore       bool
		directBefore      bool
		noOp              bool
		purgedEvents      int
		purgedFires       int
		purgedPayloadRefs []string
	)
	if err := s.store.WithTx(r.Context(), func(tx store.Store) error {
		existing, err := tx.GetChatTriggerProjectSource(r.Context(), projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				noOp = true
				return nil
			}
			return err
		}
		if existing == nil {
			noOp = true
			return nil
		}
		groupBefore = existing.GroupEnabled
		directBefore = existing.DirectEnabled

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

	if noOp {
		writeJSON(w, http.StatusOK, chatTriggerSourcesToResponse(s, nil))
		return
	}

	if len(purgedPayloadRefs) > 0 && s.storage != nil {
		trigger.PurgeOverflowObjects(r.Context(), s.storage, purgedPayloadRefs, slog.Default())
	}

	if groupBefore || directBefore {
		falseVal := false
		emitChatTriggerSourcesAudit(s, r.Context(), mutationTypeChatTriggerSourcesDeleted, projectID,
			&falseVal, &falseVal, groupBefore, directBefore, false, false)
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
