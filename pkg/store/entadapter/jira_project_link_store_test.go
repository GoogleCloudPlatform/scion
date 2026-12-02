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

package entadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func seedJiraLinkTestProject(t *testing.T, s *CompositeStore, name, slug string) *store.Project {
	t.Helper()
	p := &store.Project{
		ID:   uuid.New().String(),
		Name: name,
		Slug: slug,
	}
	require.NoError(t, s.CreateProject(context.Background(), p))
	return p
}

func seedJiraLinkTestASA(t *testing.T, s *CompositeStore, name, accountID string) *store.JiraServiceAccount {
	t.Helper()
	sa := &store.JiraServiceAccount{
		Name:          name,
		ClientID:      "cid-" + name,
		AccountID:     accountID,
		DisplayName:   "Display " + name,
		GrantedScopes: []string{"read:jira-work", "write:jira-work", "read:jira-user"},
		Status: store.JiraServiceAccountStatus{
			State: store.JiraASAStateOK,
		},
	}
	require.NoError(t, s.CreateJiraServiceAccount(context.Background(), sa))
	return sa
}

func TestJiraProjectLinkStore_CRUDListAndCount(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p1 := seedJiraLinkTestProject(t, s, "Alpha", "alpha")
	p2 := seedJiraLinkTestProject(t, s, "Beta", "beta")
	asa1 := seedJiraLinkTestASA(t, s, "asa-one", "712020:one")
	asa2 := seedJiraLinkTestASA(t, s, "asa-two", "712020:two")

	// Missing project or ASA -> ErrNotFound.
	err := s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        uuid.New().String(),
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	err = s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p1.ID,
		ServiceAccountID: uuid.New().String(),
		AccessLevel:      store.JiraAccessLevelRead,
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	checkedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	l1 := &store.JiraProjectLink{
		ProjectID:        p1.ID,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		TriggersEnabled:  true,
		Status: store.JiraProjectLinkStatus{
			State:     store.JiraLinkStateOK,
			CheckedAt: &checkedAt,
		},
		CreatedBy: "admin-1",
	}
	require.NoError(t, s.CreateJiraProjectLink(ctx, l1))
	assert.Equal(t, p1.ID, l1.ProjectID)
	assert.Equal(t, asa1.ID, l1.ServiceAccountID)
	assert.Equal(t, store.JiraAccessLevelReadWrite, l1.AccessLevel)
	assert.True(t, l1.TriggersEnabled)
	assert.Equal(t, store.JiraLinkStateOK, l1.Status.State)

	// Duplicate link for same project -> ErrJiraProjectLinkExists (wraps ErrAlreadyExists).
	err = s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p1.ID,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	assert.ErrorIs(t, err, store.ErrJiraProjectLinkExists)
	assert.ErrorIs(t, err, store.ErrAlreadyExists)

	l2 := &store.JiraProjectLink{
		ProjectID:        p2.ID,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	}
	require.NoError(t, s.CreateJiraProjectLink(ctx, l2))
	assert.Equal(t, store.JiraLinkStateUnverified, l2.Status.State)

	got, err := s.GetJiraProjectLink(ctx, p1.ID)
	require.NoError(t, err)
	assert.Equal(t, l1.ServiceAccountID, got.ServiceAccountID)
	assert.Equal(t, l1.AccessLevel, got.AccessLevel)
	assert.Equal(t, l1.TriggersEnabled, got.TriggersEnabled)

	_, err = s.GetJiraProjectLink(ctx, uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)

	all, err := s.ListJiraProjectLinks(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	byASA1, err := s.ListJiraProjectLinksByASA(ctx, asa1.ID)
	require.NoError(t, err)
	assert.Len(t, byASA1, 2)

	cnt1, err := s.CountJiraProjectLinksByASA(ctx, asa1.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, cnt1)

	cnt2, err := s.CountJiraProjectLinksByASA(ctx, asa2.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, cnt2)

	// Delete link removes it; ASA stays.
	require.NoError(t, s.DeleteJiraProjectLink(ctx, p2.ID))
	_, err = s.GetJiraProjectLink(ctx, p2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.DeleteJiraProjectLink(ctx, p2.ID), store.ErrNotFound)

	stillASA1, err := s.GetJiraServiceAccount(ctx, asa1.ID)
	require.NoError(t, err)
	assert.Equal(t, asa1.ID, stillASA1.ID)
}

func TestJiraProjectLinkStore_OptimisticConcurrencyAndStatusGuard(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p := seedJiraLinkTestProject(t, s, "OCC", "occ")
	asa1 := seedJiraLinkTestASA(t, s, "asa-occ-1", "712020:occ1")
	asa2 := seedJiraLinkTestASA(t, s, "asa-occ-2", "712020:occ2")

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	link := &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		TriggersEnabled:  true,
		Status: store.JiraProjectLinkStatus{
			State:     store.JiraLinkStateOK,
			CheckedAt: &t1,
		},
	}
	require.NoError(t, s.CreateJiraProjectLink(ctx, link))
	origUpdated := link.Updated

	// Update status with older/equal checked_at -> skipped (applied=false).
	t0 := t1.Add(-time.Minute)
	applied, err := s.UpdateJiraProjectLinkStatus(ctx, p.ID, store.JiraProjectLinkStatusUpdate{
		Status:    store.JiraProjectLinkStatus{State: store.JiraLinkStateBindingLost, Bindings: map[string]string{"10001": "jira_project_not_visible"}},
		CheckedAt: t0,
	})
	require.NoError(t, err)
	assert.False(t, applied)

	applied, err = s.UpdateJiraProjectLinkStatus(ctx, p.ID, store.JiraProjectLinkStatusUpdate{
		Status:    store.JiraProjectLinkStatus{State: store.JiraLinkStateBindingLost},
		CheckedAt: t1,
	})
	require.NoError(t, err)
	assert.False(t, applied)

	// Update status with strictly newer checked_at -> applied, Updated preserved.
	t2 := t1.Add(time.Minute)
	applied, err = s.UpdateJiraProjectLinkStatus(ctx, p.ID, store.JiraProjectLinkStatusUpdate{
		Status: store.JiraProjectLinkStatus{
			State:    store.JiraLinkStateBindingLost,
			Bindings: map[string]string{"10001": "jira_project_not_visible"},
		},
		CheckedAt: t2,
	})
	require.NoError(t, err)
	assert.True(t, applied)

	afterStatus, err := s.GetJiraProjectLink(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, origUpdated, afterStatus.Updated, "status update must preserve Updated for OCC")
	assert.Equal(t, store.JiraLinkStateBindingLost, afterStatus.Status.State)
	assert.Equal(t, "jira_project_not_visible", afterStatus.Status.Bindings["10001"])

	// Admin link update succeeds with origUpdated and preserves status + triggers_enabled.
	link.ServiceAccountID = asa2.ID
	link.AccessLevel = store.JiraAccessLevelReadWrite
	require.NoError(t, s.UpdateJiraProjectLink(ctx, link, origUpdated))
	assert.True(t, link.Updated.After(origUpdated))

	// Stale expectedUpdated -> ErrVersionConflict.
	link.AccessLevel = store.JiraAccessLevelRead
	err = s.UpdateJiraProjectLink(ctx, link, origUpdated)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	reloaded, err := s.GetJiraProjectLink(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, asa2.ID, reloaded.ServiceAccountID)
	assert.Equal(t, store.JiraAccessLevelReadWrite, reloaded.AccessLevel)
	assert.True(t, reloaded.TriggersEnabled)
	assert.Equal(t, store.JiraLinkStateBindingLost, reloaded.Status.State)
}

