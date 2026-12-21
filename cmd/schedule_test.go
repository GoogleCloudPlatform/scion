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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduleCreateValidation(t *testing.T) {
	// Save and restore flags
	origType := scheduleType
	origIn := scheduleIn
	origAt := scheduleAt
	origAgent := scheduleAgent
	origMessage := scheduleMessage
	defer func() {
		scheduleType = origType
		scheduleIn = origIn
		scheduleAt = origAt
		scheduleAgent = origAgent
		scheduleMessage = origMessage
	}()

	t.Run("empty type rejected", func(t *testing.T) {
		scheduleType = ""
		scheduleIn = "30m"
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported event type")
	})

	t.Run("missing timing", func(t *testing.T) {
		scheduleType = "message"
		scheduleIn = ""
		scheduleAt = ""
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "either --in or --at is required")
	})

	t.Run("mutually exclusive timing", func(t *testing.T) {
		scheduleType = "message"
		scheduleIn = "30m"
		scheduleAt = "2026-03-18T15:00:00Z"
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})

	t.Run("unsupported type", func(t *testing.T) {
		scheduleType = "invalid"
		scheduleIn = "30m"
		scheduleAt = ""
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported event type")
	})

	t.Run("message missing agent", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "")
		scheduleType = "message"
		scheduleIn = "30m"
		scheduleAt = ""
		scheduleAgent = ""
		scheduleMessage = "hello"
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "--agent is required")
	})

	t.Run("message missing message", func(t *testing.T) {
		scheduleType = "message"
		scheduleIn = "30m"
		scheduleAt = ""
		scheduleAgent = "worker-1"
		scheduleMessage = ""
		err := scheduleCreateArgs(nil, nil)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "--message is required")
	})
}

func TestScheduleCommandStructure(t *testing.T) {
	// Verify the command group is correctly set up
	assert.Equal(t, "schedule", scheduleCmd.Use)

	// Verify subcommands are registered
	subcommands := scheduleCmd.Commands()
	names := make([]string, len(subcommands))
	for i, cmd := range subcommands {
		names[i] = cmd.Use
	}

	assert.Contains(t, names, "list")
	assert.Contains(t, names, "get <id>")
	assert.Contains(t, names, "cancel <id-or-name>")
	assert.Contains(t, names, "create")
}

func TestScheduleWhen(t *testing.T) {
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return now }))

	tests := []struct {
		name   string
		t      time.Time
		status string
		want   string
	}{
		{"pending overdue reads now", now.Add(-5 * time.Minute), "pending", "now"},
		{"pending long overdue reads now", now.Add(-3 * 24 * time.Hour), "pending", "now"},
		{"pending due exactly now", now, "pending", "now"},
		{"pending future", now.Add(5 * time.Minute), "pending", "in 5m"},
		{"pending future under a minute", now.Add(30 * time.Second), "pending", "in <1m"},
		{"fired past", now.Add(-2 * time.Hour), "fired", "2h ago"},
		{"cancelled past", now.Add(-5 * time.Minute), "cancelled", "5m ago"},
		{"active future next run", now.Add(3 * time.Hour), "active", "in 3h"},
		{"paused future next run", now.Add(25 * time.Hour), "paused", "in 1d"},
		{"pending zero time", time.Time{}, "pending", "never"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, scheduleWhen(tc.t, tc.status))
		})
	}
}

func TestScheduleStatusLabel(t *testing.T) {
	assert.Equal(t, "active", scheduleStatusLabel("active", ""))
	assert.Equal(t, "paused", scheduleStatusLabel("paused", ""))
	assert.Equal(t, "paused (creator_deleted)", scheduleStatusLabel("paused", "creator_deleted"))
	assert.Equal(t, "paused (cron_zone_unsupported)", scheduleStatusLabel("paused", "cron_zone_unsupported"))
}

// TestPrintScheduleDetail_StatusReason: the detail view prints the system
// pause reason, and prints no Reason line when there is none.
func TestPrintScheduleDetail_StatusReason(t *testing.T) {
	var sched hubclient.Schedule
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"s1","name":"nightly","cronExpr":"0 3 * * *","eventType":"message","status":"paused","statusReason":"creator_deleted"}`,
	), &sched))
	assert.Equal(t, "creator_deleted", sched.StatusReason)

	out := captureStdout(t, func() { printScheduleDetail(&sched, nil) })
	assert.Contains(t, out, "  Status:     paused\n")
	assert.Contains(t, out, "  Reason:     creator_deleted\n")

	sched.StatusReason = ""
	out = captureStdout(t, func() { printScheduleDetail(&sched, nil) })
	assert.NotContains(t, out, "Reason:")
}

// TestBuildCreateRecurringRequest_TimeZone: --time-zone is passed through to
// the request unchanged (the hub validates it), and is omitted when unset.
func TestBuildCreateRecurringRequest_TimeZone(t *testing.T) {
	origName, origCron, origZone := scheduleName, scheduleCron, scheduleTimeZone
	origType, origAgent, origMessage := scheduleType, scheduleAgent, scheduleMessage
	defer func() {
		scheduleName, scheduleCron, scheduleTimeZone = origName, origCron, origZone
		scheduleType, scheduleAgent, scheduleMessage = origType, origAgent, origMessage
	}()
	scheduleName, scheduleCron = "digest", "0 7 * * *"
	scheduleType, scheduleAgent, scheduleMessage = "message", "lead", "digest"

	scheduleTimeZone = "America/Los_Angeles"
	req := buildCreateRecurringRequest()
	assert.Equal(t, "America/Los_Angeles", req.TimeZone)
	assert.Equal(t, "0 7 * * *", req.CronExpr)
	body, err := json.Marshal(req)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"timeZone":"America/Los_Angeles"`)

	scheduleTimeZone = ""
	body, err = json.Marshal(buildCreateRecurringRequest())
	require.NoError(t, err)
	assert.NotContains(t, string(body), "timeZone", "an unset zone is omitted (UTC)")

	flag := scheduleCreateRecurringCmd.Flags().Lookup("time-zone")
	require.NotNil(t, flag, "create-recurring has --time-zone")
	assert.Equal(t, "", flag.DefValue)
}

