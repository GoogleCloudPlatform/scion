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

package jiraapp_test

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestMain(m *testing.M) {
	enttest.MainSetup()
	code := m.Run()
	enttest.MainTeardown()
	os.Exit(code)
}

type raceTestMinter struct{}

func (raceTestMinter) MintForASA(_ context.Context, asaID, _ string) (jiraapp.MintedToken, error) {
	return jiraapp.MintedToken{AccessToken: "tok-" + asaID}, nil
}

type raceTestProber struct {
	mu      sync.Mutex
	visible map[string]map[string]jiraapp.JiraProject // token -> keyOrID -> JiraProject
	hook    func(cloudID, token, keyOrID string)
	clouds  []string
}

func (p *raceTestProber) GetProject(_ context.Context, cloudID, tok, k string) (jiraapp.JiraProject, error) {
	p.mu.Lock()
	p.clouds = append(p.clouds, cloudID)
	h := p.hook
	p.mu.Unlock()
	if h != nil {
		h(cloudID, tok, k)
	}
	if jp, ok := p.visible[tok][k]; ok {
		return jp, nil
	}
	return jiraapp.JiraProject{}, &jiraapp.Error{Code: jiraapp.ErrCodeProjectNotVisible, StatusCode: 404, Message: "not visible"}
}

type raceTestHookStore struct {
	*entadapter.CompositeStore
	mu            sync.Mutex
	onList        func()
	onMutate      func(op store.JiraProjectLinkMutation)
	onAfterMutate func(op store.JiraProjectLinkMutation)
}

func (h *raceTestHookStore) ListJiraProjectBindings(ctx context.Context, projectID string) ([]store.JiraProjectBinding, error) {
	out, err := h.CompositeStore.ListJiraProjectBindings(ctx, projectID)
	h.mu.Lock()
	fn := h.onList
	h.onList = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return out, err
}

func (h *raceTestHookStore) MutateJiraProjectLink(ctx context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
	h.mu.Lock()
	fn := h.onMutate
	h.onMutate = nil
	after := h.onAfterMutate
	h.onAfterMutate = nil
	h.mu.Unlock()
	if fn != nil {
		fn(op)
	}
	res, err := h.CompositeStore.MutateJiraProjectLink(ctx, projectID, op)
	if after != nil {
		after(op)
	}
	return res, err
}

type raceTestEnv struct {
	s       *raceTestHookStore
	svc     *jiraapp.LinkService
	prober  *raceTestProber
	proj    *store.Project
	a, b    *store.JiraServiceAccount
	cloudMu sync.Mutex
	cloud   string
}

func newRaceTestEnv(t *testing.T) *raceTestEnv {
	t.Helper()
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	e := &raceTestEnv{s: &raceTestHookStore{CompositeStore: cs}, cloud: "cloud-1"}
	e.proj = &store.Project{ID: uuid.New().String(), Name: "RaceProj", Slug: "race-proj-" + uuid.NewString()[:8]}
	require.NoError(t, cs.CreateProject(ctx, e.proj))

	mkASA := func(name string) *store.JiraServiceAccount {
		sa := &store.JiraServiceAccount{
			Name:          name + "-" + uuid.NewString()[:8],
			ClientID:      "cid-" + name,
			AccountID:     "acc-" + name + "-" + uuid.NewString()[:8],
			DisplayName:   name,
			GrantedScopes: []string{"read:jira-work"},
			Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		}
		require.NoError(t, cs.CreateJiraServiceAccount(ctx, sa))
		return sa
	}
	e.a, e.b = mkASA("a"), mkASA("b")

	X := jiraapp.JiraProject{ID: "10001", Key: "X"}
	Y := jiraapp.JiraProject{ID: "10002", Key: "Y"}
	Z := jiraapp.JiraProject{ID: "10003", Key: "Z"}
	e.prober = &raceTestProber{
		visible: map[string]map[string]jiraapp.JiraProject{
			"tok-" + e.a.ID: {"X": X, "10001": X, "Y": Y, "10002": Y, "Z": Z, "10003": Z},
			"tok-" + e.b.ID: {"X": X, "10001": X},
		},
	}
	e.svc = jiraapp.NewLinkService(jiraapp.LinkServiceConfig{
		Store:  e.s,
		Minter: raceTestMinter{},
		Client: e.prober,
		SiteConfigFunc: func(ctx context.Context) jiraapp.SiteConfig {
			// Mirror production Server.authoritativeJiraConfig: read persisted
			// hub_settings "jira" row when present, else fall back to in-memory.
			if row, err := e.s.GetHubSetting(ctx, "jira"); err == nil && row != nil {
				var doc struct {
					SiteURL string `json:"site_url"`
					CloudID string `json:"cloud_id"`
				}
				if json.Unmarshal(row.Value, &doc) == nil {
					return jiraapp.SiteConfig{SiteURL: doc.SiteURL, CloudID: doc.CloudID}
				}
			}
			e.cloudMu.Lock()
			defer e.cloudMu.Unlock()
			return jiraapp.SiteConfig{SiteURL: "https://x.atlassian.net", CloudID: e.cloud}
		},
	})
	_, err := e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.a.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	require.NoError(t, err)
	return e
}

