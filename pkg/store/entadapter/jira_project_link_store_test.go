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
	"encoding/json"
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

	byASA2, err := s.ListJiraProjectLinksByASA(ctx, asa2.ID)
	require.NoError(t, err)
	assert.Empty(t, byASA2)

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
	bRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-1",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedAt:               t1,
			VerifiedServiceAccountID: asa1.ID,
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)
	origUpdated := bRes.Link.Updated

	// Verify with older or equal per-row checked_at -> ErrVersionConflict (rev3-O2 monotonic guard).
	failProof := []store.JiraBindingProofResult{
		{JiraProjectID: "10001", CloudID: "cloud-1", Succeeded: false, LastErrorCode: "jira_project_not_visible"},
	}
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                  store.JiraLinkMutationVerify,
		ProofServiceAccountID: asa1.ID,
		BindingProofs:         failProof,
		CheckedAt:             t1.Add(-time.Minute),
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "older checked_at must be rejected")

	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                  store.JiraLinkMutationVerify,
		ProofServiceAccountID: asa1.ID,
		BindingProofs:         failProof,
		CheckedAt:             t1,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict, "equal checked_at must be rejected")

	// Verify with strictly newer checked_at -> applied to row, Updated preserved, VerifiedServiceAccountID unchanged on failure.
	t2 := t1.Add(time.Minute)
	vRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                  store.JiraLinkMutationVerify,
		ProofServiceAccountID: asa1.ID,
		CheckBindingSet:       true,
		ExpectedBindingIDs:    []string{"10001"},
		BindingProofs:         failProof,
		CheckedAt:             t2,
	})
	require.NoError(t, err)
	assert.Equal(t, origUpdated, vRes.Link.Updated, "verify must preserve Updated for OCC")
	gotB, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, "jira_project_not_visible", gotB.LastErrorCode)
	assert.Equal(t, asa1.ID, gotB.VerifiedServiceAccountID)
	require.NotNil(t, gotB.CheckedAt)
	assert.Equal(t, t2, *gotB.CheckedAt)

	// Admin link update via Mutate(Assign) succeeds with origUpdated and preserves triggers_enabled.
	aRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		ExpectedUpdated:  origUpdated,
	})
	require.NoError(t, err)
	assert.True(t, aRes.Link.Updated.After(origUpdated))

	// Stale expectedUpdated -> ErrVersionConflict.
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  origUpdated,
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	reloaded, err := s.GetJiraProjectLink(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, asa2.ID, reloaded.ServiceAccountID)
	assert.Equal(t, store.JiraAccessLevelReadWrite, reloaded.AccessLevel)
	assert.True(t, reloaded.TriggersEnabled)
}

