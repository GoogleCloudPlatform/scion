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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// conversationResponse wraps a conversation with its participants for API responses.
type conversationResponse struct {
	store.Conversation
	Participants []store.ConversationParticipant `json:"participants,omitempty"`
	// DMPeer is the other party of a direct conversation, relative to the
	// caller, resolved from the canonical DM key. Set on list responses
	// only, so clients can label DMs that carry no display name.
	DMPeer *conversationPeer `json:"dmPeer,omitempty"`
	// ThreadName is the name of the webchat topic linked to a native group
	// conversation that has no display name of its own. Set on list
	// responses only.
	ThreadName string `json:"threadName,omitempty"`
}

// conversationPeer identifies the other principal of a direct conversation.
type conversationPeer struct {
	Kind string `json:"kind"`           // user | agent
	ID   string `json:"id"`             // principal UUID
	Name string `json:"name,omitempty"` // agent name or user display name/email; empty if unresolved
}

// conversationListResponse is the response for listing conversations.
type conversationListResponse struct {
	Conversations []conversationResponse `json:"conversations"`
	Total         int                    `json:"total"`
	Truncated     bool                   `json:"truncated"`
	Cursor        string                 `json:"cursor,omitempty"`
}

// createConversationRequest is the request body for creating a conversation.
type createConversationRequest struct {
	DisplayName string `json:"displayName"`
	ProjectID   string `json:"projectId"`
	Kind        string `json:"kind"`
	// ThreadGroupID optionally files the new conversation into a thread
	// group of its project (ptone/scion#4424). It is validated before the
	// conversation is minted.
	ThreadGroupID string `json:"threadGroupId,omitempty"`
	// Participants optionally lists initial participants to add to the new
	// group conversation (ptone/scion#11236). Each entry is validated and
	// resolved before the conversation is minted so a failed call leaves
	// nothing behind.
	Participants []addParticipantRequest `json:"participants,omitempty"`
}

// setDefaultAgentRequest is the request body for setting the default agent.
type setDefaultAgentRequest struct {
	AgentID string `json:"agentId"`
}

// handleListConversations handles GET /api/v1/conversations (list) and
// POST /api/v1/conversations (create). Go's http.ServeMux matches the
// exact path (no trailing slash) to this handler, so POST must be
// dispatched here to be reachable.
func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// fall through to list logic below
	case http.MethodPost:
		s.handleCreateConversation(w, r)
		return
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}
	if cls == inboxCredentialToken && !s.authorizeInboxToken(w, r, token, permInboxRead) {
		return
	}

	archivedFilter, ok := parseArchivedFilter(w, r, s.experimentEnabled(experiments.ConversationLifecycle))
	if !ok {
		return
	}

	principalKind := normalizeFeedPrincipalKind(identity.Type())
	principalID := identity.ID()

	// Get all conversations for the caller matching the archived filter.
	conversations, err := s.store.GetConversationsForPrincipalFiltered(ctx, principalKind, principalID, store.ConversationFilter{
		Archived: archivedFilter,
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	q := r.URL.Query()
	kindFilter := q.Get("kind")
	surfaceFilter := q.Get("surface")
	projectFilter := q.Get("project_id")
	agentIDFilter := q.Get("agent_id")
	includeProjectGroups := q.Get("include_project_groups")
	limitStr := q.Get("limit")

	limit := 0
	if limitStr != "" {
		n, parseErr := strconv.Atoi(limitStr)
		if parseErr != nil || n < 1 {
			BadRequest(w, "invalid 'limit' parameter: must be a positive integer")
			return
		}
		limit = n
	}

	// Listing union (design doc §3.2 addendum, review round 1 finding #2):
	// a separate, purely additive query parameter drives the union, so it
	// can never narrow the rest of the list. project_id keeps its existing
	// narrowing semantics for API callers, unchanged — reusing it to also
	// gate the union meant every conversation whose ProjectID didn't match
	// (including every DM, which has ProjectID == nil) was silently
	// dropped. Without include_project_groups, behavior is unchanged, to
	// avoid enumerating every project a caller belongs to.
	if includeProjectGroups != "" && s.canReadProject(ctx, identity, includeProjectGroups) {
		groupConvs, groupErr := s.listAllGroupConversations(ctx, includeProjectGroups, archivedFilter)
		if groupErr != nil {
			slog.WarnContext(ctx, "handleListConversations: include_project_groups union failed",
				"projectID", includeProjectGroups, "error", groupErr)
		} else {
			seen := make(map[string]bool, len(conversations))
			for _, c := range conversations {
				seen[c.ID] = true
			}
			for _, c := range groupConvs {
				if !seen[c.ID] {
					conversations = append(conversations, c)
					seen[c.ID] = true
				}
			}
		}
	}

	// Optional participant filter: restrict to conversations that the
	// specified agent also actively participates in. We never look up the
	// agent row to return 403/404 — unknown, inaccessible, or cross-project
	// agents simply yield an empty intersection (200 OK) so this parameter
	// cannot be used as an existence oracle.
	var agentConvIDs map[string]struct{}
	if agentIDFilter != "" {
		agentConvs, agentErr := s.store.GetConversationsForPrincipal(ctx, "agent", agentIDFilter)
		if agentErr != nil {
			writeErrorFromErr(w, agentErr, "")
			return
		}
		agentConvIDs = make(map[string]struct{}, len(agentConvs))
		for _, c := range agentConvs {
			agentConvIDs[c.ID] = struct{}{}
		}
	}

	// Apply client-side filtering.
	// For direct conversations, verify canonical DM key authorization to ensure
	// stale or forged participant rows cannot grant list visibility.
	// For agent callers, also apply Hub-off cross-project guard (silently
	// exclude rather than 403 mid-list, per design §7).
	agentIdent := GetAgentIdentityFromContext(ctx)
	var tokenCheck *selfScopeCheck
	if cls == inboxCredentialToken {
		tokenCheck = s.newSelfScopeCheck(ctx, token, permInboxRead)
	}
	// The list shows only group conversations the caller can read now: a
	// participant row is an index, not a grant. A token is checked as its
	// user here; the token boundary is checked below.
	readerIdentity := identity
	if token != nil {
		readerIdentity = token.UserIdentity
	}
	groupReads := newGroupReadMemo(s, readerIdentity)
	droppedGroups := 0
	var filtered []store.Conversation
	for _, conv := range conversations {
		if kindFilter != "" && conv.Kind != kindFilter {
			continue
		}
		if surfaceFilter != "" && conv.Surface != surfaceFilter {
			continue
		}
		if projectFilter != "" {
			if conv.ProjectID == nil || *conv.ProjectID != projectFilter {
				continue
			}
		}
		if agentConvIDs != nil {
			if _, ok := agentConvIDs[conv.ID]; !ok {
				continue
			}
			// For direct conversations, also verify the target agent is named
			// in the canonical DM key so stale or forged participant rows
			// cannot produce a false match.
			if conv.Kind == "direct" && !isCanonicalDMParticipant(conv.ExternalRef, "agent", agentIDFilter) {
				continue
			}
		}
		if conv.Kind != "direct" && !groupReads.canRead(ctx, &conv) {
			droppedGroups++
			continue
		}
		// For direct conversations, verify the caller is named in the canonical
		// DM key. A stale participant row that does not match the key must not
		// grant listing visibility.
		if conv.Kind == "direct" && !isCanonicalDMParticipant(conv.ExternalRef, principalKind, principalID) {
			continue
		}
		// Hub-off guard: agent callers must not see cross-project DMs when
		// the feature is disabled. Silently filter rather than 403 mid-list.
		if agentIdent != nil && !s.isCrossProjectReadAllowed(ctx, &conv, agentIdent) {
			continue
		}
		// A token lists only conversations inside its boundary, and a
		// direct conversation with an agent only when it may read that
		// agent. A lookup error drops the row rather than fail the list.
		if tokenCheck != nil {
			if visible, err := s.tokenMayUseConversation(ctx, token, tokenCheck, &conv); err != nil || !visible {
				continue
			}
		}
		filtered = append(filtered, conv)
	}
	if droppedGroups > 0 {
		slog.DebugContext(ctx, "conversation list omitted group conversations the caller cannot read",
			"count", droppedGroups)
	}

	// Review round 2 finding #1: GetConversationsForPrincipal returns the
	// caller's participations in no set order, and the union appended
	// project groups after them — so limit truncated arbitrarily, and a
	// caller with >= limit participations got zero union groups (exactly
	// the "why can't I see my conversation" symptom AC-10 exists to fix).
	// Sort by the same order the store itself uses (last_activity_at DESC,
	// id DESC as tie-break) before limiting, so the N most recently active
	// conversations win regardless of which side of the union they came
	// from.
	//
	// Review round 3 finding #5: GET /conversations is not cursor-paged at
	// all — it reads no cursor parameter, and conversationListResponse
	// never sets one (hubclient's Cursor field belongs to
	// ConversationMessagesOptions, a different type). limit truncates this
	// sorted, merged list in one shot; a caller wanting more raises limit.
	sort.Slice(filtered, func(i, j int) bool {
		if !filtered[i].LastActivityAt.Equal(filtered[j].LastActivityAt) {
			return filtered[i].LastActivityAt.After(filtered[j].LastActivityAt)
		}
		return filtered[i].ID > filtered[j].ID
	})

	// Apply limit.
	total := len(filtered)
	truncated := false
	if limit > 0 && total > limit {
		filtered = filtered[:limit]
		truncated = true
	}

	// Build response WITHOUT participants (available via GET /conversations/{id}).
	// This avoids an N+1 query — one ListParticipants call per conversation.
	result := conversationListResponse{
		Conversations: make([]conversationResponse, 0, len(filtered)),
		Total:         total,
		Truncated:     truncated,
	}
	for _, conv := range filtered {
		result.Conversations = append(result.Conversations, conversationResponse{
			Conversation: conv,
		})
	}
	s.labelListedConversations(ctx, result.Conversations, principalKind, principalID)

	writeJSON(w, http.StatusOK, result)
}

// labelListedConversations fills the list-only labels of each response:
// DMPeer for direct conversations and ThreadName for unnamed native groups
// linked to a webchat topic (ptone/scion#3499). Native conversations minted
// on the message path carry no display name, so without these a client has
// nothing to show. Names are best-effort: lookup failures are logged and
// leave the label without a name rather than failing the list. Peer names
// are fetched with one batched lookup per principal kind.
func (s *Server) labelListedConversations(ctx context.Context, convs []conversationResponse, callerKind, callerID string) {
	var agentIDs, userIDs []string
	for i := range convs {
		c := &convs[i]
		switch c.Kind {
		case "direct":
			peer := dmPeerOf(c.ExternalRef, callerKind, callerID)
			if peer == nil {
				continue
			}
			c.DMPeer = peer
			switch peer.Kind {
			case "agent":
				agentIDs = append(agentIDs, peer.ID)
			case "user":
				userIDs = append(userIDs, peer.ID)
			}
		case "group":
			// The Surface check is defensive: linkedTopic already returns
			// nil for any non-thread external_ref.
			if c.DisplayName != "" || c.Surface != "native" {
				continue
			}
			// One topic lookup per unnamed thread-backed group, bounded
			// by the list limit when one is set; each is a primary-key read.
			topic, err := s.linkedTopic(ctx, &c.Conversation)
			if err != nil {
				slog.WarnContext(ctx, "conversation list: thread name lookup failed",
					"conversationID", c.ID, "error", err)
				continue
			}
			if topic != nil {
				c.ThreadName = topic.Name
			}
		}
	}

	var agents map[string]*store.Agent
	if len(agentIDs) > 0 {
		var err error
		if agents, err = s.store.GetAgentsByIDs(ctx, agentIDs); err != nil {
			slog.WarnContext(ctx, "conversation list: DM peer agent lookup failed", "error", err)
		}
	}
	var users map[string]*store.User
	if len(userIDs) > 0 {
		var err error
		if users, err = s.store.GetUsersByIDs(ctx, userIDs); err != nil {
			slog.WarnContext(ctx, "conversation list: DM peer user lookup failed", "error", err)
		}
	}
	for i := range convs {
		peer := convs[i].DMPeer
		if peer == nil {
			continue
		}
		switch peer.Kind {
		case "agent":
			if a := agents[peer.ID]; a != nil {
				peer.Name = a.Name
				if peer.Name == "" {
					peer.Name = a.Slug
				}
			}
		case "user":
			if u := users[peer.ID]; u != nil {
				peer.Name = u.DisplayName
				if peer.Name == "" {
					peer.Name = u.Email
				}
			}
		}
	}
}

// dmPeerOf returns the principal of the canonical DM key that is not the
// caller, or nil if the key does not parse. A self-DM yields the caller.
func dmPeerOf(externalRef, callerKind, callerID string) *conversationPeer {
	kindA, idA, kindB, idB, err := messages.ParseDMKey(externalRef)
	if err != nil {
		return nil
	}
	if kindA == callerKind && idA == callerID {
		return &conversationPeer{Kind: kindB, ID: idB}
	}
	return &conversationPeer{Kind: kindA, ID: idA}
}

// handleConversationRoutes handles requests under /api/v1/conversations/.
// Routes:
//   - GET /api/v1/conversations/{id}                       — Get a single conversation
//   - GET /api/v1/conversations/{id}/messages                                    — List messages in a conversation
//   - GET /api/v1/conversations/{id}/messages/{messageID}                        — Get a single message
//   - GET /api/v1/conversations/{id}/messages/{messageID}/attachments/{attID}    — Download a message attachment
//   - PUT /api/v1/conversations/{id}/default-agent                               — Set the default agent
func (s *Server) handleConversationRoutes(w http.ResponseWriter, r *http.Request) {
	id, action := extractAction(r, "/api/v1/conversations")

	if id == "" {
		// POST /api/v1/conversations — handled by handleCreateConversation via mux
		if r.Method == http.MethodPost {
			s.handleCreateConversation(w, r)
			return
		}
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		return
	}

	if rest, ok := strings.CutPrefix(action, "messages/"); ok {
		if messageID, sub, hasSub := strings.Cut(rest, "/"); hasSub {
			if attID, ok := strings.CutPrefix(sub, "attachments/"); ok && messageID != "" && attID != "" && !strings.Contains(attID, "/") {
				s.handleDownloadConversationMessageAttachment(w, r, id, messageID, attID)
				return
			}
			if sub == "reactions" && messageID != "" {
				s.handleGetConversationMessageReactions(w, r, id, messageID)
				return
			}
			if emojiSeg, ok := strings.CutPrefix(sub, "reactions/"); ok && messageID != "" && emojiSeg != "" && !strings.Contains(emojiSeg, "/") {
				s.handleConversationMessageReaction(w, r, id, messageID, emojiSeg)
				return
			}
			NotFound(w, "Message")
			return
		}
		if rest == "" {
			NotFound(w, "Message")
			return
		}
		s.handleGetConversationMessage(w, r, id, rest)
		return
	}

	if rest, ok := strings.CutPrefix(action, "participants/"); ok {
		principalKind, principalID, hasID := strings.Cut(rest, "/")
		if hasID && principalKind != "" && principalID != "" && !strings.Contains(principalID, "/") {
			handleRemoveParticipant(s, w, r, id, principalKind, principalID)
			return
		}
		NotFound(w, "Participant")
		return
	}

	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			s.handleGetConversation(w, r, id)
		case http.MethodDelete:
			s.handleDeleteConversation(w, r, id)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
		}
	case "messages":
		s.handleConvListMessages(w, r, id)
	case "watch":
		s.handleConvWatch(w, r, id)
	case "default-agent":
		s.handleSetDefaultAgent(w, r, id)
	case "participants":
		s.handleAddParticipant(w, r, id)
	case "leave":
		s.handleLeaveConversation(w, r, id)
	case "archive":
		s.handleArchiveConversation(w, r, id)
	case "unarchive":
		s.handleUnarchiveConversation(w, r, id)
	default:
		NotFound(w, "Conversation action")
	}
}

