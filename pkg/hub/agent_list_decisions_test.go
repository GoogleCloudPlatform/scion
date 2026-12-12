//go:build !no_sqlite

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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListAgents_IncludeDecisions(t *testing.T) {
	f := newChatFixture(t)
	setDecisionsExperiment(t, f.srv, true)
	ctx := context.Background()

	// Create two more agents in projA so we have:
	//   - f.agentA: 1 open + 1 answered -> state "open"
	//   - answeredAgent: 0 open + 1 answered -> state "answered"
	//   - idleAgent: 0 open + 0 answered -> nil (omitted)
	answeredAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "agent-answered",
		Name:      "agent-answered",
		ProjectID: f.projA,
		Phase:     "running",
		OwnerID:   f.member,
		CreatedBy: f.member,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateAgent(ctx, answeredAgent))

	idleAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "agent-idle",
		Name:      "agent-idle",
		ProjectID: f.projA,
		Phase:     "running",
		OwnerID:   f.member,
		CreatedBy: f.member,
		Created:   time.Now().UTC(),
		Updated:   time.Now().UTC(),
	}
	require.NoError(t, f.s.CreateAgent(ctx, idleAgent))

	convID := testEnsureConvForKey(t, f.s, f.projA, f.topicA)

	// f.agentA: 2 decisions, answer 1 -> 1 open, 1 answered.
	decsA, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[
		{"id":"k1","question":"Open question?","choices":["yes","no"]},
		{"id":"k2","question":"Answered question?","choices":["yes","no"]}
	]`))
	require.NoError(t, err)
	resA, err := f.s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.projA,
			Sender:         "agent:" + f.agentA.Slug,
			SenderID:       f.agentA.ID,
			Recipient:      "chat",
			ConversationID: convID,
			Channel:        "web",
			CreatedAt:      time.Now().UTC().Add(-2 * time.Minute),
		},
		Intro:          "Please choose",
		AskerAgentID:   f.agentA.ID,
		AskerAgentName: f.agentA.Slug,
		Decisions:      decsA,
	})
	require.NoError(t, err)
	_, _, err = f.s.RecordAnswer(ctx, &store.RecordAnswerInput{
		DecisionRowID:    resA.Decisions[1].RowID,
		ChoiceID:         "1",
		AnsweredByUserID: f.member,
		AnsweredByName:   "Member",
		Provenance:       store.DecisionProvenanceDirect,
		Outcome:          store.DecisionOutcomeAnswer,
		Surface:          store.DecisionSurfaceNative,
		ResponseMessage: &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.projA,
			Sender:         "user:" + f.member,
			SenderID:       f.member,
			Recipient:      "agent:" + f.agentA.Slug,
			ConversationID: convID,
			Channel:        "web",
			Msg:            "yes",
		},
	})
	require.NoError(t, err)

	// answeredAgent: 1 decision, answered -> 0 open, 1 answered.
	decsB, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[
		{"id":"b1","question":"Ship it?","choices":["yes","no"]}
	]`))
	require.NoError(t, err)
	resB, err := f.s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
		Message: &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.projA,
			Sender:         "agent:" + answeredAgent.Slug,
			SenderID:       answeredAgent.ID,
			Recipient:      "chat",
			ConversationID: convID,
			Channel:        "web",
			CreatedAt:      time.Now().UTC().Add(-1 * time.Minute),
		},
		Intro:          "Ship?",
		AskerAgentID:   answeredAgent.ID,
		AskerAgentName: answeredAgent.Slug,
		Decisions:      decsB,
	})
	require.NoError(t, err)
	_, _, err = f.s.RecordAnswer(ctx, &store.RecordAnswerInput{
		DecisionRowID:    resB.Decisions[0].RowID,
		ChoiceID:         "1",
		AnsweredByUserID: f.member,
		AnsweredByName:   "Member",
		Provenance:       store.DecisionProvenanceDirect,
		Outcome:          store.DecisionOutcomeAnswer,
		Surface:          store.DecisionSurfaceNative,
		ResponseMessage: &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      f.projA,
			Sender:         "user:" + f.member,
			SenderID:       f.member,
			Recipient:      "agent:" + answeredAgent.Slug,
			ConversationID: convID,
			Channel:        "web",
			Msg:            "yes",
		},
	})
	require.NoError(t, err)

	memberUser, err := f.s.GetUser(ctx, f.member)
	require.NoError(t, err)
	listByPath := func(path string) map[string]*api.AgentDecisionSummary {
		t.Helper()
		rec := doRequestAsUser(t, f.srv, memberUser, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var resp ListAgentsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "body: %s", rec.Body.String())
		byID := make(map[string]*api.AgentDecisionSummary, len(resp.Agents))
		for _, a := range resp.Agents {
			byID[a.ID] = a.Decisions
		}
		return byID
	}

	// Both global and project-scoped endpoints return decisions when include=decisions is set.
	for _, path := range []string{
		"/api/v1/agents?include=decisions",
		"/api/v1/projects/" + f.projA + "/agents?include=decisions",
	} {
		byID := listByPath(path)
		assert.Equal(t, &api.AgentDecisionSummary{
			State:         api.AgentDecisionStateOpen,
			OpenCount:     1,
			AnsweredCount: 1,
		}, byID[f.agentA.ID], "path=%s", path)
		assert.Equal(t, &api.AgentDecisionSummary{
			State:         api.AgentDecisionStateAnswered,
			OpenCount:     0,
			AnsweredCount: 1,
		}, byID[answeredAgent.ID], "path=%s", path)
		assert.Nil(t, byID[idleAgent.ID], "path=%s", path)
	}

	// Without include=decisions, decisions field is omitted.
	withoutInclude := listByPath("/api/v1/projects/" + f.projA + "/agents")
	assert.Nil(t, withoutInclude[f.agentA.ID])
	assert.Nil(t, withoutInclude[answeredAgent.ID])

	// With view=compact, decisions field is omitted even when include=decisions is passed.
	recCompact := doRequestAsUser(t, f.srv, memberUser, http.MethodGet, "/api/v1/projects/"+f.projA+"/agents?view=compact&include=decisions", nil)
	require.Equal(t, http.StatusOK, recCompact.Code)
	assert.NotContains(t, recCompact.Body.String(), `"decisions"`)

	// When web.decisions experiment is disabled, decisions field is omitted.
	setDecisionsExperiment(t, f.srv, false)
	withExpOff := listByPath("/api/v1/projects/" + f.projA + "/agents?include=decisions")
	assert.Nil(t, withExpOff[f.agentA.ID])
	assert.Nil(t, withExpOff[answeredAgent.ID])
}
