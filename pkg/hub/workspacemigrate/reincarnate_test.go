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

//go:build unix

package workspacemigrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeReincarnator struct {
	fn func(ctx context.Context, agent store.Agent, handoff string) ReincarnateResult
}

func (f *fakeReincarnator) ReincarnateAgent(ctx context.Context, agent store.Agent, handoff string) ReincarnateResult {
	return f.fn(ctx, agent, handoff)
}

func TestHandoffNote(t *testing.T) {
	got := HandoffNote("", "worker-1")
	want := "This project moved to clone per agent. Your previous workspace is at /scion-volumes/orig-workspace; your new /workspace is a fresh clone on scion/worker-1."
	if got != want {
		t.Fatalf("HandoffNote default:\n got: %q\nwant: %q", got, want)
	}
	gotCustom := HandoffNote("orig-workspace-2", "alpha")
	wantCustom := "This project moved to clone per agent. Your previous workspace is at /scion-volumes/orig-workspace-2; your new /workspace is a fresh clone on scion/alpha."
	if gotCustom != wantCustom {
		t.Fatalf("HandoffNote custom:\n got: %q\nwant: %q", gotCustom, wantCustom)
	}
}

func TestValidateBatchReincarnateScope(t *testing.T) {
	got, err := ValidateBatchReincarnateScope("")
	if err != nil || got != ReincarnateScopeRunning {
		t.Fatalf("empty scope = (%q, %v), want (%q, nil)", got, err, ReincarnateScopeRunning)
	}
	for _, s := range []string{"running", "all"} {
		got, err := ValidateBatchReincarnateScope(s)
		if err != nil || got != s {
			t.Fatalf("scope %q = (%q, %v)", s, got, err)
		}
	}
	for _, bad := range []string{"none", "bogus"} {
		if _, err := ValidateBatchReincarnateScope(bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("scope %q err = %v, want ErrInvalidRequest", bad, err)
		}
	}
}

func TestService_BatchReincarnate_RunningScopeConcurrencyAndHandoff(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	// 8 running agents started before commit, 1 stopped agent, and 1 running
	// agent whose StartedAt is after commit (should NOT be targeted by running).
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("run-%d", i)
		ms.agents[id] = &store.Agent{
			ID:        id,
			Slug:      id,
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			Runtime:   "docker",
			StartedAt: fixedNow.Add(-time.Hour),
			Created:   fixedNow.Add(-2 * time.Hour),
		}
	}
	ms.agents["stopped-1"] = &store.Agent{
		ID:        "stopped-1",
		Slug:      "stopped-1",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		Created:   fixedNow.Add(-2 * time.Hour),
	}
	ms.agents["fresh-run"] = &store.Agent{
		ID:        "fresh-run",
		Slug:      "fresh-run",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "docker",
		StartedAt: fixedNow.Add(time.Minute),
		Created:   fixedNow.Add(-time.Hour),
	}

	var curConc, maxConc atomic.Int32
	var mu sync.Mutex
	handoffs := map[string]string{}
	claimReleasedDuringReincarnate := true

	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(rctx context.Context, ag store.Agent, handoff string) ReincarnateResult {
			c := curConc.Add(1)
			for {
				prev := maxConc.Load()
				if c <= prev || maxConc.CompareAndSwap(prev, c) {
					break
				}
			}
			// Verify the migration claim is already released before reincarnate runs.
			if _, err := ms.GetActiveProjectWorkspaceMigration(rctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
				mu.Lock()
				claimReleasedDuringReincarnate = false
				mu.Unlock()
			}
			time.Sleep(15 * time.Millisecond)
			curConc.Add(-1)

			mu.Lock()
			handoffs[ag.ID] = handoff
			mu.Unlock()

			// Simulate the agent starting on a new container after commit.
			ms.mu.Lock()
			ms.agents[ag.ID].StartedAt = fixedNow.Add(5 * time.Second)
			ms.mu.Unlock()

			return ReincarnateResult{
				ReincarnationID: "reinc-" + ag.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		PreserveAs:  "legacy-ws",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !claimReleasedDuringReincarnate {
		t.Fatal("expected migration claim to be released before reincarnating step")
	}
	if maxConc.Load() > DefaultReincarnateConcurrency {
		t.Fatalf("max concurrency = %d, exceeded cap %d", maxConc.Load(), DefaultReincarnateConcurrency)
	}
	if maxConc.Load() < 2 {
		t.Fatalf("expected concurrent execution (>1), got max concurrency %d", maxConc.Load())
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (error=%s: %s)", res.Migration.State, res.Migration.ErrorCode, res.Migration.ErrorDetail)
	}
	if len(res.Migration.Reincarnations) != 8 {
		t.Fatalf("reincarnations len = %d, want 8", len(res.Migration.Reincarnations))
	}
	if _, ok := handoffs["stopped-1"]; ok {
		t.Fatal("stopped agent must not be reincarnated under scope=running")
	}
	if _, ok := handoffs["fresh-run"]; ok {
		t.Fatal("running agent started after commit must not be reincarnated under scope=running")
	}
	wantHandoff := HandoffNote("legacy-ws", "run-1")
	if handoffs["run-1"] != wantHandoff {
		t.Fatalf("handoff = %q, want %q", handoffs["run-1"], wantHandoff)
	}
	if res.Migration.StaleAgentCount != 0 {
		t.Fatalf("StaleAgentCount = %d, want 0", res.Migration.StaleAgentCount)
	}
}

func TestService_BatchReincarnate_FailureYieldsWarningsAndNoRollback(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "beta", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}

	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			if ag.ID == "a2" {
				return ReincarnateResult{
					ReincarnationID: "reinc-a2",
					Outcome:         store.WorkspaceMigrationReincarnationOutcomeFailed,
					Detail:          "broker timeout",
				}
			}
			return ReincarnateResult{
				ReincarnationID: "reinc-a1",
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("state = %q, want completed_with_warnings", res.Migration.State)
	}
	if !strings.Contains(res.Migration.ErrorDetail, "beta") {
		t.Fatalf("errorDetail = %q, want mention of failed agent beta", res.Migration.ErrorDetail)
	}
	// Project MUST remain migrated (no rollback).
	pAfter, _ := ms.GetProject(ctx, proj.ID)
	if pAfter.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("project mode = %q, want clone-per-agent (must not roll back)", pAfter.SharingMode())
	}
}

