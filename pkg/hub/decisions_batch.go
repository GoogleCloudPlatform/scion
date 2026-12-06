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
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Set answers (design choices v5, 4.2 and 4.3): a decision prompt with two or
// more decisions is answered as one set.

const decisionPromptsRoutePrefix = "/api/v1/decision-prompts/"

// Error codes of the set answer endpoint and the per-decision guard.
const (
	ErrCodeAnswerSetChanged    = "answer_set_changed"
	ErrCodeIdempotencyMismatch = "idempotency_mismatch"
	ErrCodeBatchRequired       = "batch_required"
)

// DecisionSetAnswerRequest is the body of POST
// /api/v1/decision-prompts/{messageId}/answers. The client sends choice ids
// only; labels come from the stored rows.
type DecisionSetAnswerRequest struct {
	IdempotencyKey string                  `json:"idempotency_key,omitempty"`
	Surface        string                  `json:"surface,omitempty"`
	Comment        string                  `json:"comment,omitempty"`
	Answers        []DecisionSetAnswerItem `json:"answers"`
}

// DecisionSetAnswerItem is one answer of a set submit.
type DecisionSetAnswerItem struct {
	DecisionRowID string `json:"decision_row_id"`
	ChoiceID      string `json:"choice_id"`
	OtherText     string `json:"other_text,omitempty"`
}

// DecisionSetAnswerResponse is the 200 body of a set submit: the one
// decision-response message, the batch and every decision of the prompt.
type DecisionSetAnswerResponse struct {
	ResponseMessageID string         `json:"responseMessageId"`
	BatchID           string         `json:"batchId"`
	Decisions         []DecisionView `json:"decisions"`
	Replayed          bool           `json:"replayed,omitempty"`
}

// handleDecisionPromptRoutes serves the decision prompt endpoints, 404 while
// web.decisions is off:
//
//	POST /api/v1/decision-prompts/{messageId}/answers  answer every decision as one set
//	POST /api/v1/decision-prompts/{messageId}/dismiss  dismiss open decisions of a prompt
func (s *Server) handleDecisionPromptRoutes(w http.ResponseWriter, r *http.Request) {
	s.requireExperiment(experiments.Decisions, func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, decisionPromptsRoutePrefix)
		msgID, sub, hasExtra := strings.Cut(rest, "/")
		if msgID == "" || (hasExtra && strings.Contains(sub, "/")) {
			NotFound(w, "Decision prompt")
			return
		}
		switch sub {
		case "answers":
			s.chatRoute(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					MethodNotAllowed(w, http.MethodPost)
					return
				}
				s.handleDecisionSetAnswer(w, r, msgID)
			})(w, r)
		case "dismiss":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleDecisionPromptDismiss(w, r, msgID)
		default:
			NotFound(w, "Decision prompt")
		}
	})(w, r)
}

// loadAuthorizedDecisionPrompt reads the prompt's decisions (and its message if
// still present) and authorizes the caller to send in its conversation (using
// stored chat_key so multi-decision set prompts remain answerable after chat
// retention purges the prompt message, falling back to messages.thread_id for
// pre-backfill rows). A message that is not a decision prompt, a prompt with no
// decisions, a purged prompt with no chat_key, and a refused caller all answer
// 404.
func (s *Server) loadAuthorizedDecisionPrompt(w http.ResponseWriter, ctx context.Context, user UserIdentity, msgID string) ([]*store.Decision, string, bool) {
	var m *store.Message
	if got, err := s.store.GetMessage(ctx, msgID); err == nil {
		m = got
	} else if !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return nil, "", false
	}
	if m != nil && m.Type != messages.TypeDecisionPrompt {
		NotFound(w, "Decision prompt")
		return nil, "", false
	}
	rows, err := s.store.GetDecisionsByMessageIDs(ctx, []string{msgID})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, "", false
	}
	ds := rows[msgID]
	if len(ds) == 0 {
		NotFound(w, "Decision prompt")
		return nil, "", false
	}
	chatKey := ds[0].ChatKey
	if chatKey == "" && m != nil && m.ConversationID != "" {
		derived, cerr := s.chatKeyForConversationID(ctx, m.ConversationID)
		if cerr != nil {
			writeErrorFromErr(w, cerr, "")
			return nil, "", false
		}
		chatKey = derived
	}
	if chatKey == "" {
		NotFound(w, "Decision prompt")
		return nil, "", false
	}
	if serr := s.authorizeDecisionChatKey(ctx, user, chatKey, true); serr != nil {
		if serr.Status == http.StatusNotFound || serr.accessRefused {
			NotFound(w, "Decision prompt")
			return nil, "", false
		}
		serr.write(w)
		return nil, "", false
	}
	return ds, chatKey, true
}