// Reproduces rev-1 residual & rev-2 R1 (non-empty initial binding set):
// A bind under the old ASA commits while a reassignment is re-proving [X].
// Reassignment must fail with ErrVersionConflict (409) instead of committing
// ASA b with unproven binding Y in state=ok.
func TestLinkServiceRace_BindDuringReassignReproofWindow_NonEmpty(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	var once sync.Once
	e.prober.hook = func(_, tok, _ string) {
		if tok == "tok-"+e.b.ID {
			once.Do(func() {
				e.prober.mu.Lock()
				e.prober.hook = nil
				e.prober.mu.Unlock()
				_, bErr := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
				require.NoError(t, bErr)
			})
		}
	}

	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	require.ErrorIs(t, err, store.ErrVersionConflict)

	link, err := e.s.GetJiraProjectLink(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Equal(t, e.a.ID, link.ServiceAccountID, "aborted reassign must leave link on ASA a")
}

// Reproduces rev-1 watch item (empty initial binding set):
// AssignLink lists 0 bindings, then a bind under ASA a lands before commit.
// Reassignment must still fail with ErrVersionConflict (409).
func TestLinkServiceRace_BindDuringReassignReproofWindow_Empty(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)

	e.s.onList = func() {
		_, bErr := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
		require.NoError(t, bErr)
	}

	_, err := e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	require.ErrorIs(t, err, store.ErrVersionConflict)

	link, err := e.s.GetJiraProjectLink(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Equal(t, e.a.ID, link.ServiceAccountID, "aborted reassign on empty initial set must leave link on ASA a")
}

// Reproduces rev-2 R2:
// A reassignment commits binding_lost {Z: jira_project_not_visible} while X's
// unbind is in flight. Unbind must derive status from the locked link row and
// preserve Z's binding_lost error.
func TestLinkServiceRace_UnbindPreservesConcurrentReassignBindingLost(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	for _, k := range []string{"X", "Z"} {
		_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: k})
		require.NoError(t, err)
	}

	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationUnbind {
			_, rErr := e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
				ProjectID:        e.proj.ID,
				ServiceAccountID: e.b.ID,
				AccessLevel:      store.JiraAccessLevelRead,
			})
			require.NoError(t, rErr)
		}
	}

	_, err := e.svc.UnbindProject(ctx, e.proj.ID, "10001")
	require.NoError(t, err)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, e.b.ID, rm.ServiceAccount.ID)
	assert.Equal(t, jiraapp.DerivedLinkStateReproofRequired, rm.Status.State, "unbind must not erase concurrent reassign's failed proof on Z")
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, "10003", rm.Bindings[0].JiraProjectID)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rm.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rm.Bindings[0].LastErrorCode)
}

