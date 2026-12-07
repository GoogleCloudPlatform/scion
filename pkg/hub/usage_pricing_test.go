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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func usagePricingBindProjectRole(t *testing.T, s store.Store, userID, projectID, roleName string) {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func usagePricingBindSystemRole(t *testing.T, s store.Store, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func usagePricingUserGET(t *testing.T, srv *Server, path string, user *store.User) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	tok, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func usagePricingAgentPOST(t *testing.T, srv *Server, agentID, agentTok string, batch telemetrycontract.UsageIngestRequest) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(batch))
	req := httptest.NewRequest(http.MethodPost, telemetrycontract.UsageIngestAgentPath(agentID), &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func usagePricingPickModels(t *testing.T) (untieredModel, tieredModel string) {
	t.Helper()
	snaps, err := pricing.DefaultSnapshots()
	require.NoError(t, err)
	require.NotEmpty(t, snaps)
	latest := snaps[len(snaps)-1]

	hasTier := make(map[string]bool)
	defaultModels := make(map[string]bool)
	for _, row := range latest.Prices {
		if row.ServiceTier != pricing.ServiceTierDefault {
			continue
		}
		if row.ContextTierThresholdTokens > 0 {
			hasTier[row.ModelKey] = true
		} else {
			defaultModels[row.ModelKey] = true
		}
	}
	for m := range defaultModels {
		if hasTier[m] && tieredModel == "" {
			tieredModel = m
		}
		if !hasTier[m] && untieredModel == "" {
			untieredModel = m
		}
		if tieredModel != "" && untieredModel != "" {
			break
		}
	}
	require.NotEmpty(t, untieredModel, "expected at least one untiered model in embedded snapshots")
	require.NotEmpty(t, tieredModel, "expected at least one context-tiered model in embedded snapshots")
	return untieredModel, tieredModel
}

func usagePricingPtrI64(v int64) *int64 { return &v }

func usagePricingWireEvent(hubID, agentID, projectID, runID, eventID, model string, seq int64, ts time.Time, calls, in, out int64) telemetrycontract.UsageEvent {
	env := telemetrycontract.NewEnvelope(
		telemetrycontract.EventTypeUsage,
		eventID,
		"sciontool/agent/"+agentID,
		ts,
		ts,
	)
	env.HubID = hubID
	env.ProjectID = projectID
	env.AgentID = agentID
	return telemetrycontract.UsageEvent{
		Envelope:            env,
		RunID:               runID,
		Harness:             "claude",
		Model:               model,
		ModelSource:         telemetrycontract.ModelSourceEvent,
		UsageSource:         store.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		SourceEventID:       "rid1:" + eventID,
		SourceOccurrence:    1,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               calls,
		Input:               usagePricingPtrI64(in),
		Output:              usagePricingPtrI64(out),
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		ProducerEpoch:       "ep-pricing",
		ProducerSeq:         seq,
	}
}

func TestUsageIngestAndRead_PricingPrecedenceProspectiveAndInvalidConfig(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetHubID("hub-pricing-e2e")
	setUsageLedgerExperimentForTest(t, srv, true)
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	srv.reconcileUsageLedger(ctx)

	untieredModel, tieredModel := usagePricingPickModels(t)
	oracle, err := pricing.NewDefaultResolver()
	require.NoError(t, err)

	owner := &store.User{ID: uuid.NewString(), Email: "pricing-owner@example.com", DisplayName: "Owner", Role: "admin", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	usagePricingBindSystemRole(t, s, owner.ID, store.SystemRoleHubAdmin)

	proj := &store.Project{ID: tid("pricing-e2e-proj"), Name: "pricing-e2e", Slug: "pricing-e2e"}
	require.NoError(t, s.CreateProject(ctx, proj))
	usagePricingBindProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	mkAgent := func(slug, runID string) (*store.Agent, string) {
		ag := &store.Agent{
			ID:            tid("pricing-e2e-" + slug),
			Slug:          slug,
			Name:          slug,
			ProjectID:     proj.ID,
			OwnerID:       owner.ID,
			CreatedBy:     owner.ID,
			AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", HarnessConfig: "claude"},
			Template:      "default",
			Phase:         string(state.PhaseRunning),
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		_, err := s.SetAgentRunID(ctx, ag.ID, runID, nil)
		require.NoError(t, err)
		tok := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
		return ag, tok
	}

	// Anchor synthetic events mid-hour in the previous UTC hour so now and
	// now.Add(time.Second) stay in one UTC hour (and day) bucket and never
	// straddle :00 or sit ahead of DB now.
	hourStart := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	now := hourStart.Add(15 * time.Minute)

	// --- Case 1: Catalog pricing vs Go oracle ---
	agCatalog, tokCatalog := mkAgent("ag-catalog", "run-cat-1")
	evCat := usagePricingWireEvent("hub-pricing-e2e", agCatalog.ID, proj.ID, "run-cat-1", "ev-cat-1", untieredModel, 1, now, 1, 10_000, 2_000)
	rec := usagePricingAgentPOST(t, srv, agCatalog.ID, tokCatalog, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evCat}, RunID: "run-cat-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	wantCat := oracle.Price(pricing.UsageInput{
		Model: untieredModel, ServiceTier: pricing.ServiceTierDefault, EventTS: now, Calls: 1,
		Input: usagePricingPtrI64(10_000), Output: usagePricingPtrI64(2_000),
	})
	require.Equal(t, pricing.CostSourceCatalog, wantCat.CostSource)
	wantCatNanos, ok := pricing.RatToNanos(wantCat.TotalCostUSD)
	require.True(t, ok)

	// --- Case 2: Reported USD precedence over catalog ---
	evRep := usagePricingWireEvent("hub-pricing-e2e", agCatalog.ID, proj.ID, "run-cat-1", "ev-rep-1", untieredModel, 2, now.Add(time.Second), 1, 5_000, 1_000)
	evRep.ReportedCostMicros = usagePricingPtrI64(42_500) // $0.0425
	evRep.ReportedCostCurrency = "USD"
	evRep.ReportedCostSource = "provider"
	rec = usagePricingAgentPOST(t, srv, agCatalog.ID, tokCatalog, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evRep}, RunID: "run-cat-1", ProducerEpoch: "ep-pricing", ProducerSeq: 2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	wantRepNanos := int64(42_500_000)

	// Verify agent usage read for agCatalog: all priced => non-null cost_usd_micros.
	readCat := usagePricingUserGET(t, srv, "/api/v1/agents/"+agCatalog.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, readCat.Code, readCat.Body.String())
	var agCatResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(readCat.Body.Bytes(), &agCatResp))
	require.NotNil(t, agCatResp.UsageCostSummary)
	require.NotNil(t, agCatResp.CostUSDMicros)
	wantCatTotalMicros := pricing.NanosToMicros(wantCatNanos + wantRepNanos)
	assert.Equal(t, wantCatTotalMicros, *agCatResp.CostUSDMicros)
	assert.Equal(t, wantCatTotalMicros, agCatResp.CostPricedSubtotalUSDMicros)
	assert.Equal(t, int64(0), agCatResp.CostUnpricedEvents)
	assert.Equal(t, int64(0), agCatResp.CostUnpricedTokens)

	// --- Case 3: Override precedence over reported USD & prospective semantics ---
	agProsp, tokProsp := mkAgent("ag-prosp", "run-prosp-1")
	effFrom := now.Add(-24 * time.Hour)
	ov := &store.PricingOverride{
		ID:            uuid.NewString(),
		ModelKey:      untieredModel,
		Provider:      "test-provider",
		ServiceTier:   pricing.ServiceTierDefault,
		EffectiveFrom: effFrom,
		InputPer1M:    "10", // $10/1M
		OutputPer1M:   "20", // $20/1M
		PricingSource: pricing.PricingSourceOverride,
		Priority:      pricing.PriorityOverride,
		CreatedBy:     owner.ID,
	}
	createdOv, err := s.CreatePricingOverride(ctx, ov)
	require.NoError(t, err)
	_, _, err = srv.PricingProvider().Refresh(ctx)
	require.NoError(t, err)

	// Ingest event 1 with reported cost — override ($10/$20 per 1M) MUST win over reported cost.
	evOv1 := usagePricingWireEvent("hub-pricing-e2e", agProsp.ID, proj.ID, "run-prosp-1", "ev-ov-1", untieredModel, 1, now, 1, 100_000, 50_000)
	evOv1.ReportedCostMicros = usagePricingPtrI64(999_999)
	evOv1.ReportedCostCurrency = "USD"
	evOv1.ReportedCostSource = "provider"
	rec = usagePricingAgentPOST(t, srv, agProsp.ID, tokProsp, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evOv1}, RunID: "run-prosp-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	// 100k * $10/1M + 50k * $20/1M = $1.00 + $1.00 = $2.00 = 2_000_000_000 nanos.
	wantOv1Nanos := int64(2_000_000_000)

	// Edit override to $100/$200 per 1M (10x) — prospective only!
	ovFetched, err := s.GetPricingOverride(ctx, createdOv.ID)
	require.NoError(t, err)
	ovFetched.InputPer1M = "100"
	ovFetched.OutputPer1M = "200"
	_, err = s.UpdatePricingOverrideIfMatch(ctx, ovFetched, ovFetched.UpdatedAt)
	require.NoError(t, err)
	_, _, err = srv.PricingProvider().Refresh(ctx)
	require.NoError(t, err)

	// Verify event 1 stored cost is UNCHANGED after override edit.
	rollupsBefore, err := s.ListUsageRollupsDailyByAgent(ctx, agProsp.ID, now, now)
	require.NoError(t, err)
	require.Len(t, rollupsBefore, 1)
	assert.Equal(t, wantOv1Nanos, rollupsBefore[0].CostUSDNanos, "prospective only: edit must not alter earlier stored cost")

	// Ingest event 2 — must use NEW override ($100/$200 per 1M = $20.00 = 20_000_000_000 nanos).
	evOv2 := usagePricingWireEvent("hub-pricing-e2e", agProsp.ID, proj.ID, "run-prosp-1", "ev-ov-2", untieredModel, 2, now.Add(time.Second), 1, 100_000, 50_000)
	rec = usagePricingAgentPOST(t, srv, agProsp.ID, tokProsp, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evOv2}, RunID: "run-prosp-1", ProducerEpoch: "ep-pricing", ProducerSeq: 2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	wantOv2Nanos := int64(20_000_000_000)

	readProsp := usagePricingUserGET(t, srv, "/api/v1/agents/"+agProsp.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, readProsp.Code)
	var agProspResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(readProsp.Body.Bytes(), &agProspResp))
	require.NotNil(t, agProspResp.UsageCostSummary)
	require.NotNil(t, agProspResp.CostUSDMicros)
	assert.Equal(t, pricing.NanosToMicros(wantOv1Nanos+wantOv2Nanos), *agProspResp.CostUSDMicros)

	// Clean up override before next cases.
	ovLatest, err := s.GetPricingOverride(ctx, createdOv.ID)
	require.NoError(t, err)
	require.NoError(t, s.DeletePricingOverrideIfMatch(ctx, createdOv.ID, ovLatest.UpdatedAt))
	_, _, err = srv.PricingProvider().Refresh(ctx)
	require.NoError(t, err)

	// --- Case 4: Unknown model & aggregated calls on context-tiered model ---
	agUnp, tokUnp := mkAgent("ag-unpriced", "run-unp-1")
	evUnk := usagePricingWireEvent("hub-pricing-e2e", agUnp.ID, proj.ID, "run-unp-1", "ev-unk-1", "totally-unknown-model-xyz", 1, now, 1, 1000, 500)
	evAgg := usagePricingWireEvent("hub-pricing-e2e", agUnp.ID, proj.ID, "run-unp-1", "ev-agg-1", tieredModel, 2, now.Add(time.Second), 3, 2000, 1000)
	rec = usagePricingAgentPOST(t, srv, agUnp.ID, tokUnp, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evUnk, evAgg}, RunID: "run-unp-1", ProducerEpoch: "ep-pricing", ProducerSeq: 2,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	readUnp := usagePricingUserGET(t, srv, "/api/v1/agents/"+agUnp.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, readUnp.Code)
	var agUnpResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(readUnp.Body.Bytes(), &agUnpResp))
	require.NotNil(t, agUnpResp.UsageCostSummary)
	assert.Nil(t, agUnpResp.CostUSDMicros, "all-or-nothing: unpriced events must make cost_usd_micros null")
	assert.Equal(t, int64(0), agUnpResp.CostPricedSubtotalUSDMicros)
	assert.Equal(t, int64(2), agUnpResp.CostUnpricedEvents)
	assert.Equal(t, int64(4500), agUnpResp.CostUnpricedTokens)

	// --- Case 5: Pricing OFF => unmetered events + read APIs omit cost fields ---
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, false)
	agOff, tokOff := mkAgent("ag-off", "run-off-1")
	evOff := usagePricingWireEvent("hub-pricing-e2e", agOff.ID, proj.ID, "run-off-1", "ev-off-1", untieredModel, 1, now, 1, 1000, 500)
	rec = usagePricingAgentPOST(t, srv, agOff.ID, tokOff, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evOff}, RunID: "run-off-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// With pricing OFF, read responses must omit ALL cost_* keys (no null noise).
	for _, path := range []string{
		"/api/v1/agents/" + agCatalog.ID + "/usage",
		"/api/v1/projects/" + proj.ID + "/usage?groupBy=model",
		"/api/v1/me/usage",
		"/api/v1/users/" + owner.ID + "/usage",
		"/api/v1/usage",
	} {
		recOff := usagePricingUserGET(t, srv, path, owner)
		require.Equal(t, http.StatusOK, recOff.Code, "path=%s", path)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(recOff.Body.Bytes(), &raw))
		for _, k := range []string{"cost_usd_micros", "cost_priced_subtotal_usd_micros", "cost_unpriced_tokens", "cost_unpriced_events"} {
			_, present := raw[k]
			assert.False(t, present, "path=%s must omit %s when tokenomics.pricing is off", path, k)
		}
	}

	// Turn pricing back ON: agOff's event was unmetered => cost_usd_micros is null.
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	readOffOn := usagePricingUserGET(t, srv, "/api/v1/agents/"+agOff.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, readOffOn.Code)
	var agOffResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(readOffOn.Body.Bytes(), &agOffResp))
	require.NotNil(t, agOffResp.UsageCostSummary)
	assert.Nil(t, agOffResp.CostUSDMicros, "unmetered event must make cost_usd_micros null")
	assert.Equal(t, int64(0), agOffResp.CostPricedSubtotalUSDMicros)

	// --- Case 6: Invalid pricing config => fail closed (pricing_config_invalid, never catalog fallback) ---
	badOv := &store.PricingOverride{
		ID:            uuid.NewString(),
		ModelKey:      untieredModel,
		Provider:      "bad",
		ServiceTier:   pricing.ServiceTierDefault,
		EffectiveFrom: effFrom,
		InputPer1M:    "-5", // invalid negative rate
		OutputPer1M:   "10",
		PricingSource: pricing.PricingSourceOverride,
		Priority:      pricing.PriorityOverride,
		CreatedBy:     owner.ID,
	}
	_, err = s.CreatePricingOverride(ctx, badOv)
	require.NoError(t, err)
	_, _, refreshErr := srv.PricingProvider().Refresh(ctx)
	require.ErrorIs(t, refreshErr, hubpricing.ErrConfigInvalid)

	agBad, tokBad := mkAgent("ag-bad-cfg", "run-bad-1")
	evBad := usagePricingWireEvent("hub-pricing-e2e", agBad.ID, proj.ID, "run-bad-1", "ev-bad-1", untieredModel, 1, now, 1, 1000, 500)
	rec = usagePricingAgentPOST(t, srv, agBad.ID, tokBad, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evBad}, RunID: "run-bad-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	readBad := usagePricingUserGET(t, srv, "/api/v1/agents/"+agBad.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, readBad.Code)
	var agBadResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(readBad.Body.Bytes(), &agBadResp))
	require.NotNil(t, agBadResp.UsageCostSummary)
	assert.Nil(t, agBadResp.CostUSDMicros, "invalid config must fail closed, never fall back to catalog")
	assert.Equal(t, int64(0), agBadResp.CostPricedSubtotalUSDMicros, "invalid config must not add catalog cost")
	assert.Equal(t, int64(1), agBadResp.CostUnpricedEvents)
	assert.Equal(t, int64(1500), agBadResp.CostUnpricedTokens)

	// --- Case 7: Scoped read APIs all-or-nothing across grains (incl. groupBy without model) ---
	// Establish hourly coverage start at the anchored UTC hour so groupBy=hour is allowed.
	markerPayload, err := json.Marshal(map[string]string{"started_at": hourStart.Format(time.RFC3339)})
	require.NoError(t, err)
	_, err = s.UpsertHubSetting(ctx, store.UsageRollupHourlyCoverageSection, markerPayload, "test", -1, "seeded")
	require.NoError(t, err)

	// Project has agCatalog (pure priced), agProsp (pure priced), agUnp (unpriced), agOff (unmetered), agBad (unpriced).
	// So project totals are mixed: cost_usd_micros == null, subtotal > 0, unpriced_events > 0.
	for _, groupBy := range []string{"agent", "model", "day", "hour"} {
		path := "/api/v1/projects/" + proj.ID + "/usage?groupBy=" + groupBy
		if groupBy == "hour" {
			path += "&since=" + hourStart.Format(time.RFC3339)
		}
		recScope := usagePricingUserGET(t, srv, path, owner)
		require.Equal(t, http.StatusOK, recScope.Code, "groupBy=%s: %s", groupBy, recScope.Body.String())

		// Verify raw JSON has explicit "cost_usd_micros": null on mixed totals.
		var raw map[string]any
		require.NoError(t, json.Unmarshal(recScope.Body.Bytes(), &raw))
		val, exists := raw["cost_usd_micros"]
		assert.True(t, exists, "groupBy=%s: cost_usd_micros key must be present when pricing is on", groupBy)
		assert.Nil(t, val, "groupBy=%s: mixed project total must have null cost_usd_micros", groupBy)

		var sumResp UsageSummaryResponse
		require.NoError(t, json.Unmarshal(recScope.Body.Bytes(), &sumResp))
		require.NotNil(t, sumResp.UsageCostSummary)
		assert.Nil(t, sumResp.CostUSDMicros)
		assert.Greater(t, sumResp.CostPricedSubtotalUSDMicros, int64(0))
		assert.Equal(t, int64(3), sumResp.CostUnpricedEvents, "groupBy=%s", groupBy)

		if groupBy == "agent" {
			// Without model in groupBy: agCatalog is pure priced (non-null), agUnp is unpriced (null).
			byAgent := make(map[string]UsageGroupRow, len(sumResp.Groups))
			for _, g := range sumResp.Groups {
				if g.AgentID != nil {
					byAgent[*g.AgentID] = g
				}
			}
			catRow := byAgent[agCatalog.ID]
			require.NotNil(t, catRow.UsageCostSummary)
			require.NotNil(t, catRow.CostUSDMicros, "pure priced agent group must have non-null cost_usd_micros")
			assert.Equal(t, wantCatTotalMicros, *catRow.CostUSDMicros)

			unpRow := byAgent[agUnp.ID]
			require.NotNil(t, unpRow.UsageCostSummary)
			assert.Nil(t, unpRow.CostUSDMicros)
			assert.Equal(t, int64(2), unpRow.CostUnpricedEvents)
		}
	}
}