// handleGetConversation handles GET /api/v1/conversations/{id}.
func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	conv, err := s.store.GetConversation(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Conversation")
		return
	}

	// Authorization: for direct conversations, use canonical DM key (kind+ID).
	// This prevents a third principal from reading a DM by adding a participant
	// row or knowing its UUID. A matching ID with the wrong principal kind is
	// denied. For group conversations, project membership is the gate (design
	// doc §3.2, Q2 = b) — participant rows are a listing index only.
	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, identity.Type(), identity.ID()) {
			Forbidden(w)
			return
		}
		// Hub-off guard: deny agent callers from reading cross-project DMs
		// when the feature is disabled (design §7).
		if !s.enforceCrossProjectReadGate(w, r, conv, nil) {
			return
		}
	} else {
		if !s.authorizeGroupConversationAccess(w, r, conv, ActionRead) {
			return
		}
	}
	if cls == inboxCredentialToken && !s.authorizeTokenConversationRead(w, r, token, conv) {
		return
	}

	// Fetch participants — the response still includes them (design doc §3.2 table).
	participants, err := s.store.ListParticipants(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// For direct conversations, filter participants to only include canonical
	// members (those named in the DM key). This prevents extraneous or legacy
	// participant rows from leaking into the API response.
	if conv.Kind == "direct" {
		var canonical []store.ConversationParticipant
		for _, p := range participants {
			if isCanonicalDMParticipant(conv.ExternalRef, p.PrincipalKind, p.PrincipalID) {
				canonical = append(canonical, p)
			}
		}
		participants = canonical
	}

	labeled := []conversationResponse{{Conversation: *conv}}
	s.labelListedConversations(ctx, labeled, identity.Type(), identity.ID())

	var caps *ChatAccess
	if conv.Kind == "group" && conv.ProjectID != nil && *conv.ProjectID != "" {
		if project, projErr := s.store.GetProject(ctx, *conv.ProjectID); projErr == nil && project != nil {
			if access, accErr := s.chatThreadAccess(ctx, identity, chatThreadRef{
				Project:        project,
				ConversationID: conv.ID,
			}); accErr == nil && len(access.Actions) > 0 {
				caps = &access
			}
		}
	}

	writeJSON(w, http.StatusOK, conversationGetResponse{
		Conversation: *conv,
		Participants: s.conversationParticipantViews(ctx, conv, participants),
		DMPeer:       labeled[0].DMPeer,
		ThreadName:   labeled[0].ThreadName,
		Capabilities: caps,
	})
}

// handleConvListMessages handles GET /api/v1/conversations/{id}/messages.
func (s *Server) handleConvListMessages(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	// Authorization: shared with handleConvWatch via authorizeConversationReadByID
	// (DM canonical key + cross-project read gate, group project membership,
	// and UAT token scope rules).
	conv, err := s.authorizeConversationReadByID(ctx, r, id)
	if err != nil {
		s.writeConvReadError(w, r, err)
		return
	}

	q := r.URL.Query()
	filter := store.MessageFilter{
		ConversationID: id,
		// Exclude mention fan-out copies that share a conversation with their
		// primary (ptone/scion#8303) and reaction-notice dispatch rows from
		// conversation history listings, while keeping sole-copy TypeMention
		// rows (DM fallbacks, deferred mentions, shell-primary posts) visible.
		ExcludeTypes:        []string{messages.TypeReactionNotice},
		ExcludeFanoutCopies: true,
	}

	if before := q.Get("before"); before != "" {
		t, parseErr := time.Parse(time.RFC3339, before)
		if parseErr != nil {
			BadRequest(w, "invalid 'before' parameter: must be RFC3339 format")
			return
		}
		filter.Before = t
	}
	if after := q.Get("after"); after != "" {
		t, parseErr := time.Parse(time.RFC3339, after)
		if parseErr != nil {
			BadRequest(w, "invalid 'after' parameter: must be RFC3339 format")
			return
		}
		filter.After = t
	}

	opts := store.ListOptions{}
	if limitStr := q.Get("limit"); limitStr != "" {
		n, parseErr := strconv.Atoi(limitStr)
		if parseErr != nil || n < 1 {
			BadRequest(w, "invalid 'limit' parameter: must be a positive integer")
			return
		}
		opts.Limit = n
	}
	if cursor := q.Get("cursor"); cursor != "" {
		opts.Cursor = cursor
	}

	result, err := s.store.ListMessages(ctx, filter, opts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	if GetAgentIdentityFromContext(ctx) != nil {
		for i := range result.Items {
			scopeProvenanceToDMParties(conv, &result.Items[i])
		}
	}

	// Populate readable artifact-backed attachments (ptone/scion#9579),
	// deferred attachment notices (ptone/scion#4596, D15), and legacy
	// WebChatStore attachments (ptone/scion#3672) in one pass.
	s.noteMessageAttachments(ctx, result.Items)
	s.appendLegacyMessageAttachments(ctx, result.Items)
	// Populate editedAt from webchat_message_ext for edited messages so callers
	// (including agents comparing reactedAt with editedAt, design §3.1 D6) see it.
	s.noteMessageEditedAt(ctx, result.Items)
	// Populate emoji reaction summaries and reaction-event metadata when
	// web.chat_reactions is enabled (ptone/scion#1039).
	s.noteMessageReactions(ctx, GetIdentityFromContext(ctx), result.Items)

	writeJSON(w, http.StatusOK, result)
}

// noteMessageEditedAt populates EditedAt on canonical read responses from
// webchat_message_ext so edited messages expose editedAt just as web chat
// history does (design §3.1 D6).
func (s *Server) noteMessageEditedAt(ctx context.Context, items []store.Message) {
	if len(items) == 0 {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return
	}
	msgIDs := make([]string, 0, len(items))
	for _, item := range items {
		if item.ID != "" {
			msgIDs = append(msgIDs, item.ID)
		}
	}
	if len(msgIDs) == 0 {
		return
	}
	exts, err := wcs.GetMessageExts(ctx, msgIDs)
	if err != nil {
		slog.WarnContext(ctx, "noteMessageEditedAt: load message extensions failed", "error", err)
		return
	}
	for i := range items {
		if ext := exts[items[i].ID]; ext != nil && ext.EditedAt != nil {
			edited := *ext.EditedAt
			items[i].EditedAt = &edited
		}
	}
}

// authorizeConversationMessageRead authorizes a caller to read messageID in
// conversationID, enforcing DM canonical key or group project membership,
// scoped-UAT token boundaries, message ownership (msg.ConversationID ==
// conversationID), and the cross-project DM read gate. On failure it writes
// the HTTP error response and returns ok=false.
func (s *Server) authorizeConversationMessageRead(w http.ResponseWriter, r *http.Request, conversationID, messageID string) (*store.Conversation, *store.Message, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return nil, nil, false
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return nil, nil, false
	}

	// Authorization: for direct conversations, use canonical DM key (kind+ID).
	// For group conversations, project membership is the gate (design doc
	// §3.2, Q2 = b) — participant rows are a listing index only.
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		writeStoreErr(w, err, "Conversation")
		return nil, nil, false
	}

	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, identity.Type(), identity.ID()) {
			Forbidden(w)
			return nil, nil, false
		}
	} else {
		if !s.authorizeGroupConversationAccess(w, r, conv, ActionRead) {
			return nil, nil, false
		}
	}
	if cls == inboxCredentialToken && !s.authorizeTokenConversationRead(w, r, token, conv) {
		return nil, nil, false
	}

	msg, err := s.store.GetMessage(ctx, messageID)
	if err != nil {
		writeStoreErr(w, err, "Message")
		return nil, nil, false
	}
	if msg.ConversationID != conversationID {
		NotFound(w, "Message")
		return nil, nil, false
	}

	// Hub-off guard: deny agent callers from reading cross-project DMs when
	// the feature is disabled (design §7). Reordered to run after GetMessage
	// (design auto-offload-large-dm §4.3, R3 #2 / R4 #1) so the row's own
	// stamped project can be used for a DM-key peer that has since been
	// deleted, instead of depending only on a live agent lookup that 500s.
	if conv.Kind == "direct" {
		if !s.enforceCrossProjectReadGate(w, r, conv, msg) {
			return nil, nil, false
		}
	}

	return conv, msg, true
}

