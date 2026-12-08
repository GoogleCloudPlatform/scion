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
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/control"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// execRouteFixture is the PTY conduit fixture with exec schedules on, the
// launched agent running and owned by the fixture owner, and fast tracker
// polls.
type execRouteFixture struct {
	*ptyConduitFixture
	capture *execCapture
	opts    control.Options
	ca      *controlAgent
	owner   Identity
}

func newExecRouteFixture(t *testing.T) *execRouteFixture {
	t.Helper()
	return newExecRouteFixtureWith(t, nil)
}

// newExecRouteFixtureWith is newExecRouteFixture with srvMod applied to the
// server before it serves (for example installStoreFault).
func newExecRouteFixtureWith(t *testing.T, srvMod func(*Server)) *execRouteFixture {
	t.Helper()
	setExecTiming(t, &scheduledExecPollInitial, 20*time.Millisecond)
	setExecTiming(t, &scheduledExecPollMax, 50*time.Millisecond)
	f := newPTYConduitFixtureServer(t, srvMod)
	enableExecSchedules(t, f.srv)
	ctx := context.Background()
	a, err := f.store.GetAgent(ctx, f.launched.ID)
	require.NoError(t, err)
	a.Phase = "running"
	require.NoError(t, f.store.UpdateAgent(ctx, a))
	require.NoError(t, f.store.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	got, err := f.store.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, f.launched.RunID, got.RunID)
	f.launched = got
	owner, err := f.store.GetUser(ctx, got.OwnerID)
	require.NoError(t, err)
	// The scheduler is created by StartBackgroundServices, which test
	// servers do not run: attach one to f.srv so it dispatches through the
	// server's native *execAction registration from registerFireActions().
	sched := NewScheduler(f.store, slog.Default())
	sched.srv = f.srv
	f.srv.mu.Lock()
	f.srv.scheduler = sched
	f.srv.mu.Unlock()
	return &execRouteFixture{
		ptyConduitFixture: f,
		capture:           &execCapture{},
		opts:              execControlOptions(t),
		owner:             authUser(owner),
	}
}

// setExecTiming sets a duration test seam for the test.
func setExecTiming(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	scheduledExecSeamMu.Lock()
	prev := *v
	*v = d
	scheduledExecSeamMu.Unlock()
	t.Cleanup(func() {
		scheduledExecSeamMu.Lock()
		*v = prev
		scheduledExecSeamMu.Unlock()
	})
}

// startAgent runs the agent's session with the exec routes registered and
// advertised.
func (f *execRouteFixture) startAgent(t *testing.T) {
	t.Helper()
	f.ca = f.startControlAgentWithOptions(t, f.public.URL, true, f.opts, f.capture.wrap)
}

// event stores a pending one-shot exec event on the launched agent with
// the owner's session revision.
func (f *execRouteFixture) event(t *testing.T, timeout int, argv ...string) store.ScheduledEvent {
	t.Helper()
	p := scheduledExecPayload{AgentID: f.launched.ID, AgentName: f.launched.Slug, Command: argv, TimeoutSeconds: timeout}
	raw, err := p.Encode()
	require.NoError(t, err)
	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: f.launched.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduledEventPending,
		CreatedBy: f.launched.OwnerID,
		FireAt:    time.Now(),
	}, f.launched.OwnerID)
	require.NoError(t, f.store.CreateScheduledEvent(context.Background(), &evt))
	return evt
}

// fire runs the scheduler's one-shot fire of evt (claim, handler, record).
func (f *execRouteFixture) fire(evt store.ScheduledEvent) {
	f.srv.scheduler.fireEvent(context.Background(), evt, false)
}

func (f *execRouteFixture) getEvent(t *testing.T, id string) *store.ScheduledEvent {
	t.Helper()
	evt, err := f.store.GetScheduledEvent(context.Background(), id)
	require.NoError(t, err)
	return evt
}