func TestService_BatchReincarnate_PermissionSkipIsSkippedNotFailed(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "beta", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}

	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			if ag.ID == "a2" {
				return ReincarnateResult{
					Outcome: store.WorkspaceMigrationReincarnationOutcomeSkipped,
					Detail:  "forbidden: missing agent.lifecycle",
				}
			}
			// Mark a1 as started on new container.
			ms.mu.Lock()
			ms.agents[ag.ID].StartedAt = fixedNow.Add(time.Second)
			ms.mu.Unlock()
			return ReincarnateResult{
				ReincarnationID: "reinc-a1",
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (skipped is not failed)", res.Migration.State)
	}
	byID := map[string]store.WorkspaceMigrationReincarnation{}
	for _, r := range res.Migration.Reincarnations {
		byID[r.AgentID] = r
	}
	if byID["a1"].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted {
		t.Fatalf("a1 outcome = %+v, want completed", byID["a1"])
	}
	if byID["a2"].Outcome != store.WorkspaceMigrationReincarnationOutcomeSkipped {
		t.Fatalf("a2 outcome = %+v, want skipped", byID["a2"])
	}
	if res.Migration.StaleAgentCount != 1 || len(res.Migration.StaleAgentIDs) != 1 || res.Migration.StaleAgentIDs[0] != "a2" {
		t.Fatalf("stale agents = (%d, %v), want (1, [a2])", res.Migration.StaleAgentCount, res.Migration.StaleAgentIDs)
	}

	// Retry via ReincarnateBatch as a caller with permission on a2.
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			ms.mu.Lock()
			ms.agents[ag.ID].StartedAt = fixedNow.Add(2 * time.Second)
			ms.mu.Unlock()
			return ReincarnateResult{
				ReincarnationID: "reinc-retry-" + ag.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}
	afterRetry, err := svc.ReincarnateBatch(ctx, proj, res.Migration.ID, ReincarnateRequest{Scope: ReincarnateScopeRunning})
	if err != nil {
		t.Fatalf("ReincarnateBatch: %v", err)
	}
	if afterRetry.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("afterRetry state = %q, want completed", afterRetry.State)
	}
	if afterRetry.StaleAgentCount != 0 {
		t.Fatalf("afterRetry StaleAgentCount = %d, want 0", afterRetry.StaleAgentCount)
	}
	byID = map[string]store.WorkspaceMigrationReincarnation{}
	for _, r := range afterRetry.Reincarnations {
		byID[r.AgentID] = r
	}
	if byID["a2"].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted || byID["a2"].ReincarnationID != "reinc-retry-a2" {
		t.Fatalf("a2 after retry = %+v, want completed/reinc-retry-a2", byID["a2"])
	}
	// Prior completed entry for a1 is preserved.
	if byID["a1"].ReincarnationID != "reinc-a1" {
		t.Fatalf("a1 entry not preserved: %+v", byID["a1"])
	}
}

