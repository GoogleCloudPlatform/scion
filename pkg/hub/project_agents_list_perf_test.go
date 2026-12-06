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
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	entgo "entgo.io/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type entQueryRecorder struct {
	active atomic.Bool
	mu     sync.Mutex
	total  int64
	byOp   map[string]int64
}

func (d *entQueryRecorder) record(op string) {
	if !d.active.Load() {
		return
	}
	d.mu.Lock()
	d.total++
	if d.byOp == nil {
		d.byOp = make(map[string]int64)
	}
	d.byOp[op]++
	d.mu.Unlock()
}

func (d *entQueryRecorder) reset() {
	d.mu.Lock()
	d.total = 0
	d.byOp = make(map[string]int64)
	d.mu.Unlock()
}

func (d *entQueryRecorder) snapshot() (int64, map[string]int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := make(map[string]int64, len(d.byOp))
	for k, v := range d.byOp {
		cp[k] = v
	}
	return d.total, cp
}

type projectAgents200Fixture struct {
	srv       *Server
	project   *store.Project
	memberTok string
	ownerTok  string
	sqlRec    *entQueryRecorder
}

func setupProjectAgents200Fixture(tb testing.TB, perfTrace bool) *projectAgents200Fixture {
	tb.Helper()
	ctx := context.Background()
	s, client, err := newTestStoreWithClient(tb)
	require.NoError(tb, err)

	sqlRec := &entQueryRecorder{}
	client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			if qctx := entgo.QueryFromContext(ctx); qctx != nil {
				sqlRec.record(qctx.Op + " " + qctx.Type)
			} else {
				sqlRec.record(fmt.Sprintf("%T", query))
			}
			return next.Query(ctx, query)
		})
	}))

	cfg := testServerConfig()
	cfg.PerfTrace = perfTrace
	srv, err := New(cfg, s)
	require.NoError(tb, err)
	srv.SetHubID("test-hub-id")
	tb.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if t, ok := tb.(*testing.T); ok {
		waitUserScopedDataSweep(t, srv)
	}

	alice := &store.User{ID: tid("prof200-owner"), Email: "owner200@test.local", DisplayName: "Owner", Role: store.UserRoleMember, Status: "active"}
	carol := &store.User{ID: tid("prof200-member"), Email: "member200@test.local", DisplayName: "Member", Role: store.UserRoleMember, Status: "active"}
	require.NoError(tb, s.CreateUser(ctx, alice))
	require.NoError(tb, s.CreateUser(ctx, carol))

	project := &store.Project{ID: tid("prof200-project"), Name: "Large Project", Slug: "large-project", OwnerID: alice.ID, CreatedBy: alice.ID}
	require.NoError(tb, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)
	ensureHubMembership(ctx, s, alice.ID)
	ensureHubMembership(ctx, s, carol.ID)
	if t, ok := tb.(*testing.T); ok {
		addProjectMemberWithRole(t, s, project, carol.ID, store.GroupMemberRoleMember)
	} else {
		// Benchmark path: create project-member binding directly.
		roleDef, rErr := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(tb, rErr)
		_, rbErr := s.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               tid("prof200-member-binding"),
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      carol.ID,
			RoleDefinitionID: roleDef.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          project.ID,
		})
		require.NoError(tb, rbErr)
	}

	broker := &store.RuntimeBroker{ID: tid("prof200-broker"), Name: "Broker 1", Slug: "broker-1", Status: store.BrokerStatusOnline}
	require.NoError(tb, s.CreateRuntimeBroker(ctx, broker))

	const numAgents = 200
	rng := rand.New(rand.NewSource(42))
	phases := []string{"running", "running", "stopped", "error", "created"}
	activities := []string{"idle", "thinking", "executing"}
	now := time.Now().UTC()
	var agentIDs []string
	err = s.WithTx(ctx, func(tx store.Store) error {
		for i := 0; i < numAgents; i++ {
			id := tid(fmt.Sprintf("prof200-agent-%03d", i))
			creator := alice.ID
			if i%2 == 0 {
				creator = carol.ID
			}
			a := &store.Agent{
				ID:              id,
				Slug:            fmt.Sprintf("agent-%03d", i),
				Name:            fmt.Sprintf("Agent %03d", i),
				Template:        "default",
				ProjectID:       project.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           phases[rng.Intn(len(phases))],
				Activity:        activities[rng.Intn(len(activities))],
				CreatedBy:       creator,
				OwnerID:         creator,
				Created:         now.Add(-time.Duration(numAgents-i) * time.Minute),
				Updated:         now.Add(-time.Duration(numAgents-i) * time.Second),
				AppliedConfig: &store.AgentAppliedConfig{
					Image:         "ghcr.io/scion-project/claude-harness:latest",
					HarnessConfig: "default-claude",
					Model:         "claude-sonnet-5",
					Profile:       "default",
					TemplateID:    "tmpl-default",
					Env:           map[string]string{"FOO": "bar"},
				},
			}
			if i%4 == 0 && len(agentIDs) > 0 {
				a.Ancestry = []string{creator, agentIDs[i-1]}
			} else if i%2 == 0 {
				a.Ancestry = []string{creator}
			}
			if err := tx.CreateAgent(ctx, a); err != nil {
				return err
			}
			agentIDs = append(agentIDs, id)
		}
		return nil
	})
	require.NoError(tb, err)

	memberTok, _, _, err := srv.userTokenService.GenerateTokenPair(carol.ID, carol.Email, carol.DisplayName, carol.Role, ClientTypeWeb)
	require.NoError(tb, err)
	ownerTok, _, _, err := srv.userTokenService.GenerateTokenPair(alice.ID, alice.Email, alice.DisplayName, alice.Role, ClientTypeWeb)
	require.NoError(tb, err)

	return &projectAgents200Fixture{
		srv:       srv,
		project:   project,
		memberTok: memberTok,
		ownerTok:  ownerTok,
		sqlRec:    sqlRec,
	}
}