// TestScheduleZoneLabels: the detail view always names the zone, and the
// list's cron column names it only when it is not UTC.
func TestScheduleZoneLabels(t *testing.T) {
	assert.Equal(t, "UTC", scheduleZoneLabel(""))
	assert.Equal(t, "Europe/London", scheduleZoneLabel("Europe/London"))
	assert.Equal(t, "0 9 * * *", scheduleCronLabel("0 9 * * *", ""))
	assert.Equal(t, "0 9 * * * (Europe/London)", scheduleCronLabel("0 9 * * *", "Europe/London"))

	var sched hubclient.Schedule
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"s1","name":"nightly","cronExpr":"0 3 * * *","timeZone":"Asia/Tokyo","eventType":"message","status":"active"}`,
	), &sched))
	out := captureStdout(t, func() { printScheduleDetail(&sched, nil) })
	assert.Contains(t, out, "  Zone:       Asia/Tokyo\n")
	sched.TimeZone = ""
	out = captureStdout(t, func() { printScheduleDetail(&sched, nil) })
	assert.Contains(t, out, "  Zone:       UTC\n")
}

// TestScheduleCreateRequests_Wake: --wake on create and create-recurring
// sets wake on the request (ptone/scion#7734); unset, the field is omitted.
func TestScheduleCreateRequests_Wake(t *testing.T) {
	origType, origAgent, origMessage, origIn := scheduleType, scheduleAgent, scheduleMessage, scheduleIn
	origName, origCron, origWake := scheduleName, scheduleCron, scheduleWake
	defer func() {
		scheduleType, scheduleAgent, scheduleMessage, scheduleIn = origType, origAgent, origMessage, origIn
		scheduleName, scheduleCron, scheduleWake = origName, origCron, origWake
	}()
	scheduleType, scheduleAgent, scheduleMessage, scheduleIn = "message", "lead", "recheck", "5m"
	scheduleName, scheduleCron = "poke", "*/5 * * * *"

	for _, cmdName := range []string{"create", "create-recurring"} {
		c := scheduleCreateCmd
		if cmdName == "create-recurring" {
			c = scheduleCreateRecurringCmd
		}
		flag := c.Flags().Lookup("wake")
		require.NotNil(t, flag, "%s has --wake", cmdName)
		assert.Equal(t, "false", flag.DefValue)
	}

	scheduleWake = true
	assert.True(t, buildCreateEventRequest().Wake)
	assert.True(t, buildCreateRecurringRequest().Wake)
	body, err := json.Marshal(buildCreateEventRequest())
	require.NoError(t, err)
	assert.Contains(t, string(body), `"wake":true`)

	scheduleWake = false
	body, err = json.Marshal(buildCreateEventRequest())
	require.NoError(t, err)
	assert.NotContains(t, string(body), "wake")
	body, err = json.Marshal(buildCreateRecurringRequest())
	require.NoError(t, err)
	assert.NotContains(t, string(body), "wake")
}

// TestPrintEventDetail_WakeAndInterrupt: scion schedule get prints Wake and
// Interrupt lines for message events (including false when omitted from payload)
// and omits them for non-message event types (ptone/scion#7791 d).
func TestPrintEventDetail_WakeAndInterrupt(t *testing.T) {
	t.Run("message event with wake and interrupt true", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-1",
			EventType: "message",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"worker","message":"recheck","wake":true,"interrupt":true}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "  Agent:      worker\n")
		assert.Contains(t, out, "  Message:    \"recheck\"\n")
		assert.Contains(t, out, "  Wake:       true\n")
		assert.Contains(t, out, "  Interrupt:  true\n")
	})

	t.Run("message event defaults omitted flags to false", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-2",
			EventType: "message",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"worker","message":"recheck"}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "  Wake:       false\n")
		assert.Contains(t, out, "  Interrupt:  false\n")
	})

	t.Run("dispatch_agent event omits wake and interrupt", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-3",
			EventType: "dispatch_agent",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"worker","template":"default","task":"build"}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.NotContains(t, out, "Wake:")
		assert.NotContains(t, out, "Interrupt:")
	})
}

// TestPrintScheduleDetail_WakeAndInterrupt: scion schedule get prints Wake and
// Interrupt lines for recurring message schedules and omits them for
// dispatch_agent schedules (ptone/scion#7791 d).
func TestPrintScheduleDetail_WakeAndInterrupt(t *testing.T) {
	t.Run("message schedule with wake true and interrupt false", func(t *testing.T) {
		sched := &hubclient.Schedule{
			ID:        "sched-1",
			Name:      "morning-check",
			CronExpr:  "0 8 * * *",
			EventType: "message",
			Status:    "active",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"watcher","message":"check builds","wake":true}`,
		}
		out := captureStdout(t, func() { printScheduleDetail(sched, nil) })
		assert.Contains(t, out, "  Agent:      watcher\n")
		assert.Contains(t, out, "  Message:    \"check builds\"\n")
		assert.Contains(t, out, "  Wake:       true\n")
		assert.Contains(t, out, "  Interrupt:  false\n")
	})

	t.Run("message schedule with interrupt true and wake omitted", func(t *testing.T) {
		sched := &hubclient.Schedule{
			ID:        "sched-2",
			Name:      "urgent-ping",
			CronExpr:  "*/15 * * * *",
			EventType: "message",
			Status:    "active",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"watcher","message":"urgent","interrupt":true}`,
		}
		out := captureStdout(t, func() { printScheduleDetail(sched, nil) })
		assert.Contains(t, out, "  Wake:       false\n")
		assert.Contains(t, out, "  Interrupt:  true\n")
	})

	t.Run("dispatch_agent schedule omits wake and interrupt", func(t *testing.T) {
		sched := &hubclient.Schedule{
			ID:        "sched-3",
			Name:      "nightly-worker",
			CronExpr:  "0 2 * * *",
			EventType: "dispatch_agent",
			Status:    "active",
			ProjectID: "proj-1",
			Payload:   `{"agentName":"worker","template":"default","task":"nightly"}`,
		}
		out := captureStdout(t, func() { printScheduleDetail(sched, nil) })
		assert.Contains(t, out, "  Template:   default\n")
		assert.NotContains(t, out, "Wake:")
		assert.NotContains(t, out, "Interrupt:")
	})
}

func newScheduleTestHubContext(t *testing.T, handler http.HandlerFunc, cred hubsync.CredentialKind) *HubContext {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return &HubContext{
		Client:         client,
		Endpoint:       srv.URL,
		ProjectID:      "proj-1",
		CredentialKind: cred,
	}
}

func TestScheduleList_CallerScopeNotice(t *testing.T) {
	origFormat, origListType, origStatus, origType := outputFormat, scheduleListType, scheduleStatus, scheduleType
	t.Cleanup(func() {
		outputFormat, scheduleListType, scheduleStatus, scheduleType = origFormat, origListType, origStatus, origType
	})
	scheduleListType, scheduleStatus, scheduleType = "", "", ""

	sampleSched := hubclient.Schedule{
		ID:        "8b4f6ec0-7d2a-45be-9199-265afce2148c",
		Name:      "my-retro",
		CronExpr:  "0 7 * * *",
		EventType: "message",
		Status:    "active",
	}

	t.Run("agent caller non-empty text and json", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Events:     []hubclient.ScheduledEvent{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Schedules:  []hubclient.Schedule{sampleSched},
					TotalCount: 1,
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindHubToken) // bearer token works via server Scope="caller" too

		outputFormat = ""
		out := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Contains(t, out, "held by this agent")
		assert.Contains(t, out, "other project schedules are hidden")
		assert.Contains(t, out, "RECURRING SCHEDULES")
		assert.Contains(t, out, "my-retro")

		outputFormat = "json"
		jsonOut := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		var parsed map[string]any
		require.NoError(t, json.Unmarshal([]byte(jsonOut), &parsed))
		assert.Equal(t, hubclient.ScheduleListScopeCaller, parsed["scope"])
	})

	t.Run("agent caller empty list fallback via CredentialKindAgentToken", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules:  []hubclient.Schedule{},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		outputFormat = ""
		out := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Contains(t, out, "No scheduled events or recurring schedules held by this agent")
		assert.Contains(t, out, "other project schedules are hidden")
	})

	t.Run("user caller has no agent scope notice", func(t *testing.T) {
		var scheds []hubclient.Schedule
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules:  scheds,
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		outputFormat = ""
		emptyOut := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Equal(t, "No scheduled events or recurring schedules found.\n", emptyOut)

		scheds = []hubclient.Schedule{sampleSched}
		nonEmptyOut := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.NotContains(t, nonEmptyOut, "held by this agent")
		assert.Contains(t, nonEmptyOut, "RECURRING SCHEDULES")

		outputFormat = "json"
		jsonOut := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.NotContains(t, jsonOut, `"scope"`)
	})
}

func TestScheduleGet_FullUUIDSurfaces403InsteadOf404(t *testing.T) {
	origFormat := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = origFormat })

	const fullUUID = "8b4f6ec0-7d2a-45be-9199-265afce2148c"
	const forbiddenMsg = "Schedule or scheduled event is not visible to this agent (agent callers can only access schedules and events they hold)"

	t.Run("event 404 + schedule 403 surfaces schedule 403", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/scheduled-events/" + fullUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Scheduled event not found"}}`))
			case "/api/v1/projects/proj-1/schedules/" + fullUUID:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"` + forbiddenMsg + `"}}`))
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleGetViaHub(context.Background(), hubCtx, "proj-1", fullUUID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not visible to this agent")
		assert.NotContains(t, err.Error(), "not found")
	})

	t.Run("event 403 + schedule 404 surfaces event 403", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/scheduled-events/" + fullUUID:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"` + forbiddenMsg + `"}}`))
			case "/api/v1/projects/proj-1/schedules/" + fullUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Schedule not found"}}`))
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleGetViaHub(context.Background(), hubCtx, "proj-1", fullUUID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not visible to this agent")
		assert.NotContains(t, err.Error(), "not found")
	})

	t.Run("both 404 from older hub adds agent caller-scope hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Resource not found"}}`))
		}, hubsync.CredentialKindAgentToken)

		err := scheduleGetViaHub(context.Background(), hubCtx, "proj-1", fullUUID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hidden from agent lists")
	})
}

func TestResolveScheduleID_CallerScopeHintAndNonUUID36Chars(t *testing.T) {
	// 36-char schedule name that is NOT a valid UUID.
	const nonUUID36 = "process-improvement-lead-retro-night"
	require.Len(t, nonUUID36, 36)

	var listHits int
	agentHubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		listHits++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/scheduled-events":
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Scope:      hubclient.ScheduleListScopeCaller,
				Events:     []hubclient.ScheduledEvent{},
				ServerTime: time.Now().UTC(),
			})
		case "/api/v1/projects/proj-1/schedules":
			_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
				Scope:      hubclient.ScheduleListScopeCaller,
				Schedules:  []hubclient.Schedule{},
				ServerTime: time.Now().UTC(),
			})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindAgentToken)

	_, _, err := resolveScheduleID(context.Background(), agentHubCtx, "proj-1", nonUUID36, "")
	require.Error(t, err)
	assert.Greater(t, listHits, 0, "36-char non-UUID must go through prefix lookup rather than bypassing as UUID")
	assert.Contains(t, err.Error(), "held by this agent")
	assert.Contains(t, err.Error(), "not visible")
	assert.Contains(t, err.Error(), "ID or ID prefix")

	for _, targetType := range []string{"schedule", "event"} {
		_, _, err := resolveScheduleID(context.Background(), agentHubCtx, "proj-1", "8b4f6ec0", targetType)
		require.Error(t, err, targetType)
		assert.Contains(t, err.Error(), "held by this agent")
	}

	userHubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}, "schedules": []any{}, "serverTime": time.Now().UTC()})
	}, hubsync.CredentialKindOAuth)

	_, _, err = resolveScheduleID(context.Background(), userHubCtx, "proj-1", "8b4f6ec0", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no schedule or event found with ID prefix "8b4f6ec0"`)
	assert.NotContains(t, err.Error(), "held by this agent")
}

func TestWrapScheduleHubError(t *testing.T) {
	agentCtx := &HubContext{CredentialKind: hubsync.CredentialKindAgentToken}
	userCtx := &HubContext{CredentialKind: hubsync.CredentialKindOAuth}

	// Older Hub generic 409 gets hint for agent, not for user, and newer Hub hint is not duplicated.
	conflictOld := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"conflict","message":"Resource already exists"}}`))
	}, hubsync.CredentialKindAgentToken)
	_, rawConflict := conflictOld.Client.Schedules("proj-1").Create(context.Background(), &hubclient.CreateScheduleRequest{Name: "x"})
	require.Error(t, rawConflict)

	wrappedAgent := wrapScheduleHubError(agentCtx, rawConflict)
	assert.Contains(t, wrappedAgent.Error(), "scion schedule list")
	assert.Contains(t, wrappedAgent.Error(), "not visible to this agent")

	wrappedUser := wrapScheduleHubError(userCtx, rawConflict)
	assert.NotContains(t, wrappedUser.Error(), "not visible to this agent")

	// Specific scope/policy 403 (not bare "Insufficient permissions") is preserved without mislabeling.
	scope403 := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"missing required scope agent:create"}}`))
	}, hubsync.CredentialKindAgentToken)
	_, rawScope403 := scope403.Client.Schedules("proj-1").Resume(context.Background(), "8b4f6ec0-7d2a-45be-9199-265afce2148c")
	require.Error(t, rawScope403)
	assert.NotContains(t, wrapScheduleHubError(agentCtx, rawScope403).Error(), "agent callers can only access")
}

