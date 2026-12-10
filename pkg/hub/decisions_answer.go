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
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/msgaction"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Error codes of the decision endpoints (design choices v4, 4.10).
const (
	ErrCodeDecisionReplaced    = msgaction.ConflictReplaced
	ErrCodeDecisionWithdrawn   = msgaction.ConflictWithdrawn
	ErrCodeDecisionDismissed   = msgaction.ConflictDismissed
	ErrCodeDecisionAnswered    = msgaction.DecisionAlreadyAnsweredCode
	ErrCodeNotRecordedAnswerer = "not_recorded_answerer"
)

// decisionsRoutePrefix is the subtree of the decision endpoints.
const decisionsRoutePrefix = "/api/v1/decisions/"

// decisionResponseQuestionMax caps the question quoted in the line delivered
// to the asking agent.
const decisionResponseQuestionMax = 200

// DecisionAnswerRequest is the body of POST /api/v1/decisions/{rowId}/answer.
// The client names the choice by id only; the label is always copied from
// the stored decision.
type DecisionAnswerRequest struct {
	ChoiceID       string `json:"choice_id"`
	OtherText      string `json:"other_text,omitempty"`
	Comment        string `json:"comment,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Surface        string `json:"surface,omitempty"`
}

// normalizeAnswerSurface validates the optional surface field on web answer
// requests: empty or "native" records "native", "decisions_page" records
// "decisions_page", and "inbox" records "inbox". External channel surfaces
// ("slack", "google_chat", ...) are set only by channel bridges or
// agent-interpreted recording.
func normalizeAnswerSurface(raw string) (string, bool) {
	switch strings.TrimSpace(raw) {
	case "", store.DecisionSurfaceNative:
		return store.DecisionSurfaceNative, true
	case store.DecisionSurfaceDecisionsPage:
		return store.DecisionSurfaceDecisionsPage, true
	case store.DecisionSurfaceInbox:
		return store.DecisionSurfaceInbox, true
	default:
		return "", false
	}
}

// DecisionAnswerResponse is the 200 answer of the answer endpoint.
type DecisionAnswerResponse struct {
	Decision          DecisionView `json:"decision"`
	ResponseMessageID string       `json:"responseMessageId"`
	Replayed          bool         `json:"replayed,omitempty"`
}

// handleDecisionRoutes serves the decision endpoints, 404 while
// web.decisions is off:
//
//	GET  /api/v1/decisions/{rowId}         the decision's view
//	POST /api/v1/decisions/{rowId}/answer  answer it (a user, never an agent)
func (s *Server) handleDecisionRoutes(w http.ResponseWriter, r *http.Request) {
	s.requireExperiment(experiments.Decisions, func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, decisionsRoutePrefix)
		rowID, sub, _ := strings.Cut(rest, "/")
		switch {
		case rowID == "":
			NotFound(w, "Decision")
		case sub == "":
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleDecisionGet(w, r, rowID)
		case sub == "answer":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleDecisionAnswer(w, r, rowID)
		default:
			NotFound(w, "Decision")
		}
	})(w, r)
}

// decisionCaller returns the user calling a decision endpoint, or writes
// the refusal: agents (an agent never answers directly, design 5 item 2),
// visitors get 403, and every other credential that is not a web session
// or dev credential (a user access token, a federated user) gets the
// session-only 403 (reason INTERACTIVE_STATE, credential
// session_required). Phase 1 answers come from the web session only.
func decisionCaller(w http.ResponseWriter, r *http.Request) UserIdentity {
	ctx := r.Context()
	if GetAgentIdentityFromContext(ctx) != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "agents cannot answer or read decisions here", nil)
		return nil
	}
	user := GetUserIdentityFromContext(ctx)
	if isNilIdentity(user) {
		Unauthorized(w)
		return nil
	}
	if isVisitorIdentity(user) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "decisions are answered from a web session", nil)
		return nil
	}
	// Only a web session (or a dev credential) may answer or read: every
	// other user credential gets the session-only refusal the catalog
	// records for both decision routes. That is a user access token, and
	// also a federated user, which chatRoute admits and which is neither
	// a visitor nor a token.
	if cls, _ := inboxCredentialOf(ctx); cls != inboxCredentialSession {
		writeSessionOnlyDenial(w, ErrCodeForbidden, "decisions are answered from a web session", authzop.ReasonInteractiveState)
		return nil
	}
	return user
}

// agentDeletedNoSupervisorReason is the failure reason recorded on a
// decision-response when the asking agent was deleted and no supervising
// ancestor is available to receive the routed response.
const agentDeletedNoSupervisorReason = "Agent unreachable (deleted; no running supervisor)"

// decisionDeliveryTarget describes who should receive a decision-response.
type decisionDeliveryTarget struct {
	// Agent is the delivery recipient (the live asking agent, or a fallback
	// supervising ancestor when the asker was soft-deleted). Nil when the
	// asker is gone and no deliverable supervisor was found (or when no
	// delivery is needed for a deleted asker).
	Agent *store.Agent
	// AskerDeleted is true when the original asking agent was soft- or
	// hard-deleted.
	AskerDeleted bool
	// RoutedToSupervisor is true when Agent is a supervising ancestor of a
	// soft-deleted asker.
	RoutedToSupervisor bool
}

// decisionRouteContext carries deleted-child supervisor routing context for
// decision-response formatting and envelope metadata.
type decisionRouteContext struct {
	OriginalAskerID   string
	OriginalAskerName string
	IsDM              bool
}

// resolveDecisionDeliveryTarget resolves the delivery recipient for a decision
// answer. A live asker is returned directly. When the asking agent was
// soft-deleted and needsDelivery is true, it walks deletedAsker.Ancestry
// back-to-front via a single batch GetAgentsByIDs lookup to find the first
// non-deleted ancestor that passes authorizeAgentMessage, is not held, and is
// either reachable (!isAgentUnreachable) or hub-auto-wakeable
// (canAutoWakeDecisionAsker). Hard-deleted askers (store.ErrNotFound) or
// deleted askers with no deliverable ancestor return Agent == nil.
func (s *Server) resolveDecisionDeliveryTarget(w http.ResponseWriter, ctx context.Context, user UserIdentity, askerAgentID string, needsDelivery bool) (decisionDeliveryTarget, bool) {
	a, err := s.store.GetAgent(ctx, askerAgentID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return decisionDeliveryTarget{AskerDeleted: true}, true
	case err != nil:
		writeErrorFromErr(w, err, "")
		return decisionDeliveryTarget{}, false
	case a == nil:
		InternalError(w)
		return decisionDeliveryTarget{}, false
	case a.DeletedAt.IsZero():
		return decisionDeliveryTarget{Agent: a}, true
	}
	if !needsDelivery || len(a.Ancestry) == 0 {
		return decisionDeliveryTarget{AskerDeleted: true}, true
	}
	ancestors, err := s.store.GetAgentsByIDs(ctx, a.Ancestry)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return decisionDeliveryTarget{}, false
	}
	for i := len(a.Ancestry) - 1; i >= 0; i-- {
		ancID := a.Ancestry[i]
		if ancID == "" || ancID == a.ID {
			continue
		}
		cand := ancestors[ancID]
		if cand == nil || !cand.DeletedAt.IsZero() {
			continue
		}
		if allowed, _, _ := s.authorizeAgentMessage(ctx, user, cand, false); !allowed {
			continue
		}
		if s.agentHeldOrUnknown(ctx, cand.ID) {
			continue
		}
		unreachable, _ := s.isAgentUnreachable(cand)
		if !unreachable || s.canAutoWakeDecisionAsker(ctx, cand) {
			return decisionDeliveryTarget{
				Agent:              cand,
				AskerDeleted:       true,
				RoutedToSupervisor: true,
			}, true
		}
	}
	return decisionDeliveryTarget{AskerDeleted: true}, true
}

// decisionAsker reads the asking agent of a decision answer, before anything
// is recorded; both answer endpoints use it. A hard-deleted (store.ErrNotFound)
// or soft-deleted (!a.DeletedAt.IsZero()) asker is the gone case (design
// choices v4: the answers are still recorded, and dispatch follows the
// undeliverable semantics): the response row is stored failed and nothing is
// delivered. Any other lookup error, or no agent without an error, writes an
// error response and returns ok false, so the messaging check never runs on a
// missing agent.
func (s *Server) decisionAsker(w http.ResponseWriter, ctx context.Context, agentID string) (asker *store.Agent, gone bool, ok bool) {
	a, err := s.store.GetAgent(ctx, agentID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, true, true
	case err != nil:
		writeErrorFromErr(w, err, "")
		return nil, false, false
	case a == nil:
		InternalError(w)
		return nil, false, false
	case !a.DeletedAt.IsZero():
		return nil, true, true
	}
	return a, false, true
}

// authorizeDecisionChatKey authorizes user on the prompt's conversation key
// (stored chat_key, or fallback messages.thread_id): authorizeChatSend to
// answer a topic, authorizeChatSendRead (with soft-deleted topic read fallback
// for project readers) to read one, and canonical DM participant + live peer
// read verification for a DM key. A deleted (hard or soft) agent peer in a DM
// key remains readable and answerable by the DM participant under gone-asker
// undeliverable semantics (decisionAsker); for a live agent peer, the caller
// must hold ActionRead on the agent (live message-mode checks run in the
// answer handlers after state resolution because confirm needs no delivery).
func (s *Server) authorizeDecisionChatKey(ctx context.Context, user UserIdentity, key string, answering bool) *chatSendError {
	if user == nil {
		return chatSendForbidden()
	}
	if rpProjectID, ok := isRuleProposalChatKey(key); ok {
		if !s.ruleProposalsEnabled() {
			return chatSendRefusedAsNotFound("Decision")
		}
		if answering {
			if !s.triggerAccessDecision(ctx, rpProjectID, ActionCreate, nil).allowed {
				return chatSendForbidden()
			}
			return nil
		}
		// O6: card visibility for users requires trigger.create only.
		if s.triggerAccessDecision(ctx, rpProjectID, ActionCreate, nil).allowed {
			return nil
		}
		return chatSendRefusedAsNotFound("Decision")
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs == nil {
		return newChatSendError(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
	}
	if strings.HasPrefix(key, "dm:") {
		if serr := authorizeDMKeyParticipant(ctx, user, key, chatSendPath(key)); serr != nil {
			return serr
		}
		kindA, idA, kindB, idB, err := messages.ParseDMKey(key)
		if err != nil {
			return chatSendBadRequest("invalid DM key format")
		}
		if canonical, cerr := messages.DMConversationKey(kindA, idA, kindB, idB); cerr != nil || canonical != key {
			return chatSendBadRequest("invalid DM key format")
		}
		peerKind, peerID := kindA, idA
		if kindA == "user" && idA == user.ID() {
			peerKind, peerID = kindB, idB
		}
		switch peerKind {
		case "agent":
			ag, err := s.store.GetAgent(ctx, peerID)
			if errors.Is(err, store.ErrNotFound) || (err == nil && ag != nil && !ag.DeletedAt.IsZero()) {
				return nil
			}
			if err != nil || ag == nil {
				slog.Warn("decisions: DM peer agent lookup failed", "error", err)
				return newChatSendError(http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Chat not available", nil)
			}
			if s.authzService == nil || !s.authzService.CheckAccess(ctx, user, agentResource(ag), ActionRead).Allowed {
				return dmPeerRefused(ctx, user, key, "sender may not read the DM peer agent")
			}
			return nil
		case "user":
			return s.authorizeDMPeer(ctx, user, key)
		default:
			return dmPeerRefused(ctx, user, key, "unknown DM peer kind")
		}
	}
	if answering {
		_, serr := s.authorizeChatSend(ctx, user, key)
		return serr
	}
	_, serr := s.authorizeChatSendRead(ctx, user, key)
	if serr == nil {
		return nil
	}
	if serr.Status == http.StatusNotFound && validChatTopicKey(key) {
		topic, terr := wcs.GetTopicIncludingDeleted(ctx, key)
		if terr != nil {
			logChatStoreFault(ctx, slog.Default(), "decision read: topic lookup failed", key, terr)
			return newChatSendError(http.StatusInternalServerError, ErrCodeInternalError, "Internal server error", nil)
		}
		if topic != nil && topic.DeletedAt != nil {
			project, perr := s.store.GetProject(ctx, topic.ProjectID)
			if perr != nil {
				if errors.Is(perr, store.ErrNotFound) {
					return serr
				}
				logChatStoreFault(ctx, slog.Default(), "decision read: topic project lookup failed", key, perr)
				return newChatSendError(http.StatusInternalServerError, ErrCodeInternalError, "Internal server error", nil)
			}
			access, aerr := s.chatThreadAccess(ctx, user, chatThreadRef{Key: key, Project: project})
			if aerr != nil {
				return newChatSendError(http.StatusInternalServerError, ErrCodeInternalError, "Internal server error", nil)
			}
			if access.Can(ChatActionRead) {
				return nil
			}
			return chatSendRefusedAsNotFound("Thread")
		}
	}
	return serr
}

// loadAuthorizedDecision reads the decision and authorizes the caller on the
// prompt's conversation (using stored chat_key so authorization survives chat
// retention purging the prompt message, falling back to messages.thread_id for
// pre-backfill rows). A missing row, a purged row with no chat_key, and a
// refused caller all answer 404, so a row id reveals nothing.
func (s *Server) loadAuthorizedDecision(w http.ResponseWriter, ctx context.Context, user UserIdentity, rowID string, answering bool) (*store.Decision, string, bool) {
	d, err := s.store.GetDecision(ctx, rowID)
	if err != nil || d == nil {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeErrorFromErr(w, err, "")
			return nil, "", false
		}
		NotFound(w, "Decision")
		return nil, "", false
	}
	var prompt *store.Message
	if m, merr := s.store.GetMessage(ctx, d.MessageID); merr == nil {
		prompt = m
	} else if !errors.Is(merr, store.ErrNotFound) {
		writeErrorFromErr(w, merr, "")
		return nil, "", false
	}
	chatKey := d.ChatKey
	if chatKey == "" && prompt != nil && prompt.ConversationID != "" {
		derived, cerr := s.chatKeyForConversationID(ctx, prompt.ConversationID)
		if cerr != nil {
			writeErrorFromErr(w, cerr, "")
			return nil, "", false
		}
		chatKey = derived
	}
	if chatKey == "" {
		NotFound(w, "Decision")
		return nil, "", false
	}
	if serr := s.authorizeDecisionChatKey(ctx, user, chatKey, answering); serr != nil {
		if serr.Status == http.StatusNotFound || serr.accessRefused {
			NotFound(w, "Decision")
			return nil, "", false
		}
		serr.write(w)
		return nil, "", false
	}
	return d, chatKey, true
}

// handleDecisionGet serves GET /api/v1/decisions/{rowId}.
func (s *Server) handleDecisionGet(w http.ResponseWriter, r *http.Request, rowID string) {
	user := decisionCaller(w, r)
	if user == nil {
		return
	}
	d, _, ok := s.loadAuthorizedDecision(w, r.Context(), user, rowID, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"decision": s.decisionViewFor(r.Context(), d)})
}

// handleDecisionAnswer serves POST /api/v1/decisions/{rowId}/answer (design
// 4.10 steps 1 to 6).
func (s *Server) handleDecisionAnswer(w http.ResponseWriter, r *http.Request, rowID string) {
	ctx := r.Context()
	user := decisionCaller(w, r)
	if user == nil {
		return
	}
	// Steps 1 and 2: authorize on the row and its conversation before reading the body.
	d, chatKey, ok := s.loadAuthorizedDecision(w, ctx, user, rowID, true)
	if !ok {
		return
	}
	var req DecisionAnswerRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	req.ChoiceID = strings.TrimSpace(req.ChoiceID)
	if req.ChoiceID == "" {
		ValidationError(w, "choice_id is required", map[string]interface{}{"field": "choice_id"})
		return
	}
	if messages.IsReservedChoiceID(req.ChoiceID) && req.ChoiceID != messages.ChoiceIDOther {
		ValidationError(w, fmt.Sprintf("choice %q is reserved", req.ChoiceID), map[string]interface{}{"field": "choice_id"})
		return
	}
	if len(req.IdempotencyKey) > store.MaxDecisionIdempotencyKeyLen {
		ValidationError(w, fmt.Sprintf("idempotency_key is at most %d bytes", store.MaxDecisionIdempotencyKeyLen),
			map[string]interface{}{"field": "idempotency_key"})
		return
	}
	surface, ok := normalizeAnswerSurface(req.Surface)
	if !ok {
		ValidationError(w, fmt.Sprintf("surface %q is not supported; expected %q, %q, or %q", req.Surface, store.DecisionSurfaceNative, store.DecisionSurfaceDecisionsPage, store.DecisionSurfaceInbox),
			map[string]interface{}{"field": "surface"})
		return
	}
	// A row of a prompt with two or more decisions is answered only with
	// the rest of its set (design choices v5, 4.3).
	if rows, err := s.store.GetDecisionsByMessageIDs(ctx, []string{d.MessageID}); err != nil {
		writeErrorFromErr(w, err, "")
		return
	} else if ds := rows[d.MessageID]; len(ds) >= 2 {
		s.writeBatchRequired(w, ctx, user, d.MessageID, ds)
		return
	}
	// Step 4: the choice is checked against the stored row; the label is
	// never taken from the client. "$other" is allowed explicitly iff the
	// decision enabled allow_other (design-8146 §4.3).
	var choice messages.Choice
	if req.ChoiceID == messages.ChoiceIDOther {
		if d.Other == nil {
			ValidationError(w, fmt.Sprintf("choice %q is not a choice of decision %s", req.ChoiceID, d.Key),
				map[string]interface{}{"field": "choice_id", "code": ErrCodeInvalidChoice})
			return
		}
		choice = messages.Choice{
			ID:          messages.ChoiceIDOther,
			Label:       d.Other.Label,
			Description: d.Other.Description,
		}
	} else {
		var ok bool
		choice, ok = d.Choice(req.ChoiceID)
		if !ok {
			ValidationError(w, fmt.Sprintf("choice %q is not a choice of decision %s", req.ChoiceID, d.Key),
				map[string]interface{}{"field": "choice_id", "code": ErrCodeInvalidChoice})
			return
		}
	}
	otherText, verr := messages.NormalizeOtherText(choice.ID, req.OtherText)
	if verr != nil {
		ValidationError(w, verr.Message, map[string]interface{}{
			"field": verr.Field,
			"code":  verr.Code,
		})
		return
	}
	comment, verr := messages.NormalizeDecisionComment(req.Comment)
	if verr != nil {
		ValidationError(w, verr.Message, map[string]interface{}{
			"field": verr.Field,
			"code":  verr.Code,
		})
		return
	}

	// Rule proposal decision cards (ptone/scion#10465) delegate directly to
	// the atomic rule-proposal approve/reject handlers, adapting their
	// responses to the standard DecisionAnswerResponse / 409 details.decision
	// contract (ptone/scion#11608).
	if rpProjectID, ok := isRuleProposalChatKey(chatKey); ok {
		res, lerr := s.store.ListRuleProposals(ctx, store.RuleProposalFilter{
			ProjectID:   rpProjectID,
			DecisionRef: d.ID,
		}, store.ListOptions{Limit: 1, SkipTotalCount: true})
		if lerr != nil {
			writeErrorFromErr(w, lerr, "")
			return
		}
		if len(res.Items) == 0 {
			NotFound(w, "Rule proposal")
			return
		}
		prop := &res.Items[0]
		rec := newBufferedResponseWriter()
		switch choice.ID {
		case ruleProposalChoiceApprove:
			s.approveRuleProposalCore(rec, r, rpProjectID, prop.ID, ApproveRuleProposalRequest{
				ContentDigest: prop.ContentDigest,
				BaseRevision:  prop.BaseRevision,
			})
		case ruleProposalChoiceReject:
			s.rejectRuleProposalCore(rec, r, rpProjectID, prop.ID, comment)
		default:
			ValidationError(w, fmt.Sprintf("unsupported rule proposal choice %q", choice.ID), nil)
			return
		}
		s.writeRuleProposalDecisionAnswerResponse(w, ctx, d, rec)
		return
	}

	// Step 3a: a true replay. The answer recorded under this idempotency
	// key, if it is this user's answer with this choice and other_text, is
	// answered again (200, replayed) before any state check, so a retry
	// after the version was replaced or answered still gets its answer.
	// The key used for any other answer is a conflict. A key with no
	// recorded answer is a fresh answer and gets every check below.
	if req.IdempotencyKey != "" {
		if prior := answerWithIdempotencyKey(d, req.IdempotencyKey); prior != nil {
			if prior.ChoiceID != choice.ID || prior.OtherText != otherText || prior.Comment != comment || prior.AnsweredByUserID != user.ID() {
				s.writeDecisionAnswered(w, ctx, d)
				return
			}
			writeJSON(w, http.StatusOK, DecisionAnswerResponse{
				Decision: s.decisionViewFor(ctx, d), ResponseMessageID: prior.ResponseMessageID, Replayed: true,
			})
			return
		}
	}

	// Step 3b: state, for every answer that is not a replay.
	outcome := store.DecisionOutcomeAnswer
	var overridden *store.DecisionAnswer
	if store.DecisionStatusTerminal(d.Status) {
		switch d.Status {
		case store.DecisionStatusReplaced:
			s.writeDecisionReplaced(w, ctx, d)
		case store.DecisionStatusDismissed:
			s.writeDecisionDismissed(w, ctx, d)
		default:
			s.writeDecisionWithdrawn(w, ctx, d)
		}
		return
	}
	if eff := d.EffectiveAnswer(); eff != nil {
		if eff.Provenance == store.DecisionProvenanceDirect {
			s.writeDecisionAnswered(w, ctx, d)
			return
		}
		// An interpreted answer: only the user the agent recorded as
		// the answerer may confirm or override it (Q2).
		if eff.AnsweredByUserID == "" || eff.AnsweredByUserID != user.ID() {
			s.writeNotRecordedAnswerer(w, ctx, d)
			return
		}
		outcome = store.DecisionOutcomeConfirm
		if eff.ChoiceID != choice.ID || eff.OtherText != otherText {
			outcome = store.DecisionOutcomeOverride
			overridden = eff
		}
	}

	// Per-user answer rate limit: the chat send limiter (design 5 item 7).
	if !s.allowChatSend(w, user.ID(), chatSenderHuman) {
		return
	}

	// The decision-response is a message from the user to the asking agent (or
	// to a supervising ancestor if the asking agent was soft-deleted): it gets
	// the messaging check of a chat send to an agent (sendAgentRouted), before
	// anything is recorded. Nothing is delivered to a gone asker with no
	// deliverable supervisor or for a comment-free confirm, so those need none;
	// confirming with a comment delivers the comment to the recipient
	// (ptone/scion#9834, D4).
	needsDelivery := outcome != store.DecisionOutcomeConfirm || comment != ""
	target, ok := s.resolveDecisionDeliveryTarget(w, ctx, user, d.AskerAgentID, needsDelivery)
	if !ok {
		return
	}
	willDeliver := target.Agent != nil && needsDelivery
	if willDeliver && !target.RoutedToSupervisor {
		if allowed, reason, _ := s.authorizeAgentMessage(ctx, user, target.Agent, false); !allowed {
			details := map[string]interface{}{
				"reason":        mapReasonToCode(reason),
				"senderMode":    "user",
				"recipientMode": target.Agent.MessageMode,
			}
			if outcome == store.DecisionOutcomeConfirm && comment != "" {
				details["commentOnly"] = true
			}
			writeError(w, http.StatusForbidden, ErrCodeMessageDenied, "Message delivery denied", details)
			return
		}
	}
	responseMsg := s.decisionResponseStoreMessage(ctx, user, d, chatKey, choice, otherText, comment, target, willDeliver)

	// Step 5: record the answer and store the response, in one transaction.
	answer, replayed, err := s.store.RecordAnswer(ctx, &store.RecordAnswerInput{
		DecisionRowID:    d.ID,
		ChoiceID:         choice.ID,
		OtherText:        otherText,
		Comment:          comment,
		AnsweredByUserID: user.ID(),
		AnsweredByName:   user.DisplayName(),
		AnsweredByEmail:  user.Email(),
		Provenance:       store.DecisionProvenanceDirect,
		Outcome:          outcome,
		Surface:          surface,
		ResponseMessage:  responseMsg,
		IdempotencyKey:   req.IdempotencyKey,
	})
	switch {
	case err == nil:
	case errors.Is(err, store.ErrDecisionReplaced), errors.Is(err, store.ErrDecisionWithdrawn):
		if cur, gerr := s.store.GetDecision(ctx, d.ID); gerr == nil {
			d = cur
		}
		if d.Status == store.DecisionStatusWithdrawn || (errors.Is(err, store.ErrDecisionWithdrawn) && d.Status != store.DecisionStatusReplaced) {
			s.writeDecisionWithdrawn(w, ctx, d)
			return
		}
		s.writeDecisionReplaced(w, ctx, d)
		return
	case errors.Is(err, store.ErrDecisionDismissed):
		if cur, gerr := s.store.GetDecision(ctx, d.ID); gerr == nil {
			d = cur
		}
		s.writeDecisionDismissed(w, ctx, d)
		return
	case errors.Is(err, store.ErrNotRecordedAnswerer):
		// An interpreted answer recorded after the state check above.
		if cur, gerr := s.store.GetDecision(ctx, d.ID); gerr == nil {
			d = cur
		}
		s.writeNotRecordedAnswerer(w, ctx, d)
		return
	case errors.Is(err, store.ErrDecisionAnswerConflict), errors.Is(err, store.ErrDecisionOutcomeMismatch):
		// The loser of a race, an idempotency key reused for another
		// answer, or an interpreted answer recorded after the state check
		// above (the outcome no longer fits): the current state wins.
		if cur, gerr := s.store.GetDecision(ctx, d.ID); gerr == nil {
			d = cur
		}
		s.writeDecisionAnswered(w, ctx, d)
		return
	case errors.Is(err, store.ErrInvalidInput):
		ValidationError(w, err.Error(), nil)
		return
	default:
		writeErrorFromErr(w, err, "")
		return
	}

	cur, gerr := s.store.GetDecision(ctx, d.ID)
	if gerr != nil {
		writeErrorFromErr(w, gerr, "")
		return
	}
	view := s.decisionViewFor(ctx, cur)
	if replayed {
		writeJSON(w, http.StatusOK, DecisionAnswerResponse{Decision: view, ResponseMessageID: answer.ResponseMessageID, Replayed: true})
		return
	}

	// Step 6: publish the stored response, deliver it to the asker (a
	// comment-free confirmation is not delivered: the agent already acted on
	// that answer; a confirmation with a comment is delivered), and tell every
	// open card.
	s.publishDecisionResponse(ctx, responseMsg, cur, answer)
	if willDeliver {
		var routeCtx *decisionRouteContext
		if target.RoutedToSupervisor {
			routeCtx = &decisionRouteContext{
				OriginalAskerID:   d.AskerAgentID,
				OriginalAskerName: d.AskerAgentName,
				IsDM:              strings.HasPrefix(chatKey, "dm:"),
			}
		}
		s.deliverDecisionResponse(ctx, target.Agent, responseMsg, answer, overridden, routeCtx)
	}
	s.publishDecisionUpdatedAt(ctx, d.ProjectID, d.MessageID, chatKey, view)
	writeJSON(w, http.StatusOK, DecisionAnswerResponse{Decision: view, ResponseMessageID: answer.ResponseMessageID})
}

// answerWithIdempotencyKey returns d's non-dismiss answer recorded under key, or nil.
func answerWithIdempotencyKey(d *store.Decision, key string) *store.DecisionAnswer {
	for _, a := range d.Answers {
		if a.Outcome == store.DecisionOutcomeDismiss {
			continue
		}
		if a.IdempotencyKey == key {
			return a
		}
	}
	return nil
}

// writeNotRecordedAnswerer answers 403: only the user an interpreted answer
// records may confirm or change it.
func (s *Server) writeNotRecordedAnswerer(w http.ResponseWriter, ctx context.Context, d *store.Decision) {
	writeError(w, http.StatusForbidden, ErrCodeNotRecordedAnswerer,
		"only the user recorded as the answerer can confirm or change this answer",
		map[string]interface{}{"decision": s.decisionViewFor(ctx, d)})
}

// writeDecisionReplaced answers 409 replaced with the decision and the
// newer version's view.
func (s *Server) writeDecisionReplaced(w http.ResponseWriter, ctx context.Context, d *store.Decision) {
	details := map[string]interface{}{"decision": s.decisionViewFor(ctx, d)}
	if d.ReplacedByID != "" {
		if newer, err := s.store.GetDecision(ctx, d.ReplacedByID); err == nil {
			details["replacedBy"] = s.decisionViewFor(ctx, newer)
		}
	}
	writeError(w, http.StatusConflict, ErrCodeDecisionReplaced,
		fmt.Sprintf("decision %s v%d was replaced by a newer version", d.Key, d.Version), details)
}

// writeDecisionWithdrawn answers 409 withdrawn with the decision view.
func (s *Server) writeDecisionWithdrawn(w http.ResponseWriter, ctx context.Context, d *store.Decision) {
	writeError(w, http.StatusConflict, ErrCodeDecisionWithdrawn,
		fmt.Sprintf("decision %s v%d was withdrawn", d.Key, d.Version),
		map[string]interface{}{"decision": s.decisionViewFor(ctx, d)})
}

// writeDecisionDismissed answers 409 dismissed with the decision view.
func (s *Server) writeDecisionDismissed(w http.ResponseWriter, ctx context.Context, d *store.Decision) {
	writeError(w, http.StatusConflict, ErrCodeDecisionDismissed,
		fmt.Sprintf("decision %s v%d was dismissed", d.Key, d.Version),
		map[string]interface{}{"decision": s.decisionViewFor(ctx, d)})
}

// writeDecisionAnswered answers 409 already_answered with the effective
// answer.
func (s *Server) writeDecisionAnswered(w http.ResponseWriter, ctx context.Context, d *store.Decision) {
	writeError(w, http.StatusConflict, ErrCodeDecisionAnswered,
		fmt.Sprintf("decision %s v%d is already answered", d.Key, d.Version),
		map[string]interface{}{"decision": s.decisionViewFor(ctx, d)})
}

// canAutoWakeDecisionAsker reports whether a decision-response to asker should
// wake it in the background rather than marking the response unreachable.
func (s *Server) canAutoWakeDecisionAsker(ctx context.Context, asker *store.Agent) bool {
	return s.canAutoWakeActionAsker(ctx, asker)
}

// decisionResponseStoreMessage builds the decision-response row stored with the
// answer: sender the answering user, recipient the resolved delivery target
// (the asking agent, or its supervising ancestor if the asker was soft-deleted),
// in the prompt's conversation. A deleted asker with no deliverable supervisor
// (target.Agent == nil) gets the row born failed; a comment-free confirmation
// (!willDeliver) with a live asker gets not_applicable (even if unreachable,
// ptone/scion#10525); an answer meant for delivery to an unreachable target
// that will not auto-wake or queue gets failed.
func (s *Server) decisionResponseStoreMessage(ctx context.Context, user UserIdentity, d *store.Decision, chatKey string, choice messages.Choice, otherText, comment string, target decisionDeliveryTarget, willDeliver bool) *store.Message {
	body := decisionResponseLine(userDisplay(user), d.Key, choice.Label, d.Question)
	if choice.ID == messages.ChoiceIDOther {
		body = decisionOtherResponseLine(userDisplay(user), d.Key, choice.Label, otherText, d.Question)
	}
	body += decisionCommentStoredSuffix(comment)
	m := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      d.ProjectID,
		Sender:         userSenderAddress(user),
		SenderID:       user.ID(),
		RecipientID:    d.AskerAgentID,
		Msg:            body,
		Type:           messages.TypeDecisionResponse,
		AgentID:        d.AskerAgentID,
		Channel:        "web",
		ConversationID: d.ConversationID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}
	if target.Agent == nil {
		m.Recipient = "agent:" + d.AskerAgentName
		reason := agentDeletedNoSupervisorReason
		m.DispatchState = store.MessageDispatchFailed
		m.DispatchFailureReason = &reason
	} else {
		m.Recipient = "agent:" + target.Agent.Slug
		m.RecipientID = target.Agent.ID
		m.AgentID = target.Agent.ID
		if !willDeliver {
			m.DispatchState = store.MessageDispatchNotApplicable
		} else if unreachable, why := s.isAgentUnreachable(target.Agent); unreachable && !s.canAutoWakeDecisionAsker(ctx, target.Agent) && !s.canQueueForSuspendedAgent(ctx, target.Agent) {
			reason := agentUnreachableReason(why)
			m.DispatchState = store.MessageDispatchFailed
			m.DispatchFailureReason = &reason
		}
	}
	return m
}

// userDisplay is how an answering user is named in the conversation.
func userDisplay(user UserIdentity) string {
	if n := strings.TrimSpace(user.DisplayName()); n != "" {
		return n
	}
	if e := user.Email(); e != "" {
		return e
	}
	return user.ID()
}

// decisionCommentStoredSuffix formats the stored chat-copy suffix for an
// optional decision comment, or "" when comment is empty.
func decisionCommentStoredSuffix(comment string) string {
	if comment == "" {
		return ""
	}
	return fmt.Sprintf(" — comment: \"%s\"", messages.EscapeMarkdownPlain(comment))
}

// decisionResponseLine is the stored body of a decision-response (design 4.4):
// `ptone chose "yes" for D234 "Ship the feature now?"`.
func decisionResponseLine(who, key, label, question string) string {
	return fmt.Sprintf("%s chose %q for %s %q", who, label, key, truncateRunes(plainLine(question), decisionResponseQuestionMax))
}

// decisionOtherResponseLine is the stored fallback body of a free-form Other
// decision-response (design-8146 §4.5):
// `Alice answered "europe-west4 canary" (Another region) for region "Which region for the canary?"`,
// with EscapeMarkdownPlain (which includes NeutralizeMentions) applied to the
// typed text so @mentions, Markdown, and HTML stay literal.
func decisionOtherResponseLine(who, key, label, otherText, question string) string {
	return fmt.Sprintf("%s answered \"%s\" (%s) for %s %q",
		who,
		messages.EscapeMarkdownPlain(otherText),
		messages.EscapeMarkdownPlain(label),
		key,
		truncateRunes(plainLine(question), decisionResponseQuestionMax))
}

// decisionDMFollowUpNote returns the trailing note appended to a
// supervisor-routed decision-response whose original prompt was in a DM
// (where the supervisor is not a conversation participant).
func decisionDMFollowUpNote(who string) string {
	return fmt.Sprintf("(originally asked in a DM with %s; reply to %s directly if follow-up is needed)", who, who)
}

// decisionResponseAgentLine is the hub-formatted line delivered to the asking
// agent (or supervising ancestor when routeCtx != nil; design 4.4; Other
// free-form text per design-8146 §4.5): the question is the agent's own text,
// truncated.
func decisionResponseAgentLine(a *store.DecisionAnswer, overridden *store.DecisionAnswer, routeCtx *decisionRouteContext) string {
	who := a.AnsweredByEmail
	if who == "" {
		who = a.AnsweredByName
	}
	otherPart := ""
	if a.ChoiceID == messages.ChoiceIDOther && a.OtherText != "" {
		otherPart = " text=" + strconv.Quote(a.OtherText)
	}
	choiceNote := "choice " + a.ChoiceID
	if a.Outcome == store.DecisionOutcomeConfirm {
		choiceNote += ", confirmed"
	}
	prefix := "[decision-response] "
	if routeCtx != nil && routeCtx.OriginalAskerName != "" {
		prefix = fmt.Sprintf("[decision-response] (for deleted child agent %q) ", routeCtx.OriginalAskerName)
	}
	line := fmt.Sprintf("%s%s v%d (%q) answer=%s (%s)%s by %s",
		prefix, a.Key, a.Version, truncateRunes(plainLine(a.QuestionText), decisionResponseQuestionMax), a.ChoiceLabel, choiceNote, otherPart, who)
	if overridden != nil {
		line += ", overriding interpreted answer " + overridden.ChoiceLabel
		if overridden.ChoiceID == messages.ChoiceIDOther && overridden.OtherText != "" {
			line += " text=" + strconv.Quote(overridden.OtherText)
		}
	}
	if a.Comment != "" {
		line += "\ncomment=" + strconv.Quote(a.Comment)
	}
	if routeCtx != nil && routeCtx.IsDM {
		line += "\n" + decisionDMFollowUpNote(who)
	}
	return line
}

// plainLine collapses whitespace so a multi-line question fits one line.
func plainLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// truncateRunes cuts s to at most n runes, marking a cut with an ellipsis.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// publishDecisionResponse emits the chat events of the stored response,
// carrying its DecisionResponseView.
func (s *Server) publishDecisionResponse(ctx context.Context, m *store.Message, d *store.Decision, a *store.DecisionAnswer) {
	view := decisionResponseViewOf(a, d)
	pubCtx := context.WithoutCancel(ctx)
	opt := withDecisionEvent(&decisionEventPayload{Response: &view})
	chatKey := d.ChatKey
	if chatKey == "" {
		chatKey, _ = s.chatKeyForConversationID(pubCtx, m.ConversationID)
	}
	s.touchConversationActivity(pubCtx, chatKey, m.ID)
	if strings.HasPrefix(m.Sender, "user:") {
		s.autoAdvanceSenderReadState(pubCtx, m.SenderID, chatKey, m.ID)
	}
	s.events.PublishUserMessage(pubCtx, m, nil, nil, opt)
	if !strings.HasPrefix(chatKey, "dm:") {
		s.fanOutThreadMessageToMembersAsync(pubCtx, m, nil, nil, opt)
	}
}

// dispatchDecisionResponse delivers a persisted decision-response to asker via
// the shared message-action response dispatcher.
func (s *Server) dispatchDecisionResponse(ctx context.Context, asker *store.Agent, m *store.Message, text string, sm *messages.StructuredMessage, populateMeta func(map[string]string), label string) (bool, error) {
	return s.dispatchActionResponse(ctx, actionResponse{
		Asker:        asker,
		Message:      m,
		Text:         text,
		Structured:   sm,
		PopulateMeta: populateMeta,
		LogPrefix:    "decisions",
		Label:        label,
	})
}

// deliverDecisionResponse dispatches the stored response to the delivery
// target (asking agent or supervising ancestor) with the hub-formatted line
// and the hub-set decision metadata. A stopped or deleted target leaves the
// row failed (undeliverable semantics); the answer stands either way.
func (s *Server) deliverDecisionResponse(ctx context.Context, target *store.Agent, m *store.Message, a *store.DecisionAnswer, overridden *store.DecisionAnswer, routeCtx *decisionRouteContext) {
	if target == nil || m.DispatchState != store.MessageDispatchDispatched {
		return
	}
	if s.GetDispatcher() == nil {
		return
	}
	line := decisionResponseAgentLine(a, overridden, routeCtx)
	sm := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      m.CreatedAt.UTC().Format(time.RFC3339),
		Sender:         m.Sender,
		SenderID:       m.SenderID,
		Recipient:      m.Recipient,
		RecipientID:    m.RecipientID,
		Msg:            line,
		Type:           messages.TypeDecisionResponse,
		Channel:        m.Channel,
		ConversationID: m.ConversationID,
	}
	_, _ = s.dispatchDecisionResponse(ctx, target, m, line, sm, func(meta map[string]string) {
		meta[messages.MetadataDecisionKey] = a.Key
		meta[messages.MetadataDecisionVersion] = strconv.Itoa(a.Version)
		meta[messages.MetadataChoiceID] = a.ChoiceID
		meta[messages.MetadataDecisionProvenance] = a.Provenance
		if a.ChoiceID == messages.ChoiceIDOther && a.OtherText != "" {
			meta[messages.MetadataDecisionOtherText] = a.OtherText
		}
		if a.Comment != "" {
			meta[messages.MetadataDecisionComment] = a.Comment
		}
		if routeCtx != nil {
			if routeCtx.OriginalAskerID != "" {
				meta[messages.MetadataDecisionOriginalAskerID] = routeCtx.OriginalAskerID
			}
			if routeCtx.OriginalAskerName != "" {
				meta[messages.MetadataDecisionOriginalAskerName] = routeCtx.OriginalAskerName
			}
		}
	}, "decision-response")
}

// publishDecisionUpdated tells every open card of the decision about its new
// state: on project.<id>.chat.decision.updated for a thread, and on
// user.<id>.chat.decision.updated for each user of a DM, so a DM's decisions reach
// only its participants.
func (s *Server) publishDecisionUpdated(ctx context.Context, prompt *store.Message, view DecisionView) {
	if prompt == nil {
		return
	}
	chatKey, _ := s.chatKeyForConversationID(ctx, prompt.ConversationID)
	s.publishDecisionUpdatedAt(ctx, prompt.ProjectID, prompt.ID, chatKey, view)
}

// publishDecisionUpdatedAt publishes chat.decision.updated using the decision's
// stored project_id, message_id, and chat_key so SSE updates continue to work
// after chat retention purges the prompt message.
func (s *Server) publishDecisionUpdatedAt(ctx context.Context, projectID, messageID, threadID string, view DecisionView) {
	namedUserID := ""
	if view.Decision != nil {
		namedUserID = view.Decision.AnsweredByUserID
	}
	defer s.enqueueDecisionBellEvent(projectID, threadID, namedUserID)

	s.publishDecisionUpdatedEventAt(projectID, messageID, threadID, view)
}

// publishDecisionUpdatedEventAt publishes chat.decision.updated on the row's
// conversation subject without enqueuing a bell recompute, for callers (such as
// multi-row withdrawal) that batch bell recomputes once per call.
func (s *Server) publishDecisionUpdatedEventAt(projectID, messageID, threadID string, view DecisionView) {
	s.publishActionUpdated(msgaction.DecisionKindSpec.Name, projectID, messageID, threadID, view)
}

// writeRuleProposalDecisionAnswerResponse adapts approveRuleProposalCore and
// rejectRuleProposalCore outputs to the POST /api/v1/decisions/{rowId}/answer
// contract: 200 carries DecisionAnswerResponse with the closed DecisionView,
// and 409 proposal_not_pending/proposal_stale/proposal_expired carries
// details.decision with the same DecisionView. All other statuses (including
// 403 verb-permission denials and 400 validation errors) pass through verbatim.
func (s *Server) writeRuleProposalDecisionAnswerResponse(w http.ResponseWriter, ctx context.Context, orig *store.Decision, rec *bufferedResponseWriter) {
	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}
	currentDecisionView := func() DecisionView {
		if cur, err := s.store.GetDecision(ctx, orig.ID); err == nil && cur != nil {
			return s.decisionViewFor(ctx, cur)
		}
		return s.decisionViewFor(ctx, orig)
	}
	if status == http.StatusOK {
		writeJSON(w, http.StatusOK, DecisionAnswerResponse{
			Decision: currentDecisionView(),
		})
		return
	}
	if status == http.StatusConflict {
		var errResp ErrorResponse
		if err := json.Unmarshal(rec.body.Bytes(), &errResp); err == nil {
			switch errResp.Error.Code {
			case ErrCodeProposalNotPending, ErrCodeProposalStale, ErrCodeProposalExpired:
				details := make(map[string]interface{}, len(errResp.Error.Details)+1)
				for k, v := range errResp.Error.Details {
					details[k] = v
				}
				details["decision"] = currentDecisionView()
				writeError(w, http.StatusConflict, errResp.Error.Code, errResp.Error.Message, details)
				return
			}
		}
	}
	for k, vals := range rec.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(rec.body.Bytes())
}