// handleGetConversationMessage handles GET /api/v1/conversations/{id}/messages/{messageID}.
func (s *Server) handleGetConversationMessage(w http.ResponseWriter, r *http.Request, conversationID, messageID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	conv, msg, ok := s.authorizeConversationMessageRead(w, r, conversationID, messageID)
	if !ok {
		return
	}
	if msg.Type == messages.TypeReactionNotice {
		NotFound(w, "Message")
		return
	}

	ctx := r.Context()
	if GetAgentIdentityFromContext(ctx) != nil {
		scopeProvenanceToDMParties(conv, msg)
	}

	items := []store.Message{*msg}
	s.noteMessageAttachments(ctx, items)
	s.appendLegacyMessageAttachments(ctx, items)
	s.noteMessageEditedAt(ctx, items)
	s.noteMessageReactions(ctx, GetIdentityFromContext(ctx), items)
	*msg = items[0]

	writeJSON(w, http.StatusOK, msg)
}

// handleDownloadConversationMessageAttachment handles
// GET /api/v1/conversations/{id}/messages/{messageID}/attachments/{attachmentID}.
// Serves artifact-backed attachments only (D5); every post-authorization
// refusal or missing attachment returns an identical 404 Attachment response.
func (s *Server) handleDownloadConversationMessageAttachment(w http.ResponseWriter, r *http.Request, conversationID, messageID, attachmentID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	_, msg, ok := s.authorizeConversationMessageRead(w, r, conversationID, messageID)
	if !ok {
		return
	}

	if !s.attachmentArtifactsReady() {
		NotFound(w, "Attachment")
		return
	}

	r = r.WithContext(withStandingMemo(r.Context()))
	if s.attachmentService().ServeMessageAttachment(w, r, attachmentID, msg.ID) != artifacts.ServeWritten {
		NotFound(w, "Attachment")
	}
}

// scopeProvenanceToDMParties limits the SenderProjectID/RecipientProjectID
// provenance fields returned to agent callers to rows whose sender and
// recipient are both named in the conversation's DM key — the same
// row-party rule peerProjectFromRow applies. For any other row (a party
// outside the key, or a non-direct conversation, which has no DM key) both
// fields are cleared before the row is written to the response. Call only
// after any authorization that reads the stamps.
func scopeProvenanceToDMParties(conv *store.Conversation, msg *store.Message) {
	if msg == nil || (msg.SenderProjectID == nil && msg.RecipientProjectID == nil) {
		return
	}
	if conv != nil && conv.Kind == "direct" &&
		isCanonicalDMParticipant(conv.ExternalRef, messages.SenderPrefix(msg.Sender), msg.SenderID) &&
		isCanonicalDMParticipant(conv.ExternalRef, messages.SenderPrefix(msg.Recipient), msg.RecipientID) {
		return
	}
	msg.SenderProjectID = nil
	msg.RecipientProjectID = nil
}

// handleCreateConversation handles POST /api/v1/conversations.
func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, _, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	var req createConversationRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body")
		return
	}

	if req.DisplayName == "" {
		BadRequest(w, "displayName is required")
		return
	}

	kind := req.Kind
	if kind == "" {
		kind = "group"
	}

	// Direct conversations must only be created through the canonical
	// principal-pair minting path (ResolveOrCreateDMConversation). Generic
	// create remains the group creation surface. This prevents bypassing
	// the immutable two-party identity constraint of DMs.
	if kind == "direct" {
		BadRequest(w, "direct conversations cannot be created through this endpoint; use the messaging API to send a direct message")
		return
	}
	if kind != "group" {
		BadRequest(w, "kind must be 'group'")
		return
	}

	// Verify the project exists when a project ID is provided.
	var project *store.Project
	if req.ProjectID != "" {
		var err error
		project, err = s.store.GetProject(ctx, req.ProjectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not_found", "project not found", nil)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}

		// Authorize: caller must have read access to the project.
		if !s.authorize(w, r, Resource{Type: "project", ID: req.ProjectID}, ActionRead) {
			return
		}
	}

	// Default to the caller's project when no project ID is specified.
	if req.ProjectID == "" {
		if ai, ok := identity.(AgentIdentity); ok {
			if callerProject := ai.ProjectID(); callerProject != "" {
				req.ProjectID = callerProject
			}
		}
	}

	// Q2 (design doc chat-thread-bridge §7, ptone decided (a)): a group
	// conversation must always be project-scoped; only DMs are global. Check
	// this before any write (AC-10: no conversation/topic row on this path) —
	// an agent with no projectId already fell back to its token project
	// above, so only a user with neither a body projectId nor a token
	// project reaches this.
	if req.ProjectID == "" {
		BadRequest(w, "projectId is required")
		return
	}
	// A token also needs inbox:write for the conversation's project.
	if cls == inboxCredentialToken && !s.authorizeSelfScoped(w, r, permInboxWrite, req.ProjectID) {
		return
	}
	// Order for a user: project read (above), the token's inbox:write
	// (above), then the create_group action of chatSpaceAccess
	// (project.chat_post; 403 chat_post_denied without it), all before
	// anything is minted. Agents are not decided by the chat resolvers here
	// (ptone/scion#5519 Phase 2); their message-mode join check follows.
	if user := GetUserIdentityFromContext(ctx); user != nil {
		// A user's projectId comes from the body (only an agent defaults to
		// its token project), so project was loaded and read-checked above.
		if project == nil {
			BadRequest(w, "projectId is required")
			return
		}
		if !s.requireChatSpaceAction(w, r, user, project, "Project", ChatActionCreateGroup) {
			return
		}
	}

	// An agent creator becomes a participant below, so its message mode
	// must allow joining the group (group_message_mode.go).
	if ai, ok := identity.(AgentIdentity); ok {
		creator, err := s.store.GetAgent(ctx, ai.ID())
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if joinOK, joinReason := s.groupAgentJoinAllowed(ctx, identity, creator); !joinOK {
			writeGroupModeDenied(w, joinReason, creator.MessageMode)
			return
		}
	}

	// Order (ptone/scion#4424 merge with the message-mode join check): the
	// agent creator's join check runs first, then the threadGroupId
	// validation; both run before anything is minted.
	//
	// Validate the thread group before anything is minted, so a bad
	// threadGroupId creates nothing (design ptone/scion#4424 section 2).
	var threadGroup *store.ThreadGroup
	if req.ThreadGroupID != "" {
		g, apiErr := s.threadGroupForNewConversation(ctx, req.ThreadGroupID, req.ProjectID)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		threadGroup = g
	}

	// Validate and resolve any requested initial participants before anything
	// is minted, so an unknown, unauthorized, or disallowed participant leaves
	// nothing behind (ptone/scion#11236).
	initialParticipants, ok := s.resolveCreateConversationParticipants(w, r, identity, req.ProjectID, req.Participants)
	if !ok {
		return
	}

	// kind == "group" from here (direct was rejected above). Route creation
	// through the same atomic topic-creation path every other native group
	// mint site uses (design doc: chat-thread-bridge §3), instead of a bare
	// store.CreateConversation that never mints a topic or an external_ref.
	conv, apiErr := s.createGroupConversation(ctx, "native", createGroupParams{
		ProjectID:   req.ProjectID,
		DisplayName: req.DisplayName,
		CreatedBy:   identity.ID(),
	})
	if apiErr != nil {
		apiErr.write(w)
		return
	}

	// Auto-add the caller as a participant. This is a listing-index entry
	// only (design doc §2.4.2.1 / §3.5) — project membership remains the
	// access authority for group conversations. The ConversationParticipant
	// principal_kind enum only allows "user"/"agent" (ent schema); the dev
	// pseudo-identity (Identity.Type()=="dev") is neither, so skip the insert
	// rather than fail the create after the topic already exists.
	participants := []store.ConversationParticipant{}
	if identity.Type() != "dev" {
		participant := &store.ConversationParticipant{
			ID:             api.NewUUID(),
			ConversationID: conv.ID,
			PrincipalKind:  identity.Type(),
			PrincipalID:    identity.ID(),
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}

		if err := s.store.AddParticipant(ctx, participant); err != nil {
			// The topic and its linked conversation already exist and have
			// already been announced (PublishChatTopicEvent, inside
			// createGroupConversation). Failing the request here would give
			// the client a 500 for a resource that in fact exists, and a
			// retry with the same name would now 409 NAME_CONFLICT with no
			// way to recover the participant row. Log and proceed with 201
			// rather than fail a create that, in fact, succeeded.
			//
			// This is not free: unlike web access (project-based, §2.4.2.1),
			// the conversation API gates group reads on the participant row
			// itself (handleGetConversation, handleConvListMessages). Until
			// a participant row exists for this conversation, the creator
			// will get 403 from `scion conversation show/messages/participants`
			// for it, and it will not appear in `scion conversation list`.
			// The response's empty participants array is the caller's only
			// signal that this happened.
			slog.ErrorContext(ctx, "handleCreateConversation: AddParticipant failed after topic commit",
				"conversationID", conv.ID, "externalRef", conv.ExternalRef, "error", err)
		} else {
			participants = append(participants, *participant)
		}
	}

	for _, rp := range initialParticipants {
		participant := &store.ConversationParticipant{
			ID:             api.NewUUID(),
			ConversationID: conv.ID,
			PrincipalKind:  rp.kind,
			PrincipalID:    rp.id,
			Role:           "member",
			JoinedAt:       time.Now().UTC(),
		}
		if err := s.store.AddParticipant(ctx, participant); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				continue
			}
			slog.ErrorContext(ctx, "handleCreateConversation: AddParticipant failed for initial participant after topic commit",
				"conversationID", conv.ID, "principalKind", rp.kind, "principalID", rp.id, "error", err)
			continue
		}
		participants = append(participants, *participant)
	}

	if threadGroup != nil {
		s.fileNewConversation(ctx, threadGroup, conv.ID, identity.ID())
	}

	writeJSON(w, http.StatusCreated, conversationGetResponse{
		Conversation: *conv,
		Participants: s.conversationParticipantViews(ctx, conv, participants),
	})
}

