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
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

type spySimulateAuditSink struct {
	mu      sync.Mutex
	records []trigger.SimulateAuditRecord
}

func (s *spySimulateAuditSink) RecordSimulate(_ context.Context, rec trigger.SimulateAuditRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
}

func (s *spySimulateAuditSink) snapshot() []trigger.SimulateAuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]trigger.SimulateAuditRecord, len(s.records))
	copy(out, s.records)
	return out
}

type failingSimSystemOneDialect struct {
	t            *testing.T
	compileCalls atomic.Int32
	evalCalls    atomic.Int32
}

func (f *failingSimSystemOneDialect) Name() string { return "system_one" }

func (f *failingSimSystemOneDialect) Declares() ruleengine.Capabilities {
	return ruleengine.Capabilities{
		PerformsIO:  true,
		ResultKinds: []ruleengine.Kind{ruleengine.KindFilter},
	}
}

func (f *failingSimSystemOneDialect) Compile(_ context.Context, _ string, _ ruleengine.Kind, _ ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	f.compileCalls.Add(1)
	if f.t != nil {
		f.t.Errorf("system_one dialect Compile must NEVER be invoked in simulate dry run")
	}
	return ruleengine.Compiled{}, &ruleengine.FailedError{Reason: "provider_error"}
}

func (f *failingSimSystemOneDialect) Evaluate(_ context.Context, _ ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	f.evalCalls.Add(1)
	if f.t != nil {
		f.t.Errorf("system_one dialect Evaluate must NEVER be invoked in simulate dry run")
	}
	return ruleengine.Decision{}, &ruleengine.FailedError{Reason: "provider_error"}
}

