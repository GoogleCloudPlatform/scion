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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var zonePrefixedExprs = []string{
	"CRON_TZ=Asia/Tokyo 0 9 * * *",
	"TZ=Asia/Tokyo 0 9 * * *",
}

// seedSchedule writes a schedule row straight to the store, bypassing the
// handler's validation, the way a row created before UTC-only cron looks.
func seedSchedule(t *testing.T, s store.Store, projectID, name, cronExpr, status string) store.Schedule {
	t.Helper()
	next := time.Now().UTC().Add(-time.Minute)
	sc := store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: projectID,
		Name:      name,
		CronExpr:  cronExpr,
		EventType: "message",
		Payload:   `{"agentName":"worker","message":"hello"}`,
		Status:    status,
		NextRunAt: &next,
	}
	require.NoError(t, s.CreateSchedule(context.Background(), &sc))
	return sc
}

// zonePrefixWarnings returns the captured "schedule paused" warning records.
func zonePrefixWarnings(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if rec["level"] == "WARN" && strings.HasPrefix(fmt.Sprint(rec["msg"]), "schedule paused: cron zone prefixes are not supported") {
			out = append(out, rec)
		}
	}
	return out
}

// Reclassified W (stays in pkg/hub): exercises layer-C (*Server).executeSchedule.
func TestExecuteSchedule_ZonePrefixBackstop(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx := context.Background()
	logs := authzHelperCaptureLogs(t)

	// A row that reaches the evaluator after the startup pass (for example
	// inserted directly into the DB).
	row := seedSchedule(t, s, projectID, "late-prefixed", zonePrefixedExprs[1], store.ScheduleStatusActive)
	srv.executeSchedule(ctx, row, time.Now().UTC())

	got, err := s.GetSchedule(ctx, row.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)
	assert.Equal(t, 0, got.RunCount, "the row is not run")
	assert.Equal(t, 0, got.ErrorCount, "the row is not errored")
	assert.Empty(t, got.LastRunError)

	events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, events.Items, "no event is materialized")

	warnings := zonePrefixWarnings(t, logs)
	require.Len(t, warnings, 1)
	assert.Equal(t, row.ID, warnings[0]["schedule_id"])

	// Once paused it is no longer due, so the evaluator never sees it again.
	due, err := s.ListDueSchedules(ctx, time.Now().UTC())
	require.NoError(t, err)
	for _, d := range due {
		assert.NotEqual(t, row.ID, d.ID)
	}
}

// TestStartScheduler_PausesBeforeFirstTick checks the startup wiring: the
// pass runs before the scheduler starts, so the evaluator's first tick (tick
// 0, run immediately by Start) already sees the row paused.
//
// Reclassified W (stays in pkg/hub): exercises layer-C startScheduler,
// Scheduler.RegisterRecurring, and evaluateSchedulesHandler.
func TestStartScheduler_PausesBeforeFirstTick(t *testing.T) {
	srv, s, projectID := setupScheduleTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	row := seedSchedule(t, s, projectID, "due-prefixed", zonePrefixedExprs[0], store.ScheduleStatusActive)

	srv.scheduler.MaxJitter = 0
	statusAtFirstTick := make(chan string, 1)
	evaluate := srv.evaluateSchedulesHandler()
	srv.scheduler.RegisterRecurring("schedule-evaluator", 1, func(ctx context.Context) {
		got, err := s.GetSchedule(ctx, row.ID)
		status := "error: "
		if err == nil {
			status = got.Status
		} else {
			status += err.Error()
		}
		select {
		case statusAtFirstTick <- status:
		default:
		}
		evaluate(ctx)
	})

	srv.startScheduler(ctx)
	var status string
	select {
	case status = <-statusAtFirstTick:
	case <-time.After(30 * time.Second):
		t.Fatal("the evaluator did not run")
	}
	srv.scheduler.Stop()

	assert.Equal(t, store.ScheduleStatusPaused, status, "paused before the evaluator's first tick")
	got, err := s.GetSchedule(context.Background(), row.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, got.Status)
	assert.Equal(t, 0, got.RunCount)
	events, err := s.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, events.Items, "no event is materialized")
}