// TestProjectAgentsList_200Agents_QueryAndAuthzBudgets is a regression test for
// ptone/scion#7518: listing a 200-agent project must keep authorization store
// calls O(1) (no per-agent/per-action GetUser N+1 in requireActiveUser /
// ProjectTargetAdmission) and legacy first-page scans single-pass.
func TestProjectAgentsList_200Agents_QueryAndAuthzBudgets(t *testing.T) {
	f := setupProjectAgents200Fixture(t, true)

	cases := []struct {
		name          string
		token         string
		path          string
		wantItems     int
		wantTotal     int
		maxSQL        int64
		maxAuthzStore int64
		maxGetUser    int64
		wantDBReads   int64
		wantDecisions int64 // 0 = don't pin exact count
	}{
		{
			name:          "member legacy default (200 agents)",
			token:         f.memberTok,
			path:          "/api/v1/projects/" + f.project.ID + "/agents",
			wantItems:     200,
			wantTotal:     200,
			maxSQL:        30,
			maxAuthzStore: 6,
			maxGetUser:    1,
			wantDBReads:   4,
			wantDecisions: 1805,
		},
		{
			name:          "owner legacy default (200 agents)",
			token:         f.ownerTok,
			path:          "/api/v1/projects/" + f.project.ID + "/agents",
			wantItems:     200,
			wantTotal:     200,
			maxSQL:        30,
			maxAuthzStore: 6,
			maxGetUser:    1,
			wantDBReads:   4,
			wantDecisions: 1805,
		},
		{
			name:          "member sorted paged (limit=25, fit=50, stats=1)",
			token:         f.memberTok,
			path:          "/api/v1/projects/" + f.project.ID + "/agents?sort=updated&dir=desc&limit=25&fit=50&stats=1",
			wantItems:     25,
			wantTotal:     200,
			maxSQL:        30,
			maxAuthzStore: 6,
			maxGetUser:    1,
			wantDBReads:   4,
			wantDecisions: 380, // 5 + 200 + 7*25
		},
		{
			name:          "member sorted complete (limit=200, fit=200, stats=1)",
			token:         f.memberTok,
			path:          "/api/v1/projects/" + f.project.ID + "/agents?sort=updated&dir=desc&limit=200&fit=200&stats=1",
			wantItems:     200,
			wantTotal:     200,
			maxSQL:        30,
			maxAuthzStore: 6,
			maxGetUser:    1,
			wantDBReads:   4,
			wantDecisions: 1605, // 5 + 8*200
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.sqlRec.reset()
			f.sqlRec.active.Store(true)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec, snap := perfTracedRequest(t, f.srv, req)
			f.sqlRec.active.Store(false)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp ListAgentsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Len(t, resp.Agents, tc.wantItems)
			assert.Equal(t, tc.wantTotal, resp.TotalCount)

			totalSQL, _ := f.sqlRec.snapshot()
			getUserCalls := snap.StoreCalls["GetUser"].Count
			dbReads := snap.Phases[perfPhaseListDBRead.String()].Count

			t.Logf("%s: elapsed=%s totalSQL=%d authzStoreCalls=%d GetUser=%d dbReads=%d decisions=%d",
				tc.name, snap.Elapsed, totalSQL, snap.AuthzStoreCalls, getUserCalls, dbReads, snap.AuditRecords)

			assert.LessOrEqual(t, totalSQL, tc.maxSQL, "total SQL queries exceeded budget")
			assert.LessOrEqual(t, snap.AuthzStoreCalls, tc.maxAuthzStore, "authz store calls must stay O(1)")
			assert.LessOrEqual(t, getUserCalls, tc.maxGetUser, "GetUser must be memoized across decisions")
			assert.Equal(t, tc.wantDBReads, dbReads, "list_db_read phase count")
			if tc.wantDecisions > 0 {
				assert.Equal(t, tc.wantDecisions, snap.AuditRecords, "decision count")
			}
		})
	}
}