func saveScheduleFlags(t *testing.T) {
	t.Helper()
	origType := scheduleType
	origStatus := scheduleStatus
	origIn := scheduleIn
	origAt := scheduleAt
	origAgent := scheduleAgent
	origMessage := scheduleMessage
	origInterrupt := scheduleInterrupt
	origWake := scheduleWake
	origTimeout := scheduleTimeout
	origName := scheduleName
	origCron := scheduleCron
	origTimeZone := scheduleTimeZone
	origListType := scheduleListType
	origListAgent := scheduleListAgent
	origListLimit := scheduleListLimit
	origListAll := scheduleListAll
	origFormat := outputFormat
	t.Cleanup(func() {
		scheduleType = origType
		scheduleStatus = origStatus
		scheduleIn = origIn
		scheduleAt = origAt
		scheduleAgent = origAgent
		scheduleMessage = origMessage
		scheduleInterrupt = origInterrupt
		scheduleWake = origWake
		scheduleTimeout = origTimeout
		scheduleName = origName
		scheduleCron = origCron
		scheduleTimeZone = origTimeZone
		scheduleListType = origListType
		scheduleListAgent = origListAgent
		scheduleListLimit = origListLimit
		scheduleListAll = origListAll
		outputFormat = origFormat
	})
}

// resetScheduleFlagSet rebuilds c's FlagSet via c.ResetFlags() + register so
// pflag's sticky argsLenAtDash is reset to -1 between parses.
func resetScheduleFlagSet(t *testing.T, c *cobra.Command, register func(*cobra.Command)) {
	t.Helper()
	c.ResetFlags()
	register(c)
}

func TestScheduleCreateExecValidation_CobraParsing(t *testing.T) {
	saveScheduleFlags(t)
	t.Cleanup(func() {
		resetScheduleFlagSet(t, scheduleCreateCmd, registerScheduleCreateFlags)
		resetScheduleFlagSet(t, scheduleCreateRecurringCmd, registerScheduleCreateRecurringFlags)
	})

	parseAndValidateCreate := func(t *testing.T, cliArgs []string) ([]string, error) {
		t.Helper()
		resetScheduleFlagSet(t, scheduleCreateCmd, registerScheduleCreateFlags)
		if err := scheduleCreateCmd.ParseFlags(cliArgs); err != nil {
			return nil, err
		}
		posArgs := scheduleCreateCmd.Flags().Args()
		if err := scheduleCreateArgs(scheduleCreateCmd, posArgs); err != nil {
			return nil, err
		}
		return extractExecCommandArgs(scheduleCreateCmd, posArgs)
	}

	t.Run("exec preserves child flags after dash", func(t *testing.T) {
		argv, err := parseAndValidateCreate(t, []string{
			"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "55m",
			"--", "sh", "-c", "echo hi", "--unknown-to-scion",
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"sh", "-c", "echo hi", "--unknown-to-scion"}, argv)
		secs, err := parseExecTimeoutSeconds(scheduleTimeout)
		require.NoError(t, err)
		assert.Equal(t, 3300, secs)
	})

	t.Run("exec default timeout omitted as 0", func(t *testing.T) {
		argv, err := parseAndValidateCreate(t, []string{
			"--type", "exec", "--agent", "worker", "--in", "10m", "--", "/bin/true",
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"/bin/true"}, argv)
		secs, err := parseExecTimeoutSeconds(scheduleTimeout)
		require.NoError(t, err)
		assert.Equal(t, 0, secs)
	})

	invalidCases := []struct {
		name    string
		cliArgs []string
		wantErr string
	}{
		{
			name:    "exec missing dash and command",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m"},
			wantErr: "'--'",
		},
		{
			name:    "exec positional arg without dash",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "/bin/true"},
			wantErr: "'--'",
		},
		{
			name:    "exec positional arg before dash",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "stray", "--", "/bin/true"},
			wantErr: "before '--'",
		},
		{
			name:    "exec empty after dash",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--"},
			wantErr: "after '--'",
		},
		{
			name:    "exec empty argv0",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--", ""},
			wantErr: "argv[0]",
		},
		{
			name:    "exec missing agent",
			cliArgs: []string{"--type", "exec", "--in", "5m", "--", "/bin/true"},
			wantErr: "--agent is required",
		},
		{
			name:    "exec rejects --message",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--message", "hi", "--", "/bin/true"},
			wantErr: "--message",
		},
		{
			name:    "exec rejects --interrupt",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--interrupt", "--", "/bin/true"},
			wantErr: "--interrupt",
		},
		{
			name:    "exec timeout invalid syntax",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "60", "--", "/bin/true"},
			wantErr: "--timeout",
		},
		{
			name:    "exec timeout zero",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "0s", "--", "/bin/true"},
			wantErr: "--timeout",
		},
		{
			name:    "exec timeout negative",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "-5s", "--", "/bin/true"},
			wantErr: "--timeout",
		},
		{
			name:    "exec timeout sub-second",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "1500ms", "--", "/bin/true"},
			wantErr: "whole seconds",
		},
		{
			name:    "exec timeout exceeds 3600s",
			cliArgs: []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--timeout", "61m", "--", "/bin/true"},
			wantErr: "3600s",
		},
		{
			name:    "message rejects --timeout",
			cliArgs: []string{"--type", "message", "--agent", "worker", "--in", "5m", "--message", "hi", "--timeout", "60s"},
			wantErr: "--timeout",
		},
		{
			name:    "message rejects dash argv",
			cliArgs: []string{"--type", "message", "--agent", "worker", "--in", "5m", "--message", "hi", "--", "/bin/true"},
			wantErr: "'--'",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseAndValidateCreate(t, tc.cliArgs)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	t.Run("exec rejects agentcontrol bounds and NUL byte", func(t *testing.T) {
		many := make([]string, agentcontrol.MaxExecArgc+1)
		for i := range many {
			many[i] = "x"
		}
		_, err := parseAndValidateCreate(t, append([]string{"--type", "exec", "--agent", "worker", "--in", "5m", "--"}, many...))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "64")

		_, err = parseAndValidateCreate(t, []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--", "/bin/echo", "bad\x00arg"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "NUL")

		oversizedArg := strings.Repeat("a", agentcontrol.MaxExecArgBytes+1)
		_, err = parseAndValidateCreate(t, []string{"--type", "exec", "--agent", "worker", "--in", "5m", "--", "/bin/echo", oversizedArg})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "4096")

		chunk := strings.Repeat("b", agentcontrol.MaxExecArgBytes)
		_, err = parseAndValidateCreate(t, []string{
			"--type", "exec", "--agent", "worker", "--in", "5m", "--",
			"/bin/echo", chunk, chunk, chunk, chunk,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "16384")
	})
}

func TestScheduleCreateAndRecurringExec_ViaHub(t *testing.T) {
	saveScheduleFlags(t)

	var gotOneShot map[string]any
	var gotRecurring map[string]any
	fireAt := time.Date(2026, 11, 15, 23, 0, 0, 0, time.UTC)

	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotOneShot))
			_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{
				ID:        "evt-exec-1",
				ProjectID: "proj-1",
				EventType: "exec",
				FireAt:    fireAt,
				Status:    "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/schedules":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotRecurring))
			_ = json.NewEncoder(w).Encode(hubclient.Schedule{
				ID:        "sch-exec-1",
				ProjectID: "proj-1",
				Name:      "hourly-probe",
				CronExpr:  "0 * * * *",
				TimeZone:  "America/New_York",
				EventType: "exec",
				Status:    "active",
				NextRunAt: &fireAt,
			})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	resetScheduleFlagSet(t, scheduleCreateCmd, registerScheduleCreateFlags)
	t.Cleanup(func() { resetScheduleFlagSet(t, scheduleCreateCmd, registerScheduleCreateFlags) })
	require.NoError(t, scheduleCreateCmd.ParseFlags([]string{
		"--type", "exec", "--agent", "worker", "--in", "15m", "--timeout", "2m",
		"--", "/usr/local/bin/probe", "--verbose",
	}))
	posArgs := scheduleCreateCmd.Flags().Args()
	require.NoError(t, scheduleCreateArgs(scheduleCreateCmd, posArgs))
	outputFormat = ""
	out := captureStdout(t, func() {
		require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", scheduleCreateCmd, posArgs))
	})
	assert.Contains(t, out, "Scheduled event created: evt-exec-1")
	assert.Contains(t, out, "  Type:    exec")
	assert.Equal(t, "exec", gotOneShot["eventType"])
	assert.Equal(t, "worker", gotOneShot["agentName"])
	assert.Equal(t, "15m", gotOneShot["fireIn"])
	assert.Equal(t, []any{"/usr/local/bin/probe", "--verbose"}, gotOneShot["command"])
	assert.Equal(t, float64(120), gotOneShot["timeoutSeconds"])
	assert.NotContains(t, gotOneShot, "message")
	assert.NotContains(t, gotOneShot, "wake")
	assert.NotContains(t, gotOneShot, "interrupt")

	resetScheduleFlagSet(t, scheduleCreateRecurringCmd, registerScheduleCreateRecurringFlags)
	t.Cleanup(func() { resetScheduleFlagSet(t, scheduleCreateRecurringCmd, registerScheduleCreateRecurringFlags) })
	require.NoError(t, scheduleCreateRecurringCmd.ParseFlags([]string{
		"--type", "exec", "--name", "hourly-probe", "--cron", "0 * * * *",
		"--time-zone", "America/New_York", "--agent", "worker",
		"--", "/usr/local/bin/probe",
	}))
	recArgs := scheduleCreateRecurringCmd.Flags().Args()
	require.NoError(t, validateScheduleCreateRecurring(scheduleCreateRecurringCmd, recArgs))
	out = captureStdout(t, func() {
		require.NoError(t, scheduleCreateRecurringViaHub(context.Background(), hubCtx, "proj-1", scheduleCreateRecurringCmd, recArgs))
	})
	assert.Contains(t, out, "Recurring schedule created: sch-exec-1")
	assert.Equal(t, "exec", gotRecurring["eventType"])
	assert.Equal(t, "hourly-probe", gotRecurring["name"])
	assert.Equal(t, "0 * * * *", gotRecurring["cronExpr"])
	assert.Equal(t, "America/New_York", gotRecurring["timeZone"])
	assert.Equal(t, "worker", gotRecurring["agentName"])
	assert.Equal(t, []any{"/usr/local/bin/probe"}, gotRecurring["command"])
	assert.NotContains(t, gotRecurring, "timeoutSeconds", "unset --timeout is omitted so Hub applies 60s default")
	assert.NotContains(t, gotRecurring, "wake")

	// Exec one-shot and recurring with --wake set wake: true on the wire.
	gotOneShot = nil
	resetScheduleFlagSet(t, scheduleCreateCmd, registerScheduleCreateFlags)
	require.NoError(t, scheduleCreateCmd.ParseFlags([]string{
		"--type", "exec", "--agent", "worker", "--in", "15m", "--wake",
		"--", "/usr/local/bin/probe",
	}))
	posArgs = scheduleCreateCmd.Flags().Args()
	require.NoError(t, scheduleCreateArgs(scheduleCreateCmd, posArgs))
	require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", scheduleCreateCmd, posArgs))
	assert.Equal(t, true, gotOneShot["wake"])

	gotRecurring = nil
	resetScheduleFlagSet(t, scheduleCreateRecurringCmd, registerScheduleCreateRecurringFlags)
	require.NoError(t, scheduleCreateRecurringCmd.ParseFlags([]string{
		"--type", "exec", "--name", "hourly-probe", "--cron", "0 * * * *",
		"--agent", "worker", "--wake",
		"--", "/usr/local/bin/probe",
	}))
	recArgs = scheduleCreateRecurringCmd.Flags().Args()
	require.NoError(t, validateScheduleCreateRecurring(scheduleCreateRecurringCmd, recArgs))
	require.NoError(t, scheduleCreateRecurringViaHub(context.Background(), hubCtx, "proj-1", scheduleCreateRecurringCmd, recArgs))
	assert.Equal(t, true, gotRecurring["wake"])
}

