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
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestAuthoringSupportedKindWithoutHooksFailsClosed verifies O2: a non-webhook
// source kind with AuthoringSupported=true but no registered authoring hooks
// fails closed (HTTP 500) rather than silently skipping source authorization.
func TestAuthoringSupportedKindWithoutHooksFailsClosed(t *testing.T) {
	const incompleteKind = "incomplete-authoring-kind"
	trigger.RegisterTestSourceKind(t, incompleteKind, trigger.SourceKindPolicy{
		AuthoringSupported: true,
		DisplayName:        "Incomplete",
	})
	// Intentionally register NO TriggerSourceHubRegistration hooks.

	srv, s := testServer(t)
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "incomplete-hooks", Slug: "incomplete-hooks"}
	require.NoError(t, s.CreateProject(ctx, proj))

	reqBody := `{
		"name": "should-fail-closed",
		"source": {"kind": "` + incompleteKind + `"},
		"match": {"types": ["incomplete.event"]},
		"action": {"type": "message", "agentName": "a1", "message": "hi"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", bytes.NewBufferString(reqBody))
	req = req.WithContext(contextWithIdentity(req.Context(), NewDevUser(DevUserConfig{})))
	rec := httptest.NewRecorder()
	srv.triggerSvc().CreateTrigger(rec, req, proj.ID)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "authoring-supported kind without AuthorizeCreate hook must fail closed")
}

type captureSlogMessagesHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *captureSlogMessagesHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureSlogMessagesHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.msgs = append(h.msgs, r.Message)
	h.mu.Unlock()
	return nil
}
func (h *captureSlogMessagesHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureSlogMessagesHandler) WithGroup(_ string) slog.Handler      { return h }
func (h *captureSlogMessagesHandler) countPrefix(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.msgs {
		if strings.HasPrefix(m, prefix) {
			n++
		}
	}
	return n
}

// TestTriggerSimulate_GitHubAssociationFailureDryRunPurity pins dry-run purity
// on the simulate path (rev-3 R3): when a project's GitHub App installation
// association is unauthorized or inconclusive (errGitHubAssociationCheckFailed),
// POST /api/v1/projects/{id}/triggers/simulate must leave project.GitHubAppStatus
// completely unchanged and emit no live fire-refusal/deferral warnings, while
// the live serverTriggerCore.AuthorizeEventSource path writes the error status
// and emits the live warning for the exact same fixture.
func TestTriggerSimulate_GitHubAssociationFailureDryRunPurity(t *testing.T) {
	setupScenario := func(t *testing.T, instID int64, seedActiveInst bool, extraCheck func(context.Context, *store.Project, int64) error) (*triggersTestFixture, *store.Trigger, *store.TriggerEvent) {
		t.Helper()
		f := setupTriggersTestFixture(t)
		ctx := context.Background()

		setExperimentDefaultForTest(t, f.srv, experiments.Triggers, true)
		setExperimentDefaultForTest(t, f.srv, experiments.GitHubTriggers, true)
		f.srv.SetTriggerSimulateRateWindow(-1)
		t.Cleanup(func() { f.srv.SetTriggerSimulateRateWindow(0) })

		if seedActiveInst {
			require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
				InstallationID: instID,
				AccountLogin:   "acme",
				AccountType:    "Organization",
				AppID:          12345,
				Repositories:   []string{"acme/widgets"},
				Status:         store.GitHubInstallationStatusActive,
			}))
		}

		proj, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		proj.GitRemote = fmt.Sprintf("https://%s/acme/widgets.git", f.srv.githubAppWebHost())
		proj.GitHubInstallationID = &instID
		proj.GitHubAppStatus = nil
		require.NoError(t, f.store.UpdateProject(ctx, proj))

		if extraCheck != nil {
			orig := f.srv.githubAssociationExtraCheck
			f.srv.githubAssociationExtraCheck = extraCheck
			t.Cleanup(func() { f.srv.githubAssociationExtraCheck = orig })
		}

		now := time.Now().UTC()
		tr := &store.Trigger{
			ID:            uuid.NewString(),
			ProjectID:     f.projectID,
			Name:          "sim-gh-purity-" + strconv.FormatInt(instID, 10),
			Status:        store.TriggerStatusActive,
			SourceKind:    store.TriggerSourceKindGitHub,
			SourceID:      "",
			MatchTypes:    []string{"github.issue_comment.created"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: fmt.Sprintf(`{"agentId":%q,"message":"hi"}`, f.agentA.ID),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))

		ev := &store.TriggerEvent{
			ID:           uuid.NewString(),
			ProjectID:    f.projectID,
			SourceKind:   store.TriggerSourceKindGitHub,
			SourceID:     strconv.FormatInt(instID, 10),
			Type:         "github.issue_comment.created",
			Subject:      "github:acme/widgets#1",
			DedupKey:     "sim-purity-" + uuid.NewString(),
			OccurredAt:   now,
			ReceivedAt:   now,
			Attributes:   map[string]string{"repo": "acme/widgets"},
			Payload:      `{"action":"created"}`,
			PayloadBytes: 20,
			Status:       store.TriggerEventStatusProcessed,
			CreatedAt:    now,
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))
		return f, tr, ev
	}

	t.Run("unauthorized association leaves GitHubAppStatus unchanged in simulate; live writes error status", func(t *testing.T) {
		ctx := context.Background()
		f, tr, ev := setupScenario(t, 99101, false, nil)

		logSpy := &captureSlogMessagesHandler{}
		origLogger := slog.Default()
		slog.SetDefault(slog.New(logSpy))
		t.Cleanup(func() { slog.SetDefault(origLogger) })

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{tr.ID},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp SimulateTriggersResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Candidates, 1)
		assert.Equal(t, trigger.CandidateOutcomeSkipped, resp.Candidates[0].Outcome)
		assert.Equal(t, trigger.CandidateReasonSourceUnauthorized, resp.Candidates[0].Reason)

		projAfterSim, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		assert.Nil(t, projAfterSim.GitHubAppStatus, "dry-run simulate must not persist GitHubAppStatus on unauthorized association")
		assert.Zero(t, logSpy.countPrefix("GitHub trigger fire "), "dry-run simulate must not emit live fire-refusal warning (persistStatus must be false)")

		// Positive control: live AuthorizeEventSource writes the error status on the same fixture.
		core := serverTriggerCore{srv: f.srv}
		authorized, authzErr := core.AuthorizeEventSource(ctx, ev)
		assert.NoError(t, authzErr)
		assert.False(t, authorized)

		projAfterLive, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		require.NotNil(t, projAfterLive.GitHubAppStatus, "live AuthorizeEventSource must persist GitHubAppStatus on unauthorized association")
		assert.Equal(t, store.GitHubAppStateError, projAfterLive.GitHubAppStatus.State)
		assert.Equal(t, 1, logSpy.countPrefix("GitHub trigger fire refused"), "live AuthorizeEventSource must emit fire-refusal warning")
	})

	t.Run("inconclusive association check leaves GitHubAppStatus unchanged in simulate; live writes error status", func(t *testing.T) {
		ctx := context.Background()
		extraCheck := func(_ context.Context, _ *store.Project, _ int64) error {
			return fmt.Errorf("%w: injected check failure", errGitHubAssociationCheckFailed)
		}
		f, tr, ev := setupScenario(t, 99102, true, extraCheck)

		logSpy := &captureSlogMessagesHandler{}
		origLogger := slog.Default()
		slog.SetDefault(slog.New(logSpy))
		t.Cleanup(func() { slog.SetDefault(origLogger) })

		rec := f.doTrigger(t, f.ownerAuth, "simulate", http.MethodPost, SimulateTriggersRequest{
			EventID:    ev.ID,
			TriggerIDs: []string{tr.ID},
		})
		// Inconclusive check returns an error from Evaluate; regardless of status code,
		// simulate must never mutate project.GitHubAppStatus.
		assert.NotEqual(t, http.StatusNotFound, rec.Code, rec.Body.String())

		projAfterSim, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		assert.Nil(t, projAfterSim.GitHubAppStatus, "dry-run simulate must not persist GitHubAppStatus on inconclusive association check")
		assert.Zero(t, logSpy.countPrefix("GitHub trigger fire "), "dry-run simulate must not emit live fire-deferral warning (persistStatus must be false)")

		// Positive control: live AuthorizeEventSource returns errGitHubAssociationCheckFailed
		// and writes the error status on the same fixture.
		core := serverTriggerCore{srv: f.srv}
		authorized, authzErr := core.AuthorizeEventSource(ctx, ev)
		assert.ErrorIs(t, authzErr, errGitHubAssociationCheckFailed)
		assert.False(t, authorized)

		projAfterLive, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		require.NotNil(t, projAfterLive.GitHubAppStatus, "live AuthorizeEventSource must persist GitHubAppStatus on inconclusive association check")
		assert.Equal(t, store.GitHubAppStateError, projAfterLive.GitHubAppStatus.State)
		assert.Equal(t, 1, logSpy.countPrefix("GitHub trigger fire deferred"), "live AuthorizeEventSource must emit fire-deferral warning")
	})
}
