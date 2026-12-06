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

// Restart-window store tests: the run check (UpdateAgentStatus, the
// ReportRunID filter) across a restart. A restart's start leg records the
// new run with SetAgentRunID before it calls the broker (the hub's
// HTTPAgentDispatcher.beginRun makes exactly that store call), so these
// tests model "restart accepted and minted" with the same call.

package entadapter

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartWindowAgent is a running kubernetes agent of run "run-1" whose
// restart has recorded the new run "run-2".
func restartWindowAgent(t *testing.T, ctx context.Context, slug string) (*AgentStore, string) {
	t.Helper()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, slug, defaultHaltRow())
	prior, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	require.Equal(t, "run-1", prior)
	return s, id
}

// restartWindowHeartbeat is a broker heartbeat of run runID that would move
// the row's container status and message if it applied.
func restartWindowHeartbeat(runID, containerStatus, message string) store.AgentStatusUpdate {
	return store.AgentStatusUpdate{Phase: "running", ContainerStatus: containerStatus, Message: message, Heartbeat: true,
		ReportSource: store.StatusReportSourceRuntime, ReportRunID: runID}
}

func TestAgentRestartWindow_OldRunDroppedAfterSetRunID(t *testing.T) {
	ctx := context.Background()
	s, id := restartWindowAgent(t, ctx, "rw-old")
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	// newHaltAgent writes last-seen an hour in the past, so the advance
	// below is checked against the write time, not at clock resolution.
	require.True(t, before.LastSeen.Before(time.Now().Add(-30*time.Minute)), "fixture last-seen is in the past")

	apply(t, ctx, s, id, restartWindowHeartbeat("run-1", "exited (143)", "old run"))
	oldSelf := selfReport("error", "")
	oldSelf.ReportRunID = "run-1"
	oldSelf.ExitReason = "oom_killed"
	apply(t, ctx, s, id, oldSelf)

	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "run-2", got.RunID)
	assert.Equal(t, before.Phase, got.Phase)
	assert.Equal(t, before.Activity, got.Activity)
	assert.Equal(t, before.ContainerStatus, got.ContainerStatus)
	assert.Equal(t, before.Message, got.Message)
	assert.Equal(t, before.ExitReason, got.ExitReason)
	assert.WithinDuration(t, time.Now(), got.LastSeen, time.Minute, "last-seen still advances to the report time")
}

func TestAgentRestartWindow_NewRunApplied(t *testing.T) {
	ctx := context.Background()
	s, id := restartWindowAgent(t, ctx, "rw-new")

	hb := restartWindowHeartbeat("run-2", "running (new)", "new run")
	hb.Activity = "thinking"
	apply(t, ctx, s, id, hb)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "running (new)", got.ContainerStatus)
	assert.Equal(t, "new run", got.Message)

	newSelf := selfReport("running", "idle")
	newSelf.ReportRunID = "run-2"
	apply(t, ctx, s, id, newSelf)
	got, err = s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity)
}

// TestAgentRestartWindow_CharacterizesRunlessReportAccepted documents
// CURRENT behaviour; it is not an endorsement. The run check skips a
// report that names no run (ReportRunID ""), so after a restart has
// recorded the new run, a run-less report (a pod without the run label,
// or an older broker) still changes the row. Run-less self-reports from an
// agent token are dropped (TestAgentRestartWindow_RunlessAgentTokenDropped
// WhenMinted); run-less heartbeats after a restart are a deferred follow-up
// (ptone/scion#1956 item 5b).
func TestAgentRestartWindow_CharacterizesRunlessReportAccepted(t *testing.T) {
	ctx := context.Background()
	s, id := restartWindowAgent(t, ctx, "rw-runless")

	hb := restartWindowHeartbeat("", "exited (1)", "run-less report")
	hb.Activity = "thinking"
	apply(t, ctx, s, id, hb)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "run-2", got.RunID)
	assert.Equal(t, "exited (1)", got.ContainerStatus, "current behaviour: a run-less report applies")
	assert.Equal(t, "run-less report", got.Message, "current behaviour: a run-less report applies")
}

