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
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/rebuildpreflight"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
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

		// Copy authentic owner attribution + ceiling from trMatch so M1 passes and
		// dry run reaches System One evaluation (D1 + S1 -> not_evaluated).
		ownerStoredTrig, err := f.store.GetTrigger(ctx, trMatch.ID)
		require.NoError(t, err)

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
			ActionType:           store.TriggerActionMessage,
			ActionPayload:        `{"agentId":"` + f.agentA.ID + `","message":"alert"}`,
			InitiatorAttribution: ownerStoredTrig.InitiatorAttribution,
			AuthorityCeiling:     ownerStoredTrig.AuthorityCeiling,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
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
		assert.Contains(t, resp.Notes, "System One instance allow-list (D1) is not evaluated in dry run")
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

	t.Run("exhaustive dry-run purity: full DB census + every audit/event/mint seam across all actions and enrichment paths", func(t *testing.T) {
		setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, true)
		setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
		setExperimentDefaultForTest(t, f.srv, conduitExperiment, true)
		t.Cleanup(func() {
			setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, false)
			setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, false)
			setExperimentDefaultForTest(t, f.srv, conduitExperiment, false)
		})

		// Fake GitHub API server: counts mint calls on /access_tokens, toggles
		// mint failure vs success, and serves PR #42 for enrichment.
		var mintCount atomic.Int32
		var mintFail atomic.Bool
		var prFetchCount atomic.Int32
		fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          12345,
					"slug":        "sim-app",
					"permissions": map[string]string{"pull_requests": "read", "issues": "write", "metadata": "read"},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
				mintCount.Add(1)
				if mintFail.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"simulated mint failure"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      "ghs_sim_dryrun_token",
					"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/org/repo/pulls/42":
				prFetchCount.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"number":42,"title":"sim PR","draft":false,"state":"open","head":{"ref":"feat/sim","sha":"abc123"},"base":{"ref":"main","sha":"def456"},"user":{"login":"octocat"},"labels":[{"name":"ready"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer fakeGH.Close()

		f.srv.mu.Lock()
		origGH := f.srv.config.GitHubAppConfig
		f.srv.config.GitHubAppConfig.AppID = 12345
		f.srv.config.GitHubAppConfig.AppSlug = "sim-app"
		f.srv.config.GitHubAppConfig.PrivateKey = simTestRSAPrivateKeyPEM(t)
		f.srv.config.GitHubAppConfig.APIBaseURL = fakeGH.URL
		f.srv.config.GitHubAppConfig.WebhooksEnabled = true
		f.srv.config.GitHubAppConfig.WebhookSecret = "sim-webhook-secret"
		f.srv.mu.Unlock()
		t.Cleanup(func() {
			f.srv.mu.Lock()
			f.srv.config.GitHubAppConfig = origGH
			f.srv.mu.Unlock()
		})

		// Associate f.projectID with installation 99001 + org/repo via valid super-admin binding,
		// keeping GitHubAppStatus == nil so any status write is immediately visible.
		instID := int64(99001)
		require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
			InstallationID: instID,
			AccountLogin:   "org",
			AccountType:    "Organization",
			AppID:          12345,
			Repositories:   []string{"org/repo"},
			Status:         store.GitHubInstallationStatusActive,
		}))
		superAdminRD, err := f.store.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      f.owner.ID,
			RoleDefinitionID: superAdminRD.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
			CreatedBy:        store.SystemReconcileCreatedBy,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)

		proj, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		remote := fmt.Sprintf("https://%s/org/repo.git", f.srv.githubAppWebHost())
		proj.GitRemote = remote
		proj.GitHubInstallationID = &instID
		proj.GitHubAppStatus = nil
		if proj.Annotations == nil {
			proj.Annotations = map[string]string{}
		}
		bindingRaw, err := json.Marshal(githubInstallationBinding{
			InstallationID: instID,
			Remote:         util.NormalizeGitRemote(remote),
			BoundBy:        f.owner.ID,
			BoundAt:        time.Now().UTC(),
		})
		require.NoError(t, err)
		proj.Annotations[githubInstallationBindingAnnotation] = string(bindingRaw)
		require.NoError(t, f.store.UpdateProject(ctx, proj))
		f.srv.invalidateGitHubAssociation(proj.ID)

		// Create two dedicated agents: stoppedAgent (purely stopped, for exec target-not-running)
		// and heldAgent (running with an active hold, for message fireStanding target-held refusal).
		stoppedAgent := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "sim-stopped-agent",
			Name:      "sim-stopped-agent",
			ProjectID: f.projectID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: f.owner.ID,
			OwnerID:   f.owner.ID,
			Ancestry:  []string{f.owner.ID},
			Created:   time.Now().UTC(),
			Updated:   time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateAgent(ctx, stoppedAgent))

		heldAgent := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "sim-held-agent",
			Name:      "sim-held-agent",
			ProjectID: f.projectID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: f.owner.ID,
			OwnerID:   f.owner.ID,
			Ancestry:  []string{f.owner.ID},
			Created:   time.Now().UTC(),
			Updated:   time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateAgent(ctx, heldAgent))

		// Create a dedicated author who starts as project owner so they can author real triggers
		// with full attribution + ceiling, and whose project role binding we then revoke to exercise
		// live Decide denials (R1a: agent.create, github_trigger.comment, agent.message).
		revokedUser := &store.User{
			ID:          api.NewUUID(),
			Email:       "revoked-author@triggers.example.com",
			DisplayName: "Revoked Author",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateUser(ctx, revokedUser))
		revokedAuth := NewAuthenticatedUser(revokedUser.ID, revokedUser.Email, revokedUser.DisplayName, revokedUser.Role, "api")
		projOwnerRD, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
		require.NoError(t, err)
		revokedBinding, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      revokedUser.ID,
			RoleDefinitionID: projOwnerRD.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)

		createTrig := func(auth UserIdentity, req CreateTriggerRequest) TriggerResponse {
			t.Helper()
			rec := f.doTrigger(t, auth, "", http.MethodPost, req)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var out TriggerResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
			return out
		}

		// Author all triggers through the real HTTP endpoint so recorded authority + ceilings are genuine.
		trMsgAllow := createTrig(f.ownerAuth, CreateTriggerRequest{
			Name:   "purity-msg-allow",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi"},
		})
		trMsgDeny := createTrig(revokedAuth, CreateTriggerRequest{
			Name:   "purity-msg-deny",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentA.ID, Message: "hi"},
		})
		trExecAllow := createTrig(f.ownerAuth, CreateTriggerRequest{
			Name:   "purity-exec-allow",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionExec, AgentID: f.agentA.ID, Command: []string{"true"}, TimeoutSeconds: 10},
		})
		trExecStopped := createTrig(f.ownerAuth, CreateTriggerRequest{
			Name:   "purity-exec-stopped",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionExec, AgentID: stoppedAgent.ID, Command: []string{"true"}, TimeoutSeconds: 10},
		})
		trDispatchAllow := createTrig(f.memberAuth, CreateTriggerRequest{
			Name:   "purity-dispatch-allow",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "default", Task: "hi"},
		})
		// Author trDispatchCanDelegate as a full-role agent (agentCD) delegated by cdDelegator
		// (initially project-owner), then demote cdDelegator to a custom role holding ONLY
		// ["agent.read", "agent.create"]. At simulate time, ceilingFilteredAgentScopes keeps
		// ScopeAgentCreate (so resolveRecordedAuthority and agentCreateDecision PASS) while
		// stripping project:secret:read / agent:lifecycle so CanDelegate(AgentRoleFull) enters
		// canAgentDelegateToAgent and DENIES (mirroring firecore_test.go:1388-1426; defeats MH1b).
		cdDelegator := &store.User{
			ID:          api.NewUUID(),
			Email:       "cd-delegator@triggers.example.com",
			DisplayName: "CD Delegator",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateUser(ctx, cdDelegator))
		cdDelegatorBinding, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      cdDelegator.ID,
			RoleDefinitionID: projOwnerRD.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)
		agentCD := &store.Agent{
			ID:        api.NewUUID(),
			Slug:      "sim-cd-agent",
			Name:      "sim-cd-agent",
			ProjectID: f.projectID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: cdDelegator.ID,
			OwnerID:   cdDelegator.ID,
			Ancestry:  []string{cdDelegator.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleFull),
			},
			Created: time.Now().UTC(),
			Updated: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateAgent(ctx, agentCD))
		cdInitEdgeID := api.NewUUID()
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            cdInitEdgeID,
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   cdDelegator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    agentCD.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.projectID,
			Role:          string(AgentRoleFull),
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    cdDelegator.ID,
				SourceCredentialKind: store.SourceCredentialSession,
			},
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			Active:        true,
			CreatedAt:     time.Now().UTC(),
		}))
		agentCDAuth := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: agentCD.ID},
			ProjectID: f.projectID,
			Scopes:    ScopesForRole(AgentRoleFull),
			Ancestry:  []string{cdDelegator.ID},
		}}
		cdEpRec := f.doWebhookEndpoint(t, agentCDAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
			Name: "sim-cd-hook",
		})
		require.Equal(t, http.StatusCreated, cdEpRec.Code, cdEpRec.Body.String())
		var cdEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(cdEpRec.Body.Bytes(), &cdEp))

		trDispatchCanDelegateRec := f.doTrigger(t, agentCDAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   "purity-dispatch-candelegate",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: cdEp.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "default", Task: "hi", AgentRole: string(AgentRoleFull)},
		})
		require.Equal(t, http.StatusCreated, trDispatchCanDelegateRec.Code, trDispatchCanDelegateRec.Body.String())
		var trDispatchCanDelegate TriggerResponse
		require.NoError(t, json.Unmarshal(trDispatchCanDelegateRec.Body.Bytes(), &trDispatchCanDelegate))
		storedCD, err := f.store.GetTrigger(ctx, trDispatchCanDelegate.ID)
		require.NoError(t, err)
		storedCD.SourceID = ep.ID
		require.NoError(t, f.store.UpdateTrigger(ctx, storedCD, store.TriggerFieldMask{SourceID: true}, storedCD.Revision, nil))

		// Replace agentCD's active delegation edge with the narrow bounded ceiling verbatim from
		// firecore_test.go:1417-1441 (PermissionIDs: ["agent.create"]) and demote cdDelegator to
		// ["agent.read", "agent.create"] (firecore_test.go:1414). At fire time, resolveFireAgent
		// filters agentCD's scopes through ceilingFilteredAgentScopes (keeping ScopeAgentCreate so
		// agentCreateDecision passes, while dropping the remaining AgentRoleFull scopes so
		// CanDelegate(AgentRoleFull) -> canAgentDelegateToAgent returns Allowed=false and reaches
		// the MH1b emitMutationAudit guard in action_dispatch_agent.go:850-861).
		deactivated, err := f.store.DeactivateDelegationEdge(ctx, store.DelegationPrincipalAgent, agentCD.ID, cdInitEdgeID, store.Deactivation{
			Cause: store.EdgeDeactivationReincarnateReplaced,
			OpID:  "sim-cd-narrow",
		})
		require.NoError(t, err)
		require.Equal(t, 1, deactivated)
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            api.NewUUID(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   cdDelegator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    agentCD.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.projectID,
			Role:          string(AgentRoleFull),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    cdDelegator.ID,
				SourceCredentialKind: store.SourceCredentialUAT,
				SourceCredentialID:   "uat-narrow",
			},
			EffectCeiling: store.EffectCeiling{
				Kind:              store.EffectCeilingBounded,
				Version:           permissions.CeilingVersionV1,
				PermissionIDs:     []string{"agent.create"},
				BoundaryKind:      string(permissions.BoundaryKindProject),
				BoundaryProjectID: f.projectID,
			},
			CreatedAt: time.Now().UTC(),
		}))
		require.NoError(t, f.store.DeleteRoleBinding(ctx, cdDelegatorBinding.ID))
		cdCreateOnlyRD, err := f.store.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        "sim-cd-create-only-role",
			Description: "test role with agent.read and agent.create only",
			ScopeType:   store.RoleScopeProject,
			Permissions: []string{"agent.read", "agent.create"},
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		})
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      cdDelegator.ID,
			RoleDefinitionID: cdCreateOnlyRD.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)

		trDispatchLostCreate := createTrig(revokedAuth, CreateTriggerRequest{
			Name:   "purity-dispatch-lost-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "default", Task: "hi"},
		})
		trGHCommentAllow := createTrig(f.ownerAuth, CreateTriggerRequest{
			Name:   "purity-gh-comment-allow",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{Type: store.TriggerActionGitHubComment, Body: "ack", Target: "event"},
		})
		trGHCommentDeny := createTrig(revokedAuth, CreateTriggerRequest{
			Name:   "purity-gh-comment-deny",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{Type: store.TriggerActionGitHubComment, Body: "ack", Target: "event"},
		})

		trMsgHeld := createTrig(f.ownerAuth, CreateTriggerRequest{
			Name:   "purity-msg-held",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"deploy.started"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: heldAgent.ID, Message: "hi"},
		})

		// Now stop stoppedAgent (no hold, so trExecStopped reaches validateAgentRunning -> execReasonTargetNotRunning),
		// place an active hold on heldAgent (so trMsgHeld reaches fireStanding -> MH4 Warn guard), and demote
		// revokedUser from project-owner to project-viewer so project admission PASSES in resolveRecordedAuthority
		// while hook-level Decide denies agent.message, agent.create, and github_trigger.comment.
		stoppedAgent.Phase = string(state.PhaseStopped)
		require.NoError(t, f.store.UpdateAgent(ctx, stoppedAgent))
		require.NoError(t, f.store.UpdateAgentStatus(ctx, stoppedAgent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))
		_, err = f.store.CreateAgentHolds(ctx, []*store.AgentHold{{
			ID:                api.NewUUID(),
			AgentID:           heldAgent.ID,
			ProjectID:         f.projectID,
			Cause:             store.AgentHoldCauseOwnerAccessEnded,
			RootPrincipalType: store.AgentHoldRootUser,
			RootPrincipalID:   f.owner.ID,
			Trigger:           store.MembershipLossTriggerMemberRemove,
			ActorKind:         "system",
			ActorID:           "hub",
			CorrelationID:     "sim-purity-hold",
			CreatedAt:         time.Now().UTC(),
		}})
		require.NoError(t, err)

		require.NoError(t, f.store.DeleteRoleBinding(ctx, revokedBinding.ID))
		projViewerRD, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			PrincipalType:    "user",
			PrincipalID:      revokedUser.ID,
			RoleDefinitionID: projViewerRD.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)

		// Create 3 GitHub PR issue_comment events: unenriched (fail), unenriched (run), stored-enriched.
		mkGHEvent := func(dedup string, enriched bool) *store.TriggerEvent {
			t.Helper()
			attrs := map[string]string{
				"event":           "issue_comment",
				"is_pull_request": "true",
				"repo":            "org/repo",
				"number":          "42",
				"delivery":        "gh-deliv-" + dedup,
			}
			if enriched {
				attrs["enriched"] = "true"
			}
			e := &store.TriggerEvent{
				ID:           api.NewUUID(),
				ProjectID:    f.projectID,
				SourceKind:   store.TriggerSourceKindGitHub,
				SourceID:     "99001",
				Type:         "github.issue_comment.created",
				Subject:      "github:org/repo#42",
				DedupKey:     dedup,
				OccurredAt:   eventTime,
				ReceivedAt:   eventTime,
				Attributes:   attrs,
				Payload:      `{"action":"created"}`,
				PayloadBytes: 20,
				Status:       store.TriggerEventStatusProcessed,
				CreatedAt:    eventTime,
			}
			require.NoError(t, f.store.CreateTriggerEvent(ctx, e))
			return e
		}
		ghEvFail := mkGHEvent("sim-purity-gh-fail", false)
		ghEvPermUnavail := mkGHEvent("sim-purity-gh-perm-unavail", false)
		ghEvClientUnavail := mkGHEvent("sim-purity-gh-client-unavail", false)
		ghEvRun := mkGHEvent("sim-purity-gh-run", false)
		ghEvRunCacheHit := mkGHEvent("sim-purity-gh-cachehit", false)
		ghEvStored := mkGHEvent("sim-purity-gh-stored", true)

		// Install a failing System One dialect spy so D2 (agent-authored), M1 (de-roled principal),
		// and D1+S1 (authorized principal -> not_evaluated) are exercised inside the full purity
		// census window with zero provider/egress calls, zero DB writes, and zero decision-audit leaks.
		purityS1Spy := &failingSimSystemOneDialect{t: t}
		purityCelEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
		require.NoError(t, err)
		purityCelDialect, err := ruleengine.NewCELDialect(purityCelEng)
		require.NoError(t, err)
		purityRE := ruleengine.NewEngine()
		require.NoError(t, purityRE.Register(purityCelDialect))
		require.NoError(t, purityRE.Register(purityS1Spy))
		require.NoError(t, purityRE.AllowConsumerDialects(
			triggerrule.ConsumerName,
			ruleengine.Grant(ruleengine.DialectCEL),
			ruleengine.GrantIO("system_one"),
		))
		purityS1Rules, err := triggerrule.New(purityRE)
		require.NoError(t, err)
		origPurityRules := f.srv.triggerRules
		f.srv.triggerRules = purityS1Rules
		t.Cleanup(func() { f.srv.triggerRules = origPurityRules })

		ownerMsgStored, err := f.store.GetTrigger(ctx, trMsgAllow.ID)
		require.NoError(t, err)
		revokedMsgStored, err := f.store.GetTrigger(ctx, trMsgDeny.ID)
		require.NoError(t, err)

		s1MatchRules := []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.payload.env == "prod"`},
			{Dialect: "system_one", Expr: `Is this risky?`},
		}
		trS1Agent := &store.Trigger{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			Name:       "purity-s1-d2-agent",
			Status:     store.TriggerStatusActive,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			MatchTypes: []string{"deploy.started"},
			MatchRules: s1MatchRules,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  "agent",
				InitiatorPrincipalID:    f.agentA.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"` + f.agentA.ID + `","message":"hi"}`,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trS1Agent))

		trS1Revoked := &store.Trigger{
			ID:                   api.NewUUID(),
			ProjectID:            f.projectID,
			Name:                 "purity-s1-m1-revoked",
			Status:               store.TriggerStatusActive,
			SourceKind:           store.TriggerSourceKindWebhook,
			SourceID:             ep.ID,
			MatchTypes:           []string{"deploy.started"},
			MatchRules:           s1MatchRules,
			InitiatorAttribution: revokedMsgStored.InitiatorAttribution,
			AuthorityCeiling:     revokedMsgStored.AuthorityCeiling,
			ActionType:           store.TriggerActionMessage,
			ActionPayload:        `{"agentId":"` + f.agentA.ID + `","message":"hi"}`,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trS1Revoked))

		trS1Allowed := &store.Trigger{
			ID:                   api.NewUUID(),
			ProjectID:            f.projectID,
			Name:                 "purity-s1-d1-allowed",
			Status:               store.TriggerStatusActive,
			SourceKind:           store.TriggerSourceKindWebhook,
			SourceID:             ep.ID,
			MatchTypes:           []string{"deploy.started"},
			MatchRules:           s1MatchRules,
			InitiatorAttribution: ownerMsgStored.InitiatorAttribution,
			AuthorityCeiling:     ownerMsgStored.AuthorityCeiling,
			ActionType:           store.TriggerActionMessage,
			ActionPayload:        `{"agentId":"` + f.agentA.ID + `","message":"hi"}`,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trS1Allowed))

		// === INSTALL EVERY WRITE SEAM SPY + SNAPSHOT FULL DATABASE CENSUS ===
		auditSpy := &spySimulateAuditLogger{}
		origAudit := f.srv.GetAuditLogger()
		f.srv.SetAuditLogger(auditSpy)
		t.Cleanup(func() { f.srv.SetAuditLogger(origAudit) })

		decSpy := &spySimulateDecisionAuditEmitter{}
		origDec := f.srv.authzService.DecisionAuditEmitter()
		f.srv.authzService.SetDecisionAuditEmitter(decSpy)
		t.Cleanup(func() { f.srv.authzService.SetDecisionAuditEmitter(origDec) })

		evPub := &spySimulateEventPublisher{}
		origPub := f.srv.events
		f.srv.SetEventPublisher(evPub)
		t.Cleanup(func() { f.srv.SetEventPublisher(origPub) })

		slogSpy := &spySimulateSlogHandler{}
		origLogger := slog.Default()
		slog.SetDefault(slog.New(slogSpy))
		t.Cleanup(func() { slog.SetDefault(origLogger) })

		beforeCensus := snapshotAllTables(t, ctx, f.store)
		expectedRouteDecisions := 0

		simCall := func(eventID string, trigIDs []string) SimulateTriggersResponse {
			t.Helper()
			// Route collection authz emits 1 DecisionAuditRecord (ResourceType="trigger", Permission="read")
			// for user callers; event/trigger row checks skip Decide for non-agent callers.
			expectedRouteDecisions++
			rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
				EventID:    eventID,
				TriggerIDs: trigIDs,
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp SimulateTriggersResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			return resp
		}

		// 1. Exec (a): experiment off -> Preauthorize skipExecFire (defeats MH1).
		setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, false)
		respExecOff := simCall(ev.ID, []string{trExecAllow.ID})
		require.Len(t, respExecOff.Candidates, 1)
		require.Len(t, respExecOff.Candidates[0].Actions, 1)
		assert.Equal(t, trigger.ActionCheckSkipped, respExecOff.Candidates[0].Actions[0].Authority)
		assert.Equal(t, execReasonDisabled, respExecOff.Candidates[0].Actions[0].Note)

		// 2. Exec (b) stopped target & (c) allow with experiment on.
		setExperimentDefaultForTest(t, f.srv, experiments.ExecSchedules, true)
		respExec := simCall(ev.ID, []string{trExecAllow.ID, trExecStopped.ID})
		require.Len(t, respExec.Candidates, 2)
		assert.Equal(t, trigger.ActionCheckOK, respExec.Candidates[0].Actions[0].Authority)
		assert.Equal(t, execReasonTargetNotRunning, respExec.Candidates[1].Actions[0].Note,
			"stopped target must reach Authorize -> validateAgentRunning -> skipExecFire")

		// 3. Message allow + deny (viewer lacks agent.message -> hook Decide) + held target (fireStanding -> defeats MH4).
		respMsg := simCall(ev.ID, []string{trMsgAllow.ID, trMsgDeny.ID, trMsgHeld.ID})
		require.Len(t, respMsg.Candidates, 3)
		assert.Equal(t, trigger.ActionCheckOK, respMsg.Candidates[0].Actions[0].Authority)
		assert.Equal(t, trigger.ActionCheckRefused, respMsg.Candidates[1].Actions[0].Authority)
		assert.Equal(t, trigger.ActionCheckRefused, respMsg.Candidates[2].Actions[0].Authority)

		// 4. Dispatch_agent allow + CanDelegate deny (MH1b) + viewer lost agent.create (R1a hook Decide).
		respDisp := simCall(ev.ID, []string{trDispatchAllow.ID, trDispatchCanDelegate.ID, trDispatchLostCreate.ID})
		require.Len(t, respDisp.Candidates, 3)
		assert.Equal(t, trigger.ActionCheckOK, respDisp.Candidates[0].Actions[0].Authority)
		assert.Equal(t, trigger.ActionCheckRefused, respDisp.Candidates[1].Actions[0].Authority)
		assert.Equal(t, trigger.ActionCheckRefused, respDisp.Candidates[2].Actions[0].Authority)

		// 5. GitHub enrichment failed (R2 failure path + MH2) + github.comment allow & deny (R1a hook Decide).
		mintFail.Store(true)
		respGHFail := simCall(ghEvFail.ID, []string{trGHCommentAllow.ID, trGHCommentDeny.ID})
		assert.Contains(t, respGHFail.Notes, "enrichment: failed")
		assert.Equal(t, int32(1), mintCount.Load(), "unenriched event must reach the GitHub mint seam (failure path)")
		require.Len(t, respGHFail.Candidates, 2)
		assert.Equal(t, trigger.ActionCheckOK, respGHFail.Candidates[0].Actions[0].Authority)
		assert.Equal(t, trigger.ActionCheckRefused, respGHFail.Candidates[1].Actions[0].Authority)

		// 5b. GitHub App permissions unavailable inside the purity census window (R1):
		// project has no stored GitHubPermissions and AppID=0 makes GitHubAppIdentity unavailable ->
		// Info with dry_run=true, project_id, error_code (0 Warn/Error, 0 DB writes, 0 new HTTP mints).
		f.srv.mu.Lock()
		origAppID := f.srv.config.GitHubAppConfig.AppID
		f.srv.config.GitHubAppConfig.AppID = 0
		f.srv.mu.Unlock()
		respGHPermUnavail := simCall(ghEvPermUnavail.ID, []string{trGHCommentAllow.ID})
		f.srv.mu.Lock()
		f.srv.config.GitHubAppConfig.AppID = origAppID
		f.srv.mu.Unlock()
		assert.Contains(t, respGHPermUnavail.Notes, "enrichment: failed")
		assert.Equal(t, int32(1), mintCount.Load(), "app-permissions-unavailable path must make 0 new HTTP mint calls")

		// 5c. GitHub App client unavailable inside the purity census window (R1):
		// keep AppID intact so cached GitHubAppIdentity from step 5 satisfies permission check,
		// while an invalid PEM fails getGitHubAppClient() -> Info with dry_run=true, project_id,
		// error_code=private_key_invalid (0 Warn/Error, 0 DB writes, 0 new HTTP mints).
		f.srv.mu.Lock()
		origPrivKey := f.srv.config.GitHubAppConfig.PrivateKey
		f.srv.config.GitHubAppConfig.PrivateKey = "not-a-valid-pem"
		f.srv.mu.Unlock()
		respGHClientUnavail := simCall(ghEvClientUnavail.ID, []string{trGHCommentAllow.ID})
		f.srv.mu.Lock()
		f.srv.config.GitHubAppConfig.PrivateKey = origPrivKey
		f.srv.mu.Unlock()
		assert.Contains(t, respGHClientUnavail.Notes, "enrichment: failed")
		assert.Equal(t, int32(1), mintCount.Load(), "client-unavailable path must make 0 new HTTP mint calls")

		// 6. GitHub enrichment run (R2 success path, cache miss -> mint +1, PR fetch +1; defeats MH2).
		mintFail.Store(false)
		respGHRun := simCall(ghEvRun.ID, []string{trGHCommentAllow.ID})
		assert.Contains(t, respGHRun.Notes, "enrichment: run")
		assert.Contains(t, respGHRun.Notes, "source enrichment run now, not as of the event")
		assert.Equal(t, int32(2), mintCount.Load(), "unenriched event on cache miss must reach the GitHub mint seam (success path)")
		assert.Equal(t, int32(1), prFetchCount.Load(), "unenriched event must fetch PR metadata once")

		// 6b. GitHub enrichment run on token cache HIT -> enrichment: run, 0 new mints, PR fetch +1.
		respGHCacheHit := simCall(ghEvRunCacheHit.ID, []string{trGHCommentAllow.ID})
		assert.Contains(t, respGHCacheHit.Notes, "enrichment: run")
		assert.Contains(t, respGHCacheHit.Notes, "source enrichment run now, not as of the event")
		assert.Equal(t, int32(2), mintCount.Load(), "unenriched event on token cache hit must NOT re-mint (0 new mints)")
		assert.Equal(t, int32(2), prFetchCount.Load(), "cache-hit enrichment must still fetch PR metadata")

		// 7. GitHub stored enrichment (R2 stored path: 0 new mints, 0 new PR fetches, no "run now" note).
		respGHStored := simCall(ghEvStored.ID, []string{trGHCommentAllow.ID})
		assert.Contains(t, respGHStored.Notes, "enrichment: stored")
		assert.NotContains(t, respGHStored.Notes, "source enrichment run now, not as of the event")
		assert.Equal(t, int32(2), mintCount.Load(), "stored-enriched event must NOT re-mint")
		assert.Equal(t, int32(2), prFetchCount.Load(), "stored-enriched event must NOT re-fetch PR metadata")

		// 7b. Source kind disabled parity (D-R): while hub.github_triggers is off, every candidate
		// is skipped/source_kind_disabled with ONE response note, zero provider/enrichment calls,
		// and zero DB/audit/event side effects (checked by the surrounding full-table census).
		setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, false)
		respGHDisabled := simCall(ghEvRun.ID, []string{trGHCommentAllow.ID, trGHCommentDeny.ID})
		setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, true)
		require.Len(t, respGHDisabled.Candidates, 2)
		for i, c := range respGHDisabled.Candidates {
			assert.Equal(t, trigger.CandidateOutcomeSkipped, c.Outcome, "candidate %d", i)
			assert.Equal(t, trigger.CandidateReasonSourceKindDisabled, c.Reason, "candidate %d", i)
		}
		assert.Contains(t, respGHDisabled.Notes, "source kind is disabled; candidates not evaluated")
		assert.Equal(t, int32(2), mintCount.Load(), "disabled source kind must NOT mint")
		assert.Equal(t, int32(2), prFetchCount.Load(), "disabled source kind must NOT fetch PR metadata")

		// 8. System One D2 (agent-authored), M1 (de-roled principal lacking trigger.create),
		// and D1+S1 (authorized principal -> not_evaluated) inside the full purity census window.
		respS1 := simCall(ev.ID, []string{trS1Agent.ID, trS1Revoked.ID, trS1Allowed.ID})
		require.Len(t, respS1.Candidates, 3)
		assert.Equal(t, trigger.CandidateOutcomeSkipped, respS1.Candidates[0].Outcome)
		assert.Equal(t, trigger.AuditReasonAgentNotAllowed, respS1.Candidates[0].Reason)
		assert.Equal(t, "system_one", respS1.Candidates[0].DecidedDialect)
		assert.Equal(t, trigger.CandidateOutcomeSkipped, respS1.Candidates[1].Outcome)
		assert.Equal(t, trigger.AuditReasonInitiatorNotAuthorized, respS1.Candidates[1].Reason)
		assert.Equal(t, "system_one", respS1.Candidates[1].DecidedDialect)
		assert.Equal(t, trigger.CandidateOutcomeUndetermined, respS1.Candidates[2].Outcome)
		assert.Equal(t, trigger.CandidateReasonNotEvaluated, respS1.Candidates[2].Reason)
		assert.Contains(t, respS1.Notes, "1 System One element not evaluated")
		assert.Contains(t, respS1.Notes, "System One instance allow-list (D1) is not evaluated in dry run")
		assert.Zero(t, purityS1Spy.compileCalls.Load(), "System One D2/M1/D1 dry run must make zero provider Compile calls")
		assert.Zero(t, purityS1Spy.evalCalls.Load(), "System One D2/M1/D1 dry run must make zero provider Evaluate calls")

		// 9. Source mismatch + rate-cap (429) paths inside the same census window.
		respMismatch := simCall(ev.ID, []string{trGHCommentAllow.ID})
		require.Len(t, respMismatch.Candidates, 1)
		assert.Equal(t, trigger.CandidateOutcomeSkipped, respMismatch.Candidates[0].Outcome)
		assert.Equal(t, trigger.CandidateReasonSourceMismatch, respMismatch.Candidates[0].Reason)

		f.srv.SetTriggerSimulateRateWindow(250 * time.Millisecond)
		expectedRouteDecisions++ // 200 OK
		recRL1 := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID, TriggerIDs: []string{trMsgAllow.ID}})
		require.Equal(t, http.StatusOK, recRL1.Code)
		expectedRouteDecisions++ // 429 fails right after route collection authz
		recRL2 := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID, TriggerIDs: []string{trMsgAllow.ID}})
		assert.Equal(t, http.StatusTooManyRequests, recRL2.Code)
		f.srv.SetTriggerSimulateRateWindow(-1)

		// Drain any async mutation-audit goroutines before taking the final DB census (makes MH1b deterministic).
		f.srv.mutationAuditWork.stop(ctx, 2*time.Second, 500*time.Millisecond)

		// === ASSERT EXHAUSTIVE PURITY ACROSS EVERY SEAM ===
		pc := &dryRunPurityChecker{
			ctx:          ctx,
			st:           f.store,
			projectID:    f.projectID,
			beforeCensus: beforeCensus,
			auditSpy:     auditSpy,
			decSpy:       decSpy,
			evPub:        evPub,
			slogSpy:      slogSpy,
			expectedAllowedLogs: map[string]int{
				"GitHub App token mint failed":                          1, // step 5 dry-run mint failure
				"GitHub App token refused: app permissions unavailable": 1, // step 5b dry-run app permissions unavailable (R1)
				"GitHub App client unavailable":                         1, // step 5c dry-run client unavailable (R1)
			},
			mintCount:                &mintCount,
			expectedMints:            2,
			allowedDecisionPrincipal: f.owner.ID,
			allowedDecisionResource:  "trigger",
			allowedDecisionPerm:      "read",
			expectedDecisionCount:    expectedRouteDecisions,
		}
		assert.Empty(t, pc.violations(t), "simulate dry-run purity violated")

		// === NEGATIVE CONTROLS: PROVE THE HARNESS FAILS ON EVERY INJECTED WRITE ===
		t.Run("negative controls: harness detects injected write on every seam", func(t *testing.T) {
			freshChecker := func() *dryRunPurityChecker {
				return &dryRunPurityChecker{
					ctx:                      ctx,
					st:                       f.store,
					projectID:                f.projectID,
					beforeCensus:             snapshotAllTables(t, ctx, f.store),
					auditSpy:                 &spySimulateAuditLogger{},
					decSpy:                   &spySimulateDecisionAuditEmitter{},
					evPub:                    &spySimulateEventPublisher{},
					slogSpy:                  &spySimulateSlogHandler{},
					expectedAllowedLogs:      nil,
					mintCount:                &atomic.Int32{},
					expectedMints:            0,
					allowedDecisionPrincipal: f.owner.ID,
					allowedDecisionResource:  "trigger",
					allowedDecisionPerm:      "read",
					expectedDecisionCount:    0,
				}
			}

			// (i) Injected store write in any table (trigger_events)
			cStore := freshChecker()
			require.NoError(t, f.store.CreateTriggerEvent(ctx, &store.TriggerEvent{
				ID: api.NewUUID(), ProjectID: f.projectID, SourceKind: store.TriggerSourceKindWebhook,
				SourceID: ep.ID, Type: "neg.ctrl", Subject: "s", DedupKey: "neg-ctrl-1",
				OccurredAt: eventTime, ReceivedAt: eventTime, Payload: `{}`, PayloadBytes: 2,
				Status: store.TriggerEventStatusProcessed, CreatedAt: eventTime,
			}))
			vStore := strings.Join(cStore.violations(t), "; ")
			assert.Contains(t, vStore, "trigger_events", "negative control: store write must be detected")

			// (ii.a) Injected decision-audit emits: both owner + non-route perm (defeats MH5) and non-owner principal.
			cDecOwnerNonRoute := freshChecker()
			cDecOwnerNonRoute.decSpy.EmitDecisionAudit(ctx, &store.DecisionAuditRecord{
				PrincipalID: f.owner.ID, ResourceType: githubInstallationBindPermission.Resource, Permission: githubInstallationBindPermission.Action, Result: "allow",
			})
			vDecOwner := strings.Join(cDecOwnerNonRoute.violations(t), "; ")
			assert.Contains(t, vDecOwner, "decision_audit", "negative control: owner non-route decision-audit emit must be detected (MH5)")

			cDecOther := freshChecker()
			cDecOther.decSpy.EmitDecisionAudit(ctx, &store.DecisionAuditRecord{
				PrincipalID: revokedUser.ID, Permission: "agent.create", Result: "deny",
			})
			vDecOther := strings.Join(cDecOther.violations(t), "; ")
			assert.Contains(t, vDecOther, "decision_audit", "negative control: trigger-author decision-audit emit must be detected")

			// (ii.b) Injected AuditLogger emit
			cAudit := freshChecker()
			_ = cAudit.auditSpy.LogMessageActionEvent(ctx, &MessageActionEvent{})
			vAudit := strings.Join(cAudit.violations(t), "; ")
			assert.Contains(t, vAudit, "LogMessageActionEvent", "negative control: AuditLogger emit must be detected")

			// (ii.c) Injected scheduledExecAuditor emit
			cExecAudit := freshChecker()
			_ = cExecAudit.auditSpy.LogScheduledExecEvent(ctx, &ScheduledExecEvent{Action: ScheduledExecAuditSkipped})
			vExecAudit := strings.Join(cExecAudit.violations(t), "; ")
			assert.Contains(t, vExecAudit, "LogScheduledExecEvent", "negative control: scheduledExecAuditor emit must be detected")

			// (ii.d) Injected mutation-audit store write
			cMut := freshChecker()
			require.NoError(t, f.store.CreateMutationAudit(ctx, &store.MutationAuditRecord{
				ID: api.NewUUID(), Timestamp: time.Now().UTC(), MutationType: "neg_ctrl",
				ActorPrincipalKind: "user", ActorPrincipalID: f.owner.ID, TargetType: "trigger", TargetID: "t-neg",
			}))
			vMut := strings.Join(cMut.violations(t), "; ")
			assert.Contains(t, vMut, "mutation_audits", "negative control: mutation-audit write must be detected")

			// (ii.e) Injected EventPublisher emit routed through the Server seam (SetEventPublisher -> f.srv.events)
			cPub := freshChecker()
			prevPub := f.srv.events
			f.srv.SetEventPublisher(cPub.evPub)
			f.srv.events.PublishProjectUpdated(ctx, proj)
			f.srv.SetEventPublisher(prevPub)
			vPub := strings.Join(cPub.violations(t), "; ")
			assert.Contains(t, vPub, "PublishProjectUpdated", "negative control: EventPublisher emit via server seam must be detected")

			// (ii.f) Injected GitHubAppStatus write
			cGH := freshChecker()
			pMut, err := f.store.GetProject(ctx, f.projectID)
			require.NoError(t, err)
			pMut.GitHubAppStatus = &store.GitHubAppProjectStatus{State: store.GitHubAppStateOK, LastChecked: time.Now().UTC()}
			require.NoError(t, f.store.UpdateProject(ctx, pMut))
			vGH := strings.Join(cGH.violations(t), "; ")
			assert.Contains(t, vGH, "projects", "negative control: GitHubAppStatus write must fail table census")
			assert.Contains(t, vGH, "GitHubAppStatus", "negative control: GitHubAppStatus check must fail")
			pMut.GitHubAppStatus = nil
			require.NoError(t, f.store.UpdateProject(ctx, pMut))

			// (ii.g) Injected slog records routed through slog.Default():
			//   1. fireStanding Warn (defeats MH4)
			//   2. same mint-failure message at Error in dry run -> must fail
			//   3. a different Info message -> must fail
			cLogWarn := freshChecker()
			prevLog := slog.Default()
			slog.SetDefault(slog.New(cLogWarn.slogSpy))
			slog.Warn("Scheduler: scheduled event refused at fire time", "cause", "neg_ctrl")
			slog.SetDefault(prevLog)
			assert.Contains(t, strings.Join(cLogWarn.violations(t), "; "), "slog_unexpected",
				"negative control: fire-time slog Warn must be detected (MH4)")

			cLogMintErr := freshChecker()
			prevLog = slog.Default()
			slog.SetDefault(slog.New(cLogMintErr.slogSpy))
			slog.ErrorContext(ctx, "GitHub App token mint failed", "dry_run", true, "project_id", f.projectID)
			slog.SetDefault(prevLog)
			assert.Contains(t, strings.Join(cLogMintErr.violations(t), "; "), "slog_unexpected",
				"negative control: mint failure at Error in dry run must be detected")

			cLogOtherInfo := freshChecker()
			prevLog = slog.Default()
			slog.SetDefault(slog.New(cLogOtherInfo.slogSpy))
			slog.InfoContext(ctx, "unexpected dry-run info message", "dry_run", true)
			slog.SetDefault(prevLog)
			assert.Contains(t, strings.Join(cLogOtherInfo.violations(t), "; "), "slog_unexpected",
				"negative control: non-allowlisted Info log in dry run must be detected")

			// (iii) Injected mint
			cMint := freshChecker()
			cMint.mintCount.Add(1)
			vMint := strings.Join(cMint.violations(t), "; ")
			assert.Contains(t, vMint, "mint_count", "negative control: unexpected mint must be detected")
		})

		// === LIVE-PATH UNIT CHECK: LIVE MINT FAILURE STILL LOGS AT ERROR ===
		t.Run("live GitHub App token mint failure still logs at Error", func(t *testing.T) {
			liveLogSpy := &spySimulateSlogHandler{}
			prevLog := slog.Default()
			slog.SetDefault(slog.New(liveLogSpy))
			t.Cleanup(func() { slog.SetDefault(prevLog) })

			mintFail.Store(true)
			_, _, mintErr := f.srv.MintGitHubAppTokenWithPermissions(ctx, proj, githubapp.TokenPermissions{Issues: "write"})
			require.Error(t, mintErr)

			var sawError bool
			for _, rec := range liveLogSpy.snapshot() {
				if rec.Level == slog.LevelError && rec.Message == "GitHub App token mint failed" && !rec.DryRun {
					sawError = true
				}
			}
			assert.True(t, sawError, "live mint failure must still emit slog.ErrorContext without dry_run=true; got=%+v", liveLogSpy.snapshot())
		})

		t.Run("R1 sibling mint logs: dry-run Info with dry_run/project_id/error_code, live keeps Error/Warn", func(t *testing.T) {
			proj, err := f.store.GetProject(ctx, f.projectID)
			require.NoError(t, err)

			// Helper to capture slog records around one MintGitHubAppTokenWithPermissions call.
			captureMint := func(callCtx context.Context, p *store.Project) []spySimulateSlogRecord {
				spy := &spySimulateSlogHandler{}
				prev := slog.Default()
				slog.SetDefault(slog.New(spy))
				defer slog.SetDefault(prev)
				_, _, mintErr := f.srv.MintGitHubAppTokenWithPermissions(callCtx, p, githubapp.TokenPermissions{Issues: "write"})
				require.Error(t, mintErr)
				return spy.snapshot()
			}

			// 1. Live "GitHub App client unavailable" -> Error without dry_run=true.
			// Keep AppID intact so cached GitHubAppIdentity passes permission check and reaches getGitHubAppClient().
			f.srv.mu.Lock()
			savedAppID := f.srv.config.GitHubAppConfig.AppID
			savedPrivKey := f.srv.config.GitHubAppConfig.PrivateKey
			f.srv.config.GitHubAppConfig.PrivateKey = "not-a-valid-pem"
			f.srv.mu.Unlock()
			liveClientRecs := captureMint(ctx, proj)
			f.srv.mu.Lock()
			f.srv.config.GitHubAppConfig.PrivateKey = savedPrivKey
			f.srv.mu.Unlock()
			var sawLiveClientErr bool
			for _, rec := range liveClientRecs {
				if rec.Level == slog.LevelError && rec.Message == "GitHub App client unavailable" && !rec.DryRun {
					sawLiveClientErr = true
				}
			}
			assert.True(t, sawLiveClientErr, "live client unavailable must log Error without dry_run=true; got=%+v", liveClientRecs)

			// 2. "GitHub App token refused: app permissions unavailable" (no stored perms + AppID=0 so GitHubAppIdentity unavailable).
			noPermProj := *proj
			noPermProj.GitHubPermissions = nil
			f.srv.mu.Lock()
			f.srv.config.GitHubAppConfig.AppID = 0
			f.srv.mu.Unlock()
			dryPermRecs := captureMint(withDryRunPreview(ctx), &noPermProj)
			livePermRecs := captureMint(ctx, &noPermProj)
			f.srv.mu.Lock()
			f.srv.config.GitHubAppConfig.AppID = savedAppID
			f.srv.mu.Unlock()
			var sawDryPermInfo, sawDryPermWarnOrErr bool
			for _, rec := range dryPermRecs {
				if rec.Level >= slog.LevelWarn {
					sawDryPermWarnOrErr = true
				}
				if rec.Level == slog.LevelInfo && rec.Message == "GitHub App token refused: app permissions unavailable" &&
					rec.DryRun && rec.ProjectID == proj.ID && rec.ErrorCode != "" {
					sawDryPermInfo = true
				}
			}
			assert.True(t, sawDryPermInfo, "dry-run app permissions unavailable must log Info with dry_run/project_id/error_code; got=%+v", dryPermRecs)
			assert.False(t, sawDryPermWarnOrErr, "dry-run app permissions unavailable must emit zero Warn/Error; got=%+v", dryPermRecs)
			var sawLivePermWarn bool
			for _, rec := range livePermRecs {
				if rec.Level == slog.LevelWarn && rec.Message == "GitHub App token refused: app permissions unavailable" && !rec.DryRun {
					sawLivePermWarn = true
				}
			}
			assert.True(t, sawLivePermWarn, "live app permissions unavailable must still log Warn without dry_run=true; got=%+v", livePermRecs)

			// 3. "GitHub App token refused: installation association not authorized" (unbound installation ID).
			badInstID := int64(77777)
			badAssocProj := *proj
			badAssocProj.GitHubInstallationID = &badInstID
			dryAssocRecs := captureMint(withDryRunPreview(ctx), &badAssocProj)
			liveAssocRecs := captureMint(ctx, &badAssocProj)
			var sawDryAssocInfo, sawDryAssocWarnOrErr bool
			for _, rec := range dryAssocRecs {
				if rec.Level >= slog.LevelWarn {
					sawDryAssocWarnOrErr = true
				}
				if rec.Level == slog.LevelInfo && rec.Message == "GitHub App token refused: installation association not authorized" &&
					rec.DryRun && rec.ProjectID == proj.ID && rec.ErrorCode != "" {
					sawDryAssocInfo = true
				}
			}
			assert.True(t, sawDryAssocInfo, "dry-run association unauthorized must log Info with dry_run/project_id/error_code; got=%+v", dryAssocRecs)
			assert.False(t, sawDryAssocWarnOrErr, "dry-run association unauthorized must emit zero Warn/Error; got=%+v", dryAssocRecs)
			var sawLiveAssocWarn bool
			for _, rec := range liveAssocRecs {
				if rec.Level == slog.LevelWarn && rec.Message == "GitHub App token refused: installation association not authorized" && !rec.DryRun {
					sawLiveAssocWarn = true
				}
			}
			assert.True(t, sawLiveAssocWarn, "live association unauthorized must still log Warn without dry_run=true; got=%+v", liveAssocRecs)

			// 3b. O-1: a successful dry-run mint for the same project must NOT clear
			// githubAssociationRefusalLog, so an immediately following identical live refusal
			// stays dedup-suppressed (0 new Warn records; defeats M5).
			mintFail.Store(false)
			_, _, dryOKMintErr := f.srv.MintGitHubAppTokenWithPermissions(withDryRunPreview(ctx), proj, githubapp.TokenPermissions{Issues: "write"})
			require.NoError(t, dryOKMintErr)
			liveAssocRecs2 := captureMint(ctx, &badAssocProj)
			var sawSecondLiveWarn bool
			for _, rec := range liveAssocRecs2 {
				if rec.Level == slog.LevelWarn && rec.Message == "GitHub App token refused: installation association not authorized" {
					sawSecondLiveWarn = true
				}
			}
			assert.False(t, sawSecondLiveWarn, "dry-run success must not clear live refusal-log dedup (O-1/M5); got=%+v", liveAssocRecs2)
		})

		// === DIFFERENTIAL TEST: Decide UNDER isDryRunPreview ===
		t.Run("differential Decide under isDryRunPreview: identical decisions, only emitDecisionAudit suppressed", func(t *testing.T) {
			diffSpy := &spySimulateDecisionAuditEmitter{}
			prevEmitter := f.srv.authzService.DecisionAuditEmitter()
			prevRate := f.srv.authzService.DecisionAuditSampleRate
			f.srv.authzService.SetDecisionAuditEmitter(diffSpy)
			f.srv.authzService.DecisionAuditSampleRate = 1.0 // emit on BOTH allow and deny
			t.Cleanup(func() {
				f.srv.authzService.SetDecisionAuditEmitter(prevEmitter)
				f.srv.authzService.DecisionAuditSampleRate = prevRate
			})

			principals := []struct {
				name string
				id   Identity
			}{
				{"owner", f.ownerAuth},
				{"member", f.memberAuth},
				{"revoked", revokedAuth},
				{"outsider", outsiderAuth},
			}
			requests := []struct {
				name       string
				resource   Resource
				action     Action
				permission string
			}{
				{
					name:       "agent.create",
					resource:   Resource{Type: permissions.ResourceAgent, ParentType: permissions.ResourceProject, ParentID: f.projectID},
					action:     Action(permissions.ActionCreate),
					permission: "agent.create",
				},
				{
					name:       "github_trigger.comment",
					resource:   Resource{Type: permissions.ResourceGitHubTrigger, ID: f.projectID, ParentType: permissions.ResourceProject, ParentID: f.projectID},
					action:     Action(permissions.ActionComment),
					permission: githubTriggerCommentPermission,
				},
				{
					name:       "agent.message",
					resource:   Resource{Type: permissions.ResourceAgent, ID: f.agentA.ID, ParentType: permissions.ResourceProject, ParentID: f.projectID},
					action:     Action(permissions.ActionMessage),
					permission: "agent.message",
				},
				{
					name:       "agent.attach",
					resource:   Resource{Type: permissions.ResourceAgent, ID: f.agentA.ID, ParentType: permissions.ResourceProject, ParentID: f.projectID},
					action:     Action(permissions.ActionAttach),
					permission: "agent.attach",
				},
			}

			var sawAllow, sawDeny bool
			for _, p := range principals {
				for _, r := range requests {
					req := AuthzRequest{
						Principal:  principalContextForIdentity(p.id),
						Credential: credentialContextForIdentity(p.id),
						Resource:   r.resource,
						Action:     r.action,
						Permission: r.permission,
					}
					beforeLive := len(diffSpy.snapshot())
					liveDec := f.srv.authzService.Decide(ctx, req)
					afterLive := len(diffSpy.snapshot())
					assert.Equal(t, beforeLive+1, afterLive,
						"live Decide(%s, %s) must emit 1 decision audit", p.name, r.name)

					beforeDry := len(diffSpy.snapshot())
					dryDec := f.srv.authzService.Decide(withDryRunPreview(ctx), req)
					afterDry := len(diffSpy.snapshot())
					assert.Equal(t, beforeDry, afterDry,
						"dry-run Decide(%s, %s) must emit 0 decision audits", p.name, r.name)

					assert.Equal(t, liveDec, dryDec, "whole Decision struct mismatch for (%s, %s)", p.name, r.name)

					if liveDec.Allowed {
						sawAllow = true
					} else {
						sawDeny = true
					}
				}
			}
			assert.True(t, sawAllow, "differential Decide matrix must exercise at least one allow")
			assert.True(t, sawDeny, "differential Decide matrix must exercise at least one deny")
		})
	})
}

