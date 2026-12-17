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

package brokerconvert

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/capacityplan"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const testBrokerID = "b-legacy"

// fakeHub answers the GET endpoints the plan reads. Any other method is
// recorded and answered 405; every test asserts none was sent.
type fakeHub struct {
	*httptest.Server
	t *testing.T

	mu       sync.Mutex
	nonGET   []string
	requests []string

	// Per-test answers; a status overrides the body for its route.
	row            map[string]any
	rowStatus      int
	settings       map[string]any
	settingsStatus int
	agentPages     [][]map[string]any
	agentsStatus   int
	// agentsHangup closes the connection on the agent list request, a
	// transport failure with no HTTP status.
	agentsHangup    bool
	projects        []map[string]any
	projectRows     map[string]map[string]any
	projectSettings map[string]map[string]any
	projectStatus   map[string]int
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{
		t: t,
		row: map[string]any{
			"id":   testBrokerID,
			"name": "build-host",
			"profiles": []map[string]any{
				{"name": "build", "type": "docker"},
				{"name": "k8s", "type": "kubernetes"},
				{"name": "gpu", "type": "kubernetes"},
			},
		},
		settings: map[string]any{
			"brokerId": testBrokerID,
			"settings": map[string]any{"maxAgents": 10},
			"effective": map[string]any{"maxAgents": map[string]any{
				"value": 10, "source": "broker", "count": 2,
				"inherited": map[string]any{"value": 25, "source": "default"},
			}},
		},
		agentPages: [][]map[string]any{
			{
				{"id": "a-1", "name": "alpha", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "local"}},
				{"id": "a-2", "name": "beta", "projectId": "p-1", "project": "web", "phase": "stopped", "appliedConfig": map[string]any{"profile": "k8s"}},
			},
			{
				{"id": "a-3", "name": "gamma", "projectId": "p-2", "project": "api", "phase": "running", "appliedConfig": map[string]any{"profile": "legacy-podman"}},
				{"id": "a-4", "name": "delta", "projectId": "p-2", "project": "api", "phase": "created"},
			},
		},
		projects: []map[string]any{
			{"projectId": "p-1", "projectName": "web"},
			{"projectId": "p-2", "projectName": "api"},
		},
		projectSettings: map[string]map[string]any{
			"p-1": {"activeProfile": "k8s", "defaultGCPIdentityServiceAccountIDByProfile": map[string]string{"local": "sa-secret-id-1", "legacy-podman": "sa-secret-id-2"}},
			"p-2": {"defaultGCPIdentityServiceAccountIDByProfile": nil},
		},
		projectStatus: map[string]int{},
	}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests = append(h.requests, r.Method+" "+r.URL.Path)
	if r.Method != http.MethodGet {
		h.nonGET = append(h.nonGET, r.Method+" "+r.URL.Path)
		h.mu.Unlock()
		h.t.Errorf("the plan sent a non-GET request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	h.mu.Unlock()

	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":"x","message":"refused"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	base := "/api/v1/runtime-brokers/" + testBrokerID
	switch {
	case r.URL.Path == base:
		reply(h.rowStatus, h.row)
	case r.URL.Path == base+"/settings":
		reply(h.settingsStatus, h.settings)
	case r.URL.Path == base+"/projects":
		reply(0, map[string]any{"projects": h.projects})
	case r.URL.Path == "/api/v1/agents" && h.agentsHangup:
		hj, ok := w.(http.Hijacker)
		if !ok {
			h.t.Errorf("the fake Hub cannot hijack the connection")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			h.t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	case r.URL.Path == "/api/v1/agents":
		if got := r.URL.Query().Get("runtimeBrokerId"); got != testBrokerID {
			h.t.Errorf("agent list filter: got %q", got)
		}
		page := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			page = int(c[len(c)-1] - '0')
		}
		body := map[string]any{"agents": h.agentPages[page]}
		if page+1 < len(h.agentPages) {
			body["nextCursor"] = "page" + string(rune('0'+page+1))
		}
		reply(h.agentsStatus, body)
	case strings.HasPrefix(r.URL.Path, "/api/v1/projects/") && strings.HasSuffix(r.URL.Path, "/settings"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"), "/settings")
		reply(h.projectStatus[id], h.projectSettings[id])
	case strings.HasPrefix(r.URL.Path, "/api/v1/projects/") && !strings.Contains(strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"), "/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
		if row, ok := h.projectRows[id]; ok {
			reply(h.projectStatus[id], row)
		} else {
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHub) client(t *testing.T) hubclient.Client {
	t.Helper()
	c, err := hubclient.New(h.URL)
	require.NoError(t, err)
	return c
}

func (h *fakeHub) assertGETOnly(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Empty(t, h.nonGET, "the plan must send GET requests only")
	assert.NotEmpty(t, h.requests)
}

func hubPlan(t *testing.T, h *fakeHub) (*Plan, error) {
	t.Helper()
	p, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
	require.NoError(t, err)
	err = CollectHub(context.Background(), h.client(t), testBrokerID, p)
	h.assertGETOnly(t)
	return p, err
}

func TestCollectHub_GoldenSections(t *testing.T) {
	h := newFakeHub(t)
	p, err := hubPlan(t, h)
	require.NoError(t, err)
	human, js := render(t, p)
	golden(t, "four_profiles.hub.txt", human)
	golden(t, "four_profiles.hub.json", js)

	assert.Equal(t, testBrokerID, p.LegacyBrokerID)
	require.NotNil(t, p.LegacyBroker)
	assert.Equal(t, []string{"build", "k8s", "legacy-podman", "local"}, p.LegacyBroker.LocalOnly)
	assert.Empty(t, p.LegacyBroker.HubOnly)

	// Paged to the end; the stopped agent is counted and listed under Skipped.
	require.NotNil(t, p.Agents)
	var ids []string
	for _, a := range p.Agents.Items {
		ids = append(ids, a.ID)
	}
	assert.ElementsMatch(t, []string{"a-1", "a-3", "a-4"}, ids)
	assert.Equal(t, 1, p.Agents.TerminalCount)
	require.Len(t, p.Agents.Skipped, 1)
	assert.Equal(t, "a-2", p.Agents.Skipped[0].ID)
	assert.Equal(t, "beta", p.Agents.Skipped[0].Name)
	assert.Equal(t, "web", p.Agents.Skipped[0].Project)
	assert.Equal(t, "stopped", p.Agents.Skipped[0].Phase)
	assert.Equal(t, 1, p.Summary.SkippedAgents)
	for _, a := range p.Agents.Items {
		switch a.ID {
		case "a-1":
			assert.Equal(t, MappingMapped, a.Mapping)
		case "a-3":
			assert.Equal(t, MappingNoMapping, a.Mapping)
		case "a-4":
			assert.Equal(t, MappingProfileUnknown, a.Mapping)
		}
	}
	assert.Contains(t, string(human), AgentsConversionNote)
	assert.NotContains(t, string(human), "Agents cannot be moved onto a flat Runtime Broker today")

	// Projects: hub no longer serves legacy activeProfile or per-profile SAs.
	require.NotNil(t, p.Projects)
	require.Len(t, p.Projects.Items, 2)
	web := p.Projects.Items[1]
	assert.Equal(t, "web", web.Name)
	assert.Nil(t, web.ActiveProfile)
	assert.Empty(t, web.ServiceAccountProfiles)
	assert.NotContains(t, string(js), "sa-secret-id")
	assert.NotContains(t, string(human), "sa-secret-id")
}

func TestCollectHub_MaxAgentsSplit(t *testing.T) {
	h := newFakeHub(t)
	p, err := hubPlan(t, h)
	require.NoError(t, err)
	c := p.Capacity
	assert.Equal(t, CapacityPlanned, c.Status)
	assert.Equal(t, capacityplan.OutcomePreserveBySplit, c.Outcome)
	require.Len(t, c.Allocations, 3)
	var got []int64
	for _, a := range c.Allocations {
		got = append(got, a.MaxAgents)
	}
	assert.Equal(t, []int64{4, 3, 3}, got, "10 over 3 instances, the remainder to the first key")
	assert.Contains(t, c.Flags, FlagEnforcementNotVisible)
	for _, r := range append(c.Reasons, c.Flags...) {
		assert.False(t, strings.HasPrefix(r, capacityplan.ReasonNotEnforced), "the planner's not_enforced flag is replaced: %s", r)
	}
	// Blocking podman finding: exit 3, but no decision is required.
	assert.False(t, p.Summary.DecisionRequired)
	assert.Equal(t, ExitBlocked, p.ExitCode())
}

func TestCollectHub_UnsetOverrideNeedsDecision(t *testing.T) {
	h := newFakeHub(t)
	h.settings["settings"] = map[string]any{}
	p, err := BuildLocal(func() Input {
		in := loadInput(t, "four_profiles.yaml")
		in.Profiles = []string{"build", "local", "k8s"}
		return in
	}())
	require.NoError(t, err)
	require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, p))
	h.assertGETOnly(t)

	assert.Equal(t, capacityplan.OutcomeOperatorDecisionRequired, p.Capacity.Outcome)
	require.NotEmpty(t, p.Capacity.Reasons)
	assert.Contains(t, p.Capacity.Reasons[0], "inherits 25")
	assert.Equal(t, 0, p.Summary.BlockingFindings)
	assert.True(t, p.Summary.DecisionRequired)
	assert.Equal(t, ResultDecisionsRequired, p.Summary.Result)
	assert.Equal(t, ExitBlocked, p.ExitCode())
}

func TestCollectHub_AgentList403IsPartialNotError(t *testing.T) {
	h := newFakeHub(t)
	h.agentsStatus = http.StatusForbidden
	p, err := hubPlan(t, h)
	require.NoError(t, err)
	require.NotNil(t, p.Agents)
	assert.Contains(t, p.Agents.Note, "not visible to you")
	assert.Empty(t, p.Agents.Items)
	assert.Equal(t, ExitBlocked, p.ExitCode(), "exit by findings, not 1")
}

func TestCollectHub_SettingsForbiddenLeavesCapacityUnavailable(t *testing.T) {
	h := newFakeHub(t)
	h.settingsStatus = http.StatusForbidden
	p, err := hubPlan(t, h)
	require.NoError(t, err)
	assert.Equal(t, CapacityUnavailable, p.Capacity.Status)
	assert.Contains(t, p.Capacity.Note, "not visible to you")
}

func TestCollectHub_ServerErrorOnSecondaryCallExits1(t *testing.T) {
	h := newFakeHub(t)
	h.projectStatus["p-2"] = http.StatusInternalServerError
	p, err := hubPlan(t, h)
	require.NoError(t, err, "the plan is still produced")
	require.NotNil(t, p.Projects)
	assert.Equal(t, ExitError, p.ExitCode())
	var note string
	for _, e := range p.Projects.Items {
		if e.ID == "p-2" {
			note = e.Note
		}
	}
	assert.Equal(t, "could not be read from the Hub (HTTP 500): this project's settings", note)
	assertNoHubAddress(t, h, p)
}

func TestCollectHub_AgentList5xxNoteAndExit1(t *testing.T) {
	h := newFakeHub(t)
	h.agentsStatus = http.StatusInternalServerError
	p, err := hubPlan(t, h)
	require.NoError(t, err, "the plan is still produced")
	require.NotNil(t, p.Agents)
	assert.Equal(t, "could not be read from the Hub (HTTP 500): the agent list", p.Agents.Note)
	assert.Empty(t, p.Agents.Items)
	assert.Equal(t, ExitError, p.ExitCode())
	assertNoHubAddress(t, h, p)
}

// A transport failure (no HTTP status) on a secondary read gets the fixed
// "(request failed)" note; the transport error, which names the Hub's
// address, is never used.
func TestCollectHub_TransportFailureNoteIsFixedText(t *testing.T) {
	h := newFakeHub(t)
	h.agentsHangup = true
	p, err := hubPlan(t, h)
	require.NoError(t, err, "the plan is still produced")
	require.NotNil(t, p.Agents)
	assert.Equal(t, "could not be read from the Hub (request failed): the agent list", p.Agents.Note)
	assert.Equal(t, ExitError, p.ExitCode())
	assertNoHubAddress(t, h, p)
}

func TestCollectHub_VisibilityNotesAreFixedText(t *testing.T) {
	h := newFakeHub(t)
	h.agentsStatus = http.StatusForbidden
	h.settingsStatus = http.StatusForbidden
	p, err := hubPlan(t, h)
	require.NoError(t, err)
	assert.Equal(t, "not visible to you: the agent list", p.Agents.Note)
	assert.Equal(t, "not visible to you: the Runtime Broker's settings", p.Capacity.Note)
	assertNoHubAddress(t, h, p)
}

// assertNoHubAddress checks that no part of the plan, in either format,
// carries the Hub's address or the fake Hub's error message.
func assertNoHubAddress(t *testing.T, h *fakeHub, p *Plan) {
	t.Helper()
	human, js := render(t, p)
	host := strings.TrimPrefix(h.URL, "http://")
	for _, out := range []string{string(human), string(js)} {
		assert.NotContains(t, out, host)
		assert.NotContains(t, out, "refused", "the Hub's error message is not quoted")
	}
}

func TestCollectHub_FlatRowRefused(t *testing.T) {
	h := newFakeHub(t)
	h.row["runtimeTarget"] = map[string]any{"type": "docker"}
	_, err := hubPlan(t, h)
	assert.ErrorIs(t, err, ErrFlatRuntimeBroker)
}

func TestCollectHub_RowNotFound(t *testing.T) {
	h := newFakeHub(t)
	h.rowStatus = http.StatusNotFound
	_, err := hubPlan(t, h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), testBrokerID)
	assert.Contains(t, err.Error(), "scion hub brokers info")
}

func TestCollectHub_NotRegistered(t *testing.T) {
	h := newFakeHub(t)
	p, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
	require.NoError(t, err)
	err = CollectHub(context.Background(), h.client(t), "", p)
	assert.ErrorIs(t, err, ErrNotRegistered)
}

// nilHubClient wraps a real client so that one chosen call returns neither a
// value nor an error, which the real client never does; the plan must treat
// it as a failed request, never dereference it.
type nilHubClient struct {
	hubclient.Client
	nilGet, nilAgents, nilProjectList, nilProjectSettings, nilBrokerSettings bool
}

func (c nilHubClient) RuntimeBrokers() hubclient.RuntimeBrokerService {
	return nilBrokers{RuntimeBrokerService: c.Client.RuntimeBrokers(), c: c}
}

func (c nilHubClient) Agents() hubclient.AgentService {
	return nilAgents{AgentService: c.Client.Agents(), nilList: c.nilAgents}
}

func (c nilHubClient) Projects() hubclient.ProjectService {
	return nilProjects{ProjectService: c.Client.Projects(), nilSettings: c.nilProjectSettings}
}

type nilBrokers struct {
	hubclient.RuntimeBrokerService
	c nilHubClient
}

func (b nilBrokers) Get(ctx context.Context, id string) (*hubclient.RuntimeBroker, error) {
	if b.c.nilGet {
		return nil, nil
	}
	return b.RuntimeBrokerService.Get(ctx, id)
}

func (b nilBrokers) ListProjects(ctx context.Context, id string) (*hubclient.ListBrokerProjectsResponse, error) {
	if b.c.nilProjectList {
		return nil, nil
	}
	return b.RuntimeBrokerService.ListProjects(ctx, id)
}

func (b nilBrokers) GetSettings(ctx context.Context, id string) (*hubclient.RuntimeBrokerSettings, error) {
	if b.c.nilBrokerSettings {
		return nil, nil
	}
	return b.RuntimeBrokerService.(hubclient.RuntimeBrokerSettingsGetter).GetSettings(ctx, id)
}

type nilAgents struct {
	hubclient.AgentService
	nilList bool
}

func (a nilAgents) List(ctx context.Context, opts *hubclient.ListAgentsOptions) (*hubclient.ListAgentsResponse, error) {
	if a.nilList {
		return nil, nil
	}
	return a.AgentService.List(ctx, opts)
}

type nilProjects struct {
	hubclient.ProjectService
	nilSettings bool
}

func (p nilProjects) GetSettings(ctx context.Context, id string) (*hubclient.ProjectSettings, error) {
	if p.nilSettings {
		return nil, nil
	}
	return p.ProjectService.GetSettings(ctx, id)
}

// An empty legacy row is an error (the plan needs the row), never a panic.
func TestCollectHub_NilRowIsAnError(t *testing.T) {
	h := newFakeHub(t)
	p, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
	require.NoError(t, err)
	err = CollectHub(context.Background(), nilHubClient{Client: h.client(t), nilGet: true}, testBrokerID, p)
	require.Error(t, err)
	assert.ErrorIs(t, err, errEmptyResponse)
	assert.Contains(t, err.Error(), testBrokerID)
}

// An empty response on a secondary read is a fixed "(request failed)" note
// and exit 1, never a panic.
func TestCollectHub_NilSecondaryResponsesAreRequestFailedNotes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client func(hubclient.Client) nilHubClient
		note   func(*Plan) string
		want   string
	}{
		{"agent list", func(c hubclient.Client) nilHubClient { return nilHubClient{Client: c, nilAgents: true} },
			func(p *Plan) string { return p.Agents.Note }, "could not be read from the Hub (request failed): the agent list"},
		{"project list", func(c hubclient.Client) nilHubClient { return nilHubClient{Client: c, nilProjectList: true} },
			func(p *Plan) string { return p.Projects.Note }, "could not be read from the Hub (request failed): the projects this Runtime Broker provides"},
		{"project settings", func(c hubclient.Client) nilHubClient { return nilHubClient{Client: c, nilProjectSettings: true} },
			func(p *Plan) string { return p.Projects.Items[0].Note }, "could not be read from the Hub (request failed): this project's settings"},
		{"broker settings", func(c hubclient.Client) nilHubClient { return nilHubClient{Client: c, nilBrokerSettings: true} },
			func(p *Plan) string { return p.Capacity.Note }, "could not be read from the Hub (request failed): the Runtime Broker's settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHub(t)
			p, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
			require.NoError(t, err)
			require.NotPanics(t, func() {
				err = CollectHub(context.Background(), tc.client(h.client(t)), testBrokerID, p)
			})
			require.NoError(t, err, "the plan is still produced")
			assert.Equal(t, tc.want, tc.note(p))
			assert.Equal(t, ExitError, p.ExitCode())
			h.assertGETOnly(t)
		})
	}
}

