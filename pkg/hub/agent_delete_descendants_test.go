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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type liveDescendantsErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			AgentID         string                  `json:"agentId"`
			Descendants     []liveDescendantSummary `json:"descendants"`
			DescendantCount int                     `json:"descendantCount"`
			Truncated       bool                    `json:"truncated"`
		} `json:"details"`
	} `json:"error"`
}

func seedLiveDescendantEdge(t *testing.T, s store.Store, delegatorType, delegatorID string, child *store.Agent, active bool) {
	t.Helper()
	edge := &store.DelegationEdge{
		DelegatorType: delegatorType,
		DelegatorID:   delegatorID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    child.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       child.ProjectID,
		Role:          string(AgentRoleFull),
		Active:        active,
	}
	if !active {
		now := time.Now().UTC()
		edge.At = &now
		edge.Cause = store.EdgeDeactivationReincarnateReplaced
	}
	require.NoError(t, s.CreateDelegationEdge(context.Background(), edge))
}

func newLiveDescendantTestAgent(t *testing.T, s store.Store, projectID, brokerID, ownerID, slug string, phase state.Phase) *store.Agent {
	t.Helper()
	ag := &store.Agent{
		ID:              tid("ld-" + slug + "-" + t.Name()),
		Slug:            slug,
		Name:            slug,
		ProjectID:       projectID,
		RuntimeBrokerID: brokerID,
		Phase:           string(phase),
		OwnerID:         ownerID,
		CreatedBy:       ownerID,
		Ancestry:        []string{ownerID},
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleFull),
		},
	}
	require.NoError(t, s.CreateAgent(context.Background(), ag))
	return ag
}

func setupLiveDescendantDeleteEnv(t *testing.T) (*Server, store.Store, *store.Project, *store.RuntimeBroker, string) {
	t.Helper()
	srv, s := testServer(t)
	disp := &deleteGuardDispatcher{}
	srv.SetDispatcher(disp)

	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID:       tid("ld-broker-" + t.Name()),
		Name:     "ld-broker",
		Slug:     "ld-broker-" + tidSlugSafe(t.Name()),
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://localhost:9800",
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:   tid("ld-proj-" + t.Name()),
		Name: "ld-proj",
		Slug: "ld-proj-" + tidSlugSafe(t.Name()),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))
	ownerID := tid("ld-owner-" + t.Name())
	createDCUser(t, s, ownerID, "owner-"+tidSlugSafe(t.Name())+"@example.com", project.ID, store.ProjectRoleOwner)
	return srv, s, project, broker, ownerID
}

func decodeLiveDescendantsError(t *testing.T, rec *httptest.ResponseRecorder) liveDescendantsErrorEnvelope {
	t.Helper()
	var env liveDescendantsErrorEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
	return env
}

func TestAgentDelete_RefusesWithSingleLiveChild(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	parent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "lead-alpha", state.PhaseRunning)
	child := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "worker-beta", state.PhaseRunning)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, parent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, child, true)

	// Agent-scoped DELETE without force -> 409 listing child.
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	env := decodeLiveDescendantsError(t, rec)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	assert.Equal(t, parent.ID, env.Error.Details.AgentID)
	assert.Equal(t, 1, env.Error.Details.DescendantCount)
	assert.False(t, env.Error.Details.Truncated)
	require.Len(t, env.Error.Details.Descendants, 1)
	assert.Equal(t, liveDescendantSummary{
		ID:    child.ID,
		Name:  child.Name,
		Slug:  child.Slug,
		Phase: string(state.PhaseRunning),
	}, env.Error.Details.Descendants[0])
	assert.Contains(t, env.Error.Message, "worker-beta")
	assert.Contains(t, env.Error.Message, "force=true")

	// Project-scoped DELETE without force -> same 409 refusal.
	rec2 := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/agents/"+parent.Slug, nil)
	require.Equal(t, http.StatusConflict, rec2.Code, rec2.Body.String())
	env2 := decodeLiveDescendantsError(t, rec2)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env2.Error.Code)
	require.Len(t, env2.Error.Details.Descendants, 1)
	assert.Equal(t, child.ID, env2.Error.Details.Descendants[0].ID)

	// Parent remains live in store.
	got, err := s.GetAgent(context.Background(), parent.ID)
	require.NoError(t, err)
	assert.True(t, got.DeletedAt.IsZero())
}