// answerSetReasons is the actionable-set check of design v5 4.2 step 5 on
// the rows read: the reason of every requested row that is not actionable
// for userID, and "missing" for every actionable row not requested.
func answerSetReasons(ds []*store.Decision, userID string, requested map[string]bool) map[string]string {
	reasons := map[string]string{}
	for _, d := range ds {
		reason := store.DecisionActionableReason(d, userID)
		switch {
		case requested[d.ID] && reason != "":
			reasons[d.ID] = reason
		case !requested[d.ID] && reason == "":
			reasons[d.ID] = store.AnswerSetReasonMissing
		}
	}
	return reasons
}

// actionableViews returns the views of the rows of ds that userID may
// answer in a set submit, in position order.
func actionableViews(views []DecisionView, ds []*store.Decision, userID string) []DecisionView {
	ok := make(map[string]bool, len(ds))
	for _, d := range ds {
		ok[d.ID] = store.DecisionActionableReason(d, userID) == ""
	}
	out := []DecisionView{}
	for _, v := range views {
		if ok[v.RowID] {
			out = append(out, v)
		}
	}
	return out
}

// promptDecisionViewsByID returns the views of every decision of msgID, in
// position order, read now from decisions (working even when the prompt
// message row was purged by chat retention).
func (s *Server) promptDecisionViewsByID(ctx context.Context, msgID string) []DecisionView {
	rows, err := s.store.GetDecisionsByMessageIDs(ctx, []string{msgID})
	if err != nil {
		slog.WarnContext(ctx, "decisions: prompt decisions unreadable", "message_id", msgID, "error", err)
		return []DecisionView{}
	}
	return s.decisionViewsFor(ctx, rows[msgID])
}

// writeAnswerSetChanged answers 409 answer_set_changed with every fresh
// view of the prompt and the reason of every row that differs.
func (s *Server) writeAnswerSetChanged(w http.ResponseWriter, ctx context.Context, msgID string, reasons map[string]string) {
	writeError(w, http.StatusConflict, ErrCodeAnswerSetChanged,
		"the decisions to answer changed; refresh and submit again",
		map[string]interface{}{"decisions": s.promptDecisionViewsByID(ctx, msgID), "reasons": reasons})
}

