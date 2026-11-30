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
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// makeChainFromLegacyFields converts a store.MessagePolicy fixture specified
// with ViolationRule / optional SystemOneRule into an equivalent chain-native
// store.MessagePolicy (with D6 fail-closed sentinel columns). Used by ported
// A2 / Slice B / gate tests after R-C removed the legacy runtime.
func makeChainFromLegacyFields(pol *store.MessagePolicy) *store.MessagePolicy {
	cp := pol.Clone()
	if cp == nil || cp.HasChain() {
		return cp
	}
	var steps []store.MessagePolicyStep
	expr := cp.ViolationRule
	expr = strings.ReplaceAll(expr, "judgment_flags", "chain.j1.flags")
	expr = strings.ReplaceAll(expr, "judgment_labels", "chain.j1.labels")
	expr = strings.ReplaceAll(expr, "judgment_scores", "chain.j1.scores")
	if strings.TrimSpace(cp.SystemOneRule) != "" {
		steps = append(steps, store.MessagePolicyStep{
			ID:        "j1",
			Role:      store.MessagePolicyStepRoleJudgment,
			Dialect:   store.MessagePolicyStepDialectSystemOne,
			SystemOne: json.RawMessage(cp.SystemOneRule),
		})
	}
	steps = append(steps, store.MessagePolicyStep{
		ID:      "v1",
		Role:    store.MessagePolicyStepRoleViolation,
		Dialect: store.MessagePolicyStepDialectCEL,
		Expr:    expr,
	})
	cp.Chain = &store.MessagePolicyChain{
		Version:           store.MessagePolicyChainVersion,
		Steps:             steps,
		RejectReason:      cp.RejectReason,
		RejectRemediation: cp.RejectRemediation,
	}
	cp.ViolationRule = messagepolicy.ChainLegacySentinelViolationRule
	cp.SystemOneRule = ""
	cp.RejectReason = messagepolicy.ChainLegacySentinelRejectReason(cp.Name)
	cp.RejectRemediation = ""
	return cp
}

// seedChainPolicy normalizes pol via makeChainFromLegacyFields and persists it,
// copying back generated fields (ID, Revision, CreatedAt, UpdatedAt, Chain).
func seedChainPolicy(t testing.TB, ctx context.Context, st store.Store, pol *store.MessagePolicy) {
	t.Helper()
	norm := makeChainFromLegacyFields(pol)
	require.NoError(t, st.CreateMessagePolicy(ctx, norm))
	*pol = *norm
}
