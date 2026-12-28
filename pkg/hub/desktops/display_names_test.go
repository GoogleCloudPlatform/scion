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

package desktops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestComponent_NeutralDisplayNames_EmailAndUUIDShapedAcrossSurfaces proves
// that email-shaped and UUID-shaped IdP display names (including duplicates)
// never reach the roster, the active operator summary, the recipient picker or
// the tab labels, and that duplicates disambiguate neutrally.
func TestComponent_NeutralDisplayNames_EmailAndUUIDShapedAcrossSurfaces(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "neutral-names-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "flat-neutral", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	ownerID := uuid.NewString()
	emailAID := uuid.NewString()
	emailBID := uuid.NewString()
	uuidNameID := uuid.NewString()
	agentID := uuid.NewString()
	uuidShaped := "11111111-2222-4333-8444-555555555555"

	seedNamedUser(t, env, ownerID, "owner.person@example.com", "owner.person@example.com")
	seedNamedUser(t, env, emailAID, "alice.a@example.com", "alice.a@example.com")
	seedNamedUser(t, env, emailBID, "bob.b@example.com", "bob.b@example.com")
	seedNamedUser(t, env, uuidNameID, uuidShaped, "uuid@example.com")
	require.NoError(t, env.st.CreateAgent(context.Background(), &store.Agent{
		ID:        agentID,
		Slug:      "qa@agents.example.com",
		Name:      "QA Bot",
		ProjectID: proj.ID,
		Phase:     "running",
	}))

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Neutral"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()

	for _, req := range []AddParticipantRequest{
		{PrincipalID: emailAID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: emailBID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator},
		{PrincipalID: uuidNameID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: agentID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
	} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", ownerID, store.DesktopPrincipalHuman, req)
		require.Equal(t, http.StatusOK, r.StatusCode)
		var pr DesktopParticipantResponse
		require.NoError(t, json.NewDecoder(r.Body).Decode(&pr))
		_ = r.Body.Close()
		assertNoPrivateIdentifier(t, pr.DisplayName, uuidShaped)
	}

	forbidden := []string{"@", "example.com", uuidShaped, ownerID, emailAID, emailBID, uuidNameID, agentID}
	assertNeutral := func(label string) {
		t.Helper()
		assertNoPrivateIdentifier(t, label, forbidden...)
	}

	// Tab labels: both the receiving tab marker and the live viewer snapshot.
	ownerTab, _, mOwner := dialCorrelatedStream(t, env.srv.URL, d.ID, ownerID, store.DesktopPrincipalHuman)
	defer func() { _ = ownerTab.Close() }()
	aTab, _, mA := dialCorrelatedStream(t, env.srv.URL, d.ID, emailAID, store.DesktopPrincipalHuman)
	defer func() { _ = aTab.Close() }()
	bTab, _, mB := dialCorrelatedStream(t, env.srv.URL, d.ID, emailBID, store.DesktopPrincipalHuman)
	defer func() { _ = bTab.Close() }()
	uTab, _, mU := dialCorrelatedStream(t, env.srv.URL, d.ID, uuidNameID, store.DesktopPrincipalHuman)
	defer func() { _ = uTab.Close() }()
	agTab, _, mAg := dialCorrelatedStream(t, env.srv.URL, d.ID, agentID, store.DesktopPrincipalAgent)
	defer func() { _ = agTab.Close() }()
	assert.Equal(t, "Participant · Tab 1", mOwner.TabLabel)
	assert.Equal(t, "Participant (2) · Tab 1", mA.TabLabel)
	assert.Equal(t, "Participant (3) · Tab 1", mB.TabLabel)
	assert.Equal(t, "Participant (4) · Tab 1", mU.TabLabel)
	assert.Equal(t, "Agent · Tab 1", mAg.TabLabel)

	// Owner takes control; roster and active operator summary stay neutral and
	// duplicates disambiguate without leaking.
	take := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", ownerID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mOwner.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()

	get := env.getDesktop(t, d.ID, emailAID)
	assertNeutral(get.ActiveOperatorDisplayName)
	assert.Equal(t, "Participant", get.ActiveOperatorDisplayName)
	assert.Equal(t, "Participant · Tab 1", get.ActiveOperatorTabLabel)
	names := map[string]string{}
	for _, p := range get.Participants {
		assertNeutral(p.DisplayName)
		names[p.PrincipalID] = p.DisplayName
	}
	assert.Equal(t, "Participant", names[ownerID])
	assert.Equal(t, "Participant (2)", names[emailAID])
	assert.Equal(t, "Participant (3)", names[emailBID])
	assert.Equal(t, "Participant (4)", names[uuidNameID])
	assert.Equal(t, "Agent", names[agentID])
	raw, err := json.Marshal(get)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "example.com")
	assert.NotContains(t, string(raw), uuidShaped)

	// Recipient picker labels.
	rec := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients?connection_id="+mOwner.ConnectionID, ownerID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, rec.StatusCode)
	var recBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&recBody))
	_ = rec.Body.Close()
	require.Len(t, recBody.Recipients, 2)
	for _, r := range recBody.Recipients {
		assertNeutral(r.DisplayName)
		assertNeutral(r.TabLabel)
	}
}

