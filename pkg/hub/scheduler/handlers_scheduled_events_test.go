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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doScheduledEventRequest(t *testing.T, f *scheduledEventFixture, as principal.Identity, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doSchedulerRequest(t, f.deps, f.svc, as, method, path, body)
}

func doScheduledEventUserRequest(t *testing.T, f *scheduledEventFixture, identity principal.Identity, method, projectID, eventPath string, body any) *httptest.ResponseRecorder {
	t.Helper()
	urlPath := "/api/v1/projects/" + projectID + "/scheduled-events"
	if eventPath != "" {
		urlPath += "/" + eventPath
	}
	return doSchedulerRequest(t, f.deps, f.svc, identity, method, urlPath, body)
}

func TestScheduledEvent_Create(t *testing.T) {
	f := setupScheduledEventTest(t)

	req := CreateScheduledEventRequest{
		EventType: "message",
		FireIn:    "30m",
		AgentName: "test-agent",
		Message:   "Hello from scheduler",
	}

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))

	assert.NotEmpty(t, evt.ID)
	assert.Equal(t, f.projectID, evt.ProjectID)
	assert.Equal(t, "message", evt.EventType)
	assert.Equal(t, store.ScheduledEventPending, evt.Status)
	assert.NotEmpty(t, evt.Payload)

	// Verify the fire time is approximately 30 minutes from now
	expectedFireAt := time.Now().Add(30 * time.Minute)
	assert.WithinDuration(t, expectedFireAt, evt.FireAt, 5*time.Second)
}

func TestScheduledEvent_CreateWithName(t *testing.T) {
	f := setupScheduledEventTest(t)

	// Message event with optional name (surrounding whitespace trimmed).
	req := CreateScheduledEventRequest{
		Name:      "  CI check for PR 42  ",
		EventType: "message",
		FireIn:    "30m",
		AgentName: "test-agent",
		Message:   "Recheck CI",
	}
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))
	assert.Equal(t, "CI check for PR 42", evt.Name)

	// Duplicate name is allowed for one-shot events.
	rec2 := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	require.Equal(t, http.StatusCreated, rec2.Code, rec2.Body.String())

	// Get and List both return the stored name.
	getRec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events/"+evt.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var got store.ScheduledEvent
	require.NoError(t, json.NewDecoder(getRec.Body).Decode(&got))
	assert.Equal(t, "CI check for PR 42", got.Name)

	listRec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listResp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(listRec.Body).Decode(&listResp))
	require.Len(t, listResp.Events, 2)
	assert.Equal(t, "CI check for PR 42", listResp.Events[0].Name)
	assert.Equal(t, "CI check for PR 42", listResp.Events[1].Name)

	// Exec one-shot event also stores Name.
	f.deps.execSchedulesEnabled = true
	execReq := CreateScheduledEventRequest{
		Name:      "exec-smoke",
		EventType: "exec",
		FireIn:    "10m",
		AgentName: "test-agent",
		Command:   []string{"/bin/true"},
	}
	execRec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", execReq)
	require.Equal(t, http.StatusCreated, execRec.Code, execRec.Body.String())
	var execEvt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(execRec.Body).Decode(&execEvt))
	assert.Equal(t, "exec-smoke", execEvt.Name)
}

func TestScheduledEvent_CreateDispatchAgentRequiresAgentCreateScope(t *testing.T) {
	f := setupScheduledEventTest(t)

	req := CreateScheduledEventRequest{
		EventType: "dispatch_agent",
		FireIn:    "30m",
		AgentName: "scheduled-worker",
	}

	rec := doScheduledEventUserRequest(t, f, newTestAgentIdentity(f.projectID, principal.ScopeProjectRead), http.MethodPost, f.projectID, "", req)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(principal.ScopeAgentCreate))

	rec = doScheduledEventUserRequest(t, f, newTestAgentIdentity(f.projectID, principal.ScopeProjectRead, principal.ScopeAgentCreate), http.MethodPost, f.projectID, "", req)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// TestScheduledEvent_CreateDispatchAgentScopedUATNeedsBothSelectors covers