// setStartClaim writes a held start claim of kind onto the row directly,
// taken at at.
func setStartClaim(t *testing.T, ctx context.Context, s *AgentStore, id string, kind store.StartClaimKind, at time.Time) {
	t.Helper()
	uid, err := parseUUID(id)
	require.NoError(t, err)
	require.NoError(t, s.client.Agent.UpdateOneID(uid).
		SetStartClaimID("claim-"+string(kind)).SetStartClaimKind(string(kind)).SetStartClaimAt(at).Exec(ctx))
}

// preMintAgent is a running kubernetes agent of run "run-1" (recorded an
// hour ago) whose restart claim was taken now: a restart that has not yet
// recorded its new run.
func preMintAgent(t *testing.T, ctx context.Context, slug string) (*AgentStore, string) {
	t.Helper()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, slug, defaultHaltRow())
	setStartClaim(t, ctx, s, id, store.StartClaimRestart, time.Now())
	return s, id
}

// stoppedFlicker is the old pod's terminal report during a restart's stop
// leg: phase stopped, a preemption exit, a message and a container status.
func stoppedFlicker(runID string) store.AgentStatusUpdate {
	return store.AgentStatusUpdate{Phase: "stopped", ExitReason: "preempted", ExitCode: intp(143),
		Message: "old pod stopped", ContainerStatus: "exited (143)", Heartbeat: true,
		ReportSource: store.StatusReportSourceRuntime, ReportRunID: runID}
}

// assertStatusKept checks that got still carries before's status fields,
// with the container status of the dropped report applied.
func assertStatusKept(t *testing.T, before, got *store.Agent, containerStatus string) {
	t.Helper()
	assert.Equal(t, before.Phase, got.Phase)
	assert.Equal(t, before.Activity, got.Activity)
	assert.Equal(t, before.ExitReason, got.ExitReason)
	assert.Equal(t, before.Message, got.Message)
	assert.Equal(t, containerStatus, got.ContainerStatus, "the rest of the report still applies")
	assert.True(t, got.LastSeen.After(before.LastSeen), "last-seen still advances")
}

func TestAgentRestartWindow_RestartClaimPreMintDropsCurrentRunStatus(t *testing.T) {
	ctx := context.Background()
	s, id := preMintAgent(t, ctx, "rw-flicker")
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	res := apply(t, ctx, s, id, stoppedFlicker("run-1"))
	assert.False(t, res.Halted, "a dropped report never halts")
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assertStatusKept(t, before, got, "exited (143)")
}

func TestAgentRestartWindow_RestartClaimPreMintDropsRunlessReports(t *testing.T) {
	ctx := context.Background()
	s, id := preMintAgent(t, ctx, "rw-flicker-runless")
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	// A run-less heartbeat cannot be the new run before it is recorded.
	apply(t, ctx, s, id, stoppedFlicker(""))
	self := selfReport("stopped", "")
	self.ReportRunID = ""
	self.ReportAgentToken = true
	apply(t, ctx, s, id, self)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assertStatusKept(t, before, got, "exited (143)")
}

func TestAgentRestartWindow_RestartClaimAfterMintNewRunApplies(t *testing.T) {
	ctx := context.Background()
	s, id := preMintAgent(t, ctx, "rw-aftermint")
	// The restart's start leg records the new run after the claim was taken.
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	newRun := restartWindowHeartbeat("run-2", "running (new)", "new run")
	newRun.Activity = "idle"
	apply(t, ctx, s, id, newRun)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity, "the new run's report applies while the claim is still held")
	assert.Equal(t, "new run", got.Message)
	assert.Equal(t, "running (new)", got.ContainerStatus)
}

func TestAgentRestartWindow_NonRestartClaimDoesNotDrop(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []store.StartClaimKind{store.StartClaimUser, store.StartClaimWake, store.StartClaimCreate} {
		t.Run(string(kind), func(t *testing.T) {
			s, projectID := newTestAgentStore(t)
			id := newHaltAgent(t, ctx, s, projectID, "rw-claim-"+string(kind), defaultHaltRow())
			setStartClaim(t, ctx, s, id, kind, time.Now())
			hb := restartWindowHeartbeat("run-1", "exited (1)", "applies")
			hb.Activity = "thinking"
			apply(t, ctx, s, id, hb)
			got, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, "applies", got.Message)
		})
	}
}

