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

package triggerhandlers

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testRedactionNonUserIdentity struct {
	id   string
	kind string
}

func (i testRedactionNonUserIdentity) ID() string   { return i.id }
func (i testRedactionNonUserIdentity) Type() string { return i.kind }

type testRedactionAgentIdentity struct {
	id        string
	projectID string
}

func (a *testRedactionAgentIdentity) ID() string                          { return a.id }
func (a *testRedactionAgentIdentity) Type() string                        { return "agent" }
func (a *testRedactionAgentIdentity) ProjectID() string                   { return a.projectID }
func (a *testRedactionAgentIdentity) Scopes() []principal.AgentTokenScope { return nil }
func (a *testRedactionAgentIdentity) HasScope(principal.AgentTokenScope) bool {
	return false
}
func (a *testRedactionAgentIdentity) Origin() string     { return "" }
func (a *testRedactionAgentIdentity) Ancestry() []string { return nil }

func TestRedactGitHubTriggerRoutingForAgent(t *testing.T) {
	cases := []struct {
		name      string
		input     ProjectGitHubTriggerRoutingView
		isPrimary bool
		status    string
	}{
		{
			name: "none with siblings",
			input: ProjectGitHubTriggerRoutingView{
				PrimaryProject: nil,
				IsPrimary:      false,
				OtherProjects:  []string{"bravo", "charlie"},
				Status:         "none",
			},
			isPrimary: false,
			status:    "none",
		},
		{
			name: "none with zero siblings (uniform null)",
			input: ProjectGitHubTriggerRoutingView{
				PrimaryProject: nil,
				IsPrimary:      false,
				OtherProjects:  []string{},
				Status:         "none",
			},
			isPrimary: false,
			status:    "none",
		},
		{
			name: "ok with own project primary",
			input: ProjectGitHubTriggerRoutingView{
				PrimaryProject: &ProjectGitHubTriggerPrimaryRef{ID: "proj-a-id", Name: "alpha"},
				IsPrimary:      true,
				OtherProjects:  []string{"bravo", "charlie"},
				Status:         "ok",
			},
			isPrimary: true,
			status:    "ok",
		},
		{
			name: "ok with foreign project primary",
			input: ProjectGitHubTriggerRoutingView{
				PrimaryProject: &ProjectGitHubTriggerPrimaryRef{ID: "proj-b-id", Name: "bravo"},
				IsPrimary:      false,
				OtherProjects:  []string{"bravo", "charlie"},
				Status:         "ok",
			},
			isPrimary: false,
			status:    "ok",
		},
		{
			name: "stale_primary with siblings",
			input: ProjectGitHubTriggerRoutingView{
				PrimaryProject: nil,
				IsPrimary:      false,
				OtherProjects:  []string{"charlie"},
				Status:         "stale_primary",
			},
			isPrimary: false,
			status:    "stale_primary",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Snapshot original input to prove no mutation.
			origPrimary := tc.input.PrimaryProject
			origOthersLen := len(tc.input.OtherProjects)

			got := redactGitHubTriggerRoutingForAgent(tc.input)
			assert.Nil(t, got.PrimaryProject)
			assert.Nil(t, got.OtherProjects)
			assert.True(t, got.Redacted)
			assert.Equal(t, tc.isPrimary, got.IsPrimary)
			assert.Equal(t, tc.status, got.Status)

			// Original struct is untouched.
			assert.Equal(t, origPrimary, tc.input.PrimaryProject)
			assert.Len(t, tc.input.OtherProjects, origOthersLen)
			assert.False(t, tc.input.Redacted)

			// Verify wire JSON carries uniform nulls, redacted=true, and zero sibling/primary leakage.
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			var m map[string]any
			require.NoError(t, json.Unmarshal(raw, &m))
			vPrimary, hasPrimary := m["primary_project"]
			assert.True(t, hasPrimary, "primary_project key must be present")
			assert.Nil(t, vPrimary, "primary_project must serialize as null")
			vOthers, hasOthers := m["other_projects"]
			assert.True(t, hasOthers, "other_projects key must be present")
			assert.Nil(t, vOthers, "other_projects must serialize as null")
			assert.Equal(t, true, m["redacted"])
			assert.NotContains(t, string(raw), "bravo")
			assert.NotContains(t, string(raw), "charlie")
			assert.NotContains(t, string(raw), "proj-b-id")
		})
	}
}

func TestGitHubTriggerSettingsIdentityPredicates(t *testing.T) {
	sessionUser := principal.NewAuthenticatedUser("u1", "u1@example.com", "User One", "member", "session")
	scopedUAT := principal.NewScopedUserIdentity(sessionUser, "proj-1", []string{"project:read"})
	agentIdent := &testRedactionAgentIdentity{id: "agent-1", projectID: "proj-1"}
	delegatedIdent := authz.NewDelegatedAgentIdentity(
		&store.AgentDelegatedCredential{
			ID:                        "cred-1",
			ExchangeAgentCredentialID: "exch-1",
			CeilingPermissionIDs:      []string{"project.read"},
		},
		&store.AgentDelegationGrant{
			ID:                "grant-1",
			AgentID:           "agent-1",
			AgentProjectID:    "proj-1",
			IssuerUserID:      "u1",
			BoundaryKind:      string(principal.BoundaryKindProject),
			BoundaryProjectID: "proj-1",
		},
	)
	nonUserService := testRedactionNonUserIdentity{id: "sa-1", kind: "service"}
	var typedNilUser *principal.AuthenticatedUser
	var typedNilAgent *testRedactionAgentIdentity

	cases := []struct {
		name           string
		id             principal.Identity
		wantNonUser    bool
		wantRedactView bool
	}{
		{"session AuthenticatedUser", sessionUser, false, false},
		{"scoped UAT ScopedUserIdentity", scopedUAT, false, false},
		{"AgentIdentity", agentIdent, true, true},
		{"DelegatedAgentIdentity", delegatedIdent, true, true},
		{"custom non-user service identity", nonUserService, true, true},
		{"untyped nil", nil, false, true},
		{"typed nil UserIdentity", typedNilUser, false, true},
		{"typed nil AgentIdentity", typedNilAgent, false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantNonUser, isNonUserIdentity(tc.id), "isNonUserIdentity")
			assert.Equal(t, tc.wantRedactView, shouldRedactGitHubTriggerRouting(tc.id), "shouldRedactGitHubTriggerRouting")
		})
	}
}

func TestProjectGitHubTriggerRoutingView_FieldSetPin(t *testing.T) {
	want := []string{
		"PrimaryProject",
		"IsPrimary",
		"OtherProjects",
		"Status",
		"Redacted",
	}

	rt := reflect.TypeOf(ProjectGitHubTriggerRoutingView{})
	got := make([]string, 0, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		got = append(got, rt.Field(i).Name)
	}

	wantSorted := slices.Clone(want)
	gotSorted := slices.Clone(got)
	slices.Sort(wantSorted)
	slices.Sort(gotSorted)

	assert.Equal(t, wantSorted, gotSorted,
		"ProjectGitHubTriggerRoutingView field set changed (count=%d, got=%v, want=%v): "+
			"adding, removing, or renaming a field requires an explicit redaction decision in "+
			"redactGitHubTriggerRoutingForAgent and an update to this pin",
		rt.NumField(), got, want,
	)
}