// dispatch_agent event create by a scoped UAT of a project owner: a project
// or hub token is admitted when it carries scheduled_event:create and
// agent:create, and refused with 403 when either selector is missing. The
// same unscoped user is admitted.
func TestScheduledEvent_CreateDispatchAgentScopedUATNeedsBothSelectors(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	ownerUserID := hubtestutil.TID("sched-evt-dispatch-owner")
	ownerUser := principal.NewAuthenticatedUser(ownerUserID, "dispatchowner@test.com", "Dispatch Owner", "member", "api")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          ownerUserID,
		Email:       ownerUser.Email(),
		DisplayName: ownerUser.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))
	ensureSchedulerHubMember(t, f.store, ownerUserID)
	bindProjectOwnerRole(t, f.store, f.projectID, ownerUserID)

	req := CreateScheduledEventRequest{
		EventType: "dispatch_agent",
		FireIn:    "30m",
		AgentName: "scoped-worker",
	}

	t.Run("unscoped project owner allowed", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, ownerUser, http.MethodPost, f.projectID, "", req)
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	for _, boundary := range []struct {
		name     string
		boundary principal.TokenBoundary
	}{
		{"project-scoped", principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}},
		{"hub-scoped", principal.TokenBoundary{Kind: principal.BoundaryKindHub}},
	} {
		t.Run(boundary.name+" UAT with both selectors admitted", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:create", "agent:create")
			rec := doScheduledEventUserRequest(t, f, scoped, http.MethodPost, f.projectID, "", req)
			assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		})
		t.Run(boundary.name+" UAT without scheduled_event:create refused", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:read", "agent:create")
			rec := doScheduledEventUserRequest(t, f, scoped, http.MethodPost, f.projectID, "", req)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		})
		t.Run(boundary.name+" UAT without agent:create refused", func(t *testing.T) {
			scoped := scheduleTestUAT(t, ownerUser, boundary.boundary, "scheduled_event:create", "agent:read")
			rec := doScheduledEventUserRequest(t, f, scoped, http.MethodPost, f.projectID, "", req)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		})
	}
}

func TestScheduledEvent_CreateWithFireAt(t *testing.T) {
	f := setupScheduledEventTest(t)

	futureTime := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)

	req := CreateScheduledEventRequest{
		EventType: "message",
		FireAt:    futureTime.Format(time.RFC3339),
		AgentName: "test-agent",
		Message:   "Scheduled for later",
	}

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))

	assert.WithinDuration(t, futureTime, evt.FireAt, 2*time.Second)
}

// TestScheduledEvent_CreateWithOffsetFireAt covers ptone/scion#2473 at the
// HTTP boundary: an offset RFC 3339 fireAt (not "Z"/UTC) parses into a
// time.Time with a nameless FixedZone. Without UTC normalisation at the
// SQLite store boundary, persisting this event and then reading it back
// breaks with a Scan error. This exercises
// the full create -> get round trip through the HTTP handlers, not just the
// store directly.
func TestScheduledEvent_CreateWithOffsetFireAt(t *testing.T) {
	f := setupScheduledEventTest(t)

	// A fixed future offset timestamp, deliberately not UTC.
	futureTime := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	offsetFireAt := futureTime.In(time.FixedZone("", 2*60*60)) // +02:00

	req := CreateScheduledEventRequest{
		EventType: "message",
		FireAt:    offsetFireAt.Format(time.RFC3339),
		AgentName: "test-agent",
		Message:   "Scheduled with an offset fireAt",
	}

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var created store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	assert.WithinDuration(t, futureTime, created.FireAt, 2*time.Second)

	// The read-back path is where ptone/scion#2473 actually broke: a
	// subsequent Get on a row with an un-normalised offset fireAt failed to
	// Scan.
	getRec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events/"+created.ID, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())

	var fetched store.ScheduledEvent
	require.NoError(t, json.NewDecoder(getRec.Body).Decode(&fetched))
	assert.WithinDuration(t, futureTime, fetched.FireAt, 2*time.Second)
}

// fireIn under a non-UTC time.Local is tested in pkg/store/entadapter.

func TestScheduledEvent_CreateWithPlainFlag(t *testing.T) {
	f := setupScheduledEventTest(t)

	req := CreateScheduledEventRequest{
		EventType: "message",
		FireIn:    "10m",
		AgentName: "test-agent",
		Message:   "plain message",
		Plain:     true,
	}

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
	assert.Equal(t, http.StatusCreated, rec.Code)

	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))

	// Verify the Plain flag is preserved in the payload
	var payload firepayload.MessageEventPayload
	require.NoError(t, json.Unmarshal([]byte(evt.Payload), &payload))
	assert.True(t, payload.Plain, "plain flag should be preserved in payload")
	assert.Equal(t, "plain message", payload.Message)
}

