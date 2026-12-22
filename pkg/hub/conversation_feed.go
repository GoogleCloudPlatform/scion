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
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventfeed"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	defaultConversationWatchWait = 30 * time.Second
	// minConversationWatchSSEWait is the minimum per-iteration wait (heartbeat
	// cadence) for SSE /watch streams so callers cannot force a tight
	// Poll/OnIdle loop with a sub-second wait (ptone/scion#10163).
	minConversationWatchSSEWait = time.Second
	watchWriteDeadlineGrace     = 10 * time.Second
	// watchEarlyReturnRetryAfter is the pacing hint (retryAfterMs) returned on
	// shutdown-drain and membership-revocation early returns so streaming
	// clients do not tight-loop re-polls.
	watchEarlyReturnRetryAfter = time.Second
	// watchSSEMaxDuration caps the lifetime of a single /watch SSE stream so
	// idle connections do not accumulate indefinitely; clients reconnect with
	// their last cursor.
	watchSSEMaxDuration = 10 * time.Minute
)

var (
	errStreamCredentialEnded = errors.New("stream credential no longer valid")
	errStreamExperimentOff   = errors.New("mcp server experiment disabled")
)

// conversationMessageWakeEvent is the slim payload published on
// conversation.<id>.message by feedNotifier. The database is the authoritative
// log; this event is only a coalesced wakeup doorbell (ptone/scion#8136 §3.3).
type conversationMessageWakeEvent struct {
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Seq            int64  `json:"seq"`
}

// feedNotifier implements entadapter.MessagePublisher and publishes only the
// slim conversation.<id>.message wakeup subject after MessageStore.CreateMessage
// commits. It does NOT call EventPublisher.PublishUserMessage, avoiding double
// publication of existing chat/inbox subjects.
type feedNotifier struct {
	events func() EventPublisher
}

// PublishUserMessage announces that msg was persisted in its conversation.
func (n *feedNotifier) PublishUserMessage(_ context.Context, msg *store.Message) error {
	if msg == nil || msg.ConversationID == "" {
		return nil
	}
	ep := n.events()
	if ep == nil {
		return nil
	}
	ep.PublishRaw("conversation."+msg.ConversationID+".message", conversationMessageWakeEvent{
		ConversationID: msg.ConversationID,
		MessageID:      msg.ID,
		Seq:            msg.ConversationSeq,
	})
	return nil
}

// feedWaker adapts EventPublisher.Subscribe("conversation.<id>.message") to
// eventfeed.Waker with a 1-slot coalescing channel.
type feedWaker struct {
	events func() EventPublisher
}

// Subscribe returns a 1-slot coalescing channel that receives when
// conversationID may have new messages, along with a cancel function.
func (w *feedWaker) Subscribe(conversationID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	ep := w.events()
	if ep == nil {
		return ch, func() {}
	}
	evCh, unsub := ep.Subscribe("conversation." + conversationID + ".message")
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case _, ok := <-evCh:
				if !ok {
					return
				}
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
	}()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			close(done)
			unsub()
		})
	}
	return ch, cancel
}

// getEventPublisher returns the currently configured EventPublisher safely.
func (s *Server) getEventPublisher() EventPublisher {
	s.mu.RLock()
	ep := s.events
	s.mu.RUnlock()
	return ep
}

// convReadDenial carries a structured authorization or lookup failure from
// authorizeConversationRead so HTTP handlers map it to the exact same status
// codes and error payloads without writing to ResponseWriter inside the
// authorizer itself.
type convReadDenial struct {
	status      int
	code        string
	message     string
	tokenRefuse bool
	token       *ScopedUserIdentity
	storeErr    error
	authzDenied bool
	resource    Resource
	action      Action
	decision    Decision
}

func (d *convReadDenial) Error() string {
	if d.storeErr != nil {
		return d.storeErr.Error()
	}
	if d.message != "" {
		return d.message
	}
	return eventfeed.ErrForbidden.Error()
}

func (d *convReadDenial) Unwrap() error {
	if d.storeErr != nil {
		return d.storeErr
	}
	return eventfeed.ErrForbidden
}

