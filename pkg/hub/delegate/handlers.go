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

package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const (
	maxDelegateBodyBytes = 64 * 1024

	// DefaultMaxDelegateHistoryItems is both the default and hard maximum
	// number of recent dispatches and completed replies returned independently
	// by GET /api/v1/delegate/interactions.
	DefaultMaxDelegateHistoryItems = 30

	// maxDelegateHistoryDispatchScanPages bounds pagination over messages when
	// skipping unaccepted or unauthorized dispatches.
	maxDelegateHistoryDispatchScanPages = 5
	delegateHistoryDispatchPageSize     = 60
	delegateHistoryReplyScanLimit       = 120
)

// DelegateResponse is returned by GET /api/v1/delegate.
type DelegateResponse struct {
	Delegate *store.PersonalDelegate `json:"delegate"`
}

// SendMessageRequest is the payload for POST /api/v1/delegate/messages.
type SendMessageRequest struct {
	AgentID   string            `json:"agentId"`
	Message   string            `json:"message"`
	RequestID string            `json:"requestId,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// SendMessageResponse is returned by POST /api/v1/delegate/messages.
type SendMessageResponse struct {
	MessageID      string `json:"messageId"`
	ConversationID string `json:"conversationId"`
	DelegateID     string `json:"delegateId"`
	DMKey          string `json:"dmKey"`
	Status         string `json:"status"`
}

// PendingReplyParentView carries minimal authorized parent dispatch metadata
// joined from existing messages records for GET /api/v1/delegate/replies
// (ptone/scion#12406). Omitted whenever the reply has no parent link or the
// parent is missing, unaccepted, or unauthorized.
type PendingReplyParentView struct {
	MessageID     string    `json:"messageId"`
	DispatchedAt  time.Time `json:"dispatchedAt"`
	RecipientSlug string    `json:"recipientSlug"`
	ProjectID     string    `json:"projectId,omitempty"`
	ProjectSlug   string    `json:"projectSlug,omitempty"`
	Accepted      bool      `json:"accepted"`
}

// PendingReplyView is one authorized pending reply returned by
// GET /api/v1/delegate/replies.
type PendingReplyView struct {
	ID               string                  `json:"id"`
	DelegateID       string                  `json:"delegateId"`
	ConversationID   string                  `json:"conversationId"`
	MessageID        string                  `json:"messageId"`
	SenderAgentID    string                  `json:"senderAgentId"`
	SenderAgentSlug  string                  `json:"senderAgentSlug"`
	ProjectID        string                  `json:"projectId,omitempty"`
	ProjectSlug      string                  `json:"projectSlug,omitempty"`
	Body             string                  `json:"body"`
	State            string                  `json:"state"`
	CreatedAt        time.Time               `json:"createdAt"`
	PresentedAt      *time.Time              `json:"presentedAt,omitempty"`
	RecappedAt       *time.Time              `json:"recappedAt,omitempty"`
	RecapOutcome     string                  `json:"recapOutcome,omitempty"`
	CreatedRevision  int64                   `json:"created_revision"`
	UpdatedRevision  int64                   `json:"updated_revision"`
	ReplyToMessageID string                  `json:"replyToMessageId,omitempty"`
	Parent           *PendingReplyParentView `json:"parent,omitempty"`
	SourceRef        *sourceref.View         `json:"sourceRef,omitempty"`
}

// ListRepliesResponse is returned by GET /api/v1/delegate/replies.
type ListRepliesResponse struct {
	DelegateID        string             `json:"delegateId,omitempty"`
	Revision          int64              `json:"revision"`
	TotalPendingCount int                `json:"total_pending_count"`
	Replies           []PendingReplyView `json:"replies"`
}

// CompletedReplyView is one authorized completed reply returned by
// GET /api/v1/delegate/interactions.
type CompletedReplyView struct {
	ID               string                  `json:"id"`
	DelegateID       string                  `json:"delegateId"`
	ConversationID   string                  `json:"conversationId"`
	MessageID        string                  `json:"messageId"`
	SenderAgentID    string                  `json:"senderAgentId"`
	SenderAgentSlug  string                  `json:"senderAgentSlug"`
	ProjectID        string                  `json:"projectId,omitempty"`
	ProjectSlug      string                  `json:"projectSlug,omitempty"`
	Body             string                  `json:"body"`
	State            string                  `json:"state"`
	AckReason        string                  `json:"ackReason"`
	CreatedAt        time.Time               `json:"createdAt"`
	AcknowledgedAt   *time.Time              `json:"acknowledgedAt,omitempty"`
	FirstCompletedAt *time.Time              `json:"first_completed_at,omitempty"`
	UpdatedRevision  int64                   `json:"updated_revision"`
	ReplyToMessageID string                  `json:"replyToMessageId,omitempty"`
	Parent           *PendingReplyParentView `json:"parent,omitempty"`
	SourceRef        *sourceref.View         `json:"sourceRef,omitempty"`
}

// ListInteractionsResponse is returned by GET /api/v1/delegate/interactions.
// Dispatches carry minimal metadata only (outbound message bodies are omitted).
type ListInteractionsResponse struct {
	DelegateID       string                   `json:"delegateId,omitempty"`
	Revision         int64                    `json:"revision"`
	Dispatches       []PendingReplyParentView `json:"dispatches"`
	CompletedReplies []CompletedReplyView     `json:"completedReplies"`
}

// AckReplyRequest is the payload for POST /api/v1/delegate/replies/{id}/ack.
type AckReplyRequest struct {
	Action string `json:"action,omitempty"` // "presented" | "acknowledged" (default)
	Reason string `json:"reason,omitempty"` // optional: "completed" | "dismissed"
}

// AckReplyResponse is returned by POST /api/v1/delegate/replies/{id}/ack.
type AckReplyResponse struct {
	ID               string     `json:"id"`
	MessageID        string     `json:"message_id,omitempty"`
	State            string     `json:"state"`
	Outcome          string     `json:"outcome,omitempty"`
	FirstCompletedAt *time.Time `json:"first_completed_at,omitempty"`
	Revision         int64      `json:"revision"`
}

const (
	replyBatchModeSnapshot    = "snapshot"
	replyBatchModeExplicitIDs = "explicit_ids"
	maxReplyBatchIDs          = 200
)

// BulkDismissRepliesRequest is the payload for POST /api/v1/delegate/replies/bulk-dismiss.
type BulkDismissRepliesRequest struct {
	ActionID      string   `json:"action_id,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	AsOfRevision  int64    `json:"as_of_revision"`
	KnownReplyIDs []string `json:"known_reply_ids,omitempty"`
	ReplyIDs      []string `json:"reply_ids,omitempty"`
}