// TestScheduledEvent_CreateWithWakeFlag: wake on the create request reaches
// the stored message payload (ptone/scion#7734).
func TestScheduledEvent_CreateWithWakeFlag(t *testing.T) {
	f := setupScheduledEventTest(t)

	for _, wake := range []bool{true, false} {
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "10m",
			AgentName: "test-agent",
			Message:   "wake message",
			Wake:      wake,
		}
		rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var evt store.ScheduledEvent
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))
		var payload firepayload.MessageEventPayload
		require.NoError(t, json.Unmarshal([]byte(evt.Payload), &payload))
		assert.Equal(t, wake, payload.Wake)
		assert.Equal(t, wake, strings.Contains(evt.Payload, `"wake"`), "an unset wake is omitted from the payload")
	}

	// wake is refused on any event type but message.
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", CreateScheduledEventRequest{
		EventType: "dispatch_agent", FireIn: "10m", AgentName: "new-agent", Wake: true,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "wake applies to message and exec events only")
}

func TestScheduledEvent_CreateValidation(t *testing.T) {
	f := setupScheduledEventTest(t)
	basePath := "/api/v1/projects/" + f.projectID + "/scheduled-events"

	tests := []struct {
		name string
		req  CreateScheduledEventRequest
		msg  string
	}{
		{
			name: "missing event type",
			req:  CreateScheduledEventRequest{FireIn: "30m", AgentName: "a", Message: "m"},
			msg:  "eventType is required",
		},
		{
			name: "unsupported event type",
			req:  CreateScheduledEventRequest{EventType: "unknown", FireIn: "30m"},
			msg:  "unsupported event type",
		},
		{
			name: "missing fire time",
			req:  CreateScheduledEventRequest{EventType: "message", AgentName: "a", Message: "m"},
			msg:  "either fireAt or fireIn is required",
		},
		{
			name: "both fire times",
			req:  CreateScheduledEventRequest{EventType: "message", FireAt: "2030-01-01T00:00:00Z", FireIn: "30m", AgentName: "a", Message: "m"},
			msg:  "fireAt and fireIn are mutually exclusive",
		},
		{
			name: "past fire time",
			req:  CreateScheduledEventRequest{EventType: "message", FireAt: "2020-01-01T00:00:00Z", AgentName: "a", Message: "m"},
			msg:  "fireAt must be in the future",
		},
		{
			name: "invalid fire at format",
			req:  CreateScheduledEventRequest{EventType: "message", FireAt: "not-a-timestamp", AgentName: "a", Message: "m"},
			msg:  "fireAt must be a valid",
		},
		{
			name: "invalid fire in format",
			req:  CreateScheduledEventRequest{EventType: "message", FireIn: "invalid", AgentName: "a", Message: "m"},
			msg:  "fireIn must be a valid",
		},
		{
			name: "negative fire in",
			req:  CreateScheduledEventRequest{EventType: "message", FireIn: "-5m", AgentName: "a", Message: "m"},
			msg:  "fireIn must be a positive",
		},
		{
			name: "missing message",
			req:  CreateScheduledEventRequest{EventType: "message", FireIn: "30m", AgentName: "a"},
			msg:  "message is required",
		},
		{
			name: "missing agent",
			req:  CreateScheduledEventRequest{EventType: "message", FireIn: "30m", Message: "m"},
			msg:  "agentId or agentName is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, basePath, tc.req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %s", tc.name)

			var errResp apierr.ErrorResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&errResp))
			assert.Contains(t, errResp.Error.Message, tc.msg)
		})
	}
}

func TestScheduledEvent_List(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	// Create a couple of events directly in the store
	for i, status := range []string{store.ScheduledEventPending, store.ScheduledEventFired} {
		evt := &store.ScheduledEvent{
			ID:        hubtestutil.TID("list-evt-" + string(rune('a'+i))),
			ProjectID: f.projectID,
			EventType: "message",
			FireAt:    time.Now().Add(time.Duration(i+1) * time.Hour),
			Payload:   `{"message":"test"}`,
			Status:    status,
			CreatedAt: time.Now(),
		}
		require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))
	}

	// List all events
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Len(t, resp.Events, 2)
	assert.False(t, resp.ServerTime.IsZero())

	// Filter by status
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?status=pending", nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Len(t, resp.Events, 1)
	assert.Equal(t, store.ScheduledEventPending, resp.Events[0].Status)
}

