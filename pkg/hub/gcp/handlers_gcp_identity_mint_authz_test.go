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
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// TestResolveAgentGCPMintFacts_NilIdentityDenied is a direct unit test of
// ResolveAgentGCPMintFacts: a nil *store.GCPIdentityConfig must deny rather
// than dereference ServiceAccountID. Both handlers in handlers_gcp_identity.go
// call ResolveAgentGCPMintFacts only after resolveAgentGCPAssignment returns
// ok == true, which never pairs with a nil config, so this case is exercised
// here directly rather than through a handler.
func TestResolveAgentGCPMintFacts_NilIdentityDenied(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	allowed := svc.ResolveAgentGCPMintFacts(context.Background(), nil, "some-project", "")
	require.False(t, allowed)
}

// TestAgentGCPToken_AgentLookupErrorDenied pins that an agent lookup fault
// ahead of the record recheck denies with the handler's "agent not found"
// response, rather than falling through as a pass or a 500.
func TestAgentGCPToken_AgentLookupErrorDenied(t *testing.T) {
	fault := &hubtestutil.StoreFaultSwitch{}
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = fault
		h.OnGetAgent = func(context.Context, string) (*store.Agent, error) {
			return nil, errors.New("injected store fault")
		}
	}))
	svc := New(deps)
	seed := seedT4bMintAgent(t, deps, "agent-lookup-err")
	fault.Arm()

	rec := doGCPMintRequest(t, deps, &svc, seed.Agent, http.MethodPost, "/api/v1/agent/gcp-token", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "agent not found")

	rec = doGCPMintRequest(t, deps, &svc, seed.Agent, http.MethodPost, "/api/v1/agent/gcp-identity-token",
		map[string]string{"audience": "https://example.com"})
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "agent not found")
}

// TestAgentGCPToken_ServiceAccountLookupErrorDenied: a genuine store fault on
// the SA lookup (inside ResolveAgentGCPMintFacts) must deny, not 500, and
// reads identically to "no GCP identity assigned" -- the same denial the
// handler already renders for a missing assignment -- so the fault discloses
// nothing about the store beneath it.
func TestAgentGCPToken_ServiceAccountLookupErrorDenied(t *testing.T) {
	fault := &hubtestutil.StoreFaultSwitch{}
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = fault
		h.OnGetGCPServiceAccount = func(context.Context, string) (*store.GCPServiceAccount, error) {
			return nil, errors.New("injected store fault")
		}
	}))
	svc := New(deps)
	seed := seedT4bMintAgent(t, deps, "sa-lookup-err")
	fault.Arm()

	rec := doGCPMintRequest(t, deps, &svc, seed.Agent, http.MethodPost, "/api/v1/agent/gcp-token", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "no GCP identity assigned")

	rec = doGCPMintRequest(t, deps, &svc, seed.Agent, http.MethodPost, "/api/v1/agent/gcp-identity-token",
		map[string]string{"audience": "https://example.com"})
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "no GCP identity assigned")
}
