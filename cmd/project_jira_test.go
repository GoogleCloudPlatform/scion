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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubJiraProjectLookup struct {
	hubclient.ProjectService
	byID      map[string]*hubclient.Project
	list      []hubclient.Project
	getErr    error
	listCalls int
}

func (s *stubJiraProjectLookup) Get(_ context.Context, id string) (*hubclient.Project, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if p, ok := s.byID[id]; ok {
		return p, nil
	}
	return nil, &apiclient.APIError{StatusCode: http.StatusNotFound, Code: "not_found", Message: "project not found"}
}

func (s *stubJiraProjectLookup) List(_ context.Context, _ *hubclient.ListProjectsOptions) (*hubclient.ListProjectsResponse, error) {
	s.listCalls++
	return &hubclient.ListProjectsResponse{Projects: s.list}, nil
}

func TestHubJiraLinks_TextAndJSON(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	svc := &stubJiraService{
		listLinksResp: &hubclient.ListJiraLinksResponse{
			Links: []hubclient.JiraAdminLinkSummary{
				{
					ProjectID:          "proj-1",
					ProjectName:        "Alpha",
					ServiceAccountID:   "asa-1",
					ServiceAccountName: "eng-rw",
					AccessLevel:        "read_write",
					Status:             hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
					Bindings: []hubclient.JiraProjectBinding{
						{ID: "b-1", JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedAt: now},
					},
				},
			},
			Total: 1,
		},
	}

	outputFormat = ""
	var out bytes.Buffer
	require.NoError(t, runHubJiraLinks(context.Background(), svc, &out))
	assert.Contains(t, out.String(), "Alpha")
	assert.Contains(t, out.String(), "eng-rw")
	assert.Contains(t, out.String(), "read_write")
	assert.Contains(t, out.String(), "ENG")

	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubJiraLinks(context.Background(), svc, &out))
	var decoded hubclient.ListJiraLinksResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, 1, decoded.Total)
}

