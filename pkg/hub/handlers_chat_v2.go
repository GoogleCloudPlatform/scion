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

// Wave-2 Native Chat Handlers
//
// This file implements the wave-2 chat API: spaces, shared threads, DMs,
// members, presence, typing indicators, notifications, attachments, and search.
//
// Architecture overview:
//
//   - Spaces are derived from projects — there is no separate space entity.
//     The space list is the set of projects the caller can ActionRead.
//   - Threads (webchat_topic) are shared, multi-participant conversations
//     within a space. Each space has an auto-created #general thread.
//   - DMs are identified by a canonical pair key (dm:agent:<uuid>:user:<uuid>
//     or dm:user:<uuid>:user:<uuid>) and are global, not project-scoped.
//   - Messages are persisted in the existing messages table with ThreadID
//     set to the topic UUID or DM key. Routing follows the three-tier model:
//     explicit @mentions → mentioned agents, else thread default_agent → that
//     agent, else no agent engaged (type:chat, human-to-human).
//   - Real-time delivery uses SSE via the stateManager: project-scoped
//     subjects for space threads, fan-out for DMs. Per-thread EventSource
//     (wave-1) is replaced by a single multiplexed connection.
//   - Storage uses the dual-dialect store (webchannel_store.go for SQLite,
//     webchannel_store_postgres.go for Postgres) with new webchat_topic,
//     webchat_read_state, webchat_user_prefs, and webchat_dm tables.
//   - Wave-1 tables (webchat_thread, webchat_thread_prefs) remain in place.
//     webchat_thread is still written by TouchThread (broker-inbound and
//     legacy web channel paths) but no longer has a production reader.

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentinterrupt"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	hubpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/presence"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
)

// spaceEmojiAnnotationKey is the project annotation key used to store an
// optional emoji icon for a chat space.
const spaceEmojiAnnotationKey = "scion.dev/emoji"

// ---------------------------------------------------------------------------
// Route dispatchers
// ---------------------------------------------------------------------------

// handleChatSpaces handles GET /api/v1/chat/spaces.
// Returns visible spaces (projects the caller can read) with unread rollup
// and sort prefs.
func (s *Server) handleChatSpaces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeJSON(w, http.StatusOK, chatSpacesResponse{Spaces: []chatSpaceEntry{}})
		return
	}

	visible, err := s.chatVisibleSpaces(ctx, GetIdentityFromContext(ctx))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list projects", nil)
		return
	}

	// Get user prefs. They are the caller's own project-less record, so a
	// token sees them only with inbox:read on a hub boundary.
	prefs, _ := wcs.GetUserPrefs(ctx, user.ID())
	if token := chatToken(ctx); token != nil && !s.newSelfScopeCheck(ctx, token, permInboxRead).Allows("") {
		prefs = nil
	}

	// Unread is tracked only in the projects the caller is a member of. A
	// failed lookup tracks none, as a degraded rail shows no unread rather
	// than every readable project's.
	members, err := s.chatMemberProjectIDs(ctx, user.ID())
	if err != nil {
		slog.Warn("chat spaces: member project lookup failed; no unread tracked",
			"user_id", user.ID(), "error", err)
		members = map[string]bool{}
	}

	rollups := chatSpaceRollups(ctx, wcs, user.ID(), visible, members, s.chatSpacesBatch)

	spaces := make([]chatSpaceEntry, 0, len(visible))
	for _, p := range visible {
		ru := rollups[p.ID]
		entry := chatSpaceEntry{
			ProjectID:     p.ID,
			ProjectName:   p.Name,
			ProjectSlug:   p.Slug,
			Emoji:         p.Annotations[spaceEmojiAnnotationKey],
			ThreadCount:   ru.threadCount,
			UnreadCount:   ru.unreadCount,
			UnreadTracked: members[p.ID],
		}
		// last_activity_at is unset until a thread's first message, so a
		// space whose threads have no messages has no activity to report.
		if !ru.lastActivityAt.IsZero() {
			last := ru.lastActivityAt
			entry.LastActivityAt = &last
		}
		spaces = append(spaces, entry)
	}

	resp := chatSpacesResponse{
		Spaces: spaces,
	}
	if prefs != nil {
		resp.Prefs = &chatSpacePrefs{
			SpaceSortMode:  prefs.SpaceSortMode,
			SpaceOrder:     prefs.SpaceOrder,
			ThreadSortMode: prefs.ThreadSortMode,
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// chatVisibleSpacesMaxProjects bounds how many projects the chat rail and
// the unread count consider.
const chatVisibleSpacesMaxProjects = 1000

// chatSpacesBoundWarn rate-limits the warning that the bound was hit.
var chatSpacesBoundWarn = &logRateLimit{every: time.Hour}

// logRateLimit allows one log line per interval, process-wide.
type logRateLimit struct {
	every time.Duration
	last  atomic.Int64 // unix nanoseconds of the last allowed line; 0 for none
}

// allow reports whether a line may be logged at now, and if so records it.
func (l *logRateLimit) allow(now time.Time) bool {
	for {
		last := l.last.Load()
		if last != 0 && now.Sub(time.Unix(0, last)) < l.every {
			return false
		}
		if l.last.CompareAndSwap(last, now.UnixNano()) {
			return true
		}
	}
}

// chatVisibleSpaces returns the projects the chat rail lists for identity:
// every non-template project identity can read. GET /api/v1/chat/spaces and
// GET /api/v1/chat/unread-count both use it, so the badge counts threads in
// exactly the spaces the rail shows.
func (s *Server) chatVisibleSpaces(ctx context.Context, identity Identity) ([]*store.Project, error) {
	// List every project as a summary: the rail needs only identity, naming,
	// the emoji annotation and the authorization inputs, not the agent,
	// contributor and broker counts ListProjects computes per project.
	// Project templates are blueprints, not chat spaces: exclude them here
	// so no client lists them in the rail.
	allProjects, err := s.store.ListProjectSummaries(ctx, store.ProjectFilter{
		IsTemplate: new(bool), // exclude templates
	}, store.ListOptions{Limit: chatVisibleSpacesMaxProjects})
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	if len(allProjects.Items) >= chatVisibleSpacesMaxProjects && chatSpacesBoundWarn.allow(time.Now()) {
		// The rail and the unread count both stop here, so they still
		// agree, but spaces past the bound are missing from both. Every
		// chat event reaches this, so the warning is rate-limited.
		slog.Warn("chat spaces: project list hit the bound; spaces past it are not listed",
			"bound", chatVisibleSpacesMaxProjects)
	}

	// Decide ActionRead only: it is the one capability the rail reads, and
	// ComputeCapabilitiesForActions runs the same decision path
	// ComputeCapabilitiesBatch does for that action.
	resources := make([]Resource, len(allProjects.Items))
	for i := range allProjects.Items {
		resources[i] = projectResource(&allProjects.Items[i])
	}
	caps := s.authzService.ComputeCapabilitiesForActions(ctx, identity, resources, []Action{ActionRead})

	visible := make([]*store.Project, 0, len(allProjects.Items))
	for i := range allProjects.Items {
		if capabilityAllows(caps[i], ActionRead) {
			visible = append(visible, &allProjects.Items[i])
		}
	}
	return visible, nil
}

// Default batch sizes for the spaces-list rollup queries. They bound the
// number of bind parameters in one rollup query, keeping each well under
// SQLite's limit while still covering a typical hub in a single query each.
const (
	defaultChatSpacesTopicBatch     = 200
	defaultChatSpacesReadStateBatch = 500
)

// chatSpacesBatchSizes holds the rollup batch sizes a Server uses. A zero
// field means the matching default; tests set small values on their own
// Server to exercise batch boundaries without touching shared state.
type chatSpacesBatchSizes struct {
	topics     int
	readStates int
}

// withDefaults returns b with every zero field replaced by its default.
func (b chatSpacesBatchSizes) withDefaults() chatSpacesBatchSizes {
	if b.topics <= 0 {
		b.topics = defaultChatSpacesTopicBatch
	}
	if b.readStates <= 0 {
		b.readStates = defaultChatSpacesReadStateBatch
	}
	return b
}

// chatSpaceRollup is one space's thread rollup for the spaces list.
type chatSpaceRollup struct {
	threadCount    int
	unreadCount    int
	lastActivityAt time.Time
	unreadTopics   []WebChatTopic
}

// chatSpaceRollups computes the thread count, unread count and newest
// thread activity of every project in projects for userID, fetching topics
// and read states in batches across projects rather than per project.
//
// A failed batch read is logged and otherwise degrades as the per-project
// lookups this replaces did: a failed topic read leaves its projects with
// no threads, and a failed read-state read leaves its threads with no
// read state. batch sets the batch sizes; zero fields take the defaults.
func chatSpaceRollups(ctx context.Context, wcs WebChatStore, userID string, projects []*store.Project, tracked map[string]bool, batch chatSpacesBatchSizes) map[string]chatSpaceRollup {
	out, _ := chatSpaceRollupsMode(ctx, wcs, userID, projects, tracked, batch, false, false)
	return out
}

// chatSpaceRollupsStrict is chatSpaceRollups, except that a failed batch
// read fails the whole computation instead of degrading, and each space
// rollup records the unread topics that incremented unreadCount. The unread
// count and inbox summary use it: a guessed count is worse than keeping the
// last one.
func chatSpaceRollupsStrict(ctx context.Context, wcs WebChatStore, userID string, projects []*store.Project, tracked map[string]bool, batch chatSpacesBatchSizes) (map[string]chatSpaceRollup, error) {
	return chatSpaceRollupsMode(ctx, wcs, userID, projects, tracked, batch, true, true)
}

// chatSpaceRollupsMode implements chatSpaceRollups and
// chatSpaceRollupsStrict. With strict set, the first failed batch read is
// returned as an error. With collectUnread set, each space rollup records the
// unread topics that incremented unreadCount. Unread is counted only in the
// projects in tracked (the caller's member projects); other projects get
// thread counts and activity but no unread, and their read states are not
// read.
func chatSpaceRollupsMode(ctx context.Context, wcs WebChatStore, userID string, projects []*store.Project, tracked map[string]bool, batch chatSpacesBatchSizes, strict, collectUnread bool) (map[string]chatSpaceRollup, error) {
	batch = batch.withDefaults()
	out := make(map[string]chatSpaceRollup, len(projects))
	if len(projects) == 0 {
		return out, nil
	}

	var topics []WebChatTopic
	for start := 0; start < len(projects); start += batch.topics {
		end := min(start+batch.topics, len(projects))
		ids := make([]string, 0, end-start)
		for _, p := range projects[start:end] {
			ids = append(ids, p.ID)
		}
		page, err := wcs.ListTopicsByProjectsWithFilter(ctx, ids, store.ArchivedExclude)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("list topics: %w", err)
			}
			slog.Warn("chat spaces: batched topic read failed",
				"projects", len(ids), "error", err)
			continue
		}
		topics = append(topics, page...)
	}
	if len(topics) == 0 {
		return out, nil
	}

	var trackedKeys []string
	for _, t := range topics {
		if tracked[t.ProjectID] {
			trackedKeys = append(trackedKeys, t.ID)
		}
	}
	readMap := make(map[string]WebChatReadState, len(trackedKeys))
	for start := 0; start < len(trackedKeys); start += batch.readStates {
		end := min(start+batch.readStates, len(trackedKeys))
		keys := trackedKeys[start:end]
		states, err := wcs.GetReadStates(ctx, userID, keys)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("read states: %w", err)
			}
			slog.Warn("chat spaces: batched read-state read failed",
				"threads", len(keys), "error", err)
			continue
		}
		for _, rs := range states {
			readMap[rs.ConversationKey] = rs
		}
	}

	for _, t := range topics {
		ru := out[t.ProjectID]
		ru.threadCount++
		if t.LastActivityAt.After(ru.lastActivityAt) {
			ru.lastActivityAt = t.LastActivityAt
		}
		if !tracked[t.ProjectID] {
			out[t.ProjectID] = ru
			continue
		}
		rs, ok := readMap[t.ID]
		// A muted thread is silent all the way up: it contributes nothing
		// to the space badge, so muting every unread thread in a space
		// clears the badge instead of leaving the space shouting about
		// threads the user asked to be quiet (#1029). Mentions are covered
		// by the same rule — the rail already hides the mention dot on a
		// muted thread, and a rollup that disagreed with it would put two
		// numbers on screen.
		if (!ok || !rs.Muted) && t.LastMessageID != "" &&
			(!ok || rs.LastReadMessageID == "" || t.LastMessageID != rs.LastReadMessageID) {
			ru.unreadCount++
			if collectUnread {
				ru.unreadTopics = append(ru.unreadTopics, t)
			}
		}
		out[t.ProjectID] = ru
	}
	return out, nil
}

// handleChatSpaceRoutes dispatches sub-routes under /api/v1/chat/spaces/.
func (s *Server) handleChatSpaceRoutes(w http.ResponseWriter, r *http.Request) {
	// Parse: /api/v1/chat/spaces/{projectId}/threads
	//        /api/v1/chat/spaces/{projectId}/members
	//        /api/v1/chat/spaces/{projectId}/read
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/chat/spaces/")
	parts := strings.SplitN(path, "/", 2)

	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}

	projectID := parts[0]
	if projectID == "" {
		BadRequest(w, "projectId is required")
		return
	}

	action := parts[1]
	switch action {
	case "threads":
		s.handleSpaceThreads(w, r, projectID)
	case "members":
		s.handleSpaceMembers(w, r, projectID)
	case "read":
		s.handleSpaceRead(w, r, projectID)
	case "emoji":
		s.handleSpaceEmoji(w, r, projectID)
	default:
		http.NotFound(w, r)
	}
}

// handleChatConversationRoutes dispatches sub-routes under /api/v1/chat/conversations/.
func (s *Server) handleChatConversationRoutes(w http.ResponseWriter, r *http.Request) {
	// Parse: /api/v1/chat/conversations/{key}/messages
	//        /api/v1/chat/conversations/{key}/read
	//        /api/v1/chat/conversations/{key}/unread
	//        /api/v1/chat/conversations/{key}/typing
	//        /api/v1/chat/conversations/{key}/scheduled[/{id}]
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/chat/conversations/")
	parts := strings.SplitN(path, "/", 2)

	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}

	key := parts[0]
	if key == "" {
		BadRequest(w, "conversation key is required")
		return
	}

	action := parts[1]
	// Scheduled messages (scheduled, scheduled/{id}); experiment-gated.
	if rest, ok := strings.CutPrefix(action, "scheduled"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		s.handleConversationScheduledRoutes(w, r, key, rest)
		return
	}
	// Check for sub-resource under messages (e.g., messages/{id}).
	if strings.HasPrefix(action, "messages/") {
		messageID := strings.TrimPrefix(action, "messages/")
		if messageID == "" {
			BadRequest(w, "message ID required")
			return
		}
		switch r.Method {
		case http.MethodPut:
			s.handleMessageEdit(w, r, key, messageID)
		case http.MethodDelete:
			s.handleMessageDelete(w, r, key, messageID)
		default:
			MethodNotAllowed(w, http.MethodPut, http.MethodDelete)
		}
		return
	}
	switch action {
	case "messages":
		s.handleConversationMessages(w, r, key)
	case "read":
		s.handleConversationRead(w, r, key)
	case "unread":
		s.handleConversationMarkUnread(w, r, key)
	case "typing":
		s.handleConversationTyping(w, r, key)
	case "interagent":
		s.handleConversationInteragent(w, r, key)
	case "mute":
		s.handleConversationMute(w, r, key)
	case "pin":
		s.handleConversationPin(w, r, key)
	case "promote":
		s.handleConversationPromote(w, r, key)
	case "decisions":
		s.handleConversationDecisions(w, r, key)
	default:
		http.NotFound(w, r)
	}
}

// handleChatTopicRoutes dispatches routes under /api/v1/chat/topics/ for
// wave-2 topic-level operations (PATCH, DELETE by topicId).
func (s *Server) handleChatTopicRoutes(w http.ResponseWriter, r *http.Request) {
	// Parse: /api/v1/chat/topics/{topicId}
	topicID := strings.TrimPrefix(r.URL.Path, "/api/v1/chat/topics/")
	if topicID == "" {
		BadRequest(w, "topicId is required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleTopicGet(w, r, topicID)
	case http.MethodPatch:
		s.handleTopicPatch(w, r, topicID)
	case http.MethodDelete:
		s.handleTopicDelete(w, r, topicID)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
	}
}

// ---------------------------------------------------------------------------
// Thread CRUD
// ---------------------------------------------------------------------------

// handleSpaceThreads handles GET and POST /api/v1/chat/spaces/{projectId}/threads.
func (s *Server) handleSpaceThreads(w http.ResponseWriter, r *http.Request, projectID string) {
	switch r.Method {
	case http.MethodGet:
		s.handleListThreads(w, r, projectID)
	case http.MethodPost:
		s.handleCreateThread(w, r, projectID)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleListThreads returns all non-deleted topics for a project, with per-user read state.
func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request, projectID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	// Authorize project access.
	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}

	archivedFilter, ok := parseArchivedFilter(w, r, s.experimentEnabled(experiments.ConversationLifecycle))
	if !ok {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeJSON(w, http.StatusOK, chatTopicListResponse{Threads: []chatTopicEntry{}})
		return
	}

	listTopicsForProject := func() ([]WebChatTopic, error) {
		return wcs.ListTopicsWithFilter(r.Context(), projectID, archivedFilter)
	}

	topics, err := listTopicsForProject()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list threads", nil)
		return
	}

	// Lazy backfill: a project with no threads at all never got its
	// #general topic (created before every creation path ensured one).
	// The last thread of a space cannot be deleted, so zero threads never
	// means a user removed them, and a #general a user deleted while other
	// threads remain is not resurrected. Templates are not chat spaces.
	// Skip when listing archived-only threads, where 0 is normal.
	// Best-effort: if the re-list fails, answer with the original (empty)
	// list rather than failing the open; the next open retries.
	if archivedFilter != store.ArchivedOnly && len(topics) == 0 && !project.IsTemplate() {
		s.ensureProjectGeneralTopic(r.Context(), project)
		if relisted, relistErr := listTopicsForProject(); relistErr != nil {
			slog.Warn("chat threads: re-list after #general backfill failed",
				"project_id", projectID, "error", relistErr)
		} else {
			topics = relisted
		}
	}

	// Batch-fetch read states.
	convKeys := make([]string, 0, len(topics))
	for _, t := range topics {
		convKeys = append(convKeys, t.ID)
	}
	readStates, _ := wcs.GetReadStates(r.Context(), user.ID(), convKeys)
	readMap := make(map[string]WebChatReadState, len(readStates))
	for _, rs := range readStates {
		readMap[rs.ConversationKey] = rs
	}

	// Unread is tracked only in projects the caller is a member of; in
	// others threads report no unread, but a mention of the caller still
	// shows. A failed lookup tracks nothing, as the spaces list does.
	// The same function decides as for the spaces list and the badge.
	members, err := s.chatMemberProjectIDs(r.Context(), user.ID())
	if err != nil {
		slog.Warn("chat threads: membership lookup failed; no unread tracked",
			"project_id", projectID, "error", err)
	}
	unreadTracked := err == nil && members[projectID]

	// One batched query over the same listed topic keys: which of them hold
	// a mention of the caller after the caller's own read watermark. Only
	// the caller's own mention and read-state rows are read. A watermark
	// that resolves to no stored message counts all recorded mentions as
	// unread; the HasUnread gate below bounds that. A failure degrades to
	// plain unread dots.
	mentionKeys, err := wcs.UnreadMentionKeys(r.Context(), user.ID(), convKeys)
	if err != nil {
		slog.Warn("chat threads: unread mention lookup failed",
			"project_id", projectID, "error", err)
		mentionKeys = nil
	}

	// What the caller may do in a thread of this space. Every topic of the
	// space has the same project, and chatThreadAccess decides a user by
	// project alone, so it is decided once for the list.
	threadAccess, err := s.chatThreadAccess(r.Context(), user, chatThreadRef{Project: project})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	entries := make([]chatTopicEntry, 0, len(topics))
	for _, t := range topics {
		entry := chatTopicEntry{
			Capabilities:   threadCapabilities(threadAccess),
			ID:             t.ID,
			ProjectID:      t.ProjectID,
			Name:           t.Name,
			IsGeneral:      t.IsGeneral,
			DefaultAgent:   t.DefaultAgent,
			ConversationID: t.ConversationID,
			CreatedBy:      t.CreatedBy,
			CreatedAt:      t.CreatedAt,
			LastMessageID:  t.LastMessageID,
			LastActivityAt: t.LastActivityAt,
			ArchivedAt:     t.ArchivedAt,
		}
		unread := t.LastMessageID != ""
		if rs, ok := readMap[t.ID]; ok {
			entry.LastReadMessageID = rs.LastReadMessageID
			entry.Pinned = rs.Pinned
			entry.Muted = rs.Muted
			unread = t.LastMessageID != "" && t.LastMessageID != rs.LastReadMessageID
		}
		entry.HasUnread = unread && unreadTracked
		// A mention never outlives the unread state it decorates. It shows
		// even where unread is not tracked: a direct mention of the caller
		// in a project they can read but are not a member of still counts.
		entry.HasUnreadMention = unread && mentionKeys[t.ID]
		entries = append(entries, entry)
	}

	writeJSON(w, http.StatusOK, chatTopicListResponse{Threads: entries})
}