func TestService_ReincarnateBatch_AllScopeAndStateGuards(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["s1"] = &store.Agent{ID: "s1", Slug: "stopped-1", ProjectID: proj.ID, Phase: string(state.PhaseStopped), Created: fixedNow.Add(-time.Hour)}
	ms.agents["s2"] = &store.Agent{ID: "s2", Slug: "stopped-2", ProjectID: proj.ID, Phase: string(state.PhaseStopped), Created: fixedNow.Add(-time.Hour)}

	// First migrate with reincarnate=none.
	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode: "clone-per-agent",
		GitRemote:  "https://github.com/org/repo",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// ReincarnateBatch with scope=all targets both stopped agents.
	var seen []string
	var mu sync.Mutex
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			mu.Lock()
			seen = append(seen, ag.ID)
			mu.Unlock()
			return ReincarnateResult{ReincarnationID: "r-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}
	after, err := svc.ReincarnateBatch(ctx, proj, res.Migration.ID, ReincarnateRequest{Scope: ReincarnateScopeAll})
	if err != nil {
		t.Fatalf("ReincarnateBatch(all): %v", err)
	}
	if len(seen) != 2 || after.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("seen=%v state=%q", seen, after.State)
	}

	// State guards: fresh reincarnating -> ErrReincarnationInProgress; failed -> ErrMigrationNotCommitted.
	ms.migrations["m-reinc"] = &store.ProjectWorkspaceMigration{ID: "m-reinc", ProjectID: proj.ID, State: store.WorkspaceMigrationStateReincarnating, UpdatedAt: fixedNow}
	if _, err := svc.ReincarnateBatch(ctx, proj, "m-reinc", ReincarnateRequest{}); !errors.Is(err, ErrReincarnationInProgress) {
		t.Fatalf("reincarnating guard err = %v, want ErrReincarnationInProgress", err)
	}
	ms.migrations["m-fail"] = &store.ProjectWorkspaceMigration{ID: "m-fail", ProjectID: proj.ID, State: store.WorkspaceMigrationStateFailed}
	if _, err := svc.ReincarnateBatch(ctx, proj, "m-fail", ReincarnateRequest{}); !errors.Is(err, ErrMigrationNotCommitted) {
		t.Fatalf("failed guard err = %v, want ErrMigrationNotCommitted", err)
	}
	ms.migrations["m-other"] = &store.ProjectWorkspaceMigration{ID: "m-other", ProjectID: "other-proj", State: store.WorkspaceMigrationStateCompleted}
	if _, err := svc.ReincarnateBatch(ctx, proj, "m-other", ReincarnateRequest{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wrong project guard err = %v, want ErrNotFound", err)
	}
}

func TestService_ReincarnateBatch_ConcurrentOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SyncExecution = false

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	mig := &store.ProjectWorkspaceMigration{
		ID:          "mig-concurrent",
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateCompleted,
		Step:        store.WorkspaceMigrationStateCompleted,
		CompletedAt: &fixedNow,
		UpdatedAt:   fixedNow,
	}
	ms.migrations[mig.ID] = mig

	release := make(chan struct{})
	var batchCalls atomic.Int32
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			batchCalls.Add(1)
			<-release
			return ReincarnateResult{
				ReincarnationID: "reinc-" + ag.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	const callers = 5
	startCh := make(chan struct{})
	var wins, inProgress atomic.Int32
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			_, err := svc.ReincarnateBatch(ctx, proj, mig.ID, ReincarnateRequest{Scope: ReincarnateScopeAll})
			if err == nil {
				wins.Add(1)
			} else if errors.Is(err, ErrReincarnationInProgress) {
				inProgress.Add(1)
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(startCh)
	wg.Wait()
	close(release)

	// Wait for the single winning background batch to settle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
		if cur != nil && cur.State == store.WorkspaceMigrationStateCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if wins.Load() != 1 || inProgress.Load() != callers-1 {
		t.Fatalf("concurrent ReincarnateBatch: wins=%d inProgress=%d, want 1 and %d", wins.Load(), inProgress.Load(), callers-1)
	}
	if batchCalls.Load() != 1 {
		t.Fatalf("reincarnator invoked %d times, want 1", batchCalls.Load())
	}
}

func TestService_ReincarnateBatch_AbandonedRowTakenOver(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)

	fixedNow := time.Date(2026, 12, 4, 6, 30, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }
	svc.deps.ReincarnateStaleAfter = 11 * time.Minute

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	completedAt := fixedNow.Add(-20 * time.Minute)
	ms.migrations["m-abandoned"] = &store.ProjectWorkspaceMigration{
		ID:          "m-abandoned",
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateReincarnating,
		Step:        store.WorkspaceMigrationStateReincarnating,
		CompletedAt: &completedAt,
		UpdatedAt:   fixedNow.Add(-15 * time.Minute), // older than 11m
	}

	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			return ReincarnateResult{ReincarnationID: "reinc-recovered-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}

	after, err := svc.ReincarnateBatch(ctx, proj, "m-abandoned", ReincarnateRequest{Scope: ReincarnateScopeAll})
	if err != nil {
		t.Fatalf("ReincarnateBatch takeover err = %v, want nil", err)
	}
	if after.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state after takeover = %q, want completed", after.State)
	}
	if len(after.Reincarnations) != 1 || after.Reincarnations[0].ReincarnationID != "reinc-recovered-a1" {
		t.Fatalf("reincarnations = %+v", after.Reincarnations)
	}
}

func TestService_BatchReincarnate_PanicRecovery(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "boom", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a3"] = &store.Agent{ID: "a3", Slug: "charlie", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}

	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			if ag.ID == "a2" {
				panic("simulated worker crash")
			}
			return ReincarnateResult{ReincarnationID: "reinc-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}

	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("state = %q, want completed_with_warnings", res.Migration.State)
	}
	if !strings.Contains(res.Migration.ErrorDetail, "boom") {
		t.Fatalf("errorDetail = %q, want mention of boom", res.Migration.ErrorDetail)
	}
	byID := map[string]store.WorkspaceMigrationReincarnation{}
	for _, r := range res.Migration.Reincarnations {
		byID[r.AgentID] = r
	}
	if byID["a1"].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted ||
		byID["a3"].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted {
		t.Fatalf("sibling agents did not complete: %+v", byID)
	}
	if byID["a2"].Outcome != store.WorkspaceMigrationReincarnationOutcomeFailed ||
		!strings.Contains(byID["a2"].Detail, "simulated worker crash") {
		t.Fatalf("panicking agent entry = %+v, want failed with panic detail", byID["a2"])
	}
}

func TestService_ReincarnateBatch_AggregateOutcomeAcrossBatches(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "beta", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}

	// Batch 1: alpha succeeds, beta fails -> completed_with_warnings.
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			if ag.ID == "a2" {
				return ReincarnateResult{ReincarnationID: "r-fail", Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "start failed"}
			}
			ms.mu.Lock()
			ms.agents[ag.ID].StartedAt = fixedNow.Add(time.Second)
			ms.mu.Unlock()
			return ReincarnateResult{ReincarnationID: "r-a1", Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}
	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("batch 1 state = %q, want completed_with_warnings", res.Migration.State)
	}

	// Stop beta so batch 2 (scope=running) does not target beta.
	ms.mu.Lock()
	ms.agents["a2"].Phase = string(state.PhaseStopped)
	ms.mu.Unlock()

	// Batch 2 (scope=running, 0 targets): beta's latest outcome is still failed,
	// so state must remain completed_with_warnings (not flip to completed).
	afterBatch2, err := svc.ReincarnateBatch(ctx, proj, res.Migration.ID, ReincarnateRequest{Scope: ReincarnateScopeRunning})
	if err != nil {
		t.Fatalf("batch 2: %v", err)
	}
	if afterBatch2.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("batch 2 state = %q, want completed_with_warnings (beta still failed)", afterBatch2.State)
	}
	if !strings.Contains(afterBatch2.ErrorDetail, "beta") {
		t.Fatalf("batch 2 errorDetail = %q, want mention of beta", afterBatch2.ErrorDetail)
	}

	// Batch 3 (scope=all): beta succeeds -> all latest outcomes are completed -> state becomes completed.
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			return ReincarnateResult{ReincarnationID: "r-retry-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}
	afterBatch3, err := svc.ReincarnateBatch(ctx, proj, res.Migration.ID, ReincarnateRequest{Scope: ReincarnateScopeAll})
	if err != nil {
		t.Fatalf("batch 3: %v", err)
	}
	if afterBatch3.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("batch 3 state = %q, want completed", afterBatch3.State)
	}
	if afterBatch3.ErrorCode != "" || afterBatch3.ErrorDetail != "" {
		t.Fatalf("batch 3 errors not cleared: code=%q detail=%q", afterBatch3.ErrorCode, afterBatch3.ErrorDetail)
	}
}

