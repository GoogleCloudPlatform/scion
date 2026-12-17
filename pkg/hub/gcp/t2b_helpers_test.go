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

package gcp

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// seedHubMemberRoleBinding seeds the built-in hub-member system role (carrying
// gcp_service_account.list) and binds it to the canonical hub-members group at
// system scope, matching pkg/hub/seed.go.
func seedHubMemberRoleBinding(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	if errors.Is(err, store.ErrNotFound) {
		rd, err = st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        store.SystemRoleHubMember,
			ScopeType:   store.RoleScopeSystem,
			Permissions: []string{"gcp_service_account.list"},
		})
	}
	require.NoError(t, err)
	g, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      g.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func setupWIMintEnvWithFault(t *testing.T, configure func(h *hubstorefakes.HookStore)) (*fakeDeps, *Service, store.Store, *mockGCPServiceAccountAdmin, *store.User, *principal.AuthenticatedUser, *hubtestutil.StoreFaultSwitch) {
	t.Helper()
	fault := &hubtestutil.StoreFaultSwitch{}
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = fault
		configure(h)
	}))
	mock := &mockGCPServiceAccountAdmin{}
	deps.iamAdmin = mock
	deps.config.GCPProjectID = "test-hub-project"
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}
	adminUser, adminIdent := seedGCPAdminUser(t, deps.Store())
	svc := New(deps)
	return deps, &svc, deps.Store(), mock, adminUser, adminIdent, fault
}

func addStandaloneBroker(t *testing.T, s store.Store, name string, profiles ...store.BrokerProfile) *store.RuntimeBroker {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:       hubtestutil.TID("wi-hub-" + name + "-" + t.Name()),
		Name:     name,
		Slug:     "wi-hub-" + name + "-" + hubtestutil.TIDSlugSafe(t.Name()),
		Endpoint: "http://localhost:9800",
		Status:   store.BrokerStatusOnline,
	}
	if len(profiles) > 0 && profiles[0].Type != "" {
		b.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: "rt-" + name, Type: profiles[0].Type, DisplayName: name}
	}
	require.NoError(t, s.CreateRuntimeBroker(context.Background(), b))
	return b
}

func wiAuditEvents(events []*GCPTokenEvent) []*GCPTokenEvent {
	var out []*GCPTokenEvent
	for _, e := range events {
		if e.EventType == GCPTokenEventWIBinding {
			out = append(out, e)
		}
	}
	return out
}
