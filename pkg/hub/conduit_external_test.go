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
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// externalPeerSecret keys the test hub's relay-peer calls.
var externalPeerSecret = []byte("external-relay-peer-secret-0123456789abc")

// externalFixture is a hub in external relay mode over its own registry.
type externalFixture struct {
	*conduitFixture
	regStore registry.Store
	reg      *registry.Registry
}

func externalOptions(t *testing.T, f *externalFixture) ConduitExternalOptions {
	t.Helper()
	auth, err := relay.NewHMACPeerAuthFromPeerSecret(relay.HMACPeerAuthConfig{Secret: append([]byte(nil), externalPeerSecret...), SelfID: "hub-ext"})
	require.NoError(t, err)
	// The clock also drives the stream re-check and its renewal driver, so it
	// starts at the clock the fixture mints grants on (newConduitFixture).
	return ConduitExternalOptions{InstanceID: "hub-ext", PeerAuth: auth, Store: f.regStore, Registry: f.reg, Clock: clock.NewFake(f.clock.Now()),
		replayStore: testReplayStore(t)}
}

// testReplayStore is a shared relay-peer replay store for a test hub: test
// servers have no database client of their own to build one from.
func testReplayStore(t *testing.T) relayPeerReplayStore {
	t.Helper()
	return NewNonceCacheStore(enttest.NewClient(t))
}

// externalRelayAuth is the relay-peer authenticator of a relay calling the
// fixture hub.
func externalRelayAuth(t *testing.T, self string) relay.PeerAuth {
	t.Helper()
	auth, err := relay.NewHMACPeerAuthFromPeerSecret(relay.HMACPeerAuthConfig{Secret: append([]byte(nil), externalPeerSecret...), SelfID: self})
	require.NoError(t, err)
	return auth
}

func newExternalFixture(t *testing.T) *externalFixture {
	t.Helper()
	f := &externalFixture{conduitFixture: newConduitFixture(t)}
	f.regStore = entadapter.NewConduitRegistryStore(enttest.NewClient(t))
	f.reg = registry.New(f.regStore, registry.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	require.NoError(t, f.srv.StartConduitExternal(ctx, externalOptions(t, f)))
	return f
}

// TestConduitExternal_NoRelayOfItsOwn (design §3.9): in external relay mode
// the hub runs no relay, inserts no relay row and serves no in-process
// relay routes; it routes hub-originated traffic and does not tell agents
// to dial conduit.
func TestConduitExternal_NoRelayOfItsOwn(t *testing.T) {
	f := newExternalFixture(t)
	relays, err := f.regStore.ListRelays(context.Background())
	require.NoError(t, err)
	assert.Empty(t, relays, "no relay_instances row")
	assert.Nil(t, f.srv.conduit.Load(), "no in-process relay")
	assert.True(t, f.srv.ConduitExternal())

	// The internal listener serves the hub internal API: a relay-peer
	// request for an in-process relay route finds nothing there.
	internal := httptest.NewServer(f.srv.ConduitInternalHandler())
	t.Cleanup(internal.Close)
	hc := &relay.HubClient{BaseURL: internal.URL, Auth: externalRelayAuth(t, "relay-0")}
	err = hc.Call(context.Background(), relay.InternalPathPrefix+"self", map[string]string{}, nil)
	var refusal *relay.HubRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, http.StatusNotFound, refusal.Status, "no in-process relay routes")

	assert.False(t, f.srv.conduitServing(), "agents are not told to dial conduit")
	assert.False(t, slices.Contains(f.srv.dispatchExperiments(), conduitExperiment))
	assert.True(t, f.srv.conduitRoutable(), "hub-originated traffic routes to the relays")
	assert.NotNil(t, f.srv.conduitRouter())
}

