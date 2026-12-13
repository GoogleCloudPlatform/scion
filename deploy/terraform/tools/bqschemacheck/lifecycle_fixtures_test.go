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

package bqschemacheck

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/lifecycleevents"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

var updateLifecycleFixtures = flag.Bool("update-lifecycle-fixtures", false, "regenerate curatesim/testdata/lifecycle_run_scenarios.json from real pkg/lifecycleevents derivation")

// minimalWriteTx is a single-agent in-memory store.LifecycleTx used to drive
// the real lifecycleevents.Observer and capture the exact LifecycleEvent wire
// payloads it produces.
type minimalWriteTx struct {
	cursors map[string]store.LifecycleCursor
	events  []*telemetrycontract.LifecycleEvent
}

func newMinimalWriteTx() *minimalWriteTx {
	return &minimalWriteTx{cursors: make(map[string]store.LifecycleCursor)}
}

func (m *minimalWriteTx) GetLifecycleCursor(_ context.Context, agentID string) (*store.LifecycleCursor, error) {
	c, ok := m.cursors[agentID]
	if !ok {
		return nil, nil
	}
	return &c, nil
}

func (m *minimalWriteTx) BumpLifecycleCursor(_ context.Context, agentID string, n int, upd store.LifecycleCursorUpdate) (*store.LifecycleCursor, error) {
	c, ok := m.cursors[agentID]
	if upd.Create && !ok {
		c = store.LifecycleCursor{
			AgentID:              agentID,
			CreatorPrincipalType: upd.CreatorPrincipalType,
			CreatorPrincipalID:   upd.CreatorPrincipalID,
			RequestedTemplate:    upd.RequestedTemplate,
		}
	}
	c.TransitionRevision += int64(n)
	c.ProjectID = upd.ProjectID
	c.MetadataRevision = upd.MetadataRevision
	c.MetadataDigest = upd.MetadataDigest
	c.LastFingerprint = upd.LastFingerprint
	c.LastDeleted = upd.LastDeleted
	now := upd.Now.UTC()
	c.UpdatedAt = now
	stamp := now
	c.AttributionStamp = &stamp
	c.Attribution = upd.Attribution
	c.OpenRun = upd.Run.OpenRun
	c.OpenRunGeneration = upd.Run.OpenRunGeneration
	c.OpenRunMetadataRevision = upd.Run.OpenRunMetadataRevision
	c.PendingRunChangeAt = upd.Run.PendingRunChangeAt
	c.ReincarnationBaseRunID = upd.Run.ReincarnationBaseRunID
	c.PendingAdoptedFrom = upd.Run.PendingAdoptedFrom
	c.PendingAdoptedAt = upd.Run.PendingAdoptedAt
	c.PendingAdoptionSource = upd.Run.PendingAdoptionSource
	c.PendingAdoptedTo = upd.Run.PendingAdoptedTo
	m.cursors[agentID] = c
	return &c, nil
}

func (m *minimalWriteTx) DeleteLifecycleCursor(_ context.Context, agentID string) error {
	delete(m.cursors, agentID)
	return nil
}

func (m *minimalWriteTx) InsertLifecycleOutbox(_ context.Context, rows []store.LifecycleOutboxRow) error {
	for _, r := range rows {
		var ev telemetrycontract.LifecycleEvent
		if err := json.Unmarshal(r.Payload, &ev); err != nil {
			return fmt.Errorf("unmarshal emitted lifecycle event: %w", err)
		}
		m.events = append(m.events, &ev)
	}
	return nil
}

func (m *minimalWriteTx) EnqueueDurableItem(_ context.Context, _ store.DurableQueueRow) (int64, error) {
	return 0, nil
}

func (m *minimalWriteTx) LatestTriggerFireForAgent(_ context.Context, _ string, _ time.Time) (*store.TriggerFireAttribution, error) {
	return nil, nil
}

func (m *minimalWriteTx) AfterCommit(f func()) { f() }

type derivedRunExpectation struct {
	RunID       string  `json:"run_id"`
	StartedAt   *string `json:"started_at"`
	StoppedAt   *string `json:"stopped_at"`
	DurationSec *int64  `json:"duration_sec"`
	EndReason   *string `json:"end_reason"`
}

type derivedLifecycleScenario struct {
	Name     string                              `json:"name"`
	Events   []*telemetrycontract.LifecycleEvent `json:"events"`
	Expected []derivedRunExpectation             `json:"expected"`
}

func strPtr(s string) *string { return &s }
func i64Ptr(v int64) *int64   { return &v }

func cloneAgent(a *store.Agent) *store.Agent {
	cp := *a
	if a.Labels != nil {
		cp.Labels = make(map[string]string, len(a.Labels))
		for k, v := range a.Labels {
			cp.Labels[k] = v
		}
	}
	return &cp
}

