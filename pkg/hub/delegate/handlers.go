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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxDelegateBodyBytes = 64 * 1024

// DelegateResponse is returned by GET /api/v1/delegate.
type DelegateResponse struct {
	Delegate *store.PersonalDelegate `json:"delegate"`
}

// SendMessageRequest is the payload for POST /api/v1/delegate/messages.
type SendMessageRequest struct {
	AgentID  string            `json:"agentId"`
	Message  string            `json:"message"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// SendMessageResponse is returned by POST /api/v1/delegate/messages.
type SendMessageResponse struct {
	MessageID      string `json:"messageId"`
	ConversationID string `json:"conversationId"`
	DelegateID     string `json:"delegateId"`
	DMKey          string `json:"dmKey"`
	Status         string `json:"status"`
}

// PendingReplyView is one authorized pending reply returned by
// GET /api/v1/delegate/replies.
type PendingReplyView struct {
	ID              string     `json:"id"`
	DelegateID      string     `json:"delegateId"`
	ConversationID  string     `json:"conversationId"`
	MessageID       string     `json:"messageId"`
	SenderAgentID   string     `json:"senderAgentId"`
	SenderAgentSlug string     `json:"senderAgentSlug"`
	ProjectID       string     `json:"projectId,omitempty"`
	Body            string     `json:"body"`
	State           string     `json:"state"`
	CreatedAt       time.Time  `json:"createdAt"`
	PresentedAt     *time.Time `json:"presentedAt,omitempty"`
}

// ListRepliesResponse is returned by GET /api/v1/delegate/replies.
type ListRepliesResponse struct {
	DelegateID string             `json:"delegateId,omitempty"`
	Replies    []PendingReplyView `json:"replies"`
}

// AckReplyRequest is the payload for POST /api/v1/delegate/replies/{id}/ack.
type AckReplyRequest struct {
	Action string `json:"action,omitempty"` // "presented" | "acknowledged" (default)
}

// AckReplyResponse is returned by POST /api/v1/delegate/replies/{id}/ack.
type AckReplyResponse struct {
	ID    string `json:"id"`
	State string `json:"state"`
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

	ctx := r.Context()
	st := h.deps.Store()

	targetAgent, err := st.GetAgent(ctx, req.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Agent")
			return
		}
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to look up target agent", nil)
		return
	}
	if !targetAgent.DeletedAt.IsZero() {
		apierr.NotFound(w, "Agent")
		return
	}

	// Authorize using live user-to-agent authorization evaluated against the
	// caller's actual authenticated Identity (preserving UAT scopes/boundaries
	// and view_as_member session mode). Never reconstruct a synthetic owner.
	allowed, reason := h.deps.AuthorizeCallerToAgent(ctx, callerIdent, targetAgent)
	if !allowed {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"Delegate send not authorized: "+reason, nil)
		return
	}

	del, err := st.GetOrCreatePersonalDelegate(ctx, user.ID)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to resolve personal delegate", nil)
		return
	}

	principalObj := Principal{
		DelegateID:  del.ID,
		OwnerUserID: user.ID,
		Kind:        del.Kind,
	}

	dmKey, err := messages.DMConversationKey("agent", targetAgent.ID, PrincipalKind, del.ID)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to derive delegate DM key", nil)
		return
	}

	// Ensure native direct conversation without touching webchat_dm.
	conv, err := st.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
	})
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to resolve delegate conversation", nil)
		return
	}
	if err := st.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    targetAgent.ID,
		Role:           "member",
	}); err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to register agent conversation participant", nil)
		return
	}
	if err := st.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  PrincipalKind,
		PrincipalID:    del.ID,
		Role:           "member",
	}); err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to register delegate conversation participant", nil)
		return
	}

	// Strip reserved metadata at ingress (including any forged sender_kind),
	// keep only non-reserved metadata, then stamp sender_kind="live_agent"
	// strictly from the authenticated delegate principal.
	cleanMeta := sanitizeDelegateOutboundMetadata(req.Metadata)
	cleanMeta[messages.MetadataSenderKind] = messages.SenderKindLiveAgent

	msgID := uuid.NewString()
	now := time.Now().UTC()
	recipientProjID := targetAgent.ProjectID
	storeMsg := &store.Message{
		ID:                 msgID,
		ProjectID:          targetAgent.ProjectID,
		ConversationID:     conv.ID,
		Sender:             principalObj.Address(),
		SenderID:           del.ID,
		Recipient:          "agent:" + targetAgent.Slug,
		RecipientID:        targetAgent.ID,
		RecipientProjectID: &recipientProjID,
		Msg:                req.Message,
		Type:               messages.TypeInstruction,
		AgentID:            targetAgent.ID,
		DispatchState:      store.MessageDispatchPending,
		CreatedAt:          now,
	}
	if err := st.CreateMessage(ctx, storeMsg); err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
			"Failed to persist delegate message", nil)
		return
	}
	_ = st.AddAddressee(ctx, &store.MessageAddressee{
		MessageID:     storeMsg.ID,
		PrincipalKind: "agent",
		PrincipalID:   targetAgent.ID,
		Via:           "direct",
		DeliveryState: "pending",
	})

	// Distinct audit attribution recording both owning user (from ctx) and
	// delegate principal (ExecutorKind="delegate", ExecutorID=del.ID).
	h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.message.send", "agent", targetAgent.ID, map[string]any{
		"message_id":      storeMsg.ID,
		"conversation_id": conv.ID,
		"project_id":      targetAgent.ProjectID,
		"dm_key":          dmKey,
	})

	structuredMsg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      now.Format(time.RFC3339),
		Sender:         principalObj.Address(),
		SenderID:       del.ID,
		Recipient:      "agent:" + targetAgent.Slug,
		RecipientID:    targetAgent.ID,
		ConversationID: conv.ID,
		Msg:            req.Message,
		Type:           messages.TypeInstruction,
		Metadata:       cleanMeta,
	}
	if err := h.deps.DispatchToAgent(ctx, storeMsg.ID, targetAgent, structuredMsg); err != nil {
		_ = st.MarkMessageFailed(ctx, storeMsg.ID, err.Error())
		httpStatus := http.StatusBadGateway
		if errors.Is(err, ErrDispatcherUnavailable) {
			httpStatus = http.StatusServiceUnavailable
		}
		apierr.WriteError(w, httpStatus, apierr.ErrCodeDeliveryFailed,
			"Failed to dispatch delegate message to agent", map[string]any{
				"messageId":      storeMsg.ID,
				"conversationId": conv.ID,
				"delegateId":     del.ID,
				"dmKey":          dmKey,
				"status":         "failed",
			})
		return
	}
	_, _ = st.MarkMessageDispatched(ctx, storeMsg.ID)

	writeJSON(w, http.StatusOK, SendMessageResponse{
		MessageID:      storeMsg.ID,
		ConversationID: conv.ID,
		DelegateID:     del.ID,
		DMKey:          dmKey,
		Status:         "sent",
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
		views = append(views, PendingReplyView{
			ID:              rep.ID,
			DelegateID:      rep.DelegateID,
			ConversationID:  rep.ConversationID,
			MessageID:       rep.MessageID,
			SenderAgentID:   rep.SenderAgentID,
			SenderAgentSlug: rep.SenderAgentSlug,
			ProjectID:       rep.ProjectID,
			Body:            msg.Msg,
			State:           rep.State,
			CreatedAt:       rep.CreatedAt,
			PresentedAt:     rep.PresentedAt,
		})
	}

	writeJSON(w, http.StatusOK, ListRepliesResponse{
		DelegateID: del.ID,
		Replies:    views,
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
		h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
			"state":      store.DelegateReplyStatePresented,
			"message_id": rep.MessageID,
		})
		writeJSON(w, http.StatusOK, AckReplyResponse{ID: rep.ID, State: store.DelegateReplyStatePresented})
		return
	}

	if err := st.AckDelegateReply(ctx, rep.ID, now); err != nil {
		apierr.NotFound(w, "DelegateReply")
		return
	}
	h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
		"state":      store.DelegateReplyStateAcknowledged,
		"message_id": rep.MessageID,
	})
	writeJSON(w, http.StatusOK, AckReplyResponse{ID: rep.ID, State: store.DelegateReplyStateAcknowledged})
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
