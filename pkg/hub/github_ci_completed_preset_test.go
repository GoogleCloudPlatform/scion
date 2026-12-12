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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		AgentID:  agent.ID,
		Message:  "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug}) ${event.attributes.html_url?}",
		Wake:     true,
		Offline:  "start",
		Template: "default",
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

// TestGitHubCheckSuite_CICompletedCLIMessageSelfHTTPCreateAndSuspendedWake
// verifies the exact CLI-generated --message-self create request body against
// live HTTP POST /api/v1/projects/{id}/triggers -> 201 Created, asserts the
// stored action carries offline="queue", queueTtlSeconds=21600, wake=true, and
// exercises the real drainer with a suspended owner agent and an absent
// html_url attribute so the agent is woken and receives the rendered message.
func TestGitHubCheckSuite_CICompletedCLIMessageSelfHTTPCreateAndSuspendedWake(t *testing.T) {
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
	srv.config.GitHubAppConfig.AppSlug = "octo-app"
	srv.config.GitHubAppConfig.WebhookSecret = "whsec_ci_cli_http_test"
	srv.config.GitHubAppConfig.WebhooksEnabled = true
	srv.mu.Unlock()

	disp := &wakeTrackingDispatcher{}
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
		Email:       "ci-http-owner@example.com",
		DisplayName: "CI HTTP Owner",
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
		Name:                 "ci-http-proj",
		Slug:                 "ci-http-proj",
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

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "ci-wake-broker",
		Slug:   "ci-wake-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}))

	agent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "pr-owner-suspended",
		Name:            "pr-owner-suspended",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseSuspended),
		SuspendReason:   string(state.SuspendReasonIdle),
		CreatedBy:       owner.ID,
		OwnerID:         owner.ID,
		Ancestry:        []string{owner.ID},
		Created:         baseNow,
		Updated:         baseNow,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// Load the exact checked-in CLI --message-self create-request golden,
	// substituting only the placeholder agentId with our real agent's UUID.
	goldenRaw, err := os.ReadFile(filepath.Join("trigger", "github", "testdata", "presets", "cli_create_request__ci_completed_message_self.golden.json"))
	require.NoError(t, err)
	exactBody := bytes.ReplaceAll(goldenRaw, []byte("00000000-0000-4000-8000-000000000042"), []byte(agent.ID))

	// 1. Live HTTP POST /api/v1/projects/{id}/triggers with the exact CLI body -> 201 Created.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", bytes.NewReader(exactBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, "expected 201 Created for exact CLI --message-self body; got %d: %s", rec.Code, rec.Body.String())

	stored, err := s.GetTriggerByName(ctx, proj.ID, "ci-octo-org-octo-repo-42")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Len(t, stored.Actions, 1)
	assert.Equal(t, store.TriggerActionMessage, stored.Actions[0].Type)
	assert.Equal(t, 120, stored.CoalesceWindowSeconds)
	assert.Equal(t, 3600, stored.MaxEventAgeSeconds)

	var storedPayload MessageEventPayload
	require.NoError(t, json.Unmarshal([]byte(stored.Actions[0].Payload), &storedPayload))
	assert.Equal(t, agent.ID, storedPayload.AgentID)
	assert.True(t, storedPayload.Wake)
	assert.Equal(t, MessageOfflineQueue, storedPayload.Offline)
	assert.Equal(t, 21600, storedPayload.QueueTTLSeconds)
	assert.Equal(t, "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug}) ${event.attributes.html_url?}", storedPayload.Message)

	// 2. Create an immediate-fire variant (coalesce_window=0s) via HTTP POST and
	// verify that a Bot-sent check_suite event WITHOUT html_url wakes the
	// suspended owner agent and delivers the rendered message cleanly.
	var fireBodyMap map[string]any
	require.NoError(t, json.Unmarshal(exactBody, &fireBodyMap))
	fireBodyMap["name"] = "ci-octo-org-octo-repo-42-now"
	subjMap := fireBodyMap["subject"].(map[string]any)
	delete(subjMap, "coalesce_window")
	fireBodyBytes, err := json.Marshal(fireBodyMap)
	require.NoError(t, err)

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", bytes.NewReader(fireBodyBytes))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+testDevToken)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusCreated, rec2.Code, rec2.Body.String())

	fireTr, err := s.GetTriggerByName(ctx, proj.ID, "ci-octo-org-octo-repo-42-now")
	require.NoError(t, err)

	// Delete the 2m-coalesce trigger so only the immediate-fire trigger runs on this event.
	require.NoError(t, s.DeleteTrigger(ctx, stored.ID, stored.Revision))

	// Simulate the resumed container reporting running+idle once wake writes starting.
	readyDone := make(chan struct{})
	go func() {
		defer close(readyDone)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			a, gErr := s.GetAgent(context.Background(), agent.ID)
			if gErr == nil && a != nil && a.Phase == string(state.PhaseStarting) {
				_ = s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning), Activity: "idle",
				})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { <-readyDone })

	// Enqueue a Bot-sent check_suite event with NO html_url attribute.
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "987654",
		Type:       "github.check_suite",
		Subject:    "github:octo-org/octo-repo#42",
		DedupKey:   uuid.NewString(),
		OccurredAt: baseNow,
		ReceivedAt: baseNow,
		Attributes: map[string]string{
			"provider":        "github",
			"event":           "check_suite",
			"action":          "completed",
			"repo":            "octo-org/octo-repo",
			"is_pull_request": "true",
			"number":          "42",
			"conclusion":      "success",
			"app_slug":        "github-actions",
			"sender":          "github-actions[bot]",
			"sender_type":     "Bot",
			// html_url intentionally omitted (real GitHub check_suite payloads omit it)
		},
		Lists: map[string][]string{
			"pull_request_numbers": {"42"},
		},
		Payload: `{"action":"completed"}`,
		Status:  store.TriggerEventStatusPending,
	}
	_, err = trigger.EnqueueEvent(ctx, nil, s, srv.TriggerEventQueue(), ev)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		got, gErr := s.GetTriggerEvent(ctx, ev.ID)
		return gErr == nil && got != nil && got.Status == store.TriggerEventStatusProcessed
	}, 5*time.Second, 20*time.Millisecond)

	fires, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{
		TriggerID: fireTr.ID,
		EventID:   ev.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status, "absent html_url must not fail template rendering; error=%q", fires.Items[0].Error)

	disp.mu2.Lock()
	startCalls := append([]wakeDispatchStart(nil), disp.startCalls...)
	msgCalls := append([]wakeDispatchMsg(nil), disp.messageCalls...)
	disp.mu2.Unlock()

	require.Len(t, startCalls, 1, "suspended owner agent must be woken")
	assert.Equal(t, agent.ID, startCalls[0].AgentID)
	assert.True(t, startCalls[0].Continue)

	require.Len(t, msgCalls, 1, "woken owner agent must receive the rendered message")
	assert.Equal(t, agent.ID, msgCalls[0].AgentID)
	assert.Equal(t, "CI success for github:octo-org/octo-repo#42 (github-actions)", strings.TrimSpace(msgCalls[0].Message))
}