// TestAuthorizedList_SinglePassEmptyCursor verifies that authorizedList
// performs a single scan (no duplicate Pass 2) when requestCursor == "" while
// producing identical Items, NextCursor, TotalCount, and TotalCountApproximate
// across boundary conditions.
func TestAuthorizedList_SinglePassEmptyCursor(t *testing.T) {
	type item struct {
		id      string
		allowed bool
	}
	makeItems := func(n int, allow func(int) bool) []item {
		out := make([]item, n)
		for i := range out {
			out[i] = item{id: fmt.Sprintf("%04d", i), allowed: allow(i)}
		}
		return out
	}

	cases := []struct {
		name        string
		items       []item
		pageLimit   int
		wantItemIDs []string
		wantNext    string
		wantTotal   int
		wantApprox  bool
		wantFetches int
	}{
		{
			name:      "all allowed, exact batch boundary",
			items:     makeItems(100, func(int) bool { return true }),
			pageLimit: 50,
			wantItemIDs: func() []string {
				s := make([]string, 50)
				for i := range s {
					s[i] = fmt.Sprintf("%04d", i)
				}
				return s
			}(),
			wantNext:    "0049",
			wantTotal:   100,
			wantFetches: 2,
		},
		{
			name:        "denied items between last included and next allowed mid-batch",
			items:       makeItems(10, func(i int) bool { return i == 0 || i == 1 || i == 5 }),
			pageLimit:   2,
			wantItemIDs: []string{"0000", "0001"},
			wantNext:    "0004",
			wantTotal:   3,
			wantFetches: 1,
		},
		{
			name:        "trailing denied items with no further allowed clears NextCursor",
			items:       makeItems(10, func(i int) bool { return i < 2 }),
			pageLimit:   2,
			wantItemIDs: []string{"0000", "0001"},
			wantNext:    "",
			wantTotal:   2,
			wantFetches: 1,
		},
		{
			name:      "page fills at end of batch 1, batch 2 starts with denied then allowed",
			items:     makeItems(60, func(i int) bool { return i < 50 || i == 53 }),
			pageLimit: 50,
			wantItemIDs: func() []string {
				s := make([]string, 50)
				for i := range s {
					s[i] = fmt.Sprintf("%04d", i)
				}
				return s
			}(),
			wantNext:    "0052",
			wantTotal:   51,
			wantFetches: 2,
		},
		{
			name:      "pageLimit larger than pool",
			items:     makeItems(120, func(i int) bool { return i%2 == 0 }),
			pageLimit: 500,
			wantItemIDs: func() []string {
				s := make([]string, 0, 60)
				for i := 0; i < 120; i += 2 {
					s = append(s, fmt.Sprintf("%04d", i))
				}
				return s
			}(),
			wantNext:    "",
			wantTotal:   60,
			wantFetches: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetches := 0
			fetch := func(_ context.Context, cursor string, limit int) (authorizedCandidatePage[item], error) {
				fetches++
				start := 0
				if cursor != "" {
					for i, it := range tc.items {
						if it.id == cursor {
							start = i + 1
							break
						}
					}
				}
				end := start + limit
				if end > len(tc.items) {
					end = len(tc.items)
				}
				next := ""
				if end < len(tc.items) {
					next = tc.items[end-1].id
				}
				return authorizedCandidatePage[item]{Items: tc.items[start:end], NextCursor: next}, nil
			}
			read := func(_ context.Context, _ Identity, res []Resource) ([]bool, error) {
				out := make([]bool, len(res))
				for i, r := range res {
					for _, it := range tc.items {
						if it.id == r.ID {
							out[i] = it.allowed
							break
						}
					}
				}
				return out, nil
			}
			got, err := authorizedList(context.Background(), nil, "", tc.pageLimit, fetch,
				func(it *item) Resource { return Resource{ID: it.id} },
				func(it *item) string { return it.id },
				read,
			)
			require.NoError(t, err)
			gotIDs := make([]string, len(got.Items))
			for i, it := range got.Items {
				gotIDs[i] = it.id
			}
			assert.Equal(t, tc.wantItemIDs, gotIDs)
			assert.Equal(t, tc.wantNext, got.NextCursor)
			assert.Equal(t, tc.wantTotal, got.TotalCount)
			assert.Equal(t, tc.wantApprox, got.TotalCountApproximate)
			assert.Equal(t, tc.wantFetches, fetches, "empty requestCursor must scan once (no Pass 2)")
		})
	}
}

func BenchmarkProjectAgentsList_200(b *testing.B) {
	f := setupProjectAgents200Fixture(b, false)
	handler := f.srv.Handler()

	cases := []struct {
		name  string
		token string
		path  string
	}{
		{"member_legacy_200", f.memberTok, "/api/v1/projects/" + f.project.ID + "/agents"},
		{"owner_legacy_200", f.ownerTok, "/api/v1/projects/" + f.project.ID + "/agents"},
		{"member_sorted_paged_25_of_200", f.memberTok, "/api/v1/projects/" + f.project.ID + "/agents?sort=updated&dir=desc&limit=25&fit=50&stats=1"},
		{"member_sorted_complete_200", f.memberTok, "/api/v1/projects/" + f.project.ID + "/agents?sort=updated&dir=desc&limit=200&fit=200&stats=1"},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				req.Header.Set("Authorization", "Bearer "+tc.token)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
