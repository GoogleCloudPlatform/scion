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
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// desktopGuestFixture is a hub with hub.conduit and hub.desktops on, a running
// relay and one pending managed desktop launch (a durable create intent and a
// provisioning row; the provider has not confirmed it).
type desktopGuestFixture struct {
	*brokerConduitFixture
	d     *store.Desktop
	creds *desktops.GuestCredentials
}

func setConduitAndDesktopsExperiments(t *testing.T, srv *Server, desktopsOn bool) {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(fmt.Sprintf(`{"overrides":{%q:true,%q:%t}}`, conduitExperiment, experiments.Desktops, desktopsOn)))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func newDesktopGuestFixture(t *testing.T) *desktopGuestFixture {
	t.Helper()
	return newDesktopGuestFixtureWith(t, nil)
}

func newDesktopGuestFixtureWith(t *testing.T, mod func(*ConduitRelayOptions)) *desktopGuestFixture {
	t.Helper()
	bf := newBrokerConduitFixture(t, nil, func(o *ConduitRelayOptions) {
		o.Clock = clock.Real()
		if mod != nil {
			mod(o)
		}
	})
	setConduitAndDesktopsExperiments(t, bf.srv, true)
	ctx := context.Background()
	proj := &store.Project{ID: tid("guest-project"), Name: tid("guest"), Slug: tid("guest")}
	require.NoError(t, bf.store.CreateProject(ctx, proj))
	op, dsk, alloc := tid("op"), tid("dsk"), tid("alloc")
	in := &store.DesktopCreateIntent{ID: op, ProjectID: proj.ID, CallerKind: store.DesktopPrincipalHuman, CallerID: "alice", RequestID: "req-" + op,
		ParamsHash: "h", ParamsJSON: `{}`, DesktopID: dsk, AllocationID: alloc, Incarnation: 1, BrokerID: bf.brokerID,
		DesiredState: store.DesktopIntentDesiredRunning}
	d := &store.Desktop{ID: dsk, ProjectID: proj.ID, Name: "d", Status: store.DesktopStatusProvisioning, BrokerID: bf.brokerID,
		AllocationID: alloc, OperationID: op, SessionGeneration: 1, ControlGeneration: 1, ControlPaused: true, CreatedByID: "alice"}
	owner := &store.DesktopParticipant{PrincipalID: "alice", PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner}
	_, created, err := bf.store.BeginDesktopCreate(ctx, in, d, owner)
	require.NoError(t, err)
	require.True(t, created)
	d, err = bf.store.GetDesktop(ctx, dsk)
	require.NoError(t, err)
	return &desktopGuestFixture{brokerConduitFixture: bf, d: d, creds: desktops.NewGuestCredentials(bf.store)}
}

func (f *desktopGuestFixture) confirmProvider(t *testing.T) {
	t.Helper()
	no := false
	_, err := f.store.TransitionDesktop(context.Background(), f.d.ID, store.DesktopWriteGuard{
		AllocationID: f.d.AllocationID, Incarnation: f.d.Incarnation, OperationID: f.d.OperationID,
		PermittedStatuses: []string{store.DesktopStatusProvisioning}, AllowQuarantined: true,
	}, store.DesktopTransition{Status: store.DesktopStatusRunning, DispatchState: store.DesktopDispatchConfirmed, Quarantine: &no})
	require.NoError(t, err)
}

func (f *desktopGuestFixture) post(t *testing.T, path, bearer string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.public.URL+path, nil)
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// redeem exchanges a fresh bootstrap for a workload token over the real route.
func (f *desktopGuestFixture) redeem(t *testing.T) (token, bootstrap string) {
	t.Helper()
	boot, err := f.creds.IssueBootstrap(context.Background(), f.d)
	require.NoError(t, err)
	code, body := f.post(t, desktops.GuestRedeemPath, boot)
	require.Equal(t, http.StatusOK, code, "%v", body)
	tok, _ := body["token"].(string)
	require.True(t, strings.HasPrefix(tok, "dgw1."))
	return tok, boot
}

func (f *desktopGuestFixture) dialGuest(t *testing.T, bearer string, hello *conduitv1.Hello) (conduit.LocalSession, *conduitv1.Welcome, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := &ws.Dialer{
		URL: f.wsURL("/api/v1/conduit"),
		Header: func(context.Context) (http.Header, error) {
			return http.Header{"Authorization": {"Bearer " + bearer}}, nil
		},
	}
	s, w, err := conduit.Dial(ctx, d, conduit.Config{Clock: clock.Real()}, hello)
	if err != nil {
		return nil, nil, err
	}
	ls := s.(conduit.LocalSession)
	t.Cleanup(func() { _ = ls.Close() })
	return ls, w, nil
}