func TestJiraProjectLinkStore_BindingsAndDedup(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p := seedJiraLinkTestProject(t, s, "Bind", "bind")
	asa := seedJiraLinkTestASA(t, s, "asa-bind", "712020:bind")

	// Binding without a parent link -> ErrNotFound.
	_, _, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:      p.ID,
		CloudID:        "cloud-1",
		JiraProjectID:  "10001",
		JiraProjectKey: "ENG",
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
	}))

	v1 := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	b1, created, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:      p.ID,
		CloudID:        "cloud-1",
		JiraProjectID:  "10001",
		JiraProjectKey: "ENG",
		VerifiedAt:     v1,
		CreatedBy:      "user-1",
	})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "10001", b1.JiraProjectID)
	assert.Equal(t, "ENG", b1.JiraProjectKey)

	// Duplicate (project_id, jira_project_id) returns existing row without error.
	b1Dup, created, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:      p.ID,
		CloudID:        "cloud-1",
		JiraProjectID:  "10001",
		JiraProjectKey: "ENG",
		VerifiedAt:     v1.Add(time.Hour),
		CreatedBy:      "user-2",
	})
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, b1.ID, b1Dup.ID)
	assert.Equal(t, "user-1", b1Dup.CreatedBy)

	// Second Jira project on same Scion project succeeds.
	_, created, err = s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:      p.ID,
		CloudID:        "cloud-1",
		JiraProjectID:  "10002",
		JiraProjectKey: "APP",
		VerifiedAt:     v1,
	})
	require.NoError(t, err)
	assert.True(t, created)

	list, err := s.ListJiraProjectBindings(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "APP", list[0].JiraProjectKey)
	assert.Equal(t, "ENG", list[1].JiraProjectKey)

	got, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, b1.ID, got.ID)

	require.NoError(t, s.DeleteJiraProjectBinding(ctx, p.ID, "10001"))
	_, err = s.GetJiraProjectBinding(ctx, p.ID, "10001")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, s.DeleteJiraProjectBinding(ctx, p.ID, "10001"), store.ErrNotFound)
}

