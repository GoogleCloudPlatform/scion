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
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DecisionView is one version of a decision as clients see it (design
// choices v4, 4.4): the web card, the answer endpoint's responses and the
// decision.updated event.
type DecisionView struct {
	RowID              string                `json:"rowId"`
	MessageID          string                `json:"messageId"`
	Key                string                `json:"key"`
	Ref                string                `json:"ref"`
	Version            int                   `json:"version"`
	Status             string                `json:"status"`
	AskerAgentID       string                `json:"askerAgentId"`
	AskerAgentName     string                `json:"askerAgentName"`
	Question           string                `json:"question"`
	DefaultChoiceID    string                `json:"defaultChoiceId,omitempty"`
	Choices            []messages.Choice     `json:"choices"`
	Other              *messages.OtherOption `json:"other,omitempty"`
	ReplacedBy         *DecisionReplacedBy   `json:"replacedBy,omitempty"`
	Withdrawn          *DecisionWithdrawn    `json:"withdrawn,omitempty"`
	Dismissed          *DecisionDismissed    `json:"dismissed,omitempty"`
	DismissAvailableAt *time.Time            `json:"dismissAvailableAt,omitempty"`
	// Decision is the effective answer; nil while pending or dismissed.
	Decision *AnswerView `json:"decision,omitempty"`
}

// DecisionReplacedBy names the version that replaced a decision.
type DecisionReplacedBy struct {
	RowID     string    `json:"rowId"`
	MessageID string    `json:"messageId"`
	Version   int       `json:"version"`
	At        time.Time `json:"at"`
}

// DecisionRef names a decision version by row ID and version number.
type DecisionRef struct {
	RowID   string `json:"rowId"`
	Version int    `json:"version"`
}

// DecisionWithdrawn describes when, why, and by which agent a decision was withdrawn.
type DecisionWithdrawn struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
	ByName string    `json:"byName"`
}

// DecisionDismissed describes when, why, and by which user a decision was dismissed.
type DecisionDismissed struct {
	At                time.Time `json:"at"`
	ByUserID          string    `json:"byUserId,omitempty"`
	ByName            string    `json:"byName"`
	Reason            string    `json:"reason,omitempty"`
	Surface           string    `json:"surface"`
	ResponseMessageID string    `json:"responseMessageId"`
}

// AnswerView is an answer as clients see it.
type AnswerView struct {
	ChoiceID             string `json:"choiceId"`
	Label                string `json:"label"`
	OtherText            string `json:"otherText,omitempty"`
	Comment              string `json:"comment,omitempty"`
	AnsweredByUserID     string `json:"answeredByUserId,omitempty"`
	AnsweredByName       string `json:"answeredByName,omitempty"`
	AnsweredByEmail      string `json:"answeredByEmail,omitempty"`
	Provenance           string `json:"provenance"`
	Outcome              string `json:"outcome,omitempty"`
	DismissReason        string `json:"dismissReason,omitempty"`
	InterpretedByAgentID string `json:"interpretedByAgentId,omitempty"`
	SourceMessageID      string `json:"sourceMessageId,omitempty"`
	Surface              string `json:"surface"`
	ResponseMessageID    string `json:"responseMessageId"`
	// BatchID is set on every answer of one set submit; MatchedDefault when
	// the answer is the decision's recommended choice (design v5 5.2).
	BatchID             string    `json:"batchId,omitempty"`
	MatchedDefault      bool      `json:"matchedDefault,omitempty"`
	PreviousChoiceLabel string    `json:"previousChoiceLabel,omitempty"`
	PreviousOtherText   string    `json:"previousOtherText,omitempty"`
	At                  time.Time `json:"at"`
}

// DecisionPromptView is what a decision-prompt row gains in history and SSE: the
// intro (the agent's body without the markdown fallback, sliced by the hub
// so clients never slice msg by a byte offset) and the decisions.
type DecisionPromptView struct {
	Intro     string         `json:"intro"`
	Decisions []DecisionView `json:"decisions"`
	// AnswerMode is "set" for a prompt with two or more decisions (one
	// submit answers them all) and "single" otherwise, computed by the hub
	// (design v5 5.2).
	AnswerMode string `json:"answerMode"`
}

// Decision prompt answer modes.
const (
	DecisionAnswerModeSingle = "single"
	DecisionAnswerModeSet    = "set"
)