// threadNameRegexp validates thread names: no special characters.
var threadNameRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _\-]*$`)

// dmKeyRegexp validates DM conversation keys.
// Format: dm:(user|agent):<uuid>:(user|agent):<uuid>
var dmKeyRegexp = regexp.MustCompile(`^dm:(user|agent):[0-9a-f-]{36}:(user|agent):[0-9a-f-]{36}$`)

// allowedClientMetadataKeys is the allowlist of client-supplied metadata keys
// that may be merged into outgoing messages. Keys not in this set are silently
// dropped to prevent arbitrary metadata injection.
var allowedClientMetadataKeys = map[string]bool{
	"RE-to": true,
	// Artifact references the composer attached (ptone/scion#3222). They
	// only reach the message through admitMessageArtifacts below.
	artifacts.MessageMetadataKey: true,
}

// validDMKey returns true if the key matches the expected DM key format.
func validDMKey(key string) bool {
	return dmKeyRegexp.MatchString(key)
}

// handleCreateThread creates a new thread in a space. A token also needs
// inbox:write for the space's project.
func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request, projectID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	if !s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
		return
	}

	// Templates are not chat spaces, mirroring the agent-create rejection.
	if project.IsTemplate() {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"cannot create threads in a template project", nil)
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body struct {
		Name         string `json:"name"`
		DefaultAgent string `json:"defaultAgent,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// What the caller may do: a default agent on create needs
	// set_default_agent in a thread of the space (chatThreadAccess), decided
	// first, so a caller who could not set it afterwards cannot set it here;
	// creating the thread is the space's create_thread action
	// (chatSpaceAccess). Both are decided after the token checks above and
	// before the body is validated, so a refused caller learns nothing about
	// names or agents and nothing is written.
	if strings.TrimSpace(body.DefaultAgent) != "" &&
		!s.requireChatThreadAction(w, r, user, chatThreadRef{Project: project}, "Project", ChatActionSetDefaultAgent) {
		return
	}
	if !s.requireChatSpaceAction(w, r, user, project, "Project", ChatActionCreateThread) {
		return
	}

	validatedName, err := validateThreadName(body.Name)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	body.Name = validatedName

	// Validate defaultAgent when provided: length and resolution are checked
	// by validateDefaultAgent (single source of truth — DEF-31).
	// Trim first so whitespace-only input is treated as "no default agent"
	// (matching the PATCH/clear behavior).
	body.DefaultAgent = strings.TrimSpace(body.DefaultAgent)
	var defaultAgentID string
	if body.DefaultAgent != "" {
		resolved, err := s.validateDefaultAgent(r.Context(), projectID, body.DefaultAgent, "defaultAgent")
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
		defaultAgentID = resolved.ID
	}

	topicID := uuid.New().String()
	now := time.Now().UTC()
	topic := WebChatTopic{
		ID:             topicID,
		ProjectID:      projectID,
		Name:           body.Name,
		DefaultAgent:   body.DefaultAgent,
		DefaultAgentID: defaultAgentID,
		CreatedBy:      user.ID(),
		CreatedByKind:  webchat.TopicCreatorUser,
		CreatedAt:      now,
		LastActivityAt: now,
	}

	if err := wcs.CreateTopic(r.Context(), topic); err != nil {
		if isTopicNameConflict(err) {
			ValidationError(w, "a thread with that name already exists in this space", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to create thread", nil)
		return
	}

	// Publish topic created event.
	s.events.PublishChatTopicEvent(r.Context(), projectID, "created", topic)

	// The creator is a member of the thread they created.
	s.recordThreadMembersAsync(r.Context(), threadMembership{
		ProjectID: projectID,
		ThreadKey: topicID,
		UserID:    user.ID(),
	})

	writeJSON(w, http.StatusCreated, topic)
}

// handleTopicGet handles GET /api/v1/chat/topics/{topicId}.
func (s *Server) handleTopicGet(w http.ResponseWriter, r *http.Request, topicID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	topic, err := wcs.GetTopic(r.Context(), topicID)
	if err != nil || topic == nil {
		NotFound(w, "Thread")
		return
	}

	// Authorize project access.
	project, err := s.store.GetProject(r.Context(), topic.ProjectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, topic)
}

// handleTopicPatch handles PATCH /api/v1/chat/topics/{topicId}. A token
// also needs inbox:write for the topic's project.
func (s *Server) handleTopicPatch(w http.ResponseWriter, r *http.Request, topicID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	topic, err := wcs.GetTopic(r.Context(), topicID)
	if err != nil || topic == nil {
		NotFound(w, "Thread")
		return
	}

	// Authorize project access.
	project, err := s.store.GetProject(r.Context(), topic.ProjectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	if !s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body struct {
		Name         *string `json:"name"`
		DefaultAgent *string `json:"defaultAgent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	// What the caller may do in the thread (chatThreadAccess): a name needs
	// rename, a default agent set_default_agent. Decided before the body is
	// validated, so a refused caller learns nothing about agents or names
	// and nothing is changed.
	var patchActions []string
	if body.Name != nil {
		patchActions = append(patchActions, ChatActionRename)
	}
	if body.DefaultAgent != nil {
		patchActions = append(patchActions, ChatActionSetDefaultAgent)
	}
	if len(patchActions) > 0 && !s.requireChatThreadAction(w, r, user, chatThreadRef{Key: topicID, Project: project}, "Thread", patchActions...) {
		return
	}

	updates := TopicUpdate{}

	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" {
			ValidationError(w, "name cannot be empty", nil)
			return
		}
		nameRunes := []rune(name)
		if len(nameRunes) > 100 {
			ValidationError(w, "name must be 100 characters or fewer", nil)
			return
		}
		if !threadNameRegexp.MatchString(name) {
			ValidationError(w, threadNameInvalidCharsMessage, nil)
			return
		}
		updates.Name = &name
	}

	if body.DefaultAgent != nil {
		// Validate defaultAgent: clearing (empty string) is always allowed;
		// setting a value must resolve to a non-deleted agent in this project.
		// Length and resolution are checked by validateDefaultAgent (single
		// source of truth — DEF-31).
		da := strings.TrimSpace(*body.DefaultAgent)
		agentID := ""
		if da != "" {
			resolved, err := s.validateDefaultAgent(r.Context(), topic.ProjectID, da, "defaultAgent")
			if err != nil {
				ValidationError(w, err.Error(), nil)
				return
			}
			agentID = resolved.ID
		}
		// Design doc §3.1 F1 table: the topic PATCH now writes the owner too
		// (conversations.default_agent_id), converged in the same
		// UpdateTopic transaction. Clearing (da == "") clears both.
		updates.DefaultAgent = &da
		updates.DefaultAgentID = &agentID
	}

	if updates.Name == nil && updates.DefaultAgent == nil {
		writeJSON(w, http.StatusOK, topic)
		return
	}

	var oldDefaultAgentID string
	if updates.DefaultAgent != nil && *updates.DefaultAgent != topic.DefaultAgent && topic.ConversationID != "" {
		if conv, err := s.store.GetConversation(r.Context(), topic.ConversationID); err == nil && conv != nil && conv.DefaultAgentID != nil {
			oldDefaultAgentID = *conv.DefaultAgentID
		}
	}

	if err := wcs.UpdateTopic(r.Context(), topicID, updates); err != nil {
		if isTopicNameConflict(err) {
			ValidationError(w, "a thread with that name already exists in this space", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update thread", nil)
		return
	}

	if updates.DefaultAgent != nil && *updates.DefaultAgent != topic.DefaultAgent {
		var newDefaultAgentID string
		if updates.DefaultAgentID != nil {
			newDefaultAgentID = *updates.DefaultAgentID
		}
		s.auditConversationDefaultAgentChange(r.Context(), conversationDefaultAgentAuditParams{
			ConversationID:    topic.ConversationID,
			TopicID:           topic.ID,
			ProjectID:         topic.ProjectID,
			OldDefaultAgent:   topic.DefaultAgent,
			OldDefaultAgentID: oldDefaultAgentID,
			NewDefaultAgent:   *updates.DefaultAgent,
			NewDefaultAgentID: newDefaultAgentID,
		})
	}

	// Fetch updated topic for response.
	updated, err := wcs.GetTopic(r.Context(), topicID)
	if err != nil || updated == nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch updated thread", nil)
		return
	}

	s.events.PublishChatTopicEvent(r.Context(), updated.ProjectID, "updated", *updated)

	writeJSON(w, http.StatusOK, updated)
}

// handleTopicDelete handles DELETE /api/v1/chat/topics/{topicId} via the
// shared conversationLifecycle service. A token also needs inbox:write for
// the topic's project.
func (s *Server) handleTopicDelete(w http.ResponseWriter, r *http.Request, topicID string) {
	s.lifecycle().DeleteTopicRoute(w, r, topicID)
}

// validateDefaultAgent checks that the given identifier (slug or UUID) is a
// valid length and resolves to a non-deleted agent within the specified
// project. Returns the resolved agent on success, or a user-facing error
// describing the validation failure.
//
// All defaultAgent format and length validation lives here so that create and
// patch call sites share a single rule set — two copies of a validation rule
// drift, and the drift is the bug (DEF-31). It returns the resolved agent
// (design doc §3.1) so callers can seed conversations.default_agent_id (the
// UUID) without a second lookup after already resolving the same
// slug-or-UUID identifier here.
//
// field names the request field the caller wants echoed back in the error
// message (e.g. "defaultAgent" for the topic PATCH/create callers,
// "agentId" for the conversations PUT default-agent endpoint). Review
// round 4 finding #1: this replaces a caller-side strings.Replace of the
// literal "defaultAgent" text, which was coupled to this function's exact
// wording and untested.
func (s *Server) validateDefaultAgent(ctx context.Context, projectID, agentRef, field string) (*store.Agent, error) {
	// Length gate: reject unreasonably long identifiers before hitting the DB.
	if len([]rune(agentRef)) > 200 {
		return nil, fmt.Errorf("%s identifier is too long", field)
	}

	// Try slug lookup first (project-scoped, excludes soft-deleted).
	a, err := s.store.GetAgentBySlug(ctx, projectID, agentRef)
	if err == nil && a != nil {
		return a, nil // found by slug in this project, not deleted
	}

	// Fall back to UUID lookup.
	a, err = s.store.GetAgent(ctx, agentRef)
	if err != nil || a == nil {
		return nil, fmt.Errorf("%s %q not found in this project", field, agentRef)
	}
	if a.ProjectID != projectID || !a.DeletedAt.IsZero() {
		return nil, fmt.Errorf("%s %q not found in this project", field, agentRef)
	}
	return a, nil
}

// ClearTopicDefaultAgent drops the default-agent binding from every topic in
// the agent's project that points at it, and republishes each affected topic
// so open clients stop offering a deleted agent as the thread's default.
//
// default_agent holds either an agent ID or a slug (the send path resolves
// both), so both are matched. Best-effort: a failure here leaves a stale
// default that the send path already tolerates by falling back to no agent.
func (s *Server) ClearTopicDefaultAgent(ctx context.Context, agentID, agentSlug, projectID string) {
	if projectID == "" || (agentID == "" && agentSlug == "") {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return
	}

	topics, err := wcs.ListTopics(ctx, projectID)
	if err != nil {
		slog.Warn("Failed to list topics while clearing deleted agent default",
			"project_id", projectID, "agent_id", agentID, "error", err)
		return
	}

	cleared := ""
	for _, t := range topics {
		if t.DefaultAgent == "" {
			continue
		}
		if t.DefaultAgent != agentID && t.DefaultAgent != agentSlug {
			continue
		}
		// Design doc §3.1 F1 table: also clears conversations.default_agent_id
		// on any linked conversation, in the same UpdateTopic transaction.
		oldDefaultAgent := t.DefaultAgent
		if err := wcs.UpdateTopic(ctx, t.ID, TopicUpdate{DefaultAgent: &cleared, DefaultAgentID: &cleared}); err != nil {
			slog.Warn("Failed to clear deleted agent as thread default",
				"topic_id", t.ID, "agent_id", agentID, "error", err)
			continue
		}
		s.auditConversationDefaultAgentChange(ctx, conversationDefaultAgentAuditParams{
			ConversationID:    t.ConversationID,
			TopicID:           t.ID,
			ProjectID:         projectID,
			OldDefaultAgent:   oldDefaultAgent,
			OldDefaultAgentID: agentID,
			NewDefaultAgent:   "",
			NewDefaultAgentID: "",
			ActorKind:         "system",
			ActorID:           defaultAgentSystemActorAgentDeleted,
			Reason:            defaultAgentSystemActorAgentDeleted,
		})
		t.DefaultAgent = ""
		s.events.PublishChatTopicEvent(
			withTopicEventActor(ctx, "system", defaultAgentSystemActorAgentDeleted),
			projectID, "updated", t,
		)
	}
}

// ---------------------------------------------------------------------------
// Send Path (the core of W2)
// ---------------------------------------------------------------------------

// handleConversationMessages handles GET and POST /api/v1/chat/conversations/{key}/messages.
func (s *Server) handleConversationMessages(w http.ResponseWriter, r *http.Request, key string) {
	switch r.Method {
	case http.MethodGet:
		s.handleConversationHistory(w, r, key)
	case http.MethodPost:
		s.handleConversationSend(w, r, key)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleConversationSend implements POST /api/v1/chat/conversations/{key}/messages.
// This is the wave-2 send path with full routing per design §3/§4.3. The
// handler owns authentication, rate limiting, body decoding, the
// idempotency cache and the response; the send itself is sendChatMessage.
func (s *Server) handleConversationSend(w http.ResponseWriter, r *http.Request, key string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	// A token posts on its holder's behalf only with inbox:write. For a DM
	// that is checked here, before any lookup. For a topic it is the
	// token-scope step of chatThreadAccess, inside authorizeChatSend: a
	// token that may read the topic but not write chat gets 403
	// chat_post_denied with reason token_scope, and one that may not read
	// it gets "Thread not found".
	isDM := strings.HasPrefix(key, "dm:")
	var token *ScopedUserIdentity
	if isDM {
		var ok bool
		if token, ok = s.requireChatSelector(w, r, permInboxWrite); !ok {
			return
		}
	}

	// --- Authorize ---
	// Checked here first so an unauthorized caller is refused before it
	// spends rate-limit allowance or the hub reads its body.
	// sendChatMessage repeats the same check, so no send skips it.
	target, serr := s.authorizeChatSend(ctx, user, key)
	if serr != nil {
		serr.write(w)
		return
	}
	// A DM token also needs inbox:write for the project of the peer agent;
	// a DM between users has no project and needs a hub boundary. A refusal
	// is answered as a missing thread, as authorizeChatSend answers.
	if token != nil {
		allowed, err := s.chatTokenMaySend(ctx, token, key, target.ProjectID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if !allowed {
			writeChatTokenRefusal(w, r, token, permInboxWrite, chatRefuseNotFound)
			return
		}
	}

	// --- Rate limit (#1054) ---
	// After authorization so an unauthorized caller cannot consume a
	// legitimate sender's allowance, and before the body is read so a flood
	// costs the hub as little as possible.
	//
	// Always the human class: this handler rejects anything that is not a
	// UserIdentity above, which is exactly why agent senders need their own
	// limit on the outbound-message path.
	if !s.allowChatSend(w, user.ID(), chatSenderHuman) {
		return
	}

	// --- Validate body ---
	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body struct {
		Content        string            `json:"content"`
		Attachments    []string          `json:"attachments,omitempty"` // W7: attachment IDs
		ReplyToID      string            `json:"reply_to_id,omitempty"` // Phase-3: reply/quote
		Metadata       map[string]string `json:"metadata,omitempty"`    // Client-supplied metadata (e.g. RE_msg_starting)
		IdempotencyKey string            `json:"idempotency_key,omitempty"`
		// Interrupt asks the hub to interrupt the harness of each agent
		// recipient (the primary and any @mentioned secondaries) that is
		// running before delivery. Recipients that are not running get the
		// ordinary non-interrupt dispatch, which the broker buffers; for a
		// secondary this includes suspended, stopped and error phases. A
		// primary whose dispatch is skipped (unreachable or reincarnating)
		// and a reincarnating secondary ignore it. It only affects
		// agent-routed sends; human-to-human sends ignore it.
		Interrupt bool `json:"interrupt,omitempty"`
		// Wake resumes a suspended primary recipient before delivery, so
		// the message becomes its first input. It requires the lifecycle
		// permission the agent start route requires. See
		// chatSendOptions.Wake.
		Wake bool `json:"wake,omitempty"`
		// OfferWake asks the hub to answer 409 agent_not_running (details
		// canWake=true) instead of persisting a failed row when the
		// primary is suspended and the caller may wake it, so the client
		// can ask the user first. See chatSendOptions.OfferWake.
		OfferWake bool `json:"offer_wake,omitempty"`
		// ClientTimezone is the client's auto-detected IANA time zone name,
		// stamped as sender_timezone (marked auto-detected) when the user's
		// profile has no pinned time zone (ptone/scion#10366).
		ClientTimezone string `json:"client_timezone,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	in := chatSendInput{
		Content:        body.Content,
		Attachments:    body.Attachments,
		ReplyToID:      body.ReplyToID,
		Metadata:       body.Metadata,
		Interrupt:      body.Interrupt,
		Wake:           body.Wake,
		DetachWake:     true,
		OfferWake:      body.OfferWake,
		IdempotencyKey: body.IdempotencyKey,
		ClientTimezone: body.ClientTimezone,
	}

	// Validated before the idempotency lookup, so an invalid body is never
	// answered with a replay. sendChatMessage validates again. An artifact
	// attachment the sender already sent passes here only, so a retry of
	// the send that bound it reaches the lookup (prevalidateChatSendInput).
	content, serr := s.prevalidateChatSendInput(ctx, user, target, in)
	if serr != nil {
		serr.write(w)
		return
	}

	// --- Idempotency check (#1055) ---
	// If the client supplied an idempotency key, check whether a message with
	// that key from this sender was already created recently. If so, return
	// the existing message ID (200 OK) instead of creating a duplicate. A
	// send with the key that is still running (a wake can take minutes)
	// answers 409 send_in_progress, so a client retrying after a dropped
	// connection waits for the outcome instead of sending twice.
	idempotencyRecorded := false
	if body.IdempotencyKey != "" {
		existingID, begin := s.chatIdempotency.Begin(user.ID(), body.IdempotencyKey)
		if begin == IdempotencyInFlight {
			writeError(w, http.StatusConflict, ErrCodeSendInProgress,
				"A send with this idempotency key is still in progress", nil)
			return
		}
		if begin == IdempotencyNew {
			// End the key if this send did not Record its outcome (an
			// error, or a panic during dispatch): a persisted message makes
			// it done, otherwise it is released so a retry may send.
			defer func() {
				if !idempotencyRecorded {
					s.chatIdempotency.Finish(user.ID(), body.IdempotencyKey)
				}
			}()
		}
		if begin == IdempotencyDone {
			// Idempotency hit: return the existing message ID with the
			// stored row's dispatch outcome. Not replayed: mentionResults
			// and attachment refs of the original response (the client
			// picks those up from history). The client may never have seen
			// the original 201 (a retry after a dropped connection), so it
			// must learn whether the message was delivered or failed. The
			// lookup is best-effort: without the row the response stays
			// minimal, signalling only "your message was already accepted."
			senderRef := "user:" + user.ID()
			if email := user.Email(); email != "" {
				senderRef = "user:" + email
			}
			resp := chatMessageResponse{
				ID:      existingID,
				Content: content,
				Sender:  senderRef,
			}
			if stored, err := s.store.GetMessage(ctx, existingID); err == nil && stored != nil {
				resp.DispatchState = stored.DispatchState
				if stored.DispatchFailureReason != nil {
					resp.DispatchFailureReason = *stored.DispatchFailureReason
					resp.DispatchFailureCode = dispatchFailureCodeFromReason(*stored.DispatchFailureReason)
				}
				if stored.ConversationID != "" && stored.ConversationSeq > 0 {
					resp.Cursor = string(eventfeed.EncodeCursor(stored.ConversationID, stored.ConversationSeq))
				}
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}

	// Agent-routed sends note the persisted message against the key while
	// it stays in flight (see chatSendOptions.OnPersisted).
	in.OnPersisted = func(messageID string) {
		s.chatIdempotency.MarkPersisted(user.ID(), body.IdempotencyKey, messageID)
	}
	in.BeforeWake = func(recipients int) {
		extendWriteDeadlineForWake(w, recipients)
	}

	resp, serr := s.sendChatMessage(ctx, user, key, in)
	if serr != nil {
		serr.write(w)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
	// Dispatch has ended and the row holds its final state: replays may
	// now answer with it.
	if body.IdempotencyKey != "" {
		s.chatIdempotency.Record(user.ID(), body.IdempotencyKey, resp.ID)
		idempotencyRecorded = true
	}
}

// stageChatAttachments makes legacy (AttachmentStore) attachments visible to
// agents, after the message is authorized and stored, and returns the entries
// for the message's legacy attachment list with, for each entry that is a path
// in a shared dir, that dir's name (StructuredMessage.AttachmentMounts).
//
// Artifact-backed attachments (ref.artifact == true) are skipped here: they
// reach each recipient exclusively via inbox delivery (~/.scion/inbox/<msg-id>/<name>),
// with no scratchpad copy (ptone/scion#9694). Sibling agents in project
// conversations fetch them via `scion conversation get-message --save-attachments`.
//
// Legacy AttachmentStore attachments are staged from the hub-private store
// into the project's scratchpad shared dir (resolveAttachmentStaging):
//   - On a shared backend (NFS) they are staged only when the whole project
//     reads the message (projectionAudienceIsProject); otherwise the hub-local
//     path is sent, which host-process agents can still read.
//   - On the local backend (workstation) they are staged for every send, since
//     staging is the only way a containerised agent reads a legacy attachment
//     (a known workstation limitation that ends when attachments are stored as
//     artifacts).
//
// key is the message's thread key.
func (s *Server) stageChatAttachments(ctx context.Context, key, projectID string, attachmentRefs []AttachmentRef) ([]string, map[string]string) {
	if len(attachmentRefs) == 0 {
		return nil, nil
	}
	s.mu.RLock()
	as := s.attachmentStore
	wcs := s.webChatStore
	s.mu.RUnlock()
	localAS, _ := as.(*LocalDiskAttachmentStore)
	var paths []string
	var mounts map[string]string
	addStaged := func(p string, staging *attachmentStaging) {
		paths = append(paths, p)
		if mounts == nil {
			mounts = make(map[string]string)
		}
		mounts[p] = staging.mount.Name
	}
	staging := s.resolveAttachmentStaging(ctx, projectID)
	projectAudience := -1 // unknown until an attachment asks
	wholeProject := func() bool {
		if projectAudience < 0 {
			projectAudience = 0
			if s.projectionAudienceIsProject(ctx, key, projectID) {
				projectAudience = 1
			}
		}
		return projectAudience == 1
	}
	for i := range attachmentRefs {
		ref := attachmentRefs[i]
		if ref.artifact {
			// Artifact-backed attachments are delivered exclusively into each
			// recipient's inbox (~/.scion/inbox/<msg-id>/<name>), regardless of
			// whether hub.attachment_artifacts is currently on or off.
			continue
		}
		if localAS == nil {
			continue
		}
		// A file lives under the project it was uploaded to, which is not
		// this message's project when it was uploaded from a DM — those
		// uploads carry no project at all.
		storedIn := projectID
		if wcs != nil {
			if meta, err := wcs.GetAttachment(ctx, ref.ID); err == nil && meta != nil {
				storedIn = meta.ProjectID
			}
		}
		hostPath := localAS.FilePath(storedIn, ref.ID, ref.Name)
		// On a shared backend (NFS) every agent of the project reads the
		// scratchpad, so a legacy attachment is copied there only when the
		// whole project reads the message, as for artifact attachments;
		// otherwise it is left out as it was before shared backends were
		// staged at all. On the local backend (the workstation) the copy is
		// the recipient's only way to read the file, so it is staged for
		// every send: the documented workstation limitation.
		if staging != nil && staging.resolved.Backend != projectfs.BackendLocal && !wholeProject() {
			paths = append(paths, hostPath)
			continue
		}
		if staging != nil {
			staged, err := staging.stageFrom(func() (io.ReadCloser, error) {
				rc, _, err := localAS.Get(ctx, storedIn, ref.ID)
				return rc, err
			}, ref.ID, ref.Name)
			if err == nil {
				addStaged(staged, staging)
				continue
			}
			s.messageLog.Error("Failed to stage attachment for agent",
				"attachment", ref.ID, "error", err)
		}
		paths = append(paths, hostPath)
	}
	return paths, mounts
}

// resolveReplyTarget resolves the reply-to agent override (nc-reply-recipient)
// for handleConversationSend. When replying to a message, the primary
// recipient should be the original sender agent, not the thread default. The
// sender is resolved here from the replied-to message itself (looked up
// server-side by ID) rather than trusted from client-supplied routing data:
// this is authoritative, tamper-resistant, and consistent across clients. A
// leading @mention in the reply body still overrides this, in
// resolveRoutingAgents.
//
// ok reports whether the override applies: when true, the caller should
// replace its defaultAgent/unresolvedDefaultAgent with agent/unresolved
// (either may be nil). When false, replyToID didn't resolve to an in-scope
// agent override and the caller's existing defaultAgent/unresolvedDefaultAgent
// (topic default, DM default, etc.) should be left untouched.
func (s *Server) resolveReplyTarget(ctx context.Context, key, projectID, replyToID string) (agent, unresolved *store.Agent, ok bool) {
	if replyToID == "" {
		return nil, nil, false
	}
	refMsgs, err := s.store.GetMessagesByIDs(ctx, []string{replyToID})
	if err != nil {
		return nil, nil, false
	}
	refMsg := refMsgs[replyToID]
	if refMsg == nil || isReactionRowType(refMsg.Type) {
		return nil, nil, false
	}
	// Authorization: the replied-to message must belong to this same
	// conversation. A mismatched conversation means the reply-to reference
	// doesn't apply here — ignore it rather than route based on a message
	// from another conversation.
	agentSlug, isAgentSender := strings.CutPrefix(refMsg.Sender, "agent:")
	if !isAgentSender || refMsg.ConversationID == "" {
		return nil, nil, false
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	convID, convErr := s.conversationIDForKey(ctx, wcs, key)
	if convErr != nil || convID == "" || refMsg.ConversationID != convID {
		return nil, nil, false
	}
	if refMsg.SenderID == "" {
		// An agent-prefixed sender with an empty SenderID (legacy or
		// bridged rows) has no agent record to resolve. This is deliberate:
		// there is nothing authoritative to look up, so the override does
		// not apply and the thread default is used instead.
		return nil, nil, false
	}
	replyAgent, aerr := s.store.GetAgent(ctx, refMsg.SenderID)
	switch {
	case aerr == nil && replyAgent != nil && replyAgent.DeletedAt.IsZero():
		if projectID == "" || replyAgent.ProjectID != projectID {
			// Foreign-project sender (DEF-31): a reply must not route to an
			// agent outside this conversation's project. Mirror
			// foreignProjectDefault above — ignore the override and fall
			// through to the thread default rather than reporting
			// unreachable. An empty projectID (e.g. a user-user DM) can never
			// legitimately own an agent, so it must also fail closed here
			// rather than skip the check (review round 2, R1).
			return nil, nil, false
		}
		return replyAgent, nil, true
	case aerr == nil && replyAgent != nil:
		// The original sender has been soft-deleted since sending.
		if projectID == "" || replyAgent.ProjectID != projectID {
			// Same DEF-31 scoping applies to the soft-deleted branch: a
			// foreign-project sender is not reported unreachable either —
			// fall through to the thread default instead. Same empty-
			// projectID reasoning as the live branch above.
			return nil, nil, false
		}
		// Report unreachable rather than falling back to the thread default.
		return nil, replyAgent, true
	case errors.Is(aerr, store.ErrNotFound):
		// The agent record is gone entirely (not just soft-deleted):
		// unreachable, best-effort identity. The agent's original project is
		// unknown since the record no longer exists, so there is nothing to
		// scope here.
		return nil, &store.Agent{ID: refMsg.SenderID, Slug: agentSlug}, true
	default:
		// A transient lookup error leaves defaultAgent/unresolvedDefaultAgent
		// untouched, matching the topic-default resolution's handling of the
		// same case above.
		return nil, nil, false
	}
}

// Machine-readable dispatchFailureCode values for chatMessageResponse.
const (
	// dispatchFailureCodeAgentUnreachable is returned when the primary agent
	// was skipped by the phase/deleted gate in sendAgentRouted or by the
	// unresolved-default-agent path in handleConversationSend.
	dispatchFailureCodeAgentUnreachable = "agent_unreachable"
	// dispatchFailureCodeDispatchError is returned when dispatch was attempted
	// (the agent looked reachable) but dispatchWithBrokerRetry returned an
	// error synchronously.
	dispatchFailureCodeDispatchError = "dispatch_error"
	// dispatchFailureCodeDeliveryUnconfirmed is derived when a pending message
	// row expired past stuckMessageExpireTTL (store.MessageExpiredStuckPendingReason,
	// ptone/scion#7405): delivery may already have occurred (AC-3 or an
	// interrupted dispatch), so UI surfaces must show "Delivery unconfirmed"
	// rather than "Failed".
	dispatchFailureCodeDeliveryUnconfirmed = "delivery_unconfirmed"
)

// dispatchFailureCodeFromReason derives a machine-readable dispatchFailureCode
// from a persisted DispatchFailureReason string, for event payloads where the
// row (and thus store.Message, which has no dedicated code column) is the
// only thing available (nc-delivery-unreachable review R2, events.go
// PublishUserMessage). Mirrors the frontend's own history-row fallback in
// chat-message.ts renderDeliveryState: a reason with the "Agent unreachable"
// prefix implies the agent_unreachable code, and
// store.MessageExpiredStuckPendingReason implies delivery_unconfirmed
// (ptone/scion#7405). Anything else is left empty —
// in particular the synchronous dispatch_error branch's raw dispatch-error
// text, which does not follow this prefix and is out of scope here (its SSE
// publish happens before that reason is even set; see the FYI note in the
// nc-delivery-unreachable review).
func dispatchFailureCodeFromReason(reason string) string {
	if strings.HasPrefix(reason, "Agent unreachable") {
		return dispatchFailureCodeAgentUnreachable
	}
	if reason == store.MessageExpiredStuckPendingReason {
		return dispatchFailureCodeDeliveryUnconfirmed
	}
	return ""
}

// unreachablePhases are agent lifecycle phases where chat v2 treats the
// primary recipient as unreachable rather than dispatching and letting the
// runtime broker buffer the message indefinitely (nc-delivery-unreachable).
// Phases not in this set and not state.PhaseRunning (created, provisioning,
// cloning, starting) are still forward-progressing: a buffered message lands
// once the agent comes up, so today's dispatch-normally behaviour is kept for
// them. Modeled on the phase check in dispatchRoutedRecipient
// (handlers_broker_inbound_routed.go), which additionally rejects the
// not-yet-running phases — chat v2 deliberately does not.
var unreachablePhases = map[string]bool{
	string(state.PhaseSuspended): true,
	string(state.PhaseStopping):  true,
	string(state.PhaseStopped):   true,
	string(state.PhaseError):     true,
	string(state.PhaseHalted):    true,
}

// agentGoneReason is the failure reason recorded when an agent no longer
// resolves to a live agent on paths that do not distinguish deletion (such as
// decision answers).
const agentGoneReason = "Agent unreachable"

// agentDeletedReason is the failure reason recorded in chat v2 when the target
// agent has been deleted (soft-deleted or missing from the store).
const agentDeletedReason = "Agent unreachable (deleted)"

// agentUnreachableReason returns the failure reason for an unreachable
// primary given the suffix from isAgentUnreachable.
func agentUnreachableReason(suffix string) string {
	if suffix == "" {
		return agentGoneReason
	}
	return fmt.Sprintf("Agent unreachable (%s)", suffix)
}

// isAgentUnreachable reports whether agent is unreachable for chat v2 primary
// dispatch: soft-deleted, or in a phase whose container cannot accept a
// buffered message (suspended, stopping, stopped, error). The returned string
// is a short reason suffix for agentUnreachableReason: "deleted" for a
// soft-deleted agent, the phase name for an unreachable phase, or empty when
// reachable.
func isAgentUnreachable(agent *store.Agent) (bool, string) {
	if agent == nil {
		return false, ""
	}
	if !agent.DeletedAt.IsZero() {
		return true, "deleted"
	}
	if unreachablePhases[agent.Phase] {
		return true, agent.Phase
	}
	return false, ""
}

func (s *Server) isAgentUnreachable(agent *store.Agent) (bool, string) {
	if unreachable, why := isAgentUnreachable(agent); unreachable {
		return true, why
	}
	if s.isHubAutoSuspending(agent) {
		return true, string(state.PhaseSuspended)
	}
	return false, ""
}

// chatSendInterruptedReason is the failure reason recorded on a chat v2 row
// whose send panicked before its primary dispatch settled.
const chatSendInterruptedReason = "Send interrupted before delivery was confirmed"

// chatSendOptions carries the per-send flags of a chat v2 agent-routed send.
type chatSendOptions struct {
	// Interrupt interrupts each running agent recipient before delivery.
	Interrupt bool
	// Wake resumes a suspended primary before delivery through the shared
	// wake helper (wakeAgentForDM), which waits for the agent to be ready,
	// so the message is its first input. It applies only to a suspended
	// primary: other phases keep the ordinary phase gate. It is refused
	// with 403 when the caller lacks the lifecycle permission the start
	// route requires, and a failed wake persists nothing.
	Wake bool
	// DetachWake detaches a wake send from caller cancellation with
	// context.WithoutCancel, bounded by chatWakeSendBudget, so a dropped
	// HTTP client does not abort an in-progress wake. Server-driven callers
	// (scheduled sends) leave it false so their own deadline and shutdown
	// abort stay attached.
	DetachWake bool
	// OfferWake makes a suspended primary that the caller may wake answer
	// 409 agent_not_running with details canWake=true, persisting nothing,
	// instead of a failed "Agent unreachable (suspended)" row. The client
	// then asks the user and resends with Wake. Without the permission the
	// failed row is kept, so the user sees the ordinary non-wake error.
	OfferWake bool
	// IdempotencyKey is the client-supplied send key used to correlate
	// transient auto-resume progress SSE events (user.<id>.send-progress)
	// to the sender's optimistic message bubble. Empty for non-interactive callers.
	IdempotencyKey string
	// PrimaryVia records how the primary agent was selected for
	// webchat_message_recipient ("direct", "default-agent", or "primary").
	PrimaryVia string
	// ClientTimezone is an optional client-detected IANA time zone name used
	// when the sender has no pinned profile time zone (ptone/scion#10366).
	ClientTimezone string
	// OnPersisted, when set, is called with the message ID right after the
	// row is stored and before any dispatch. The caller notes the message
	// against its idempotency key while keeping the key in flight (the
	// row's dispatch state is not final yet), so a panic or dropped
	// request mid-dispatch cannot release the key and let a retry send a
	// duplicate.
	OnPersisted func(messageID string)
	// BeforeWake, when set, is called right before the wake with the
	// number of agent recipients. The HTTP handler uses it to extend the
	// connection's write deadline past the server-wide WriteTimeout.
	BeforeWake func(recipients int)
	// HumanMentionNames, when HumanMentionsResolved is true, supplies the
	// prose @mention names (including wrapped mentions) not matching any
	// project agent for recording human mention dots.
	HumanMentionNames     []string
	HumanMentionsResolved bool
	// HumanMembers, when non-nil, supplies the human participants in scope
	// (project members plus conversation participants) for mention translation
	// and recording, avoiding a narrower project-only lookup.
	HumanMembers []chatMemberEntry
}

const (
	// chatWakeResumeBudget bounds a chat v2 wake (resume dispatch plus the
	// up-to-30s readiness wait in wakeAgentForDM).
	chatWakeResumeBudget = 90 * time.Second
	// chatWakeDeliveryBudget is the per-recipient dispatch bound in
	// sendAgentRouted: the primary and each @mention secondary get their
	// own 30s dispatch timeout, one after another.
	chatWakeDeliveryBudget = 30 * time.Second
	// chatWakeWriteSlack covers persistence and the response write.
	chatWakeWriteSlack = 30 * time.Second
)

// chatWakeWriteBudget is the write deadline a wake request routed to
// recipients agents (primary plus mentions) gets: it ends only after the
// resume budget and every recipient's delivery budget have run out.
func chatWakeWriteBudget(recipients int) time.Duration {
	if recipients < 1 {
		recipients = 1
	}
	return chatWakeResumeBudget + time.Duration(recipients)*chatWakeDeliveryBudget + chatWakeWriteSlack
}

// chatWakeSendBudget is the overall deadline of a wake send once it is
// detached from the request: the wake, persistence, every dispatch and
// the store and event calls in between. It matches the write deadline,
// so the send ends no later than the connection can still answer.
// A variable so tests can shorten it.
var chatWakeSendBudget = chatWakeWriteBudget

// extendWriteDeadlineForWake moves the connection's write deadline past
// the server-wide WriteTimeout to chatWakeWriteBudget(recipients) from
// now. A ResponseWriter without deadline support is logged and ignored.
func extendWriteDeadlineForWake(w http.ResponseWriter, recipients int) {
	deadline := time.Now().Add(chatWakeWriteBudget(recipients))
	if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
		slog.Debug("chat wake: SetWriteDeadline not applied", "error", err)
	}
}

// suspendedPrimaryWakeable reports whether a chat v2 send may wake agent:
// it is suspended, not deleted, not mid-reincarnation, runs on a runtime
// with suspend/resume and has a broker, and the caller holds the lifecycle
// permission the start route requires.
func (s *Server) suspendedPrimaryWakeable(ctx context.Context, user UserIdentity, agent *store.Agent) bool {
	if agent == nil || !agent.DeletedAt.IsZero() || reincarnationInFlight(agent) {
		return false
	}
	if state.Phase(agent.Phase) != state.PhaseSuspended {
		return false
	}
	if isManagedAgentRuntime(agent.Runtime) || agent.RuntimeBrokerID == "" {
		return false
	}
	// A held agent is not offered a wake (ptone/scion#3433).
	if held, err := s.agentHeld(ctx, agent.ID); err != nil || held {
		return false
	}
	return s.agentLifecycleAllowed(ctx, user, agent)
}

// isWakeRefusal reports whether a wakeAgentForDM error is a policy or standing
// refusal (no permission, or a held agent / held ancestor / standing refusal
// from startGate) rather than an operational wake failure.
func isWakeRefusal(wakeErr *AgentDMError) bool {
	if wakeErr == nil {
		return false
	}
	return wakeErr.HTTPStatus == http.StatusForbidden || wakeErr.StandingRefused
}

// sendAgentRouted sends a message through the existing agent dispatch path.
// It returns the response body of the persisted message, or the error
// the send handler answers with.
func (s *Server) sendAgentRouted(ctx context.Context, key, projectID string, user UserIdentity,
	content, senderLabel string, agents []*store.Agent, mentionNames []string, mentionResults []messages.MentionResult,
	attachmentRefs []AttachmentRef, now time.Time, replyToID string, clientMetadata map[string]string, opts chatSendOptions) (*chatMessageResponse, *chatSendError) {
	interrupt := opts.Interrupt

	if len(agents) == 0 {
		return nil, newChatSendError(http.StatusInternalServerError, "INTERNAL", "no agent to route to", nil)
	}

	// Skip shell execution containers silently when other routed agents exist;
	// only refuse when every routed agent is a shell container (ptone/scion#8812 §3.4 S5).
	originalPrimaryIsShell := isShellAgent(agents[0])
	nonShell := make([]*store.Agent, 0, len(agents))
	for _, a := range agents {
		if !isShellAgent(a) {
			nonShell = append(nonShell, a)
		}
	}
	if len(nonShell) == 0 {
		dmErr := shellAgentNotMessageableError(agents[0])
		return nil, newChatSendError(dmErr.HTTPStatus, dmErr.Code, dmErr.Message, nil)
	}
	agents = nonShell
	primaryAgent := agents[0]

	// The primary agent (agents[0]) normally gets TypeInstruction (or TypeReply).
	// Secondaries (agents[1:]) get TypeMention via the fan-out path. If the
	// original primary was a dropped shell execution container, keep
	// TypeMention so dropping the shell recipient does not change the remaining
	// agents' message type.
	msgType := messages.TypeInstruction
	if originalPrimaryIsShell {
		msgType = messages.TypeMention
	} else if replyToID != "" {
		msgType = messages.TypeReply
	}

	// Translate human @firstname-lastname mentions to @email for agents.
	// The original content is preserved for storage and human-facing display;
	// agentContent is what the dispatched agent sees.
	// The member list is also reused below to record human @mentions.
	agentContent := content
	var humanMembers []chatMemberEntry
	if opts.HumanMembers != nil {
		humanMembers = opts.HumanMembers
	} else if projectID != "" {
		humanMembers = s.resolveProjectHumanMembers(ctx, projectID)
	}
	var projectAgentSlugs []string
	var projectAgentSlugsLoaded bool
	resolveAgentSlugs := func() []string {
		if !projectAgentSlugsLoaded {
			projectAgentSlugsLoaded = true
			projectAgentSlugs = s.resolveProjectAgentSlugs(ctx, projectID)
		}
		return projectAgentSlugs
	}
	if len(humanMembers) > 0 && strings.Contains(content, "@") {
		agentContent = translateMentionsOutboundWithAgents(content, humanMembers, resolveAgentSlugs())
	}

	// Build the structured message for the primary agent.
	msg := &messages.StructuredMessage{
		Version:     messages.Version,
		Timestamp:   now.UTC().Format(time.RFC3339),
		Sender:      "user:" + senderLabel,
		SenderID:    user.ID(),
		Recipient:   "agent:" + primaryAgent.Slug,
		RecipientID: primaryAgent.ID,
		Msg:         agentContent,
		Type:        msgType,
		Channel:     "web",
	}

	// The primary is NOT a mention recipient — it should not carry mention
	// metadata. Fan-out messages get their own metadata via messages.NewMention.

	// Merge client-supplied metadata (e.g. RE_msg_starting for replies).
	// Only allowlisted keys are accepted to prevent arbitrary metadata injection.
	if len(clientMetadata) > 0 {
		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string)
		}
		for k, v := range clientMetadata {
			if allowedClientMetadataKeys[k] {
				msg.Metadata[k] = v
			}
		}
	}

	// W7: Add attachment metadata and file paths for agent dispatch.
	if len(attachmentRefs) > 0 {
		// Embed attachment metadata in StructuredMessage.Metadata for SSE consumers.
		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string)
		}
		refsJSON, _ := json.Marshal(attachmentRefs)
		msg.Metadata[attachmentsMetadataKey] = string(refsJSON)
		// The files themselves are staged for the agent only once the
		// message is authorized and stored (stageChatAttachments below).
	}

	// Phase 3 msg-authz: Check message authorization on the primary agent.
	// Replaces the ActionAttach check — chat v2 is purely messaging, not PTY/attach.
	// Authorization runs BEFORE validation (B-2): authorizeAgentMessage depends
	// only on user and primaryAgent (both resolved above). An unauthorized user
	// must receive the enriched 403 with {reason, senderMode, recipientMode}
	// (#1382), not a 400 from the validator.
	allowed, reason, _ := s.authorizeAgentMessage(ctx, user, primaryAgent, false)
	if !allowed {
		slog.Warn("chat v2 message authorization denied",
			"user", user.ID(),
			"target_agent", primaryAgent.ID,
			"reason", reason,
		)
		return nil, chatSendMessageDenied(reason, primaryAgent)
	}

	// #2257 P2 (design auto-offload-large-dm §4.2 item 1): strip hub-reserved
	// offload metadata keys before validation, render and dispatch. Defence in depth —
	// allowedClientMetadataKeys above already excludes body_* — so this
	// covers any future site that copies richer client metadata through.
	//
	// admitMessageArtifacts performs that strip, then re-adds only the
	// artifact references the user can read under their own request
	// credential (ptone/scion#3222). It runs after authorization, so a
	// denied send does no artifact lookups.
	var artifactRefs []artifacts.MessageRef
	var artifactWarning string
	msg.Metadata, artifactRefs, artifactWarning = s.admitMessageArtifacts(ctx, msg.Metadata, directAgentRecipient(primaryAgent, ""))
	msg.ArtifactRefsAdmitted = len(artifactRefs) > 0
	// The sender's time zone (pinned profile zone or validated client zone)
	// travels with the message.
	msg.Metadata = s.stampSenderTimezone(ctx, msg.Metadata, msg.Sender, msg.SenderID, opts.ClientTimezone)

	// Phase gate (nc-delivery-unreachable): a primary that is soft-deleted or
	// in a lifecycle phase where the container cannot accept a buffered
	// message (suspended, stopping, stopped, error) is unreachable. Persist
	// the row as failed and skip dispatch instead of letting the runtime
	// broker buffer it and answer 200 regardless of whether the container is
	// up. Not-yet-running phases (created, provisioning, cloning, starting)
	// are unaffected: dispatch proceeds normally because buffered messages
	// land once the agent comes up. Modeled on the phase check in
	// dispatchRoutedRecipient (handlers_broker_inbound_routed.go).
	primaryUnreachable, primaryUnreachableReason := s.isAgentUnreachable(primaryAgent)
	// A held primary (ptone/scion#3433) is unreachable whatever its phase:
	// the row is kept, never dispatched. A lookup fault is treated the same.
	if !primaryUnreachable && primaryAgent != nil {
		if held, holdErr := s.agentHeld(ctx, primaryAgent.ID); holdErr != nil || held {
			primaryUnreachable, primaryUnreachableReason = true, string(state.PhaseSuspended)
		}
	}
	var dispatchFailureCode string

	// Migration gate (design agent-reincarnate §3.7, R3 p2a-r1 review):
	// `isAgentUnreachable` only covers suspended/stopping/stopped/error, so
	// a primary mid-`scion reincarnate` during `pending` (phase still
	// "running") or `provisioning`/`starting` (neither phase is in
	// unreachablePhases) fell through and dispatched normally into a
	// stopped or not-yet-existing container. Checked ahead of
	// primaryUnreachable so a migrating agent whose phase happens to be
	// "stopping" is deferred, not marked failed.
	primaryReincarnating := reincarnationInFlight(primaryAgent)

	// F2b (design doc §3.3): agents actually dispatched into a group
	// conversation become participants (a listing index, not an ACL —
	// project membership already gates reads per §3.2). Review round 1
	// finding #5: the rule at all three F2b sites is "participant =
	// dispatched successfully" — an agent is appended below only after its
	// own conversation-resolution continue point and only when its dispatch
	// attempt did not return an error. A nil dispatcher is a no-op here
	// (not a failure — same as everywhere else in this function), so it
	// still counts as dispatched.
	var dispatchedAgents []*store.Agent

	// Validate through the messaging choke point (AC-8).
	// Runs after authorization so unauthorized users see 403, not 400.
	if err := messaging.ValidateStructured(chatSendValidationEnvelope(msg, attachmentRefs)); err != nil {
		return nil, chatSendValidationError(err.Error())
	}

	// Wake admission (suspended primary): after authorization and
	// validation, so a denied or invalid send can neither be offered a
	// wake nor resume an agent. The wake itself runs later, right before
	// persistence (see wakePrimary below).
	//
	// A primary the hub suspended (shouldAutoWake, ptone/scion#7826) is
	// woken without a wake request and without the lifecycle permission:
	// the send authorization suffices. A held primary is never woken; it
	// keeps the unreachable handling above.
	wakePrimary := false
	autoWakePrimary := !primaryReincarnating && primaryAgent.DeletedAt.IsZero() &&
		s.shouldQueueAutoWake(primaryAgent) && !s.agentHeldOrUnknown(ctx, primaryAgent.ID)
	if !primaryReincarnating && (state.Phase(primaryAgent.Phase) == state.PhaseSuspended || s.isHubAutoSuspending(primaryAgent) || autoWakePrimary) &&
		primaryAgent.DeletedAt.IsZero() && (opts.Wake || opts.OfferWake || autoWakePrimary) {
		switch {
		case autoWakePrimary:
			wakePrimary = true
		case opts.Wake && !s.agentLifecycleAllowed(ctx, user, primaryAgent):
			serr := newChatSendError(http.StatusForbidden, ErrCodeForbidden,
				"You do not have permission to wake this agent", map[string]interface{}{
					"agentId":   primaryAgent.ID,
					"agentSlug": primaryAgent.Slug,
					"phase":     primaryAgent.Phase,
				})
			serr.wakeFailure = wakeFailureRefused
			return nil, serr
		case opts.Wake:
			wakePrimary = true
		case s.suspendedPrimaryWakeable(ctx, user, primaryAgent):
			return nil, newChatSendError(http.StatusConflict, ErrCodeAgentNotRunning,
				fmt.Sprintf("Agent %q is suspended", primaryAgent.Slug), map[string]interface{}{
					"agentId":   primaryAgent.ID,
					"agentSlug": primaryAgent.Slug,
					"phase":     primaryAgent.Phase,
					"canWake":   true,
				})
		}
	}

	// Queue for suspended primary when not waking and not offering wake
	// (ptone/scion#8363). When opts.OfferWake is set and the caller can wake,
	// the branch above already returned 409 canWake=true.
	primaryHoldSuspended := !primaryReincarnating && !wakePrimary && primaryUnreachable &&
		s.canQueueForSuspendedAgent(ctx, primaryAgent)
	if primaryHoldSuspended {
		primaryUnreachable = false
	}

	// Persist the message (translating any @<email> matching a human member of
	// the project into @<display-slug> for human-facing display while keeping
	// agentContent untouched for agent dispatch — ptone/scion#8133).
	displayContent := content
	if len(humanMembers) > 0 && strings.Contains(content, "@") {
		displayContent = translateMentionsInboundWithAgents(content, humanMembers, resolveAgentSlugs(), s.mentionOptions())
	}
	storeMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     projectID,
		Sender:        msg.Sender,
		SenderID:      msg.SenderID,
		Recipient:     msg.Recipient,
		RecipientID:   msg.RecipientID,
		Msg:           displayContent,
		Type:          msgType,
		AgentID:       primaryAgent.ID,
		Channel:       "web",
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now,
	}
	if primaryReincarnating {
		// Not a failure: the message is saved for catch-up, not dropped.
		storeMsg.DispatchState = store.MessageDispatchDeferred
	} else if primaryUnreachable {
		unreachableReason := agentUnreachableReason(primaryUnreachableReason)
		storeMsg.DispatchState = store.MessageDispatchFailed
		storeMsg.DispatchFailureReason = &unreachableReason
		dispatchFailureCode = dispatchFailureCodeAgentUnreachable
	}
	prePersistErr := func(serr *chatSendError) *chatSendError {
		serr.notPersisted = wakePrimary
		return serr
	}

	// B15 dual-write: resolve-or-create conversation for web chat user→agent messages.
	// chatV2ConvResult is declared outside the block so Phase 9b(ii)
	// rendering can read it after persistence.
	var chatV2ConvResult *messaging.ConversationResult
	{
		var convResult *messaging.ConversationResult
		if key != "" {
			var threadOpts []messaging.ThreadConversationOption
			s.mu.RLock()
			wcs := s.webChatStore
			s.mu.RUnlock()
			if wcs != nil {
				threadOpts = append(threadOpts, messaging.WithTopicLookup(wcs))
			}
			// A25.6 F1/F3: key may be a dm: route (chat v2's 1:1 DM URLs,
			// report-7-gteam-2a case (e)); register both principals so the
			// conversation is discoverable via `conversation list`.
			threadOpts = append(threadOpts, messaging.WithThreadParticipants(s.store))
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateThreadConversation(ctx, s.store, s.messageLog, key, projectID, threadOpts...)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc("chat_v2.agent_routed.thread")
				s.messageLog.Error("conversation resolution failed", "error", convErr)
				return nil, prePersistErr(newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil))
			}
		} else if user.ID() != "" && primaryAgent.ID != "" {
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, "user", user.ID(), "agent", primaryAgent.ID)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc("chat_v2.agent_routed.dm")
				s.messageLog.Error("conversation resolution failed", "error", convErr)
				return nil, prePersistErr(newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil))
			}
		}
		if convResult == nil || convResult.ConversationID == "" {
			messaging.WriteDenialMetrics.Inc("chat_v2.agent_routed.unresolved")
			s.messageLog.Error("conversation resolution returned empty result, refusing message persist",
				"key", key, "project_id", projectID)
			return nil, prePersistErr(newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil))
		}
		storeMsg.ConversationID = convResult.ConversationID
		if err := messaging.ValidateAttributed(storeMsg.ConversationID); err != nil {
			messaging.WriteDenialMetrics.Inc("chat_v2.agent_routed.validate")
			return nil, prePersistErr(newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, err.Error(), nil))
		}
		chatV2ConvResult = convResult
	}
	// emitSendProgress publishes a transient sender-only auto-resume progress
	// event (ptone/scion#9015) on user.<senderID>.send-progress.
	emitSendProgress := func(stage string) {
		if opts.IdempotencyKey == "" || user == nil || user.ID() == "" {
			return
		}
		s.events.PublishChatSendProgress(ctx, user.ID(), ChatSendProgressEvent{
			ConversationKey: key,
			IdempotencyKey:  opts.IdempotencyKey,
			Stage:           stage,
		})
	}

	// Wake: after conversation resolution, so a resolution failure cannot
	// leave the agent awake with no message, and before persistence, so a
	// failed wake leaves no row behind and the client keeps the draft.
	var primaryWakeStillInitializing bool
	if wakePrimary {
		// A wake request outlives the server-wide WriteTimeout: give it
		// one bounded budget covering the resume, readiness and delivery,
		// so the client always receives the outcome instead of a dropped
		// connection after the message was in fact delivered.
		if opts.BeforeWake != nil {
			opts.BeforeWake(len(agents))
		}
		// For HTTP requests (opts.DetachWake), detach from client
		// cancellation: a dropped connection must not abort a wake in
		// progress, nor the persist and dispatch after it. The send then
		// runs to its end with its idempotency key in flight (a retry is
		// told send_in_progress), so the client's retry finds the finished
		// outcome. The detached context carries one overall deadline
		// (chatWakeSendBudget), so a stalled store or event call ends the
		// send instead of keeping the key in flight forever. Server-driven
		// callers (scheduled sends) keep their own context so shutdown
		// aborts and their delivery budget remain attached.
		if opts.DetachWake {
			var cancelSend context.CancelFunc
			ctx, cancelSend = context.WithTimeout(context.WithoutCancel(ctx), chatWakeSendBudget(len(agents)))
			defer cancelSend()
		}
		wakeCtx, cancelWake := context.WithTimeout(ctx, chatWakeResumeBudget)
		wakeCtx = withWakeResumeCause(wakeCtx, WakeResumeCause{Sender: wakeSenderLabel(user)})
		endWakeDelivery := s.beginWakeDelivery(primaryAgent.ID)
		defer endWakeDelivery()
		// wakeAgentForDM reports managed runtimes, a missing broker, the
		// start gate and readiness failures as typed errors.
		var wakeRes *WakeResult
		var wakeErr *AgentDMError
		if autoWakePrimary {
			emitSendProgress(ChatSendProgressResuming)
			// A hub-suspended primary whose wake another start already
			// holds is waited for and delivered to (wakeOrAwaitStart);
			// a wait that ends without a ready agent answers as a
			// deferred wake does below.
			var awaitErr error
			primaryWakeStillInitializing, wakeErr, awaitErr = s.wakeOrAwaitStart(wakeCtx, primaryAgent)
			if wakeErr == nil && awaitErr != nil {
				wakeRes = &WakeResult{Outcome: WakeDeferred}
			}
		} else {
			wakeRes, wakeErr = s.wakeAgentForDMAuthorized(wakeCtx, primaryAgent, s.explicitWakeAuthorize(wakeCtx, user))
			if wakeErr == nil && wakeRes != nil && wakeRes.StillInitializing {
				primaryWakeStillInitializing = true
			}
		}
		cancelWake()
		if wakeErr != nil {
			serr := chatSendFromAgentDMError(wakeErr)
			if isWakeRefusal(wakeErr) {
				serr.wakeFailure = wakeFailureRefused
			} else {
				serr.wakeFailure = wakeFailureFailed
			}
			return nil, serr
		}
		if wakeRes != nil && wakeRes.Outcome == WakeDeferred {
			return nil, &chatSendError{
				Status:      http.StatusServiceUnavailable,
				Code:        ErrCodeUnavailable,
				Message:     fmt.Sprintf("Failed to wake agent: %s; retry shortly", s.deferredReason(primaryAgent)),
				RetryAfter:  5 * time.Second,
				wakeFailure: wakeFailureFailed,
			}
		}
		// wakeAgentForDM moved the agent to running in place: the row is
		// no longer born failed.
		primaryUnreachable, _ = s.isAgentUnreachable(primaryAgent)
		if !primaryUnreachable {
			storeMsg.DispatchState = store.MessageDispatchDispatched
			storeMsg.DispatchFailureReason = nil
			dispatchFailureCode = ""
			if autoWakePrimary {
				emitSendProgress(ChatSendProgressSending)
			}
		}
		// The wake took a while: date the message (and everything sent
		// after it, mentions included) at delivery, not at request time.
		now = time.Now().UTC()
		storeMsg.CreatedAt = now
		msg.Timestamp = now.UTC().Format(time.RFC3339)
	}
	if s.ShuttingDown() {
		serr := newChatSendError(http.StatusServiceUnavailable, ErrCodeUnavailable, "the server is shutting down; retry shortly", nil)
		serr.RetryAfter = shutdownRetryAfterSeconds * time.Second
		serr.notPersisted = true
		return nil, serr
	}
	storeMsg.ChatV2Origin = true
	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		s.messageLog.Error("Failed to persist agent-routed message", "error", err)
		return nil, prePersistErr(newChatSendError(http.StatusInternalServerError, "INTERNAL", "failed to persist message", nil))
	}
	primaryVia := opts.PrimaryVia
	if primaryVia == "" {
		if strings.HasPrefix(key, "dm:") {
			primaryVia = "direct"
		} else {
			primaryVia = "primary"
		}
	}
	s.recordMessageRecipient(ctx, storeMsg.ID, primaryAgent.ID, primaryVia)
	if opts.OnPersisted != nil {
		opts.OnPersisted(storeMsg.ID)
	}
	recordedRefs := s.recordMessageArtifacts(ctx, storeMsg.ID, artifactRefs)
	if projectID != "" && storeMsg.ConversationID != "" {
		mentionAgentIDs := make([]string, 0, len(agents))
		for _, ag := range agents {
			if ag != nil {
				mentionAgentIDs = append(mentionAgentIDs, ag.ID)
			}
		}
		var dmRecipientAgent *store.Agent
		if strings.HasPrefix(key, "dm:") {
			dmRecipientAgent = primaryAgent
		}
		s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID:       projectID,
			ConversationID:  storeMsg.ConversationID,
			MessageID:       storeMsg.ID,
			CreatedAt:       storeMsg.CreatedAt,
			MessageType:     storeMsg.Type,
			Body:            storeMsg.Msg, // [D2]: persisted Msg
			AttachmentCount: len(attachmentRefs),
			ArtifactCount:   len(recordedRefs),
			SenderKind:      "user",
			SenderID:        user.ID(),
			SenderSlug:      user.Email(),
			SenderName:      user.DisplayName(),
			SenderProjectID: projectID,
			RecipientKind:   "agent",
			RecipientID:     primaryAgent.ID,
			RecipientAgent:  dmRecipientAgent,
			DeliverySurface: "web_chat",
			DeliveryVia:     "explicit",
			MentionAgentIDs: mentionAgentIDs,
		})
	}

	// Attachments stored as artifacts move to the message's scope now that
	// it is stored; one that cannot be bound is left out of the message and
	// reported back to the sender in attachmentWarnings (ptone/scion#6766).
	var attachmentWarnings []AttachmentWarning
	attachmentRefs, attachmentWarnings = s.bindChatAttachments(ctx, artifacts.PrincipalKindUser, user.ID(), storeMsg.ID, s.bindProject(ctx, storeMsg, attachmentRefs), attachmentRefs)
	// Legacy AttachmentStore files are staged into the project's scratchpad
	// only now: every check that can refuse the send (authorization, validation,
	// wake, conversation resolution, persistence) has passed. Artifact-backed
	// attachments are skipped by stageChatAttachments and delivered only into
	// each recipient's inbox.
	stagedPaths, stagedMounts := s.stageChatAttachments(ctx, key, projectID, attachmentRefs)
	msg.Attachments = append(msg.Attachments, stagedPaths...)
	msg.AttachmentMounts = stagedMounts
	// Artifact-backed attachments are delivered into the agent's home
	// (~/.scion/inbox/<msg-id>/<name>, ptone/scion#4596).
	msg.AttachmentDeliveries = attachmentDeliveries(storeMsg.ID, attachmentRefs)

	// The row was stored with the optimistic "dispatched" state, which the
	// primary dispatch below confirms or replaces. If the function exits
	// before that settles (a panic or an early return), mark the row
	// failed, since the message may not have been delivered: otherwise the
	// row, and an idempotent replay of it, would claim a delivery that may
	// never have happened. This runs before the caller's deferred Finish
	// makes the idempotency key done. A row the gates already settled
	// (failed or deferred) keeps its state.
	primarySettled := false
	pendingPublished := false
	var settleMemberFanout func(*store.Message)
	defer func() {
		if !primarySettled && storeMsg.DispatchState == store.MessageDispatchDispatched {
			_ = s.markFailed(ctx, storeMsg.ID, chatSendInterruptedReason)
			if pendingPublished {
				pubCtx := context.WithoutCancel(ctx)
				failedMsg := *storeMsg
				failedMsg.DispatchState = store.MessageDispatchFailed
				reason := chatSendInterruptedReason
				failedMsg.DispatchFailureReason = &reason
				if cur, err := s.store.GetMessage(pubCtx, storeMsg.ID); err == nil && cur != nil {
					failedMsg.DispatchState = cur.DispatchState
					failedMsg.DispatchFailureReason = cur.DispatchFailureReason
				}
				s.events.PublishUserMessage(pubCtx, &failedMsg, attachmentRefs, recordedRefs)
				if settleMemberFanout != nil {
					settleMemberFanout(&failedMsg)
					settleMemberFanout = nil
				}
			}
		}
		if settleMemberFanout != nil {
			settleMemberFanout(nil)
		}
	}()

	// Phase-3: Store reply-to reference if provided.
	if replyToID != "" {
		s.mu.RLock()
		replyWcs := s.webChatStore
		s.mu.RUnlock()
		if replyWcs != nil {
			if err := replyWcs.SetMessageReplyTo(ctx, storeMsg.ID, replyToID); err != nil {
				slog.Error("Failed to store reply_to_id", "messageId", storeMsg.ID, "replyToId", replyToID, "error", err)
			}
		}
	}

	// W7: Link attachments to the persisted message.
	s.mu.RLock()
	linkWcs := s.webChatStore
	s.mu.RUnlock()
	if linkWcs != nil && len(attachmentRefs) > 0 {
		for _, ref := range legacyAttachmentRefs(attachmentRefs) {
			if err := linkWcs.LinkAttachmentToMessage(ctx, storeMsg.ID, ref.ID); err != nil {
				s.messageLog.Error("Failed to link attachment to message", "attachment", ref.ID, "error", err)
			}
		}
	}
	delete(msg.Metadata, attachmentsMetadataKey) // strip internal transport key

	// For DMs, ensure DM registry rows exist for both participants. This must
	// precede the watermark update: touchConversationActivity is a plain
	// UPDATE and would affect zero rows on the first message of a DM. (Moved
	// here from the isDM branch in the caller, which ran this after
	// sendAgentRouted had already returned — too late for the first message's
	// watermark update below to find a row to update.)
	if strings.HasPrefix(key, "dm:") {
		s.ensureDMRegistered(ctx, key, user.ID())
	}

	// Resolve human @mentions (names that are not agents may be people)
	// and record them before publish, as sendHumanToHuman does: clients
	// refetch the thread list and its mention dots on this event.
	// Matched against the member list already resolved above for mention
	// translation, so this adds no lookup. Only names that matched no agent
	// are candidates (agent slugs take precedence).
	var mentionedHumans []string
	humanNames := opts.HumanMentionNames
	if !opts.HumanMentionsResolved {
		humanNames = unresolvedMentionNames(mentionResults)
	}
	if len(humanNames) > 0 {
		mentionedHumans = mentionedHumanIDsWithAgents(humanMembers, resolveAgentSlugs(), humanNames, user.ID())
		s.recordHumanMentions(ctx, key, storeMsg.ID, mentionedHumans)
	}

	// Both watermarks must be current before publish: clients refetch unread
	// state on this event.
	s.touchConversationActivity(ctx, key, storeMsg.ID)
	s.autoAdvanceSenderReadState(ctx, user.ID(), key, storeMsg.ID)

	// Record "web" reply-channel affinity so untagged agent replies
	// (e.g. `scion message user:...`) route back to web chat rather than a
	// stale external bridge channel (Discord/Telegram). See #2448.
	s.mu.RLock()
	affinityWcs := s.webChatStore
	s.mu.RUnlock()
	if affinityWcs != nil && user.ID() != "" && primaryAgent.ProjectID != "" && primaryAgent.ID != "" {
		if err := affinityWcs.RecordChannel(ctx, user.ID(), primaryAgent.ProjectID, primaryAgent.ID, "web", now); err != nil {
			s.messageLog.Error("Failed to record web channel affinity for primary agent",
				"user_id", user.ID(), "agent_id", primaryAgent.ID, "error", err)
		}
	}

	// Prepare thread membership metadata for non-DM conversations.
	isNonDM := !strings.HasPrefix(key, "dm:")
	var threadMemberRec threadMembership
	if isNonDM {
		threadMemberRec = threadMembership{
			ProjectID:        projectID,
			ThreadKey:        key,
			UserID:           user.ID(),
			MentionedUserIDs: mentionedHumans,
		}
		if chatV2ConvResult != nil && chatV2ConvResult.Kind == "group" {
			threadMemberRec.ConversationID = chatV2ConvResult.ConversationID
		}
	}

	// Dispatch to the primary agent — skipped entirely when the phase gate
	// above already marked the row failed or deferred.
	dispatcher := s.GetDispatcher()
	primaryDispatchOK := !primaryReincarnating && !primaryUnreachable
	willDispatchPrimary := primaryDispatchOK && (dispatcher != nil || primaryHoldSuspended)

	// When primary dispatch is about to run synchronously, publish a
	// non-terminal "pending" copy immediately at persist time (and record
	// thread membership + member fan-out) so co-members and the sender's other
	// tabs see the message promptly without waiting on the broker call or a
	// mid-dispatch auto-resume (ptone/scion#9015 M2). The sender's own tab
	// ignores the pending self-echo while its optimistic bubble is in flight,
	// and the settled state is published after holdOrDispatch returns below.
	if willDispatchPrimary {
		pendingMsg := *storeMsg
		pendingMsg.DispatchState = store.MessageDispatchPending
		s.events.PublishUserMessage(ctx, &pendingMsg, attachmentRefs, recordedRefs)
		pendingPublished = true
		if isNonDM {
			settleMemberFanout = s.recordThreadMembersThenFanOutStagedAsync(ctx, threadMemberRec, &pendingMsg, attachmentRefs, recordedRefs)
		}
	}

	// Render the delivery envelope from the persisted message row and
	// conversation result.
	// Additive model: the primary always gets IsMention=false (type:"message").
	// When multiple agents are engaged, CoAddressees lists all of them so
	// the primary's envelope includes a "to" field naming the full group.
	// The attachments delivered with this message are planned for the
	// primary once, before any render (ptone/scion#4596).
	s.applyAttachmentPlan(ctx, primaryAgent, msg)
	renderInput := messaging.RenderDeliveryInput{
		MessageID:     storeMsg.ID,
		ConvResult:    chatV2ConvResult,
		Msg:           msg,
		CreatedAt:     storeMsg.CreatedAt,
		ReplyToID:     replyToID,
		Plan:          msg.AttachmentPlan,
		FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, primaryAgent, storeMsg.ID),
	}
	if len(agents) > 1 {
		renderInput.CoAddressees = groupCoAddressees(agents)
	}
	msg.DeliveryText = messaging.RenderDeliveryText(renderInput)

	// The hub's message record for the primary, written before the phase
	// gate and the dispatch outcome (see logMessageRecord).
	logMessageRecord(s.recordLog(), primaryAgent, msg)

	primaryInterrupted := false
	if willDispatchPrimary {
		// withDispatchMessageID carries the hub message ID to the broker so a
		// later buffered-delivery failure report (#1820) can mark this row
		// failed even though this synchronous call returns nil (message_delivery_failures.go).
		retryCtx, cancel := context.WithTimeout(withShutdownDrainDispatch(withDispatchMessageID(ctx, storeMsg.ID)), 30*time.Second)
		defer cancel()
		// interrupt applies to this primary and to each @mention secondary
		// below, as routed inbound (dispatchRoutedRecipient, which shares
		// the resolveRoutingAgents planner) propagates urgency to secondary
		// mention recipients. Like routed inbound, only a recipient whose
		// phase is running is interrupted: any other phase (created,
		// provisioning, cloning, starting, ...) gets the ordinary
		// non-interrupt dispatch, which the runtime broker buffers; an
		// interrupt there would bypass the buffer and fail synchronously.
		// Recipients whose dispatch is skipped (an unreachable or
		// reincarnating primary, a reincarnating secondary) ignore it.
		// Interrupt delivery is synchronous at the broker for each
		// recipient, so an interrupted send to a primary plus k mentions
		// blocks this request for up to k+1 deliveries.
		// A running agent that is still initializing (does not accept
		// input yet) is downgraded to the buffered dispatch inside
		// dispatchWithBrokerRetry (effectiveInterrupt), the single place
		// that decides it.
		primaryInterrupt := interrupt && state.Phase(primaryAgent.Phase) == state.PhaseRunning
		var primaryHeld bool
		var primaryDispatchErr error
		if primaryHoldSuspended {
			primaryHeld, primaryDispatchErr = s.holdMessageAwaitingResume(retryCtx, primaryAgent, storeMsg.ID, storeMsg)
		} else if primaryWakeStillInitializing {
			primaryHeld, primaryDispatchErr = s.holdMessageAwaitingReady(retryCtx, primaryAgent, storeMsg.ID, storeMsg)
		}
		if !primaryHeld && primaryDispatchErr == nil && dispatcher != nil {
			_, primaryDispatchErr = s.holdOrDispatch(retryCtx, primaryAgent, storeMsg.ID, storeMsg, func() error {
				return dispatchWithBrokerRetry(
					retryCtx,
					s.deliveryMarker(),
					nil,
					dispatcher,
					primaryAgent,
					agentContent,
					primaryInterrupt,
					msg,
					withSyncAutoWakeHook(func(_ context.Context, target *store.Agent) (context.Context, context.CancelFunc, error) {
						if s != nil && s.store != nil && target != nil {
							if fresh, err := s.store.GetAgent(ctx, target.ID); err == nil && fresh != nil {
								*target = *fresh
							}
						}
						canAutoWake := s.shouldQueueAutoWake(target) && !s.agentHeldOrUnknown(ctx, target.ID)
						canExplicitWake := opts.Wake && !s.agentHeldOrUnknown(ctx, target.ID) &&
							(s.isHubAutoSuspending(target) || state.Phase(store.EffectiveRestingPhase(target)) == state.PhaseSuspended) &&
							s.agentLifecycleAllowed(ctx, user, target)
						if !canAutoWake && !canExplicitWake {
							if s.validateAgentDeliverable(target) == nil {
								return nil, nil, errNoWakeRecovery
							}
							return nil, nil, &errAgentIdleSuspending{agent: target, claimActive: s.isHubAutoSuspending(target)}
						}
						if opts.BeforeWake != nil {
							opts.BeforeWake(len(agents))
						}
						emitSendProgress(ChatSendProgressResuming)
						baseCtx := ctx
						if opts.DetachWake {
							baseCtx = context.WithoutCancel(ctx)
						}
						wakeCtx, cancelWake := context.WithTimeout(baseCtx, chatWakeResumeBudget)
						wakeCtx = withWakeResumeCause(wakeCtx, WakeResumeCause{
							MessageID: storeMsg.ID,
							Sender:    wakeSenderLabel(user),
						})
						endWakeDelivery := s.beginWakeDelivery(target.ID)
						var stillInit bool
						var dmErr *AgentDMError
						var awaitErr error
						if canAutoWake {
							stillInit, dmErr, awaitErr = s.wakeOrAwaitStart(wakeCtx, target)
						} else {
							var wakeRes *WakeResult
							wakeRes, dmErr = s.wakeAgentForDMAuthorized(wakeCtx, target, s.explicitWakeAuthorize(wakeCtx, user))
							if dmErr == nil && wakeRes != nil {
								stillInit = wakeRes.StillInitializing
								if wakeRes.Outcome == WakeDeferred {
									stillInit, awaitErr = s.awaitStartInProgress(wakeCtx, target)
								}
							}
						}
						cancelWake()
						if dmErr != nil {
							endWakeDelivery()
							return nil, nil, &errAutoWakeRefused{dmErr: dmErr}
						}
						if awaitErr != nil {
							endWakeDelivery()
							return nil, nil, &errAutoWakeRefused{dmErr: startInProgressDMError(target, awaitErr), awaitErr: awaitErr}
						}
						newCtx, newCancel := context.WithTimeout(withDispatchMessageID(baseCtx, storeMsg.ID), 30*time.Second)
						if stillInit {
							heldAfterWake, holdErr := s.holdMessageAwaitingReady(newCtx, target, storeMsg.ID, storeMsg)
							if holdErr != nil {
								newCancel()
								endWakeDelivery()
								return nil, nil, holdErr
							}
							if heldAfterWake {
								newCancel()
								endWakeDelivery()
								return nil, nil, errHeldAfterAutoWake
							}
						}
						if err := s.refreshHoldLaunchAfterWake(newCtx, target, storeMsg.ID, storeMsg); err != nil {
							newCancel()
							endWakeDelivery()
							return nil, nil, err
						}
						emitSendProgress(ChatSendProgressSending)
						return newCtx, func() {
							newCancel()
							endWakeDelivery()
						}, nil
					}),
					withAdjustUrgentAfterWake(func(target *store.Agent, _ bool) bool {
						return interrupt && state.Phase(target.Phase) == state.PhaseRunning
					}),
					withEffectiveInterruptOut(&primaryInterrupted),
				)
			})
		}
		if err := primaryDispatchErr; err != nil {
			if isHoldQueueLimitErr(err) {
				qErr := s.agentMessageQueueFullError(primaryAgent, err)
				_ = s.markFailed(ctx, storeMsg.ID, qErr.Message)
				errText := sanitizeFailureReason(qErr.Message)
				storeMsg.DispatchState = store.MessageDispatchFailed
				storeMsg.DispatchFailureReason = &errText
				primarySettled = true
				s.events.PublishUserMessage(ctx, storeMsg, attachmentRefs, recordedRefs)
				return nil, newChatSendError(http.StatusConflict, ErrCodeAgentMessageQueueFull, qErr.Message, qErr.Details)
			}
			s.messageLog.Error("Failed to dispatch to agent", "agent", primaryAgent.Slug, "error", err)
			_ = s.markFailed(ctx, storeMsg.ID, err.Error())
			// Mirror the store update above in storeMsg so the response
			// below reports the real outcome instead of the optimistic
			// "dispatched" state set at persist time. markFailed persists
			// the sanitized reason (ptone/scion#1841), so sanitize here too:
			// the response must carry exactly what the store holds.
			errText := sanitizeFailureReason(err.Error())
			storeMsg.DispatchState = store.MessageDispatchFailed
			storeMsg.DispatchFailureReason = &errText
			dispatchFailureCode = dispatchFailureCodeDispatchError
			primaryDispatchOK = false
		}
	}
	// The row now holds the primary's real outcome. Re-read the current stored
	// dispatch state before publishing so a fast broker delivery confirmation
	// or async failure is never overwritten by a stale in-memory "dispatched"
	// echo (ptone/scion#9015 M1).
	primarySettled = true
	if cur, err := s.store.GetMessage(ctx, storeMsg.ID); err == nil && cur != nil {
		storeMsg.DispatchState = cur.DispatchState
		storeMsg.DispatchFailureReason = cur.DispatchFailureReason
		if cur.DispatchState == store.MessageDispatchDelivered {
			dispatchFailureCode = ""
		} else if cur.DispatchState == store.MessageDispatchFailed && dispatchFailureCode == "" && cur.DispatchFailureReason != nil {
			dispatchFailureCode = dispatchFailureCodeFromReason(*cur.DispatchFailureReason)
		}
	}
	s.events.PublishUserMessage(ctx, storeMsg, attachmentRefs, recordedRefs)
	if isNonDM {
		if settleMemberFanout != nil {
			// Deliver the settled snapshot to the single ordered job started
			// at persist time so membership recording and pending fan-out
			// always complete before the settled fan-out runs.
			settleMemberFanout(storeMsg)
			settleMemberFanout = nil
		} else if !willDispatchPrimary {
			s.recordThreadMembersThenFanOutAsync(ctx, threadMemberRec, storeMsg, attachmentRefs, recordedRefs)
		}
	}
	if primaryDispatchOK {
		dispatchedAgents = append(dispatchedAgents, primaryAgent)
	}

	// Handle additional mentioned agents (fan-out).
	if len(agents) > 1 {
		for _, mentionAgent := range agents[1:] {
			if isShellAgent(mentionAgent) {
				continue
			}
			// Phase 3 msg-authz: Check message authorization on each mentioned agent.
			// Replaces the ActionAttach check — chat v2 mention fan-out is messaging.
			mentionAllowed, _, _ := s.authorizeAgentMessage(ctx, user, mentionAgent, false)
			if !mentionAllowed {
				s.messageLog.Warn("User lacks message authorization for mentioned agent",
					"user", user.ID(), "agent", mentionAgent.Slug)
				// Update the MentionResult so the client sees the skip.
				for i, mr := range mentionResults {
					if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
						mentionResults[i].Status = "unauthorized"
						mentionResults[i].Error = "insufficient permissions"
						break
					}
				}
				continue
			}
			mentionMsg := messages.NewMention(msg.Sender, "agent:"+mentionAgent.Slug, agentContent, msg.Recipient)
			mentionMsg.SenderID = msg.SenderID
			mentionMsg.RecipientID = mentionAgent.ID
			mentionMsg.Channel = "web"
			// W7: Copy attachment paths and metadata to mention messages.
			mentionMsg.Attachments = msg.Attachments
			mentionMsg.AttachmentMounts = msg.AttachmentMounts
			// Clone msg.Metadata so per-mention keys (such as DM provenance)
			// never mutate the primary message's metadata map, while preserving
			// NewMention's own mention_source/mention_position keys.
			if len(msg.Metadata) > 0 {
				if mentionMsg.Metadata == nil {
					mentionMsg.Metadata = make(map[string]string, len(msg.Metadata))
				}
				for k, v := range msg.Metadata {
					if _, exists := mentionMsg.Metadata[k]; !exists {
						mentionMsg.Metadata[k] = v
					}
				}
			}
			// #2257 P2: strip on this copy too (U5(a) row). msg.Metadata was
			// already stripped above, so this is a defence-in-depth no-op
			// today, not a load-bearing second strip.
			mentionMsg.Metadata = messaging.StripReservedMetadata(mentionMsg.Metadata)
			mentionMsg.Metadata = s.stampSenderTimezone(ctx, mentionMsg.Metadata, mentionMsg.Sender, mentionMsg.SenderID, opts.ClientTimezone)

			// Migration gate (design agent-reincarnate §3.7, F2 p2a-r2
			// review): a mentioned (secondary) agent is a recipient in its
			// own right, independent of the primary gated above. This
			// mention already gets a real conversation (thread or DM,
			// below), so — unlike handlers_agent_messaging.go's
			// processMentions (F3) — no extra linkage work is needed here.
			mentionDeferred := reincarnationInFlight(mentionAgent)
			mentionDispatchState := store.MessageDispatchDispatched
			if mentionDeferred {
				mentionDispatchState = store.MessageDispatchDeferred
			}

			mentionStoreMsg := &store.Message{
				ID:            api.NewUUID(),
				ProjectID:     projectID,
				Sender:        mentionMsg.Sender,
				SenderID:      mentionMsg.SenderID,
				Recipient:     mentionMsg.Recipient,
				RecipientID:   mentionMsg.RecipientID,
				Msg:           content,
				Type:          messages.TypeMention,
				AgentID:       mentionAgent.ID,
				Channel:       "web",
				DispatchState: mentionDispatchState,
				CreatedAt:     now,
			}
			// B15 dual-write: resolve-or-create conversation for web chat mention fan-out.
			// When the parent send is a 1:1 DM, never stamp the original 1:1 DM onto
			// the mentioned agent: it is not a participant, so reading returns 403 and
			// replying returns 400 (ptone/scion#9451). Instead, resolve or create the
			// sender<->mentioned-agent 1:1 DM (matching resolveMentionConversation in
			// agent_mention_fanout.go) and stamp non-routable provenance.
			isDirectParent := strings.HasPrefix(key, "dm:") || (chatV2ConvResult != nil && chatV2ConvResult.Kind == "direct")
			var mentionConvResult *messaging.ConversationResult
			{
				var convResult *messaging.ConversationResult
				if isDirectParent {
					if user.ID() != "" && mentionAgent.ID != "" {
						var convErr error
						convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, "user", user.ID(), "agent", mentionAgent.ID)
						if convErr != nil {
							messaging.WriteDenialMetrics.Inc("chat_v2.mention.dm")
							s.messageLog.Error("conversation resolution failed for DM mention", "slug", mentionAgent.Slug, "error", convErr)
							continue
						}
					}
				} else if key != "" {
					var threadOpts []messaging.ThreadConversationOption
					s.mu.RLock()
					mentionWcs := s.webChatStore
					s.mu.RUnlock()
					if mentionWcs != nil {
						threadOpts = append(threadOpts, messaging.WithTopicLookup(mentionWcs))
					}
					// A25.6 F1/F3: key may be a dm: route; register both
					// principals so the mention's conversation is
					// discoverable via `conversation list`.
					threadOpts = append(threadOpts, messaging.WithThreadParticipants(s.store))
					var convErr error
					convResult, convErr = messaging.ResolveOrCreateThreadConversation(ctx, s.store, s.messageLog, key, projectID, threadOpts...)
					if convErr != nil {
						messaging.WriteDenialMetrics.Inc("chat_v2.mention.thread")
						s.messageLog.Error("conversation resolution failed for mention", "slug", mentionAgent.Slug, "error", convErr)
						continue
					}
				} else if user.ID() != "" && mentionAgent.ID != "" {
					var convErr error
					convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, "user", user.ID(), "agent", mentionAgent.ID)
					if convErr != nil {
						messaging.WriteDenialMetrics.Inc("chat_v2.mention.dm")
						s.messageLog.Error("conversation resolution failed for mention", "slug", mentionAgent.Slug, "error", convErr)
						continue
					}
				}
				if convResult == nil || convResult.ConversationID == "" {
					messaging.WriteDenialMetrics.Inc("chat_v2.mention.unresolved")
					s.messageLog.Error("conversation resolution returned empty result for mention", "slug", mentionAgent.Slug)
					continue
				}
				mentionStoreMsg.ConversationID = convResult.ConversationID
				mentionConvResult = convResult
			}
			if isDirectParent {
				if mentionMsg.Metadata == nil {
					mentionMsg.Metadata = make(map[string]string)
				}
				mentionMsg.Metadata["mention_context"] = fmt.Sprintf(
					"mentioned from sender's 1:1 DM with agent:%s; reply here",
					primaryAgent.Slug,
				)
			}
			// The primary's attachments stored as artifacts go with this copy
			// into the mentioned agent's home (ptone/scion#4596), which is
			// recorded as an addressee of the primary for them: after the
			// per-mention authorization and the conversation resolution,
			// before the copy is stored and dispatched. A deferred copy is
			// never dispatched, so it records nothing.
			mentionAddressee := ""
			if deliveries := attachmentDeliveries(storeMsg.ID, attachmentRefs); len(deliveries) > 0 && !mentionDeferred {
				mentionAddressee = s.recordAttachmentAddressee(ctx, storeMsg.ID, mentionAgent.ID, "body-mention")
				mentionMsg.AttachmentDeliveries = deliveries
			}
			mentionPersisted := true
			mentionStoreMsg.ChatV2Origin = true
			if mentionStoreMsg.ConversationID != "" && mentionStoreMsg.ConversationID == storeMsg.ConversationID {
				mentionStoreMsg.FanoutCopy = true
				mentionStoreMsg.FanoutPrimaryID = storeMsg.ID
			}
			if err := s.store.CreateMessage(ctx, mentionStoreMsg); err != nil {
				s.messageLog.Error("Failed to persist mention message", "slug", mentionAgent.Slug, "error", err)
				mentionPersisted = false
			} else {
				s.recordMessageRecipient(ctx, storeMsg.ID, mentionAgent.ID, "mention")
				if affinityWcs != nil && user.ID() != "" && mentionAgent.ProjectID != "" && mentionAgent.ID != "" {
					if err := affinityWcs.RecordChannel(ctx, user.ID(), mentionAgent.ProjectID, mentionAgent.ID, "web", now); err != nil {
						s.messageLog.Error("Failed to record web channel affinity for mentioned agent",
							"user_id", user.ID(), "agent_id", mentionAgent.ID, "error", err)
					}
				}
				s.events.PublishUserMessage(ctx, mentionStoreMsg, attachmentRefs, nil)
				if !isDirectParent && projectID != "" && mentionStoreMsg.ConversationID != "" {
					s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
						ProjectID:       projectID,
						ConversationID:  mentionStoreMsg.ConversationID,
						MessageID:       mentionStoreMsg.ID,
						CreatedAt:       mentionStoreMsg.CreatedAt,
						MessageType:     mentionStoreMsg.Type,
						Body:            mentionStoreMsg.Msg, // [D2]: persisted Msg
						AttachmentCount: len(attachmentRefs),
						SenderKind:      "user",
						SenderID:        user.ID(),
						SenderSlug:      user.Email(),
						SenderName:      user.DisplayName(),
						SenderProjectID: projectID,
						RecipientKind:   "agent",
						RecipientID:     mentionAgent.ID,
						RecipientAgent:  mentionAgent, // arch-go-v1: standalone mention copy sets RecipientEnd
						DeliverySurface: "mention_delivery",
						DeliveryVia:     "body-mention",
						Copy:            true,
						FanoutCopy:      mentionStoreMsg.FanoutCopy,
						DedupKey:        mentionStoreMsg.FanoutPrimaryID,
					})
				}
			}
			// The mention's record, written before the migration and hold
			// gates and the dispatch outcome (see logMessageRecord).
			logMessageRecord(s.recordLog(), mentionAgent, mentionMsg)

			// Phase 9b(ii): render the delivery envelope for the mention.
			// Additive model: fan-out recipients get IsMention=true (type:"mention")
			// and the same CoAddressees as the primary, so every agent sees the
			// identical "to" list naming the full group.
			s.applyAttachmentPlan(ctx, mentionAgent, mentionMsg)
			if mentionPersisted {
				mentionReplyToID := replyToID
				if isDirectParent {
					// The replied-to message lives in the original private DM,
					// which the mentioned agent cannot read.
					mentionReplyToID = ""
				}
				mentionMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
					MessageID:     mentionStoreMsg.ID,
					ConvResult:    mentionConvResult,
					Msg:           mentionMsg,
					CreatedAt:     mentionStoreMsg.CreatedAt,
					IsMention:     true,
					CoAddressees:  groupCoAddressees(agents),
					ReplyToID:     mentionReplyToID,
					Plan:          mentionMsg.AttachmentPlan,
					FirstDelivery: isFirstDeliveryForAgent(ctx, s.store, mentionAgent, mentionStoreMsg.ID),
				})
			}

			// Migration gate: skip dispatch for a migrating secondary — the
			// row above is already persisted as deferred. F1 (p2a-r2
			// review): "deferred" means saved for catch-up; if persistence
			// itself failed, report error instead, never deferred. Either
			// way this recipient is not appended to dispatchedAgents
			// (F2b: participant = dispatched).
			if mentionDeferred {
				for i, mr := range mentionResults {
					if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
						if mentionPersisted {
							mentionResults[i].Status = "deferred"
						} else {
							mentionResults[i].Status = "error"
							mentionResults[i].Error = "failed to persist message; agent is reincarnating, retry"
						}
						break
					}
				}
				continue
			}

			mentionDispatchOK := true
			// A held secondary (ptone/scion#3433) keeps its row but is
			// never dispatched to; a lookup fault is treated the same.
			if held, holdErr := s.agentHeld(ctx, mentionAgent.ID); holdErr != nil || held {
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New("agent unreachable"))
				if mentionPersisted {
					_ = s.markFailed(ctx, mentionStoreMsg.ID, "Agent unreachable (suspended)")
				}
				for i, mr := range mentionResults {
					if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
						mentionResults[i].Status = "error"
						mentionResults[i].Error = "Agent unreachable (suspended)"
						break
					}
				}
				continue
			}
			// A secondary the hub suspended (shouldAutoWake,
			// ptone/scion#7826) is woken in the background and gets its
			// stored copy once ready; the send does not wait for it. A wake
			// that fails marks the copy failed. A hub that is shutting down
			// cannot start the wake, and the copy takes the dispatch below.
			// It is registered as a group participant now, as the agent
			// mention fan-out does for a queued wake, so a woken agent in
			// lineage or branch mode can reply into the group. On purpose
			// before delivery: a participant is a listing index, not an
			// ACL, so one whose wake then fails stays listed harmlessly.
			if mentionPersisted && dispatcher != nil && s.shouldQueueAutoWake(mentionAgent) &&
				!s.agentHeldOrUnknown(ctx, mentionAgent.ID) &&
				s.queueAutoWake(mentionAgent, s.chatSecondaryAutoWakeItem(mentionStoreMsg.ID, mentionAddressee, agentContent, mentionMsg)) {
				if interrupt {
					setMentionInterrupted(mentionResults, mentionAgent.Slug, false)
				}
				dispatchedAgents = append(dispatchedAgents, mentionAgent)
				continue
			}
			// ptone/scion#8363: durably queue for non-auto-waking suspended secondary.
			if !s.shouldQueueAutoWake(mentionAgent) && s.canQueueForSuspendedAgent(ctx, mentionAgent) {
				if !mentionPersisted {
					errMsg := "failed to persist message; agent is suspended, retry"
					s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
					for i, mr := range mentionResults {
						if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
							mentionResults[i].Status = "error"
							mentionResults[i].Error = errMsg
							break
						}
					}
					continue
				}
				held, holdErr := s.holdMessageAwaitingResume(ctx, mentionAgent, mentionStoreMsg.ID, mentionStoreMsg)
				if holdErr != nil {
					errMsg := holdErr.Error()
					if isHoldQueueLimitErr(holdErr) {
						errMsg = s.agentMessageQueueFullError(mentionAgent, holdErr).Message
					}
					_ = s.markFailed(ctx, mentionStoreMsg.ID, errMsg)
					s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
					for i, mr := range mentionResults {
						if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
							mentionResults[i].Status = "error"
							mentionResults[i].Error = errMsg
							break
						}
					}
					continue
				}
				if held {
					for i, mr := range mentionResults {
						if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
							mentionResults[i].Status = "held"
							break
						}
					}
					if interrupt {
						setMentionInterrupted(mentionResults, mentionAgent.Slug, false)
					}
					dispatchedAgents = append(dispatchedAgents, mentionAgent)
					s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)
					continue
				}
			}
			mentionInterrupted := false
			if dispatcher != nil {
				// withDispatchMessageID: same rationale as the primary dispatch
				// above, so a buffered-delivery failure on this mention row can
				// also be reported back and marked failed.
				retryCtx, cancel := context.WithTimeout(withDispatchMessageID(ctx, mentionStoreMsg.ID), 30*time.Second)
				// Same running-only rule as the primary (see above). A
				// secondary has no unreachable-phase gate, so suspended,
				// stopped and error secondaries also take the buffered
				// non-interrupt dispatch.
				mentionInterrupt := interrupt && state.Phase(mentionAgent.Phase) == state.PhaseRunning
				mentionID := ""
				var mentionPtr *store.Message
				if mentionPersisted {
					mentionID = mentionStoreMsg.ID
					mentionPtr = mentionStoreMsg
				}
				if _, err := s.holdOrDispatch(retryCtx, mentionAgent, mentionID, mentionPtr, func() error {
					return dispatchWithBrokerRetry(retryCtx, s.deliveryMarker(), nil, dispatcher, mentionAgent, agentContent, mentionInterrupt, mentionMsg, withEffectiveInterruptOut(&mentionInterrupted))
				}); err != nil {
					var idleErr *errAgentIdleSuspending
					if errors.As(err, &idleErr) && mentionPersisted &&
						s.shouldQueueAutoWake(mentionAgent) && !s.agentHeldOrUnknown(ctx, mentionAgent.ID) &&
						s.queueAutoWake(mentionAgent, s.chatSecondaryAutoWakeItem(mentionStoreMsg.ID, mentionAddressee, agentContent, mentionMsg)) {
						cancel()
						if interrupt {
							setMentionInterrupted(mentionResults, mentionAgent.Slug, false)
						}
						dispatchedAgents = append(dispatchedAgents, mentionAgent)
						continue
					}
					// Race recovery (ptone/scion#8363): if the secondary suspended mid-dispatch,
					// durably queue the persisted copy for resume instead of marking it failed.
					if mentionPersisted && (isBrokerAgentNotFound(err) || errors.As(err, &idleErr)) {
						if fresh, gerr := s.store.GetAgent(ctx, mentionAgent.ID); gerr == nil && fresh != nil &&
							!s.shouldQueueAutoWake(fresh) && s.canQueueForSuspendedAgent(ctx, fresh) {
							heldRace, holdErr := s.holdMessageAwaitingResume(ctx, fresh, mentionStoreMsg.ID, mentionStoreMsg)
							if holdErr != nil {
								cancel()
								errMsg := holdErr.Error()
								if isHoldQueueLimitErr(holdErr) {
									errMsg = s.agentMessageQueueFullError(fresh, holdErr).Message
								}
								_ = s.markFailed(ctx, mentionStoreMsg.ID, errMsg)
								s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
								for i, mr := range mentionResults {
									if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
										mentionResults[i].Status = "error"
										mentionResults[i].Error = errMsg
										break
									}
								}
								continue
							}
							if heldRace {
								cancel()
								for i, mr := range mentionResults {
									if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
										mentionResults[i].Status = "held"
										break
									}
								}
								if interrupt {
									setMentionInterrupted(mentionResults, mentionAgent.Slug, false)
								}
								dispatchedAgents = append(dispatchedAgents, mentionAgent)
								s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)
								continue
							}
						}
					}
					if isHoldQueueLimitErr(err) {
						cancel()
						errMsg := s.agentMessageQueueFullError(mentionAgent, err).Message
						if mentionPersisted {
							_ = s.markFailed(ctx, mentionStoreMsg.ID, errMsg)
						}
						s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, errors.New(errMsg))
						for i, mr := range mentionResults {
							if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
								mentionResults[i].Status = "error"
								mentionResults[i].Error = errMsg
								break
							}
						}
						continue
					}
					s.messageLog.Error("Failed to dispatch mention", "slug", mentionAgent.Slug, "error", err)
					s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, err)
					mentionDispatchOK = false
					// Like the primary: a synchronous dispatch failure must
					// not leave the row "dispatched" or the client told
					// "delivered".
					errText := err.Error()
					if mentionPersisted {
						_ = s.markFailed(ctx, mentionStoreMsg.ID, errText)
					}
					for i, mr := range mentionResults {
						if strings.EqualFold(mr.Slug, mentionAgent.Slug) {
							mentionResults[i].Status = "error"
							mentionResults[i].Error = errText
							break
						}
					}
				}
				cancel()
			}
			if mentionDispatchOK {
				if interrupt && dispatcher != nil {
					setMentionInterrupted(mentionResults, mentionAgent.Slug, mentionInterrupted)
				}
				dispatchedAgents = append(dispatchedAgents, mentionAgent)
				s.finishAttachmentAddressee(context.WithoutCancel(ctx), mentionAddressee, nil)
			}
		}
	}

	// F2b (design doc §3.3): record every actually-dispatched agent as a
	// group participant. Skipped for DM keys (Kind == "direct") and for
	// unlinked/unresolved conversations (chatV2ConvResult == nil) — best
	// effort, never affects the response (AC-12). Only agents added via an
	// @-mention (secondary mentions, promoted shell-primary mentions, or an
	// explicitly mentioned primary) emit a participant-added thread entry.
	if chatV2ConvResult != nil && chatV2ConvResult.Kind == "group" {
		var silentAgents, mentionedAgents []*store.Agent
		for _, ag := range dispatchedAgents {
			if ag == nil {
				continue
			}
			isPrimary := primaryAgent != nil && ag.ID == primaryAgent.ID
			if !isPrimary || storeMsg.Type == messages.TypeMention || isMentionedAgentSlug(mentionNames, ag.Slug) {
				mentionedAgents = append(mentionedAgents, ag)
			} else {
				silentAgents = append(silentAgents, ag)
			}
		}
		if len(silentAgents) > 0 {
			ensureGroupParticipantsWithActor(ctx, s, chatV2ConvResult.ConversationID, silentAgents, user, false)
		}
		if len(mentionedAgents) > 0 {
			ensureGroupParticipantsWithActor(ctx, s, chatV2ConvResult.ConversationID, mentionedAgents, user, true)
		}
	}

	resp := chatMessageResponse{
		ID:                  storeMsg.ID,
		Content:             displayContent,
		Sender:              storeMsg.Sender,
		SenderID:            storeMsg.SenderID,
		Type:                storeMsg.Type,
		CreatedAt:           now,
		Mentions:            mentionResults,
		Attachments:         s.filterReadableAttachments(ctx, storeMsg.ID, attachmentRefs),
		AttachmentWarnings:  attachmentWarnings,
		DispatchState:       storeMsg.DispatchState,
		DispatchFailureCode: dispatchFailureCode,
		ArtifactWarning:     artifactWarning,
	}
	if interrupt && willDispatchPrimary && primaryDispatchOK &&
		storeMsg.DispatchState != store.MessageDispatchFailed &&
		storeMsg.DispatchState != store.MessageDispatchDeferred {
		applied := primaryInterrupted
		resp.Interrupted = &applied
		setMentionInterrupted(resp.Mentions, primaryAgent.Slug, primaryInterrupted)
	}
	if storeMsg.ConversationID != "" && storeMsg.ConversationSeq > 0 {
		resp.Cursor = string(eventfeed.EncodeCursor(storeMsg.ConversationID, storeMsg.ConversationSeq))
	}
	if len(artifactRefs) > 0 {
		resp.Artifacts = s.chatArtifactViews(ctx, artifactRefs)
	}
	if storeMsg.DispatchFailureReason != nil {
		resp.DispatchFailureReason = *storeMsg.DispatchFailureReason
	}
	return &resp, nil
}