func TestUsageRead_PreMigrationAndMixedRollupRows(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetHubID("hub-pricing-premig")
	setUsageLedgerExperimentForTest(t, srv, true)
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	srv.reconcileUsageLedger(ctx)

	untieredModel, _ := usagePricingPickModels(t)

	owner := &store.User{ID: uuid.NewString(), Email: "premig-owner@example.com", DisplayName: "Owner", Role: "admin", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	usagePricingBindSystemRole(t, s, owner.ID, store.SystemRoleHubAdmin)

	proj := &store.Project{ID: tid("premig-proj"), Name: "premig", Slug: "premig"}
	require.NoError(t, s.CreateProject(ctx, proj))
	usagePricingBindProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	ag := &store.Agent{
		ID:            tid("premig-agent"),
		Slug:          "premig-agent",
		Name:          "premig-agent",
		ProjectID:     proj.ID,
		OwnerID:       owner.ID,
		CreatedBy:     owner.ID,
		AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", HarnessConfig: "claude"},
		Template:      "default",
		Phase:         string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err := s.SetAgentRunID(ctx, ag.ID, "run-premig-1", nil)
	require.NoError(t, err)
	agentTok := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	now := time.Now().UTC().Truncate(time.Second)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	// Insert a rollup row via raw SQL using only pre-migration columns so all
	// new cost_* columns take their SQL DEFAULT 0 (simulating a pre-migration
	// row or an older-binary writer).
	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok)
	_, err = cs.DB().ExecContext(ctx, `
INSERT INTO usage_rollups_daily (
	id, bucket_start, project_id, billing_user_id, agent_id, harness, model, usage_source,
	calls, error_calls, input, output, cache_read, cache_write, cache_write_1h, reasoning,
	reported_cost_micros, events, null_token_events,
	input_known_events, output_known_events, cache_read_known_events, cache_write_known_events,
	cache_write_1h_known_events, reasoning_known_events, presence_tracked_events,
	first_event_ts, last_event_ts
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 5, 0, 5000, 1000, 0, 0, 0, 0, 0, 5, 0, 5, 5, 0, 0, 0, 0, 5, ?, ?)`,
		uuid.NewString(), dayStart, proj.ID, owner.ID, ag.ID, "claude", untieredModel, store.UsageSourceNative, now, now,
	)
	require.NoError(t, err)

	// 1. Pre-migration row alone must read as cost_usd_micros = null (never $0) at every grain.
	recAg := usagePricingUserGET(t, srv, "/api/v1/agents/"+ag.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, recAg.Code, recAg.Body.String())
	var agResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(recAg.Body.Bytes(), &agResp))
	require.NotNil(t, agResp.UsageCostSummary)
	assert.Nil(t, agResp.CostUSDMicros, "pre-migration rollup row must read as null, never $0")
	assert.Equal(t, int64(0), agResp.CostPricedSubtotalUSDMicros)
	require.Len(t, agResp.ByModel, 1)
	require.NotNil(t, agResp.ByModel[0].UsageCostSummary)
	assert.Nil(t, agResp.ByModel[0].CostUSDMicros, "pre-migration per-model row must read as null")

	for _, groupBy := range []string{"agent", "model"} {
		recProj := usagePricingUserGET(t, srv, "/api/v1/projects/"+proj.ID+"/usage?groupBy="+groupBy, owner)
		require.Equal(t, http.StatusOK, recProj.Code)
		var sumResp UsageSummaryResponse
		require.NoError(t, json.Unmarshal(recProj.Body.Bytes(), &sumResp))
		require.NotNil(t, sumResp.UsageCostSummary)
		assert.Nil(t, sumResp.CostUSDMicros, "groupBy=%s: pre-migration total must be null", groupBy)
		require.Len(t, sumResp.Groups, 1)
		require.NotNil(t, sumResp.Groups[0].UsageCostSummary)
		assert.Nil(t, sumResp.Groups[0].CostUSDMicros, "groupBy=%s: pre-migration group must be null", groupBy)
	}

	// 2. Mix a newly priced event into the same (agent, model, day) rollup bucket:
	// events becomes 6, cost_metered_events becomes 1 => total MUST stay null with non-zero subtotal.
	evNew := usagePricingWireEvent("hub-pricing-premig", ag.ID, proj.ID, "run-premig-1", "ev-new-1", untieredModel, 1, now, 1, 10_000, 2_000)
	recPost := usagePricingAgentPOST(t, srv, ag.ID, agentTok, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evNew}, RunID: "run-premig-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, recPost.Code, recPost.Body.String())

	recMixed := usagePricingUserGET(t, srv, "/api/v1/agents/"+ag.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, recMixed.Code)
	var mixedResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(recMixed.Body.Bytes(), &mixedResp))
	require.NotNil(t, mixedResp.UsageCostSummary)
	assert.Nil(t, mixedResp.CostUSDMicros, "mixed old+new rollup row must keep cost_usd_micros null")
	assert.Greater(t, mixedResp.CostPricedSubtotalUSDMicros, int64(0), "mixed old+new rollup row must report priced subtotal")
	require.Len(t, mixedResp.ByModel, 1)
	assert.Nil(t, mixedResp.ByModel[0].CostUSDMicros)
	assert.Greater(t, mixedResp.ByModel[0].CostPricedSubtotalUSDMicros, int64(0))
}

