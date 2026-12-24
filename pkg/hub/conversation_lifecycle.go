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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type conversationArchiveAuditSummary struct {
	Action    string `json:"action,omitempty"`
	Archived  bool   `json:"archived"`
	ProjectID string `json:"project_id,omitempty"`
	TopicID   string `json:"topic_id,omitempty"`
}

// conversationLifecycle implements conversation delete, archive, unarchive,
// and topic deletion behind one service boundary so canonical
// /api/v1/conversations routes and /api/v1/chat/topics/{id} share
// authorization, store operations, side effects, and events.
type conversationLifecycle struct {
	s *Server
}

func (s *Server) lifecycle() *conversationLifecycle {
	return &conversationLifecycle{s: s}
}

// parseArchivedFilter parses the ?archived=exclude|include|only query
// parameter. When the hub.conversation_lifecycle experiment is off, the
// parameter is ignored and ArchivedExclude is returned (design §3.4).
// Returns (filter, ok); on an invalid value when enabled, writes 400 and
// returns ("", false).
func parseArchivedFilter(w http.ResponseWriter, r *http.Request, enabled bool) (store.ArchivedFilter, bool) {
	if !enabled {
		return store.ArchivedExclude, true
	}
	raw := r.URL.Query().Get("archived")
	switch raw {
	case "", string(store.ArchivedExclude):
		return store.ArchivedExclude, true
	case string(store.ArchivedInclude):
		return store.ArchivedInclude, true
	case string(store.ArchivedOnly):
		return store.ArchivedOnly, true
	default:
		BadRequest(w, "invalid 'archived' parameter: must be one of exclude, include, only")
		return "", false
	}
}

// handleDeleteConversation handles DELETE /api/v1/conversations/{id}.
func (s *Server) handleDeleteConversation(w http.ResponseWriter, r *http.Request, id string) {
	s.lifecycle().Delete(w, r, id)
}

// handleArchiveConversation handles POST /api/v1/conversations/{id}/archive.
func (s *Server) handleArchiveConversation(w http.ResponseWriter, r *http.Request, id string) {
	s.lifecycle().Archive(w, r, id)
}

// handleUnarchiveConversation handles POST /api/v1/conversations/{id}/unarchive.
func (s *Server) handleUnarchiveConversation(w http.ResponseWriter, r *http.Request, id string) {
	s.lifecycle().Unarchive(w, r, id)
}

// Delete soft-deletes a conversation by UUID following the design §3.4
// authorization order:
//  1. Experiment hub.conversation_lifecycle enabled (else 404).
//  2. User principal only, via session or UAT (agents get 403).
//  3. Resolve conversation and verify caller read visibility (else 404).
//  4. Require surface == "native" (else 409 unsupported_surface); a group
//     without a project gets 409 unsupported_conversation.
//  5. UAT write scope: inbox:write on the conversation's boundary (+ agent:read
//     on the peer agent for DMs).
//  6. Action check (canonical participation for DMs; ChatActionDelete for groups).
//  7. Last-active-thread rule inside the store transaction -> 409 last_thread.
func (l *conversationLifecycle) Delete(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	// 1. Experiment gate.
	if !l.s.experimentEnabled(experiments.ConversationLifecycle) {
		NotFound(w, "Conversation")
		return
	}

	// 2. User principal only (agents are refused 403, independent of CLI gate).
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// 3. Resolve conversation and check read visibility (missing/deleted/invisible -> 404).
	conv, ok := l.resolveVisibleConversation(w, r, user, id)
	if !ok {
		return
	}

	// 4. Surface gate.
	if conv.Surface != "native" {
		writeError(w, http.StatusConflict, "unsupported_surface",
			"conversation lifecycle actions are only supported for native conversations", nil)
		return
	}

	switch conv.Kind {
	case "direct":
		// 5. UAT write scope (inbox:write on peer agent's project or hub boundary + agent:read on peer).
		if cls == inboxCredentialToken && !l.authorizeTokenConversationWrite(w, r, token, conv) {
			return
		}
		// 6. Action check: canonical participation was already verified in step 3.
		if err := l.deleteNativeDM(ctx, conv.ExternalRef, conv.ID, nil); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "Conversation")
				return
			}
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to delete conversation", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return

	case "group":
		project, ok := l.authorizeGroupLifecycle(w, r, user, cls, token, conv, ChatActionDelete)
		if !ok {
			return
		}
		l.s.mu.RLock()
		wcs := l.s.webChatStore
		l.s.mu.RUnlock()
		if wcs == nil {
			// Reachable only when web chat is disabled (e.g. minimal hub tests)
			// where no webchat_topic rows exist, so the last-thread rule does not apply.
			if err := l.s.store.DeleteConversation(ctx, conv.ID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					NotFound(w, "Conversation")
					return
				}
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to delete conversation", nil)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		topic, ok := l.resolveLinkedTopic(w, ctx, wcs, project.ID, conv)
		if !ok {
			return
		}
		if err := l.deleteTopic(ctx, wcs, topic, DeleteTopicOptions{ArchivedAware: true}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "Conversation")
				return
			}
			if errors.Is(err, ErrLastThread) {
				writeError(w, http.StatusConflict, "last_thread", "cannot delete the last active thread", nil)
				return
			}
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to delete conversation", nil)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return

	default:
		writeError(w, http.StatusConflict, "unsupported_conversation",
			"conversation lifecycle actions are not supported for this conversation kind", nil)
	}
}