// TestAgentRestartWindow_NoRunRowRestartClaimDoesNotDrop: on a row with no
// run (one not dispatched since run IDs) the restart window rule does not
// apply. There a failed restart records no stopped state of its own, so the
// dying container's report is the only record of the stop.
func TestAgentRestartWindow_NoRunRowRestartClaimDoesNotDrop(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	row := defaultHaltRow()
	row.runID = ""
	id := newHaltAgent(t, ctx, s, projectID, "rw-norun", row)
	setStartClaim(t, ctx, s, id, store.StartClaimRestart, time.Now())
	report := stoppedFlicker("")
	report.ExitReason, report.ExitCode = "", nil
	apply(t, ctx, s, id, report)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.Phase)
	assert.Equal(t, "old pod stopped", got.Message)
}

func TestAgentRestartWindow_RestartHubInternalWritesApply(t *testing.T) {
	ctx := context.Background()
	s, id := preMintAgent(t, ctx, "rw-internal")
	// A hub write (no ReportSource), such as a failed restart recording
	// stopped, is not a report: the restart window rule leaves it alone.
	zero := 0
	require.NoError(t, s.UpdateAgentStatus(ctx, id, store.AgentStatusUpdate{
		Phase: "stopped", ContainerStatus: "stopped", ExitCode: &zero}))
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.Phase)
}

func TestAgentRestartWindow_RunlessAgentTokenDroppedWhenMinted(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-token", defaultHaltRow())
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	self := selfReport("error", "")
	self.ReportRunID = ""
	self.ReportAgentToken = true
	self.ExitReason = "oom_killed"
	self.Message = "run-less agent"
	apply(t, ctx, s, id, self)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, before.Phase, got.Phase)
	assert.Equal(t, before.Activity, got.Activity)
	assert.Equal(t, before.ExitReason, got.ExitReason)
	assert.Equal(t, before.Message, got.Message)
}

func TestAgentRestartWindow_RunlessNonAgentReportApplies(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-user", defaultHaltRow())
	// A user or service with update access sends no run and no agent token.
	update := selfReport("running", "idle")
	update.ReportRunID = ""
	update.ReportAgentToken = false
	apply(t, ctx, s, id, update)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity)
}

func TestAgentRestartWindow_RunlessAgentTokenAppliesWhenNotMinted(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	row := defaultHaltRow()
	row.runID = ""
	id := newHaltAgent(t, ctx, s, projectID, "rw-token-norun", row)
	self := selfReport("running", "idle")
	self.ReportRunID = ""
	self.ReportAgentToken = true
	apply(t, ctx, s, id, self)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity, "a row with no minted run keeps today's behaviour")
}

// clockAheadRestart is a running agent of run "run-1" whose restart claim
// is stamped ahead of the hub clock by ahead, as a Postgres start claim is
// when the database clock runs ahead of the hub's.
func clockAheadRestart(t *testing.T, ctx context.Context, slug string, ahead time.Duration) (*AgentStore, string) {
	t.Helper()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, slug, defaultHaltRow())
	setStartClaim(t, ctx, s, id, store.StartClaimRestart, time.Now().Add(ahead))
	return s, id
}

// TestAgentRestartWindow_MintWithClaimClockAheadClosesWindow: the restart
// claim's time can come from the database clock and run_id_updated_at from
// the hub clock. With the database ahead, recording the new run must still
// end the window, so the new run's report applies (store.RunIDStamp).
func TestAgentRestartWindow_MintWithClaimClockAheadClosesWindow(t *testing.T) {
	ctx := context.Background()
	s, id := clockAheadRestart(t, ctx, "rw-skew-mint", 2*time.Second)
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	newRun := restartWindowHeartbeat("run-2", "running (new)", "new run")
	newRun.Activity = "idle"
	apply(t, ctx, s, id, newRun)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity, "the new run's report applies although the claim time is ahead")
	assert.Equal(t, "new run", got.Message)
}

// TestAgentRestartWindow_RevertWithClaimClockAheadClosesWindow: a start leg
// that reverts to the old run makes the old run current again, so the
// window ends for it too, whatever the clocks (the swap path of
// store.RunIDStamp).
func TestAgentRestartWindow_RevertWithClaimClockAheadClosesWindow(t *testing.T) {
	ctx := context.Background()
	s, id := clockAheadRestart(t, ctx, "rw-skew-revert", 2*time.Second)
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	reverted, err := s.RevertAgentRunID(ctx, id, "run-2", "run-1")
	require.NoError(t, err)
	require.True(t, reverted)
	oldRun := restartWindowHeartbeat("run-1", "running", "old run current again")
	oldRun.Activity = "idle"
	apply(t, ctx, s, id, oldRun)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "idle", got.Activity, "the reverted run's report applies")
	assert.Equal(t, "old run current again", got.Message)
}

