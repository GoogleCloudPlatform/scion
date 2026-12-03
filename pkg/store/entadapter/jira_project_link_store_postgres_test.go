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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/jiraserviceaccount"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestJiraProjectLinkStore_NonForceDeleteWaitsForASARowLock_Postgres pins the
// FOR UPDATE row lock in DeleteJiraServiceAccount under PostgreSQL READ
// COMMITTED (rev-5 O1, design §3.3 Option C): with ON DELETE CASCADE on
// jira_project_links.service_account_id, the in-app link count under FOR UPDATE
// is the guard of record. A concurrent link insert holding the ASA row lock
// must block a non-force DeleteJiraServiceAccount until commit, after which
// the delete sees the committed link, returns ErrJiraServiceAccountInUse, and
// leaves the link intact.
func TestJiraProjectLinkStore_NonForceDeleteWaitsForASARowLock_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("Postgres enttest harness not active (set SCION_TEST_POSTGRES_URL with -tags integration)")
	}
	client := enttest.NewClient(t)
	s := NewCompositeStore(client)
	ctx := context.Background()

	asa := seedJiraLinkTestASA(t, s, "dg-asa", "acc-dg")
	p := seedJiraLinkTestProject(t, s, "DG", "dg-proj")
	asaUID := uuid.MustParse(asa.ID)
	projUID := uuid.MustParse(p.ID)

	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	_, err = tx.JiraServiceAccount.Query().Where(jiraserviceaccount.IDEQ(asaUID)).ForUpdate().Only(ctx)
	require.NoError(t, err)
	_, err = tx.JiraProjectLink.Create().
		SetID(projUID).
		SetProjectID(projUID).
		SetServiceAccountID(asaUID).
		SetAccessLevel("read").
		SetStatus(store.JiraProjectLinkStatus{State: "unverified"}).
		Save(ctx)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- s.DeleteJiraServiceAccount(ctx, asa.ID) }()
	select {
	case err := <-done:
		t.Fatalf("delete did not wait for the ASA row lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	require.NoError(t, tx.Commit())

	select {
	case err := <-done:
		require.ErrorIs(t, err, store.ErrJiraServiceAccountInUse)
	case <-time.After(15 * time.Second):
		t.Fatal("delete hung waiting for ASA row lock")
	}

	_, err = s.GetJiraProjectLink(ctx, p.ID)
	require.NoError(t, err, "link must survive the refused non-force delete")
}