func (f *desktopGuestFixture) hello() *conduitv1.Hello {
	return relaytest.DesktopHello(f.d.AllocationID, strconv.FormatInt(f.d.Incarnation, 10))
}

func (f *desktopGuestFixture) binding(t *testing.T) *store.DesktopGuestBinding {
	t.Helper()
	b, err := f.store.GetDesktopGuestBindingByLaunch(context.Background(), f.d.AllocationID, f.d.Incarnation)
	require.NoError(t, err)
	return b
}

func TestConduitDesktopGuest_ExperimentsGateBothRoutes(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, boot := f.redeem(t)
	setConduitAndDesktopsExperiments(t, f.srv, false)
	code, _ := f.post(t, desktops.GuestRedeemPath, boot)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = f.post(t, desktops.GuestRefreshPath, tok)
	assert.Equal(t, http.StatusNotFound, code)
	_, _, err := f.dialGuest(t, tok, f.hello())
	require.Error(t, err, "hub.desktops off: no guest session")
	assert.Empty(t, f.guestRows(t))
}

func (f *desktopGuestFixture) guestRows(t *testing.T) []registry.SessionView {
	t.Helper()
	ps, err := f.regStore.ListPrincipalSessions(context.Background(), registry.PrincipalDesktop, f.d.AllocationID)
	require.NoError(t, err)
	return ps.Sessions
}

// waitSoleRow waits until sessionID's row is the desktop's only row: a closed
// predecessor's row is deleted asynchronously and may briefly remain. It polls
// on the test goroutine, and its queries are bound by the deadline.
func (f *desktopGuestFixture) waitSoleRow(t *testing.T, sessionID string) registry.SessionView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		ps, err := f.regStore.ListPrincipalSessions(ctx, registry.PrincipalDesktop, f.d.AllocationID)
		require.NoError(t, err)
		if len(ps.Sessions) == 1 && ps.Sessions[0].Session.SessionID == sessionID {
			return ps.Sessions[0]
		}
		select {
		case <-ctx.Done():
			require.FailNowf(t, "session rows did not settle", "want only %s, got %+v", sessionID, ps.Sessions)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestConduitDesktopGuest_AdmitBindsConnectionAndEpoch_BothOrders(t *testing.T) {
	for _, providerFirst := range []bool{true, false} {
		name := "redemption-first"
		if providerFirst {
			name = "provider-first"
		}
		t.Run(name, func(t *testing.T) {
			f := newDesktopGuestFixture(t)
			ctx := context.Background()
			if providerFirst {
				f.confirmProvider(t)
			}
			tok, _ := f.redeem(t)
			_, wel, err := f.dialGuest(t, tok, f.hello())
			require.NoError(t, err)
			assert.Equal(t, strconv.FormatInt(f.d.Incarnation, 10), wel.GetEndpointIncarnation())

			rows := f.guestRows(t)
			require.Len(t, rows, 1)
			rec := rows[0].Session
			assert.Equal(t, f.d.ID, rec.ExecScope)
			assert.Equal(t, f.d.ProjectID, rec.ProjectID)
			assert.Empty(t, rec.Capabilities.StreamKinds, "S2 admits no stream kind")
			assert.Empty(t, rec.Capabilities.RPC)

			require.Eventually(t, func() bool { return f.binding(t).ConnectionEpoch == rec.ConnectionEpoch }, 5*time.Second, 10*time.Millisecond)
			b := f.binding(t)
			assert.Equal(t, rec.SessionID, b.SessionID)
			m, err := f.creds.Media(ctx, b.ID, b.SessionID, b.ConnectionEpoch)
			require.NoError(t, err)
			assert.Equal(t, providerFirst, m.Eligible, "media only once both observations joined")
			if !providerFirst {
				f.confirmProvider(t)
				m, err = f.creds.Media(ctx, b.ID, b.SessionID, b.ConnectionEpoch)
				require.NoError(t, err)
				assert.True(t, m.Eligible)
			}
		})
	}
}

func TestConduitDesktopGuest_ReplayWrongIncarnationAndOtherCredentialsRefused(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, boot := f.redeem(t)

	code, _ := f.post(t, desktops.GuestRedeemPath, boot)
	assert.Equal(t, http.StatusUnauthorized, code, "replay")

	// A guest of the wrong incarnation is superseded; no row is written.
	_, _, err := f.dialGuest(t, tok, relaytest.DesktopHello(f.d.AllocationID, "9"))
	require.Error(t, err)
	assert.Equal(t, uint32(4409), conduit.CodeOf(err, 0))
	assert.Empty(t, f.guestRows(t))

	// A bootstrap is not a workload token.
	_, _, err = f.dialGuest(t, boot, f.hello())
	require.Error(t, err)
	assert.Empty(t, f.guestRows(t))

	// An agent token is refused on the desktop routes and cannot open a guest
	// session.
	agent := &store.Agent{ID: tid("guest-agent"), Slug: "guest-agent", Name: "a", ProjectID: f.d.ProjectID, Phase: "running"}
	require.NoError(t, f.store.CreateAgent(context.Background(), agent))
	agentTok, err := f.srv.GenerateAgentToken(agent.ID, agent.ProjectID, nil, AgentRoleFull, nil)
	require.NoError(t, err)
	for _, p := range []string{desktops.GuestRedeemPath, desktops.GuestRefreshPath} {
		code, _ := f.post(t, p, agentTok)
		assert.Equal(t, http.StatusUnauthorized, code, p)
	}
	_, _, err = f.dialGuest(t, agentTok, f.hello())
	require.Error(t, err)
	assert.Empty(t, f.guestRows(t))

	// A guest token is no identity anywhere else.
	req, _ := http.NewRequest(http.MethodGet, f.public.URL+"/api/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestConduitDesktopGuest_ReplacementConnectionAndStaleDisconnect(t *testing.T) {
	f := newDesktopGuestFixture(t)
	f.confirmProvider(t)
	ctx := context.Background()
	tok, _ := f.redeem(t)

	a, welA, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return f.binding(t).ConnectionEpoch == welA.GetConnectionEpoch() }, 5*time.Second, 10*time.Millisecond)

	_, welB, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	assert.Greater(t, welB.GetConnectionEpoch(), welA.GetConnectionEpoch())
	require.Eventually(t, func() bool { return f.binding(t).ConnectionEpoch == welB.GetConnectionEpoch() }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, welB.GetSessionId(), f.binding(t).SessionID)

	// A's delayed disconnect must not clear B.
	_ = a.Close()
	time.Sleep(200 * time.Millisecond)
	b := f.binding(t)
	assert.Equal(t, welB.GetSessionId(), b.SessionID, "stale disconnect cannot disturb the active run")
	m, err := f.creds.Media(ctx, b.ID, welB.GetSessionId(), welB.GetConnectionEpoch())
	require.NoError(t, err)
	assert.True(t, m.Eligible)
	// A can no longer renew.
	_, err = f.creds.CheckSession(ctx, b.ID, welA.GetSessionId(), tok)
	assert.Equal(t, store.DesktopGuestStaleSession, desktops.GuestCause(err))
	d, err := f.store.GetDesktop(ctx, f.d.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DesktopStatusRunning, d.Status)
}