func TestCollectHub_PlanListsBlockingAdoptableStrandedAndSkippedByName(t *testing.T) {
	h := newFakeHub(t)
	h.agentPages = [][]map[string]any{{
		{"id": "a-run", "name": "active-worker", "projectId": "p-1", "project": "web", "phase": "running", "appliedConfig": map[string]any{"profile": "local"}},
		{"id": "a-adopt-idle", "name": "sleeper-idle", "projectId": "p-1", "project": "web", "phase": "suspended", "suspendReason": "idle", "appliedConfig": map[string]any{"profile": "local"}},
		{"id": "a-adopt-user", "name": "sleeper-user", "projectId": "p-1", "project": "web", "phase": "suspended", "suspendReason": "user", "appliedConfig": map[string]any{"profile": "build"}},
		{"id": "a-strand-k8s", "name": "k8s-paused", "projectId": "p-2", "project": "api", "phase": "suspended", "appliedConfig": map[string]any{"profile": "k8s"}},
		{"id": "a-strand-unmapped", "name": "podman-paused", "projectId": "p-2", "project": "api", "phase": "suspended", "appliedConfig": map[string]any{"profile": "legacy-podman"}},
		{"id": "a-strand-unknown", "name": "noprof-paused", "projectId": "p-2", "project": "api", "phase": "suspended"},
		{"id": "a-skip-stop", "name": "done-web", "projectId": "p-1", "project": "web", "phase": "stopped"},
		{"id": "a-skip-err", "name": "crashed-api", "projectId": "p-2", "project": "api", "phase": "error"},
		{"id": "a-skip-halt", "name": "halted-api", "projectId": "p-2", "project": "api", "phase": "halted"},
	}}
	// Clear server-reported active count so collectCapacity falls back to
	// collectAgents' activeCount (which must include stranded agents).
	h.settings["effective"] = map[string]any{"maxAgents": map[string]any{
		"value": 10, "source": "broker",
		"inherited": map[string]any{"value": 25, "source": "default"},
	}}

	p, err := hubPlan(t, h)
	require.NoError(t, err)
	require.NotNil(t, p.Agents)

	require.Len(t, p.Agents.Items, 1)
	assert.Equal(t, "active-worker", p.Agents.Items[0].Name)

	require.Len(t, p.Agents.Adoptable, 2)
	assert.Equal(t, "sleeper-idle", p.Agents.Adoptable[0].Name)
	assert.Equal(t, "idle", p.Agents.Adoptable[0].SuspendReason)
	assert.Equal(t, "sleeper-user", p.Agents.Adoptable[1].Name)
	assert.Equal(t, "user", p.Agents.Adoptable[1].SuspendReason)

	require.Len(t, p.Agents.Stranded, 3)
	assert.Equal(t, "k8s-paused", p.Agents.Stranded[0].Name)
	assert.Equal(t, "noprof-paused", p.Agents.Stranded[1].Name)
	assert.Equal(t, "podman-paused", p.Agents.Stranded[2].Name)

	require.Len(t, p.Agents.Skipped, 3)
	assert.Equal(t, 3, p.Agents.TerminalCount)
	assert.Equal(t, "crashed-api", p.Agents.Skipped[0].Name)
	assert.Equal(t, "halted-api", p.Agents.Skipped[1].Name)
	assert.Equal(t, "done-web", p.Agents.Skipped[2].Name)

	assert.Equal(t, 1, p.Summary.Agents)
	assert.Equal(t, 2, p.Summary.AdoptableAgents)
	assert.Equal(t, 3, p.Summary.StrandedAgents)
	assert.Equal(t, 3, p.Summary.SkippedAgents)

	// 1 blocking + 2 adoptable + 3 stranded = 6 non-terminal agents, which
	// exceeds the 3-agent per-instance split (without stranded agents, 3 would
	// not trigger active_above_allocation).
	hasActiveAbove := false
	for _, flag := range p.Capacity.Flags {
		if strings.HasPrefix(flag, capacityplan.ReasonActiveAboveAllocation) {
			hasActiveAbove = true
		}
	}
	assert.True(t, hasActiveAbove, "capacity fallback must count stranded agents in activeCount: flags=%v", p.Capacity.Flags)

	human, js := render(t, p)
	hOut := string(human)
	assert.Contains(t, hOut, "Blocking (active — drain with --apply --drain or stop before --apply):")
	assert.Contains(t, hOut, "a-run  active-worker  project web  phase running  local -> docker-local")
	assert.Contains(t, hOut, "Adoptable (suspended — will be adopted in place on --apply):")
	assert.Contains(t, hOut, "a-adopt-idle  sleeper-idle  project web  phase suspended  target local -> docker-local\n")
	assert.Contains(t, hOut, "a-adopt-user  sleeper-user  project web  phase suspended  target build -> docker-build  (suspend_reason=user; will not auto-wake)")
	assert.Contains(t, hOut, "Stranded (suspended — cannot be adopted in place):")
	assert.Contains(t, hOut, "a-strand-k8s  k8s-paused  project api  phase suspended  k8s -> k8s-prod-agents")
	assert.Contains(t, hOut, "a-strand-unmapped  podman-paused  project api  phase suspended  legacy-podman -> (no mapping)")
	assert.Contains(t, hOut, "a-strand-unknown  noprof-paused  project api  phase suspended  (profile not recorded)")
	assert.Contains(t, hOut, "Skipped (terminal phase):")
	assert.Contains(t, hOut, "a-skip-err  crashed-api  project api  phase error")
	assert.Contains(t, hOut, "a-skip-halt  halted-api  project api  phase halted")
	assert.Contains(t, hOut, "a-skip-stop  done-web  project web  phase stopped")
	assert.Contains(t, hOut, "1 bound agent, 2 adoptable suspended agents, 3 stranded suspended agents, 3 skipped terminal agents, 2 providing projects.")
	assert.Contains(t, hOut, AgentsConversionNote)
	assert.NotContains(t, hOut, "Agents cannot be moved onto a flat Runtime Broker today")
	assert.NotContains(t, hOut, "not listed")

	var decoded Plan
	require.NoError(t, json.Unmarshal(js, &decoded))
	assert.Equal(t, 1, decoded.SchemaVersion)
	require.NotNil(t, decoded.Agents)
	assert.Len(t, decoded.Agents.Stranded, 3)
	assert.Len(t, decoded.Agents.Skipped, 3)
	assert.Equal(t, 3, decoded.Agents.TerminalCount)
	assert.Equal(t, 3, decoded.Summary.StrandedAgents)
	assert.Equal(t, 3, decoded.Summary.SkippedAgents)
}