// BulkDismissRepliesResponse is returned by POST /api/v1/delegate/replies/bulk-dismiss.
type BulkDismissRepliesResponse struct {
	ActionID                   string   `json:"action_id,omitempty"`
	Revision                   int64    `json:"revision"`
	DismissedIDs               []string `json:"dismissed_ids"`
	DismissedMessageIDs        []string `json:"dismissed_message_ids"`
	AlreadyCompletedIDs        []string `json:"already_completed_ids"`
	AlreadyCompletedMessageIDs []string `json:"already_completed_message_ids"`
	AlreadyDismissedIDs        []string `json:"already_dismissed_ids"`
	UnconfirmedIDs             []string `json:"unconfirmed_ids"`
}

// ClearPlayedRepliesRequest is the payload for POST /api/v1/delegate/interactions/clear-played.
type ClearPlayedRepliesRequest struct {
	ActionID      string   `json:"action_id,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	AsOfRevision  int64    `json:"as_of_revision"`
	KnownReplyIDs []string `json:"known_reply_ids,omitempty"`
	ReplyIDs      []string `json:"reply_ids,omitempty"`
}

// ClearPlayedRepliesResponse is returned by POST /api/v1/delegate/interactions/clear-played.
type ClearPlayedRepliesResponse struct {
	ActionID          string   `json:"action_id,omitempty"`
	Revision          int64    `json:"revision"`
	ClearedIDs        []string `json:"cleared_ids"`
	ClearedMessageIDs []string `json:"cleared_message_ids"`
	UnconfirmedIDs    []string `json:"unconfirmed_ids"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// requireActiveUser verifies experiment enablement, live user authentication,
// and live active user standing in the store. It returns the caller's ACTUAL
// live Identity (preserving *ScopedUserIdentity / UAT boundaries and
// view_as_member session mode) — never constructing a synthetic user.
func (h *Handlers) requireActiveUser(w http.ResponseWriter, r *http.Request) (principal.Identity, *store.User, bool) {
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return nil, nil, false
	}

	ident := h.deps.CallerIdentity(r.Context())
	if ident == nil {
		apierr.WriteError(w, http.StatusUnauthorized, apierr.ErrCodeUnauthorized,
			"Authentication required", nil)
		return nil, nil, false
	}

	userIdent, ok := ident.(principal.UserIdentity)
	if !ok {
		apierr.Forbidden(w)
		return nil, nil, false
	}

	st := h.deps.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeInternalError,
			"Store unavailable", nil)
		return nil, nil, false
	}

	u, err := st.GetUser(r.Context(), userIdent.ID())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.Forbidden(w)
			return nil, nil, false
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to verify user standing", nil)
		return nil, nil, false
	}
	if u.Status != store.UserStatusActive {
		apierr.Forbidden(w)
		return nil, nil, false
	}

	return ident, u, true
}

// HandleGetDelegate handles GET /api/v1/delegate.
func (h *Handlers) HandleGetDelegate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, r.Method, http.MethodGet)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	_, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	del, err := h.deps.Store().GetOrCreatePersonalDelegate(r.Context(), user.ID)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to resolve personal delegate", nil)
		return
	}

	writeJSON(w, http.StatusOK, DelegateResponse{Delegate: del})
}

// HandleSendMessage handles POST /api/v1/delegate/messages.
func (h *Handlers) HandleSendMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	var req SendMessageRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxDelegateBodyBytes+1))
	if err := dec.Decode(&req); err != nil {
		apierr.ValidationError(w, "Invalid JSON request body", nil)
		return
	}
	req.AgentID = strings.TrimSpace(req.AgentID)
	req.Message = strings.TrimSpace(req.Message)
	if req.AgentID == "" {
		apierr.ValidationError(w, "agentId is required", map[string]any{"field": "agentId"})
		return
	}
	if _, err := uuid.Parse(req.AgentID); err != nil {
		apierr.ValidationError(w, "agentId must be a valid UUID", map[string]any{"field": "agentId"})
		return
	}
	if req.Message == "" {
		apierr.ValidationError(w, "message is required", map[string]any{"field": "message"})
		return
	}

	// Share the owning user's human send rate limit budget (never bypassing or
	// multiplying per-user send limits).
	if !h.deps.AllowHumanSend(w, user.ID) {
		return
	}

	res, err := h.SendMessage(r.Context(), SendInput{
		Caller:        callerIdent,
		AgentID:       req.AgentID,
		Message:       req.Message,
		Metadata:      req.Metadata,
		RequestID:     req.RequestID,
		SkipRateLimit: true,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrExperimentDisabled):
			apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
				"Voice mode is not enabled on this hub", nil)
		case errors.Is(err, ErrUnauthorized):
			apierr.WriteError(w, http.StatusUnauthorized, apierr.ErrCodeUnauthorized,
				"Authentication required", nil)
		case errors.Is(err, ErrForbidden):
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				err.Error(), nil)
		case errors.Is(err, ErrAgentNotFound):
			apierr.NotFound(w, "Agent")
		case errors.Is(err, ErrRequestConflict):
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"requestId already used with a different target or message", nil)
		case errors.Is(err, ErrInvalidSendInput):
			apierr.ValidationError(w, err.Error(), nil)
		case res != nil && res.Status == "failed":
			httpStatus := http.StatusBadGateway
			if errors.Is(err, ErrDispatcherUnavailable) {
				httpStatus = http.StatusServiceUnavailable
			}
			apierr.WriteError(w, httpStatus, apierr.ErrCodeDeliveryFailed,
				"Failed to dispatch delegate message to agent", map[string]any{
					"messageId":      res.MessageID,
					"conversationId": res.ConversationID,
					"delegateId":     res.DelegateID,
					"dmKey":          res.DMKey,
					"status":         "failed",
				})
		default:
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
				"Failed to send delegate message", nil)
		}
		return
	}

	writeJSON(w, http.StatusOK, SendMessageResponse{
		MessageID:      res.MessageID,
		ConversationID: res.ConversationID,
		DelegateID:     res.DelegateID,
		DMKey:          res.DMKey,
		Status:         res.Status,
	})
}