// TestComponent_DuplicateNameNumbering_GrantOrderDiffersFromConnectOrder
// pins a single numbering source: three humans whose IdP names all collapse
// to "Participant" are granted owner -> A -> B but connect B -> A -> owner.
// Tab labels, roster, active operator summary, control requests and the
// recipient picker must still name each person identically.
func TestComponent_DuplicateNameNumbering_GrantOrderDiffersFromConnectOrder(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "numbering-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	env.seedBroker(t, proj.ID, "flat-numbering", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	ownerID, aID, bID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedNamedUser(t, env, ownerID, "owner.person@example.com", "owner.person@example.com")
	seedNamedUser(t, env, aID, "alice.a@example.com", "alice.a@example.com")
	seedNamedUser(t, env, bID, "bob.b@example.com", "bob.b@example.com")

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "Numbering"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	for _, id := range []string{aID, bID} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", ownerID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: id, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator})
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	// Connect in reverse grant order.
	bTab, _, mB := dialCorrelatedStream(t, env.srv.URL, d.ID, bID, store.DesktopPrincipalHuman)
	defer func() { _ = bTab.Close() }()
	aTab, _, mA := dialCorrelatedStream(t, env.srv.URL, d.ID, aID, store.DesktopPrincipalHuman)
	defer func() { _ = aTab.Close() }()
	ownerTab, _, mOwner := dialCorrelatedStream(t, env.srv.URL, d.ID, ownerID, store.DesktopPrincipalHuman)
	defer func() { _ = ownerTab.Close() }()

	// Tab labels follow grant-order numbering regardless of connect order.
	assert.Equal(t, "Participant · Tab 1", mOwner.TabLabel)
	assert.Equal(t, "Participant (2) · Tab 1", mA.TabLabel)
	assert.Equal(t, "Participant (3) · Tab 1", mB.TabLabel)

	// Owner drives; B asks for control.
	take := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", ownerID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mOwner.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()
	ask := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/requests", bID, store.DesktopPrincipalHuman, CreateControlRequestRequest{ConnectionID: mB.ConnectionID})
	require.Equal(t, http.StatusCreated, ask.StatusCode)
	created := decodeControlRequest(t, ask)
	assert.Equal(t, "Participant (3)", created.RequesterDisplayName)
	assert.Equal(t, "Participant (3) · Tab 1", created.RequesterTabLabel)

	get := env.getDesktop(t, d.ID, ownerID)
	roster := map[string]string{}
	for _, p := range get.Participants {
		roster[p.PrincipalID] = p.DisplayName
	}
	assert.Equal(t, "Participant", roster[ownerID])
	assert.Equal(t, "Participant (2)", roster[aID])
	assert.Equal(t, "Participant (3)", roster[bID])

	// Active operator: display name and tab label agree with the roster.
	assert.Equal(t, roster[ownerID], get.ActiveOperatorDisplayName)
	assert.True(t, strings.HasPrefix(get.ActiveOperatorTabLabel, get.ActiveOperatorDisplayName+" · "), "active operator %q vs tab label %q", get.ActiveOperatorDisplayName, get.ActiveOperatorTabLabel)

	// Control request: both fields derive from the same string as the roster.
	require.Len(t, get.ControlRequests, 1)
	cr := get.ControlRequests[0]
	assert.Equal(t, roster[bID], cr.RequesterDisplayName)
	assert.True(t, strings.HasPrefix(cr.RequesterTabLabel, cr.RequesterDisplayName+" · "), "request %q vs tab label %q", cr.RequesterDisplayName, cr.RequesterTabLabel)

	// Recipient picker: display_name equals the roster name for every principal
	// and every tab label starts with it.
	rec := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+"/control/recipients?connection_id="+mOwner.ConnectionID, ownerID, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, rec.StatusCode)
	var recBody PassRecipientsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&recBody))
	_ = rec.Body.Close()
	require.Len(t, recBody.Recipients, 2)
	for _, r := range recBody.Recipients {
		assert.Equal(t, roster[r.PrincipalID], r.DisplayName, "picker name for %s", r.ConnectionID)
		assert.True(t, strings.HasPrefix(r.TabLabel, r.DisplayName+" · "), "picker %q vs tab label %q", r.DisplayName, r.TabLabel)
	}
}

