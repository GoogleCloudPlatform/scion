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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// testChainSpec builds a chain-native *store.MessagePolicyChain from a CEL
// violation expression, optional System One rule JSON, and optional reject
// reason/remediation templates. Used by ported A2 / Slice B / gate tests.
func testChainSpec(celExpr, systemOneRule, rejectReason, rejectRemediation string) *store.MessagePolicyChain {
	var steps []store.MessagePolicyStep
	expr := celExpr
	expr = strings.ReplaceAll(expr, "judgment_flags", "chain.j1.flags")
	expr = strings.ReplaceAll(expr, "judgment_labels", "chain.j1.labels")
	expr = strings.ReplaceAll(expr, "judgment_scores", "chain.j1.scores")
	if strings.TrimSpace(systemOneRule) != "" {
		steps = append(steps, store.MessagePolicyStep{
			ID:        "j1",
			Role:      store.MessagePolicyStepRoleJudgment,
			Dialect:   store.MessagePolicyStepDialectSystemOne,
			SystemOne: json.RawMessage(systemOneRule),
		})
	}
	steps = append(steps, store.MessagePolicyStep{
		ID:      "v1",
		Role:    store.MessagePolicyStepRoleViolation,
		Dialect: store.MessagePolicyStepDialectCEL,
		Expr:    expr,
	})
	return &store.MessagePolicyChain{
		Version:           store.MessagePolicyChainVersion,
		Steps:             steps,
		RejectReason:      rejectReason,
		RejectRemediation: rejectRemediation,
	}
}

// seedChainPolicy persists pol (which must carry a non-nil Chain), copying
// back generated fields (ID, Revision, CreatedAt, UpdatedAt, Chain).
func seedChainPolicy(t testing.TB, ctx context.Context, st store.Store, pol *store.MessagePolicy) {
	t.Helper()
	cp := pol.Clone()
	require.NoError(t, st.CreateMessagePolicy(ctx, cp))
	*pol = *cp
}
