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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// TestGitHubPRClosed_PausesCICompletedPresetTrigger verifies the P3.1 vertical
// slice end-to-end:
//   - delivering pull_request.closed (merged golden and unmerged variant) pauses
//     matching github.ci_completed preset triggers with status reason pr_closed;
//   - hand-written CEL triggers on the same subject stay active;
//   - triggers for another PR, another project, a project bound to a different
//     installation, and a non-GitHub source in the same project all stay active;
//   - a second closed delivery (duplicate or fresh delivery ID) is a no-op;
//   - a store error in the pause helper never fails the webhook response.
func TestGitHubPRClosed_PausesCICompletedPresetTrigger(t *testing.T) {
	var (
		listTriggersErr = errors.New("injected list triggers failure")
		listCalls       atomic.Int32
	)
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListTriggers: func(ctx context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error) {
				if f.Active() {
					listCalls.Add(1)
					return nil, listTriggersErr
				}
				return inner.ListTriggers(ctx, filter, opts)
			},
		}
	})
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Second)

	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ghAPI.Close)

	const (
		appID         int64 = 4242
		instID        int64 = 987654
		otherInstID   int64 = 987655
		webhookSecret       = "whsec_pr_close_pause_test"
	)

	srv.mu.Lock()
	srv.config.GitHubAppConfig.APIBaseURL = ghAPI.URL
	srv.config.GitHubAppConfig.AppID = appID
	srv.config.GitHubAppConfig.AppSlug = "octo-app"
	srv.config.GitHubAppConfig.WebhookSecret = webhookSecret
	srv.config.GitHubAppConfig.WebhooksEnabled = true
	srv.mu.Unlock()

	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers, experiments.GitHubTriggers:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, srv.experimentRegistry().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()

	owner := &store.User{
		ID:          uuid.NewString(),
		Email:       "pr-close-owner@example.com",
		DisplayName: "PR Close Owner",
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
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: otherInstID,
		AccountLogin:   "octo-org",
		AccountType:    "Organization",
		AppID:          appID,
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"octo-org/octo-repo"},
	}))

	newBoundProject := func(slug string, bindInstID int64) (*store.Project, *store.Agent) {
		t.Helper()
		gitRemote := ghAPI.URL + "/octo-org/octo-repo.git"
		proj := &store.Project{
			ID:        uuid.NewString(),
			Name:      slug,
			Slug:      slug,
			GitRemote: gitRemote,
			CreatedBy: owner.ID,
			Created:   baseNow,
			Updated:   baseNow,
		}
		if bindInstID > 0 {
			ic := bindInstID
			bindingRaw, mErr := json.Marshal(githubInstallationBinding{
				InstallationID: bindInstID,
				Remote:         util.NormalizeGitRemote(gitRemote),
				BoundBy:        owner.ID,
				BoundAt:        baseNow,
			})
			require.NoError(t, mErr)
			proj.GitHubInstallationID = &ic
			proj.Annotations = map[string]string{
				githubInstallationBindingAnnotation: string(bindingRaw),
			}
		}
		require.NoError(t, s.CreateProject(ctx, proj))
		require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, proj.ID, owner.ID))
		srv.invalidateGitHubAssociation(proj.ID)

		ag := &store.Agent{
			ID:        uuid.NewString(),
			Slug:      slug + "-agent",
			Name:      slug + "-agent",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: owner.ID,
			OwnerID:   owner.ID,
			Ancestry:  []string{owner.ID},
			Created:   baseNow,
			Updated:   baseNow,
		}
		require.NoError(t, s.CreateAgent(ctx, ag))
		return proj, ag
	}

	projMain, agentMain := newBoundProject("pr-close-main", instID)
	projUnbound, agentUnbound := newBoundProject("pr-close-unbound", 0)
	projOtherInst, agentOtherInst := newBoundProject("pr-close-other-inst", otherInstID)

	createCIPresetTrigger := func(projID, agentID, name, prRef string) string {
		t.Helper()
		compileBody, mErr := json.Marshal(map[string]any{
			"preset":     triggithub.PresetCICompleted,
			"fields":     map[string]any{"pr": prRef},
			"project_id": projID,
		})
		require.NoError(t, mErr)

		compileReq := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", bytes.NewReader(compileBody))
		compileReq.Header.Set("Content-Type", "application/json")
		compileReq.Header.Set("Authorization", "Bearer "+testDevToken)
		compileRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(compileRec, compileReq)
		require.Equal(t, http.StatusOK, compileRec.Code, "compile %s: %s", name, compileRec.Body.String())

		var compiled struct {
			Match   map[string]any `json:"match"`
			Subject map[string]any `json:"subject"`
			Form    map[string]any `json:"form"`
		}
		require.NoError(t, json.Unmarshal(compileRec.Body.Bytes(), &compiled))
		compiled.Match["form"] = compiled.Form

		createBody, mErr := json.Marshal(map[string]any{
			"name":    name,
			"source":  map[string]any{"kind": "github", "id": ""},
			"match":   compiled.Match,
			"subject": compiled.Subject,
			"action": map[string]any{
				"type":    "message",
				"agentId": agentID,
				"message": "CI completed",
				"wake":    true,
			},
		})
		require.NoError(t, mErr)

		createReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projID+"/triggers", bytes.NewReader(createBody))
		createReq.Header.Set("Content-Type", "application/json")
		createReq.Header.Set("Authorization", "Bearer "+testDevToken)
		createRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(createRec, createReq)
		require.Equal(t, http.StatusCreated, createRec.Code, "create %s: %s", name, createRec.Body.String())

		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
		require.NotEmpty(t, created.ID)
		return created.ID
	}

	// 1. Preset triggers in main project: PR #42 (merged close), PR #43 (unmerged close), PR #99 (untouched).
	trPR42 := createCIPresetTrigger(projMain.ID, agentMain.ID, "ci-pr-42", "octo-org/octo-repo#42")
	trPR43 := createCIPresetTrigger(projMain.ID, agentMain.ID, "ci-pr-43", "octo-org/octo-repo#43")
	trPR99 := createCIPresetTrigger(projMain.ID, agentMain.ID, "ci-pr-99", "octo-org/octo-repo#99")

	// 2. Hand-written CEL trigger on the same subject (no MatchForm) in main project.
	celBody, err := json.Marshal(map[string]any{
		"name":   "hand-cel-pr-42",
		"source": map[string]any{"kind": "github", "id": ""},
		"match": map[string]any{
			"types": []string{"github.check_suite"},
			"rules": []map[string]any{{
				"dialect": "cel",
				"expr":    `event.subject == "github:octo-org/octo-repo#42"`,
			}},
		},
		"action": map[string]any{
			"type":    "message",
			"agentId": agentMain.ID,
			"message": "hand-written CEL",
		},
	})
	require.NoError(t, err)
	celReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projMain.ID+"/triggers", bytes.NewReader(celBody))
	celReq.Header.Set("Content-Type", "application/json")
	celReq.Header.Set("Authorization", "Bearer "+testDevToken)
	celRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(celRec, celReq)
	require.Equal(t, http.StatusCreated, celRec.Code, celRec.Body.String())
	var trHandCEL struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(celRec.Body.Bytes(), &trHandCEL))

	// 3. Non-GitHub (webhook) trigger in main project with matching MatchForm shape to prove source_kind isolation.
	ep := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projMain.ID,
		Name:                "non-gh-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           owner.ID,
	}
	require.NoError(t, s.CreateWebhookEndpoint(ctx, ep))
	trWebhook := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projMain.ID,
		Name:           "webhook-same-form",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       ep.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   store.TriggerDialectCEL,
		MatchForm:      `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + agentMain.ID + `","agentName":"` + agentMain.Slug + `","message":"wh"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedBy:      owner.ID,
	}
	require.NoError(t, s.CreateTrigger(ctx, trWebhook))

	// 4. Same PR #42 preset trigger in another project (unbound) and in a project bound to a different installation.
	trOtherProj := &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projUnbound.ID,
		Name:           "other-proj-pr-42",
		SourceKind:     store.TriggerSourceKindGitHub,
		SourceID:       "",
		MatchTypes:     []string{"github.check_suite"},
		MatchDialect:   store.TriggerDialectCEL,
		MatchForm:      `{"preset":"github.ci_completed","version":1,"fields":{"pr":"octo-org/octo-repo#42"}}`,
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + agentUnbound.ID + `","agentName":"` + agentUnbound.Slug + `","message":"ci"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedBy:      owner.ID,
	}
	require.NoError(t, s.CreateTrigger(ctx, trOtherProj))
	trOtherInst := createCIPresetTrigger(projOtherInst.ID, agentOtherInst.ID, "other-inst-pr-42", "octo-org/octo-repo#42")

	deliverGitHubWebhook := func(deliveryID string, payload []byte) *httptest.ResponseRecorder {
		t.Helper()
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		_, _ = mac.Write(payload)
		sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
		req.Header.Set("X-GitHub-Hook-Installation-Target-ID", fmt.Sprintf("%d", appID))
		req.Header.Set("X-Hub-Signature-256", sig)

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Load the merged pull_request.closed golden payload (octo-org/octo-repo#42, instID=987654, merged=true).
	mergedGoldenPath := filepath.Join("trigger", "github", "testdata", "pull_request__closed.payload.json")
	mergedPayload, err := os.ReadFile(mergedGoldenPath)
	require.NoError(t, err)

	// Deliver merged pull_request.closed for PR #42.
	rec1 := deliverGitHubWebhook("00000000-0000-4000-8000-000000000001", mergedPayload)
	require.Equal(t, http.StatusAccepted, rec1.Code, rec1.Body.String())

	gotPR42, err := s.GetTrigger(ctx, trPR42)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotPR42.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotPR42.StatusReason)
	revAfterPause := gotPR42.Revision

	// All negative cases must remain active.
	for _, tc := range []struct {
		label string
		id    string
	}{
		{"hand-written CEL trigger", trHandCEL.ID},
		{"other PR (#99)", trPR99},
		{"unmerged PR (#43) before its close", trPR43},
		{"non-GitHub webhook trigger", trWebhook.ID},
		{"other project (unbound)", trOtherProj.ID},
		{"project bound to different installation", trOtherInst},
	} {
		got, gErr := s.GetTrigger(ctx, tc.id)
		require.NoError(t, gErr, tc.label)
		assert.Equal(t, store.TriggerStatusActive, got.Status, "%s must remain active", tc.label)
		assert.Empty(t, got.StatusReason, "%s must have empty status_reason", tc.label)
	}

	// Second delivery for PR #42 (fresh delivery ID + distinct updated_at so body SHA differs) is a no-op.
	var secondMap map[string]any
	require.NoError(t, json.Unmarshal(mergedPayload, &secondMap))
	secondMap["pull_request"].(map[string]any)["updated_at"] = "2026-05-01T10:46:00Z"
	secondPayload, err := json.Marshal(secondMap)
	require.NoError(t, err)

	rec2 := deliverGitHubWebhook("00000000-0000-4000-8000-000000000002", secondPayload)
	require.Equal(t, http.StatusAccepted, rec2.Code, rec2.Body.String())

	gotPR42Again, err := s.GetTrigger(ctx, trPR42)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotPR42Again.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotPR42Again.StatusReason)
	assert.Equal(t, revAfterPause, gotPR42Again.Revision, "second close delivery must be a no-op")

	// Deliver unmerged pull_request.closed for PR #43 (merged=false, merged_at=null).
	var unmergedMap map[string]any
	require.NoError(t, json.Unmarshal(mergedPayload, &unmergedMap))
	unmergedMap["number"] = 43
	prObj := unmergedMap["pull_request"].(map[string]any)
	prObj["number"] = 43
	prObj["merged"] = false
	prObj["merged_at"] = nil
	unmergedPayload, err := json.Marshal(unmergedMap)
	require.NoError(t, err)

	rec3 := deliverGitHubWebhook("00000000-0000-4000-8000-000000000003", unmergedPayload)
	require.Equal(t, http.StatusAccepted, rec3.Code, rec3.Body.String())

	gotPR43, err := s.GetTrigger(ctx, trPR43)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotPR43.Status)
	assert.Equal(t, store.TriggerStatusReasonPRClosed, gotPR43.StatusReason)

	// Fault injection: when the pause helper's ListTriggers fails, webhook still returns 202 Accepted.
	var errMap map[string]any
	require.NoError(t, json.Unmarshal(mergedPayload, &errMap))
	errMap["number"] = 99
	errPR := errMap["pull_request"].(map[string]any)
	errPR["number"] = 99
	errPayload, err := json.Marshal(errMap)
	require.NoError(t, err)

	fault.Arm()
	rec4 := deliverGitHubWebhook("00000000-0000-4000-8000-000000000004", errPayload)
	require.Equal(t, http.StatusAccepted, rec4.Code, "pause helper error must not fail webhook: %s", rec4.Body.String())
	assert.GreaterOrEqual(t, listCalls.Load(), int32(1), "pause helper must have attempted ListTriggers")

	// PR #99 stays active because ListTriggers errored.
	gotPR99, err := s.GetTrigger(ctx, trPR99)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotPR99.Status)
}

func TestDeriveGitHubPRRefFromAttributes(t *testing.T) {
	cases := []struct {
		name  string
		attrs map[string]string
		want  string
		ok    bool
	}{
		{
			name:  "valid repo and number",
			attrs: map[string]string{"repo": "octo-org/octo-repo", "number": "42"},
			want:  "octo-org/octo-repo#42",
			ok:    true,
		},
		{
			name:  "nil attrs",
			attrs: nil,
			ok:    false,
		},
		{
			name:  "missing repo",
			attrs: map[string]string{"number": "42"},
			ok:    false,
		},
		{
			name:  "missing number",
			attrs: map[string]string{"repo": "octo-org/octo-repo"},
			ok:    false,
		},
		{
			name:  "repo without slash",
			attrs: map[string]string{"repo": "octo-repo", "number": "42"},
			ok:    false,
		},
		{
			name:  "repo with extra slash",
			attrs: map[string]string{"repo": "octo-org/sub/repo", "number": "42"},
			ok:    false,
		},
		{
			name:  "repo with leading slash",
			attrs: map[string]string{"repo": "/octo-repo", "number": "42"},
			ok:    false,
		},
		{
			name:  "repo with trailing slash",
			attrs: map[string]string{"repo": "octo-org/", "number": "42"},
			ok:    false,
		},
		{
			name:  "repo with surrounding whitespace",
			attrs: map[string]string{"repo": " octo-org/octo-repo ", "number": "42"},
			ok:    false,
		},
		{
			name:  "zero number",
			attrs: map[string]string{"repo": "octo-org/octo-repo", "number": "0"},
			ok:    false,
		},
		{
			name:  "negative number",
			attrs: map[string]string{"repo": "octo-org/octo-repo", "number": "-1"},
			ok:    false,
		},
		{
			name:  "leading zero number",
			attrs: map[string]string{"repo": "octo-org/octo-repo", "number": "042"},
			ok:    false,
		},
		{
			name:  "non-numeric number",
			attrs: map[string]string{"repo": "octo-org/octo-repo", "number": "abc"},
			ok:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := deriveGitHubPRRefFromAttributes(tc.attrs)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
