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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newCICompletedDrainerFixture(t *testing.T, knownAppSlug string) (*Server, store.Store, *recordingDispatcher, *store.Project, *store.Agent, *store.Trigger) {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Second)

	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ghAPI.Close)

	const (
		appID  int64 = 4242
		instID int64 = 987654
	)

	srv.mu.Lock()
	srv.config.GitHubAppConfig.APIBaseURL = ghAPI.URL
	srv.config.GitHubAppConfig.AppID = appID
	srv.config.GitHubAppConfig.AppSlug = knownAppSlug
	srv.config.GitHubAppConfig.WebhookSecret = "whsec_ci_completed_test"
	srv.config.GitHubAppConfig.WebhooksEnabled = true
	srv.mu.Unlock()

	disp := &recordingDispatcher{}
	srv.SetDispatcher(disp)

	setCheckSuiteTestExperiments(t, srv, true, true)
	done := srv.startTriggerDrainer(ctx)
	require.NotNil(t, done)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.stopTriggerDrainer(stopCtx)
	})

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "ci-owner@example.com",
		DisplayName: "CI Owner",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Created:     baseNow,
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	superAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      owner.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "octo-org",
		AccountType:    "Organization",
		AppID:          appID,
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"octo-org/octo-repo"},
	}))

	instCopy := instID
	gitRemote := ghAPI.URL + "/octo-org/octo-repo.git"
	bindingRaw, err := json.Marshal(githubInstallationBinding{
		InstallationID: instID,
		Remote:         util.NormalizeGitRemote(gitRemote),
		BoundBy:        owner.ID,
		BoundAt:        baseNow,
	})
	require.NoError(t, err)

	proj := &store.Project{
		ID:                   uuid.NewString(),
		Name:                 "ci-proj",
		Slug:                 "ci-proj",
		GitRemote:            gitRemote,
		GitHubInstallationID: &instCopy,
		Annotations: map[string]string{
			githubInstallationBindingAnnotation: string(bindingRaw),
		},
		CreatedBy: owner.ID,
		Created:   baseNow,
		Updated:   baseNow,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, proj.ID, owner.ID))
	srv.invalidateGitHubAssociation(proj.ID)

	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "pr-owner-agent",
		Name:      "pr-owner-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		CreatedBy: owner.ID,
		OwnerID:   owner.ID,
		Ancestry:  []string{owner.ID},
		Created:   baseNow,
		Updated:   baseNow,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	compiled, err := triggithub.CompilePreset(triggithub.CompilePresetRequest{
		Preset: triggithub.PresetCICompleted,
		Fields: map[string]any{
			"pr":              "octo-org/octo-repo#42",
			"coalesce_window": "0s",
		},
	})
	require.NoError(t, err)

	msgPayloadBytes, err := json.Marshal(MessageEventPayload{
		AgentID:         agent.ID,
		Message:         "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug}) ${event.attributes.html_url}",
		Wake:            true,
		Offline:         "start",
		QueueTTLSeconds: 21600,
		UntrustedVars: []string{
			"event.attributes.conclusion",
			"event.subject",
			"event.attributes.app_slug",
			"event.attributes.html_url",
		},
	})
	require.NoError(t, err)

	rules := make([]store.TriggerMatchRule, len(compiled.Match.Rules))
	for i, r := range compiled.Match.Rules {
		rules[i] = store.TriggerMatchRule{Dialect: r.Dialect, Expr: r.Expr}
	}
	formRaw, err := json.Marshal(compiled.Form)
	require.NoError(t, err)

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     proj.ID,
		Name:          "ci-octo-org-octo-repo-42",
		Status:        store.TriggerStatusActive,
		SourceKind:    store.TriggerSourceKindGitHub,
		MatchTypes:    compiled.Match.Types,
		MatchRules:    rules,
		MatchForm:     string(formRaw),
		SubjectMode:   compiled.Subject.Mode,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: string(msgPayloadBytes),
		Actions: []store.TriggerAction{
			{
				Type:    store.TriggerActionMessage,
				Payload: string(msgPayloadBytes),
			},
		},
		Revision:  1,
		CreatedBy: owner.ID,
		CreatedAt: baseNow,
		UpdatedAt: baseNow,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    owner.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind: store.EffectCeilingPrincipal,
		},
	}
	require.NoError(t, s.CreateTrigger(ctx, tr))

	return srv, s, disp, proj, agent, tr
}