// Reproduces rev-2 R3 + Option B bind commit check:
// A forced site change persists while BindProject's proof is in flight.
// BindProject must abort with ErrJiraSiteChanged (409 site_changed), insert no
// stale-site binding, and the read model must derive site_mismatch.
func TestLinkServiceRace_SiteChangeDuringBindPreservesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	var once sync.Once
	e.prober.hook = func(_, _, k string) {
		if k == "Y" {
			once.Do(func() {
				_, uErr := e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
				require.NoError(t, uErr)
				e.cloudMu.Lock()
				e.cloud = "cloud-2"
				e.cloudMu.Unlock()
			})
		}
	}

	_, err = e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
	require.ErrorIs(t, err, store.ErrJiraSiteChanged)
	require.ErrorIs(t, err, store.ErrVersionConflict)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1, "stale-site binding Y must not be inserted")
	assert.True(t, rm.Bindings[0].SiteMismatch)
}

// Bind-vs-verify variant: a new binding commits while VerifyProject is running
// on the prior binding set. VerifyProject must fail with ErrVersionConflict
// rather than overwriting status for a binding set it did not verify.
func TestLinkServiceRace_BindDuringVerifyReturnsConflict(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	var once sync.Once
	e.prober.hook = func(_, _, k string) {
		if k == "10001" {
			once.Do(func() {
				e.prober.mu.Lock()
				e.prober.hook = nil
				e.prober.mu.Unlock()
				_, bErr := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
				require.NoError(t, bErr)
			})
		}
	}

	_, err = e.svc.VerifyProject(ctx, e.proj.ID)
	require.ErrorIs(t, err, store.ErrVersionConflict)
}

// Reproduces rev3 Appendix A #1 & rev-1 NEW-O1:
// Verify's proof completes just before a forced site change persists cloud-2 and
// swaps in-memory config. Because site_mismatch is derived from persisted
// opsettings and never stored, the verify commit cannot erase site_mismatch.
func TestLinkServiceRace_VerifyBetweenSitePersistAndSwapDerivesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationVerify {
			_, uErr := e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
			require.NoError(t, uErr)
			e.cloudMu.Lock()
			e.cloud = "cloud-2"
			e.cloudMu.Unlock()
		}
	}

	_, _ = e.svc.VerifyProject(ctx, e.proj.ID)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.True(t, rm.Bindings[0].SiteMismatch)
}

// Reproduces rev3 Appendix A #2:
// Reassign commits right as a site change persists cloud-2. Derived state must
// still be site_mismatch (never erased by Assign's status write).
func TestLinkServiceRace_ReassignAfterSiteChangeDerivesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationAssign {
			_, uErr := e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
			require.NoError(t, uErr)
			e.cloudMu.Lock()
			e.cloud = "cloud-2"
			e.cloudMu.Unlock()
		}
	}

	_, _ = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.True(t, rm.Bindings[0].SiteMismatch)
}

// Reproduces rev3 Appendix A #3:
// Multi-replica stale in-memory config: replica 1 persisted cloud-2 to
// hub_settings, while replica 2 still holds cloud-1 in memory.
//   - Verify on replica 2 cannot clear derived site_mismatch.
//   - Bind on replica 2 (even with a stale in-memory SiteConfigFunc) is rejected
//     by the in-transaction persisted cloud_id check with ErrJiraSiteChanged.
func TestLinkServiceRace_StaleReplicaVerifyAndBind(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	// Replica 1 persists cloud-2 to hub_settings; replica 2's in-memory config stays cloud-1.
	_, err = e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
	require.NoError(t, err)

	staleReplicaSvc := jiraapp.NewLinkService(jiraapp.LinkServiceConfig{
		Store:  e.s,
		Minter: raceTestMinter{},
		Client: e.prober,
		SiteConfigFunc: func(context.Context) jiraapp.SiteConfig {
			return jiraapp.SiteConfig{SiteURL: "https://x.atlassian.net", CloudID: "cloud-1"}
		},
	})

	// Even if a stale replica runs VerifyProject, it cannot erase derived site_mismatch.
	_, err = staleReplicaSvc.VerifyProject(ctx, e.proj.ID)
	require.NoError(t, err)

	// Authoritative read model derives site_mismatch from persisted cloud-2.
	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)

	// Stale replica BindProject is rejected inside the tx by persisted hub_settings.
	_, err = staleReplicaSvc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
	require.ErrorIs(t, err, store.ErrJiraSiteChanged)
	bs, err := e.s.ListJiraProjectBindings(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Len(t, bs, 1, "stale replica must not insert cloud-1 binding after cloud-2 persisted")
}