type failingPricingConfigStore struct {
	store.PricingConfigStore
	revCalls atomic.Int32
	err      error
}

func (f *failingPricingConfigStore) GetPricingConfigRevision(_ context.Context) (int64, error) {
	f.revCalls.Add(1)
	return 0, f.err
}

type countingResolverProvider struct {
	calls atomic.Int32
	res   *pricing.Resolver
	rev   int64
	err   error
}

func (c *countingResolverProvider) Current(_ context.Context) (*pricing.Resolver, int64, error) {
	c.calls.Add(1)
	return c.res, c.rev, c.err
}

func TestUsageIngest_PriceUsageBatchResolvesOnceAndHandlesColdFailure(t *testing.T) {
	ctx := context.Background()
	untieredModel, _ := usagePricingPickModels(t)
	now := time.Now().UTC().Truncate(time.Second)

	mkEvents := func(n int) []*store.UsageEvent {
		evs := make([]*store.UsageEvent, n)
		for i := range n {
			evs[i] = &store.UsageEvent{
				Model:       untieredModel,
				Calls:       1,
				Input:       usagePricingPtrI64(1000),
				Output:      usagePricingPtrI64(500),
				TokenStatus: telemetrycontract.TokenStatusReported,
				EventTS:     now,
			}
		}
		return evs
	}

	// 1. Cold-start store failure with coldBackoff=0: must still make only ONE
	// store read for a 25-event batch, mark all events pricing_unavailable, and
	// leave PricingRevision nil (never 0).
	failingStore := &failingPricingConfigStore{err: errors.New("db unreachable")}
	coldProvider := hubpricing.NewProvider(failingStore, hubpricing.WithColdBackoff(0))
	coldBatch := mkEvents(25)
	priceUsageBatch(ctx, coldProvider, coldBatch)

	assert.Equal(t, int32(1), failingStore.revCalls.Load(), "cold-start batch must hit store at most once")
	for i, ev := range coldBatch {
		assert.Nil(t, ev.CostUSDNanos, "event %d", i)
		require.NotNil(t, ev.CostSource, "event %d", i)
		assert.Equal(t, "unpriced", *ev.CostSource, "event %d", i)
		require.NotNil(t, ev.CostUnpricedReason, "event %d", i)
		assert.Equal(t, hubpricing.UnpricedReasonUnavailable, *ev.CostUnpricedReason, "event %d", i)
		assert.Nil(t, ev.PricingRevision, "event %d: revision must be nil when no resolver was ever loaded", i)
	}

	// 2. Healthy provider: Current() called once for the entire batch, stamping one revision.
	res, err := pricing.NewDefaultResolver()
	require.NoError(t, err)
	countingProv := &countingResolverProvider{res: res, rev: 7}
	okBatch := mkEvents(10)
	priceUsageBatch(ctx, countingProv, okBatch)

	assert.Equal(t, int32(1), countingProv.calls.Load(), "batch must call Current() exactly once")
	for i, ev := range okBatch {
		require.NotNil(t, ev.CostSource, "event %d", i)
		assert.Equal(t, "catalog", *ev.CostSource, "event %d", i)
		require.NotNil(t, ev.PricingRevision, "event %d", i)
		assert.Equal(t, int64(7), *ev.PricingRevision, "event %d", i)
	}
}