// handleDecisionSetAnswer serves POST /api/v1/decision-prompts/{messageId}/answers
// (design choices v5, 4.2).
func (s *Server) handleDecisionSetAnswer(w http.ResponseWriter, r *http.Request, msgID string) {
	ctx := r.Context()
	user := decisionCaller(w, r)
	if user == nil {
		return
	}
	// Steps 1 and 2: authorize on the prompt and its conversation before reading the body.
	ds, chatKey, ok := s.loadAuthorizedDecisionPrompt(w, ctx, user, msgID)
	if !ok {
		return
	}
	// R-B (ptone/scion#10465): rule-proposal cards must go through the single-row
	// answer handler (which delegates atomically to approveRuleProposalCore /
	// rejectRuleProposalCore) so a card can never be marked decided without
	// applying or rejecting the proposal.
	if _, isRP := isRuleProposalChatKey(chatKey); isRP {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"rule-proposal decision cards must be answered via POST /api/v1/decisions/{id}/answer or the rule-proposals API", nil)
		return
	}
	var req DecisionSetAnswerRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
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
	byID := make(map[string]*store.Decision, len(ds))
	for _, d := range ds {
		byID[d.ID] = d
	}
	// Per-user answer rate limit: the chat send limiter, once per submit,
	// before the shape and state checks, so malformed and stale probes
	// count too.
	if !s.allowChatSend(w, user.ID(), chatSenderHuman) {
		return
	}

	// Step 4: the shape. Every row is in the prompt once and names one of
	// its choices; the labels are taken from the rows.
	if len(req.Answers) == 0 {
		ValidationError(w, "answers must name at least one decision", map[string]interface{}{"field": "answers"})
		return
	}
	requested := make(map[string]bool, len(req.Answers))
	choices := make(map[string]messages.Choice, len(req.Answers))
	otherTexts := make(map[string]string, len(req.Answers))
	for i, a := range req.Answers {
		field := fmt.Sprintf("answers[%d]", i)
		rowID := strings.TrimSpace(a.DecisionRowID)
		d, ok := byID[rowID]
		if !ok {
			ValidationError(w, fmt.Sprintf("decision row %q is not a decision of this prompt", rowID),
				map[string]interface{}{"field": field + ".decision_row_id"})
			return
		}
		if requested[rowID] {
			ValidationError(w, fmt.Sprintf("decision %s is answered twice", d.Key),
				map[string]interface{}{"field": field + ".decision_row_id"})
			return
		}
		choiceID := strings.TrimSpace(a.ChoiceID)
		if messages.IsReservedChoiceID(choiceID) && choiceID != messages.ChoiceIDOther {
			ValidationError(w, fmt.Sprintf("choice %q is reserved", choiceID),
				map[string]interface{}{"field": field + ".choice_id"})
			return
		}
		var choice messages.Choice
		if choiceID == messages.ChoiceIDOther {
			if d.Other == nil {
				ValidationError(w, fmt.Sprintf("choice %q is not a choice of decision %s", choiceID, d.Key),
					map[string]interface{}{"field": field + ".choice_id", "code": ErrCodeInvalidChoice})
				return
			}
			choice = messages.Choice{
				ID:          messages.ChoiceIDOther,
				Label:       d.Other.Label,
				Description: d.Other.Description,
			}
		} else {
			var ok bool
			choice, ok = d.Choice(choiceID)
			if !ok {
				ValidationError(w, fmt.Sprintf("choice %q is not a choice of decision %s", a.ChoiceID, d.Key),
					map[string]interface{}{"field": field + ".choice_id", "code": ErrCodeInvalidChoice})
				return
			}
		}
		otherText, verr := messages.NormalizeOtherText(choice.ID, a.OtherText)
		if verr != nil {
			ValidationError(w, verr.Message, map[string]interface{}{
				"field": field + "." + verr.Field,
				"code":  verr.Code,
			})
			return
		}
		requested[rowID] = true
		choices[rowID] = choice
		otherTexts[rowID] = otherText
	}
	comment, verr := messages.NormalizeDecisionComment(req.Comment)
	if verr != nil {
		ValidationError(w, verr.Message, map[string]interface{}{
			"field": verr.Field,
			"code":  verr.Code,
		})
		return
	}

	// Step 3: a replay of the key is answered before any state check; the
	// key, scoped to the user and the prompt, used for other answers is
	// 422. Another user's answers under the same key are not this user's.
	if req.IdempotencyKey != "" {
		if prior := setAnswersWithIdempotencyKey(ds, req.IdempotencyKey, user.ID()); len(prior) > 0 {
			if !sameSetAnswers(prior, user.ID(), choices, otherTexts, comment) {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeIdempotencyMismatch,
					"the idempotency key was used for other answers", nil)
				return
			}
			writeJSON(w, http.StatusOK, DecisionSetAnswerResponse{
				ResponseMessageID: prior[0].ResponseMessageID, BatchID: prior[0].BatchID,
				Decisions: s.promptDecisionViewsByID(ctx, msgID), Replayed: true,
			})
			return
		}
	}

	// Step 5 on the rows read (the store checks again under the row
	// locks): the request must equal the actionable set.
	if reasons := answerSetReasons(ds, user.ID(), requested); len(reasons) > 0 {
		s.writeAnswerSetChanged(w, ctx, msgID, reasons)
		return
	}
	// Outcomes: a row with the user's own interpreted answer is a confirm
	// (same choice and other_text) or an override (different choice or text).
	items := make([]store.AnswerSetItem, 0, len(ds))
	overridden := map[string]*store.DecisionAnswer{}
	allConfirm := true
	for _, d := range ds {
		if !requested[d.ID] {
			continue
		}
		choice := choices[d.ID]
		otherText := otherTexts[d.ID]
		outcome := store.DecisionOutcomeAnswer
		if eff := d.EffectiveAnswer(); eff != nil && eff.Provenance == store.DecisionProvenanceAgentInterpreted {
			outcome = store.DecisionOutcomeConfirm
			if eff.ChoiceID != choice.ID || eff.OtherText != otherText {
				outcome = store.DecisionOutcomeOverride
				overridden[d.ID] = eff
			}
		}
		if outcome != store.DecisionOutcomeConfirm {
			allConfirm = false
		}
		items = append(items, store.AnswerSetItem{
			DecisionRowID: d.ID,
			ChoiceID:      choice.ID,
			OtherText:     otherText,
			Outcome:       outcome,
		})
	}

	// The decision-response is a message from the user to the asking agent (or
	// to a supervising ancestor if the asking agent was soft-deleted): the chat
	// send's messaging check, unless nothing is delivered (a gone asker with no
	// deliverable supervisor or a comment-free all-confirm set; confirming with
	// a comment delivers it to the recipient, ptone/scion#9834 D4).
	needsDelivery := !allConfirm || comment != ""
	target, ok := s.resolveDecisionDeliveryTarget(w, ctx, user, ds[0].AskerAgentID, needsDelivery)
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
			if allConfirm && comment != "" {
				details["commentOnly"] = true
			}
			writeError(w, http.StatusForbidden, ErrCodeMessageDenied, "Message delivery denied", details)
			return
		}
	}
	responseMsg := s.decisionSetResponseStoreMessage(ctx, user, ds, chatKey, requested, choices, otherTexts, comment, target, willDeliver)

	// Steps 5 to 7 in one transaction.
	res, err := s.store.RecordAnswerSet(ctx, &store.RecordAnswerSetInput{
		MessageID:        msgID,
		AnsweredByUserID: user.ID(),
		AnsweredByName:   user.DisplayName(),
		AnsweredByEmail:  user.Email(),
		Surface:          surface,
		Answers:          items,
		Comment:          comment,
		ResponseMessage:  responseMsg,
		IdempotencyKey:   req.IdempotencyKey,
	})
	var changed *store.AnswerSetChangedError
	switch {
	case err == nil:
	case errors.As(err, &changed):
		s.writeAnswerSetChanged(w, ctx, msgID, changed.Reasons)
		return
	case errors.Is(err, store.ErrIdempotencyMismatch):
		writeError(w, http.StatusUnprocessableEntity, ErrCodeIdempotencyMismatch,
			"the idempotency key was used for other answers", nil)
		return
	case errors.Is(err, store.ErrInvalidInput):
		ValidationError(w, err.Error(), nil)
		return
	case errors.Is(err, store.ErrNotFound):
		NotFound(w, "Decision prompt")
		return
	default:
		writeErrorFromErr(w, err, "")
		return
	}

	views := s.promptDecisionViewsByID(ctx, msgID)
	if res.Replayed {
		writeJSON(w, http.StatusOK, DecisionSetAnswerResponse{
			ResponseMessageID: firstResponseID(res), BatchID: res.BatchID, Decisions: views, Replayed: true,
		})
		return
	}

	// Step 8, after commit: the response row's chat events, the delivery
	// to the asker (not for a comment-free all-confirm set: the agent
	// already acted on those answers; a confirm with a comment is
	// delivered), then decision.updated once per answered row, in
	// position order.
	setView := decisionResponseSetView(msgID, res.BatchID, ds, res.Answers)
	s.publishDecisionResponseSet(ctx, responseMsg, setView)
	if willDeliver {
		var routeCtx *decisionRouteContext
		if target.RoutedToSupervisor {
			routeCtx = &decisionRouteContext{
				OriginalAskerID:   ds[0].AskerAgentID,
				OriginalAskerName: ds[0].AskerAgentName,
				IsDM:              strings.HasPrefix(chatKey, "dm:"),
			}
		}
		s.deliverDecisionSetResponse(ctx, target.Agent, responseMsg, msgID, res, overridden, routeCtx)
	}
	for _, v := range views {
		if requested[v.RowID] {
			s.publishDecisionUpdatedAt(ctx, ds[0].ProjectID, msgID, chatKey, v)
		}
	}
	writeJSON(w, http.StatusOK, DecisionSetAnswerResponse{
		ResponseMessageID: responseMsg.ID, BatchID: res.BatchID, Decisions: views,
	})
}