func TestJiraProjectLinkStore_BindingsDedupReproofAndCloudCheck(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	p := seedJiraLinkTestProject(t, s, "Bind", "bind")
	asa := seedJiraLinkTestASA(t, s, "asa-bind", "712020:bind")

	// Binding without a parent link -> ErrNotFound.
	_, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
		},
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
	}))

	v1 := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	res1, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		ExpectedCloudID:          "cloud-1",
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
			VerifiedAt:     v1,
			CreatedBy:      "user-1",
		},
	})
	require.NoError(t, err)
	assert.True(t, res1.Created)
	assert.False(t, res1.Updated)
	assert.Equal(t, "10001", res1.Binding.JiraProjectID)
	assert.Equal(t, "ENG", res1.Binding.JiraProjectKey)

	// Same-cloud duplicate returns existing row (created=false, updated=false).
	resDup, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		ExpectedCloudID:          "cloud-1",
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
			VerifiedAt:     v1.Add(time.Hour),
			CreatedBy:      "user-2",
		},
	})
	require.NoError(t, err)
	assert.False(t, resDup.Created)
	assert.False(t, resDup.Updated)
	assert.Equal(t, res1.Binding.ID, resDup.Binding.ID)
	assert.Equal(t, "user-1", resDup.Binding.CreatedBy)

	// Re-proof on a new cloud with the SAME key updates the existing row in place (created=false, updated=true).
	v2 := v1.Add(2 * time.Hour)
	resUpd, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		ExpectedCloudID:          "cloud-2",
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-2",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedAt:               v2,
			VerifiedServiceAccountID: asa.ID,
			CreatedBy:                "user-2",
		},
	})
	require.NoError(t, err)
	assert.False(t, resUpd.Created)
	assert.True(t, resUpd.Updated)
	assert.Equal(t, res1.Binding.ID, resUpd.Binding.ID)
	assert.Equal(t, "cloud-2", resUpd.Binding.CloudID)
	assert.Equal(t, "ENG", resUpd.Binding.JiraProjectKey)
	assert.Equal(t, v2, resUpd.Binding.VerifiedAt)

	// When persisted hub_settings "jira" holds cloud-2, binding with ExpectedCloudID=cloud-1 returns ErrJiraSiteChanged.
	_, err = s.UpsertHubSetting(ctx, "jira", json.RawMessage(`{"site_url":"https://new.atlassian.net","cloud_id":"cloud-2"}`), "admin", -1, "managed")
	require.NoError(t, err)

	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		ExpectedCloudID:          "cloud-1",
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10002",
			JiraProjectKey: "APP",
			VerifiedAt:     v2,
		},
	})
	assert.ErrorIs(t, err, store.ErrJiraSiteChanged)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	// Binding with matching ExpectedCloudID=cloud-2 succeeds.
	res2, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		ExpectedCloudID:          "cloud-2",
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-2",
			JiraProjectID:  "10002",
			JiraProjectKey: "APP",
			VerifiedAt:     v2,
		},
	})
	require.NoError(t, err)
	assert.True(t, res2.Created)

	list, err := s.ListJiraProjectBindings(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "APP", list[0].JiraProjectKey)
	assert.Equal(t, "ENG", list[1].JiraProjectKey)

	got, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, res1.Binding.ID, got.ID)

	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: "10001",
	})
	require.NoError(t, err)
	_, err = s.GetJiraProjectBinding(ctx, p.ID, "10001")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: "10001",
	})
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestJiraProjectLinkStore_FKCascadeAppGuardAndForceDelete(t *testing.T) {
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
		bRes, err := s.MutateJiraProjectLink(ctx, pair.p.ID, store.JiraProjectLinkMutation{
			Kind:                     store.JiraLinkMutationBind,
			ExpectedServiceAccountID: pair.asa.ID,
			Binding: &store.JiraProjectBinding{
				ProjectID:                pair.p.ID,
				CloudID:                  "cloud-1",
				JiraProjectID:            pair.jid,
				JiraProjectKey:           pair.key,
				VerifiedServiceAccountID: pair.asa.ID,
			},
		})
		require.NoError(t, err)
		require.True(t, bRes.Created)
	}

	// 1. DeleteJiraServiceAccount refuses deleting ASA while linked (in-app
	// tx-locked link count guard; DB FK is ON DELETE CASCADE for downgrade safety).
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

	// 3. asa1 is still referenced by p2, so plain delete still fails with ErrJiraServiceAccountInUse.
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

	// 1. Bind with mismatched ExpectedServiceAccountID fails with ErrJiraLinkServiceAccountChanged.
	_, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa2.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
		},
	})
	assert.ErrorIs(t, err, store.ErrJiraLinkServiceAccountChanged)
	assert.ErrorIs(t, err, store.ErrVersionConflict)
	bindings, err := s.ListJiraProjectBindings(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings)

	// Matching ExpectedServiceAccountID succeeds.
	bRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa1.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)
	assert.True(t, bRes.Created)
	assert.Equal(t, "10001", bRes.Binding.JiraProjectID)

	// 2. Verify with mismatched ExpectedServiceAccountID returns ErrJiraLinkServiceAccountChanged.
	failProof := []store.JiraBindingProofResult{
		{JiraProjectID: "10001", CloudID: "cloud-1", Succeeded: false, LastErrorCode: "jira_project_not_visible"},
	}
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationVerify,
		ExpectedServiceAccountID: asa2.ID,
		BindingProofs:            failProof,
		CheckedAt:                t1.Add(time.Minute),
	})
	assert.ErrorIs(t, err, store.ErrJiraLinkServiceAccountChanged)

	// 3. Assign persists reassignment + per-row proof atomically and enforces OCC + ExpectedBindingIDs.
	stale := bRes.Link.Updated.Add(-time.Second)
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:               store.JiraLinkMutationAssign,
		ServiceAccountID:   asa2.ID,
		AccessLevel:        store.JiraAccessLevelReadWrite,
		ExpectedUpdated:    stale,
		CheckBindingSet:    true,
		ExpectedBindingIDs: []string{"10001"},
		BindingProofs:      failProof,
		CheckedAt:          t1.Add(2 * time.Minute),
	})
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	aRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:               store.JiraLinkMutationAssign,
		ServiceAccountID:   asa2.ID,
		AccessLevel:        store.JiraAccessLevelReadWrite,
		ExpectedUpdated:    bRes.Link.Updated,
		CheckBindingSet:    true,
		ExpectedBindingIDs: []string{"10001"},
		BindingProofs:      failProof,
		CheckedAt:          t1.Add(2 * time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, asa2.ID, aRes.Link.ServiceAccountID)
	gotB, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, "jira_project_not_visible", gotB.LastErrorCode)
	assert.Equal(t, asa1.ID, gotB.VerifiedServiceAccountID, "failed proof must not stamp the failing ASA")
}

