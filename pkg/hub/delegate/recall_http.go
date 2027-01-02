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
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Error codes returned by GET /api/v1/delegate/sources/{message_id}.
const (
	ErrCodeSourceUnavailable = "source_unavailable"
	ErrCodeSourceExpired     = "source_expired"
	ErrCodeLookupFailed      = "lookup_failed"
)

// Parent-link verification status values on SourceViewResponse for kind="reply".
const (
	SourceParentVerified = "verified"
	SourceParentMissing  = "missing_parent"
	SourceParentUnlinked = "unlinked"
)

// SourceViewResponse is returned by GET /api/v1/delegate/sources/{message_id}
// after live experiment, session-credential, active-user, ownership, and
// target-agent authorization checks all succeed.
type SourceViewResponse struct {
	MessageID      string    `json:"messageId"`
	Kind           string    `json:"kind"`
	DelegateID     string    `json:"delegateId"`
	ConversationID string    `json:"conversationId"`
	AgentID        string    `json:"agentId"`
	AgentSlug      string    `json:"agentSlug"`
	Speaker        string    `json:"speaker"`
	Recipient      string    `json:"recipient"`
	ProjectID      string    `json:"projectId,omitempty"`
	ProjectSlug    string    `json:"projectSlug,omitempty"`
	Body           string    `json:"body"`
	RecordedAt     time.Time `json:"recordedAt"`
	Mentions       []string  `json:"mentions,omitempty"`

	// Reply-specific fields (present when Kind == "reply"):
	Heard            string                  `json:"heard,omitempty"`
	ReplyState       string                  `json:"replyState,omitempty"`
	Revoked          bool                    `json:"revoked,omitempty"`
	VerifiedLink     bool                    `json:"verifiedLink,omitempty"`
	ParentStatus     string                  `json:"parentStatus,omitempty"`
	ReplyToMessageID string                  `json:"replyToMessageId,omitempty"`
	Parent           *PendingReplyParentView `json:"parent,omitempty"`
	SourceRef        *sourceref.View         `json:"sourceRef,omitempty"`

	// Sent-specific fields (present when Kind == "sent"):
	Delivery string `json:"delivery,omitempty"`
}

// RecallFallbackCounters returns a point-in-time, content-free snapshot of
// non-zero fallback category counts recorded by the delegate recall handlers.
func (h *Handlers) RecallFallbackCounters() map[recall.FallbackReason]int64 {
	return h.fallbackCounters.Snapshot()
}

// countRecallFallback updates the in-memory counter and live diagnostics.
func (h *Handlers) countRecallFallback(reason recall.FallbackReason) {
	h.fallbackCounters.Inc(reason)
	livediag.Record(livediag.SignalRecallSourceView, string(reason))
}

func (h *Handlers) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

func (h *Handlers) writeSourceUnavailable(w http.ResponseWriter, reason recall.FallbackReason) {
	h.countRecallFallback(reason)
	apierr.WriteError(w, http.StatusNotFound, ErrCodeSourceUnavailable, "Source is not available", nil)
}

func (h *Handlers) writeLookupFailed(w http.ResponseWriter) {
	h.countRecallFallback(recall.FallbackLookupFailed)
	apierr.WriteError(w, http.StatusServiceUnavailable, ErrCodeLookupFailed, "Failed to look up source", nil)
}