// Reproduces rev3 Appendix A #4 (no-links 409 TOCTOU):
// A project link is created and bound on cloud-1 between a site-change's
// link-count check (which saw 0 links) and the site-change persisting cloud-2.
// Under Option B, the read model still derives site_mismatch with no MarkAll needed.
func TestLinkServiceRace_NoLinks409TOCTOUDerivesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)

	// Bind on cloud-1 right before site change persists cloud-2 (no MarkAll ever called).
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	_, err = e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
	require.NoError(t, err)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.True(t, rm.Bindings[0].SiteMismatch)

	overview, err := e.svc.BuildAdminLinksOverview(ctx)
	require.NoError(t, err)
	require.Len(t, overview.Links, 1)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, overview.Links[0].Status.State)
	assert.False(t, overview.Links[0].EffectiveReady)
	require.Len(t, overview.Links[0].Bindings, 1)
	assert.True(t, overview.Links[0].Bindings[0].SiteMismatch)
}

// Reproduces rev3-R2 (colliding numeric ID re-bind + non-colliding ID per-binding flag):
//  1. Bind X (10001) and Y (10002) on cloud-1.
//  2. Site changes to cloud-2. Both bindings are derived site_mismatch=true, link is site_mismatch.
//  3. Re-bind X (same colliding numeric ID 10001 on cloud-2) -> updated=true, cloud_id=cloud-2.
//     Now X has site_mismatch=false, Y still has site_mismatch=true, and link derived state is ok
//     (since at least one binding is on current site) with effective_ready=true.
//  4. Verify skips old-cloud Y (no proof against cloud-2, no error written for Y).
func TestLinkServiceRace_RebindAfterSiteChangeCollidingAndNonColliding(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)
	_, err = e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
	require.NoError(t, err)

	// Site changes to cloud-2.
	_, err = e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
	require.NoError(t, err)

	rmBefore, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rmBefore.Status.State)
	assert.False(t, rmBefore.EffectiveReady)
	for _, b := range rmBefore.Bindings {
		assert.True(t, b.SiteMismatch)
	}

	// Re-bind X (colliding numeric ID 10001 on cloud-2) -> in-place update!
	rebindRes, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)
	assert.False(t, rebindRes.Created)
	assert.True(t, rebindRes.Updated)
	assert.Equal(t, "cloud-2", rebindRes.Binding.CloudID)
	assert.Equal(t, store.JiraLinkStateOK, rebindRes.DerivedStatus.State)

	// Read model: X is current (site_mismatch=false), Y is stale (site_mismatch=true), link is ok & effective_ready=true.
	rmAfter, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateOK, rmAfter.Status.State)
	assert.True(t, rmAfter.EffectiveReady)
	byID := map[string]jiraapp.ProjectBindingView{}
	for _, b := range rmAfter.Bindings {
		byID[b.JiraProjectID] = b
	}
	assert.False(t, byID["10001"].SiteMismatch)
	assert.Equal(t, "cloud-2", byID["10001"].CloudID)
	assert.True(t, byID["10002"].SiteMismatch)
	assert.Equal(t, "cloud-1", byID["10002"].CloudID)

	// Verify skips old-cloud Y (10002) and writes no error for it.
	vRes, err := e.svc.VerifyProject(ctx, e.proj.ID)
	require.NoError(t, err)
	for _, b := range vRes.Bindings {
		if b.JiraProjectID == "10002" {
			assert.Empty(t, b.LastErrorCode)
		}
	}
}

// Reproduces rev-2's TestReview_ResidualAssignOverwritesSiteMismatch:
// Site change persists cloud-2 before AssignLink's MutateJiraProjectLink and
// swaps in-memory cloud_id after it. Under Option B, AssignLink cannot clear
// or produce a false non-mismatched status: both the project read model and
// admin links overview derive site_mismatch and effective_ready=false.
func TestLinkServiceRace_ResidualAssignOverwritesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationAssign {
			_, uErr := e.s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
			require.NoError(t, uErr)
		}
	}
	e.s.onAfterMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationAssign {
			e.cloudMu.Lock()
			e.cloud = "cloud-2"
			e.cloudMu.Unlock()
		}
	}

	_, _ = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.True(t, rm.Bindings[0].SiteMismatch)

	ov, err := e.svc.BuildAdminLinksOverview(ctx)
	require.NoError(t, err)
	require.Len(t, ov.Links, 1)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, ov.Links[0].Status.State)
	assert.False(t, ov.Links[0].EffectiveReady)
}

