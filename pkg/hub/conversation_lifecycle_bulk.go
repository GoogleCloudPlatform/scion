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
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	bulkLifecycleDefaultLimit    = 100
	bulkLifecycleMaxLimit        = 500
	bulkLifecycleMaxInactiveDays = 36500
	bulkLifecycleExecTimeout     = 5 * time.Minute
)

// bulkLifecycleRequest is the JSON request body for POST /api/v1/conversations/bulk.
type bulkLifecycleRequest struct {
	Action          string     `json:"action"`                    // "archive" | "delete"
	InactiveDays    *int       `json:"inactiveDays,omitempty"`    // >= 1
	InactiveBefore  *time.Time `json:"inactiveBefore,omitempty"`  // absolute; wins if both given
	Kinds           []string   `json:"kinds,omitempty"`           // default ["direct"]; "group" requires projectId
	PeerKind        string     `json:"peerKind,omitempty"`        // direct only: "agent" (default) | "user" | "any"
	ProjectID       string     `json:"projectId,omitempty"`       // required iff kinds contains "group"
	IncludeArchived *bool      `json:"includeArchived,omitempty"` // delete only; default true
	DryRun          *bool      `json:"dryRun,omitempty"`          // default true when omitted
	Limit           *int       `json:"limit,omitempty"`           // default 100, capped at 500
}

// bulkLifecycleResponse is the JSON response for POST /api/v1/conversations/bulk.
type bulkLifecycleResponse struct {
	DryRun         bool                `json:"dryRun"`
	Action         string              `json:"action"`
	InactiveBefore time.Time           `json:"inactiveBefore"`
	Items          []bulkLifecycleItem `json:"items"`
	Truncated      bool                `json:"truncated"`
}

// bulkLifecycleItem describes a single candidate conversation in a bulk response.
type bulkLifecycleItem struct {
	ConversationID string            `json:"conversationId"`
	Kind           string            `json:"kind"`
	Key            string            `json:"key"`
	Peer           *conversationPeer `json:"peer"`
	ProjectID      *string           `json:"projectId"`
	DisplayName    string            `json:"displayName"`
	LastActivityAt time.Time         `json:"lastActivityAt"`
	ArchivedAt     *time.Time        `json:"archivedAt"`
	Status         string            `json:"status"`
	Reason         *string           `json:"reason"`
}

type bulkCandidate struct {
	conv           *store.Conversation
	kind           string
	key            string
	peer           *conversationPeer
	projectID      *string
	displayName    string
	lastActivityAt time.Time
	archivedAt     *time.Time
	topic          *WebChatTopic
}

// handleConversationBulk handles POST /api/v1/conversations/bulk.
func (s *Server) handleConversationBulk(w http.ResponseWriter, r *http.Request) {
	s.lifecycle().Bulk(w, r)
}