// TestJiraProjectLinkStore_MutateConcurrencyProbe exercises concurrent
// ForceDelete, MutateJiraProjectLink (Assign/Bind/Unbind/Verify), and
// CreateJiraProjectLink to verify deadlock-free global lock ordering and FK
// integrity on both SQLite and PostgreSQL.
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
			_, err = s.MutateJiraProjectLink(ctx, ps[0].ID, store.JiraProjectLinkMutation{
				Kind:               store.JiraLinkMutationAssign,
				ServiceAccountID:   b.ID,
				AccessLevel:        store.JiraAccessLevelRead,
				ExpectedUpdated:    l.Updated,
				CheckBindingSet:    true,
				ExpectedBindingIDs: []string{"1"},
				BindingProofs: []store.JiraBindingProofResult{
					{JiraProjectID: "1", CloudID: "c", Succeeded: true},
				},
				CheckedAt: time.Now(),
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
			_, err := s.MutateJiraProjectLink(ctx, ps[3].ID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationVerify,
				ExpectedServiceAccountID: a.ID,
				CheckBindingSet:          true,
				ExpectedBindingIDs:       []string{"1"},
				BindingProofs: []store.JiraBindingProofResult{
					{JiraProjectID: "1", CloudID: "c", Succeeded: true},
				},
				CheckedAt: time.Now().Add(time.Second),
			})
			return err
		})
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
			links, _ := s.ListJiraProjectLinksByASA(bg, a.ID)
			require.Empty(t, links, "links must never reference a deleted ASA")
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

