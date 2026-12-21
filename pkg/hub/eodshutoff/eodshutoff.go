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

// Package eodshutoff implements the Hub's once-per-local-day automatic
// end-of-day agent shut-off job (GoogleCloudPlatform/scion#4789).
//
// Semantics:
//   - Stop-only: agents are stopped with RunIntentStopped and PhaseStopped
//     (never suspended with an auto-waking SuspendReason), so they will not
//     auto-wake on incoming messages or scheduled restarts.
//   - Bounded fire window [scheduledTime, scheduledTime + 15m) in the
//     configured portable IANA time zone, paired with a durable
//     once-per-local-calendar-day watermark stored in hub_settings
//     ("system.agent_eod_shutoff_state").
//   - DST-safe: follows Scion's cronzone wall-clock rules (spring-forward
//     skipped times fire once at the end of the gap; fall-back repeated times
//     fire once on the first occurrence only).
package eodshutoff

import (
	"context"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

const (
	// JobName is the recurring singleton scheduler job name.
	JobName = "agent-eod-shutoff"

	// HubSettingSectionState is the hub_settings row that stores the durable
	// once-per-local-day watermark and last sweep counts across replicas and
	// restarts.
	HubSettingSectionState = "system.agent_eod_shutoff_state"

	// DefaultFireWindow is the bounded interval starting at the scheduled local
	// wall time during which the daily shut-off may fire. Enabling the setting
	// outside this window waits until the next day; brief Hub restarts or
	// failovers inside the window still fire once.
	DefaultFireWindow = 15 * time.Minute

	// DefaultTickTimeout bounds the scheduler tick's DB work (settings check,
	// watermark read/write, target listing, and worker hand-off), matching
	// stalledDetectionTimeout so the tick never holds scheduler slots or
	// advisory locks across broker RPCs.
	DefaultTickTimeout = 15 * time.Second

	// DefaultMaxConcurrency matches stopAllMaxConcurrency for bounded-wave
	// agent stops.
	DefaultMaxConcurrency = 6
)

// Settings holds the live operational settings read on every tick.
type Settings struct {
	Enabled        bool
	Time           string
	Timezone       string
	ExemptProjects []string
}

// State is the JSON payload persisted in hub_settings under
// HubSettingSectionState.
type State struct {
	LastFiredDate     string `json:"last_fired_date,omitempty"`
	LastFiredTimezone string `json:"last_fired_timezone,omitempty"`
	LastFiredTime     string `json:"last_fired_time,omitempty"`
	LastFiredAt       string `json:"last_fired_at,omitempty"`
	LastStoppedCount  int    `json:"last_stopped_count,omitempty"`
	LastFailedCount   int    `json:"last_failed_count,omitempty"`
	LastSkippedCount  int    `json:"last_skipped_count,omitempty"`
}

// sameWatermark reports whether a and b identify the same sweep watermark.
func sameWatermark(a, b State) bool {
	return a.LastFiredDate == b.LastFiredDate &&
		a.LastFiredAt == b.LastFiredAt &&
		a.LastFiredTimezone == b.LastFiredTimezone &&
		a.LastFiredTime == b.LastFiredTime
}

// StopOutcome classifies the result of stopping a single agent.
type StopOutcome string

const (
	StopOutcomeStopped      StopOutcome = "stopped"
	StopOutcomeStopRecorded StopOutcome = "stop_recorded"
	StopOutcomeRunChanged   StopOutcome = "run_changed"
	StopOutcomeSkipped      StopOutcome = "skipped"
	StopOutcomeShutdown     StopOutcome = "shutdown"
	StopOutcomeError        StopOutcome = "error"
)

// SweepSummary captures the outcome of a triggered EOD shut-off sweep.
type SweepSummary struct {
	LocalDay      string `json:"local_day"`
	ScheduledTime string `json:"scheduled_time"`
	Timezone      string `json:"timezone"`
	Stopped       int    `json:"stopped"`
	StopRecorded  int    `json:"stop_recorded"`
	Failed        int    `json:"failed"`
	RunChanged    int    `json:"run_changed"`
	SkippedExempt int    `json:"skipped_exempt"`
}

// Deps abstracts the Hub server dependencies needed by Runner and Worker.
type Deps interface {
	ExperimentEnabled() bool
	Settings() Settings
	IdleSuspendExperimentEnabled() bool
	ListTargetAgents(ctx context.Context, filter store.AgentFilter) ([]store.Agent, error)
	DeleteStopNoop(agent *store.Agent) bool
	ReadState(ctx context.Context) (State, error)
	UpdateState(ctx context.Context, fn func(cur State) (next State, write bool)) error
	StopAgent(ctx context.Context, agent *store.Agent) (StopOutcome, error)
	EmitSweepAudit(ctx context.Context, summary SweepSummary)
}

// Runner evaluates the daily end-of-day shut-off schedule on each 1-minute
// scheduler tick and hands off eligible target agents to Worker so broker I/O
// never blocks scheduler semaphore slots or cluster advisory locks.
type Runner struct {
	deps             Deps
	Worker           *Worker
	Now              func() time.Time
	Window           time.Duration
	TickTimeout      time.Duration
	MaxConcurrency   int
	AgentStopTimeout time.Duration
	PostSweepTimeout time.Duration
}

// NewRunner returns a Runner backed by deps and an optional async worker.
// When worker is non-nil (production Hub), RunTick hands off targets without
// blocking on broker stops. When worker is nil (unit tests), RunTick executes
// the sweep inline using a transient worker.
func NewRunner(deps Deps, worker *Worker) *Runner {
	return &Runner{
		deps:             deps,
		Worker:           worker,
		Now:              time.Now,
		Window:           DefaultFireWindow,
		TickTimeout:      DefaultTickTimeout,
		MaxConcurrency:   DefaultMaxConcurrency,
		AgentStopTimeout: DefaultAgentStopTimeout,
		PostSweepTimeout: DefaultPostSweepTimeout,
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) window() time.Duration {
	if r.Window > 0 {
		return r.Window
	}
	return DefaultFireWindow
}

func (r *Runner) tickTimeout() time.Duration {
	if r.TickTimeout > 0 {
		return r.TickTimeout
	}
	return DefaultTickTimeout
}

func (r *Runner) maxConcurrency() int {
	if r.MaxConcurrency > 0 {
		return r.MaxConcurrency
	}
	return DefaultMaxConcurrency
}

func (r *Runner) agentStopTimeout() time.Duration {
	if r.AgentStopTimeout > 0 {
		return r.AgentStopTimeout
	}
	return DefaultAgentStopTimeout
}

func (r *Runner) postSweepTimeout() time.Duration {
	if r.PostSweepTimeout > 0 {
		return r.PostSweepTimeout
	}
	return DefaultPostSweepTimeout
}

// WindowFor reports whether now falls within [scheduledStart, scheduledStart + window)
// for a local calendar day in loc, and if so returns that day ("YYYY-MM-DD")
// and the UTC anchor instant. Checking yesterday, today, and tomorrow handles
// windows that cross local midnight (e.g. 23:55 + 15m) as well as DST
// transitions near midnight without permitting a second firing for the same
// local calendar day.
func WindowFor(now time.Time, hour, minute int, loc *time.Location, window time.Duration) (inWindow bool, localDay string, anchor time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	if window <= 0 {
		window = DefaultFireWindow
	}
	nowUTC := now.UTC()
	y, m, d := nowUTC.In(loc).Date()
	for _, delta := range []int{-1, 0, 1} {
		cand := time.Date(y, m, d+delta, 0, 0, 0, 0, time.UTC)
		cy, cm, cd := cand.Date()
		start := resolveDailyAnchor(cy, cm, cd, hour, minute, loc)
		end := start.Add(window)
		if !nowUTC.Before(start) && nowUTC.Before(end) {
			return true, fmt.Sprintf("%04d-%02d-%02d", cy, int(cm), cd), start
		}
	}
	return false, "", time.Time{}
}

// resolveDailyAnchor maps local calendar day (year, month, day) + (hour, minute)
// in loc to a single deterministic UTC instant:
//   - Normal day: the unique instant matching that wall time.
//   - DST fall-back (repeated wall time): the FIRST occurrence only.
//   - DST spring-forward (skipped wall time): the exact instant clocks jump
//     past the gap (matching pkg/cronzone's wall-clock rule).
func resolveDailyAnchor(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	wall := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	if loc == nil || loc == time.UTC {
		return wall
	}
	if instants := wallInstants(wall, loc); len(instants) > 0 {
		return instants[0].UTC()
	}
	return gapEnd(wall, loc).UTC()
}

func wallClock(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

func candidateOffsets(wall time.Time, loc *time.Location) []int {
	var offsets []int
	for _, probe := range []time.Time{wall.Add(-24 * time.Hour), wall, wall.Add(24 * time.Hour)} {
		_, off := probe.In(loc).Zone()
		seen := false
		for _, o := range offsets {
			if o == off {
				seen = true
				break
			}
		}
		if !seen {
			offsets = append(offsets, off)
		}
	}
	return offsets
}

func wallInstants(wall time.Time, loc *time.Location) []time.Time {
	var out []time.Time
	for _, off := range candidateOffsets(wall, loc) {
		at := wall.Add(-time.Duration(off) * time.Second)
		if !wallClock(at.In(loc)).Equal(wall) {
			continue
		}
		dup := false
		for _, o := range out {
			if o.Equal(at) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, at)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Before(out[j-1]); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func gapEnd(wall time.Time, loc *time.Location) time.Time {
	var latest time.Time
	for _, off := range candidateOffsets(wall, loc) {
		at := wall.Add(-time.Duration(off) * time.Second)
		if at.After(latest) {
			latest = at
		}
	}
	start, _ := latest.In(loc).ZoneBounds()
	if start.IsZero() {
		return latest
	}
	return start
}

// RunTick evaluates one 1-minute scheduler tick. Must run under the cluster
// singleton advisory lock (store.LockAgentEODShutoff).
func (r *Runner) RunTick(ctx context.Context) {
	if r == nil || r.deps == nil {
		return
	}
	if !r.deps.ExperimentEnabled() {
		return
	}
	log := logging.Subsystem("hub.lifecycle.eod-shutoff")

	cfg := r.deps.Settings()
	if !cfg.Enabled {
		return
	}

	hour, minute, err := opsettings.ParseAutoShutoffTime(cfg.Time)
	if err != nil {
		log.Warn("EOD auto-shutoff: skipping tick due to invalid auto_shutoff_time",
			"auto_shutoff_time", cfg.Time, "error", err)
		return
	}
	loc, err := opsettings.ValidateAutoShutoffTimezone(cfg.Timezone)
	if err != nil {
		log.Warn("EOD auto-shutoff: skipping tick due to invalid auto_shutoff_timezone",
			"auto_shutoff_timezone", cfg.Timezone, "error", err)
		return
	}

	now := r.now().UTC()
	inWindow, localDay, _ := WindowFor(now, hour, minute, loc, r.window())
	if !inWindow {
		return
	}

	// Bound the scheduler tick's DB work strictly so a slow store never holds
	// scheduler semaphore slots or cluster advisory locks.
	tickCtx, cancelTick := context.WithTimeout(ctx, r.tickTimeout())
	defer cancelTick()

	st, err := r.deps.ReadState(tickCtx)
	if err != nil {
		log.Error("EOD auto-shutoff: failed to read state, skipping tick", "error", err)
		return
	}
	// Compare YYYY-MM-DD strings with <= so both same-day re-fires and
	// westward timezone shifts across the date line (where the new local date
	// is earlier than LastFiredDate) never trigger a second sweep.
	if st.LastFiredDate != "" && localDay <= st.LastFiredDate {
		return
	}

	// Target active agents (running, running intent, or holding an active
	// idle-suspend claim when lifecycle.idle_suspend is on), matching
	// handleStopAllAgents. Already-suspended rows are not listed here; if a
	// listed agent concurrently finishes an auto-waking suspend (idle/stalled)
	// before StopAgent executes, StopAgent converts it to PhaseStopped, while
	// non-auto-waking suspends (user/self/budget) are skipped to preserve their
	// checkpoints.
	filter := store.AgentFilter{
		Phase:             string(state.PhaseRunning),
		OrRunIntent:       string(store.RunIntentRunning),
		OrActiveIdleClaim: r.deps.IdleSuspendExperimentEnabled(),
	}
	agents, err := r.deps.ListTargetAgents(tickCtx, filter)
	if err != nil {
		log.Error("EOD auto-shutoff: failed to list target agents, skipping tick",
			"local_day", localDay, "error", err)
		return
	}

	exempt := make(map[string]struct{}, len(cfg.ExemptProjects))
	for _, pid := range opsettings.NormalizeAutoShutoffExemptProjects(cfg.ExemptProjects) {
		exempt[pid] = struct{}{}
	}

	targets := make([]store.Agent, 0, len(agents))
	skippedExempt := 0
	for i := range agents {
		a := &agents[i]
		if r.deps.DeleteStopNoop(a) {
			continue
		}
		if _, isExempt := exempt[a.ProjectID]; isExempt {
			skippedExempt++
			continue
		}
		targets = append(targets, *a)
	}

	// Do not burn the cluster-wide daily watermark if this replica has already
	// begun shutting down (BeginShutdown halts the worker before cancelling
	// the server-lifetime context).
	if ctx.Err() != nil || (r.Worker != nil && (r.Worker.IsStopped() || r.Worker.isLifetimeCancelled())) {
		log.Info("EOD auto-shutoff: worker halted before watermark write; skipping tick for HA failover",
			"local_day", localDay)
		return
	}

	// Persist the once-per-local-day watermark BEFORE handing off or
	// dispatching any stops so a Hub restart or failover mid-sweep never
	// causes a second sweep on the same local calendar day (and manually
	// restarted agents stay running). Compare-and-swap via UpdateState ensures
	// concurrent replicas cannot double-fire even without advisory locking.
	nextState := State{
		LastFiredDate:     localDay,
		LastFiredTimezone: cfg.Timezone,
		LastFiredTime:     cfg.Time,
		LastFiredAt:       now.Format(time.RFC3339Nano),
		LastSkippedCount:  skippedExempt,
	}
	var (
		priorState   State
		alreadyFired bool
	)
	if err := r.deps.UpdateState(tickCtx, func(cur State) (State, bool) {
		if cur.LastFiredDate != "" && localDay <= cur.LastFiredDate {
			alreadyFired = true
			return cur, false
		}
		priorState = cur
		return nextState, true
	}); err != nil {
		log.Error("EOD auto-shutoff: failed to persist daily watermark, aborting tick",
			"local_day", localDay, "timezone", cfg.Timezone, "error", err)
		return
	}
	if alreadyFired {
		return
	}

	summary := SweepSummary{
		LocalDay:      localDay,
		ScheduledTime: cfg.Time,
		Timezone:      cfg.Timezone,
		SkippedExempt: skippedExempt,
	}

	if len(targets) == 0 {
		log.Info("EOD auto-shutoff: triggered; no eligible running agents",
			"local_day", localDay, "scheduled_time", cfg.Time, "timezone", cfg.Timezone,
			"skipped_exempt", skippedExempt)
		auditCtx, cancelAudit := context.WithTimeout(context.WithoutCancel(tickCtx), r.postSweepTimeout())
		defer cancelAudit()
		r.deps.EmitSweepAudit(auditCtx, summary)
		return
	}

	priorCopy := priorState
	req := SweepRequest{
		State:      nextState,
		PriorState: &priorCopy,
		Summary:    summary,
		Targets:    targets,
	}
	if r.Worker != nil {
		if !r.Worker.Enqueue(req) && r.Worker.IsStopped() {
			// Halt() raced between watermark commit and Enqueue: restore the
			// prior watermark conditionally via CAS so a healthy HA replica
			// fires on the next tick without risking clobbering a newer sweep.
			log.Warn("EOD auto-shutoff: worker halted before enqueue; reverting daily watermark for HA failover",
				"local_day", localDay, "prior_date", priorState.LastFiredDate)
			revertCtx, cancelRevert := context.WithTimeout(context.WithoutCancel(tickCtx), r.postSweepTimeout())
			defer cancelRevert()
			if _, rerr := r.Worker.revertWatermarkIfUnchanged(revertCtx, nextState, priorState); rerr != nil {
				log.Warn("EOD auto-shutoff: failed to revert daily watermark after worker halt",
					"local_day", localDay, "error", rerr)
			}
		}
		return
	}

	// Inline execution fallback when no async worker was supplied (unit tests).
	inline := &Worker{
		deps:             r.deps,
		MaxConcurrency:   r.maxConcurrency(),
		AgentStopTimeout: r.agentStopTimeout(),
		PostSweepTimeout: r.postSweepTimeout(),
	}
	inline.runBatch(ctx, req)
}
