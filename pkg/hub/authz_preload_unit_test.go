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
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPreloadUserAuthzInputs_SkipsPartiallyPopulatedMemoEntry verifies that
// preloadUserAuthzInputs seeds refs+bindings+roleDefs atomically only when a
// principal's memo entry is completely empty, leaving a pre-populated entry
// untouched rather than mixing a pre-existing closure with preloaded bindings.
func TestPreloadUserAuthzInputs_SkipsPartiallyPopulatedMemoEntry(t *testing.T) {
	ctx := context.Background()
	rawStore, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	authz := newAuthzServiceWithSeams(rawStore, slog.Default(), seams, authzWiring{})

	u := &store.User{
		ID:          api.NewUUID(),
		Email:       "partial-memo@example.com",
		DisplayName: "Partial Memo",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, rawStore.CreateUser(ctx, u))

	memoCtx := withAuthzInputMemo(ctx)
	memo := authzInputMemoFromContext(memoCtx)
	require.NotNil(t, memo)

	sentinelRefs := []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: u.ID}}
	entry := memo.entryFor(principalKey{normType: store.RoleBindingPrincipalUser, id: u.ID})
	memo.mu.Lock()
	entry.refs = sentinelRefs
	entry.refsOK = true
	memo.mu.Unlock()

	_, err = authz.preloadUserAuthzInputs(memoCtx, map[string]*store.User{u.ID: u})
	require.NoError(t, err)

	memo.mu.Lock()
	defer memo.mu.Unlock()
	assert.True(t, entry.refsOK)
	assert.False(t, entry.bindingsOK, "partially populated memo entry must not have bindings seeded")
	assert.False(t, entry.roleDefsOK, "partially populated memo entry must not have roleDefs seeded")
}