// A recurring dispatch_agent schedule whose name is held by a row left by a
// refused create-failure cleanup (ptone/scion#3701): each fire is recorded
// as an error with the actionable text, and each notifies the owner.
//
// Reclassified W (stays in pkg/hub): exercises layer-C executeSchedule and
// dispatchAgentAction.
func TestExecuteSchedule_ErroredRowBlocksEveryFire(t *testing.T) {
	f := newSchedFire(t, "sched-blocked")
	ctx := context.Background()
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)
	f.srv.scheduler = NewScheduler(f.store, slog.Default())
	f.srv.scheduler.srv = f.srv
	f.srv.RegisterAction(&dispatchAgentAction{srv: f.srv})

	errored := &store.Agent{ID: api.NewUUID(), Slug: "sched-blocked-r", Name: "sched-blocked-r", ProjectID: f.proj.ID}
	require.NoError(t, f.store.CreateAgent(ctx, errored))
	refused := createCleanupRefusedMessage(&DeleteRunMismatchError{RequestedRunID: "run-hub", CurrentRunID: "run-broker"})
	require.NoError(t, f.store.UpdateAgentStatus(ctx, errored.ID, store.AgentStatusUpdate{Phase: "error", Message: refused}))

	revision := withSessionRevision(store.ScheduledEvent{}, f.creator.ID)
	sched := &store.Schedule{
		ID: api.NewUUID(), ProjectID: f.proj.ID, Name: "blocked-nightly", CronExpr: "0 * * * *",
		EventType: "dispatch_agent", Payload: `{"agentName":"sched-blocked-r"}`,
		Status: store.ScheduleStatusActive, CreatedBy: f.creator.ID,
		InitiatorAttribution: revision.InitiatorAttribution,
		AuthorityCeiling:     revision.AuthorityCeiling,
	}
	require.NoError(t, f.store.CreateSchedule(ctx, sched))

	owner, unsub := pub.Subscribe("user." + f.creator.ID + ".notification")
	t.Cleanup(unsub)
	for i := 0; i < 2; i++ {
		sc, err := f.store.GetSchedule(ctx, sched.ID)
		require.NoError(t, err)
		f.srv.executeSchedule(ctx, *sc, time.Now())
	}

	got, err := f.store.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ErrorCount)
	assert.Contains(t, got.LastRunError, `agent "sched-blocked-r" already exists in project in phase error`)
	assert.Contains(t, got.LastRunError, refused)
	assert.Contains(t, got.LastRunError, "delete the agent to resume this schedule")

	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.creator.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 2, "one notification per blocked fire")
	for _, n := range notifs {
		assert.Equal(t, NotificationScheduleBlocked, n.Status)
		assert.Equal(t, errored.ID, n.AgentID)
		assert.Contains(t, n.Message, `Schedule "blocked-nightly" is blocked`)
	}
	assert.Len(t, owner, 2, "each notification published to the owner")

	// The row is untouched: still in phase error, not deleted or retried.
	row, err := f.store.GetAgent(ctx, errored.ID)
	require.NoError(t, err)
	assert.Equal(t, "error", row.Phase)
}

// When the existing errored row is kept because of an inconsistent saved
// placement (create-failure cleanup refused for placement, or a failed delete
// with placement_conflict), neither the schedule error nor the owner
// notification tells the user to delete the agent (ptone/scion#4844).
//
// Reclassified W (stays in pkg/hub): exercises layer-C executeSchedule and
// dispatchAgentAction.
func TestExecuteSchedule_PlacementRefusedRowDoesNotAdviseDelete(t *testing.T) {
	f := newSchedFire(t, "sched-blocked-placement")
	ctx := context.Background()
	pub := NewChannelEventPublisher()
	t.Cleanup(pub.Close)
	f.srv.SetEventPublisher(pub)
	f.srv.scheduler = NewScheduler(f.store, slog.Default())
	f.srv.scheduler.srv = f.srv
	f.srv.RegisterAction(&dispatchAgentAction{srv: f.srv})

	errored := &store.Agent{
		ID: api.NewUUID(), Slug: "sched-placement-r", Name: "sched-placement-r", ProjectID: f.proj.ID,
		RuntimeBrokerID: "broker-a", PinnedRuntimeBrokerID: "broker-a", PinnedRuntimeTargetID: "target-a", PinnedRuntimeTargetType: "docker",
	}
	require.NoError(t, f.store.CreateAgent(ctx, errored))
	errored.RuntimeBrokerID = "broker-b"
	require.NoError(t, f.store.UpdateAgent(ctx, errored))
	refused := createCleanupRefusedPrefix + stalePinRefusal(errored, "it is assigned to Runtime Broker broker-b").Message
	require.NoError(t, f.store.UpdateAgentStatus(ctx, errored.ID, store.AgentStatusUpdate{Phase: "error", Message: refused}))

	revision := withSessionRevision(store.ScheduledEvent{}, f.creator.ID)
	sched := &store.Schedule{
		ID: api.NewUUID(), ProjectID: f.proj.ID, Name: "blocked-placement", CronExpr: "0 * * * *",
		EventType: "dispatch_agent", Payload: `{"agentName":"sched-placement-r"}`,
		Status: store.ScheduleStatusActive, CreatedBy: f.creator.ID,
		InitiatorAttribution: revision.InitiatorAttribution,
		AuthorityCeiling:     revision.AuthorityCeiling,
	}
	require.NoError(t, f.store.CreateSchedule(ctx, sched))

	sc, err := f.store.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	f.srv.executeSchedule(ctx, *sc, time.Now())

	got, err := f.store.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ErrorCount)
	assert.Contains(t, got.LastRunError, `agent "sched-placement-r" already exists in project in phase error`)
	assert.Contains(t, got.LastRunError, "ordinary and force delete cannot remove this agent")
	assert.NotContains(t, got.LastRunError, "delete the agent to resume this schedule")

	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.creator.ID, false)
	require.NoError(t, err)
	require.Len(t, notifs, 1)
	assert.Equal(t, NotificationScheduleBlocked, notifs[0].Status)
	assert.Contains(t, notifs[0].Message, "inconsistent saved placement")
	assert.Contains(t, notifs[0].Message, inconsistentPlacementDocsURL)
	assert.NotContains(t, notifs[0].Message, "Delete the agent to resume this schedule")
}