// HandleGetSource handles GET /api/v1/delegate/sources/{message_id}.
//
// Enforcement order (fail-closed, zero writes, no body before authz):
//  1. Set Cache-Control: no-store on every response (200 and errors).
//  2. HTTP method check (405 on unsupported methods).
//  3. Experiment gate (hub.voice_mode -> 404 experiment_disabled).
//  4. Interactive session credential (RequireSessionCredential).
//  5. Live active user standing (requireActiveUser).
//  6. Path shape & UUID validation (404 source_unavailable).
//  7. Strict delegate ownership + direction + non-deleted agent + project match
//     + live AuthorizeCallerToAgent (any failure -> identical 404 source_unavailable).
//  8. Retention check (7 days -> 410 source_expired, strictly post-authz).
//  9. Point lookup of reply metadata by (delegate_id, message_id) and clean
//     disclosure of revoked (expired-unheard) and missing/unlinked parent.
func (h *Handlers) HandleGetSource(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, r.Method, http.MethodGet)
		return
	}
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeExperimentDisabled,
			"Voice recall is not enabled on this hub", nil)
		return
	}
	if !h.deps.RequireSessionCredential(w, r.Context()) {
		return
	}
	callerIdent, user, ok := h.requireActiveUser(w, r)
	if !ok {
		return
	}

	const prefix = "/api/v1/delegate/sources/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	if rest == "" || strings.Contains(rest, "/") {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}

	messageID := strings.TrimSpace(rest)
	if _, err := uuid.Parse(messageID); err != nil {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}

	ctx := r.Context()
	st := h.deps.Store()
	if st == nil {
		h.writeLookupFailed(w)
		return
	}

	del, err := st.GetPersonalDelegateByOwner(ctx, user.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
			return
		}
		h.writeLookupFailed(w)
		return
	}

	msg, err := st.GetMessage(ctx, messageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
			return
		}
		h.writeLookupFailed(w)
		return
	}
	if msg == nil || msg.ID != messageID || msg.ConversationID == "" || msg.ProjectID == "" {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}

	// Positive structural rule: only messages directly between this caller's
	// personal delegate and an agent principal are eligible delegate sources.
	delegatePrincipal := PrincipalKind + ":" + del.ID
	var (
		kind    string
		agentID string
	)
	switch {
	case msg.SenderID == del.ID && msg.Sender == delegatePrincipal &&
		strings.HasPrefix(msg.Recipient, "agent:") && msg.RecipientID != "":
		kind = string(recall.FactSent)
		agentID = msg.RecipientID
	case msg.RecipientID == del.ID && msg.Recipient == delegatePrincipal &&
		strings.HasPrefix(msg.Sender, "agent:") && msg.SenderID != "":
		kind = string(recall.FactReply)
		agentID = msg.SenderID
	default:
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}

	// Live agent existence, deletion, project isolation, and caller access
	// recheck BEFORE retention (410) and BEFORE any body serialization.
	ag, err := st.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
			return
		}
		h.writeLookupFailed(w)
		return
	}
	if ag == nil || !ag.DeletedAt.IsZero() {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}
	if msg.ProjectID != ag.ProjectID {
		h.writeSourceUnavailable(w, recall.FallbackOriginalUnavailable)
		return
	}
	allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, callerIdent, ag)
	if !allowed {
		h.writeSourceUnavailable(w, recall.FallbackAccessDenied)
		return
	}

	// Retention check runs strictly after authorization has succeeded so
	// unauthorized callers can never distinguish expired vs nonexistent IDs.
	now := h.now().UTC()
	cutoff := now.Add(-store.DefaultDelegateSettledReplyRetention)
	recordedAt := msg.CreatedAt.UTC()
	if kind == string(recall.FactSent) && msg.DispatchedAt != nil && !msg.DispatchedAt.IsZero() {
		recordedAt = msg.DispatchedAt.UTC()
	}
	if recordedAt.Before(cutoff) || msg.CreatedAt.UTC().Before(cutoff) {
		h.countRecallFallback(recall.FallbackSourceExpired)
		apierr.WriteError(w, http.StatusGone, ErrCodeSourceExpired,
			"The original source is older than the 7-day retention window and is no longer available", nil)
		return
	}

	projectSlug := ""
	if p, pErr := st.GetProject(ctx, ag.ProjectID); pErr == nil && p != nil {
		projectSlug = p.Slug
	}
	lookupProjectSlug := func(projectID string) string {
		if projectID == ag.ProjectID {
			return projectSlug
		}
		if projectID == "" {
			return ""
		}
		if p, pErr := st.GetProject(ctx, projectID); pErr == nil && p != nil {
			return p.Slug
		}
		return ""
	}

	agentSlug := ag.Slug
	if agentSlug == "" {
		if kind == string(recall.FactSent) {
			agentSlug = strings.TrimPrefix(msg.Recipient, "agent:")
		} else {
			agentSlug = strings.TrimPrefix(msg.Sender, "agent:")
		}
	}

	resp := SourceViewResponse{
		MessageID:      msg.ID,
		Kind:           kind,
		DelegateID:     del.ID,
		ConversationID: msg.ConversationID,
		AgentID:        ag.ID,
		AgentSlug:      agentSlug,
		ProjectID:      ag.ProjectID,
		ProjectSlug:    projectSlug,
		Body:           msg.Msg,
		RecordedAt:     recordedAt,
		Mentions:       recall.ExtractMentions(msg.Msg),
	}

	if kind == string(recall.FactSent) {
		resp.Speaker = "you"
		resp.Recipient = agentSlug
		resp.Delivery = string(recallDeliveryState(*msg))
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Inbound reply: point-lookup durable DelegatePendingReply metadata by
	// (delegate_id, message_id) so high-volume agents (>120 replies in 7d)
	// never degrade heard/revoked disclosure. Read-only.
	resp.Speaker = agentSlug
	resp.Recipient = "you"

	repPtr, err := st.GetDelegatePendingReplyByMessageID(ctx, del.ID, msg.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.writeLookupFailed(w)
		return
	}
	var (
		matchedRep store.DelegatePendingReply
		foundRep   bool
	)
	if err == nil && repPtr != nil &&
		repPtr.MessageID == msg.ID &&
		repPtr.OwnerUserID == user.ID &&
		repPtr.DelegateID == del.ID &&
		repPtr.ConversationID == msg.ConversationID {
		matchedRep = *repPtr
		foundRep = true
	}

	if foundRep {
		resp.ReplyState = matchedRep.State
		resp.Heard = string(heardState(matchedRep, now))
		if matchedRep.State == store.DelegateReplyStateRevoked {
			resp.Revoked = true
			h.countRecallFallback(recall.FallbackRevoked)
		}
	} else {
		// No matching reply-state row (e.g. pruned or absent): omit heard,
		// replyState, and revoked rather than fabricating a state, while still
		// verifying any parent link against the durable message record.
		matchedRep = store.DelegatePendingReply{
			DelegateID:      del.ID,
			OwnerUserID:     user.ID,
			ConversationID:  msg.ConversationID,
			MessageID:       msg.ID,
			SenderAgentID:   ag.ID,
			SenderAgentSlug: agentSlug,
			ProjectID:       ag.ProjectID,
			CreatedAt:       msg.CreatedAt,
		}
	}

	if parentView, parentOK := h.ResolveAuthorizedParent(ctx, del, ag, matchedRep, msg, lookupProjectSlug); parentOK {
		resp.VerifiedLink = true
		resp.ParentStatus = SourceParentVerified
		resp.ReplyToMessageID = parentView.MessageID
		resp.Parent = parentView
	} else if msg.ReplyToMessageID != "" {
		resp.VerifiedLink = false
		resp.ParentStatus = SourceParentMissing
		h.countRecallFallback(recall.FallbackMissingParent)
	} else {
		resp.VerifiedLink = false
		resp.ParentStatus = SourceParentUnlinked
	}
	if srcRef, ok := h.deps.ResolveAuthorizedSourceRef(ctx, callerIdent, msg); ok {
		resp.SourceRef = srcRef
	}

	writeJSON(w, http.StatusOK, resp)
}
