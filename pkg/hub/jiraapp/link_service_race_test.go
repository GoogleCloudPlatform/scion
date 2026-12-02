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
	mu       sync.Mutex
	onList   func()
	onMutate func(op store.JiraProjectLinkMutation)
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
	h.mu.Unlock()
	if fn != nil {
		fn(op)
	}
	return h.CompositeStore.MutateJiraProjectLink(ctx, projectID, op)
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
		SiteConfigFunc: func() jiraapp.SiteConfig {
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

	link, err := e.s.GetJiraProjectLink(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Equal(t, e.b.ID, link.ServiceAccountID)
	assert.Equal(t, store.JiraLinkStateBindingLost, link.Status.State, "unbind must not erase concurrent reassign's binding_lost")
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, link.Status.Bindings["10003"])
}

// Reproduces rev-2 R3:
// A forced site change commits while BindProject's proof is in flight.
// BindProject must abort with ErrVersionConflict (409), insert no stale-site
// binding, and leave link state=site_mismatch.
func TestLinkServiceRace_SiteChangeDuringBindPreservesSiteMismatch(t *testing.T) {
	ctx := context.Background()
	e := newRaceTestEnv(t)
	_, err := e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "X"})
	require.NoError(t, err)

	var once sync.Once
	e.prober.hook = func(_, _, k string) {
		if k == "Y" {
			once.Do(func() {
				_, mErr := e.s.MarkAllJiraProjectLinksSiteMismatch(ctx, time.Now())
				require.NoError(t, mErr)
				e.cloudMu.Lock()
				e.cloud = "cloud-2"
				e.cloudMu.Unlock()
			})
		}
	}

	_, err = e.svc.BindProject(ctx, jiraapp.BindProjectInput{ProjectID: e.proj.ID, JiraProjectKey: "Y"})
	require.ErrorIs(t, err, store.ErrVersionConflict)

	link, err := e.s.GetJiraProjectLink(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateSiteMismatch, link.Status.State)
	bs, err := e.s.ListJiraProjectBindings(ctx, e.proj.ID)
	require.NoError(t, err)
	assert.Len(t, bs, 1, "stale-site binding Y must not be inserted")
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
