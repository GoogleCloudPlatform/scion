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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createReadinessHealthProject(t *testing.T, s store.Store, slug string) *store.Project {
	t.Helper()
	p := &store.Project{ID: tid("hs-ready-proj-" + slug), Name: slug, Slug: slug}
	require.NoError(t, s.CreateProject(context.Background(), p))
	return p
}

func createReadinessHealthAgent(t *testing.T, s store.Store, projectID, slug, phase, runID string) *store.Agent {
	t.Helper()
	ag := &store.Agent{
		ID:        tid("hs-ready-agent-" + slug),
		Slug:      slug,
		Name:      slug,
		ProjectID: projectID,
		Phase:     phase,
		RunID:     runID,
	}
	require.NoError(t, s.CreateAgent(context.Background(), ag))
	if runID != "" {
		_, err := s.SetAgentRunID(context.Background(), ag.ID, runID, nil)
		require.NoError(t, err)
	}
	return ag
}

func recordReadinessFailures(t *testing.T, s store.Store, agentID, runID, reason, detail string, count int, start time.Time) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < count; i++ {
		_, err := s.RecordNotReady(ctx, agentID, runID, reason, detail, start.Add(time.Duration(i)*30*time.Second))
		require.NoError(t, err)
	}
}

func readinessAgentIDs(sec *HealthSummaryReadinessStreaks) []string {
	ids := []string{}
	for _, it := range sec.Items {
		ids = append(ids, it.AgentID)
	}
	return ids
}

func TestHandleHealthSummary_ReadinessStreaksThresholdResetAndLifecycle(t *testing.T) {
	srv, s := testServer(t)
	tickHubInstance(t, srv)
	ctx := context.Background()
	proj := createReadinessHealthProject(t, s, "ops")
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	// Below threshold (2 < 3): must not be surfaced.
	agBelow := createReadinessHealthAgent(t, s, proj.ID, "below-thresh", string(state.PhaseRunning), "run-below")
	recordReadinessFailures(t, s, agBelow.ID, "run-below", tmuxdeliver.ReadyReasonPaneUnmatched, "secret-pane-below", HealthReadinessStreakThreshold-1, base)

	// At threshold (3 == 3): must be surfaced.
	agAt := createReadinessHealthAgent(t, s, proj.ID, "at-thresh", string(state.PhaseRunning), "run-at")
	recordReadinessFailures(t, s, agAt.ID, "run-at", tmuxdeliver.ReadyReasonPaneUnmatched, "secret-pane-token-XYZ", HealthReadinessStreakThreshold, base.Add(time.Minute))

	// Stale RunID (agent restarted to run-new without a new not_ready): must be dropped.
	agRestarted := createReadinessHealthAgent(t, s, proj.ID, "restarted-agent", string(state.PhaseRunning), "run-new")
	recordReadinessFailures(t, s, agRestarted.ID, "run-old", tmuxdeliver.ReadyReasonNoSession, "old-detail", 5, base.Add(2*time.Minute))

	// Stopped agent: must be dropped.
	agStopped := createReadinessHealthAgent(t, s, proj.ID, "stopped-agent", string(state.PhaseStopped), "run-stop")
	recordReadinessFailures(t, s, agStopped.ID, "run-stop", tmuxdeliver.ReadyReasonNoSession, "stop-detail", 5, base.Add(3*time.Minute))

	// Deleted agent: must be dropped (both cascade-deleted and orphan streak row).
	agDeleted := createReadinessHealthAgent(t, s, proj.ID, "deleted-agent", string(state.PhaseRunning), "run-del")
	recordReadinessFailures(t, s, agDeleted.ID, "run-del", tmuxdeliver.ReadyReasonNoSession, "del-detail", 5, base.Add(4*time.Minute))
	require.NoError(t, s.DeleteAgent(ctx, agDeleted.ID))
	// Also test an orphan streak row whose agent ID does not exist at all.
	recordReadinessFailures(t, s, tid("orphan-agent"), "run-orphan", tmuxdeliver.ReadyReasonNoSession, "orphan-detail", 5, base.Add(5*time.Minute))

	rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	body := rr.Body.String()
	var resp HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	require.NotNil(t, resp.ReadinessStreaks)
	assert.Equal(t, HealthReadinessStreakThreshold, resp.ReadinessStreaks.Threshold)
	assert.Equal(t, 1, resp.ReadinessStreaks.Total)
	assert.False(t, resp.ReadinessStreaks.Truncated)
	require.Len(t, resp.ReadinessStreaks.Items, 1)

	it := resp.ReadinessStreaks.Items[0]
	assert.Equal(t, agAt.ID, it.AgentID)
	assert.Equal(t, "at-thresh", it.AgentName)
	assert.Equal(t, "ops", it.ProjectSlug)
	assert.Equal(t, HealthReadinessStreakThreshold, it.Consecutive)
	assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, it.LastReason)
	assert.Equal(t, readyReasonHints[tmuxdeliver.ReadyReasonPaneUnmatched], it.LastReasonHint)
	assert.Contains(t, it.Remedy, "scion look at-thresh")
	require.NotNil(t, it.FirstFailureAt)
	require.NotNil(t, it.LastFailureAt)

	// Untrusted pane detail must never appear anywhere in the HTTP response.
	assert.NotContains(t, body, "secret-pane-token-XYZ")
	assert.NotContains(t, body, "below-thresh")
	assert.NotContains(t, body, "restarted-agent")
	assert.NotContains(t, body, "stopped-agent")
	assert.NotContains(t, body, "deleted-agent")

	// Attention item must be present with agent, streak length, reason, and remedy.
	var found *HealthAttentionItem
	for i := range resp.Attention {
		if resp.Attention[i].Kind == HealthAttentionAgentReadiness {
			found = &resp.Attention[i]
			break
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, HealthAttentionWarning, found.Severity)
	assert.Equal(t, HealthAttentionSubject{Type: HealthSubjectAgent, ID: agAt.ID, Name: "at-thresh", ProjectID: proj.ID}, found.Subject)
	assert.Contains(t, found.Message, "ops / at-thresh")
	assert.Contains(t, found.Message, "3 consecutive not_ready delivery failures")
	assert.Contains(t, found.Message, "pane_unmatched")
	assert.Contains(t, found.Message, "scion look at-thresh")

	// Resetting the streak clears both the summary row and the attention item.
	require.NoError(t, s.ResetReadinessStreak(ctx, agAt.ID))
	rr2 := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr2.Code, rr2.Body.String())
	var resp2 HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &resp2))
	require.NotNil(t, resp2.ReadinessStreaks)
	assert.Equal(t, 0, resp2.ReadinessStreaks.Total)
	assert.Empty(t, resp2.ReadinessStreaks.Items)
	for _, a := range resp2.Attention {
		assert.NotEqual(t, HealthAttentionAgentReadiness, a.Kind)
	}
}