// setMentionInterrupted sets Interrupted on the first delivered MentionResult
// matching slug (case-insensitively).
func setMentionInterrupted(results []messages.MentionResult, slug string, interrupted bool) {
	for i, mr := range results {
		if strings.EqualFold(mr.Slug, slug) && mr.Status == "delivered" {
			val := interrupted
			results[i].Interrupted = &val
			break
		}
	}
}

// groupCoAddressees builds the CoAddressees slice for group-routed envelopes
// (primary + secondaries): one Addressee per agent, with Via: ViaBodyMention.
// Every recipient's envelope receives the same list, so primary and fan-out
// recipients see identical "to" arrays.
func groupCoAddressees(agents []*store.Agent) []messaging.Addressee {
	addrs := make([]messaging.Addressee, 0, len(agents))
	for _, ag := range agents {
		principalID := ag.ID // fallback to UUID
		if ag.Slug != "" {
			principalID = ag.Slug
		}
		addrs = append(addrs, messaging.Addressee{
			PrincipalKind: "agent",
			PrincipalID:   principalID,
			Via:           messaging.ViaBodyMention,
			DeliveryState: messaging.DeliveryPending,
		})
	}
	return addrs
}

// unreachableAgentOverride redirects sendHumanToHuman's persist/publish/notify
// pipeline to report "Agent unreachable" against a named agent instead of
// producing an ordinary human-to-human message. Set when a topic's default
// agent no longer resolves (soft-deleted, or missing) and no leading
// @mention overrides it (nc-delivery-unreachable review R1).
//
// Before this type existed, that case had its own near-copy of
// sendHumanToHuman (sendUnreachableDefaultAgent) which silently dropped the
// human @mention handling. Routing the case through sendHumanToHuman's
// single persist/publish pipeline instead means there is only one place that
// pipeline can drift from, so mention records and thread membership are
// written for this path exactly as they are for every other send path.
type unreachableAgentOverride struct {
	AgentSlug string // resolved or best-effort slug of the named agent
	AgentID   string // resolved agent ID, or "" if it never resolved at all
	Reason    string // e.g. agentGoneReason
	Code      string // dispatchFailureCode, e.g. dispatchFailureCodeAgentUnreachable
}