// TestJiraProjectLinkStore_PreviousSiteBindingConflictAndSameKeyReproof
// verifies design §3.3 (rev5-O2 option b): binding an old-cloud numeric ID with
// a DIFFERENT Jira project key returns JiraPreviousSiteBindingConflictError and
// leaves the old-site row untouched, while re-binding the SAME key on the new
// cloud updates the row in place (updated=true).
func TestJiraProjectLinkStore_PreviousSiteBindingConflictAndSameKeyReproof(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa := seedJiraLinkTestASA(t, s, "rev5-asa", "acc-rev5-asa")
	p := seedJiraLinkTestProject(t, s, "Rev5Proj", "rev5-proj")
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: p.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	}))

	t1 := time.Now().UTC().Truncate(time.Microsecond)
	// Bind ABC (id=10000) on cloud-A.
	res1, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-A",
			JiraProjectID:            "10000",
			JiraProjectKey:           "ABC",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)
	require.True(t, res1.Created)

	// Switch to cloud-B and attempt to bind XYZ (also id=10000): must refuse
	// with JiraPreviousSiteBindingConflictError naming ABC/cloud-A and leave
	// the ABC row completely untouched.
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-B",
			JiraProjectID:            "10000",
			JiraProjectKey:           "XYZ",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: t1.Add(time.Second),
	})
	require.ErrorIs(t, err, store.ErrJiraPreviousSiteBindingConflict)
	var conflictErr *store.JiraPreviousSiteBindingConflictError
	require.ErrorAs(t, err, &conflictErr)
	assert.Equal(t, "ABC", conflictErr.ExistingKey)
	assert.Equal(t, "cloud-A", conflictErr.ExistingCloudID)
	assert.Equal(t, "10000", conflictErr.JiraProjectID)
	assert.Equal(t, "XYZ", conflictErr.RequestedKey)

	stillABC, err := s.GetJiraProjectBinding(ctx, p.ID, "10000")
	require.NoError(t, err)
	assert.Equal(t, "ABC", stillABC.JiraProjectKey)
	assert.Equal(t, "cloud-A", stillABC.CloudID)

	// Same key (ABC, id=10000) on cloud-B still updates in place (updated=true).
	res2, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-B",
			JiraProjectID:            "10000",
			JiraProjectKey:           "ABC",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: t1.Add(2 * time.Second),
	})
	require.NoError(t, err)
	assert.False(t, res2.Created)
	assert.True(t, res2.Updated)
	assert.Equal(t, "cloud-B", res2.Binding.CloudID)
	assert.Equal(t, "ABC", res2.Binding.JiraProjectKey)
}

// TestJiraProjectLinkStore_RequiresProofASA verifies rev4-fv / rev3-fv optional (a):
// MutateJiraProjectLink fails closed with ErrInvalidInput when Bind or Verify
// (with non-empty BindingProofs) omits both the explicit proving ASA and
// ExpectedServiceAccountID, rather than defaulting to the locked link's ASA.
func TestJiraProjectLinkStore_RequiresProofASA(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa1 := seedJiraLinkTestASA(t, s, "req-asa-1", "acc-req-1")
	asa2 := seedJiraLinkTestASA(t, s, "req-asa-2", "acc-req-2")
	p := seedJiraLinkTestProject(t, s, "ReqASAProj", "req-asa-proj")
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: p.ID, ServiceAccountID: asa1.ID, AccessLevel: store.JiraAccessLevelRead,
	}))

	t1 := time.Now().UTC().Truncate(time.Microsecond)
	// Bind omitting both VerifiedServiceAccountID and ExpectedServiceAccountID -> ErrInvalidInput.
	_, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID:      p.ID,
			CloudID:        "cloud-1",
			JiraProjectID:  "10001",
			JiraProjectKey: "ENG",
		},
		CheckedAt: t1,
	})
	require.ErrorIs(t, err, store.ErrInvalidInput)

	// Bind with explicit VerifiedServiceAccountID succeeds.
	bRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationBind,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-1",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa1.ID,
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)

	// Reassign link to asa2 without re-proving (leaving binding stamped with asa1).
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  bRes.Link.Updated,
		CheckedAt:        t1.Add(time.Second),
	})
	require.NoError(t, err)

	// Verify with non-empty BindingProofs and neither ProofServiceAccountID nor
	// ExpectedServiceAccountID -> ErrInvalidInput (must NOT stamp asa2!).
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind: store.JiraLinkMutationVerify,
		BindingProofs: []store.JiraBindingProofResult{
			{JiraProjectID: "10001", CloudID: "cloud-1", Succeeded: true},
		},
		CheckedAt: t1.Add(2 * time.Second),
	})
	require.ErrorIs(t, err, store.ErrInvalidInput)

	got, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, asa1.ID, got.VerifiedServiceAccountID, "rejected verify must not alter binding stamp")
}