type dryRunPurityChecker struct {
	ctx                      context.Context
	st                       store.Store
	projectID                string
	beforeCensus             map[string]tableCensusEntry
	auditSpy                 *spySimulateAuditLogger
	decSpy                   *spySimulateDecisionAuditEmitter
	evPub                    *spySimulateEventPublisher
	slogSpy                  *spySimulateSlogHandler
	expectedAllowedLogs      map[string]int
	mintCount                *atomic.Int32
	expectedMints            int32
	allowedDecisionPrincipal string
	allowedDecisionResource  string
	allowedDecisionPerm      string
	expectedDecisionCount    int
}

func (c *dryRunPurityChecker) violations(t *testing.T) []string {
	t.Helper()
	var out []string

	afterCensus := snapshotAllTables(t, c.ctx, c.st)
	if len(c.beforeCensus) != len(afterCensus) {
		out = append(out, fmt.Sprintf("table_count changed: before=%d after=%d", len(c.beforeCensus), len(afterCensus)))
	}
	for tbl, b := range c.beforeCensus {
		a, ok := afterCensus[tbl]
		if !ok {
			out = append(out, fmt.Sprintf("table %q disappeared", tbl))
			continue
		}
		if b.Count != a.Count {
			out = append(out, fmt.Sprintf("table %q row count changed: before=%d after=%d", tbl, b.Count, a.Count))
		}
		if b.Hash != a.Hash {
			out = append(out, fmt.Sprintf("table %q content hash changed", tbl))
		}
	}

	if calls := c.auditSpy.calls(); len(calls) > 0 {
		out = append(out, fmt.Sprintf("audit_logger calls: %v", calls))
	}
	if calls := c.evPub.calls(); len(calls) > 0 {
		out = append(out, fmt.Sprintf("event_publisher calls: %v", calls))
	}
	if c.slogSpy != nil {
		// Log ALLOWLIST (triggers-arch ruling #3 option b + R1): ONLY allowlisted
		// slog.LevelInfo records carrying dry_run=true, project_id, and error_code
		// are permitted, with exact per-message counts. Any other Info+ record or
		// any Warn/Error record during dry run fails.
		allowedCounts := make(map[string]int, len(c.expectedAllowedLogs))
		for _, rec := range c.slogSpy.snapshot() {
			if rec.Level == slog.LevelInfo && rec.DryRun && rec.ProjectID != "" && rec.ErrorCode != "" {
				if _, ok := c.expectedAllowedLogs[rec.Message]; ok {
					allowedCounts[rec.Message]++
					continue
				}
			}
			out = append(out, fmt.Sprintf("slog_unexpected: level=%s msg=%q dry_run=%v project_id=%q error_code=%q",
				rec.Level.String(), rec.Message, rec.DryRun, rec.ProjectID, rec.ErrorCode))
		}
		for msg, want := range c.expectedAllowedLogs {
			if got := allowedCounts[msg]; got != want {
				out = append(out, fmt.Sprintf("slog_allowed_count mismatch for %q: got=%d want=%d", msg, got, want))
			}
		}
	}

	// Decision-audit ALLOWLIST: ONLY the simulate caller's own route decisions with exact count.
	recs := c.decSpy.snapshot()
	if len(recs) != c.expectedDecisionCount {
		out = append(out, fmt.Sprintf("decision_audit count mismatch: got=%d want=%d", len(recs), c.expectedDecisionCount))
	}
	for _, rec := range recs {
		if rec.PrincipalID != c.allowedDecisionPrincipal || rec.ResourceType != c.allowedDecisionResource || rec.Permission != c.allowedDecisionPerm {
			out = append(out, fmt.Sprintf("decision_audit unexpected record: principal=%q resource=%q perm=%q result=%q (allowed principal=%q resource=%q perm=%q)",
				rec.PrincipalID, rec.ResourceType, rec.Permission, rec.Result, c.allowedDecisionPrincipal, c.allowedDecisionResource, c.allowedDecisionPerm))
		}
	}

	proj, err := c.st.GetProject(c.ctx, c.projectID)
	require.NoError(t, err)
	if proj.GitHubAppStatus != nil {
		out = append(out, fmt.Sprintf("project.GitHubAppStatus non-nil: state=%q", proj.GitHubAppStatus.State))
	}

	if c.mintCount != nil && c.mintCount.Load() != c.expectedMints {
		out = append(out, fmt.Sprintf("mint_count mismatch: got=%d want=%d", c.mintCount.Load(), c.expectedMints))
	}
	return out
}