// firstResponseID is the response message of a recorded set.
func firstResponseID(res *store.AnswerSetResult) string {
	if len(res.Answers) == 0 {
		return ""
	}
	return res.Answers[0].ResponseMessageID
}

// setAnswersWithIdempotencyKey returns the non-dismiss set answers userID
// recorded on ds under key, in position order (the key is scoped to the user
// and the prompt).
func setAnswersWithIdempotencyKey(ds []*store.Decision, key, userID string) []*store.DecisionAnswer {
	var out []*store.DecisionAnswer
	for _, d := range ds {
		for _, a := range d.Answers {
			if a.Outcome == store.DecisionOutcomeDismiss {
				continue
			}
			if a.IdempotencyKey == key && a.BatchID != "" && a.AnsweredByUserID == userID {
				out = append(out, a)
			}
		}
	}
	return out
}

// sameSetAnswers reports whether the recorded set is userID's answers with
// exactly the requested (choice_id, other_text) pairs and comment.
func sameSetAnswers(prior []*store.DecisionAnswer, userID string, choices map[string]messages.Choice, otherTexts map[string]string, comment string) bool {
	if len(prior) != len(choices) {
		return false
	}
	batch := prior[0].BatchID
	for _, a := range prior {
		c, ok := choices[a.DecisionRowID]
		if !ok || c.ID != a.ChoiceID || otherTexts[a.DecisionRowID] != a.OtherText || a.Comment != comment || a.AnsweredByUserID != userID || a.BatchID != batch {
			return false
		}
	}
	return true
}

