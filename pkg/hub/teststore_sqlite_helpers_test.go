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
	"sync"
	"sync/atomic"
	"testing"

	entgo "entgo.io/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hook"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
)

// testAgentOwnerHookDisabled turns defaultTestAgentOwner off, for tests
// that prove a production create path writes a resolvable root on its own.
// Tests that set it must not run in parallel.
var testAgentOwnerHookDisabled atomic.Bool

// testStoreSeq generates unique in-memory database names for pkg/hub tests
// that construct their own SQLite DSNs.
var testStoreSeq atomic.Int64

// newTestStore delegates to hubtestutil.NewTestStore with pkg/hub's
// defaultTestAgentOwner hook installed.
func newTestStore(t testing.TB, url string) (store.Store, error) {
	t.Helper()
	return hubtestutil.NewTestStore(t, url, hubtestutil.WithAgentHook(defaultTestAgentOwner))
}

// newTestStoreWithClient delegates to hubtestutil.NewTestStoreWithClient with
// pkg/hub's defaultTestAgentOwner hook installed.
func newTestStoreWithClient(t testing.TB) (*entadapter.CompositeStore, *ent.Client, error) {
	t.Helper()
	return hubtestutil.NewTestStoreWithClient(t, hubtestutil.WithAgentHook(defaultTestAgentOwner))
}

// newTestStoreAt delegates to hubtestutil.NewTestStoreAt with pkg/hub's
// defaultTestAgentOwner hook installed.
func newTestStoreAt(t testing.TB, dsn string) (store.Store, error) {
	t.Helper()
	return hubtestutil.NewTestStoreAt(t, dsn, hubtestutil.WithAgentHook(defaultTestAgentOwner))
}

// openTestClient delegates to hubtestutil.OpenTestClient with pkg/hub's
// defaultTestAgentOwner hook installed.
func openTestClient(dsn string) (*ent.Client, error) {
	return hubtestutil.OpenTestClient(dsn, hubtestutil.WithAgentHook(defaultTestAgentOwner))
}

// newTestHubServer builds a Server with New and registers srv.Shutdown in
// t.Cleanup, so the background goroutines New starts (link-service and preview
// cleanup loops, broker-auth nonce cache, OIDC key loops, ...) stop when the
// test ends instead of keeping the whole
// server graph reachable for the rest of the package run (ptone/scion#3641;
// the package-exit leak guard in internal/hubtestutil/leak_guard.go enforces it).
// Use it instead of calling New directly in tests.
//
// Ordering: t.Cleanup runs last-registered first, so the server shuts down
// before any store whose cleanup was registered earlier (newTestStore
// registers the store's Close when the store is created). A caller that
// registers its own store Close must do so before calling this helper.
// Shutdown is idempotent, so a test that shuts the server down itself (for
// example to simulate a restart) keeps working. On error nothing is
// registered: New tears down whatever it started before failing.
func newTestHubServer(t testing.TB, cfg ServerConfig, s store.Store) (*Server, error) {
	t.Helper()
	srv, err := New(cfg, s)
	if err != nil {
		return nil, err
	}
	// Isolate GitHub rate-limit cooldown state per test server so a 429 in one
	// test cannot poison unrelated tests in the same shard (ptone/scion#12889).
	srv.ghCooldown = githubfetch.NewCooldown(nil)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv, nil
}

// defaultTestAgentOwner is an Agent create hook on the test store: an agent
// fixture created with no owner, no creator and no ancestry gets the dev user
// (a seeded platform admin) as its owner. Such a row has no resolvable root,
// and the hub refuses it at every agent standing check (ptone/scion#3433);
// fixtures that write bare agent rows stand for agents the test's admin
// created. Tests of the no-root refusal mark their agents with
// markRootlessTestAgent.
func defaultTestAgentOwner(next ent.Mutator) ent.Mutator {
	return hook.AgentFunc(func(ctx context.Context, m *ent.AgentMutation) (ent.Value, error) {
		if m.Op().Is(entgo.OpCreate) && !testAgentOwnerHookDisabled.Load() {
			_, hasOwner := m.OwnerID()
			_, hasCreator := m.CreatedBy()
			ancestry, _ := m.Ancestry()
			id, _ := m.ID()
			if _, rootless := rootlessTestAgents.Load(id.String()); !rootless && !hasOwner && !hasCreator && len(ancestry) == 0 {
				m.SetOwnerID(uuid.MustParse(DevUserID))
			}
		}
		// A full-row UpdateAgent from the fixture's own (ownerless) struct
		// keeps the owner this hook gave the row.
		if m.Op().Is(entgo.OpUpdate|entgo.OpUpdateOne) && m.OwnerIDCleared() && !testAgentOwnerHookDisabled.Load() {
			if ids, err := m.IDs(ctx); err == nil && len(ids) == 1 {
				if row, err := m.Client().Agent.Get(ctx, ids[0]); err == nil && row.OwnerID != nil &&
					row.OwnerID.String() == DevUserID && row.CreatedBy == nil && len(row.Ancestry) == 0 {
					m.ResetOwnerID()
					m.SetOwnerID(uuid.MustParse(DevUserID))
				}
			}
		}
		return next.Mutate(ctx, m)
	})
}

// rootlessTestAgents holds the IDs of agents a test creates on purpose with
// no owner, creator or ancestry (markRootlessTestAgent).
var rootlessTestAgents sync.Map