// HandleListReplies handles GET /api/v1/delegate/replies.
// It rechecks live owner standing, experiment enablement, and live target
// access for every pending reply before returning any body or metadata.
func (h *Handlers) HandleListReplies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, r.Method, http.MethodGet)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	st := h.deps.Store()

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, ListRepliesResponse{Replies: []PendingReplyView{}})
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to look up personal delegate", nil)
		return
	}

	pending, err := st.ListDelegatePendingReplies(ctx, del.ID, store.DefaultMaxDelegatePendingReplies)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to list pending delegate replies", nil)
		return
	}

	projSlugCache := make(map[string]string)
	lookupProjectSlug := func(projectID string) string {
		if projectID == "" {
			return ""
		}
		if slug, cached := projSlugCache[projectID]; cached {
			return slug
		}
		slug := ""
		if p, pErr := st.GetProject(ctx, projectID); pErr == nil && p != nil {
			slug = p.Slug
		}
		projSlugCache[projectID] = slug
		return slug
	}

	views := make([]PendingReplyView, 0, len(pending))
	for _, rep := range pending {
		// Defensive ownership check: never expose another user's reply.
		if rep.OwnerUserID != user.ID || rep.DelegateID != del.ID {
			continue
		}
		// Recheck live target agent existence and caller's live access before
		// presenting or replaying any pending reply.
		senderAgent, agentErr := st.GetAgent(ctx, rep.SenderAgentID)
		if agentErr != nil || senderAgent == nil || !senderAgent.DeletedAt.IsZero() {
			continue
		}
		allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, callerIdent, senderAgent)
		if !allowed {
			continue
		}
		msg, msgErr := st.GetMessage(ctx, rep.MessageID)
		if msgErr != nil || msg == nil {
			continue
		}
		projectID := rep.ProjectID
		if projectID == "" {
			projectID = senderAgent.ProjectID
		}
		projectSlug := lookupProjectSlug(projectID)
		view := PendingReplyView{
			ID:              rep.ID,
			DelegateID:      rep.DelegateID,
			ConversationID:  rep.ConversationID,
			MessageID:       rep.MessageID,
			SenderAgentID:   rep.SenderAgentID,
			SenderAgentSlug: rep.SenderAgentSlug,
			ProjectID:       projectID,
			ProjectSlug:     projectSlug,
			Body:            msg.Msg,
			State:           rep.State,
			CreatedAt:       rep.CreatedAt,
			PresentedAt:     rep.PresentedAt,
			RecappedAt:      rep.RecappedAt,
			RecapOutcome:    rep.RecapOutcome,
			CreatedRevision: rep.CreatedRevision,
			UpdatedRevision: rep.UpdatedRevision,
		}
		if parentView, ok := h.ResolveAuthorizedParent(ctx, del, senderAgent, rep, msg, lookupProjectSlug); ok {
			view.ReplyToMessageID = parentView.MessageID
			view.Parent = parentView
		}
		if srcRef, ok := h.deps.ResolveAuthorizedSourceRef(ctx, callerIdent, msg); ok {
			view.SourceRef = srcRef
		}
		views = append(views, view)
	}

	writeJSON(w, http.StatusOK, ListRepliesResponse{
		DelegateID:        del.ID,
		Revision:          del.ReplyStateRevision,
		TotalPendingCount: len(views),
		Replies:           views,
	})
}