// Bulk implements POST /api/v1/conversations/bulk (design §3.4).
func (l *conversationLifecycle) Bulk(w http.ResponseWriter, r *http.Request) {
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

	// 2. User principal only (agents get 403).
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}
	// Request-level UAT write scope check before reading body or querying candidates.
	if cls == inboxCredentialToken && !l.s.authorizeInboxToken(w, r, token, permInboxWrite) {
		return
	}

	var req bulkLifecycleRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	// Validate action.
	switch req.Action {
	case "archive", "delete":
	default:
		BadRequest(w, "action must be 'archive' or 'delete'")
		return
	}

	// Resolve inactivity cutoff (inactiveBefore wins over inactiveDays).
	now := time.Now().UTC().Truncate(time.Microsecond)
	var cutoff time.Time
	switch {
	case req.InactiveBefore != nil:
		if req.InactiveBefore.IsZero() {
			ValidationError(w, "inactiveBefore must be a valid timestamp", nil)
			return
		}
		cutoff = req.InactiveBefore.UTC().Truncate(time.Microsecond)
	case req.InactiveDays != nil:
		if *req.InactiveDays < 1 || *req.InactiveDays > bulkLifecycleMaxInactiveDays {
			ValidationError(w, fmt.Sprintf("inactiveDays must be between 1 and %d", bulkLifecycleMaxInactiveDays), nil)
			return
		}
		cutoff = now.AddDate(0, 0, -*req.InactiveDays)
	default:
		ValidationError(w, "either inactiveDays or inactiveBefore is required", nil)
		return
	}
	if cutoff.After(now) {
		ValidationError(w, "inactivity cutoff must not be in the future", nil)
		return
	}

	// Validate kinds (default ["direct"]).
	wantDirect := false
	wantGroup := false
	if len(req.Kinds) == 0 {
		wantDirect = true
	} else {
		for _, k := range req.Kinds {
			switch k {
			case "direct":
				wantDirect = true
			case "group":
				wantGroup = true
			default:
				BadRequest(w, "kinds entries must be 'direct' or 'group'")
				return
			}
		}
	}

	// Validate peerKind (default "agent", direct only).
	peerKind := req.PeerKind
	if peerKind == "" {
		peerKind = "agent"
	}
	switch peerKind {
	case "agent", "user", "any":
	default:
		BadRequest(w, "peerKind must be 'agent', 'user', or 'any'")
		return
	}

	// Validate projectId (required iff kinds contains "group").
	projectID := strings.TrimSpace(req.ProjectID)
	if wantGroup && projectID == "" {
		BadRequest(w, "projectId is required when kinds includes 'group'")
		return
	}
	if !wantGroup && projectID != "" {
		BadRequest(w, "projectId is only valid when kinds includes 'group'")
		return
	}

	// Validate includeArchived (delete only; default true).
	includeArchived := true
	if req.IncludeArchived != nil {
		if req.Action == "archive" && *req.IncludeArchived {
			BadRequest(w, "includeArchived is only supported for delete")
			return
		}
		includeArchived = *req.IncludeArchived
	}

	// dryRun defaults to true when omitted.
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	// limit defaults to 100 and is capped at 500.
	limit := bulkLifecycleDefaultLimit
	if req.Limit != nil {
		if *req.Limit < 1 {
			BadRequest(w, "limit must be >= 1")
			return
		}
		limit = *req.Limit
		if limit > bulkLifecycleMaxLimit {
			limit = bulkLifecycleMaxLimit
		}
	}

	// Group authorization once for projectId (steps 3, 5, 6).
	var project *store.Project
	if wantGroup {
		var err error
		project, err = l.s.store.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				NotFound(w, "Project")
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if !l.s.authorize(w, r, projectResource(project), ActionRead) {
			return
		}
		if cls == inboxCredentialToken && !l.s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
			return
		}
		chatAction := ChatActionDelete
		if req.Action == "archive" {
			chatAction = ChatActionArchive
		}
		if !l.s.requireChatThreadAction(w, r, user, chatThreadRef{Project: project}, "Project", chatAction) {
			return
		}
	}

	l.s.mu.RLock()
	wcs := l.s.webChatStore
	l.s.mu.RUnlock()

	var candidates []bulkCandidate
	var groupActiveCount int

	if wantDirect && wcs != nil {
		dmCandidates, err := l.selectBulkDMCandidates(ctx, wcs, user, cls, token, peerKind, req.Action, includeArchived, cutoff, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list direct conversation candidates", nil)
			return
		}
		candidates = append(candidates, dmCandidates...)
	}

	if wantGroup && wcs != nil {
		groupCandidates, activeCount, err := l.selectBulkGroupCandidates(ctx, wcs, project.ID, req.Action, includeArchived, cutoff)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list group conversation candidates", nil)
			return
		}
		groupActiveCount = activeCount
		candidates = append(candidates, groupCandidates...)
	}

	// Oldest activity first, tie-break by conversation ID for deterministic ordering.
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].lastActivityAt.Equal(candidates[j].lastActivityAt) {
			return candidates[i].lastActivityAt.Before(candidates[j].lastActivityAt)
		}
		return candidates[i].conv.ID < candidates[j].conv.ID
	})

	truncated := len(candidates) > limit
	if truncated {
		candidates = candidates[:limit]
	}

	l.enrichBulkDMPeers(ctx, candidates)

	items := make([]bulkLifecycleItem, 0, len(candidates))
	if dryRun {
		remainingActive := groupActiveCount
		wouldStatus := "would_delete"
		if req.Action == "archive" {
			wouldStatus = "would_archive"
		}
		for _, cand := range candidates {
			item := cand.toItem()
			if cand.kind == "group" && cand.archivedAt == nil {
				if remainingActive <= 1 {
					item.Status = "skipped"
					reason := "last_thread"
					item.Reason = &reason
				} else {
					remainingActive--
					item.Status = wouldStatus
				}
			} else {
				item.Status = wouldStatus
			}
			items = append(items, item)
		}
	} else {
		// A 500-item execute page runs per-item transactions and side effects,
		// which can exceed the server's default WriteTimeout.
		extendWriteDeadline(ctx, w, l.s.config.WriteTimeout, bulkLifecycleExecTimeout)
		for _, cand := range candidates {
			item := l.executeBulkCandidate(ctx, wcs, req.Action, cutoff, cand)
			items = append(items, item)
		}
	}

	writeJSON(w, http.StatusOK, bulkLifecycleResponse{
		DryRun:         dryRun,
		Action:         req.Action,
		InactiveBefore: cutoff,
		Items:          items,
		Truncated:      truncated,
	})
}