func TestJiraProjectLinkStore_FKCascadeRestrictAndForceDelete(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p1 := seedJiraLinkTestProject(t, s, "Cascade", "cascade")
	p2 := seedJiraLinkTestProject(t, s, "ForceOne", "force-one")
	p3 := seedJiraLinkTestProject(t, s, "Untouched", "untouched")
	asa1 := seedJiraLinkTestASA(t, s, "asa-fk-1", "712020:fk1")
	asa2 := seedJiraLinkTestASA(t, s, "asa-fk-2", "712020:fk2")

	for _, pair := range []struct {
		p   *store.Project
		asa *store.JiraServiceAccount
		jid string
		key string
	}{
		{p1, asa1, "10001", "CAS"},
		{p2, asa1, "10002", "FRC"},
		{p3, asa2, "10003", "UNT"},
	} {
		require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
			ProjectID:        pair.p.ID,
			ServiceAccountID: pair.asa.ID,
			AccessLevel:      store.JiraAccessLevelReadWrite,
		}))
		_, created, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
			ProjectID:      pair.p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  pair.jid,
			JiraProjectKey: pair.key,
		})
		require.NoError(t, err)
		require.True(t, created)
	}

	// 1. ON DELETE RESTRICT prevents deleting ASA while linked.
	err := s.DeleteJiraServiceAccount(ctx, asa1.ID)
	assert.ErrorIs(t, err, store.ErrJiraServiceAccountInUse)

	// 2. Deleting Scion project p1 through CompositeStore.DeleteProject cascades
	// to its link and bindings, while asa1 stays in the pool.
	require.NoError(t, s.DeleteProject(ctx, p1.ID))

	_, err = s.GetJiraProjectLink(ctx, p1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	b1, err := s.ListJiraProjectBindings(ctx, p1.ID)
	require.NoError(t, err)
	assert.Empty(t, b1)

	stillASA1, err := s.GetJiraServiceAccount(ctx, asa1.ID)
	require.NoError(t, err)
	assert.Equal(t, asa1.ID, stillASA1.ID)

	// 3. asa1 is still referenced by p2, so plain delete still fails with RESTRICT.
	err = s.DeleteJiraServiceAccount(ctx, asa1.ID)
	assert.ErrorIs(t, err, store.ErrJiraServiceAccountInUse)

	// 4. ForceDeleteJiraServiceAccount removes p2's link + bindings + asa1 atomically,
	// leaving p3's link + bindings + asa2 intact.
	deletedProjectIDs, err := s.ForceDeleteJiraServiceAccount(ctx, asa1.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{p2.ID}, deletedProjectIDs)

	_, err = s.GetJiraServiceAccount(ctx, asa1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetJiraProjectLink(ctx, p2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	b2, err := s.ListJiraProjectBindings(ctx, p2.ID)
	require.NoError(t, err)
	assert.Empty(t, b2)

	// asa2 and p3 are untouched.
	_, err = s.GetJiraServiceAccount(ctx, asa2.ID)
	require.NoError(t, err)
	_, err = s.GetJiraProjectLink(ctx, p3.ID)
	require.NoError(t, err)
	b3, err := s.ListJiraProjectBindings(ctx, p3.ID)
	require.NoError(t, err)
	assert.Len(t, b3, 1)

	// Force-deleting a missing ASA returns ErrNotFound.
	_, err = s.ForceDeleteJiraServiceAccount(ctx, uuid.New().String())
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestJiraProjectLinkStore_MarkAllSiteMismatch(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p1 := seedJiraLinkTestProject(t, s, "Site1", "site-1")
	p2 := seedJiraLinkTestProject(t, s, "Site2", "site-2")
	asa := seedJiraLinkTestASA(t, s, "asa-site", "712020:site")

	futureChecked := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	l1 := &store.JiraProjectLink{
		ProjectID:        p1.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		Status: store.JiraProjectLinkStatus{
			State:     store.JiraLinkStateOK,
			CheckedAt: &futureChecked,
		},
	}
	l2 := &store.JiraProjectLink{
		ProjectID:        p2.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		Status: store.JiraProjectLinkStatus{
			State: store.JiraLinkStateUnverified,
		},
	}
	require.NoError(t, s.CreateJiraProjectLink(ctx, l1))
	require.NoError(t, s.CreateJiraProjectLink(ctx, l2))

	origUpd1 := l1.Updated
	origUpd2 := l2.Updated

	// Mark all links site_mismatch with a timestamp earlier than l1's checked_at:
	// l1's checked_at must still advance monotonically past futureChecked.
	n, err := s.MarkAllJiraProjectLinksSiteMismatch(ctx, futureChecked.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	got1, err := s.GetJiraProjectLink(ctx, p1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateSiteMismatch, got1.Status.State)
	require.NotNil(t, got1.Status.CheckedAt)
	assert.True(t, got1.Status.CheckedAt.After(futureChecked))
	assert.Equal(t, origUpd1, got1.Updated)

	got2, err := s.GetJiraProjectLink(ctx, p2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.JiraLinkStateSiteMismatch, got2.Status.State)
	require.NotNil(t, got2.Status.CheckedAt)
	assert.Equal(t, origUpd2, got2.Updated)
}

func TestJiraProjectLinkStore_ExpectedASAPredicateAndAtomicUpdate(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p := seedJiraLinkTestProject(t, s, "Guard", "guard")
	asa1 := seedJiraLinkTestASA(t, s, "asa-guard-1", "712020:g1")
	asa2 := seedJiraLinkTestASA(t, s, "asa-guard-2", "712020:g2")

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	link := &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		Status: store.JiraProjectLinkStatus{
			State:     store.JiraLinkStateOK,
			CheckedAt: &t1,
		},
	}
	require.NoError(t, s.CreateJiraProjectLink(ctx, link))

	// 1. CreateJiraProjectBinding with mismatched ExpectedServiceAccountID fails with ErrJiraLinkServiceAccountChanged.
	_, _, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:                p.ID,
		CloudID:                  "cloud-1",
		JiraProjectID:            "10001",
		JiraProjectKey:           "ENG",
		ExpectedServiceAccountID: asa2.ID,
	})
	assert.ErrorIs(t, err, store.ErrJiraLinkServiceAccountChanged)
	assert.ErrorIs(t, err, store.ErrVersionConflict)
	bindings, err := s.ListJiraProjectBindings(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)

	// Matching ExpectedServiceAccountID succeeds.
	b, created, err := s.CreateJiraProjectBinding(ctx, &store.JiraProjectBinding{
		ProjectID:                p.ID,
		CloudID:                  "cloud-1",
		JiraProjectID:            "10001",
		JiraProjectKey:           "ENG",
		ExpectedServiceAccountID: asa1.ID,
	})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "10001", b.JiraProjectID)

	// 2. UpdateJiraProjectLinkStatus with mismatched ExpectedServiceAccountID returns ErrJiraLinkServiceAccountChanged.
	applied, err := s.UpdateJiraProjectLinkStatus(ctx, p.ID, store.JiraProjectLinkStatusUpdate{
		Status:                   store.JiraProjectLinkStatus{State: store.JiraLinkStateBindingLost},
		CheckedAt:                t1.Add(time.Minute),
		ExpectedServiceAccountID: asa2.ID,
	})
	assert.False(t, applied)
	assert.ErrorIs(t, err, store.ErrJiraLinkServiceAccountChanged)

	// 3. UpdateJiraProjectLinkWithStatus persists reassignment + status atomically.
	stale := link.Updated.Add(-time.Second)
	next := *link
	next.ServiceAccountID = asa2.ID
	next.AccessLevel = store.JiraAccessLevelReadWrite
	err = s.UpdateJiraProjectLinkWithStatus(ctx, &next, stale, &store.JiraProjectLinkStatusUpdate{
		Status: store.JiraProjectLinkStatus{
			State:    store.JiraLinkStateBindingLost,
			Bindings: map[string]string{"10001": "jira_project_not_visible"},
		},
		CheckedAt: t1.Add(2 * time.Minute),
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	require.NoError(t, s.UpdateJiraProjectLinkWithStatus(ctx, &next, link.Updated, &store.JiraProjectLinkStatusUpdate{
		Status: store.JiraProjectLinkStatus{
			State:    store.JiraLinkStateBindingLost,
			Bindings: map[string]string{"10001": "jira_project_not_visible"},
		},
		CheckedAt: t1.Add(2 * time.Minute),
	}))
	assert.Equal(t, asa2.ID, next.ServiceAccountID)
	assert.Equal(t, store.JiraLinkStateBindingLost, next.Status.State)
	assert.Equal(t, "jira_project_not_visible", next.Status.Bindings["10001"])
}

// TestJiraProjectLinkStore_MutateConcurrencyProbe exercises concurrent
// ForceDelete, MutateJiraProjectLink (Assign/Bind/Unbind/Verify),
// MarkAllJiraProjectLinksSiteMismatch, and CreateJiraProjectLink to verify
// deadlock-free global lock ordering (rev2-O1) and FK integrity on both SQLite
// and PostgreSQL.
func TestJiraProjectLinkStore_MutateConcurrencyProbe(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	bg := context.Background()

	var mu sync.Mutex
	unexpected := map[string]int{}
	note := func(op string, err error) {
		if err == nil ||
			errors.Is(err, store.ErrNotFound) ||
			errors.Is(err, store.ErrVersionConflict) ||
			errors.Is(err, store.ErrJiraServiceAccountInUse) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		msg := err.Error()
		if len(msg) > 120 {
			msg = msg[:120]
		}
		unexpected[op+": "+msg]++
	}

	timeouts := 0
	for it := 0; it < 20; it++ {
		a := seedJiraLinkTestASA(t, s, fmt.Sprintf("ca%d", it), fmt.Sprintf("acc-ca%d", it))
		b := seedJiraLinkTestASA(t, s, fmt.Sprintf("cb%d", it), fmt.Sprintf("acc-cb%d", it))
		var ps []*store.Project
		for i := 0; i < 4; i++ {
			p := seedJiraLinkTestProject(t, s, fmt.Sprintf("cp%d-%d", it, i), fmt.Sprintf("cp%d-%d", it, i))
			require.NoError(t, s.CreateJiraProjectLink(bg, &store.JiraProjectLink{
				ProjectID: p.ID, ServiceAccountID: a.ID, AccessLevel: store.JiraAccessLevelRead,
			}))
			_, err := s.MutateJiraProjectLink(bg, p.ID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationBind,
				ExpectedServiceAccountID: a.ID,
				Binding: &store.JiraProjectBinding{
					ProjectID: p.ID, CloudID: "c", JiraProjectID: "1", JiraProjectKey: "K",
				},
				CheckedAt: time.Now(),
			})
			require.NoError(t, err)
			ps = append(ps, p)
		}

		ctx, cancel := context.WithTimeout(bg, 15*time.Second)
		var wg sync.WaitGroup
		run := func(op string, f func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				note(op, f())
			}()
		}

		run("force", func() error { _, err := s.ForceDeleteJiraServiceAccount(ctx, a.ID); return err })
		run("assign", func() error {
			l, err := s.GetJiraProjectLink(ctx, ps[0].ID)
			if err != nil {
				return err
			}
			st := store.JiraProjectLinkStatus{State: store.JiraLinkStateOK}
			_, err = s.MutateJiraProjectLink(ctx, ps[0].ID, store.JiraProjectLinkMutation{
				Kind:               store.JiraLinkMutationAssign,
				ServiceAccountID:   b.ID,
				AccessLevel:        store.JiraAccessLevelRead,
				ExpectedUpdated:    l.Updated,
				CheckBindingSet:    true,
				ExpectedBindingIDs: []string{"1"},
				Status:             &st,
				CheckedAt:          time.Now(),
			})
			return err
		})
		run("bind", func() error {
			_, err := s.MutateJiraProjectLink(ctx, ps[1].ID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationBind,
				ExpectedServiceAccountID: a.ID,
				Binding: &store.JiraProjectBinding{
					ProjectID: ps[1].ID, CloudID: "c", JiraProjectID: "2", JiraProjectKey: "K2",
				},
				CheckedAt: time.Now(),
			})
			return err
		})
		run("unbind", func() error {
			_, err := s.MutateJiraProjectLink(ctx, ps[2].ID, store.JiraProjectLinkMutation{
				Kind:          store.JiraLinkMutationUnbind,
				JiraProjectID: "1",
				CheckedAt:     time.Now(),
			})
			return err
		})
		run("verify", func() error {
			st := store.JiraProjectLinkStatus{State: store.JiraLinkStateOK}
			_, err := s.MutateJiraProjectLink(ctx, ps[3].ID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationVerify,
				ExpectedServiceAccountID: a.ID,
				CheckBindingSet:          true,
				ExpectedBindingIDs:       []string{"1"},
				Status:                   &st,
				CheckedAt:                time.Now().Add(time.Second),
			})
			return err
		})
		run("markall", func() error { _, err := s.MarkAllJiraProjectLinksSiteMismatch(ctx, time.Now()); return err })
		run("newlink", func() error {
			p := seedJiraLinkTestProject(t, s, fmt.Sprintf("cn%d", it), fmt.Sprintf("cn%d", it))
			return s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
				ProjectID: p.ID, ServiceAccountID: a.ID, AccessLevel: store.JiraAccessLevelRead,
			})
		})

		wg.Wait()
		if ctx.Err() != nil {
			timeouts++
		}
		cancel()

		if _, err := s.GetJiraServiceAccount(bg, a.ID); errors.Is(err, store.ErrNotFound) {
			n, _ := s.CountJiraProjectLinksByASA(bg, a.ID)
			require.Zero(t, n, "links must never reference a deleted ASA")
		}
	}

	for k := range unexpected {
		if strings.Contains(k, "deadlock") {
			t.Errorf("deadlock observed: %s", k)
		}
	}
	require.Empty(t, unexpected, "unexpected concurrency errors: %v", unexpected)
	require.Zero(t, timeouts)
}