func raceSetSite(t *testing.T, e *raceTestEnv, siteURL, cloudID string) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"site_url": siteURL,
		"cloud_id": cloudID,
	})
	require.NoError(t, err)
	_, err = e.s.UpsertHubSetting(context.Background(), "jira", payload, "admin", -1, "managed")
	require.NoError(t, err)
	e.cloudMu.Lock()
	e.cloud = cloudID
	e.cloudMu.Unlock()
}

// Reproduces rev3-fixverify NEW-1 / rev1-fixverify-3 NEW-R2 (site switch-back):
// Bind Z under ASA a (b cannot see Z) -> switch site A->B -> reassign to b ->
// switch site back B->A. Z must derive reproof_required and effective_ready=false.
func TestLinkServiceRace_NEW1_ReassignWhileSiteAwayThenSwitchBack(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Z"})
	require.NoError(t, err)

	raceSetSite(t, e, "https://b.atlassian.net", "cloud-2")
	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: e.proj.ID, ServiceAccountID: e.b.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")
	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateReproofRequired, rm.Status.State)
	assert.False(t, rm.EffectiveReady, "Z was never proven by ASA b")
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rm.Bindings[0].State)
	assert.Equal(t, e.a.ID, rm.Bindings[0].VerifiedServiceAccountID)
}

// Reproduces rev3-fixverify NEW-1 / rev1-fixverify-3 NEW-R2 (disconnect/reconnect):
// Bind Z under a -> disconnect (no site) -> reassign to b -> reconnect cloud-1.
// Z must derive reproof_required and effective_ready=false.
func TestLinkServiceRace_NEW1_ReassignWhileDisconnectedThenReconnect(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Z"})
	require.NoError(t, err)

	raceSetSite(t, e, "", "")
	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: e.proj.ID, ServiceAccountID: e.b.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	// While disconnected, derived state is site_mismatch and not ready.
	rmDisc, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateSiteMismatch, rmDisc.Status.State)
	assert.False(t, rmDisc.EffectiveReady)

	// Reconnecting cloud-1 must expose reproof_required, never ok.
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")
	rmBack, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateReproofRequired, rmBack.Status.State)
	assert.False(t, rmBack.EffectiveReady)
	require.Len(t, rmBack.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rmBack.Bindings[0].State)
}

// Reproduces rev3-fixverify NEW-1 / rev1-fixverify-3 NEW-R2 (verify while away):
// X is proven by b, then b loses visibility to X (proof_failed + last_error_code).
// Switching site to cloud-2, running VerifyProject (which skips old-cloud X),
// and switching back to cloud-1 must preserve X's last_error_code and proof_failed.
func TestLinkServiceRace_NEW1_VerifyWhileSiteAwayPreservesError(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	// Reassign to b and bind X (b can see X).
	_, err := e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: e.proj.ID, ServiceAccountID: e.b.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)
	_, err = e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	// Revoke b's access to X and verify -> proof_failed with last_error_code.
	delete(e.prober.visible["tok-"+e.b.ID], "10001")
	_, err = e.svc.VerifyProject(ctx, e.proj.ID)
	require.NoError(t, err)

	rmFail, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateProofFailed, rmFail.Status.State)
	assert.False(t, rmFail.EffectiveReady)
	require.Len(t, rmFail.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateProofFailed, rmFail.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rmFail.Bindings[0].LastErrorCode)

	// Switch to cloud-2, run VerifyProject (old-cloud X is untouched), switch back.
	raceSetSite(t, e, "https://b.atlassian.net", "cloud-2")
	_, err = e.svc.VerifyProject(ctx, e.proj.ID)
	require.NoError(t, err)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	rmBack, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateProofFailed, rmBack.Status.State, "verify while away must not erase X's recorded error")
	assert.False(t, rmBack.EffectiveReady)
	require.Len(t, rmBack.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateProofFailed, rmBack.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rmBack.Bindings[0].LastErrorCode)
}