func TestConduitExternal_StartChecks(t *testing.T) {
	f := &externalFixture{conduitFixture: newConduitFixture(t)}
	f.regStore = entadapter.NewConduitRegistryStore(enttest.NewClient(t))
	f.reg = registry.New(f.regStore, registry.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	setConduitExperiment(t, f.srv, false)
	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	require.ErrorIs(t, f.srv.StartConduitExternal(ctx, externalOptions(t, f)), errConduitExternalDisabled)
	setConduitExperiment(t, f.srv, true)

	noAuth := externalOptions(t, f)
	noAuth.PeerAuth = nil
	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	require.Error(t, f.srv.StartConduitExternal(ctx, noAuth))

	// A test server has no database client: without a replay store the
	// start is refused, since every relay-to-hub call would be refused.
	noReplay := externalOptions(t, f)
	noReplay.replayStore = nil
	require.ErrorContains(t, f.srv.StartConduitExternal(ctx, noReplay), "replay store")

	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	require.NoError(t, f.srv.StartConduitExternal(ctx, externalOptions(t, f)))
	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	require.Error(t, f.srv.StartConduitExternal(ctx, externalOptions(t, f)), "started twice")
	require.Error(t, f.srv.StartConduitRelay(ctx, ConduitRelayOptions{PeerAuth: externalOptions(t, f).PeerAuth, Store: f.regStore, Registry: f.reg}),
		"an in-process relay cannot start next to the external runtime")
}

// eligibleRelaysGauge collects scion.hub.conduit.eligible_relays.
func eligibleRelaysGauge(t *testing.T, reader *sdkmetric.ManualReader) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "scion.hub.conduit.eligible_relays" {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "gauge type %T", m.Data)
			if len(g.DataPoints) == 0 {
				return 0, false
			}
			return g.DataPoints[0].Value, true
		}
	}
	return 0, false
}

// conduitDialRefusal decodes the error body of a refused conduit dial.
func conduitDialRefusal(t *testing.T, rec *httptest.ResponseRecorder) (code, message, reason string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	reason, _ = body.Error.Details["reason"].(string)
	return body.Error.Code, body.Error.Message, reason
}

// TestConduitExternal_DialRefusedNotServing (design §3.9, criterion 27):
// a conduit dial to a hub in external relay mode gets 503 unavailable with
// reason conduit_not_serving, and the readiness gauge reports the eligible
// relays: 0 with none, 1 once a live relay registers.
func TestConduitExternal_DialRefusedNotServing(t *testing.T) {
	f := newExternalFixture(t)
	reader := sdkmetric.NewManualReader()
	require.NoError(t, f.srv.RegisterConduitRelayReadinessGauge(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	dial := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		f.srv.handleConduit(rec, req)
		return rec
	}

	rec := dial()
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	code, msg, reason := conduitDialRefusal(t, rec)
	assert.Equal(t, ErrCodeUnavailable, code)
	assert.Equal(t, ptyReasonConduitNotServing, reason)
	assert.Equal(t, conduitExternalNoRelayMsg, msg)
	n, ok := eligibleRelaysGauge(t, reader)
	require.True(t, ok)
	assert.Equal(t, int64(0), n)

	ctx := context.Background()
	// An eligible relay that refuses every connection: the ingress cannot
	// place the dial on it.
	_, err := f.reg.RegisterRelay(ctx, registry.RelayInstance{InstanceID: "relay-0", InternalEndpoint: "http://127.0.0.1:1"})
	require.NoError(t, err)
	// The count is refreshed on its period, not per dial.
	f.srv.refreshConduitEligibleRelays(ctx, f.srv.conduitExternal.Load())
	rec = dial()
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	_, msg, reason = conduitDialRefusal(t, rec)
	assert.Equal(t, ptyReasonConduitNotServing, reason)
	assert.Equal(t, conduitExternalNoIngressMsg, msg, "a relay is eligible, but none took the dial")
	n, _ = eligibleRelaysGauge(t, reader)
	assert.Equal(t, int64(1), n)

	post := httptest.NewRecorder()
	f.srv.handleConduit(post, httptest.NewRequest(http.MethodPost, "/api/v1/conduit", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, post.Code)
	setConduitExperiment(t, f.srv, false)
	off := dial()
	assert.Equal(t, http.StatusNotFound, off.Code)
}

// TestConduitExternal_RevocationEventsPublished: the revocation events the
// relays act on are published with no local relay.
func TestConduitExternal_RevocationEventsPublished(t *testing.T) {
	f := newExternalFixture(t)
	events := NewChannelEventPublisher()
	f.srv.SetEventPublisher(events)
	ch, unsubscribe := events.Subscribe(conduitAuthzChangedSubject, conduitBrokerChangedSubject)
	t.Cleanup(unsubscribe)

	f.srv.publishConduitAuthzChanged(conduitAuthzMatch{UserID: "user-1"})
	f.srv.conduitBrokerCredentialChanged("broker-1")
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case evt := <-ch:
			got[evt.Subject] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("events received: %v", got)
		}
	}
	assert.True(t, got[conduitAuthzChangedSubject])
	assert.True(t, got[conduitBrokerChangedSubject])
}