// TestAgentRestartWindow_MintClaimClockBeyondCapUsesHubClock: a claim time
// further ahead than store.RestartClaimSkewCap is not honoured; the hub
// clock is used and the skew is logged, with no ids.
func TestAgentRestartWindow_MintClaimClockBeyondCapUsesHubClock(t *testing.T) {
	var logs bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	ctx := context.Background()
	s, id := clockAheadRestart(t, ctx, "rw-skew-cap", 10*time.Minute)
	before := time.Now()
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.RunIDUpdatedAt)
	require.NotNil(t, got.StartClaimAt)
	assert.WithinDuration(t, before, *got.RunIDUpdatedAt, time.Minute, "the hub clock is used")
	assert.True(t, got.RunIDUpdatedAt.Before(*got.StartClaimAt), "the claim time beyond the cap is not honoured")
	assert.Equal(t, 1, strings.Count(logs.String(), "start claim time is ahead of the hub clock beyond the cap"), "one warning")
	assert.NotContains(t, logs.String(), id, "the warning names no ids")
}

// TestAgentRestartWindow_MintClaimClockBeyondCapWarnsOnceOnRetry verifies that
// when SetAgentRunID retries its compare-and-swap after a concurrent run_id
// change, the beyond-the-cap skew warning is logged only once (when the swap
// applies), not once per attempt.
func TestAgentRestartWindow_MintClaimClockBeyondCapWarnsOnceOnRetry(t *testing.T) {
	var logs bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	ctx := context.Background()
	s, id := clockAheadRestart(t, ctx, "rw-skew-cap-retry", 10*time.Minute)
	uid, err := parseUUID(id)
	require.NoError(t, err)

	attempts := 0
	s.afterRunIDRead = func(string) {
		attempts++
		if attempts == 1 {
			// Mutate run_id directly between read and swap so the first CAS
			// misses (n == 0) and SetAgentRunID retries.
			require.NoError(t, s.client.Agent.UpdateOneID(uid).SetRunID("run-interleaved").Exec(ctx))
		}
	}

	prior, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	assert.Equal(t, "run-interleaved", prior)
	assert.Equal(t, 2, attempts, "SetAgentRunID must have retried once")
	assert.Equal(t, 1, strings.Count(logs.String(), "start claim time is ahead of the hub clock beyond the cap"),
		"warning must be logged only once when the swap applies")
}

// TestAgentRestartWindow_RevertClaimClockBeyondCapUsesHubClock: the swap
// path (RevertAgentRunID) applies the same cap as SetAgentRunID.
func TestAgentRestartWindow_RevertClaimClockBeyondCapUsesHubClock(t *testing.T) {
	var logs bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	ctx := context.Background()
	s, id := clockAheadRestart(t, ctx, "rw-skew-cap-revert", 10*time.Minute)
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	before := time.Now()
	reverted, err := s.RevertAgentRunID(ctx, id, "run-2", "run-1")
	require.NoError(t, err)
	require.True(t, reverted)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.RunIDUpdatedAt)
	require.NotNil(t, got.StartClaimAt)
	assert.WithinDuration(t, before, *got.RunIDUpdatedAt, time.Minute, "the hub clock is used")
	assert.True(t, got.RunIDUpdatedAt.Before(*got.StartClaimAt), "the claim time beyond the cap is not honoured")
	assert.Equal(t, 2, strings.Count(logs.String(), "start claim time is ahead of the hub clock beyond the cap"), "one warning per run change")
}

// skewedNowDriver wraps a Postgres dialect.Driver and shifts "SELECT now()"
// backward by skew, simulating a Hub process clock running ahead of the
// database server's clock without installing a Go-level hook on AgentStore.
type skewedNowDriver struct {
	dialect.Driver
	skewSQL string
}

func (d *skewedNowDriver) Query(ctx context.Context, query string, args, v any) error {
	if query == "SELECT now()" {
		query = "SELECT now() - interval '" + d.skewSQL + "'"
	}
	return d.Driver.Query(ctx, query, args, v)
}