// TestGitHubCheckSuite_CICompletedPresetOfflineStartPosture exercises the real
// trigger drainer end-to-end with a compiled github.ci_completed trigger using
// message + wake + offline:"start" (dispatch-class) on Bot-sent check_suite
// events across all three Bot-posture outcomes:
//  1. allowlisted third-party app with known App identity -> fires;
//  2. own-App Bot event -> refused (github_own_app_event);
//  3. unknown Hub App identity -> refused (github_app_identity_unknown).
func TestGitHubCheckSuite_CICompletedPresetOfflineStartPosture(t *testing.T) {
	enqueueAndWait := func(t *testing.T, srv *Server, s store.Store, projID, senderLogin, appSlug string) *store.TriggerEvent {
		t.Helper()
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "987654",
			Type:       "github.check_suite",
			Subject:    "github:octo-org/octo-repo#42",
			DedupKey:   uuid.NewString(),
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: map[string]string{
				"provider":        "github",
				"event":           "check_suite",
				"action":          "completed",
				"repo":            "octo-org/octo-repo",
				"is_pull_request": "true",
				"number":          "42",
				"conclusion":      "success",
				"app_slug":        appSlug,
				"html_url":        "https://github.com/octo-org/octo-repo/commit/abc/checks",
				"sender":          senderLogin,
				"sender_type":     "Bot",
			},
			Lists: map[string][]string{
				"pull_request_numbers": {"42"},
			},
			Payload: `{"action":"completed"}`,
			Status:  store.TriggerEventStatusPending,
		}
		_, err := trigger.EnqueueEvent(ctx, nil, s, srv.TriggerEventQueue(), ev)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			stored, gErr := s.GetTriggerEvent(ctx, ev.ID)
			return gErr == nil && stored != nil && stored.Status == store.TriggerEventStatusProcessed
		}, 5*time.Second, 20*time.Millisecond)
		stored, err := s.GetTriggerEvent(ctx, ev.ID)
		require.NoError(t, err)
		return stored
	}

	t.Run("allowlisted_third_party_app_with_known_app_identity_fires", func(t *testing.T) {
		srv, s, disp, proj, agent, tr := newCICompletedDrainerFixture(t, "octo-app")
		ev := enqueueAndWait(t, srv, s, proj.ID, "github-actions[bot]", "github-actions")

		fires, err := s.ListTriggerFires(context.Background(), store.TriggerFireFilter{
			TriggerID: tr.ID,
			EventID:   ev.ID,
		}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)

		calls := disp.getCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, agent.ID, calls[0].Agent.ID)
		assert.Equal(t, "CI success for github:octo-org/octo-repo#42 (github-actions) https://github.com/octo-org/octo-repo/commit/abc/checks", calls[0].Message)
	})

	t.Run("own_app_bot_event_is_refused", func(t *testing.T) {
		srv, s, disp, proj, _, tr := newCICompletedDrainerFixture(t, "octo-app")
		ev := enqueueAndWait(t, srv, s, proj.ID, "octo-app[bot]", "github-actions")

		fires, err := s.ListTriggerFires(context.Background(), store.TriggerFireFilter{
			TriggerID: tr.ID,
			EventID:   ev.ID,
		}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusRefused, fires.Items[0].Status)
		assert.Equal(t, "github own app event", fires.Items[0].Error)
		assert.Empty(t, disp.getCalls())
	})

	t.Run("unknown_app_identity_is_refused", func(t *testing.T) {
		srv, s, disp, proj, _, tr := newCICompletedDrainerFixture(t, "")
		ev := enqueueAndWait(t, srv, s, proj.ID, "github-actions[bot]", "github-actions")

		fires, err := s.ListTriggerFires(context.Background(), store.TriggerFireFilter{
			TriggerID: tr.ID,
			EventID:   ev.ID,
		}, store.ListOptions{})
		require.NoError(t, err)
		require.Len(t, fires.Items, 1)
		assert.Equal(t, store.TriggerFireStatusRefused, fires.Items[0].Status)
		assert.Equal(t, "github app identity unknown", fires.Items[0].Error)
		assert.Empty(t, disp.getCalls())
	})
}