// TestComponent_StreamConnectAndAskForControl_NeverSweepOtherParticipants pins
// that the display-name numbering performed on the stream connect path and on
// Ask for Control is a pure read: an unswept stale participant row (expired
// membership, live tab) survives another principal's connect and request, and
// is swept only by a status read.
func TestComponent_StreamConnectAndAskForControl_NeverSweepOtherParticipants(t *testing.T) {
	env := newComponentEnv(t, true)
	proj := env.seedProject(t, "no-sweep-proj", map[string]string{ProjectExperimentOptInLabel: "true"})
	broker, _ := env.seedBroker(t, proj.ID, "flat-no-sweep", []string{store.BrokerWorkloadDesktops}, []string{store.BrokerWorkloadDesktops}, 4)

	ownerID, bobID, staleID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedNamedUser(t, env, ownerID, "Owner One", "owner@example.com")
	seedNamedUser(t, env, bobID, "Participant Person", "bob@example.com")
	seedNamedUser(t, env, staleID, "Participant Person", "stale@example.com")

	resp := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", ownerID, store.DesktopPrincipalHuman, CreateDesktopRequest{Name: "NoSweep"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var d DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&d))
	_ = resp.Body.Close()
	for _, id := range []string{staleID, bobID} {
		r := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/participants", ownerID, store.DesktopPrincipalHuman, AddParticipantRequest{PrincipalID: id, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOperator})
		require.Equal(t, http.StatusOK, r.StatusCode)
		_ = r.Body.Close()
	}

	ownerTab, _, mOwner := dialCorrelatedStream(t, env.srv.URL, d.ID, ownerID, store.DesktopPrincipalHuman)
	defer func() { _ = ownerTab.Close() }()
	staleTab, _, _ := dialCorrelatedStream(t, env.srv.URL, d.ID, staleID, store.DesktopPrincipalHuman)
	defer func() { _ = staleTab.Close() }()
	take := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/take", ownerID, store.DesktopPrincipalHuman, ControlRequest{ConnectionID: mOwner.ConnectionID})
	require.Equal(t, http.StatusOK, take.StatusCode)
	_ = take.Body.Close()

	// The stale participant loses membership but the row is not yet swept.
	env.deps.denyProjectAccess(staleID)
	viewersBefore := func() int {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		require.True(t, ok)
		return st.ViewerCount
	}()
	require.Equal(t, 2, viewersBefore)

	// Bob connects (numbering runs at registration) and asks for control.
	bobTab, _, mBob := dialCorrelatedStream(t, env.srv.URL, d.ID, bobID, store.DesktopPrincipalHuman)
	defer func() { _ = bobTab.Close() }()
	ask := env.doJSON(t, http.MethodPost, "/api/v1/desktops/"+d.ID+"/control/requests", bobID, store.DesktopPrincipalHuman, CreateControlRequestRequest{ConnectionID: mBob.ConnectionID})
	require.Equal(t, http.StatusCreated, ask.StatusCode)
	created := decodeControlRequest(t, ask)
	// The unswept row still occupies its grant-order ordinal.
	assert.Equal(t, "Participant Person (2)", created.RequesterDisplayName)
	assert.Equal(t, "Participant Person (2) · Tab 1", mBob.TabLabel)

	rows, err := env.st.ListDesktopParticipants(context.Background(), d.ID)
	require.NoError(t, err)
	ids := map[string]bool{}
	for _, p := range rows {
		ids[p.PrincipalID] = true
	}
	assert.True(t, ids[staleID], "connect and Ask for Control must not delete another participant's row")
	st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
	require.True(t, ok)
	assert.Equal(t, viewersBefore+1, st.ViewerCount, "the stale participant's live tab must not be revoked by another principal's connect")

	// A status read is where the sweep belongs.
	get := env.getDesktop(t, d.ID, ownerID)
	for _, p := range get.Participants {
		assert.NotEqual(t, staleID, p.PrincipalID)
	}
	require.Eventually(t, func() bool {
		st, ok := env.adapter.StreamStatus(context.Background(), broker.ID, d.ID)
		return ok && st.ViewerCount == viewersBefore
	}, 2*time.Second, 15*time.Millisecond, "status read sweeps the stale row and revokes its tab")
	rows, err = env.st.ListDesktopParticipants(context.Background(), d.ID)
	require.NoError(t, err)
	for _, p := range rows {
		assert.NotEqual(t, staleID, p.PrincipalID)
	}
}