// Stale old-ASA proof committing after a reassign can only stamp the old ASA
// it ran with, so the binding still derives reproof_required under the new ASA.
func TestLinkServiceRace_StaleOldASAProofAfterReassignDerivesReproofRequired(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Z"})
	require.NoError(t, err)

	// Reassign to b (cannot see Z).
	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: e.proj.ID, ServiceAccountID: e.b.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	// Even if a late store-level proof for old ASA a commits without ExpectedServiceAccountID,
	// it can only stamp verified_service_account_id=a, which != b -> still reproof_required.
	bRow, err := e.s.GetJiraProjectBinding(ctx, e.proj.ID, "10003")
	require.NoError(t, err)
	require.NotNil(t, bRow.CheckedAt)
	_, err = e.s.MutateJiraProjectLink(ctx, e.proj.ID, store.JiraProjectLinkMutation{
		Kind:                  store.JiraLinkMutationVerify,
		ProofServiceAccountID: e.a.ID,
		BindingProofs: []store.JiraBindingProofResult{
			{JiraProjectID: "10003", CloudID: "cloud-1", Succeeded: true},
		},
		CheckedAt: bRow.CheckedAt.Add(time.Minute),
	})
	require.NoError(t, err)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateReproofRequired, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rm.Bindings[0].State)
}

// Assigning a project when no Jira site is configured must report effective_ready=false.
func TestLinkServiceRace_NoSiteAssignNotReady(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "", "")

	p2 := &store.Project{ID: uuid.New().String(), Name: "NoSiteProj", Slug: "no-site-proj-" + uuid.NewString()[:8]}
	require.NoError(t, e.s.CreateProject(ctx, p2))

	_, err := e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID: p2.ID, ServiceAccountID: e.a.ID, AccessLevel: store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, p2.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.False(t, rm.SiteConfigured)
	assert.False(t, rm.EffectiveReady)
	assert.Equal(t, jiraapp.DerivedLinkStateNoBindings, rm.Status.State)
}

// Reproduces rev4-R3:
// Verify V1 starts its proof at t1 seeing X ok; while V1 is in flight, V2 runs
// at t2 > t1 seeing X 404 and commits proof_failed with checked_at=t2. When V1
// attempts to commit with its proof-start timestamp t1, the per-row monotonic
// checked_at guard must reject V1 (ErrVersionConflict) and leave X proof_failed.
func TestLinkServiceRace_Rev4_StaleVerifyErasesNewerError(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	// V1 starts its proof at t1 seeing X ok; right before V1 commits, V2 runs
	// at t2 > t1 seeing X 404 and commits proof_failed.
	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationVerify {
			e.prober.mu.Lock()
			delete(e.prober.visible["tok-"+e.a.ID], "10001")
			e.prober.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			_, v2Err := e.svc.VerifyProject(ctx, e.proj.ID)
			require.NoError(t, v2Err)
		}
	}

	time.Sleep(2 * time.Millisecond)
	_, v1Err := e.svc.VerifyProject(ctx, e.proj.ID)
	require.ErrorIs(t, v1Err, store.ErrVersionConflict, "stale verify V1 must be rejected by per-row checked_at guard")

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateProofFailed, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateProofFailed, rm.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rm.Bindings[0].LastErrorCode)
}