func TestService_ReincarnateBatch_DeletedFailedAgentClearsWarnings(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
	svc.deps.BrokerOS = func(string) string { return "linux" }

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "doomed", ProjectID: proj.ID, Phase: string(state.PhaseRunning), Runtime: "docker", StartedAt: fixedNow.Add(-time.Hour)}

	// Batch 1: alpha succeeds, doomed fails -> completed_with_warnings.
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			if ag.ID == "a2" {
				return ReincarnateResult{ReincarnationID: "r-fail-a2", Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "start failed"}
			}
			return ReincarnateResult{ReincarnationID: "r-a1", Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}
	res, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("batch 1 state = %q, want completed_with_warnings", res.Migration.State)
	}

	// Delete the failed agent from the project.
	ms.mu.Lock()
	delete(ms.agents, "a2")
	ms.mu.Unlock()

	// Follow-up scope=all batch settles to completed while preserving a2's history entry.
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			return ReincarnateResult{ReincarnationID: "r-batch2-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}
	after, err := svc.ReincarnateBatch(ctx, proj, res.Migration.ID, ReincarnateRequest{Scope: ReincarnateScopeAll})
	if err != nil {
		t.Fatalf("ReincarnateBatch(all): %v", err)
	}
	if after.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state after deleting failed agent = %q, want completed (error=%s: %s)", after.State, after.ErrorCode, after.ErrorDetail)
	}
	if after.ErrorCode != "" || after.ErrorDetail != "" {
		t.Fatalf("errors not cleared: code=%q detail=%q", after.ErrorCode, after.ErrorDetail)
	}
	foundHistory := false
	for _, r := range after.Reincarnations {
		if r.AgentID == "a2" && r.Outcome == store.WorkspaceMigrationReincarnationOutcomeFailed {
			foundHistory = true
		}
	}
	if !foundHistory {
		t.Fatalf("expected historical failed entry for deleted agent a2 to be preserved: %+v", after.Reincarnations)
	}
}