func TestPrintDetail_ExecPayloadAndRedaction(t *testing.T) {
	t.Run("revealed exec event payload", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-exec-rev",
			EventType: "exec",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentId":"a-1","agentName":"worker","command":["/bin/sh","-c","echo hello world"],"timeoutSeconds":0}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "  Agent:      worker\n")
		assert.Contains(t, out, `  Command:    ["/bin/sh", "-c", "echo hello world"]`+"\n")
		assert.Contains(t, out, "  Timeout:    60s\n")
		assert.Contains(t, out, "  Wake:       false\n")
		assert.NotContains(t, out, "Interrupt:")
	})

	t.Run("revealed exec event payload with wake true", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-exec-wake",
			EventType: "exec",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentId":"a-1","agentName":"worker","command":["/bin/true"],"timeoutSeconds":30,"wake":true}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "  Wake:       true\n")
		assert.NotContains(t, out, "Interrupt:")
	})

	t.Run("redacted exec schedule payload", func(t *testing.T) {
		sched := &hubclient.Schedule{
			ID:        "sch-exec-red",
			Name:      "secret-job",
			CronExpr:  "*/10 * * * *",
			EventType: "exec",
			Status:    "active",
			ProjectID: "proj-1",
			Payload:   `{"agentId":"a-1","agentName":"worker","timeoutSeconds":300,"commandRedacted":true,"argc":3,"commandSha256":"deadbeefcafebabe"}`,
		}
		out := captureStdout(t, func() { printScheduleDetail(sched, nil) })
		assert.Contains(t, out, "  Agent:      worker\n")
		assert.Contains(t, out, "  Command:    <redacted, 3 args, sha256:deadbeefcafebabe>\n")
		assert.Contains(t, out, "  Timeout:    300s\n")
		assert.Contains(t, out, "  Wake:       false\n")
		assert.NotContains(t, out, "Interrupt:")
	})

	t.Run("redacted exec schedule payload with wake true", func(t *testing.T) {
		sched := &hubclient.Schedule{
			ID:        "sch-exec-red-wake",
			Name:      "secret-wake-job",
			CronExpr:  "*/10 * * * *",
			EventType: "exec",
			Status:    "active",
			ProjectID: "proj-1",
			Payload:   `{"agentId":"a-1","agentName":"worker","timeoutSeconds":300,"wake":true,"commandRedacted":true,"argc":3,"commandSha256":"deadbeefcafebabe"}`,
		}
		out := captureStdout(t, func() { printScheduleDetail(sched, nil) })
		assert.Contains(t, out, "  Wake:       true\n")
		assert.NotContains(t, out, "Interrupt:")
	})

	t.Run("corrupt payload bare redacted fallback and agentId fallback", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-corrupt",
			EventType: "exec",
			Status:    "failed",
			ProjectID: "proj-1",
			Payload:   `{"commandRedacted":true}`,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "  Command:    <redacted>\n")
		assert.NotContains(t, out, "Timeout:")
		assert.NotContains(t, out, "Agent:")

		evtIDOnly := &hubclient.ScheduledEvent{
			ID:        "evt-id-only",
			EventType: "exec",
			Status:    "pending",
			ProjectID: "proj-1",
			Payload:   `{"agentId":"agent-uuid-1","command":["/bin/true"],"timeoutSeconds":45}`,
		}
		out = captureStdout(t, func() { printEventDetail(evtIDOnly) })
		assert.Contains(t, out, "  Agent:      agent-uuid-1\n")
		assert.Contains(t, out, "  Timeout:    45s\n")
	})
}