// TestGitHubCheckSuite_CICompletedMaxEventAgeRoundTrip verifies that compiling
// github.ci_completed and creating a trigger via HTTP carries
// maxEventAgeSeconds=3600 for the default form and round-trips a non-default
// value (7200 / 2h) through POST create, GET read, and store persistence.
func TestGitHubCheckSuite_CICompletedMaxEventAgeRoundTrip(t *testing.T) {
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
	srv.config.GitHubAppConfig.AppSlug = "octo-app"
	srv.config.GitHubAppConfig.WebhookSecret = "whsec_ci_age_test"
	srv.config.GitHubAppConfig.WebhooksEnabled = true
	srv.mu.Unlock()

	setCheckSuiteTestExperiments(t, srv, true, true)

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "ci-age-owner@example.com",
		DisplayName: "CI Age Owner",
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
		Name:                 "ci-age-proj",
		Slug:                 "ci-age-proj",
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
		Slug:      "ci-age-agent",
		Name:      "ci-age-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		CreatedBy: owner.ID,
		OwnerID:   owner.ID,
		Ancestry:  []string{owner.ID},
		Created:   baseNow,
		Updated:   baseNow,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	cases := []struct {
		name           string
		triggerName    string
		compileFields  map[string]any
		wantAgeSeconds int
	}{
		{
			name:        "default_form_3600",
			triggerName: "ci-age-default",
			compileFields: map[string]any{
				"pr": "octo-org/octo-repo#42",
			},
			wantAgeSeconds: 3600,
		},
		{
			name:        "non_default_7200",
			triggerName: "ci-age-7200",
			compileFields: map[string]any{
				"pr":            "octo-org/octo-repo#42",
				"max_event_age": "2h",
			},
			wantAgeSeconds: 7200,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compileBody, err := json.Marshal(map[string]any{
				"preset":     triggithub.PresetCICompleted,
				"fields":     tc.compileFields,
				"project_id": proj.ID,
			})
			require.NoError(t, err)

			compileReq := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(compileBody))
			compileReq.Header.Set("Content-Type", "application/json")
			compileReq.Header.Set("Authorization", "Bearer "+testDevToken)
			compileRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(compileRec, compileReq)
			require.Equal(t, http.StatusOK, compileRec.Code, compileRec.Body.String())

			var compiled struct {
				Match struct {
					Types []string         `json:"types"`
					Rules []map[string]any `json:"rules"`
				} `json:"match"`
				Subject map[string]any `json:"subject"`
				Form    struct {
					Preset  string         `json:"preset"`
					Version int            `json:"version"`
					Fields  map[string]any `json:"fields"`
				} `json:"form"`
			}
			require.NoError(t, json.Unmarshal(compileRec.Body.Bytes(), &compiled))
			rawAge, ok := compiled.Form.Fields["max_event_age_seconds"].(float64)
			require.True(t, ok, "compiled form must carry numeric max_event_age_seconds")
			assert.Equal(t, tc.wantAgeSeconds, int(rawAge))

			createBody, err := json.Marshal(map[string]any{
				"name": tc.triggerName,
				"source": map[string]any{
					"kind": "github",
					"id":   "",
				},
				"match": map[string]any{
					"types": compiled.Match.Types,
					"rules": compiled.Match.Rules,
					"form":  compiled.Form,
				},
				"subject":            compiled.Subject,
				"maxEventAgeSeconds": int(rawAge),
				"action": map[string]any{
					"type":            "message",
					"agentId":         agent.ID,
					"message":         "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug}) ${event.attributes.html_url?}",
					"wake":            true,
					"offline":         "queue",
					"queueTtlSeconds": 21600,
					"untrustedVars": []string{
						"event.attributes.conclusion",
						"event.subject",
						"event.attributes.app_slug",
						"event.attributes.html_url",
					},
				},
			})
			require.NoError(t, err)

			createReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", bytes.NewReader(createBody))
			createReq.Header.Set("Content-Type", "application/json")
			createReq.Header.Set("Authorization", "Bearer "+testDevToken)
			createRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(createRec, createReq)
			require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

			var createdResp struct {
				ID                 string `json:"id"`
				MaxEventAgeSeconds int    `json:"maxEventAgeSeconds"`
			}
			require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &createdResp))
			assert.Equal(t, tc.wantAgeSeconds, createdResp.MaxEventAgeSeconds)

			getReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.ID+"/triggers/"+createdResp.ID, nil)
			getReq.Header.Set("Authorization", "Bearer "+testDevToken)
			getRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(getRec, getReq)
			require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())

			var fetchedResp struct {
				ID                 string `json:"id"`
				MaxEventAgeSeconds int    `json:"maxEventAgeSeconds"`
			}
			require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &fetchedResp))
			assert.Equal(t, tc.wantAgeSeconds, fetchedResp.MaxEventAgeSeconds)

			stored, err := s.GetTrigger(ctx, createdResp.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAgeSeconds, stored.MaxEventAgeSeconds)
		})
	}
}