// Archive handles POST /api/v1/conversations/{id}/archive.
func (l *conversationLifecycle) Archive(w http.ResponseWriter, r *http.Request, id string) {
	l.setArchived(w, r, id, true)
}

// Unarchive handles POST /api/v1/conversations/{id}/unarchive.
func (l *conversationLifecycle) Unarchive(w http.ResponseWriter, r *http.Request, id string) {
	l.setArchived(w, r, id, false)
}

func (l *conversationLifecycle) setArchived(w http.ResponseWriter, r *http.Request, id string, archive bool) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}
	ctx := r.Context()

	// 1. Experiment gate.
	if !l.s.experimentEnabled(experiments.ConversationLifecycle) {
		NotFound(w, "Conversation")
		return
	}

	// 2. Principal and credential extraction.
	user := GetUserIdentityFromContext(ctx)
	agent := GetAgentIdentityFromContext(ctx)
	if user == nil && agent == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	var at *time.Time
	action := "unarchived"
	if archive {
		now := time.Now().UTC().Truncate(time.Microsecond)
		at = &now
		action = "archived"
	}

	var (
		caller  Identity
		conv    *store.Conversation
		updated *store.Conversation
		topicID string
	)

	if user != nil {
		caller = user
		// 3. Resolve conversation and check read visibility.
		conv, ok = l.resolveVisibleConversation(w, r, user, id)
		if !ok {
			return
		}

		// 4. Surface gate.
		if conv.Surface != "native" {
			writeError(w, http.StatusConflict, "unsupported_surface",
				"conversation lifecycle actions are only supported for native conversations", nil)
			return
		}

		switch conv.Kind {
		case "direct":
			// 5. UAT write scope.
			if cls == inboxCredentialToken && !l.authorizeTokenConversationWrite(w, r, token, conv) {
				return
			}
			// 6. Canonical participation verified in step 3.
			var err error
			updated, err = l.s.store.SetConversationArchived(ctx, conv.ID, at, store.ArchivePredicate{})
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					NotFound(w, "Conversation")
					return
				}
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update conversation archive state", nil)
				return
			}
			l.s.events.PublishChatDMLifecycleEvent(ctx, conv.ExternalRef, action, updated.ID)

		case "group":
			project, ok := l.authorizeGroupLifecycle(w, r, user, cls, token, conv, ChatActionArchive)
			if !ok {
				return
			}
			l.s.mu.RLock()
			wcs := l.s.webChatStore
			l.s.mu.RUnlock()
			if wcs == nil {
				// Reachable only when web chat is disabled (e.g. minimal hub tests)
				// where no webchat_topic rows exist, so the last-thread rule does not apply.
				var err error
				updated, err = l.s.store.SetConversationArchived(ctx, conv.ID, at, store.ArchivePredicate{})
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						NotFound(w, "Conversation")
						return
					}
					writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update conversation archive state", nil)
					return
				}
			} else {
				topic, ok := l.resolveLinkedTopic(w, ctx, wcs, project.ID, conv)
				if !ok {
					return
				}
				topicID = topic.ID
				updated, ok = l.archiveLinkedTopic(w, ctx, wcs, conv, topic, at, action)
				if !ok {
					return
				}
			}

		default:
			writeError(w, http.StatusConflict, "unsupported_conversation",
				"conversation lifecycle actions are not supported for this conversation kind", nil)
			return
		}
	} else {
		caller = agent
		// 3a. Agent credential class guard.
		if cls != inboxCredentialAgent {
			Forbidden(w)
			return
		}

		// 3b. Load conversation and check read visibility without leaking existence.
		var err error
		conv, err = l.s.store.GetConversation(ctx, id)
		if err != nil {
			writeStoreErr(w, err, "Conversation")
			return
		}
		switch conv.Kind {
		case "direct":
			if !authorizeDMRead(conv, agent.Type(), agent.ID()) {
				NotFound(w, "Conversation")
				return
			}
			Forbidden(w)
			return
		case "group":
			canRead, readErr := l.s.canReadGroupConversation(ctx, agent, conv)
			if readErr != nil {
				writeErrorFromErr(w, readErr, "")
				return
			}
			if !canRead {
				NotFound(w, "Conversation")
				return
			}
		default:
			NotFound(w, "Conversation")
			return
		}

		// 3c. Surface gate.
		if conv.Surface != "native" {
			writeError(w, http.StatusConflict, "unsupported_surface",
				"conversation lifecycle actions are only supported for native conversations", nil)
			return
		}

		// 3d. Project and WebChatStore requirement (fail closed).
		if conv.ProjectID == nil || *conv.ProjectID == "" {
			writeError(w, http.StatusConflict, "unsupported_conversation",
				"group conversation has no project", nil)
			return
		}
		if agent.ProjectID() == "" || agent.ProjectID() != *conv.ProjectID {
			NotFound(w, "Conversation")
			return
		}
		l.s.mu.RLock()
		wcs := l.s.webChatStore
		l.s.mu.RUnlock()
		if wcs == nil {
			Forbidden(w)
			return
		}

		// 3e. Linked topic resolution.
		topic, ok := l.resolveLinkedTopic(w, ctx, wcs, *conv.ProjectID, conv)
		if !ok {
			return
		}
		topicID = topic.ID

		// 3f. #general topic guard.
		if topic.IsGeneral {
			Forbidden(w)
			return
		}

		// 3g. Creator provenance check.
		if topic.CreatedByKind != webchat.TopicCreatorAgent || topic.CreatedBy == "" || agent.ID() == "" || topic.CreatedBy != agent.ID() {
			Forbidden(w)
			return
		}

		// 3h. Active participant check.
		isPart, partErr := isConversationParticipant(ctx, l.s.store, conv.ID, "agent", agent.ID())
		if partErr != nil {
			writeErrorFromErr(w, partErr, "")
			return
		}
		if !isPart {
			Forbidden(w)
			return
		}

		// 3i. Guarded mutation and SSE event publish.
		updated, ok = l.archiveLinkedTopic(w, ctx, wcs, conv, topic, at, action)
		if !ok {
			return
		}
	}

	var projectID string
	if updated.ProjectID != nil {
		projectID = *updated.ProjectID
	}
	beforeJSON, _ := json.Marshal(conversationArchiveAuditSummary{
		Archived:  conv.ArchivedAt != nil,
		ProjectID: projectID,
		TopicID:   topicID,
	})
	afterJSON, _ := json.Marshal(conversationArchiveAuditSummary{
		Action:    action,
		Archived:  updated.ArchivedAt != nil,
		ProjectID: projectID,
		TopicID:   topicID,
	})
	l.s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "inbox.conversation.archive",
		TargetType:    "conversation",
		TargetID:      updated.ID,
		BeforeSummary: string(beforeJSON),
		AfterSummary:  string(afterJSON),
	})

	resp := []conversationResponse{{Conversation: *updated}}
	l.s.labelListedConversations(ctx, resp, normalizeFeedPrincipalKind(caller.Type()), caller.ID())
	writeJSON(w, http.StatusOK, map[string]any{"conversation": resp[0]})
}

