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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// threeDecisions is a set prompt (design choices v5): D234 recommends yes,
// the hub-numbered second decision has no recommended choice, ship-now
// recommends no.
const threeDecisions = `[{"id":"D234","question":"Ship the feature now?","choices":["yes","no"],"default":"yes"},{"question":"Which approach?","choices":[{"id":"a","label":"Extend"},{"id":"b","label":"New type"}]},{"id":"ship-now","question":"Deploy today?","choices":["yes","no"],"default":"no"}]`

// submitSet posts a set submit for prompt msgID as u.
func (f *decisionsFixture) submitSet(t *testing.T, u *store.User, msgID, idem string, pairs ...string) *httptest.ResponseRecorder {
	t.Helper()
	answers := []map[string]interface{}{}
	for i := 0; i+1 < len(pairs); i += 2 {
		answers = append(answers, map[string]interface{}{"decision_row_id": pairs[i], "choice_id": pairs[i+1]})
	}
	body := map[string]interface{}{"answers": answers}
	if idem != "" {
		body["idempotency_key"] = idem
	}
	return doRequestAsUser(t, f.srv, u, http.MethodPost, "/api/v1/decision-prompts/"+msgID+"/answers", body)
}

// sendSetToBob sends the three-decision prompt to bob and returns the
// response with its message id and rows.
func (f *decisionsFixture) sendSetToBob(t *testing.T) decisionSendResponse {
	t.Helper()
	resp := f.sendPromptToBob(t, threeDecisions, false)
	require.Len(t, resp.Decisions, 3)
	return resp
}

func decodeSetResponse(t *testing.T, rr *httptest.ResponseRecorder) DecisionSetAnswerResponse {
	t.Helper()
	var out DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out
}

// Criteria 19, 22 and 23: one submit records every row with one batch id,
// stores and delivers one decision-response listing every answer in position
// order with labels from the stored rows, marks the recommended choices,
// and carries the set metadata (not v4's per-decision keys).
func TestDecisionSetAnswer_RecordsAndDeliversOneResponse(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	before := len(f.dispatcher.getMessages())

	rr := f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)
	require.NotEmpty(t, out.BatchID)
	require.NotEmpty(t, out.ResponseMessageID)
	require.Len(t, out.Decisions, 3)
	for _, v := range out.Decisions {
		assert.Equal(t, store.DecisionStatusDecided, v.Status)
		require.NotNil(t, v.Decision)
		assert.Equal(t, out.BatchID, v.Decision.BatchID)
		assert.Equal(t, out.ResponseMessageID, v.Decision.ResponseMessageID)
	}
	assert.True(t, out.Decisions[0].Decision.MatchedDefault, "D234 answered yes, its recommended choice")
	assert.False(t, out.Decisions[1].Decision.MatchedDefault, "no recommended choice")
	assert.False(t, out.Decisions[2].Decision.MatchedDefault, "ship-now answered yes against its recommended no")

	ctx := context.Background()
	m, err := f.store.GetMessage(ctx, out.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, messages.TypeDecisionResponse, m.Type)
	assert.Contains(t, m.Msg, "answered 3 decisions: D234 yes · 1 Extend · ship-now yes")

	sent := f.dispatcher.getMessages()[before:]
	require.Len(t, sent, 1, "one delivery for the whole set")
	sm := sent[0].structured
	require.NotNil(t, sm)
	assert.Equal(t, messages.TypeDecisionResponse, sm.Type)
	lines := strings.Split(sm.Msg, "\n")
	require.Len(t, lines, 4, sm.Msg)
	assert.Equal(t, "[decision-response] 3 decisions answered by "+f.bob.Email+" (prompt "+resp.MessageID+")", lines[0])
	assert.Equal(t, `D234 v1 ("Ship the feature now?") answer=yes (choice 1, recommended)`, lines[1])
	assert.Equal(t, `1 v1 ("Which approach?") answer=Extend (choice a)`, lines[2])
	assert.Equal(t, `ship-now v1 ("Deploy today?") answer=yes (choice 1)`, lines[3])
	assert.Equal(t, out.BatchID, sm.Metadata[messages.MetadataDecisionBatch])
	assert.Equal(t, "D234@1=1,1@1=a,ship-now@1=1", sm.Metadata[messages.MetadataDecisionAnswers])
	assert.Empty(t, sm.Metadata[messages.MetadataDecisionKey], "v4's per-decision keys are not set on a set response")
}

// Criterion 22: labels come from the stored rows even when the client sends
// its own.
func TestDecisionSetAnswer_LabelsFromStoredRows(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	body := map[string]interface{}{"answers": []map[string]interface{}{
		{"decision_row_id": r[0].RowID, "choice_id": "1", "label": "HACKED"},
		{"decision_row_id": r[1].RowID, "choice_id": "a", "choice_label": "HACKED"},
		{"decision_row_id": r[2].RowID, "choice_id": "2"},
	}}
	rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+resp.MessageID+"/answers", body)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)
	assert.Equal(t, "yes", out.Decisions[0].Decision.Label)
	assert.Equal(t, "Extend", out.Decisions[1].Decision.Label)
	assert.True(t, out.Decisions[2].Decision.MatchedDefault, "ship-now answered no, its recommended choice")
}

// Criterion 19: a set that differs from the actionable set is 409 with fresh
// views and a reason per row; nothing is stored and nothing is sent.
func TestDecisionSetAnswer_ChangedSet409(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	before := len(f.dispatcher.getMessages())

	rr := f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "1", r[1].RowID, "a")
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	code, details := errorCodeAndDetails(t, rr)
	assert.Equal(t, ErrCodeAnswerSetChanged, code)
	reasons, ok := details["reasons"].(map[string]interface{})
	require.True(t, ok, rr.Body.String())
	assert.Equal(t, map[string]interface{}{r[2].RowID: store.AnswerSetReasonMissing}, reasons)
	views, ok := details["decisions"].([]interface{})
	require.True(t, ok)
	assert.Len(t, views, 3, "every fresh view of the prompt")

	ctx := context.Background()
	for _, d := range r {
		got, err := f.store.GetDecision(ctx, d.RowID)
		require.NoError(t, err)
		assert.Empty(t, got.Answers, "nothing stored")
	}
	assert.Len(t, f.dispatcher.getMessages(), before, "nothing sent")
}

// Criterion 24: of two set submits one wins and the other gets 409; after an
// --update repost of one key the old prompt's remaining decisions submit as
// a smaller set.
func TestDecisionSetAnswer_SecondSubmitAndSmallerSet(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	rr := f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	rr = f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "2", r[1].RowID, "b", r[2].RowID, "2")
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	code, details := errorCodeAndDetails(t, rr)
	assert.Equal(t, ErrCodeAnswerSetChanged, code)
	reasons := details["reasons"].(map[string]interface{})
	for _, d := range r {
		assert.Equal(t, store.AnswerSetReasonDecided, reasons[d.RowID])
	}

	g := newDecisionsFixture(t)
	set := g.sendSetToBob(t)
	s := set.Decisions
	g.sendPromptToBob(t, `[{"id":"ship-now","question":"Deploy today, really?","choices":["yes","no"]}]`, true)
	rr = g.submitSet(t, g.bob, set.MessageID, "", s[0].RowID, "1", s[1].RowID, "b")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)
	require.Len(t, out.Decisions, 3)
	assert.Equal(t, store.DecisionStatusReplaced, out.Decisions[2].Status)
}

// Criterion 20: shape errors are 400; a replay with the same body returns the
// recorded set, and the same key with another body is 422.
func TestDecisionSetAnswer_ShapeAndIdempotency(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	other := f.sendPromptToBob(t, `[{"id":"E1","question":"Other?","choices":["yes","no"]},{"id":"E2","question":"Other two?","choices":["yes","no"]}]`, false)

	for name, pairs := range map[string][]string{
		"empty":          nil,
		"duplicate row":  {r[0].RowID, "1", r[0].RowID, "2", r[1].RowID, "a", r[2].RowID, "1"},
		"row not in M":   {r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1", other.Decisions[0].RowID, "1"},
		"unknown choice": {r[0].RowID, "1", r[1].RowID, "z", r[2].RowID, "1"},
	} {
		rr := f.submitSet(t, f.bob, resp.MessageID, "", pairs...)
		assert.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
	}

	pairs := []string{r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "2"}
	first := f.submitSet(t, f.bob, resp.MessageID, "k1", pairs...)
	require.Equal(t, http.StatusOK, first.Code, "body: %s", first.Body.String())
	// The 200's wire keys are camelCase (design §6, Q9), like the single
	// endpoint's; the struct round-trip below does not depend on the tags.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &raw))
	assert.Contains(t, raw, "responseMessageId")
	assert.Contains(t, raw, "batchId")
	assert.NotContains(t, raw, "response_message_id")
	assert.NotContains(t, raw, "batch_id")
	again := f.submitSet(t, f.bob, resp.MessageID, "k1", pairs...)
	require.Equal(t, http.StatusOK, again.Code, "body: %s", again.Body.String())
	a, b := decodeSetResponse(t, first), decodeSetResponse(t, again)
	assert.True(t, b.Replayed)
	assert.Equal(t, a.BatchID, b.BatchID)
	assert.Equal(t, a.ResponseMessageID, b.ResponseMessageID)

	rr := f.submitSet(t, f.bob, resp.MessageID, "k1", r[0].RowID, "2", r[1].RowID, "a", r[2].RowID, "2")
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, ErrCodeIdempotencyMismatch, errorCode(t, rr))
}

