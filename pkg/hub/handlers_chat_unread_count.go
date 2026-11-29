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
	"fmt"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// chatUnreadCountResponse is the body of GET /api/v1/chat/unread-count.
type chatUnreadCountResponse struct {
	// Conversations is Threads + DMs: the number to show on the badge.
	Conversations int `json:"conversations"`
	// Threads counts the unmuted threads with an unread latest message in
	// the spaces the rail lists whose project the caller is a member of:
	// the sum of the unreadCount values GET /api/v1/chat/spaces reports.
	Threads int `json:"threads"`
	// DMs counts the caller's unmuted DMs with an unread latest message,
	// leaving out DMs with deleted agents.
	DMs int `json:"dms"`
}

// handleChatUnreadCount handles GET /api/v1/chat/unread-count: the number of
// conversations with unread messages, as the chat rail shows them.
//
// Threads are counted by the rollup GET /api/v1/chat/spaces uses
// (chatVisibleSpaces, chatMemberProjectIDs and chatSpaceRollups), so the
// badge's thread count is the sum of the rail's space badges: every
// unmuted thread with an unread latest message in a non-template project
// the caller can read and is an explicit member of (chatMemberProjectIDs;
// admin rights alone are not membership), whether or not the caller is a
// participant of the thread.
//
// A DM counts when the caller is one of its parties (webchat_dm), its peer
// is not a deleted agent, the caller has not muted it, and its latest
// message is not the caller's read watermark: the DMs the rail's Unread
// DMs list shows, from GET /api/v1/chat/dms.
//
// The cost is a constant number of batched queries however many
// conversations the caller has; it never fans out per project.
func (s *Server) handleChatUnreadCount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	user := GetUserIdentityFromContext(r.Context())
	if user == nil {
		Forbidden(w)
		return
	}
	// The count reads the caller's own read state: a token needs
	// inbox:read. Its thread count covers the spaces it can read, and its
	// DM count only the DMs it may read (chatTokenDMVisible).
	if _, ok := s.requireChatSelector(w, r, permInboxRead); !ok {
		return
	}

	resp, err := s.chatUnreadCount(r.Context(), GetIdentityFromContext(r.Context()), user.ID())
	if err != nil {
		s.messageLog.Error("chat unread count failed", "userID", user.ID(), "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "failed to count unread conversations", nil)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

type chatUnreadThread struct {
	topic   WebChatTopic
	project *store.Project
}

type chatUnreadDM struct {
	dm            WebChatDM
	lastMessageAt time.Time
	peerAgent     *store.Agent
}

type chatUnreadDetail struct {
	counts        chatUnreadCountResponse
	unreadThreads []chatUnreadThread
	unreadDMs     []chatUnreadDM
	visibleSpaces map[string]*store.Project
	storeNil      bool
}

// chatUnreadCount computes the unread conversation count for userID, with
// identity deciding project read access.
func (s *Server) chatUnreadCount(ctx context.Context, identity Identity, userID string) (chatUnreadCountResponse, error) {
	detail, err := s.chatUnreadDetail(ctx, identity, userID, chatToken(ctx))
	if err != nil {
		return chatUnreadCountResponse{}, err
	}
	return detail.counts, nil
}

// chatUnreadDetail computes the unread conversation counts along with the
// unread threads and DMs that contributed to them. Both /api/v1/chat/unread-count
// and the inbox summary chat category use this function so their counts and
// token scoping always agree.
func (s *Server) chatUnreadDetail(ctx context.Context, identity Identity, userID string, token *ScopedUserIdentity) (chatUnreadDetail, error) {
	var detail chatUnreadDetail

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		detail.storeNil = true
		return detail, nil
	}

	spaces, err := s.chatVisibleSpaces(ctx, identity)
	if err != nil {
		return detail, err
	}
	detail.visibleSpaces = make(map[string]*store.Project, len(spaces))
	for _, p := range spaces {
		detail.visibleSpaces[p.ID] = p
	}

	members, err := s.chatMemberProjectIDs(ctx, userID)
	if err != nil {
		return detail, fmt.Errorf("member projects: %w", err)
	}
	// Only member spaces count toward the badge, so only their topics are
	// read: a non-member space would load its topics for a zero count.
	memberSpaces := make([]*store.Project, 0, len(spaces))
	for _, p := range spaces {
		if members[p.ID] {
			memberSpaces = append(memberSpaces, p)
		}
	}
	rollups, err := chatSpaceRollupsStrict(ctx, wcs, userID, memberSpaces, members, s.chatSpacesBatch)
	if err != nil {
		return detail, fmt.Errorf("space rollups: %w", err)
	}
	for _, p := range memberSpaces {
		ru := rollups[p.ID]
		detail.counts.Threads += ru.unreadCount
		for _, t := range ru.unreadTopics {
			detail.unreadThreads = append(detail.unreadThreads, chatUnreadThread{
				topic:   t,
				project: p,
			})
		}
	}

	dms, err := wcs.ListDMs(ctx, userID)
	if err != nil {
		return detail, fmt.Errorf("list DMs: %w", err)
	}
	// A DM with a deleted agent is not counted (the rail does not list it
	// as unread either); /chat/dms flags it as peerDeleted by the same rule.
	deletedPeers, peerAgents, err := s.chatDeletedAgentPeers(ctx, dms)
	if err != nil {
		return detail, err
	}
	var tokenCheck *selfScopeCheck
	if token != nil {
		tokenCheck = s.newSelfScopeCheck(ctx, token, permInboxRead)
	}
	visibleDMs := make([]WebChatDM, 0, len(dms))
	dmKeys := make([]string, 0, len(dms))
	for _, dm := range dms {
		if dm.PeerKind == "agent" && deletedPeers[dm.PeerID] {
			continue
		}
		if token != nil && !s.chatTokenDMVisible(ctx, token, tokenCheck, dm.ConversationKey) {
			continue
		}
		visibleDMs = append(visibleDMs, dm)
		dmKeys = append(dmKeys, dm.ConversationKey)
	}
	// Resolve DM conversations once to both exclude archived DMs (design §3.1)
	// and fetch latest visible messages without a second external-ref lookup.
	var refByKey map[string]string
	var convsByRef map[string]*store.Conversation
	if len(dmKeys) > 0 {
		var convErr error
		refByKey, convsByRef, convErr = s.resolveDMConversations(ctx, dmKeys)
		if convErr != nil {
			return detail, convErr
		}
		activeDMs := visibleDMs[:0]
		activeKeys := dmKeys[:0]
		for _, dm := range visibleDMs {
			if c := convsByRef[refByKey[dm.ConversationKey]]; c != nil && c.ArchivedAt != nil {
				continue
			}
			activeDMs = append(activeDMs, dm)
			activeKeys = append(activeKeys, dm.ConversationKey)
		}
		visibleDMs = activeDMs
		dmKeys = activeKeys
	}
	// The DM list derives unread from the latest message, not from the
	// webchat_dm watermark; use the same source so the badge and the list
	// agree. Unlike the list, a failed read fails the count, as the thread
	// path does, rather than reporting every DM as read.
	dmLast, err := s.nativeDMLastMessagesFromConversations(ctx, dmKeys, refByKey, convsByRef)
	if err != nil {
		return detail, fmt.Errorf("DM last messages: %w", err)
	}

	readMap, err := chatReadStatesBatched(ctx, wcs, userID, dmKeys, s.chatSpacesBatch.withDefaults().readStates)
	if err != nil {
		return detail, err
	}

	for _, dm := range visibleDMs {
		lastID := ""
		var lastAt time.Time
		if msg := dmLast[dm.ConversationKey]; msg != nil {
			lastID = msg.ID
			lastAt = msg.CreatedAt
		}
		if lastAt.IsZero() {
			lastAt = dm.LastActivityAt
		}
		if chatConversationUnread(lastID, readMap, dm.ConversationKey) {
			detail.counts.DMs++
			var agent *store.Agent
			if dm.PeerKind == "agent" {
				agent = peerAgents[dm.PeerID]
			}
			detail.unreadDMs = append(detail.unreadDMs, chatUnreadDM{
				dm:            dm,
				lastMessageAt: lastAt,
				peerAgent:     agent,
			})
		}
	}
	detail.counts.Conversations = detail.counts.Threads + detail.counts.DMs
	return detail, nil
}

// chatConversationUnread reports whether a conversation whose latest message
// is lastMessageID counts as unread for the owner of readMap: it has a
// message, is not muted, and the read watermark is not at that message.
func chatConversationUnread(lastMessageID string, readMap map[string]WebChatReadState, key string) bool {
	if lastMessageID == "" {
		return false
	}
	rs, ok := readMap[key]
	if !ok {
		return true
	}
	return !rs.Muted && rs.LastReadMessageID != lastMessageID
}

// chatReadStatesBatched reads userID's read states for keys in batches of
// batch keys, keyed by conversation key. A batch of zero or less uses the
// default read-state batch size.
func chatReadStatesBatched(ctx context.Context, wcs WebChatStore, userID string, keys []string, batch int) (map[string]WebChatReadState, error) {
	if batch <= 0 {
		batch = defaultChatSpacesReadStateBatch
	}
	out := make(map[string]WebChatReadState, len(keys))
	for start := 0; start < len(keys); start += batch {
		end := min(start+batch, len(keys))
		states, err := wcs.GetReadStates(ctx, userID, keys[start:end])
		if err != nil {
			return nil, fmt.Errorf("read states: %w", err)
		}
		for _, rs := range states {
			out[rs.ConversationKey] = rs
		}
	}
	return out, nil
}