func TestService_ReincarnateBatch_LeaseLossFencesStaleWorker(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SyncExecution = true
	svc.deps.ReincarnateConcurrency = 1

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "beta", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	ms.migrations["m-lease"] = &store.ProjectWorkspaceMigration{
		ID:          "m-lease",
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateCompleted,
		Step:        store.WorkspaceMigrationStateCompleted,
		CompletedAt: &fixedNow,
		UpdatedAt:   fixedNow,
	}

	var calls atomic.Int32
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, _ string) ReincarnateResult {
			calls.Add(1)
			// Simulate another replica taking over the lease while agent 1 is running.
			ms.mu.Lock()
			ms.migrations["m-lease"].LeaseOwner = "replica-successor:999"
			ms.migrations["m-lease"].Reincarnations = []store.WorkspaceMigrationReincarnation{
				{AgentID: "successor-marker", Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted},
			}
			ms.mu.Unlock()
			return ReincarnateResult{
				ReincarnationID: "stale-" + ag.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	_, err := svc.ReincarnateBatch(ctx, proj, "m-lease", ReincarnateRequest{Scope: ReincarnateScopeAll})
	if err != nil {
		t.Fatalf("ReincarnateBatch: %v", err)
	}
	// Stale worker must NOT launch the second agent after seeing lease loss on agent 1's update.
	if calls.Load() != 1 {
		t.Fatalf("stale worker launched %d agents after lease loss, want 1", calls.Load())
	}
	// Successor's lease owner and reincarnations must remain intact (not clobbered by stale worker).
	after, _ := ms.GetProjectWorkspaceMigration(ctx, "m-lease")
	if after.LeaseOwner != "replica-successor:999" {
		t.Fatalf("LeaseOwner = %q, want replica-successor:999", after.LeaseOwner)
	}
	if len(after.Reincarnations) != 1 || after.Reincarnations[0].AgentID != "successor-marker" {
		t.Fatalf("successor reincarnations were clobbered: %+v", after.Reincarnations)
	}
}

func TestService_ReincarnateBatch_ShutdownTracksAndCancelsWorker(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SyncExecution = false

	fixedNow := time.Date(2026, 12, 4, 6, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }

	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	ms.migrations["m-shut"] = &store.ProjectWorkspaceMigration{
		ID:          "m-shut",
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateCompleted,
		Step:        store.WorkspaceMigrationStateCompleted,
		CompletedAt: &fixedNow,
		UpdatedAt:   fixedNow,
	}

	started := make(chan struct{})
	cancelled := make(chan struct{})
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(rctx context.Context, _ store.Agent, _ string) ReincarnateResult {
			close(started)
			<-rctx.Done()
			close(cancelled)
			return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "cancelled"}
		},
	}

	if _, err := svc.ReincarnateBatch(ctx, proj, "m-shut", ReincarnateRequest{Scope: ReincarnateScopeAll}); err != nil {
		t.Fatalf("ReincarnateBatch: %v", err)
	}
	<-started

	// Shutdown with a short deadline cancels the tracked batch worker cleanly.
	shutCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := svc.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("batch reincarnation worker did not observe Shutdown cancellation")
	}
}

func TestService_BatchReincarnate_RenewsLeaseAcrossTicks(t *testing.T) {
	ctx := context.Background()

	t.Run("Start(reincarnate=running) renews lease across multiple ticks", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		svc.deps.SyncExecution = true
		svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
		svc.deps.BrokerOS = func(string) string { return "linux" }
		svc.deps.LeaseRenewInterval = 10 * time.Millisecond
		svc.deps.LeaseTTL = 50 * time.Millisecond

		ms.agents["a1"] = &store.Agent{
			ID:        "a1",
			Slug:      "alpha",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			Runtime:   "docker",
			StartedAt: time.Now().UTC().Add(-time.Hour),
		}
		svc.deps.Reincarnator = &fakeReincarnator{
			fn: func(rctx context.Context, ag store.Agent, _ string) ReincarnateResult {
				select {
				case <-time.After(75 * time.Millisecond):
					return ReincarnateResult{ReincarnationID: "r-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
				case <-rctx.Done():
					return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "context cancelled: " + rctx.Err().Error()}
				}
			},
		}

		res, err := svc.Start(ctx, proj, "user-1", Request{
			TargetMode:  "clone-per-agent",
			GitRemote:   "https://github.com/org/repo",
			Reincarnate: ReincarnateScopeRunning,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if res.Migration.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("final state = %q, want completed (error=%s: %s)", res.Migration.State, res.Migration.ErrorCode, res.Migration.ErrorDetail)
		}
		ms.mu.Lock()
		renews := ms.renewCalls
		ms.mu.Unlock()
		if renews < 2 {
			t.Fatalf("renewCalls = %d, want >= 2", renews)
		}
	})

	t.Run("ReincarnateBatch renews lease across multiple ticks", func(t *testing.T) {
		ms := newMemStore()
		tmp := t.TempDir()
		svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
		svc.deps.SyncExecution = true
		svc.deps.SupportedRunningRuntimes = map[string]bool{"docker": true}
		svc.deps.BrokerOS = func(string) string { return "linux" }
		svc.deps.LeaseRenewInterval = 10 * time.Millisecond
		svc.deps.LeaseTTL = 50 * time.Millisecond

		now := time.Now().UTC()
		ms.agents["a1"] = &store.Agent{
			ID:        "a1",
			Slug:      "alpha",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseRunning),
			Runtime:   "docker",
			StartedAt: now.Add(-time.Hour),
		}
		ms.migrations["m-renew"] = &store.ProjectWorkspaceMigration{
			ID:          "m-renew",
			ProjectID:   proj.ID,
			State:       store.WorkspaceMigrationStateCompleted,
			Step:        store.WorkspaceMigrationStateCompleted,
			CompletedAt: &now,
			UpdatedAt:   now,
		}
		svc.deps.Reincarnator = &fakeReincarnator{
			fn: func(rctx context.Context, ag store.Agent, _ string) ReincarnateResult {
				select {
				case <-time.After(75 * time.Millisecond):
					return ReincarnateResult{ReincarnationID: "r-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
				case <-rctx.Done():
					return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "context cancelled: " + rctx.Err().Error()}
				}
			},
		}

		after, err := svc.ReincarnateBatch(ctx, proj, "m-renew", ReincarnateRequest{Scope: ReincarnateScopeRunning})
		if err != nil {
			t.Fatalf("ReincarnateBatch: %v", err)
		}
		if after.State != store.WorkspaceMigrationStateCompleted {
			t.Fatalf("final state = %q, want completed (error=%s: %s)", after.State, after.ErrorCode, after.ErrorDetail)
		}
		ms.mu.Lock()
		renews := ms.renewCalls
		ms.mu.Unlock()
		if renews < 2 {
			t.Fatalf("renewCalls = %d, want >= 2", renews)
		}
	})
}