// authorizeConversationReadByID enforces credential, existence, and read
// authorization for conversation id, returning the conversation on success or
// a typed denial / store error without writing to w. Shared by
// handleConvListMessages and handleConvWatch for exact authz parity
// (ptone/scion#8136 §3.5).
func (s *Server) authorizeConversationReadByID(ctx context.Context, r *http.Request, id string) (*store.Conversation, error) {
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		return nil, &convReadDenial{status: http.StatusForbidden}
	}
	cls, token := inboxCredentialOf(ctx)
	if cls == inboxCredentialRefused {
		// Defense-in-depth for project visitors admitted by routeGuard on
		// GET /api/v1/conversations/{id}/{messages,watch} while both
		// federation.project_visitors and hub.mcp_server are enabled.
		visitor, isVisitor := identity.(*VisitorIdentity)
		if !isVisitor || visitor == nil {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		if !s.experimentEnabled(experiments.FederationProjectVisitors) || !s.experimentEnabled(experiments.MCPServer) {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		cred := GetCredentialContextFromContext(ctx)
		if cred.Kind == "" {
			cred = credentialContextForIdentity(identity)
		}
		if cred.Kind != CredentialKindFederation {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		conv, agent, err := s.matchVisitorOwnDMConversation(ctx, visitor, id)
		if errors.Is(err, errVisitorTargetRefused) {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		if err != nil {
			return nil, &convReadDenial{storeErr: err}
		}
		if allowed, _, _ := s.authorizeAgentMessage(ctx, visitor, agent, false); !allowed {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		if !authorizeDMRead(conv, identity.Type(), identity.ID()) {
			return nil, &convReadDenial{status: http.StatusForbidden}
		}
		return conv, nil
	}
	conv, err := s.store.GetConversation(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeConversationReadChecked(ctx, identity, cls, token, conv); err != nil {
		return nil, err
	}
	return conv, nil
}

func (s *Server) authorizeConversationReadChecked(ctx context.Context, identity Identity, cls inboxCredential, token *ScopedUserIdentity, conv *store.Conversation) error {
	if conv.Kind == "direct" {
		if !authorizeDMRead(conv, identity.Type(), identity.ID()) {
			return &convReadDenial{status: http.StatusForbidden}
		}
		if err := s.checkCrossProjectReadGate(ctx, conv, nil); err != nil {
			return err
		}
	} else {
		if err := s.checkGroupConversationAccess(ctx, identity, conv, ActionRead); err != nil {
			return err
		}
	}

	if cls == inboxCredentialToken {
		ok, err := s.tokenMayReadConversation(ctx, token, s.newSelfScopeCheck(ctx, token, permInboxRead), conv)
		if err != nil {
			return &convReadDenial{storeErr: err}
		}
		if !ok {
			return &convReadDenial{status: http.StatusForbidden, tokenRefuse: true, token: token}
		}
	}

	return nil
}

// checkCrossProjectReadGate is the non-HTTP-writing counterpart of
// enforceCrossProjectReadGate.
func (s *Server) checkCrossProjectReadGate(ctx context.Context, conv *store.Conversation, msg *store.Message) error {
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil || conv.Kind != "direct" {
		return nil
	}
	peerKind, peerID, inKey, err := dmKeyPeer(conv, agentIdent.ID())
	if err != nil {
		return &convReadDenial{
			status:  http.StatusForbidden,
			code:    ErrCodeForbidden,
			message: "cross-project read denied: unparseable conversation key",
		}
	}
	if !inKey {
		return nil
	}
	var stampedPeerProject *string
	if msg != nil {
		stampedPeerProject = peerProjectFromRow(msg, peerKind, peerID)
	}
	decision, reason := s.crossProjectPeerAllowed(ctx, agentIdent.ProjectID(), peerKind, peerID, stampedPeerProject)
	switch decision {
	case peerAllowed:
		return nil
	case peerDenied403:
		return &convReadDenial{
			status:  http.StatusForbidden,
			code:    ErrCodeForbidden,
			message: reason,
		}
	default:
		return &convReadDenial{
			status:  http.StatusInternalServerError,
			code:    ErrCodeInternalError,
			message: "Internal server error verifying peer agent",
		}
	}
}

// checkGroupConversationAccess is the single non-HTTP-writing implementation of
// group conversation access control, wrapped by authorizeGroupConversationAccess
// and called by authorizeConversationReadChecked (ptone/scion#8136).
func (s *Server) checkGroupConversationAccess(ctx context.Context, identity Identity, conv *store.Conversation, action Action) error {
	if conv.ProjectID == nil || *conv.ProjectID == "" {
		if identity == nil {
			return &convReadDenial{status: http.StatusForbidden}
		}
		allowed, err := s.canReadGroupConversation(ctx, identity, conv)
		if err != nil {
			return &convReadDenial{storeErr: err}
		}
		if !allowed {
			return &convReadDenial{status: http.StatusForbidden}
		}
		return nil
	}

	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if agentIdent.ProjectID() != *conv.ProjectID {
			return &convReadDenial{status: http.StatusForbidden}
		}
	}

	project, err := s.store.GetProject(ctx, *conv.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &convReadDenial{status: http.StatusForbidden}
		}
		return &convReadDenial{storeErr: err}
	}

	if identity == nil {
		return &convReadDenial{status: http.StatusUnauthorized}
	}

	res := projectResource(project)
	decision := s.authzService.CheckAccess(ctx, identity, res, action)
	if !decision.Allowed {
		return &convReadDenial{
			status:      http.StatusForbidden,
			authzDenied: true,
			resource:    res,
			action:      action,
			decision:    decision,
		}
	}
	return nil
}

// writeConvReadError maps an error returned by authorizeConversationReadByID,
// checkCrossProjectReadGate, or checkGroupConversationAccess to the exact HTTP
// response used across the conversation handlers.
func (s *Server) writeConvReadError(w http.ResponseWriter, r *http.Request, err error) {
	var denial *convReadDenial
	if errors.As(err, &denial) {
		if denial.storeErr != nil {
			writeErrorFromErr(w, denial.storeErr, "")
			return
		}
		if denial.tokenRefuse {
			writeTokenConversationRefusal(w, r, denial.token, permInboxRead)
			return
		}
		if denial.authzDenied {
			action := denial.action
			if action == "" {
				action = ActionRead
			}
			logAuthzDenial(r, GetIdentityFromContext(r.Context()), denial.resource, action, denial.decision.Reason)
			writeForbiddenStructuredDenialCause(w, "", denial.resource.Type, action, denial.decision.DeniedBy, denial.decision.AdoptionDetailsCause())
			return
		}
		if denial.status == http.StatusUnauthorized {
			Unauthorized(w)
			return
		}
		if denial.message != "" {
			writeError(w, denial.status, denial.code, denial.message, nil)
			return
		}
		Forbidden(w)
		return
	}
	writeStoreErr(w, err, "Conversation")
}

// normalizeFeedPrincipalKind maps Hub identity types to the canonical message
// principal kind ("user" or "agent"), matching messageability.go:getSenderMode.
// Dev-token ("dev"), federated user ("federated_user"), and project visitor
// ("visitor") callers stamp rows as "user:..." and addressees as
// principal_kind="user". Federated workload types ("federated_agent",
// "federated_service") are intentionally left unmapped because their IDs are
// not local agent IDs.
func normalizeFeedPrincipalKind(identityType string) string {
	switch identityType {
	case "user", "dev", "federated_user", "visitor":
		return "user"
	default:
		return identityType
	}
}

// conversationWatchResponse is the HTTP JSON wire shape for
// GET /api/v1/conversations/{id}/watch (design §3.6).
type conversationWatchResponse struct {
	Events       []eventfeed.Event `json:"events"`
	NextCursor   eventfeed.Cursor  `json:"nextCursor"`
	HasMore      bool              `json:"hasMore"`
	Truncated    bool              `json:"truncated"`
	TimedOut     bool              `json:"timedOut"`
	RetryAfterMs int64             `json:"retryAfterMs"`
}

// handleConvWatch handles GET /api/v1/conversations/{id}/watch.
func (s *Server) handleConvWatch(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.experimentEnabled(experiments.ConversationWatch) {
		NotFound(w, "route")
		return
	}

	ctx := r.Context()
	q := r.URL.Query()

	wait, err := parseWatchWait(q.Get("wait"))
	if err != nil {
		BadRequest(w, err.Error())
		return
	}

	limit := eventfeed.DefaultLimit
	if limitStr := q.Get("limit"); limitStr != "" {
		n, parseErr := strconv.Atoi(limitStr)
		if parseErr != nil || n < 1 {
			BadRequest(w, "invalid 'limit' parameter: must be a positive integer")
			return
		}
		if n > eventfeed.MaxLimit {
			n = eventfeed.MaxLimit
		}
		limit = n
	}

	filter := eventfeed.Filter(q.Get("filter"))
	switch filter {
	case "", eventfeed.FilterOthers, eventfeed.FilterAll, eventfeed.FilterAddressed:
	default:
		BadRequest(w, fmt.Sprintf("invalid 'filter' parameter %q: must be others, all, or addressed", filter))
		return
	}

	start := eventfeed.Start(q.Get("start"))
	switch start {
	case "", eventfeed.StartHead, eventfeed.StartBeginning, eventfeed.StartTail:
	default:
		BadRequest(w, fmt.Sprintf("invalid 'start' parameter %q: must be head, beginning, or tail", start))
		return
	}

	var principal eventfeed.Principal
	if identity := GetIdentityFromContext(ctx); identity != nil {
		principal = eventfeed.Principal{Kind: normalizeFeedPrincipalKind(identity.Type()), ID: identity.ID()}
	}

	// SSE streaming mode (design §12.2(1)): when the caller requests
	// Accept: text/event-stream and hub.mcp_server is enabled, stream
	// Feed.Watch over SSE with id: = cursor and Last-Event-ID resume.
	// When hub.mcp_server is off, fall back to the JSON long-poll below.
	if acceptsEventStream(r) && s.experimentEnabled(experiments.MCPServer) {
		s.handleConvWatchSSE(w, r, id, principal, eventfeed.Cursor(q.Get("cursor")), q.Get("after_message"), start, filter, limit, wait)
		return
	}

	// Extend the per-request write deadline before blocking so waits longer
	// than Server.WriteTimeout still complete with 200 OK (design §3.6).
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(wait + watchWriteDeadlineGrace))

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")

	// Subscribe to membership changes BEFORE authorizing so a revocation
	// published during setup is queued and immediately ends the poll early
	// with an empty result + current cursor; the next poll re-runs full
	// authorization and gets 403 if access was revoked (design §3.5
	// "Revalidation"). Ending the poll on any membership change that names
	// this user (including additions or changes in another project) is
	// intentional: the client simply re-polls with the same cursor and full
	// authz is re-evaluated rather than trying to filter by project here.
	var (
		membershipCh     <-chan Event
		membershipUserID string
	)
	if user := GetUserIdentityFromContext(ctx); user != nil {
		membershipUserID = user.ID()
		var unsubscribeMembership func()
		membershipCh, unsubscribeMembership = subscribeMembershipChanged(s.getEventPublisher(), membershipUserID)
		defer unsubscribeMembership()
	}

	// End blocking polls early with a normal 200 (empty events, current cursor)
	// when the server begins shutting down (design §3.6 "Shutdown"), so
	// in-flight long-polls do not hold the HTTP drain.
	streamCtx, endStream := s.shutdownMark.streamContext(r)
	defer endStream()

	stopCh := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(stopCh)
		for {
			select {
			case <-watchDone:
				return
			case <-streamCtx.Done():
				return
			case evt, ok := <-membershipCh:
				if !ok {
					membershipCh = nil
					continue
				}
				if membershipChangedNames(evt, membershipUserID) {
					return
				}
			}
		}
	}()
	defer close(watchDone)

	var authorizedConv *store.Conversation
	authorizer := func(authCtx context.Context, convID string) (*store.Conversation, error) {
		conv, authErr := s.authorizeConversationReadByID(authCtx, r, convID)
		if authErr != nil {
			return nil, authErr
		}
		authorizedConv = conv
		return conv, nil
	}

	res, err := s.conversationFeed.Poll(ctx, principal, authorizer, eventfeed.PollRequest{
		ConversationID: id,
		Cursor:         eventfeed.Cursor(q.Get("cursor")),
		AfterMessageID: q.Get("after_message"),
		Start:          start,
		Filter:         filter,
		Limit:          limit,
		Wait:           wait,
		StopCh:         stopCh,
		StopRetryAfter: watchEarlyReturnRetryAfter,
	})
	if err != nil {
		switch {
		case errors.Is(err, eventfeed.ErrInvalidCursor):
			writeError(w, http.StatusBadRequest, "invalid_cursor", err.Error(), nil)
		case errors.Is(err, eventfeed.ErrCursorExpired):
			writeError(w, http.StatusGone, "cursor_expired", err.Error(), nil)
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			return
		default:
			s.writeConvReadError(w, r, err)
		}
		return
	}

	// Apply the exact same message post-processing as handleConvListMessages
	// so event.data is byte-identical to GET .../messages items (design §3.4).
	s.postProcessWatchEvents(ctx, authorizedConv, res.Events)

	events := res.Events
	if events == nil {
		events = []eventfeed.Event{}
	}

	writeJSON(w, http.StatusOK, conversationWatchResponse{
		Events:       events,
		NextCursor:   res.NextCursor,
		HasMore:      res.HasMore,
		Truncated:    res.Truncated,
		TimedOut:     res.TimedOut,
		RetryAfterMs: res.RetryAfter.Milliseconds(),
	})
}

// acceptsEventStream reports whether r's Accept header lists text/event-stream.
func acceptsEventStream(r *http.Request) bool {
	for _, headerVal := range r.Header.Values("Accept") {
		for _, part := range strings.Split(headerVal, ",") {
			mediaType, _, _ := strings.Cut(part, ";")
			if strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
				return true
			}
		}
	}
	return false
}