const maxCreateConversationParticipants = 100

type resolvedInitialParticipant struct {
	kind string
	id   string
}

// resolveCreateConversationParticipants validates and resolves the optional
// initial participants list on POST /api/v1/conversations before the
// conversation is created. It applies the same agent and user resolution and
// message-mode join checks as handleAddParticipant, deduplicating entries and
// omitting the creator (who is auto-added). On failure it writes the HTTP error
// response and returns (nil, false).
func (s *Server) resolveCreateConversationParticipants(
	w http.ResponseWriter, r *http.Request, identity Identity, projectID string, requested []addParticipantRequest,
) ([]resolvedInitialParticipant, bool) {
	if len(requested) == 0 {
		return nil, true
	}
	if len(requested) > maxCreateConversationParticipants {
		BadRequest(w, fmt.Sprintf("at most %d initial participants are allowed", maxCreateConversationParticipants))
		return nil, false
	}

	ctx := r.Context()
	syntheticConv := &store.Conversation{ProjectID: &projectID}
	resolved := make([]resolvedInitialParticipant, 0, len(requested))
	seen := make(map[resolvedInitialParticipant]struct{}, len(requested)+1)
	if identity.Type() != "dev" {
		seen[resolvedInitialParticipant{kind: identity.Type(), id: identity.ID()}] = struct{}{}
	}

	for _, p := range requested {
		rawPrincipal := strings.TrimSpace(p.PrincipalID)
		principalRef := strings.TrimPrefix(rawPrincipal, "@")
		if p.PrincipalKind == "" || principalRef == "" {
			BadRequest(w, "principalKind and principalId are required")
			return nil, false
		}
		if p.PrincipalKind != "user" && p.PrincipalKind != "agent" {
			BadRequest(w, "principalKind must be 'user' or 'agent'")
			return nil, false
		}

		var entry resolvedInitialParticipant
		entry.kind = p.PrincipalKind

		if p.PrincipalKind == "agent" {
			agent, resErr, err := s.resolveAddParticipantAgent(ctx, r, identity, syntheticConv, principalRef)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return nil, false
			}
			if resErr != nil {
				writeError(w, resErr.status, resErr.code, resErr.message, nil)
				return nil, false
			}
			if joinOK, joinReason := s.groupAgentJoinAllowed(ctx, identity, agent); !joinOK {
				writeGroupModeDenied(w, joinReason, agent.MessageMode)
				return nil, false
			}
			entry.id = agent.ID
		} else {
			userID, resErr, err := s.resolveAddParticipantProjectUser(ctx, projectID, principalRef)
			if err != nil {
				writeErrorFromErr(w, err, "")
				return nil, false
			}
			if resErr != nil {
				writeError(w, resErr.status, resErr.code, resErr.message, nil)
				return nil, false
			}
			entry.id = userID
		}

		if _, exists := seen[entry]; exists {
			continue
		}
		seen[entry] = struct{}{}
		resolved = append(resolved, entry)
	}

	return resolved, true
}

// handleSetDefaultAgent handles PUT /api/v1/conversations/{id}/default-agent.
func (s *Server) handleSetDefaultAgent(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut {
		MethodNotAllowed(w, http.MethodPut)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// Fetch the conversation first: DM-specific rejection must run before
	// the project-based auth check so that DMs without project access
	// return 400 (bad request) instead of 403 (forbidden).
	conv, err := s.store.GetConversation(ctx, id)
	if err != nil {
		writeStoreErr(w, err, "Conversation")
		return
	}

	// DM conversations have exactly two immutable principals — setting a
	// default agent is a group-conversation operation and is not meaningful
	// for direct conversations.
	if conv.Kind == "direct" {
		BadRequest(w, "cannot set default agent on a direct conversation")
		return
	}

	// Authorization: read access to the conversation's project first
	// (design doc §3.2); a user then needs set_default_agent in the
	// conversation (chatThreadAccess, below), as for the web topic PATCH.
	// The separate check that the AGENT BEING SET belongs to conv's project
	// (further below) is unrelated and unchanged.
	if !s.authorizeGroupConversationAccess(w, r, conv, ActionRead) {
		return
	}
	// A token also needs inbox:write for the conversation's project; a
	// group with no project needs a hub boundary.
	if cls == inboxCredentialToken && !s.authorizeTokenConversation(w, r, token, permInboxWrite, conv) {
		return
	}
	// A user then needs set_default_agent in the conversation
	// (chatThreadAccess), before the body is read.
	if !s.requireChatConversationAction(w, r, conv, ChatActionSetDefaultAgent) {
		return
	}

	var req setDefaultAgentRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body")
		return
	}

	if req.AgentID == "" {
		BadRequest(w, "agentId is required")
		return
	}

	// Review round 1 finding #7: for project-scoped conversations, resolve
	// and validate through validateDefaultAgent — the single source of
	// truth (DEF-31) the web topic PATCH and thread-create writers already
	// use. It checks project membership AND soft-delete in one call; the
	// previous manual GetAgent + project-equality check here let a
	// soft-deleted agent be written into webchat_topic.default_agent (which
	// drives web routing) after ClearTopicDefaultAgent had already run for
	// it.
	//
	// Review round 2 finding #6: one condition ("this agentId can't be set
	// as default") must map to one status on this endpoint, so the
	// projectless branch below also returns 400, not 404 — matching the
	// project-scoped branch instead of the old GetAgent-not-found status.
	// Accepting a slug here (validateDefaultAgent tries slug-by-project
	// first) is an intentional, documented widening — see the PR body's
	// Behaviour changes list.
	var agent *store.Agent
	if conv.ProjectID != nil {
		var vErr error
		// Review round 4 finding #1: validateDefaultAgent now takes the
		// field name to echo in its own message directly, instead of a
		// caller-side strings.Replace of its "defaultAgent" wording —
		// this endpoint's own request field is "agentId".
		agent, vErr = s.validateDefaultAgent(ctx, *conv.ProjectID, req.AgentID, "agentId")
		if vErr != nil {
			ValidationError(w, vErr.Error(), nil)
			return
		}
	} else {
		// Legacy projectless / external-surface group: no project to
		// validate against validateDefaultAgent-style.
		//
		// Review round 3 finding #4: a store error that isn't
		// store.ErrNotFound is not a validation decision — collapsing a
		// transient DB failure into "agent not found" is the same class
		// of problem round-1 #6 fixed in authorizeGroupConversationAccess.
		// Only not-found and soft-deleted map to 400; anything else is 500.
		var err error
		agent, err = s.store.GetAgent(ctx, req.AgentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ValidationError(w, fmt.Sprintf("agentId %q not found", req.AgentID), nil)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		// Upstream review (GoogleCloudPlatform/scion#1864, gemini-code-assist):
		// nil-check agent before dereferencing DeletedAt — a nil, nil result
		// from GetAgent (defensive; validateDefaultAgent's own GetAgent
		// fallback already guards against exactly this) would otherwise
		// panic here instead of reporting not-found.
		if agent == nil || !agent.DeletedAt.IsZero() {
			ValidationError(w, fmt.Sprintf("agentId %q not found", req.AgentID), nil)
			return
		}
	}

	// Authorize: caller must have read access to the agent's project.
	if agent.ProjectID != "" {
		if !s.authorize(w, r, Resource{Type: "project", ID: agent.ProjectID}, ActionRead) {
			return
		}
	}

	if err := s.setGroupDefaultAgent(ctx, conv, agent); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, conversationResponse{
		Conversation: *conv,
	})
}

// addParticipantRequest is the request body for adding a participant to a conversation.
type addParticipantRequest struct {
	PrincipalKind string `json:"principalKind"`
	PrincipalID   string `json:"principalId"`
}