func TestService_ReincarnateBatch_MidBatchLeaseStealCancelsWorker(t *testing.T) {
	ctx := context.Background()
	ms := newMemStore()
	tmp := t.TempDir()
	svc, proj, _ := makeTestService(t, ms, tmp, false, nil)
	svc.deps.SyncExecution = true
	svc.deps.ReincarnateConcurrency = 1
	svc.deps.LeaseRenewInterval = 10 * time.Millisecond
	svc.deps.LeaseTTL = 50 * time.Millisecond

	now := time.Now().UTC()
	ms.agents["a1"] = &store.Agent{ID: "a1", Slug: "alpha", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	ms.agents["a2"] = &store.Agent{ID: "a2", Slug: "beta", ProjectID: proj.ID, Phase: string(state.PhaseStopped)}
	ms.migrations["m-steal"] = &store.ProjectWorkspaceMigration{
		ID:          "m-steal",
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateCompleted,
		Step:        store.WorkspaceMigrationStateCompleted,
		CompletedAt: &now,
		UpdatedAt:   now,
	}

	var calls atomic.Int32
	var sawCancel atomic.Bool
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(rctx context.Context, ag store.Agent, _ string) ReincarnateResult {
			calls.Add(1)
			// Let at least one renewal succeed while we still own the lease.
			time.Sleep(25 * time.Millisecond)
			if rctx.Err() != nil {
				return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "cancelled before steal"}
			}
			// Simulate another replica stealing the lease mid-batch.
			ms.mu.Lock()
			ms.migrations["m-steal"].LeaseOwner = "replica-successor:999"
			ms.migrations["m-steal"].Reincarnations = []store.WorkspaceMigrationReincarnation{
				{AgentID: "successor-marker", Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted},
			}
			ms.mu.Unlock()
			select {
			case <-rctx.Done():
				sawCancel.Store(true)
			case <-time.After(time.Second):
			}
			return ReincarnateResult{ReincarnationID: "stale-" + ag.ID, Outcome: store.WorkspaceMigrationReincarnationOutcomeCompleted}
		},
	}

	if _, err := svc.ReincarnateBatch(ctx, proj, "m-steal", ReincarnateRequest{Scope: ReincarnateScopeAll}); err != nil {
		t.Fatalf("ReincarnateBatch: %v", err)
	}
	if !sawCancel.Load() {
		t.Fatal("expected withLeaseRenewal to cancel workCtx after mid-batch lease steal")
	}
	if calls.Load() != 1 {
		t.Fatalf("stale worker launched %d agents after lease steal, want 1", calls.Load())
	}
	ms.mu.Lock()
	renews := ms.renewCalls
	ms.mu.Unlock()
	if renews < 1 {
		t.Fatalf("renewCalls = %d, want >= 1 before lease steal", renews)
	}
	after, _ := ms.GetProjectWorkspaceMigration(ctx, "m-steal")
	if after.LeaseOwner != "replica-successor:999" {
		t.Fatalf("LeaseOwner = %q, want replica-successor:999", after.LeaseOwner)
	}
	if len(after.Reincarnations) != 1 || after.Reincarnations[0].AgentID != "successor-marker" {
		t.Fatalf("successor reincarnations were clobbered: %+v", after.Reincarnations)
	}
}