// archiveLinkedTopic executes ArchiveTopicGuarded, reloads the conversation
// and topic, and publishes the topic lifecycle SSE event.
func (l *conversationLifecycle) archiveLinkedTopic(
	w http.ResponseWriter,
	ctx context.Context,
	wcs WebChatStore,
	conv *store.Conversation,
	topic *WebChatTopic,
	at *time.Time,
	action string,
) (*store.Conversation, bool) {
	if err := wcs.ArchiveTopicGuarded(ctx, topic.ID, at, nil); err != nil {
		switch {
		case errors.Is(err, ErrLastThread):
			writeError(w, http.StatusConflict, "last_thread", "cannot archive the last active thread", nil)
		case errors.Is(err, ErrConversationNotLinked):
			writeError(w, http.StatusConflict, "conversation_not_linked",
				"thread is not linked to a conversation", nil)
		case errors.Is(err, store.ErrNotFound):
			NotFound(w, "Conversation")
		default:
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update conversation archive state", nil)
		}
		return nil, false
	}
	updated, err := l.s.store.GetConversation(ctx, conv.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Conversation")
			return nil, false
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to reload conversation", nil)
		return nil, false
	}
	// Reload topic so ArchivedAt reflects the persisted value.
	updatedTopic, tErr := wcs.GetTopic(ctx, topic.ID)
	if tErr == nil && updatedTopic != nil {
		l.s.events.PublishChatTopicEvent(ctx, updatedTopic.ProjectID, action, *updatedTopic)
	} else {
		topic.ArchivedAt = updated.ArchivedAt
		l.s.events.PublishChatTopicEvent(ctx, topic.ProjectID, action, *topic)
	}
	return updated, true
}