// TestAgentRestartWindow_MintUsesStoreClockWhenHubClockAhead verifies that
// SetAgentRunID stamps run_id_updated_at from the store clock rather than the
// Hub process clock. When the Hub clock runs ahead of the store clock, a
// restart claim taken shortly after the mint must still be newer than
// run_id_updated_at so the restart window opens (ptone/scion#7271).
func TestAgentRestartWindow_MintUsesStoreClockWhenHubClockAhead(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-hub-ahead-mint", defaultHaltRow())

	// Simulate Hub clock 5 minutes ahead of the store clock.
	storeClock := time.Now().Add(-5 * time.Minute).UTC().Truncate(claimTimeResolution)
	s.storeNow = func(context.Context) (time.Time, error) { return storeClock, nil }

	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)

	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.RunIDUpdatedAt)
	assert.True(t, got.RunIDUpdatedAt.Equal(storeClock),
		"run_id_updated_at (%v) must use the store clock (%v), not the Hub clock", *got.RunIDUpdatedAt, storeClock)

	// A restart claim taken 1s later on the store clock (still ~5m behind the
	// Hub process clock) must open the restart window.
	setStartClaim(t, ctx, s, id, store.StartClaimRestart, storeClock.Add(time.Second))
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.True(t, before.RunIDUpdatedAt.Before(*before.StartClaimAt))

	res := apply(t, ctx, s, id, stoppedFlicker("run-2"))
	assert.False(t, res.Halted)
	after, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assertStatusKept(t, before, after, "exited (143)")
}

// TestAgentRestartWindow_SwapUsesStoreClockWhenHubClockAhead verifies that
// swapAgentRunID callers (CompareAndSwapAgentRunID, RevertAgentRunID,
// AdoptAgentRunID) stamp run_id_updated_at from the store clock so a Hub clock
// ahead of the store clock cannot prevent a subsequent restart window from
// opening (ptone/scion#7271).
func TestAgentRestartWindow_SwapUsesStoreClockWhenHubClockAhead(t *testing.T) {
	ctx := context.Background()
	storeClock := time.Now().Add(-5 * time.Minute).UTC().Truncate(claimTimeResolution)

	cases := []struct {
		name string
		slug string
		swap func(t *testing.T, s *AgentStore, id string) string
	}{
		{
			name: "CompareAndSwapAgentRunID",
			slug: "rw-hub-ahead-cas",
			swap: func(t *testing.T, s *AgentStore, id string) string {
				ok, err := s.CompareAndSwapAgentRunID(ctx, id, "run-1", "run-2")
				require.NoError(t, err)
				require.True(t, ok)
				return "run-2"
			},
		},
		{
			name: "RevertAgentRunID",
			slug: "rw-hub-ahead-revert",
			swap: func(t *testing.T, s *AgentStore, id string) string {
				ok, err := s.RevertAgentRunID(ctx, id, "run-1", "run-0")
				require.NoError(t, err)
				require.True(t, ok)
				return "run-0"
			},
		},
		{
			name: "AdoptAgentRunID",
			slug: "rw-hub-ahead-adopt",
			swap: func(t *testing.T, s *AgentStore, id string) string {
				// newHaltAgent backdates run_id_updated_at by 1 hour.
				ok, err := s.AdoptAgentRunID(ctx, id, "run-1", "run-adopted", time.Now().Add(-10*time.Minute))
				require.NoError(t, err)
				require.True(t, ok)
				return "run-adopted"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, projectID := newTestAgentStore(t)
			id := newHaltAgent(t, ctx, s, projectID, tc.slug, defaultHaltRow())
			s.storeNow = func(context.Context) (time.Time, error) { return storeClock, nil }

			newRun := tc.swap(t, s, id)

			got, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, got.RunIDUpdatedAt)
			assert.True(t, got.RunIDUpdatedAt.Equal(storeClock),
				"run_id_updated_at (%v) must use the store clock (%v), not the Hub clock", *got.RunIDUpdatedAt, storeClock)

			setStartClaim(t, ctx, s, id, store.StartClaimRestart, storeClock.Add(time.Second))
			before, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			require.True(t, before.RunIDUpdatedAt.Before(*before.StartClaimAt))

			res := apply(t, ctx, s, id, stoppedFlicker(newRun))
			assert.False(t, res.Halted)
			after, err := s.GetAgent(ctx, id)
			require.NoError(t, err)
			assertStatusKept(t, before, after, "exited (143)")
		})
	}
}