func (f *execRouteFixture) getRun(t *testing.T, id string) *store.ScheduledExecRun {
	t.Helper()
	run, err := f.store.GetScheduledExecRun(context.Background(), id)
	require.NoError(t, err)
	return run
}

// waitFinished waits for the run of event id to record its outcome.
func (f *execRouteFixture) waitFinished(t *testing.T, id string) *store.ScheduledExecRun {
	t.Helper()
	var run *store.ScheduledExecRun
	require.Eventually(t, func() bool {
		r, err := f.store.GetScheduledExecRun(context.Background(), id)
		if err != nil || r.FinishedAt == nil {
			return false
		}
		run = r
		return true
	}, 20*time.Second, 10*time.Millisecond, "run %s never finished", id)
	return run
}

// waitUntracked waits until no tracker of this replica owns event id.
func (f *execRouteFixture) waitUntracked(t *testing.T, id string) {
	t.Helper()
	require.Eventually(t, func() bool { return !f.srv.execRuns.owns(id) }, 10*time.Second, 10*time.Millisecond)
}

// waitAgentFinished polls exec-status directly until the agent reports the
// run finished.
func (f *execRouteFixture) waitAgentFinished(t *testing.T, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		res, err := f.srv.AgentExecRunStatus(context.Background(), f.launched.ID, f.launched.RunID, id, "")
		return err == nil && res.Finished()
	}, 20*time.Second, 20*time.Millisecond)
}

func intp(v int) *int { return &v }

// owns reports whether a fire or tracker of this replica owns eventID.
func (t *scheduledExecRunTracker) owns(eventID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.owned[eventID]
	return ok
}

func withScheduleSessionRevision(sc store.Schedule, userID string) store.Schedule {
	evt := withSessionRevision(store.ScheduledEvent{ProjectID: sc.ProjectID}, userID)
	sc.InitiatorAttribution = evt.InitiatorAttribution
	sc.AuthorityCeiling = evt.AuthorityCeiling
	return sc
}

func (f *execRouteFixture) createExecSchedule(t *testing.T, name string, nextRunAt time.Time, timeout int, argv ...string) store.Schedule {
	t.Helper()
	p := scheduledExecPayload{
		AgentID:        f.launched.ID,
		AgentName:      f.launched.Slug,
		Command:        argv,
		TimeoutSeconds: timeout,
	}
	raw, err := p.Encode()
	require.NoError(t, err)
	nr := nextRunAt.UTC()
	sc := withScheduleSessionRevision(store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: f.launched.ProjectID,
		Name:      name,
		CronExpr:  "* * * * *",
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduleStatusActive,
		NextRunAt: &nr,
		CreatedBy: f.launched.OwnerID,
	}, f.launched.OwnerID)
	require.NoError(t, f.store.CreateSchedule(context.Background(), &sc))
	return sc
}

func waitScheduleRunCount(t *testing.T, st store.Store, schedID string, wantRuns int) store.Schedule {
	t.Helper()
	var got *store.Schedule
	require.Eventually(t, func() bool {
		var err error
		got, err = st.GetSchedule(context.Background(), schedID)
		return err == nil && got.RunCount >= wantRuns
	}, 10*time.Second, 20*time.Millisecond, "schedule %s did not reach runCount=%d", schedID, wantRuns)
	return *got
}

func latestScheduleEvent(t *testing.T, st store.Store, projectID, schedID string) store.ScheduledEvent {
	t.Helper()
	res, err := st.ListScheduledEvents(context.Background(), store.ScheduledEventFilter{
		ProjectID:  projectID,
		ScheduleID: schedID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, res.Items)
	return res.Items[0]
}

// nextRealScheduleTick returns the current UTC wall-clock time, waiting briefly
// if needed so it is strictly after after (e.g. a schedule's LastRunAt) without
// ever jumping ahead of real wall-clock time.Now().
func nextRealScheduleTick(after *time.Time) time.Time {
	t := time.Now().UTC()
	for after != nil && !t.After(*after) {
		time.Sleep(time.Millisecond)
		t = time.Now().UTC()
	}
	return t
}
