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
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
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

// visitorHasActiveGrant reports whether visitorID holds at least one currently
// active project-visitor grant whose project still exists.
func (s *Server) visitorHasActiveGrant(ctx context.Context, visitorID string) bool {
	if s.store == nil || visitorID == "" {
		return false
	}
	bindings, err := s.visitorGrantBindings(ctx, visitorID)
	if err != nil || len(bindings) == 0 {
		return false
	}
	now := time.Now()
	for _, rb := range bindings {
		if !isBindingActive(rb, now) {
			continue
		}
		proj, pErr := s.store.GetProject(ctx, rb.ScopeID)
		if pErr == nil && proj != nil {
			return true
		}
	}
	return false
}

// visitorMayReceiveInboxMessage enforces P5's visitor DM authorization rules
// per delivered inbox message: the conversation must be a direct DM between
// the visitor and a non-deleted agent in a project where the visitor holds a
// current active grant and may message the agent.
func (s *Server) visitorMayReceiveInboxMessage(ctx context.Context, visitor *VisitorIdentity, convID string) bool {
	if visitor == nil || convID == "" {
		return false
	}
	conv, agent, err := s.matchVisitorOwnDMConversation(ctx, visitor, convID)
	if err != nil || conv == nil || agent == nil {
		return false
	}
	if allowed, _, _ := s.authorizeAgentMessage(ctx, visitor, agent, false); !allowed {
		return false
	}
	return authorizeDMRead(conv, visitor.Type(), visitor.ID())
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

	var (
		visitor *VisitorIdentity
		token   *ScopedUserIdentity
		user    UserIdentity
		userID  string
	)

	if isVisitorIdentity(identity) {
		v, ok := identity.(*VisitorIdentity)
		if !ok || v == nil {
			writeVisitorRefusal(w)
			return
		}
		// Double gate: visitors are admitted only while both
		// federation.project_visitors and hub.mcp_server are enabled.
		if !s.experimentEnabled(experiments.FederationProjectVisitors) || !s.experimentEnabled(experiments.MCPServer) {
			logAuthzDenial(r, identity, Resource{Type: "user", ID: identity.ID()}, ActionRead, "user messages stream visitor experiment is off")
			writeVisitorRefusal(w)
			return
		}
		cred := GetCredentialContextFromContext(ctx)
		if cred.Kind == "" {
			cred = credentialContextForIdentity(identity)
		}
		if cred.Kind != CredentialKindFederation {
			logAuthzDenial(r, identity, Resource{Type: "user", ID: identity.ID()}, ActionRead, "visitor stream requires federation credential")
			writeVisitorRefusal(w)
			return
		}
		visitor = v
		user = v
		userID = v.ID()
	} else {
		var cls inboxCredential
		cls, token = inboxCredentialOf(ctx)
		if cls != inboxCredentialSession && cls != inboxCredentialToken {
			logAuthzDenial(r, identity, Resource{Type: "user", ID: identity.ID()}, ActionRead, "credential cannot stream user inbox messages")
			Forbidden(w)
			return
		}
		u, ok := identity.(UserIdentity)
		if !ok || isNilIdentity(u) {
			Forbidden(w)
			return
		}
		user = u
		userID = u.ID()
	}

	// Subscribe to membership changes BEFORE authorizing the token or visitor
	// grants so a revocation published during setup is queued and re-checked
	// immediately when the loop starts (ptone/scion#7494).
	membershipCh, unsubscribeMembership := subscribeMembershipChanged(ep, userID)
	defer unsubscribeMembership()

	if visitor != nil {
		if !s.visitorHasActiveGrant(ctx, userID) {
			logAuthzDenial(r, identity, Resource{Type: "user", ID: userID}, ActionRead, "visitor has no active project grant")
			writeVisitorRefusal(w)
			return
		}
	} else if token != nil {
		if !s.authorizeInboxToken(w, r, token, permInboxRead) {
			return
		}
	} else if s.store != nil && userID != "" {
		if u, err := s.store.GetUser(ctx, userID); classifyUserAccount(u, err) != accountAllowed {
			Forbidden(w)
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
	// Visitors only ever receive own-DM messages, so they subscribe only to the
	// DM subjects (never user.<id>.chat.message). A web-channel DM addressed to
	// the user fires on both user.<id>.message and user.<id>.chat.dm, so the
	// loop deduplicates by message ID.
	var (
		ch          <-chan Event
		unsubscribe func()
	)
	if visitor != nil {
		ch, _, unsubscribe = subscribeEvictable(ep,
			"user."+userID+".chat.dm",
			"user."+userID+".message",
		)
	} else {
		ch, _, unsubscribe = subscribeEvictable(ep,
			"user."+userID+".chat.message",
			"user."+userID+".chat.dm",
			"user."+userID+".message",
		)
	}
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

	// stillAuthorized re-checks the credential, visitor grants, and membership
	// while the stream is open. A revoked/expired UAT, a suspended user, a
	// project-boundary UAT whose holder left its boundary project, or a visitor
	// whose project grants were revoked/expired ends the stream.
	stillAuthorized := func() bool {
		if visitor != nil {
			if !s.experimentEnabled(experiments.FederationProjectVisitors) || !s.experimentEnabled(experiments.MCPServer) {
				return false
			}
			if s.store == nil || userID == "" {
				return false
			}
			u, err := s.store.GetUser(ctx, userID)
			if err != nil || !userAccountActive(u) {
				return false
			}
			return s.visitorHasActiveGrant(ctx, userID)
		}
		if token != nil {
			if !s.bearerStillValid(ctx) {
				return false
			}
			allowed, _ := s.newSelfScopeCheck(ctx, identity, permInboxRead).Decide(tokenBoundaryProject(token))
			return allowed
		}
		if s.store != nil && userID != "" {
			u, err := s.store.GetUser(ctx, userID)
			if classifyUserAccount(u, err) != accountAllowed {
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
		if membershipChangedReason(mevt) == membershipChangedReasonUserMerged {
			endStreamForCredential(ctx, w, flusher)
			return true
		}
		if unlinkedID, ok := membershipChangedUnlinkedIdentity(mevt); ok && user != nil && userIdentityLoginID(user) != "" && userIdentityLoginID(user) == unlinkedID {
			endStreamForCredential(ctx, w, flusher)
			return true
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
			if visitor != nil && !s.experimentEnabled(experiments.FederationProjectVisitors) {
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
			if visitor != nil {
				if !s.visitorMayReceiveInboxMessage(ctx, visitor, payload.ConversationID) {
					continue
				}
				payload.Metadata = nil
				if len(payload.Attachments) > 0 {
					payload.Attachments = s.streamAttachmentRefs(ctx, payload.ID)
				}
			} else if token != nil {
				if !s.tokenMayReceiveInboxMessage(ctx, token, payload) {
					continue
				}
				// Artifact refs are session-only (ptone/scion#4596); rebuild
				// attachments through the same stores and read decision as
				// REST chat history so artifact attachments cannot slip past
				// JSON decoding (where AttachmentRef.artifact is unexported).
				payload.Metadata = nil
				if len(payload.Attachments) > 0 {
					payload.Attachments = s.streamAttachmentRefs(ctx, payload.ID)
				}
			} else if payload.ProjectID != "" && s.authzService != nil && s.store != nil {
				proj, err := s.store.GetProject(ctx, payload.ProjectID)
				if err != nil || proj == nil || !s.authzService.CheckAccess(ctx, user, projectResource(proj), ActionRead).Allowed {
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
			if visitor != nil && !stillAuthorized() {
				endStreamForCredential(ctx, w, flusher)
				return
			}
			_, _ = fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n")
			flusher.Flush()

		case <-expRecheck.C:
			if !s.experimentEnabled(experiments.MCPServer) {
				return
			}
			if visitor != nil && !stillAuthorized() {
				endStreamForCredential(ctx, w, flusher)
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

// tokenMayReceiveInboxMessage enforces exact REST parity for UAT callers on
// GET /api/v1/users/me/messages/stream: every delivered message must pass the
// same conversation-read and project/agent scope checks that
// GET /api/v1/conversations/{id}/messages and /watch enforce under the token.
func (s *Server) tokenMayReceiveInboxMessage(ctx context.Context, token *ScopedUserIdentity, payload UserMessageEvent) bool {
	if token == nil || s.store == nil || s.authzService == nil {
		return false
	}
	if payload.ConversationID != "" {
		conv, err := s.store.GetConversation(ctx, payload.ConversationID)
		if err != nil || conv == nil {
			return false
		}
		if conv.Kind == "direct" {
			if !authorizeDMRead(conv, token.Type(), token.ID()) {
				return false
			}
		} else {
			allowed, err := s.canReadGroupConversation(ctx, token, conv)
			if err != nil || !allowed {
				return false
			}
		}
		allowed, err := s.tokenMayReadConversation(ctx, token, s.newSelfScopeCheck(ctx, token, permInboxRead), conv)
		return err == nil && allowed
	}
	// Legacy message without a conversation row: require inbox:read within the
	// token boundary plus project:read / agent:read under the token itself.
	allowed, _ := s.newSelfScopeCheck(ctx, token, permInboxRead).Decide(payload.ProjectID)
	if !allowed {
		return false
	}
	if payload.ProjectID != "" {
		proj, err := s.store.GetProject(ctx, payload.ProjectID)
		if err != nil || proj == nil || !s.authzService.CheckAccess(ctx, token, projectResource(proj), ActionRead).Allowed {
			return false
		}
	}
	if payload.AgentID != "" {
		agent, err := s.store.GetAgent(ctx, payload.AgentID)
		if err != nil || agent == nil || !s.authzService.CheckAccess(ctx, token, agentResource(agent), ActionRead).Allowed {
			return false
		}
	}
	return true
}

// streamAttachmentRefs rebuilds the attachment list of msgID for non-session
// callers on GET /api/v1/users/me/messages/stream using the same stores and
// read decision (MayReadAttachments) as REST chat history. This replaces
// legacyAttachmentRefs on JSON-decoded bus payloads, where the unexported
// AttachmentRef.artifact marker is lost across serialization.
func (s *Server) streamAttachmentRefs(ctx context.Context, msgID string) []AttachmentRef {
	if msgID == "" {
		return nil
	}
	var byMsg map[string][]AttachmentRef
	if wcs := s.webChatStore; wcs != nil {
		if got, err := wcs.GetAttachmentsByMessages(ctx, []string{msgID}); err == nil && len(got[msgID]) > 0 {
			byMsg = make(map[string][]AttachmentRef, 1)
			refs := make([]AttachmentRef, 0, len(got[msgID]))
			for _, a := range got[msgID] {
				refs = append(refs, AttachmentRef{
					ID:       a.ID,
					Name:     a.Filename,
					MimeType: a.MimeType,
					Size:     a.Size,
				})
			}
			byMsg[msgID] = refs
		}
	}
	byMsg = s.mergeArtifactAttachments(ctx, []string{msgID}, byMsg)
	return byMsg[msgID]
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
