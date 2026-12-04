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
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func (withStoreStubCallers) Identity(context.Context) principal.Identity        { return nil }
func (withStoreStubCallers) User(context.Context) principal.UserIdentity        { return nil }
func (withStoreStubCallers) Broker(context.Context) principal.BrokerIdentity    { return nil }
func (withStoreStubCallers) ViewAsMember(context.Context) (string, bool)        { return "", false }
func (withStoreStubCallers) Route(context.Context) string                       { return "" }

type withStoreStubIdentities struct{}

func (withStoreStubIdentities) StoredAgent(*store.Agent) principal.AgentIdentity { return nil }
func (withStoreStubIdentities) AgentToken(string, string, []string, []principal.AgentTokenScope) principal.AgentIdentity {
	return nil
}

// TestAuthzService_WithStorePreservesWiringAndFields ensures that
// (*AuthzService).withStore constructs the tx-scoped service through
// newAuthzServiceWithSeams (preserving all authzWiring fields, seams, and the
// wired test-fixture clamp) and accounts for every field of AuthzService so
// future field additions cannot silently drift.
func TestAuthzService_WithStorePreservesWiringAndFields(t *testing.T) {
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	var deniedCalled bool
	w := authzWiring{
		DevLocalAuthority:      func() bool { return true },
		MintDevAuthOverride:    true,
		MintIdentityTokenScope: true,
		SAIAMCheckMode:         func() string { return "enforce" },
		TestAdminDenied: func(ctx context.Context, userID, class, subject string) {
			deniedCalled = true
		},
	}
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: withStoreStubIdentities{},
	}
	base := newAuthzServiceWithSeams(st, slog.Default(), seams, w)
	base.DecisionAuditSampleRate = 0.42
	cloned := base.withStore(st)
	require.NotNil(t, cloned)

	assert.True(t, cloned.devLocalAuthority != nil && cloned.devLocalAuthority())
	assert.True(t, cloned.mintDevAuthOverride)
	assert.True(t, cloned.mintIdentityTokenScope)
	assert.True(t, cloned.saIAMCheckMode != nil && cloned.saIAMCheckMode() == "enforce")
	assert.Equal(t, 0.42, cloned.DecisionAuditSampleRate)
	// The seams ride along from the receiver: a tx-bound service decides like
	// the service it was derived from, never with hub defaults or none.
	assert.True(t, cloned.SeamsConfigured(), "withStore must preserve all four seams")
	assert.Equal(t, base.cls, cloned.cls)
	assert.Equal(t, base.att, cloned.att)
	assert.Equal(t, base.callers, cloned.callers)
	assert.Equal(t, base.ids, cloned.ids)
	require.NotNil(t, cloned.wiring.TestAdminDenied)
	cloned.wiring.TestAdminDenied(context.Background(), "u", "c", "s")
	assert.True(t, deniedCalled, "withStore must preserve wired TestAdminDenied hook")

	// Exhaustive struct-field guard: every field on AuthzService must be either
	// constructed/copied by withStore or explicitly categorized as per-instance
	// sync/counter/registry state.
	accounted := map[string]string{
		// Reconstructed via newAuthzServiceWithSeams(tx, a.logger, seams, a.wiring) + clamp share:
		"store":                  "wrapped tx with wired clamp + shared cache",
		"logger":                 "passed to newAuthzServiceWith",
		"wiring":                 "passed to newAuthzServiceWith",
		"devLocalAuthority":      "from wiring",
		"mintDevAuthOverride":    "from wiring",
		"mintIdentityTokenScope": "from wiring",
		"saIAMCheckMode":         "from wiring",
		"agentDelegation":        "from wiring",
		"progenyAdapters":        "registered by newAuthzServiceWith",
		"cls":                    "receiver's seam, passed to newAuthzServiceWithSeams",
		"att":                    "receiver's seam, passed to newAuthzServiceWithSeams",
		"callers":                "receiver's seam, passed to newAuthzServiceWithSeams",
		"ids":                    "receiver's seam, passed to newAuthzServiceWithSeams",
		// Copied post-construction:
		"decisionAuditEmitter":    "copied by withStore",
		"DecisionAuditSampleRate": "copied by withStore",
		"legacyDeliveryLog":       "copied by withStore",
		"sourceResolver":          "copied by withStore",
		// Per-instance synchronization / telemetry counters (intentionally not copied):
		"backfillDone":           "atomic latch",
		"legacyFallbackUses":     "atomic counter",
		"legacyFallbackMetrics":  "metrics recorder",
		"legacyFallbackWarn":     "rate limiter",
		"legacyFallbackWarnOnce": "sync.Once",
		"uatIntrinsicUses":       "atomic counter",
		"uatIntrinsicMetrics":    "metrics recorder",
		"ownerChainWithheld":     "atomic counter",
		"ownerChainMetrics":      "metrics recorder",
	}
	typ := reflect.TypeOf(AuthzService{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		assert.Contains(t, accounted, name,
			"AuthzService.%s is not accounted for in withStore; wire it via authzWiring or copy/classify it", name)
	}
}
