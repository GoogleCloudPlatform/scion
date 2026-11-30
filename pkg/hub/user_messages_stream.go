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
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Tunable intervals for GET /api/v1/users/me/messages/stream. Tests shorten
// them to exercise heartbeat, experiment re-check, and max-age termination
// deterministically.
var (
	userMessagesStreamHeartbeat  = 30 * time.Second
	userMessagesStreamExpRecheck = 15 * time.Second
	userMessagesStreamMaxAge     = 10 * time.Minute
)

const userMessagesStreamDedupCap = 256

// handleUserMeMessagesStream serves GET /api/v1/users/me/messages/stream as an
// SSE stream of best-effort inbox messages across all conversations for the
// authenticated user (design §12.2(2), ptone/scion#9665).
//
// Non-GET methods return 405 before the experiment gate, which returns 404
// while hub.mcp_server is off.
func (s *Server) handleUserMeMessagesStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	s.requireExperiment(experiments.MCPServer, s.streamUserMeMessages)(w, r)
}

func (s *Server) streamUserMeMessages(w http.ResponseWriter, r *http.Request) {
	if _, isNoop := s.events.(noopEventPublisher); isNoop || s.events == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"Real-time message streaming is not available on this hub", nil)
		return
	}
	ep := s.events

	ctx, endStream := s.shutdownMark.streamContext(r)
	defer endStream()

	if GetAgentIdentityFromContext(ctx) != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "agents cannot stream user inbox messages", nil)
		return
	}
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		Unauthorized(w)
		return
	}
	if isVisitorIdentity(identity) {
		logAuthzDenial(r, identity, Resource{Type: "user", ID: identity.ID()}, ActionRead, "user messages stream is not open to visitors")
		writeVisitorRefusal(w)
		return
	}
	cls, token := inboxCredentialOf(ctx)
	if cls != inboxCredentialSession && cls != inboxCredentialToken {
		logAuthzDenial(r, identity, Resource{Type: "user", ID: identity.ID()}, ActionRead, "credential cannot stream user inbox messages")
		Forbidden(w)
		return
	}
	user, ok := identity.(UserIdentity)
	if !ok || isNilIdentity(user) {
		Forbidden(w)
		return
	}
	userID := user.ID()

	// Subscribe to membership changes BEFORE authorizing the token so a
	// membership change published during setup is queued and re-checked
	// immediately when the loop starts (ptone/scion#7494).
	membershipCh, unsubscribeMembership := subscribeMembershipChanged(ep, userID)
	defer unsubscribeMembership()

	if cls == inboxCredentialToken {
		if !s.authorizeInboxToken(w, r, token, permInboxRead) {
			return
		}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		slog.Debug("Failed to clear write deadline for user messages stream", "error", err)
	}

	// Subscribe BEFORE flushing headers so messages published as soon as the
	// client sees the stream open cannot race the subscribe.
	//
	// Per-user message fan-out spans three subjects:
	//   - user.<id>.chat.message: group/topic thread messages (PublishChatMemberMessage)
	//   - user.<id>.chat.dm:      web-channel DM messages (PublishUserMessage)
	//   - user.<id>.message:      all messages addressed to user:<id> (PublishUserMessage)
	// A web-channel DM addressed to the user fires on both user.<id>.message
	// and user.<id>.chat.dm, so the loop deduplicates by message ID.
	ch, unsubscribe := ep.Subscribe(
		"user."+userID+".chat.message",
		"user."+userID+".chat.dm",
		"user."+userID+".message",
	)
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(userMessagesStreamHeartbeat)
	defer heartbeat.Stop()

	expRecheck := time.NewTicker(userMessagesStreamExpRecheck)
	defer expRecheck.Stop()

	recheck, stopRecheck := streamTokenRecheck(ctx)
	defer stopRecheck()

	timeout := time.NewTimer(userMessagesStreamMaxAge)
	defer timeout.Stop()

	// stillAuthorized re-checks the credential and membership while the stream
	// is open. A revoked/expired UAT, a suspended user, or a project-boundary
	// UAT whose holder left its boundary project ends the stream.
	stillAuthorized := func() bool {
		if token != nil {
			if !s.bearerStillValid(ctx) {
				return false
			}
			allowed, _ := s.newSelfScopeCheck(ctx, identity, permInboxRead).decide(tokenBoundaryProject(token))
			return allowed
		}
		if s.store != nil && userID != "" {
			if u, err := s.store.GetUser(ctx, userID); err == nil && u != nil && u.Status == store.UserStatusSuspended {
				return false
			}
		}
		return true
	}

	recheckMembership := func(mevt Event, ok bool) bool {
		if !ok {
			return true
		}
		if !membershipChangedNames(mevt, userID) {
			return false
		}
		if !stillAuthorized() {
			endStreamForCredential(ctx, w, flusher)
			return true
		}
		return false
	}

	drainMembership := func() bool {
		for {
			select {
			case mevt, ok := <-membershipCh:
				if recheckMembership(mevt, ok) {
					return true
				}
			default:
				return false
			}
		}
	}

	// underlyingUser is used for per-message project read checks so a
	// hub-boundary UAT carrying inbox:read (without project:read) still checks
	// the holder's current project membership without rebuilding the identity
	// (preserving ViewAsMember and all identity attributes).
	underlyingUser := user
	if token != nil && token.UserIdentity != nil {
		underlyingUser = token.UserIdentity
	}
	seen := newMessageIDRing(userMessagesStreamDedupCap)

	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return
			}
			if drainMembership() {
				return
			}
			if !s.experimentEnabled(experiments.MCPServer) {
				return
			}
			var payload UserMessageEvent
			if err := json.Unmarshal(evt.Data, &payload); err != nil {
				continue
			}
			// Inbox stream delivers messages *to* the caller, not echoes of
			// the caller's own sends.
			if payload.SenderID == userID {
				continue
			}
			if payload.ID != "" && !seen.add(payload.ID) {
				continue
			}
			if token != nil {
				allowed, _ := s.newSelfScopeCheck(ctx, identity, permInboxRead).decide(payload.ProjectID)
				if !allowed {
					continue
				}
				// Artifact refs and artifact-backed attachments are session-only
				// (ptone/scion#4596).
				payload.Metadata = nil
				payload.Attachments = legacyAttachmentRefs(payload.Attachments)
			}
			if payload.ProjectID != "" && s.authzService != nil && s.store != nil {
				proj, err := s.store.GetProject(ctx, payload.ProjectID)
				if err != nil || proj == nil || !s.authzService.CheckAccess(ctx, underlyingUser, projectResource(proj), ActionRead).Allowed {
					continue
				}
			}
			if payload.Cursor == "" && payload.ConversationID != "" && payload.ID != "" && s.store != nil {
				if seq, err := s.store.MessageConversationSeq(ctx, payload.ConversationID, payload.ID); err == nil && seq > 0 {
					payload.Cursor = string(eventfeed.EncodeCursor(payload.ConversationID, seq))
				}
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", encoded)
			flusher.Flush()

		case <-heartbeat.C:
			if !s.experimentEnabled(experiments.MCPServer) {
				return
			}
			_, _ = fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n")
			flusher.Flush()

		case <-expRecheck.C:
			if !s.experimentEnabled(experiments.MCPServer) {
				return
			}

		case <-recheck:
			if !s.experimentEnabled(experiments.MCPServer) {
				return
			}
			if !stillAuthorized() {
				endStreamForCredential(ctx, w, flusher)
				return
			}

		case mevt, ok := <-membershipCh:
			if recheckMembership(mevt, ok) {
				return
			}

		case <-timeout.C:
			_, _ = fmt.Fprint(w, "event: timeout\ndata: {\"message\":\"stream timeout, please reconnect\"}\n\n")
			flusher.Flush()
			return

		case <-ctx.Done():
			return
		}
	}
}

// messageIDRing is a small bounded FIFO deduplication set for message IDs seen
// on a single SSE stream.
type messageIDRing struct {
	cap   int
	ring  []string
	idx   int
	items map[string]struct{}
}

func newMessageIDRing(capacity int) *messageIDRing {
	return &messageIDRing{
		cap:   capacity,
		ring:  make([]string, capacity),
		items: make(map[string]struct{}, capacity),
	}
}

// add records id and returns true if id was not already in the ring.
func (r *messageIDRing) add(id string) bool {
	if _, exists := r.items[id]; exists {
		return false
	}
	if old := r.ring[r.idx]; old != "" {
		delete(r.items, old)
	}
	r.ring[r.idx] = id
	r.items[id] = struct{}{}
	r.idx = (r.idx + 1) % r.cap
	return true
}