// decisionAnswerMode is the answer mode of a prompt with n decisions.
func decisionAnswerMode(n int) string {
	if n >= 2 {
		return DecisionAnswerModeSet
	}
	return DecisionAnswerModeSingle
}

// DecisionResponseSetView is what the decision-response row of a set submit
// gains in history and SSE (design v5 5.1): every answer, in position
// order. PromptMessageID is omitted when an interpreted batch spans multiple
// prompt messages; each answer carries its own PromptMessageID.
type DecisionResponseSetView struct {
	PromptMessageID string                      `json:"promptMessageId,omitempty"`
	BatchID         string                      `json:"batchId"`
	Comment         string                      `json:"comment,omitempty"`
	Answers         []DecisionResponseSetAnswer `json:"answers"`
}

// DecisionResponseSetAnswer is one answer of a DecisionResponseSetView.
type DecisionResponseSetAnswer struct {
	RowID                string `json:"rowId"`
	Ref                  string `json:"ref"`
	Key                  string `json:"key"`
	Version              int    `json:"version"`
	Question             string `json:"question"`
	ChoiceID             string `json:"choiceId"`
	Label                string `json:"label"`
	OtherText            string `json:"otherText,omitempty"`
	Provenance           string `json:"provenance"`
	Outcome              string `json:"outcome"`
	DismissReason        string `json:"dismissReason,omitempty"`
	MatchedDefault       bool   `json:"matchedDefault"`
	AnsweredByUserID     string `json:"answeredByUserId,omitempty"`
	AnsweredByName       string `json:"answeredByName,omitempty"`
	InterpretedByAgentID string `json:"interpretedByAgentId,omitempty"`
	SourceMessageID      string `json:"sourceMessageId,omitempty"`
	PromptMessageID      string `json:"promptMessageId,omitempty"`
	PreviousChoiceLabel  string `json:"previousChoiceLabel,omitempty"`
	PreviousOtherText    string `json:"previousOtherText,omitempty"`
}

// DecisionResponseView is what a decision-response row gains in history and SSE.
type DecisionResponseView struct {
	RowID                string `json:"rowId"`
	Ref                  string `json:"ref"`
	Key                  string `json:"key"`
	Version              int    `json:"version"`
	Question             string `json:"question"`
	ChoiceID             string `json:"choiceId"`
	Label                string `json:"label"`
	OtherText            string `json:"otherText,omitempty"`
	Comment              string `json:"comment,omitempty"`
	Provenance           string `json:"provenance"`
	Outcome              string `json:"outcome,omitempty"`
	DismissReason        string `json:"dismissReason,omitempty"`
	AnsweredByUserID     string `json:"answeredByUserId,omitempty"`
	AnsweredByName       string `json:"answeredByName,omitempty"`
	InterpretedByAgentID string `json:"interpretedByAgentId,omitempty"`
	PromptMessageID      string `json:"promptMessageId"`
	SourceMessageID      string `json:"sourceMessageId,omitempty"`
	PreviousChoiceLabel  string `json:"previousChoiceLabel,omitempty"`
	PreviousOtherText    string `json:"previousOtherText,omitempty"`
}

// liveUserDisplayNames fetches live display names for the given user IDs in
// one batch. IDs whose user is deleted, missing, or has an empty live display
// name are omitted so callers fall back to stored snapshots. Store errors are
// logged and treated as an empty map so decision views remain readable.
func (s *Server) liveUserDisplayNames(ctx context.Context, userIDs []string) map[string]string {
	if s == nil || s.store == nil || len(userIDs) == 0 {
		return nil
	}
	unique := make([]string, 0, len(userIDs))
	seen := make(map[string]bool, len(userIDs))
	for _, id := range userIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil
	}
	users, err := s.store.GetUsersByIDs(ctx, unique)
	if err != nil {
		slog.WarnContext(ctx, "decisions: live user display names unreadable", "error", err)
		return nil
	}
	out := make(map[string]string, len(users))
	for id, u := range users {
		if u == nil {
			continue
		}
		if name := strings.TrimSpace(u.DisplayName); name != "" {
			out[id] = name
		}
	}
	return out
}

// collectDecisionUserIDs gathers non-empty AnsweredByUserID values across all
// answers of the provided decisions.
func collectDecisionUserIDs(ds ...*store.Decision) []string {
	var ids []string
	for _, d := range ds {
		if d == nil {
			continue
		}
		for _, a := range d.Answers {
			if a != nil && a.AnsweredByUserID != "" {
				ids = append(ids, a.AnsweredByUserID)
			}
		}
	}
	return ids
}