func TestCollectHub_SingleInstanceDockerAdoptsUnknownProfileWhileK8sStrands(t *testing.T) {
	// Single docker instance: a suspended agent with no recorded profile still
	// resolves to the sole docker instance (matching applyPrecheckAdoption).
	h := newFakeHub(t)
	h.agentPages = [][]map[string]any{{
		{"id": "a-sus", "name": "solo-sleeper", "projectId": "p-1", "project": "web", "phase": "suspended"},
	}}
	pDocker, err := BuildLocal(loadInput(t, "apply_one_docker.yaml"))
	require.NoError(t, err)
	require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, pDocker))
	require.Len(t, pDocker.Agents.Adoptable, 1)
	assert.Equal(t, "solo-sleeper", pDocker.Agents.Adoptable[0].Name)
	assert.Empty(t, pDocker.Agents.Stranded)

	// Single kubernetes instance (filtered via Profiles): a suspended agent on
	// k8s is stranded because kubernetes does not support in-place adoption.
	inK8s := loadInput(t, "four_profiles.yaml")
	inK8s.Profiles = []string{"k8s"}
	pK8s, err := BuildLocal(inK8s)
	require.NoError(t, err)
	require.Len(t, pK8s.Instances, 1)
	require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, pK8s))
	assert.Empty(t, pK8s.Agents.Adoptable)
	require.Len(t, pK8s.Agents.Stranded, 1)
	assert.Equal(t, "solo-sleeper", pK8s.Agents.Stranded[0].Name)
}