func TestScheduleGetAndHistory_ExecSummary(t *testing.T) {
	saveScheduleFlags(t)
	now := time.Date(2026, 11, 15, 12, 10, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return now }))

	const evtUUID = "11111111-2222-4333-8444-555555555555"
	const schedUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	exitZero := 0
	exitTwo := 2
	durZero := int64(145)
	durTwo := int64(820)
	durTimeout := int64(60000)
	bytesZero := int64(0)
	bytesSome := int64(2048)
	fired1 := now.Add(-2 * time.Minute)
	fired2 := now.Add(-12 * time.Minute)
	fired3 := now.Add(-22 * time.Minute)
	fired4 := now.Add(-32 * time.Minute)

	historyEvents := []hubclient.ScheduledEvent{
		{
			ID:        "h1111111-0000-4000-8000-000000000001",
			EventType: "exec",
			Status:    "failed",
			FiredAt:   &fired1,
			Error:     "exit status 2",
			ExecSummary: &hubclient.ExecSummary{
				Outcome:     "nonzero",
				ExitCode:    &exitTwo,
				DurationMS:  &durTwo,
				OutputBytes: &bytesSome,
				StartedAt:   fired1,
			},
		},
		{
			ID:        "h2222222-0000-4000-8000-000000000002",
			EventType: "exec",
			Status:    "fired",
			FiredAt:   &fired2,
			ExecSummary: &hubclient.ExecSummary{
				Outcome:     "ok",
				ExitCode:    &exitZero,
				DurationMS:  &durZero,
				OutputBytes: &bytesZero,
				StartedAt:   fired2,
			},
		},
		{
			ID:        "h3333333-0000-4000-8000-000000000003",
			EventType: "exec",
			Status:    "failed",
			FiredAt:   &fired3,
			Error:     "timed out after 60s",
			ExecSummary: &hubclient.ExecSummary{
				Outcome:     "timeout",
				DurationMS:  &durTimeout,
				OutputBytes: &bytesSome,
				StartedAt:   fired3,
			},
		},
		{
			ID:        "h4444444-0000-4000-8000-000000000004",
			EventType: "exec",
			Status:    "skipped",
			FiredAt:   &fired4,
			Error:     "target not running",
		},
	}

	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/scheduled-events/" + evtUUID:
			_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{
				ID:          evtUUID,
				ProjectID:   "proj-1",
				EventType:   "exec",
				Status:      "fired",
				FireAt:      fired2,
				FiredAt:     &fired2,
				Payload:     `{"agentId":"a-1","agentName":"worker","timeoutSeconds":60,"commandRedacted":true,"argc":2,"commandSha256":"abcd1234"}`,
				ExecSummary: historyEvents[1].ExecSummary,
			})
		case "/api/v1/projects/proj-1/scheduled-events/" + schedUUID:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"not found"}}`))
		case "/api/v1/projects/proj-1/schedules/" + schedUUID:
			_ = json.NewEncoder(w).Encode(hubclient.Schedule{
				ID:            schedUUID,
				ProjectID:     "proj-1",
				Name:          "periodic-check",
				CronExpr:      "*/10 * * * *",
				EventType:     "exec",
				Status:        "active",
				LastRunAt:     &fired1,
				LastRunStatus: "failed",
				LastRunError:  "exit status 2",
				RunCount:      4,
				ErrorCount:    2,
				Payload:       `{"agentId":"a-1","agentName":"worker","command":["/usr/bin/check"],"timeoutSeconds":60}`,
			})
		case "/api/v1/projects/proj-1/schedules/" + schedUUID + "/history":
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events:     historyEvents,
				TotalCount: len(historyEvents),
				ServerTime: now,
			})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	// 1. schedule get <event-id> text & json
	outputFormat = ""
	evtOut := captureStdout(t, func() {
		require.NoError(t, scheduleGetViaHub(context.Background(), hubCtx, "proj-1", evtUUID))
	})
	assert.Contains(t, evtOut, "  Command:    <redacted, 2 args, sha256:abcd1234>\n")
	assert.Contains(t, evtOut, "  Outcome:    ok\n")
	assert.Contains(t, evtOut, "  Exit Code:  0\n")
	assert.Contains(t, evtOut, "  Duration:   145ms\n")
	assert.Contains(t, evtOut, "  Output:     0 B\n")

	outputFormat = "json"
	evtJSON := captureStdout(t, func() {
		require.NoError(t, scheduleGetViaHub(context.Background(), hubCtx, "proj-1", evtUUID))
	})
	assert.Contains(t, evtJSON, `"execSummary"`)
	assert.Contains(t, evtJSON, `"exitCode": 0`)

	// 2. schedule get <schedule-id> shows target, argv, timeout, last outcome and exit code
	outputFormat = ""
	schedOut := captureStdout(t, func() {
		require.NoError(t, scheduleGetViaHub(context.Background(), hubCtx, "proj-1", schedUUID))
	})
	assert.Contains(t, schedOut, "  Agent:      worker\n")
	assert.Contains(t, schedOut, `  Command:    ["/usr/bin/check"]`+"\n")
	assert.Contains(t, schedOut, "  Timeout:    60s\n")
	assert.Contains(t, schedOut, "  Last Outcome: nonzero\n")
	assert.Contains(t, schedOut, "  Last Exit Code: 2\n")

	// 3. schedule history <schedule-id> text & json
	outputFormat = ""
	histOut := captureStdout(t, func() {
		require.NoError(t, scheduleHistoryViaHub(context.Background(), hubCtx, "proj-1", schedUUID))
	})
	assert.Contains(t, histOut, "OUTCOME")
	assert.Contains(t, histOut, "EXIT")
	assert.Contains(t, histOut, "DURATION")
	assert.Contains(t, histOut, "OUTPUT")
	assert.Contains(t, histOut, "h1111111")
	assert.Contains(t, histOut, "nonzero")
	assert.Contains(t, histOut, "820ms")
	assert.Contains(t, histOut, "2048 B")
	assert.Contains(t, histOut, "h2222222")
	assert.Contains(t, histOut, "ok")
	assert.Contains(t, histOut, "145ms")
	assert.Contains(t, histOut, "0 B")
	assert.Contains(t, histOut, "timeout")
	assert.Contains(t, histOut, "target not running")

	outputFormat = "json"
	histJSON := captureStdout(t, func() {
		require.NoError(t, scheduleHistoryViaHub(context.Background(), hubCtx, "proj-1", schedUUID))
	})
	assert.Contains(t, histJSON, `"execSummary"`)

	// 4. Non-exec schedule history keeps its existing 4-column layout
	msgHistOut := captureStdout(t, func() {
		printScheduleHistory([]hubclient.ScheduledEvent{
			{
				ID:        "m1111111-0000-4000-8000-000000000001",
				EventType: "message",
				Status:    "fired",
				FiredAt:   &fired1,
			},
		})
	})
	assert.Contains(t, msgHistOut, "ID")
	assert.Contains(t, msgHistOut, "STATUS")
	assert.NotContains(t, msgHistOut, "OUTCOME")
}

func TestScheduleDelete_OneShotEventCancelHint(t *testing.T) {
	saveScheduleFlags(t)
	outputFormat = ""

	const (
		evtUUID    = "e1111111-2222-4333-8444-555555555555"
		evtUUID2   = "e1111111-9999-4333-8444-555555555555"
		evtPrefix  = "e1111111"
		schedUUID  = "a1111111-2222-4333-8444-555555555555"
		schedUUID2 = "e1111111-aaaa-4333-8444-555555555555"
		missUUID   = "00000000-0000-4000-8000-000000000000"
	)
	wantHint := fmt.Sprintf("%s is a one-shot scheduled event, not a recurring schedule; use 'scion schedule cancel %s' to cancel it", evtUUID, evtUUID)

	t.Run("full UUID one-shot event with user token hints cancel", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+evtUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Schedule not found"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+evtUUID:
				_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{ID: evtUUID, EventType: "message", Status: "pending"})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtUUID)
		require.Error(t, err)
		assert.Equal(t, wantHint, err.Error())
	})

	t.Run("full UUID one-shot event with agent token on older hub omits agent hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+evtUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Schedule not found"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+evtUUID:
				_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{ID: evtUUID, EventType: "message", Status: "pending"})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtUUID)
		require.Error(t, err)
		assert.Equal(t, wantHint, err.Error())
		assert.NotContains(t, err.Error(), "another principal")
		assert.NotContains(t, err.Error(), "hidden from agent lists")
	})

	t.Run("full UUID one-shot event with agent token on newer hub omits agent hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+evtUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Schedule not found (per-ID schedule endpoints take a schedule ID, not a name; schedules held by another agent or user are hidden from agent lists and return 403 by ID)"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+evtUUID:
				_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{ID: evtUUID, EventType: "message", Status: "pending"})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtUUID)
		require.Error(t, err)
		assert.Equal(t, wantHint, err.Error())
		assert.NotContains(t, err.Error(), "another agent or user")
		assert.NotContains(t, err.Error(), "hidden from agent lists")
	})

	t.Run("prefix matching one-shot event with user token hints cancel", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules:  []hubclient.Schedule{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{{ID: evtUUID, EventType: "message", Status: "pending"}},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix)
		require.Error(t, err)
		assert.Equal(t, wantHint, err.Error())
	})

	t.Run("prefix matching one-shot event with agent token omits agent hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Schedules:  []hubclient.Schedule{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Events:     []hubclient.ScheduledEvent{{ID: evtUUID, EventType: "message", Status: "pending"}},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix)
		require.Error(t, err)
		assert.Equal(t, wantHint, err.Error())
		assert.NotContains(t, err.Error(), "held by this agent")
		assert.NotContains(t, err.Error(), "another principal")
	})

	t.Run("ambiguous prefix matching multiple one-shot events with agent token hints cancel", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Schedules:  []hubclient.Schedule{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Scope: hubclient.ScheduleListScopeCaller,
					Events: []hubclient.ScheduledEvent{
						{ID: evtUUID, EventType: "message", Status: "pending"},
						{ID: evtUUID2, EventType: "message", Status: "pending"},
					},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix)
		require.Error(t, err)
		assert.ErrorIs(t, err, errSchedulePrefixAmbiguous)
		assert.Contains(t, err.Error(), "ambiguous ID prefix")
		assert.Contains(t, err.Error(), "scion schedule cancel <id>")
		assert.NotContains(t, err.Error(), "held by this agent")
		assert.NotContains(t, err.Error(), "another principal")
	})

	t.Run("schedule list failure does not fall back to querying scheduled-events", func(t *testing.T) {
		var eventHits int
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"database unavailable"}}`))
			case "/api/v1/projects/proj-1/scheduled-events":
				eventHits++
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{{ID: evtUUID, EventType: "message", Status: "pending"}},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix)
		require.Error(t, err)
		assert.NotErrorIs(t, err, errSchedulePrefixNotFound)
		assert.Contains(t, err.Error(), "failed to list schedules")
		assert.Equal(t, 0, eventHits)
	})

	t.Run("ambiguous schedule prefix does not fall back to querying scheduled-events", func(t *testing.T) {
		var eventHits int
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules: []hubclient.Schedule{
						{ID: schedUUID2, Name: "nightly-a"},
						{ID: "e1111111-bbbb-4333-8444-555555555555", Name: "nightly-b"},
					},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/scheduled-events":
				eventHits++
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{{ID: evtUUID, EventType: "message", Status: "pending"}},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix)
		require.Error(t, err)
		assert.ErrorIs(t, err, errSchedulePrefixAmbiguous)
		assert.NotContains(t, err.Error(), "scion schedule cancel")
		assert.Equal(t, 0, eventHits)
	})

	t.Run("missing full UUID with agent token keeps agent caller-scope hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Resource not found"}}`))
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", missUUID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hidden from agent lists")
		assert.NotContains(t, err.Error(), "scion schedule cancel")
	})

	t.Run("full UUID one-shot event held by another principal surfaces 403", func(t *testing.T) {
		const forbiddenMsg = "Schedule or scheduled event is not visible to this agent (agent callers can only access schedules and events they hold)"
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+evtUUID:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"Schedule not found"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+evtUUID:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"` + forbiddenMsg + `"}}`))
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtUUID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not visible to this agent")
		assert.NotContains(t, err.Error(), "not found")
	})

	t.Run("missing prefix with agent token keeps agent caller-scope hint", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Schedules:  []hubclient.Schedule{},
					ServerTime: time.Now().UTC(),
				})
			case "/api/v1/projects/proj-1/scheduled-events":
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Scope:      hubclient.ScheduleListScopeCaller,
					Events:     []hubclient.ScheduledEvent{},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		err := scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", "deadbeef")
		require.Error(t, err)
		assert.ErrorIs(t, err, errSchedulePrefixNotFound)
		assert.Contains(t, err.Error(), "held by this agent")
		assert.NotContains(t, err.Error(), "scion schedule cancel")
	})

	t.Run("full UUID recurring schedule deletes without querying scheduled-events", func(t *testing.T) {
		var eventHits int
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+schedUUID:
				w.WriteHeader(http.StatusNoContent)
			case strings.Contains(r.URL.Path, "scheduled-events"):
				eventHits++
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		out := captureStdout(t, func() {
			require.NoError(t, scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", schedUUID))
		})
		assert.Contains(t, out, fmt.Sprintf("Schedule %s deleted.", schedUUID))
		assert.Equal(t, 0, eventHits)
	})

	t.Run("prefix matching recurring schedule deletes even when an event shares prefix", func(t *testing.T) {
		var eventHits int
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules:  []hubclient.Schedule{{ID: schedUUID2, Name: "nightly"}},
					ServerTime: time.Now().UTC(),
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/schedules/"+schedUUID2:
				w.WriteHeader(http.StatusNoContent)
			case strings.Contains(r.URL.Path, "scheduled-events"):
				eventHits++
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     []hubclient.ScheduledEvent{{ID: evtUUID, EventType: "message", Status: "pending"}},
					ServerTime: time.Now().UTC(),
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		out := captureStdout(t, func() {
			require.NoError(t, scheduleDeleteViaHub(context.Background(), hubCtx, "proj-1", evtPrefix))
		})
		assert.Contains(t, out, fmt.Sprintf("Schedule %s deleted.", schedUUID2))
		assert.Equal(t, 0, eventHits)
	})
}

