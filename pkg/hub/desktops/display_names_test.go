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
	"net/http"
	"strings"
	"testing"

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

func assertNoPrivateIdentifier(t *testing.T, label string, forbidden ...string) {
	t.Helper()
	for _, f := range forbidden {
		if f == "" {
			continue
		}
		assert.False(t, strings.Contains(label, f), "label %q must not contain %q", label, f)
	}
}