// HandleListInteractions handles GET /api/v1/delegate/interactions.
// It returns bounded, read-only reload history within the 7-day lookback
// window: up to 30 recent accepted dispatches (minimal metadata only, omitting
// outbound message body) and up to 30 explicitly completed replies
// (ack_reason = 'completed'), newest first with stable ID tie-break. Every item
// is live-rechecked for agent existence and caller authorization (including
// view_as_member).
func (h *Handlers) HandleListInteractions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, r.Method, http.MethodGet)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	limit := DefaultMaxDelegateHistoryItems
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			apierr.ValidationError(w, "limit must be a positive integer", map[string]any{"field": "limit"})
			return
		}
		if parsed < limit {
			limit = parsed
		}
	}

	ctx := r.Context()
	st := h.deps.Store()

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, ListInteractionsResponse{
				Dispatches:       []PendingReplyParentView{},
				CompletedReplies: []CompletedReplyView{},
			})
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to look up personal delegate", nil)
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := now.Add(-store.DefaultDelegateSettledReplyRetention)

	projSlugCache := make(map[string]string)
	lookupProjectSlug := func(projectID string) string {
		if projectID == "" {
			return ""
		}
		if slug, cached := projSlugCache[projectID]; cached {
			return slug
		}
		slug := ""
		if p, pErr := st.GetProject(ctx, projectID); pErr == nil && p != nil {
			slug = p.Slug
		}
		projSlugCache[projectID] = slug
		return slug
	}

	type cachedAgentAuth struct {
		agent   *store.Agent
		allowed bool
	}
	agentAuthCache := make(map[string]cachedAgentAuth)
	lookupAuthorizedAgent := func(agentID string) (*store.Agent, bool) {
		if agentID == "" {
			return nil, false
		}
		if c, cached := agentAuthCache[agentID]; cached {
			return c.agent, c.allowed
		}
		ag, agErr := st.GetAgent(ctx, agentID)
		if agErr != nil || ag == nil || !ag.DeletedAt.IsZero() {
			agentAuthCache[agentID] = cachedAgentAuth{agent: nil, allowed: false}
			return nil, false
		}
		allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, callerIdent, ag)
		agentAuthCache[agentID] = cachedAgentAuth{agent: ag, allowed: allowed}
		return ag, allowed
	}

	// 1. Bounded recent accepted dispatches (minimal metadata, no outbound body).
	senderPrincipal := PrincipalKind + ":" + del.ID
	dispatches := make([]PendingReplyParentView, 0, limit)
	cursor := ""
	for page := 0; page < maxDelegateHistoryDispatchScanPages && len(dispatches) < limit; page++ {
		res, listErr := st.ListMessages(ctx, store.MessageFilter{
			SenderID: del.ID,
			Sender:   senderPrincipal,
			After:    cutoff,
		}, store.ListOptions{
			Limit:          delegateHistoryDispatchPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if listErr != nil {
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
				"Failed to list delegate dispatches", nil)
			return
		}
		for _, msg := range res.Items {
			if len(dispatches) >= limit {
				break
			}
			if msg.SenderID != del.ID || msg.Sender != senderPrincipal {
				continue
			}
			if msg.CreatedAt.Before(cutoff) {
				continue
			}
			if statusFromDispatchState(msg.DispatchState) != "sent" {
				continue
			}
			targetAgent, allowed := lookupAuthorizedAgent(msg.RecipientID)
			if !allowed || targetAgent == nil {
				continue
			}
			if msg.ProjectID != targetAgent.ProjectID {
				continue
			}
			dispatchedAt := msg.CreatedAt.UTC()
			if msg.DispatchedAt != nil && !msg.DispatchedAt.IsZero() {
				dispatchedAt = msg.DispatchedAt.UTC()
			}
			recipientSlug := targetAgent.Slug
			if recipientSlug == "" {
				recipientSlug = strings.TrimPrefix(msg.Recipient, "agent:")
			}
			dispatches = append(dispatches, PendingReplyParentView{
				MessageID:     msg.ID,
				DispatchedAt:  dispatchedAt,
				RecipientSlug: recipientSlug,
				ProjectID:     msg.ProjectID,
				ProjectSlug:   lookupProjectSlug(msg.ProjectID),
				Accepted:      true,
			})
		}
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}

	// 2. Bounded completed replies (explicit ack_reason = 'completed' only).
	settled, err := st.ListDelegateCompletedReplies(ctx, del.ID, cutoff, delegateHistoryReplyScanLimit)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to list completed delegate replies", nil)
		return
	}
	completedReplies := make([]CompletedReplyView, 0, limit)
	for _, rep := range settled {
		if len(completedReplies) >= limit {
			break
		}
		if rep.OwnerUserID != user.ID || rep.DelegateID != del.ID {
			continue
		}
		firstCompletedAt := rep.EffectiveFirstCompletedAt()
		if firstCompletedAt == nil {
			continue
		}
		senderAgent, allowed := lookupAuthorizedAgent(rep.SenderAgentID)
		if !allowed || senderAgent == nil {
			continue
		}
		msg, msgErr := st.GetMessage(ctx, rep.MessageID)
		if msgErr != nil || msg == nil {
			continue
		}
		projectID := rep.ProjectID
		if projectID == "" {
			projectID = senderAgent.ProjectID
		}
		senderSlug := rep.SenderAgentSlug
		if senderSlug == "" {
			senderSlug = senderAgent.Slug
		}
		ackReason := rep.AckReason
		if ackReason == "" {
			ackReason = store.DelegateReplyAckReasonCompleted
		}
		view := CompletedReplyView{
			ID:               rep.ID,
			DelegateID:       rep.DelegateID,
			ConversationID:   rep.ConversationID,
			MessageID:        rep.MessageID,
			SenderAgentID:    rep.SenderAgentID,
			SenderAgentSlug:  senderSlug,
			ProjectID:        projectID,
			ProjectSlug:      lookupProjectSlug(projectID),
			Body:             msg.Msg,
			State:            rep.State,
			AckReason:        ackReason,
			CreatedAt:        rep.CreatedAt,
			AcknowledgedAt:   rep.AcknowledgedAt,
			FirstCompletedAt: firstCompletedAt,
			UpdatedRevision:  rep.UpdatedRevision,
		}
		if parentView, parentOK := h.ResolveAuthorizedParent(ctx, del, senderAgent, rep, msg, lookupProjectSlug); parentOK {
			view.ReplyToMessageID = parentView.MessageID
			view.Parent = parentView
		}
		if srcRef, ok := h.deps.ResolveAuthorizedSourceRef(ctx, callerIdent, msg); ok {
			view.SourceRef = srcRef
		}
		completedReplies = append(completedReplies, view)
	}

	// 3. Exclude empty outbound dispatch wrappers whose replies were all
	//    cleared from Voice history while preserving unanswered dispatches and
	//    dispatches with any remaining pending or uncleared completed reply.
	if len(dispatches) > 0 {
		dispatchIDSet := make(map[string]struct{}, len(dispatches))
		for _, d := range dispatches {
			dispatchIDSet[d.MessageID] = struct{}{}
		}
		if allReplies, rErr := st.ListDelegateRepliesForRecall(ctx, del.ID, "", cutoff, delegateHistoryReplyScanLimit); rErr == nil {
			hasClearedParent := make(map[string]bool)
			hasVisibleParent := make(map[string]bool)
			for _, rep := range allReplies {
				if rep.OwnerUserID != user.ID || rep.DelegateID != del.ID {
					continue
				}
				isCleared := rep.VoiceHistoryClearedAt != nil
				isVisible := !isCleared && (rep.State == store.DelegateReplyStatePending ||
					rep.State == store.DelegateReplyStatePresented ||
					rep.EffectiveFirstCompletedAt() != nil)
				if !isCleared && !isVisible {
					continue
				}
				msg, mErr := st.GetMessage(ctx, rep.MessageID)
				if mErr != nil || msg == nil || msg.ReplyToMessageID == "" {
					continue
				}
				if _, ok := dispatchIDSet[msg.ReplyToMessageID]; !ok {
					continue
				}
				if isCleared {
					hasClearedParent[msg.ReplyToMessageID] = true
				} else if isVisible {
					hasVisibleParent[msg.ReplyToMessageID] = true
				}
			}
			if len(hasClearedParent) > 0 {
				filtered := make([]PendingReplyParentView, 0, len(dispatches))
				for _, d := range dispatches {
					if hasClearedParent[d.MessageID] && !hasVisibleParent[d.MessageID] {
						continue
					}
					filtered = append(filtered, d)
				}
				dispatches = filtered
			}
		}
	}

	writeJSON(w, http.StatusOK, ListInteractionsResponse{
		DelegateID:       del.ID,
		Revision:         del.ReplyStateRevision,
		Dispatches:       dispatches,
		CompletedReplies: completedReplies,
	})
}