func TestWriteHuman_AdoptableSuspendReasonAnnotation(t *testing.T) {
	p := &Plan{
		SchemaVersion: SchemaVersion,
		TipNote:       TipNote,
		ProfileMap:    []ProfileMapping{{Profile: "local", Instance: "docker"}},
		Capacity:      Capacity{Status: CapacityNeedsHub, Note: "test"},
		Agents: &AgentsSection{
			Adoptable: []AgentEntry{
				{ID: "a-user", Name: "by-user", Project: "web", Phase: "suspended", SuspendReason: "user", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-self", Name: "by-self", Project: "web", Phase: "suspended", SuspendReason: "self", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-budget", Name: "by-budget", Project: "web", Phase: "suspended", SuspendReason: "budget_exhausted", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-idle", Name: "by-idle", Project: "web", Phase: "suspended", SuspendReason: "idle", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-stalled", Name: "by-stalled", Project: "web", Phase: "suspended", SuspendReason: "stalled", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-empty", Name: "by-empty", Project: "web", Phase: "suspended", SuspendReason: "", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
				{ID: "a-bogus", Name: "by-bogus", Project: "web", Phase: "suspended", SuspendReason: "untrusted_value", ProfileRef: ProfileRef{Profile: "local", Mapping: MappingMapped, Instance: "docker"}},
			},
		},
	}
	p.summarize()

	human, _ := render(t, p)
	out := string(human)
	assert.Contains(t, out, "a-user  by-user  project web  phase suspended  target local -> docker  (suspend_reason=user; will not auto-wake)\n")
	assert.Contains(t, out, "a-self  by-self  project web  phase suspended  target local -> docker  (suspend_reason=self; will not auto-wake)\n")
	assert.Contains(t, out, "a-budget  by-budget  project web  phase suspended  target local -> docker  (suspend_reason=budget_exhausted; will not auto-wake)\n")
	assert.Contains(t, out, "a-idle  by-idle  project web  phase suspended  target local -> docker\n")
	assert.Contains(t, out, "a-stalled  by-stalled  project web  phase suspended  target local -> docker\n")
	assert.Contains(t, out, "a-empty  by-empty  project web  phase suspended  target local -> docker\n")
	assert.Contains(t, out, "a-bogus  by-bogus  project web  phase suspended  target local -> docker\n")
	assert.NotContains(t, out, "untrusted_value")
}

func TestCollectHub_DefaultInstanceNames(t *testing.T) {
	// CollectHub overrides any local LegacyBrokerName with the Hub row's Name
	// and keeps Key unchanged.
	in := loadInput(t, "four_profiles.yaml")
	in.LegacyBrokerName = "local-stale-name"
	p, err := BuildLocal(in)
	require.NoError(t, err)

	h := newFakeHub(t)
	h.row["name"] = "broker-02"
	require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, p))

	insts := p.SettingsInstances()
	require.Len(t, insts, 3)
	require.Len(t, p.Instances, 3)
	for i := range p.Instances {
		wantName := "broker-02-" + p.Instances[i].Key
		assert.Equal(t, wantName, p.Instances[i].Name)
		assert.Equal(t, wantName, insts[i].Name)
	}

	// When the Hub row has no name, BuildLocal's key fallback is preserved.
	pEmpty, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
	require.NoError(t, err)
	h.row["name"] = ""
	require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, pEmpty))
	for i := range pEmpty.Instances {
		assert.Equal(t, pEmpty.Instances[i].Key, pEmpty.Instances[i].Name)
	}
}