// Reproduces rev4-R3 (bind variant):
// Bind starts proof at t1 seeing X ok; before Bind commits, Verify runs at
// t2 > t1 seeing X 404 and records proof_failed with checked_at=t2. Bind must
// not clear the newer error (returns ErrVersionConflict) and X stays proof_failed.
func TestLinkServiceRace_Rev4_StaleBindDoesNotClearNewerError(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	// Mark X failed via Verify first so a subsequent re-bind would normally update it.
	delete(e.prober.visible["tok-"+e.a.ID], "10001")
	time.Sleep(2 * time.Millisecond)
	_, err = e.svc.VerifyProject(ctx, e.proj.ID)
	require.NoError(t, err)

	// Restore X for Bind's proof, then have a newer Verify fail right before Bind commits.
	e.prober.visible["tok-"+e.a.ID]["10001"] = jiraapp.JiraProject{ID: "10001", Key: "X"}
	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationBind {
			e.prober.mu.Lock()
			delete(e.prober.visible["tok-"+e.a.ID], "10001")
			e.prober.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			_, vErr := e.svc.VerifyProject(ctx, e.proj.ID)
			require.NoError(t, vErr)
		}
	}

	time.Sleep(2 * time.Millisecond)
	_, bErr := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.ErrorIs(t, bErr, store.ErrVersionConflict, "stale bind must not clear a newer proof_failed error")

	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	assert.Equal(t, jiraapp.DerivedLinkStateProofFailed, rm.Status.State)
	assert.False(t, rm.EffectiveReady)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateProofFailed, rm.Bindings[0].State)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, rm.Bindings[0].LastErrorCode)
}

// Reproduces rev5-O2 (design ruling (b)):
// ABC=10000 bound on site A -> forced switch to site B -> bind XYZ=10000
// collides on numeric ID with a different key and must return
// JiraPreviousSiteBindingConflictError naming ABC while leaving ABC untouched.
// Re-binding same key ABC=10000 on site B still updates in place (updated=true).
func TestLinkServiceRace_Rev5_PreviousSiteBindingConflict(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-A")

	e.prober.mu.Lock()
	e.prober.visible["tok-"+e.a.ID]["ABC"] = jiraapp.JiraProject{ID: "10000", Key: "ABC", Name: "Alpha"}
	e.prober.visible["tok-"+e.a.ID]["10000"] = jiraapp.JiraProject{ID: "10000", Key: "ABC", Name: "Alpha"}
	e.prober.mu.Unlock()

	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "ABC"})
	require.NoError(t, err)

	// Forced switch to site B, where numeric id 10000 belongs to XYZ.
	raceSetSite(t, e, "https://b.atlassian.net", "cloud-B")
	e.prober.mu.Lock()
	e.prober.visible["tok-"+e.a.ID]["XYZ"] = jiraapp.JiraProject{ID: "10000", Key: "XYZ", Name: "Xray"}
	e.prober.mu.Unlock()

	time.Sleep(2 * time.Millisecond)
	_, err = e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "XYZ"})
	require.ErrorIs(t, err, store.ErrJiraPreviousSiteBindingConflict)
	var conflictErr *store.JiraPreviousSiteBindingConflictError
	require.ErrorAs(t, err, &conflictErr)
	assert.Equal(t, "ABC", conflictErr.ExistingKey)
	assert.Equal(t, "cloud-A", conflictErr.ExistingCloudID)
	assert.Equal(t, "10000", conflictErr.JiraProjectID)
	assert.Equal(t, "XYZ", conflictErr.RequestedKey)

	// ABC row must remain untouched on cloud-A (deriving site_mismatch on B).
	rm, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	require.Len(t, rm.Bindings, 1)
	assert.Equal(t, "ABC", rm.Bindings[0].JiraProjectKey)
	assert.Equal(t, "cloud-A", rm.Bindings[0].CloudID)
	assert.Equal(t, jiraapp.DerivedBindingStateSiteMismatch, rm.Bindings[0].State)

	// Same-key path (ABC=10000 on site B) still updates in place.
	time.Sleep(2 * time.Millisecond)
	res, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "ABC"})
	require.NoError(t, err)
	assert.False(t, res.Created)
	assert.True(t, res.Updated)
	assert.Equal(t, "cloud-B", res.Binding.CloudID)
	assert.Equal(t, "ABC", res.Binding.JiraProjectKey)
}