// TestAgentRestartWindow_SameValueRunWriteSkipsStoreClock verifies that
// same-value run writes (which leave run_id_updated_at unchanged) do not read
// the store clock or move run_id_updated_at.
func TestAgentRestartWindow_SameValueRunWriteSkipsStoreClock(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-same-val", defaultHaltRow())
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, before.RunIDUpdatedAt)

	s.storeNow = func(context.Context) (time.Time, error) {
		return time.Time{}, errors.New("store clock must not be queried for same-value run write")
	}

	_, err = s.SetAgentRunID(ctx, id, "run-1", nil)
	require.NoError(t, err)
	ok, err := s.CompareAndSwapAgentRunID(ctx, id, "run-1", "run-1")
	require.NoError(t, err)
	require.True(t, ok)

	after, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, after.RunIDUpdatedAt)
	assert.True(t, after.RunIDUpdatedAt.Equal(*before.RunIDUpdatedAt))
}

// TestAgentRestartWindow_StoreClockErrorPropagates verifies that a store clock
// failure aborts run-changing writes in both SetAgentRunID and
// CompareAndSwapAgentRunID without mutating run_id.
func TestAgentRestartWindow_StoreClockErrorPropagates(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-clock-err", defaultHaltRow())

	wantErr := errors.New("simulated store clock error")
	s.storeNow = func(context.Context) (time.Time, error) { return time.Time{}, wantErr }

	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.ErrorIs(t, err, wantErr)

	ok, err := s.CompareAndSwapAgentRunID(ctx, id, "run-1", "run-2")
	require.ErrorIs(t, err, wantErr)
	assert.False(t, ok)

	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "run-1", got.RunID)
}

// TestAgentRestartWindow_DriverSelectNowWhenHubClockAhead exercises the real
// Postgres "SELECT now()" path (without setting s.storeNow) by wrapping the
// Postgres dialect.Driver to shift SELECT now() 5 minutes behind the Hub
// process clock. On SQLite (which has no separate database clock), it verifies
// the same invariant using s.storeNow so the test runs without skipping on
// either backend.
func TestAgentRestartWindow_DriverSelectNowWhenHubClockAhead(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	id := newHaltAgent(t, ctx, s, projectID, "rw-driver-now", defaultHaltRow())

	if s.dialect() == dialect.Postgres {
		wrappedClient := ent.NewClient(ent.Driver(&skewedNowDriver{
			Driver:  s.client.Driver(),
			skewSQL: "5 minutes",
		}))
		s = NewAgentStore(wrappedClient)
		s.SetIdleSuspendInProgressGate(func() bool { return true })
	} else {
		storeClock := time.Now().Add(-5 * time.Minute).UTC().Truncate(claimTimeResolution)
		s.storeNow = func(context.Context) (time.Time, error) { return storeClock, nil }
	}

	hubNow := time.Now()
	_, err := s.SetAgentRunID(ctx, id, "run-2", nil)
	require.NoError(t, err)
	got, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.RunIDUpdatedAt)
	assert.True(t, got.RunIDUpdatedAt.Before(hubNow.Add(-4*time.Minute)),
		"SetAgentRunID run_id_updated_at (%v) must come from store clock (~5m behind Hub %v)", *got.RunIDUpdatedAt, hubNow)

	ok, err := s.CompareAndSwapAgentRunID(ctx, id, "run-2", "run-3")
	require.NoError(t, err)
	require.True(t, ok)
	got, err = s.GetAgent(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.RunIDUpdatedAt)
	assert.True(t, got.RunIDUpdatedAt.Before(hubNow.Add(-4*time.Minute)),
		"CompareAndSwapAgentRunID run_id_updated_at (%v) must come from store clock (~5m behind Hub %v)", *got.RunIDUpdatedAt, hubNow)

	// A restart claim taken 1s after the store-clock stamp (still ~5m behind
	// the Hub clock) must open the restart window.
	setStartClaim(t, ctx, s, id, store.StartClaimRestart, got.RunIDUpdatedAt.Add(time.Second))
	before, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	res := apply(t, ctx, s, id, stoppedFlicker("run-3"))
	assert.False(t, res.Halted)
	after, err := s.GetAgent(ctx, id)
	require.NoError(t, err)
	assertStatusKept(t, before, after, "exited (143)")
}