func TestControlRequestQueue_PerDesktopCapDropsOldest(t *testing.T) {
	q := &controlRequestQueue{}
	for i := 0; i < maxPendingControlRequestsPerDesktop+5; i++ {
		q.add(&controlRequest{ID: fmt.Sprintf("r-%d", i), DesktopID: "d1", RequesterConnectionID: fmt.Sprintf("c-%d", i)})
	}
	got := q.list("d1")
	require.Len(t, got, maxPendingControlRequestsPerDesktop)
	assert.Equal(t, "r-5", got[0].ID, "oldest entries are dropped first")
	assert.Equal(t, fmt.Sprintf("r-%d", maxPendingControlRequestsPerDesktop+4), got[len(got)-1].ID)
	// Re-asking from an existing tab replaces in place and never grows the slice.
	q.add(&controlRequest{ID: "r-again", DesktopID: "d1", RequesterConnectionID: "c-10"})
	assert.Len(t, q.list("d1"), maxPendingControlRequestsPerDesktop)
	// Other desktops are independent.
	q.add(&controlRequest{ID: "other", DesktopID: "d2", RequesterConnectionID: "c-0"})
	assert.Len(t, q.list("d2"), 1)
	assert.Len(t, q.list("d1"), maxPendingControlRequestsPerDesktop)
}

func assertNoPrivateIdentifier(t *testing.T, label string, forbidden ...string) {
	t.Helper()
	for _, f := range forbidden {
		if f == "" {
			continue
		}
		assert.False(t, strings.Contains(label, f), "label %q must not contain %q", label, f)
	}
}
