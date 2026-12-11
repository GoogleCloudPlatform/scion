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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	githubtrigger "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

func setCheckSuiteTestExperiments(t *testing.T, srv *Server, triggersOn, githubTriggersOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggersOn
		case experiments.GitHubTriggers:
			e.Default = githubTriggersOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, srv.experimentRegistry().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
	srv.reconcileTriggerDrainer(context.Background())
}

func postSignedCheckSuiteWebhook(
	t *testing.T,
	srv *Server,
	secret string,
	appID int64,
	deliveryID string,
	body []byte,
) *httptest.ResponseRecorder {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "GitHub-Hookshot/check-suite-test")
	req.Header.Set("X-GitHub-Event", githubtrigger.EventCheckSuite)
	req.Header.Set("X-GitHub-Delivery", deliveryID)
	req.Header.Set("X-Hub-Signature-256", sig)
	req.Header.Set("X-GitHub-Hook-ID", "4242")
	req.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
	req.Header.Set("X-GitHub-Hook-Installation-Target-ID", strconv.FormatInt(appID, 10))

	rec := httptest.NewRecorder()
	srv.handleGitHubWebhook(rec, req)
	return rec
}

func TestGitHubCheckSuiteIngress_CompletedPRMessageWakeAndSecurityPosture(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	const (
		appID         int64  = 778899
		webhookSecret string = "check-suite-ingress-secret"
		instID        int64  = 987654
	)

	// Fake GitHub API server to prove zero enrichment API calls are made for check_suite.
	var ghAPICalls atomic.Int64
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghAPICalls.Add(1)
		http.Error(w, "unexpected github api call", http.StatusInternalServerError)
	}))
	t.Cleanup(ghAPI.Close)

	baseNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	srv.mu.Lock()
	srv.config.GitHubAppConfig.APIBaseURL = ghAPI.URL
	srv.config.GitHubAppConfig.AppID = appID
	srv.config.GitHubAppConfig.AppSlug = "octo-app"
	srv.config.GitHubAppConfig.WebhookSecret = webhookSecret
	srv.config.GitHubAppConfig.WebhooksEnabled = true
	srv.mu.Unlock()

	srv.githubWebhookIngress.mu.Lock()
	srv.githubWebhookIngress.nowFn = func() time.Time { return baseNow }
	srv.githubWebhookIngress.mu.Unlock()

	disp := &recordingDispatcher{}
	srv.SetDispatcher(disp)

	// Enable hub.triggers (with hub.github_triggers still off) so the drainer starts.
	setCheckSuiteTestExperiments(t, srv, true, false)

	done := srv.startTriggerDrainer(ctx)
	require.NotNil(t, done)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.stopTriggerDrainer(stopCtx)
	})

	// Seed project owner, installation, project, and running target agent.
	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "cs-owner@example.com",
		DisplayName: "CS Owner",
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
		Name:                 "cs-proj",
		Slug:                 "cs-proj",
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

	prPayload, err := os.ReadFile(filepath.Join("trigger", "github", "testdata", "check_suite__completed_pr.payload.json"))
	require.NoError(t, err)
	forkPayload, err := os.ReadFile(filepath.Join("trigger", "github", "testdata", "check_suite__completed_fork.payload.json"))
	require.NoError(t, err)
	reqPayload, err := os.ReadFile(filepath.Join("trigger", "github", "testdata", "check_suite__completed_requested_ignored.payload.json"))
	require.NoError(t, err)

	// 1. Experiment gate: hub.github_triggers off -> 200 ignored, zero events persisted.
	recOff := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), prPayload)
	require.Equal(t, http.StatusOK, recOff.Code, recOff.Body.String())
	evsOff, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, evsOff.Items)

	// Enable both hub.triggers and hub.github_triggers.
	setCheckSuiteTestExperiments(t, srv, true, true)

	// 2. requested and rerequested actions return Handled=false -> 200 ignored, zero events persisted.
	recReq := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), reqPayload)
	require.Equal(t, http.StatusOK, recReq.Code, recReq.Body.String())
	rereqPayload := bytes.Replace(reqPayload, []byte(`"requested"`), []byte(`"rerequested"`), 1)
	recRereq := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), rereqPayload)
	require.Equal(t, http.StatusOK, recRereq.Code, recRereq.Body.String())
	evsAfterIgnored, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, evsAfterIgnored.Items)

	// 3. Create a message trigger matching github.check_suite on PR #42 with wake=true.
	msgPayloadBytes, err := json.Marshal(MessageEventPayload{
		AgentID:       agent.ID,
		Message:       "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug})",
		Wake:          true,
		UntrustedVars: []string{"event.attributes.conclusion", "event.subject", "event.attributes.app_slug"},
	})
	require.NoError(t, err)

	tr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		Name:       "on-ci-pr-42",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindGitHub,
		MatchTypes: []string{"github.check_suite"},
		MatchRules: []store.TriggerMatchRule{
			{
				Dialect: "cel",
				Expr:    `event.subject == 'github:octo-org/octo-repo#42' && event.attributes.conclusion == 'success'`,
			},
		},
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

	// Post signed check_suite.completed PR delivery.
	prDeliveryID := "11111111-2222-4333-8444-555555555555"
	recPR := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, prDeliveryID, prPayload)
	require.Equal(t, http.StatusAccepted, recPR.Code, recPR.Body.String())
	var prResp GitHubWebhookAcceptedResponse
	require.NoError(t, json.Unmarshal(recPR.Body.Bytes(), &prResp))
	require.Len(t, prResp.Events, 1)
	prEventID := prResp.Events[0].EventID

	require.Eventually(t, func() bool {
		stored, gErr := s.GetTriggerEvent(ctx, prEventID)
		return gErr == nil && stored != nil && stored.Status == store.TriggerEventStatusProcessed
	}, 5*time.Second, 20*time.Millisecond)

	storedPR, err := s.GetTriggerEvent(ctx, prEventID)
	require.NoError(t, err)
	assert.Equal(t, "github.check_suite", storedPR.Type)
	assert.Equal(t, "github:octo-org/octo-repo#42", storedPR.Subject)
	assert.Equal(t, "true", storedPR.Attributes["is_pull_request"])
	assert.Equal(t, "42", storedPR.Attributes["number"])
	assert.Equal(t, "success", storedPR.Attributes["conclusion"])
	assert.Equal(t, "github-actions", storedPR.Attributes["app_slug"])

	calls := disp.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, agent.ID, calls[0].Agent.ID)
	assert.Equal(t, "CI success for github:octo-org/octo-repo#42 (github-actions)", calls[0].Message)

	fires, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: tr.ID}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)
	assert.Equal(t, prEventID, fires.Items[0].EventID)

	// 4. Replay deduplication: redelivering same GUID or same signed bytes with fresh GUID creates no new event.
	for _, replayGUID := range []string{prDeliveryID, uuid.NewString()} {
		recDup := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, replayGUID, prPayload)
		require.Equal(t, http.StatusAccepted, recDup.Code, recDup.Body.String())
	}
	evsAfterReplay, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, evsAfterReplay.Items, 1)

	// 5. Fork payload (empty pull_requests): branch subject, is_pull_request=false, zero enrichment API calls.
	recFork := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), forkPayload)
	require.Equal(t, http.StatusAccepted, recFork.Code, recFork.Body.String())
	var forkResp GitHubWebhookAcceptedResponse
	require.NoError(t, json.Unmarshal(recFork.Body.Bytes(), &forkResp))
	require.Len(t, forkResp.Events, 1)
	forkEventID := forkResp.Events[0].EventID

	require.Eventually(t, func() bool {
		stored, gErr := s.GetTriggerEvent(ctx, forkEventID)
		return gErr == nil && stored != nil && stored.Status == store.TriggerEventStatusProcessed
	}, 5*time.Second, 20*time.Millisecond)

	storedFork, err := s.GetTriggerEvent(ctx, forkEventID)
	require.NoError(t, err)
	assert.Equal(t, "github.check_suite", storedFork.Type)
	assert.Equal(t, "github:octo-org/octo-repo@fork-patch-1", storedFork.Subject)
	assert.Equal(t, "false", storedFork.Attributes["is_pull_request"])
	assert.NotContains(t, storedFork.Attributes, "number")
	assert.Zero(t, ghAPICalls.Load(), "check_suite must trigger zero GitHub enrichment API calls")

	// 6. Attribute ceiling skip: oversize escaped head_branch skips with attributes_ceiling and persists no event.
	ceilingPayload := []byte(`{"action":"completed","check_suite":{"head_branch":"` + strings.Repeat(`\u200b`, 900) + `","head_sha":"a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2","updated_at":"2026-05-01T11:55:00Z"},"installation":{"id":987654},"repository":{"full_name":"octo-org/octo-repo"},"sender":{"id":41898282,"login":"github-actions[bot]","type":"Bot"}}`)
	recCeiling := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), ceilingPayload)
	require.Equal(t, http.StatusAccepted, recCeiling.Code, recCeiling.Body.String())
	assert.Contains(t, recCeiling.Body.String(), `"status":"skipped"`)
	assert.Contains(t, recCeiling.Body.String(), `"reason":"attributes_ceiling"`)
	evsAfterCeiling, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, evsAfterCeiling.Items, 2, "attributes_ceiling skip must not persist a trigger event")

	// 7. Freshness & replay safety: stale check_suite sets stale=true; source passes
	// checkTriggerFireReplaySafety identically to other GitHub families, and guarded
	// actions (dispatch_agent / github.comment) are subject to pre-fire stale refusal.
	staleBody := bytes.Replace(prPayload, []byte(`"2026-05-01T10:15:00Z"`), []byte(`"2026-04-29T10:15:00Z"`), 1)
	staleBody = bytes.Replace(staleBody, []byte(`"2026-05-01T10:10:00Z"`), []byte(`"2026-04-29T10:10:00Z"`), 1)
	recStale := postSignedCheckSuiteWebhook(t, srv, webhookSecret, appID, uuid.NewString(), staleBody)
	require.Equal(t, http.StatusAccepted, recStale.Code, recStale.Body.String())
	var staleResp GitHubWebhookAcceptedResponse
	require.NoError(t, json.Unmarshal(recStale.Body.Bytes(), &staleResp))
	require.Len(t, staleResp.Events, 1)
	storedStale, err := s.GetTriggerEvent(ctx, staleResp.Events[0].EventID)
	require.NoError(t, err)
	assert.Equal(t, "true", storedStale.Attributes["stale"])

	_, replayRefusal, replayErr := srv.checkTriggerFireReplaySafety(ctx, &hubfire.FireEvent{
		SourceKind: store.TriggerSourceKindGitHub,
		Type:       storedStale.Type,
		Attributes: storedStale.Attributes,
	})
	require.NoError(t, replayErr)
	assert.Nil(t, replayRefusal, "github.check_suite shares GitHub's replay-protected source classification")
	assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: store.TriggerActionDispatchAgent}))
	assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: store.TriggerActionGitHubComment}))
}