func TestHubJiraAssignAndUnassign(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()
	outputFormat = ""

	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	projects := &stubJiraProjectLookup{
		byID: map[string]*hubclient.Project{},
		list: []hubclient.Project{
			{ID: "proj-uuid-1", Name: "Alpha Project", Slug: "alpha"},
		},
	}
	svc := &stubJiraService{
		listASAResp: &hubclient.ListJiraServiceAccountsResponse{
			ServiceAccounts: []hubclient.JiraServiceAccount{
				{ID: "asa-uuid-1", Name: "eng-rw"},
			},
			Total: 1,
		},
		projectJiraResp: &hubclient.ProjectJiraStatus{
			Linked:  true,
			Updated: &now,
		},
		assignResp: &hubclient.ProjectJiraStatus{
			Linked:      true,
			AccessLevel: "read_write",
			Status:      &hubclient.JiraProjectLinkStatus{State: "binding_lost"},
			Bindings: []hubclient.JiraProjectBinding{
				{JiraProjectID: "10002", JiraProjectKey: "OPS", ErrorCode: "jira_project_not_visible"},
			},
		},
	}

	var out bytes.Buffer
	require.NoError(t, runHubJiraAssign(context.Background(), projects, svc, "alpha", "eng-rw", "read-write", &out))
	assert.Equal(t, "proj-uuid-1", svc.lastAssignProj)
	require.NotNil(t, svc.lastAssignReq)
	assert.Equal(t, "asa-uuid-1", svc.lastAssignReq.ServiceAccountID)
	assert.Equal(t, "read_write", svc.lastAssignReq.AccessLevel)
	assert.Nil(t, svc.lastAssignReq.Updated, "CLI assign is last-writer-wins and must not pre-fetch updated")
	assert.Equal(t, 0, svc.getProjectJiraCalls, "CLI assign must not pre-fetch GetProjectJira")
	assert.Contains(t, out.String(), "Assigned Atlassian service account \"eng-rw\"")
	assert.Contains(t, out.String(), "binding_lost")
	assert.Contains(t, out.String(), "OPS")

	// Invalid --access fails fast.
	err := runHubJiraAssign(context.Background(), projects, svc, "alpha", "eng-rw", "admin", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --access")

	// Unassign
	out.Reset()
	require.NoError(t, runHubJiraUnassign(context.Background(), projects, svc, "alpha", &out))
	assert.Equal(t, "proj-uuid-1", svc.lastUnassignID)
	assert.Contains(t, out.String(), "Unassigned Jira link from project Alpha Project")
}

func TestProjectJira_StatusBindUnbindVerify(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	svc := &stubJiraService{
		projectJiraResp: &hubclient.ProjectJiraStatus{
			SiteConfigured:        true,
			CloudIDResolved:       true,
			SiteURL:               "https://acme.atlassian.net",
			CloudID:               "11111111-2222-3333-4444-555555555555",
			Linked:                true,
			AccessLevel:           "read_write",
			MCPAvailable:          true,
			EffectiveReady:        true,
			SharedWith:            []string{"Beta"},
			SharedWithHiddenCount: 2,
			ServiceAccount: &hubclient.JiraAssignedASASummary{
				ID:          "asa-1",
				Name:        "eng-rw",
				DisplayName: "Scion Eng RW",
				AccountID:   "712020:asa-rw",
				Status:      hubclient.JiraServiceAccountStatus{State: "ok"},
			},
			Status: &hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
			Bindings: []hubclient.JiraProjectBinding{
				{ID: "b-1", JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedAt: now},
			},
		},
		bindResp: &hubclient.BindProjectJiraResponse{
			Binding: hubclient.JiraProjectBinding{ID: "b-2", JiraProjectID: "10002", JiraProjectKey: "OPS", VerifiedAt: now},
			Created: true,
			Status:  hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
		},
		verifyProjResp: &hubclient.ProjectJiraStatus{
			SiteConfigured:  true,
			CloudIDResolved: true,
			SiteURL:         "https://acme.atlassian.net",
			CloudID:         "11111111-2222-3333-4444-555555555555",
			Linked:          true,
			EffectiveReady:  true,
			ServiceAccount:  &hubclient.JiraAssignedASASummary{Name: "eng-rw", Status: hubclient.JiraServiceAccountStatus{State: "ok"}},
			Status:          &hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
		},
	}

	// Status text
	outputFormat = ""
	var out bytes.Buffer
	require.NoError(t, runProjectJiraStatus(context.Background(), svc, "proj-1", &out))
	assert.Contains(t, out.String(), "eng-rw (Scion Eng RW)")
	assert.Contains(t, out.String(), "Beta (+2 more)")
	assert.Contains(t, out.String(), "ENG")
	assert.Contains(t, out.String(), "10001")

	// Status JSON
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runProjectJiraStatus(context.Background(), svc, "proj-1", &out))
	var decoded hubclient.ProjectJiraStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, "read_write", decoded.AccessLevel)

	// Bind
	outputFormat = ""
	out.Reset()
	require.NoError(t, runProjectJiraBind(context.Background(), svc, "proj-1", "OPS", &out))
	assert.Equal(t, "proj-1", svc.lastBindProj)
	assert.Equal(t, "OPS", svc.lastBindReq.JiraProjectKey)
	assert.Contains(t, out.String(), "Bound Jira project OPS (id: 10002)")

	// Unbind resolves exact key -> jira_project_id from read model.
	out.Reset()
	require.NoError(t, runProjectJiraUnbind(context.Background(), svc, "proj-1", "ENG", "", &out))
	assert.Equal(t, "proj-1", svc.lastUnbindProj)
	assert.Equal(t, "10001", svc.lastUnbindKeyID)
	assert.Contains(t, out.String(), "Unbound Jira project ENG (id: 10001)")

	// Unbind requires exact key match (wrong case is not matched).
	err := runProjectJiraUnbind(context.Background(), svc, "proj-1", "eng", "", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Unbind unknown key returns error
	err = runProjectJiraUnbind(context.Background(), svc, "proj-1", "UNKNOWN", "", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Verify
	out.Reset()
	require.NoError(t, runProjectJiraVerify(context.Background(), svc, "proj-1", &out))
	assert.Equal(t, "proj-1", svc.lastVerifyProj)
	assert.Contains(t, out.String(), "Effective Ready:   true")
}

func TestProjectJiraUnbind_Disambiguation(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()
	outputFormat = ""

	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	svc := &stubJiraService{
		projectJiraResp: &hubclient.ProjectJiraStatus{
			Linked: true,
			Bindings: []hubclient.JiraProjectBinding{
				{ID: "b-old", CloudID: "cloud-old", JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedAt: now},
				{ID: "b-new", CloudID: "cloud-new", JiraProjectID: "20001", JiraProjectKey: "ENG", VerifiedAt: now},
			},
		},
	}

	var out bytes.Buffer

	// Ambiguous key across two clouds returns an error listing both jira_project_ids.
	err := runProjectJiraUnbind(context.Background(), svc, "proj-1", "ENG", "", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multiple Jira bindings match key \"ENG\"")
	assert.Contains(t, err.Error(), "10001")
	assert.Contains(t, err.Error(), "20001")
	assert.Contains(t, err.Error(), "--jira-project-id")
	assert.Empty(t, svc.lastUnbindKeyID)

	// Disambiguate with --jira-project-id (with key).
	out.Reset()
	require.NoError(t, runProjectJiraUnbind(context.Background(), svc, "proj-1", "ENG", "10001", &out))
	assert.Equal(t, "10001", svc.lastUnbindKeyID)
	assert.Contains(t, out.String(), "Unbound Jira project ENG (id: 10001)")

	// Disambiguate with --jira-project-id alone (no positional key).
	out.Reset()
	svc.lastUnbindKeyID = ""
	require.NoError(t, runProjectJiraUnbind(context.Background(), svc, "proj-1", "", "20001", &out))
	assert.Equal(t, "20001", svc.lastUnbindKeyID)
	assert.Contains(t, out.String(), "Unbound Jira project ENG (id: 20001)")

	// Disambiguate with direct numeric jira_project_id positional argument.
	out.Reset()
	svc.lastUnbindKeyID = ""
	require.NoError(t, runProjectJiraUnbind(context.Background(), svc, "proj-1", "10001", "", &out))
	assert.Equal(t, "10001", svc.lastUnbindKeyID)
	assert.Contains(t, out.String(), "Unbound Jira project ENG (id: 10001)")

	// Mismatched key + --jira-project-id fails instead of unbinding wrong project.
	svc.lastUnbindKeyID = ""
	err = runProjectJiraUnbind(context.Background(), svc, "proj-1", "OPS", "10001", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Empty(t, svc.lastUnbindKeyID)
}

func TestProjectJiraCommands_AgentAndWindowsGating(t *testing.T) {
	// Read-only commands allowed in agent mode (ptone/scion#10054, Q7).
	for _, path := range []string{"project.jira", "project.jira.status"} {
		assert.True(t, agentAllowed[path], "%q must be allowed in agent mode", path)
		assert.True(t, windowsAllowed[path], "%q must be allowed on Windows", path)
	}
	// Mutating commands disallowed in agent mode, allowed on Windows.
	for _, path := range []string{"project.jira.bind", "project.jira.unbind", "project.jira.verify"} {
		assert.False(t, agentAllowed[path], "%q must NOT be allowed in agent mode", path)
		assert.True(t, windowsAllowed[path], "%q must be allowed on Windows", path)
	}
}

func TestJiraCLI_DerivedBindingStatesAndJSON(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	bindings := []hubclient.JiraProjectBinding{
		{
			ID:                       "b-ok",
			CloudID:                  "cloud-2",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedAt:               now,
			VerifiedServiceAccountID: "asa-2",
			CheckedAt:                &now,
			State:                    "ok",
		},
		{
			ID:                       "b-reproof",
			CloudID:                  "cloud-2",
			JiraProjectID:            "10002",
			JiraProjectKey:           "OPS",
			VerifiedAt:               now,
			VerifiedServiceAccountID: "asa-1",
			CheckedAt:                &now,
			State:                    "reproof_required",
			LastErrorCode:            "jira_project_not_visible",
			ErrorCode:                "jira_project_not_visible",
		},
		{
			ID:             "b-mismatch",
			CloudID:        "cloud-1",
			JiraProjectID:  "10003",
			JiraProjectKey: "OLD",
			VerifiedAt:     now,
			CheckedAt:      &now,
			State:          "site_mismatch",
			SiteMismatch:   true,
		},
		{
			ID:                       "b-failed",
			CloudID:                  "cloud-2",
			JiraProjectID:            "10004",
			JiraProjectKey:           "SEC",
			VerifiedAt:               now,
			VerifiedServiceAccountID: "asa-2",
			CheckedAt:                &now,
			State:                    "proof_failed",
			LastErrorCode:            "jira_project_not_visible",
		},
	}

	projects := &stubJiraProjectLookup{
		byID: map[string]*hubclient.Project{
			"proj-1": {ID: "proj-1", Name: "Alpha", Slug: "alpha"},
		},
	}
	svc := &stubJiraService{
		listASAResp: &hubclient.ListJiraServiceAccountsResponse{
			ServiceAccounts: []hubclient.JiraServiceAccount{{ID: "asa-2", Name: "eng-rw"}},
			Total:           1,
		},
		listLinksResp: &hubclient.ListJiraLinksResponse{
			Links: []hubclient.JiraAdminLinkSummary{{
				ProjectID:          "proj-1",
				ProjectName:        "Alpha",
				ServiceAccountID:   "asa-2",
				ServiceAccountName: "eng-rw",
				AccessLevel:        "read_write",
				Status:             hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
				EffectiveReady:     true,
				Bindings:           bindings,
			}},
			Total: 1,
		},
		projectJiraResp: &hubclient.ProjectJiraStatus{
			SiteConfigured:  true,
			CloudIDResolved: true,
			SiteURL:         "https://acme.atlassian.net",
			CloudID:         "cloud-2",
			Linked:          true,
			AccessLevel:     "read_write",
			EffectiveReady:  true,
			ServiceAccount: &hubclient.JiraAssignedASASummary{
				ID:     "asa-2",
				Name:   "eng-rw",
				Status: hubclient.JiraServiceAccountStatus{State: "ok"},
			},
			Status:   &hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
			Bindings: bindings,
		},
		assignResp: &hubclient.ProjectJiraStatus{
			Linked:      true,
			AccessLevel: "read_write",
			// Even when link state is "ok" (ENG is healthy), non-ok bindings must warn.
			Status:   &hubclient.JiraProjectLinkStatus{State: "ok", CheckedAt: &now},
			Bindings: bindings,
		},
	}

	// 1. scion project jira status (text) shows STATE column for all 4 derived states + errors.
	outputFormat = ""
	var out bytes.Buffer
	require.NoError(t, runProjectJiraStatus(context.Background(), svc, "proj-1", &out))
	statusText := out.String()
	assert.Contains(t, statusText, "STATE")
	assert.Contains(t, statusText, "ENG")
	assert.Contains(t, statusText, "ok")
	assert.Contains(t, statusText, "OPS")
	assert.Contains(t, statusText, "reproof_required")
	assert.Contains(t, statusText, "OLD")
	assert.Contains(t, statusText, "site_mismatch")
	assert.Contains(t, statusText, "SEC")
	assert.Contains(t, statusText, "proof_failed")
	assert.Contains(t, statusText, "jira_project_not_visible")

	// 2. scion project jira status (JSON) includes all new per-binding fields.
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runProjectJiraStatus(context.Background(), svc, "proj-1", &out))
	var statusJSON map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &statusJSON))
	rawBindings, ok := statusJSON["bindings"].([]any)
	require.True(t, ok)
	require.Len(t, rawBindings, 4)
	opsJSON := rawBindings[1].(map[string]any)
	assert.Equal(t, "reproof_required", opsJSON["state"])
	assert.Equal(t, "jira_project_not_visible", opsJSON["last_error_code"])
	assert.Equal(t, "asa-1", opsJSON["verified_service_account_id"])
	assert.NotEmpty(t, opsJSON["checked_at"])
	oldJSON := rawBindings[2].(map[string]any)
	assert.Equal(t, "site_mismatch", oldJSON["state"])
	assert.Equal(t, true, oldJSON["site_mismatch"])

	// 3. scion hub jira links (text) shows derived states + errors.
	outputFormat = ""
	out.Reset()
	require.NoError(t, runHubJiraLinks(context.Background(), svc, &out))
	linksText := out.String()
	assert.Contains(t, linksText, "ENG,OPS (reproof_required: jira_project_not_visible),OLD (site_mismatch),SEC (proof_failed: jira_project_not_visible)")

	// 4. scion hub jira assign (text) warns on non-ok bindings even when link state is "ok".
	out.Reset()
	require.NoError(t, runHubJiraAssign(context.Background(), projects, svc, "proj-1", "eng-rw", "read-write", &out))
	assignText := out.String()
	assert.Contains(t, assignText, "Warning: binding OPS (10002) [reproof_required]: jira_project_not_visible")
	assert.Contains(t, assignText, "Warning: binding OLD (10003) [site_mismatch]")
	assert.Contains(t, assignText, "Warning: binding SEC (10004) [proof_failed]: jira_project_not_visible")
	assert.NotContains(t, assignText, "Warning: binding ENG")
}