// HandleReplySubroute handles POST /api/v1/delegate/replies/{id}/ack.
func (h *Handlers) HandleReplySubroute(w http.ResponseWriter, r *http.Request) {
	const prefix = "/api/v1/delegate/replies/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "ack" {
		apierr.NotFound(w, "DelegateReply")
		return
	}
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
		return
	}
	replyID := parts[0]
	if _, err := uuid.Parse(replyID); err != nil {
		apierr.ValidationError(w, "Invalid reply ID", nil)
		return
	}

	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	_, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	var req AckReplyRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.ValidationError(w, "Invalid JSON request body", nil)
			return
		}
	}
	if req.Action == "" {
		req.Action = store.DelegateReplyStateAcknowledged
	}
	if req.Action != store.DelegateReplyStatePresented && req.Action != store.DelegateReplyStateAcknowledged {
		apierr.ValidationError(w, "action must be presented or acknowledged", map[string]any{"field": "action"})
		return
	}
	if req.Reason != "" && req.Reason != store.DelegateReplyAckReasonCompleted && req.Reason != store.DelegateReplyAckReasonDismissed {
		apierr.ValidationError(w, "reason must be completed or dismissed", map[string]any{"field": "reason"})
		return
	}

	ctx := r.Context()
	st := h.deps.Store()

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		apierr.NotFound(w, "DelegateReply")
		return
	}

	rep, err := st.GetDelegatePendingReply(ctx, replyID)
	if err != nil {
		apierr.NotFound(w, "DelegateReply")
		return
	}
	// Reject cross-user attempts without revealing existence.
	if rep.OwnerUserID != user.ID || rep.DelegateID != del.ID {
		apierr.NotFound(w, "DelegateReply")
		return
	}

	// State transitions (presented/acknowledged) return only {id, state} with
	// zero message body or metadata, so the owning user can always discard or
	// acknowledge pending replies even if the replying agent was later deleted
	// or became inaccessible, preventing queue wedging.
	now := time.Now().UTC()
	if req.Action == store.DelegateReplyStatePresented {
		if err := st.MarkDelegateReplyPresented(ctx, rep.ID, now); err != nil {
			apierr.NotFound(w, "DelegateReply")
			return
		}
		// A late presented write on a settled reply is a no-op; report the
		// reply's real state instead of claiming it moved back to presented.
		state := store.DelegateReplyStatePresented
		if cur, gerr := st.GetDelegatePendingReply(ctx, rep.ID); gerr == nil && cur.State == store.DelegateReplyStateAcknowledged {
			state = cur.State
		}
		h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
			"state":      state,
			"message_id": rep.MessageID,
		})
		writeJSON(w, http.StatusOK, AckReplyResponse{
			ID:        rep.ID,
			MessageID: rep.MessageID,
			State:     state,
			Revision:  del.ReplyStateRevision,
		})
		return
	}

	ackRes, err := st.AckDelegateReplyWithResult(ctx, rep.ID, now, req.Reason)
	if err != nil {
		apierr.NotFound(w, "DelegateReply")
		return
	}
	auditDetails := map[string]any{
		"state":      ackRes.State,
		"message_id": ackRes.MessageID,
		"outcome":    string(ackRes.Outcome),
		"revision":   ackRes.Revision,
	}
	if req.Reason != "" {
		auditDetails["reason"] = req.Reason
	}
	h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, auditDetails)
	if ackRes.Mutated {
		switch ackRes.Outcome {
		case store.DelegateReplyAckOutcomeDismissed:
			h.deps.PublishReplyStateChanged(user.ID, ReplyStateChangedEvent{
				DelegateID:          del.ID,
				Revision:            ackRes.Revision,
				Kind:                ReplyStateChangeDismissed,
				DismissedMessageIDs: []string{ackRes.MessageID},
			})
		case store.DelegateReplyAckOutcomeCompleted:
			h.deps.PublishReplyStateChanged(user.ID, ReplyStateChangedEvent{
				DelegateID:          del.ID,
				Revision:            ackRes.Revision,
				Kind:                ReplyStateChangeCompleted,
				CompletedMessageIDs: []string{ackRes.MessageID},
			})
		}
	}
	writeJSON(w, http.StatusOK, AckReplyResponse{
		ID:               ackRes.ReplyID,
		MessageID:        ackRes.MessageID,
		State:            ackRes.State,
		Outcome:          string(ackRes.Outcome),
		FirstCompletedAt: ackRes.FirstCompletedAt,
		Revision:         ackRes.Revision,
	})
}

func validateReplyUUIDList(field string, ids []string) (string, bool) {
	if len(ids) > maxReplyBatchIDs {
		return field + " exceeds maximum length", false
	}
	for i, id := range ids {
		trimmed := strings.TrimSpace(id)
		if _, err := uuid.Parse(trimmed); err != nil {
			return field + " must contain valid UUIDs", false
		}
		ids[i] = trimmed
	}
	return "", true
}