func TestReconcile_RollForwardWithReincarnateScopeSkipsUnauthenticatedBatch(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, false)
	svc := newTestService(ms, paths, nil)

	// Simulate move already completed on disk (workspace moved to PreserveAs).
	if err := os.MkdirAll(filepath.Dir(paths.Dest), 0o755); err != nil {
		t.Fatalf("mkdir dest parent: %v", err)
	}
	if err := os.Rename(paths.Source, paths.Dest); err != nil {
		t.Fatalf("rename source->dest: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)
	mig := &store.ProjectWorkspaceMigration{
		ID:               "m-resume-reincarnate",
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        "https://github.com/org/repo",
		DefaultBranch:    "main",
		PreserveAs:       DefaultPreserveAs,
		State:            store.WorkspaceMigrationStateCommitting,
		Step:             store.WorkspaceMigrationStateCommitting,
		ReincarnateScope: ReincarnateScopeRunning,
		LeaseOwner:       "crashed-hub",
		LeaseExpiresAt:   &expiredAt,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("seed migration: %v", err)
	}

	ms.agents["a1"] = &store.Agent{
		ID:        "a1",
		Slug:      "alpha",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "docker",
		StartedAt: now.Add(-time.Hour),
	}

	var reincarnatorCalls atomic.Int32
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, _ store.Agent, _ string) ReincarnateResult {
			reincarnatorCalls.Add(1)
			return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "Unauthorized"}
		},
	}

	n, err := svc.Reconcile(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
	}
	if reincarnatorCalls.Load() != 0 {
		t.Fatalf("Reincarnator called %d times during background resume, want 0", reincarnatorCalls.Load())
	}

	got, err := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
	if err != nil {
		t.Fatalf("GetProjectWorkspaceMigration: %v", err)
	}
	if got.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("state = %q, want completed_with_warnings", got.State)
	}
	if got.LeaseOwner != "" || got.LeaseExpiresAt != nil {
		t.Fatalf("lease not cleared: owner=%q expires=%v", got.LeaseOwner, got.LeaseExpiresAt)
	}
	if got.ErrorCode != "reincarnate_requires_user" {
		t.Fatalf("ErrorCode = %q, want reincarnate_requires_user", got.ErrorCode)
	}
	if !strings.Contains(got.ErrorDetail, "POST") || !strings.Contains(got.ErrorDetail, "/reincarnate") {
		t.Fatalf("ErrorDetail = %q, want guidance referencing POST .../{mid}/reincarnate", got.ErrorDetail)
	}
}

func TestReconcile_LocalBackendMovingFinalizeMoveSkipsUnauthenticatedBatch(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, true)
	svc := newTestService(ms, paths, nil)

	// Seed agent state under Source/.scion/agents/alpha before simulating a
	// crash right after os.Rename (before FinalizeMove copied .scion back).
	agentStateDir := filepath.Join(paths.Source, ".scion", "agents", "alpha", "home")
	if err := os.MkdirAll(agentStateDir, 0o755); err != nil {
		t.Fatalf("mkdir agentStateDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentStateDir, "state.txt"), []byte("live-agent-state"), 0o644); err != nil {
		t.Fatalf("write state.txt: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Dest), 0o755); err != nil {
		t.Fatalf("mkdir dest parent: %v", err)
	}
	if err := os.Rename(paths.Source, paths.Dest); err != nil {
		t.Fatalf("rename source->dest: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	expiredAt := now.Add(-time.Minute)
	mig := &store.ProjectWorkspaceMigration{
		ID:               "m-resume-local-finalize",
		ProjectID:        proj.ID,
		FromMode:         string(store.SharingModeSharedPlain),
		ToMode:           string(store.SharingModeClonePerAgent),
		GitRemote:        "https://github.com/org/repo",
		DefaultBranch:    "main",
		PreserveAs:       DefaultPreserveAs,
		State:            store.WorkspaceMigrationStateMoving,
		Step:             store.WorkspaceMigrationStateMoving,
		ReincarnateScope: ReincarnateScopeRunning,
		LeaseOwner:       "crashed-hub",
		LeaseExpiresAt:   &expiredAt,
	}
	if err := ms.CreateProjectWorkspaceMigration(ctx, mig); err != nil {
		t.Fatalf("seed migration: %v", err)
	}
	ms.agents["a1"] = &store.Agent{
		ID:        "a1",
		Slug:      "alpha",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "docker",
		StartedAt: now.Add(-time.Hour),
	}

	var reincarnatorCalls atomic.Int32
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, _ store.Agent, _ string) ReincarnateResult {
			reincarnatorCalls.Add(1)
			return ReincarnateResult{Outcome: store.WorkspaceMigrationReincarnationOutcomeFailed, Detail: "Unauthorized"}
		},
	}

	n, err := svc.Reconcile(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconcile = (%d, %v), want (1, nil)", n, err)
	}
	if reincarnatorCalls.Load() != 0 {
		t.Fatalf("Reincarnator called %d times during FinalizeMove roll-forward, want 0", reincarnatorCalls.Load())
	}

	// Verify FinalizeMove ran: .scion/agents/alpha moved back to Source, Dest/.scion/agents left empty.
	data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", "alpha", "home", "state.txt"))
	if err != nil || string(data) != "live-agent-state" {
		t.Fatalf("Source agent state = (%q, %v), want live-agent-state", string(data), err)
	}
	destAgents, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
	if err != nil || len(destAgents) != 0 {
		t.Fatalf("Dest/.scion/agents = (%v, %v), want empty dir", destAgents, err)
	}

	got, err := ms.GetProjectWorkspaceMigration(ctx, mig.ID)
	if err != nil {
		t.Fatalf("GetProjectWorkspaceMigration: %v", err)
	}
	if got.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("state = %q, want completed_with_warnings", got.State)
	}
	if got.LeaseOwner != "" || got.LeaseExpiresAt != nil {
		t.Fatalf("lease not cleared: owner=%q expires=%v", got.LeaseOwner, got.LeaseExpiresAt)
	}
	if got.ErrorCode != "reincarnate_requires_user" {
		t.Fatalf("ErrorCode = %q, want reincarnate_requires_user", got.ErrorCode)
	}
}