func TestScheduledEvent_Get(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	evt := &store.ScheduledEvent{
		ID:        hubtestutil.TID("get-evt-1"),
		ProjectID: f.projectID,
		EventType: "message",
		FireAt:    time.Now().Add(1 * time.Hour),
		Payload:   `{"message":"get me"}`,
		Status:    store.ScheduledEventPending,
		CreatedAt: time.Now(),
	}
	require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events/"+hubtestutil.TID("get-evt-1"), nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	var got store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, hubtestutil.TID("get-evt-1"), got.ID)
	assert.Equal(t, "message", got.EventType)
}

func TestScheduledEvent_GetNotFound(t *testing.T) {
	f := setupScheduledEventTest(t)

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events/nonexistent", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestScheduledEvent_GetWrongProject(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	// Create a second project
	project2 := &store.Project{
		ID:   hubtestutil.TID("project-sched-other"),
		Name: "Other Project",
		Slug: "other-project",
	}
	require.NoError(t, f.store.CreateProject(ctx, project2))

	// Create event in first project
	evt := &store.ScheduledEvent{
		ID:        hubtestutil.TID("wrong-project-evt"),
		ProjectID: f.projectID,
		EventType: "message",
		FireAt:    time.Now().Add(1 * time.Hour),
		Payload:   `{}`,
		Status:    store.ScheduledEventPending,
		CreatedAt: time.Now(),
	}
	require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))

	// Try to get it from the other project
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+project2.ID+"/scheduled-events/wrong-project-evt", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestScheduledEvent_Cancel(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	evt := &store.ScheduledEvent{
		ID:        hubtestutil.TID("cancel-evt-1"),
		ProjectID: f.projectID,
		EventType: "message",
		FireAt:    time.Now().Add(1 * time.Hour),
		Payload:   `{"message":"cancel me"}`,
		Status:    store.ScheduledEventPending,
		CreatedAt: time.Now(),
	}
	require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodDelete, "/api/v1/projects/"+f.projectID+"/scheduled-events/"+hubtestutil.TID("cancel-evt-1"), nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify it was cancelled in the store
	got, err := f.store.GetScheduledEvent(ctx, hubtestutil.TID("cancel-evt-1"))
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, got.Status)
}