func TestScheduleList_OneShotTargetAndSanitizedExcerpt(t *testing.T) {
	saveScheduleFlags(t)
	scheduleListType = "events"
	scheduleStatus = ""
	scheduleType = ""
	scheduleListAgent = ""
	scheduleListLimit = 50
	scheduleListAll = false
	outputFormat = ""

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return now }))

	longMsg := "Check CI status for PR 11508 and follow up with reviewer if tests are still pending"
	controlMsg := "\x1b[31mLine1\x1b[0m\nLine2\r\t\x07\u009b2KLine3"
	longPayload, err := json.Marshal(map[string]string{
		"agentName": "lead-agent",
		"message":   longMsg,
	})
	require.NoError(t, err)
	ctrlPayload, err := json.Marshal(map[string]string{
		"agentName": "ctrl\x1b[32m-agent\n",
		"message":   controlMsg,
	})
	require.NoError(t, err)

	events := []hubclient.ScheduledEvent{
		{
			ID:        "11111111-aaaa-4bbb-8ccc-000000000001",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(30 * time.Minute),
			CreatedAt: now.Add(-5 * time.Minute),
			Payload:   string(longPayload),
		},
		{
			ID:        "22222222-aaaa-4bbb-8ccc-000000000002",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(1 * time.Hour),
			CreatedAt: now.Add(-2 * time.Minute),
			Payload:   string(ctrlPayload),
		},
		{
			ID:        "33333333-aaaa-4bbb-8ccc-000000000003",
			EventType: "exec",
			Status:    "pending",
			FireAt:    now.Add(2 * time.Hour),
			CreatedAt: now.Add(-1 * time.Minute),
			Payload:   `{"agentName":"worker-1","command":["/usr/local/bin/check-queue","--verbose"]}`,
		},
		{
			ID:        "44444444-aaaa-4bbb-8ccc-000000000004",
			EventType: "exec",
			Status:    "pending",
			FireAt:    now.Add(3 * time.Hour),
			CreatedAt: now.Add(-1 * time.Minute),
			Payload:   `{"agentId":"agent-uuid-4","commandRedacted":true,"argc":2}`,
		},
		{
			ID:        "55555555-aaaa-4bbb-8ccc-000000000005",
			EventType: "message",
			Status:    "fired",
			FireAt:    now.Add(-10 * time.Minute),
			CreatedAt: now.Add(-20 * time.Minute),
			Payload:   ``,
		},
	}

	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects/proj-1/scheduled-events" {
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events:     events,
				TotalCount: len(events),
				ServerTime: now,
			})
			return
		}
		http.NotFound(w, r)
	}, hubsync.CredentialKindOAuth)

	out := captureStdout(t, func() {
		require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
	})

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// Expect heading + header + 5 event rows (no stray newlines from controlMsg).
	require.Len(t, lines, 7, "sanitized excerpts must keep each event on a single table row:\n%s", out)

	assert.Contains(t, lines[1], "TARGET")
	assert.Contains(t, lines[1], "MESSAGE")

	// Row 1: target + truncated long message.
	assert.Contains(t, lines[2], "11111111")
	assert.Contains(t, lines[2], "lead-agent")
	wantTrunc := truncateRunes(longMsg, scheduleListExcerptMaxRunes, true)
	assert.Contains(t, lines[2], wantTrunc)
	assert.NotContains(t, lines[2], "still pending")

	// Row 2: ANSI and control characters stripped, newlines/tabs collapsed to spaces.
	assert.Contains(t, lines[3], "22222222")
	assert.Contains(t, lines[3], "ctrl-agent")
	assert.Contains(t, lines[3], "Line1 Line2 2KLine3")
	assert.NotContains(t, out, "\x1b")
	assert.NotContains(t, out, "\x07")
	assert.NotContains(t, out, "\u009b")
	assert.NotContains(t, out, "\r")

	// Row 3: exec command excerpt.
	assert.Contains(t, lines[4], "33333333")
	assert.Contains(t, lines[4], "worker-1")
	assert.Contains(t, lines[4], "/usr/local/bin/check-queue --verbose")

	// Row 4: redacted exec shows <redacted> and falls back to agentId.
	assert.Contains(t, lines[5], "44444444")
	assert.Contains(t, lines[5], "agent-uuid-4")
	assert.Contains(t, lines[5], "<redacted>")

	// Row 5: empty name and payload show "-" placeholders.
	assert.Contains(t, lines[6], "55555555")
	fields := strings.Fields(lines[6])
	assert.Equal(t, "-", fields[1])
	assert.Equal(t, "-", fields[3])
	assert.Equal(t, "-", fields[len(fields)-1])
}

func TestScheduleList_AgentFilter(t *testing.T) {
	saveScheduleFlags(t)
	scheduleListType = "all"
	scheduleStatus = ""
	scheduleType = ""
	scheduleListLimit = 50
	scheduleListAll = false

	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	t.Cleanup(clitime.SetNow(func() time.Time { return now }))

	page1Events := []hubclient.ScheduledEvent{
		{
			ID:        "aaaa1111-0000-4000-8000-000000000001",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(10 * time.Minute),
			CreatedAt: now.Add(-1 * time.Minute),
			Payload:   `{"agentName":"other-agent","message":"ignore me"}`,
		},
		{
			ID:        "bbbb2222-0000-4000-8000-000000000002",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(20 * time.Minute),
			CreatedAt: now.Add(-1 * time.Minute),
			Payload:   `{"agentName":"target-agent","message":"first match"}`,
		},
	}
	page2Events := []hubclient.ScheduledEvent{
		{
			ID:        "cccc3333-0000-4000-8000-000000000003",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(30 * time.Minute),
			CreatedAt: now.Add(-1 * time.Minute),
			Payload:   `{"agentName":"target-agent","message":"second match on page 2"}`,
		},
	}
	schedules := []hubclient.Schedule{
		{
			ID:        "dddd4444-0000-4000-8000-000000000004",
			Name:      "other-cron",
			CronExpr:  "0 * * * *",
			EventType: "message",
			Status:    "active",
			Payload:   `{"agentName":"other-agent","message":"cron other"}`,
		},
		{
			ID:        "eeee5555-0000-4000-8000-000000000005",
			Name:      "target-cron",
			CronExpr:  "0 * * * *",
			EventType: "message",
			Status:    "active",
			Payload:   `{"agentName":"target-agent","message":"cron target"}`,
		},
	}

	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/proj-1/scheduled-events":
			if r.URL.Query().Get("cursor") == "" {
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events:     page1Events,
					NextCursor: "page-2",
					TotalCount: 3,
					ServerTime: now,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events:     page2Events,
				TotalCount: 3,
				ServerTime: now,
			})
		case "/api/v1/projects/proj-1/schedules":
			_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
				Schedules:  schedules,
				TotalCount: len(schedules),
				ServerTime: now,
			})
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	flag := scheduleListCmd.Flags().Lookup("agent")
	require.NotNil(t, flag, "schedule list must register --agent flag")

	t.Run("text output filters both events across pages and recurring schedules", func(t *testing.T) {
		scheduleListAgent = "target-agent"
		scheduleListLimit = 50
		outputFormat = ""

		out := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Contains(t, out, "bbbb2222")
		assert.Contains(t, out, "first match")
		assert.Contains(t, out, "cccc3333")
		assert.Contains(t, out, "second match on page 2")
		assert.Contains(t, out, "target-cron")
		assert.NotContains(t, out, "aaaa1111")
		assert.NotContains(t, out, "other-agent")
		assert.NotContains(t, out, "other-cron")
	})

	t.Run("json output filters events and respects limit", func(t *testing.T) {
		scheduleListAgent = "target-agent"
		scheduleListLimit = 1
		outputFormat = "json"

		jsonOut := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		var parsed struct {
			Events struct {
				Events     []hubclient.ScheduledEvent `json:"events"`
				TotalCount int                        `json:"totalCount"`
				Truncated  bool                       `json:"truncated"`
			} `json:"events"`
			Schedules struct {
				Schedules  []hubclient.Schedule `json:"schedules"`
				TotalCount int                  `json:"totalCount"`
				Truncated  bool                 `json:"truncated"`
			} `json:"schedules"`
		}
		require.NoError(t, json.Unmarshal([]byte(jsonOut), &parsed))
		require.Len(t, parsed.Events.Events, 1)
		assert.Equal(t, "bbbb2222-0000-4000-8000-000000000002", parsed.Events.Events[0].ID)
		assert.Equal(t, 2, parsed.Events.TotalCount)
		assert.True(t, parsed.Events.Truncated)
		require.Len(t, parsed.Schedules.Schedules, 1)
		assert.Equal(t, "target-cron", parsed.Schedules.Schedules[0].Name)
		assert.False(t, parsed.Schedules.Truncated)
	})
}