// Criterion 20: an outsider gets 404; an agent, a visitor and a token get
// 403 (the token and a federated user the session-only refusal); with the
// flag off the endpoint is 404.
func TestDecisionSetAnswer_Authorization(t *testing.T) {
	f := newDecisionsFixture(t)
	_, res := f.topicPrompt(t, threeDecisions, false)
	msg := res.Decisions[0]
	d, err := f.store.GetDecision(context.Background(), msg.RowID)
	require.NoError(t, err)
	promptID := d.MessageID
	path := "/api/v1/decision-prompts/" + promptID + "/answers"
	body := map[string]interface{}{"answers": []map[string]interface{}{{"decision_row_id": msg.RowID, "choice_id": "1"}}}

	rr := doRequestAsUser(t, f.srv, f.outsider, http.MethodPost, path, body)
	assert.Equal(t, http.StatusNotFound, rr.Code, "outsider: %s", rr.Body.String())

	uat := NewScopedUserIdentity(authUser(f.bob), f.project.ID, []string{"project:read"})
	federated := NewFederatedUserIdentity("https://issuer.choices.test", "choices-fed", f.bob.Email, "Fed Bob", "member", nil)
	visitor := NewVisitorIdentity(tid("choices-visitor"), "https://issuer.choices.test", "choices-visitor", "visitor@choices.test", "Visitor")
	for name, id := range map[string]Identity{"user access token": uat, "federated user": federated, "visitor": visitor} {
		rec := requestAsIdentity(t, f.srv, id, http.MethodPost, path, body)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
		_, details := errorCodeAndDetails(t, rec)
		if name != "visitor" {
			assert.Equal(t, string(authzop.ReasonInteractiveState), details["reason"], name)
			assert.Equal(t, "session_required", details["credential"], name)
		}
	}
	agentReq := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"answers":[{"decision_row_id":"`+msg.RowID+`","choice_id":"1"}]}`))
	agentReq.Header.Set("Content-Type", "application/json")
	agentRec := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(agentRec, agentReq.WithContext(agentCtx(agentReq.Context(), f.agent)))
	assert.Equal(t, http.StatusForbidden, agentRec.Code, "agent: %s", agentRec.Body.String())

	setDecisionsExperiment(t, f.srv, false)
	rr = doRequestAsUser(t, f.srv, f.bob, http.MethodPost, path, body)
	assert.Equal(t, http.StatusNotFound, rr.Code, "flag off: %s", rr.Body.String())
}

// Criterion 21: the per-decision endpoint refuses any row of a set with 409
// batch_required, naming the prompt and the rows the caller may answer.
func TestDecisionAnswer_BatchRequired(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendPromptToBob(t, twoDecisions, false)
	rr := f.answer(t, f.bob, resp.Decisions[0].RowID, map[string]interface{}{"choice_id": "1"})
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	code, details := errorCodeAndDetails(t, rr)
	assert.Equal(t, ErrCodeBatchRequired, code)
	assert.Equal(t, resp.MessageID, details["promptMessageId"])
	actionable, ok := details["actionable"].([]interface{})
	require.True(t, ok, rr.Body.String())
	assert.Len(t, actionable, 2)
	d, err := f.store.GetDecision(context.Background(), resp.Decisions[0].RowID)
	require.NoError(t, err)
	assert.Empty(t, d.Answers)
}

// Criterion 22: a set whose every row is a confirm of the user's own
// interpreted answers is logged and not delivered.
func TestDecisionSetAnswer_AllConfirmNotDelivered(t *testing.T) {
	f := newDecisionsFixture(t)
	_, res := f.topicPrompt(t, twoDecisions, false)
	// Each row's own first choice: D234 has 1 and 2, the second decision a and b.
	f.recordInterpreted(t, f.alice, res.Decisions[0].RowID, "1")
	f.recordInterpreted(t, f.alice, res.Decisions[1].RowID, "a")
	row, err := f.store.GetDecision(context.Background(), res.Decisions[0].RowID)
	require.NoError(t, err)
	before := len(f.dispatcher.getMessages())

	rr := f.submitSet(t, f.alice, row.MessageID, "", res.Decisions[0].RowID, "1", res.Decisions[1].RowID, "a")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)
	for _, v := range out.Decisions {
		require.NotNil(t, v.Decision)
		assert.Equal(t, store.DecisionOutcomeConfirm, v.Decision.Outcome)
	}
	assert.Len(t, f.dispatcher.getMessages(), before, "an all-confirm set is not delivered")
	m, err := f.store.GetMessage(context.Background(), out.ResponseMessageID)
	require.NoError(t, err, "it is still logged")
	assert.Equal(t, messages.TypeDecisionResponse, m.Type)
}

// Criterion 18 and design v5 5.2: history marks set and single prompts, and
// a set's response row carries decisionResponseSet; with the flag off both
// are omitted.
func TestDecisionsHistory_AnswerModeAndResponseSet(t *testing.T) {
	f := newDecisionsFixture(t)
	setMsg, setRes := f.topicPrompt(t, threeDecisions, false)
	singleMsg, _ := f.topicPrompt(t, `[{"id":"solo","question":"Alone?","choices":["yes","no"]}]`, false)
	rows := setRes.Decisions
	rr := f.submitSet(t, f.bob, setMsg.ID, "", rows[0].RowID, "1", rows[1].RowID, "a", rows[2].RowID, "2")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)

	history := func() chatHistoryResponse {
		rec := doRequestAsUser(t, f.srv, f.bob, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var h chatHistoryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &h))
		return h
	}
	h := history()
	assert.Equal(t, DecisionAnswerModeSet, h.MessageDecisionAnswerModes[setMsg.ID])
	assert.Equal(t, DecisionAnswerModeSingle, h.MessageDecisionAnswerModes[singleMsg.ID])
	crs, ok := h.MessageDecisionResponseSets[out.ResponseMessageID]
	require.True(t, ok)
	assert.Equal(t, setMsg.ID, crs.PromptMessageID)
	assert.Equal(t, out.BatchID, crs.BatchID)
	require.Len(t, crs.Answers, 3)
	assert.Equal(t, "D234", crs.Answers[0].Key, "position order")
	assert.True(t, crs.Answers[2].MatchedDefault, "ship-now answered no, its recommended choice")
	assert.Equal(t, store.DecisionOutcomeAnswer, crs.Answers[1].Outcome)
	_, single := h.MessageDecisionResponses[out.ResponseMessageID]
	assert.False(t, single, "a set response is not a one-click response")

	setDecisionsExperiment(t, f.srv, false)
	h = history()
	assert.Nil(t, h.MessageDecisionAnswerModes)
	assert.Nil(t, h.MessageDecisionResponseSets)
}

// The idempotency key is scoped to the user and the prompt: in a group
// topic, bob reusing alice's key gets the state result (409, the rows are
// decided), not 422.
func TestDecisionSetAnswer_IdempotencyKeyScopedToUser(t *testing.T) {
	f := newDecisionsFixture(t)
	msg, res := f.topicPrompt(t, threeDecisions, false)
	r := res.Decisions
	rr := f.submitSet(t, f.alice, msg.ID, "k", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	rr = f.submitSet(t, f.bob, msg.ID, "k", r[0].RowID, "2", r[1].RowID, "b", r[2].RowID, "2")
	require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, ErrCodeAnswerSetChanged, errorCode(t, rr))
}

// Criterion 24: concurrent set submits of one prompt have exactly one
// winner: one 200, the rest 409 answer_set_changed, one batch, one response
// message and one delivery.
func TestDecisionSetAnswer_ConcurrentOneWinner(t *testing.T) {
	f := newDecisionsFixture(t)
	msg, res := f.topicPrompt(t, threeDecisions, false)
	r := res.Decisions
	before := len(f.dispatcher.getMessages())

	const n = 4
	var wg sync.WaitGroup
	codes := make([]int, n)
	errCodes := make([]string, n)
	// A start barrier: every goroutine waits until all are spawned, so the
	// submits really overlap.
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			u := []*store.User{f.alice, f.bob}[i%2]
			choice := []string{"1", "2"}[i%2]
			second := []string{"a", "b"}[i%2]
			rec := f.submitSet(t, u, msg.ID, "", r[0].RowID, choice, r[1].RowID, second, r[2].RowID, choice)
			codes[i] = rec.Code
			if rec.Code != http.StatusOK {
				var body struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				errCodes[i] = body.Error.Code
			}
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if c == http.StatusOK {
			ok++
			continue
		}
		assert.Equal(t, http.StatusConflict, c, "codes %v", codes)
		assert.Equal(t, ErrCodeAnswerSetChanged, errCodes[i], "codes %v", codes)
	}
	assert.Equal(t, 1, ok, "codes %v", codes)

	ctx := context.Background()
	batches := map[string]bool{}
	responses := map[string]bool{}
	for _, d := range r {
		got, err := f.store.GetDecision(ctx, d.RowID)
		require.NoError(t, err)
		require.Len(t, got.Answers, 1, "one answer per row")
		batches[got.Answers[0].BatchID] = true
		responses[got.Answers[0].ResponseMessageID] = true
	}
	assert.Len(t, batches, 1, "one batch")
	assert.Len(t, responses, 1, "one response message")
	assert.Len(t, f.dispatcher.getMessages(), before+1, "one delivery")
}

// Design v5 5.2: decision.updated is published once per answered row, in
// position order, and the response row's chat event carries
// decisionResponseSet.
func TestDecisionSetAnswer_PublishesUpdatesAndResponseSet(t *testing.T) {
	f := newDecisionsFixture(t)
	resp := f.sendSetToBob(t)
	r := resp.Decisions
	updates, unsubUpdates := f.srv.events.Subscribe("user." + f.bob.ID + ".chat.decision.updated")
	defer unsubUpdates()
	chat, unsubChat := f.srv.events.Subscribe("user." + f.bob.ID + ".chat.dm")
	defer unsubChat()

	rr := f.submitSet(t, f.bob, resp.MessageID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "2")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)

	evts := collectEvents(updates)
	require.Len(t, evts, 3, "one decision.updated per row")
	for i, e := range evts {
		var got struct {
			Decision DecisionView `json:"decision"`
		}
		require.NoError(t, json.Unmarshal(e.Data, &got))
		assert.Equal(t, r[i].RowID, got.Decision.RowID, "position order")
		assert.Equal(t, store.DecisionStatusDecided, got.Decision.Status)
	}

	var set *DecisionResponseSetView
	for _, e := range collectEvents(chat) {
		var evt UserMessageEvent
		require.NoError(t, json.Unmarshal(e.Data, &evt))
		if evt.ID == out.ResponseMessageID {
			set = evt.DecisionResponseSet
		}
	}
	require.NotNil(t, set, "the response row's chat event carries decisionResponseSet")
	assert.Equal(t, out.BatchID, set.BatchID)
	assert.Equal(t, resp.MessageID, set.PromptMessageID)
	require.Len(t, set.Answers, 3)
	assert.Equal(t, "D234", set.Answers[0].Key)
}

// The remaining set outcomes over HTTP: a mixed set's delivery lines, the
// replaced and not_recorded_answerer reasons, MESSAGE_DENIED, and a chat
// reader without send rights.
func TestDecisionSetAnswer_Outcomes(t *testing.T) {
	ctx := context.Background()
	t.Run("mixed set delivery lines", func(t *testing.T) {
		f := newDecisionsFixture(t)
		msg, res := f.topicPrompt(t, threeDecisions, false)
		r := res.Decisions
		f.recordInterpreted(t, f.alice, r[0].RowID, "1")
		f.recordInterpreted(t, f.alice, r[1].RowID, "a")
		before := len(f.dispatcher.getMessages())
		rr := f.submitSet(t, f.alice, msg.ID, "", r[0].RowID, "1", r[1].RowID, "b", r[2].RowID, "2")
		require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
		sent := f.dispatcher.getMessages()[before:]
		require.Len(t, sent, 1)
		text := sent[0].structured.Msg
		assert.Contains(t, text, `D234 v1 ("Ship the feature now?") answer=yes (choice 1, recommended, confirmed)`)
		assert.Contains(t, text, `answer=New type (choice b, overriding interpreted answer Extend)`)
		assert.Contains(t, text, `ship-now v1 ("Deploy today?") answer=no (choice 2, recommended)`)
	})
	t.Run("replaced row", func(t *testing.T) {
		f := newDecisionsFixture(t)
		msg, res := f.topicPrompt(t, threeDecisions, false)
		r := res.Decisions
		f.topicPrompt(t, `[{"id":"ship-now","question":"Deploy today, really?","choices":["yes","no"]}]`, true)
		before := len(f.dispatcher.getMessages())
		rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
		require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
		_, details := errorCodeAndDetails(t, rr)
		assert.Equal(t, store.AnswerSetReasonReplaced, details["reasons"].(map[string]interface{})[r[2].RowID])
		for _, d := range r {
			got, err := f.store.GetDecision(ctx, d.RowID)
			require.NoError(t, err)
			assert.Empty(t, got.Answers, "nothing stored")
		}
		assert.Len(t, f.dispatcher.getMessages(), before, "nothing sent")
	})
	t.Run("another user's interpreted row", func(t *testing.T) {
		f := newDecisionsFixture(t)
		msg, res := f.topicPrompt(t, threeDecisions, false)
		r := res.Decisions
		f.recordInterpreted(t, f.alice, r[0].RowID, "1")
		before := len(f.dispatcher.getMessages())
		rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
		require.Equal(t, http.StatusConflict, rr.Code, "body: %s", rr.Body.String())
		_, details := errorCodeAndDetails(t, rr)
		assert.Equal(t, store.AnswerSetReasonNotRecordedAnswerer, details["reasons"].(map[string]interface{})[r[0].RowID])
		for i, d := range r {
			got, err := f.store.GetDecision(ctx, d.RowID)
			require.NoError(t, err)
			want := 0
			if i == 0 {
				want = 1 // alice's interpreted answer only
			}
			assert.Len(t, got.Answers, want, "nothing stored")
		}
		assert.Len(t, f.dispatcher.getMessages(), before, "nothing sent")
	})
	t.Run("asker takes no messages", func(t *testing.T) {
		f := newDecisionsFixture(t)
		msg, res := f.topicPrompt(t, threeDecisions, false)
		r := res.Decisions
		agent, err := f.store.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		agent.MessageMode = store.MessageModeNone
		require.NoError(t, f.store.UpdateAgent(ctx, agent))
		rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
		require.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
		assert.Equal(t, ErrCodeMessageDenied, errorCode(t, rr))
		d, err := f.store.GetDecision(ctx, r[0].RowID)
		require.NoError(t, err)
		assert.Empty(t, d.Answers, "nothing stored")
	})
	t.Run("chat reader", func(t *testing.T) {
		f := newDecisionsFixture(t)
		msg, res := f.topicPrompt(t, threeDecisions, false)
		r := res.Decisions
		f.makeChatReader(t, f.bob)
		rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
		assert.Equal(t, http.StatusForbidden, rr.Code, "a reader may read the thread but not post in it: %s", rr.Body.String())
		assert.Equal(t, ErrCodeChatPostDenied, errorCode(t, rr))
		d, err := f.store.GetDecision(ctx, r[0].RowID)
		require.NoError(t, err)
		assert.Empty(t, d.Answers)
	})
}

// askerFaultStore fails GetAgent for one agent id while its switch is
// armed, and counts those armed lookups; every other call delegates.
type askerFaultStore struct {
	store.Store
	fault   *storeFaultSwitch
	agentID string
	hits    atomic.Int32
}

var errAskerLookupFault = errors.New("injected asker lookup fault")

func (s *askerFaultStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if s.fault.Active() && id == s.agentID {
		s.hits.Add(1)
		return nil, errAskerLookupFault
	}
	return s.Store.GetAgent(ctx, id)
}

// newAskerFaultFixture is a choices fixture whose store fails the asking
// agent's lookup once armed (installed before the audited setup).
func newAskerFaultFixture(t *testing.T) (*decisionsFixture, *askerFaultStore, *storeFaultSwitch) {
	t.Helper()
	srv, s, alice, bob, project, wrapped, fault := setupDemoPolicyTestWithFault(t, func(inner store.Store, f *storeFaultSwitch) *askerFaultStore {
		return &askerFaultStore{Store: inner, fault: f}
	})
	f := newDecisionsFixtureOn(t, srv, s, alice, bob, project)
	wrapped.agentID = f.agent.ID
	return f, wrapped, fault
}

// A deleted asker (design choices v4: answers are still recorded, and
// dispatch follows the undeliverable semantics): the set is recorded
// (200), its one response row is stored failed, and nothing is sent.
func TestDecisionSetAnswer_AskerGoneRecordsWithoutDelivery(t *testing.T) {
	f := newDecisionsFixture(t)
	ctx := context.Background()
	msg, res := f.topicPrompt(t, threeDecisions, false)
	r := res.Decisions
	require.NoError(t, f.store.DeleteAgent(ctx, f.agent.ID))
	before := len(f.dispatcher.getMessages())

	rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)
	for _, d := range r {
		got, err := f.store.GetDecision(ctx, d.RowID)
		require.NoError(t, err)
		require.Len(t, got.Answers, 1, "the answer is recorded")
		assert.Equal(t, out.BatchID, got.Answers[0].BatchID)
	}
	m, err := f.store.GetMessage(ctx, out.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, messages.TypeDecisionResponse, m.Type)
	assert.Equal(t, store.MessageDispatchFailed, m.DispatchState)
	assert.Len(t, f.dispatcher.getMessages(), before, "nothing is sent to a gone asker")
	// Positive control for assertNoDecisionResponse: the same thread filter
	// finds this one response row.
	rows, err := f.store.ListMessages(ctx, store.MessageFilter{ConversationID: testConvIDForKey(t, f.store, f.project.ID, f.topicID), Type: messages.TypeDecisionResponse}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, rows.Items, 1, "control: the thread filter sees the stored response row")
}

// A store fault on the asker lookup that is not "not found" ends the
// submit with an error response before anything is recorded (500 for this
// untyped fault): no answer, no response row, nothing sent, and no
// messaging check skipped.
func TestDecisionSetAnswer_AskerLookupFaultRecordsNothing(t *testing.T) {
	f, wrapped, fault := newAskerFaultFixture(t)
	ctx := context.Background()
	msg, res := f.topicPrompt(t, threeDecisions, false)
	r := res.Decisions
	before := len(f.dispatcher.getMessages())

	fault.Arm()
	rr := f.submitSet(t, f.bob, msg.ID, "", r[0].RowID, "1", r[1].RowID, "a", r[2].RowID, "1")
	require.Equal(t, http.StatusInternalServerError, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, ErrCodeInternalError, errorCode(t, rr))
	assert.Equal(t, int32(1), wrapped.hits.Load(), "the asker lookup was reached once")
	for _, d := range r {
		got, err := f.store.GetDecision(ctx, d.RowID)
		require.NoError(t, err)
		assert.Empty(t, got.Answers, "nothing stored")
	}
	assert.Len(t, f.dispatcher.getMessages(), before, "nothing sent")
	f.assertNoDecisionResponse(t)
}

// The per-decision endpoint (one-decision prompt) gets the same handling:
// a non-not-found asker lookup fault is an error response (500 for this
// untyped fault) with nothing recorded or sent. The gone-asker case is
// TestDecisionAnswer_AskerGoneStoresFailedResponse.
func TestDecisionAnswer_AskerLookupFaultRecordsNothing(t *testing.T) {
	f, wrapped, fault := newAskerFaultFixture(t)
	ctx := context.Background()
	_, res := f.topicPrompt(t, oneDecision, false)
	row := res.Decisions[0].RowID
	before := len(f.dispatcher.getMessages())

	fault.Arm()
	rr := f.answer(t, f.bob, row, map[string]interface{}{"choice_id": "1"})
	require.Equal(t, http.StatusInternalServerError, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, ErrCodeInternalError, errorCode(t, rr))
	assert.Equal(t, int32(1), wrapped.hits.Load(), "the asker lookup was reached once")
	got, err := f.store.GetDecision(ctx, row)
	require.NoError(t, err)
	assert.Empty(t, got.Answers, "nothing stored")
	assert.Len(t, f.dispatcher.getMessages(), before, "nothing sent")
	f.assertNoDecisionResponse(t)
}

// assertNoDecisionResponse checks that the fixture's topic thread holds no
// decision-response message.
func (f *decisionsFixture) assertNoDecisionResponse(t *testing.T) {
	t.Helper()
	rows, err := f.store.ListMessages(context.Background(), store.MessageFilter{ConversationID: testConvIDForKey(t, f.store, f.project.ID, f.topicID), Type: messages.TypeDecisionResponse}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, rows.Items, "no decision-response row is stored")
}

// ptone/scion#7775: DecisionResponseSetView carries answerer identity,
// outcome, per-answer promptMessageId, and previousChoiceLabel on both live
// SSE and history reloads, and omits top-level promptMessageId when answers
// span multiple prompts.
func TestDecisionResponseSetView_AttributionAndOutcomes(t *testing.T) {
	f := newDecisionsFixture(t)
	chat, unsub := f.srv.events.Subscribe("project." + f.project.ID + ".chat.message")
	defer unsub()

	msg, res := f.topicPrompt(t, threeDecisions, false)
	r := res.Decisions
	// Row 0 interpreted as "1" ("yes"), row 1 interpreted as "a" ("Extend"), row 2 pending.
	f.recordInterpreted(t, f.alice, r[0].RowID, "1")
	f.recordInterpreted(t, f.alice, r[1].RowID, "a")

	// Alice submits: confirm row 0 ("1"), override row 1 ("b" = "New type"), answer row 2 ("2" = "no").
	rr := f.submitSet(t, f.alice, msg.ID, "", r[0].RowID, "1", r[1].RowID, "b", r[2].RowID, "2")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	out := decodeSetResponse(t, rr)

	var liveSet *DecisionResponseSetView
	for _, e := range collectEvents(chat) {
		var evt UserMessageEvent
		require.NoError(t, json.Unmarshal(e.Data, &evt))
		if evt.ID == out.ResponseMessageID {
			liveSet = evt.DecisionResponseSet
		}
	}
	require.NotNil(t, liveSet, "live SSE carries decisionResponseSet")

	rec := doRequestAsUser(t, f.srv, f.bob, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var h chatHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &h))
	histSet, ok := h.MessageDecisionResponseSets[out.ResponseMessageID]
	require.True(t, ok, "history carries decisionResponseSet")

	for source, set := range map[string]DecisionResponseSetView{"live": *liveSet, "history": histSet} {
		assert.Equal(t, msg.ID, set.PromptMessageID, source)
		require.Len(t, set.Answers, 3, source)
		for i, a := range set.Answers {
			assert.Equal(t, f.alice.ID, a.AnsweredByUserID, "%s[%d]", source, i)
			assert.Equal(t, f.alice.DisplayName, a.AnsweredByName, "%s[%d]", source, i)
			assert.Equal(t, msg.ID, a.PromptMessageID, "%s[%d]", source, i)
		}
		assert.Equal(t, store.DecisionOutcomeConfirm, set.Answers[0].Outcome, source)
		assert.Empty(t, set.Answers[0].PreviousChoiceLabel, source)

		assert.Equal(t, store.DecisionOutcomeOverride, set.Answers[1].Outcome, source)
		assert.Equal(t, "New type", set.Answers[1].Label, source)
		assert.Equal(t, "Extend", set.Answers[1].PreviousChoiceLabel, source)

		assert.Equal(t, store.DecisionOutcomeAnswer, set.Answers[2].Outcome, source)
		assert.Empty(t, set.Answers[2].PreviousChoiceLabel, source)
	}

	// Set prompt DecisionViews carry PreviousChoiceLabel on both immediate
	// submit and history reload.
	for source, decs := range map[string][]DecisionView{
		"submit":  out.Decisions,
		"history": h.MessageDecisions[msg.ID],
	} {
		require.Len(t, decs, 3, source)
		require.NotNil(t, decs[0].Decision, source)
		assert.Empty(t, decs[0].Decision.PreviousChoiceLabel, source)
		require.NotNil(t, decs[1].Decision, source)
		assert.Equal(t, "Extend", decs[1].Decision.PreviousChoiceLabel, source)
		require.NotNil(t, decs[2].Decision, source)
		assert.Empty(t, decs[2].Decision.PreviousChoiceLabel, source)
	}

	// Multi-prompt interpreted batch omits top-level promptMessageId while
	// keeping per-answer promptMessageId, interpretedByAgentId, and sourceMessageId.
	prompts := map[string]*store.Decision{
		"row-a": {ID: "row-a", MessageID: "prompt-1", AskerAgentID: f.agent.ID, Key: "K1", Position: 0},
		"row-b": {ID: "row-b", MessageID: "prompt-2", AskerAgentID: f.agent.ID, Key: "K2", Position: 1},
	}
	multi := decisionResponseSetViewOf([]*store.DecisionAnswer{
		{
			DecisionRowID: "row-a", AskerAgentID: f.agent.ID, Key: "K1", Version: 1,
			ChoiceID: "1", ChoiceLabel: "Yes", Provenance: store.DecisionProvenanceAgentInterpreted,
			Outcome: store.DecisionOutcomeAnswer, BatchID: "batch-multi",
			AnsweredByUserID: f.alice.ID, AnsweredByName: f.alice.DisplayName,
			InterpretedByAgentID: f.agent.ID, SourceMessageID: "src-1",
		},
		{
			DecisionRowID: "row-b", AskerAgentID: f.agent.ID, Key: "K2", Version: 1,
			ChoiceID: "2", ChoiceLabel: "No", Provenance: store.DecisionProvenanceAgentInterpreted,
			Outcome: store.DecisionOutcomeAnswer, BatchID: "batch-multi",
			AnsweredByUserID: f.alice.ID, AnsweredByName: f.alice.DisplayName,
			InterpretedByAgentID: f.agent.ID, SourceMessageID: "src-1",
		},
	}, prompts)
	assert.Empty(t, multi.PromptMessageID)
	rawJSON, err := json.Marshal(multi)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), `"promptMessageId":""`)
	require.Len(t, multi.Answers, 2)
	assert.Equal(t, "prompt-1", multi.Answers[0].PromptMessageID)
	assert.Equal(t, "prompt-2", multi.Answers[1].PromptMessageID)
	assert.Equal(t, f.agent.ID, multi.Answers[0].InterpretedByAgentID)
	assert.Equal(t, "src-1", multi.Answers[0].SourceMessageID)
}

// P2 (ptone/scion#8153, design-8146 §4.3, §4.5, §7, acceptance 5, 6, 9, 10):
// Multi-decision prompt with allow_other on a subset of rows, per-row validation
// and atomicity, idempotency replay 200 vs 422 mismatch on different other_text,
// exact agent-delivered set lines + decision_answers metadata (no free text),
// stored fallback neutralization/escaping, live SSE + history otherText, and no
// mention fan-out.
func TestDecisionSetAnswer_AllowOther_EndToEnd(t *testing.T) {
	f := newDecisionsFixture(t)
	ctx := context.Background()

	// Add a bystander agent to prove @bystander-bot inside other_text triggers zero fan-out.
	bystander := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "bystander-bot",
		Name:            "bystander-bot",
		ProjectID:       f.project.ID,
		RuntimeBrokerID: f.agent.RuntimeBrokerID,
		OwnerID:         f.agent.OwnerID,
		Phase:           "running",
		Activity:        "idle",
		MessageMode:     f.agent.MessageMode,
	}
	require.NoError(t, f.store.CreateAgent(ctx, bystander))

	chat, unsub := f.srv.events.Subscribe("project." + f.project.ID + ".chat.message")
	defer unsub()

	promptMsg, promptRes := f.topicPrompt(t, `[
		{
			"id": "region",
			"question": "Which region for the canary?",
			"choices": ["us-central1", "europe-west1"],
			"default": "us-central1",
			"allow_other": {"label": "Another region", "placeholder": "e.g. europe-west4"}
		},
		{
			"id": "notify",
			"question": "Notify the release channel?",
			"choices": ["Yes", "No"]
		},
		{
			"id": "proceed",
			"question": "Tag v0.9 now?",
			"choices": ["Yes"],
			"allow_other": "Something else"
		}
	]`, false)
	require.Len(t, promptRes.Decisions, 3)
	r0, r1, r2 := promptRes.Decisions[0].RowID, promptRes.Decisions[1].RowID, promptRes.Decisions[2].RowID

	assert.Contains(t, promptMsg.Msg, "  - Another region — *your own answer, in words*\n")
	assert.Contains(t, promptMsg.Msg, "  - Something else — *your own answer, in words*\n")

	postSet := func(idem string, items []map[string]interface{}) *httptest.ResponseRecorder {
		body := map[string]interface{}{"answers": items}
		if idem != "" {
			body["idempotency_key"] = idem
		}
		return doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", body)
	}

	// 1. Per-row validation failures refuse the entire set atomically.
	validationCases := []struct {
		name      string
		items     []map[string]interface{}
		wantField string
		wantCode  string
	}{
		{
			name: "$other on row without allow_other",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": "1"},
				{"decision_row_id": r1, "choice_id": messages.ChoiceIDOther, "other_text": "custom"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[1].choice_id",
			wantCode:  ErrCodeInvalidChoice,
		},
		{
			name: "missing other_text on $other row",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "   "},
				{"decision_row_id": r1, "choice_id": "1"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[0].other_text",
			wantCode:  messages.DecisionErrRequired,
		},
		{
			name: "other_text with fixed choice",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": "1", "other_text": "unexpected"},
				{"decision_row_id": r1, "choice_id": "1"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[0].other_text",
			wantCode:  messages.DecisionErrNotAllowed,
		},
		{
			name: "newline in other_text",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "line1\nline2"},
				{"decision_row_id": r1, "choice_id": "1"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[0].other_text",
			wantCode:  messages.DecisionErrInvalid,
		},
		{
			name: "too long other_text (201 runes)",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": strings.Repeat("é", 201)},
				{"decision_row_id": r1, "choice_id": "1"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[0].other_text",
			wantCode:  messages.DecisionErrTooLong,
		},
		{
			name: "generic $ sentinel still refused",
			items: []map[string]interface{}{
				{"decision_row_id": r0, "choice_id": messages.ChoiceIDDismissed},
				{"decision_row_id": r1, "choice_id": "1"},
				{"decision_row_id": r2, "choice_id": "1"},
			},
			wantField: "answers[0].choice_id",
		},
	}
	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			rr := postSet("", tc.items)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			code, details := errorCodeAndDetails(t, rr)
			assert.Equal(t, ErrCodeValidationError, code)
			assert.Equal(t, tc.wantField, details["field"])
			if tc.wantCode != "" {
				assert.Equal(t, tc.wantCode, details["code"])
			}
			for _, id := range []string{r0, r1, r2} {
				d, err := f.store.GetDecision(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, store.DecisionStatusPending, d.Status)
				assert.Empty(t, d.Answers)
			}
		})
	}

	// 2. Valid set submit with quotes, backslashes, non-ASCII, Markdown, HTML, @everyone, and @bystander-bot.
	before := len(f.dispatcher.getMessages())
	trickyText := `eu-"west4"\café *bold* <b>hi</b> @everyone @bystander-bot`
	validItems := []map[string]interface{}{
		{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "  " + trickyText + "  "},
		{"decision_row_id": r1, "choice_id": "1"},
		{"decision_row_id": r2, "choice_id": messages.ChoiceIDOther, "other_text": "Wait until Monday"},
	}
	rr := postSet("set-other-hub-idem-1", validItems)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	out := decodeSetResponse(t, rr)
	require.False(t, out.Replayed)
	require.Len(t, out.Decisions, 3)

	assert.Equal(t, messages.ChoiceIDOther, out.Decisions[0].Decision.ChoiceID)
	assert.Equal(t, "Another region", out.Decisions[0].Decision.Label)
	assert.Equal(t, trickyText, out.Decisions[0].Decision.OtherText)
	assert.False(t, out.Decisions[0].Decision.MatchedDefault)

	assert.Equal(t, "1", out.Decisions[1].Decision.ChoiceID)
	assert.Empty(t, out.Decisions[1].Decision.OtherText)

	assert.Equal(t, messages.ChoiceIDOther, out.Decisions[2].Decision.ChoiceID)
	assert.Equal(t, "Something else", out.Decisions[2].Decision.Label)
	assert.Equal(t, "Wait until Monday", out.Decisions[2].Decision.OtherText)

	// 3. Stored response fallback neutralizes broadcast mentions and escapes Markdown/HTML.
	storedResp, err := f.store.GetMessage(ctx, out.ResponseMessageID)
	require.NoError(t, err)
	assert.NotContains(t, storedResp.Msg, "@everyone")
	assert.Contains(t, storedResp.Msg, "@\u200beveryone")
	assert.Contains(t, storedResp.Msg, `\*bold\*`)
	assert.Contains(t, storedResp.Msg, `\<b\>hi\</b\>`)

	// 4. Agent delivery: single message to asking agent only, exact golden lines and metadata.
	sent := f.dispatcher.getMessages()[before:]
	require.Len(t, sent, 1, "only asking agent receives set response; no @bystander-bot fan-out")
	sm := sent[0].structured
	require.NotNil(t, sm)
	assert.Equal(t, f.agent.ID, sm.RecipientID)
	lines := strings.Split(sm.Msg, "\n")
	require.Len(t, lines, 4, sm.Msg)
	assert.Equal(t, "[decision-response] 3 decisions answered by "+f.bob.Email+" (prompt "+promptMsg.ID+")", lines[0])
	assert.Equal(t, `region v1 ("Which region for the canary?") answer=Another region (choice $other) text="eu-\"west4\"\\café *bold* <b>hi</b> @everyone @bystander-bot"`, lines[1])
	assert.Equal(t, `notify v1 ("Notify the release channel?") answer=Yes (choice 1)`, lines[2])
	assert.Equal(t, `proceed v1 ("Tag v0.9 now?") answer=Something else (choice $other) text="Wait until Monday"`, lines[3])

	assert.Equal(t, out.BatchID, sm.Metadata[messages.MetadataDecisionBatch])
	assert.Equal(t, "region@1=$other,notify@1=1,proceed@1=$other", sm.Metadata[messages.MetadataDecisionAnswers])
	assert.Empty(t, sm.Metadata[messages.MetadataDecisionOtherText], "set delivery metadata must not carry decision_other_text")

	// 5. Live SSE and history DecisionResponseSetView both carry otherText.
	var liveSet *DecisionResponseSetView
	for _, e := range collectEvents(chat) {
		var evt UserMessageEvent
		require.NoError(t, json.Unmarshal(e.Data, &evt))
		if evt.ID == out.ResponseMessageID {
			liveSet = evt.DecisionResponseSet
		}
	}
	require.NotNil(t, liveSet)

	histRec := doRequestAsUser(t, f.srv, f.bob, http.MethodGet, "/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, histRec.Code)
	var hist chatHistoryResponse
	require.NoError(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
	histSet, ok := hist.MessageDecisionResponseSets[out.ResponseMessageID]
	require.True(t, ok)

	for src, sv := range map[string]DecisionResponseSetView{"live": *liveSet, "history": histSet} {
		require.Len(t, sv.Answers, 3, src)
		assert.Equal(t, messages.ChoiceIDOther, sv.Answers[0].ChoiceID, src)
		assert.Equal(t, trickyText, sv.Answers[0].OtherText, src)
		assert.Empty(t, sv.Answers[1].OtherText, src)
		assert.Equal(t, messages.ChoiceIDOther, sv.Answers[2].ChoiceID, src)
		assert.Equal(t, "Wait until Monday", sv.Answers[2].OtherText, src)
	}

	// 6. Idempotency: same key + same (trimmed) text replays 200; same key + different text -> 422 idempotency_mismatch.
	replayRR := postSet("set-other-hub-idem-1", []map[string]interface{}{
		{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": trickyText},
		{"decision_row_id": r1, "choice_id": "1"},
		{"decision_row_id": r2, "choice_id": messages.ChoiceIDOther, "other_text": "  Wait until Monday "},
	})
	require.Equal(t, http.StatusOK, replayRR.Code, replayRR.Body.String())
	replayOut := decodeSetResponse(t, replayRR)
	assert.True(t, replayOut.Replayed)
	assert.Equal(t, out.BatchID, replayOut.BatchID)
	assert.Equal(t, out.ResponseMessageID, replayOut.ResponseMessageID)
	assert.Len(t, f.dispatcher.getMessages()[before:], 1, "replay must not re-deliver")

	mismatchRR := postSet("set-other-hub-idem-1", []map[string]interface{}{
		{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "asia-east1"},
		{"decision_row_id": r1, "choice_id": "1"},
		{"decision_row_id": r2, "choice_id": messages.ChoiceIDOther, "other_text": "Wait until Monday"},
	})
	require.Equal(t, http.StatusUnprocessableEntity, mismatchRR.Code, mismatchRR.Body.String())
	mmCode, _ := errorCodeAndDetails(t, mismatchRR)
	assert.Equal(t, ErrCodeIdempotencyMismatch, mmCode)

	// 7. Reusing a dismissal's idempotency key on the set route must fall through
	// to 409 answer_set_changed (dismissed), never 422 idempotency_mismatch.
	dsmMsg, dsmRes := f.topicPrompt(t, `[
		{"id":"dsm-set-1","question":"First?","choices":["Yes"],"allow_other":true},
		{"id":"dsm-set-2","question":"Second?","choices":["Yes","No"]}
	]`, false)
	require.Len(t, dsmRes.Decisions, 2)
	dsmRow0, err := f.store.GetDecision(ctx, dsmRes.Decisions[0].RowID)
	require.NoError(t, err)
	_, err = f.store.DismissDecisions(ctx, &store.DismissDecisionsInput{
		MessageID:      dsmMsg.ID,
		User:           store.DecisionAnswerer{UserID: f.bob.ID, Name: f.bob.DisplayName, Email: f.bob.Email},
		Reason:         "No longer needed",
		Surface:        store.DecisionSurfaceNative,
		IdempotencyKey: "shared-dsm-set-idem-key",
		ResponseMessage: &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.project.ID,
			Sender:         "user:" + f.bob.Email,
			SenderID:       f.bob.ID,
			Recipient:      "agent:" + f.agent.Slug,
			RecipientID:    f.agent.ID,
			Msg:            "dismissed",
			Type:           messages.TypeDecisionResponse,
			AgentID:        f.agent.ID,
			Channel:        "web",
			ConversationID: dsmRow0.ConversationID,
		},
		Now: func() time.Time { return dsmRow0.CreatedAt.Add(store.DecisionDismissMinAge) },
	})
	require.NoError(t, err)

	dsmAnswerRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+dsmMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "shared-dsm-set-idem-key",
		"answers": []map[string]interface{}{
			{"decision_row_id": dsmRes.Decisions[0].RowID, "choice_id": messages.ChoiceIDOther, "other_text": "too late"},
			{"decision_row_id": dsmRes.Decisions[1].RowID, "choice_id": "1"},
		},
	})
	require.Equal(t, http.StatusConflict, dsmAnswerRR.Code, dsmAnswerRR.Body.String())
	dsmCode, dsmDetails := errorCodeAndDetails(t, dsmAnswerRR)
	assert.Equal(t, ErrCodeAnswerSetChanged, dsmCode)
	dsmReasons, ok := dsmDetails["reasons"].(map[string]interface{})
	require.True(t, ok, "details: %v", dsmDetails)
	assert.Equal(t, store.AnswerSetReasonDismissed, dsmReasons[dsmRes.Decisions[0].RowID])
	assert.Equal(t, store.AnswerSetReasonDismissed, dsmReasons[dsmRes.Decisions[1].RowID])
}

func TestDecisionSetAnswer_InterpretedOther_ConfirmOverrideAndAgentLine(t *testing.T) {
	f := newDecisionsFixture(t)
	setDecisionsExperiment(t, f.srv, true)

	// 1. Two-question set with allow_other on both: confirm one (same text), override the other (new text).
	promptMsg, promptRes := f.topicPrompt(t, `[
		{"id":"reg-set","question":"Which region?","choices":["us-central1"],"allow_other":{"label":"Another region"}},
		{"id":"win-set","question":"When?","choices":["now"],"allow_other":true}
	]`, false)
	require.Len(t, promptRes.Decisions, 2)
	r0, r1 := promptRes.Decisions[0].RowID, promptRes.Decisions[1].RowID

	reply := f.storeUserReply(t, f.bob, f.topicID, promptMsg.ConversationID, "slack", "europe-west4, after 6 PM")
	recRR := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
		SourceMessageID: reply.ID,
		Answers: []InterpretedAnswerInput{
			{Key: "reg-set", ChoiceID: messages.ChoiceIDOther, OtherText: "europe-west4"},
			{Key: "win-set", ChoiceID: messages.ChoiceIDOther, OtherText: "after 6 PM"},
		},
	})
	require.Equal(t, http.StatusOK, recRR.Code, recRR.Body.String())

	beforeDeliveries := len(f.dispatcher.getMessages())
	setRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": messages.ChoiceIDOther, "other_text": "after 8 PM"},
		},
	})
	require.Equal(t, http.StatusOK, setRR.Code, setRR.Body.String())

	var setOut DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(setRR.Body.Bytes(), &setOut))
	require.Len(t, setOut.Decisions, 2)
	assert.Equal(t, store.DecisionOutcomeConfirm, setOut.Decisions[0].Decision.Outcome)
	assert.Equal(t, "europe-west4", setOut.Decisions[0].Decision.OtherText)
	assert.Equal(t, store.DecisionOutcomeOverride, setOut.Decisions[1].Decision.Outcome)
	assert.Equal(t, "after 8 PM", setOut.Decisions[1].Decision.OtherText)
	assert.Equal(t, "after 6 PM", setOut.Decisions[1].Decision.PreviousOtherText)

	// Verify exact golden set-path agent delivery line with override note including previous Other text.
	delivered := f.dispatcher.getMessages()[beforeDeliveries:]
	require.Len(t, delivered, 1)
	wantLine0 := `reg-set v1 ("Which region?") answer=Another region (choice $other, confirmed) text="europe-west4"`
	wantLine1 := `win-set v1 ("When?") answer=Other (choice $other, overriding interpreted answer Other text="after 6 PM") text="after 8 PM"`
	assert.Contains(t, delivered[0].structured.Msg, wantLine0)
	assert.Contains(t, delivered[0].structured.Msg, wantLine1)

	// 2. All-confirm set (both unchanged Other text): 200 OK, zero agent delivery.
	promptMsg2, promptRes2 := f.topicPrompt(t, `[
		{"id":"reg-conf2","question":"Region?","choices":["us-central1"],"allow_other":{"label":"Another region"}},
		{"id":"win-conf2","question":"Window?","choices":["now"],"allow_other":true}
	]`, false)
	reply2 := f.storeUserReply(t, f.bob, f.topicID, promptMsg2.ConversationID, "slack", "same answers")
	recRR2 := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
		SourceMessageID: reply2.ID,
		Answers: []InterpretedAnswerInput{
			{Key: "reg-conf2", ChoiceID: messages.ChoiceIDOther, OtherText: "asia-east1"},
			{Key: "win-conf2", ChoiceID: messages.ChoiceIDOther, OtherText: "tonight"},
		},
	})
	require.Equal(t, http.StatusOK, recRR2.Code, recRR2.Body.String())

	beforeConfirmOnly := len(f.dispatcher.getMessages())
	confRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg2.ID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes2.Decisions[0].RowID, "choice_id": messages.ChoiceIDOther, "other_text": "asia-east1"},
			{"decision_row_id": promptRes2.Decisions[1].RowID, "choice_id": messages.ChoiceIDOther, "other_text": "tonight"},
		},
	})
	require.Equal(t, http.StatusOK, confRR.Code, confRR.Body.String())
	assert.Len(t, f.dispatcher.getMessages()[beforeConfirmOnly:], 0, "all-confirm Other set must not deliver to agent")
}

func TestDecisionSetAnswer_Comment_NoCommentGoldenEquality(t *testing.T) {
	f := newDecisionsFixture(t)
	setDecisionsExperiment(t, f.srv, true)

	emptyStr := ""
	wsStr := "   "
	cases := []struct {
		name    string
		keyBase string
		comment *string
	}{
		{name: "absent", keyBase: "gold-abs"},
		{name: "empty", keyBase: "gold-emp", comment: &emptyStr},
		{name: "whitespace", keyBase: "gold-ws", comment: &wsStr},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k0, k1 := tc.keyBase+"-r", tc.keyBase+"-n"
			promptMsg, promptRes := f.topicPrompt(t, fmt.Sprintf(`[
				{"id":%q,"question":"Which region?","choices":["us-central1","europe-west1"],"default":"us-central1"},
				{"id":%q,"question":"Notify channel?","choices":["Yes","No"]}
			]`, k0, k1), false)
			require.Len(t, promptRes.Decisions, 2)

			body := map[string]interface{}{
				"answers": []map[string]interface{}{
					{"decision_row_id": promptRes.Decisions[0].RowID, "choice_id": "1"},
					{"decision_row_id": promptRes.Decisions[1].RowID, "choice_id": "2"},
				},
			}
			if tc.comment != nil {
				body["comment"] = *tc.comment
			}
			before := len(f.dispatcher.getMessages())
			rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", body)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			// 1. Response view JSON must omit "comment" everywhere.
			var out DecisionSetAnswerResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
			assert.NotContains(t, rr.Body.String(), `"comment"`)
			require.Len(t, out.Decisions, 2)
			assert.Empty(t, out.Decisions[0].Decision.Comment)
			assert.Empty(t, out.Decisions[1].Decision.Comment)

			// 2. Stored chat message body is byte-identical to no-comment format.
			respMsg, err := f.srv.store.GetMessage(context.Background(), out.ResponseMessageID)
			require.NoError(t, err)
			wantStored := fmt.Sprintf("Bob answered 2 decisions: %s us-central1 · %s No", k0, k1)
			assert.Equal(t, wantStored, respMsg.Msg)

			// 3. Delivered agent text and metadata are byte-identical (no trailing comment line, no decision_comment key).
			delivered := f.dispatcher.getMessages()[before:]
			require.Len(t, delivered, 1)
			wantDelivered := fmt.Sprintf(
				"[decision-response] 2 decisions answered by %s (prompt %s)\n%s v1 (\"Which region?\") answer=us-central1 (choice 1, recommended)\n%s v1 (\"Notify channel?\") answer=No (choice 2)",
				f.bob.Email, promptMsg.ID, k0, k1,
			)
			assert.Equal(t, wantDelivered, delivered[0].structured.Msg)
			assert.Equal(t, map[string]string{
				messages.MetadataDecisionBatch:   out.BatchID,
				messages.MetadataDecisionAnswers: k0 + "@1=1," + k1 + "@1=2",
			}, delivered[0].structured.Metadata)
			assert.NotContains(t, delivered[0].structured.Metadata, messages.MetadataDecisionComment)

			// 4. History DecisionResponseSetView omits "comment" key.
			histRR := doRequestAsUser(t, f.srv, f.bob, http.MethodGet,
				"/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
			require.Equal(t, http.StatusOK, histRR.Code, histRR.Body.String())
			var rawHist map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(histRR.Body.Bytes(), &rawHist))
			var setMap map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rawHist["messageDecisionResponseSets"], &setMap))
			assert.NotContains(t, string(setMap[out.ResponseMessageID]), `"comment"`)

			// 5. Client-forged decision_comment metadata is stripped on set redrive path when no comment exists.
			sm := &messages.StructuredMessage{
				Metadata: map[string]string{messages.MetadataDecisionComment: "forged-by-client"},
			}
			failReason, enrichErr := f.srv.enrichHeldDecisionResponse(context.Background(), respMsg, sm)
			require.NoError(t, enrichErr)
			assert.Empty(t, failReason)
			assert.Equal(t, wantDelivered, sm.Msg)
			assert.NotContains(t, sm.Metadata, messages.MetadataDecisionComment)
		})
	}
}

func TestDecisionSetAnswer_Comment_Validation400AfterAuth(t *testing.T) {
	f := newDecisionsFixture(t)
	ctx := context.Background()
	setDecisionsExperiment(t, f.srv, true)

	promptMsg, promptRes := f.topicPrompt(t, `[
		{"id":"val-a","question":"Pick A?","choices":["yes","no"]},
		{"id":"val-b","question":"Pick B?","choices":["yes","no"]}
	]`, false)
	require.Len(t, promptRes.Decisions, 2)
	r0, r1 := promptRes.Decisions[0].RowID, promptRes.Decisions[1].RowID

	badCases := []struct {
		name    string
		comment string
		code    string
	}{
		{name: "too_long", comment: strings.Repeat("é", messages.MaxDecisionCommentLen+1), code: messages.DecisionErrTooLong},
		{name: "newline", comment: "line1\nline2", code: messages.DecisionErrInvalid},
		{name: "tab", comment: "col1\tcol2", code: messages.DecisionErrInvalid},
		{name: "control_nul", comment: "hi\x00there", code: messages.DecisionErrInvalid},
		{name: "bidi", comment: "hello \u202e world", code: messages.DecisionErrInvalid},
	}

	// Authorize-before-read: a nonexistent prompt returns 404 before body decode/validation.
	rrMissing := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+api.NewUUID()+"/answers", map[string]interface{}{
		"comment": badCases[0].comment,
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": "1"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusNotFound, rrMissing.Code, rrMissing.Body.String())

	for _, tc := range badCases {
		t.Run(tc.name+"/real-prompt-nothing-recorded", func(t *testing.T) {
			rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
				"comment": tc.comment,
				"answers": []map[string]interface{}{
					{"decision_row_id": r0, "choice_id": "1"},
					{"decision_row_id": r1, "choice_id": "2"},
				},
			})
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			var errResp struct {
				Error struct {
					Code    string                 `json:"code"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeValidationError, errResp.Error.Code)
			assert.Equal(t, "comment", errResp.Error.Details["field"])
			assert.Equal(t, tc.code, errResp.Error.Details["code"])
		})
	}

	for _, id := range []string{r0, r1} {
		d, err := f.srv.store.GetDecision(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DecisionStatusPending, d.Status)
		assert.Empty(t, d.Answers)
	}
}