// Co-located plan output reports when the built-in system Global project links
// the legacy broker via local_path (without leaking the raw filesystem path),
// and omits that flag for non-Global projects and non-colocated plans.
func TestCollectHub_LegacyGlobalLocalPathReportedInColocatedPlan(t *testing.T) {
	setup := func(t *testing.T, hostMode string) *Plan {
		t.Helper()
		h := newFakeHub(t)
		h.projects = []map[string]any{
			{"projectId": "p-global", "projectName": "Global", "localPath": "/home/scion/.scion"},
			{"projectId": "p-other", "projectName": "Other", "localPath": "/srv/other"},
		}
		h.projectRows = map[string]map[string]any{
			"p-global": {
				"id":     "p-global",
				"name":   "Global",
				"slug":   config.GlobalProjectSlug,
				"labels": map[string]string{store.LabelSystemProject: "true", store.LabelGlobalProject: "true"},
			},
			"p-other": {
				"id":   "p-other",
				"name": "Other",
				"slug": "other",
			},
		}
		h.projectSettings = map[string]map[string]any{
			"p-global": {},
			"p-other":  {},
		}
		p, err := BuildLocal(loadInput(t, "four_profiles.yaml"))
		require.NoError(t, err)
		p.HostMode = hostMode
		require.NoError(t, CollectHub(context.Background(), h.client(t), testBrokerID, p))
		h.assertGETOnly(t)
		return p
	}

	colocated := setup(t, HostModeColocated)
	byID := map[string]ProjectEntry{}
	for _, it := range colocated.Projects.Items {
		byID[it.ID] = it
	}
	assert.True(t, byID["p-global"].LegacyGlobalLocalPath)
	assert.False(t, byID["p-other"].LegacyGlobalLocalPath)

	var human bytes.Buffer
	require.NoError(t, WriteHuman(&human, colocated, HumanOptions{}))
	assert.Contains(t, human.String(), "legacy localPath link on system Global project: will be migrated without localPath on colocated --apply")
	assert.NotContains(t, human.String(), "/home/scion/.scion", "raw localPath must not leak into plan output")

	var js bytes.Buffer
	require.NoError(t, WriteJSON(&js, colocated))
	assert.Contains(t, js.String(), `"legacyGlobalLocalPath": true`)
	assert.NotContains(t, js.String(), "/home/scion/.scion", "raw localPath must not leak into JSON output")

	remote := setup(t, HostModeRemote)
	for _, it := range remote.Projects.Items {
		assert.False(t, it.LegacyGlobalLocalPath, "remote plan must not report colocated Global migration")
	}
}