func TestScheduleCreate_DefaultAgentAndCancelHint(t *testing.T) {
	saveScheduleFlags(t)

	fireAt := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	const createdEventID = "9f8e7d6c-5b4a-4321-89ab-cdef01234567"

	var lastReq map[string]any
	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events" {
			lastReq = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastReq))
			_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{
				ID:        createdEventID,
				ProjectID: "proj-1",
				EventType: fmt.Sprint(lastReq["eventType"]),
				FireAt:    fireAt,
				Status:    "pending",
			})
			return
		}
		http.NotFound(w, r)
	}, hubsync.CredentialKindAgentToken)

	t.Run("inside agent defaults --agent to SCION_AGENT_NAME and prints cancel hint", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "self-agent")
		scheduleType = "message"
		scheduleIn = "2h"
		scheduleAt = ""
		scheduleAgent = ""
		scheduleMessage = "check CI"
		outputFormat = ""

		require.NoError(t, scheduleCreateArgs(nil, nil))
		out := captureStdout(t, func() {
			require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", nil, nil))
		})
		assert.Equal(t, "self-agent", lastReq["agentName"])
		assert.Contains(t, out, "Scheduled event created: "+createdEventID)
		assert.Contains(t, out, "cancel with: scion schedule cancel "+createdEventID)
	})

	t.Run("inside agent explicit --agent overrides SCION_AGENT_NAME", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "self-agent")
		scheduleType = "message"
		scheduleIn = "30m"
		scheduleAt = ""
		scheduleAgent = "peer-agent"
		scheduleMessage = "ping peer"
		outputFormat = ""

		require.NoError(t, scheduleCreateArgs(nil, nil))
		out := captureStdout(t, func() {
			require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", nil, nil))
		})
		assert.Equal(t, "peer-agent", lastReq["agentName"])
		assert.Contains(t, out, "cancel with: scion schedule cancel "+createdEventID)
	})

	t.Run("outside agent --agent remains required", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "")
		scheduleType = "message"
		scheduleIn = "30m"
		scheduleAt = ""
		scheduleAgent = ""
		scheduleMessage = "check CI"

		err := scheduleCreateArgs(nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--agent is required")
	})

	t.Run("inside agent create-recurring still requires explicit --agent", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "self-agent")
		scheduleType = "message"
		scheduleName = "daily"
		scheduleCron = "0 9 * * *"
		scheduleAgent = ""
		scheduleMessage = "standup"

		err := validateScheduleCreateRecurring(nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--agent is required")
	})

	t.Run("json output does not include text cancel hint", func(t *testing.T) {
		t.Setenv("SCION_AGENT_NAME", "self-agent")
		scheduleType = "message"
		scheduleIn = "15m"
		scheduleAt = ""
		scheduleAgent = ""
		scheduleMessage = "json check"
		outputFormat = "json"

		jsonOut := captureStdout(t, func() {
			require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", nil, nil))
		})
		var evt hubclient.ScheduledEvent
		require.NoError(t, json.Unmarshal([]byte(jsonOut), &evt))
		assert.Equal(t, createdEventID, evt.ID)
		assert.NotContains(t, jsonOut, "cancel with:")
	})
}

func TestScheduleCreateOneShot_OptionalName(t *testing.T) {
	saveScheduleFlags(t)
	require.NotNil(t, scheduleCreateCmd.Flags().Lookup("name"), "schedule create must accept --name")

	scheduleType = "message"
	scheduleIn = "15m"
	scheduleAt = ""
	scheduleAgent = "lead"
	scheduleMessage = "Recheck CI"
	scheduleName = "  CI check for PR 42  "
	outputFormat = ""

	req := buildCreateEventRequest()
	assert.Equal(t, "CI check for PR 42", req.Name)

	var gotReq hubclient.CreateScheduledEventRequest
	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v1/projects/proj-1/scheduled-events", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(hubclient.ScheduledEvent{
			ID:        "11111111-2222-3333-4444-555555555555",
			ProjectID: "proj-1",
			Name:      gotReq.Name,
			EventType: gotReq.EventType,
			FireAt:    time.Now().Add(15 * time.Minute).UTC(),
			Status:    "pending",
		})
	}, hubsync.CredentialKindOAuth)

	out := captureStdout(t, func() {
		require.NoError(t, scheduleCreateViaHub(context.Background(), hubCtx, "proj-1", nil, nil))
	})
	assert.Equal(t, "CI check for PR 42", gotReq.Name)
	assert.Contains(t, out, "Name:    CI check for PR 42")

	// Exec one-shot event also carries Name.
	scheduleType = "exec"
	scheduleName = "exec-check"
	scheduleMessage = ""
	execReq, err := buildCreateEventRequestForCmd(nil, []string{"/bin/true"})
	require.NoError(t, err)
	assert.Equal(t, "exec-check", execReq.Name)
}

func TestScheduleListAndGet_OneShotNameDisplay(t *testing.T) {
	saveScheduleFlags(t)
	outputFormat, scheduleListType, scheduleStatus, scheduleType, scheduleListAgent, scheduleListLimit, scheduleListAll =
		"", "events", "", "", "", 50, false

	now := time.Now().UTC()
	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
			Events: []hubclient.ScheduledEvent{
				{
					ID:        "11111111-1111-1111-1111-111111111111",
					ProjectID: "proj-1",
					Name:      "CI\tcheck\nPR 42",
					EventType: "message",
					Status:    "pending",
					FireAt:    now.Add(10 * time.Minute),
					CreatedAt: now,
				},
				{
					ID:        "22222222-2222-2222-2222-222222222222",
					ProjectID: "proj-1",
					Name:      "",
					EventType: "message",
					Status:    "pending",
					FireAt:    now.Add(20 * time.Minute),
					CreatedAt: now,
				},
			},
			TotalCount: 2,
			ServerTime: now,
		})
	}, hubsync.CredentialKindOAuth)

	out := captureStdout(t, func() {
		require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
	})
	assert.Contains(t, out, "ID")
	assert.Contains(t, out, "NAME")
	assert.Contains(t, out, "CI check PR 42")
	assert.Contains(t, out, "22222222")

	detailOut := captureStdout(t, func() {
		printEventDetail(&hubclient.ScheduledEvent{
			ID:        "11111111-1111-1111-1111-111111111111",
			ProjectID: "proj-1",
			Name:      "ci-check",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(10 * time.Minute),
			CreatedAt: now,
		})
	})
	assert.Contains(t, detailOut, "Name:       ci-check")

	unnamedOut := captureStdout(t, func() {
		printEventDetail(&hubclient.ScheduledEvent{
			ID:        "22222222-2222-2222-2222-222222222222",
			ProjectID: "proj-1",
			EventType: "message",
			Status:    "pending",
			FireAt:    now.Add(10 * time.Minute),
			CreatedAt: now,
		})
	})
	assert.NotContains(t, unnamedOut, "Name:")
}

func TestScheduleCancel_ByIDPrefixAndName(t *testing.T) {
	saveScheduleFlags(t)
	outputFormat = ""

	const (
		id1 = "11111111-aaaa-4bbb-8ccc-111111111111"
		id2 = "22222222-aaaa-4bbb-8ccc-222222222222"
		id3 = "33333333-aaaa-4bbb-8ccc-333333333333"
	)
	now := time.Now().UTC()

	t.Run("unique name cancels across pagination and ignores fired duplicate", func(t *testing.T) {
		var cancelledID string
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events":
				if r.URL.Query().Get("cursor") == "" {
					_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
						Scope: hubclient.ScheduleListScopeCaller,
						Events: []hubclient.ScheduledEvent{
							{ID: id1, Name: "ci-check", EventType: "message", Status: "fired", FireAt: now.Add(-5 * time.Minute)},
						},
						NextCursor: "page-2",
						TotalCount: 2,
						ServerTime: now,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Scope: hubclient.ScheduleListScopeCaller,
					Events: []hubclient.ScheduledEvent{
						{ID: id2, Name: "ci-check", EventType: "message", Status: "pending", FireAt: now.Add(10 * time.Minute)},
					},
					TotalCount: 2,
					ServerTime: now,
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+id2:
				cancelledID = id2
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindAgentToken)

		out := captureStdout(t, func() {
			require.NoError(t, scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", "ci-check"))
		})
		assert.Equal(t, id2, cancelledID)
		assert.Contains(t, out, fmt.Sprintf("Scheduled event %s cancelled.", id2))
	})

	t.Run("ambiguous pending name errors and lists candidates", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events: []hubclient.ScheduledEvent{
					{ID: id1, Name: "ci-check", EventType: "message", Status: "pending", FireAt: now.Add(5 * time.Minute)},
					{ID: id2, Name: "ci-check", EventType: "message", Status: "pending", FireAt: now.Add(15 * time.Minute)},
					{ID: id3, Name: "other", EventType: "message", Status: "pending", FireAt: now.Add(20 * time.Minute)},
				},
				TotalCount: 3,
				ServerTime: now,
			})
		}, hubsync.CredentialKindOAuth)

		err := scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", "ci-check")
		require.Error(t, err)
		assert.ErrorIs(t, err, errSchedulePrefixAmbiguous)
		assert.Contains(t, err.Error(), `ambiguous event name "ci-check"`)
		assert.Contains(t, err.Error(), id1)
		assert.Contains(t, err.Error(), id2)
		assert.NotContains(t, err.Error(), id3)
	})

	t.Run("non-pending named event returns clear status error", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events: []hubclient.ScheduledEvent{
					{ID: id1, Name: "done-check", EventType: "message", Status: "fired", FireAt: now.Add(-5 * time.Minute)},
				},
				TotalCount: 1,
				ServerTime: now,
			})
		}, hubsync.CredentialKindOAuth)

		err := scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", "done-check")
		require.Error(t, err)
		assert.Contains(t, err.Error(), id1)
		assert.Contains(t, err.Error(), `"fired"`)
	})

	t.Run("full UUID bypasses list and cancels directly", func(t *testing.T) {
		var listHits int
		var cancelledID string
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet:
				listHits++
				http.NotFound(w, r)
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+id1:
				cancelledID = id1
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		_ = captureStdout(t, func() {
			require.NoError(t, scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", id1))
		})
		assert.Equal(t, 0, listHits)
		assert.Equal(t, id1, cancelledID)
	})

	t.Run("unknown name surfaces caller-scope hint for agent", func(t *testing.T) {
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Scope:      hubclient.ScheduleListScopeCaller,
				Events:     []hubclient.ScheduledEvent{},
				ServerTime: now,
			})
		}, hubsync.CredentialKindAgentToken)

		err := scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", "missing-name")
		require.Error(t, err)
		assert.ErrorIs(t, err, errSchedulePrefixNotFound)
		assert.Contains(t, err.Error(), "held by this agent")
	})
}