// collectAnswerUserIDs gathers non-empty AnsweredByUserID values across answers.
func collectAnswerUserIDs(as ...*store.DecisionAnswer) []string {
	var ids []string
	for _, a := range as {
		if a != nil && a.AnsweredByUserID != "" {
			ids = append(ids, a.AnsweredByUserID)
		}
	}
	return ids
}

// answerView converts a stored answer.
func answerView(a *store.DecisionAnswer) *AnswerView {
	return answerViewWithLive(a, nil)
}

// answerViewWithLive converts a stored answer, preferring a live display name
// from liveNames when present for a.AnsweredByUserID and falling back to the
// stored snapshot otherwise.
func answerViewWithLive(a *store.DecisionAnswer, liveNames map[string]string) *AnswerView {
	if a == nil {
		return nil
	}
	name := a.AnsweredByName
	if a.AnsweredByUserID != "" {
		if live := liveNames[a.AnsweredByUserID]; live != "" {
			name = live
		}
	}
	return &AnswerView{
		ChoiceID:             a.ChoiceID,
		Label:                a.ChoiceLabel,
		OtherText:            a.OtherText,
		Comment:              a.Comment,
		AnsweredByUserID:     a.AnsweredByUserID,
		AnsweredByName:       name,
		AnsweredByEmail:      a.AnsweredByEmail,
		Provenance:           a.Provenance,
		Outcome:              a.Outcome,
		DismissReason:        a.DismissReason,
		InterpretedByAgentID: a.InterpretedByAgentID,
		SourceMessageID:      a.SourceMessageID,
		Surface:              a.Surface,
		ResponseMessageID:    a.ResponseMessageID,
		BatchID:              a.BatchID,
		MatchedDefault:       a.MatchedDefault,
		At:                   a.CreatedAt,
	}
}

// cloneOtherOption returns a shallow copy of o, or nil when o is nil.
func cloneOtherOption(o *messages.OtherOption) *messages.OtherOption {
	if o == nil {
		return nil
	}
	cp := *o
	return &cp
}

// decisionView converts a stored decision. replacedBy, when the decision is
// replaced, is the row that replaced it (nil when it could not be read).
// minAge is the hub's effective dismiss minimum age (<= 0 defaults to
// store.DecisionDismissMinAge).
func decisionView(d *store.Decision, replacedBy *store.Decision, minAge time.Duration) DecisionView {
	return decisionViewWithLive(d, replacedBy, minAge, nil)
}

func decisionViewWithLive(d *store.Decision, replacedBy *store.Decision, minAge time.Duration, liveNames map[string]string) DecisionView {
	if minAge <= 0 {
		minAge = store.DecisionDismissMinAge
	}
	eff := d.EffectiveAnswer()
	v := DecisionView{
		RowID:           d.ID,
		MessageID:       d.MessageID,
		Key:             d.Key,
		Ref:             d.Ref(),
		Version:         d.Version,
		Status:          d.Status,
		AskerAgentID:    d.AskerAgentID,
		AskerAgentName:  d.AskerAgentName,
		Question:        d.Question,
		DefaultChoiceID: d.DefaultChoiceID,
		Choices:         d.Choices,
		Other:           cloneOtherOption(d.Other),
		Decision:        answerViewWithLive(eff, liveNames),
	}
	if !d.CreatedAt.IsZero() {
		avail := d.CreatedAt.Add(minAge).UTC()
		v.DismissAvailableAt = &avail
	}
	if v.Decision != nil {
		v.Decision.PreviousChoiceLabel = previousChoiceLabel(eff, d)
		v.Decision.PreviousOtherText = previousOtherText(eff, d)
	}
	if v.Choices == nil {
		v.Choices = []messages.Choice{}
	}
	if replacedBy != nil {
		r := &DecisionReplacedBy{RowID: replacedBy.ID, MessageID: replacedBy.MessageID, Version: replacedBy.Version}
		if d.ReplacedAt != nil {
			r.At = *d.ReplacedAt
		}
		v.ReplacedBy = r
	}
	v.Withdrawn = decisionWithdrawnView(d)
	v.Dismissed = decisionDismissedViewWithLive(d, liveNames)
	return v
}