func TestConduitDesktopGuest_DeletionClosesSessionAndRefusesEverything(t *testing.T) {
	f := newDesktopGuestFixture(t)
	f.confirmProvider(t)
	ctx := context.Background()
	tok, _ := f.redeem(t)
	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)

	_, err = f.store.MarkDesktopDeleting(ctx, f.d.ID, time.Now())
	require.NoError(t, err)
	conduitForgetDesktopGuest(ctx, f.srv, f.d)
	select {
	case <-ls.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("guest session was not closed after the launch was deleted")
	}
	code, _ := f.post(t, desktops.GuestRefreshPath, tok)
	assert.Equal(t, http.StatusUnauthorized, code)
	_, _, err = f.dialGuest(t, tok, f.hello())
	require.Error(t, err, "a revoked complete target admits nothing")
}

func TestConduitDesktopGuest_RefreshOverTheRouteRotatesAndExpiredTokenIsRefused(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, _ := f.redeem(t)
	code, body := f.post(t, desktops.GuestRefreshPath, tok)
	require.Equal(t, http.StatusOK, code)
	next, _ := body["token"].(string)
	require.NotEmpty(t, next)
	require.NotEqual(t, tok, next)
	code, _ = f.post(t, desktops.GuestRefreshPath, tok)
	assert.Equal(t, http.StatusUnauthorized, code, "rotated-out token")
	_, _, err := f.dialGuest(t, tok, f.hello())
	require.Error(t, err)
	_, _, err = f.dialGuest(t, next, f.hello())
	require.NoError(t, err)
}

// A desktop principal is never an agent renewal target and NotifyGrantKeysChanged
// skips desktop sessions: S2 issues no grant (see relay tests).
func TestConduitDesktopGuest_SessionCarriesNoRPC(t *testing.T) {
	f := newDesktopGuestFixture(t)
	tok, _ := f.redeem(t)
	ls, _, err := f.dialGuest(t, tok, f.hello())
	require.NoError(t, err)
	_ = ls
	assert.Zero(t, f.srv.conduit.Load().relay.NotifyGrantKeysChanged())
}
