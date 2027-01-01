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
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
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
		assert.True(t, got.Test.Live, "live must be true for active webhook endpoints")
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

		trMatchStored, err := f.store.GetTrigger(ctx, trMatch.ID)
		require.NoError(t, err)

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
				{Dialect: "system_one", Expr: `Is this risky?`},
			},
			ActionType:           store.TriggerActionDispatchAgent,
			ActionPayload:        `{"template":"default","task":"go"}`,
			Status:               store.TriggerStatusActive,
			InitiatorAttribution: trMatchStored.InitiatorAttribution,
			AuthorityCeiling:     trMatchStored.AuthorityCeiling,
			CreatedAt:            time.Now().UTC(),
			UpdatedAt:            time.Now().UTC(),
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
		agEpRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "agent-owned-hook"})
		require.Equal(t, http.StatusCreated, agEpRec.Code, agEpRec.Body.String())
		var agEp WebhookEndpointCreatedResponse
		require.NoError(t, json.Unmarshal(agEpRec.Body.Bytes(), &agEp))

		rec = f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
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
		setExperimentDefaultForTest(t, f.srv, experiments.Triggers, false)
		t.Cleanup(func() { setExperimentDefaultForTest(t, f.srv, experiments.Triggers, true) })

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

type simLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *simLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *simLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTriggerSimulate_SyntheticJira(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	auditSink := &spySimulateAuditSink{}
	f.srv.SetTriggerSimulateAuditSink(auditSink)
	f.srv.SetTriggerSimulateRateWindow(-1)
	t.Cleanup(func() {
		f.srv.SetTriggerSimulateAuditSink(nil)
		f.srv.SetTriggerSimulateRateWindow(0)
	})

	setExperimentOverrides(t, f.srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    true,
	})

	const (
		siteHost       = "myorg.atlassian.net"
		siteURL        = "https://" + siteHost
		currentCloudID = "cloud-site-11147"
		asaAccountID   = "712020:asa-scion-1"
		jiraProjectID  = "10000"
		jiraProjectKey = "ENG"
	)

	setSiteConfig := func(url, cloudID string) {
		f.srv.mu.Lock()
		f.srv.config.JiraConfig = JiraServerConfig{
			SiteURL:         url,
			CloudID:         cloudID,
			WebhooksEnabled: true,
		}
		f.srv.mu.Unlock()
	}
	setSiteConfig(siteURL, currentCloudID)

	asa := &store.JiraServiceAccount{
		ID:            api.NewUUID(),
		Name:          "sim-asa",
		ClientID:      "cid-sim-asa",
		AccountID:     asaAccountID,
		DisplayName:   "Scion ASA",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, f.store.CreateJiraServiceAccount(ctx, asa))

	now := time.Now().UTC()
	require.NoError(t, f.store.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        f.projectID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		TriggersEnabled:  true,
	}))
	_, err := f.store.MutateJiraProjectLink(ctx, f.projectID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                f.projectID,
			CloudID:                  currentCloudID,
			JiraProjectID:            jiraProjectID,
			JiraProjectKey:           jiraProjectKey,
			VerifiedAt:               now,
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: now,
	})
	require.NoError(t, err)

	// Create active Jira triggers: one matching ASA mention in event.lists.mentions,
	// one non-matching on issue_key.
	trMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "jira-mention-match",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
		Match: &TriggerMatchSpec{
			Types: []string{"jira.comment.created"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `"` + asaAccountID + `" in event.lists.mentions`},
			},
		},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "default",
			Task:     "Handle Jira mention",
		},
	})
	require.Equal(t, http.StatusCreated, trMatchRec.Code, trMatchRec.Body.String())

	trNoMatchRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "jira-other-key-nomatch",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
		Match: &TriggerMatchSpec{
			Types: []string{"jira.comment.created"},
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.attributes.issue_key == "OTHER-99"`},
			},
		},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "default",
			Task:     "Ignore other issue",
		},
	})
	require.Equal(t, http.StatusCreated, trNoMatchRec.Code, trNoMatchRec.Body.String())

	t.Run("embedded sample and custom payload match with zero writes and never logged", func(t *testing.T) {
		const canary = "CANARY_JIRA_SIM_11147_DO_NOT_LOG"

		logBuf := &simLockedBuffer{}
		origSlog := slog.Default()
		origLogWriter := log.Default().Writer()
		origLogFlags := log.Default().Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() {
			slog.SetDefault(origSlog)
			log.Default().SetOutput(origLogWriter)
			log.Default().SetFlags(origLogFlags)
		})

		eventsBefore, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		firesBefore, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)

		// 1. Embedded sample with empty source.id.
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Event.Synthetic)
		assert.Empty(t, resp.Event.ID)
		assert.Nil(t, resp.Event.ReceivedAt)
		assert.Equal(t, store.TriggerSourceKindJira, resp.Event.Source.Kind)
		assert.Equal(t, currentCloudID, resp.Event.Source.ID)
		assert.Equal(t, "jira.comment.created", resp.Event.Type)
		require.Len(t, resp.Candidates, 2)
		byName := map[string]trigger.CandidateTrace{}
		for _, c := range resp.Candidates {
			byName[c.Trigger.Name] = c
		}
		assert.Equal(t, trigger.CandidateOutcomeMatched, byName["jira-mention-match"].Outcome)
		assert.Equal(t, trigger.CandidateOutcomeNoMatch, byName["jira-other-key-nomatch"].Outcome)
		assert.Equal(t, trigger.CandidateReasonElementFalse, byName["jira-other-key-nomatch"].Reason)

		// 2. Custom payload with real siteHost and canary.
		customPayload := json.RawMessage(`{
			"timestamp": ` + jsonNumberMillis(time.Now().UTC()) + `,
			"webhookEvent": "comment_created",
			"comment": {
				"id": "20016",
				"author": {"accountId": "5b10ac8d82e05b22cc7d4ef5", "displayName": "Alice"},
				"body": "[~accountid:` + asaAccountID + `] ` + canary + `"
			},
			"issue": {
				"id": "10042",
				"key": "ENG-42",
				"self": "` + siteURL + `/rest/api/3/issue/10042",
				"fields": {
					"summary": "Custom summary ` + canary + `",
					"project": {"id": "` + jiraProjectID + `", "key": "` + jiraProjectKey + `", "name": "Engineering"}
				}
			}
		}`)
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira, ID: currentCloudID},
			Payload: customPayload,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var customResp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &customResp))
		assert.Equal(t, currentCloudID, customResp.Event.Source.ID)
		require.Len(t, customResp.Candidates, 2)
		byName = map[string]trigger.CandidateTrace{}
		for _, c := range customResp.Candidates {
			byName[c.Trigger.Name] = c
		}
		assert.Equal(t, trigger.CandidateOutcomeMatched, byName["jira-mention-match"].Outcome)

		// 3. Real siteHost is enforced: acme.atlassian.net must be rejected with 400 (never defaulted).
		acmePayload := json.RawMessage(`{
			"timestamp": ` + jsonNumberMillis(time.Now().UTC()) + `,
			"webhookEvent": "comment_created",
			"comment": {"id": "20017", "body": "hi"},
			"issue": {
				"id": "10042",
				"key": "ENG-42",
				"self": "https://acme.atlassian.net/rest/api/3/issue/10042",
				"fields": {"project": {"id": "` + jiraProjectID + `", "key": "` + jiraProjectKey + `"}}
			}
		}`)
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Payload: acmePayload,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"field":"payload"`)

		// Never logged: canary must not appear anywhere in captured logs.
		assert.NotContains(t, logBuf.String(), canary, "synthetic Jira payload must never be logged")

		// Zero DB writes: trigger_events and trigger_fires unchanged.
		eventsAfter, err := f.store.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		firesAfter, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(eventsBefore.Items), len(eventsAfter.Items), "synthetic Jira simulate must persist 0 trigger_events")
		assert.Equal(t, len(firesBefore.Items), len(firesAfter.Items), "synthetic Jira simulate must persist 0 trigger_fires")

		// Audit record emitted with synthetic=true and empty event_id.
		recs := auditSink.snapshot()
		require.NotEmpty(t, recs)
		last := recs[len(recs)-1]
		assert.True(t, last.Synthetic)
		assert.Empty(t, last.EventID)
		assert.Equal(t, store.TriggerSourceKindJira, last.SourceKind)
		assert.Equal(t, currentCloudID, last.SourceID)
		assert.Equal(t, 2, last.CandidateCount)
		assert.Equal(t, 1, last.MatchedCount)
	})

	t.Run("hub.jira_triggers off returns 400 experiment_disabled", func(t *testing.T) {
		setExperimentOverrides(t, f.srv, map[string]bool{
			experiments.Triggers:        true,
			experiments.JiraIntegration: true,
			experiments.JiraTriggers:    false,
		})
		t.Cleanup(func() {
			setExperimentOverrides(t, f.srv, map[string]bool{
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			})
		})

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeExperimentDisabled)
	})

	t.Run("source.id validation and unlinked probing", func(t *testing.T) {
		// Mismatched non-empty source.id on ready project -> 400 validation_error (field: source.id).
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira, ID: "other-cloud-id"},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeValidationError)
		assert.Contains(t, rec.Body.String(), `"field":"source.id"`)
		assert.NotContains(t, rec.Body.String(), currentCloudID)

		// Unlinked project (otherProjID) must return 409 jira_not_linked regardless of source.id
		// so probing cannot discover currentCloudID.
		for _, probeID := range []string{"", "wrong-cloud-id", currentCloudID} {
			req := authoredRequest(t, f.ownerAuth, http.MethodPost, "/api/v1/projects/"+f.otherProjID+"/triggers/simulate", SimulateTriggersRequest{
				Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira, ID: probeID},
				Sample: "comment_created__adf_mentions",
			})
			rr := httptest.NewRecorder()
			f.srv.handleTriggers(rr, req, f.otherProjID, "simulate")
			assert.Equal(t, http.StatusConflict, rr.Code, "probeID=%q body=%s", probeID, rr.Body.String())
			assert.Contains(t, rr.Body.String(), ErrCodeJiraNotLinked)
			assert.NotContains(t, rr.Body.String(), currentCloudID)
		}
	})

	t.Run("unready states return 409 jira_not_linked", func(t *testing.T) {
		// Disconnected site (empty CloudID / SiteURL).
		setSiteConfig("", "")
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeJiraNotLinked)
		setSiteConfig(siteURL, currentCloudID)

		// Non-ok ASA state.
		applied, statusErr := f.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
			Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateAuthFailed},
			CheckedAt: now.Add(time.Minute),
		})
		require.NoError(t, statusErr)
		require.True(t, applied)
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeJiraNotLinked)
		applied, statusErr = f.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
			Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
			CheckedAt: now.Add(2 * time.Minute),
		})
		require.NoError(t, statusErr)
		require.True(t, applied)

		// 0 derived-ok bindings (site cloud ID rotated away from existing binding).
		setSiteConfig(siteURL, "rotated-cloud-id")
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeJiraNotLinked)
		setSiteConfig(siteURL, currentCloudID)
	})

	t.Run("TriggersEnabled=false returns 200 with skipped/source_unauthorized", func(t *testing.T) {
		_, err := f.store.MutateJiraProjectLink(ctx, f.projectID, store.JiraProjectLinkMutation{
			Kind:            store.JiraLinkMutationSetTriggersEnabled,
			TriggersEnabled: false,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = f.store.MutateJiraProjectLink(ctx, f.projectID, store.JiraProjectLinkMutation{
				Kind:            store.JiraLinkMutationSetTriggersEnabled,
				TriggersEnabled: true,
			})
		})

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Candidates, 2)
		for _, c := range resp.Candidates {
			assert.Equal(t, trigger.CandidateOutcomeSkipped, c.Outcome)
			assert.Equal(t, trigger.CandidateReasonSourceUnauthorized, c.Reason)
		}
	})

	t.Run("error mapping and R1 canary non-echo across 413/400/409", func(t *testing.T) {
		const canary = "SECRET_CANARY_JIRA_SIM_R1_NEVER_ECHO"

		logBuf := &simLockedBuffer{}
		origSlog := slog.Default()
		origLogWriter := log.Default().Writer()
		origLogFlags := log.Default().Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() {
			slog.SetDefault(origSlog)
			log.Default().SetOutput(origLogWriter)
			log.Default().SetFlags(origLogFlags)
		})

		// 413: >64 KiB payload.
		over64K := json.RawMessage(`{"k":"` + canary + strings.Repeat("x", trigger.MaxPayloadBytes) + `"}`)
		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Payload: over64K,
		})
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), canary)

		// 400: unknown sample (JiraTester wraps ErrUnknownSample with %q containing sample name).
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "no_such_sample_" + canary,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeValidationError)
		assert.Contains(t, rec.Body.String(), `"field":"sample"`)
		assert.NotContains(t, rec.Body.String(), canary)

		// 400: invalid JSON (non-object).
		rec = f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Payload: json.RawMessage(`["` + canary + `"]`),
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid_payload")
		assert.NotContains(t, rec.Body.String(), canary)

		// 400: stale timestamp, site mismatch, unsupported event, missing webhookEvent, missing timestamp, missing/invalid issue.id.
		nowMs := jsonNumberMillis(time.Now().UTC())
		staleMs := jsonNumberMillis(time.Now().UTC().Add(-7 * time.Hour))
		payloadCases := []struct {
			name    string
			payload string
		}{
			{
				name:    "stale timestamp",
				payload: `{"timestamp":` + staleMs + `,"webhookEvent":"comment_created","comment":{"id":"1","body":"` + canary + `"},"issue":{"id":"10042","key":"ENG-42","self":"` + siteURL + `/rest/api/3/issue/10042","fields":{"project":{"id":"10000","key":"ENG"}}}}`,
			},
			{
				name:    "site mismatch",
				payload: `{"timestamp":` + nowMs + `,"webhookEvent":"comment_created","comment":{"id":"1","body":"` + canary + `"},"issue":{"id":"10042","key":"ENG-42","self":"https://evil.atlassian.net/rest/api/3/issue/10042","fields":{"project":{"id":"10000","key":"ENG"}}}}`,
			},
			{
				name:    "unsupported event",
				payload: `{"timestamp":` + nowMs + `,"webhookEvent":"board_created_` + canary + `","issue":{"id":"10042","key":"ENG-42","self":"` + siteURL + `/rest/api/3/issue/10042"}}`,
			},
			{
				name:    "missing webhookEvent",
				payload: `{"timestamp":` + nowMs + `,"note":"` + canary + `"}`,
			},
			{
				name:    "missing timestamp",
				payload: `{"webhookEvent":"comment_created","note":"` + canary + `"}`,
			},
			{
				name:    "missing issue.id",
				payload: `{"timestamp":` + nowMs + `,"webhookEvent":"comment_created","issue":{"key":"ENG-42","self":"` + siteURL + `/rest/api/3/issue/10042","fields":{"summary":"` + canary + `"}}}`,
			},
			{
				name:    "invalid issue.id",
				payload: `{"timestamp":` + nowMs + `,"webhookEvent":"comment_created","issue":{"id":"not-a-number-` + canary + `","key":"ENG-42","self":"` + siteURL + `/rest/api/3/issue/10042"}}`,
			},
		}
		for _, tc := range payloadCases {
			t.Run(tc.name, func(t *testing.T) {
				rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
					Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
					Payload: json.RawMessage(tc.payload),
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), ErrCodeValidationError)
				assert.Contains(t, rec.Body.String(), `"field":"payload"`)
				assert.NotContains(t, rec.Body.String(), canary)
			})
		}

		// 409: unlinked project with canary in sample/payload.
		req409 := authoredRequest(t, f.ownerAuth, http.MethodPost, "/api/v1/projects/"+f.otherProjID+"/triggers/simulate", SimulateTriggersRequest{
			Source:  &TriggerSourceSpec{Kind: store.TriggerSourceKindJira, ID: canary},
			Sample:  canary,
			Payload: json.RawMessage(`{"note":"` + canary + `"}`),
		})
		rr409 := httptest.NewRecorder()
		f.srv.handleTriggers(rr409, req409, f.otherProjID, "simulate")
		assert.Equal(t, http.StatusConflict, rr409.Code, rr409.Body.String())
		assert.NotContains(t, rr409.Body.String(), canary)

		assert.NotContains(t, logBuf.String(), canary, "error paths must never log payload or sample canaries")
	})

	t.Run("authz: member allowed; viewer/outsider 403; same-project agent scoped; cross-project agent 403", func(t *testing.T) {
		// Project member (trigger.read) -> 200.
		rec := f.doTrigger(t, f.memberAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Project viewer (no trigger.read) -> 403.
		rec = f.doTrigger(t, f.viewerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Outsider user -> 403.
		outsider := &store.User{
			ID:          tid("trig-jira-outsider"),
			Email:       "outsider@triggers.example.com",
			DisplayName: "Outsider",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, f.store.CreateUser(ctx, outsider))
		outsiderAuth := NewAuthenticatedUser(outsider.ID, outsider.Email, outsider.DisplayName, outsider.Role, "api")
		rec = f.doTrigger(t, outsiderAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

		// Same-project agent -> 200, includeValues defaults to false, row-visibility filters out owner's triggers.
		rec = f.doTrigger(t, f.agentAAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var agResp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agResp))
		assert.Empty(t, agResp.Event.Subject, "agent simulate must default includeValues=false")
		assert.Empty(t, agResp.Event.Attributes, "agent simulate must omit attributes when includeValues=false")
		assert.Empty(t, agResp.Candidates, "agent must not see owner-authored triggers")

		// Cross-project agent -> 403.
		otherAg := &store.Agent{
			ID:        tid("trig-agent-other-proj"),
			Slug:      "other-proj-agent",
			Name:      "other-proj-agent",
			ProjectID: f.otherProjID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: f.owner.ID,
			OwnerID:   f.owner.ID,
			Ancestry:  []string{f.owner.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole: string(AgentRoleBaseline),
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, otherAg))
		crossProjAgentAuth := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: otherAg.ID},
			ProjectID: f.otherProjID,
			Scopes:    ScopesForRole(AgentRoleBaseline),
		}}
		rec = f.doTrigger(t, crossProjAgentAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindJira},
			Sample: "comment_created__adf_mentions",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}

func jsonNumberMillis(t time.Time) string {
	b, _ := json.Marshal(t.UnixMilli())
	return string(b)
}