func (h *Handlers) filterAuthorizedReplyIDs(ctx context.Context, callerIdent principal.Identity, userID, delegateID string, rows []store.DelegatePendingReply) []string {
	st := h.deps.Store()
	allowed := make([]string, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	agentAuth := make(map[string]bool)
	for _, rep := range rows {
		if rep.OwnerUserID != userID || rep.DelegateID != delegateID {
			continue
		}
		if _, dup := seen[rep.ID]; dup {
			continue
		}
		seen[rep.ID] = struct{}{}
		ok, cached := agentAuth[rep.SenderAgentID]
		if !cached {
			ag, agErr := st.GetAgent(ctx, rep.SenderAgentID)
			if agErr == nil && ag != nil && ag.DeletedAt.IsZero() {
				ok, _ = h.deps.AuthorizeCallerToAgent(ctx, callerIdent, ag)
			}
			agentAuth[rep.SenderAgentID] = ok
		}
		if ok {
			allowed = append(allowed, rep.ID)
		}
	}
	return allowed
}

// HandleBulkDismissReplies handles POST /api/v1/delegate/replies/bulk-dismiss.
func (h *Handlers) HandleBulkDismissReplies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	var req BulkDismissRepliesRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, maxDelegateBodyBytes+1))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.ValidationError(w, "Invalid JSON request body", nil)
			return
		}
	}
	req.ActionID = strings.TrimSpace(req.ActionID)
	if len(req.ActionID) > 128 {
		apierr.ValidationError(w, "action_id exceeds maximum length", map[string]any{"field": "action_id"})
		return
	}
	if req.Mode == "" {
		req.Mode = replyBatchModeSnapshot
	}
	if req.Mode != replyBatchModeSnapshot && req.Mode != replyBatchModeExplicitIDs {
		apierr.ValidationError(w, "mode must be snapshot or explicit_ids", map[string]any{"field": "mode"})
		return
	}
	if req.AsOfRevision < 0 {
		apierr.ValidationError(w, "as_of_revision must be non-negative", map[string]any{"field": "as_of_revision"})
		return
	}
	if msg, valid := validateReplyUUIDList("known_reply_ids", req.KnownReplyIDs); !valid {
		apierr.ValidationError(w, msg, map[string]any{"field": "known_reply_ids"})
		return
	}
	if msg, valid := validateReplyUUIDList("reply_ids", req.ReplyIDs); !valid {
		apierr.ValidationError(w, msg, map[string]any{"field": "reply_ids"})
		return
	}
	if req.Mode == replyBatchModeExplicitIDs && len(req.ReplyIDs) == 0 {
		apierr.ValidationError(w, "reply_ids is required for explicit_ids mode", map[string]any{"field": "reply_ids"})
		return
	}

	ctx := r.Context()
	st := h.deps.Store()
	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, BulkDismissRepliesResponse{
				ActionID:                   req.ActionID,
				Revision:                   0,
				DismissedIDs:               []string{},
				DismissedMessageIDs:        []string{},
				AlreadyCompletedIDs:        []string{},
				AlreadyCompletedMessageIDs: []string{},
				AlreadyDismissedIDs:        []string{},
				UnconfirmedIDs:             []string{},
			})
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to look up personal delegate", nil)
		return
	}

	var candidates []store.DelegatePendingReply
	seenCandidate := make(map[string]struct{})
	if req.Mode == replyBatchModeSnapshot {
		pending, listErr := st.ListDelegatePendingReplies(ctx, del.ID, store.DefaultMaxDelegatePendingReplies)
		if listErr != nil {
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
				"Failed to list pending delegate replies", nil)
			return
		}
		for _, rep := range pending {
			candidates = append(candidates, rep)
			seenCandidate[rep.ID] = struct{}{}
		}
		for _, id := range req.KnownReplyIDs {
			id = strings.TrimSpace(id)
			if _, ok := seenCandidate[id]; ok {
				continue
			}
			rep, gErr := st.GetDelegatePendingReply(ctx, id)
			if gErr != nil {
				if errors.Is(gErr, store.ErrNotFound) {
					continue
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
					"Failed to look up delegate reply", nil)
				return
			}
			if rep != nil {
				candidates = append(candidates, *rep)
				seenCandidate[rep.ID] = struct{}{}
			}
		}
	} else {
		for _, id := range req.ReplyIDs {
			id = strings.TrimSpace(id)
			if _, ok := seenCandidate[id]; ok {
				continue
			}
			rep, gErr := st.GetDelegatePendingReply(ctx, id)
			if gErr != nil {
				if errors.Is(gErr, store.ErrNotFound) {
					continue
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
					"Failed to look up delegate reply", nil)
				return
			}
			if rep != nil {
				candidates = append(candidates, *rep)
				seenCandidate[rep.ID] = struct{}{}
			}
		}
	}

	allowedIDs := h.filterAuthorizedReplyIDs(ctx, callerIdent, user.ID, del.ID, candidates)
	in := store.BulkDismissDelegateRepliesInput{
		OwnerUserID:     user.ID,
		DelegateID:      del.ID,
		AllowedReplyIDs: allowedIDs,
		AsOfRevision:    req.AsOfRevision,
		KnownReplyIDs:   req.KnownReplyIDs,
		At:              time.Now().UTC(),
	}
	if req.Mode == replyBatchModeExplicitIDs {
		in.ExplicitReplyIDs = req.ReplyIDs
	}

	res, err := st.BulkDismissDelegateReplies(ctx, in)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to dismiss pending delegate replies", nil)
		return
	}

	if len(res.DismissedIDs) > 0 {
		h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.replies.bulk_dismiss", "personal_delegate", del.ID, map[string]any{
			"dismissed_count": len(res.DismissedIDs),
			"revision":        res.Revision,
			"action_id":       req.ActionID,
		})
		h.deps.PublishReplyStateChanged(user.ID, ReplyStateChangedEvent{
			DelegateID:          del.ID,
			Revision:            res.Revision,
			Kind:                ReplyStateChangeBulkDismissed,
			DismissedMessageIDs: res.DismissedMessageIDs,
		})
	}

	writeJSON(w, http.StatusOK, BulkDismissRepliesResponse{
		ActionID:                   req.ActionID,
		Revision:                   res.Revision,
		DismissedIDs:               res.DismissedIDs,
		DismissedMessageIDs:        res.DismissedMessageIDs,
		AlreadyCompletedIDs:        res.AlreadyCompletedIDs,
		AlreadyCompletedMessageIDs: res.AlreadyCompletedMessageIDs,
		AlreadyDismissedIDs:        res.AlreadyDismissedIDs,
		UnconfirmedIDs:             []string{},
	})
}