type spySimulateSlogRecord struct {
	Level     slog.Level
	Message   string
	DryRun    bool
	ProjectID string
	ErrorCode string
}

type spySimulateSlogHandler struct {
	mu      sync.Mutex
	records []spySimulateSlogRecord
}

func (h *spySimulateSlogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h *spySimulateSlogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelInfo {
		var (
			dryRun    bool
			projectID string
			errorCode string
		)
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "dry_run":
				if a.Value.Kind() == slog.KindBool {
					dryRun = a.Value.Bool()
				}
			case "project_id":
				projectID = a.Value.String()
			case "error_code":
				errorCode = a.Value.String()
			}
			return true
		})
		h.mu.Lock()
		h.records = append(h.records, spySimulateSlogRecord{
			Level:     r.Level,
			Message:   r.Message,
			DryRun:    dryRun,
			ProjectID: projectID,
			ErrorCode: errorCode,
		})
		h.mu.Unlock()
	}
	return nil
}

func (h *spySimulateSlogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *spySimulateSlogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *spySimulateSlogHandler) snapshot() []spySimulateSlogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]spySimulateSlogRecord, len(h.records))
	copy(out, h.records)
	return out
}

type sqlDBProvider interface {
	DB() *sql.DB
	Dialect() string
}

type tableCensusEntry struct {
	Count int
	Hash  string
}

