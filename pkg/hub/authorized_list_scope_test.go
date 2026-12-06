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

package hub

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveCatalogListScope_TypedNilIdentitiesFailClosed(t *testing.T) {
	ctx := context.Background()
	srv := &Server{}
	authz := &AuthzService{}

	// Untyped nil (no-auth/dev mode) stays unrestricted (nil scope).
	scope, err := srv.resolveCatalogListScope(ctx, nil, "template", "template.list", "template.read")
	require.NoError(t, err)
	assert.Nil(t, scope, "untyped nil identity must preserve unrestricted dev/no-auth mode")

	typedNils := []struct {
		name string
		id   Identity
	}{
		{name: "typed_nil_broker", id: (*brokerIdentityImpl)(nil)},
		{name: "typed_nil_agent", id: (*agentIdentityWrapper)(nil)},
		{name: "typed_nil_federated_agent", id: (*FederatedAgentIdentity)(nil)},
		{name: "typed_nil_user", id: (*AuthenticatedUser)(nil)},
		{name: "typed_nil_scoped_user", id: (*ScopedUserIdentity)(nil)},
		{name: "typed_nil_delegated_agent", id: (*DelegatedAgentIdentity)(nil)},
	}
	for _, tc := range typedNils {
		t.Run("resolveCatalogListScope/"+tc.name, func(t *testing.T) {
			got, err := srv.resolveCatalogListScope(ctx, tc.id, "template", "template.list", "template.read")
			require.NoError(t, err)
			require.NotNil(t, got, "typed-nil identity must fail closed with non-nil empty scope")
			assert.Equal(t, &store.CatalogAccessScope{}, got)
		})
		t.Run("resolveCatalogReadListScopes/"+tc.name, func(t *testing.T) {
			got, err := authz.ResolveCatalogReadListScopes(ctx, tc.id, "template", "template.read")
			require.NoError(t, err)
			assert.True(t, got.Scopes.IsNone(), "typed-nil identity must return ScopeSetNone")
			assert.Empty(t, got.ExcludedProjectIDs)
		})
	}
}