// HandleClearPlayedReplies handles POST /api/v1/delegate/interactions/clear-played.
func (h *Handlers) HandleClearPlayedReplies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, r.Method, http.MethodPost)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	var req ClearPlayedRepliesRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, maxDelegateBodyBytes+1))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.ValidationError(w, "Invalid JSON request body", nil)
			return
		}
	}
	req.ActionID = strings.TrimSpace(req.ActionID)
	if len(req.ActionID) > 128 {
		apierr.ValidationError(w, "action_id exceeds maximum length", map[string]any{"field": "action_id"})
		return
	}
	if req.Mode == "" {
		req.Mode = replyBatchModeSnapshot
	}
	if req.Mode != replyBatchModeSnapshot && req.Mode != replyBatchModeExplicitIDs {
		apierr.ValidationError(w, "mode must be snapshot or explicit_ids", map[string]any{"field": "mode"})
		return
	}
	if req.AsOfRevision < 0 {
		apierr.ValidationError(w, "as_of_revision must be non-negative", map[string]any{"field": "as_of_revision"})
		return
	}
	if msg, valid := validateReplyUUIDList("known_reply_ids", req.KnownReplyIDs); !valid {
		apierr.ValidationError(w, msg, map[string]any{"field": "known_reply_ids"})
		return
	}
	if msg, valid := validateReplyUUIDList("reply_ids", req.ReplyIDs); !valid {
		apierr.ValidationError(w, msg, map[string]any{"field": "reply_ids"})
		return
	}
	if req.Mode == replyBatchModeExplicitIDs && len(req.ReplyIDs) == 0 {
		apierr.ValidationError(w, "reply_ids is required for explicit_ids mode", map[string]any{"field": "reply_ids"})
		return
	}

	ctx := r.Context()
	st := h.deps.Store()
	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, ClearPlayedRepliesResponse{
				ActionID:          req.ActionID,
				Revision:          0,
				ClearedIDs:        []string{},
				ClearedMessageIDs: []string{},
				UnconfirmedIDs:    []string{},
			})
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to look up personal delegate", nil)
		return
	}

	var candidates []store.DelegatePendingReply
	seenCandidate := make(map[string]struct{})
	if req.Mode == replyBatchModeSnapshot {
		completed, listErr := st.ListDelegateCompletedReplies(ctx, del.ID, time.Time{}, delegateHistoryReplyScanLimit)
		if listErr != nil {
			apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
				"Failed to list completed delegate replies", nil)
			return
		}
		for _, rep := range completed {
			candidates = append(candidates, rep)
			seenCandidate[rep.ID] = struct{}{}
		}
		for _, id := range req.KnownReplyIDs {
			id = strings.TrimSpace(id)
			if _, ok := seenCandidate[id]; ok {
				continue
			}
			rep, gErr := st.GetDelegatePendingReply(ctx, id)
			if gErr != nil {
				if errors.Is(gErr, store.ErrNotFound) {
					continue
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
					"Failed to look up delegate reply", nil)
				return
			}
			if rep != nil {
				candidates = append(candidates, *rep)
				seenCandidate[rep.ID] = struct{}{}
			}
		}
	} else {
		for _, id := range req.ReplyIDs {
			id = strings.TrimSpace(id)
			if _, ok := seenCandidate[id]; ok {
				continue
			}
			rep, gErr := st.GetDelegatePendingReply(ctx, id)
			if gErr != nil {
				if errors.Is(gErr, store.ErrNotFound) {
					continue
				}
				apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
					"Failed to look up delegate reply", nil)
				return
			}
			if rep != nil {
				candidates = append(candidates, *rep)
				seenCandidate[rep.ID] = struct{}{}
			}
		}
	}

	allowedIDs := h.filterAuthorizedReplyIDs(ctx, callerIdent, user.ID, del.ID, candidates)
	in := store.ClearPlayedDelegateRepliesInput{
		OwnerUserID:     user.ID,
		DelegateID:      del.ID,
		AllowedReplyIDs: allowedIDs,
		AsOfRevision:    req.AsOfRevision,
		KnownReplyIDs:   req.KnownReplyIDs,
		At:              time.Now().UTC(),
	}
	if req.Mode == replyBatchModeExplicitIDs {
		in.ExplicitReplyIDs = req.ReplyIDs
	}

	res, err := st.ClearPlayedDelegateReplies(ctx, in)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to clear played delegate replies", nil)
		return
	}

	if len(res.ClearedIDs) > 0 {
		h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.interactions.clear_played", "personal_delegate", del.ID, map[string]any{
			"cleared_count": len(res.ClearedIDs),
			"revision":      res.Revision,
			"action_id":     req.ActionID,
		})
		h.deps.PublishReplyStateChanged(user.ID, ReplyStateChangedEvent{
			DelegateID:              del.ID,
			Revision:                res.Revision,
			Kind:                    ReplyStateChangePlayedCleared,
			ClearedPlayedMessageIDs: res.ClearedMessageIDs,
		})
	}

	writeJSON(w, http.StatusOK, ClearPlayedRepliesResponse{
		ActionID:          req.ActionID,
		Revision:          res.Revision,
		ClearedIDs:        res.ClearedIDs,
		ClearedMessageIDs: res.ClearedMessageIDs,
		UnconfirmedIDs:    []string{},
	})
}

// sanitizeDelegateOutboundMetadata strips all reserved metadata keys and keeps
// only safe client metadata keys before Hub stamping.
func sanitizeDelegateOutboundMetadata(in map[string]string) map[string]string {
	cleaned := messaging.StripReservedMetadata(in)
	out := make(map[string]string, 1)
	if v, ok := cleaned["RE-to"]; ok && v != "" {
		out["RE-to"] = v
	}
	return out
}

// CheckOwnerStandingForAgent verifies that the delegate's owning user is active
// and still holds live access to the replying agent.
func (h *Handlers) CheckOwnerStandingForAgent(ctx context.Context, ownerUserID string, replyingAgent *store.Agent) (*store.User, bool, string) {
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		return nil, false, "voice mode experiment is disabled"
	}
	owner, err := h.deps.Store().GetUser(ctx, ownerUserID)
	if err != nil || owner == nil {
		return nil, false, "delegate owner not found"
	}
	if owner.Status != store.UserStatusActive {
		return nil, false, "delegate owner is not active"
	}
	allowed, reason := h.deps.AuthorizeOwnerStandingForAgent(ctx, owner, replyingAgent)
	if !allowed {
		return nil, false, reason
	}
	return owner, true, ""
}

// ValidateReplyParent enforces fail-closed authorization for an explicit
// reply_to_message_id supplied by an agent replying to a personal delegate DM
// (ptone/scion#12406). It validates:
//   - UUID format (ErrInvalidReplyParent),
//   - live owner standing & project access for replyingAgent,
//   - parent message exists in Hub storage,
//   - same DM conversation,
//   - outbound direction from this delegate to this replying agent,
//   - matching project, and
//   - parent dispatch was not failed/no_recipient.
func (h *Handlers) ValidateReplyParent(
	ctx context.Context,
	del *store.PersonalDelegate,
	conversationID string,
	replyingAgent *store.Agent,
	replyToMessageID string,
) error {
	replyToMessageID = strings.TrimSpace(replyToMessageID)
	if replyToMessageID == "" {
		return nil
	}
	if _, err := uuid.Parse(replyToMessageID); err != nil {
		return ErrInvalidReplyParent
	}
	if del == nil || replyingAgent == nil || conversationID == "" {
		return ErrReplyParentForbidden
	}
	if _, ok, _ := h.CheckOwnerStandingForAgent(ctx, del.OwnerUserID, replyingAgent); !ok {
		return ErrReplyParentForbidden
	}
	st := h.deps.Store()
	if st == nil {
		return ErrReplyParentForbidden
	}
	parentMsg, err := st.GetMessage(ctx, replyToMessageID)
	if err != nil || parentMsg == nil {
		return ErrReplyParentForbidden
	}
	if parentMsg.ConversationID == "" || parentMsg.ConversationID != conversationID {
		return ErrReplyParentForbidden
	}
	if parentMsg.SenderID != del.ID || parentMsg.Sender != PrincipalKind+":"+del.ID {
		return ErrReplyParentForbidden
	}
	if parentMsg.RecipientID != replyingAgent.ID {
		return ErrReplyParentForbidden
	}
	if parentMsg.ProjectID != replyingAgent.ProjectID {
		return ErrReplyParentForbidden
	}
	if parentMsg.DispatchState == store.MessageDispatchFailed || parentMsg.DispatchState == store.MessageDispatchNoRecipient {
		return ErrReplyParentForbidden
	}
	return nil
}