// DeleteTopicRoute implements DELETE /api/v1/chat/topics/{topicId}. It remains
// ungated by hub.conversation_lifecycle; the archived-aware last-active-thread
// rule applies only when hub.conversation_lifecycle is enabled (design §6).
func (l *conversationLifecycle) DeleteTopicRoute(w http.ResponseWriter, r *http.Request, topicID string) {
	ctx := r.Context()
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := l.s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	l.s.mu.RLock()
	wcs := l.s.webChatStore
	l.s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	topic, err := wcs.GetTopic(ctx, topicID)
	if err != nil || topic == nil {
		NotFound(w, "Thread")
		return
	}

	project, err := l.s.store.GetProject(ctx, topic.ProjectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !l.s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	if !l.s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
		return
	}
	// Deleting the thread is its delete action (chatThreadAccess).
	if !l.s.requireChatThreadAction(w, r, user, chatThreadRef{Key: topicID, Project: project}, "Thread", ChatActionDelete) {
		return
	}

	archivedAware := l.s.experimentEnabled(experiments.ConversationLifecycle)
	if err := l.deleteTopic(ctx, wcs, topic, DeleteTopicOptions{ArchivedAware: archivedAware}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Thread")
			return
		}
		if errors.Is(err, ErrLastThread) {
			if archivedAware {
				writeError(w, http.StatusConflict, "last_thread", "cannot delete the last active thread", nil)
			} else {
				ValidationError(w, "cannot delete the last thread", nil)
			}
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to delete thread", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// authorizeGroupLifecycle executes steps 4b, 5, and 6 for a native group
// conversation on the canonical /api/v1/conversations/{id} routes.
func (l *conversationLifecycle) authorizeGroupLifecycle(
	w http.ResponseWriter,
	r *http.Request,
	user UserIdentity,
	cls inboxCredential,
	token *ScopedUserIdentity,
	conv *store.Conversation,
	action string,
) (*store.Project, bool) {
	ctx := r.Context()
	if conv.ProjectID == nil || *conv.ProjectID == "" {
		writeError(w, http.StatusConflict, "unsupported_conversation",
			"group conversation has no project", nil)
		return nil, false
	}
	project, err := l.s.store.GetProject(ctx, *conv.ProjectID)
	if err != nil {
		NotFound(w, "Conversation")
		return nil, false
	}
	// 5. UAT write scope (inbox:write for the project).
	if cls == inboxCredentialToken && !l.s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
		return nil, false
	}
	// 6. Action check via chatThreadAccess (project.chat_post).
	if !l.s.requireChatThreadAction(w, r, user, chatThreadRef{
		Project:        project,
		ConversationID: conv.ID,
	}, "Conversation", action) {
		return nil, false
	}
	return project, true
}

// resolveLinkedTopic resolves the webchat_topic backing a native group
// conversation. Writes 409 conversation_not_linked if the conversation has no
// linked topic row.
func (l *conversationLifecycle) resolveLinkedTopic(
	w http.ResponseWriter,
	ctx context.Context,
	wcs WebChatStore,
	projectID string,
	conv *store.Conversation,
) (*WebChatTopic, bool) {
	_, topicID, parseErr := messaging.ParseThreadConversationExternalRef(conv.ExternalRef)
	if parseErr != nil || topicID == "" {
		writeError(w, http.StatusConflict, "conversation_not_linked",
			"conversation is not linked to a project thread", nil)
		return nil, false
	}
	topic, err := wcs.GetTopic(ctx, topicID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to load thread", nil)
		return nil, false
	}
	if topic == nil || topic.ProjectID != projectID || topic.ConversationID != conv.ID {
		writeError(w, http.StatusConflict, "conversation_not_linked",
			"conversation is not linked to a project thread", nil)
		return nil, false
	}
	return topic, true
}

// deleteTopic soft-deletes a topic and runs post-commit side effects shared by
// DELETE /api/v1/conversations/{id} and DELETE /api/v1/chat/topics/{id}.
func (l *conversationLifecycle) deleteTopic(ctx context.Context, wcs WebChatStore, topic *WebChatTopic, opts DeleteTopicOptions) error {
	if err := wcs.DeleteTopicWithOptions(ctx, topic.ID, opts); err != nil {
		return err
	}
	l.s.deleteChatTriggerDataOfConversation(ctx, topic.ConversationID)
	l.s.events.PublishChatTopicEvent(ctx, topic.ProjectID, "deleted", *topic)
	l.s.deleteScheduledMessagesOfConversation(ctx, topic.ID)
	l.s.deleteMessageStarsOfConversation(ctx, topic.ID)
	l.s.deleteMessageReactionsOfConversation(ctx, topic.ID)
	l.s.removeDeletedTopicFromThreadGroups(ctx, topic)
	return nil
}

// deleteChatTriggerDataOfConversation removes chat trigger_events (and facts
// snapshots) and trigger_fires for a deleted conversation in a detached
// finalizationContext. Failures are logged with counts and reconciled by
// generic trigger history retention.
func (s *Server) deleteChatTriggerDataOfConversation(ctx context.Context, conversationID string) {
	if s == nil || s.store == nil || conversationID == "" {
		return
	}
	finCtx, finCancel := finalizationContext(ctx)
	defer finCancel()
	events, fires, err := s.store.DeleteChatTriggerDataForConversation(finCtx, conversationID)
	if err != nil {
		slog.WarnContext(finCtx, "trigger.chat.conversation_delete_cleanup_failed",
			"conversation_id", conversationID,
			"events_deleted", events,
			"fires_deleted", fires,
			"error", err,
		)
	}
}

// resolveVisibleConversation loads a live conversation by ID and confirms the
// user can read it; missing, soft-deleted, or unreadable conversations all
// answer 404 so the route is never an existence oracle.
func (l *conversationLifecycle) resolveVisibleConversation(w http.ResponseWriter, r *http.Request, user UserIdentity, id string) (*store.Conversation, bool) {
	ctx := r.Context()
	conv, err := l.s.store.GetConversation(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Conversation")
		return nil, false
	}

	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, user.Type(), user.ID()) {
			NotFound(w, "Conversation")
			return nil, false
		}
		return conv, true
	}

	canRead, err := l.s.canReadGroupConversation(ctx, user, conv)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if !canRead {
		NotFound(w, "Conversation")
		return nil, false
	}
	return conv, true
}

