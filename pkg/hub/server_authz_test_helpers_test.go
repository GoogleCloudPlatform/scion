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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// setTestAuthzService replaces s.authzService and re-wires every server
// sub-service that holds a pointer to it. Test-only helper so staying hub
// tests never mutate unexported AuthzService fields directly.
func (s *Server) setTestAuthzService(a *AuthzService) {
	s.authzService = a
	if s.membershipService != nil {
		s.membershipService.authz = a
	}
	if s.deletionService != nil {
		s.deletionService.authz = a
	}
	if s.uatService != nil {
		s.uatService.authz = a
	}
	if d, ok := s.dispatcher.(*HTTPAgentDispatcher); ok && d != nil {
		d.SetAuthzService(a)
	}
	if s.previewService != nil || s.capabilitiesService != nil || s.governanceService != nil {
		if s.previewService != nil {
			s.previewService.Close()
		}
		s.initBoundaryServices()
	}
}

// setTestAuthzStore replaces s.authzService with a copy bound to st (via
// withStore) and re-wires sub-services.
func (s *Server) setTestAuthzStore(st store.Store) {
	s.setTestAuthzService(s.authzService.withStore(st))
}

// setTestMintDevAuthOverride rebuilds s.authzService with
// authzWiring.MintDevAuthOverride set to v, preserving its store, logger,
// wiring, audit emitter, and sample rate.
func (s *Server) setTestMintDevAuthOverride(v bool) {
	prev := s.authzService
	w := prev.Wiring()
	w.MintDevAuthOverride = v
	base := prev.Store()
	if c, ok := base.(*testFixtureClampingStore); ok {
		base = c.Store
	}
	next := newAuthzServiceWith(base, prev.Logger(), w)
	next.SetDecisionAuditEmitter(prev.DecisionAuditEmitter())
	next.DecisionAuditSampleRate = prev.DecisionAuditSampleRate
	s.setTestAuthzService(next)
}

// setTestAdminTier rebuilds s.authzService with TestAdminTier configured to
// (enabled, now) and restores the previous AuthzService via t.Cleanup.
// Passing a nil now preserves the previous Now hook.
func (s *Server) setTestAdminTier(t *testing.T, enabled func(string) bool, now func() time.Time) {
	t.Helper()
	prev := s.authzService
	w := prev.Wiring()
	if now == nil {
		now = w.TestAdminTier.Now
	}
	w.TestAdminTier = TestAdminTierHooks{Enabled: enabled, Now: now}
	base := prev.Store()
	if c, ok := base.(*testFixtureClampingStore); ok {
		base = c.Store
	}
	next := newAuthzServiceWith(base, prev.Logger(), w)
	next.SetDecisionAuditEmitter(prev.DecisionAuditEmitter())
	next.DecisionAuditSampleRate = prev.DecisionAuditSampleRate
	s.setTestAuthzService(next)
	t.Cleanup(func() { s.setTestAuthzService(prev) })
}

// seedTestDelegationEdge creates a recorded principal delegation edge from
// userID to agentID in projectID and registers a t.Cleanup hook to deactivate
// it so tests that need a live authoritative source user exercise the real
// provenanceRootSourceResolver without mutating AuthzService.sourceResolver.
func seedTestDelegationEdge(t *testing.T, st store.Store, id, userID, agentID, projectID string) {
	t.Helper()
	ctx := context.Background()
	edge := &store.DelegationEdge{
		ID:            id,
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   userID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    agentID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       projectID,
		Role:          string(AgentRoleFull),
		Active:        true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    userID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, st.CreateDelegationEdge(ctx, edge))
	t.Cleanup(func() {
		_, err := st.DeactivateDelegationEdge(context.Background(), store.DelegationPrincipalAgent, agentID, id, store.Deactivation{
			Cause: store.EdgeDeactivationRevoked,
			OpID:  "test-cleanup-" + id,
		})
		require.NoError(t, err)
	})
}

// newTestHubDeliveryIdentity constructs a *hubDeliveryIdentity for staying hub
// tests through the production newLaunchDeliveryIdentity constructor (backed by
// a single-agent HookStore) so tests never write struct literals naming
// unexported hubDeliveryIdentity fields across the package boundary.
func newTestHubDeliveryIdentity(t *testing.T, agent *store.Agent) *hubDeliveryIdentity {
	t.Helper()
	cp := *agent
	if cp.ProjectID == "" {
		cp.ProjectID = "test-project"
	}
	st := &hubstorefakes.HookStore{
		OnGetAgent: func(context.Context, string) (*store.Agent, error) {
			return &cp, nil
		},
	}
	h, err := NewAuthzService(st, nil).newLaunchDeliveryIdentity(context.Background(), cp.ID, false)
	require.NoError(t, err)
	return h
}