func TestDecisionSetAnswer_Comment_DeliveredStoredViewAndReplay(t *testing.T) {
	f := newDecisionsFixture(t)
	setDecisionsExperiment(t, f.srv, true)

	promptMsg, promptRes := f.topicPrompt(t, `[
		{"id":"reg-c","question":"Which region?","choices":["us-central1","europe-west1"],"default":"us-central1","allow_other":true},
		{"id":"not-c","question":"Notify channel?","choices":["Yes","No"]}
	]`, false)
	require.Len(t, promptRes.Decisions, 2)
	r0, r1 := promptRes.Decisions[0].RowID, promptRes.Decisions[1].RowID

	rawComment := "  Hold **announcement** for @alice until canary runs  "
	wantComment := "Hold **announcement** for @alice until canary runs"

	before := len(f.dispatcher.getMessages())
	rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"comment":         rawComment,
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var out DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.Len(t, out.Decisions, 2)
	assert.Equal(t, wantComment, out.Decisions[0].Decision.Comment)
	assert.Equal(t, wantComment, out.Decisions[1].Decision.Comment)

	// Stored chat copy appends EscapeMarkdownPlain(comment).
	respMsg, err := f.srv.store.GetMessage(context.Background(), out.ResponseMessageID)
	require.NoError(t, err)
	wantStored := fmt.Sprintf(
		`Bob answered 2 decisions: reg-c "europe-west4" (Other) · not-c No — comment: "%s"`,
		messages.EscapeMarkdownPlain(wantComment),
	)
	assert.Equal(t, wantStored, respMsg.Msg)

	// Delivered agent text has header + per-row lines + one trailing comment="..." line and decision_comment metadata.
	delivered := f.dispatcher.getMessages()[before:]
	require.Len(t, delivered, 1)
	wantDelivered := fmt.Sprintf(
		"[decision-response] 2 decisions answered by %s (prompt %s)\nreg-c v1 (\"Which region?\") answer=Other (choice $other) text=\"europe-west4\"\nnot-c v1 (\"Notify channel?\") answer=No (choice 2)\ncomment=%q",
		f.bob.Email, promptMsg.ID, wantComment,
	)
	assert.Equal(t, wantDelivered, delivered[0].structured.Msg)
	assert.Equal(t, map[string]string{
		messages.MetadataDecisionBatch:   out.BatchID,
		messages.MetadataDecisionAnswers: "reg-c@1=$other,not-c@1=2",
		messages.MetadataDecisionComment: wantComment,
	}, delivered[0].structured.Metadata)

	// Chat history DecisionResponseSetView carries top-level comment.
	histRR := doRequestAsUser(t, f.srv, f.bob, http.MethodGet,
		"/api/v1/chat/conversations/"+f.topicID+"/messages", nil)
	require.Equal(t, http.StatusOK, histRR.Code, histRR.Body.String())
	var hist chatHistoryResponse
	require.NoError(t, json.Unmarshal(histRR.Body.Bytes(), &hist))
	setView, ok := hist.MessageDecisionResponseSets[out.ResponseMessageID]
	require.True(t, ok)
	assert.Equal(t, wantComment, setView.Comment)

	// Made tab decision log entries carry both batchId (drives the "set comment" tag)
	// and comment on every row of the set, and match case-insensitive comment search.
	madeRR := doRequestAsUser(t, f.srv, f.bob, http.MethodGet,
		"/api/v1/projects/"+f.project.ID+"/decisions?tab=made&q=CANARY", nil)
	require.Equal(t, http.StatusOK, madeRR.Code, madeRR.Body.String())
	var madeOut ProjectMadeDecisionsResponse
	require.NoError(t, json.Unmarshal(madeRR.Body.Bytes(), &madeOut))
	require.Len(t, madeOut.Entries, 2)
	for _, entry := range madeOut.Entries {
		assert.Equal(t, out.BatchID, entry.BatchID)
		assert.Equal(t, wantComment, entry.Comment)
	}

	// Held-message redrive enrichment preserves set comment line and decision_comment metadata.
	sm := &messages.StructuredMessage{
		Metadata: map[string]string{messages.MetadataDecisionComment: "forged-by-client"},
	}
	failReason, enrichErr := f.srv.enrichHeldDecisionResponse(context.Background(), respMsg, sm)
	require.NoError(t, enrichErr)
	assert.Empty(t, failReason)
	assert.Equal(t, wantDelivered, sm.Msg)
	assert.Equal(t, wantComment, sm.Metadata[messages.MetadataDecisionComment])

	// Replay with same key + same comment returns 200 replayed: true.
	repSame := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"comment":         wantComment,
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, repSame.Code, repSame.Body.String())
	var repOut DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(repSame.Body.Bytes(), &repOut))
	assert.True(t, repOut.Replayed)
	assert.Equal(t, out.BatchID, repOut.BatchID)

	// Replay with same key + original RAW untrimmed comment -> 200 replayed
	// (pins normalization before idempotency replay comparison).
	repRaw := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"comment":         rawComment,
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	if assert.Equal(t, http.StatusOK, repRaw.Code, "raw untrimmed comment replay: %s", repRaw.Body.String()) {
		var repRawOut DecisionSetAnswerResponse
		require.NoError(t, json.Unmarshal(repRaw.Body.Bytes(), &repRawOut))
		assert.True(t, repRawOut.Replayed)
		assert.Equal(t, out.BatchID, repRawOut.BatchID)
		assert.Equal(t, out.ResponseMessageID, repRawOut.ResponseMessageID)
	}

	// Replay with same key + invalid comment -> 400 validation_error (field=comment),
	// not 422 idempotency_mismatch (pins comment validation before idempotency replay).
	repBad := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"comment":         "hi\nthere",
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	if assert.Equal(t, http.StatusBadRequest, repBad.Code, "invalid comment replay: %s", repBad.Body.String()) {
		var badErr struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(repBad.Body.Bytes(), &badErr))
		assert.Equal(t, ErrCodeValidationError, badErr.Error.Code)
		assert.Equal(t, "comment", badErr.Error.Details["field"])
		assert.Equal(t, messages.DecisionErrInvalid, badErr.Error.Details["code"])
	}
	for _, id := range []string{r0, r1} {
		dAfterBad, gerr := f.srv.store.GetDecision(context.Background(), id)
		require.NoError(t, gerr)
		assert.Len(t, dAfterBad.Answers, 1)
		assert.Equal(t, wantComment, dAfterBad.EffectiveAnswer().Comment)
	}

	// Replay with same key + different comment returns 422 idempotency_mismatch.
	repDiff := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"comment":         "other comment",
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusUnprocessableEntity, repDiff.Code, repDiff.Body.String())
	assert.Contains(t, repDiff.Body.String(), ErrCodeIdempotencyMismatch)

	// Replay with same key + empty comment also returns 422 idempotency_mismatch.
	repEmpty := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"idempotency_key": "set-cmt-idem-1",
		"answers": []map[string]interface{}{
			{"decision_row_id": r0, "choice_id": messages.ChoiceIDOther, "other_text": "europe-west4"},
			{"decision_row_id": r1, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusUnprocessableEntity, repEmpty.Code, repEmpty.Body.String())
	assert.Contains(t, repEmpty.Body.String(), ErrCodeIdempotencyMismatch)
}

