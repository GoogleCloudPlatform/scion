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

package authz

import (
	"context"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuthzService_WithStorePreservesWiringAndFields ensures that
// (*AuthzService).WithStore constructs the tx-scoped service through
// NewAuthzServiceWithSeams (preserving all AuthzWiring fields, seams, and the
// wired test-fixture clamp) and accounts for every field of AuthzService so
// future field additions cannot silently drift.
func TestAuthzService_WithStorePreservesWiringAndFields(t *testing.T) {
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	var deniedCalled bool
	w := AuthzWiring{
		DevLocalAuthority:      func() bool { return true },
		MintDevAuthOverride:    true,
		MintIdentityTokenScope: true,
		SAIAMCheckMode:         func() string { return "enforce" },
		TestAdminTier: TestAdminTierHooks{
			Enabled: func(kind string) bool { return kind == store.UserKindTestHubAdmin },
			Now:     time.Now,
		},
		TestAdminDenied: func(ctx context.Context, userID, class, subject string) {
			deniedCalled = true
		},
	}
	base := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), w)
	base.DecisionAuditSampleRate = 0.42
	cloned := base.WithStore(st)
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

	// The tx-scoped store must use the wired test-fixture clamp sharing the
	// parent service's cache (ptone/scion#10735).
	baseClamp, ok := base.store.(*TestFixtureGrantClamp)
	require.True(t, ok, "base authz store must be wrapped in TestFixtureGrantClamp")
	clonedClamp, ok := cloned.store.(*TestFixtureGrantClamp)
	require.True(t, ok, "WithStore must wrap tx store in TestFixtureGrantClamp")
	assert.Same(t, baseClamp.Cache(), clonedClamp.Cache(),
		"WithStore must share the parent service's TestFixtureClampCache")
	assert.Equal(t, st, clonedClamp.Store, "WithStore clamp must wrap the supplied tx store")
	assert.Equal(t, baseClamp.callers, clonedClamp.callers, "WithStore clamp must preserve callers seam")
	assert.True(t, clonedClamp.Cache().adminTierEnabled(store.UserKindTestHubAdmin),
		"shared clamp cache must preserve wired TestAdminTier hook")

	// Exhaustive struct-field guard: every field on AuthzService must be either
	// constructed/copied by WithStore or explicitly categorized as per-instance
	// sync/counter/registry state.
	accounted := map[string]string{
		// Reconstructed via NewAuthzServiceWithSeams(tx, a.logger, seams, a.wiring) + clamp share:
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
		"readOnly":                "copied by withStore",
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