func TestUsageIngest_UnmeasuredTokensAreUnpriced(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetHubID("hub-pricing-unmeas")
	setUsageLedgerExperimentForTest(t, srv, true)
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	srv.reconcileUsageLedger(ctx)

	untieredModel, _ := usagePricingPickModels(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Unit check across all three unmeasured token statuses with calls > 0.
	res, err := pricing.NewDefaultResolver()
	require.NoError(t, err)
	prov := &countingResolverProvider{res: res, rev: 2}
	for _, status := range []string{
		telemetrycontract.TokenStatusPartial,
		telemetrycontract.TokenStatusNotReported,
		telemetrycontract.TokenStatusUnverified,
		telemetrycontract.TokenStatusMalformed,
	} {
		ev := &store.UsageEvent{
			Model:       untieredModel,
			Calls:       1,
			TokenStatus: status,
			EventTS:     now,
		}
		priceUsageBatch(ctx, prov, []*store.UsageEvent{ev})
		assert.Nil(t, ev.CostUSDNanos, "status=%s", status)
		require.NotNil(t, ev.CostSource, "status=%s", status)
		assert.Equal(t, "unpriced", *ev.CostSource, "status=%s", status)
		require.NotNil(t, ev.CostUnpricedReason, "status=%s", status)
		assert.Equal(t, "unmeasured_tokens", *ev.CostUnpricedReason, "status=%s", status)
	}

	// End-to-end HTTP ingest of a calls-only (not_reported) event for a known catalog model:
	// must read back as cost_usd_micros: null, cost_unpriced_events: 1 (never $0.00).
	owner := &store.User{ID: uuid.NewString(), Email: "unmeas-owner@example.com", DisplayName: "Owner", Role: "member", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	proj := &store.Project{ID: tid("unmeas-proj"), Name: "unmeas", Slug: "unmeas"}
	require.NoError(t, s.CreateProject(ctx, proj))
	usagePricingBindProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	ag := &store.Agent{
		ID:            tid("unmeas-agent"),
		Slug:          "unmeas-agent",
		Name:          "unmeas-agent",
		ProjectID:     proj.ID,
		OwnerID:       owner.ID,
		CreatedBy:     owner.ID,
		AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", HarnessConfig: "claude"},
		Template:      "default",
		Phase:         string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err = s.SetAgentRunID(ctx, ag.ID, "run-unmeas-1", nil)
	require.NoError(t, err)
	agentTok := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	evCallsOnly := usagePricingWireEvent("hub-pricing-unmeas", ag.ID, proj.ID, "run-unmeas-1", "ev-calls-only-1", untieredModel, 1, now, 1, 0, 0)
	evCallsOnly.Input = nil
	evCallsOnly.Output = nil
	evCallsOnly.InputDerivation = ""
	evCallsOnly.TokenStatus = telemetrycontract.TokenStatusNotReported

	recPost := usagePricingAgentPOST(t, srv, ag.ID, agentTok, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{evCallsOnly}, RunID: "run-unmeas-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, recPost.Code, recPost.Body.String())

	recRead := usagePricingUserGET(t, srv, "/api/v1/agents/"+ag.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, recRead.Code, recRead.Body.String())
	var agResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(recRead.Body.Bytes(), &agResp))
	require.NotNil(t, agResp.UsageCostSummary)
	assert.Nil(t, agResp.CostUSDMicros, "calls-only not_reported event must yield null cost_usd_micros, never $0")
	assert.Equal(t, int64(1), agResp.CostUnpricedEvents)
}

func TestUsageIngest_ClassifyEventCostCrossProductInvariant(t *testing.T) {
	untieredModel, tieredModel := usagePricingPickModels(t)
	res, err := pricing.NewDefaultResolver()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	type resolverCase struct {
		name string
		res  *pricing.Resolver
		err  error
	}
	resolverCases := []resolverCase{
		{name: "ok", res: res, err: nil},
		{name: "unavailable", res: nil, err: hubpricing.ErrPricingUnavailable},
		{name: "config_invalid", res: nil, err: hubpricing.ErrConfigInvalid},
		{name: "other_err", res: nil, err: errors.New("transient transport failure")},
	}
	models := []string{untieredModel, tieredModel, "unknown-model-xyz"}
	tokenStatuses := []string{
		telemetrycontract.TokenStatusReported,
		telemetrycontract.TokenStatusPartial,
		telemetrycontract.TokenStatusNotReported,
		telemetrycontract.TokenStatusUnverified,
		telemetrycontract.TokenStatusMalformed,
	}
	callCounts := []int64{0, 1, 3}
	type tokenCase struct {
		name string
		in   *int64
		out  *int64
		sum  int64
	}
	tokenCases := []tokenCase{
		{name: "none", in: nil, out: nil, sum: 0},
		{name: "some", in: usagePricingPtrI64(1000), out: usagePricingPtrI64(500), sum: 1500},
	}
	type reportedCase struct {
		name     string
		micros   *int64
		currency *string
	}
	usd := "USD"
	eur := "EUR"
	reportedCases := []reportedCase{
		{name: "none", micros: nil, currency: nil},
		{name: "usd", micros: usagePricingPtrI64(5000), currency: &usd},
		{name: "eur", micros: usagePricingPtrI64(5000), currency: &eur},
	}

	// Hard-code the expected unmeasured status set rather than calling the
	// production helper under test (isUnmeasuredTokenStatus).
	expectedUnmeasuredStatuses := map[string]bool{
		telemetrycontract.TokenStatusPartial:     true,
		telemetrycontract.TokenStatusNotReported: true,
		telemetrycontract.TokenStatusUnverified:  true,
		telemetrycontract.TokenStatusMalformed:   true,
	}

	checked := 0
	for _, rc := range resolverCases {
		for _, model := range models {
			for _, ts := range tokenStatuses {
				for _, calls := range callCounts {
					for _, tc := range tokenCases {
						for _, rep := range reportedCases {
							checked++
							ev := &store.UsageEvent{
								Model:                model,
								Calls:                calls,
								Input:                tc.in,
								Output:               tc.out,
								TokenStatus:          ts,
								ReportedCostMicros:   rep.micros,
								ReportedCostCurrency: rep.currency,
								EventTS:              now,
							}
							c := classifyEventCost(ev, rc.res, rc.err)

							isUnmeasured := calls > 0 && expectedUnmeasuredStatuses[ts]
							if isUnmeasured {
								// Unmeasured-token rule MUST run before any resolver branch.
								assert.Equal(t, "unpriced", c.CostSource, "unmeasured must be unpriced (resolver=%s)", rc.name)
								assert.Equal(t, "unmeasured_tokens", c.UnpricedReason, "unmeasured rule must precede resolver branch (resolver=%s)", rc.name)
								assert.True(t, c.Malformed, "unmeasured must set Malformed=true (resolver=%s)", rc.name)
								assert.Nil(t, c.CostUSDNanos)
							} else if rc.err != nil || rc.res == nil {
								assert.Equal(t, "unpriced", c.CostSource)
								assert.Nil(t, c.CostUSDNanos)
								if errors.Is(rc.err, hubpricing.ErrConfigInvalid) {
									assert.Equal(t, hubpricing.UnpricedReasonConfigInvalid, c.UnpricedReason)
								} else {
									assert.Equal(t, hubpricing.UnpricedReasonUnavailable, c.UnpricedReason)
								}
							}

							// Core all-or-nothing invariant:
							// - An event contributes to a non-null group total ONLY if priced (or 0-call, 0-token, non-malformed).
							// - Any event with calls > 0 or summable > 0 that is not priced MUST poison the group total.
							if c.CostSource != "unpriced" {
								assert.NotNil(t, c.CostUSDNanos, "priced event must carry nanos")
								assert.False(t, isUnmeasured, "unmeasured event must never be priced")
								assert.NoError(t, rc.err)
							} else {
								assert.Nil(t, c.CostUSDNanos, "unpriced event must have nil nanos")
								assert.NotEmpty(t, c.UnpricedReason)
								if calls > 0 || tc.sum > 0 {
									// Simulate rollup + read: unpriced event with calls>0 or summable>0
									// must produce cost_unpriced_events=1 and CostUSDMicros=nil.
									summary := resolveUsageCostSummary(1, 0, 1, 1, tc.sum)
									assert.Nil(t, summary.CostUSDMicros)
									assert.True(t, calls > 0 || tc.sum > 0 || c.Malformed)
								}
							}
						}
					}
				}
			}
		}
	}
	assert.Equal(t, 4*3*5*3*2*3, checked)
}

func TestUsageIngest_CacheBucketsMatchOracle(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetHubID("hub-pricing-cache")
	setUsageLedgerExperimentForTest(t, srv, true)
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	srv.reconcileUsageLedger(ctx)

	// Pick a catalog model from embedded snapshots that has all three cache rates
	// (cache_read, cache_write_5m, cache_write_1h) populated.
	snaps, err := pricing.DefaultSnapshots()
	require.NoError(t, err)
	require.NotEmpty(t, snaps)
	latest := snaps[len(snaps)-1]
	var cacheModel string
	for _, row := range latest.Prices {
		if row.ServiceTier == pricing.ServiceTierDefault &&
			row.ContextTierThresholdTokens == 0 &&
			row.CacheReadPer1M != nil &&
			row.CacheWrite5mPer1M != nil &&
			row.CacheWrite1hPer1M != nil {
			cacheModel = row.ModelKey
			break
		}
	}
	require.NotEmpty(t, cacheModel, "expected a catalog model with cache_read, cache_write_5m, and cache_write_1h rates")

	oracle, err := pricing.NewDefaultResolver()
	require.NoError(t, err)

	owner := &store.User{ID: uuid.NewString(), Email: "cache-owner@example.com", DisplayName: "Owner", Role: "member", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	proj := &store.Project{ID: tid("cache-proj"), Name: "cache-proj", Slug: "cache-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	usagePricingBindProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	ag := &store.Agent{
		ID:            tid("cache-agent"),
		Slug:          "cache-agent",
		Name:          "cache-agent",
		ProjectID:     proj.ID,
		OwnerID:       owner.ID,
		CreatedBy:     owner.ID,
		AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", HarnessConfig: "claude"},
		Template:      "default",
		Phase:         string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	_, err = s.SetAgentRunID(ctx, ag.ID, "run-cache-1", nil)
	require.NoError(t, err)
	agentTok := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)

	now := time.Now().UTC().Truncate(time.Second)
	ev := usagePricingWireEvent("hub-pricing-cache", ag.ID, proj.ID, "run-cache-1", "ev-cache-1", cacheModel, 1, now, 1, 10_000, 2_000)
	ev.CacheRead = usagePricingPtrI64(8_000)
	ev.CacheWrite = usagePricingPtrI64(4_000)   // total cache write (3,000 5m + 1,000 1h)
	ev.CacheWrite1h = usagePricingPtrI64(1_000) // 1h subset of CacheWrite

	recPost := usagePricingAgentPOST(t, srv, ag.ID, agentTok, telemetrycontract.UsageIngestRequest{
		Events: []telemetrycontract.UsageEvent{ev}, RunID: "run-cache-1", ProducerEpoch: "ep-pricing", ProducerSeq: 1,
	})
	require.Equal(t, http.StatusOK, recPost.Code, recPost.Body.String())

	want := oracle.Price(pricing.UsageInput{
		Model:        cacheModel,
		ServiceTier:  pricing.ServiceTierDefault,
		EventTS:      now,
		Calls:        1,
		Input:        usagePricingPtrI64(10_000),
		Output:       usagePricingPtrI64(2_000),
		CacheRead:    usagePricingPtrI64(8_000),
		CacheWrite:   usagePricingPtrI64(4_000),
		CacheWrite1h: usagePricingPtrI64(1_000),
	})
	require.Equal(t, pricing.CostSourceCatalog, want.CostSource)
	wantNanos, ok := pricing.RatToNanos(want.TotalCostUSD)
	require.True(t, ok)
	wantMicros := pricing.NanosToMicros(wantNanos)

	rollups, err := s.ListUsageRollupsDailyByAgent(ctx, ag.ID, now, now)
	require.NoError(t, err)
	require.Len(t, rollups, 1)
	assert.Equal(t, wantNanos, rollups[0].CostUSDNanos, "persisted cache-bucket nanos must match oracle")

	recRead := usagePricingUserGET(t, srv, "/api/v1/agents/"+ag.ID+"/usage", owner)
	require.Equal(t, http.StatusOK, recRead.Code, recRead.Body.String())
	var agResp AgentUsageResponse
	require.NoError(t, json.Unmarshal(recRead.Body.Bytes(), &agResp))
	require.NotNil(t, agResp.UsageCostSummary)
	require.NotNil(t, agResp.CostUSDMicros)
	assert.Equal(t, wantMicros, *agResp.CostUSDMicros, "read API cache-bucket micros must match oracle")
}

func TestUsageIngest_UnmeasuredTokensUnderNoResolver(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	srv.SetHubID("hub-unmeas-nores")
	setUsageLedgerExperimentForTest(t, srv, true)
	setServerExperimentDefault(t, srv, experiments.TokenomicsPricing, true)
	srv.reconcileUsageLedger(ctx)

	untieredModel, _ := usagePricingPickModels(t)
	now := time.Now().UTC().Truncate(time.Second)

	owner := &store.User{ID: uuid.NewString(), Email: "nores-owner@example.com", DisplayName: "Owner", Role: "admin", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, owner))
	usagePricingBindSystemRole(t, s, owner.ID, store.SystemRoleHubAdmin)

	proj := &store.Project{ID: tid("nores-proj"), Name: "nores", Slug: "nores"}
	require.NoError(t, s.CreateProject(ctx, proj))
	usagePricingBindProjectRole(t, s, owner.ID, proj.ID, "project-owner")

	for _, tc := range []struct {
		name       string
		status     string
		resolveErr error
	}{
		{name: "not_reported_unavailable", status: telemetrycontract.TokenStatusNotReported, resolveErr: hubpricing.ErrPricingUnavailable},
		{name: "unverified_unavailable", status: telemetrycontract.TokenStatusUnverified, resolveErr: hubpricing.ErrPricingUnavailable},
		{name: "not_reported_config_invalid", status: telemetrycontract.TokenStatusNotReported, resolveErr: hubpricing.ErrConfigInvalid},
		{name: "unverified_config_invalid", status: telemetrycontract.TokenStatusUnverified, resolveErr: hubpricing.ErrConfigInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ag := &store.Agent{
				ID:            tid("nores-ag-" + tc.name),
				Slug:          "ag-" + tc.name,
				Name:          "ag-" + tc.name,
				ProjectID:     proj.ID,
				OwnerID:       owner.ID,
				CreatedBy:     owner.ID,
				AppliedConfig: &store.AgentAppliedConfig{Harness: "claude", HarnessConfig: "claude"},
				Template:      "default",
				Phase:         string(state.PhaseRunning),
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			runID := "run-" + tc.name
			_, err := s.SetAgentRunID(ctx, ag.ID, runID, nil)
			require.NoError(t, err)

			ev := &store.UsageEvent{
				HubID:         "hub-unmeas-nores",
				EventID:       "ev-" + tc.name,
				RunID:         runID,
				ProjectID:     proj.ID,
				AgentID:       ag.ID,
				BillingUserID: &owner.ID,
				Harness:       "claude",
				Model:         untieredModel,
				ModelSource:   telemetrycontract.ModelSourceEvent,
				UsageSource:   store.UsageSourceNative,
				Status:        telemetrycontract.StatusSuccess,
				Calls:         2,
				TokenStatus:   tc.status,
				EventTS:       now,
				ReceivedAt:    now,
				ProducerEpoch: "ep-1",
				ProducerSeq:   1,
			}
			prov := &countingResolverProvider{res: nil, rev: 0, err: tc.resolveErr}
			priceUsageBatch(ctx, prov, []*store.UsageEvent{ev})

			_, err = s.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
				AgentID: ag.ID,
				Events:  []*store.UsageEvent{ev},
			})
			require.NoError(t, err)

			// Agent read must report cost_unpriced_events == 1 and cost_usd_micros == null.
			recAg := usagePricingUserGET(t, srv, "/api/v1/agents/"+ag.ID+"/usage", owner)
			require.Equal(t, http.StatusOK, recAg.Code, recAg.Body.String())
			var agResp AgentUsageResponse
			require.NoError(t, json.Unmarshal(recAg.Body.Bytes(), &agResp))
			require.NotNil(t, agResp.UsageCostSummary)
			assert.Nil(t, agResp.CostUSDMicros, "must be null, never $0")
			assert.Equal(t, int64(1), agResp.CostUnpricedEvents)

			// Scoped read filtered to this agent must also report cost_unpriced_events == 1 and cost_usd_micros == null.
			recProj := usagePricingUserGET(t, srv, "/api/v1/projects/"+proj.ID+"/usage?agent_id="+ag.ID, owner)
			require.Equal(t, http.StatusOK, recProj.Code, recProj.Body.String())
			var projResp UsageSummaryResponse
			require.NoError(t, json.Unmarshal(recProj.Body.Bytes(), &projResp))
			require.NotNil(t, projResp.UsageCostSummary)
			assert.Nil(t, projResp.CostUSDMicros, "scoped read must be null, never $0")
			assert.Equal(t, int64(1), projResp.CostUnpricedEvents)
		})
	}
}