// sendHumanToHuman persists a type:chat message for human-to-human
// communication. When unreachable is non-nil, it instead persists the
// message addressed to unreachable.AgentSlug/AgentID with DispatchState
// failed and the given reason/code (nc-delivery-unreachable) — the recipient,
// message type, and response differ, but conversation resolution, SSE
// publish, watermark updates, mention records and thread membership are
// shared with the ordinary human-to-human path. With isDM (an agent DM whose
// agent record is gone) the DM is registered as usual. It returns the
// response body of the persisted message, or the error the send handler
// answers with.
func (s *Server) sendHumanToHuman(ctx context.Context, key, projectID string, user UserIdentity,
	content, senderLabel string, isDM, noRecipient bool, mentionNames []string, attachmentRefs []AttachmentRef, now time.Time, replyToID string, clientMetadata map[string]string,
	unreachable *unreachableAgentOverride, humanMembersSource func() ([]chatMemberEntry, error)) (*chatMessageResponse, *chatSendError) {

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	var recipient, recipientID string
	var artifactTo artifactRecipient
	switch {
	case unreachable != nil:
		recipient = "agent:" + unreachable.AgentSlug
		recipientID = unreachable.AgentID
	case isDM:
		peerEmail, peerID := resolveDMPeer(key, user.ID())
		if peerEmail != "" {
			recipient = "user:" + peerEmail
		} else {
			recipient = "user:" + peerID
		}
		recipientID = peerID
		// Look up the peer to get their email for a better recipient label.
		if peerID != "" && peerEmail == "" {
			if peerUser, err := s.store.GetUser(ctx, peerID); err == nil && peerUser != nil {
				recipient = "user:" + peerUser.Email
				if dmPeerIsUser(key, user.ID(), peerID) {
					artifactTo = artifactRecipient{
						kind:  artifacts.PrincipalKindUser,
						id:    peerID,
						label: peerUser.Email,
					}
				}
			}
		}
	default:
		recipient = "thread:" + key
		recipientID = key
	}

	// The Ent messages schema requires a non-empty project_id (UUID).
	// User-to-user DMs are global (not project-scoped), so use the nil UUID
	// as a sentinel when no project context is available.
	msgProjectID := projectID
	if msgProjectID == "" {
		msgProjectID = uuid.Nil.String()
	}

	msgType := messages.TypeChat
	if unreachable != nil {
		msgType = messages.TypeInstruction
	}
	if replyToID != "" {
		msgType = messages.TypeReply
	}

	var humanMembers []chatMemberEntry
	if projectID != "" && (len(mentionNames) > 0 || strings.Contains(content, "@")) {
		if humanMembersSource != nil {
			humanMembers, _ = humanMembersSource()
		} else {
			humanMembers = s.resolveProjectHumanMembers(ctx, projectID)
		}
	}
	displayContent := content
	var h2hAgentSlugs []string
	var h2hAgentSlugsLoaded bool
	resolveH2HAgentSlugs := func() []string {
		if !h2hAgentSlugsLoaded {
			h2hAgentSlugsLoaded = true
			h2hAgentSlugs = s.resolveProjectAgentSlugs(ctx, projectID)
		}
		return h2hAgentSlugs
	}
	if len(humanMembers) > 0 && strings.Contains(content, "@") {
		displayContent = translateMentionsInboundWithAgents(content, humanMembers, resolveH2HAgentSlugs(), s.mentionOptions())
	}

	storeMsg := &store.Message{
		ID:            api.NewUUID(),
		ProjectID:     msgProjectID,
		Sender:        "user:" + senderLabel,
		SenderID:      user.ID(),
		Recipient:     recipient,
		RecipientID:   recipientID,
		Msg:           displayContent,
		Type:          msgType,
		Channel:       "web",
		DispatchState: store.MessageDispatchDispatched,
		CreatedAt:     now,
	}
	if unreachable != nil {
		storeMsg.AgentID = unreachable.AgentID
		storeMsg.DispatchState = store.MessageDispatchFailed
		reason := unreachable.Reason
		storeMsg.DispatchFailureReason = &reason
	} else if noRecipient {
		// No agent and no person was given this thread message, so it
		// must not read "dispatched".
		storeMsg.DispatchState = store.MessageDispatchNoRecipient
	}

	// B15 dual-write: resolve-or-create conversation for human-to-human
	// (and unreachable-default, which is always the thread branch) messages.
	threadMetric := "chat_v2.human.thread"
	if unreachable != nil {
		threadMetric = "chat_v2.unreachable_default.thread"
	}
	{
		var convResult *messaging.ConversationResult
		if key != "" {
			var threadOpts []messaging.ThreadConversationOption
			s.mu.RLock()
			h2hWcs := s.webChatStore
			s.mu.RUnlock()
			if h2hWcs != nil {
				threadOpts = append(threadOpts, messaging.WithTopicLookup(h2hWcs))
			}
			// A25.6 F1/F3, tightened by A25.11 R1 (p2a-u5 review): key may be
			// a dm: route. isDMParticipant (handleConversationSend) only
			// authenticates the CALLER's own slot in the key — the other
			// slot (the peer) is a caller-chosen path segment that was never
			// resolved. Register both principals only when the peer is
			// store-resolved with its matching kind; otherwise the
			// conversation is still created (as at base, pre-A25.6) but
			// with no participant rows, exactly like an unauthenticated
			// third party never being written. See resolveDMPeerPrincipal.
			if strings.HasPrefix(key, "dm:") {
				if _, _, resolved := s.resolveDMPeerPrincipal(ctx, key, user.ID()); resolved {
					threadOpts = append(threadOpts, messaging.WithThreadParticipants(s.store))
				}
			}
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateThreadConversation(ctx, s.store, s.messageLog, key, msgProjectID, threadOpts...)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc(threadMetric)
				s.messageLog.Error("conversation resolution failed", "error", convErr)
				return nil, newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
			}
		} else if user.ID() != "" && recipientID != "" {
			var convErr error
			convResult, convErr = messaging.ResolveOrCreateDMConversation(ctx, s.store, s.store, s.messageLog, "user", user.ID(), "user", recipientID)
			if convErr != nil {
				messaging.WriteDenialMetrics.Inc("chat_v2.human.dm")
				s.messageLog.Error("conversation resolution failed", "error", convErr)
				return nil, newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
			}
		}
		if convResult == nil || convResult.ConversationID == "" {
			messaging.WriteDenialMetrics.Inc("chat_v2.human.unresolved")
			s.messageLog.Error("conversation resolution returned empty result, refusing message persist",
				"key", key, "project_id", msgProjectID)
			return nil, newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, "conversation resolution failed", nil)
		}
		storeMsg.ConversationID = convResult.ConversationID
		if err := messaging.ValidateAttributed(storeMsg.ConversationID); err != nil {
			messaging.WriteDenialMetrics.Inc("chat_v2.human.validate")
			return nil, newChatSendError(http.StatusConflict, ErrCodeConversationNotResolved, err.Error(), nil)
		}
	}

	if err := s.store.CreateMessage(ctx, storeMsg); err != nil {
		return nil, newChatSendError(http.StatusInternalServerError, "INTERNAL", "failed to persist message", nil)
	}

	// Admit and record client-supplied artifact references under the sender's
	// request credential (ptone/scion#4905), using the same rules as
	// sendAgentRouted. sendChatMessage has already authorized the send.
	_, artifactRefs, artifactWarning := s.admitMessageArtifacts(ctx, clientMetadata, artifactTo)
	recordedRefs := s.recordMessageArtifacts(ctx, storeMsg.ID, artifactRefs)

	// Phase-3: Store reply-to reference if provided.
	if replyToID != "" && wcs != nil {
		if err := wcs.SetMessageReplyTo(ctx, storeMsg.ID, replyToID); err != nil {
			slog.Error("Failed to store reply_to_id", "messageId", storeMsg.ID, "replyToId", replyToID, "error", err)
		}
	}

	// Attachments stored as artifacts move to the message's scope now that
	// it is stored; one that cannot be bound is left out of the message and
	// reported back to the sender in attachmentWarnings (ptone/scion#6766).
	var attachmentWarnings []AttachmentWarning
	attachmentRefs, attachmentWarnings = s.bindChatAttachments(ctx, artifacts.PrincipalKindUser, user.ID(), storeMsg.ID, s.bindProject(ctx, storeMsg, attachmentRefs), attachmentRefs)

	// W7: Link attachments to the persisted message.
	if wcs != nil && len(attachmentRefs) > 0 {
		for _, ref := range legacyAttachmentRefs(attachmentRefs) {
			if err := wcs.LinkAttachmentToMessage(ctx, storeMsg.ID, ref.ID); err != nil {
				slog.Error("Failed to link attachment to message", "attachment", ref.ID, "error", err)
			}
		}
	}

	// For DMs, ensure DM registry rows exist for both participants. This must
	// precede the watermark update: touchConversationActivity is a plain
	// UPDATE and would affect zero rows on the first message of a DM.
	if isDM && wcs != nil {
		s.ensureDMRegistered(ctx, key, user.ID())
	}

	// Resolve human @mentions once, against the project member list, and
	// record them before publish: clients refetch the thread list (and its
	// mention dots) on this event. Thread membership reuses the result.
	var mentionedHumans []string
	if len(mentionNames) > 0 && projectID != "" {
		mentionedHumans = mentionedHumanIDsWithAgents(humanMembers, resolveH2HAgentSlugs(), mentionNames, user.ID())
		s.recordHumanMentions(ctx, key, storeMsg.ID, mentionedHumans)
	}
	if !isDM && projectID != "" && storeMsg.ConversationID != "" {
		s.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
			ProjectID:       projectID,
			ConversationID:  storeMsg.ConversationID,
			MessageID:       storeMsg.ID,
			CreatedAt:       storeMsg.CreatedAt,
			MessageType:     storeMsg.Type,
			Body:            storeMsg.Msg, // [D2]: persisted Msg
			AttachmentCount: len(attachmentRefs),
			ArtifactCount:   len(recordedRefs),
			SenderKind:      "user",
			SenderID:        user.ID(),
			SenderSlug:      user.Email(),
			SenderName:      user.DisplayName(),
			SenderProjectID: projectID,
			DeliverySurface: "web_chat",
			DeliveryVia:     "explicit",
			MentionUserIDs:  mentionedHumans,
		})
	}

	// Both watermarks must be current before publish: clients refetch unread
	// state on this event.
	if wcs != nil {
		s.touchConversationActivity(ctx, key, storeMsg.ID)
	}
	s.autoAdvanceSenderReadState(ctx, user.ID(), key, storeMsg.ID)

	// Publish SSE event. For the unreachable-default override, this carries
	// the row's actual failed state so other open tabs see "Agent
	// unreachable" too, not a false "Delivered".
	s.events.PublishUserMessage(ctx, storeMsg, attachmentRefs, recordedRefs)

	// Thread membership, then the member fan-out, in one background job, so
	// new members (the sender, mentioned humans) receive the message.
	// Shared unconditionally with the unreachable-default override (R1):
	// posting in, or being @mentioned in, a topic whose default agent was
	// deleted makes members exactly as an ordinary human-to-human message
	// in that topic does. DMs need no membership row (the DM key names its
	// members) and are not fanned out.
	if !isDM {
		s.recordThreadMembersThenFanOutAsync(ctx, threadMembership{
			ProjectID:        projectID,
			ThreadKey:        key,
			ConversationID:   storeMsg.ConversationID,
			UserID:           user.ID(),
			MentionedUserIDs: mentionedHumans,
		}, storeMsg, attachmentRefs, recordedRefs)
	}

	resp := chatMessageResponse{
		ID:                 storeMsg.ID,
		Content:            displayContent,
		Sender:             storeMsg.Sender,
		SenderID:           storeMsg.SenderID,
		Type:               storeMsg.Type,
		CreatedAt:          now,
		Attachments:        s.filterReadableAttachments(ctx, storeMsg.ID, attachmentRefs),
		AttachmentWarnings: attachmentWarnings,
		ArtifactWarning:    artifactWarning,
	}
	if len(recordedRefs) > 0 {
		resp.Artifacts = s.chatArtifactViews(ctx, recordedRefs)
	}
	if storeMsg.ConversationID != "" && storeMsg.ConversationSeq > 0 {
		resp.Cursor = string(eventfeed.EncodeCursor(storeMsg.ConversationID, storeMsg.ConversationSeq))
	}
	if storeMsg.DispatchState == store.MessageDispatchNoRecipient {
		resp.DispatchState = storeMsg.DispatchState
	}
	if unreachable != nil {
		resp.DispatchState = storeMsg.DispatchState
		resp.DispatchFailureCode = unreachable.Code
		if storeMsg.DispatchFailureReason != nil {
			resp.DispatchFailureReason = *storeMsg.DispatchFailureReason
		}
	}
	return &resp, nil
}

// ---------------------------------------------------------------------------
// Message Edit / Delete (Phase 3)
// ---------------------------------------------------------------------------

// handleMessageEdit implements PUT /api/v1/chat/conversations/{key}/messages/{id}.
// Only the message sender can edit, and only if no agent has replied after it.
func (s *Server) handleMessageEdit(w http.ResponseWriter, r *http.Request, key, messageID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	// Fetch the message.
	msg, err := s.store.GetMessage(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) {
		NotFound(w, "Message")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch message", nil)
		return
	}
	if msg == nil {
		NotFound(w, "Message")
		return
	}
	// From here on use the stored, canonical ID: the path may spell the same
	// UUID another way (upper case, braces), and the edit marker, content
	// write and event are keyed by the canonical form.
	messageID = msg.ID

	// Verify the caller is the message sender.
	if msg.SenderID != user.ID() {
		Forbidden(w)
		return
	}

	// Hub-minted reaction rows are immutable history records and cannot be
	// edited through the chat edit route.
	if isReactionRowType(msg.Type) {
		writeError(w, http.StatusBadRequest, "invalid_target", "cannot edit a reaction message", nil)
		return
	}

	// A token is re-checked against the conversation the message is in.
	if !s.authorizeChatTokenMessageTarget(w, r, token, wcs, key) {
		return
	}

	// Then what the caller may do in a topic (edit_own, chatThreadAccess).
	if !s.requireChatMessageAction(w, r, user, wcs, key, ChatActionEditOwn) {
		return
	}

	// Verify message belongs to this conversation.
	convID, err := s.conversationIDForKey(ctx, wcs, key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to look up conversation", nil)
		return
	}
	if !sameConversation(msg, convID) {
		BadRequest(w, "message does not belong to this conversation")
		return
	}

	// Check no agent has replied after this message.
	if hasAgentReplyAfter(ctx, s.store, convID, msg.CreatedAt) {
		writeError(w, http.StatusConflict, "AGENT_REPLIED", "Cannot edit: an agent has replied after this message", nil)
		return
	}

	// Parse the new content.
	r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		BadRequest(w, "invalid request body")
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" {
		ValidationError(w, "content is required", nil)
		return
	}

	// Resolve projectID for event publishing and mention translation.
	projectID := msg.ProjectID
	if projectID == uuid.Nil.String() {
		projectID = ""
	}
	if projectID != "" && strings.Contains(content, "@") {
		if editHumanMembers := s.resolveProjectHumanMembers(ctx, projectID); len(editHumanMembers) > 0 {
			content = translateMentionsInboundWithAgents(content, editHumanMembers, s.resolveProjectAgentSlugs(ctx, projectID), s.mentionOptions())
		}
	}

	// Update message content and mark as edited.
	//
	// Known limitation: content update and edited_at are separate DB writes.
	// If UpdateMessageContent succeeds but SetMessageEdited fails, the content
	// changes without an edited_at record. A full transactional fix would
	// require combining them into a single call, which is out of scope here.
	if err := wcs.UpdateMessageContent(ctx, messageID, content); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update message", nil)
		return
	}

	now := time.Now().UTC()
	if err := wcs.SetMessageEdited(ctx, messageID, now); err != nil {
		slog.Error("Failed to set message edited_at", "messageId", messageID, "error", err)
	}

	// Publish SSE event.
	s.events.PublishChatMessageEdited(ctx, projectID, key, ChatMessageEditedEvent{
		ConversationKey: key,
		MessageID:       messageID,
		Content:         content,
		EditedAt:        now.Format(time.RFC3339Nano),
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"messageId": messageID,
		"content":   content,
		"editedAt":  now,
	})
}

// handleMessageDelete implements DELETE /api/v1/chat/conversations/{key}/messages/{id}.
// Only the message sender can delete, and only if no agent has replied after it.
func (s *Server) handleMessageDelete(w http.ResponseWriter, r *http.Request, key, messageID string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	// Fetch the message.
	msg, err := s.store.GetMessage(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) {
		NotFound(w, "Message")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch message", nil)
		return
	}
	if msg == nil {
		NotFound(w, "Message")
		return
	}
	// From here on use the stored, canonical ID: the path may spell the same
	// UUID another way (upper case, braces), and the deletion, its mention
	// and star cleanup and the event are all keyed by the canonical form.
	messageID = msg.ID

	// Verify the caller is the message sender.
	if msg.SenderID != user.ID() {
		Forbidden(w)
		return
	}

	// Hub-minted reaction rows are immutable history records and cannot be
	// soft-deleted through the chat delete route.
	if isReactionRowType(msg.Type) {
		writeError(w, http.StatusBadRequest, "invalid_target", "cannot delete a reaction message", nil)
		return
	}

	// A token is re-checked against the conversation the message is in.
	if !s.authorizeChatTokenMessageTarget(w, r, token, wcs, key) {
		return
	}

	// Then what the caller may do in a topic (delete_own, chatThreadAccess).
	if !s.requireChatMessageAction(w, r, user, wcs, key, ChatActionDeleteOwn) {
		return
	}

	// Verify message belongs to this conversation.
	convID, err := s.conversationIDForKey(ctx, wcs, key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to look up conversation", nil)
		return
	}
	if !sameConversation(msg, convID) {
		BadRequest(w, "message does not belong to this conversation")
		return
	}

	// Check no agent has replied after this message.
	if hasAgentReplyAfter(ctx, s.store, convID, msg.CreatedAt) {
		writeError(w, http.StatusConflict, "AGENT_REPLIED", "Cannot delete: an agent has replied after this message", nil)
		return
	}

	// Resolve projectID for event publishing.
	projectID := msg.ProjectID
	if projectID == uuid.Nil.String() {
		projectID = ""
	}

	// Soft-delete: set deleted_at in extension table and redact content
	// in the main messages table so no other component can read it.
	now := time.Now().UTC()
	// The stars and reactions of the message go in the same transaction;
	// star owners and live reaction viewers are notified after the commit.
	starOwners, clearedReactionRev, err := markChatMessageDeleted(ctx, wcs, messageID, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to delete message", nil)
		return
	}
	if err := wcs.UpdateMessageContent(ctx, messageID, ""); err != nil {
		slog.Error("Failed to clear message content on delete", "messageId", messageID, "error", err)
	}
	// Its attachments stored as artifacts go with it, unreadable at once.
	s.retireMessageAttachments(ctx, messageID)

	// Publish SSE event.
	s.events.PublishChatMessageDeleted(ctx, projectID, key, ChatMessageDeletedEvent{
		ConversationKey: key,
		MessageID:       messageID,
		DeletedAt:       now.Format(time.RFC3339Nano),
	})
	if clearedReactionRev > 0 && s.experimentEnabled(experiments.ChatReactions) {
		displayActor := user.DisplayName()
		if displayActor == "" {
			displayActor = user.Email()
		}
		if displayActor == "" {
			displayActor = "user:" + user.ID()
		}
		s.events.PublishChatMessageReactions(ctx, projectID, key, ChatMessageReactionsEvent{
			ConversationKey: key,
			ConversationID:  convID,
			MessageID:       messageID,
			Rev:             clearedReactionRev,
			Op:              "clear",
			Actor: &ChatReactionEventActor{
				Kind: "user",
				ID:   user.ID(),
				Name: displayActor,
			},
			Reactions: store.MessageReactions{
				Rev:   clearedReactionRev,
				Items: []store.ReactionSummary{},
			},
		})
	}
	s.publishStarsChangedTo(ctx, starOwners)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"messageId": messageID,
		"deletedAt": now,
	})
}

