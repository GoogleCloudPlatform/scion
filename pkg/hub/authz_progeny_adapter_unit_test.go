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
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pureProgenyBuiltinTestAdapter struct {
	kind  string
	perms []string
}

func (a pureProgenyBuiltinTestAdapter) Kind() string              { return a.kind }
func (a pureProgenyBuiltinTestAdapter) ReadPermissions() []string { return a.perms }
func (a pureProgenyBuiltinTestAdapter) Sources(context.Context, ProgenyQuery) ([]SharingSource, error) {
	return nil, nil
}

// TestRegisterProgenyAdapter_BuiltinKindsRefused pins that kinds served by the
// built-in store adapter cannot be replaced unless a test releases the
// built-in adapter first.
func TestRegisterProgenyAdapter_BuiltinKindsRefused(t *testing.T) {
	authz := newAuthzServiceWithSeams(&hubstorefakes.HookStore{}, slog.Default(), authzSeams{}, authzWiring{})
	for kind := range progenyOptInKinds {
		err := authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: kind, perms: []string{permissionProjectSecretRead}})
		assert.ErrorIs(t, err, errProgenyAdapter, "kind %q", kind)
		adapter, _ := authz.progenyAdapter(kind)
		_, isStore := adapter.(storeProgenyAdapter)
		assert.True(t, isStore, "kind %q keeps the built-in store adapter", kind)
	}
	authz.progenyAdapters.mu.Lock()
	if authz.progenyAdapters.builtinReleased == nil {
		authz.progenyAdapters.builtinReleased = map[string]bool{}
	}
	authz.progenyAdapters.builtinReleased["secret"] = true
	authz.progenyAdapters.mu.Unlock()

	require.NoError(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "secret", perms: []string{permissionProjectSecretRead}}))
	adapter, _ := authz.progenyAdapter("secret")
	_, isFake := adapter.(pureProgenyBuiltinTestAdapter)
	assert.True(t, isFake)
}

// TestRegisterProgenyAdapter_ExactPairs pins that RegisterProgenyAdapter
// accepts a reviewed pair only on its own resource type, and refuses use or
// deliver permissions that are not reviewed pairs.
func TestRegisterProgenyAdapter_ExactPairs(t *testing.T) {
	authz := newAuthzServiceWithSeams(&hubstorefakes.HookStore{}, slog.Default(), authzSeams{}, authzWiring{})
	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "x", perms: []string{"secret.use"}}), errProgenyAdapter,
		"a reviewed pair on another kind is refused")
	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "gcp_service_account", perms: []string{"gcp_service_account.use"}}), errProgenyAdapter,
		"an unreviewed use permission is refused")

	authz.progenyAdapters.mu.Lock()
	if authz.progenyAdapters.builtinReleased == nil {
		authz.progenyAdapters.builtinReleased = map[string]bool{}
	}
	authz.progenyAdapters.builtinReleased["skill_injection"] = true
	authz.progenyAdapters.builtinReleased["secret"] = true
	authz.progenyAdapters.mu.Unlock()

	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "skill_injection", perms: []string{"skill_injection.deliver"}}), errProgenyAdapter,
		"skill_injection.deliver is not a progeny pair")
	require.NoError(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "secret", perms: []string{permissionProjectSecretRead, "secret.use", "secret.deliver"}}))
}