func snapshotAllTables(t *testing.T, ctx context.Context, st store.Store) map[string]tableCensusEntry {
	t.Helper()
	prov, ok := st.(sqlDBProvider)
	require.True(t, ok, "test store must expose DB() *sql.DB and Dialect() string for full-table census")
	db := prov.DB()
	require.NotNil(t, db)

	var tableQuery string
	if prov.Dialect() == "postgres" {
		tableQuery = `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`
	} else {
		tableQuery = `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`
	}
	rows, err := db.QueryContext(ctx, tableQuery)
	require.NoError(t, err)
	var tables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Greater(t, len(tables), 20, "expected DB catalog to enumerate all store tables")

	census := make(map[string]tableCensusEntry, len(tables))
	for _, tbl := range tables {
		tRows, err := db.QueryContext(ctx, `SELECT * FROM "`+strings.ReplaceAll(tbl, `"`, `""`)+`"`)
		require.NoError(t, err, "query table %s", tbl)
		cols, err := tRows.Columns()
		require.NoError(t, err, "columns table %s", tbl)
		var serialized []string
		for tRows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			require.NoError(t, tRows.Scan(ptrs...), "scan table %s", tbl)
			var sb strings.Builder
			for i, v := range vals {
				if i > 0 {
					sb.WriteByte('|')
				}
				switch b := v.(type) {
				case []byte:
					sb.WriteString("bytes:")
					sb.WriteString(hex.EncodeToString(b))
				default:
					fmt.Fprintf(&sb, "%T:%v", v, v)
				}
			}
			serialized = append(serialized, sb.String())
		}
		require.NoError(t, tRows.Err())
		require.NoError(t, tRows.Close())
		sort.Strings(serialized)
		h := sha256.New()
		for _, line := range serialized {
			h.Write([]byte(line))
			h.Write([]byte{'\n'})
		}
		census[tbl] = tableCensusEntry{
			Count: len(serialized),
			Hash:  hex.EncodeToString(h.Sum(nil)),
		}
	}
	return census
}

func simTestRSAPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

type spySimulateAuditLogger struct {
	mu      sync.Mutex
	methods []string
}

var (
	_ AuditLogger          = (*spySimulateAuditLogger)(nil)
	_ scheduledExecAuditor = (*spySimulateAuditLogger)(nil)
)

func (s *spySimulateAuditLogger) record(method string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.methods = append(s.methods, method)
	return nil
}

func (s *spySimulateAuditLogger) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.methods))
	copy(out, s.methods)
	return out
}

func (s *spySimulateAuditLogger) LogBrokerAuthEvent(_ context.Context, _ *BrokerAuthEvent) error {
	return s.record("LogBrokerAuthEvent")
}
func (s *spySimulateAuditLogger) LogGCPTokenEvent(_ context.Context, _ *GCPTokenEvent) error {
	return s.record("LogGCPTokenEvent")
}
func (s *spySimulateAuditLogger) LogGCSLinkFetchEvent(_ context.Context, _ *GCSLinkFetchEvent) error {
	return s.record("LogGCSLinkFetchEvent")
}
func (s *spySimulateAuditLogger) LogInviteAuditEvent(_ context.Context, _ *InviteAuditEvent) error {
	return s.record("LogInviteAuditEvent")
}
func (s *spySimulateAuditLogger) LogLifecycleHookEvent(_ context.Context, _ *LifecycleHookEvent) error {
	return s.record("LogLifecycleHookEvent")
}
func (s *spySimulateAuditLogger) LogLifecycleHookExecutionEvent(_ context.Context, _ *LifecycleHookExecutionEvent) error {
	return s.record("LogLifecycleHookExecutionEvent")
}
func (s *spySimulateAuditLogger) LogAgentSecretReadEvent(_ context.Context, _ *AgentSecretReadEvent) error {
	return s.record("LogAgentSecretReadEvent")
}
func (s *spySimulateAuditLogger) LogAgentSecretWriteEvent(_ context.Context, _ *AgentSecretWriteEvent) error {
	return s.record("LogAgentSecretWriteEvent")
}
func (s *spySimulateAuditLogger) LogPendingSecretEvent(_ context.Context, _ *PendingSecretEvent) error {
	return s.record("LogPendingSecretEvent")
}
func (s *spySimulateAuditLogger) LogMessageActionEvent(_ context.Context, _ *MessageActionEvent) error {
	return s.record("LogMessageActionEvent")
}
func (s *spySimulateAuditLogger) RecordSAAssignment(_ context.Context, _ *store.SAAssignmentEvent) error {
	return s.record("RecordSAAssignment")
}
func (s *spySimulateAuditLogger) LogMaintenanceOverrideEvent(_ context.Context, _ *rebuildpreflight.MaintenanceOverrideEvent) error {
	return s.record("LogMaintenanceOverrideEvent")
}
func (s *spySimulateAuditLogger) LogMaintenanceAutoUpdateEvent(_ context.Context, _ *MaintenanceAutoUpdateEvent) error {
	return s.record("LogMaintenanceAutoUpdateEvent")
}
func (s *spySimulateAuditLogger) LogCLIReleaseEvent(_ context.Context, _ *CLIReleaseEvent) error {
	return s.record("LogCLIReleaseEvent")
}
func (s *spySimulateAuditLogger) LogScheduledExecEvent(_ context.Context, _ *ScheduledExecEvent) error {
	return s.record("LogScheduledExecEvent")
}