// postProcessWatchEvents applies the same message provenance scoping and
// deferred-attachment annotation as handleConvListMessages so event.data is
// byte-identical to GET .../messages items.
func (s *Server) postProcessWatchEvents(ctx context.Context, authorizedConv *store.Conversation, events []eventfeed.Event) {
	if len(events) == 0 {
		return
	}
	if authorizedConv != nil && GetAgentIdentityFromContext(ctx) != nil {
		for i := range events {
			if events[i].Data != nil {
				scopeProvenanceToDMParties(authorizedConv, events[i].Data)
			}
		}
	}
	for i := range events {
		scopeOnBehalfOfToRecipient(ctx, events[i].Data)
	}
	msgs := make([]store.Message, len(events))
	for i := range events {
		if events[i].Data != nil {
			msgs[i] = *events[i].Data
		}
	}
	s.noteDeferredAttachments(ctx, msgs)
	s.noteMessageEditedAt(ctx, msgs)
	s.noteMessageReactions(ctx, GetIdentityFromContext(ctx), msgs)
	for i := range events {
		if events[i].Data != nil {
			events[i].Data.DeferredAttachments = msgs[i].DeferredAttachments
			events[i].Data.EditedAt = msgs[i].EditedAt
			events[i].Data.Reactions = msgs[i].Reactions
			events[i].Data.ReactionEvent = msgs[i].ReactionEvent
		}
	}
}