// TestJiraProjectLinkStore_MutantKill_VerifySkipsOldCloudAndAssignSkipsStaleCheckedAt
// kills rev3-fv optional (b) surviving mutants (1) and (3):
//   - Mutant (1): Verify carrying a proof whose CloudID differs from the stored
//     binding's CloudID must leave that binding row completely untouched.
//   - Mutant (3): Assign whose proofStart (CheckedAt) is older than a row's
//     newer stored CheckedAt must succeed for the link assignment while leaving
//     that row untouched.
func TestJiraProjectLinkStore_MutantKill_VerifySkipsOldCloudAndAssignSkipsStaleCheckedAt(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa1 := seedJiraLinkTestASA(t, s, "mk-asa-1", "acc-mk-1")
	asa2 := seedJiraLinkTestASA(t, s, "mk-asa-2", "acc-mk-2")
	p := seedJiraLinkTestProject(t, s, "MutantKillProj", "mutant-kill-proj")
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: p.ID, ServiceAccountID: asa1.ID, AccessLevel: store.JiraAccessLevelRead,
	}))

	t1 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	bRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa1.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-1",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa1.ID,
		},
		CheckedAt: t1,
	})
	require.NoError(t, err)

	// Record a failure at t2 on cloud-1 so we can verify neither Verify(cloud-2)
	// nor Assign(t_stale < t2) overwrites it.
	t2 := t1.Add(10 * time.Second)
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationVerify,
		ExpectedServiceAccountID: asa1.ID,
		ProofServiceAccountID:    asa1.ID,
		BindingProofs: []store.JiraBindingProofResult{
			{JiraProjectID: "10001", CloudID: "cloud-1", Succeeded: false, LastErrorCode: "jira_project_not_visible"},
		},
		CheckedAt: t2,
	})
	require.NoError(t, err)

	// Mutant (1): Verify carrying a proof for cloud-2 (different from row's cloud-1)
	// at t3 > t2 must skip the cloud-1 row completely.
	t3 := t2.Add(10 * time.Second)
	_, err = s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationVerify,
		ExpectedServiceAccountID: asa1.ID,
		ProofServiceAccountID:    asa1.ID,
		BindingProofs: []store.JiraBindingProofResult{
			{JiraProjectID: "10001", CloudID: "cloud-2", Succeeded: true},
		},
		CheckedAt: t3,
	})
	require.NoError(t, err)

	afterOldCloudVerify, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, "jira_project_not_visible", afterOldCloudVerify.LastErrorCode, "old-cloud proof must not clear cloud-1 error")
	require.NotNil(t, afterOldCloudVerify.CheckedAt)
	assert.Equal(t, t2, afterOldCloudVerify.CheckedAt.UTC(), "old-cloud proof must not advance cloud-1 checked_at")

	// Mutant (3): Assign whose CheckedAt (t_stale < t2) is older than the row's
	// stored CheckedAt (t2) must still assign asa2 to the link, but MUST skip
	// updating the row (leaving LastErrorCode, VerifiedServiceAccountID, CheckedAt untouched).
	tStale := t1.Add(5 * time.Second) // t1 < tStale < t2
	aRes, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		ExpectedUpdated:  bRes.Link.Updated,
		BindingProofs: []store.JiraBindingProofResult{
			{JiraProjectID: "10001", CloudID: "cloud-1", Succeeded: true},
		},
		CheckedAt: tStale,
	})
	require.NoError(t, err)
	assert.Equal(t, asa2.ID, aRes.Link.ServiceAccountID)

	afterStaleAssign, err := s.GetJiraProjectBinding(ctx, p.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, asa1.ID, afterStaleAssign.VerifiedServiceAccountID, "stale assign proof must not stamp asa2 over newer checked_at")
	assert.Equal(t, "jira_project_not_visible", afterStaleAssign.LastErrorCode, "stale assign proof must not clear newer error")
	require.NotNil(t, afterStaleAssign.CheckedAt)
	assert.Equal(t, t2, afterStaleAssign.CheckedAt.UTC(), "stale assign proof must not regress checked_at")
}