// Readiness streaks follow the exact agent-list read rule: a caller with
// hub.health.read alone sees none, a project member sees only agents in their
// project, and a hub admin sees all projects. Overall status is unchanged.
func TestHandleHealthSummary_ReadinessStreaksFollowAgentListAuthorization(t *testing.T) {
	srv, s := testServer(t)
	tickHubInstance(t, srv)
	alpha := createReadinessHealthProject(t, s, "ready-acc-alpha")
	beta := createReadinessHealthProject(t, s, "ready-acc-beta")
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	inAlpha := createReadinessHealthAgent(t, s, alpha.ID, "alpha-stuck", string(state.PhaseRunning), "run-a")
	inBeta := createReadinessHealthAgent(t, s, beta.ID, "beta-stuck", string(state.PhaseRunning), "run-b")
	recordReadinessFailures(t, s, inAlpha.ID, "run-a", "composer_extra_lines", "alpha-pane-secret", 4, base)
	recordReadinessFailures(t, s, inBeta.ID, "run-b", "feedback_survey_prompt", "beta-pane-secret", 5, base.Add(time.Minute))

	healthOnly := healthSummaryRoleUser(t, s, "hs-ready-health-only", []string{"hub.health.read"})
	alphaMember := healthSummaryRoleUser(t, s, "hs-ready-alpha-member", []string{"hub.health.read"})
	grantUserProjectAccess(t, s, alphaMember.ID, alpha.ID)

	t.Run("health.read only: sees none, no cross-project disclosure", func(t *testing.T) {
		resp, body := healthSummaryAsUser(t, srv, healthOnly)
		require.NotNil(t, resp.ReadinessStreaks)
		assert.Equal(t, 0, resp.ReadinessStreaks.Total)
		assert.Empty(t, resp.ReadinessStreaks.Items)
		assert.NotContains(t, body, inAlpha.ID)
		assert.NotContains(t, body, "alpha-stuck")
		assert.NotContains(t, body, inBeta.ID)
		assert.NotContains(t, body, "beta-stuck")
		assert.NotContains(t, body, "alpha-pane-secret")
		assert.NotContains(t, body, "beta-pane-secret")
		assert.Equal(t, HealthStatusHealthy, resp.Status)
	})

	t.Run("member of alpha: sees alpha only, no beta disclosure", func(t *testing.T) {
		resp, body := healthSummaryAsUser(t, srv, alphaMember)
		require.NotNil(t, resp.ReadinessStreaks)
		assert.Equal(t, 1, resp.ReadinessStreaks.Total)
		assert.Equal(t, []string{inAlpha.ID}, readinessAgentIDs(resp.ReadinessStreaks))
		assert.NotContains(t, body, inBeta.ID)
		assert.NotContains(t, body, "beta-stuck")
		assert.NotContains(t, body, "feedback_survey_prompt")
		assert.NotContains(t, body, "beta-pane-secret")
		assert.Equal(t, HealthStatusHealthy, resp.Status)
	})

	t.Run("hub admin: sees both", func(t *testing.T) {
		rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		require.NotNil(t, resp.ReadinessStreaks)
		assert.Equal(t, 2, resp.ReadinessStreaks.Total)
		assert.ElementsMatch(t, []string{inAlpha.ID, inBeta.ID}, readinessAgentIDs(resp.ReadinessStreaks))
	})

	t.Run("scoped UAT: hub_health:read alone sees none; with agent:list sees visible agents", func(t *testing.T) {
		tokenHealthOnly := mintHubConfigToken(t, srv, alphaMember.ID, hubBoundary(), "hub_health:read")
		rec := doRequestWithToken(t, srv, tokenHealthOnly, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var respOnly HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &respOnly))
		require.NotNil(t, respOnly.ReadinessStreaks)
		assert.Equal(t, 0, respOnly.ReadinessStreaks.Total)
		assert.Empty(t, respOnly.ReadinessStreaks.Items)
		assert.NotContains(t, rec.Body.String(), inAlpha.ID)
		assert.NotContains(t, rec.Body.String(), inBeta.ID)

		tokenWithList := mintHubConfigToken(t, srv, alphaMember.ID, hubBoundary(), "hub_health:read", "agent:list")
		rec2 := doRequestWithToken(t, srv, tokenWithList, http.MethodGet, "/api/v1/admin/health/summary", nil)
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
		var respList HealthSummaryResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &respList))
		require.NotNil(t, respList.ReadinessStreaks)
		assert.Equal(t, 1, respList.ReadinessStreaks.Total)
		assert.Equal(t, []string{inAlpha.ID}, readinessAgentIDs(respList.ReadinessStreaks))
		assert.NotContains(t, rec2.Body.String(), inBeta.ID)
	})
}