func TestCollectHub_SkipsOrphanedProjectRows(t *testing.T) {
	h := newFakeHub(t)
	h.projects = append(h.projects,
		map[string]any{"projectId": "p-orphan-b"},
		map[string]any{"projectId": "p-orphan-a"},
	)
	h.projectStatus["p-orphan-a"] = http.StatusNotFound
	h.projectStatus["p-orphan-b"] = http.StatusNotFound

	p, err := hubPlan(t, h)
	require.NoError(t, err)
	require.NotNil(t, p.Projects)
	require.Len(t, p.Projects.Items, 2, "orphaned project rows must not appear in items")
	assert.Equal(t, 2, p.Summary.Projects)
	assert.Equal(t, ExitBlocked, p.ExitCode(), "orphaned project rows must not mark the plan incomplete")

	human, js := render(t, p)
	assert.Contains(t, string(human), "skipped 2 orphaned project_contributors rows referencing deleted projects: p-orphan-a, p-orphan-b")

	var doc struct {
		Projects struct {
			Items                   []ProjectEntry `json:"items"`
			SkippedOrphanProjectIDs []string       `json:"skippedOrphanProjectIds"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal(js, &doc))
	assert.Len(t, doc.Projects.Items, 2)
	assert.Equal(t, []string{"p-orphan-a", "p-orphan-b"}, doc.Projects.SkippedOrphanProjectIDs)
}

func TestCollectHub_ProjectSettings403StillKeptWithVisibilityNote(t *testing.T) {
	h := newFakeHub(t)
	h.projectStatus["p-2"] = http.StatusForbidden

	p, err := hubPlan(t, h)
	require.NoError(t, err)
	require.NotNil(t, p.Projects)
	require.Len(t, p.Projects.Items, 2, "403 project must remain listed, not skipped as an orphan")
	assert.Equal(t, 2, p.Summary.Projects)
	var note string
	for _, e := range p.Projects.Items {
		if e.ID == "p-2" {
			note = e.Note
		}
	}
	assert.Equal(t, "not visible to you: this project's settings", note)
	human, js := render(t, p)
	assert.NotContains(t, string(human), "orphaned project_contributors")
	assert.NotContains(t, string(js), "skippedOrphanProjectIds")
}