// TestJiraProjectLinkStore_DirectASADeleteCascadesLinksAndBindings verifies
// design §3.3 "Downgrade safety" (Option C): deleting a jira_service_accounts
// row directly through the Ent client (outside DeleteJiraServiceAccount, as an
// A2-only binary would after rollback) cascades to remove both
// jira_project_links and jira_project_bindings on SQLite (foreign_keys=1) and
// PostgreSQL 17.
func TestJiraProjectLinkStore_DirectASADeleteCascadesLinksAndBindings(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa := seedJiraLinkTestASA(t, s, "cascade-asa", "acc-cascade-asa")
	p := seedJiraLinkTestProject(t, s, "CascadeProj", "cascade-proj")
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: p.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	}))
	_, err := s.MutateJiraProjectLink(ctx, p.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                p.ID,
			CloudID:                  "cloud-1",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: time.Now().UTC().Truncate(time.Microsecond),
	})
	require.NoError(t, err)

	// Delete the ASA row directly via Ent, bypassing DeleteJiraServiceAccount's
	// in-app link-count guard.
	asaUID, err := uuid.Parse(asa.ID)
	require.NoError(t, err)
	require.NoError(t, client.JiraServiceAccount.DeleteOneID(asaUID).Exec(ctx))

	// Both the link and its bindings must have cascaded away.
	_, err = s.GetJiraProjectLink(ctx, p.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "jira_project_links row must cascade-delete on direct ASA delete")
	bindings, err := s.ListJiraProjectBindings(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, bindings, "jira_project_bindings rows must cascade-delete on direct ASA delete")
}

// TestJiraProjectLinkStore_CreateReChecksRequiredScopeUnderLock verifies A3 sec
// L1: CreateJiraProjectLink re-checks link.RequiredScope against the FOR UPDATE-
// locked target ASA row's granted_scopes inside the transaction, rejecting with
// ErrJiraAccessLevelNotAllowed if the scope was dropped concurrently.
func TestJiraProjectLinkStore_CreateReChecksRequiredScopeUnderLock(t *testing.T) {
	s := NewCompositeStore(enttest.NewClient(t))
	ctx := context.Background()

	asa := seedJiraLinkTestASA(t, s, "l1-asa", "acc-l1-asa")
	p := seedJiraLinkTestProject(t, s, "L1Proj", "l1-proj")

	// Drop write:jira-work from the ASA's granted_scopes.
	scopes := []string{"read:jira-work", "read:jira-user"}
	applied, err := s.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		CheckedAt:     time.Now().UTC().Add(time.Second).Truncate(time.Microsecond),
		GrantedScopes: &scopes,
	})
	require.NoError(t, err)
	require.True(t, applied)

	// Attempting to create a read_write link requiring write:jira-work must fail
	// with ErrJiraAccessLevelNotAllowed and persist no row.
	err = s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		RequiredScope:    "write:jira-work",
	})
	assert.ErrorIs(t, err, store.ErrJiraAccessLevelNotAllowed)

	_, getErr := s.GetJiraProjectLink(ctx, p.ID)
	assert.ErrorIs(t, getErr, store.ErrNotFound)

	// Re-grant write:jira-work -> create succeeds.
	rwScopes := []string{"read:jira-work", "write:jira-work", "read:jira-user"}
	applied, err = s.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		CheckedAt:     time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond),
		GrantedScopes: &rwScopes,
	})
	require.NoError(t, err)
	require.True(t, applied)

	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        p.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		RequiredScope:    "write:jira-work",
	}))
}

