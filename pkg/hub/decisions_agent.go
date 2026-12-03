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
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/msgaction"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Error codes of the agent decision endpoints (design choices v4/v5; plan phase 2, 5.1).
const (
	ErrCodeAgentsOnly              = "agents_only"
	ErrCodeDecisionNotFound        = "decision_not_found"
	ErrCodeSourceWrongConversation = "source_wrong_conversation"
	ErrCodeSourceNotUser           = "source_not_user"
	ErrCodeSourceBeforePrompt      = "source_before_prompt"
	ErrCodeSourceAuthorNotAllowed  = "source_author_not_allowed"
	ErrCodeInvalidChoice           = "invalid_choice"
	ErrCodeWithdrawFailed          = "withdraw_failed"
)

const (
	agentDecisionsExactPath   = "/api/v1/agent/decisions"
	agentDecisionsRoutePrefix = "/api/v1/agent/decisions/"
)

// AgentDecisionListItem is one decision version in GET /api/v1/agent/decisions.
type AgentDecisionListItem struct {
	RowID           string                `json:"rowId"`
	Key             string                `json:"key"`
	Ref             string                `json:"ref"`
	Version         int                   `json:"version"`
	Status          string                `json:"status"`
	Question        string                `json:"question"`
	Choices         []messages.Choice     `json:"choices"`
	DefaultChoiceID string                `json:"defaultChoiceId,omitempty"`
	Other           *messages.OtherOption `json:"other,omitempty"`
	ConversationID  string                `json:"conversationId"`
	PromptMessageID string                `json:"promptMessageId"`
	CreatedAt       time.Time             `json:"createdAt"`
	DecidedAt       *time.Time            `json:"decidedAt,omitempty"`
	Withdrawn       *DecisionWithdrawn    `json:"withdrawn,omitempty"`
	Dismissed       *DecisionDismissed    `json:"dismissed,omitempty"`
	Answer          *AnswerView           `json:"answer,omitempty"`
}

// AgentDecisionListResponse is the 200 envelope of GET /api/v1/agent/decisions.
// Query echoes the trimmed q filter when one was applied so the CLI can reject
// older hubs that silently ignore unknown query parameters.
type AgentDecisionListResponse struct {
	Items      []AgentDecisionListItem `json:"items"`
	NextCursor string                  `json:"nextCursor,omitempty"`
	Query      string                  `json:"query,omitempty"`
}

// AgentDecisionVersionView is one version in GET /api/v1/agent/decisions/{key}.
// Answers contains every recorded answer row on this version (interpreted and
// direct), oldest first.
type AgentDecisionVersionView struct {
	RowID           string                `json:"rowId"`
	Key             string                `json:"key"`
	Ref             string                `json:"ref"`
	Version         int                   `json:"version"`
	Status          string                `json:"status"`
	Question        string                `json:"question"`
	ConversationID  string                `json:"conversationId"`
	PromptMessageID string                `json:"promptMessageId"`
	Choices         []messages.Choice     `json:"choices"`
	DefaultChoiceID string                `json:"defaultChoiceId,omitempty"`
	Other           *messages.OtherOption `json:"other,omitempty"`
	ReplacedBy      *DecisionReplacedBy   `json:"replacedBy,omitempty"`
	Withdrawn       *DecisionWithdrawn    `json:"withdrawn,omitempty"`
	Dismissed       *DecisionDismissed    `json:"dismissed,omitempty"`
	CreatedAt       time.Time             `json:"createdAt"`
	DecidedAt       *time.Time            `json:"decidedAt,omitempty"`
	Answers         []AnswerView          `json:"answers"`
}

// AgentDecisionShowResponse is the 200 envelope of GET /api/v1/agent/decisions/{key}.
type AgentDecisionShowResponse struct {
	Key      string                     `json:"key"`
	Ref      string                     `json:"ref"`
	Versions []AgentDecisionVersionView `json:"versions"`
}

// InterpretedAnswerInput is one key=choice_id pair in POST /api/v1/agent/decisions/interpreted.
type InterpretedAnswerInput struct {
	Key       string `json:"key"`
	ChoiceID  string `json:"choice_id"`
	OtherText string `json:"other_text,omitempty"`
}

// RecordInterpretedRequest is the body of POST /api/v1/agent/decisions/interpreted.
type RecordInterpretedRequest struct {
	SourceMessageID string                   `json:"source_message_id"`
	IdempotencyKey  string                   `json:"idempotency_key,omitempty"`
	Answers         []InterpretedAnswerInput `json:"answers"`
}

// RecordInterpretedResponse is the 200 response of POST /api/v1/agent/decisions/interpreted.
type RecordInterpretedResponse struct {
	ResponseMessageID string         `json:"response_message_id"`
	BatchID           string         `json:"batch_id,omitempty"`
	Decisions         []DecisionView `json:"decisions"`
	Replayed          bool           `json:"replayed,omitempty"`
}