// Raw/arbitrary stored LastReason values (e.g. paths, secrets, newlines, ANSI
// escapes) are stripped on read by sanitizeReadyDiag, and LastDetail is never exposed.
func TestHandleHealthSummary_ReadinessStreaksSanitizesReason(t *testing.T) {
	srv, s := testServer(t)
	tickHubInstance(t, srv)
	proj := createReadinessHealthProject(t, s, "san-proj")
	agPath := createReadinessHealthAgent(t, s, proj.ID, "san-agent", string(state.PhaseRunning), "run-san")
	agANSI := createReadinessHealthAgent(t, s, proj.ID, "san-ansi-agent", string(state.PhaseRunning), "run-ansi")
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	// Simulate unsanitized reasons directly in the store (path + secret + newline, and ANSI CSI).
	recordReadinessFailures(t, s, agPath.ID, "run-san", "/etc/secret/token=sk-12345\ninjected", "raw-pane-secret-999", 3, base)
	recordReadinessFailures(t, s, agANSI.ID, "run-ansi", "\x1b[31mpane_unmatched\x1b[0m\u009b31m", "raw-ansi-pane-secret", 3, base.Add(time.Minute))

	rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	body := rr.Body.String()
	var resp HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	require.NotNil(t, resp.ReadinessStreaks)
	require.Len(t, resp.ReadinessStreaks.Items, 2)
	for _, it := range resp.ReadinessStreaks.Items {
		assert.Empty(t, it.LastReason)
		assert.Empty(t, it.LastReasonHint)
	}
	assert.NotContains(t, body, "/etc/secret")
	assert.NotContains(t, body, "sk-12345")
	assert.NotContains(t, body, "raw-pane-secret-999")
	assert.NotContains(t, body, "raw-ansi-pane-secret")
	assert.NotContains(t, body, "\x1b")
	assert.NotContains(t, body, "\\u001b")
	assert.NotContains(t, body, "\u009b")
}

// A failed readiness streak store read fails soft: HTTP 200, null section,
// one warning attention item, and no raw store error leaked.
func TestHandleHealthSummary_ReadinessStreaksNotReportedOnStoreError(t *testing.T) {
	srv, _, _, sw := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnListReadinessStreaks: func(context.Context, int, int) ([]store.ReadinessStreak, error) {
				return nil, errors.New("readiness streak query failed: dial tcp 10.0.0.9:5432")
			},
		}
	})
	tickHubInstance(t, srv)
	sw.Arm()

	rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &raw))
	assert.Equal(t, "null", string(raw["readiness_streaks"]))

	var resp HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Contains(t, resp.Attention, HealthAttentionItem{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentReadiness,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "Agent readiness streak data not available",
	})
	assert.NotContains(t, rr.Body.String(), "10.0.0.9")
}