// ResolveAuthorizedParent joins minimal authorized parent dispatch metadata for
// a pending reply from existing messages records only. Returns (nil, false)
// whenever the reply has no parent link or the parent is missing, unaccepted,
// or fails ownership/conversation/direction/project checks so revoked or
// unverified content is never exposed.
func (h *Handlers) ResolveAuthorizedParent(
	ctx context.Context,
	del *store.PersonalDelegate,
	senderAgent *store.Agent,
	rep store.DelegatePendingReply,
	replyMsg *store.Message,
	lookupProjectSlug func(projectID string) string,
) (*PendingReplyParentView, bool) {
	view, _, ok := h.resolveAuthorizedParentMessage(ctx, del, senderAgent, rep, replyMsg, lookupProjectSlug)
	return view, ok
}

// ResolveAuthorizedParentWithLabel joins minimal authorized parent dispatch
// metadata plus an in-memory safe, ID-free request label derived via
// voiceproto.RequestLabel for spoken catch-up attribution. The label is never
// exposed on HTTP history/reply endpoints; returns (nil, "", false) whenever
// any fail-closed parent invariant fails.
func (h *Handlers) ResolveAuthorizedParentWithLabel(
	ctx context.Context,
	del *store.PersonalDelegate,
	senderAgent *store.Agent,
	rep store.DelegatePendingReply,
	replyMsg *store.Message,
	lookupProjectSlug func(projectID string) string,
) (*PendingReplyParentView, string, bool) {
	view, parentMsg, ok := h.resolveAuthorizedParentMessage(ctx, del, senderAgent, rep, replyMsg, lookupProjectSlug)
	if !ok {
		return nil, "", false
	}
	return view, voiceproto.RequestLabel(parentMsg.Msg), true
}

// ResolveAuthorizedParentWithQuestion enforces the same fail-closed parent
// authorization checks as ResolveAuthorizedParent and additionally returns a
// bounded, ID-scrubbed snippet of the originating user question for in-memory
// Hub->Session single-reply rendering only. The question snippet is NEVER
// placed on PendingReplyParentView or HTTP history responses.
func (h *Handlers) ResolveAuthorizedParentWithQuestion(
	ctx context.Context,
	del *store.PersonalDelegate,
	senderAgent *store.Agent,
	rep store.DelegatePendingReply,
	replyMsg *store.Message,
	lookupProjectSlug func(projectID string) string,
) (*PendingReplyParentView, string, bool) {
	view, parentMsg, ok := h.resolveAuthorizedParentMessage(ctx, del, senderAgent, rep, replyMsg, lookupProjectSlug)
	if !ok {
		return nil, "", false
	}
	return view, sanitizeAuthorizedParentQuestion(parentMsg.Msg), true
}

// ResolveAuthorizedParentWithLabelAndQuestion performs a single fail-closed
// parent lookup returning both the spoken catch-up request label and the
// bounded, ID-scrubbed parent question snippet for in-memory Hub->Session use.
func (h *Handlers) ResolveAuthorizedParentWithLabelAndQuestion(
	ctx context.Context,
	del *store.PersonalDelegate,
	senderAgent *store.Agent,
	rep store.DelegatePendingReply,
	replyMsg *store.Message,
	lookupProjectSlug func(projectID string) string,
) (*PendingReplyParentView, string, string, bool) {
	view, parentMsg, ok := h.resolveAuthorizedParentMessage(ctx, del, senderAgent, rep, replyMsg, lookupProjectSlug)
	if !ok {
		return nil, "", "", false
	}
	return view, voiceproto.RequestLabel(parentMsg.Msg), sanitizeAuthorizedParentQuestion(parentMsg.Msg), true
}

func (h *Handlers) resolveAuthorizedParentMessage(
	ctx context.Context,
	del *store.PersonalDelegate,
	senderAgent *store.Agent,
	rep store.DelegatePendingReply,
	replyMsg *store.Message,
	lookupProjectSlug func(projectID string) string,
) (*PendingReplyParentView, *store.Message, bool) {
	if del == nil || senderAgent == nil || replyMsg == nil || replyMsg.ReplyToMessageID == "" {
		return nil, nil, false
	}
	if rep.OwnerUserID != del.OwnerUserID || rep.DelegateID != del.ID {
		return nil, nil, false
	}
	st := h.deps.Store()
	if st == nil {
		return nil, nil, false
	}
	parentMsg, err := st.GetMessage(ctx, replyMsg.ReplyToMessageID)
	if err != nil || parentMsg == nil {
		return nil, nil, false
	}
	if parentMsg.ConversationID == "" || parentMsg.ConversationID != rep.ConversationID {
		return nil, nil, false
	}
	if parentMsg.SenderID != del.ID || parentMsg.Sender != PrincipalKind+":"+del.ID {
		return nil, nil, false
	}
	if parentMsg.RecipientID != senderAgent.ID {
		return nil, nil, false
	}
	if parentMsg.ProjectID != senderAgent.ProjectID {
		return nil, nil, false
	}
	if statusFromDispatchState(parentMsg.DispatchState) != "sent" {
		return nil, nil, false
	}
	dispatchedAt := parentMsg.CreatedAt.UTC()
	if parentMsg.DispatchedAt != nil && !parentMsg.DispatchedAt.IsZero() {
		dispatchedAt = parentMsg.DispatchedAt.UTC()
	}
	recipientSlug := senderAgent.Slug
	if recipientSlug == "" {
		recipientSlug = rep.SenderAgentSlug
	}
	projectSlug := ""
	if lookupProjectSlug != nil {
		projectSlug = lookupProjectSlug(parentMsg.ProjectID)
	} else if parentMsg.ProjectID != "" {
		if p, pErr := st.GetProject(ctx, parentMsg.ProjectID); pErr == nil && p != nil {
			projectSlug = p.Slug
		}
	}
	return &PendingReplyParentView{
		MessageID:     parentMsg.ID,
		DispatchedAt:  dispatchedAt,
		RecipientSlug: recipientSlug,
		ProjectID:     parentMsg.ProjectID,
		ProjectSlug:   projectSlug,
		Accepted:      true,
	}, parentMsg, true
}

func sanitizeAuthorizedParentQuestion(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if (r >= '\uE000' && r <= '\uF8FF') || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return -1
		}
		return r
	}, raw)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if utf8.RuneCountInString(cleaned) > replyrender.DefaultMaxParentQuestionRunes {
		cleaned = strings.TrimSpace(string([]rune(cleaned)[:replyrender.DefaultMaxParentQuestionRunes]))
	}
	compact, _ := speech.CompactBody(cleaned)
	if compact == speech.FallbackEmpty {
		return ""
	}
	if utf8.RuneCountInString(compact) > replyrender.DefaultMaxParentQuestionRunes {
		compact = strings.TrimSpace(string([]rune(compact)[:replyrender.DefaultMaxParentQuestionRunes]))
	}
	return compact
}