// handleConvWatchSSE serves GET /api/v1/conversations/{id}/watch as an SSE
// stream backed by eventfeed.Feed.Watch (design §12.2(1)).
//
// Wire frames:
//   - event: active    (id: <cursor>, data: {"cursor":"...","truncated":bool})
//   - event: message   (id: <event.cursor>, data: <JSON eventfeed.Event>)
//   - event: heartbeat (id: <cursor>, data: {"cursor":"..."})
//   - event: error     (written by endStreamForCredential if a UAT is revoked)
func (s *Server) handleConvWatchSSE(
	w http.ResponseWriter,
	r *http.Request,
	id string,
	principal eventfeed.Principal,
	cursor eventfeed.Cursor,
	afterMessageID string,
	start eventfeed.Start,
	filter eventfeed.Filter,
	limit int,
	wait time.Duration,
) {
	ctx := r.Context()

	// Last-Event-ID provides standard SSE cursor resume and takes precedence
	// over query parameters (cursor, after_message, start) so EventSource
	// reconnects resume from the latest received frame rather than replaying
	// from the initial URL query.
	if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
		cursor = eventfeed.Cursor(lastID)
		afterMessageID = ""
		start = ""
	}

	// Subscribe to membership changes BEFORE authorizing so a revocation
	// published during setup immediately ends the stream.
	var (
		membershipCh     <-chan Event
		membershipUserID string
	)
	if user := GetUserIdentityFromContext(ctx); user != nil {
		membershipUserID = user.ID()
		var unsubscribeMembership func()
		membershipCh, unsubscribeMembership = subscribeMembershipChanged(s.getEventPublisher(), membershipUserID)
		defer unsubscribeMembership()
	}

	streamCtx, endStream := s.shutdownMark.streamContext(r)
	defer endStream()

	var authorizedConv *store.Conversation
	authorizer := func(authCtx context.Context, convID string) (*store.Conversation, error) {
		conv, authErr := s.authorizeConversationReadByID(authCtx, r, convID)
		if authErr != nil {
			return nil, authErr
		}
		authorizedConv = conv
		return conv, nil
	}

	// Run an initial immediate poll BEFORE flushing SSE headers so 400
	// (invalid cursor), 410 (cursor expired), 403, and 404 still return
	// standard HTTP JSON error responses.
	initialRes, err := s.conversationFeed.Poll(ctx, principal, authorizer, eventfeed.PollRequest{
		ConversationID: id,
		Cursor:         cursor,
		AfterMessageID: afterMessageID,
		Start:          start,
		Filter:         filter,
		Limit:          limit,
		Wait:           0,
	})
	if err != nil {
		switch {
		case errors.Is(err, eventfeed.ErrInvalidCursor):
			writeError(w, http.StatusBadRequest, "invalid_cursor", err.Error(), nil)
		case errors.Is(err, eventfeed.ErrCursorExpired):
			writeError(w, http.StatusGone, "cursor_expired", err.Error(), nil)
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			return
		default:
			s.writeConvReadError(w, r, err)
		}
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	writeSSEFrame := func(eventName string, eventID eventfeed.Cursor, payload any) error {
		b, mErr := json.Marshal(payload)
		if mErr != nil {
			return mErr
		}
		if eventID != "" {
			if _, wErr := fmt.Fprintf(w, "id: %s\n", eventID); wErr != nil {
				return wErr
			}
		}
		if _, wErr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b); wErr != nil {
			return wErr
		}
		flusher.Flush()
		return nil
	}

	// Canonicalize the caller-supplied cursor before echoing it into SSE
	// frames so base64url inputs containing ignored newlines cannot inject
	// SSE framing into id: lines.
	if cursor != "" {
		if seq, decErr := eventfeed.DecodeCursor(cursor, id); decErr == nil {
			cursor = eventfeed.EncodeCursor(id, seq)
		}
	}

	// Emit initial active frame. If initial events are about to be streamed,
	// carry the pre-batch cursor (if any) so a disconnect before event #1
	// does not skip those events.
	activeCursor := initialRes.NextCursor
	if len(initialRes.Events) > 0 {
		activeCursor = cursor
	}
	if err := writeSSEFrame("active", activeCursor, map[string]any{
		"cursor":    string(activeCursor),
		"truncated": initialRes.Truncated,
	}); err != nil {
		return
	}

	if len(initialRes.Events) > 0 {
		s.postProcessWatchEvents(ctx, authorizedConv, initialRes.Events)
		for _, evt := range initialRes.Events {
			if err := writeSSEFrame("message", evt.Cursor, evt); err != nil {
				return
			}
		}
	}

	// Stop the stream early on Hub shutdown, membership change, UAT
	// revocation, or max stream duration.
	stopCh := make(chan struct{})
	watchDone := make(chan struct{})
	var credEnded atomic.Bool

	recheck, stopRecheck := streamTokenRecheck(ctx)
	defer stopRecheck()

	maxTimer := time.NewTimer(watchSSEMaxDuration)
	defer maxTimer.Stop()

	go func() {
		defer close(stopCh)
		for {
			select {
			case <-watchDone:
				return
			case <-streamCtx.Done():
				return
			case <-maxTimer.C:
				return
			case evt, ok := <-membershipCh:
				if !ok {
					membershipCh = nil
					continue
				}
				if membershipChangedNames(evt, membershipUserID) {
					return
				}
			case <-recheck:
				if requestCredentialIsRecheckedBearer(ctx) && !s.bearerStillValid(ctx) {
					credEnded.Store(true)
					return
				}
			}
		}
	}()
	defer close(watchDone)

	sseAuthorizer := func(authCtx context.Context, convID string) (*store.Conversation, error) {
		if !s.experimentEnabled(experiments.MCPServer) {
			return nil, errStreamExperimentOff
		}
		if requestCredentialIsRecheckedBearer(authCtx) && !s.bearerStillValid(authCtx) {
			credEnded.Store(true)
			return nil, errStreamCredentialEnded
		}
		return authorizer(authCtx, convID)
	}

	watchWait := clampSSEWatchWait(wait)

	watchErr := s.conversationFeed.Watch(ctx, principal, sseAuthorizer, eventfeed.PollRequest{
		ConversationID: id,
		Cursor:         initialRes.NextCursor,
		Filter:         filter,
		Limit:          limit,
		Wait:           watchWait,
		StopCh:         stopCh,
		StopRetryAfter: watchEarlyReturnRetryAfter,
		OnIdle: func(nextCursor eventfeed.Cursor, _ bool) error {
			if _, authErr := sseAuthorizer(ctx, id); authErr != nil {
				return authErr
			}
			return writeSSEFrame("heartbeat", nextCursor, map[string]any{
				"cursor": string(nextCursor),
			})
		},
	}, func(evt eventfeed.Event) error {
		batch := []eventfeed.Event{evt}
		s.postProcessWatchEvents(ctx, authorizedConv, batch)
		return writeSSEFrame("message", batch[0].Cursor, batch[0])
	})

	if credEnded.Load() || errors.Is(watchErr, errStreamCredentialEnded) {
		endStreamForCredential(ctx, w, flusher)
	}
}