// firstSetComment returns the comment carried by a set's answer rows, or "".
func firstSetComment(answers []*store.DecisionAnswer) string {
	for _, a := range answers {
		if a != nil && a.Comment != "" {
			return a.Comment
		}
	}
	return ""
}

// decisionSetResponseStoreMessage builds the one decision-response row of a set
// submit (design v5 5.1): sender the answering user, recipient the resolved
// delivery target (the asking agent, or its supervising ancestor if the asker
// was soft-deleted), in the prompt's conversation, its body one line per answer
// in position order. A deleted asker with no deliverable supervisor
// (target.Agent == nil) gets the row born failed; a comment-free all-confirm
// set (!willDeliver) with a live asker gets not_applicable (even if
// unreachable, ptone/scion#10525); a set meant for delivery to an unreachable
// target gets failed.
func (s *Server) decisionSetResponseStoreMessage(ctx context.Context, user UserIdentity, ds []*store.Decision, chatKey string, requested map[string]bool, choices map[string]messages.Choice, otherTexts map[string]string, comment string, target decisionDeliveryTarget, willDeliver bool) *store.Message {
	var parts []string
	for _, d := range ds {
		if requested[d.ID] {
			c := choices[d.ID]
			if c.ID == messages.ChoiceIDOther {
				parts = append(parts, fmt.Sprintf("%s \"%s\" (%s)",
					d.Key,
					messages.EscapeMarkdownPlain(otherTexts[d.ID]),
					messages.EscapeMarkdownPlain(c.Label)))
			} else {
				parts = append(parts, d.Key+" "+plainLine(c.Label))
			}
		}
	}
	noun := "decisions"
	if len(parts) == 1 {
		noun = "decision"
	}
	body := fmt.Sprintf("%s answered %d %s: %s", userDisplay(user), len(parts), noun, strings.Join(parts, " · "))
	body += decisionCommentStoredSuffix(comment)
	m := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      ds[0].ProjectID,
		Sender:         userSenderAddress(user),
		SenderID:       user.ID(),
		RecipientID:    ds[0].AskerAgentID,
		Msg:            body,
		Type:           messages.TypeDecisionResponse,
		AgentID:        ds[0].AskerAgentID,
		Channel:        "web",
		ConversationID: ds[0].ConversationID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}
	if target.Agent == nil {
		m.Recipient = "agent:" + ds[0].AskerAgentName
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

// decisionResponseSetView builds the decisionResponseSet of a set's response
// row from its answers, in the position order of the prompt's rows ds.
func decisionResponseSetView(promptID, batchID string, ds []*store.Decision, answers []*store.DecisionAnswer) *DecisionResponseSetView {
	byRow := make(map[string]*store.DecisionAnswer, len(answers))
	for _, a := range answers {
		byRow[a.DecisionRowID] = a
	}
	v := &DecisionResponseSetView{
		PromptMessageID: promptID,
		BatchID:         batchID,
		Comment:         firstSetComment(answers),
		Answers:         []DecisionResponseSetAnswer{},
	}
	for _, d := range ds {
		a, ok := byRow[d.ID]
		if !ok {
			continue
		}
		v.Answers = append(v.Answers, decisionResponseSetAnswerOf(a, d))
	}
	return v
}

// publishDecisionResponseSet emits the chat events of the stored set response,
// carrying its DecisionResponseSetView.
func (s *Server) publishDecisionResponseSet(ctx context.Context, m *store.Message, view *DecisionResponseSetView) {
	pubCtx := context.WithoutCancel(ctx)
	opt := withDecisionEvent(&decisionEventPayload{ResponseSet: view})
	chatKey, _ := s.chatKeyForConversationID(pubCtx, m.ConversationID)
	s.touchConversationActivity(pubCtx, chatKey, m.ID)
	if strings.HasPrefix(m.Sender, "user:") {
		s.autoAdvanceSenderReadState(pubCtx, m.SenderID, chatKey, m.ID)
	}
	s.events.PublishUserMessage(pubCtx, m, nil, nil, opt)
	if !strings.HasPrefix(chatKey, "dm:") {
		s.fanOutThreadMessageToMembersAsync(pubCtx, m, nil, nil, opt)
	}
}

// decisionSetAgentLines is the hub-formatted text delivered to the asking agent
// (or supervising ancestor when routeCtx != nil) for a set (design v5 5.1): a
// header, then one line per answer in position order. The questions are the
// agent's own text, truncated.
func decisionSetAgentLines(promptID string, answers []*store.DecisionAnswer, overridden map[string]*store.DecisionAnswer, routeCtx *decisionRouteContext) string {
	who := ""
	if len(answers) > 0 {
		who = answers[0].AnsweredByEmail
		if who == "" {
			who = answers[0].AnsweredByName
		}
	}
	noun := "decisions"
	if len(answers) == 1 {
		noun = "decision"
	}
	prefix := "[decision-response] "
	if routeCtx != nil && routeCtx.OriginalAskerName != "" {
		prefix = fmt.Sprintf("[decision-response] (for deleted child agent %q) ", routeCtx.OriginalAskerName)
	}
	lines := []string{fmt.Sprintf("%s%d %s answered by %s (prompt %s)", prefix, len(answers), noun, who, promptID)}
	for _, a := range answers {
		notes := []string{"choice " + a.ChoiceID}
		if a.MatchedDefault {
			notes = append(notes, "recommended")
		}
		switch a.Outcome {
		case store.DecisionOutcomeConfirm:
			notes = append(notes, "confirmed")
		case store.DecisionOutcomeOverride:
			if o := overridden[a.DecisionRowID]; o != nil {
				prev := "overriding interpreted answer " + o.ChoiceLabel
				if o.ChoiceID == messages.ChoiceIDOther && o.OtherText != "" {
					prev += " text=" + strconv.Quote(o.OtherText)
				}
				notes = append(notes, prev)
			} else {
				notes = append(notes, "overriding interpreted answer")
			}
		}
		otherPart := ""
		if a.ChoiceID == messages.ChoiceIDOther && a.OtherText != "" {
			otherPart = " text=" + strconv.Quote(a.OtherText)
		}
		lines = append(lines, fmt.Sprintf("%s v%d (%q) answer=%s (%s)%s",
			a.Key, a.Version, truncateRunes(plainLine(a.QuestionText), decisionResponseQuestionMax), a.ChoiceLabel, strings.Join(notes, ", "), otherPart))
	}
	if setComment := firstSetComment(answers); setComment != "" {
		lines = append(lines, "comment="+strconv.Quote(setComment))
	}
	if routeCtx != nil && routeCtx.IsDM {
		lines = append(lines, decisionDMFollowUpNote(who))
	}
	return strings.Join(lines, "\n")
}

// decisionAnswersMetadata is the compact decision_answers value of a set
// response: key@version=choiceId, comma-separated, in position order (at
// most 10 entries, one per decision).
func decisionAnswersMetadata(answers []*store.DecisionAnswer) string {
	parts := make([]string, len(answers))
	for i, a := range answers {
		parts[i] = a.Key + "@" + strconv.Itoa(a.Version) + "=" + a.ChoiceID
	}
	return strings.Join(parts, ",")
}

// deliverDecisionSetResponse dispatches a set's response to the delivery target
// (asking agent or supervising ancestor): one message with a line per answer
// and the hub-set decision_batch and decision_answers metadata. A stopped or
// deleted target leaves the row failed; the answers stand either way.
func (s *Server) deliverDecisionSetResponse(ctx context.Context, target *store.Agent, m *store.Message, promptID string, res *store.AnswerSetResult, overridden map[string]*store.DecisionAnswer, routeCtx *decisionRouteContext) {
	if target == nil || m.DispatchState != store.MessageDispatchDispatched {
		return
	}
	if s.GetDispatcher() == nil {
		return
	}
	text := decisionSetAgentLines(promptID, res.Answers, overridden, routeCtx)
	sm := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      m.CreatedAt.UTC().Format(time.RFC3339),
		Sender:         m.Sender,
		SenderID:       m.SenderID,
		Recipient:      m.Recipient,
		RecipientID:    m.RecipientID,
		Msg:            text,
		Type:           messages.TypeDecisionResponse,
		Channel:        m.Channel,
		ConversationID: m.ConversationID,
	}
	_, _ = s.dispatchDecisionResponse(ctx, target, m, text, sm, func(meta map[string]string) {
		meta[messages.MetadataDecisionBatch] = res.BatchID
		meta[messages.MetadataDecisionAnswers] = decisionAnswersMetadata(res.Answers)
		if setComment := firstSetComment(res.Answers); setComment != "" {
			meta[messages.MetadataDecisionComment] = setComment
		}
		if routeCtx != nil {
			if routeCtx.OriginalAskerID != "" {
				meta[messages.MetadataDecisionOriginalAskerID] = routeCtx.OriginalAskerID
			}
			if routeCtx.OriginalAskerName != "" {
				meta[messages.MetadataDecisionOriginalAskerName] = routeCtx.OriginalAskerName
			}
		}
	}, "set decision-response")
}

// writeBatchRequired answers 409 batch_required for a per-decision answer to
// a row of a set (design v5 4.3): the prompt id and the rows the caller may
// answer in a set submit.
func (s *Server) writeBatchRequired(w http.ResponseWriter, ctx context.Context, user UserIdentity, msgID string, ds []*store.Decision) {
	writeError(w, http.StatusConflict, ErrCodeBatchRequired,
		fmt.Sprintf("this prompt has %d decisions; answer them together with POST %s%s/answers", len(ds), decisionPromptsRoutePrefix, msgID),
		map[string]interface{}{
			"promptMessageId": msgID,
			"actionable":      actionableViews(s.decisionViewsFor(ctx, ds), ds, user.ID()),
		})
}