// handleAddParticipant handles POST /api/v1/conversations/{id}/participants.
func (s *Server) handleAddParticipant(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// Authorization: caller must be a participant. Anyone else gets the
	// same answer as for an unknown conversation; the reason is logged.
	isParticipant, err := isConversationParticipant(ctx, s.store, id, identity.Type(), identity.ID())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !isParticipant {
		logReferenceRefused(ctx, logging.RequestPath(r), "caller is not a participant of the conversation", identity)
		NotFound(w, "Conversation")
		return
	}

	// Reject participant addition for direct conversations. DM membership is
	// immutable: it is derived from the canonical two-principal key. Adding a
	// third principal would not grant them read access (key-based auth denies
	// it), but the rejection must be explicit.
	conv, err := s.store.GetConversation(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Conversation")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if conv.Kind == "direct" {
		BadRequest(w, "cannot add participants to a direct conversation")
		return
	}

	// A token needs inbox:write for the conversation's project; a group
	// with no project needs a hub boundary. Every caller then needs read
	// access to the conversation's project (for a group with no project,
	// the participant rule above); a caller without it gets the same answer
	// as for an unknown conversation.
	if cls == inboxCredentialToken && !s.authorizeTokenConversation(w, r, token, permInboxWrite, conv) {
		return
	}
	if !s.authorizeGroupConversationReadAsNotFound(w, r, conv) {
		return
	}
	// A user then needs add_participant in the conversation
	// (chatThreadAccess).
	if !s.requireChatConversationAction(w, r, conv, ChatActionAddParticipant) {
		return
	}

	// The body is read only after every check on the conversation, so a
	// caller who cannot use the conversation gets the same answer whatever
	// the body holds.
	var req addParticipantRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body")
		return
	}

	rawPrincipal := strings.TrimSpace(req.PrincipalID)
	principalRef := strings.TrimPrefix(rawPrincipal, "@")
	if req.PrincipalKind == "" || principalRef == "" {
		BadRequest(w, "principalKind and principalId are required")
		return
	}

	if req.PrincipalKind != "user" && req.PrincipalKind != "agent" {
		BadRequest(w, "principalKind must be 'user' or 'agent'")
		return
	}

	resolvedPrincipalID := rawPrincipal
	var addedAgent *store.Agent

	// For agent principals, resolve by slug, ID, or name within the
	// conversation's project (or by ID for legacy projectless groups).
	// Without the project check, a cross-project agent could be added as a
	// participant and read messages via ListMessages (which uses
	// participant-based auth only, no project check).
	if req.PrincipalKind == "agent" {
		agent, resErr, err := s.resolveAddParticipantAgent(ctx, r, identity, conv, principalRef)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if resErr != nil {
			writeError(w, resErr.status, resErr.code, resErr.message, nil)
			return
		}

		// The caller must be allowed to add the agent under the agent's
		// message mode (group_message_mode.go).
		if joinOK, joinReason := s.groupAgentJoinAllowed(ctx, identity, agent); !joinOK {
			writeGroupModeDenied(w, joinReason, agent.MessageMode)
			return
		}
		resolvedPrincipalID = agent.ID
		addedAgent = agent
	}

	// A user added to a project group must currently be a member of the
	// conversation's project. Resolve by ID, email, or handle against project
	// members only so non-members and unknown inputs are indistinguishable.
	if req.PrincipalKind == "user" && conv.ProjectID != nil && *conv.ProjectID != "" {
		userID, resErr, err := s.resolveAddParticipantProjectUser(ctx, *conv.ProjectID, principalRef)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if resErr != nil {
			writeError(w, resErr.status, resErr.code, resErr.message, nil)
			return
		}
		resolvedPrincipalID = userID
	}

	now := time.Now().UTC()
	participant := &store.ConversationParticipant{
		ID:             api.NewUUID(),
		ConversationID: id,
		PrincipalKind:  req.PrincipalKind,
		PrincipalID:    resolvedPrincipalID,
		Role:           "member",
		JoinedAt:       now,
	}

	if err := s.store.AddParticipant(ctx, participant); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeError(w, http.StatusConflict, "already_exists", "participant already exists", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	publishConversationParticipantEvent(ctx, s, conv, req.PrincipalKind, resolvedPrincipalID, ChatParticipantActionAdded)
	emitParticipantActivityMessage(ctx, s, conv, identity, ChatParticipantActionAdded, req.PrincipalKind, resolvedPrincipalID, addedAgent)

	writeJSON(w, http.StatusCreated, participant)
}