// TestConduitExternal_ForgetAgentDeletesRelayRows: deleting an agent in
// external mode deletes its session rows on every relay (the owner relay
// closes the session on its next touch or session re-check) and its epoch.
func TestConduitExternal_ForgetAgentDeletesRelayRows(t *testing.T) {
	f := newExternalFixture(t)
	ctx := context.Background()
	gen, err := f.reg.RegisterRelay(ctx, registry.RelayInstance{InstanceID: "relay-0", InternalEndpoint: "http://relay-0:9811"})
	require.NoError(t, err)
	_, err = f.reg.InsertSessionWithNextEpoch(ctx, registry.SessionRecord{
		SessionID: "s-1", PrincipalKind: registry.PrincipalAgent, PrincipalID: f.agent.ID, ProjectID: f.agent.ProjectID,
		RelayInstanceID: "relay-0", RelayGeneration: gen, Transport: registry.TransportWS, EndpointIncarnation: "L1",
	})
	require.NoError(t, err)

	f.srv.conduitForgetAgent(ctx, f.agent.ID)
	ps, err := f.regStore.ListPrincipalSessions(ctx, registry.PrincipalAgent, f.agent.ID)
	require.NoError(t, err)
	assert.Empty(t, ps.Sessions, "session rows deleted")
	assert.Zero(t, ps.CurrentEpoch, "epoch row deleted")
}

// TestConduitExternal_DialReadsNoStore: a conduit dial that a hub in
// external relay mode does not proxy (here the ingress proxy is off) is
// refused without reading the registry (the off cause answers before the
// cached eligible-relay count is consulted). A proxied dial reads the
// registry for relay selection (conduit_ingress_test.go).
func TestConduitExternal_DialReadsNoStore(t *testing.T) {
	f := &externalFixture{conduitFixture: newConduitFixture(t)}
	var reads atomic.Int64
	counting := &registry.FaultStore{Inner: entadapter.NewConduitRegistryStore(enttest.NewClient(t)), Fault: func(_ context.Context, op string) error {
		if op == registry.OpListRelays {
			reads.Add(1)
		}
		return nil
	}}
	f.regStore = counting
	f.reg = registry.New(counting, registry.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.srv.config.SharedSigningSecret = testRelaySessionSecret
	opts := externalOptions(t, f)
	opts.IngressOffCause = ConduitIngressCauseRequiresHMAC
	require.NoError(t, f.srv.StartConduitExternal(ctx, opts))
	before := reads.Load()
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil)
		f.srv.handleConduit(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	}
	assert.Equal(t, before, reads.Load(), "a dial reads no relay rows")
}

// testRelaySessionSecret is the shared session secret of the test hubs in
// external relay mode (admission tokens are keyed from it).
const testRelaySessionSecret = "relay-test-session-secret-0123456789abcdef"

// TestConduitExternal_RequiresSessionSecret: external relay mode refuses to
// start without the shared session secret, which keys admission tokens
// every hub replica must open.
func TestConduitExternal_RequiresSessionSecret(t *testing.T) {
	f := &externalFixture{conduitFixture: newConduitFixture(t)}
	f.regStore = entadapter.NewConduitRegistryStore(enttest.NewClient(t))
	f.reg = registry.New(f.regStore, registry.Config{})
	f.srv.config.SharedSigningSecret = ""
	err := f.srv.StartConduitExternal(context.Background(), externalOptions(t, f))
	require.ErrorIs(t, err, errConduitAdmissionNoKey)
	assert.False(t, f.srv.ConduitExternal())
}