func TestTriggerSimulate(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	auditSink := &spySimulateAuditSink{}
	f.srv.SetTriggerSimulateAuditSink(auditSink)
	f.srv.SetTriggerSimulateRateWindow(-1) // disable 250ms cap for sequential subtests; tested explicitly below
	t.Cleanup(func() {
		f.srv.SetTriggerSimulateAuditSink(nil)
		f.srv.SetTriggerSimulateRateWindow(0)
	})

	// Create an outsider user who has no membership in f.projectID.
	outsider := &store.User{
		ID:          api.NewUUID(),
		Email:       "sim-outsider@example.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, f.store.CreateUser(ctx, outsider))
	outsiderAuth := NewAuthenticatedUser(outsider.ID, outsider.Email, outsider.DisplayName, outsider.Role, "user")

	// Owner creates a webhook endpoint.
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "sim-hook",
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Trigger 1: matches event type and CEL rule, skip subject mode.
	trMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "sim-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"deploy.started"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.payload.env == "prod"`},
			},
		},
		Subject: &TriggerSubjectSpec{Mode: store.TriggerSubjectModeSkip},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "default",
			Task:     "Handle deploy",
		},
	})
	require.Equal(t, http.StatusCreated, trMatchRec.Code, trMatchRec.Body.String())
	var trMatch TriggerResponse
	require.NoError(t, json.Unmarshal(trMatchRec.Body.Bytes(), &trMatch))

	// Trigger 2: matches type, fails second CEL element.
	trNoMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "sim-no-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"deploy.started"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "deploy.started"`},
				{Dialect: "cel", Expr: `event.payload.env == "staging"`},
			},
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "staging deploy",
		},
	})
	require.Equal(t, http.StatusCreated, trNoMatchRec.Code, trNoMatchRec.Body.String())
	var trNoMatch TriggerResponse
	require.NoError(t, json.Unmarshal(trNoMatchRec.Body.Bytes(), &trNoMatch))

	// Trigger 3: types miss.
	trTypesMissRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "sim-types-miss",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"deploy.finished"},
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "finished",
		},
	})
	require.Equal(t, http.StatusCreated, trTypesMissRec.Code, trTypesMissRec.Body.String())
	var trTypesMiss TriggerResponse
	require.NoError(t, json.Unmarshal(trTypesMissRec.Body.Bytes(), &trTypesMiss))

	// AgentA creates its own endpoint + trigger for agent-scoped visibility tests.
	agentEpRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "agent-a-sim-hook",
	})
	require.Equal(t, http.StatusCreated, agentEpRec.Code, agentEpRec.Body.String())
	var agentEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(agentEpRec.Body.Bytes(), &agentEp))

	agentTrRec := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "agent-a-sim-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEp.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.received"},
		},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: f.agentA.ID,
			Message: "ping",
		},
	})
	require.Equal(t, http.StatusCreated, agentTrRec.Code, agentTrRec.Body.String())

	// Stored event with a unique sentinel value to verify no log/audit leakage.
	const secretSentinel = "SIMULATE_SENTINEL_NEVER_LOG_123456"
	eventTime := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	ev := &store.TriggerEvent{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "deploy.started",
		Subject:    "svc/" + secretSentinel,
		DedupKey:   "sim-dedup-1",
		OccurredAt: eventTime,
		ReceivedAt: eventTime,
		Attributes: map[string]string{
			"endpoint_name":  ep.Name,
			"signature_mode": store.WebhookSignatureModeScionV1,
			"delivery":       "deliv-sim-1",
			"secret_tag":     secretSentinel,
		},
		Payload:      `{"env":"prod","note":"` + secretSentinel + `"}`,
		PayloadBytes: 64,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    eventTime,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))

	agentEv := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     agentEp.ID,
		Type:         "webhook.received",
		Subject:      "agent-secret-subject",
		DedupKey:     "sim-dedup-agent",
		OccurredAt:   eventTime,
		ReceivedAt:   eventTime,
		Attributes:   map[string]string{"endpoint_name": agentEp.Name, "custom": "secret-val"},
		Payload:      `{"ok":true}`,
		PayloadBytes: 11,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    eventTime,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, agentEv))

	dqStore, ok := f.store.(store.DurableQueuePendingCounter)
	require.True(t, ok, "store must implement DurableQueuePendingCounter")

	t.Run("member allowed, full trace, zero DB writes, one content-free audit record", func(t *testing.T) {
		firesBefore, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		eventsBefore, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		queueBefore, err := dqStore.CountDurableQueuePending(ctx, trigger.EventQueueKind, f.projectID)
		require.NoError(t, err)
		agentsBefore, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)

		var logBuf bytes.Buffer
		prevLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(prevLogger) })

		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		assert.Equal(t, ev.ID, resp.Event.ID)
		assert.Equal(t, "deploy.started", resp.Event.Type)
		assert.Equal(t, ev.Subject, resp.Event.Subject, "users default to includeValues=true")
		assert.Equal(t, secretSentinel, resp.Event.Attributes["secret_tag"])
		assert.False(t, resp.Event.Synthetic)
		require.NotNil(t, resp.Event.ReceivedAt)

		require.Len(t, resp.Candidates, 3)

		// Candidate 0: matched
		c0 := resp.Candidates[0]
		assert.Equal(t, trMatch.ID, c0.Trigger.ID)
		assert.True(t, c0.Types.Match)
		assert.Equal(t, trigger.CandidateOutcomeMatched, c0.Outcome)
		assert.Equal(t, "1/1", c0.MatchedThrough)
		assert.Equal(t, "cel", c0.DecidedDialect)
		require.NotNil(t, c0.Subject)
		assert.Equal(t, ev.Subject, c0.Subject.Value)
		assert.Equal(t, store.TriggerSubjectModeSkip, c0.Subject.Mode)
		assert.Equal(t, trigger.SubjectPreviewFree, c0.Subject.Preview)
		require.Len(t, c0.Actions, 1)
		assert.Equal(t, store.TriggerActionDispatchAgent, c0.Actions[0].Type)
		assert.Equal(t, trigger.ActionCheckOK, c0.Actions[0].Validate)
		assert.Equal(t, trigger.ActionCheckOK, c0.Actions[0].Authority)
		assert.Contains(t, c0.Actions[0].Note, "template default")
		require.NotNil(t, c0.Limits)
		assert.Equal(t, trigger.LimitPreviewOK, c0.Limits.Rate)
		assert.Equal(t, trigger.LimitPreviewOK, c0.Limits.Concurrency)

		// Candidate 1: element 2 failed (false)
		c1 := resp.Candidates[1]
		assert.Equal(t, trNoMatch.ID, c1.Trigger.ID)
		assert.True(t, c1.Types.Match)
		assert.Equal(t, trigger.CandidateOutcomeNoMatch, c1.Outcome)
		assert.Equal(t, trigger.CandidateReasonElementFalse, c1.Reason)
		assert.Equal(t, "2/2", c1.MatchedThrough)
		require.Len(t, c1.Elements, 2)
		assert.Equal(t, triggerrule.MatchClassMatched, c1.Elements[0].Class)
		assert.Equal(t, triggerrule.MatchClassFalse, c1.Elements[1].Class)

		// Candidate 2: types miss
		c2 := resp.Candidates[2]
		assert.Equal(t, trTypesMiss.ID, c2.Trigger.ID)
		assert.False(t, c2.Types.Match)
		assert.Equal(t, trigger.CandidateOutcomeNoMatch, c2.Outcome)
		assert.Equal(t, trigger.CandidateReasonTypes, c2.Reason)

		// ZERO new rows in trigger_fires, trigger_subject_claims, durablequeueitem, trigger_events, agents.
		firesAfter, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(firesBefore.Items), len(firesAfter.Items), "simulate must insert zero trigger_fires rows")

		_, claimErr := f.store.GetActiveTriggerSubjectClaim(ctx, trMatch.ID, 0, ev.Subject)
		assert.ErrorIs(t, claimErr, store.ErrNotFound, "simulate must insert zero trigger_subject_claims rows")

		queueAfter, err := dqStore.CountDurableQueuePending(ctx, trigger.EventQueueKind, f.projectID)
		require.NoError(t, err)
		assert.Equal(t, queueBefore, queueAfter, "simulate must insert zero durablequeueitem rows")

		eventsAfter, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(eventsBefore.Items), len(eventsAfter.Items), "simulate must insert zero trigger_events rows")

		agentsAfter, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(agentsBefore.Items), len(agentsAfter.Items), "simulate must create zero agents")

		// One audit record with IDs and counts only; sentinel never in logs.
		recs := auditSink.snapshot()
		require.Len(t, recs, 1)
		assert.Equal(t, f.projectID, recs[0].ProjectID)
		assert.Equal(t, ev.ID, recs[0].EventID)
		assert.Equal(t, 3, recs[0].CandidateCount)
		assert.Equal(t, 1, recs[0].MatchedCount)
		assert.False(t, recs[0].Synthetic)
		assert.NotContains(t, logBuf.String(), secretSentinel)
	})

	t.Run("explain no-match event includes rules-changed-since note when trigger updated after event", func(t *testing.T) {
		oldTime := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
		oldEv := &store.TriggerEvent{
			ID:           api.NewUUID(),
			ProjectID:    f.projectID,
			SourceKind:   store.TriggerSourceKindWebhook,
			SourceID:     ep.ID,
			Type:         "deploy.started",
			Subject:      "svc/old",
			DedupKey:     "sim-dedup-old",
			OccurredAt:   oldTime,
			ReceivedAt:   oldTime,
			Attributes:   map[string]string{"endpoint_name": ep.Name},
			Payload:      `{"env":"dev"}`,
			PayloadBytes: 13,
			Status:       store.TriggerEventStatusProcessed,
			MatchCount:   0,
			CreatedAt:    oldTime,
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, oldEv))

		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: oldEv.ID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.Notes, "rules changed since this event; trace reflects current rules")
		for _, c := range resp.Candidates {
			assert.Equal(t, trigger.CandidateOutcomeNoMatch, c.Outcome)
		}
	})

	t.Run("authz: outsider refused, cross-project agent refused, agent includeValues defaults false", func(t *testing.T) {
		// Outsider -> 403
		rec := f.doTrigger(t, outsiderAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Unauthenticated -> 401
		rec = f.doTrigger(t, nil, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusUnauthorized, rec.Code)

		// Cross-project agent -> 403
		otherProjAgent := &agentIdentityWrapper{&AgentTokenClaims{
			ProjectID: "other-proj",
			Scopes:    ScopesForRole(AgentRoleBaseline),
		}}
		rec = f.doTrigger(t, otherProjAgent, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// AgentA on owner's event -> 404 (no visibility on owner's endpoint event)
		rec = f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)

		// AgentA on its own event -> 200 with includeValues=false by default
		rec = f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: agentEv.ID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var agentResp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agentResp))
		assert.Empty(t, agentResp.Event.Subject, "agent default includeValues must be false")
		assert.Empty(t, agentResp.Event.Attributes, "agent default includeValues must omit attributes")
		require.Len(t, agentResp.Candidates, 1)
		require.NotNil(t, agentResp.Candidates[0].Subject)
		assert.Empty(t, agentResp.Candidates[0].Subject.Value)

		// AgentA explicitly requesting includeValues=true -> values included
		wantTrue := true
		rec = f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:       agentEv.ID,
			IncludeValues: &wantTrue,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var agentRespVals SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agentRespVals))
		assert.Equal(t, "agent-secret-subject", agentRespVals.Event.Subject)
		assert.Equal(t, "secret-val", agentRespVals.Event.Attributes["custom"])
	})

	t.Run("System One element reports not_evaluated with zero dialect calls", func(t *testing.T) {
		fakeS1 := &failingSimSystemOneDialect{t: t}
		celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
		require.NoError(t, err)
		celDialect, err := ruleengine.NewCELDialect(celEng)
		require.NoError(t, err)
		re := ruleengine.NewEngine()
		require.NoError(t, re.Register(celDialect))
		require.NoError(t, re.Register(fakeS1))
		require.NoError(t, re.AllowConsumerDialects(
			triggerrule.ConsumerName,
			ruleengine.Grant(ruleengine.DialectCEL),
			ruleengine.GrantIO("system_one"),
		))
		s1Rules, err := triggerrule.New(re)
		require.NoError(t, err)

		origRules := f.srv.triggerRules
		f.srv.triggerRules = s1Rules
		t.Cleanup(func() { f.srv.triggerRules = origRules })

		// Insert a trigger with a system_one element directly in store.
		s1Trig := &store.Trigger{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			Name:       "sim-s1-trig",
			Status:     store.TriggerStatusActive,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			MatchTypes: []string{"deploy.started"},
			MatchRules: []store.TriggerMatchRule{
				{Dialect: "cel", Expr: `event.payload.env == "prod"`},
				{Dialect: "system_one", Expr: `Is this risky?`},
				{Dialect: "cel", Expr: `true`},
			},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"` + f.agentA.ID + `","message":"alert"}`,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, s1Trig))

		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{s1Trig.ID},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Candidates, 1)
		c := resp.Candidates[0]
		assert.Equal(t, trigger.CandidateOutcomeUndetermined, c.Outcome)
		assert.Equal(t, trigger.CandidateReasonNotEvaluated, c.Reason)
		assert.Equal(t, "2/3", c.MatchedThrough)
		assert.Equal(t, []int{3}, c.Unexecuted)
		require.Len(t, c.Elements, 2)
		assert.Equal(t, triggerrule.MatchClassMatched, c.Elements[0].Class)
		assert.Equal(t, triggerrule.MatchClassNotEvaluated, c.Elements[1].Class)
		assert.Contains(t, resp.Notes, "1 System One element not evaluated")
		assert.Zero(t, fakeS1.compileCalls.Load())
		assert.Zero(t, fakeS1.evalCalls.Load())
	})

	t.Run("experiment hub.triggers off returns 404", func(t *testing.T) {
		setExperimentDefaultForTest(t, f.srv, experiments.Triggers, false)
		t.Cleanup(func() { setExperimentDefaultForTest(t, f.srv, experiments.Triggers, true) })

		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("O3: per-project replica rate cap enforces 1 simulate per 250ms (429)", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(250 * time.Millisecond)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(-1) })

		rec1 := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

		rec2 := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: ev.ID,
		})
		assert.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
		assert.Contains(t, rec2.Body.String(), ErrCodeRateLimited)
	})

	t.Run("O4: explicit triggerIds whose source does not match event reports source_mismatch", func(t *testing.T) {
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{trMatch.ID},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		// Create a trigger bound to a different endpoint (agentEp) and simulate it against owner's ep event.
		otherEpTrig := &store.Trigger{
			ID:            api.NewUUID(),
			ProjectID:     f.projectID,
			Name:          "sim-other-ep-trig",
			Status:        store.TriggerStatusActive,
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      agentEp.ID,
			MatchTypes:    []string{"deploy.started"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"` + f.agentA.ID + `","message":"hi"}`,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, otherEpTrig))

		recMismatch := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{otherEpTrig.ID},
		})
		require.Equal(t, http.StatusOK, recMismatch.Code, recMismatch.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(recMismatch.Body.Bytes(), &resp))
		require.Len(t, resp.Candidates, 1)
		assert.Equal(t, trigger.CandidateOutcomeSkipped, resp.Candidates[0].Outcome)
		assert.Equal(t, trigger.CandidateReasonSourceMismatch, resp.Candidates[0].Reason)
	})

	t.Run("R1: pure dry-run action preview writes zero scheduled-exec audits, zero mutation audits, and zero event publishes", func(t *testing.T) {
		execAuditor := &spySimulateExecAuditor{}
		origAudit := f.srv.GetAuditLogger()
		f.srv.SetAuditLogger(execAuditor)
		t.Cleanup(func() { f.srv.SetAuditLogger(origAudit) })

		evPub := &spySimulateEventPublisher{}
		origPub := f.srv.events
		f.srv.SetEventPublisher(evPub)
		t.Cleanup(func() { f.srv.SetEventPublisher(origPub) })

		// 1. Exec trigger (experiment off -> Preauthorize skipExecFire; and stopped agent -> Authorize skipExecFire).
		execTrig := &store.Trigger{
			ID:            api.NewUUID(),
			ProjectID:     f.projectID,
			Name:          "sim-exec-r1",
			Status:        store.TriggerStatusActive,
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      ep.ID,
			MatchTypes:    []string{"deploy.started"},
			ActionType:    store.TriggerActionExec,
			ActionPayload: `{"agentId":"` + f.agentA.ID + `","command":["true"],"timeoutSeconds":10}`,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind: "user",
				InitiatorPrincipalID:   f.owner.ID,
				AuthorizationRevision:  1,
			},
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, execTrig))

		// 2. Dispatch_agent trigger authored by member requesting "full" role, then revoke/deny CanDelegate
		// by giving the author a viewer-only role (or requesting admin/full role that member cannot delegate).
		memberDenyTrig := &store.Trigger{
			ID:            api.NewUUID(),
			ProjectID:     f.projectID,
			Name:          "sim-delegate-deny-r1",
			Status:        store.TriggerStatusActive,
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      ep.ID,
			MatchTypes:    []string{"deploy.started"},
			ActionType:    store.TriggerActionDispatchAgent,
			ActionPayload: `{"template":"default","task":"hi","agentRole":"full"}`,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind: "user",
				InitiatorPrincipalID:   f.member.ID,
				AuthorizationRevision:  1,
			},
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, memberDenyTrig))

		mutBefore, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{Limit: 200})
		require.NoError(t, err)

		// (a) exec with hub.exec_schedules off -> authority: skipped, 0 scheduled-exec audits
		setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, false)
		recExecOff := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{execTrig.ID},
		})
		require.Equal(t, http.StatusOK, recExecOff.Code, recExecOff.Body.String())
		var respExecOff SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(recExecOff.Body.Bytes(), &respExecOff))
		require.Len(t, respExecOff.Candidates, 1)
		require.Len(t, respExecOff.Candidates[0].Actions, 1)
		assert.Equal(t, trigger.ActionCheckSkipped, respExecOff.Candidates[0].Actions[0].Authority)
		assert.Empty(t, execAuditor.snapshot(), "simulate with exec experiment off must emit zero scheduled-exec audits")

		// (b) exec with hub.exec_schedules on + stopped target agent -> Authorize skipExecFire, 0 scheduled-exec audits
		setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
		t.Cleanup(func() { setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, false) })
		recExecStopped := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{execTrig.ID},
		})
		require.Equal(t, http.StatusOK, recExecStopped.Code, recExecStopped.Body.String())
		assert.Empty(t, execAuditor.snapshot(), "simulate with stopped exec target must emit zero scheduled-exec audits")

		// (c) dispatch_agent with CanDelegate deny -> authority: refused, 0 new mutation-audit rows
		recDelegateDeny := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{memberDenyTrig.ID},
		})
		require.Equal(t, http.StatusOK, recDelegateDeny.Code, recDelegateDeny.Body.String())
		var respDeny SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(recDelegateDeny.Body.Bytes(), &respDeny))
		require.Len(t, respDeny.Candidates, 1)
		require.Len(t, respDeny.Candidates[0].Actions, 1)
		assert.Equal(t, trigger.ActionCheckRefused, respDeny.Candidates[0].Actions[0].Authority)

		mutAfter, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{Limit: 200})
		require.NoError(t, err)
		assert.Equal(t, len(mutBefore), len(mutAfter), "simulate with CanDelegate deny must write zero mutation_audit rows")
		assert.Zero(t, evPub.count.Load(), "simulate must publish zero event-bus events")
	})

	t.Run("R2: dry-run GitHub enrichment writes no project.GitHubAppStatus and publishes no project-updated", func(t *testing.T) {
		setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, true)
		t.Cleanup(func() { setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, false) })

		evPub := &spySimulateEventPublisher{}
		origPub := f.srv.events
		f.srv.SetEventPublisher(evPub)
		t.Cleanup(func() { f.srv.SetEventPublisher(origPub) })

		// Bind a GitHub installation to f.projectID with GitHubAppStatus == nil.
		instID := int64(99001)
		require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: instID,
			AccountLogin:   "org",
			AccountType:    "Organization",
			AppID:          12345,
			Status:         store.GitHubInstallationStatusActive,
		}))
		proj, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		proj.GitHubInstallationID = &instID
		proj.GitHubAppStatus = nil
		require.NoError(t, f.store.UpdateProject(ctx, proj))
		// Mark f.owner as super-admin so authorizeGitHubAppAssociation passes via admin binding.
		rd, err := f.store.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      f.owner.ID,
			RoleDefinitionID: rd.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)
		// Update binding actor so admin-binding check passes.
		proj.CreatedBy = f.owner.ID
		require.NoError(t, f.store.UpdateProject(ctx, proj))
		// Reset any publish counts from setup.
		evPub.count.Store(0)

		ghTrig := &store.Trigger{
			ID:            api.NewUUID(),
			ProjectID:     f.projectID,
			Name:          "sim-gh-r2",
			Status:        store.TriggerStatusActive,
			SourceKind:    store.TriggerSourceKindGitHub,
			SourceID:      "",
			MatchTypes:    []string{"issue_comment.created"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"` + f.agentA.ID + `","message":"hi"}`,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, ghTrig))

		// (a) Unenriched PR issue_comment event (no "enriched" attribute) -> runs dry-run enricher,
		// hits mint path, MUST NOT write project.GitHubAppStatus or publish project-updated.
		unenrichedEv := &store.TriggerEvent{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "99001",
			Type:       "issue_comment.created",
			Subject:    "github:org/repo#1",
			DedupKey:   "sim-gh-unenriched-1",
			OccurredAt: eventTime,
			ReceivedAt: eventTime,
			Attributes: map[string]string{
				"event":           "issue_comment",
				"is_pull_request": "true",
				"repo":            "org/repo",
				"number":          "1",
			},
			Payload:      `{"action":"created"}`,
			PayloadBytes: 20,
			Status:       store.TriggerEventStatusProcessed,
			CreatedAt:    eventTime,
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, unenrichedEv))

		recUnenriched := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    unenrichedEv.ID,
			TriggerIDs: []string{ghTrig.ID},
		})
		require.Equal(t, http.StatusOK, recUnenriched.Code, recUnenriched.Body.String())
		var respUnenriched SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(recUnenriched.Body.Bytes(), &respUnenriched))

		projAfter, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		assert.Nil(t, projAfter.GitHubAppStatus, "dry-run GitHub enrichment must NOT write project.GitHubAppStatus")
		assert.Zero(t, evPub.count.Load(), "dry-run GitHub enrichment must NOT publish project-updated")

		// (b) Stored-enriched PR issue_comment event -> prefers stored enrichment, zero mint/status/publish.
		storedEnrichedEv := &store.TriggerEvent{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "99001",
			Type:       "issue_comment.created",
			Subject:    "github:org/repo#2",
			DedupKey:   "sim-gh-stored-1",
			OccurredAt: eventTime,
			ReceivedAt: eventTime,
			Attributes: map[string]string{
				"event":           "issue_comment",
				"is_pull_request": "true",
				"repo":            "org/repo",
				"number":          "2",
				"enriched":        "true",
			},
			Payload:      `{"action":"created"}`,
			PayloadBytes: 20,
			Status:       store.TriggerEventStatusProcessed,
			CreatedAt:    eventTime,
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, storedEnrichedEv))

		recStored := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    storedEnrichedEv.ID,
			TriggerIDs: []string{ghTrig.ID},
		})
		require.Equal(t, http.StatusOK, recStored.Code, recStored.Body.String())
		var respStored SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(recStored.Body.Bytes(), &respStored))
		assert.Contains(t, respStored.Notes, "enrichment: stored")
		assert.NotContains(t, respStored.Notes, "source enrichment run now, not as of the event")

		projAfter2, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		assert.Nil(t, projAfter2.GitHubAppStatus, "stored-enriched simulate must NOT write project.GitHubAppStatus")
		assert.Zero(t, evPub.count.Load(), "stored-enriched simulate must NOT publish project-updated")
	})
}

type spySimulateExecAuditor struct {
	*LogAuditLogger
	mu      sync.Mutex
	records []*ScheduledExecEvent
}

var (
	_ AuditLogger          = (*spySimulateExecAuditor)(nil)
	_ scheduledExecAuditor = (*spySimulateExecAuditor)(nil)
)

func (s *spySimulateExecAuditor) LogScheduledExecEvent(_ context.Context, ev *ScheduledExecEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev != nil {
		cp := *ev
		s.records = append(s.records, &cp)
	}
	return nil
}

func (s *spySimulateExecAuditor) snapshot() []*ScheduledExecEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ScheduledExecEvent, len(s.records))
	copy(out, s.records)
	return out
}

type spySimulateEventPublisher struct {
	noopEventPublisher
	count atomic.Int32
}

var _ EventPublisher = (*spySimulateEventPublisher)(nil)

func (p *spySimulateEventPublisher) PublishProjectUpdated(_ context.Context, _ *store.Project) {
	p.count.Add(1)
}
func (p *spySimulateEventPublisher) PublishAgentCreated(_ context.Context, _ *store.Agent) {
	p.count.Add(1)
}
func (p *spySimulateEventPublisher) PublishAgentStatus(_ context.Context, _ *store.Agent) {
	p.count.Add(1)
}