func (l *conversationLifecycle) selectBulkDMCandidates(
	ctx context.Context,
	wcs WebChatStore,
	user UserIdentity,
	cls inboxCredential,
	token *ScopedUserIdentity,
	peerKind string,
	action string,
	includeArchived bool,
	cutoff time.Time,
	limit int,
) ([]bulkCandidate, error) {
	dms, err := wcs.ListDMs(ctx, user.ID())
	if err != nil {
		return nil, err
	}
	if len(dms) == 0 {
		return nil, nil
	}

	filtered := make([]WebChatDM, 0, len(dms))
	keys := make([]string, 0, len(dms))
	for _, dm := range dms {
		if peerKind != "any" && dm.PeerKind != peerKind {
			continue
		}
		filtered = append(filtered, dm)
		keys = append(keys, dm.ConversationKey)
	}
	if len(filtered) == 0 {
		return nil, nil
	}

	convsByRef, err := l.s.store.GetConversationsByExternalRefs(ctx, "native", keys)
	if err != nil {
		return nil, err
	}

	// Apply cheap predicates first and sort oldest-first so scoped-UAT checks
	// can memoize per peer and stop once limit+1 eligible candidates are found.
	type dmConvPair struct {
		dm   WebChatDM
		conv *store.Conversation
	}
	eligible := make([]dmConvPair, 0, len(filtered))
	for _, dm := range filtered {
		conv := convsByRef[dm.ConversationKey]
		if conv == nil || conv.Kind != "direct" || conv.Surface != "native" || conv.DeletedAt != nil {
			continue
		}
		if !authorizeDMRead(conv, user.Type(), user.ID()) {
			continue
		}
		if action == "archive" && conv.ArchivedAt != nil {
			continue
		}
		if action == "delete" && !includeArchived && conv.ArchivedAt != nil {
			continue
		}
		if conv.LastActivityAt.IsZero() || !conv.LastActivityAt.Before(cutoff) {
			continue
		}
		eligible = append(eligible, dmConvPair{dm: dm, conv: conv})
	}
	if len(eligible) == 0 {
		return nil, nil
	}

	sort.Slice(eligible, func(i, j int) bool {
		if !eligible[i].conv.LastActivityAt.Equal(eligible[j].conv.LastActivityAt) {
			return eligible[i].conv.LastActivityAt.Before(eligible[j].conv.LastActivityAt)
		}
		return eligible[i].conv.ID < eligible[j].conv.ID
	})

	var writeCheck *selfScopeCheck
	var peerAllowed map[string]bool
	if cls == inboxCredentialToken && token != nil {
		writeCheck = l.s.newSelfScopeCheck(ctx, token, permInboxWrite)
		peerAllowed = make(map[string]bool)
	}

	maxNeeded := limit + 1
	out := make([]bulkCandidate, 0, min(len(eligible), maxNeeded))
	for _, pair := range eligible {
		if writeCheck != nil {
			cacheKey := "user"
			if pair.dm.PeerKind != "user" {
				cacheKey = pair.dm.PeerKind + ":" + pair.dm.PeerID
			}
			allowed, cached := peerAllowed[cacheKey]
			if !cached {
				ok, err := l.s.tokenMayUseConversation(ctx, token, writeCheck, pair.conv)
				allowed = err == nil && ok
				peerAllowed[cacheKey] = allowed
			}
			if !allowed {
				continue
			}
		}
		out = append(out, bulkCandidate{
			conv:           pair.conv,
			kind:           "direct",
			key:            pair.dm.ConversationKey,
			peer:           &conversationPeer{Kind: pair.dm.PeerKind, ID: pair.dm.PeerID},
			displayName:    pair.conv.DisplayName,
			lastActivityAt: pair.conv.LastActivityAt,
			archivedAt:     pair.conv.ArchivedAt,
		})
		if len(out) >= maxNeeded {
			break
		}
	}
	return out, nil
}