func TestScheduledEvent_CancelNotFound(t *testing.T) {
	f := setupScheduledEventTest(t)

	rec := doScheduledEventRequest(t, f, f.admin, http.MethodDelete, "/api/v1/projects/"+f.projectID+"/scheduled-events/nonexistent", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestScheduledEvent_Unauthenticated(t *testing.T) {
	f := setupScheduledEventTest(t)

	rec := doScheduledEventRequest(t, f, nil, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestScheduledEvent_NonMemberUserDenied(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	// Create a non-member user (not in the project's members group).
	nonMemberID := hubtestutil.TID("sched-evt-non-member")
	nonMember := principal.NewAuthenticatedUser(nonMemberID, "nonmember@test.com", "Non Member", "member", "api")

	// Ensure the user exists in the store (required for authz group lookups)
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          nonMemberID,
		Email:       nonMember.Email(),
		DisplayName: nonMember.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))

	// Create an event to test get/cancel on
	evt := &store.ScheduledEvent{
		ID:        hubtestutil.TID("authz-test-evt"),
		ProjectID: f.projectID,
		EventType: "message",
		FireAt:    time.Now().Add(1 * time.Hour),
		Payload:   `{"message":"test"}`,
		Status:    store.ScheduledEventPending,
		CreatedAt: time.Now(),
	}
	require.NoError(t, f.store.CreateScheduledEvent(ctx, evt))

	t.Run("list denied", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, nonMember, http.MethodGet, f.projectID, "", nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("get denied", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, nonMember, http.MethodGet, f.projectID, evt.ID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("create denied", func(t *testing.T) {
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "30m",
			AgentName: "test-agent",
			Message:   "Hello",
		}
		rec := doScheduledEventUserRequest(t, f, nonMember, http.MethodPost, f.projectID, "", req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("cancel denied", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, nonMember, http.MethodDelete, f.projectID, evt.ID, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})
}

func TestScheduledEvent_AdminUserAllowed(t *testing.T) {
	f := setupScheduledEventTest(t)

	t.Run("list allowed", func(t *testing.T) {
		rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("create allowed", func(t *testing.T) {
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "30m",
			AgentName: "test-agent",
			Message:   "Hello",
		}
		rec := doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events", req)
		assert.Equal(t, http.StatusCreated, rec.Code)
	})
}

func TestScheduledEvent_HubAdminCrossProjectAllowed(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	// Create a hub-admin user (role="member", not "admin") who is NOT a
	// member of the target project. The only authority this user has over
	// the project's scheduled events comes from the hub-admin role binding.
	hubAdminUserID := hubtestutil.TID("sched-hub-admin")
	hubAdminUser := principal.NewAuthenticatedUser(hubAdminUserID, "hubadmin@test.com", "Hub Admin", "member", "api")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          hubAdminUserID,
		Email:       hubAdminUser.Email(),
		DisplayName: hubAdminUser.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))
	ensureSchedulerHubMember(t, f.store, hubAdminUserID)

	// Give the user a system-scoped hub-admin role binding.
	hubAdminRD, err := f.store.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err, "hub-admin role definition must exist after seeding")
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    "user",
		PrincipalID:      hubAdminUserID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)

	t.Run("list allowed", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, hubAdminUser, http.MethodGet, f.projectID, "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("create route gate allowed", func(t *testing.T) {
		// hub-admin holds scheduled_event.create at system scope, so it passes
		// the scheduled-event route gate (never 403 for scheduled_event.create).
		// Because hub-admin is not a member of projectID and cannot read or
		// message test-agent, strict target authoring masks the target as 404
		// (ptone/scion#8588).
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "30m",
			AgentName: "test-agent",
			Message:   "Hello from hub admin",
		}
		rec := doScheduledEventUserRequest(t, f, hubAdminUser, http.MethodPost, f.projectID, "", req)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Agent not found")
	})
}