func TestJiraProjectLinkStore_TargetedBindingQueriesAndTriggersEnabledMutation(t *testing.T) {
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa := seedJiraLinkTestASA(t, s, "q-asa", "acc-q-asa")
	p1 := seedJiraLinkTestProject(t, s, "Proj1", "q-proj-1")
	p2 := seedJiraLinkTestProject(t, s, "Proj2", "q-proj-2")
	p3 := seedJiraLinkTestProject(t, s, "Proj3", "q-proj-3")

	for _, pid := range []string{p1.ID, p2.ID, p3.ID} {
		require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
			ProjectID: pid, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
		}))
	}

	bind := func(pid, cloudID, jpID, jpKey string) {
		t.Helper()
		_, err := s.MutateJiraProjectLink(ctx, pid, store.JiraProjectLinkMutation{
			Kind:                     store.JiraLinkMutationBind,
			ExpectedServiceAccountID: asa.ID,
			Binding: &store.JiraProjectBinding{
				ProjectID:                pid,
				CloudID:                  cloudID,
				JiraProjectID:            jpID,
				JiraProjectKey:           jpKey,
				VerifiedServiceAccountID: asa.ID,
			},
			CheckedAt: time.Now().UTC().Truncate(time.Microsecond),
		})
		require.NoError(t, err)
	}

	bind(p1.ID, "cloud-a", "10001", "ENG")
	bind(p2.ID, "cloud-a", "10001", "ENG")
	bind(p2.ID, "cloud-a", "10002", "OPS")
	bind(p3.ID, "cloud-b", "10001", "ENG")

	// ListJiraProjectBindingsForJiraProject filters by (cloud_id, jira_project_id).
	got, err := s.ListJiraProjectBindingsForJiraProject(ctx, "cloud-a", "10001")
	require.NoError(t, err)
	require.Len(t, got, 2)
	gotPIDs := []string{got[0].ProjectID, got[1].ProjectID}
	assert.ElementsMatch(t, []string{p1.ID, p2.ID}, gotPIDs)

	gotEmpty, err := s.ListJiraProjectBindingsForJiraProject(ctx, "cloud-a", "")
	require.NoError(t, err)
	assert.Empty(t, gotEmpty)

	// ListJiraProjectBindingsByCloud returns only bindings on that cloud.
	byCloudA, err := s.ListJiraProjectBindingsByCloud(ctx, "cloud-a")
	require.NoError(t, err)
	assert.Len(t, byCloudA, 3)

	byCloudB, err := s.ListJiraProjectBindingsByCloud(ctx, "cloud-b")
	require.NoError(t, err)
	require.Len(t, byCloudB, 1)
	assert.Equal(t, p3.ID, byCloudB[0].ProjectID)

	// JiraLinkMutationSetTriggersEnabled toggles triggers_enabled and advances Updated.
	before, err := s.GetJiraProjectLink(ctx, p1.ID)
	require.NoError(t, err)
	assert.False(t, before.TriggersEnabled)

	resOn, err := s.MutateJiraProjectLink(ctx, p1.ID, store.JiraProjectLinkMutation{
		Kind:            store.JiraLinkMutationSetTriggersEnabled,
		TriggersEnabled: true,
	})
	require.NoError(t, err)
	assert.False(t, resOn.PreviousTriggersEnabled)
	assert.True(t, resOn.Link.TriggersEnabled)
	assert.True(t, resOn.Link.Updated.After(before.Updated))

	resOff, err := s.MutateJiraProjectLink(ctx, p1.ID, store.JiraProjectLinkMutation{
		Kind:            store.JiraLinkMutationSetTriggersEnabled,
		TriggersEnabled: false,
	})
	require.NoError(t, err)
	assert.True(t, resOff.PreviousTriggersEnabled)
	assert.False(t, resOff.Link.TriggersEnabled)
	assert.True(t, resOff.Link.Updated.After(resOn.Link.Updated))
}