// handleRemoveParticipant handles
// DELETE /api/v1/conversations/{id}/participants/{principalKind}/{principalId}.
func handleRemoveParticipant(s *Server, w http.ResponseWriter, r *http.Request, id, principalKind, principalID string) {
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}

	ctx := r.Context()
	// 1. Authenticated user principals only (agents get 403).
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return
	}
	// 2. Credential check.
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// 3. Caller must be an active participant of the conversation.
	isParticipant, err := isConversationParticipant(ctx, s.store, id, user.Type(), user.ID())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !isParticipant {
		logReferenceRefused(ctx, logging.RequestPath(r), "caller is not a participant of the conversation", user)
		NotFound(w, "Conversation")
		return
	}

	// 4. Load conversation and reject direct conversations.
	conv, err := s.store.GetConversation(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Conversation")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if conv.Kind == "direct" {
		BadRequest(w, "cannot remove participants from a direct conversation")
		return
	}

	// 5. Scoped UAT requires inbox:write for the conversation's project.
	if cls == inboxCredentialToken && !s.authorizeTokenConversation(w, r, token, permInboxWrite, conv) {
		return
	}
	// 6. Project read check (answers 404 Conversation on deny).
	if !s.authorizeGroupConversationReadAsNotFound(w, r, conv) {
		return
	}
	// 7. Chat write action check (project.chat_post via chatThreadAccess).
	if !s.requireChatConversationAction(w, r, conv, ChatActionRemoveParticipant) {
		return
	}

	// 8. Target validation runs only after all conversation authz checks pass.
	if principalKind != "agent" {
		BadRequest(w, "only agent participants can be removed")
		return
	}
	resolvedPrincipalID := strings.TrimSpace(principalID)
	if resolvedPrincipalID == "" {
		BadRequest(w, "principalId is required")
		return
	}
	var removedAgent *store.Agent
	if conv.ProjectID != nil && *conv.ProjectID != "" {
		projectID := *conv.ProjectID
		if agent, err := s.store.GetAgent(ctx, resolvedPrincipalID); err == nil && agent != nil {
			if agent.ProjectID != projectID {
				writeError(w, http.StatusNotFound, "not_found", "participant not found", nil)
				return
			}
			removedAgent = agent
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeErrorFromErr(w, err, "")
			return
		} else {
			if bySlug, slugErr := s.store.GetAgentBySlug(ctx, projectID, resolvedPrincipalID); slugErr == nil && bySlug != nil && bySlug.ProjectID == projectID {
				resolvedPrincipalID = bySlug.ID
				removedAgent = bySlug
			} else if slugErr != nil && !errors.Is(slugErr, store.ErrNotFound) {
				writeErrorFromErr(w, slugErr, "")
				return
			}
		}
	}

	// Verify target is an active participant before clearing default_agent so
	// unknown, cross-project, or already-removed targets never mutate state.
	targetActive, err := isConversationParticipant(ctx, s.store, id, "agent", resolvedPrincipalID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !targetActive {
		writeError(w, http.StatusNotFound, "not_found", "participant not found", nil)
		return
	}

	// Clear default_agent before soft-deleting the participant so a store fault
	// while clearing default_agent leaves the participant active and retryable.
	if conv.DefaultAgentID != nil && *conv.DefaultAgentID == resolvedPrincipalID {
		if err := s.setGroupDefaultAgent(ctx, conv, nil); err != nil {
			slog.ErrorContext(ctx, "handleRemoveParticipant: failed to clear default agent",
				"conversationID", id, "agentID", resolvedPrincipalID, "error", err)
			writeErrorFromErr(w, err, "")
			return
		}
	}

	// 9. Soft-remove the participant.
	if err := s.store.RemoveParticipant(ctx, id, "agent", resolvedPrincipalID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "participant not found", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	publishConversationParticipantEvent(ctx, s, conv, "agent", resolvedPrincipalID, ChatParticipantActionRemoved)
	emitParticipantActivityMessage(ctx, s, conv, user, ChatParticipantActionRemoved, "agent", resolvedPrincipalID, removedAgent)

	w.WriteHeader(http.StatusNoContent)
}

const participantActivityRecipientPrefix = "participant:"

// emitParticipantActivityMessage persists and broadcasts a group-chat system
// entry when a participant is actually added or removed (mention-driven add,
// explicit add, or explicit remove). Structured target metadata is encoded in
// messages.recipient ("participant:<action>:<principalKind>:<targetRef>") with
// messages.recipient_id holding the target principal ID, avoiding a schema
// migration and avoiding user/agent inbox SSE fan-out.
func emitParticipantActivityMessage(
	ctx context.Context,
	s *Server,
	conv *store.Conversation,
	actor Identity,
	action, principalKind, principalID string,
	knownAgent *store.Agent,
) {
	if s == nil || s.store == nil || conv == nil || conv.Kind != "group" {
		return
	}
	if action != ChatParticipantActionAdded && action != ChatParticipantActionRemoved {
		return
	}
	if (principalKind != "agent" && principalKind != "user") || principalID == "" {
		return
	}

	var projectID string
	if conv.ProjectID != nil {
		projectID = *conv.ProjectID
	}
	if projectID == "" {
		if refProjectID, _, err := messaging.ParseThreadConversationExternalRef(conv.ExternalRef); err == nil {
			projectID = refProjectID
		}
	}

	actorID, actorName := resolveParticipantEventActor(ctx, s, actor)
	targetName, targetRef := resolveParticipantEventTarget(ctx, s, principalKind, principalID, knownAgent)

	var body string
	switch action {
	case ChatParticipantActionAdded:
		body = fmt.Sprintf("%s added %s to the conversation", actorName, targetName)
	case ChatParticipantActionRemoved:
		body = fmt.Sprintf("%s removed %s from the conversation", actorName, targetName)
	}

	msg := &store.Message{
		ID:                       api.NewUUID(),
		ProjectID:                projectID,
		Sender:                   "system",
		SenderID:                 actorID,
		Recipient:                participantActivityRecipientPrefix + action + ":" + principalKind + ":" + targetRef,
		RecipientID:              principalID,
		Msg:                      body,
		Type:                     messages.TypeSystem,
		Channel:                  "web",
		ConversationID:           conv.ID,
		DispatchState:            store.MessageDispatchNoRecipient,
		Read:                     true,
		CreatedAt:                time.Now().UTC(),
		SkipConversationActivity: true,
	}

	if err := s.store.CreateMessage(ctx, msg); err != nil {
		slog.WarnContext(ctx, "emitParticipantActivityMessage: failed to persist participant activity message",
			"conversationID", conv.ID, "action", action, "principalKind", principalKind, "principalID", principalID, "error", err)
		return
	}

	if s.events != nil {
		s.events.PublishUserMessage(ctx, msg, nil, nil, WithChatConversationKind(conv.Kind))
	}
}

func resolveParticipantEventActor(ctx context.Context, s *Server, actor Identity) (string, string) {
	if actor == nil {
		return "", "System"
	}
	actorID := actor.ID()
	if u, ok := actor.(UserIdentity); ok {
		if name := strings.TrimSpace(u.DisplayName()); name != "" {
			return actorID, name
		}
		if email := strings.TrimSpace(u.Email()); email != "" {
			return actorID, email
		}
		if actorID != "" && s != nil && s.store != nil {
			if stored, err := s.store.GetUser(ctx, actorID); err == nil && stored != nil {
				if name := strings.TrimSpace(stored.DisplayName); name != "" {
					return actorID, name
				}
				if email := strings.TrimSpace(stored.Email); email != "" {
					return actorID, email
				}
			}
		}
		if actorID != "" {
			return actorID, actorID
		}
		return "", "System"
	}
	if actor.Type() == "agent" && actorID != "" {
		if s != nil && s.store != nil {
			if a, err := s.store.GetAgent(ctx, actorID); err == nil && a != nil {
				if name := strings.TrimSpace(a.Name); name != "" {
					return actorID, name
				}
				if slug := strings.TrimSpace(a.Slug); slug != "" {
					return actorID, slug
				}
			}
		}
		return actorID, actorID
	}
	return actorID, "System"
}

func resolveParticipantEventTarget(ctx context.Context, s *Server, principalKind, principalID string, knownAgent *store.Agent) (string, string) {
	if principalKind == "agent" {
		agent := knownAgent
		if agent == nil && s != nil && s.store != nil {
			if a, err := s.store.GetAgent(ctx, principalID); err == nil && a != nil {
				agent = a
			}
		}
		if agent != nil {
			name := strings.TrimSpace(agent.Name)
			slug := strings.TrimSpace(agent.Slug)
			if name == "" {
				name = slug
			}
			if name == "" {
				name = principalID
			}
			ref := slug
			if ref == "" {
				ref = name
			}
			return name, ref
		}
		return principalID, principalID
	}
	if principalKind == "user" && s != nil && s.store != nil {
		if u, err := s.store.GetUser(ctx, principalID); err == nil && u != nil {
			if name := strings.TrimSpace(u.DisplayName); name != "" {
				return name, name
			}
			if email := strings.TrimSpace(u.Email); email != "" {
				return email, email
			}
		}
	}
	return principalID, principalID
}

func publishConversationParticipantEvent(ctx context.Context, s *Server, conv *store.Conversation, principalKind, principalID, action string) {
	if s == nil || s.events == nil || conv == nil || conv.Kind != "group" {
		return
	}
	var projectID string
	if conv.ProjectID != nil {
		projectID = *conv.ProjectID
	}
	var topicKey string
	if refProjectID, topicID, err := messaging.ParseThreadConversationExternalRef(conv.ExternalRef); err == nil {
		if projectID == "" {
			projectID = refProjectID
		}
		topicKey = topicID
	}
	if projectID == "" {
		return
	}
	evt := ChatParticipantEvent{
		ConversationID: conv.ID,
		ProjectID:      projectID,
		TopicKey:       topicKey,
		PrincipalKind:  principalKind,
		PrincipalID:    principalID,
		Action:         action,
	}
	s.events.PublishChatParticipantEvent(ctx, projectID, evt)
}

type participantResolveError struct {
	status  int
	code    string
	message string
}

// resolveAddParticipantAgent resolves ref to a live agent for handleAddParticipant.
// For project-scoped conversations it accepts slug, ID, or case-insensitive
// name/slug within the project; cross-project, soft-deleted, and unknown agents
// all return the same 404 so existence outside the project is not leaked.
func (s *Server) resolveAddParticipantAgent(
	ctx context.Context, r *http.Request, identity Identity, conv *store.Conversation, ref string,
) (*store.Agent, *participantResolveError, error) {
	notFound := &participantResolveError{
		status:  http.StatusNotFound,
		code:    "not_found",
		message: "agent not found",
	}

	if conv.ProjectID == nil || *conv.ProjectID == "" {
		agent, err := s.store.GetAgent(ctx, ref)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, notFound, nil
			}
			return nil, nil, err
		}
		if agent == nil || !agent.DeletedAt.IsZero() {
			return nil, notFound, nil
		}
		return agent, nil, nil
	}

	projectID := *conv.ProjectID

	// 1. Exact slug lookup in the conversation's project (excludes soft-deleted).
	agent, err := s.store.GetAgentBySlug(ctx, projectID, ref)
	if err == nil && agent != nil && agent.ProjectID == projectID && agent.DeletedAt.IsZero() {
		return agent, nil, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	// 2. Exact ID lookup. Out-of-scope (other project) and soft-deleted hits
	// fall through to Step 3 rather than short-circuiting, so a caller cannot
	// distinguish a cross-project or deleted agent UUID from an unknown UUID
	// by naming a local agent after it. If Step 3 also finds no local match,
	// we still log the cross-project refusal.
	refusedOtherProject := false
	agent, err = s.store.GetAgent(ctx, ref)
	if err == nil && agent != nil {
		if agent.ProjectID != projectID {
			refusedOtherProject = true
		} else if agent.DeletedAt.IsZero() {
			return agent, nil, nil
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	// 3. Case-insensitive name/slug match among live agents in this project.
	var matches []store.Agent
	cursor := ""
	for {
		res, listErr := s.store.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{
			Limit:          1000,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if listErr != nil {
			return nil, nil, listErr
		}
		if res == nil {
			break
		}
		for i := range res.Items {
			a := &res.Items[i]
			if !a.DeletedAt.IsZero() || a.ProjectID != projectID {
				continue
			}
			if strings.EqualFold(a.Name, ref) || strings.EqualFold(a.Slug, ref) {
				matches = append(matches, *a)
				if len(matches) > 1 {
					break
				}
			}
		}
		if len(matches) > 1 || res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}

	switch len(matches) {
	case 0:
		if refusedOtherProject {
			logReferenceRefused(ctx, logging.RequestPath(r), "agent belongs to another project than the conversation", identity)
		}
		return nil, notFound, nil
	case 1:
		return &matches[0], nil, nil
	default:
		return nil, &participantResolveError{
			status:  http.StatusConflict,
			code:    "ambiguous_reference",
			message: fmt.Sprintf("multiple agents match %q; specify an agent slug or ID", ref),
		}, nil
	}
}

// resolveAddParticipantProjectUser resolves ref to a user ID who is an active
// member of projectID. Accepts a user ID, email, or handle (display name,
// hyphenated display-name slug, or email local part). Unknown users and
// non-member users produce the exact same error so user existence outside the
// project is not leaked.
func (s *Server) resolveAddParticipantProjectUser(
	ctx context.Context, projectID, ref string,
) (string, *participantResolveError, error) {
	notFound := &participantResolveError{
		status:  http.StatusBadRequest,
		code:    ErrCodeInvalidRequest,
		message: "user not found in the conversation's project",
	}

	isMember := func(userID string) (bool, error) {
		member, _, memberErr := s.authzService.ProjectMembershipEvidence(ctx,
			PrincipalContext{Kind: PrincipalKindUser, ID: userID}, projectID)
		if memberErr != nil && isProjectAccessLookupFault(memberErr) {
			return false, memberErr
		}
		return member, nil
	}

	// 1. Direct user ID lookup. Non-members and inactive users fall through
	// rather than short-circuiting so an outsider's UUID cannot be probed by
	// setting a project member's displayName to it.
	u, err := s.store.GetUser(ctx, ref)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", nil, err
	}
	if err == nil && u != nil {
		member, memberErr := isMember(u.ID)
		if memberErr != nil {
			return "", nil, memberErr
		}
		if member {
			return u.ID, nil, nil
		}
	}

	// 2. Email lookup (handles both direct and group-derived project members).
	// Non-members and inactive users fall through to Step 3 so an outsider's
	// email cannot be probed via a project member's displayName, and so a
	// federated project member's FederatedEmail can still match in Step 3.
	if strings.Contains(ref, "@") {
		u, err = s.store.GetUserByEmail(ctx, ref)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", nil, err
		}
		if err == nil && u != nil {
			member, memberErr := isMember(u.ID)
			if memberErr != nil {
				return "", nil, memberErr
			}
			if member {
				return u.ID, nil, nil
			}
		}
	}

	// 3. Handle lookup among the project's human members (direct and
	// group-derived). Each matching candidate is still verified through
	// ProjectMembershipEvidence (which enforces active user status, active
	// bindings, and test-identity clamps).
	userIDs, err := s.projectMemberCandidateUserIDs(ctx, projectID)
	if err != nil {
		return "", nil, err
	}
	if len(userIDs) == 0 {
		return "", notFound, nil
	}

	users, err := s.store.GetUsersByIDs(ctx, userIDs)
	if err != nil {
		return "", nil, err
	}

	var matches []string
	for _, uid := range userIDs {
		candidate := users[uid]
		if candidate == nil || !userMatchesParticipantHandle(candidate, ref) {
			continue
		}
		member, memberErr := isMember(candidate.ID)
		if memberErr != nil {
			return "", nil, memberErr
		}
		if !member {
			continue
		}
		matches = append(matches, candidate.ID)
		if len(matches) > 1 {
			break
		}
	}

	switch len(matches) {
	case 0:
		return "", notFound, nil
	case 1:
		return matches[0], nil, nil
	default:
		return "", &participantResolveError{
			status:  http.StatusConflict,
			code:    "ambiguous_reference",
			message: fmt.Sprintf("multiple users match %q; specify an email address or user ID", ref),
		}, nil
	}
}

func userMatchesParticipantHandle(u *store.User, ref string) bool {
	email := u.Email
	if u.FederatedEmail != nil && *u.FederatedEmail != "" {
		if strings.EqualFold(*u.FederatedEmail, ref) {
			return true
		}
		email = *u.FederatedEmail
	}
	if email != "" {
		if strings.EqualFold(email, ref) {
			return true
		}
		if at := strings.IndexByte(email, '@'); at > 0 && strings.EqualFold(email[:at], ref) {
			return true
		}
	}
	if dn := strings.TrimSpace(u.DisplayName); dn != "" {
		if strings.EqualFold(dn, ref) {
			return true
		}
		if slug := strings.ReplaceAll(dn, " ", "-"); strings.EqualFold(slug, ref) {
			return true
		}
	}
	return false
}

// handleLeaveConversation handles POST /api/v1/conversations/{id}/leave.
func (s *Server) handleLeaveConversation(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Forbidden(w)
		return
	}
	cls, token, ok := requireInboxCredential(w, r)
	if !ok {
		return
	}

	// Authorization: caller must be a participant.
	isParticipant, err := isConversationParticipant(ctx, s.store, id, identity.Type(), identity.ID())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !isParticipant {
		Forbidden(w)
		return
	}

	// A token needs inbox:write for the conversation's project.
	var conv *store.Conversation
	if cls == inboxCredentialToken {
		var err error
		conv, err = s.store.GetConversation(ctx, id)
		if err != nil {
			writeStoreErr(w, err, "Conversation")
			return
		}
		if !s.authorizeTokenConversation(w, r, token, permInboxWrite, conv) {
			return
		}
	}

	if err := s.store.RemoveParticipant(ctx, id, identity.Type(), identity.ID()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "participant not found", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if conv == nil {
		if loaded, loadErr := s.store.GetConversation(ctx, id); loadErr == nil {
			conv = loaded
		}
	}
	publishConversationParticipantEvent(ctx, s, conv, identity.Type(), identity.ID(), ChatParticipantActionLeft)

	w.WriteHeader(http.StatusNoContent)
}

// authorizeTokenConversationRead applies the token rule for reading one
// conversation (tokenMayReadConversation) after the checks every caller
// passes, and writes 403 (or the store error) on refusal.
func (s *Server) authorizeTokenConversationRead(w http.ResponseWriter, r *http.Request, token *ScopedUserIdentity, conv *store.Conversation) bool {
	ok, err := s.tokenMayReadConversation(r.Context(), token, s.newSelfScopeCheck(r.Context(), token, permInboxRead), conv)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if !ok {
		writeTokenConversationRefusal(w, r, token, permInboxRead)
		return false
	}
	return true
}

// tokenMayReadConversation is the token rule for reading one conversation,
// shared by the conversation read routes and the attachment download: a
// direct conversation needs inbox:read for the peer agent's project (a hub
// boundary for a direct conversation between users) and agent:read on the
// peer agent; a group with no project needs inbox:read on a hub boundary.
// A project group needs only the project:read check every caller passes.
// check must be the inbox:read self-scope check of token. A store error is
// returned.
func (s *Server) tokenMayReadConversation(ctx context.Context, token *ScopedUserIdentity, check *selfScopeCheck, conv *store.Conversation) (bool, error) {
	if conv.Kind != "direct" && conv.ProjectID != nil && *conv.ProjectID != "" {
		return true, nil
	}
	return s.tokenMayUseConversation(ctx, token, check, conv)
}

// isConversationParticipant checks whether a principal is an active participant
// of a conversation. This is the shared authorization helper used across all
// conversation endpoints that require participant access.
func isConversationParticipant(ctx context.Context, st store.Store, conversationID, principalKind, principalID string) (bool, error) {
	participants, err := st.ListParticipants(ctx, conversationID)
	if err != nil {
		return false, err
	}
	for _, p := range participants {
		if p.PrincipalKind == principalKind && p.PrincipalID == principalID {
			return true, nil
		}
	}
	return false, nil
}

// canReadGroupConversation is the non-writing read-access decision for a
// non-direct (group) conversation: the projectless legacy fallback
// (participant rows) or, for a project-scoped conversation, the strict
// cross-project agent rule plus project.read. It returns the same decision
// authorizeGroupConversationAccess enforces for a RoutePolicy handler, minus
// the HTTP response and denial logging, so a caller like canUserReadMessage
// can ask "may this identity read this conversation" without writing to an
// http.ResponseWriter. A non-nil error means the lookup itself failed (for
// example a store error), distinct from a plain "no" decision.
func (s *Server) canReadGroupConversation(ctx context.Context, identity Identity, conv *store.Conversation) (bool, error) {
	if identity == nil {
		return false, nil
	}

	if conv.ProjectID == nil || *conv.ProjectID == "" {
		return isConversationParticipant(ctx, s.store, conv.ID, identity.Type(), identity.ID())
	}

	if agentIdent, ok := identity.(AgentIdentity); ok {
		if agentIdent.ProjectID() != *conv.ProjectID {
			return false, nil
		}
	}

	project, err := s.store.GetProject(ctx, *conv.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}

	decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionRead)
	return decision.Allowed, nil
}