func TestAgentDelete_RefusesWithDeepChain(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	grandparent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "tier-1", state.PhaseRunning)
	parent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "tier-2", state.PhaseRunning)
	child := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "tier-3", state.PhaseStopped)
	grandchild := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "tier-4", state.PhaseRunning)

	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, grandparent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, grandparent.ID, parent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, child, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, child.ID, grandchild, true)

	// Deleting grandparent lists all 3 descendants in BFS order.
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+grandparent.ID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	env := decodeLiveDescendantsError(t, rec)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	assert.Equal(t, 3, env.Error.Details.DescendantCount)
	var slugs []string
	for _, d := range env.Error.Details.Descendants {
		slugs = append(slugs, d.Slug)
	}
	assert.Equal(t, []string{"tier-2", "tier-3", "tier-4"}, slugs)

	// Deleting middle parent lists tier-3 and tier-4.
	recMid := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID, nil)
	require.Equal(t, http.StatusConflict, recMid.Code, recMid.Body.String())
	envMid := decodeLiveDescendantsError(t, recMid)
	assert.Equal(t, 2, envMid.Error.Details.DescendantCount)
	var midSlugs []string
	for _, d := range envMid.Error.Details.Descendants {
		midSlugs = append(midSlugs, d.Slug)
	}
	assert.Equal(t, []string{"tier-3", "tier-4"}, midSlugs)

	// Deleting leaf grandchild (no descendants) succeeds without force.
	recLeaf := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+grandchild.ID, nil)
	require.Equal(t, http.StatusNoContent, recLeaf.Code, recLeaf.Body.String())
}

func TestAgentDelete_CycleAndDuplicateEdgesTerminateSafely(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	a := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "node-a", state.PhaseRunning)
	b := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "node-b", state.PhaseRunning)
	c := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "node-c", state.PhaseRunning)
	d := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "node-d", state.PhaseRunning)

	// Cycle: a -> b -> c -> a, plus sibling branch a -> d.
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, a.ID, b, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, a.ID, d, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, b.ID, c, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, c.ID, a, true)

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+a.ID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	env := decodeLiveDescendantsError(t, rec)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	assert.Equal(t, 3, env.Error.Details.DescendantCount)
	var slugs []string
	for _, desc := range env.Error.Details.Descendants {
		slugs = append(slugs, desc.Slug)
	}
	assert.Equal(t, []string{"node-b", "node-d", "node-c"}, slugs)
}

func TestAgentDelete_NoDescendantsOrInactiveAndSoftDeletedChildrenSucceed(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	// 1. Standalone agent with no descendants deletes cleanly without force.
	solo := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "solo-agent", state.PhaseStopped)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, solo, true)
	recSolo := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+solo.ID, nil)
	require.Equal(t, http.StatusNoContent, recSolo.Code, recSolo.Body.String())

	// 2. Parent whose child has only an inactive edge (e.g. reincarnated onto user)
	// and another soft-deleted child deletes cleanly without force.
	parent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "old-lead", state.PhaseStopped)
	reincarnatedChild := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "re-rooted", state.PhaseRunning)
	softDeletedChild := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "gone-child", state.PhaseStopped)

	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, parent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, reincarnatedChild, false)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, reincarnatedChild, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, softDeletedChild, true)
	markAgentSoftDeleted(t, s, softDeletedChild.ID)

	recParent := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID, nil)
	require.Equal(t, http.StatusNoContent, recParent.Code, recParent.Body.String())
}

func TestAgentDelete_ForceOverridesLiveDescendants(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	parent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "force-parent", state.PhaseRunning)
	child := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "force-child", state.PhaseRunning)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, parent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, child, true)

	// Without force -> 409.
	recRefused := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID, nil)
	require.Equal(t, http.StatusConflict, recRefused.Code, recRefused.Body.String())

	// With force=true -> 204 succeeds.
	recForced := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID+"?force=true", nil)
	require.Equal(t, http.StatusNoContent, recForced.Code, recForced.Body.String())

	// Parent is gone (hard-deleted by force), child still exists.
	_, err := s.GetAgent(context.Background(), parent.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	gotChild, err := s.GetAgent(context.Background(), child.ID)
	require.NoError(t, err)
	assert.True(t, gotChild.DeletedAt.IsZero())
}