func TestDecisionSetAnswer_Comment_AllConfirmDeliveryAndAuth(t *testing.T) {
	f := newDecisionsFixture(t)
	setDecisionsExperiment(t, f.srv, true)

	// 1. All-confirm WITH comment: delivered to agent, comment stored on every confirm row.
	promptMsg, promptRes := f.topicPrompt(t, `[
		{"id":"conf-a","question":"Region?","choices":["us-central1","europe-west1"]},
		{"id":"conf-b","question":"Notify?","choices":["Yes","No"]}
	]`, false)
	reply := f.storeUserReply(t, f.bob, "", promptMsg.ConversationID, "slack", "us-central1 and no")
	recRR := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
		SourceMessageID: reply.ID,
		Answers: []InterpretedAnswerInput{
			{Key: "conf-a", ChoiceID: "1"},
			{Key: "conf-b", ChoiceID: "2"},
		},
	})
	require.Equal(t, http.StatusOK, recRR.Code, recRR.Body.String())

	before := len(f.dispatcher.getMessages())
	rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg.ID+"/answers", map[string]interface{}{
		"comment": "Confirmed, page me when green.",
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": promptRes.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var out DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.Len(t, out.Decisions, 2)
	for _, d := range out.Decisions {
		assert.Equal(t, store.DecisionOutcomeConfirm, d.Decision.Outcome)
		assert.Equal(t, "Confirmed, page me when green.", d.Decision.Comment)
	}

	delivered := f.dispatcher.getMessages()[before:]
	require.Len(t, delivered, 1, "all-confirm set with comment must be delivered")
	wantDelivered := fmt.Sprintf(
		"[decision-response] 2 decisions answered by %s (prompt %s)\nconf-a v1 (\"Region?\") answer=us-central1 (choice 1, confirmed)\nconf-b v1 (\"Notify?\") answer=No (choice 2, confirmed)\ncomment=\"Confirmed, page me when green.\"",
		f.bob.Email, promptMsg.ID,
	)
	assert.Equal(t, wantDelivered, delivered[0].structured.Msg)
	assert.Equal(t, "Confirmed, page me when green.", delivered[0].structured.Metadata[messages.MetadataDecisionComment])
	storedWithCmt, err := f.srv.store.GetMessage(context.Background(), out.ResponseMessageID)
	require.NoError(t, err)
	assert.NotEqual(t, store.MessageDispatchNotApplicable, storedWithCmt.DispatchState, "all-confirm with comment must not be not_applicable")
	assert.NotEqual(t, store.DeliveryStatusNotApplicable, storedWithCmt.DeliveryStatus)

	// 2. All-confirm WITH comment when asker denies user messages -> 403 message_denied before recording;
	//    all-confirm WITHOUT comment succeeds with zero delivery.
	promptMsg2, promptRes2 := f.topicPrompt(t, `[
		{"id":"conf-deny-a","question":"Region?","choices":["us-central1","europe-west1"]},
		{"id":"conf-deny-b","question":"Notify?","choices":["Yes","No"]}
	]`, false)
	reply2 := f.storeUserReply(t, f.bob, "", promptMsg2.ConversationID, "slack", "us-central1 and no")
	recRR2 := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
		SourceMessageID: reply2.ID,
		Answers: []InterpretedAnswerInput{
			{Key: "conf-deny-a", ChoiceID: "1"},
			{Key: "conf-deny-b", ChoiceID: "2"},
		},
	})
	require.Equal(t, http.StatusOK, recRR2.Code, recRR2.Body.String())

	f.agent.MessageMode = store.MessageModeNone
	require.NoError(t, f.srv.store.UpdateAgent(context.Background(), f.agent))

	denyRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg2.ID+"/answers", map[string]interface{}{
		"comment": "Cannot deliver this",
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes2.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": promptRes2.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusForbidden, denyRR.Code, denyRR.Body.String())
	denyCode, denyDetails := errorCodeAndDetails(t, denyRR)
	assert.Equal(t, ErrCodeMessageDenied, denyCode)
	assert.Equal(t, true, denyDetails["commentOnly"])

	// Mixed override + confirm WITH comment when asker denies user messages -> 403 message_denied WITHOUT commentOnly.
	overrideDenyRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg2.ID+"/answers", map[string]interface{}{
		"comment": "Cannot deliver override",
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes2.Decisions[0].RowID, "choice_id": "2"},
			{"decision_row_id": promptRes2.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusForbidden, overrideDenyRR.Code, overrideDenyRR.Body.String())
	overrideCode, overrideDetails := errorCodeAndDetails(t, overrideDenyRR)
	assert.Equal(t, ErrCodeMessageDenied, overrideCode)
	assert.NotContains(t, overrideDetails, "commentOnly")

	// Confirm without comment still succeeds, delivers nothing, and stores not_applicable.
	beforeNoCmt := len(f.dispatcher.getMessages())
	okRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg2.ID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes2.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": promptRes2.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, okRR.Code, okRR.Body.String())
	assert.Len(t, f.dispatcher.getMessages()[beforeNoCmt:], 0)
	var okOut DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(okRR.Body.Bytes(), &okOut))
	storedNoCmt, err := f.srv.store.GetMessage(context.Background(), okOut.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchNotApplicable, storedNoCmt.DispatchState)
	assert.Equal(t, store.DeliveryStatusNotApplicable, storedNoCmt.DeliveryStatus)
	assert.Nil(t, storedNoCmt.DispatchFailureReason)

	// 3. All-confirm without comment when asker is unreachable (stopped) still
	//    stores not_applicable rather than failed: agent unreachable (ptone/scion#10525 OQ1).
	promptMsg3, promptRes3 := f.topicPrompt(t, `[
		{"id":"conf-stop-a","question":"Region?","choices":["us-central1","europe-west1"]},
		{"id":"conf-stop-b","question":"Notify?","choices":["Yes","No"]}
	]`, false)
	reply3 := f.storeUserReply(t, f.bob, "", promptMsg3.ConversationID, "slack", "us-central1 and no")
	recRR3 := f.agentDecisionReq(t, f.agent, http.MethodPost, "/api/v1/agent/decisions/interpreted", RecordInterpretedRequest{
		SourceMessageID: reply3.ID,
		Answers: []InterpretedAnswerInput{
			{Key: "conf-stop-a", ChoiceID: "1"},
			{Key: "conf-stop-b", ChoiceID: "2"},
		},
	})
	require.Equal(t, http.StatusOK, recRR3.Code, recRR3.Body.String())

	f.agent.Phase = "stopped"
	require.NoError(t, f.srv.store.UpdateAgent(context.Background(), f.agent))
	stopRR := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsg3.ID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes3.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": promptRes3.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, stopRR.Code, stopRR.Body.String())
	var stopOut DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(stopRR.Body.Bytes(), &stopOut))
	storedStop, err := f.srv.store.GetMessage(context.Background(), stopOut.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchNotApplicable, storedStop.DispatchState)
	assert.Equal(t, store.DeliveryStatusNotApplicable, storedStop.DeliveryStatus)
	assert.Nil(t, storedStop.DispatchFailureReason)
}