// canUserReadMessage reports whether user may read msg: its conversation must
// be visible to user (DM participant, or group project.read via
// canReadGroupConversation), and the message must not be soft-deleted on the
// web-chat channel. Assembled from the same checks handleGetConversationMessage
// applies given a conversation id. The gs:// link endpoint is the only caller
// today; its viewer is always a user identity by the time this runs.
func (s *Server) canUserReadMessage(ctx context.Context, user Identity, msg *store.Message) bool {
	if msg.ConversationID == "" {
		return false
	}

	conv, err := s.store.GetConversation(ctx, msg.ConversationID)
	if err != nil {
		// A missing conversation (store.ErrNotFound) is an ordinary deny, not
		// a fault — only log the genuine-fault case, so a real outage is
		// diagnosable instead of only ever showing up as
		// "message_not_readable" in the audit trail, without making every
		// stale/bad conversation id noisy.
		if !errors.Is(err, store.ErrNotFound) {
			slog.WarnContext(ctx, "canUserReadMessage: GetConversation failed", "message_id", msg.ID, "error", err)
		}
		return false
	}

	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, user.Type(), user.ID()) {
			return false
		}
	} else {
		allowed, err := s.canReadGroupConversation(ctx, user, conv)
		if err != nil {
			slog.WarnContext(ctx, "canUserReadMessage: canReadGroupConversation failed", "message_id", msg.ID, "error", err)
			return false
		}
		if !allowed {
			return false
		}
	}

	if s.webChatStore != nil {
		ext, err := s.webChatStore.GetMessageExt(ctx, msg.ID)
		// A missing row already returns (nil, nil), so an error here is a
		// genuine store fault, not "not soft-deleted" — fail closed rather
		// than let a lookup failure silently grant a read.
		if err != nil {
			slog.WarnContext(ctx, "canUserReadMessage: GetMessageExt failed", "message_id", msg.ID, "error", err)
			return false
		}
		if ext != nil && ext.DeletedAt != nil {
			return false
		}
	}

	return true
}

// authorizeGroupConversationAccess is the read gate for group conversations
// on the conversation API (design doc §3.2, F2a, Q2 = b decided with ptone):
// project membership is the authority, not the participant table — the
// participant table is a listing index only (messaging-conversation-model
// §2.4.2.1 / DEF-36). It writes the error response and returns false on
// deny. Never call this for conv.Kind == "direct"; DM authorization is
// authorizeDMRead + enforceCrossProjectReadGate and is untouched.
func (s *Server) authorizeGroupConversationAccess(w http.ResponseWriter, r *http.Request, conv *store.Conversation, action Action) bool {
	ctx := r.Context()
	if err := s.checkGroupConversationAccess(ctx, GetIdentityFromContext(ctx), conv, action); err != nil {
		s.writeConvReadError(w, r, err)
		return false
	}
	return true
}

// canReadProject reports whether identity may read the given project,
// without writing an HTTP response. It applies the same strict
// agent-project rule as authorizeGroupConversationAccess. Used by the
// conversation listing union (design doc §3.2), where a caller who cannot
// read the requested project degrades to no union rather than a hard
// failure — see handleListConversations.
func (s *Server) canReadProject(ctx context.Context, identity Identity, projectID string) bool {
	if agentIdent, ok := identity.(AgentIdentity); ok {
		if agentIdent.ProjectID() != projectID {
			return false
		}
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		// Review round 1 finding #6: not-found quietly degrades to
		// no-union (expected for a bad or unknown project ID); any other
		// error is unexpected and gets a warn log so it doesn't look like
		// an ordinary authorization denial to whoever is debugging it.
		if !errors.Is(err, store.ErrNotFound) {
			slog.WarnContext(ctx, "canReadProject: GetProject failed", "projectID", projectID, "error", err)
		}
		return false
	}
	decision := s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionRead)
	return decision.Allowed
}

// listAllGroupConversationsPageSize matches entadapter's internal
// maxListLimit so each page is as large as the store allows. It is a
// package var (review round 2 finding #4), not a const, so a test can
// shrink it to force listAllGroupConversations's pagination loop to
// actually run more than once without needing hundreds of rows.
var listAllGroupConversationsPageSize = 200