// TestConduitExternal_IngressOffWithoutHMAC (design §3.9, v2.21.52):
// with proxy ingress under explicit hmac, a dial reaches a relay. With the
// proxy off because the resolved peer-auth mode is not hmac (explicit oidc,
// or auto on GCP), the hub still starts, every dial gets 503
// conduit_not_serving, no relay is contacted, the readiness gauge carries
// the cause, and the HTTP readiness endpoint stays ready.
func TestConduitExternal_IngressOffWithoutHMAC(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause string
	}{
		{name: "explicit hmac proxies"},
		{name: "peer auth not hmac keeps the proxy off", cause: ConduitIngressCauseRequiresHMAC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &externalFixture{conduitFixture: newConduitFixture(t)}
			f.regStore = entadapter.NewConduitRegistryStore(enttest.NewClient(t))
			f.reg = registry.New(f.regStore, registry.Config{})
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			var hits atomic.Int32
			relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(relaySrv.Close)
			// Relay staleness is judged against the hub's registry clock
			// (RegistryNow, the wall clock here), not the fixture clock.
			now := time.Now()
			_, err := f.regStore.RegisterRelay(ctx, registry.RelayInstance{InstanceID: "relay-0", InternalEndpoint: relaySrv.URL, StartedAt: now, LastSeen: now})
			require.NoError(t, err)

			opts := externalOptions(t, f)
			opts.IngressOffCause = tc.cause
			f.srv.config.SharedSigningSecret = testRelaySessionSecret
			require.NoError(t, f.srv.StartConduitExternal(ctx, opts), "the hub starts")
			require.Equal(t, 1, f.srv.refreshConduitEligibleRelays(ctx, f.srv.conduitExternal.Load()))

			reader := sdkmetric.NewManualReader()
			require.NoError(t, f.srv.RegisterConduitRelayReadinessGauge(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(context.Background(), &rm))
			cause, found := "", false
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != "scion.hub.conduit.eligible_relays" {
						continue
					}
					g, ok := m.Data.(metricdata.Gauge[int64])
					require.True(t, ok, "gauge type %T", m.Data)
					require.Len(t, g.DataPoints, 1)
					found = true
					assert.EqualValues(t, 1, g.DataPoints[0].Value)
					if v, ok := g.DataPoints[0].Attributes.Value("cause"); ok {
						cause = v.AsString()
					}
				}
			}
			require.True(t, found, "the readiness gauge reports")
			assert.Equal(t, tc.cause, cause, "the gauge's cause attribute")

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			f.srv.handleConduit(rec, req)
			if tc.cause == "" {
				assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				assert.EqualValues(t, 1, hits.Load(), "the dial is proxied to the relay")
			} else {
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				code, msg, reason := conduitDialRefusal(t, rec)
				assert.Equal(t, ErrCodeUnavailable, code)
				assert.Equal(t, ptyReasonConduitNotServing, reason)
				assert.Equal(t, conduitExternalIngressOff+": "+tc.cause, msg)
				assert.Zero(t, hits.Load(), "no request reaches a relay while the proxy is off")
			}

			ready := httptest.NewRecorder()
			f.srv.handleReadyz(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			assert.Equal(t, http.StatusOK, ready.Code, "HTTP readiness is unaffected: %s", ready.Body.String())
		})
	}
}

// TestRefuseConduitExternal_IngressOffCause verifies that refuseConduitExternal
// appends the ingress-off cause token when set and omits it when empty.
func TestRefuseConduitExternal_IngressOffCause(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cause          string
		eligibleRelays int64
		wantMsg        string
	}{
		{
			name:           "cause set appends cause token",
			cause:          ConduitIngressCauseRequiresHMAC,
			eligibleRelays: 1,
			wantMsg:        conduitExternalIngressOff + ": " + ConduitIngressCauseRequiresHMAC,
		},
		{
			name:           "empty cause omits cause token with eligible relays",
			cause:          "",
			eligibleRelays: 1,
			wantMsg:        conduitExternalNoIngressMsg,
		},
		{
			name:           "empty cause omits cause token with no eligible relays",
			cause:          "",
			eligibleRelays: 0,
			wantMsg:        conduitExternalNoRelayMsg,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			s.conduitEligibleRelays.Store(tc.eligibleRelays)
			rt := &conduitExternalRuntime{ingressOffCause: tc.cause}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/conduit", nil)

			s.refuseConduitExternal(rec, req, rt)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			code, msg, reason := conduitDialRefusal(t, rec)
			assert.Equal(t, ErrCodeUnavailable, code)
			assert.Equal(t, ptyReasonConduitNotServing, reason)
			assert.Equal(t, tc.wantMsg, msg)
		})
	}
}