// hasAgentReplyAfter checks if any agent has sent a message in the same
// conversation after the given time. Used to guard edit/delete operations.
// Fail-closed: returns true (denying edit/delete) when the query errors,
// so a transient DB failure cannot be exploited to bypass the guard.
//
// The scan pages through results in small batches so memory stays bounded
// regardless of how many messages follow the target timestamp. Each page
// loads at most pageSize messages; as soon as one agent-sent message is
// found the function returns early.
func hasAgentReplyAfter(ctx context.Context, s store.Store, conversationID string, after time.Time) bool {
	if conversationID == "" {
		return true // fail-closed: deny edit/delete without a resolved conversation
	}
	filter := store.MessageFilter{
		Channel:        "web",
		ConversationID: conversationID,
		After:          after,
		ExcludeTypes:   []string{messages.TypeReaction, messages.TypeReactionNotice},
	}
	const pageSize = 50
	cursor := ""
	for {
		// The scan reads only Items and NextCursor, so it skips the count.
		opts := store.ListOptions{Limit: pageSize, SkipTotalCount: true}
		if cursor != "" {
			opts.Cursor = cursor
		}
		result, err := s.ListMessages(ctx, filter, opts)
		if err != nil || result == nil {
			return true // fail-closed: deny edit/delete when we can't verify
		}
		for _, msg := range result.Items {
			if isReactionRowType(msg.Type) {
				continue
			}
			if strings.HasPrefix(msg.Sender, "agent:") {
				return true
			}
		}
		// No more pages — no agent reply found.
		if result.NextCursor == "" || len(result.Items) < pageSize {
			return false
		}
		cursor = result.NextCursor
	}
}

// ---------------------------------------------------------------------------
// Message History
// ---------------------------------------------------------------------------

// errCodeMessageUnavailable is the code of the history around jump's 404
// for an anchor message that cannot be shown.
const errCodeMessageUnavailable = "message_unavailable"

// writeAroundMessageUnavailable writes the history around jump's 404: the
// usual "Message not found" with code message_unavailable.
func writeAroundMessageUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, errCodeMessageUnavailable, "Message not found", nil)
}

// handleConversationHistory handles GET /api/v1/chat/conversations/{key}/messages.
//
// Query params:
//   - limit: page size (default 50, max 200)
//   - cursor: keyset pagination cursor from the previous page's nextCursor (optional)
//   - around: message ID to center the page around (optional)
//   - starred: "true" lists only the caller's starred messages
//     (handleStarredHistory); any other value is a 400
func (s *Server) handleConversationHistory(w http.ResponseWriter, r *http.Request, key string) {
	if rawQueryHasKey(r.URL.RawQuery, "starred") {
		s.handleStarredHistory(w, r, key)
		return
	}
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	// Authorize.
	isDM := strings.HasPrefix(key, "dm:")
	var topic *WebChatTopic
	// capabilities tells the client what the caller may do in a topic
	// (chatThreadAccess), so the composer can show a read-only state before
	// a send; canPost is its post action, kept as an alias for one release.
	// Both are left out for a DM.
	var canPost *bool
	var capabilities *ChatAccess
	if isDM {
		// A DM is the caller's own record: a token needs inbox:read.
		token, ok := s.requireChatSelector(w, r, permInboxRead)
		if !ok {
			return
		}
		if !validDMKey(key) {
			BadRequest(w, "invalid DM key format")
			return
		}
		if !isDMParticipant(key, user.ID()) {
			// Answered as a missing thread; the reason is logged.
			logReferenceRefused(ctx, logging.RequestPath(r), "caller is not a participant of this DM", user)
			NotFound(w, "Thread")
			return
		}
		if !s.authorizeChatTokenConversation(w, r, token, permInboxRead, key, "", chatRefuseNotFound) {
			return
		}
	} else {
		if wcs == nil {
			writeJSON(w, http.StatusOK, chatHistoryResponse{Messages: []store.Message{}})
			return
		}
		// A missing thread, and one whose project the caller may not read,
		// both answer "Thread not found"; the resolver logs the denial.
		var project *store.Project
		var rerr *chatReadError
		if topic, project, rerr = s.authorizeChatThreadRead(r, wcs, key); rerr != nil {
			rerr.writeHistory(w)
			return
		}
		// What the caller may do in the thread (ptone/scion#5519):
		// authorizeChatThreadRead above decides read and the not-found
		// answer; chatThreadAccess adds the actions behind _capabilities and
		// canPost, reusing that read decision (readAllowed) instead of
		// checking project read again.
		access, err := s.chatThreadAccess(ctx, user, chatThreadRef{Key: key, Project: project, readAllowed: true})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if !access.Can(ChatActionRead) {
			// Unreachable today: authorizeChatThreadRead above already
			// answers a missing authz service as not found. Kept as defence
			// in depth, so a resolver without a read action still answers
			// the thread as missing, like any refused read.
			NotFound(w, "Thread")
			return
		}
		allowed := access.Can(ChatActionPost)
		canPost = &allowed
		capabilities = &access
	}

	// Parse query params.
	q := r.URL.Query()
	limit := 50
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}

	// The history selector: the web chat's channel (every channel for a
	// project visitor's own DM) plus the conversation-ID match from
	// resolveChatReadTarget.
	target, rerr := s.resolveChatReadTarget(ctx, wcs, key, topic, GetIdentityFromContext(ctx))
	if rerr != nil {
		// A never-used DM (chatReadAbsent) is an empty page.
		rerr.writeHistory(w)
		return
	}
	filter := target.Filter
	filter.ExcludeTypes = append(filter.ExcludeTypes, messages.TypeReaction, messages.TypeReactionNotice)
	// historyConvID is the conversation the page is listed by; reply
	// previews are matched against it.
	historyConvID := target.ConversationID
	// No history caller reads totalCount, and counting costs a scan of
	// the whole conversation on every page, so the page skips it
	// (ptone/scion#6571). The around jump derives both of its queries from
	// opts, so they skip it too.
	opts := store.ListOptions{
		Limit:          limit,
		SkipTotalCount: true,
		// Keyset pagination cursor. The client sends the opaque `nextCursor`
		// from the previous page back as `cursor` (see chat-thread.ts
		// fetchHistoryV2); reading any other parameter name silently drops it
		// and every page returns the newest messages again (#1027).
		Cursor: q.Get("cursor"),
	}

	var result *store.ListResult[store.Message]
	if aroundID := q.Get("around"); aroundID != "" {
		// Every anchor that cannot be shown here (no such message, one
		// purged by chat retention or deleted, one in another
		// conversation) gets the same not-found response, with code
		// message_unavailable so the web can say so (design chat message
		// retention §8.3); the response does not tell them apart.
		if _, err := uuid.Parse(aroundID); err != nil {
			writeAroundMessageUnavailable(w)
			return
		}
		anchor, err := s.store.GetMessage(ctx, aroundID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAroundMessageUnavailable(w)
			} else {
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch message", nil)
			}
			return
		}
		if (filter.Channel != "" && anchor.Channel != filter.Channel) ||
			filter.ConversationID == "" || anchor.ConversationID != filter.ConversationID ||
			isReactionRowType(anchor.Type) {
			writeAroundMessageUnavailable(w)
			return
		}

		olderLimit := limit / 2
		newerLimit := limit - olderLimit - 1
		older := &store.ListResult[store.Message]{}
		if olderLimit > 0 {
			olderFilter := filter
			olderFilter.Before = anchor.CreatedAt
			olderOpts := opts
			olderOpts.Cursor = ""
			olderOpts.Limit = olderLimit
			older, err = s.store.ListMessages(ctx, olderFilter, olderOpts)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch messages", nil)
				return
			}
		}

		newer := &store.ListResult[store.Message]{}
		if newerLimit > 0 {
			newerFilter := filter
			newerFilter.After = anchor.CreatedAt
			newerOpts := opts
			newerOpts.Cursor = ""
			newerOpts.Limit = newerLimit
			newerOpts.SortDir = "asc"
			newer, err = s.store.ListMessages(ctx, newerFilter, newerOpts)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch messages", nil)
				return
			}
		}

		items := make([]store.Message, 0, len(older.Items)+1+len(newer.Items))
		for i := len(newer.Items) - 1; i >= 0; i-- {
			items = append(items, newer.Items[i])
		}
		items = append(items, *anchor)
		items = append(items, older.Items...)
		result = &store.ListResult[store.Message]{
			Items:      items,
			NextCursor: older.NextCursor,
		}
	} else {
		var err error
		result, err = s.store.ListMessages(ctx, filter, opts)
		if err != nil {
			// Caller error such as a malformed ?cursor (store.ErrInvalidInput)
			// is a 400, not a server failure (ptone/scion#1957).
			if errors.Is(err, store.ErrInvalidInput) {
				writeErrorFromErr(w, err, "")
				return
			}
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch messages", nil)
			return
		}
	}

	page := s.chatHistoryPage(ctx, wcs, key, historyConvID, result, canPost)
	// What the caller may do in a topic (chatThreadAccess, above); nil for a
	// DM. The starred-only variant has no composer and carries none.
	page.Capabilities = capabilities
	page.Retention = s.chatHistoryRetentionMarker(ctx, result, historyConvID, topic)
	writeJSON(w, http.StatusOK, page)
}

// chatHistoryPage enriches one page of conversation history for the
// response: attachment metadata, the extension data (reply-to, edited,
// deleted; a deleted message's text is stripped), reply previews of this
// conversation's messages and the viewer's artifact references. Ordinary
// history and the starred-only variant (handleStarredHistory) share it,
// so the filtered page carries everything a normal page does.
func (s *Server) chatHistoryPage(ctx context.Context, wcs WebChatStore, key, historyConvID string, result *store.ListResult[store.Message], canPost *bool) chatHistoryResponse {
	if result.Items == nil {
		result.Items = []store.Message{}
	}

	// W7: Enrich messages with attachment metadata using a single batch
	// query (R3 — avoids N+1 per-message queries on history pages).
	var messageAttachments map[string][]AttachmentRef
	if wcs != nil && len(result.Items) > 0 {
		msgIDs := make([]string, len(result.Items))
		for i, msg := range result.Items {
			msgIDs[i] = msg.ID
		}
		batchAttachments, err := wcs.GetAttachmentsByMessages(ctx, msgIDs)
		if err == nil && len(batchAttachments) > 0 {
			messageAttachments = make(map[string][]AttachmentRef, len(batchAttachments))
			for msgID, attachments := range batchAttachments {
				refs := make([]AttachmentRef, 0, len(attachments))
				for _, a := range attachments {
					refs = append(refs, AttachmentRef{
						ID:       a.ID,
						Name:     a.Filename,
						MimeType: a.MimeType,
						Size:     a.Size,
					})
				}
				messageAttachments[msgID] = refs
			}
		}
		// Attachments stored as artifacts are bound to their message's
		// scope; history lists both stores.
		messageAttachments = s.mergeArtifactAttachments(ctx, msgIDs, messageAttachments)
	}

	// Phase-3: Enrich messages with extension data (reply-to, edited, deleted)
	// and generate reply previews using a single batch query.
	var messageExtensions map[string]*WebChatMessageExt
	var replyPreviews map[string]chatReplyPreview
	var visibleRefMsgs map[string]*store.Message
	// extsKnown records that the extension rows were read, so
	// messageExtensions tells which messages are soft-deleted.
	extsKnown := false
	if wcs != nil && len(result.Items) > 0 {
		msgIDs2 := make([]string, len(result.Items))
		for i, msg := range result.Items {
			msgIDs2[i] = msg.ID
		}
		exts, err := wcs.GetMessageExts(ctx, msgIDs2)
		extsKnown = err == nil
		if err == nil && len(exts) > 0 {
			messageExtensions = exts

			// Strip content from soft-deleted messages so the original
			// text is not leaked to clients over the wire.
			for i := range result.Items {
				if ext, ok := messageExtensions[result.Items[i].ID]; ok && ext.DeletedAt != nil {
					result.Items[i].Msg = ""
				}
			}

			// Collect referenced message IDs for reply previews.
			replyToIDs := make([]string, 0, len(exts))
			for _, ext := range exts {
				if ext.ReplyToID != "" {
					replyToIDs = append(replyToIDs, ext.ReplyToID)
				}
			}
			if len(replyToIDs) > 0 {
				// Also fetch extensions for the referenced messages so
				// we can detect deleted reply parents.
				replyExts, replyExtsErr := wcs.GetMessageExts(ctx, replyToIDs)
				if replyExtsErr != nil {
					slog.Warn("chat v2 reply preview extension lookup failed", "key", key, "error", replyExtsErr)
				}

				refMsgs, refErr := s.store.GetMessagesByIDs(ctx, replyToIDs)
				if refErr == nil {
					replyPreviews = make(map[string]chatReplyPreview, len(replyToIDs))
					visibleRefMsgs = make(map[string]*store.Message, len(replyToIDs))
					// A reply target that no longer exists (removed by
					// chat retention or any other hard delete) gets a
					// preview marked unavailable, so the client can show
					// a muted quote instead of dropping it.
					for _, id := range replyToIDs {
						if _, ok := refMsgs[id]; !ok {
							replyPreviews[id] = chatReplyPreview{
								MessageID:   id,
								Content:     chatReplyUnavailablePreview,
								Unavailable: true,
							}
						}
					}
					for id, refMsg := range refMsgs {
						// A preview shows only a message of this
						// conversation, also for reply rows stored
						// before the send-time check existed.
						if !sameConversation(refMsg, historyConvID) {
							continue
						}
						visibleRefMsgs[id] = refMsg
						content := refMsg.Msg
						// If the referenced message is deleted, show
						// "[deleted]" instead of leaking the original text.
						if replyExts != nil {
							if rExt, ok := replyExts[id]; ok && rExt.DeletedAt != nil {
								content = "[deleted]"
							}
						}
						// No text: an attachment-only message. (A deleted
						// message has no text either, but its extension
						// row marked it above; if that lookup failed, its
						// text is gone all the same.)
						if content == "" {
							content = chatAttachmentOnlyPreview
						}
						if content != "[deleted]" && len([]rune(content)) > 100 {
							content = string([]rune(content)[:100]) + "..."
						}
						replyPreviews[id] = chatReplyPreview{
							MessageID:  id,
							SenderName: refMsg.Sender,
							Content:    content,
						}
					}
				}
			}
		}
	}

	// Artifact references, resolved for this viewer under their own
	// credential: an unreadable one carries no title, version or owner.
	// When the recorded references cannot be read, no message carries
	// any and every queried message is listed as unavailable instead, so
	// the client does not show them as having none (ptone/scion#4295).
	var messageArtifacts map[string][]chatArtifactRef
	var messageArtifactsUnavailable []string
	if len(result.Items) > 0 {
		msgIDs := make([]string, 0, len(result.Items))
		for _, msg := range result.Items {
			if !chatHistoryMessageDeleted(msg, messageExtensions, extsKnown) { // soft-deleted messages show no references
				msgIDs = append(msgIDs, msg.ID)
			}
		}
		var unavailable bool
		messageArtifacts, unavailable = s.messageArtifactViews(ctx, msgIDs)
		if unavailable {
			messageArtifactsUnavailable = msgIDs
		}
	}

	s.noteMessageReactions(ctx, GetIdentityFromContext(ctx), result.Items)

	deletedAgents := chatHistoryDeletedAgentIDs(ctx, s.store, result.Items, visibleRefMsgs)
	var deletedAgentIDs []string
	if len(deletedAgents) > 0 {
		deletedAgentIDs = make([]string, 0, len(deletedAgents))
		for id := range deletedAgents {
			deletedAgentIDs = append(deletedAgentIDs, id)
		}
		slices.Sort(deletedAgentIDs)
		for id, preview := range replyPreviews {
			if refMsg := visibleRefMsgs[id]; refMsg != nil && strings.HasPrefix(refMsg.Sender, "agent:") && deletedAgents[refMsg.SenderID] {
				preview.SenderDeleted = true
				replyPreviews[id] = preview
			}
		}
	}

	resp := chatHistoryResponse{
		Messages:                    result.Items,
		NextCursor:                  result.NextCursor,
		TotalCount:                  result.TotalCount,
		CanPost:                     canPost,
		MessageAttachments:          messageAttachments,
		MessageArtifacts:            messageArtifacts,
		MessageArtifactsUnavailable: messageArtifactsUnavailable,
		MessageExtensions:           messageExtensions,
		ReplyPreviews:               replyPreviews,
		DeletedAgentIDs:             deletedAgentIDs,
	}
	s.addDecisionHistoryViews(ctx, &resp)
	return resp
}

// chatHistoryDeletedAgentIDs returns the set of agent sender IDs referenced by
// items or refMsgs whose agent record is deleted (soft-deleted or absent).
// On a store read failure it logs a warning and returns nil so a transient
// error never mislabels live agents as deleted.
func chatHistoryDeletedAgentIDs(
	ctx context.Context,
	st store.Store,
	items []store.Message,
	refMsgs map[string]*store.Message,
) map[string]bool {
	if st == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	add := func(sender, senderID string) {
		if senderID == "" || !strings.HasPrefix(sender, "agent:") {
			return
		}
		if _, ok := seen[senderID]; ok {
			return
		}
		seen[senderID] = struct{}{}
		ids = append(ids, senderID)
	}
	for i := range items {
		add(items[i].Sender, items[i].SenderID)
	}
	for _, refMsg := range refMsgs {
		if refMsg != nil {
			add(refMsg.Sender, refMsg.SenderID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	agents, err := st.GetAgentsByIDsIncludingDeleted(ctx, ids)
	if err != nil {
		slog.Warn("chat history: batched sender-agent read failed",
			"agents", len(ids), "error", err)
		return nil
	}
	deleted := make(map[string]bool)
	for _, id := range ids {
		if agentPeerDeleted(agents[id]) {
			deleted[id] = true
		}
	}
	if len(deleted) == 0 {
		return nil
	}
	return deleted
}

// ---------------------------------------------------------------------------
// Inter-Agent Messages
// ---------------------------------------------------------------------------

// handleConversationInteragent handles GET /api/v1/chat/conversations/{key}/interagent.
// Returns inter-agent messages exchanged by the DM agent with other agents,
// optionally scoped to a time range. Only valid for agent DMs.
func (s *Server) handleConversationInteragent(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	q := r.URL.Query()
	messageID := q.Get("messageId")

	// Only agent DMs are supported.
	if !strings.HasPrefix(key, "dm:agent:") {
		if messageID != "" {
			NotFound(w, "Message")
			return
		}
		writeJSON(w, http.StatusOK, interagentResponse{Messages: []interagentEntry{}})
		return
	}
	if !validDMKey(key) {
		BadRequest(w, "invalid DM key format")
		return
	}
	if !isDMParticipant(key, user.ID()) {
		Forbidden(w)
		return
	}

	// Extract the agent UUID from the DM key.
	agentID := parseAgentDMKey(key)
	if agentID == "" {
		if messageID != "" {
			NotFound(w, "Message")
			return
		}
		writeJSON(w, http.StatusOK, interagentResponse{Messages: []interagentEntry{}})
		return
	}

	ctx := r.Context()

	// Look up the agent to get its slug — needed for matching legacy
	// messages where SenderID was not populated (only the Sender text
	// field like "agent:<slug>" was set).
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil || agent == nil {
		if messageID != "" {
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				writeStoreErr(w, err, "Agent")
				return
			}
			NotFound(w, "Message")
			return
		}
		writeJSON(w, http.StatusOK, interagentResponse{Messages: []interagentEntry{}})
		return
	}

	// Enforce agent management authorization. The DM-participant check
	// above verifies the caller occupies a user slot in the DM key;
	// this additionally verifies the caller has attach (management)
	// capability on the agent resource, which is required for viewing
	// inter-agent exchanges (design §7: DM participation alone is
	// insufficient for cross-project observation). ActionAttach matches
	// the management gate used by authorizeAgentLifecycle.
	if !s.authorize(w, r, agentResource(agent), ActionAttach) {
		return
	}

	if messageID != "" {
		msg, err := s.store.GetMessage(ctx, messageID)
		if err != nil {
			writeStoreErr(w, err, "Message")
			return
		}
		if !interagentMessageInvolvesAgent(msg, agent) {
			NotFound(w, "Message")
			return
		}
		entry := s.toInteragentEntry(ctx, user.ID(), msg, false, nil)
		writeJSON(w, http.StatusOK, interagentResponse{Messages: []interagentEntry{entry}})
		return
	}

	// Parse optional time-range bounds.
	var after, before time.Time
	if v := q.Get("after"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			after = t
		}
	}
	if v := q.Get("before"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			before = t
		}
	}

	limit := 200
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}

	// The response carries no total, so neither query counts.
	opts := store.ListOptions{
		Limit:          limit,
		SkipTotalCount: true,
	}

	// Query 1: messages where the DM agent's UUID appears in sender_id
	// or recipient_id. No ProjectID filter: the agent UUID is globally
	// unique, and cross-project inter-agent messages are stored under
	// the recipient's project. Filtering by the DM agent's project
	// would drop every message sent to agents in other projects.
	filter := store.MessageFilter{
		ParticipantID: agentID,
		Before:        before,
		After:         after,
		ExcludeTypes:  []string{messages.TypeReaction, messages.TypeReactionNotice},
	}

	result, err := s.store.ListMessages(ctx, filter, opts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch inter-agent messages", nil)
		return
	}

	// Query 2 (backward-compat): messages where the agent was the sender
	// but sender_id was empty (legacy CLI-originated messages stored the
	// slug in the Sender text field only). This catches the "sent-by"
	// direction that ParticipantID misses for older data.
	agentSender := "agent:" + agent.Slug
	senderFilter := store.MessageFilter{
		ProjectID:    agent.ProjectID,
		Sender:       agentSender,
		Before:       before,
		After:        after,
		ExcludeTypes: []string{messages.TypeReaction, messages.TypeReactionNotice},
	}
	senderResult, err := s.store.ListMessages(ctx, senderFilter, opts)
	if err != nil {
		// Non-fatal: proceed with the first query's results.
		slog.Error("Failed to fetch sender-based inter-agent messages", "error", err)
		senderResult = &store.ListResult[store.Message]{}
	}

	// Merge and deduplicate by message ID, keeping only agent-to-agent
	// messages (both sender and recipient are agents).
	//
	// #1687: Wire ClassifyLegacyViewQuery so cross-project messages are
	// returned only when the viewer is a conversation participant. For
	// canonical (cross-project) rows, strip the body if the viewer has
	// no participant relationship with the message's conversation.
	// A row whose provenance stamps name different projects but which has
	// no conversation ID cannot be checked, so its body is stripped too.
	seen := make(map[string]bool, len(result.Items))
	candidates := make([]store.Message, 0, len(result.Items)+len(senderResult.Items))
	addCandidate := func(m store.Message) {
		if !interagentMessageInvolvesAgent(&m, agent) {
			return
		}
		if seen[m.ID] {
			return
		}
		seen[m.ID] = true
		candidates = append(candidates, m)
	}
	for _, m := range result.Items {
		addCandidate(m)
	}
	for _, m := range senderResult.Items {
		addCandidate(m)
	}

	slices.SortFunc(candidates, func(a, b store.Message) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	viewerID := user.ID()
	allowedByConv := make(map[string]bool)
	entries := make([]interagentEntry, len(candidates))
	for i := range candidates {
		entries[i] = s.toInteragentEntry(ctx, viewerID, &candidates[i], true, allowedByConv)
	}

	writeJSON(w, http.StatusOK, interagentResponse{Messages: entries})
}

const interagentPreviewRunes = 300

// interagentMessageInvolvesAgent reports whether m is an agent-to-agent
// message involving agent (either via canonical SenderID/RecipientID or via
// pre-SenderID legacy slug matching within the agent's project).
func interagentMessageInvolvesAgent(m *store.Message, agent *store.Agent) bool {
	if m == nil || agent == nil {
		return false
	}
	if isReactionRowType(m.Type) {
		return false
	}
	if !strings.HasPrefix(m.Sender, "agent:") || !strings.HasPrefix(m.Recipient, "agent:") {
		return false
	}
	if m.SenderID == agent.ID || m.RecipientID == agent.ID {
		return true
	}
	return m.SenderID == "" && m.Sender == "agent:"+agent.Slug && m.ProjectID == agent.ProjectID
}

func (s *Server) toInteragentEntry(
	ctx context.Context,
	viewerID string,
	m *store.Message,
	truncate bool,
	allowedByConv map[string]bool,
) interagentEntry {
	body := ""
	msgTruncated := false
	if s.interagentBodyVisible(ctx, viewerID, m, allowedByConv) {
		body = m.Msg
		if truncate && utf8.RuneCountInString(body) > interagentPreviewRunes {
			body = truncatePreview(body, interagentPreviewRunes)
			msgTruncated = true
		}
	}
	return interagentEntry{
		ID:                 m.ID,
		Sender:             m.Sender,
		Recipient:          m.Recipient,
		Msg:                body,
		MsgTruncated:       msgTruncated,
		CreatedAt:          m.CreatedAt,
		SenderProjectID:    m.SenderProjectID,
		RecipientProjectID: m.RecipientProjectID,
	}
}

// interagentBodyVisible reports whether viewerID may see the body of an
// inter-agent message row, memoizing per-conversation cross-project decisions
// in allowedByConv when non-nil.
func (s *Server) interagentBodyVisible(
	ctx context.Context,
	viewerID string,
	m *store.Message,
	allowedByConv map[string]bool,
) bool {
	switch {
	case isCrossProjectRow(m) && m.ConversationID == "":
		// No conversation to check participation against: fail closed.
		return false
	case ClassifyLegacyViewQuery(m) == LegacyViewCanonical && m.ConversationID != "":
		allowed, ok := allowedByConv[m.ConversationID]
		if !ok {
			decision := s.AuthorizeCrossProjectContentAccess(
				ctx, viewerID, m.ConversationID, ContentSurfaceInteragentView,
			)
			allowed = decision.Allowed
			if allowedByConv != nil {
				allowedByConv[m.ConversationID] = allowed
			}
		}
		return allowed
	default:
		return true
	}
}

// interagentResponse is the response for the interagent endpoint.
type interagentResponse struct {
	Messages []interagentEntry `json:"messages"`
}

type interagentEntry struct {
	ID                 string    `json:"id"`
	Sender             string    `json:"sender"`
	Recipient          string    `json:"recipient"`
	Msg                string    `json:"msg"`
	MsgTruncated       bool      `json:"msgTruncated,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	SenderProjectID    *string   `json:"senderProjectId,omitempty"`
	RecipientProjectID *string   `json:"recipientProjectId,omitempty"`
}

// ---------------------------------------------------------------------------
// Read Watermarks
// ---------------------------------------------------------------------------

// chatReadStateResponse is the GET /read payload. For a human-to-human DM it
// carries the peer's watermark so the sender can render "seen" on load,
// without waiting for the next read-state SSE event.
type chatReadStateResponse struct {
	ConversationKey       string `json:"conversationKey"`
	LastReadMessageID     string `json:"lastReadMessageId,omitempty"`
	PeerLastReadMessageID string `json:"peerLastReadMessageId,omitempty"`
	PeerLastReadAt        string `json:"peerLastReadAt,omitempty"`
}

// handleConversationRead handles GET and POST
// /api/v1/chat/conversations/{key}/read. POST advances the caller's read
// watermark; GET reports the caller's watermark and, for DMs, the peer's.
func (s *Server) handleConversationRead(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodPost, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, chatReadStateResponse{ConversationKey: key})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	isDM := strings.HasPrefix(key, "dm:")
	if !s.authorizeConversationAccess(w, r, wcs, key, user.ID(), chatConversationPermission(r.Method, key)) {
		return
	}

	if r.Method == http.MethodGet {
		s.writeConversationReadState(w, r, wcs, key, user.ID(), isDM)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body struct {
		MessageID string `json:"messageId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if body.MessageID == "" {
		ValidationError(w, "messageId is required", nil)
		return
	}

	existing, rsErr := wcs.GetReadState(ctx, user.ID(), key)
	hasExisting := rsErr == nil && existing != nil && existing.LastReadMessageID != ""

	// Fast path: re-marking with the already-current watermark is a no-op —
	// skip the message lookup and the write entirely.
	if hasExisting && existing.LastReadMessageID == body.MessageID {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	// The watermark must be a persisted message of this conversation:
	// clients must never set a client-local placeholder, and a message of
	// another conversation gets the same answer as a missing one.
	const watermarkNotInConversation = "messageId does not refer to a message in this conversation"
	targetMsg, err := s.store.GetMessage(ctx, body.MessageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ValidationError(w, watermarkNotInConversation, nil)
		} else {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to look up message", nil)
		}
		return
	}
	if targetMsg == nil {
		ValidationError(w, watermarkNotInConversation, nil)
		return
	}
	convID := ""
	if targetMsg.ConversationID != "" {
		convID, err = s.conversationIDForKey(ctx, wcs, key)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to look up message", nil)
			return
		}
	}
	if !sameConversation(targetMsg, convID) {
		logReferenceRefused(ctx, logging.RequestPath(r), "read marker is not a message of this conversation", user)
		ValidationError(w, watermarkNotInConversation, nil)
		return
	}
	// Monotonic: a stale advance must never roll the watermark backward;
	// ties break by ID, matching ListMessages' (CreatedAt, ID) ordering.
	if hasExisting {
		if currentMsg, curErr := s.store.GetMessage(ctx, existing.LastReadMessageID); curErr == nil && currentMsg != nil {
			newer := targetMsg.CreatedAt.After(currentMsg.CreatedAt) ||
				(targetMsg.CreatedAt.Equal(currentMsg.CreatedAt) && targetMsg.ID > currentMsg.ID)
			if !newer {
				writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
				return
			}
		}
	}

	if err := wcs.SetReadState(ctx, user.ID(), key, body.MessageID); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update read state", nil)
		return
	}

	// Tell the DM peer their message has been seen. Best-effort: a dropped
	// event only costs the sender a "seen" tick until their next reload.
	s.events.PublishChatReadStateEvent(ctx, key, user.ID(), body.MessageID)
	// Tell the reader's own sessions, so their unread count refreshes.
	s.events.PublishChatOwnStateChanged(ctx, key, user.ID(), body.MessageID, nil)

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// writeConversationReadState answers GET .../read. The peer fields are only
// populated for human-to-human DMs — agent DMs have no peer watermark, and a
// topic's read state is per-user with no single "peer" to report.
func (s *Server) writeConversationReadState(
	w http.ResponseWriter, r *http.Request, wcs WebChatStore, key, userID string, isDM bool,
) {
	ctx := r.Context()
	resp := chatReadStateResponse{ConversationKey: key}

	if rs, err := wcs.GetReadState(ctx, userID, key); err == nil && rs != nil {
		resp.LastReadMessageID = rs.LastReadMessageID
	}

	if isDM {
		for _, participantID := range dmUserParticipants(key) {
			if participantID == userID {
				continue
			}
			peerRS, err := wcs.GetReadState(ctx, participantID, key)
			if err != nil || peerRS == nil {
				continue
			}
			resp.PeerLastReadMessageID = peerRS.LastReadMessageID
			if !peerRS.LastReadAt.IsZero() {
				resp.PeerLastReadAt = peerRS.LastReadAt.UTC().Format(time.RFC3339Nano)
			}
			break
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// conversationRecentMessages returns up to limit of a conversation's most
// recent messages, newest first — the (created_at, id) DESC order
// ListMessages uses by default, the same order handleConversationRead's
// monotonic guard reasons in. It resolves the same filter
// handleConversationHistory and the DM list (nativeDMLastMessagesFromConversations) use so
// mark-unread sees the same message set the history view and the DM list's
// "last message" do.
//
// That equivalence is exact for DMs: an unresolved conversation returns
// (nil, nil) here, the same empty result history's DM branch returns.
func (s *Server) conversationRecentMessages(
	ctx context.Context, key string, isDM bool, wcs WebChatStore, limit int,
) ([]store.Message, error) {
	var filter store.MessageFilter
	if isDM {
		// Mention fan-out copies are excluded, matching nativeDMLastMessagesFromConversations —
		// chat-thread does not display them, so they must not count as the
		// "latest message" mark-unread reasons about.
		parts := strings.Split(key, ":")
		if len(parts) != 5 {
			return nil, fmt.Errorf("invalid DM key: %q", key)
		}
		conv, err := messaging.ResolveDMConversationForRead(ctx, s.store, s.messageLog, parts[1], parts[2], parts[3], parts[4])
		if err != nil {
			return nil, err
		}
		if conv == nil {
			// Never-used DM: matches nativeDMLastMessagesFromConversations' behaviour exactly.
			return nil, nil
		}
		filter = store.MessageFilter{
			Channel:        nativeDMMessageScope.Channel,
			ConversationID: conv.ConversationID,
			ExcludeTypes:   nativeDMMessageScope.ExcludeTypes,
		}
	} else {
		if wcs == nil {
			return nil, nil
		}
		topic, err := wcs.GetTopic(ctx, key)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		if topic == nil {
			return nil, nil
		}
		convResult := messaging.ResolveThreadConversationForRead(ctx, s.store, s.messageLog, key, topic.ProjectID,
			messaging.WithReadTopicLookup(wcs))
		if convResult == nil {
			return nil, nil
		}
		filter = store.MessageFilter{
			Channel:        "web",
			ConversationID: convResult.ConversationID,
			ExcludeTypes:   []string{messages.TypeReaction, messages.TypeReactionNotice},
		}
	}

	result, err := s.store.ListMessages(ctx, filter, store.ListOptions{Limit: limit, SkipTotalCount: true})
	if err != nil {
		return nil, err
	}
	return result.Items, nil
}

// handleConversationMarkUnread handles POST
// /api/v1/chat/conversations/{key}/unread. It is a dedicated, explicit
// action distinct from /read: it sets the caller's own read watermark
// backwards, on purpose, to the message immediately before the
// conversation's latest by (created_at, id) — the same order
// handleConversationRead's monotonic guard uses — or clears it entirely when
// there is only one message. It never touches anyone else's watermark, and
// it must never let /read's forward-only guard regress; a later POST to
// /read still only moves the watermark forward from wherever mark-unread
// left it.
//
// Authorization is identical to /read (authorizeConversationAccess): a
// conversation the caller cannot read cannot be marked unread either.
func (s *Server) handleConversationMarkUnread(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	isDM := strings.HasPrefix(key, "dm:")
	if !s.authorizeConversationAccess(w, r, wcs, key, user.ID(), permInboxWrite) {
		return
	}

	recent, err := s.conversationRecentMessages(ctx, key, isDM, wcs, 2)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to look up messages", nil)
		return
	}
	if len(recent) == 0 {
		ValidationError(w, "conversation has no messages", nil)
		return
	}

	// recent[0] is the latest message; recent[1] (if present) is the one
	// immediately before it. A single-message conversation has no
	// predecessor, so the watermark clears entirely — "never read".
	predecessor := ""
	if len(recent) > 1 {
		predecessor = recent[1].ID
	}

	if err := wcs.SetReadState(ctx, user.ID(), key, predecessor); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update read state", nil)
		return
	}

	// Multi-tab: the caller's other open tabs learn their own watermark moved
	// the same way a DM peer learns theirs did on /read — over the
	// ChatReadStateEvent, just fanned to the caller's own subject instead of
	// the other participant's. Same event type, same subject convention,
	// different recipient: not a new SSE event.
	s.events.PublishChatOwnReadStateEvent(ctx, key, user.ID(), predecessor)

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "lastReadMessageId": predecessor})
}

