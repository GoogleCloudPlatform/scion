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
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

type countingDecisionAuditEmitter struct {
	count atomic.Int32
}

func (e *countingDecisionAuditEmitter) EmitDecisionAudit(_ context.Context, _ *store.DecisionAuditRecord) {
	e.count.Add(1)
}

func TestAuthzService_ReadOnlyView_NoAuditIdenticalDecision(t *testing.T) {
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	emitter := &countingDecisionAuditEmitter{}
	svc := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	svc.SetDecisionAuditEmitter(emitter)
	svc.DecisionAuditSampleRate = 1.0

	// ReadOnlyView on nil receiver must return nil safely.
	var nilSvc *AuthzService
	require.Nil(t, nilSvc.ReadOnlyView(st))

	roSvc := svc.ReadOnlyView(dryrun.NewReadOnlyStore(st))
	require.NotNil(t, roSvc)
	require.Nil(t, roSvc.decisionAuditEmitter)
	require.True(t, roSvc.readOnly)

	req := AuthzRequest{
		Principal: authzkernel.PrincipalContext{
			Kind: authzkernel.PrincipalKindUser,
			ID:   "user-ro-view",
		},
		Credential: principal.CredentialContext{
			Kind: principal.CredentialKindInteractive,
		},
		Resource: authzkernel.Resource{
			Type:       "trigger",
			ParentType: "project",
			ParentID:   "proj-ro-view",
		},
		Action: authzkernel.ActionRead,
	}

	// Plain context (NO WithDryRunPreview): ReadOnlyView must emit zero audit
	// records by construction while producing the exact same Decision as live.
	ctx := context.Background()
	roDec := roSvc.Decide(ctx, req)
	require.Zero(t, emitter.count.Load(), "ReadOnlyView must emit zero decision audit records")

	liveDec := svc.Decide(ctx, req)
	require.Equal(t, int32(1), emitter.count.Load(), "live Decide must emit one decision audit record")
	require.Equal(t, liveDec.Allowed, roDec.Allowed)
	require.Equal(t, liveDec.Reason, roDec.Reason)
}