// WithdrawDecisionsRequest is the body of POST /api/v1/agent/decisions/withdraw.
type WithdrawDecisionsRequest struct {
	Keys     []string `json:"keys"`
	WholeSet bool     `json:"wholeSet,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// WithdrawDecisionsResponse is the 200 response of POST /api/v1/agent/decisions/withdraw.
type WithdrawDecisionsResponse struct {
	Withdrawn        []DecisionView `json:"withdrawn"`
	AlreadyWithdrawn []DecisionView `json:"alreadyWithdrawn"`
}

// handleAgentDecisionRoutes serves the agent decision endpoints, 404 while
// web.decisions is off:
//
//	GET  /api/v1/agent/decisions              list caller agent's decisions
//	GET  /api/v1/agent/decisions/{key}        show all versions of {key}
//	POST /api/v1/agent/decisions/interpreted  record interpreted answers
//	POST /api/v1/agent/decisions/withdraw     withdraw open decisions
func (s *Server) handleAgentDecisionRoutes(w http.ResponseWriter, r *http.Request) {
	s.requireExperiment(experiments.Decisions, func(w http.ResponseWriter, r *http.Request) {
		agentIdent := agentDecisionCaller(w, r)
		if agentIdent == nil {
			return
		}
		path := r.URL.Path
		if path == agentDecisionsExactPath {
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleAgentDecisionList(w, r, agentIdent)
			return
		}
		rest := strings.TrimPrefix(path, agentDecisionsRoutePrefix)
		seg, extra, hasSlash := strings.Cut(rest, "/")
		if seg == "" || hasSlash || extra != "" {
			NotFound(w, "Decision")
			return
		}
		if seg == "interpreted" && r.Method == http.MethodPost {
			s.handleAgentDecisionInterpreted(w, r, agentIdent)
			return
		}
		if seg == "interpreted" && r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
		if seg == "withdraw" && r.Method == http.MethodPost {
			s.handleAgentDecisionWithdraw(w, r, agentIdent)
			return
		}
		if seg == "withdraw" && r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleAgentDecisionShow(w, r, agentIdent, seg)
	})(w, r)
}

// agentDecisionCaller verifies the request carries an AgentIdentity (never a
// UserIdentity, session, visitor, delegated user credential, or broker).
func agentDecisionCaller(w http.ResponseWriter, r *http.Request) AgentIdentity {
	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if isNilIdentity(agentIdent) || GetUserIdentityFromContext(ctx) != nil {
		writeError(w, http.StatusForbidden, ErrCodeAgentsOnly, "this endpoint is only available to agents", nil)
		return nil
	}
	return agentIdent
}

// handleAgentDecisionList serves GET /api/v1/agent/decisions.
func (s *Server) handleAgentDecisionList(w http.ResponseWriter, r *http.Request, agentIdent AgentIdentity) {
	ctx := r.Context()
	q := r.URL.Query()

	var state store.DecisionListState
	switch s := q.Get("state"); s {
	case "", string(store.DecisionListStatePending):
		state = store.DecisionListStatePending
	case string(store.DecisionListStateDecided):
		state = store.DecisionListStateDecided
	case string(store.DecisionListStateWithdrawn):
		state = store.DecisionListStateWithdrawn
	case string(store.DecisionListStateDismissed):
		state = store.DecisionListStateDismissed
	case string(store.DecisionListStateAll):
		state = store.DecisionListStateAll
	default:
		ValidationError(w, fmt.Sprintf("invalid state %q: must be pending, decided, withdrawn, dismissed, or all", s), nil)
		return
	}

	limit := store.DefaultDecisionListLimit
	if limitRaw := q.Get("limit"); limitRaw != "" {
		n, err := strconv.Atoi(limitRaw)
		if err != nil || n < 1 || n > store.MaxDecisionListLimit {
			ValidationError(w, fmt.Sprintf("limit must be an integer between 1 and %d", store.MaxDecisionListLimit), nil)
			return
		}
		limit = n
	}

	var search string
	searchCtx := ctx
	if rawSearch := strings.TrimSpace(q.Get("q")); rawSearch != "" {
		if n := utf8.RuneCountInString(rawSearch); n < minProjectDecisionsQueryRunes || n > maxProjectDecisionsQueryRunes {
			ValidationError(w, fmt.Sprintf("q must be %d to %d characters", minProjectDecisionsQueryRunes, maxProjectDecisionsQueryRunes),
				map[string]interface{}{"field": "q"})
			return
		}
		search = rawSearch
		var cancel context.CancelFunc
		searchCtx, cancel = context.WithTimeout(ctx, s.chatSearchTimeout())
		defer cancel()
	}

	cursor := q.Get("cursor")
	rows, nextCursor, err := s.store.ListAgentDecisions(searchCtx, agentIdent.ID(), state, search, cursor, limit)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			ValidationError(w, err.Error(), nil)
			return
		}
		if search != "" {
			writeDecisionsError(w, r, searchCtx, err)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	convByPrompt := s.fallbackConversationsForDecisions(searchCtx, rows)
	if search != "" && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
		writeDecisionsError(w, r, searchCtx, searchCtx.Err())
		return
	}
	items := make([]AgentDecisionListItem, len(rows))
	for i, d := range rows {
		convID := d.ConversationID
		if convID == "" {
			convID = convByPrompt[d.MessageID]
		}
		choices := d.Choices
		if choices == nil {
			choices = []messages.Choice{}
		}
		eff := d.EffectiveAnswer()
		ans := answerView(eff)
		if ans != nil {
			ans.PreviousChoiceLabel = previousChoiceLabel(eff, d)
			ans.PreviousOtherText = previousOtherText(eff, d)
		}
		items[i] = AgentDecisionListItem{
			RowID:           d.ID,
			Key:             d.Key,
			Ref:             d.Ref(),
			Version:         d.Version,
			Status:          d.Status,
			Question:        d.Question,
			Choices:         choices,
			DefaultChoiceID: d.DefaultChoiceID,
			Other:           cloneOtherOption(d.Other),
			ConversationID:  convID,
			PromptMessageID: d.MessageID,
			CreatedAt:       d.CreatedAt,
			DecidedAt:       d.DecidedAt,
			Withdrawn:       decisionWithdrawnView(d),
			Dismissed:       decisionDismissedView(d),
			Answer:          ans,
		}
	}

	writeJSON(w, http.StatusOK, AgentDecisionListResponse{
		Items:      items,
		NextCursor: nextCursor,
		Query:      search,
	})
}

// handleAgentDecisionShow serves GET /api/v1/agent/decisions/{key}.
func (s *Server) handleAgentDecisionShow(w http.ResponseWriter, r *http.Request, agentIdent AgentIdentity, key string) {
	ctx := r.Context()
	versions, err := s.store.GetAgentDecisionVersions(ctx, agentIdent.ID(), key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeDecisionNotFound,
				fmt.Sprintf("decision %q was not found", key),
				map[string]interface{}{"key": key})
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	var replacedByIDs []string
	for _, d := range versions {
		if d.ReplacedByID != "" {
			replacedByIDs = append(replacedByIDs, d.ReplacedByID)
		}
	}
	replacedBy := s.decisionRows(ctx, replacedByIDs)
	convByPrompt := s.fallbackConversationsForDecisions(ctx, versions)

	views := make([]AgentDecisionVersionView, len(versions))
	for i, d := range versions {
		convID := d.ConversationID
		if convID == "" {
			convID = convByPrompt[d.MessageID]
		}
		choices := d.Choices
		if choices == nil {
			choices = []messages.Choice{}
		}
		ansViews := make([]AnswerView, 0, len(d.Answers))
		for _, a := range d.Answers {
			if av := answerView(a); av != nil {
				av.PreviousChoiceLabel = previousChoiceLabel(a, d)
				av.PreviousOtherText = previousOtherText(a, d)
				ansViews = append(ansViews, *av)
			}
		}
		var rep *DecisionReplacedBy
		if r := replacedBy[d.ReplacedByID]; r != nil {
			rep = &DecisionReplacedBy{RowID: r.ID, MessageID: r.MessageID, Version: r.Version}
			if d.ReplacedAt != nil {
				rep.At = *d.ReplacedAt
			}
		}
		views[i] = AgentDecisionVersionView{
			RowID:           d.ID,
			Key:             d.Key,
			Ref:             d.Ref(),
			Version:         d.Version,
			Status:          d.Status,
			Question:        d.Question,
			ConversationID:  convID,
			PromptMessageID: d.MessageID,
			Choices:         choices,
			DefaultChoiceID: d.DefaultChoiceID,
			Other:           cloneOtherOption(d.Other),
			ReplacedBy:      rep,
			Withdrawn:       decisionWithdrawnView(d),
			Dismissed:       decisionDismissedView(d),
			CreatedAt:       d.CreatedAt,
			DecidedAt:       d.DecidedAt,
			Answers:         ansViews,
		}
	}

	canonicalKey := versions[0].Key
	writeJSON(w, http.StatusOK, AgentDecisionShowResponse{
		Key:      canonicalKey,
		Ref:      versions[0].Ref(),
		Versions: views,
	})
}

func (s *Server) fallbackConversationsForDecisions(ctx context.Context, ds []*store.Decision) map[string]string {
	var missing []string
	seen := map[string]bool{}
	for _, d := range ds {
		if d.ConversationID == "" && d.MessageID != "" && !seen[d.MessageID] {
			seen[d.MessageID] = true
			missing = append(missing, d.MessageID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	msgs, err := s.store.GetMessagesByIDs(ctx, missing)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(msgs))
	for id, m := range msgs {
		if m == nil {
			continue
		}
		if m.ConversationID != "" {
			out[id] = m.ConversationID
		} else {
			out[id] = m.ThreadID
		}
	}
	return out
}

// decisionSurfaceFromChannel maps a source message's Channel to a store
// DecisionSurface value (plan phase 2, A6).
func decisionSurfaceFromChannel(ch string) string {
	switch strings.ToLower(strings.TrimSpace(ch)) {
	case "", "web", "native":
		return store.DecisionSurfaceNative
	case "gchat", "google_chat", "chat-app":
		return store.DecisionSurfaceGoogleChat
	case "slack":
		return store.DecisionSurfaceSlack
	case "discord":
		return store.DecisionSurfaceDiscord
	case "telegram":
		return store.DecisionSurfaceTelegram
	case "teams":
		return store.DecisionSurfaceTeams
	default:
		return store.DecisionSurfaceOther
	}
}

// handleAgentDecisionInterpreted serves POST /api/v1/agent/decisions/interpreted.
func (s *Server) handleAgentDecisionInterpreted(w http.ResponseWriter, r *http.Request, agentIdent AgentIdentity) {
	ctx := r.Context()
	agentID := agentIdent.ID()

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req RecordInterpretedRequest
	if err := readJSON(r, &req); err != nil {
		ValidationError(w, "invalid JSON body: "+err.Error(), nil)
		return
	}

	// Step 1: shape validation (1..10 pairs, no duplicate key, non-empty IDs).
	req.SourceMessageID = strings.TrimSpace(req.SourceMessageID)
	if req.SourceMessageID == "" {
		ValidationError(w, "source_message_id is required", nil)
		return
	}
	if len(req.IdempotencyKey) > store.MaxDecisionIdempotencyKeyLen {
		ValidationError(w, fmt.Sprintf("idempotency_key is at most %d bytes", store.MaxDecisionIdempotencyKeyLen), nil)
		return
	}
	if len(req.Answers) < 1 || len(req.Answers) > messages.MaxDecisionsPerMessage {
		ValidationError(w, fmt.Sprintf("answers must contain 1 to %d items", messages.MaxDecisionsPerMessage), nil)
		return
	}
	seenNorms := make(map[string]bool, len(req.Answers))
	for i := range req.Answers {
		req.Answers[i].Key = strings.TrimSpace(req.Answers[i].Key)
		req.Answers[i].ChoiceID = strings.TrimSpace(req.Answers[i].ChoiceID)
		if req.Answers[i].Key == "" || req.Answers[i].ChoiceID == "" {
			ValidationError(w, "each answer requires non-empty key and choice_id", nil)
			return
		}
		if messages.IsReservedChoiceID(req.Answers[i].ChoiceID) && req.Answers[i].ChoiceID != messages.ChoiceIDOther {
			ValidationError(w, fmt.Sprintf("choice %q is reserved", req.Answers[i].ChoiceID), map[string]interface{}{"field": "choice_id"})
			return
		}
		otherText, verr := messages.NormalizeOtherText(req.Answers[i].ChoiceID, req.Answers[i].OtherText)
		if verr != nil {
			ValidationError(w, verr.Message, map[string]interface{}{
				"field": verr.Field,
				"code":  verr.Code,
			})
			return
		}
		req.Answers[i].OtherText = otherText
		norm := messages.DecisionKeyNorm(req.Answers[i].Key)
		if seenNorms[norm] {
			ValidationError(w, fmt.Sprintf("duplicate decision key %q in request", req.Answers[i].Key), nil)
			return
		}
		seenNorms[norm] = true
	}

	// Check idempotency before resolving active versions or source state so
	// retries (including after confirm/override or --update repost) return 200
	// replayed and reused keys with altered payloads return 422 without opening
	// a write transaction.
	if req.IdempotencyKey != "" {
		reqPairs := make([]store.InterpretedAnswerPair, len(req.Answers))
		for i, a := range req.Answers {
			reqPairs[i] = store.InterpretedAnswerPair{Key: a.Key, ChoiceID: a.ChoiceID, OtherText: a.OtherText}
		}
		replay, rerr := s.store.FindInterpretedReplay(ctx, agentID, req.IdempotencyKey, req.SourceMessageID, reqPairs)
		switch {
		case errors.Is(rerr, store.ErrIdempotencyMismatch):
			writeError(w, http.StatusUnprocessableEntity, ErrCodeIdempotencyMismatch, rerr.Error(), nil)
			return
		case rerr != nil:
			writeErrorFromErr(w, rerr, "")
			return
		case replay != nil:
			s.writeInterpretedReplay(w, ctx, replay)
			return
		}
	}

	// Step 2: resolve each key to the caller's active version.
	resolved := make([]*store.Decision, 0, len(req.Answers))
	var missingKeys []string
	for _, item := range req.Answers {
		versions, err := s.store.GetAgentDecisionVersions(ctx, agentID, item.Key)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				missingKeys = append(missingKeys, item.Key)
				continue
			}
			writeErrorFromErr(w, err, "")
			return
		}
		var target *store.Decision
		for _, v := range versions {
			if v.Status != store.DecisionStatusReplaced && v.ReplacedByID == "" {
				target = v
			}
		}
		if target == nil {
			// Every version was replaced without an active successor.
			target = versions[len(versions)-1]
		}
		resolved = append(resolved, target)
	}
	if len(missingKeys) > 0 {
		writeError(w, http.StatusNotFound, ErrCodeDecisionNotFound,
			fmt.Sprintf("decision %s was not found", strings.Join(missingKeys, ", ")),
			map[string]interface{}{"keys": missingKeys})
		return
	}
	// O-5 (ptone/scion#10465): agents cannot record interpreted answers for
	// rule-proposal decision cards (would hide the card while leaving the
	// proposal pending).
	for _, d := range resolved {
		ck := d.ChatKey
		if ck == "" && d.MessageID != "" {
			if msg, merr := s.store.GetMessage(ctx, d.MessageID); merr == nil && msg != nil {
				ck = msg.ThreadID
			}
		}
		if _, isRP := isRuleProposalChatKey(ck); isRP {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"agents cannot record interpreted answers for rule-proposal decision cards", nil)
			return
		}
	}

	// Step 3: source message validation (exists, not soft-deleted, & same
	// conversation -> 400 source_wrong_conversation; user sender -> 400
	// source_not_user; strictly after every involved prompt -> 400
	// source_before_prompt).
	sourceMsg, err := s.store.GetMessage(ctx, req.SourceMessageID)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalidInput), sourceMsg == nil && err == nil:
		writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
			"source message was not found in the decision's conversation", nil)
		return
	case err != nil:
		writeErrorFromErr(w, err, "")
		return
	}
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs != nil {
		ext, xerr := wcs.GetMessageExt(ctx, sourceMsg.ID)
		if xerr != nil {
			writeErrorFromErr(w, xerr, "")
			return
		}
		if ext != nil && ext.DeletedAt != nil {
			writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
				"source message was not found in the decision's conversation", nil)
			return
		}
	}

	promptIDs := make([]string, 0, len(resolved))
	seenPrompts := map[string]bool{}
	for _, d := range resolved {
		if !seenPrompts[d.MessageID] {
			seenPrompts[d.MessageID] = true
			promptIDs = append(promptIDs, d.MessageID)
		}
	}
	promptsByID, err := s.store.GetMessagesByIDs(ctx, promptIDs)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	var commonConvID string
	var firstPrompt *store.Message
	for _, d := range resolved {
		prompt := promptsByID[d.MessageID]
		if prompt == nil || prompt.ConversationID == "" {
			writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
				fmt.Sprintf("%s: prompt message has no conversation", d.Key),
				map[string]interface{}{"key": d.Key})
			return
		}
		if firstPrompt == nil {
			firstPrompt = prompt
			commonConvID = prompt.ConversationID
		} else if prompt.ConversationID != commonConvID {
			writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
				fmt.Sprintf("%s: decisions span different conversations", d.Key),
				map[string]interface{}{"key": d.Key})
			return
		}
		if !sameConversation(sourceMsg, commonConvID) {
			writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
				fmt.Sprintf("%s: source message is not in the decision's conversation", d.Key),
				map[string]interface{}{"key": d.Key})
			return
		}
		if d.ConversationID != "" && sourceMsg.ConversationID != "" && d.ConversationID != sourceMsg.ConversationID {
			writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
				fmt.Sprintf("%s: source message is not in the decision's conversation", d.Key),
				map[string]interface{}{"key": d.Key})
			return
		}
	}
	commonChatKey, err := s.chatKeyForConversationID(ctx, commonConvID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if commonChatKey == "" {
		writeError(w, http.StatusBadRequest, ErrCodeSourceWrongConversation,
			fmt.Sprintf("%s: prompt message has no conversation", resolved[0].Key),
			map[string]interface{}{"key": resolved[0].Key})
		return
	}

	if !strings.HasPrefix(sourceMsg.Sender, "user:") || sourceMsg.SenderID == "" || strings.HasPrefix(sourceMsg.Sender, "agent:") {
		writeError(w, http.StatusBadRequest, ErrCodeSourceNotUser,
			"source message must be authored by a user, not an agent", nil)
		return
	}

	for _, d := range resolved {
		prompt := promptsByID[d.MessageID]
		if !sourceMsg.CreatedAt.After(prompt.CreatedAt) {
			writeError(w, http.StatusBadRequest, ErrCodeSourceBeforePrompt,
				fmt.Sprintf("%s: source message was not created after the prompt message", d.Key),
				map[string]interface{}{"key": d.Key})
			return
		}
	}

	// Step 4: source author permission — authorizeChatSend(author, chatKey)
	// and, for a user-addressed DM row, author == addressed user.
	authorIdent, ok := s.loadSourceAuthorIdentity(w, ctx, sourceMsg.SenderID)
	if !ok {
		return
	}
	if strings.HasPrefix(commonChatKey, "dm:") && !isDMParticipant(commonChatKey, authorIdent.ID()) {
		writeError(w, http.StatusForbidden, ErrCodeSourceAuthorNotAllowed,
			"source message author is not the addressed user of this decision", nil)
		return
	}
	if _, serr := s.authorizeChatSend(ctx, authorIdent, commonChatKey); serr != nil {
		if serr.Status >= 500 {
			serr.write(w)
			return
		}
		writeError(w, http.StatusForbidden, ErrCodeSourceAuthorNotAllowed,
			"source message author is not allowed to answer in this conversation", nil)
		return
	}

	callerAgent, err := s.store.GetAgent(ctx, agentID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}
	agentSlug := resolved[0].AskerAgentName
	if callerAgent != nil && callerAgent.Slug != "" {
		agentSlug = callerAgent.Slug
	} else if callerAgent != nil && callerAgent.Name != "" {
		agentSlug = callerAgent.Name
	}
	if agentSlug == "" {
		agentSlug = agentID
	}

	authorName := userDisplay(authorIdent)
	convID := firstPrompt.ConversationID
	if convID == "" {
		convID = resolved[0].ConversationID
	}
	responseMsg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      firstPrompt.ProjectID,
		Sender:         "agent:" + agentSlug,
		SenderID:       agentID,
		Recipient:      userSenderAddress(authorIdent),
		RecipientID:    authorIdent.ID(),
		Type:           messages.TypeDecisionResponse,
		AgentID:        agentID,
		Channel:        "web",
		ThreadID:       commonChatKey,
		ConversationID: convID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}

	pairs := make([]store.InterpretedAnswerPair, len(req.Answers))
	for i, a := range req.Answers {
		pairs[i] = store.InterpretedAnswerPair{
			DecisionRowID: resolved[i].ID,
			Key:           a.Key,
			ChoiceID:      a.ChoiceID,
			OtherText:     a.OtherText,
		}
	}

	// Steps 5-8: atomic transaction (idempotency, row locks, pending + choice
	// validation, canonical ordering, insert response message + answers, mark decided).
	res, err := s.store.RecordInterpretedAnswers(ctx, &store.RecordInterpretedInput{
		InterpretedByAgentID: agentID,
		SourceMessageID:      req.SourceMessageID,
		AnsweredByUserID:     authorIdent.ID(),
		AnsweredByName:       authorIdent.DisplayName(),
		AnsweredByEmail:      authorIdent.Email(),
		Surface:              decisionSurfaceFromChannel(sourceMsg.Channel),
		Answers:              pairs,
		ResponseMessage:      responseMsg,
		FormatMessage: func(items []store.InterpretedFormattedItem) string {
			return formatInterpretedResponseLine(agentSlug, authorName, items)
		},
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		s.writeInterpretedRecordError(w, ctx, err)
		return
	}

	if res.Replayed {
		s.writeInterpretedReplay(w, ctx, res)
		return
	}

	updatedRows := make([]*store.Decision, len(res.Answers))
	rowsByID := make(map[string]*store.Decision, len(res.Answers))
	views := make([]DecisionView, len(res.Answers))
	for i, a := range res.Answers {
		cur, gerr := s.store.GetDecision(ctx, a.DecisionRowID)
		if gerr != nil {
			writeErrorFromErr(w, gerr, "")
			return
		}
		updatedRows[i] = cur
		rowsByID[cur.ID] = cur
		views[i] = s.decisionViewFor(ctx, cur)
	}

	// Publish the single decision-response to web SSE + member fan-out, and
	// decision.updated per row. Never deliver back to the asking agent.
	if len(res.Answers) == 1 {
		s.publishDecisionResponse(ctx, responseMsg, updatedRows[0], res.Answers[0])
	} else {
		setView := decisionResponseSetViewOf(res.Answers, rowsByID)
		s.publishDecisionResponseSet(ctx, responseMsg, &setView)
	}
	for i, v := range views {
		if prompt := promptsByID[updatedRows[i].MessageID]; prompt != nil {
			s.publishDecisionUpdated(ctx, prompt, v)
		} else {
			s.publishDecisionUpdatedAt(ctx, updatedRows[i].ProjectID, updatedRows[i].MessageID, updatedRows[i].ChatKey, v)
		}
	}

	writeJSON(w, http.StatusOK, RecordInterpretedResponse{
		ResponseMessageID: responseMsg.ID,
		BatchID:           res.BatchID,
		Decisions:         views,
	})
}

func (s *Server) writeInterpretedReplay(w http.ResponseWriter, ctx context.Context, res *store.AnswerSetResult) {
	views := make([]DecisionView, len(res.Answers))
	for i, a := range res.Answers {
		cur, err := s.store.GetDecision(ctx, a.DecisionRowID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		views[i] = s.decisionViewFor(ctx, cur)
	}
	writeJSON(w, http.StatusOK, RecordInterpretedResponse{
		ResponseMessageID: res.Answers[0].ResponseMessageID,
		BatchID:           res.BatchID,
		Decisions:         views,
		Replayed:          true,
	})
}

func (s *Server) loadSourceAuthorIdentity(w http.ResponseWriter, ctx context.Context, userID string) (UserIdentity, bool) {
	u, err := s.store.GetUser(ctx, userID)
	switch {
	case errors.Is(err, store.ErrNotFound), u == nil && err == nil:
		writeError(w, http.StatusForbidden, ErrCodeSourceAuthorNotAllowed,
			"source message author is not allowed to answer in this conversation", nil)
		return nil, false
	case err != nil:
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	// Kept inline rather than userAccountActive: empty status is intentionally
	// treated as active here for legacy/partial user records.
	if (u.Status != "" && u.Status != store.UserStatusActive) || (u.ExpiresAt != nil && !u.ExpiresAt.After(time.Now())) {
		writeError(w, http.StatusForbidden, ErrCodeSourceAuthorNotAllowed,
			"source message author is not allowed to answer in this conversation", nil)
		return nil, false
	}
	if u.IsFederated() {
		return s.visitorIdentityFromUser(u), true
	}
	return applyViewAsMemberFromContext(ctx, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, string(ClientTypeWeb))), true
}

func formatInterpretedResponseLine(agentSlug, authorName string, items []store.InterpretedFormattedItem) string {
	if len(items) == 1 {
		it := items[0]
		if it.ChoiceID == messages.ChoiceIDOther && it.OtherText != "" {
			return fmt.Sprintf("%s recorded %s's answer \"%s\" (%s) to %s, interpreted from their reply",
				agentSlug, authorName, messages.EscapeMarkdownPlain(it.OtherText), messages.EscapeMarkdownPlain(it.ChoiceLabel), it.Key)
		}
		return fmt.Sprintf("%s recorded %s's answer %s to %s, interpreted from their reply",
			agentSlug, authorName, plainLine(it.ChoiceLabel), it.Key)
	}
	parts := make([]string, len(items))
	for i, it := range items {
		if it.ChoiceID == messages.ChoiceIDOther && it.OtherText != "" {
			parts[i] = fmt.Sprintf("%s %s \"%s\"", it.Key, messages.EscapeMarkdownPlain(it.ChoiceLabel), messages.EscapeMarkdownPlain(it.OtherText))
		} else {
			parts[i] = it.Key + " " + plainLine(it.ChoiceLabel)
		}
	}
	return fmt.Sprintf("%s recorded %s's answers to %d decisions: %s, interpreted from their reply",
		agentSlug, authorName, len(items), strings.Join(parts, " · "))
}

func (s *Server) writeInterpretedRecordError(w http.ResponseWriter, ctx context.Context, err error) {
	switch {
	case errors.Is(err, store.ErrIdempotencyMismatch):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeIdempotencyMismatch, err.Error(), nil)
		return
	case errors.Is(err, store.ErrInvalidInput):
		ValidationError(w, err.Error(), nil)
		return
	}

	var iaErr *store.InterpretedAnswersError
	if !errors.As(err, &iaErr) || len(iaErr.Failures) == 0 {
		writeErrorFromErr(w, err, "")
		return
	}

	status := http.StatusBadRequest
	code := ErrCodeInvalidChoice
	hasAnswered, hasDismissed, hasReplaced, hasWithdrawn, hasNotFound := false, false, false, false, false
	for _, f := range iaErr.Failures {
		switch f.Reason {
		case store.InterpretedReasonAlreadyAnswered:
			hasAnswered = true
		case store.InterpretedReasonDismissed:
			hasDismissed = true
		case store.InterpretedReasonReplaced:
			hasReplaced = true
		case store.InterpretedReasonWithdrawn:
			hasWithdrawn = true
		case store.InterpretedReasonNotFound:
			hasNotFound = true
		}
	}
	switch {
	case hasAnswered:
		status = http.StatusConflict
		code = ErrCodeDecisionAnswered
	case hasDismissed:
		status = http.StatusConflict
		code = ErrCodeDecisionDismissed
	case hasReplaced:
		status = http.StatusConflict
		code = ErrCodeDecisionReplaced
	case hasWithdrawn:
		status = http.StatusConflict
		code = ErrCodeDecisionWithdrawn
	case hasNotFound:
		status = http.StatusNotFound
		code = ErrCodeDecisionNotFound
	}

	perKey := make([]map[string]interface{}, 0, len(iaErr.Failures))
	msgs := make([]string, 0, len(iaErr.Failures))
	var firstDecision *DecisionView
	var firstReplacedBy *DecisionView

	for _, f := range iaErr.Failures {
		msg := formatInterpretedFailureMessage(f)
		msgs = append(msgs, msg)
		entry := map[string]interface{}{
			"key":     f.Key,
			"code":    f.Reason,
			"message": msg,
		}
		if f.Decision != nil {
			dv := s.decisionViewFor(ctx, f.Decision)
			entry["decision"] = dv
			if firstDecision == nil && (f.Reason == store.InterpretedReasonAlreadyAnswered || f.Reason == store.InterpretedReasonDismissed || f.Reason == store.InterpretedReasonReplaced || f.Reason == store.InterpretedReasonWithdrawn) {
				dvCopy := dv
				firstDecision = &dvCopy
			}
			if f.Reason == store.InterpretedReasonReplaced && f.Decision.ReplacedByID != "" {
				if cur, gerr := s.store.GetDecision(ctx, f.Decision.ReplacedByID); gerr == nil && cur != nil {
					rv := s.decisionViewFor(ctx, cur)
					entry["replacedBy"] = rv
					if firstReplacedBy == nil {
						rvCopy := rv
						firstReplacedBy = &rvCopy
					}
				}
			}
		}
		perKey = append(perKey, entry)
	}

	details := map[string]interface{}{
		"errors": perKey,
	}
	if firstDecision != nil {
		details["decision"] = *firstDecision
	}
	if firstReplacedBy != nil {
		details["replacedBy"] = *firstReplacedBy
	}
	writeError(w, status, code, strings.Join(msgs, "; "), details)
}

func formatInterpretedFailureMessage(f store.InterpretedKeyFailure) string {
	switch f.Reason {
	case store.InterpretedReasonAlreadyAnswered:
		if f.Decision != nil {
			if eff := f.Decision.EffectiveAnswer(); eff != nil {
				who := eff.AnsweredByName
				if who == "" {
					who = eff.AnsweredByEmail
				}
				if who == "" {
					who = "a user"
				}
				ansDisp := decisionKeyStateAnswer(eff)
				if eff.Provenance == store.DecisionProvenanceAgentInterpreted {
					return fmt.Sprintf("%s: already answered (interpreted by you from %s's reply, %s)", f.Key, who, ansDisp)
				}
				switch eff.Outcome {
				case store.DecisionOutcomeConfirm:
					return fmt.Sprintf("%s: already answered (confirmed by %s, %s)", f.Key, who, ansDisp)
				case store.DecisionOutcomeOverride:
					return fmt.Sprintf("%s: already answered (overridden by %s, %s)", f.Key, who, ansDisp)
				default:
					return fmt.Sprintf("%s: already answered (by %s, %s)", f.Key, who, ansDisp)
				}
			}
		}
		return fmt.Sprintf("%s: already answered", f.Key)
	case store.InterpretedReasonDismissed:
		if f.Decision != nil {
			if dsm := f.Decision.Dismissal(); dsm != nil {
				if who := answererDisplayName(dsm); who != "" {
					return fmt.Sprintf("%s: dismissed by %s", f.Key, who)
				}
			}
		}
		return fmt.Sprintf("%s: dismissed", f.Key)
	case store.InterpretedReasonReplaced:
		return fmt.Sprintf("%s: replaced by a newer version", f.Key)
	case store.InterpretedReasonWithdrawn:
		if f.Decision != nil && f.Decision.WithdrawnReason != "" {
			return fmt.Sprintf("%s: decision was withdrawn (%s)", f.Key, plainLine(f.Decision.WithdrawnReason))
		}
		return fmt.Sprintf("%s: decision was withdrawn", f.Key)
	case store.InterpretedReasonInvalidChoice:
		return fmt.Sprintf("%s: choice %q is not a choice of this decision", f.Key, f.ChoiceID)
	case store.InterpretedReasonNotFound:
		return fmt.Sprintf("%s: decision not found", f.Key)
	default:
		return fmt.Sprintf("%s: %s", f.Key, f.Reason)
	}
}

// handleAgentDecisionWithdraw serves POST /api/v1/agent/decisions/withdraw.
func (s *Server) handleAgentDecisionWithdraw(w http.ResponseWriter, r *http.Request, agentIdent AgentIdentity) {
	ctx := r.Context()
	agentID := agentIdent.ID()

	r.Body = http.MaxBytesReader(w, r.Body, msgaction.MaxRequestBodyBytes)
	var req WithdrawDecisionsRequest
	if err := readJSON(r, &req); err != nil {
		ValidationError(w, "invalid JSON body: "+err.Error(), nil)
		return
	}

	parsed := &msgaction.WithdrawRequest{
		Keys:     req.Keys,
		WholeSet: req.WholeSet,
		Reason:   req.Reason,
	}
	if ferr := msgaction.ValidateWithdrawRequest(parsed, msgaction.WithdrawParseOptions{
		MaxKeys:      messages.MaxDecisionsPerMessage,
		NormalizeKey: messages.DecisionKeyNorm,
		KeyLabel:     "decision key",
	}); ferr != nil {
		ValidationError(w, ferr.Message, map[string]interface{}{"field": ferr.Field})
		return
	}

	// O-5 (ptone/scion#10465): agents cannot withdraw rule-proposal decision
	// cards directly via the decisions API (must withdraw the proposal itself).
	for _, key := range parsed.Keys {
		if versions, gerr := s.store.GetAgentDecisionVersions(ctx, agentID, key); gerr == nil {
			for _, v := range versions {
				ck := v.ChatKey
				if ck == "" && v.MessageID != "" {
					if msg, merr := s.store.GetMessage(ctx, v.MessageID); merr == nil && msg != nil {
						ck = msg.ThreadID
					}
				}
				if _, isRP := isRuleProposalChatKey(ck); isRP {
					writeError(w, http.StatusConflict, ErrCodeConflict,
						"rule-proposal decision cards cannot be withdrawn via the decisions API; withdraw the proposal instead", nil)
					return
				}
			}
		}
	}

	res, err := s.store.WithdrawDecisions(ctx, &store.WithdrawDecisionsInput{
		AskerAgentID: agentID,
		Keys:         parsed.Keys,
		WholeSet:     parsed.WholeSet,
		Reason:       parsed.Reason,
	})
	if err != nil {
		s.writeWithdrawDecisionsError(w, ctx, err)
		return
	}

	withdrawnViews := make([]DecisionView, len(res.Withdrawn))
	for i, d := range res.Withdrawn {
		withdrawnViews[i] = s.decisionViewFor(ctx, d)
	}
	alreadyViews := make([]DecisionView, len(res.AlreadyWithdrawn))
	for i, d := range res.AlreadyWithdrawn {
		alreadyViews[i] = s.decisionViewFor(ctx, d)
	}

	// Best-effort SSE update for each newly withdrawn row and coalesced bell
	// recompute once per affected user; no chat message is posted (D4, B4).
	threads := s.publishWithdrawnDecisions(ctx, res.Withdrawn, withdrawnViews)
	s.enqueueDecisionBellWithdraw(threads)

	writeJSON(w, http.StatusOK, WithdrawDecisionsResponse{
		Withdrawn:        withdrawnViews,
		AlreadyWithdrawn: alreadyViews,
	})
}

func (s *Server) publishWithdrawnDecisions(ctx context.Context, rows []*store.Decision, views []DecisionView) []decisionBellTopicKey {
	if len(rows) == 0 {
		return nil
	}
	threads := make([]decisionBellTopicKey, 0, len(rows))
	var promptsByID map[string]string
	for i, d := range rows {
		chatKey := d.ChatKey
		if chatKey == "" {
			var cached bool
			if promptsByID != nil {
				chatKey, cached = promptsByID[d.MessageID]
			}
			if !cached {
				prompt, err := s.store.GetMessage(ctx, d.MessageID)
				if err != nil {
					s.messageLog.Warn("decisions: withdrawn decision's prompt not found for decision.updated", "row_id", d.ID, "message_id", d.MessageID, "error", err)
					continue
				}
				chatKey = prompt.ThreadID
				if promptsByID == nil {
					promptsByID = make(map[string]string)
				}
				promptsByID[d.MessageID] = chatKey
			}
		}
		if chatKey == "" {
			s.messageLog.Warn("decisions: withdrawn decision has no chat_key for decision.updated", "row_id", d.ID, "message_id", d.MessageID)
			continue
		}
		s.publishDecisionUpdatedEventAt(d.ProjectID, d.MessageID, chatKey, views[i])
		threads = append(threads, decisionBellTopicKey{projectID: d.ProjectID, chatKey: chatKey})
	}
	return threads
}

func (s *Server) writeWithdrawDecisionsError(w http.ResponseWriter, ctx context.Context, err error) {
	if errors.Is(err, store.ErrInvalidInput) {
		ValidationError(w, err.Error(), nil)
		return
	}
	var wdErr *store.WithdrawDecisionsError
	if !errors.As(err, &wdErr) || len(wdErr.Failures) == 0 {
		writeErrorFromErr(w, err, "")
		return
	}

	failures := make([]map[string]interface{}, 0, len(wdErr.Failures))
	msgs := make([]string, 0, len(wdErr.Failures))
	for _, f := range wdErr.Failures {
		msg := formatWithdrawFailureMessage(f)
		msgs = append(msgs, msg)
		entry := map[string]interface{}{
			"key":     f.Key,
			"reason":  f.Reason,
			"message": msg,
		}
		if f.Decision != nil {
			entry["decision"] = s.decisionViewFor(ctx, f.Decision)
		}
		failures = append(failures, entry)
	}
	writeError(w, http.StatusConflict, ErrCodeWithdrawFailed, strings.Join(msgs, "; "),
		map[string]interface{}{"failures": failures})
}

func formatWithdrawFailureMessage(f store.WithdrawKeyFailure) string {
	switch f.Reason {
	case store.WithdrawReasonAlreadyAnswered:
		if f.Decision != nil {
			if eff := f.Decision.EffectiveAnswer(); eff != nil {
				who := eff.AnsweredByName
				if who == "" {
					who = eff.AnsweredByEmail
				}
				if who == "" {
					who = "a user"
				}
				ansDisp := decisionKeyStateAnswer(eff)
				if eff.Provenance == store.DecisionProvenanceAgentInterpreted {
					return fmt.Sprintf("%s: already answered by %s (%s, interpreted awaiting confirmation)", f.Key, who, ansDisp)
				}
				return fmt.Sprintf("%s: already answered by %s (%s)", f.Key, who, ansDisp)
			}
		}
		return fmt.Sprintf("%s: already answered", f.Key)
	case store.WithdrawReasonDismissed:
		if f.Decision != nil {
			if dsm := f.Decision.Dismissal(); dsm != nil {
				if who := answererDisplayName(dsm); who != "" {
					return fmt.Sprintf("%s: dismissed by %s", f.Key, who)
				}
			}
		}
		return fmt.Sprintf("%s: dismissed", f.Key)
	case store.WithdrawReasonNotFound:
		return fmt.Sprintf("%s: decision not found", f.Key)
	default:
		return fmt.Sprintf("%s: %s", f.Key, f.Reason)
	}
}