// authorizeConversationAccess authorizes the caller for a conversation key: a
// DM is reachable by its participants, a topic by anyone with read access to
// its project. It writes the error response itself and returns false when
// access is refused.
//
// A token also needs the self permission permissionID (empty for none) for
// the conversation (chatTokenMayUse): the selector is checked before any
// lookup and refused with 403; the conversation check is refused as a
// missing thread, as the route answers every caller it refuses.
//
// The read, mute and pin handlers all call this rather than each carrying a
// copy. They have to agree — you should not be able to mute a conversation you
// cannot read — and three copies of the same twenty lines agree only until
// someone edits one of them.
func (s *Server) authorizeConversationAccess(
	w http.ResponseWriter, r *http.Request, wcs WebChatStore, key, userID, permissionID string,
) bool {
	var token *ScopedUserIdentity
	if permissionID != "" {
		var ok bool
		if token, ok = s.requireChatSelector(w, r, permissionID); !ok {
			return false
		}
	}
	ctx := r.Context()
	audience, topic, err := chatKeyReadAudience(ctx, wcs, key)
	if err != nil {
		logChatStoreFault(ctx, slog.Default(), "chat conversation: topic lookup failed", key, err)
		InternalError(w)
		return false
	}
	if audience == chatAudienceParticipants {
		if !validDMKey(key) {
			BadRequest(w, "invalid DM key format")
			return false
		}
		if !isDMParticipant(key, userID) {
			logReferenceRefused(r.Context(), logging.RequestPath(r), "caller is not a participant of this DM", GetIdentityFromContext(r.Context()))
			NotFound(w, "Thread")
			return false
		}
		return s.authorizeChatTokenConversation(w, r, token, permissionID, key, "", chatRefuseNotFound)
	}

	if audience != chatAudienceProject {
		NotFound(w, "Thread")
		return false
	}
	project, err := s.store.GetProject(ctx, topic.ProjectID)
	if err != nil {
		// A missing project is answered as a missing thread, so the answer
		// reveals nothing; any other store error is the generic 500, with
		// the error in the server log only.
		if errors.Is(err, store.ErrNotFound) {
			logReferenceRefused(ctx, logging.RequestPath(r), "topic project lookup failed: "+err.Error(), GetIdentityFromContext(ctx))
			NotFound(w, "Thread")
			return false
		}
		logChatStoreFault(ctx, slog.Default(), "chat conversation: topic project lookup failed", key, err)
		InternalError(w)
		return false
	}
	// Mute, pin and read state are per-user settings on a conversation the
	// caller can read, so read access is the check; a caller without it gets
	// the same answer as for a missing thread.
	if !s.authorizeRead(w, r, projectResource(project), "Thread") {
		return false
	}
	return s.authorizeChatTokenConversation(w, r, token, permissionID, key, topic.ProjectID, chatRefuseNotFound)
}

// chatConversationPermission is the self permission a token needs on the
// read-state route of a conversation: none to read a topic's read state
// (project:read decides), inbox:read to read a DM's, and inbox:write to
// move either.
func chatConversationPermission(method, key string) string {
	if method != http.MethodGet {
		return permInboxWrite
	}
	if strings.HasPrefix(key, "dm:") {
		return permInboxRead
	}
	return ""
}

// handleConversationMute handles PUT /api/v1/chat/conversations/{key}/mute.
// Body: {"muted": bool}. A muted conversation is left out of the unread
// counts (the space rollups and GET /api/v1/chat/unread-count), and the
// caller's own sessions are told of the change on their read-state subject.
func (s *Server) handleConversationMute(w http.ResponseWriter, r *http.Request, key string) {
	s.handleConversationFlag(w, r, key, "muted", "mute", WebChatStore.SetMuted)
}

// handleConversationPin handles PUT /api/v1/chat/conversations/{key}/pin.
// Body: {"pinned": bool}. Pinned threads sort above the rest of their space.
func (s *Server) handleConversationPin(w http.ResponseWriter, r *http.Request, key string) {
	s.handleConversationFlag(w, r, key, "pinned", "pin", WebChatStore.SetPinned)
}

type conversationFlagSetter func(WebChatStore, context.Context, string, string, bool) error

func (s *Server) handleConversationFlag(
	w http.ResponseWriter,
	r *http.Request,
	key, field, action string,
	set conversationFlagSetter,
) {
	if r.Method != http.MethodPut {
		MethodNotAllowed(w, http.MethodPut)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	if !s.authorizeConversationAccess(w, r, wcs, key, user.ID(), permInboxWrite) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		BadRequest(w, "invalid request body")
		return
	}
	raw, ok := body[field]
	if !ok || strings.TrimSpace(string(raw)) == "null" {
		ValidationError(w, field+" is required", nil)
		return
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if err := set(wcs, r.Context(), user.ID(), key, value); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to update "+action+" state", nil)
		return
	}
	if field == "muted" {
		// Muting changes what the caller's unread count includes.
		s.events.PublishChatOwnStateChanged(r.Context(), key, user.ID(), "", &value)
	}

	writeJSON(w, http.StatusOK, map[string]bool{field: value})
}

// promoteResponse is the JSON response body for a successful DM promotion.
type promoteResponse struct {
	WebChatTopic
	PromotedFrom string `json:"promotedFrom"`
	MessageCount int    `json:"messageCount"`
}

// handleConversationPromote handles POST /api/v1/chat/conversations/{key}/promote.
// It promotes an agent DM conversation into a shared space thread, preserving
// all message history in place.
func (s *Server) handleConversationPromote(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	// 1. Auth: extract user. A token needs inbox:write.
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	// 2. Validate: must be a DM key
	if !strings.HasPrefix(key, "dm:") {
		writeError(w, http.StatusUnprocessableEntity, "NOT_A_DM",
			"only DM conversations can be promoted", nil)
		return
	}

	// 3. Validate: must be an agent DM (Phase 1 scope)
	agentID := parseAgentDMKey(key)
	if agentID == "" {
		writeError(w, http.StatusUnprocessableEntity, "HUMAN_DM_NOT_SUPPORTED",
			"only agent DM conversations can be promoted", nil)
		return
	}

	// 4. Auth: caller must be a DM participant
	if !isDMParticipant(key, user.ID()) {
		Forbidden(w)
		return
	}

	// 5. Resolve project from agent
	ctx := r.Context()
	projectID := resolveProjectFromDMKey(ctx, s, key)
	if projectID == "" {
		writeError(w, http.StatusUnprocessableEntity, "NO_PROJECT",
			"cannot determine project for this agent DM", nil)
		return
	}

	// 6. Auth: caller must have project access
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	// A token also needs inbox:write under the DM rule: the agent's project
	// inside its boundary and agent:read on the agent.
	if !s.authorizeChatTokenConversation(w, r, token, permInboxWrite, key, "", chatRefuseForbidden) {
		return
	}
	// Promotion moves the DM's messages into a new thread of the project,
	// so the caller must be able to create threads there (chatSpaceAccess).
	// Checked after the token's own checks, so a token refusal comes first.
	if access := s.chatSpaceAccess(ctx, user, project); !access.Can(ChatActionCreateThread) {
		logAuthzDenial(r, user, projectResource(project), ActionChatPost, access.postDenial.Reason)
		chatSendPostDenied(access.Reason).write(w)
		return
	}

	// 7. Acquire WebChatStore
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE",
			"Chat not available", nil)
		return
	}

	// 8. Parse and validate request body
	r.Body = http.MaxBytesReader(w, r.Body, 1048576)
	var body struct {
		Name           string `json:"name"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
		BadRequest(w, "invalid request body")
		return
	}

	// The agent supplies the default thread name and the thread's default
	// agent slug. Only a live agent's DM is promoted. The lookup error and
	// the refusal of a missing or soft-deleted agent are answered as
	// handleAddParticipant answers them: 404 "agent not found", or the
	// lookup error itself.
	agent, agentErr := s.store.GetAgent(ctx, agentID)
	if agentErr != nil {
		if errors.Is(agentErr, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "agent not found", nil)
			return
		}
		writeErrorFromErr(w, agentErr, "")
		return
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		writeError(w, http.StatusNotFound, "not_found", "agent not found", nil)
		return
	}

	// Default thread name: use agent's display name, or title-case slug
	if body.Name == "" {
		if agent.Name != "" {
			body.Name = agent.Name
		} else if agent.Slug != "" {
			body.Name = titleCase(agent.Slug)
		}
		if body.Name == "" {
			body.Name = "Promoted Thread"
		}
	}

	// Validate thread name
	if utf8.RuneCountInString(body.Name) > 100 {
		ValidationError(w, "thread name must be 100 characters or less", nil)
		return
	}
	if !threadNameRegexp.MatchString(body.Name) {
		ValidationError(w, "thread "+threadNameInvalidCharsMessage, nil)
		return
	}

	// 9. Check for in-flight dispatches
	dmConvID, err := s.conversationIDForKey(ctx, wcs, key)
	if err != nil {
		slog.ErrorContext(ctx, "direct conversation lookup failed",
			"dm_key", key, "error", err)
		writeError(w, http.StatusServiceUnavailable, "LOOKUP_FAILED",
			"unable to resolve DM conversation; retry", nil)
		return
	}
	pendingCount, err := wcs.CountPendingMessages(ctx, dmConvID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if pendingCount > 0 {
		writeError(w, http.StatusConflict, "IN_FLIGHT_MESSAGES",
			"agent has pending replies — try again in a few seconds", nil)
		return
	}

	// 10. Idempotency check: if DM has no messages left and a matching topic exists,
	// the promotion already succeeded.
	msgCount, err := wcs.CountMessages(ctx, dmConvID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if msgCount == 0 {
		// DM has no messages — check if promotion already happened
		topics, listErr := wcs.ListTopics(ctx, projectID)
		if listErr == nil {
			for _, t := range topics {
				if t.CreatedBy == user.ID() && t.Name == body.Name {
					writeJSON(w, http.StatusOK, promoteResponse{
						WebChatTopic: t,
						PromotedFrom: key,
						MessageCount: 0,
					})
					return
				}
			}
		}
	}

	// 11. Build topic struct. The default agent is stored as the agent
	// slug, as group create does (setGroupDefaultAgent); the ID is the
	// fallback when the agent has no slug.
	defaultAgent := agentID
	if agent.Slug != "" {
		defaultAgent = agent.Slug
	}
	topicID := uuid.New().String()
	now := time.Now().UTC()
	topic := WebChatTopic{
		ID:             topicID,
		ProjectID:      projectID,
		Name:           body.Name,
		DefaultAgent:   defaultAgent,
		DefaultAgentID: agentID, // review round 1 finding #4: agentID is already the UUID here
		CreatedBy:      user.ID(),
		CreatedByKind:  webchat.TopicCreatorUser,
		CreatedAt:      now,
		LastActivityAt: now,
	}

	// 11b. Resolve the direct conversation for the DM key — lookup only,
	// promotion must never CREATE a direct conversation.
	// INVARIANT U-TX-1: this is an ambient-pool call and MUST happen before
	// PromoteDM's BeginTx — at MaxOpenConns=1 it would deadlock inside the tx.
	var directConvID string
	directConv, convErr := s.store.GetConversationByExternalRef(ctx, "native", key)
	switch {
	case convErr == nil && directConv != nil:
		directConvID = directConv.ID
	case convErr == nil && directConv == nil:
		// GetConversationByExternalRef returns (nil, ErrNotFound) on miss,
		// never (nil, nil). If this is reached the contract changed — treat
		// it as a lookup failure rather than silently proceeding with "".
		slog.ErrorContext(ctx, "GetConversationByExternalRef returned nil conversation without error",
			"dm_key", key)
		writeError(w, http.StatusServiceUnavailable, "LOOKUP_FAILED",
			"unable to resolve DM conversation; retry", nil)
		return
	case errors.Is(convErr, store.ErrNotFound):
		// Pre-conversation-model hub — no direct conversation exists, OR the DM
		// was soft-deleted (which removes webchat_dm rows and sets
		// conversations.deleted_at). Refuse promotion with 404 unless a live
		// webchat_dm registry row exists for the caller and key.
		dms, dmErr := wcs.ListDMs(ctx, user.ID())
		if dmErr != nil {
			slog.ErrorContext(ctx, "DM registry lookup failed during promote",
				"dm_key", key, "error", dmErr)
			writeError(w, http.StatusServiceUnavailable, "LOOKUP_FAILED",
				"unable to resolve DM conversation; retry", nil)
			return
		}
		foundDM := false
		for _, dm := range dms {
			if dm.ConversationKey == key {
				foundDM = true
				break
			}
		}
		if !foundDM {
			NotFound(w, "Conversation")
			return
		}
	default:
		// Transient DB error, context deadline, pool timeout, etc.
		// Refusing is the recoverable direction: the user retries and gets
		// a correct promotion. Proceeding with "" would suppress arm 1,
		// move ~0 rows via arm 2, delete the DM registry, commit, and
		// return 200 — destroying the DM irrecoverably.
		slog.ErrorContext(ctx, "direct conversation lookup failed",
			"dm_key", key, "error", convErr)
		writeError(w, http.StatusServiceUnavailable, "LOOKUP_FAILED",
			"unable to resolve DM conversation; retry", nil)
		return
	}

	// 12. Execute atomic promotion
	result, err := wcs.PromoteDM(ctx, topic, PromoteKeys{
		DMKey:                key,
		DirectConversationID: directConvID,
	})
	if err != nil {
		// Check for name conflict (unique constraint violation).
		if isTopicNameConflict(err) {
			writeError(w, http.StatusConflict, "NAME_CONFLICT",
				"a thread with that name already exists in this space", nil)
			return
		}
		slog.ErrorContext(ctx, "promote DM failed", "error", err, "dmKey", key)
		writeError(w, http.StatusInternalServerError, "INTERNAL",
			"failed to promote conversation", nil)
		return
	}

	// 13. Provenance log — structured record tying the promoted thread back
	// to its source DM. No schema change; the HTTP response already returns
	// promotedFrom for the immediate caller (design §3.3).
	slog.InfoContext(ctx, "promoted_dm",
		"dm_key", key,
		"topic_id", result.ID,
		"conversation_id", result.ConversationID,
		"actor", user.ID(),
		"message_count", result.MessageCount,
	)

	// 14. Publish SSE events (outside transaction — best-effort)
	s.events.PublishChatTopicEvent(ctx, projectID, "created", *result)
	s.events.PublishDMPromotedEvent(ctx, key, *result)
	// Stars of the moved messages now belong to the new thread: the DM's
	// users refetch their collections (content-free, own subjects only).
	s.publishStarsChangedTo(ctx, dmUserParticipants(key))

	// 15. Return created topic
	writeJSON(w, http.StatusCreated, promoteResponse{
		WebChatTopic: *result,
		PromotedFrom: key,
		MessageCount: result.MessageCount,
	})
}

// titleCase converts a hyphen/underscore-separated slug to title case.
// e.g. "code-reviewer" → "Code Reviewer"
func titleCase(slug string) string {
	slug = strings.ReplaceAll(slug, "-", " ")
	slug = strings.ReplaceAll(slug, "_", " ")
	words := strings.Fields(slug)
	for i, w := range words {
		if len(w) > 0 {
			r, size := utf8.DecodeRuneInString(w)
			words[i] = string(unicode.ToUpper(r)) + w[size:]
		}
	}
	return strings.Join(words, " ")
}

// handleSpaceRead handles POST /api/v1/chat/spaces/{projectId}/read.
func (s *Server) handleSpaceRead(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	// Read state is written on the caller's behalf: a token needs
	// inbox:write for the space's project.
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	if !s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	topics, err := wcs.ListTopics(ctx, projectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list threads", nil)
		return
	}

	for _, t := range topics {
		if t.LastMessageID != "" {
			_ = wcs.SetReadState(ctx, user.ID(), t.ID, t.LastMessageID)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---------------------------------------------------------------------------
// Space Emoji
// ---------------------------------------------------------------------------

// handleSpaceEmoji handles PUT /api/v1/chat/spaces/{projectId}/emoji.
// Sets or clears the emoji icon for a space. The emoji is stored in the
// project's annotations map under the key "scion.dev/emoji".
func (s *Server) handleSpaceEmoji(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPut {
		MethodNotAllowed(w, http.MethodPut)
		return
	}

	ctx := r.Context()

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionUpdate) {
		return
	}

	var body struct {
		Emoji string `json:"emoji"`
	}
	if err := readJSON(r, &body); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Validate: max 24 bytes — a single emoji grapheme cluster can be long due to ZWJ sequences.
	if len(body.Emoji) > 24 {
		BadRequest(w, "Emoji value too long (max 24 bytes)")
		return
	}

	if project.Annotations == nil {
		project.Annotations = make(map[string]string)
	}

	if body.Emoji == "" {
		delete(project.Annotations, spaceEmojiAnnotationKey)
	} else {
		project.Annotations[spaceEmojiAnnotationKey] = body.Emoji
	}

	if err := s.store.UpdateProject(ctx, project); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	s.events.PublishProjectUpdated(ctx, project)

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---------------------------------------------------------------------------
// DM Endpoints
// ---------------------------------------------------------------------------

// nativeDMMessageScope is the message scope shared by every native DM
// "latest message" read: web channel only, mention fan-out copies excluded.
// It matches the history endpoint's scope, not the cross-channel activity
// watermark, which can point to an external message, a deleted message, or
// one moved into a promoted thread — none of which viewing the DM can
// acknowledge. Mention copies are excluded because chat-thread does not
// display them.
//
// conversationRecentMessages (mark-unread's "unread from what") and
// nativeDMLastMessagesFromConversations (the DM list's "unread compared to what") both build
// their filters from it, so a mention-exclusion fix cannot reach only one
// of them and let a mention row mask mark-unread's effect.
var nativeDMMessageScope = store.LatestMessageOptions{
	Channel:      "web",
	ExcludeTypes: []string{messages.TypeMention, messages.TypeReaction, messages.TypeReactionNotice},
}

// resolveDMConversations normalizes a slice of DM conversation keys to their
// canonical native external refs and batch-loads the corresponding
// conversations in a single store query. Invalid keys are logged and skipped.
func (s *Server) resolveDMConversations(ctx context.Context, keys []string) (map[string]string, map[string]*store.Conversation, error) {
	refByKey := make(map[string]string, len(keys))
	refs := make([]string, 0, len(keys))
	for _, key := range keys {
		parts := strings.Split(key, ":")
		if len(parts) != 5 {
			slog.Warn("chat dms: invalid DM key, listed without last message",
				"key", key, "error", fmt.Errorf("invalid DM key: %q", key))
			continue
		}
		ref, ok := messaging.DMReadExternalRef(s.messageLog, parts[1], parts[2], parts[3], parts[4])
		if !ok {
			continue
		}
		refByKey[key] = ref
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return refByKey, nil, nil
	}
	convs, err := s.store.GetConversationsByExternalRefs(ctx, "native", refs)
	if err != nil {
		return nil, nil, fmt.Errorf("DM conversations: %w", err)
	}
	return refByKey, convs, nil
}

// nativeDMLastMessagesFromConversations fetches the latest visible message for
// each key using a pre-resolved map from resolveDMConversations, avoiding a
// second GetConversationsByExternalRefs call.
func (s *Server) nativeDMLastMessagesFromConversations(ctx context.Context, keys []string, refByKey map[string]string, convs map[string]*store.Conversation) (map[string]*store.Message, error) {
	result := make(map[string]*store.Message, len(keys))
	if len(keys) == 0 || len(convs) == 0 {
		return result, nil
	}
	convIDs := make([]string, 0, len(keys))
	for _, key := range keys {
		ref, ok := refByKey[key]
		if !ok {
			continue
		}
		if conv := convs[ref]; conv != nil {
			convIDs = append(convIDs, conv.ID)
		}
	}
	if len(convIDs) == 0 {
		return result, nil
	}
	latest, err := s.store.LatestMessagesByConversationIDs(ctx, convIDs, nativeDMMessageScope)
	if err != nil {
		return nil, fmt.Errorf("latest DM conversation messages: %w", err)
	}
	for _, key := range keys {
		ref, ok := refByKey[key]
		if !ok {
			continue
		}
		conv := convs[ref]
		if conv == nil {
			continue
		}
		if msg := latest[conv.ID]; msg != nil {
			result[key] = msg
		}
	}
	return result, nil
}

// handleChatDMs handles GET /api/v1/chat/dms.
func (s *Server) handleChatDMs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	// DMs are the caller's own records: a token needs inbox:read, and
	// lists only the DMs it may read (chatTokenDMVisible).
	token, ok := s.requireChatSelector(w, r, permInboxRead)
	if !ok {
		return
	}

	lifecycleEnabled := s.experimentEnabled(experiments.ConversationLifecycle)
	archivedFilter, ok := parseArchivedFilter(w, r, lifecycleEnabled)
	if !ok {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeJSON(w, http.StatusOK, chatDMListResponse{DMs: []chatDMEntry{}})
		return
	}

	releaseDMs, ok := s.allowChatDMs(w, user.ID())
	if !ok {
		return
	}
	defer releaseDMs()

	dms, err := wcs.ListDMs(ctx, user.ID())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list DMs", nil)
		return
	}
	if token != nil {
		check := s.newSelfScopeCheck(ctx, token, permInboxRead)
		visible := dms[:0]
		for _, dm := range dms {
			if s.chatTokenDMVisible(ctx, token, check, dm.ConversationKey) {
				visible = append(visible, dm)
			}
		}
		dms = visible
	}

	// Batch-load linked native conversations (one query, shared with last-message
	// resolution below) to obtain conversationId and archivedAt for filtering and
	// response enrichment.
	allKeys := make([]string, 0, len(dms))
	for _, dm := range dms {
		allKeys = append(allKeys, dm.ConversationKey)
	}
	var refByKey map[string]string
	var convsByRef map[string]*store.Conversation
	if len(allKeys) > 0 {
		refByKey, convsByRef, err = s.resolveDMConversations(ctx, allKeys)
		if err != nil {
			if lifecycleEnabled && archivedFilter != store.ArchivedInclude {
				// Fail closed when archived filtering is active so archived
				// DMs cannot leak into exclude/only responses.
				writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to load DM conversations", nil)
				return
			}
			// When the lifecycle experiment is off or archived=include needs
			// no filtering, degrade as before: list DMs without conversation
			// or last-message enrichment.
			slog.Warn("chat dms: batched conversation read failed",
				"dms", len(allKeys), "error", err)
			refByKey = nil
			convsByRef = nil
		} else {
			filteredDMs := dms[:0]
			for _, dm := range dms {
				conv := convsByRef[refByKey[dm.ConversationKey]]
				isArchived := conv != nil && conv.ArchivedAt != nil
				switch archivedFilter {
				case store.ArchivedOnly:
					if !isArchived {
						continue
					}
				case store.ArchivedInclude:
					// keep all
				default: // store.ArchivedExclude
					if isArchived {
						continue
					}
				}
				filteredDMs = append(filteredDMs, dm)
			}
			dms = filteredDMs
		}
	}

	// Every per-DM lookup below is batched across the whole list, so the
	// request costs a constant number of store queries however many DMs the
	// caller has: one each for conversations (above), latest messages, user
	// peers, agent peers, and read states.
	keys := make([]string, 0, len(dms))
	var userPeerIDs, agentPeerIDs []string
	for _, dm := range dms {
		keys = append(keys, dm.ConversationKey)
		switch dm.PeerKind {
		case "user":
			userPeerIDs = append(userPeerIDs, dm.PeerID)
		case "agent":
			agentPeerIDs = append(agentPeerIDs, dm.PeerID)
		}
	}

	lastMessages, err := s.nativeDMLastMessagesFromConversations(ctx, keys, refByKey, convsByRef)
	if err != nil {
		slog.Warn("chat dms: batched last-message read failed",
			"dms", len(keys), "error", err)
		lastMessages = make(map[string]*store.Message)
	}

	// Peer enrichment is best effort, as it was per DM: a failed lookup
	// leaves the peer fields empty rather than failing the list.
	var peerUsers map[string]*store.User
	if len(userPeerIDs) > 0 {
		var err error
		if peerUsers, err = s.store.GetUsersByIDs(ctx, userPeerIDs); err != nil {
			slog.Warn("chat dms: batched peer-user read failed",
				"users", len(userPeerIDs), "error", err)
		}
	}
	var peerAgents map[string]*store.Agent
	peerAgentsOK := true
	if len(agentPeerIDs) > 0 {
		var err error
		// Including soft-deleted agents, as GetAgent does: a DM with a
		// deleted agent keeps showing that agent's name.
		if peerAgents, err = s.store.GetAgentsByIDsIncludingDeleted(ctx, agentPeerIDs); err != nil {
			peerAgentsOK = false
			slog.Warn("chat dms: batched peer-agent read failed",
				"agents", len(agentPeerIDs), "error", err)
		}
	}

	// Read state for the unread indicator and muted flag.
	readStates := make(map[string]WebChatReadState, len(keys))
	if len(keys) > 0 {
		states, err := wcs.GetReadStates(ctx, user.ID(), keys)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to fetch DM read state", nil)
			return
		}
		for _, rs := range states {
			readStates[rs.ConversationKey] = rs
		}
	}

	entries := make([]chatDMEntry, 0, len(dms))
	for _, dm := range dms {
		entry := chatDMEntry{
			ConversationKey: dm.ConversationKey,
			PeerID:          dm.PeerID,
			PeerKind:        dm.PeerKind,
			LastActivityAt:  dm.LastActivityAt,
		}
		if conv := convsByRef[refByKey[dm.ConversationKey]]; conv != nil {
			entry.ConversationID = conv.ID
			entry.ArchivedAt = conv.ArchivedAt
		}
		if lastMessage := lastMessages[dm.ConversationKey]; lastMessage != nil {
			entry.LastMessageID = lastMessage.ID
		}

		switch dm.PeerKind {
		case "user":
			if peerUser := peerUsers[dm.PeerID]; peerUser != nil {
				entry.PeerName = peerUser.DisplayName
				entry.PeerEmail = peerUser.Email
			}
		case "agent":
			if peerAgent := peerAgents[dm.PeerID]; peerAgent != nil {
				entry.PeerName = peerAgent.Name
				entry.PeerSlug = peerAgent.Slug
			}
			// Only a lookup that succeeded can say the agent is gone: a
			// failed one flags nothing. A DM with no peer ID was never looked
			// up, so it is not flagged either (the count keeps it too; see
			// chatDeletedAgentPeers).
			entry.PeerDeleted = peerAgentsOK && dm.PeerID != "" && agentPeerDeleted(peerAgents[dm.PeerID])
		}

		if rs, ok := readStates[dm.ConversationKey]; ok {
			entry.LastReadMessageID = rs.LastReadMessageID
			entry.Muted = rs.Muted
		}
		entry.HasUnread = entry.LastMessageID != "" && entry.LastMessageID != entry.LastReadMessageID

		entries = append(entries, entry)
	}

	writeJSON(w, http.StatusOK, chatDMListResponse{DMs: entries})
}

// ---------------------------------------------------------------------------
// Members Endpoint
// ---------------------------------------------------------------------------

// spaceMembersMaxAgents bounds how many agents the members endpoint will
// collect. It is a safety net against a runaway walk, set far above any
// realistic project; hitting it logs a warning and returns the agents
// collected so far.
var spaceMembersMaxAgents = 10000

// spaceMembersMessageRunes bounds the freeform agent status detail carried on
// each agent member entry (rendered only in the sidebar row tooltip).
const spaceMembersMessageRunes = 280

// handleSpaceMembers handles GET /api/v1/chat/spaces/{projectId}/members.
func (s *Server) handleSpaceMembers(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		NotFound(w, "Project")
		return
	}
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}

	// --- Read presence state ---
	useUserPresence := s.experimentEnabled(experiments.UserPresence)
	var userPresenceStates map[string]hubpresence.State
	var pm *PresenceManager
	if useUserPresence {
		w.Header().Set("Cache-Control", "no-store, private")
		if states, pErr := s.PresenceService().GetProjectStates(ctx, project.ID, false); pErr == nil {
			userPresenceStates = states
		} else {
			slog.Warn("chat members: failed to load user presence states", "project", project.ID, "error", pErr)
		}
	} else {
		s.mu.RLock()
		pm = s.presenceManager
		s.mu.RUnlock()
	}

	// --- Humans: list project members via role bindings (PM1) ---
	projectMembers, err := s.store.ListProjectMembers(ctx, project.ID)
	if err != nil {
		slog.Error("chat members: failed to list project members", "project", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list project members", nil)
		return
	}
	type uniqueMember struct {
		userID string
		role   string
	}
	uniqueMembers := make([]uniqueMember, 0, len(projectMembers))
	memberIDs := make([]string, 0, len(projectMembers))
	seen := make(map[string]bool, len(projectMembers))
	for _, m := range projectMembers {
		if m == nil || seen[m.UserID] {
			continue
		}
		seen[m.UserID] = true
		uniqueMembers = append(uniqueMembers, uniqueMember{userID: m.UserID, role: m.Role})
		memberIDs = append(memberIDs, m.UserID)
	}

	var usersByID map[string]*store.User
	if len(memberIDs) > 0 {
		usersByID, err = s.store.GetUsersByIDs(ctx, memberIDs)
		if err != nil {
			slog.Error("chat members: failed to load project member users", "project", project.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list project members", nil)
			return
		}
	}

	humans := make([]chatHumanMemberEntry, 0, len(uniqueMembers))
	for _, m := range uniqueMembers {
		u := usersByID[m.userID]
		if u == nil {
			continue
		}
		entry := chatHumanMemberEntry{
			ID:          u.ID,
			DisplayName: u.DisplayName,
			Email:       u.Email,
			AvatarURL:   sanitizeAvatarURL(u.AvatarURL),
			Role:        m.role,
		}
		if useUserPresence {
			if st, ok := userPresenceStates[u.ID]; ok {
				entry.PresenceState = string(st)
			}
		} else if pm != nil {
			entry.PresenceState = string(pm.GetState(u.ID))
		}
		humans = append(humans, entry)
	}

	if r.URL.Query().Get("include") == "humans" {
		writeJSON(w, http.StatusOK, chatMembersHumansResponse{
			Humans: humans,
		})
		return
	}

	// --- Agents: list agents for the project ---
	// Agent rows are gated on agent.list exactly as GET /api/v1/agents
	// gates them: project read alone shows the humans section only.
	agentsVisible, err := s.spaceMembersAgentsVisible(ctx, user, project.ID)
	if err != nil {
		slog.Error("chat members: failed to resolve agent list scope", "project", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to resolve agent list scope", nil)
		return
	}
	if !agentsVisible {
		writeJSON(w, http.StatusOK, chatMembersResponse{
			Humans: humans,
			Agents: []chatAgentMemberEntry{},
		})
		return
	}

	projectAgents, truncated, err := walkProjectAgentPages(ctx, s.store, project.ID, spaceMembersMaxAgents)
	if err != nil {
		// A client that has gone away is not a server failure, and nothing
		// can receive a response; stop quietly as the attach loop does.
		if errors.Is(err, context.Canceled) {
			return
		}
		slog.Error("chat members: failed to list project agents", "project", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list project agents", nil)
		return
	}
	if truncated {
		slog.Warn("chat members: agent list truncated at safety cap",
			"project", project.ID, "cap", spaceMembersMaxAgents)
	}
	// The attach checks below are one read-only evaluation phase for one
	// principal, so they share the request-local authorization input memo
	// (as ComputeCapabilitiesBatch does): the caller's principals, bindings
	// and access constraints load once instead of once per agent. Every
	// decision still runs, and is audited, individually.
	attachCtx := withAuthzInputMemo(ctx)
	harnessMemo := newHarnessTypeMemo()
	now := time.Now()
	seesDeletionDetail := callerSeesDeletionDetail(ctx)
	avatarsByID := resolveAvatarsForStoreAgents(ctx, s, projectAgents)
	agents := make([]chatAgentMemberEntry, 0, len(projectAgents))
	for i := range projectAgents {
		a := &projectAgents[i]
		// Each attach check reads the store and may write an audit record,
		// so stop once the client has gone rather than finishing the list.
		if ctx.Err() != nil {
			return
		}
		entry := chatAgentMemberEntry{
			ID:            a.ID,
			DisplayName:   a.Name,
			Slug:          a.Slug,
			Phase:         a.Phase,
			Activity:      a.Activity,
			SuspendReason: a.SuspendReason,
			Message:       truncatePreview(a.Message, spaceMembersMessageRunes),
			Deletion:      s.agentDeletionViewForCaller(ctx, a, now, seesDeletionDetail),
			Avatar:        avatarsByID[a.ID],
		}
		// Whether this viewer may open a terminal on this agent. The PTY
		// route gates on authorizeAgentLifecycle, which decides
		// ActionAttach for a user identity, so ask the same question here
		// rather than offering a control the server will refuse.
		entry.CanAttach = s.authzService.CheckAccess(
			attachCtx, user, agentResource(a), ActionAttach).Allowed
		if !isManagedAgentRuntime(a.Runtime) && a.DeletedAt.IsZero() &&
			agentinterrupt.IsHarnessInterruptible(s.effectiveAgentHarnessTypeMemo(ctx, a, harnessMemo)) {
			allowed, _, _ := s.authorizeAgentMessage(attachCtx, user, a, false)
			entry.CanInterrupt = allowed
		}
		switch {
		case !a.LastActivityEvent.IsZero():
			entry.LastActivityEvent = a.LastActivityEvent.UTC().Format(time.RFC3339)
		case !a.Updated.IsZero():
			entry.LastActivityEvent = a.Updated.UTC().Format(time.RFC3339)
		}
		agents = append(agents, entry)
	}

	writeJSON(w, http.StatusOK, chatMembersResponse{
		Humans: humans,
		Agents: agents,
	})
}

// spaceMembersAgentsVisible reports whether identity may see the agent rows
// of projectID in the space members list. It applies the same agent.list
// decision as GET /api/v1/agents: the project must be inside the resolved
// scope and must not be excluded by a project-scoped access constraint.
func (s *Server) spaceMembersAgentsVisible(ctx context.Context, identity Identity, projectID string) (bool, error) {
	scope, err := s.authzService.ResolveListScopes(ctx, identity, "agent.list")
	if err != nil {
		return false, err
	}
	if scope.Scopes.IsNone() || !scope.Scopes.Contains(projectID) {
		return false, nil
	}
	for _, excluded := range scope.ExcludedProjectIDs {
		if excluded == projectID {
			return false, nil
		}
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// User Preferences (Wave-2 extensions)
// ---------------------------------------------------------------------------

// handleChatUserPrefs handles GET|PUT /api/v1/chat/user-prefs.
// This is separate from the wave-1 handleChatPrefs (which handles per-agent
// visibility mode). This handles rail sort preferences.
func (s *Server) handleChatUserPrefs(w http.ResponseWriter, r *http.Request) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	// Rail prefs are the caller's own project-less record: a token needs
	// inbox:read to read them and inbox:write to write them, on a hub
	// boundary.
	permissionID := permInboxRead
	if r.Method == http.MethodPut {
		permissionID = permInboxWrite
	}
	token, ok := s.requireChatSelector(w, r, permissionID)
	if !ok {
		return
	}
	if !s.authorizeChatTokenProject(w, r, token, permissionID, "", chatRefuseForbidden) {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
		return
	}

	switch r.Method {
	case http.MethodGet:
		prefs, err := wcs.GetUserPrefs(ctx, user.ID())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to read preferences", nil)
			return
		}
		if prefs == nil {
			prefs = &WebChatUserPrefs{
				SpaceSortMode:  "activity",
				ThreadSortMode: "activity",
			}
		}
		writeJSON(w, http.StatusOK, prefs)

	case http.MethodPut:
		if !requireProfileWriter(w, r) {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1048576)
		var body struct {
			SpaceSortMode  string `json:"spaceSortMode"`
			SpaceOrder     string `json:"spaceOrder"`
			ThreadSortMode string `json:"threadSortMode"`
			ThreadOrder    string `json:"threadOrder"`
			ThreadGroups   string `json:"threadGroups"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			BadRequest(w, "invalid request body")
			return
		}

		validSortModes := map[string]bool{"activity": true, "alpha": true, "custom": true}
		if body.SpaceSortMode != "" && !validSortModes[body.SpaceSortMode] {
			ValidationError(w, "spaceSortMode must be activity, alpha, or custom", nil)
			return
		}
		validThreadSortModes := map[string]bool{"activity": true, "alpha": true, "custom": true}
		if body.ThreadSortMode != "" && !validThreadSortModes[body.ThreadSortMode] {
			ValidationError(w, "threadSortMode must be activity, alpha, or custom", nil)
			return
		}
		if body.ThreadOrder != "" && !json.Valid([]byte(body.ThreadOrder)) {
			BadRequest(w, "threadOrder must be valid JSON")
			return
		}
		if body.ThreadGroups != "" && !json.Valid([]byte(body.ThreadGroups)) {
			BadRequest(w, "threadGroups must be valid JSON")
			return
		}

		prefs := WebChatUserPrefs{
			UserID:         user.ID(),
			SpaceSortMode:  body.SpaceSortMode,
			SpaceOrder:     body.SpaceOrder,
			ThreadSortMode: body.ThreadSortMode,
			ThreadOrder:    body.ThreadOrder,
			ThreadGroups:   body.ThreadGroups,
		}
		if prefs.SpaceSortMode == "" {
			prefs.SpaceSortMode = "activity"
		}
		if prefs.ThreadSortMode == "" {
			prefs.ThreadSortMode = "activity"
		}

		if err := wcs.SetUserPrefs(ctx, user.ID(), prefs); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to save preferences", nil)
			return
		}
		writeJSON(w, http.StatusOK, prefs)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