// Reproduces rev5-O4 (and rev5-fv F1):
// AssignLink(read_write) checks write:jira-work on the unlocked ASA read, then
// a concurrent ASA status update drops write:jira-work before
// MutateJiraProjectLink acquires FOR UPDATE on the ASA row. Assign must
// re-check granted_scopes under the lock and return
// ErrCodeAccessLevelNotAllowed (HTTP 422), leaving the link unchanged.
func TestLinkServiceRace_Rev5_AssignRechecksWriteScopeUnderLock(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	// Persist write:jira-work via UpdateJiraServiceAccountStatus (which actually
	// writes granted_scopes) so AssignLink passes its unlocked pre-check.
	withWrite := []string{"read:jira-work", jiraapp.WriteScopeRequired}
	updated, err := e.s.UpdateJiraServiceAccountStatus(ctx, e.b.ID, store.JiraServiceAccountStatusUpdate{
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		CheckedAt:     time.Now().Add(time.Second),
		GrantedScopes: &withWrite,
	})
	require.NoError(t, err)
	require.True(t, updated)
	got, err := e.s.GetJiraServiceAccount(ctx, e.b.ID)
	require.NoError(t, err)
	require.Contains(t, got.GrantedScopes, jiraapp.WriteScopeRequired, "precondition: write scope persisted")

	// Right before MutateJiraProjectLink(Assign) executes, drop write:jira-work from ASA b.
	mutateReached := false
	e.s.onMutate = func(op store.JiraProjectLinkMutation) {
		if op.Kind == store.JiraLinkMutationAssign {
			mutateReached = true
			readOnly := []string{"read:jira-work"}
			ok, uErr := e.s.UpdateJiraServiceAccountStatus(ctx, e.b.ID, store.JiraServiceAccountStatusUpdate{
				Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
				CheckedAt:     time.Now().Add(2 * time.Second),
				GrantedScopes: &readOnly,
			})
			require.NoError(t, uErr)
			require.True(t, ok)
		}
	}

	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
	})
	require.True(t, mutateReached, "AssignLink must pass unlocked pre-check and reach MutateJiraProjectLink(Assign)")
	var je *jiraapp.Error
	require.ErrorAs(t, err, &je)
	assert.Equal(t, jiraapp.ErrCodeAccessLevelNotAllowed, je.Code)

	// Link must still point to ASA a with read access.
	link, err := e.s.GetJiraProjectLink(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Equal(t, e.a.ID, link.ServiceAccountID)
	assert.Equal(t, store.JiraAccessLevelRead, link.AccessLevel)
}

// Kills rev3-fv optional (b) surviving mutant (2):
// Reassign a -> b while site is away (leaving Z stamped with a, deriving
// reproof_required when site returns), then b re-binds Z (succeeds): Bind's
// needsUpdate check on verified_service_account_id must update Z in place
// (updated=true, stamp=b, derived state=ok, effective_ready=true) rather than
// deduping and leaving Z reproof_required.
func TestLinkServiceRace_Rev5_RebindReproofRequiredByNewASAClearsState(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	// Allow ASA b to see X (already allowed in newRaceTestEnv). Bind X with ASA a.
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	// Switch site away, reassign a -> b (no re-proof), switch back to cloud-1.
	raceSetSite(t, e, "https://b.atlassian.net", "cloud-2")
	_, err = e.svc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        e.proj.ID,
		ServiceAccountID: e.b.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	require.NoError(t, err)
	raceSetSite(t, e, "https://a.atlassian.net", "cloud-1")

	rmBefore, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	require.Len(t, rmBefore.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, rmBefore.Bindings[0].State)
	assert.False(t, rmBefore.EffectiveReady)

	// Now ASA b re-binds X on cloud-1: must update in place (updated=true) and stamp b.
	time.Sleep(2 * time.Millisecond)
	res, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)
	assert.False(t, res.Created)
	assert.True(t, res.Updated, "re-binding a reproof_required row under the new ASA must update in place")
	assert.Equal(t, e.b.ID, res.Binding.VerifiedServiceAccountID)

	rmAfter, err := e.svc.BuildProjectJiraReadModel(ctx, e.proj.ID, jiraapp.ProjectReadModelOptions{})
	require.NoError(t, err)
	require.Len(t, rmAfter.Bindings, 1)
	assert.Equal(t, jiraapp.DerivedBindingStateOK, rmAfter.Bindings[0].State)
	assert.Equal(t, e.b.ID, rmAfter.Bindings[0].VerifiedServiceAccountID)
	assert.True(t, rmAfter.EffectiveReady)
}