func TestResolveHubProjectRef_PropagatesNon404GetErrors(t *testing.T) {
	projects := &stubJiraProjectLookup{
		getErr: &apiclient.APIError{
			StatusCode: http.StatusInternalServerError,
			Code:       "internal_error",
			Message:    "database unavailable",
		},
		list: []hubclient.Project{{ID: "proj-1", Name: "Alpha", Slug: "alpha"}},
	}

	_, _, err := resolveHubProjectRef(context.Background(), projects, "alpha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database unavailable")
	assert.Equal(t, 0, projects.listCalls, "non-404 Get error must propagate without falling back to List")
}

func TestProjectJiraBind_PreviousSiteBindingConflictMessage(t *testing.T) {
	prevFmt := outputFormat
	defer func() { outputFormat = prevFmt }()
	outputFormat = ""

	svc := &stubJiraService{
		bindErr: &apiclient.APIError{
			StatusCode: http.StatusConflict,
			Code:       "previous_site_binding_conflict",
			Message:    "fallback",
			Details: map[string]any{
				"existing_jira_project_key":  "ABC",
				"jira_project_key":           "ABC",
				"cloud_id":                   "cloud-A",
				"jira_project_id":            "10000",
				"requested_jira_project_key": "XYZ",
			},
		},
	}

	var out bytes.Buffer
	err := runProjectJiraBind(context.Background(), svc, "proj-1", "XYZ", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "XYZ")
	assert.Contains(t, err.Error(), "ABC")
	assert.Contains(t, err.Error(), "cloud-A")
	assert.Contains(t, err.Error(), "scion project jira unbind ABC")
}