// ---------------------------------------------------------------------------
// Typing & Presence (W5)
// ---------------------------------------------------------------------------

// handleConversationTyping handles POST /api/v1/chat/conversations/{key}/typing.
// Publishes an ephemeral typing event after authorizing conversation access
// and applying server-side throttling (one event per 4s per user per conversation).
func (s *Server) handleConversationTyping(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	// Typing is posted on the caller's behalf: a token needs inbox:write.
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	pm := s.presenceManager
	s.mu.RUnlock()

	// --- Authorize conversation access (W2 O3 deferred finding) ---
	isDM := strings.HasPrefix(key, "dm:")
	var projectID string
	if isDM {
		if !validDMKey(key) {
			BadRequest(w, "invalid DM key format")
			return
		}
		if !isDMParticipant(key, user.ID()) {
			Forbidden(w)
			return
		}
		if !s.authorizeChatTokenConversation(w, r, token, permInboxWrite, key, "", chatRefuseForbidden) {
			return
		}
		// No project fan-out for DMs — see the publish below.
	} else {
		// Topic key: look up topic to get project ID and check access.
		if wcs == nil {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		topic, err := wcs.GetTopic(ctx, key)
		if err != nil || topic == nil {
			NotFound(w, "Thread")
			return
		}
		projectID = topic.ProjectID
		project, err := s.store.GetProject(ctx, projectID)
		if err != nil {
			NotFound(w, "Project")
			return
		}
		if !s.authorize(w, r, projectResource(project), ActionRead) {
			return
		}
		if !s.authorizeChatTokenConversation(w, r, token, permInboxWrite, key, projectID, chatRefuseForbidden) {
			return
		}
	}

	// --- Server-side throttle: ignore if last typing from same user < 4s ---
	if s.typingThrottler != nil {
		if !s.typingThrottler.RecordTyping(key, user.ID()) {
			// Throttled — accept silently.
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
	} else if pm != nil {
		if !pm.RecordTyping(key, user.ID()) {
			// Throttled — accept silently.
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
	}

	// --- Publish ephemeral typing event ---
	displayName := user.DisplayName()
	if displayName == "" {
		displayName = user.Email()
	}
	evt := TypingEvent{
		ThreadID:    key,
		UserID:      user.ID(),
		DisplayName: displayName,
	}
	if projectID != "" {
		s.events.PublishRaw("project."+projectID+".chat.typing", evt)
	}
	if isDM {
		// A DM never reaches a project subject: only the two participants care,
		// and a project publish would both echo the typist their own indicator
		// (they subscribe to their own spaces) and leak a private conversation's
		// activity to the rest of the space. Fan out to the participants'
		// user-scoped subjects the same way DM messages do (see
		// EventPublisher.PublishMessage).
		for _, id := range dmUserParticipants(key) {
			if id == user.ID() {
				continue // don't echo the sender their own typing event
			}
			s.events.PublishRaw("user."+id+".chat.typing", evt)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleChatPresence handles POST /api/v1/chat/presence.
// Processes a heartbeat from the client, updating the in-memory presence map
// and publishing state transitions via SSE. Design §4.5.
func (s *Server) handleChatPresence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	if !requireProfileWriter(w, r) {
		return
	}
	// Presence is posted on the caller's behalf: a token needs inbox:write.
	if _, ok := s.requireChatSelector(w, r, permInboxWrite); !ok {
		return
	}

	// Parse optional projectIds from the body so we know which project
	// subjects to fan the presence transition out on.
	var body struct {
		ProjectIDs []string `json:"projectIds"`
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	if s.experimentEnabled(experiments.UserPresence) {
		var sessionGen int64
		if u, uErr := s.store.GetUser(r.Context(), user.ID()); uErr == nil && u != nil {
			sessionGen = u.SessionGeneration
		}
		res, err := s.PresenceService().UpsertLease(r.Context(), user.ID(), "legacy-chat", store.PresenceStateActive, sessionGen)
		if err != nil {
			if errors.Is(err, hubpresence.ErrUserNotActive) {
				Forbidden(w)
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to update presence", nil)
			return
		}
		if res.Disabled {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "state": "disabled"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	s.mu.RLock()
	pm := s.presenceManager
	s.mu.RUnlock()

	if pm == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	displayName := user.DisplayName()
	if displayName == "" {
		displayName = user.Email()
	}

	pm.Heartbeat(r.Context(), user.ID(), displayName, s.chatPresenceProjects(r.Context(), GetIdentityFromContext(r.Context()), body.ProjectIDs))

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// chatPresenceProjects returns the projects a presence heartbeat fans out
// on: the named projects the caller can read (project:read), each once, in
// the order named. A project the caller cannot read, or one that does not
// exist, is left out, and the heartbeat still counts for the rest. At most
// chatVisibleSpacesMaxProjects distinct IDs are considered, the most spaces
// the chat rail lists.
func (s *Server) chatPresenceProjects(ctx context.Context, identity Identity, ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		if len(seen) >= chatVisibleSpacesMaxProjects {
			break
		}
		seen[id] = true
		project, err := s.store.GetProject(ctx, id)
		if err != nil {
			continue
		}
		if !s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionRead).Allowed {
			continue
		}
		out = append(out, id)
	}
	return out
}

// handleChatSearch handles GET /api/v1/chat/search.
// Searches chat messages with optional scoping by project or conversation.
//
// Query params:
//   - q: search text (required, minimum 2 characters)
//   - projectId: scope to a single project (optional)
//   - key: scope to a single conversation (optional)
//   - limit: max results (default 50, max 200)
//   - cursor: keyset pagination cursor (optional)
func (s *Server) handleChatSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()
	q := r.URL.Query()

	// Validate query first (before any store access).
	query := strings.TrimSpace(q.Get("q"))
	if query == "" {
		ValidationError(w, "q is required", nil)
		return
	}
	termLen := len([]rune(query))
	if termLen < 2 {
		ValidationError(w, "q must be at least 2 characters", nil)
		return
	}
	if termLen > ChatSearchMaxQueryRunes {
		ValidationError(w, fmt.Sprintf("q must be at most %d characters", ChatSearchMaxQueryRunes), nil)
		return
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		writeJSON(w, http.StatusOK, chatSearchResponse{Results: []ChatSearchResult{}})
		return
	}

	// Parse limit and scoping before acquiring the gate so the search key
	// reflects the effective request parameters (for joining identical
	// in-flight searches).
	limit := 50
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	projectID := q.Get("projectId")
	conversationKey := q.Get("key")
	cursor := q.Get("cursor")

	keyProjectID := projectID
	if conversationKey != "" {
		keyProjectID = ""
	}
	canJoin := true
	credentialID := ""
	if token := chatToken(ctx); token != nil {
		credentialID = token.CredentialID()
		if credentialID == "" {
			// Synthetic UAT without a credential ID: do not share results
			// across potentially differently scoped tokens.
			canJoin = false
		}
	}
	searchKey := chatSearchKey{
		query:           query,
		conversationKey: conversationKey,
		projectID:       keyProjectID,
		cursor:          cursor,
		limit:           limit,
		credentialID:    credentialID,
	}

	// Gate before cost (design v3 section 9 item 7): after authentication
	// and the validation of q, before project enumeration and the query.
	// A new search from the same principal either joins an identical
	// in-flight search or preempts a different one; if another principal
	// holds the hub-wide cap, the caller gets 429 immediately.
	shape := chatSearchShape{
		backend:   chatSearchBackend(wcs),
		path:      "like",
		scope:     chatSearchScope(conversationKey, projectID),
		termLen:   termLen,
		hasCursor: cursor != "",
	}
	searchStart := time.Now()
	var (
		flight *searchFlight
		finish func(*chatSearchFlightResult)
	)
	for {
		var status searchAcquireStatus
		flight, status, finish = s.chatSearchGateFor(wcs).acquire(ctx, user.ID(), searchKey, canJoin)
		switch status {
		case searchAcquired:
			// We own the flight and hold a gate slot.
		case searchJoined:
			select {
			case <-flight.done:
				finish(nil)
			case <-ctx.Done():
				finish(nil)
				return
			}
			if flight.result != nil {
				if flight.result.preempted {
					if r.Context().Err() == nil {
						writeChatSearchPreempted(w)
					}
					return
				}
				if flight.result.canceled {
					if r.Context().Err() != nil {
						return
					}
					continue
				}
				if flight.result.write != nil {
					if r.Context().Err() == nil {
						flight.result.write(w)
					}
					return
				}
			}
			if flight.preempted.Load() {
				if r.Context().Err() == nil {
					writeChatSearchPreempted(w)
				}
				return
			}
			// The flight we joined exited early without a shareable result
			// (e.g. an auth or validation check); retry on our own.
			if r.Context().Err() != nil {
				return
			}
			continue
		case searchBusy:
			s.recordChatSearchBusy(ctx, shape)
			writeChatSearchBusy(w)
			return
		case searchPreempted:
			shape.outcome = chatSearchOutcomePreempted
			shape.duration = time.Since(searchStart)
			s.recordChatSearch(ctx, slog.Default(), shape)
			if r.Context().Err() == nil {
				writeChatSearchPreempted(w)
			}
			return
		case searchCanceled:
			shape.outcome = chatSearchOutcomeCanceled
			shape.duration = time.Since(searchStart)
			s.recordChatSearch(ctx, slog.Default(), shape)
			return
		}
		break
	}
	var flightRes *chatSearchFlightResult
	defer func() {
		finish(flightRes)
	}()

	// The time limit starts with the gate slot and covers project
	// enumeration, the store call and the DM post-filters (design v4 6.2,
	// erratum E1), so a search ends within the limit from the caller's side.
	// SQLite is interrupted when searchCtx ends; Postgres runs under SET
	// LOCAL statement_timeout derived from the same deadline.
	searchCtx, cancel := context.WithTimeout(flight.ctx, s.chatSearchTimeout())
	defer cancel()
	// finishCtxErr ends the request when the search's context has ended:
	// a preempted search records outcome preempted (409 if the client is
	// still connected), a client that went away gets no body (outcome
	// canceled), and a passed deadline gets 503 SEARCH_TIMEOUT (outcome
	// timeout). No deadline path answers 500. It reports whether it ended
	// the request.
	finishCtxErr := func() bool {
		switch {
		case flight.preempted.Load():
			shape.outcome = chatSearchOutcomePreempted
		case errors.Is(searchCtx.Err(), context.DeadlineExceeded):
			shape.outcome = chatSearchOutcomeTimeout
		case flight.ctx.Err() != nil:
			shape.outcome = chatSearchOutcomeCanceled
		default:
			return false
		}
		shape.duration = time.Since(searchStart)
		s.recordChatSearch(ctx, slog.Default(), shape)
		switch shape.outcome {
		case chatSearchOutcomeTimeout:
			// No partial results: the whole search is refused.
			flightRes = &chatSearchFlightResult{write: writeChatSearchTimeout}
			if r.Context().Err() == nil {
				writeChatSearchTimeout(w)
			}
		case chatSearchOutcomePreempted:
			flightRes = &chatSearchFlightResult{preempted: true, write: writeChatSearchPreempted}
			if r.Context().Err() == nil {
				writeChatSearchPreempted(w)
			}
		case chatSearchOutcomeCanceled:
			flightRes = &chatSearchFlightResult{canceled: true}
		}
		return true
	}

	filter := ChatSearchFilter{
		Query:  query,
		Limit:  limit,
		Cursor: cursor,
		// Project-wide and unscoped searches must not surface DMs the caller
		// is not party to, even when the DM row carries a project ID.
		DMParticipantUserID: user.ID(),
	}

	// Scoping.

	if conversationKey != "" {
		// Scope to one conversation — authorize access.
		isDM := strings.HasPrefix(conversationKey, "dm:")
		if isDM {
			// A DM is the caller's own record: a token needs inbox:read
			// under the DM rule.
			token, ok := s.requireChatSelector(w, r, permInboxRead)
			if !ok {
				return
			}
			if !validDMKey(conversationKey) {
				BadRequest(w, "invalid DM key format")
				return
			}
			if !isDMParticipant(conversationKey, user.ID()) {
				Forbidden(w)
				return
			}
			if !s.authorizeChatTokenConversation(w, r, token, permInboxRead, conversationKey, "", chatRefuseForbidden) {
				return
			}
		} else {
			topic, err := wcs.GetTopic(searchCtx, conversationKey)
			if err != nil || topic == nil {
				if finishCtxErr() {
					return
				}
				NotFound(w, "Thread")
				return
			}
			project, err := s.store.GetProject(searchCtx, topic.ProjectID)
			if err != nil {
				if finishCtxErr() {
					return
				}
				NotFound(w, "Project")
				return
			}
			if !s.authorize(w, r, projectResource(project), ActionRead) {
				return
			}
		}
		filter.ConversationKey = conversationKey
	} else if projectID != "" {
		// Scope to one project — authorize access.
		project, err := s.store.GetProject(searchCtx, projectID)
		if err != nil {
			if finishCtxErr() {
				return
			}
			NotFound(w, "Project")
			return
		}
		if !s.authorize(w, r, projectResource(project), ActionRead) {
			return
		}
		filter.ProjectID = projectID
		shape.projectCount = 1
	} else {
		// Search all visible projects. Filter by user's accessible projects.
		allProjects, err := s.store.ListProjects(searchCtx, store.ProjectFilter{}, store.ListOptions{Limit: 1000})
		if err != nil {
			if finishCtxErr() {
				return
			}
			writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to list projects", nil)
			return
		}

		identity := GetIdentityFromContext(ctx)
		resources := make([]Resource, len(allProjects.Items))
		for i := range allProjects.Items {
			resources[i] = projectResource(&allProjects.Items[i])
		}
		caps := s.authzService.ComputeCapabilitiesBatch(searchCtx, identity, resources, "project")
		// A capability batch cut short by the deadline is not a smaller
		// visible set: the search ends as a timeout.
		if finishCtxErr() {
			return
		}

		var visibleIDs []string
		for i, p := range allProjects.Items {
			if capabilityAllows(caps[i], ActionRead) {
				visibleIDs = append(visibleIDs, p.ID)
			}
		}
		if len(visibleIDs) == 0 {
			emptyResp := chatSearchResponse{Results: []ChatSearchResult{}}
			flightRes = &chatSearchFlightResult{write: func(w http.ResponseWriter) {
				writeJSON(w, http.StatusOK, emptyResp)
			}}
			if r.Context().Err() == nil {
				writeJSON(w, http.StatusOK, emptyResp)
			}
			return
		}
		filter.ProjectIDs = visibleIDs
		shape.projectCount = len(visibleIDs)
	}

	results, nextCursor, err := wcs.SearchChatMessages(searchCtx, filter)
	if err != nil {
		if errors.Is(err, webchat.ErrInvalidSearchCursor) {
			// A client error that ran no query: no metric sample and no
			// slow line, so it cannot drown the 6.5 signal (round-2 R2-02).
			flightRes = &chatSearchFlightResult{write: writeInvalidCursor}
			if r.Context().Err() == nil {
				writeInvalidCursor(w)
			}
			return
		}
		if finishCtxErr() {
			return
		}
		if isChatSearchTimeout(err) {
			// Postgres statement_timeout (57014) can fire just before the
			// context deadline does.
			shape.outcome = chatSearchOutcomeTimeout
			shape.duration = time.Since(searchStart)
			s.recordChatSearch(ctx, slog.Default(), shape)
			flightRes = &chatSearchFlightResult{write: writeChatSearchTimeout}
			if r.Context().Err() == nil {
				writeChatSearchTimeout(w)
			}
			return
		}
		shape.outcome = chatSearchOutcomeError
		shape.duration = time.Since(searchStart)
		s.recordChatSearch(ctx, slog.Default(), shape)
		flightRes = &chatSearchFlightResult{write: func(w http.ResponseWriter) {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "search failed", nil)
		}}
		if r.Context().Err() == nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "search failed", nil)
		}
		return
	}
	results = filterSearchDMs(results, filter)
	// A project or unscoped search by a token keeps a DM row only when the
	// token may read that DM under inbox:read; with no inbox:read it keeps
	// none.
	if token := chatToken(ctx); token != nil && filter.ConversationKey == "" {
		check := s.newSelfScopeCheck(searchCtx, token, permInboxRead)
		kept := results[:0]
		for _, res := range results {
			if strings.HasPrefix(res.ConversationKey, "dm:") && !s.chatTokenDMVisible(searchCtx, token, check, res.ConversationKey) {
				continue
			}
			kept = append(kept, res)
		}
		results = kept
	}
	// The DM post-filters are inside the limit: a filter cut short by the
	// deadline must not decide visibility, so the search ends as a timeout.
	if finishCtxErr() {
		return
	}

	// Enrich results with thread/DM names. Best-effort under the same
	// context: if the deadline passes here, the results the caller may see
	// go back with whatever names resolved (design v4 erratum E1).
	s.enrichSearchResults(searchCtx, wcs, results)

	if results == nil {
		results = []ChatSearchResult{}
	}

	shape.outcome = chatSearchOutcomeOK
	shape.results = len(results)
	shape.duration = time.Since(searchStart)
	s.recordChatSearch(ctx, slog.Default(), shape)

	resp := chatSearchResponse{
		Results:    results,
		NextCursor: nextCursor,
	}
	flightRes = &chatSearchFlightResult{write: func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, resp)
	}}
	if r.Context().Err() == nil {
		writeJSON(w, http.StatusOK, resp)
	}
}

// ---------------------------------------------------------------------------
// Helper functions
// ---------------------------------------------------------------------------

// isDMParticipant checks whether the given userID occupies a "user" slot in
// a DM conversation key.  It matches only slots whose kind label is "user",
// so an agent principal cannot inadvertently satisfy a user-slot check and
// vice-versa.
func isDMParticipant(key, userID string) bool {
	// DM key formats:
	//   dm:agent:<agentUUID>:user:<userUUID>
	//   dm:user:<uuidA>:user:<uuidB>
	parts := strings.Split(key, ":")
	if len(parts) < 5 {
		return false
	}
	return (parts[1] == "user" && parts[2] == userID) ||
		(parts[3] == "user" && parts[4] == userID)
}

// filterSearchDMs drops DM results the filter's participant may not see. The
// SQL condition already enforces this; this is a defensive second check using
// the canonical isDMParticipant, so it never trims a page for well-formed keys.
func filterSearchDMs(results []ChatSearchResult, filter ChatSearchFilter) []ChatSearchResult {
	if filter.ConversationKey != "" {
		return results
	}
	kept := results[:0]
	for _, r := range results {
		if strings.HasPrefix(r.ConversationKey, "dm:") &&
			(filter.DMParticipantUserID == "" || !isDMParticipant(r.ConversationKey, filter.DMParticipantUserID)) {
			continue
		}
		kept = append(kept, r)
	}
	return kept
}

// dmUserParticipants returns the user IDs named in a DM key, skipping the agent
// side of an agent DM. Keys have the form dm:<kind>:<id>:<kind>:<id>.
func dmUserParticipants(key string) []string {
	parts := strings.Split(key, ":")
	if len(parts) < 5 {
		return nil
	}
	var ids []string
	for _, i := range []int{1, 3} {
		if parts[i] != "user" {
			continue
		}
		id := parts[i+1]
		if id == "" || slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// resolveDMPeerPrincipal parses a canonical "dm:<kind>:<id>:<kind>:<id>" key
// and resolves the principal that is NOT the caller, verifying it exists in
// the store with its matching kind (A25.11 R1, p2a-u5 review). Before this,
// sendHumanToHuman's isDMParticipant check authenticated only the CALLER's
// own slot; the other slot was never resolved, so an authenticated human
// could name an unresolved ID (an agent's UUID, or a UUID matching nothing)
// in a "dm:user:...:user:..." key and get it registered as a participant —
// the same phantom-row class A25.7 R2 and A25.8 R1 closed on the agent
// paths, now via a URL path segment instead of a JSON payload field.
//
// callerID is assumed to be the value isDMParticipant already matched
// against a "user"-kind slot (handleConversationSend authorizes this before
// sendHumanToHuman ever runs), so the OTHER slot is unambiguously the peer.
//
// resolved is true only when the peer's ID is found in the store under its
// exact kind — a user ID that happens to equal an agent's UUID does not
// count, and vice versa. A store error other than "not found" is logged as
// a non-fatal WARN (G2 style) and treated the same as unresolved: the
// caller must never learn anything about the peer's existence from this
// path, and denying the send over a transient lookup failure would turn a
// listing concern into an outage.
func (s *Server) resolveDMPeerPrincipal(ctx context.Context, key, callerID string) (peerKind, peerID string, resolved bool) {
	kindA, idA, kindB, idB, err := messages.ParseDMKey(key)
	if err != nil {
		return "", "", false
	}
	peerKind, peerID = kindA, idA
	if kindA == "user" && idA == callerID {
		peerKind, peerID = kindB, idB
	}
	switch peerKind {
	case "user":
		if _, getErr := s.store.GetUser(ctx, peerID); getErr != nil {
			if !errors.Is(getErr, store.ErrNotFound) {
				s.messageLog.Warn("chat v2 DM peer lookup failed (listing gap, not access)",
					"principal_kind", peerKind, "principal_id", peerID, "error", getErr)
			}
			return peerKind, peerID, false
		}
		return peerKind, peerID, true
	case "agent":
		if _, getErr := s.store.GetAgent(ctx, peerID); getErr != nil {
			if !errors.Is(getErr, store.ErrNotFound) {
				s.messageLog.Warn("chat v2 DM peer lookup failed (listing gap, not access)",
					"principal_kind", peerKind, "principal_id", peerID, "error", getErr)
			}
			return peerKind, peerID, false
		}
		return peerKind, peerID, true
	default:
		return peerKind, peerID, false
	}
}

// dmPeerIsUser reports whether key is a canonical user-to-user DM key naming
// callerID and peerID as its two user slots.
func dmPeerIsUser(key, callerID, peerID string) bool {
	kindA, idA, kindB, idB, err := messages.ParseDMKey(key)
	if err != nil {
		return false
	}
	switch {
	case kindA == "user" && idA == callerID && kindB == "user" && idB == peerID:
		return true
	case kindB == "user" && idB == callerID && kindA == "user" && idA == peerID:
		return true
	default:
		return false
	}
}

// resolveDMPeer extracts the peer's ID from a DM key given the caller's ID.
// The caller can be either a user or an agent.
func resolveDMPeer(key, callerID string) (peerEmail, peerID string) {
	// dm:agent:<agentUUID>:user:<userUUID>
	// dm:user:<uuidA>:user:<uuidB>
	parts := strings.Split(key, ":")
	// Expected: [dm, kind1, id1, kind2, id2]
	if len(parts) < 5 {
		return "", ""
	}

	id1, id2 := parts[2], parts[4]

	if id1 == callerID {
		return "", id2
	}
	return "", id1
}

// parseAgentDMKey extracts the agent UUID from an agent-DM conversation key.
// Returns "" if the key is not an agent DM. Agent DM keys have the form
// dm:agent:<agentUUID>:user:<userUUID>.
func parseAgentDMKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) >= 3 && parts[1] == "agent" {
		return parts[2]
	}
	return ""
}

// parseDMKeyIDs extracts the agent UUID and user UUID from a DM key of the form
// dm:agent:<agentUUID>:user:<userUUID>. Returns ("", "") if the key does not
// match this format. The caller should validate format with validDMKey first.
func parseDMKeyIDs(key string) (agentID, userID string) {
	parts := strings.Split(key, ":")
	if len(parts) != 5 {
		return "", ""
	}
	// Accept dm:agent:<id>:user:<id> only — the canonical agent-DM format.
	if parts[0] == "dm" && parts[1] == "agent" && parts[3] == "user" {
		return parts[2], parts[4]
	}
	return "", ""
}

// resolveProjectFromDMKey attempts to derive a project ID from a DM key.
// For agent DMs (dm:agent:<id>:user:<id>), looks up the agent's project.
func resolveProjectFromDMKey(ctx context.Context, s *Server, key string) string {
	parts := strings.Split(key, ":")
	if len(parts) >= 3 && parts[1] == "agent" {
		agent, err := s.store.GetAgent(ctx, parts[2])
		if err == nil && agent != nil {
			return agent.ProjectID
		}
	}
	return ""
}

// touchConversationActivity updates the watermark for a conversation.
func (s *Server) touchConversationActivity(ctx context.Context, key, messageID string) {
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil {
		return
	}

	if strings.HasPrefix(key, "dm:") {
		if err := wcs.TouchDMActivity(ctx, key, messageID); err != nil {
			s.messageLog.Error("Failed to touch DM activity", "key", key, "error", err)
		}
	} else {
		if err := wcs.TouchTopicActivity(ctx, key, messageID); err != nil {
			s.messageLog.Error("Failed to touch topic activity", "key", key, "error", err)
		}
	}
}

// autoAdvanceSenderReadState advances the sender's read watermark to
// messageID so that their own message does not appear as unread. Best-effort:
// a failure is logged but does not fail the send — the watermark will be
// corrected the next time the client scrolls and fires advanceReadWatermark.
func (s *Server) autoAdvanceSenderReadState(ctx context.Context, senderID, conversationKey, messageID string) {
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	if wcs == nil || senderID == "" || conversationKey == "" || messageID == "" {
		return
	}

	if err := wcs.SetReadState(ctx, senderID, conversationKey, messageID); err != nil {
		slog.Error("Failed to auto-advance sender read state",
			"sender", senderID, "conversation", conversationKey, "error", err)
	}
}

// ensureDMRegistered ensures both participants in a DM have registry rows.
func (s *Server) ensureDMRegistered(ctx context.Context, key, callerID string) {
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	registerDMParticipants(ctx, wcs, key)
}

// ---------------------------------------------------------------------------
// Thread membership
// ---------------------------------------------------------------------------

// threadMembershipTimeout bounds one recordThreadMembers call: the
// background writes of recordThreadMembersAsync and
// recordThreadMembersThenFanOutAsync, and the agent outbound path's
// synchronous write, so a slow store cannot pile up goroutines or hold a
// request.
const threadMembershipTimeout = 10 * time.Second

// threadMembership describes who became a member of a thread, and how.
//
// A user is a member of a thread when they hold an active user row in
// conversation_participants for the thread's conversation. The row is a
// listing index only: project read access remains the authority for
// reading a thread, and readers of the index must still apply it.
type threadMembership struct {
	// ProjectID is the project the request was authorized against. Rows
	// are written only when the thread belongs to this project.
	ProjectID string
	// ThreadKey is the topic ID. dm: keys are ignored — DM membership is
	// the DM key itself.
	ThreadKey string
	// ConversationID is the thread's conversation, when the caller already
	// has it. It must match the topic's conversation; empty means use the
	// topic's.
	ConversationID string
	// UserID is the user who created the thread or posted in it. Callers
	// set it only after authorizing that user for read on ProjectID (see
	// authorizeChatSend and handleCreateThread). Empty for agent senders.
	UserID string
	// MentionedUserIDs are human project members @mentioned in the
	// message, already resolved by mentionedHumanIDs against the
	// project's member list.
	MentionedUserIDs []string
}

// writable reports whether m names a thread and anyone to make a member of
// it, so recording it could write a row.
func (m threadMembership) writable() bool {
	return m.ThreadKey != "" && !strings.HasPrefix(m.ThreadKey, "dm:") && m.ProjectID != "" &&
		(m.UserID != "" || len(m.MentionedUserIDs) > 0)
}

// recordThreadMembersAsync runs recordThreadMembers in the background,
// keeping ctx's values but not its cancellation. The create path calls it
// after its own writes have succeeded; it never blocks or fails them.
func (s *Server) recordThreadMembersAsync(ctx context.Context, m threadMembership) {
	if !m.writable() {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				s.messageLog.Error("thread membership: panic recording members",
					"thread", m.ThreadKey, "panic_type", fmt.Sprintf("%T", rec))
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, threadMembershipTimeout)
		defer cancel()
		s.recordThreadMembers(ctx, m)
	}()
}

// recordThreadMembers writes an active user participant row for the thread's
// conversation for m.UserID and for every user in m.MentionedUserIDs.
//
// Rows are written only when the topic exists, is not deleted, belongs to
// m.ProjectID, and is linked to a conversation (matching m.ConversationID
// when that is set). An agent's outbound message names its thread by key
// alone, so this check is what keeps a thread key from another project, or
// a deleted topic, from gaining members.
//
// It is idempotent and best effort: failures are logged, never returned.
// EnsureParticipant leaves an existing row untouched, so a user who left
// the thread is not re-added by a later post or mention.
func (s *Server) recordThreadMembers(ctx context.Context, m threadMembership) {
	if !m.writable() {
		return
	}
	userIDs := make([]string, 0, 1+len(m.MentionedUserIDs))
	if m.UserID != "" {
		userIDs = append(userIDs, m.UserID)
	}
	userIDs = append(userIDs, m.MentionedUserIDs...)

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return
	}
	// GetTopic excludes soft-deleted topics.
	topic, err := wcs.GetTopic(ctx, m.ThreadKey)
	if err != nil || topic == nil {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.messageLog.Warn("thread membership: topic lookup failed",
				"thread", m.ThreadKey, "error", err)
		}
		return
	}
	if topic.DeletedAt != nil || topic.ProjectID != m.ProjectID || topic.ConversationID == "" {
		return
	}
	if m.ConversationID != "" && m.ConversationID != topic.ConversationID {
		s.messageLog.Warn("thread membership: conversation does not match topic",
			"thread", m.ThreadKey, "conversationID", m.ConversationID)
		return
	}
	convID := topic.ConversationID

	seen := make(map[string]bool, len(userIDs))
	for _, id := range userIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if err := s.store.EnsureParticipant(ctx, &store.ConversationParticipant{
			ConversationID: convID,
			PrincipalKind:  "user",
			PrincipalID:    id,
			Role:           "member",
		}); err != nil {
			s.messageLog.Warn("thread membership: ensure participant failed",
				"conversationID", convID, "userID", id, "error", err)
		}
	}
}

// mentionedHumanIDs matches @mention names against humanMembers by display
// name, hyphenated display-name slug, email, and email local part, all
// case-insensitively, skipping any handle that is ambiguous across distinct
// principals. It returns the matched user IDs in mention order, deduplicated,
// with senderUserID excluded.
func mentionedHumanIDs(humanMembers []chatMemberEntry, mentionNames []string, senderUserID string) []string {
	return mentionedHumanIDsWithAgents(humanMembers, nil, mentionNames, senderUserID)
}

// mentionedHumanIDsWithAgents is mentionedHumanIDs with explicit project agent
// slugs in scope so a human handle colliding with an agent slug is treated as
// ambiguous and skipped for human resolution.
func mentionedHumanIDsWithAgents(humanMembers []chatMemberEntry, agentSlugs []string, mentionNames []string, senderUserID string) []string {
	if len(humanMembers) == 0 || len(mentionNames) == 0 {
		return nil
	}
	index := buildHumanHandleIndex(humanMembers, agentSlugs)

	var ids []string
	seen := make(map[string]bool)
	for _, name := range mentionNames {
		target, ok := index[strings.ToLower(name)]
		// Skip unknown names, ambiguous handles, the sender, and repeats.
		if !ok || target.ambiguous || target.userID == "" || target.userID == senderUserID || seen[target.userID] {
			continue
		}
		seen[target.userID] = true
		ids = append(ids, target.userID)
	}
	return ids
}

// resolveProjectAgentSlugs returns the slugs of all agents in projectID for
// mention handle disambiguation. Best-effort: returns nil on store error or
// empty projectID.
func (s *Server) resolveProjectAgentSlugs(ctx context.Context, projectID string) []string {
	if s.store == nil || projectID == "" {
		return nil
	}
	agents, err := listAllProjectAgents(ctx, s.store, projectID)
	if err != nil || len(agents) == 0 {
		return nil
	}
	slugs := make([]string, 0, len(agents))
	for _, a := range agents {
		if a.Slug != "" {
			slugs = append(slugs, a.Slug)
		}
	}
	return slugs
}

// unresolvedMentionNames returns the mention names the routing plan found
// no agent for (status "not_found"): the only names that can address a
// human. Names resolved to agents, including over the recipient cap, are
// excluded.
func unresolvedMentionNames(results []messages.MentionResult) []string {
	var names []string
	for _, mr := range results {
		if mr.Status == "not_found" {
			names = append(names, mr.Slug)
		}
	}
	return names
}