func TestScheduledEvent_ProjectOwnerAllowed(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()

	ownerUserID := hubtestutil.TID("sched-evt-owner-user")
	ownerUser := principal.NewAuthenticatedUser(ownerUserID, "schedowner@test.com", "Owner", "member", "api")
	require.NoError(t, f.store.CreateUser(ctx, &store.User{
		ID:          ownerUserID,
		Email:       ownerUser.Email(),
		DisplayName: ownerUser.DisplayName(),
		Role:        "member",
		Status:      "active",
	}))
	ensureSchedulerHubMember(t, f.store, ownerUserID)
	bindProjectOwnerRole(t, f.store, f.projectID, ownerUserID)

	t.Run("list allowed", func(t *testing.T) {
		rec := doScheduledEventUserRequest(t, f, ownerUser, http.MethodGet, f.projectID, "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("create allowed", func(t *testing.T) {
		req := CreateScheduledEventRequest{
			EventType: "message",
			FireIn:    "30m",
			AgentName: "test-agent",
			Message:   "Hello",
		}
		rec := doScheduledEventUserRequest(t, f, ownerUser, http.MethodPost, f.projectID, "", req)
		assert.Equal(t, http.StatusCreated, rec.Code)
	})
}

func TestScheduledEvent_UnknownIdentityTypeDenied(t *testing.T) {
	f := setupScheduledEventTest(t)

	// Create a mock identity with an unknown type to verify fail-closed behavior
	unknown := &unknownTestIdentity{id: "unknown-user"}
	rec := doScheduledEventUserRequest(t, f, unknown, http.MethodGet, f.projectID, "", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestScheduledEvent_MethodNotAllowed(t *testing.T) {
	f := setupScheduledEventTest(t)

	// PATCH on collection
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodPatch, "/api/v1/projects/"+f.projectID+"/scheduled-events", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// POST on individual event
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodPost, "/api/v1/projects/"+f.projectID+"/scheduled-events/some-id", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestScheduledEvent_ListGroupSortAndCursorBinding(t *testing.T) {
	f := setupScheduledEventTest(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	create := func(id, status string, created, fireAt time.Time, firedAt *time.Time) {
		require.NoError(t, f.store.CreateScheduledEvent(ctx, &store.ScheduledEvent{
			ID:        id,
			ProjectID: f.projectID,
			EventType: "message",
			FireAt:    fireAt,
			Payload:   `{"message":"test"}`,
			Status:    status,
			CreatedAt: created,
			FiredAt:   firedAt,
		}))
	}

	soonID := hubtestutil.TID("grp-soon")
	firingID := hubtestutil.TID("grp-firing")
	laterID := hubtestutil.TID("grp-later")
	firedRecentID := hubtestutil.TID("grp-fired-recent")
	cancelledMidID := hubtestutil.TID("grp-cancelled-mid")
	failedOldID := hubtestutil.TID("grp-failed-old")

	tRecent := base.Add(-1 * time.Minute)
	tMid := base.Add(-5 * time.Minute)
	tOld := base.Add(-30 * time.Minute)

	create(laterID, store.ScheduledEventPending, base.Add(-1*time.Minute), base.Add(3*time.Hour), nil)
	create(soonID, store.ScheduledEventPending, base.Add(-10*time.Minute), base.Add(15*time.Minute), nil)
	create(firingID, store.ScheduledEventFiring, base.Add(-20*time.Minute), base.Add(30*time.Minute), nil)
	create(firedRecentID, store.ScheduledEventFired, base.Add(-2*time.Hour), base.Add(-1*time.Minute), &tRecent)
	create(cancelledMidID, store.ScheduledEventCancelled, tMid, base.Add(5*time.Hour), nil)
	create(failedOldID, store.ScheduledEventFailed, base.Add(-3*time.Hour), base.Add(-30*time.Minute), &tOld)

	// Pending group: soonest first (fire_at ASC), paginated with limit=2.
	rec := doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?group=pending&sort=fire_at_asc&limit=2", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var page1 ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&page1))
	assert.Equal(t, 3, page1.TotalCount)
	require.Len(t, page1.Events, 2)
	assert.Equal(t, soonID, page1.Events[0].ID)
	assert.Equal(t, firingID, page1.Events[1].ID)
	require.NotEmpty(t, page1.NextCursor)

	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?group=pending&sort=fire_at_asc&limit=2&cursor="+page1.NextCursor, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var page2 ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&page2))
	require.Len(t, page2.Events, 1)
	assert.Equal(t, laterID, page2.Events[0].ID)
	assert.Empty(t, page2.NextCursor)

	// Past group: most recent completion time first (COALESCE(fired_at, created) DESC).
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?group=past&sort=completed_desc&limit=2", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var pastPage1 ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&pastPage1))
	assert.Equal(t, 3, pastPage1.TotalCount)
	require.Len(t, pastPage1.Events, 2)
	assert.Equal(t, firedRecentID, pastPage1.Events[0].ID)
	assert.Equal(t, cancelledMidID, pastPage1.Events[1].ID)
	require.NotEmpty(t, pastPage1.NextCursor)

	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?group=past&sort=completed_desc&limit=2&cursor="+pastPage1.NextCursor, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var pastPage2 ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&pastPage2))
	require.Len(t, pastPage2.Events, 1)
	assert.Equal(t, failedOldID, pastPage2.Events[0].ID)
	assert.Empty(t, pastPage2.NextCursor)

	// Replaying a pending cursor on past returns 400 invalid_cursor.
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?group=past&sort=completed_desc&limit=2&cursor="+page1.NextCursor, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Comma-separated status filter works.
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?status=pending,firing", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var multiResp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&multiResp))
	assert.Equal(t, 3, multiResp.TotalCount)

	// Single status filter trims surrounding whitespace, matching comma-separated parsing.
	rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?status=%20pending%20", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var singleTrimResp ListScheduledEventsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&singleTrimResp))
	assert.Equal(t, 2, singleTrimResp.TotalCount)

	// Validation errors.
	for _, qs := range []string{
		"group=unknown",
		"sort=invalid_sort",
		"group=pending&status=pending",
	} {
		rec = doScheduledEventRequest(t, f, f.admin, http.MethodGet, "/api/v1/projects/"+f.projectID+"/scheduled-events?"+qs, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "query %s", qs)
	}
}