type spySimulateDecisionAuditEmitter struct {
	mu      sync.Mutex
	records []*store.DecisionAuditRecord
}

var _ DecisionAuditEmitter = (*spySimulateDecisionAuditEmitter)(nil)

func (s *spySimulateDecisionAuditEmitter) EmitDecisionAudit(_ context.Context, rec *store.DecisionAuditRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec != nil {
		cp := *rec
		s.records = append(s.records, &cp)
	}
}

func (s *spySimulateDecisionAuditEmitter) snapshot() []*store.DecisionAuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*store.DecisionAuditRecord, len(s.records))
	copy(out, s.records)
	return out
}

type spySimulateEventPublisher struct {
	mu      sync.Mutex
	methods []string
}

var _ EventPublisher = (*spySimulateEventPublisher)(nil)

func (p *spySimulateEventPublisher) record(method string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.methods = append(p.methods, method)
}

func (p *spySimulateEventPublisher) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.methods))
	copy(out, p.methods)
	return out
}

func (p *spySimulateEventPublisher) PublishAgentStatus(_ context.Context, _ *store.Agent) {
	p.record("PublishAgentStatus")
}
func (p *spySimulateEventPublisher) PublishAgentCreated(_ context.Context, _ *store.Agent) {
	p.record("PublishAgentCreated")
}
func (p *spySimulateEventPublisher) PublishAgentRestored(_ context.Context, _ *store.Agent, _ time.Time) {
	p.record("PublishAgentRestored")
}
func (p *spySimulateEventPublisher) PublishAgentDeleted(_ context.Context, _, _ string) {
	p.record("PublishAgentDeleted")
}
func (p *spySimulateEventPublisher) PublishProjectCreated(_ context.Context, _ *store.Project) {
	p.record("PublishProjectCreated")
}
func (p *spySimulateEventPublisher) PublishProjectUpdated(_ context.Context, _ *store.Project) {
	p.record("PublishProjectUpdated")
}
func (p *spySimulateEventPublisher) PublishProjectDeleted(_ context.Context, _ string) {
	p.record("PublishProjectDeleted")
}
func (p *spySimulateEventPublisher) PublishBrokerConnected(_ context.Context, _, _ string, _ []string) {
	p.record("PublishBrokerConnected")
}
func (p *spySimulateEventPublisher) PublishBrokerDisconnected(_ context.Context, _ string, _ []string) {
	p.record("PublishBrokerDisconnected")
}
func (p *spySimulateEventPublisher) PublishBrokerStatus(_ context.Context, _, _ string) {
	p.record("PublishBrokerStatus")
}
func (p *spySimulateEventPublisher) PublishNotification(_ context.Context, _ *store.Notification) {
	p.record("PublishNotification")
}
func (p *spySimulateEventPublisher) PublishUserNotification(_ context.Context, _ *store.Notification) {
	p.record("PublishUserNotification")
}
func (p *spySimulateEventPublisher) PublishUserMessage(_ context.Context, _ *store.Message, _ []AttachmentRef, _ []artifacts.MessageRef, _ ...ChatEventOption) {
	p.record("PublishUserMessage")
}
func (p *spySimulateEventPublisher) PublishAgentPorts(_ context.Context, _ *store.Agent) {
	p.record("PublishAgentPorts")
}
func (p *spySimulateEventPublisher) PublishAllowListChanged(_ context.Context, _, _ string) {
	p.record("PublishAllowListChanged")
}
func (p *spySimulateEventPublisher) PublishInviteChanged(_ context.Context, _, _ string) {
	p.record("PublishInviteChanged")
}
func (p *spySimulateEventPublisher) PublishDispatchDone(_ context.Context, _ string) {
	p.record("PublishDispatchDone")
}
func (p *spySimulateEventPublisher) PublishChatTopicEvent(_ context.Context, _, _ string, _ WebChatTopic) {
	p.record("PublishChatTopicEvent")
}
func (p *spySimulateEventPublisher) PublishChatThreadGroupEvent(_ context.Context, _, _ string, _ ThreadGroupResponse) {
	p.record("PublishChatThreadGroupEvent")
}
func (p *spySimulateEventPublisher) PublishChatParticipantEvent(_ context.Context, _ string, _ ChatParticipantEvent) {
	p.record("PublishChatParticipantEvent")
}
func (p *spySimulateEventPublisher) PublishChatReadStateEvent(_ context.Context, _, _, _ string) {
	p.record("PublishChatReadStateEvent")
}
func (p *spySimulateEventPublisher) PublishChatOwnReadStateEvent(_ context.Context, _, _, _ string) {
	p.record("PublishChatOwnReadStateEvent")
}
func (p *spySimulateEventPublisher) PublishChatOwnStateChanged(_ context.Context, _, _, _ string, _ *bool) {
	p.record("PublishChatOwnStateChanged")
}
func (p *spySimulateEventPublisher) PublishChatMemberMessage(_ context.Context, _ *store.Message, _ []AttachmentRef, _ []artifacts.MessageRef, _ []string, _ ...ChatEventOption) {
	p.record("PublishChatMemberMessage")
}
func (p *spySimulateEventPublisher) PublishChatMessageEdited(_ context.Context, _, _ string, _ ChatMessageEditedEvent) {
	p.record("PublishChatMessageEdited")
}
func (p *spySimulateEventPublisher) PublishChatMessageDeleted(_ context.Context, _, _ string, _ ChatMessageDeletedEvent) {
	p.record("PublishChatMessageDeleted")
}
func (p *spySimulateEventPublisher) PublishChatMessageReactions(_ context.Context, _, _ string, _ ChatMessageReactionsEvent) {
	p.record("PublishChatMessageReactions")
}
func (p *spySimulateEventPublisher) PublishDMPromotedEvent(_ context.Context, _ string, _ WebChatTopic) {
	p.record("PublishDMPromotedEvent")
}
func (p *spySimulateEventPublisher) PublishChatDMLifecycleEvent(_ context.Context, _, _, _ string) {
	p.record("PublishChatDMLifecycleEvent")
}
func (p *spySimulateEventPublisher) PublishChatScheduledEvent(_ context.Context, _ string, _ ChatScheduledEvent) {
	p.record("PublishChatScheduledEvent")
}
func (p *spySimulateEventPublisher) PublishChatStarsChanged(_ context.Context, _ string) {
	p.record("PublishChatStarsChanged")
}
func (p *spySimulateEventPublisher) PublishVoiceMemoryChanged(_ context.Context, _ string, _ int64, _ string) {
	p.record("PublishVoiceMemoryChanged")
}
func (p *spySimulateEventPublisher) PublishUserInboxHint(_ context.Context, _ string, _ InboxHint) {
	p.record("PublishUserInboxHint")
}
func (p *spySimulateEventPublisher) PublishChatSendProgress(_ context.Context, _ string, _ ChatSendProgressEvent) {
	p.record("PublishChatSendProgress")
}
func (p *spySimulateEventPublisher) PublishRaw(_ string, _ interface{}) {
	p.record("PublishRaw")
}
func (p *spySimulateEventPublisher) Subscribe(_ ...string) (<-chan Event, func()) {
	ch := make(chan Event)
	close(ch)
	return ch, func() {}
}
func (p *spySimulateEventPublisher) Close() {}

