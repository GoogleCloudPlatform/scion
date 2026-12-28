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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// Desktop guests are admitted only through decideConduitDesktop (a live
// launch binding). Every other hub conduit path
// that switches on the principal kind must refuse a desktop principal
// instead of treating it as an agent, a broker or a user (kind audit:
// decideConduitFor has no desktop arm, serveConduitAdmitted, revalidation,
// relay re-check, renewal target, agent refresh).

func desktopPrincipal() relay.Principal {
	return relay.Principal{Kind: registry.PrincipalDesktop, ID: "alloc-1", ProjectID: "proj-1", ExecScope: "dsk-1", Incarnation: "inc-1"}
}

func TestConduitDesktopPrincipalFailsClosed_Serve(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.serveConduitAdmitted(rec, httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil), conduitAdmission{principal: desktopPrincipal()})
	// A request that is not a WebSocket upgrade never gets a session.
	assert.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, "a desktop principal is not served without an upgrade")
	assert.NotEqual(t, http.StatusSwitchingProtocols, rec.Code)
}

func TestConduitDesktopPrincipalFailsClosed_Revalidate(t *testing.T) {
	s := &Server{}
	err := s.conduitRevalidatePrincipal(context.Background(), desktopPrincipal())
	require.Error(t, err, "revalidation must not accept a desktop principal as valid")
	assert.ErrorIs(t, err, errConduitPrincipalNotServed)
	assert.NotErrorIs(t, err, errConduitAgentGone)
	// An unknown kind is refused the same way.
	assert.ErrorIs(t, s.conduitRevalidatePrincipal(context.Background(), relay.Principal{Kind: "robot", ID: "x"}), errConduitPrincipalNotServed)
}

func TestConduitDesktopPrincipalFailsClosed_RelayRecheck(t *testing.T) {
	s := &Server{}
	v := s.recheckRelayAdmission(context.Background(), conduitAdmissionClaims{Kind: registry.PrincipalDesktop, ID: "alloc-1", ProjectID: "proj-1"})
	assert.Equal(t, conduitAuthzDenied, v.verdict)
	assert.NotZero(t, v.closeCode)
}

func TestConduitDesktopPrincipalFailsClosed_AgentRefresh(t *testing.T) {
	s := &Server{}
	err := s.conduitAgentRefresh(context.Background(), desktopPrincipal(), relay.RefreshSession{SessionID: "s", EndpointIncarnation: "inc-1"}, nil)
	require.Error(t, err, "an in-band refresh is never accepted for a desktop principal")
}

// TestConduitDesktopPrincipalFailsClosed_RenewalTarget: a desktop session
// row in the registry is never an agent renewal target, even when its
// allocation id equals an agent id.
func TestConduitDesktopPrincipalFailsClosed_RenewalTarget(t *testing.T) {
	ctx := context.Background()
	regStore := entadapter.NewConduitRegistryStore(enttest.NewClient(t))
	reg := registry.New(regStore, registry.Config{})
	gen, err := reg.RegisterRelay(ctx, registry.RelayInstance{InstanceID: "relay-0", InternalEndpoint: "http://relay-0:9811"})
	require.NoError(t, err)
	now := time.Now()
	_, err = reg.InsertSessionWithNextEpoch(ctx, registry.SessionRecord{SessionID: "desk-s", PrincipalKind: registry.PrincipalDesktop,
		PrincipalID: "agent-1", ProjectID: "proj-1", ExecScope: "dsk-1", EndpointIncarnation: "inc-1",
		RelayInstanceID: "relay-0", RelayGeneration: gen, Transport: registry.TransportWS, ConnectedAt: now, LastSeen: now})
	require.NoError(t, err)
	s := &Server{}
	s.conduitExternal.Store(&conduitExternalRuntime{registry: reg, store: regStore, now: time.Now})
	_, err = s.conduitRenewalTarget(ctx, "desk-s")
	require.Error(t, err)
	assert.ErrorIs(t, err, errConduitRenewalUnavailable)
}