// decisionWithdrawnView returns the withdrawn metadata of d when status is withdrawn.
func decisionWithdrawnView(d *store.Decision) *DecisionWithdrawn {
	if d == nil || d.Status != store.DecisionStatusWithdrawn || d.WithdrawnAt == nil {
		return nil
	}
	return &DecisionWithdrawn{
		At:     *d.WithdrawnAt,
		Reason: d.WithdrawnReason,
		ByName: d.AskerAgentName,
	}
}

// decisionDismissedView returns the dismissed metadata of d when status is dismissed.
func decisionDismissedView(d *store.Decision) *DecisionDismissed {
	return decisionDismissedViewWithLive(d, nil)
}

func decisionDismissedViewWithLive(d *store.Decision, liveNames map[string]string) *DecisionDismissed {
	if d == nil || d.Status != store.DecisionStatusDismissed {
		return nil
	}
	dsm := d.Dismissal()
	if d.DismissedAt == nil && dsm == nil {
		return nil
	}
	var at time.Time
	if d.DismissedAt != nil {
		at = *d.DismissedAt
	} else if dsm != nil {
		at = dsm.CreatedAt
	}
	out := &DecisionDismissed{At: at}
	if dsm != nil {
		out.ByUserID = dsm.AnsweredByUserID
		out.ByName = answererDisplayNameWithLive(dsm, liveNames)
		out.Reason = dsm.DismissReason
		out.Surface = dsm.Surface
		out.ResponseMessageID = dsm.ResponseMessageID
	}
	return out
}

// decisionViewFor builds the view of d, reading the row that replaced it.
func (s *Server) decisionViewFor(ctx context.Context, d *store.Decision) DecisionView {
	var replacedBy *store.Decision
	if d.ReplacedByID != "" {
		r, err := s.store.GetDecision(ctx, d.ReplacedByID)
		if err != nil {
			slog.WarnContext(ctx, "decisions: replacing decision unreadable", "row_id", d.ReplacedByID, "error", err)
		} else {
			replacedBy = r
		}
	}
	liveNames := s.liveUserDisplayNames(ctx, collectDecisionUserIDs(d))
	return decisionViewWithLive(d, replacedBy, s.decisionDismissMinAge(), liveNames)
}