// TestTriggerSimulate_RateLimitByProjectAndPrincipal verifies ptone/scion#10295:
// the trigger simulate/validate rate limit is keyed by (project, principal),
// where principal is the authenticated caller's stable identity (user, agent,
// or UAT subject) rather than project-only or display name.
func TestTriggerSimulate_RateLimitByProjectAndPrincipal(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	// Use a generous window so slow containers cannot race the rate cap.
	f.srv.SetTriggerSimulateRateWindow(time.Minute)
	t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

	// Create a webhook endpoint + stored event in primary project (f.projectID).
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "rl-sim-hook",
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	now := time.Now().UTC().Truncate(time.Second)
	ev := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     ep.ID,
		Type:         "deploy.started",
		Subject:      "svc/rl",
		DedupKey:     "rl-sim-dedup-1",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": ep.Name},
		Payload:      `{"env":"prod"}`,
		PayloadBytes: 14,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))

	// Create an agent-owned endpoint + stored event so f.agentAAuth has read visibility.
	agentEpRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "rl-agent-sim-hook",
	})
	require.Equal(t, http.StatusCreated, agentEpRec.Code, agentEpRec.Body.String())
	var agentEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(agentEpRec.Body.Bytes(), &agentEp))

	agentEv := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.projectID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     agentEp.ID,
		Type:         "webhook.received",
		Subject:      "agent-rl",
		DedupKey:     "rl-sim-dedup-agent",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": agentEp.Name},
		Payload:      `{"ok":true}`,
		PayloadBytes: 11,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, agentEv))

	// Create an endpoint + stored event in f.otherProjID (where f.ownerAuth is owner).
	doOtherWebhook := func(id Identity, method, subPath string, body any) *httptest.ResponseRecorder {
		path := "/api/v1/projects/" + f.otherProjID + "/webhook-endpoints"
		if subPath != "" {
			path += "/" + subPath
		}
		req := authoredRequest(t, id, method, path, body)
		rec := httptest.NewRecorder()
		f.srv.handleWebhookEndpoints(rec, req, f.otherProjID, subPath)
		return rec
	}
	doOtherTrigger := func(id Identity, method, subPath string, body any) *httptest.ResponseRecorder {
		path := "/api/v1/projects/" + f.otherProjID + "/triggers"
		if subPath != "" {
			path += "/" + subPath
		}
		req := authoredRequest(t, id, method, path, body)
		rec := httptest.NewRecorder()
		f.srv.handleTriggers(rec, req, f.otherProjID, subPath)
		return rec
	}

	otherEpRec := doOtherWebhook(f.ownerAuth, http.MethodPost, "", CreateWebhookEndpointRequest{
		Name: "rl-other-hook",
	})
	require.Equal(t, http.StatusCreated, otherEpRec.Code, otherEpRec.Body.String())
	var otherEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(otherEpRec.Body.Bytes(), &otherEp))

	otherEv := &store.TriggerEvent{
		ID:           api.NewUUID(),
		ProjectID:    f.otherProjID,
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     otherEp.ID,
		Type:         "deploy.started",
		Subject:      "svc/other",
		DedupKey:     "rl-sim-dedup-other",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": otherEp.Name},
		Payload:      `{"env":"prod"}`,
		PayloadBytes: 14,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, otherEv))

	t.Run("two_principals_same_project_both_allowed_same_principal_limited", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(time.Minute)

		// Principal 1 (member): first call allowed.
		rec1 := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec1.Code, "member first simulate should succeed: %s", rec1.Body.String())

		// Principal 2 (owner) in the same project: allowed within the same window.
		rec2 := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec2.Code, "owner simulate in same project must not be blocked by member: %s", rec2.Body.String())

		// Principal 3 (agent) in the same project: also allowed within the same window.
		rec3 := f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: agentEv.ID})
		require.Equal(t, http.StatusOK, rec3.Code, "agent simulate in same project must not be blocked by users: %s", rec3.Body.String())

		// Same principal (member): second immediate call is rate-limited (429).
		recMemberAgain := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusTooManyRequests, recMemberAgain.Code, recMemberAgain.Body.String())
		assert.Equal(t, "1", recMemberAgain.Header().Get("Retry-After"))
		assert.Contains(t, recMemberAgain.Body.String(), ErrCodeRateLimited)
		assert.Contains(t, recMemberAgain.Body.String(), "trigger simulate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)")
		assert.NotContains(t, recMemberAgain.Body.String(), f.memberAuth.ID(), "429 text must never leak principal ID")
		assert.NotContains(t, recMemberAgain.Body.String(), f.ownerAuth.ID(), "429 text must never leak other principal ID")

		// Same principal (agent): second immediate call is rate-limited (429).
		recAgentAgain := f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: agentEv.ID})
		require.Equal(t, http.StatusTooManyRequests, recAgentAgain.Code, recAgentAgain.Body.String())
		assert.Equal(t, "1", recAgentAgain.Header().Get("Retry-After"))
		assert.Contains(t, recAgentAgain.Body.String(), ErrCodeRateLimited)
		assert.Contains(t, recAgentAgain.Body.String(), "trigger simulate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)")
		assert.NotContains(t, recAgentAgain.Body.String(), f.agentAAuth.ID(), "429 text must never leak agent principal ID")

		// Spoofed headers or query parameters must not bypass the authenticated principal's slot.
		recSpoof := f.doTriggerWithHeaders(t, f.memberAuth, "simulate?principal=other-user", http.MethodPost,
			SimulateTriggersRequest{EventID: ev.ID},
			map[string]string{"X-User-ID": "spoofed-user", "X-Principal-ID": "spoofed-principal"})
		require.Equal(t, http.StatusTooManyRequests, recSpoof.Code, "spoofed header/query must not bypass principal rate limit: %s", recSpoof.Body.String())
		assert.NotContains(t, recSpoof.Body.String(), f.memberAuth.ID())
		assert.NotContains(t, recSpoof.Body.String(), "spoofed-user")
	})

	t.Run("uat_subject_shares_slot_with_underlying_user_not_other_users", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(time.Minute)

		memberUAT := NewScopedUserIdentityWithCeiling(
			f.memberAuth, f.projectID, []string{string(store.UATScopeProjectRead)}, "uat-member-1",
			permissions.FrozenPermissionCeiling{
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{"trigger.read"},
			},
		)
		ownerUAT := NewScopedUserIdentityWithCeiling(
			f.ownerAuth, f.projectID, []string{string(store.UATScopeProjectRead)}, "uat-owner-1",
			permissions.FrozenPermissionCeiling{
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{"trigger.read"},
			},
		)

		// Member simulates via UAT -> allowed.
		rec1 := f.doTrigger(t, memberUAT, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

		// Same member simulating directly (or via UAT) within window -> 429 (same UAT subject).
		rec2 := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusTooManyRequests, rec2.Code, "user must share rate slot with their own UAT subject: %s", rec2.Body.String())

		// Different UAT subject (owner) in same project -> allowed.
		rec3 := f.doTrigger(t, ownerUAT, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec3.Code, "different UAT subject must have its own slot: %s", rec3.Body.String())
	})

	t.Run("same_principal_different_projects_not_cross_limited", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(time.Minute)

		// Owner simulates in primary project -> allowed.
		rec1 := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

		// Same owner immediately simulates in other project -> allowed (independent project key).
		rec2 := doOtherTrigger(f.ownerAuth, http.MethodPost, "simulate", SimulateTriggersRequest{EventID: otherEv.ID})
		require.Equal(t, http.StatusOK, rec2.Code, "same principal in another project must not be cross-limited: %s", rec2.Body.String())

		// Same owner repeating in other project -> 429.
		rec3 := doOtherTrigger(f.ownerAuth, http.MethodPost, "simulate", SimulateTriggersRequest{EventID: otherEv.ID})
		require.Equal(t, http.StatusTooManyRequests, rec3.Code, rec3.Body.String())
	})

	t.Run("same_display_name_distinct_ids_not_cross_limited", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(time.Minute)

		// Create a second member with the exact same DisplayName as f.memberAuth.
		dupUser := &store.User{
			ID:          api.NewUUID(),
			Email:       "dup-display@triggers.example.com",
			DisplayName: f.memberAuth.DisplayName(),
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, f.store.CreateUser(ctx, dupUser))
		rd, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      dupUser.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        f.owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, err)
		dupAuth := NewAuthenticatedUser(dupUser.ID, dupUser.Email, dupUser.DisplayName, dupUser.Role, "api")

		rec1 := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())

		rec2 := f.doTrigger(t, dupAuth, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusOK, rec2.Code, "distinct user IDs sharing a display name must have independent slots: %s", rec2.Body.String())
	})

	t.Run("per_project_ceiling_11th_principal_returns_429_per_project", func(t *testing.T) {
		f.srv.SetTriggerSimulateRateWindow(time.Minute)

		rd, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)

		var principals []UserIdentity
		for i := 1; i <= maxTriggerSimulatePerProjectPerWin+1; i++ {
			u := &store.User{
				ID:          api.NewUUID(),
				Email:       fmt.Sprintf("ceil-user-%02d@triggers.example.com", i),
				DisplayName: fmt.Sprintf("Ceil User %02d", i),
				Role:        store.UserRoleMember,
				Status:      "active",
				Created:     now,
			}
			require.NoError(t, f.store.CreateUser(ctx, u))
			_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rd.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      u.ID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          f.projectID,
				CreatedBy:        f.owner.ID,
				CreatedAt:        now,
			})
			require.NoError(t, err)
			principals = append(principals, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "api"))
		}

		for i := 0; i < maxTriggerSimulatePerProjectPerWin; i++ {
			rec := f.doTrigger(t, principals[i], "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
			require.Equal(t, http.StatusOK, rec.Code, "principal %d within ceiling should succeed: %s", i+1, rec.Body.String())
		}

		// 11th distinct principal in the same project within the same window -> 429 per project.
		eleventh := principals[maxTriggerSimulatePerProjectPerWin]
		rec11 := f.doTrigger(t, eleventh, "simulate", http.MethodPost, SimulateTriggersRequest{EventID: ev.ID})
		require.Equal(t, http.StatusTooManyRequests, rec11.Code, "11th request in window must hit per-project ceiling: %s", rec11.Body.String())
		assert.Equal(t, "1", rec11.Header().Get("Retry-After"))
		assert.Contains(t, rec11.Body.String(), ErrCodeRateLimited)
		assert.Contains(t, rec11.Body.String(), "trigger simulate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)")
		assert.NotContains(t, rec11.Body.String(), eleventh.ID(), "429 ceiling response must not contain principal ID")
	})
}