// parseWatchWait parses the wait query parameter as either seconds (number) or
// a Go duration string, defaulting to 30s and clamping to [0, 55s].
func parseWatchWait(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultConversationWatchWait, nil
	}
	var d time.Duration
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
			return 0, fmt.Errorf("invalid 'wait' parameter %q: must be non-negative", raw)
		}
		if secs > float64(eventfeed.DefaultMaxWait/time.Second) {
			return eventfeed.DefaultMaxWait, nil
		}
		d = time.Duration(secs * float64(time.Second))
	} else if parsed, durErr := time.ParseDuration(raw); durErr == nil {
		if parsed < 0 {
			return 0, fmt.Errorf("invalid 'wait' parameter %q: must be non-negative", raw)
		}
		d = parsed
	} else {
		return 0, fmt.Errorf("invalid 'wait' parameter %q: must be seconds or a Go duration", raw)
	}
	if d > eventfeed.DefaultMaxWait {
		d = eventfeed.DefaultMaxWait
	}
	return d, nil
}

// clampSSEWatchWait bounds the per-iteration wait (heartbeat cadence) for SSE
// /watch streams to [minConversationWatchSSEWait, eventfeed.DefaultMaxWait].
// Immediate mode (wait <= 0) is not meaningful for a persistent SSE stream
// because handleConvWatchSSE already performs an initial immediate poll before
// streaming; non-positive values fall back to defaultConversationWatchWait.
func clampSSEWatchWait(wait time.Duration) time.Duration {
	if wait <= 0 {
		return defaultConversationWatchWait
	}
	if wait < minConversationWatchSSEWait {
		return minConversationWatchSSEWait
	}
	if wait > eventfeed.DefaultMaxWait {
		return eventfeed.DefaultMaxWait
	}
	return wait
}