// decisionPromptViews returns the DecisionPromptView of every decision-prompt
// message among msgs, keyed by message id. The decisions are read in one
// batch. A read failure is logged and leaves the rows without views (the
// clients then show the markdown body).
func (s *Server) decisionPromptViews(ctx context.Context, msgs []*store.Message) map[string]DecisionPromptView {
	var ids []string
	byID := make(map[string]*store.Message)
	for _, m := range msgs {
		if m != nil && m.Type == messages.TypeDecisionPrompt {
			ids = append(ids, m.ID)
			byID[m.ID] = m
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.store.GetDecisionsByMessageIDs(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "decisions: decisions unreadable for history", "error", err)
		return nil
	}
	// The versions that replaced these, in one batch.
	var replacedByIDs []string
	var allDecisions []*store.Decision
	for _, ds := range rows {
		for _, d := range ds {
			allDecisions = append(allDecisions, d)
			if d.ReplacedByID != "" {
				replacedByIDs = append(replacedByIDs, d.ReplacedByID)
			}
		}
	}
	replacedBy := s.decisionRows(ctx, replacedByIDs)
	liveNames := s.liveUserDisplayNames(ctx, collectDecisionUserIDs(allDecisions...))
	out := make(map[string]DecisionPromptView, len(rows))
	for id, ds := range rows {
		if len(ds) == 0 {
			continue
		}
		view := DecisionPromptView{Decisions: make([]DecisionView, 0, len(ds)), AnswerMode: decisionAnswerMode(len(ds))}
		for _, d := range ds {
			if d.Position == 0 {
				view.Intro = messages.DecisionIntro(byID[id].Msg, d.IntroLength)
			}
			view.Decisions = append(view.Decisions, decisionViewWithLive(d, replacedBy[d.ReplacedByID], s.decisionDismissMinAge(), liveNames))
		}
		out[id] = view
	}
	return out
}

// decisionRows reads the given decision versions in one batch. A read
// failure is logged and returns none (the views then omit what needs
// them).
func (s *Server) decisionRows(ctx context.Context, rowIDs []string) map[string]*store.Decision {
	if len(rowIDs) == 0 {
		return nil
	}
	rows, err := s.store.GetDecisionRowsByIDs(ctx, rowIDs)
	if err != nil {
		slog.WarnContext(ctx, "decisions: decision rows unreadable", "error", err)
		return nil
	}
	return rows
}

// decisionPromptViewOf returns the view of one stored decision prompt, or nil.
func (s *Server) decisionPromptViewOf(ctx context.Context, m *store.Message) *DecisionPromptView {
	views := s.decisionPromptViews(ctx, []*store.Message{m})
	if v, ok := views[m.ID]; ok {
		return &v
	}
	return nil
}

// decisionResponseViews returns, keyed by message id, the DecisionResponseView
// of every one-click decision-response message among msgs and the
// DecisionResponseSetView of every set response (its answers share a batch).
func (s *Server) decisionResponseViews(ctx context.Context, msgs []*store.Message) (map[string]DecisionResponseView, map[string]DecisionResponseSetView) {
	var ids []string
	for _, m := range msgs {
		if m != nil && m.Type == messages.TypeDecisionResponse {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	byResponse, err := s.store.GetDecisionAnswersByResponseMessageIDs(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "decisions: answers unreadable for history", "error", err)
		return nil, nil
	}
	var rowIDs []string
	for _, as := range byResponse {
		for _, a := range as {
			rowIDs = append(rowIDs, a.DecisionRowID)
		}
	}
	prompts := s.decisionRows(ctx, rowIDs)
	// When any response row overrides an interpreted answer, load its
	// prompt's decisions with answers so PreviousChoiceLabel is populated
	// on history reload just as on live SSE.
	var overrideMsgIDs []string
	seenMsgID := map[string]bool{}
	for _, as := range byResponse {
		for _, a := range as {
			if a.Outcome != store.DecisionOutcomeOverride {
				continue
			}
			if d := prompts[a.DecisionRowID]; d != nil && d.MessageID != "" && !seenMsgID[d.MessageID] {
				seenMsgID[d.MessageID] = true
				overrideMsgIDs = append(overrideMsgIDs, d.MessageID)
			}
		}
	}
	if len(overrideMsgIDs) > 0 {
		if withAnswers, err := s.store.GetDecisionsByMessageIDs(ctx, overrideMsgIDs); err != nil {
			slog.WarnContext(ctx, "decisions: override decisions unreadable for history", "error", err)
		} else {
			for _, ds := range withAnswers {
				for _, d := range ds {
					prompts[d.ID] = d
				}
			}
		}
	}
	var allAnswers []*store.DecisionAnswer
	for _, as := range byResponse {
		allAnswers = append(allAnswers, as...)
	}
	liveNames := s.liveUserDisplayNames(ctx, collectAnswerUserIDs(allAnswers...))

	out := map[string]DecisionResponseView{}
	var sets map[string]DecisionResponseSetView
	for id, as := range byResponse {
		if len(as) == 0 {
			continue
		}
		if as[0].BatchID != "" {
			if sets == nil {
				sets = map[string]DecisionResponseSetView{}
			}
			sets[id] = decisionResponseSetViewOfWithLive(as, prompts, liveNames)
			continue
		}
		a := as[0]
		out[id] = decisionResponseViewOfWithLive(a, prompts[a.DecisionRowID], liveNames)
	}
	if len(out) == 0 {
		out = nil
	}
	return out, sets
}

// answererDisplayName returns the stored display name of an answerer, falling
// back to their email snapshot when no display name was recorded.
func answererDisplayName(a *store.DecisionAnswer) string {
	return answererDisplayNameWithLive(a, nil)
}

// answererDisplayNameWithLive returns the live display name of an answerer from
// liveNames when present for a.AnsweredByUserID, falling back to the stored
// display name snapshot and then their email snapshot.
func answererDisplayNameWithLive(a *store.DecisionAnswer, liveNames map[string]string) string {
	if a == nil {
		return ""
	}
	if a.AnsweredByUserID != "" {
		if live := liveNames[a.AnsweredByUserID]; live != "" {
			return live
		}
	}
	if name := strings.TrimSpace(a.AnsweredByName); name != "" {
		return name
	}
	return a.AnsweredByEmail
}

// previousChoiceLabel returns the label of d's interpreted answer when a
// overrides it, or "".
func previousChoiceLabel(a *store.DecisionAnswer, d *store.Decision) string {
	if a == nil || a.Outcome != store.DecisionOutcomeOverride || d == nil {
		return ""
	}
	for _, prev := range d.Answers {
		if prev.Provenance == store.DecisionProvenanceAgentInterpreted {
			return prev.ChoiceLabel
		}
	}
	return ""
}

// previousOtherText returns the Other text of d's interpreted answer when a
// overrides it, or "".
func previousOtherText(a *store.DecisionAnswer, d *store.Decision) string {
	if a == nil || a.Outcome != store.DecisionOutcomeOverride || d == nil {
		return ""
	}
	for _, prev := range d.Answers {
		if prev.Provenance == store.DecisionProvenanceAgentInterpreted {
			return prev.OtherText
		}
	}
	return ""
}

// decisionResponseViewOf builds the DecisionResponseView of one answer and its
// decision row (d may be nil if unreadable).
func decisionResponseViewOf(a *store.DecisionAnswer, d *store.Decision) DecisionResponseView {
	return decisionResponseViewOfWithLive(a, d, nil)
}

func decisionResponseViewOfWithLive(a *store.DecisionAnswer, d *store.Decision, liveNames map[string]string) DecisionResponseView {
	v := DecisionResponseView{
		RowID:                a.DecisionRowID,
		Ref:                  a.AskerAgentID + "/" + a.Key,
		Key:                  a.Key,
		Version:              a.Version,
		Question:             a.QuestionText,
		ChoiceID:             a.ChoiceID,
		Label:                a.ChoiceLabel,
		OtherText:            a.OtherText,
		Comment:              a.Comment,
		Provenance:           a.Provenance,
		Outcome:              a.Outcome,
		DismissReason:        a.DismissReason,
		AnsweredByUserID:     a.AnsweredByUserID,
		AnsweredByName:       answererDisplayNameWithLive(a, liveNames),
		InterpretedByAgentID: a.InterpretedByAgentID,
		SourceMessageID:      a.SourceMessageID,
		PreviousChoiceLabel:  previousChoiceLabel(a, d),
		PreviousOtherText:    previousOtherText(a, d),
	}
	if d != nil {
		v.RowID = d.ID
		v.Ref = d.Ref()
		v.PromptMessageID = d.MessageID
	}
	return v
}

// decisionResponseSetAnswerOf builds one item of a DecisionResponseSetView from a
// stored answer and its decision row (d may be nil if unreadable).
func decisionResponseSetAnswerOf(a *store.DecisionAnswer, d *store.Decision) DecisionResponseSetAnswer {
	return decisionResponseSetAnswerOfWithLive(a, d, nil)
}

func decisionResponseSetAnswerOfWithLive(a *store.DecisionAnswer, d *store.Decision, liveNames map[string]string) DecisionResponseSetAnswer {
	item := DecisionResponseSetAnswer{
		RowID:                a.DecisionRowID,
		Ref:                  a.AskerAgentID + "/" + a.Key,
		Key:                  a.Key,
		Version:              a.Version,
		Question:             a.QuestionText,
		ChoiceID:             a.ChoiceID,
		Label:                a.ChoiceLabel,
		OtherText:            a.OtherText,
		Provenance:           a.Provenance,
		Outcome:              a.Outcome,
		DismissReason:        a.DismissReason,
		MatchedDefault:       a.MatchedDefault,
		AnsweredByUserID:     a.AnsweredByUserID,
		AnsweredByName:       answererDisplayNameWithLive(a, liveNames),
		InterpretedByAgentID: a.InterpretedByAgentID,
		SourceMessageID:      a.SourceMessageID,
		PreviousChoiceLabel:  previousChoiceLabel(a, d),
		PreviousOtherText:    previousOtherText(a, d),
	}
	if d != nil {
		item.RowID = d.ID
		item.Ref = d.Ref()
		item.PromptMessageID = d.MessageID
	}
	return item
}

// decisionResponseSetViewOf builds a set response's view from its answers,
// ordered by prompt creation time and position (read in prompts). When the
// batch spans multiple prompt messages, PromptMessageID on the envelope is
// left empty and each answer carries its own PromptMessageID.
func decisionResponseSetViewOf(as []*store.DecisionAnswer, prompts map[string]*store.Decision) DecisionResponseSetView {
	return decisionResponseSetViewOfWithLive(as, prompts, nil)
}

func decisionResponseSetViewOfWithLive(as []*store.DecisionAnswer, prompts map[string]*store.Decision, liveNames map[string]string) DecisionResponseSetView {
	sorted := append([]*store.DecisionAnswer(nil), as...)
	sort.SliceStable(sorted, func(i, j int) bool {
		di, dj := prompts[sorted[i].DecisionRowID], prompts[sorted[j].DecisionRowID]
		if di != nil && dj != nil && di.MessageID != dj.MessageID {
			if !di.CreatedAt.Equal(dj.CreatedAt) {
				return di.CreatedAt.Before(dj.CreatedAt)
			}
			return di.MessageID < dj.MessageID
		}
		pi, pj := 0, 0
		if di != nil {
			pi = di.Position
		}
		if dj != nil {
			pj = dj.Position
		}
		return pi < pj
	})
	v := DecisionResponseSetView{
		BatchID: sorted[0].BatchID,
		Comment: firstSetComment(sorted),
		Answers: make([]DecisionResponseSetAnswer, 0, len(sorted)),
	}
	multiPrompt := false
	for _, a := range sorted {
		item := decisionResponseSetAnswerOfWithLive(a, prompts[a.DecisionRowID], liveNames)
		if item.PromptMessageID != "" {
			if v.PromptMessageID == "" && !multiPrompt {
				v.PromptMessageID = item.PromptMessageID
			} else if v.PromptMessageID != item.PromptMessageID {
				v.PromptMessageID = ""
				multiPrompt = true
			}
		}
		v.Answers = append(v.Answers, item)
	}
	return v
}

// addDecisionHistoryViews fills the decision fields of a history page. They are
// omitted while web.decisions is off, so clients show the markdown body.
func (s *Server) addDecisionHistoryViews(ctx context.Context, resp *chatHistoryResponse) {
	if len(resp.Messages) == 0 || !s.experimentEnabled(experiments.Decisions) {
		return
	}
	msgs := make([]*store.Message, len(resp.Messages))
	for i := range resp.Messages {
		msgs[i] = &resp.Messages[i]
	}
	if prompts := s.decisionPromptViews(ctx, msgs); len(prompts) > 0 {
		resp.MessageDecisions = make(map[string][]DecisionView, len(prompts))
		for id, v := range prompts {
			resp.MessageDecisions[id] = v.Decisions
			if v.Intro != "" {
				if resp.MessageDecisionIntros == nil {
					resp.MessageDecisionIntros = map[string]string{}
				}
				resp.MessageDecisionIntros[id] = v.Intro
			}
			if resp.MessageDecisionAnswerModes == nil {
				resp.MessageDecisionAnswerModes = map[string]string{}
			}
			resp.MessageDecisionAnswerModes[id] = v.AnswerMode
		}
	}
	responses, sets := s.decisionResponseViews(ctx, msgs)
	if len(responses) > 0 {
		resp.MessageDecisionResponses = responses
	}
	if len(sets) > 0 {
		resp.MessageDecisionResponseSets = sets
	}
}

// decisionEventPayload is what a chat message event carries for a decision
// prompt or response. The handler that stores the message passes it to
// PublishUserMessage and the member fan-out (withDecisionEvent), so the
// event publisher needs no store.
type decisionEventPayload struct {
	Prompt      *DecisionPromptView
	Response    *DecisionResponseView
	ResponseSet *DecisionResponseSetView
}

// withDecisionEvent makes the chat events of a published message carry p.
func withDecisionEvent(p *decisionEventPayload) ChatEventOption {
	return func(o *chatEventOptions) { o.decision = p }
}

// decisionResponseEventOption returns the ChatEventOption carrying the
// DecisionResponseView or DecisionResponseSetView of msg when msg is a
// decision-response row and web.decisions is enabled; otherwise nil.
// Used by delivery-state SSE re-publishes (delivered / failed / unconfirmed)
// so follow-up events keep the compact decision-response view attached.
func (s *Server) decisionResponseEventOption(ctx context.Context, msg *store.Message) ChatEventOption {
	if s == nil || s.store == nil || msg == nil || msg.Type != messages.TypeDecisionResponse || !s.experimentEnabled(experiments.Decisions) {
		return nil
	}
	responses, sets := s.decisionResponseViews(ctx, []*store.Message{msg})
	if v, ok := responses[msg.ID]; ok {
		vCopy := v
		return withDecisionEvent(&decisionEventPayload{Response: &vCopy})
	}
	if v, ok := sets[msg.ID]; ok {
		vCopy := v
		return withDecisionEvent(&decisionEventPayload{ResponseSet: &vCopy})
	}
	return nil
}