func (l *conversationLifecycle) selectBulkGroupCandidates(
	ctx context.Context,
	wcs WebChatStore,
	projectID string,
	action string,
	includeArchived bool,
	cutoff time.Time,
) ([]bulkCandidate, int, error) {
	archivedFilter := store.ArchivedExclude
	if action == "delete" && includeArchived {
		archivedFilter = store.ArchivedInclude
	}

	topics, err := wcs.ListTopicsWithFilter(ctx, projectID, archivedFilter)
	if err != nil {
		return nil, 0, err
	}

	// Count total active (non-deleted, non-archived) topics in the project for
	// dry-run last-thread prediction.
	activeCount := 0
	if archivedFilter == store.ArchivedExclude {
		activeCount = len(topics)
	} else {
		for _, t := range topics {
			if t.ArchivedAt == nil {
				activeCount++
			}
		}
	}

	if len(topics) == 0 {
		return nil, activeCount, nil
	}

	refs := make([]string, 0, len(topics))
	topicRefs := make([]string, len(topics))
	for i, t := range topics {
		ref, refErr := messaging.ThreadConversationExternalRef(projectID, t.ID)
		if refErr != nil {
			continue
		}
		topicRefs[i] = ref
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil, activeCount, nil
	}
	convsByRef, err := l.s.store.GetConversationsByExternalRefs(ctx, "native", refs)
	if err != nil {
		return nil, 0, err
	}

	out := make([]bulkCandidate, 0, len(topics))
	for i := range topics {
		t := topics[i]
		ref := topicRefs[i]
		if ref == "" {
			continue
		}
		conv := convsByRef[ref]
		if conv == nil || conv.Kind != "group" || conv.Surface != "native" || conv.DeletedAt != nil {
			continue
		}
		if t.ConversationID == "" || conv.ID != t.ConversationID {
			continue
		}
		if conv.ProjectID == nil || *conv.ProjectID != projectID {
			continue
		}
		if action == "archive" && conv.ArchivedAt != nil {
			continue
		}
		if action == "delete" && !includeArchived && conv.ArchivedAt != nil {
			continue
		}
		if conv.LastActivityAt.IsZero() || !conv.LastActivityAt.Before(cutoff) {
			continue
		}
		pid := projectID
		displayName := t.Name
		if displayName == "" {
			displayName = conv.DisplayName
		}
		topicCopy := t
		out = append(out, bulkCandidate{
			conv:           conv,
			kind:           "group",
			key:            t.ID,
			projectID:      &pid,
			displayName:    displayName,
			lastActivityAt: conv.LastActivityAt,
			archivedAt:     conv.ArchivedAt,
			topic:          &topicCopy,
		})
	}
	return out, activeCount, nil
}

func (l *conversationLifecycle) enrichBulkDMPeers(ctx context.Context, candidates []bulkCandidate) {
	var userIDs, agentIDs []string
	for _, c := range candidates {
		if c.peer == nil {
			continue
		}
		switch c.peer.Kind {
		case "user":
			userIDs = append(userIDs, c.peer.ID)
		case "agent":
			agentIDs = append(agentIDs, c.peer.ID)
		}
	}

	var users map[string]*store.User
	if len(userIDs) > 0 {
		var err error
		if users, err = l.s.store.GetUsersByIDs(ctx, userIDs); err != nil {
			slog.Warn("bulk lifecycle: batched peer-user read failed", "users", len(userIDs), "error", err)
		}
	}
	var agents map[string]*store.Agent
	if len(agentIDs) > 0 {
		var err error
		if agents, err = l.s.store.GetAgentsByIDsIncludingDeleted(ctx, agentIDs); err != nil {
			slog.Warn("bulk lifecycle: batched peer-agent read failed", "agents", len(agentIDs), "error", err)
		}
	}

	for i := range candidates {
		peer := candidates[i].peer
		if peer == nil {
			continue
		}
		switch peer.Kind {
		case "user":
			if u := users[peer.ID]; u != nil {
				peer.Name = u.DisplayName
				if peer.Name == "" {
					peer.Name = u.Email
				}
			}
		case "agent":
			if a := agents[peer.ID]; a != nil {
				peer.Name = a.Name
				if peer.Name == "" {
					peer.Name = a.Slug
				}
			}
		}
		if candidates[i].displayName == "" {
			if peer.Name != "" {
				candidates[i].displayName = peer.Name
			} else {
				candidates[i].displayName = peer.ID
			}
		}
	}
}

