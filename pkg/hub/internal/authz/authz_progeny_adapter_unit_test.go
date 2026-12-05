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

package authz

import (
	"context"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fail-closed no-op seam sentinels for Class-I unit tests that construct an
// *AuthzService via NewAuthzServiceWithSeams (which panics if any seam is nil
// per authz.go:548) without importing hubSeams(). None of these classify any
// identity, attest any ancestry, or construct any identity; they exist solely
// to satisfy the non-nil constructor invariant for unit tests of authz
// internals that do not depend on hub-owned identity types.
type withStoreStubClassifier struct{}

func (withStoreStubClassifier) Contexts(principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
}
func (withStoreStubClassifier) LegacyPreSplitAgentJWT(principal.AgentIdentity) bool { return false }
func (withStoreStubClassifier) EffectSource(principal.Identity) (hubdeps.EffectSourceKind, string) {
	return hubdeps.EffectSourceNone, ""
}

type withStoreStubAttestor struct{}

func (withStoreStubAttestor) AncestryIsHubAttested(principal.Identity) bool { return false }

type withStoreStubCallers struct{}

func (withStoreStubCallers) Identity(context.Context) principal.Identity     { return nil }
func (withStoreStubCallers) User(context.Context) principal.UserIdentity     { return nil }
func (withStoreStubCallers) Broker(context.Context) principal.BrokerIdentity { return nil }
func (withStoreStubCallers) ViewAsMember(context.Context) (string, bool)     { return "", false }
func (withStoreStubCallers) Route(context.Context) string                    { return "" }

type withStoreStubIdentities struct{}

func (withStoreStubIdentities) StoredAgent(*store.Agent) principal.AgentIdentity { return nil }
func (withStoreStubIdentities) AgentToken(string, string, []string, []principal.AgentTokenScope) principal.AgentIdentity {
	return nil
}

func noOpTestSeams() AuthzSeams {
	return AuthzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
}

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
	authz := NewAuthzServiceWithSeams(&hubstorefakes.HookStore{}, slog.Default(), noOpTestSeams(), AuthzWiring{})
	for kind := range progenyOptInKinds {
		err := authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: kind, perms: []string{PermissionProjectSecretRead}})
		assert.ErrorIs(t, err, ErrProgenyAdapter, "kind %q", kind)
		adapter, _ := authz.ProgenyAdapter(kind)
		_, isStore := adapter.(StoreProgenyAdapter)
		assert.True(t, isStore, "kind %q keeps the built-in store adapter", kind)
	}
	authz.progenyAdapters.mu.Lock()
	if authz.progenyAdapters.builtinReleased == nil {
		authz.progenyAdapters.builtinReleased = map[string]bool{}
	}
	authz.progenyAdapters.builtinReleased["secret"] = true
	authz.progenyAdapters.mu.Unlock()

	require.NoError(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "secret", perms: []string{PermissionProjectSecretRead}}))
	adapter, _ := authz.ProgenyAdapter("secret")
	_, isFake := adapter.(pureProgenyBuiltinTestAdapter)
	assert.True(t, isFake)
}

// TestRegisterProgenyAdapter_ExactPairs pins that RegisterProgenyAdapter
// accepts a reviewed pair only on its own resource type, and refuses use or
// deliver permissions that are not reviewed pairs.
func TestRegisterProgenyAdapter_ExactPairs(t *testing.T) {
	authz := NewAuthzServiceWithSeams(&hubstorefakes.HookStore{}, slog.Default(), noOpTestSeams(), AuthzWiring{})
	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "x", perms: []string{"secret.use"}}), ErrProgenyAdapter,
		"a reviewed pair on another kind is refused")
	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "gcp_service_account", perms: []string{"gcp_service_account.use"}}), ErrProgenyAdapter,
		"an unreviewed use permission is refused")

	authz.progenyAdapters.mu.Lock()
	if authz.progenyAdapters.builtinReleased == nil {
		authz.progenyAdapters.builtinReleased = map[string]bool{}
	}
	authz.progenyAdapters.builtinReleased["skill_injection"] = true
	authz.progenyAdapters.builtinReleased["secret"] = true
	authz.progenyAdapters.mu.Unlock()

	assert.ErrorIs(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "skill_injection", perms: []string{"skill_injection.deliver"}}), ErrProgenyAdapter,
		"skill_injection.deliver is not a progeny pair")
	require.NoError(t, authz.RegisterProgenyAdapter(pureProgenyBuiltinTestAdapter{kind: "secret", perms: []string{PermissionProjectSecretRead, "secret.use", "secret.deliver"}}))
}