// Scan limit, item cap, and batched GetAgentsByIDs (no N+1).
func TestHandleHealthSummary_ReadinessStreaksBoundedScanAndBatchedLookup(t *testing.T) {
	var getByIDsCalls atomic.Int32
	srv, s, _, sw := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnGetAgentsByIDs: func(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
				getByIDsCalls.Add(1)
				return inner.GetAgentsByIDs(ctx, ids)
			},
		}
	})
	tickHubInstance(t, srv)
	sw.Arm()
	proj := createReadinessHealthProject(t, s, "bound-proj")
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	for _, name := range []string{"ag-1", "ag-2", "ag-3", "ag-4"} {
		ag := createReadinessHealthAgent(t, s, proj.ID, name, string(state.PhaseRunning), "run-"+name)
		recordReadinessFailures(t, s, ag.ID, "run-"+name, tmuxdeliver.ReadyReasonPaneUnmatched, "", 3, base)
	}

	prevScan, prevLimit, prevBatch := healthSummaryReadinessScanLimit, healthSummaryReadinessLimit, healthSummaryReadinessAgentBatchSize
	healthSummaryReadinessScanLimit = 3
	healthSummaryReadinessLimit = 2
	healthSummaryReadinessAgentBatchSize = 200
	t.Cleanup(func() {
		healthSummaryReadinessScanLimit = prevScan
		healthSummaryReadinessLimit = prevLimit
		healthSummaryReadinessAgentBatchSize = prevBatch
	})

	getByIDsCalls.Store(0)
	rr := doRequest(t, srv, http.MethodGet, "/api/v1/admin/health/summary", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp HealthSummaryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	require.NotNil(t, resp.ReadinessStreaks)
	assert.True(t, resp.ReadinessStreaks.ScanLimited)
	assert.True(t, resp.ReadinessStreaks.Truncated)
	assert.Equal(t, 3, resp.ReadinessStreaks.Total)
	assert.Len(t, resp.ReadinessStreaks.Items, 2)
	assert.Equal(t, int32(1), getByIDsCalls.Load(), "must batch agent lookup into a single GetAgentsByIDs call, not N+1")
	assert.Contains(t, resp.Attention, HealthAttentionItem{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentReadiness,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "At least 1 more agent has repeated not_ready delivery failures",
	})
}

type stubAgentTypeIdentity struct {
	id string
}

func (s stubAgentTypeIdentity) ID() string   { return s.id }
func (s stubAgentTypeIdentity) Type() string { return "agent" }

// healthSummaryReadinessStreaks must fail closed without reading streaks when
// the caller has no identity or is any kind of agent caller (including an
// AgentIdentity holding ScopeProjectRead).
func TestHealthSummaryReadinessStreaks_FailsClosedForNilAndAgentCallers(t *testing.T) {
	var listCalls atomic.Int32
	srv, s, _, sw := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnListReadinessStreaks: func(ctx context.Context, minConsecutive, limit int) ([]store.ReadinessStreak, error) {
				listCalls.Add(1)
				return inner.ListReadinessStreaks(ctx, minConsecutive, limit)
			},
		}
	})
	sw.Arm()

	proj := createReadinessHealthProject(t, s, "fail-closed-proj")
	ag := createReadinessHealthAgent(t, s, proj.ID, "stuck-agent", string(state.PhaseRunning), "run-fc")
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	recordReadinessFailures(t, s, ag.ID, "run-fc", tmuxdeliver.ReadyReasonPaneUnmatched, "pane-detail", 4, base)

	cases := []struct {
		name string
		ctx  context.Context
	}{
		{
			name: "nil identity",
			ctx:  context.Background(),
		},
		{
			name: "agent identity with ScopeProjectRead",
			ctx: contextWithIdentity(context.Background(), &agentIdentityWrapper{&AgentTokenClaims{
				Claims:    jwt.Claims{Subject: ag.ID},
				ProjectID: proj.ID,
				Scopes:    []AgentTokenScope{ScopeProjectRead},
			}}),
		},
		{
			name: "agent identity without ScopeProjectRead",
			ctx: contextWithIdentity(context.Background(), &agentIdentityWrapper{&AgentTokenClaims{
				Claims:    jwt.Claims{Subject: ag.ID},
				ProjectID: proj.ID,
			}}),
		},
		{
			name: "agent-type identity without AgentIdentity",
			ctx:  contextWithIdentity(context.Background(), stubAgentTypeIdentity{id: ag.ID}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listCalls.Store(0)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/health/summary", nil).WithContext(tc.ctx)
			sec, err := srv.healthSummaryReadinessStreaks(req)
			require.NoError(t, err)
			require.NotNil(t, sec)
			assert.Equal(t, 0, sec.Total)
			assert.Empty(t, sec.Items)
			assert.Equal(t, int32(0), listCalls.Load(), "must fail closed before querying readiness streaks")
		})
	}
}