// recordHumanMentions stores a per-recipient mention row for each user in
// userIDs, so the thread list can mark threads holding an unread mention of
// the caller. Thread conversations only: DM rollups do not use the records.
// The rows are written regardless of mute. Best-effort: a failure costs the
// mention dot, not the send.
func (s *Server) recordHumanMentions(ctx context.Context, conversationKey, messageID string, userIDs []string) {
	if len(userIDs) == 0 || messageID == "" || conversationKey == "" ||
		strings.HasPrefix(conversationKey, "dm:") || strings.HasPrefix(conversationKey, "agent:") {
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return
	}
	if err := wcs.RecordMentions(ctx, conversationKey, messageID, userIDs); err != nil {
		slog.Warn("chat: failed to record mentions",
			"conversation_key", conversationKey, "message_id", messageID, "error", err)
	}
}

// resolveProjectHumanMembers returns the human members of a project by
// querying project-scoped role bindings (PM1). This is used to match @mentions
// against human display names.
func (s *Server) resolveProjectHumanMembers(ctx context.Context, projectID string) []chatMemberEntry {
	projectMembers, err := s.store.ListProjectMembers(ctx, projectID)
	if err != nil {
		return nil
	}

	var humans []chatMemberEntry
	seen := make(map[string]bool)
	for _, m := range projectMembers {
		if seen[m.UserID] {
			continue
		}
		seen[m.UserID] = true
		u, err := s.store.GetUser(ctx, m.UserID)
		if err != nil {
			continue
		}
		humans = append(humans, chatMemberEntry{
			ID:          u.ID,
			Kind:        "user",
			DisplayName: u.DisplayName,
			Email:       u.Email,
		})
	}
	return humans
}

// ---------------------------------------------------------------------------
// W8 Search helpers
// ---------------------------------------------------------------------------

// enrichSearchResults populates the ThreadName field of search results by
// looking up topic names and DM peer names, and resolves "user:<email>"
// SenderName values to live user display names with fallback to the stored
// sender string when the user is missing or has an empty display name.
func (s *Server) enrichSearchResults(ctx context.Context, wcs WebChatStore, results []ChatSearchResult) {
	// Collect unique conversation keys and user sender identifiers.
	seen := make(map[string]bool, len(results))
	var senderIDs []string
	emailLookups := make(map[string]string)
	for _, r := range results {
		seen[r.ConversationKey] = true
		if !strings.HasPrefix(r.SenderName, "user:") {
			continue
		}
		if sid := strings.TrimSpace(r.SenderID); sid != "" {
			senderIDs = append(senderIDs, sid)
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(r.SenderName, "user:"))
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "@") {
			senderIDs = append(senderIDs, raw)
			continue
		}
		key := strings.ToLower(raw)
		if _, exists := emailLookups[key]; !exists {
			emailLookups[key] = raw
		}
	}

	// Resolve thread/DM names.
	names := make(map[string]string, len(seen))
	for key := range seen {
		if ctx.Err() != nil {
			break
		}
		if key == "" {
			continue
		}
		if strings.HasPrefix(key, "dm:") {
			// For DMs, derive a name from the key format.
			parts := strings.Split(key, ":")
			if len(parts) >= 5 {
				peerKind := parts[1]
				peerID := parts[2]
				if peerKind == "agent" {
					if a, err := s.store.GetAgent(ctx, peerID); err == nil && a != nil {
						names[key] = "DM: " + a.Name
						continue
					}
				} else if peerKind == "user" {
					if u, err := s.store.GetUser(ctx, peerID); err == nil {
						names[key] = "DM: " + u.DisplayName
						continue
					}
				}
			}
			names[key] = "DM"
		} else {
			// Topic thread — look up name.
			if topic, err := wcs.GetTopic(ctx, key); err == nil && topic != nil {
				names[key] = "#" + topic.Name
			}
		}
	}

	// Resolve live user display names in one batched GetUsersByIDs call for
	// all rows with SenderID (and user:<id> rows without "@"). Only fall back
	// to GetUserByEmail for legacy rows where SenderID is empty.
	var liveByID map[string]string
	if ctx.Err() == nil && len(senderIDs) > 0 {
		liveByID = s.liveUserDisplayNames(ctx, senderIDs)
	}
	senderNamesByEmail := make(map[string]string, len(emailLookups))
	if s.store != nil && len(emailLookups) > 0 {
		for key, email := range emailLookups {
			if ctx.Err() != nil {
				break
			}
			u, err := s.resolveUserByEmail(ctx, email)
			if err == nil && u != nil {
				if name := strings.TrimSpace(u.DisplayName); name != "" {
					senderNamesByEmail[key] = name
				}
			}
		}
	}

	// Apply resolved thread and sender names.
	for i := range results {
		if name, ok := names[results[i].ConversationKey]; ok {
			results[i].ThreadName = name
		}
		if !strings.HasPrefix(results[i].SenderName, "user:") {
			continue
		}
		if sid := strings.TrimSpace(results[i].SenderID); sid != "" {
			if name, ok := liveByID[sid]; ok {
				results[i].SenderName = name
			}
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(results[i].SenderName, "user:"))
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "@") {
			if name, ok := liveByID[raw]; ok {
				results[i].SenderName = name
			}
		} else if name, ok := senderNamesByEmail[strings.ToLower(raw)]; ok {
			results[i].SenderName = name
		}
	}
}

// ---------------------------------------------------------------------------
// Response types
// ---------------------------------------------------------------------------

type chatSpacesResponse struct {
	Spaces []chatSpaceEntry `json:"spaces"`
	Prefs  *chatSpacePrefs  `json:"prefs,omitempty"`
}

type chatSpaceEntry struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	ProjectSlug string `json:"projectSlug"`
	Emoji       string `json:"emoji,omitempty"`
	ThreadCount int    `json:"threadCount"`
	UnreadCount int    `json:"unreadCount"`

	// UnreadTracked is true when the caller is an explicit member of the
	// project. Unread is counted only then: in other spaces UnreadCount is
	// 0 and threads report no unread (mentions still do), and the badge
	// leaves them out.
	UnreadTracked bool `json:"unreadTracked"`

	// LastActivityAt is the newest lastActivityAt across the space's
	// threads, in the same format as a thread's lastActivityAt. Omitted
	// when the space has no threads or none of them has a message yet.
	LastActivityAt *time.Time `json:"lastActivityAt,omitempty"`
}

type chatSpacePrefs struct {
	SpaceSortMode  string `json:"spaceSortMode"`
	SpaceOrder     string `json:"spaceOrder,omitempty"`
	ThreadSortMode string `json:"threadSortMode"`
}

type chatTopicListResponse struct {
	Threads []chatTopicEntry `json:"threads"`
}

type chatTopicEntry struct {
	ID                string     `json:"id"`
	ProjectID         string     `json:"projectId"`
	Name              string     `json:"name"`
	IsGeneral         bool       `json:"isGeneral"`
	DefaultAgent      string     `json:"defaultAgent,omitempty"`
	ConversationID    string     `json:"conversationId,omitempty"`
	CreatedBy         string     `json:"createdBy"`
	CreatedAt         time.Time  `json:"createdAt"`
	LastMessageID     string     `json:"lastMessageId,omitempty"`
	LastActivityAt    time.Time  `json:"lastActivityAt"`
	ArchivedAt        *time.Time `json:"archivedAt,omitempty"`
	LastReadMessageID string     `json:"lastReadMessageId,omitempty"`
	Pinned            bool       `json:"pinned"`
	Muted             bool       `json:"muted"`
	HasUnread         bool       `json:"hasUnread"`
	// HasUnreadMention is true when an unread message (after the caller's
	// read watermark) in this thread mentions the caller.
	HasUnreadMention bool `json:"hasUnreadMention"`
	// Capabilities lists what the caller may do in this thread
	// (chatThreadAccess).
	Capabilities *ChatAccess `json:"_capabilities,omitempty"`
}

// threadCapabilities returns a copy of access for one thread entry, or nil
// when it allows nothing (the entry then carries no _capabilities).
func threadCapabilities(access ChatAccess) *ChatAccess {
	if len(access.Actions) == 0 {
		return nil
	}
	c := ChatAccess{Actions: slices.Clone(access.Actions), Reason: access.Reason}
	return &c
}

type chatMessageResponse struct {
	ID          string                   `json:"id"`
	Content     string                   `json:"content"`
	Sender      string                   `json:"sender"`
	SenderID    string                   `json:"senderId"`
	Type        string                   `json:"type"`
	CreatedAt   time.Time                `json:"createdAt"`
	Cursor      string                   `json:"cursor,omitempty"`
	Mentions    []messages.MentionResult `json:"mentions,omitempty"`
	Attachments []AttachmentRef          `json:"attachments,omitempty"` // W7
	// AttachmentWarnings lists named attachments that could not be bound to
	// the message (ptone/scion#6766). The message was still sent without them.
	AttachmentWarnings []AttachmentWarning `json:"attachmentWarnings,omitempty"`

	// Artifacts are the message's artifact references as the sender sees
	// them; ArtifactWarning is set when some were not attached
	// (ptone/scion#3222, ptone/scion#3224).
	Artifacts       []chatArtifactRef `json:"artifacts,omitempty"`
	ArtifactWarning string            `json:"artifactWarning,omitempty"`

	// DispatchState, DispatchFailureReason, and DispatchFailureCode report the
	// real outcome of dispatching to the primary agent (nc-delivery-unreachable),
	// so the frontend no longer has to assume "dispatched" on every HTTP 2xx.
	// DispatchFailureCode is derived here rather than stored on store.Message,
	// to avoid a schema change; history rows fall back to matching the reason
	// prefix (see web chat-message.ts renderDeliveryState).
	DispatchState         string `json:"dispatchState,omitempty"`
	DispatchFailureReason string `json:"dispatchFailureReason,omitempty"`
	DispatchFailureCode   string `json:"dispatchFailureCode,omitempty"`

	// Interrupted reports whether a requested interrupt actually applied to the
	// primary agent dispatch (ptone/scion#2832). Present only when the sender
	// requested interrupt=true and the primary was dispatched (not failed or
	// deferred): true means the broker received an interrupt dispatch; false
	// means the interrupt was downgraded to a normal queued/buffered delivery
	// (e.g. the agent was not running yet or was still initializing).
	Interrupted *bool `json:"interrupted,omitempty"`
}

type chatHistoryResponse struct {
	Messages   []store.Message `json:"messages"`
	NextCursor string          `json:"nextCursor,omitempty"`
	// TotalCount is 0 on an ordinary history page, which skips the count.
	// The starred-only variant (handleStarredHistory) reports its matches.
	TotalCount int `json:"totalCount"`
	// CanPost reports, for a topic, whether the caller may post in it: the
	// post action of Capabilities, kept as an alias for one release
	// (ptone/scion#5519). Omitted for a DM.
	CanPost *bool `json:"canPost,omitempty"`
	// Capabilities lists what the caller may do in a topic
	// (chatThreadAccess). Omitted for a DM.
	Capabilities       *ChatAccess                `json:"_capabilities,omitempty"`
	MessageAttachments map[string][]AttachmentRef `json:"messageAttachments,omitempty"` // W7: keyed by message ID
	// MessageArtifacts are artifact references keyed by message ID, as the
	// viewer sees them (ptone/scion#3224).
	MessageArtifacts map[string][]chatArtifactRef `json:"messageArtifacts,omitempty"`
	// MessageArtifactsUnavailable lists the IDs of messages whose artifact
	// references could not be loaded (ptone/scion#4295). They carry no
	// entry in MessageArtifacts, which then does not mean "no references".
	// Omitted when every reference list was read.
	MessageArtifactsUnavailable []string                      `json:"messageArtifactsUnavailable,omitempty"`
	MessageExtensions           map[string]*WebChatMessageExt `json:"messageExtensions,omitempty"` // Phase-3: keyed by message ID
	ReplyPreviews               map[string]chatReplyPreview   `json:"replyPreviews,omitempty"`     // Phase-3: keyed by reply-to message ID
	// DeletedAgentIDs lists the unique agent sender IDs referenced by this
	// page's messages or reply previews whose agent record is soft-deleted
	// or absent. Omitted when none of the page's agent senders are deleted
	// or when the batched agent lookup fails.
	DeletedAgentIDs []string `json:"deletedAgentIds,omitempty"`
	// Retention marks where the conversation's history now starts because
	// of the hub's chat retention policy (hub.chat_retention). Set only on
	// the oldest page (no nextCursor); see chatHistoryRetentionMarker.
	Retention *chatHistoryRetention `json:"retention,omitempty"`

	// MessageDecisions and MessageDecisionIntros (decision-prompt rows) and
	// MessageDecisionResponses (decision-response rows) are keyed by message
	// ID, set only while web.decisions is on (design choices v4, 4.4).
	// The intro is the agent's body without the markdown fallback.
	MessageDecisions         map[string][]DecisionView       `json:"messageDecisions,omitempty"`
	MessageDecisionIntros    map[string]string               `json:"messageDecisionIntros,omitempty"`
	MessageDecisionResponses map[string]DecisionResponseView `json:"messageDecisionResponses,omitempty"`
	// MessageDecisionAnswerModes (decision-prompt rows: "single" or "set") and
	// MessageDecisionResponseSets (the response rows of set submits) are set
	// under the same rule (design choices v5, 5.1 and 5.2).
	MessageDecisionAnswerModes  map[string]string                  `json:"messageDecisionAnswerModes,omitempty"`
	MessageDecisionResponseSets map[string]DecisionResponseSetView `json:"messageDecisionResponseSets,omitempty"`
}

// chatHistoryRetention is the history page's retention marker: messages
// before PurgedBefore are removed by the hub's retention policy.
type chatHistoryRetention struct {
	PurgedBefore time.Time `json:"purgedBefore"`
}

// chatReplyPreview provides a truncated preview of the message being replied to.
type chatReplyPreview struct {
	MessageID  string `json:"messageId"`
	SenderName string `json:"senderName"`
	Content    string `json:"content"` // truncated to 100 chars
	// Unavailable is true when the replied-to message no longer exists
	// (for example removed by chat retention). SenderName is then empty
	// and Content is chatReplyUnavailablePreview.
	Unavailable bool `json:"unavailable,omitempty"`
	// SenderDeleted is true when the replied-to message was authored by an
	// agent that has since been deleted (soft-deleted or absent).
	SenderDeleted bool `json:"senderDeleted,omitempty"`
}

// chatReplyUnavailablePreview is the content of a reply preview whose
// target message no longer exists.
const chatReplyUnavailablePreview = "[no longer available]"

type chatDMListResponse struct {
	DMs []chatDMEntry `json:"dms"`
}

type chatDMEntry struct {
	ConversationKey   string     `json:"conversationKey"`
	ConversationID    string     `json:"conversationId,omitempty"`
	PeerID            string     `json:"peerId"`
	PeerKind          string     `json:"peerKind"`
	PeerName          string     `json:"peerName,omitempty"`
	PeerEmail         string     `json:"peerEmail,omitempty"`
	PeerSlug          string     `json:"peerSlug,omitempty"`
	LastMessageID     string     `json:"lastMessageId,omitempty"`
	LastActivityAt    time.Time  `json:"lastActivityAt"`
	ArchivedAt        *time.Time `json:"archivedAt,omitempty"`
	LastReadMessageID string     `json:"-"`
	HasUnread         bool       `json:"hasUnread"`
	Muted             bool       `json:"muted"`

	// PeerDeleted is true when the peer is an agent that has been deleted
	// (soft-deleted, or no longer has an agent row). Such a DM is kept
	// and listed, but not counted on the unread badge nor shown in the
	// rail's Unread DMs list.
	PeerDeleted bool `json:"peerDeleted,omitempty"`
}

type chatMembersResponse struct {
	Humans []chatHumanMemberEntry `json:"humans"`
	Agents []chatAgentMemberEntry `json:"agents"`
}

// chatMembersHumansResponse is the `?include=humans` wire shape: `agents` is
// omitted so "not requested" cannot be mistaken for "zero agents".
type chatMembersHumansResponse struct {
	Humans []chatHumanMemberEntry `json:"humans"`
}

type chatHumanMemberEntry struct {
	ID            string `json:"id"`
	DisplayName   string `json:"displayName"`
	Email         string `json:"email,omitempty"`
	AvatarURL     string `json:"avatarUrl,omitempty"`
	Role          string `json:"role,omitempty"`
	PresenceState string `json:"presenceState,omitempty"`
}

type chatAgentMemberEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Slug        string `json:"slug,omitempty"`
	Phase       string `json:"phase,omitempty"`
	Activity    string `json:"activity,omitempty"`
	// SuspendReason is why a suspended agent was suspended (see
	// state.SuspendReason), as on the agent; agents only.
	SuspendReason string `json:"suspendReason,omitempty"`
	// Message is the agent's freeform status detail, truncated to
	// spaceMembersMessageRunes runes for tooltip display.
	Message string `json:"message,omitempty"`
	// LastActivityEvent is when the agent last changed state, RFC3339, with
	// the record's update time as a fallback.
	LastActivityEvent string `json:"lastActivityEvent,omitempty"`
	// Deletion is the redacted client-facing deletion view when an async
	// delete is active or failed within the display TTL; omitted otherwise.
	Deletion *store.DeletionInfo `json:"deletion,omitempty"`
	// CanAttach reports whether the requesting user may open a terminal on
	// this agent, mirroring the ActionAttach decision the PTY route makes.
	//
	// Deliberately NOT omitempty: false is the value the client most needs to
	// receive. With omitempty a denied agent serialises to nothing, the client
	// cannot distinguish "not allowed" from "field absent", and the control it
	// gates stays visible — which is the exact case this field exists for.
	CanAttach bool `json:"canAttach"`
	// CanInterrupt reports whether the requesting user may send a message-free
	// interrupt to this agent: non-managed runtime, non-deleted, interrupt-capable
	// harness, and authorizeAgentMessage allowed. Deliberately NOT omitempty for
	// the same reason as CanAttach.
	CanInterrupt bool `json:"canInterrupt"`
	// Avatar is the resolved Hub-managed agent avatar assignment when Hub agent
	// avatars are enabled; omitted when avatars are off or the pack is missing.
	Avatar *store.ResolvedAgentAvatar `json:"avatar,omitempty"`
}

type chatSearchResponse struct {
	Results    []ChatSearchResult `json:"results"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

type chatMemberEntry struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	DisplayName   string `json:"displayName"`
	Email         string `json:"email,omitempty"`
	AvatarURL     string `json:"avatarUrl,omitempty"`
	Slug          string `json:"slug,omitempty"`
	Role          string `json:"role,omitempty"`
	Phase         string `json:"phase,omitempty"`
	Activity      string `json:"activity,omitempty"`
	PresenceState string `json:"presenceState,omitempty"`
	// SuspendReason is why a suspended agent was suspended (see
	// state.SuspendReason), as on the agent; agents only.
	SuspendReason string `json:"suspendReason,omitempty"`
	// Agent-only fields. LastSeen is RFC3339; empty when the agent has
	// never reported in.
	LastSeen  string `json:"lastSeen,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	// CanAttach reports whether the requesting user may open a terminal on
	// this agent, mirroring the ActionAttach decision the PTY route makes.
	// Agents only; always false for humans.
	//
	// Deliberately NOT omitempty: false is the value the client most needs to
	// receive. With omitempty a denied agent serialises to nothing, the client
	// cannot distinguish "not allowed" from "field absent", and the control it
	// gates stays visible — which is the exact case this field exists for.
	CanAttach bool `json:"canAttach"`
	// Avatar is the resolved Hub-managed agent avatar assignment when Hub agent
	// avatars are enabled; omitted when avatars are off or the pack is missing.
	Avatar *store.ResolvedAgentAvatar `json:"avatar,omitempty"`
	// Message is the agent's freeform status detail — the text the agent
	// detail page shows under "Detail" (e.g. "Waiting for user decision").
	// Named to match store.Agent so /api/v1/agents and this endpoint can be
	// consumed by the same client mapping.
	Message string `json:"message,omitempty"`
	// LastActivityEvent is when the agent last changed state, RFC3339, with
	// the record's update time as a fallback. Distinct from LastSeen, which
	// is a heartbeat and moves even when nothing happened.
	LastActivityEvent string `json:"lastActivityEvent,omitempty"`
}

// ---------------------------------------------------------------------------
// W7: Attachment upload / download handlers
// ---------------------------------------------------------------------------

// handleChatAttachments dispatches /api/v1/chat/attachments.
// POST = upload, GET = the upload capability probe (ptone/scion#4596).
func (s *Server) handleChatAttachments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.handleAttachmentUpload(w, r)
	case http.MethodGet:
		s.handleAttachmentProbe(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleChatAttachmentByID dispatches /api/v1/chat/attachments/{id} and
// /api/v1/chat/attachments/uploads/... (ptone/scion#8654 §3.3).
func (s *Server) handleChatAttachmentByID(w http.ResponseWriter, r *http.Request) {
	// Extract attachment ID or literal "uploads" sub-resource from path:
	// /api/v1/chat/attachments/{id} or /api/v1/chat/attachments/uploads[/...]
	rawPath := strings.TrimPrefix(r.URL.Path, "/api/v1/chat/attachments/")
	trimmed := strings.TrimRight(rawPath, "/")
	if trimmed == "uploads" || strings.HasPrefix(rawPath, "uploads/") {
		subPath := strings.TrimPrefix(trimmed, "uploads")
		subPath = strings.TrimPrefix(subPath, "/")
		s.handleChatAttachmentUploads(w, r, subPath)
		return
	}
	id := trimmed
	if id == "" {
		NotFound(w, "Attachment")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleAttachmentDownload(w, r, id)
	default:
		MethodNotAllowed(w, http.MethodGet)
	}
}

// handleAttachmentUpload handles POST /api/v1/chat/attachments (multipart form).
func (s *Server) handleAttachmentUpload(w http.ResponseWriter, r *http.Request) {
	// An agent first, before the nil-user refusal and every check of a user
	// upload (ptone/scion#4596).
	if agent := GetAgentIdentityFromContext(r.Context()); agent != nil {
		s.handleAgentAttachmentUpload(w, r)
		return
	}
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	// An upload is a write on the caller's behalf: a token needs
	// inbox:write, for the space's project, or on a hub boundary for a
	// project-less upload.
	token, ok := s.requireChatSelector(w, r, permInboxWrite)
	if !ok {
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	as := s.attachmentStore
	s.mu.RUnlock()

	if wcs == nil || as == nil {
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Attachments not available", nil)
		return
	}

	// Decided once per request: while hub.attachment_artifacts is on (and
	// the artifact service is ready and the caller is a session or a user
	// access token, attachmentWriterKind), each file
	// is stored as an upload in the artifact service, with the artifact file
	// size limit.
	toArtifacts := s.attachmentUploadsToArtifacts(ctx)
	maxFile := s.attachmentMaxBytes(ctx, toArtifacts)
	formLimit := maxFile * MaxAttachmentsPerMessage

	// The body is capped before anything reads it, so the total-size limit
	// (the per-file limit times MaxAttachmentsPerMessage, plus room for the
	// form fields) applies to the whole multipart body. Parts above
	// uploadFormMemory are spooled to temporary files, not held in memory.
	bodyCap := formLimit + 1024*1024
	artifacts.ExtendUploadDeadlines(ctx, w, artifacts.ExpectedUploadBytes(r.ContentLength, bodyCap))
	r.Body = http.MaxBytesReader(w, r.Body, bodyCap)
	// The form is removed on every return: ParseMultipartForm can spool
	// parts and still answer an error (from the query string).
	cleanup, err := parseMultipartUpload(r, uploadFormMemory)
	defer cleanup()
	if err != nil {
		if writeWorkspaceBodyTooLarge(w, err) {
			return
		}
		BadRequest(w, "invalid multipart form or request too large")
		return
	}

	// project_id scopes the upload to a space. DMs belong to no space, so it is
	// optional: an upload without one is stored project-less and reachable only
	// through the messages that reference it.
	projectID := r.FormValue("project_id")

	// Authorize: an upload to a space is a chat write, decided as for a
	// send: read access to the project, then the token's inbox:write for
	// it, then the post action of a thread of the project
	// (chatThreadAccess). A reader who may not post gets 403
	// chat_post_denied. A project-less upload is a profile
	// write: it needs no project access, and it is refused to a federated
	// caller; it binds to a conversation only through a send, which makes
	// the send's decision.
	if projectID != "" {
		project, err := s.store.GetProject(ctx, projectID)
		if err != nil {
			NotFound(w, "Project")
			return
		}
		if !s.authorize(w, r, projectResource(project), ActionRead) {
			return
		}
		if !s.authorizeChatTokenProject(w, r, token, permInboxWrite, project.ID, chatRefuseForbidden) {
			return
		}
		access, err := s.chatThreadAccess(ctx, user, chatThreadRef{Project: project})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if !access.Can(ChatActionPost) {
			logAuthzDenial(r, user, projectResource(project), ActionChatPost, access.postDenial.Reason)
			chatSendPostDenied(access.Reason).write(w)
			return
		}
	} else if !requireProfileWriter(w, r) {
		return
	} else if !s.authorizeChatTokenProject(w, r, token, permInboxWrite, "", chatRefuseForbidden) {
		return
	}

	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		ValidationError(w, "no files uploaded", nil)
		return
	}
	if len(files) > MaxAttachmentsPerMessage {
		ValidationError(w, fmt.Sprintf("too many files: %d (max %d)", len(files), MaxAttachmentsPerMessage), nil)
		return
	}

	// One bad file in a selection of ten used to lose the other nine. Each file
	// now succeeds or fails on its own and the response reports both, so the
	// composer can keep what worked and name what did not.
	results := make([]attachmentUploadResult, 0, len(files))
	failures := make([]attachmentUploadFailure, 0)
	internalError := false
	for _, fh := range files {
		var result attachmentUploadResult
		var err error
		if toArtifacts {
			result, err = s.storeUploadedArtifact(ctx, maxFile, fh)
		} else {
			result, err = s.storeUploadedFile(ctx, as, wcs, projectID, user.ID(), maxFile, fh)
		}
		if err != nil {
			var rejection attachmentRejection
			if !errors.As(err, &rejection) {
				internalError = true
				s.messageLog.Error("Attachment upload failed", "file", fh.Filename, "error", err)
			}
			failures = append(failures, attachmentUploadFailure{
				Name:  fh.Filename,
				Error: uploadFailureMessage(err),
			})
			continue
		}
		results = append(results, result)
	}

	// 201 whenever something was created, even alongside failures: the
	// response body is where per-file outcomes live, and a client that got
	// attachments back has to treat the request as having created them.
	// Nothing created means nothing to report as created — 400 for a batch the
	// caller can fix, 500 if the batch died on our side. 207 Multi-Status was
	// the other candidate and was passed over: it is a WebDAV code that
	// browsers and fetch wrappers treat as an oddity, for no gain over reading
	// the body that has to be read anyway.
	status := http.StatusCreated
	if len(results) == 0 {
		status = http.StatusBadRequest
		if internalError {
			status = http.StatusInternalServerError
		}
	}

	writeJSON(w, status, map[string]interface{}{
		"attachments": results,
		"failures":    failures,
	})
}

// uploadFormMemory is how much of an upload's multipart body is held in
// memory; larger parts are spooled to temporary files by ParseMultipartForm.
const uploadFormMemory = 32 << 20

// attachmentRejection is a refusal the uploader caused and could fix — a
// blocked extension, an unreadable type, an oversized file. Anything else is
// ours and is reported as an internal error instead.
type attachmentRejection struct{ msg string }

func (e attachmentRejection) Error() string { return e.msg }

func rejectAttachment(format string, args ...interface{}) error {
	return attachmentRejection{msg: fmt.Sprintf(format, args...)}
}

// uploadFailureMessage renders a per-file failure for the composer. Rejections
// speak for themselves; internal failures are logged in full and summarised
// here, since their detail is about our storage, not the user's file.
func uploadFailureMessage(err error) string {
	var rejection attachmentRejection
	if errors.As(err, &rejection) {
		return rejection.msg
	}
	return "upload failed"
}

// storeUploadedArtifact validates and classifies one uploaded file like
// storeUploadedFile, and stores it as an upload of the caller in the
// artifact service (ptone/scion#4595). The response has the same shape;
// its id is the artifact id.
func (s *Server) storeUploadedArtifact(ctx context.Context, maxFile int64, fh *multipart.FileHeader) (attachmentUploadResult, error) {
	file, safeName, mimeType, err := openClassifiedUpload(fh, maxFile)
	if err != nil {
		return attachmentUploadResult{}, err
	}
	defer func() { _ = file.Close() }()
	return s.storeAttachmentArtifact(ctx, safeName, mimeType, file, maxFile)
}

// openClassifiedUpload checks one uploaded file against the size limit
// maxFile, the filename rules and the type classifier, and returns it
// opened and rewound, with its sanitized name and classified MIME type. A
// refusal the uploader can fix is an attachmentRejection.
func openClassifiedUpload(fh *multipart.FileHeader, maxFile int64) (multipart.File, string, string, error) {
	if fh.Size > maxFile {
		return nil, "", "", rejectAttachment("file exceeds the maximum size of %d bytes", maxFile)
	}
	safeName, err := SanitizeFilename(fh.Filename)
	if err != nil {
		return nil, "", "", attachmentRejection{msg: err.Error()}
	}
	file, err := fh.Open()
	if err != nil {
		return nil, "", "", fmt.Errorf("open uploaded file: %w", err)
	}
	head := make([]byte, contentSniffLen)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = file.Close()
		return nil, "", "", fmt.Errorf("read uploaded file: %w", err)
	}
	mimeType, err := ClassifyAttachment(safeName, head[:n])
	if err != nil {
		_ = file.Close()
		return nil, "", "", attachmentRejection{msg: err.Error()}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, "", "", fmt.Errorf("rewind uploaded file: %w", err)
	}
	return file, safeName, mimeType, nil
}

// storeUploadedFile validates, classifies, and stores one uploaded file.
func (s *Server) storeUploadedFile(
	ctx context.Context, as AttachmentStore, wcs WebChatStore,
	projectID, userID string, maxFile int64, fh *multipart.FileHeader,
) (attachmentUploadResult, error) {
	// The filename error is passed through without a prefix. Every error
	// SanitizeFilename can return already names the problem — "invalid
	// filename", or the refused extension — and the failure entry carries
	// the filename beside it, so a wrapper only stacks two subjects on one
	// line ("invalid filename: invalid filename"). Nothing here echoes the
	// uploader's text: the two extension errors interpolate a key of our own
	// blocklists (#1045). The type is classified from the content, not from
	// the Content-Type the client put on the part: that header is a claim
	// the uploader controls.
	file, safeName, mimeType, err := openClassifiedUpload(fh, maxFile)
	if err != nil {
		return attachmentUploadResult{}, err
	}
	defer func() { _ = file.Close() }()

	meta, err := as.Save(ctx, projectID, safeName, file, fh.Size, mimeType)
	if err != nil {
		return attachmentUploadResult{}, fmt.Errorf("save file: %w", err)
	}
	meta.UploadedBy = userID

	if err := wcs.CreateAttachment(ctx, meta); err != nil {
		// The blob is already on disk and nothing will ever reach it again: the
		// download path finds an attachment through the row that just failed to
		// be written, so what is left is storage no one can list or delete.
		// Aborting the batch on the first failure used to cap that at one blob
		// per request; the per-file loop makes it ten (#1089).
		if delErr := as.Delete(ctx, projectID, meta.ID); delErr != nil {
			// The blob is orphaned after all. Say so: nothing else will.
			s.messageLog.Error("Failed to delete orphaned attachment blob",
				"project_id", projectID, "attachment", meta.ID, "error", delErr)
		}
		return attachmentUploadResult{}, fmt.Errorf("save attachment metadata: %w", err)
	}

	return attachmentUploadResult{
		ID:       meta.ID,
		Name:     meta.Filename,
		MimeType: meta.MimeType,
		Size:     meta.Size,
		URL:      "/api/v1/chat/attachments/" + meta.ID,
	}, nil
}

// handleAttachmentDownload handles GET /api/v1/chat/attachments/{id}.
func (s *Server) handleAttachmentDownload(w http.ResponseWriter, r *http.Request, id string) {
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}

	ctx := r.Context()

	s.mu.RLock()
	wcs := s.webChatStore
	as := s.attachmentStore
	s.mu.RUnlock()

	// An attachment stored as an artifact (ptone/scion#4595) is resolved
	// first, whether or not hub.attachment_artifacts is on now, so files
	// stored while it was on stay readable. The artifact service decides
	// who reads it and delivers it; a caller who may not read it gets the
	// same answer as for an unknown id, and its id is never looked up in
	// the AttachmentStore.
	artifactsReady := s.attachmentArtifactsReady()
	if artifactsReady {
		switch s.attachmentService().ServeAttachment(w, r, id) {
		case artifacts.ServeWritten:
			return
		case artifacts.ServeRefused:
			logReferenceRefused(ctx, logging.RequestPath(r), "caller may not read this attachment", user)
			NotFound(w, "Attachment")
			return
		case artifacts.ServeNotFound:
			// Not an artifact attachment: look in the AttachmentStore.
		}
	}

	if wcs == nil || as == nil {
		if artifactsReady {
			// The artifact service answered for this route: an id it does
			// not know gets the same answer as one the caller may not read.
			NotFound(w, "Attachment")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Attachments not available", nil)
		return
	}

	// Look up metadata from DB.
	meta, err := wcs.GetAttachment(ctx, id)
	if err != nil || meta == nil {
		NotFound(w, "Attachment")
		return
	}

	// Authorize (canReadAttachment): a file downloads for its uploader, for
	// readers of its project, and for anyone who can read a message it is
	// attached to. Anyone else gets the same answer as for an unknown
	// attachment; the reason is logged.
	// A token reads a file of a project through project:read on that
	// project only. A token reads a file with no project only through a
	// message it may read, or as the uploader of a file not sent yet (see
	// canReadAttachment).
	var allowed bool
	if token := chatToken(ctx); token != nil && meta.ProjectID != "" {
		allowed = s.canReadProject(ctx, token, meta.ProjectID)
	} else {
		allowed = s.canReadAttachment(ctx, user, meta)
	}
	if !allowed {
		logReferenceRefused(ctx, logging.RequestPath(r), "caller may not read this attachment", user)
		NotFound(w, "Attachment")
		return
	}

	// Get file from storage.
	reader, fileMeta, err := as.Get(ctx, meta.ProjectID, id)
	if err != nil {
		NotFound(w, "Attachment")
		return
	}
	defer func() { _ = reader.Close() }()

	// Set headers.
	mimeType := meta.MimeType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)

	// R1: Prevent browsers from MIME-sniffing the response body.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Defence in depth: markup extensions are accepted as download-only and only
	// raster images are served inline, and the sandbox CSP keeps any active
	// content off the hub's origin even if opened directly.
	setUntrustedContentHeaders(w.Header(), untrustedContentSandboxCSP)

	// Content-Disposition: inline for images unless ?download=1/true is set,
	// attachment for everything else (ptone/scion#9913).
	disposition := "attachment"
	dl := r.URL.Query().Get("download")
	forceDownload := dl == "1" || dl == "true"
	if IsImageMime(mimeType) && !forceDownload {
		disposition = "inline"
	}
	// R2: Escape backslash and double-quote in the filename to prevent
	// Content-Disposition header injection (RFC 6266 §4.3).
	w.Header().Set("Content-Disposition", contentDisposition(disposition, meta.Filename))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fileMeta.Size))
	w.Header().Set("Cache-Control", "private, max-age=3600")

	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, reader)
}

// attachmentUploadFailure is one file the batch could not take, named so the
// composer can say which of the dropped files did not make it and why.
type attachmentUploadFailure struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

type attachmentUploadResult struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mime"`
	Size     int64  `json:"size"`
	URL      string `json:"url"`
}

// truncatePreview truncates a message to maxLen runes for preview display.
func truncatePreview(s string, maxLen int) string {
	if maxLen < 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}