func (c bulkCandidate) toItem() bulkLifecycleItem {
	return bulkLifecycleItem{
		ConversationID: c.conv.ID,
		Kind:           c.kind,
		Key:            c.key,
		Peer:           c.peer,
		ProjectID:      c.projectID,
		DisplayName:    c.displayName,
		LastActivityAt: c.lastActivityAt,
		ArchivedAt:     c.archivedAt,
	}
}

func (l *conversationLifecycle) executeBulkCandidate(
	ctx context.Context,
	wcs WebChatStore,
	action string,
	cutoff time.Time,
	cand bulkCandidate,
) bulkLifecycleItem {
	item := cand.toItem()
	setSkipped := func(reason string) bulkLifecycleItem {
		item.Status = "skipped"
		r := reason
		item.Reason = &r
		return item
	}
	setFailed := func(reason string) bulkLifecycleItem {
		item.Status = "error"
		r := reason
		item.Reason = &r
		return item
	}

	switch cand.kind {
	case "direct":
		if action == "delete" {
			err := l.deleteNativeDM(ctx, cand.key, cand.conv.ID, &cutoff)
			switch {
			case err == nil:
				item.Status = "deleted"
				return item
			case errors.Is(err, ErrLifecycleSkipped):
				return setSkipped("became_active")
			case errors.Is(err, store.ErrNotFound):
				return setSkipped("not_found")
			default:
				slog.Error("bulk lifecycle: delete direct failed", "conversation_id", cand.conv.ID, "error", err)
				return setFailed("internal_error")
			}
		}
		// Direct archive.
		now := time.Now().UTC().Truncate(time.Microsecond)
		updated, err := l.s.store.SetConversationArchived(ctx, cand.conv.ID, &now, store.ArchivePredicate{InactiveBefore: &cutoff})
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				existing, getErr := l.s.store.GetConversation(ctx, cand.conv.ID)
				if getErr == nil && existing != nil && !existing.LastActivityAt.Before(cutoff) {
					return setSkipped("became_active")
				}
				return setSkipped("not_found")
			}
			slog.Error("bulk lifecycle: archive direct failed", "conversation_id", cand.conv.ID, "error", err)
			return setFailed("internal_error")
		}
		l.s.events.PublishChatDMLifecycleEvent(ctx, cand.key, "archived", updated.ID)
		item.ArchivedAt = updated.ArchivedAt
		item.Status = "archived"
		return item

	case "group":
		if action == "delete" {
			err := l.deleteTopic(ctx, wcs, cand.topic, DeleteTopicOptions{
				ArchivedAware:  true,
				InactiveBefore: &cutoff,
			})
			switch {
			case err == nil:
				item.Status = "deleted"
				return item
			case errors.Is(err, ErrLastThread):
				return setSkipped("last_thread")
			case errors.Is(err, ErrLifecycleSkipped):
				return setSkipped("became_active")
			case errors.Is(err, store.ErrNotFound):
				return setSkipped("not_found")
			default:
				slog.Error("bulk lifecycle: delete group failed", "conversation_id", cand.conv.ID, "topic_id", cand.topic.ID, "error", err)
				return setFailed("internal_error")
			}
		}
		// Group archive.
		now := time.Now().UTC().Truncate(time.Microsecond)
		err := wcs.ArchiveTopicGuarded(ctx, cand.topic.ID, &now, &cutoff)
		switch {
		case err == nil:
			updatedTopic, tErr := wcs.GetTopic(ctx, cand.topic.ID)
			if tErr == nil && updatedTopic != nil {
				item.ArchivedAt = updatedTopic.ArchivedAt
				l.s.events.PublishChatTopicEvent(ctx, updatedTopic.ProjectID, "archived", *updatedTopic)
			} else {
				topicCopy := *cand.topic
				topicCopy.ArchivedAt = &now
				item.ArchivedAt = &now
				l.s.events.PublishChatTopicEvent(ctx, topicCopy.ProjectID, "archived", topicCopy)
			}
			item.Status = "archived"
			return item
		case errors.Is(err, ErrLastThread):
			return setSkipped("last_thread")
		case errors.Is(err, ErrLifecycleSkipped):
			return setSkipped("became_active")
		case errors.Is(err, store.ErrNotFound), errors.Is(err, ErrConversationNotLinked):
			return setSkipped("not_found")
		default:
			slog.Error("bulk lifecycle: archive group failed", "conversation_id", cand.conv.ID, "topic_id", cand.topic.ID, "error", err)
			return setFailed("internal_error")
		}
	}

	return setSkipped("not_found")
}