func TestGitHubCheckSuite_BotSenderPostureRefusesDispatchAndCommentByDefault(t *testing.T) {
	srv, _ := testServer(t)
	ctx := context.Background()

	core := serverTriggerCore{srv: srv}
	dummyTrigger := &store.Trigger{
		ID:         uuid.NewString(),
		SourceKind: store.TriggerSourceKindGitHub,
		MatchTypes: []string{"github.check_suite"},
	}

	// Case A: Unknown App identity (no AppSlug, GET /app unavailable) — Bot sender on github.check_suite:
	// message is exempt (not refused), while dispatch_agent and github.comment fail closed via githubBotSenderRefusal.
	srv.mu.Lock()
	srv.config.GitHubAppConfig.AppID = 778899
	srv.config.GitHubAppConfig.AppSlug = ""
	srv.mu.Unlock()

	thirdPartyBotEvent := &hubfire.FireEvent{
		SourceKind: store.TriggerSourceKindGitHub,
		Type:       "github.check_suite",
		Subject:    "github:octo-org/octo-repo#42",
		Attributes: map[string]string{
			"event":       githubtrigger.EventCheckSuite,
			"action":      "completed",
			"sender":      "github-actions[bot]",
			"sender_type": "Bot",
			"app_slug":    "github-actions",
		},
	}

	_, _, refusedMsg := core.PreFireRefusal(ctx, dummyTrigger, store.TriggerAction{Type: store.TriggerActionMessage}, thirdPartyBotEvent)
	assert.False(t, refusedMsg, "message action must not be refused by PreFireRefusal on github.check_suite")

	for _, actionType := range []string{store.TriggerActionDispatchAgent, store.TriggerActionGitHubComment} {
		reason, auditReason, refused := core.PreFireRefusal(ctx, dummyTrigger, store.TriggerAction{Type: actionType}, thirdPartyBotEvent)
		assert.True(t, refused, "action %s must refuse Bot sender when App identity is unknown", actionType)
		assert.Equal(t, "github app identity unknown", reason)
		assert.Equal(t, "github_app_identity_unknown", auditReason)
	}

	// Case B: Known App identity — own-App Bot sender on github.check_suite:
	// message is exempt, while dispatch_agent and github.comment refuse as github own app event.
	srv.mu.Lock()
	srv.config.GitHubAppConfig.AppSlug = "octo-app"
	srv.mu.Unlock()

	ownAppBotEvent := &hubfire.FireEvent{
		SourceKind: store.TriggerSourceKindGitHub,
		Type:       "github.check_suite",
		Subject:    "github:octo-org/octo-repo#42",
		Attributes: map[string]string{
			"event":       githubtrigger.EventCheckSuite,
			"action":      "completed",
			"sender":      "octo-app[bot]",
			"sender_type": "Bot",
			"app_slug":    "octo-app",
		},
	}

	_, _, refusedMsgOwn := core.PreFireRefusal(ctx, dummyTrigger, store.TriggerAction{Type: store.TriggerActionMessage}, ownAppBotEvent)
	assert.False(t, refusedMsgOwn, "message action is exempt from drain-time PreFireRefusal")

	for _, actionType := range []string{store.TriggerActionDispatchAgent, store.TriggerActionGitHubComment} {
		reason, auditReason, refused := core.PreFireRefusal(ctx, dummyTrigger, store.TriggerAction{Type: actionType}, ownAppBotEvent)
		assert.True(t, refused, "action %s must refuse own-App Bot sender", actionType)
		assert.Equal(t, "github own app event", reason)
		assert.Equal(t, "github_own_app_event", auditReason)
		assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: actionType}))
	}
	assert.False(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: store.TriggerActionMessage}))
}