func TestSimulateTriggers_RulesUpdatedAtNote(t *testing.T) {
	ctx := context.Background()
	entClient := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(entClient)
	srv, s := testServerWithStore(t, cs)
	f := setupTriggersTestFixtureOnServer(t, srv, s)
	f.srv.SetTriggerSimulateRateWindow(-1)
	t.Cleanup(func() {
		f.srv.SetTriggerSimulateRateWindow(0)
	})

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "sim-rules-ts-hook",
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	const rulesChangedNote = "rules changed since this event; trace reflects current rules"
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-10 * time.Minute) // trigger created
	t1 := now.Add(-5 * time.Minute)  // event received after trigger creation
	tOld := now.Add(-20 * time.Minute)

	createTriggerAt := func(t *testing.T, name string, createdAt time.Time) *store.Trigger {
		t.Helper()
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       ep.ID,
			MatchTypes:     []string{"webhook.received"},
			MatchRules:     []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.payload.ok == true`}},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, f.targetAgent.ID),
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      createdAt,
			UpdatedAt:      createdAt,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		return tr
	}

	createEventAt := func(t *testing.T, dedup string, receivedAt time.Time) *store.TriggerEvent {
		t.Helper()
		ev := &store.TriggerEvent{
			ID:           api.NewUUID(),
			ProjectID:    f.projectID,
			SourceKind:   store.TriggerSourceKindWebhook,
			SourceID:     ep.ID,
			Type:         "webhook.received",
			Subject:      "svc/test",
			DedupKey:     dedup,
			OccurredAt:   receivedAt,
			ReceivedAt:   receivedAt,
			Attributes:   map[string]string{"endpoint_name": ep.Name},
			Payload:      `{"ok":true}`,
			PayloadBytes: 11,
			Status:       store.TriggerEventStatusProcessed,
			CreatedAt:    receivedAt,
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))
		return ev
	}

	simulate := func(t *testing.T, eventID string, triggerIDs []string) SimulateTriggersResponse {
		t.Helper()
		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    eventID,
			TriggerIDs: triggerIDs,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	t.Run("fire_then_simulate_no_rules_changed_note", func(t *testing.T) {
		tr := createTriggerAt(t, "sim-fire-no-note", t0)
		ev := createEventAt(t, "sim-fire-ev", t1)

		// Advance UpdatedAt past ev.ReceivedAt via both RecordTriggerFire and FlushTriggerEventCounters.
		require.NoError(t, f.store.RecordTriggerFire(ctx, tr.ID, now, store.TriggerFireStatusFired, ""))
		fire := &store.TriggerFire{
			ID:          api.NewUUID(),
			ProjectID:   f.projectID,
			TriggerID:   tr.ID,
			EventID:     ev.ID,
			Subject:     ev.Subject,
			ActionType:  store.TriggerActionMessage,
			ActionIndex: 0,
			Status:      store.TriggerFireStatusFiring,
			LeaseUntil:  now.Add(time.Minute),
			StartedAt:   now,
		}
		claimed, _, err := f.store.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		_, err = f.store.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "res", "", "", now)
		require.NoError(t, err)
		require.NoError(t, f.store.FlushTriggerEventCounters(ctx, tr.ID, ev.ID, now, store.TriggerFireStatusFired, ""))

		got, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.True(t, got.UpdatedAt.After(ev.ReceivedAt), "precondition: fire must advance UpdatedAt past event ReceivedAt")
		require.NotNil(t, got.RulesUpdatedAt)
		require.True(t, got.RulesUpdatedAt.UTC().Equal(t0), "precondition: fire must not change RulesUpdatedAt")

		resp := simulate(t, ev.ID, []string{tr.ID})
		assert.NotContains(t, resp.Notes, rulesChangedNote)
	})

	t.Run("edit_rules_then_simulate_emits_rules_changed_note", func(t *testing.T) {
		tr := createTriggerAt(t, "sim-edit-with-note", t0)
		ev := createEventAt(t, "sim-edit-ev", t1)

		tr.MatchRules = []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.payload.ok == false`}}
		require.NoError(t, f.store.UpdateTrigger(ctx, tr, store.TriggerFieldMask{MatchRules: true}, tr.Revision, nil))

		got, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		require.True(t, got.RulesUpdatedAt.After(ev.ReceivedAt), "precondition: edit must advance RulesUpdatedAt past event ReceivedAt")

		resp := simulate(t, ev.ID, []string{tr.ID})
		assert.Contains(t, resp.Notes, rulesChangedNote)
	})

	t.Run("pre_migration_null_rules_updated_at_falls_back_to_created_at", func(t *testing.T) {
		tr := createTriggerAt(t, "sim-pre-mig-null", t0)
		evAfterCreate := createEventAt(t, "sim-pre-mig-after", t1)
		evBeforeCreate := createEventAt(t, "sim-pre-mig-before", tOld)

		// Simulate a pre-migration row via ent client (ClearRulesUpdatedAt), then fire to bump UpdatedAt > t1.
		require.NoError(t, entClient.Trigger.UpdateOneID(uuid.MustParse(tr.ID)).
			ClearRulesUpdatedAt().
			Exec(ctx))
		require.NoError(t, f.store.RecordTriggerFire(ctx, tr.ID, now, store.TriggerFireStatusFired, ""))

		got, err := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.Nil(t, got.RulesUpdatedAt, "precondition: pre-migration row has nil RulesUpdatedAt")
		require.True(t, got.UpdatedAt.After(evAfterCreate.ReceivedAt), "precondition: UpdatedAt advanced past t1")

		// Event received after CreatedAt -> no false positive despite UpdatedAt > t1.
		respAfter := simulate(t, evAfterCreate.ID, []string{tr.ID})
		assert.NotContains(t, respAfter.Notes, rulesChangedNote)

		// Event received before CreatedAt -> fallback to CreatedAt emits the drift note.
		respBefore := simulate(t, evBeforeCreate.ID, []string{tr.ID})
		assert.Contains(t, respBefore.Notes, rulesChangedNote)
	})
}
