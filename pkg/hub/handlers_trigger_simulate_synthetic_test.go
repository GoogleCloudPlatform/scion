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
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestTriggerSimulate_SyntheticWebhook(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	auditSink := &spySimulateAuditSink{}
	f.srv.SetTriggerSimulateAuditSink(auditSink)
	f.srv.SetTriggerSimulateRateWindow(-1)
	t.Cleanup(func() {
		f.srv.SetTriggerSimulateAuditSink(nil)
		f.srv.SetTriggerSimulateRateWindow(0)
	})

	// Create a webhook endpoint with routing hints.
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "synth-hook",
		RoutingHints: &store.WebhookRoutingHints{
			TypePath:    "/kind",
			SubjectPath: "/service/name",
		},
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Create an active trigger matching webhook.deploy.started + CEL env == "prod".
	trMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "synth-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.deploy.started"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.payload.env == "prod"`},
			},
		},
		Subject: &TriggerSubjectSpec{Mode: store.TriggerSubjectModeSkip},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "default",
			Task:     "Deploy prod",
		},
	})
	require.Equal(t, http.StatusCreated, trMatchRec.Code, trMatchRec.Body.String())
	var trMatch TriggerResponse
	require.NoError(t, json.Unmarshal(trMatchRec.Body.Bytes(), &trMatch))

	// Create a second trigger that rejects on CEL element.
	trNoMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "synth-nomatch",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Types: []string{"webhook.deploy.started"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.payload.env == "staging"`},
			},
		},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "default",
			Task:     "Deploy staging",
		},
	})
	require.Equal(t, http.StatusCreated, trNoMatchRec.Code, trNoMatchRec.Body.String())

	t.Run("GET webhook-endpoints/{id} returns test samples and live=false; LIST omits test", func(t *testing.T) {
		getRec := f.doWebhookEndpoint(t, f.ownerAuth, ep.ID, http.MethodGet, nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var got WebhookEndpointResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
		require.NotNil(t, got.Test, "GET /webhook-endpoints/{id} must populate test info")
		assert.False(t, got.Test.Live, "live must be false in P10-B")
		require.NotEmpty(t, got.Test.Samples)
		assert.Equal(t, "generic", got.Test.Samples[0].Name)

		listRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
		var listed ListWebhookEndpointsResponse
		require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listed))
		for _, item := range listed.Endpoints {
			assert.Nil(t, item.Test, "LIST /webhook-endpoints must omit test info")
		}
	})

	t.Run("synthetic webhook matches and traces with zero writes and never logged", func(t *testing.T) {
		const canary = "CANARY_SECRET_PAYLOAD_9790_DO_NOT_LOG"

		var logBuf bytes.Buffer
		origSlog := slog.Default()
		origLogWriter := log.Default().Writer()
		origLogFlags := log.Default().Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() {
			slog.SetDefault(origSlog)
			log.Default().SetOutput(origLogWriter)
			log.Default().SetFlags(origLogFlags)
		})

		eventsBefore, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		firesBefore, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Payload: json.RawMessage(`{"kind":"deploy.started","env":"prod","service":{"name":"api"},"note":"` + canary + `"}`),
			Attributes: map[string]string{
				"trace_note": canary,
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Event.Synthetic)
		assert.Empty(t, resp.Event.ID)
		assert.Nil(t, resp.Event.ReceivedAt)
		assert.Equal(t, "webhook.deploy.started", resp.Event.Type)
		assert.Equal(t, "webhook:"+ep.ID+"/api", resp.Event.Subject)
		assert.Equal(t, canary, resp.Event.Attributes["trace_note"])
		for _, n := range resp.Notes {
			assert.NotContains(t, n, "rules changed since this event")
		}
		require.Len(t, resp.Candidates, 2)
		byName := map[string]trigger.CandidateTrace{}
		for _, c := range resp.Candidates {
			byName[c.Trigger.Name] = c
		}
		assert.Equal(t, trigger.CandidateOutcomeMatched, byName["synth-match"].Outcome)
		assert.Equal(t, trigger.CandidateOutcomeNoMatch, byName["synth-nomatch"].Outcome)
		assert.Equal(t, trigger.CandidateReasonElementFalse, byName["synth-nomatch"].Reason)

		// Never logged: canary must not appear anywhere in captured logs.
		assert.NotContains(t, logBuf.String(), canary, "synthetic payload/attributes must never be logged")

		// Never persisted / never enqueued: zero new trigger_events or trigger_fires.
		eventsAfter, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		firesAfter, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(eventsBefore.Items), len(eventsAfter.Items), "synthetic simulate must persist 0 trigger_events")
		assert.Equal(t, len(firesBefore.Items), len(firesAfter.Items), "synthetic simulate must persist 0 trigger_fires")

		// Audit record carries synthetic=true and empty event_id.
		recs := auditSink.snapshot()
		require.NotEmpty(t, recs)
		last := recs[len(recs)-1]
		assert.True(t, last.Synthetic)
		assert.Empty(t, last.EventID)
		assert.Equal(t, 2, last.CandidateCount)
		assert.Equal(t, 1, last.MatchedCount)
	})

	t.Run("bounds 413 vs 400 and never echoes payload bytes", func(t *testing.T) {
		const secretCanary = "SECRET_BODY_CANARY_400_413"

		// Neither eventId nor source -> 400
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{})
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Both eventId and source -> 400
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID: api.NewUUID(),
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// Payload > 64 KiB (within 88 KiB outer body cap) -> 413, no payload bytes echoed
		over64K := json.RawMessage(`{"k":"` + secretCanary + strings.Repeat("a", trigger.MaxPayloadBytes) + `"}`)
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Payload: over64K,
		})
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), secretCanary)

		// Outer body > 88 KiB -> 413
		rawOver88K := `{"source":{"kind":"webhook","id":"` + ep.ID + `"},"payload":{"x":"` + strings.Repeat("b", triggerhandlers.MaxSimulateRequestBodyBytes) + `"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.projectID+"/triggers/simulate", strings.NewReader(rawOver88K))
		req = req.WithContext(contextWithIdentity(req.Context(), f.ownerAuth))
		rr := httptest.NewRecorder()
		f.srv.handleTriggers(rr, req, f.projectID, "simulate")
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)

		// Non-object JSON payload -> 400 invalid_payload, no payload bytes echoed
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Payload: json.RawMessage(`["` + secretCanary + `"]`),
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid_payload")
		assert.NotContains(t, rec.Body.String(), secretCanary)

		// Attributes > 8 KiB -> 400
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:     &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Attributes: map[string]string{"big": strings.Repeat("z", trigger.MaxAttributesBytes+16)},
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("System One elements report not_evaluated with zero provider calls", func(t *testing.T) {
		s1Spy := &failingSimSystemOneDialect{t: t}
		celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
		require.NoError(t, err)
		celDialect, err := ruleengine.NewCELDialect(celEng)
		require.NoError(t, err)
		re := ruleengine.NewEngine()
		require.NoError(t, re.Register(celDialect))
		require.NoError(t, re.Register(s1Spy))
		require.NoError(t, re.AllowConsumerDialects(triggerrule.ConsumerName, map[string]ruleengine.Kind{
			"cel":        ruleengine.KindFilter,
			"system_one": ruleengine.KindFilter,
		}))
		s1Rules, err := triggerrule.New(re)
		require.NoError(t, err)
		origRules := f.srv.triggerRules
		f.srv.triggerRules = s1Rules
		t.Cleanup(func() { f.srv.triggerRules = origRules })

		// Seed a System One trigger directly on ep.
		s1Tr := &store.Trigger{
			ID:         api.NewUUID(),
			ProjectID:  f.projectID,
			Name:       "synth-s1",
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			MatchTypes: []string{"webhook.deploy.started"},
			MatchRules: []store.TriggerMatchRule{
				{Dialect: "cel", Expr: `event.payload.env == "prod"`},
				{Dialect: "system_one", Expr: `{"prompt":"check deploy"}`},
			},
			Actions: []store.TriggerAction{
				{Type: store.TriggerActionDispatchAgent, Payload: `{"template":"default","task":"go"}`},
			},
			Status: store.TriggerStatusActive,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:    1,
				PrincipalKind:         store.DelegationPrincipalUser,
				PrincipalID:           f.ownerID,
				CredentialKind:        store.InitiatorCredentialKindSession,
				AuthorizationRevision: 1,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			CreatedAt:        time.Now().UTC(),
			UpdatedAt:        time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTrigger(ctx, s1Tr))

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:     &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			TriggerIDs: []string{s1Tr.ID},
			Payload:    json.RawMessage(`{"kind":"deploy.started","env":"prod"}`),
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Candidates, 1)
		assert.Equal(t, trigger.CandidateOutcomeUndetermined, resp.Candidates[0].Outcome)
		assert.Equal(t, trigger.CandidateReasonNotEvaluated, resp.Candidates[0].Reason)
		assert.Zero(t, s1Spy.compileCalls.Load())
		assert.Zero(t, s1Spy.evalCalls.Load())
	})

	t.Run("authz: cross-project endpoint returns 404; agent defaults includeValues=false", func(t *testing.T) {
		// Create endpoint in other project
		otherEpRec := httptest.NewRecorder()
		otherBody, _ := json.Marshal(CreateWebhookEndpointRequest{Name: "other-proj-hook"})
		otherReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.otherProjID+"/webhook-endpoints", bytes.NewReader(otherBody))
		otherReq = otherReq.WithContext(contextWithIdentity(otherReq.Context(), f.ownerAuth))
		f.srv.handleWebhookEndpoints(otherEpRec, otherReq, f.otherProjID, "")
		require.Equal(t, http.StatusCreated, otherEpRec.Code, otherEpRec.Body.String())
		var otherEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(otherEpRec.Body.Bytes(), &otherEp))

		// Simulating otherProj's endpoint against f.projectID -> 404
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: otherEp.ID},
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)

		// Agent simulating its own endpoint gets includeValues=false by default.
		ag := &store.Agent{
			ID:        api.NewUUID(),
			ProjectID: f.projectID,
			Name:      "synth-agent",
			Slug:      "synth-agent",
			CreatedBy: f.ownerID,
			Status:    "running",
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		agAuth := &agentIdentityWrapper{claims: &AgentTokenClaims{
			ProjectID: f.projectID,
			Scopes: []AgentTokenScope{
				permissions.ScopeProjectRead,
				permissions.ScopeAgentNotify,
				permissions.ScopeTriggerRead,
				permissions.ScopeWebhookEndpointRead,
				permissions.ScopeWebhookEndpointCreate,
			},
		}}
		agAuth.claims.Subject = ag.ID

		agEpRec := f.doWebhookEndpoint(t, agAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-owned-hook"})
		require.Equal(t, http.StatusCreated, agEpRec.Code, agEpRec.Body.String())
		var agEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(agEpRec.Body.Bytes(), &agEp))

		rec = f.doTrigger(t, agAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agEp.ID},
			Subject: "secret-subj",
			Payload: json.RawMessage(`{"status":"ok"}`),
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var agResp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agResp))
		assert.Empty(t, agResp.Event.Subject, "agent simulate must default includeValues=false")
		assert.Empty(t, agResp.Event.Attributes, "agent simulate must omit attributes when includeValues=false")
	})

	t.Run("experiment disabled returns 404 for synthetic simulate", func(t *testing.T) {
		origExp := f.srv.experiments
		f.srv.experiments = experiments.New(map[string]bool{experiments.Triggers: false})
		t.Cleanup(func() { f.srv.experiments = origExp })

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	_ = trMatch
}

func TestTriggerSimulate_SyntheticRateLimitSharesBoundedMap(t *testing.T) {
	f := setupTriggersTestFixture(t)
	f.srv.SetTriggerSimulateRateWindow(250 * time.Millisecond)
	t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

	deps := triggerDeps{s: f.srv}

	// First synthetic request for projA succeeds; second within 250ms from a
	// DIFFERENT principal on the same project is rate-limited (1/250ms per project).
	require.True(t, deps.AllowTriggerSimulateSynthetic("proj-a", "user-1"))
	require.False(t, deps.AllowTriggerSimulateSynthetic("proj-a", "user-2"),
		"synthetic simulate must enforce 1 req / 250ms per project across principals")

	// A different project still succeeds.
	require.True(t, deps.AllowTriggerSimulateSynthetic("proj-b", "user-2"))

	// Prove sim_synth:<project> shares the exact same bounded simulateLastAt map
	// and fails closed at maxTriggerSimulateRateEntries (R3').
	f.srv.triggers.mu.Lock()
	_, hasSynthKey := f.srv.triggers.simulateLastAt[triggerSimulateSyntheticPrefix+"proj-a"]
	// Fill the shared map to maxTriggerSimulateRateEntries with fresh entries.
	now := time.Now()
	for len(f.srv.triggers.simulateLastAt) < maxTriggerSimulateRateEntries {
		f.srv.triggers.simulateLastAt["pad:"+api.NewUUID()] = triggerSimulateRateEntry{windowStart: now}
	}
	mapLenAtCap := len(f.srv.triggers.simulateLastAt)
	f.srv.triggers.mu.Unlock()

	require.True(t, hasSynthKey, "sim_synth:<project> must live in the shared simulateLastAt map")
	require.Equal(t, maxTriggerSimulateRateEntries, mapLenAtCap)

	// New project must fail closed when the shared bounded map is full.
	assert.False(t, deps.AllowTriggerSimulateSynthetic("proj-overflow", "user-3"),
		"AllowTriggerSimulateSynthetic must fail closed when shared simulateLastAt hits maxTriggerSimulateRateEntries")
}
