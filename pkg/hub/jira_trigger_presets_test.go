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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setJiraTriggersExperimentsForPresets(t *testing.T, srv *Server, githubOn, jiraOn bool) {
	t.Helper()
	overrides := map[string]bool{
		experiments.Triggers:        githubOn || jiraOn,
		experiments.GitHubTriggers:  githubOn,
		experiments.JiraIntegration: jiraOn,
		experiments.JiraTriggers:    jiraOn,
	}
	raw, err := json.Marshal(map[string]any{"overrides": overrides})
	require.NoError(t, err)
	fakeStore := newFakeHubSettingStore()
	fakeStore.seed("experiments", json.RawMessage(raw))
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func TestProjectJiraTriggerSettings_StaleMentionWarningReadOnly(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setJiraTriggersExperimentsForPresets(t, srv, false, true)

	ownerID := tid("jira-stale-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "jira-stale-owner@example.com", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now().UTC(),
	}))
	ownerAuth := NewAuthenticatedUser(ownerID, "jira-stale-owner@example.com", "Owner", store.UserRoleMember, "api")

	projID := tid("jira-stale-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "jira-stale-proj", Slug: "jira-stale-proj",
		CreatedBy: ownerID,
	}))
	projAdminRole, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               tid("jira-stale-owner-rb"),
		RoleDefinitionID: projAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projID,
	})
	require.NoError(t, err)

	asa1ID := tid("jira-stale-asa-1")
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID: asa1ID, Name: "asa-old", ClientID: "c1", AccountID: "712020:old-asa",
		DisplayName: "Old ASA", Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))
	asa2ID := tid("jira-stale-asa-2")
	require.NoError(t, s.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID: asa2ID, Name: "asa-new", ClientID: "c2", AccountID: "712020:new-asa",
		DisplayName: "New ASA", Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))

	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: projID, ServiceAccountID: asa1ID, AccessLevel: store.JiraAccessLevelReadWrite,
		TriggersEnabled: true, Created: time.Now().UTC(), Updated: time.Now().UTC(),
	}))

	// Seed a jira.asa_mentioned trigger targeting asa-old.
	origForm := `{"preset":"jira.asa_mentioned","version":1,"fields":{"account_id":"712020:old-asa","action_kind":"dispatch_agent","subject_mode":"new"}}`
	trID := tid("jira-stale-tr")
	require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
		ID:         trID,
		ProjectID:  projID,
		Name:       "mention-agent",
		SourceKind: store.TriggerSourceKindJira,
		SourceID:   "",
		MatchTypes: []string{"jira.comment.created"},
		MatchRules: []store.TriggerMatchRule{{
			Dialect: "cel",
			Expr:    `has(event.lists.mentions) && '712020:old-asa' in event.lists.mentions`,
		}},
		MatchForm:     origForm,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"message":"hi"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		Status:        store.TriggerStatusActive,
		CreatedBy:     ownerID,
	}))

	getSettings := func() ProjectJiraTriggerSettingsResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projID+"/trigger-sources/jira", nil)
		req = req.WithContext(contextWithCredentialContext(
			contextWithIdentity(ctx, ownerAuth),
			CredentialContext{Kind: CredentialKindInteractive},
		))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var resp ProjectJiraTriggerSettingsResponse
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		return resp
	}

	// While linked to asa1 -> no warnings.
	resp := getSettings()
	assert.True(t, resp.Linked)
	assert.True(t, resp.TriggersEnabled)
	assert.Empty(t, resp.Warnings)

	// Reassign link to asa2 -> GET returns stale-mention warning with "recompile preset" and trigger name,
	// and does NOT rewrite the trigger.
	curLink, err := s.GetJiraProjectLink(ctx, projID)
	require.NoError(t, err)
	_, err = s.MutateJiraProjectLink(ctx, projID, store.JiraProjectLinkMutation{
		Kind:             store.JiraLinkMutationAssign,
		ServiceAccountID: asa2ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		ExpectedUpdated:  curLink.Updated,
	})
	require.NoError(t, err)

	resp = getSettings()
	require.Len(t, resp.Warnings, 1)
	assert.Contains(t, resp.Warnings[0], "mention-agent")
	assert.Contains(t, resp.Warnings[0], "recompile preset")

	// Trigger must remain untouched in the store.
	storedTr, err := s.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, origForm, storedTr.MatchForm)

	// PUT returns the same warnings as GET.
	raw, err := json.Marshal(map[string]any{"triggers_enabled": true})
	require.NoError(t, err)
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/projects/"+projID+"/trigger-sources/jira", bytes.NewReader(raw))
	putReq.Header.Set("Content-Type", "application/json")
	putReq = putReq.WithContext(contextWithCredentialContext(
		contextWithIdentity(ctx, ownerAuth),
		CredentialContext{Kind: CredentialKindInteractive},
	))
	putRR := httptest.NewRecorder()
	srv.mux.ServeHTTP(putRR, putReq)
	require.Equal(t, http.StatusOK, putRR.Code, putRR.Body.String())
	var putResp ProjectJiraTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(putRR.Body.Bytes(), &putResp))
	assert.Equal(t, resp.Warnings, putResp.Warnings)
}

func TestResolveJiraTriggerPresetFields_StoreFaultIsError(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Business state (no link): compile error, not an error.
	fields, cErr, err := resolveJiraTriggerPresetFields(ctx, srv, tid("no-such-project"), "jira.asa_mentioned", nil)
	require.NoError(t, err)
	require.NotNil(t, cErr)
	assert.Nil(t, fields)
	assert.Equal(t, "jira_not_linked", cErr.Fields[0].Code)

	// Infrastructure fault (canceled context against the store): error, no compile error.
	_ = s
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	fields, cErr, err = resolveJiraTriggerPresetFields(canceled, srv, tid("any-project"), "jira.asa_mentioned", nil)
	require.Error(t, err)
	assert.Nil(t, cErr)
	assert.Nil(t, fields)
	assert.False(t, errors.Is(err, store.ErrNotFound))
}