func TestScheduleList_RecurringLastRunAndErrorsAndWaitingStatus(t *testing.T) {
	origFormat := outputFormat
	origStatus := scheduleStatus
	origType := scheduleType
	origListType := scheduleListType
	origListAgent := scheduleListAgent
	origListLimit := scheduleListLimit
	origListAll := scheduleListAll
	defer func() {
		outputFormat = origFormat
		scheduleStatus = origStatus
		scheduleType = origType
		scheduleListType = origListType
		scheduleListAgent = origListAgent
		scheduleListLimit = origListLimit
		scheduleListAll = origListAll
	}()

	now := time.Now().UTC()
	fiveMinAgo := now.Add(-5 * time.Minute)
	tenMinAgo := now.Add(-10 * time.Minute)
	nextRun := now.Add(30 * time.Minute)

	t.Run("recurring table shows LAST RUN and ERRORS columns", func(t *testing.T) {
		outputFormat = ""
		scheduleStatus = ""
		scheduleType = ""
		scheduleListType = "recurring"
		scheduleListAgent = ""
		scheduleListLimit = 50
		scheduleListAll = false

		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects/proj-1/schedules":
				_ = json.NewEncoder(w).Encode(hubclient.ListSchedulesResponse{
					Schedules: []hubclient.Schedule{
						{
							ID:            "11111111-1111-1111-1111-111111111111",
							ProjectID:     "proj-1",
							Name:          "nightly-wake",
							CronExpr:      "0 2 * * *",
							EventType:     "message",
							Status:        "active",
							NextRunAt:     &nextRun,
							LastRunAt:     &fiveMinAgo,
							LastRunStatus: "error",
							RunCount:      4,
							ErrorCount:    3,
							CreatedAt:     now.Add(-24 * time.Hour),
						},
						{
							ID:            "22222222-2222-2222-2222-222222222222",
							ProjectID:     "proj-1",
							Name:          "healthy-check",
							CronExpr:      "*/15 * * * *",
							EventType:     "message",
							Status:        "active",
							NextRunAt:     &nextRun,
							LastRunAt:     &tenMinAgo,
							LastRunStatus: "success",
							RunCount:      10,
							ErrorCount:    0,
							CreatedAt:     now.Add(-24 * time.Hour),
						},
						{
							ID:        "33333333-3333-3333-3333-333333333333",
							ProjectID: "proj-1",
							Name:      "fresh-sched",
							CronExpr:  "0 9 * * *",
							EventType: "message",
							Status:    "active",
							NextRunAt: &nextRun,
							CreatedAt: now.Add(-1 * time.Hour),
						},
					},
					TotalCount: 3,
					ServerTime: now,
				})
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		out := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Contains(t, out, "LAST RUN")
		assert.Contains(t, out, "ERRORS")
		assert.Contains(t, out, "5m ago (error)")
		assert.Contains(t, out, "10m ago (success)")
		assert.Regexp(t, `nightly-wake.*5m ago \(error\)\s+3\s+active`, out)
		assert.Regexp(t, `healthy-check.*10m ago \(success\)\s+0\s+active`, out)
		assert.Regexp(t, `fresh-sched.*-\s+0\s+active`, out)
	})

	t.Run("--status waiting passes query param and renders waiting events", func(t *testing.T) {
		outputFormat = ""
		scheduleStatus = "waiting"
		scheduleType = ""
		scheduleListType = "events"
		scheduleListAgent = ""
		scheduleListLimit = 50
		scheduleListAll = false

		var gotStatus string
		hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/projects/proj-1/scheduled-events" {
				gotStatus = r.URL.Query().Get("status")
				_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
					Events: []hubclient.ScheduledEvent{
						{
							ID:            "aaaaaaaa-1111-2222-3333-444444444444",
							ProjectID:     "proj-1",
							Name:          "deferred-wake",
							EventType:     "message",
							FireAt:        fiveMinAgo,
							Payload:       `{"agentName":"worker-1","message":"wake up","wake":true}`,
							Status:        "waiting",
							CreatedAt:     tenMinAgo,
							RetryCount:    2,
							FailureReason: "broker_capacity",
						},
					},
					TotalCount: 1,
					ServerTime: now,
				})
				return
			}
			http.NotFound(w, r)
		}, hubsync.CredentialKindOAuth)

		out := captureStdout(t, func() {
			require.NoError(t, scheduleListViaHub(context.Background(), hubCtx, "proj-1"))
		})
		assert.Equal(t, "waiting", gotStatus)
		assert.Contains(t, out, "deferred-wake")
		assert.Contains(t, out, "waiting")

		statusFlag := scheduleListCmd.Flags().Lookup("status")
		require.NotNil(t, statusFlag)
		assert.Contains(t, statusFlag.Usage, "waiting")
	})
}

func TestSchedulePrintEventDetail_RetryAndReasonFields(t *testing.T) {
	now := time.Now().UTC()
	nextRetry := now.Add(2 * time.Minute)
	deadline := now.Add(25 * time.Minute)

	t.Run("waiting event prints retries, next retry, retry until, and reason", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:              "evt-wait-1",
			ProjectID:       "proj-1",
			EventType:       "message",
			FireAt:          now.Add(-5 * time.Minute),
			Payload:         `{"agentName":"worker-1","message":"ping","wake":true}`,
			Status:          "waiting",
			CreatedAt:       now.Add(-10 * time.Minute),
			RetryCount:      3,
			NextRetryAt:     &nextRetry,
			RetryDeadlineAt: &deadline,
			FailureReason:   "broker_capacity",
			Error:           "failed to wake agent worker-1: quota_exceeded: broker at capacity",
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "Status:     waiting")
		assert.Contains(t, out, "Retries:     3")
		assert.Contains(t, out, "Next Retry:")
		assert.Contains(t, out, "Retry Until:")
		assert.Contains(t, out, "Reason:      broker_capacity")
	})

	t.Run("failed event prints retries, retry until, and reason without next retry", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:              "evt-fail-1",
			ProjectID:       "proj-1",
			EventType:       "message",
			FireAt:          now.Add(-35 * time.Minute),
			Payload:         `{"agentName":"worker-1","message":"ping","wake":true}`,
			Status:          "failed",
			CreatedAt:       now.Add(-40 * time.Minute),
			RetryCount:      6,
			NextRetryAt:     &nextRetry,
			RetryDeadlineAt: &deadline,
			FailureReason:   "broker_capacity",
			Error:           "scheduled wake failed after 6 retries over 30m",
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.Contains(t, out, "Retries:     6")
		assert.NotContains(t, out, "Next Retry:")
		assert.Contains(t, out, "Retry Until:")
		assert.Contains(t, out, "Reason:      broker_capacity")
	})

	t.Run("normal pending event omits retry and reason lines", func(t *testing.T) {
		evt := &hubclient.ScheduledEvent{
			ID:        "evt-pend-1",
			ProjectID: "proj-1",
			EventType: "message",
			FireAt:    now.Add(10 * time.Minute),
			Payload:   `{"agentName":"worker-1","message":"ping"}`,
			Status:    "pending",
			CreatedAt: now,
		}
		out := captureStdout(t, func() { printEventDetail(evt) })
		assert.NotContains(t, out, "Retries:")
		assert.NotContains(t, out, "Next Retry:")
		assert.NotContains(t, out, "Retry Until:")
		assert.NotContains(t, out, "Reason:")
	})
}

func TestSchedulePrintHistory_WaitingRetriesAndFailureReason(t *testing.T) {
	now := time.Now().UTC()
	firedAt := now.Add(-2 * time.Minute)

	out := captureStdout(t, func() {
		printScheduleHistory([]hubclient.ScheduledEvent{
			{
				ID:            "11111111-aaaa-bbbb-cccc-111111111111",
				EventType:     "message",
				Status:        "waiting",
				RetryCount:    2,
				FailureReason: "broker_capacity",
				Error:         "broker at capacity",
			},
			{
				ID:            "22222222-aaaa-bbbb-cccc-222222222222",
				EventType:     "message",
				Status:        "failed",
				FiredAt:       &firedAt,
				RetryCount:    6,
				FailureReason: "broker_capacity",
				Error:         "exhausted 30m retry window",
			},
			{
				ID:            "33333333-aaaa-bbbb-cccc-333333333333",
				EventType:     "message",
				Status:        "expired",
				FiredAt:       &firedAt,
				RetryCount:    1,
				FailureReason: "superseded",
			},
			{
				ID:        "44444444-aaaa-bbbb-cccc-444444444444",
				EventType: "message",
				Status:    "fired",
				FiredAt:   &firedAt,
			},
		})
	})

	assert.Contains(t, out, "waiting (broker_capacity, 2 retries)")
	assert.Contains(t, out, "failed (broker_capacity, 6 retries)")
	assert.Contains(t, out, "expired (superseded, 1 retry)")
	assert.Regexp(t, `44444444\s+fired\s+2m ago`, out)
}

func TestScheduleCancel_WaitingEventByName(t *testing.T) {
	now := time.Now().UTC()
	waitID := "cccccccc-1111-2222-3333-444444444444"
	var cancelledID string

	hubCtx := newScheduleTestHubContext(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.ListScheduledEventsResponse{
				Events: []hubclient.ScheduledEvent{
					{
						ID:        waitID,
						ProjectID: "proj-1",
						Name:      "blocked-wake",
						EventType: "message",
						FireAt:    now.Add(-3 * time.Minute),
						Status:    "waiting",
						CreatedAt: now.Add(-5 * time.Minute),
					},
				},
				TotalCount: 1,
				ServerTime: now,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/scheduled-events/"+waitID:
			cancelledID = waitID
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}, hubsync.CredentialKindOAuth)

	_ = captureStdout(t, func() {
		require.NoError(t, scheduleCancelViaHub(context.Background(), hubCtx, "proj-1", "blocked-wake"))
	})
	assert.Equal(t, waitID, cancelledID)
}