// authorizeTokenConversationWrite checks that a scoped user access token holds
// inbox:write for conv (and agent:read on the peer agent for agent DMs).
func (l *conversationLifecycle) authorizeTokenConversationWrite(w http.ResponseWriter, r *http.Request, token *ScopedUserIdentity, conv *store.Conversation) bool {
	return l.s.authorizeTokenConversation(w, r, token, permInboxWrite, conv)
}

// deleteNativeDM soft-deletes a native DM conversation in the webchat store and
// runs post-commit cleanup (scheduled messages, stars, and live lifecycle event).
func (l *conversationLifecycle) deleteNativeDM(ctx context.Context, dmKey, expectConvID string, inactiveBefore *time.Time) error {
	l.s.mu.RLock()
	wcs := l.s.webChatStore
	l.s.mu.RUnlock()
	if wcs == nil {
		// Fallback when webchat store is not initialized (e.g. minimal hub tests):
		// still soft-delete the Ent conversation row.
		if expectConvID != "" {
			if err := l.s.store.DeleteConversation(ctx, expectConvID); err != nil {
				return err
			}
			l.s.events.PublishChatDMLifecycleEvent(ctx, dmKey, "deleted", expectConvID)
		}
		return nil
	}

	deletedConvID, err := wcs.SoftDeleteDM(ctx, dmKey, expectConvID, inactiveBefore)
	if err != nil {
		return err
	}
	if deletedConvID == "" {
		deletedConvID = expectConvID
	}

	// Best-effort post-commit side effects (logged on error).
	l.s.deleteScheduledMessagesOfConversation(ctx, dmKey)
	l.s.deleteMessageStarsOfConversation(ctx, dmKey)
	l.s.deleteMessageReactionsOfConversation(ctx, dmKey)
	l.s.events.PublishChatDMLifecycleEvent(ctx, dmKey, "deleted", deletedConvID)
	return nil
}