func baseAgent(id, runID, phase string, t time.Time) *store.Agent {
	return &store.Agent{
		ID:              id,
		Slug:            "slug-" + id,
		Name:            "Agent " + id,
		ProjectID:       "proj-1",
		Template:        "developer",
		Runtime:         "docker",
		RuntimeBrokerID: "broker-1",
		Phase:           phase,
		RunID:           runID,
		Generation:      1,
		CreatedBy:       "user-1",
		Updated:         t,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
	}
}

func buildDerivedLifecycleScenarios(t *testing.T) []derivedLifecycleScenario {
	t.Helper()
	baseCtx := context.Background()
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	runScenario := func(name string, drive func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)), expected []derivedRunExpectation) derivedLifecycleScenario {
		var curTime time.Time
		seq := 0
		obs, err := lifecycleevents.NewObserver(lifecycleevents.ObserverConfig{
			HubID:         "hub-prod-1",
			ProducerBuild: "v0.4.0",
			Now:           func() time.Time { return curTime },
			NewEventID: func() string {
				seq++
				return fmt.Sprintf("ev-%s-%02d", name, seq)
			},
		})
		if err != nil {
			t.Fatalf("NewObserver(%s): %v", name, err)
		}
		tx := newMinimalWriteTx()
		drive(obs, tx, func(ts time.Time) { curTime = ts })
		if len(tx.events) == 0 {
			t.Fatalf("scenario %s produced zero lifecycle events", name)
		}
		return derivedLifecycleScenario{
			Name:     name,
			Events:   tx.events,
			Expected: expected,
		}
	}

	mustObserve := func(ctx context.Context, obs *lifecycleevents.Observer, tx *minimalWriteTx, w store.AgentWrite) {
		if err := obs.ObserveAgentWrite(ctx, tx, w); err != nil {
			t.Fatalf("ObserveAgentWrite(%s): %v", w.Op, err)
		}
	}

	tsStr := func(ts time.Time) *string { return strPtr(ts.UTC().Format(time.RFC3339)) }

	return []derivedLifecycleScenario{
		// 1. started -> stopped
		runScenario("started_stopped", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-ss", "run-ss", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "stopped"
			a2.Updated = t0.Add(11 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-ss", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(11 * time.Minute)), DurationSec: i64Ptr(600)},
		}),

		// 2. started -> halted
		runScenario("started_halted", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-sh", "run-sh", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "halted"
			a2.Updated = t0.Add(6 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-sh", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(6 * time.Minute)), DurationSec: i64Ptr(300)},
		}),

		// 3. started -> launch_failed(end_reason=timed_out)
		runScenario("started_launch_failed", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-lf", "run-lf", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "error"
			a2.Updated = t0.Add(5 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteLaunch, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{
					LaunchEnd: &store.LaunchEndHint{Reason: telemetrycontract.EndReasonTimedOut},
				},
			})
		}, []derivedRunExpectation{
			{RunID: "run-lf", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(5 * time.Minute)), DurationSec: i64Ptr(240), EndReason: strPtr(telemetrycontract.EndReasonTimedOut)},
		}),

		// 4. create_failed (never started -> started_at=NULL, stopped_at=failure_ts, duration_sec=NULL, end_reason=create_failed)
		runScenario("create_failed", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-cf", "run-cf", "provisioning", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "error"
			a1.Updated = t0.Add(2 * time.Minute)
			setClock(a1.Updated)
			cfCtx := lifecycleevents.WithCause(baseCtx, lifecycleevents.CauseCreateFailed, "provision")
			mustObserve(cfCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
			})
		}, []derivedRunExpectation{
			{RunID: "run-cf", StartedAt: nil, StoppedAt: tsStr(t0.Add(2 * time.Minute)), DurationSec: nil, EndReason: strPtr(telemetrycontract.EndReasonCreateFailed)},
		}),

		// 5. delete_while_running (deleted closes open segment with segment_metadata_revision)
		runScenario("delete_while_running", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-dwr", "run-dwr", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			delAt := t0.Add(16 * time.Minute)
			setClock(delAt)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteHardDelete, Before: cloneAgent(a1), Now: delAt,
			})
		}, []derivedRunExpectation{
			{RunID: "run-dwr", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(16 * time.Minute)), DurationSec: i64Ptr(900)},
		}),

		// 6. stopped_then_deleted (post-stop deleted naming run via AttrLaunch must not inflate stopped_at/duration_sec)
		runScenario("stopped_then_deleted", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-std", "run-std", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "stopped"
			a2.Updated = t0.Add(11 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})

			delAt := t0.Add(72 * time.Hour)
			setClock(delAt)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteHardDelete, Before: cloneAgent(a2), Now: delAt,
			})
		}, []derivedRunExpectation{
			{RunID: "run-std", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(11 * time.Minute)), DurationSec: i64Ptr(600)},
		}),

		// 7. run_adoption (started under run-r0, adopted to run-r1, stopped under run-r1 -> single run-r1 with duration)
		runScenario("run_adoption", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-ad", "run-r0", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.RunID = "run-r1"
			a2.Updated = t0.Add(3 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteRunID, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceHeartbeat},
			})

			a3 := cloneAgent(a2)
			a3.Phase = "stopped"
			a3.Updated = t0.Add(11 * time.Minute)
			setClock(a3.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a2), After: cloneAgent(a3), Now: a3.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-r1", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(11 * time.Minute)), DurationSec: i64Ptr(600)},
		}),

		// 8. late_start_after_timeout (r3 R1): launch_failed(timed_out) before start, then started -> stopped.
		runScenario("late_start_after_timeout", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-ls", "run-ls", "provisioning", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "error"
			a1.Updated = t0.Add(5 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteLaunch, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{LaunchEnd: &store.LaunchEndHint{Reason: telemetrycontract.EndReasonTimedOut}},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "running"
			a2.Updated = t0.Add(6 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a3 := cloneAgent(a2)
			a3.Phase = "stopped"
			a3.Updated = t0.Add(36 * time.Minute)
			setClock(a3.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a2), After: cloneAgent(a3), Now: a3.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-ls", StartedAt: tsStr(t0.Add(6 * time.Minute)), StoppedAt: tsStr(t0.Add(36 * time.Minute)), DurationSec: i64Ptr(1800)},
		}),

		// 9. two_runs_label_change (r3 R1): two segments under the same run_id -> duration sums both segments (540 + 300 = 840s).
		runScenario("two_runs_label_change", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-2seg", "run-2seg", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.Phase = "stopped"
			a2.Updated = t0.Add(10 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})

			a3 := cloneAgent(a2)
			a3.Phase = "running"
			a3.Updated = t0.Add(20 * time.Minute)
			setClock(a3.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a2), After: cloneAgent(a3), Now: a3.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a4 := cloneAgent(a3)
			a4.Phase = "stopped"
			a4.Updated = t0.Add(25 * time.Minute)
			setClock(a4.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a3), After: cloneAgent(a4), Now: a4.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-2seg", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(25 * time.Minute)), DurationSec: i64Ptr(840)},
		}),

		// 10. double_adopt (r3 R2): R0 -> adopt R1 -> activity_changed(completed) -> adopt R2 -> stopped(R2).
		runScenario("double_adopt", func(obs *lifecycleevents.Observer, tx *minimalWriteTx, setClock func(time.Time)) {
			a0 := baseAgent("ag-da", "run-da0", "created", t0)
			setClock(t0)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{Op: store.AgentWriteCreate, After: cloneAgent(a0), Now: t0})

			a1 := cloneAgent(a0)
			a1.Phase = "running"
			a1.Updated = t0.Add(1 * time.Minute)
			setClock(a1.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a0), After: cloneAgent(a1), Now: a1.Updated,
				Hints: store.AgentWriteHints{StartWrite: true},
			})

			a2 := cloneAgent(a1)
			a2.RunID = "run-da1"
			a2.Updated = t0.Add(2 * time.Minute)
			setClock(a2.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteRunID, Before: cloneAgent(a1), After: cloneAgent(a2), Now: a2.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceHeartbeat},
			})

			a3 := cloneAgent(a2)
			a3.Activity = telemetrycontract.ActivityCompleted
			a3.Updated = t0.Add(3 * time.Minute)
			setClock(a3.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a2), After: cloneAgent(a3), Now: a3.Updated,
			})

			a4 := cloneAgent(a3)
			a4.RunID = "run-da2"
			a4.Updated = t0.Add(4 * time.Minute)
			setClock(a4.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteRunID, Before: cloneAgent(a3), After: cloneAgent(a4), Now: a4.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceHeartbeat},
			})

			a5 := cloneAgent(a4)
			a5.Phase = "stopped"
			a5.Updated = t0.Add(11 * time.Minute)
			setClock(a5.Updated)
			mustObserve(baseCtx, obs, tx, store.AgentWrite{
				Op: store.AgentWriteStatus, Before: cloneAgent(a4), After: cloneAgent(a5), Now: a5.Updated,
				Hints: store.AgentWriteHints{Kind: store.WriteKindStopRecord},
			})
		}, []derivedRunExpectation{
			{RunID: "run-da2", StartedAt: tsStr(t0.Add(1 * time.Minute)), StoppedAt: tsStr(t0.Add(11 * time.Minute)), DurationSec: i64Ptr(600)},
		}),
	}
}

func lifecycleFixturePath(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	p := filepath.Join(filepath.Dir(thisFile), "..", "curatesim", "testdata", "lifecycle_run_scenarios.json")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("resolve fixture path: %v", err)
	}
	return abs
}

func TestLifecycleRunFixturesUpToDate(t *testing.T) {
	scenarios := buildDerivedLifecycleScenarios(t)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(scenarios); err != nil {
		t.Fatalf("marshal scenarios: %v", err)
	}

	path := lifecycleFixturePath(t)
	if *updateLifecycleFixtures {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return
	}

	existing, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s (run with -update-lifecycle-fixtures to generate): %v", path, err)
	}
	if !bytes.Equal(existing, buf.Bytes()) {
		t.Fatalf("%s is out of date with pkg/lifecycleevents; re-run with -update-lifecycle-fixtures", path)
	}
}
