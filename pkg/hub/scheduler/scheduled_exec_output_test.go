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

package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScheduledExecCapture_Output404AndValidation checks 404 cases on /output
// (non-exec event, no run yet, non-capture run) and authoring validation for
// captureOutput.
func TestScheduledExecCapture_Output404AndValidation(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	eventsURL := "/api/v1/projects/" + f.proj.ID + "/scheduled-events"
	owner := userIdentityFor(f.owner)

	// Invalid captureOutput is rejected with 400 naming only the field.
	recBad := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPost, eventsURL, CreateScheduledEventRequest{
		EventType:     "exec",
		FireIn:        "1h",
		AgentID:       f.sibling.ID,
		Command:       []string{"true"},
		CaptureOutput: "SECRET-BOGUS-VALUE",
	})
	require.Equal(t, http.StatusBadRequest, recBad.Code, recBad.Body.String())
	assert.Contains(t, recBad.Body.String(), "captureOutput")
	assert.NotContains(t, recBad.Body.String(), "SECRET-BOGUS-VALUE")

	// "none" is accepted and normalized to absent (canonical default form).
	recNone := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPost, eventsURL, CreateScheduledEventRequest{
		EventType:     "exec",
		FireIn:        "1h",
		AgentID:       f.sibling.ID,
		Command:       []string{"true"},
		CaptureOutput: "none",
	})
	require.Equal(t, http.StatusCreated, recNone.Code, recNone.Body.String())
	var noneResp struct {
		ID      string `json:"id"`
		Payload string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(recNone.Body.Bytes(), &noneResp))
	assert.NotContains(t, noneResp.Payload, "captureOutput")

	// Pending event (no run yet) -> 404 on /output.
	recNoRun := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodGet, eventsURL+"/"+noneResp.ID+"/output", nil)
	assert.Equal(t, http.StatusNotFound, recNoRun.Code)

	// Non-exec event -> 404 on /output.
	recMsg := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPost, eventsURL, CreateScheduledEventRequest{
		EventType: "message",
		FireIn:    "1h",
		AgentID:   f.sibling.ID,
		Message:   "hi",
	})
	require.Equal(t, http.StatusCreated, recMsg.Code, recMsg.Body.String())
	var msgResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(recMsg.Body.Bytes(), &msgResp))
	recMsgOut := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodGet, eventsURL+"/"+msgResp.ID+"/output", nil)
	assert.Equal(t, http.StatusNotFound, recMsgOut.Code)
}

// TestScheduledExecCapture_RecurringScheduleAuthorityAndTail verifies A11:
// creating a recurring exec schedule with captureOutput:"tail" and PATCHing
// captureOutput requires live agent.attach (same authority as command changes)
// and bumps AuthorizationRevision.
func TestScheduledExecCapture_RecurringScheduleAuthorityAndTail(t *testing.T) {
	f := setupExecAuthoringFixture(t)
	ctx := context.Background()
	schedURL := "/api/v1/projects/" + f.proj.ID + "/schedules"
	owner := userIdentityFor(f.owner)

	// Non-exec schedule rejects captureOutput convenience field.
	recMsg := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPost, schedURL, map[string]any{
		"name":          "msg-no-cap",
		"cronExpr":      "0 * * * *",
		"eventType":     "message",
		"agentName":     f.sibling.Slug,
		"message":       "hi",
		"captureOutput": "tail",
	})
	assert.Equal(t, http.StatusBadRequest, recMsg.Code, recMsg.Body.String())

	// Create recurring exec schedule with captureOutput:"tail".
	recCreate := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPost, schedURL, map[string]any{
		"name":          "exec-tail-sched",
		"cronExpr":      "0 * * * *",
		"eventType":     "exec",
		"agentId":       f.sibling.ID,
		"command":       []string{"sh", "-c", "echo hi"},
		"captureOutput": "tail",
	})
	require.Equal(t, http.StatusCreated, recCreate.Code, recCreate.Body.String())
	var created struct {
		ID      string `json:"id"`
		Payload string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &created))
	afterCreate, err := f.store.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, afterCreate.AuthorizationRevision)
	assert.Contains(t, created.Payload, `"captureOutput":"tail"`)

	// Non-attach reader sees captureOutput in redactedExecPayload, without argv.
	reader := setupNonAdminUserWithPerms(t, f.store, []string{"scheduled_event.read", "scheduled_event.list", "scheduled_event.update"})
	recRed := doSchedulerRequest(t, f.deps, f.svc, reader, http.MethodGet, schedURL+"/"+created.ID, nil)
	require.Equal(t, http.StatusOK, recRed.Code, recRed.Body.String())
	assert.Contains(t, recRed.Body.String(), `\"captureOutput\":\"tail\"`)
	assert.Contains(t, recRed.Body.String(), `\"commandRedacted\":true`)

	// Non-attach reader cannot PATCH captureOutput.
	recDenied := doSchedulerRequest(t, f.deps, f.svc, reader, http.MethodPatch, schedURL+"/"+created.ID, map[string]any{
		"captureOutput": "json",
	})
	assert.GreaterOrEqual(t, recDenied.Code, http.StatusBadRequest)
	afterDenied, err := f.store.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, afterDenied.AuthorizationRevision)

	// Attach holder PATCHing captureOutput tail -> json bumps AuthorizationRevision.
	recPatch1 := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPatch, schedURL+"/"+created.ID, map[string]any{
		"captureOutput": "json",
	})
	require.Equal(t, http.StatusOK, recPatch1.Code, recPatch1.Body.String())
	after1, err := f.store.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, after1.AuthorizationRevision)
	assert.Contains(t, after1.Payload, `"captureOutput":"json"`)

	// PATCHing captureOutput to "none" clears it and bumps AuthorizationRevision again.
	recPatch2 := doSchedulerRequest(t, f.deps, f.svc, owner, http.MethodPatch, schedURL+"/"+created.ID, map[string]any{
		"captureOutput": "none",
	})
	require.Equal(t, http.StatusOK, recPatch2.Code, recPatch2.Body.String())
	after2, err := f.store.GetSchedule(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, after2.AuthorizationRevision)
	assert.NotContains(t, after2.Payload, "captureOutput")
}