func TestService_BatchReincarnate_LocalBackendCopyAndLeaveWithRunningDocker(t *testing.T) {
	ctx := context.Background()
	ms, proj, paths := setupFixture(t, true)
	svc := newTestService(ms, paths, nil)
	svc.deps.SyncExecution = true
	svc.deps.SupportedRunningRuntimes = SupportedRunningRuntimesForStorage(nil)

	agentStateDir := filepath.Join(paths.Source, ".scion", "agents", "alpha", "home")
	if err := os.MkdirAll(agentStateDir, 0o755); err != nil {
		t.Fatalf("mkdir agentStateDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentStateDir, "state.txt"), []byte("agent-home-data"), 0o644); err != nil {
		t.Fatalf("write state.txt: %v", err)
	}

	fixedNow := time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC)
	svc.deps.Now = func() time.Time { return fixedNow }
	ms.agents["a1"] = &store.Agent{
		ID:              "a1",
		Slug:            "alpha",
		ProjectID:       proj.ID,
		Phase:           string(state.PhaseRunning),
		Runtime:         "docker",
		RuntimeBrokerID: "broker-local",
		StartedAt:       fixedNow.Add(-time.Hour),
	}

	// Non-Linux BrokerOS must still block preflight even when reincarnate=running is requested.
	svc.deps.BrokerOS = func(string) string { return "darwin" }
	resDarwin, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if !errors.Is(err, ErrPreflightBlocked) {
		t.Fatalf("Start on darwin broker err = %v, want ErrPreflightBlocked", err)
	}
	if resDarwin.Preflight.BlockCode != CheckRunningUnsupportedRuntime {
		t.Fatalf("darwin BlockCode = %q, want %q", resDarwin.Preflight.BlockCode, CheckRunningUnsupportedRuntime)
	}

	// On Linux co-located broker, migration proceeds, .scion/agents/* stays in Source,
	// Dest preserves workspace with empty Dest/.scion/agents, and alpha is reincarnated.
	svc.deps.BrokerOS = func(string) string { return "linux" }
	var capturedHandoff string
	svc.deps.Reincarnator = &fakeReincarnator{
		fn: func(_ context.Context, ag store.Agent, handoff string) ReincarnateResult {
			capturedHandoff = handoff
			return ReincarnateResult{
				ReincarnationID: "r-local-" + ag.ID,
				Outcome:         store.WorkspaceMigrationReincarnationOutcomeCompleted,
			}
		},
	}

	resLinux, err := svc.Start(ctx, proj, "user-1", Request{
		TargetMode:  "clone-per-agent",
		GitRemote:   "https://github.com/org/repo",
		Reincarnate: ReincarnateScopeRunning,
	})
	if err != nil {
		t.Fatalf("Start on linux local backend: %v", err)
	}
	if resLinux.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("state = %q, want completed (error=%s: %s)", resLinux.Migration.State, resLinux.Migration.ErrorCode, resLinux.Migration.ErrorDetail)
	}
	if capturedHandoff != HandoffNote(DefaultPreserveAs, "alpha") {
		t.Fatalf("handoff = %q, want %q", capturedHandoff, HandoffNote(DefaultPreserveAs, "alpha"))
	}
	data, err := os.ReadFile(filepath.Join(paths.Source, ".scion", "agents", "alpha", "home", "state.txt"))
	if err != nil || string(data) != "agent-home-data" {
		t.Fatalf("Source agent state = (%q, %v), want agent-home-data", string(data), err)
	}
	destAgents, err := os.ReadDir(filepath.Join(paths.Dest, ".scion", "agents"))
	if err != nil || len(destAgents) != 0 {
		t.Fatalf("Dest/.scion/agents = (%v, %v), want empty dir", destAgents, err)
	}
	preserved, err := os.ReadFile(filepath.Join(paths.Dest, "hello.txt"))
	if err != nil || string(preserved) != "hello world" {
		t.Fatalf("Dest/hello.txt = (%q, %v), want hello world", string(preserved), err)
	}
}