// listAllGroupConversations pages through every group conversation in
// projectID until the store reports no more pages (review round 1 finding
// #3: the listing union must include every group in the project, not just
// the first page — AC-10 says "every group"). maxIterations is a defensive
// cap against a store bug that never returns an empty NextCursor.
func (s *Server) listAllGroupConversations(ctx context.Context, projectID string, archived store.ArchivedFilter) ([]store.Conversation, error) {
	const maxIterations = 1000 // 200k conversations at the default page size; well beyond any real project

	var all []store.Conversation
	cursor := ""
	for i := 0; i < maxIterations; i++ {
		page, err := s.store.ListConversations(ctx, store.ConversationFilter{
			ProjectID: projectID,
			Kind:      "group",
			Archived:  archived,
		}, store.ListOptions{Limit: listAllGroupConversationsPageSize, Cursor: cursor, SkipTotalCount: true})
		if err != nil {
			return all, err
		}
		if page == nil {
			return all, nil
		}
		all = append(all, page.Items...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
	slog.WarnContext(ctx, "listAllGroupConversations: hit the pagination iteration cap",
		"projectID", projectID, "collected", len(all))
	return all, nil
}

// authorizeDMRead checks whether a principal may read a conversation.
//
// For direct conversations, authorization is derived from the canonical DM key
// (principal kind AND ID), not from the participants table. This is strictly
// tighter than a participant-table scan: a third principal cannot read a DM by
// adding a participant row or knowing its UUID. Principal kind is normalized
// with normalizeFeedPrincipalKind ("dev" and "federated_user" -> "user",
// matching authenticatedSender on DM creation), while preserving user/agent
// separation so a matching ID with the wrong principal kind is still denied.
//
// For group conversations, authorization uses participant rows (existing
// behavior). Group conversations have project-level authorization enforced
// elsewhere; participant presence authorizes listing/reading.
func authorizeDMRead(conv *store.Conversation, principalKind, principalID string) bool {
	if conv.Kind == "direct" {
		return isCanonicalDMParticipant(conv.ExternalRef, normalizeFeedPrincipalKind(principalKind), principalID)
	}
	// For non-direct conversations, caller must check participant rows separately.
	// Return true here to fall through to the existing participant check.
	return true
}

// dmKeyPeer parses conv's canonical DM key and returns the slot that is NOT
// callerID — the peer. inKey is false when callerID is not named in the key
// at all (kind/id are then ""), which every caller of this helper treats as
// "allow through; some earlier, authoritative check already covers this
// case" (authorizeDMRead for the read gates, authorizeDMRead itself for
// recipientCanReadConversation, isCanonicalDMParticipant for listing). err is
// non-nil only for an unparseable key (fail closed).
//
// Factored out (impl review r1 nit 5) so the "parse the key, pick the slot
// that isn't the caller" logic exists in exactly one place, shared by
// isCrossProjectReadAllowed, enforceCrossProjectReadGate, and
// recipientCanReadConversation.
func dmKeyPeer(conv *store.Conversation, callerID string) (peerKind, peerID string, inKey bool, err error) {
	kindA, idA, kindB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
	if parseErr != nil {
		return "", "", false, parseErr
	}
	switch {
	case kindA == "agent" && idA == callerID:
		return kindB, idB, true, nil
	case kindB == "agent" && idB == callerID:
		return kindA, idA, true, nil
	default:
		return "", "", false, nil
	}
}

// isCrossProjectReadAllowed is the non-response-writing predicate form
// of enforceCrossProjectReadGate. It returns true if the conversation
// should be visible to the given agent identity, false if it should be
// silently filtered out (e.g. from list results). Human callers are
// never passed to this function — the caller must check.
//
// Since crossProjectPeerAllowed's ptone/scion#2282 refinement (design §19
// IF2), this now follows the exact same deleted-peer/flag rule as the read
// gates below, rather than "any lookup error excludes": a deleted peer with
// no stamp is visible when cross-project messaging is on (every possible
// peer project would be allowed anyway) and hidden when it is off or on any
// other lookup error. This is a deliberate, policy-neutral consequence of
// unifying on crossProjectPeerAllowed, not a listing-specific decision.
func (s *Server) isCrossProjectReadAllowed(ctx context.Context, conv *store.Conversation, agentIdent AgentIdentity) bool {
	if conv.Kind != "direct" {
		return true
	}

	peerKind, peerID, inKey, err := dmKeyPeer(conv, agentIdent.ID())
	if err != nil {
		return false // unparseable key — fail closed: exclude from list.
	}
	if !inKey {
		return true // caller not in key — prior isCanonicalDMParticipant check handles this.
	}

	decision, _ := s.crossProjectPeerAllowed(ctx, agentIdent.ProjectID(), peerKind, peerID, nil)
	return decision == peerAllowed
}

// enforceCrossProjectReadGate denies agent callers from reading a direct
// conversation that crosses project boundaries when the Hub-level
// cross-project messaging switch is disabled. Returns true if access is
// allowed; writes a 403 or 500 and returns false if denied.
//
// msg is optional. Pass nil for the conversation-level callers below, which
// have no specific row and always look the peer up live. Pass the loaded row
// for the message-level caller (handleGetConversationMessage, after
// GetMessage): peerProjectFromRow then supplies the row's own stamped
// project for a peer that is a party to that row, so a deleted peer never
// falls back to a live lookup that 500s if the row itself already proves the
// project (design auto-offload-large-dm §4.3). This collapses what were two
// near-identical functions (impl review r1 nit 5).
//
// Human callers are always allowed (authorized audit survives Hub disable
// per design §7). Same-project conversations and human-agent DMs are always
// allowed. The peer is derived from the canonical DM key (ExternalRef), not
// from mutable participant rows.
func (s *Server) enforceCrossProjectReadGate(w http.ResponseWriter, r *http.Request, conv *store.Conversation, msg *store.Message) bool {
	if err := s.checkCrossProjectReadGate(r.Context(), conv, msg); err != nil {
		s.writeConvReadError(w, r, err)
		return false
	}
	return true
}

// peerDecision is the outcome of crossProjectPeerAllowed.
type peerDecision int

const (
	peerAllowed peerDecision = iota
	peerDenied403
	peerErr500
)

// crossProjectPeerAllowed is the exact cross-project read predicate, shared
// by every caller that decides whether callerProjectID may read a row (or
// conversation) whose other DM-key party is (peerKind, peerID). See design
// auto-offload-large-dm §4.3.
//
//  1. callerProjectID always comes from the caller's token, never from the row.
//  2. A non-agent peer (a human) is always allowed.
//  3. For an agent peer, the peer's project is stampedPeerProject when
//     non-nil. Otherwise it is looked up live: a deleted peer
//     (errors.Is(err, store.ErrNotFound)) allows when
//     crossProjectMessagingEnabled() is on — with no stamp, same-project
//     can't be told apart from cross-project, but when the flag is on every
//     possible peer project is allowed anyway, so the missing project
//     doesn't matter (msg-attach-arch, ptone/scion#2282) — and otherwise
//     denies with peerDenied403. This also fixes the pre-existing
//     unreachable "peerAgent == nil" branch, which intended 403 but the code
//     always took the generic error branch (500) instead, since GetAgent
//     returns (nil, ErrNotFound) for a missing row, never (nil, nil). Any
//     other store error is peerErr500.
//  4. Same project always allows. Different project allows only when
//     crossProjectMessagingEnabled() is on, else peerDenied403.
//
// The second return value is a caller-facing reason string, populated only
// when the decision is peerDenied403 — the two denial causes need different
// wording, which the decision enum alone does not carry.
func (s *Server) crossProjectPeerAllowed(ctx context.Context, callerProjectID, peerKind, peerID string, stampedPeerProject *string) (peerDecision, string) {
	if peerKind == "delegate" {
		// Delegate peers are user-owned, not project-scoped agents. Historical
		// read visibility for the participating agent aligns with human DM
		// history visibility (requiring the experiment to be enabled and the
		// owning user to be active), while outbound delegate replies and reply
		// presentation independently enforce live owner project/agent access.
		if !s.experimentEnabled(experiments.VoiceMode) {
			return peerDenied403, "voice mode experiment is disabled"
		}
		del, err := s.store.GetPersonalDelegate(ctx, peerID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return peerDenied403, "delegate no longer exists"
			}
			slog.Error("crossProjectPeerAllowed: database error looking up delegate", "peer_id", peerID, "error", err)
			return peerErr500, ""
		}
		owner, err := s.store.GetUser(ctx, del.OwnerUserID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return peerDenied403, "delegate owner no longer exists"
			}
			slog.Error("crossProjectPeerAllowed: database error looking up delegate owner", "owner_id", del.OwnerUserID, "error", err)
			return peerErr500, ""
		}
		if owner.Status != store.UserStatusActive {
			return peerDenied403, "delegate owner is not active"
		}
		return peerAllowed, ""
	}
	if peerKind != "agent" {
		return peerAllowed, "" // human peer: always allowed.
	}

	var peerProjectID string
	if stampedPeerProject != nil {
		peerProjectID = *stampedPeerProject
	} else {
		peerAgent, err := s.store.GetAgent(ctx, peerID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// Refinement (msg-attach-arch, 2026-09-30): with no stamp
				// (a row written before ptone/scion#2282 persisted
				// SenderProjectID/RecipientProjectID, a human-sent row, or a
				// conversation-level check with no row) we cannot tell
				// same-project from cross-project for a deleted peer. But
				// when the flag is ON, every possible peer project would be
				// allowed anyway, so the missing project doesn't matter —
				// allow. When the flag is OFF, assuming same-project would be
				// a flag-off bypass for a genuinely cross-project deleted
				// sender, so deny. This is exact under the current policy in
				// both cases.
				if s.crossProjectMessagingEnabled() {
					return peerAllowed, ""
				}
				return peerDenied403, "peer agent no longer exists"
			}
			slog.Error("crossProjectPeerAllowed: database error looking up peer agent", "peer_id", peerID, "error", err)
			return peerErr500, ""
		}
		if peerAgent == nil {
			// Defensive: GetAgent should not return (nil, nil), but if it
			// does, treat it the same as ErrNotFound.
			if s.crossProjectMessagingEnabled() {
				return peerAllowed, ""
			}
			return peerDenied403, "peer agent no longer exists"
		}
		peerProjectID = peerAgent.ProjectID
	}

	if callerProjectID == peerProjectID {
		return peerAllowed, ""
	}
	if s.crossProjectMessagingEnabled() {
		return peerAllowed, ""
	}
	return peerDenied403, "cross-project messaging is disabled"
}

// peerProjectFromRow returns the stamped project for the DM key's peer
// (peerKind, peerID) when the row's OWN data authoritatively carries it —
// i.e. the key peer IS a party to this row, by kind AND ID. Otherwise it
// returns nil, meaning "look the peer up live" with today's semantics.
//
// Deriving the stamp from "the row party that is not the caller" is
// forbidden (design auto-offload-large-dm §4.3): DEF-49 checks only that the
// SENDER is in the key, so a row A -> Z can carry conversation_id =
// K(A<->B), and B can read it. Using Z's stamp would let B bypass A's
// cross-project check. This function only ever returns SenderProjectID when
// the sender IS the key peer, and RecipientProjectID when the recipient IS
// the key peer.
func peerProjectFromRow(msg *store.Message, peerKind, peerID string) *string {
	if peerKind != "agent" {
		return nil // human peer: predicate rule 2 allows; stamp unused.
	}
	if messages.SenderPrefix(msg.Sender) == "agent" && msg.SenderID == peerID {
		return msg.SenderProjectID
	}
	if messages.SenderPrefix(msg.Recipient) == "agent" && msg.RecipientID == peerID {
		return msg.RecipientProjectID
	}
	return nil // key peer is not a party to this row -> live GetAgent(peerID).
}

// recipientCanReadConversation computes, for target, the decision the fetch
// route (handleGetConversationMessage direct branch, or
// authorizeGroupConversationAccess for a group) will make for conv — the
// same check performed at send time, so a sender cannot stamp a stub naming
// a conversation the recipient will not actually be able to fetch it from
// (design auto-offload-large-dm §4.3). A missing conversation or a lookup
// error returns false.
func (s *Server) recipientCanReadConversation(ctx context.Context, conv *store.Conversation, target *store.Agent) bool {
	if conv == nil || target == nil {
		return false
	}

	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, "agent", target.ID) {
			return false
		}
		peerKind, peerID, inKey, err := dmKeyPeer(conv, target.ID)
		if err != nil || !inKey {
			// Unparseable key, or target not named in it — authorizeDMRead
			// above already denies the latter case for direct conversations.
			return false
		}
		decision, _ := s.crossProjectPeerAllowed(ctx, target.ProjectID, peerKind, peerID, nil)
		return decision == peerAllowed
	}

	// Group: legacy project-less groups fail safe (false) — the route's
	// participant fallback is deliberately not mirrored here. Otherwise
	// mirror the route's strict agent-project rule
	// (authorizeGroupConversationAccess). The route's final
	// authorize(..., ActionRead) is not mirrored: agents always hold project
	// read through the baseline role.
	if conv.ProjectID == nil || *conv.ProjectID == "" {
		return false
	}
	return *conv.ProjectID == target.ProjectID
}

// isCanonicalDMParticipant checks whether a (kind, id) pair is named in a
// direct conversation's canonical DM key. This is the single source of truth
// for DM access: participant rows are listing preferences only.
func isCanonicalDMParticipant(externalRef, principalKind, principalID string) bool {
	kindA, idA, kindB, idB, err := messages.ParseDMKey(externalRef)
	if err != nil {
		// Fail closed: unparseable key (old format, empty, corrupt) → deny.
		return false
	}
	return (principalKind == kindA && principalID == idA) ||
		(principalKind == kindB && principalID == idB)
}