func TestAgentDelete_AgentCredentialSameGuardAndForce(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)
	ctx := context.Background()

	callerAgent := &store.Agent{
		ID:              tid("ld-caller-" + t.Name()),
		Slug:            "caller-lead",
		Name:            "caller-lead",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		OwnerID:         ownerID,
		CreatedBy:       ownerID,
		Ancestry:        []string{ownerID},
		AppliedConfig:   &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)},
	}
	require.NoError(t, s.CreateAgent(ctx, callerAgent))
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, callerAgent, true)

	midAgent := &store.Agent{
		ID:              tid("ld-mid-" + t.Name()),
		Slug:            "mid-lead",
		Name:            "mid-lead",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		OwnerID:         ownerID,
		CreatedBy:       callerAgent.ID,
		Ancestry:        []string{ownerID, callerAgent.ID},
		AppliedConfig:   &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)},
	}
	require.NoError(t, s.CreateAgent(ctx, midAgent))
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, callerAgent.ID, midAgent, true)

	leafAgent := &store.Agent{
		ID:              tid("ld-leaf-" + t.Name()),
		Slug:            "leaf-worker",
		Name:            "leaf-worker",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
		OwnerID:         ownerID,
		CreatedBy:       midAgent.ID,
		Ancestry:        []string{ownerID, callerAgent.ID, midAgent.ID},
		AppliedConfig:   &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)},
	}
	require.NoError(t, s.CreateAgent(ctx, leafAgent))
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, midAgent.ID, leafAgent, true)

	token, err := srv.GenerateAgentToken(
		callerAgent.ID, project.ID, []string{ownerID}, AgentRoleFull, ScopesForRole(AgentRoleFull),
	)
	require.NoError(t, err)

	doAgentDelete := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		req.Header.Set("X-Scion-Agent-Token", token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Agent credential deleting midAgent without force -> 409 listing leaf-worker.
	rec := doAgentDelete("/api/v1/projects/" + project.ID + "/agents/" + midAgent.Slug)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	env := decodeLiveDescendantsError(t, rec)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	require.Len(t, env.Error.Details.Descendants, 1)
	assert.Equal(t, leafAgent.ID, env.Error.Details.Descendants[0].ID)

	// Agent credential deleting midAgent with force=true -> 204 succeeds.
	recForce := doAgentDelete("/api/v1/projects/" + project.ID + "/agents/" + midAgent.Slug + "?force=true")
	require.Equal(t, http.StatusNoContent, recForce.Code, recForce.Body.String())
}

func TestAgentDelete_BulkCleanupSequenceAppliesGuardPerAgent(t *testing.T) {
	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	stoppedLead := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "stopped-lead", state.PhaseStopped)
	runningChild := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "running-child", state.PhaseRunning)
	stoppedLeaf := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "stopped-leaf", state.PhaseStopped)

	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, stoppedLead, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, stoppedLead.ID, runningChild, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, stoppedLeaf, true)

	// Simulating a bulk / --stopped cleanup loop without force:
	// stopped-lead is refused (409 listing running-child), while stopped-leaf succeeds (204).
	recLead := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/agents/"+stoppedLead.Slug, nil)
	require.Equal(t, http.StatusConflict, recLead.Code, recLead.Body.String())
	env := decodeLiveDescendantsError(t, recLead)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	require.Len(t, env.Error.Details.Descendants, 1)
	assert.Equal(t, runningChild.ID, env.Error.Details.Descendants[0].ID)

	recLeaf := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/agents/"+stoppedLeaf.Slug, nil)
	require.Equal(t, http.StatusNoContent, recLeaf.Code, recLeaf.Body.String())

	// Once the child is deleted, stopped-lead can be deleted without force.
	recChild := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/agents/"+runningChild.Slug, nil)
	require.Equal(t, http.StatusNoContent, recChild.Code, recChild.Body.String())

	recLeadAfter := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"/agents/"+stoppedLead.Slug, nil)
	require.Equal(t, http.StatusNoContent, recLeadAfter.Code, recLeadAfter.Body.String())
}

func TestAgentDelete_VisitedNodeCapTruncatesAndRefuses(t *testing.T) {
	origCap := maxLiveDescendantVisitedNodes
	maxLiveDescendantVisitedNodes = 3
	t.Cleanup(func() { maxLiveDescendantVisitedNodes = origCap })

	srv, s, project, broker, ownerID := setupLiveDescendantDeleteEnv(t)

	parent := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "cap-parent", state.PhaseRunning)
	c1 := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "cap-child-1", state.PhaseRunning)
	c2 := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "cap-child-2", state.PhaseRunning)
	c3 := newLiveDescendantTestAgent(t, s, project.ID, broker.ID, ownerID, "cap-child-3", state.PhaseRunning)

	seedLiveDescendantEdge(t, s, store.DelegationPrincipalUser, ownerID, parent, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, c1, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, c2, true)
	seedLiveDescendantEdge(t, s, store.DelegationPrincipalAgent, parent.ID, c3, true)

	// visited starts with parent (1) + 2 children = 3; hitting c3 triggers the cap.
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+parent.ID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	env := decodeLiveDescendantsError(t, rec)
	assert.Equal(t, ErrCodeAgentHasLiveDescendants, env.Error.Code)
	assert.True(t, env.Error.Details.Truncated)
	assert.Len(t, env.Error.Details.Descendants, 2)
}