func TestDecisionSetAnswer_DeletedAskerRoutesToSupervisor(t *testing.T) {
	f := newDecisionsFixture(t)
	ctx := context.Background()
	setDecisionsExperiment(t, f.srv, true)

	conv, err := f.store.GetConversationByExternalRef(ctx, "native", "thread:"+f.project.ID+":"+f.topicID)
	require.NoError(t, err)

	makeAgent := func(slug, name, phase, createdBy string, ancestry []string) *store.Agent {
		ag := &store.Agent{
			ID:              api.NewUUID(),
			Slug:            slug,
			Name:            name,
			ProjectID:       f.project.ID,
			RuntimeBrokerID: f.agent.RuntimeBrokerID,
			OwnerID:         f.bob.ID,
			CreatedBy:       createdBy,
			Ancestry:        ancestry,
			Phase:           phase,
			Activity:        "idle",
			MessageMode:     store.MessageModeProject,
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		return ag
	}

	softDelete := func(agentID string) {
		now := time.Now().UTC()
		n, err := f.store.UpdateAgentDeletion(ctx, agentID, store.DeletionPredicate{}, store.DeletionFields{DeletedAt: &now})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	// 1. Soft-deleted child with running supervisor routes set response with prefix & metadata.
	supervisor := makeAgent("set-sup", "Set Supervisor", string(state.PhaseRunning), f.bob.ID, []string{f.bob.ID})
	child := makeAgent("set-child", "Set Child", string(state.PhaseRunning), supervisor.ID, []string{f.bob.ID, supervisor.ID})
	decs, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[
		{"id":"set-del-1","question":"Pick region?","choices":["us-central1","europe-west1"]},
		{"id":"set-del-2","question":"Notify team?","choices":["Yes","No"]}
	]`))
	require.NoError(t, err)
	promptMsgID := api.NewUUID()
	promptRes, err := f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID: promptMsgID, ProjectID: f.project.ID,
			Sender: "agent:" + child.Slug, SenderID: child.ID,
			Recipient: "chat", ConversationID: conv.ID,
			Channel: "web", CreatedAt: time.Now().UTC(),
		},
		Intro: "set prompt", AskerAgentID: child.ID, AskerAgentName: child.Name,
		ChatKey: f.topicID, Decisions: decs,
	})
	require.NoError(t, err)
	softDelete(child.ID)

	before := len(f.dispatcher.getMessages())
	rr := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+promptMsgID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": promptRes.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": promptRes.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var out DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.Len(t, out.Decisions, 2)
	assert.Equal(t, child.ID, out.Decisions[0].AskerAgentID)
	assert.Equal(t, child.Name, out.Decisions[0].AskerAgentName)

	respMsg, err := f.store.GetMessage(ctx, out.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, respMsg.DispatchState)
	assert.Equal(t, supervisor.ID, respMsg.AgentID)

	dispatched := f.dispatcher.getMessages()[before:]
	require.Len(t, dispatched, 1)
	assert.Equal(t, supervisor.Slug, dispatched[0].agentSlug)
	wantMsg := fmt.Sprintf(
		"[decision-response] (for deleted child agent %q) 2 decisions answered by %s (prompt %s)\nset-del-1 v1 (\"Pick region?\") answer=us-central1 (choice 1)\nset-del-2 v1 (\"Notify team?\") answer=No (choice 2)",
		child.Name, f.bob.Email, promptMsgID,
	)
	assert.Equal(t, wantMsg, dispatched[0].structured.Msg)
	assert.Equal(t, child.ID, dispatched[0].structured.Metadata[messages.MetadataDecisionOriginalAskerID])
	assert.Equal(t, child.Name, dispatched[0].structured.Metadata[messages.MetadataDecisionOriginalAskerName])

	// Held-message redrive enrichment preserves set deleted-child prefix & metadata.
	sm := &messages.StructuredMessage{}
	failReason, enrichErr := f.srv.enrichHeldDecisionResponse(ctx, respMsg, sm)
	require.NoError(t, enrichErr)
	assert.Empty(t, failReason)
	assert.Equal(t, wantMsg, sm.Msg)
	assert.Equal(t, child.ID, sm.Metadata[messages.MetadataDecisionOriginalAskerID])
	assert.Equal(t, child.Name, sm.Metadata[messages.MetadataDecisionOriginalAskerName])

	// 2. DM set prompt from deleted child includes DM follow-up note.
	childDM := makeAgent("set-child-dm", "Set Child DM", string(state.PhaseRunning), supervisor.ID, []string{f.bob.ID, supervisor.ID})
	dmKey, err := messages.DMConversationKey("agent", childDM.ID, "user", f.bob.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID: api.NewUUID(), ProjectID: &f.project.ID, Kind: "direct",
		Surface: "native", ExternalRef: dmKey, CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateConversation(ctx, dmConv))
	decsDM, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[
		{"id":"set-dm-1","question":"Q1?","choices":["yes","no"]},
		{"id":"set-dm-2","question":"Q2?","choices":["yes","no"]}
	]`))
	require.NoError(t, err)
	dmPromptID := api.NewUUID()
	dmPromptRes, err := f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID: dmPromptID, ProjectID: f.project.ID,
			Sender: "agent:" + childDM.Slug, SenderID: childDM.ID,
			Recipient: "user:" + f.bob.Email, RecipientID: f.bob.ID,
			ConversationID: dmConv.ID, Channel: "web", CreatedAt: time.Now().UTC(),
		},
		Intro: "dm set", AskerAgentID: childDM.ID, AskerAgentName: childDM.Name,
		ChatKey: dmKey, Decisions: decsDM,
	})
	require.NoError(t, err)
	softDelete(childDM.ID)

	beforeDM := len(f.dispatcher.getMessages())
	rrDM := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+dmPromptID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": dmPromptRes.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": dmPromptRes.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, rrDM.Code, rrDM.Body.String())
	dispatchedDM := f.dispatcher.getMessages()[beforeDM:]
	require.Len(t, dispatchedDM, 1)
	assert.Equal(t, supervisor.Slug, dispatchedDM[0].agentSlug)
	assert.Contains(t, dispatchedDM[0].structured.Msg, fmt.Sprintf(`(for deleted child agent %q)`, childDM.Name))
	assert.Contains(t, dispatchedDM[0].structured.Msg, fmt.Sprintf("(originally asked in a DM with %s; reply to %s directly if follow-up is needed)", f.bob.Email, f.bob.Email))

	// 3. Soft-deleted child with no deliverable ancestor records failed set response without delivery.
	rootChild := makeAgent("set-root-child", "Set Root Child", string(state.PhaseRunning), f.bob.ID, []string{f.bob.ID})
	decsNone, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[
		{"id":"set-none-1","question":"A?","choices":["yes","no"]},
		{"id":"set-none-2","question":"B?","choices":["yes","no"]}
	]`))
	require.NoError(t, err)
	nonePromptID := api.NewUUID()
	nonePromptRes, err := f.store.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID: nonePromptID, ProjectID: f.project.ID,
			Sender: "agent:" + rootChild.Slug, SenderID: rootChild.ID,
			Recipient: "chat", ConversationID: conv.ID,
			Channel: "web", CreatedAt: time.Now().UTC(),
		},
		Intro: "none set", AskerAgentID: rootChild.ID, AskerAgentName: rootChild.Name,
		ChatKey: f.topicID, Decisions: decsNone,
	})
	require.NoError(t, err)
	softDelete(rootChild.ID)

	beforeNone := len(f.dispatcher.getMessages())
	rrNone := doRequestAsUser(t, f.srv, f.bob, http.MethodPost, "/api/v1/decision-prompts/"+nonePromptID+"/answers", map[string]interface{}{
		"answers": []map[string]interface{}{
			{"decision_row_id": nonePromptRes.Decisions[0].RowID, "choice_id": "1"},
			{"decision_row_id": nonePromptRes.Decisions[1].RowID, "choice_id": "2"},
		},
	})
	require.Equal(t, http.StatusOK, rrNone.Code, rrNone.Body.String())
	var outNone DecisionSetAnswerResponse
	require.NoError(t, json.Unmarshal(rrNone.Body.Bytes(), &outNone))
	respNone, err := f.store.GetMessage(ctx, outNone.ResponseMessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, respNone.DispatchState)
	require.NotNil(t, respNone.DispatchFailureReason)
	assert.Equal(t, agentDeletedNoSupervisorReason, *respNone.DispatchFailureReason)
	assert.Empty(t, f.dispatcher.getMessages()[beforeNone:])
}
