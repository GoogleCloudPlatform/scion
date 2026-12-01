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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

type readableMockRuntime struct {
	*scionrt.MockRuntime
}

func (*readableMockRuntime) HomeReadableByBroker() bool { return true }

type seamFakeHub struct {
	mu             sync.Mutex
	reports        []harvest.Report
	segs           int
	usageCalls     int
	preparedRunIDs []string
	prepared       []harvest.PrepareSegmentRequest
	onPrepare      func(ctx context.Context)
}

func (f *seamFakeHub) PrepareTrajectorySegment(ctx context.Context, _ string, req harvest.PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
	if f.onPrepare != nil {
		f.onPrepare(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segs++
	f.preparedRunIDs = append(f.preparedRunIDs, req.RunID)
	f.prepared = append(f.prepared, req)
	return &telemetrycontract.TrajectorySegmentPrepareResponse{
		SegmentID: "seg-1",
		State:     telemetrycontract.TrajectorySegmentStateCommitted,
	}, nil
}

func (f *seamFakeHub) UploadTrajectorySegment(_ context.Context, _ telemetrycontract.TrajectorySegmentUploadInstruction, _ []byte) error {
	return nil
}

func (f *seamFakeHub) CommitTrajectorySegment(_ context.Context, _, segID string) (*telemetrycontract.TrajectorySegmentCommitResponse, error) {
	return &telemetrycontract.TrajectorySegmentCommitResponse{
		SegmentID: segID,
		State:     telemetrycontract.TrajectorySegmentStateCommitted,
	}, nil
}

func (f *seamFakeHub) IngestUsageEvents(_ context.Context, _ string, req telemetrycontract.UsageIngestRequest) (*telemetrycontract.UsageIngestResponse, error) {
	f.mu.Lock()
	f.usageCalls++
	f.mu.Unlock()
	return &telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)}, nil
}

func (f *seamFakeHub) ReportTrajectoryHarvest(_ context.Context, _ string, report harvest.Report) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, report)
	return nil
}

func (f *seamFakeHub) reportCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reports)
}

func (f *seamFakeHub) lastReport() harvest.Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reports[len(f.reports)-1]
}

// setupHarvestTestAgentHome creates a project .scion and its broker-mode agent
// home (via config.AgentDirForProject, matching ResolveMoveBundleDirsForRuntime)
// with baselined shipper state and an unshipped claude JSONL line.
func setupHarvestTestAgentHome(t *testing.T, slug, projectID string) (projDir, agentDir, homeDir, sessPath string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	projDir = filepath.Join(t.TempDir(), ".scion")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir projDir: %v", err)
	}
	if projectID != "" {
		if err := os.WriteFile(filepath.Join(projDir, "project-id"), []byte(projectID+"\n"), 0o600); err != nil {
			t.Fatalf("write project-id: %v", err)
		}
	}
	var err error
	agentDir, err = config.AgentDirForProject(projDir, slug, true, projectID)
	if err != nil {
		t.Fatalf("AgentDirForProject: %v", err)
	}
	homeDir = filepath.Join(agentDir, "home")
	sessDir := filepath.Join(homeDir, ".claude", "projects", "p")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness":"claude"}`), 0o600); err != nil {
		t.Fatalf("write scion-agent.json: %v", err)
	}
	sessPath = filepath.Join(sessDir, "s.jsonl")
	if err := os.WriteFile(sessPath, nil, 0o600); err != nil {
		t.Fatalf("create session before baseline: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if err := os.WriteFile(sessPath, []byte("{\"msg\":\"hello\"}\n"), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}
	return projDir, agentDir, homeDir, sessPath
}

func TestPreDeleteAndPreResetHarvestSeams(t *testing.T) {
	projDir, _, _, sessPath := setupHarvestTestAgentHome(t, "ag-1", "proj-1")

	fakeHub := &seamFakeHub{}
	rt := &readableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		},
	}
	mgr := agent.NewManager(rt)
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	// Test pre_delete seam returns Report (P6.2 hook) and ships pending segment.
	dt := &deleteTarget{
		mgr:         mgr,
		name:        "ag-1",
		runID:       "run-1",
		agentID:     "aid-1",
		projectPath: projDir,
		projectID:   "proj-1",
	}
	rep := srv.runPreDeleteHarvest(context.Background(), nil, deleteFence{}, dt, "aid-1", "proj-1", "run-1", projDir)
	if rep == nil {
		t.Fatal("expected non-nil pre_delete Report")
	}
	if rep.Trigger != string(harvest.TriggerPreDelete) || rep.Outcome != harvest.OutcomeComplete || rep.SegmentsCommitted != 1 {
		t.Fatalf("unexpected pre_delete report: %+v", *rep)
	}

	// Test pre_reset seam after appending another line.
	f, err := os.OpenFile(sessPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = f.WriteString("{\"msg\":\"before-reset\"}\n")
	_ = f.Close()

	resetRep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
		ID:        "aid-1",
		Slug:      "ag-1",
		ProjectID: "proj-1",
	}, api.StartOptions{
		Name:        "ag-1",
		RunID:       "run-1",
		ProjectPath: projDir,
	})
	if resetRep == nil {
		t.Fatal("expected non-nil pre_reset Report")
	}
	if resetRep.Trigger != string(harvest.TriggerPreReset) || resetRep.Outcome != harvest.OutcomeComplete || resetRep.SegmentsCommitted != 1 {
		t.Fatalf("unexpected pre_reset report: %+v", *resetRep)
	}
}

// TestPreDeleteHarvest_NonReadableDoesNotStopContainer defeats O3: a delete on
// a non-readable runtime must not issue StopTarget before learning readability.
func TestPreDeleteHarvest_NonReadableDoesNotStopContainer(t *testing.T) {
	stopped := false
	rt := &scionrt.MockRuntime{
		NameFunc: func() string { return "mock" },
		StopFunc: func(_ context.Context, _ scionrt.RunRef) error {
			stopped = true
			return nil
		},
	}
	mgr := agent.NewManager(rt)
	fakeHub := &seamFakeHub{}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	dt := &deleteTarget{
		mgr:         mgr,
		name:        "ag-mock",
		containerID: "cid-1",
		runID:       "run-1",
		agentID:     "aid-1",
		projectID:   "proj-1",
	}
	rep := srv.runPreDeleteHarvest(context.Background(), nil, deleteFence{}, dt, "aid-1", "proj-1", "run-1", "")
	if rep == nil || rep.Outcome != harvest.OutcomeUnavailable {
		t.Fatalf("expected unavailable report, got %+v", rep)
	}
	if stopped {
		t.Fatal("StopTarget must not be called for a non-readable runtime")
	}
}

// harvestHandlerManager is a minimal test manager for handler-level seam tests
// (R1, R4, O1) that exposes a docker runtime and records DeleteTarget /
// Reprovision calls and ordering.
type harvestHandlerManager struct {
	mockManager
	rt                scionrt.Runtime
	mu                sync.Mutex
	events            []string
	listAgents        []api.AgentInfo
	stopErr           error
	stopTargetCalls   int
	deleteTargetCalls int
	reprovisionCalls  int
}

func (m *harvestHandlerManager) managerRuntime() scionrt.Runtime { return m.rt }

func (m *harvestHandlerManager) StopTarget(_ context.Context, _ scionrt.RunRef) error {
	m.mu.Lock()
	m.stopTargetCalls++
	m.events = append(m.events, "stop_target")
	err := m.stopErr
	m.mu.Unlock()
	return err
}

func (m *harvestHandlerManager) List(_ context.Context, _ map[string]string) ([]api.AgentInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.AgentInfo(nil), m.listAgents...), nil
}

func (m *harvestHandlerManager) DeleteTarget(_ context.Context, _ string, _ string, _ scionrt.RunRef, _ bool, _ string, _ bool) (bool, error) {
	m.mu.Lock()
	m.deleteTargetCalls++
	m.events = append(m.events, "delete_target")
	m.mu.Unlock()
	return false, nil
}

func (m *harvestHandlerManager) Reprovision(_ context.Context, _ api.StartOptions) (*api.ScionConfig, error) {
	m.mu.Lock()
	m.reprovisionCalls++
	m.events = append(m.events, "reprovision")
	m.mu.Unlock()
	return &api.ScionConfig{Harness: "claude"}, nil
}

// TestDeleteAgentFenced_NotAfterPassesDuringSlowHarvest defeats R1 and exercises
// the full HTTP deleteAgentFenced handler (O1): when notAfter expires while a
// slow pre_delete harvest is running, the broker must return 409 stale_dispatch
// and leave DeleteTarget uncalled and agent files intact.
func TestDeleteAgentFenced_NotAfterPassesDuringSlowHarvest(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-fence", projID)

	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curTime := now
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	fakeHub := &seamFakeHub{
		onPrepare: func(ctx context.Context) {
			// Advance the broker clock past notAfter + deleteNotAfterSkew while
			// the harvest is in flight.
			clockMu.Lock()
			curTime = now.Add(30 * time.Second)
			clockMu.Unlock()
		},
	}

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{
		rt: rt,
		listAgents: []api.AgentInfo{
			{
				Name:        "ag-fence",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-fence",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			},
		},
	}
	srv := New(ServerConfig{
		BrokerID:    "b1",
		DeleteClock: getNow,
	}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	notAfter := now.Add(10 * time.Second).Format(time.RFC3339)
	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/ag-fence?projectId="+projID+"&agentId="+agentUUID+"&runId=run-fence&deleteFiles=true&projectPath="+projDir+"&notAfter="+notAfter,
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 stale_dispatch (body=%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("stale_dispatch")) {
		t.Fatalf("expected stale_dispatch error body, got %s", rec.Body.String())
	}
	if mgr.deleteTargetCalls != 0 {
		t.Fatalf("DeleteTarget called %d times, want 0 after stale_dispatch", mgr.deleteTargetCalls)
	}
	if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
		t.Fatalf("agent home files should remain intact after stale_dispatch: %v", err)
	}
}

// TestDeleteAgentFenced_HarvestRunsBeforeDeleteTarget verifies handler-level
// ordering (O1) on a normal non-expired delete.
func TestDeleteAgentFenced_HarvestRunsBeforeDeleteTarget(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-order", projID)

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{
		rt: rt,
		listAgents: []api.AgentInfo{
			{
				Name:        "ag-order",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-order",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			},
		},
	}
	fakeHub := &seamFakeHub{
		onPrepare: func(_ context.Context) {
			mgr.mu.Lock()
			mgr.events = append(mgr.events, "harvest")
			mgr.mu.Unlock()
		},
	}

	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/ag-order?projectId="+projID+"&agentId="+agentUUID+"&runId=run-order&deleteFiles=true&projectPath="+projDir,
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if len(mgr.events) != 2 || mgr.events[0] != "harvest" || mgr.events[1] != "delete_target" {
		t.Fatalf("expected [harvest delete_target], got %v", mgr.events)
	}
}

// TestDeleteAgentFenced_SoftDeleteAndPurgeRetainedHarvestBeforeDeleteTarget
// verifies Pass 4 O5: both softDelete=true and purgeRetained=true (file-only
// retained agent) trigger pre_delete harvest before DeleteTarget.
func TestDeleteAgentFenced_SoftDeleteAndPurgeRetainedHarvestBeforeDeleteTarget(t *testing.T) {
	t.Run("softDelete", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-soft", projID)

		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{
				{
					Name:        "ag-soft",
					ProjectID:   projID,
					ProjectPath: projDir,
					RunID:       "run-soft",
					Labels:      map[string]string{api.LabelAgentID: agentUUID},
				},
			},
		}
		fakeHub := &seamFakeHub{
			onPrepare: func(_ context.Context) {
				mgr.mu.Lock()
				mgr.events = append(mgr.events, "harvest")
				mgr.mu.Unlock()
			},
		}

		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-soft?projectId="+projID+"&agentId="+agentUUID+"&runId=run-soft&deleteFiles=false&softDelete=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("softDelete status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(mgr.events) != 2 || mgr.events[0] != "harvest" || mgr.events[1] != "delete_target" {
			t.Fatalf("softDelete expected [harvest delete_target], got %v", mgr.events)
		}
	})

	t.Run("purgeRetained", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-purge", projID)
		// Write a real soft-delete mark so purgeRetained accepts the retained files.
		infoPath := filepath.Join(homeDir, "agent-info.json")
		if err := os.WriteFile(infoPath, []byte(`{"name":"ag-purge","phase":"deleted","deletedAt":"2026-10-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatalf("write soft-delete mark: %v", err)
		}

		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			// No live container: file-only purgeRetained delete.
			listAgents: nil,
		}
		fakeHub := &seamFakeHub{
			onPrepare: func(_ context.Context) {
				mgr.mu.Lock()
				mgr.events = append(mgr.events, "harvest")
				mgr.mu.Unlock()
			},
		}

		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-purge?projectId="+projID+"&agentId="+agentUUID+"&runId=run-purge&deleteFiles=true&purgeRetained=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("purgeRetained status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(mgr.events) != 2 || mgr.events[0] != "harvest" || mgr.events[1] != "delete_target" {
			t.Fatalf("purgeRetained expected [harvest delete_target], got %v", mgr.events)
		}
	})
}

// TestDeleteAgentFenced_LocalOnlySkipsHarvest defeats R4: a localOnly delete
// must never run pre_delete harvest and must leave state.json untouched.
func TestDeleteAgentFenced_LocalOnlySkipsHarvest(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-localonly", projID)

	statePath := shipper.StatePath(homeDir)
	beforeInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state.json: %v", err)
	}

	fakeHub := &seamFakeHub{}
	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{
		rt: rt,
		listAgents: []api.AgentInfo{
			{
				Name:        "ag-localonly",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-lo",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			},
		},
	}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/ag-localonly?projectId="+projID+"&agentId="+agentUUID+"&runId=run-lo&deleteFiles=true&localOnly=true&projectPath="+projDir,
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if fakeHub.reportCount() != 0 || fakeHub.segs != 0 {
		t.Fatalf("localOnly delete must not call Harvest: reports=%d segs=%d", fakeHub.reportCount(), fakeHub.segs)
	}
	afterInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state.json after: %v", err)
	}
	if !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("state.json mtime changed during localOnly delete: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
}

// TestCreateAgent_ReprovisionResetHome_HarvestsBeforeReset exercises the
// createAgent HTTP handler call site for pre_reset harvest (O1).
func TestCreateAgent_ReprovisionResetHome_HarvestsBeforeReset(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-reset", projID)

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{rt: rt}
	fakeHub := &seamFakeHub{
		onPrepare: func(_ context.Context) {
			mgr.mu.Lock()
			mgr.events = append(mgr.events, "harvest")
			mgr.mu.Unlock()
		},
	}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	body, err := json.Marshal(CreateAgentRequest{
		ID:            agentUUID,
		Name:          "ag-reset",
		Slug:          "ag-reset",
		ProjectID:     projID,
		ProjectPath:   projDir,
		ProvisionOnly: true,
		Reprovision:   true,
		ResetHome:     true,
		ResetHomeID:   "reset-1",
		RunID:         "run-reset-1",
		Config:        &CreateAgentConfig{HarnessConfig: "claude"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if len(mgr.events) != 2 || mgr.events[0] != "harvest" || mgr.events[1] != "reprovision" {
		t.Fatalf("expected [harvest reprovision], got %v", mgr.events)
	}
	if fakeHub.reportCount() != 1 || fakeHub.lastReport().Trigger != string(harvest.TriggerPreReset) {
		t.Fatalf("expected 1 pre_reset report, got count=%d", fakeHub.reportCount())
	}
}

// TestCreateAgent_ReprovisionResetHome_NoRunIDResolvesFromHostState defeats R1:
// a Hub-shaped reprovision CreateAgentRequest carries NO RunID; pre_reset must
// resolve the recorded run from broker host state and ship trajectory segments.
func TestCreateAgent_ReprovisionResetHome_NoRunIDResolvesFromHostState(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-reset-norun", projID)

	const recordedRunID = "run-recorded-before-reset"
	if err := agent.RecordRunOwner(agent.RunOwnerTarget{
		ProjectPath:  projDir,
		AgentName:    "ag-reset-norun",
		HubProjectID: projID,
	}, recordedRunID); err != nil {
		t.Fatalf("RecordRunOwner: %v", err)
	}

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{rt: rt}
	fakeHub := &seamFakeHub{}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	// Hub-shaped reprovision request: RunID is intentionally omitted ("").
	body, err := json.Marshal(CreateAgentRequest{
		ID:            agentUUID,
		Name:          "ag-reset-norun",
		Slug:          "ag-reset-norun",
		ProjectID:     projID,
		ProjectPath:   projDir,
		ProvisionOnly: true,
		Reprovision:   true,
		ResetHome:     true,
		ResetHomeID:   "reset-2",
		Config:        &CreateAgentConfig{HarnessConfig: "claude"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	fakeHub.mu.Lock()
	runs := append([]string(nil), fakeHub.preparedRunIDs...)
	fakeHub.mu.Unlock()
	if len(runs) != 1 || runs[0] != recordedRunID {
		t.Fatalf("prepared run_ids = %v, want [%s]", runs, recordedRunID)
	}
	if rep := fakeHub.lastReport(); rep.Outcome != harvest.OutcomeComplete || rep.RunID != recordedRunID {
		t.Fatalf("expected outcome=complete run_id=%s, got %+v", recordedRunID, rep)
	}
}

// TestPreDeleteHarvest_EmptyRunIDResolvesFromHostState covers the R1 related
// gap for purgeRetained / file-only deletes when no container or query runId
// is present.
func TestPreDeleteHarvest_EmptyRunIDResolvesFromHostState(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-purge-norun", projID)

	const recordedRunID = "run-recorded-before-purge"
	if err := agent.RecordRunOwner(agent.RunOwnerTarget{
		ProjectPath:  projDir,
		AgentName:    "ag-purge-norun",
		HubProjectID: projID,
	}, recordedRunID); err != nil {
		t.Fatalf("RecordRunOwner: %v", err)
	}

	fakeHub := &seamFakeHub{}
	rt := &readableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		},
	}
	mgr := agent.NewManager(rt)
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	dt := &deleteTarget{
		mgr:         mgr,
		name:        "ag-purge-norun",
		agentID:     agentUUID,
		projectPath: projDir,
		projectID:   projID,
	}
	rep := srv.runPreDeleteHarvest(context.Background(), nil, deleteFence{}, dt, agentUUID, projID, "", projDir)
	if rep == nil || rep.Outcome != harvest.OutcomeComplete || rep.RunID != recordedRunID {
		t.Fatalf("expected outcome=complete run_id=%s, got %+v", recordedRunID, rep)
	}
}

// TestDeleteAgentFenced_PreDeleteAndDeleteTargetLeaveNoResidue verifies Pass 4
// R1: after pre_delete harvest completes and DeleteTarget removes the agent
// directory, no background harvest recreates files or directories under agentDir.
func TestDeleteAgentFenced_PreDeleteAndDeleteTargetLeaveNoResidue(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, agentDir, homeDir, _ := setupHarvestTestAgentHome(t, "ag-clean-del", projID)

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{
		rt: rt,
		listAgents: []api.AgentInfo{
			{
				Name:        "ag-clean-del",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-clean-del",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			},
		},
	}
	fakeHub := &seamFakeHub{}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/ag-clean-del?projectId="+projID+"&agentId="+agentUUID+"&runId=run-clean-del&deleteFiles=true&projectPath="+projDir,
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	// Simulate DeleteTarget removing the agent directory and verify a subsequent
	// harvest attempt against the removed home creates nothing and leaves no residue.
	if err := os.RemoveAll(agentDir); err != nil {
		t.Fatalf("RemoveAll(agentDir): %v", err)
	}
	repAfter := srv.getHarvestEngine().Harvest(context.Background(), harvest.Target{
		AgentID:      agentUUID,
		Slug:         "ag-clean-del",
		ProjectID:    projID,
		RunID:        "run-clean-del",
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)
	if repAfter.Outcome != harvest.OutcomeUnavailable {
		t.Fatalf("expected outcome=unavailable on removed home, got %+v", repAfter)
	}
	if _, err := os.Stat(agentDir); !os.IsNotExist(err) {
		t.Fatalf("expected no residue at %s after delete, stat err = %v", agentDir, err)
	}
}

// TestDeleteAgentFenced_HarvestDeadlineStillReportsPendingAndDeletesBeforeNotAfter
// defeats Pass 5 F1: a fenced pre_delete whose harvest hits its reserved attempt
// deadline still reports non-zero pending_bytes, oldest_pending_at, and
// usage_events_pending, AND completes the post-harvest fence recheck plus
// DeleteTarget strictly before notAfter.
func TestDeleteAgentFenced_HarvestDeadlineStillReportsPendingAndDeletesBeforeNotAfter(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-f1", projID)
	appendCrashLeftOutboxEvent(t, homeDir, "hub-1", agentUUID, "run-f1")

	baseNow := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	const fenceHarvestBudget = 2 * time.Second
	notAfter := baseNow.Add(deleteHarvestFenceMargin + fenceHarvestBudget)
	var wallStart time.Time
	deleteNow := func() time.Time {
		return baseNow.Add(time.Since(wallStart))
	}

	rt := scionrt.NewDockerRuntime()
	mgr := &harvestHandlerManager{
		rt: rt,
		listAgents: []api.AgentInfo{
			{
				Name:        "ag-f1",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-f1",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			},
		},
	}
	var attemptDL time.Time
	var hasAttemptDL bool
	fakeHub := &seamFakeHub{
		onPrepare: func(ctx context.Context) {
			attemptDL, hasAttemptDL = ctx.Deadline()
			// Block until the reserved harvest attempt context expires.
			<-ctx.Done()
		},
	}

	srv := New(ServerConfig{
		BrokerID:    "b1",
		DeleteClock: deleteNow,
	}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{
		Hub:   fakeHub,
		HubID: "hub-1",
	}))

	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/ag-f1?projectId="+projID+"&agentId="+agentUUID+"&runId=run-f1&deleteFiles=true&projectPath="+projDir+"&notAfter="+notAfter.Format(time.RFC3339Nano),
		nil,
	)
	rec := httptest.NewRecorder()
	wallStart = time.Now()
	srv.Handler().ServeHTTP(rec, req)
	deleteAt := deleteNow()

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if !hasAttemptDL {
		t.Fatalf("expected harvest attempt context to have a fence-derived deadline")
	}
	if maxAttemptDL := wallStart.Add(fenceHarvestBudget); attemptDL.After(maxAttemptDL) {
		t.Fatalf("harvest attempt deadline %v exceeds fence harvest budget %v", attemptDL, maxAttemptDL)
	}
	if mgr.deleteTargetCalls != 1 {
		t.Fatalf("DeleteTarget calls = %d, want 1", mgr.deleteTargetCalls)
	}
	if !deleteAt.Before(notAfter) {
		t.Fatalf("post-harvest fence recheck + DeleteTarget finished at %v, after notAfter %v", deleteAt, notAfter)
	}
	if fakeHub.reportCount() != 1 {
		t.Fatalf("expected 1 harvest report, got %d", fakeHub.reportCount())
	}
	rep := fakeHub.lastReport()
	if rep.Outcome != harvest.OutcomeFailed || rep.ErrorCode != harvest.ErrCodeDeadline {
		t.Fatalf("expected outcome=failed error_code=deadline, got %+v", rep)
	}
	if rep.PendingBytes <= 0 {
		t.Fatalf("expected PendingBytes > 0 after deadline, got %+v", rep)
	}
	if rep.OldestPendingAt == nil || *rep.OldestPendingAt == "" {
		t.Fatalf("expected OldestPendingAt set after deadline, got %+v", rep)
	}
	if rep.UsageEventsPending != 1 {
		t.Fatalf("expected UsageEventsPending == 1 after deadline, got %+v", rep)
	}
}

// newTestHarvestHTTPServer stands up a minimal Hub HTTP stub serving /healthz
// (reporting hubID), usage ingest, trajectory prepare/commit, and harvest report.
func newTestHarvestHTTPServer(t *testing.T, hubID string) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var usageCalls, reportCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "hub_id": hubID})
		case r.Method == http.MethodPost && bytes.HasSuffix([]byte(r.URL.Path), []byte("/usage/events")):
			usageCalls.Add(1)
			var req telemetrycontract.UsageIngestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(telemetrycontract.UsageIngestResponse{Accepted: len(req.Events)})
		case r.Method == http.MethodPost && bytes.HasSuffix([]byte(r.URL.Path), []byte("/trajectory/segments:prepare")):
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
				SegmentID: "seg-1",
				State:     telemetrycontract.TrajectorySegmentStateCommitted,
			})
		case r.Method == http.MethodPost && bytes.HasSuffix([]byte(r.URL.Path), []byte("/trajectory/harvests")):
			reportCalls.Add(1)
			_, _ = io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectoryHarvestReportResponse{Recorded: true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &usageCalls, &reportCalls
}

func appendCrashLeftOutboxEvent(t *testing.T, homeDir, hubID, agentID, runID string) {
	t.Helper()
	ob, err := telemetry.OpenAnalyticsOutbox(telemetry.HubAnalyticsOutboxDirFor(homeDir))
	if err != nil {
		t.Fatalf("OpenAnalyticsOutbox: %v", err)
	}
	if _, err := ob.PinHubID(hubID); err != nil {
		t.Fatalf("PinHubID: %v", err)
	}
	now := time.Now().UTC()
	inTok := int64(15)
	ev := &telemetrycontract.UsageEvent{
		Envelope:            telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, "ev-"+runID, "sciontool/agent/"+agentID, now, now),
		UsageSource:         telemetrycontract.UsageSourceNative,
		SourceKind:          "claude.api_request",
		SourceSchemaVersion: "1",
		SourceEventID:       "rid-" + runID,
		SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
		RunID:               runID,
		Harness:             "claude",
		Model:               "claude-sonnet-4-6",
		ModelSource:         telemetrycontract.ModelSourceEvent,
		Status:              telemetrycontract.StatusSuccess,
		Calls:               1,
		Input:               &inTok,
		InputDerivation:     telemetrycontract.InputDerivationReported,
		TokenStatus:         telemetrycontract.TokenStatusReported,
		MalformedFields:     []string{},
	}
	ev.AgentID = agentID
	if _, err := ob.AppendUsage(ev); err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}
}

// TestHarvest_RemoteBrokerResolvesHubIDViaHealthz defeats R2: a remote broker
// with ColocatedHubID == "" resolves the connected Hub's verified hub_id from
// GET /healthz and drains crash-left staging.jsonl cleanly.
func TestHarvest_RemoteBrokerResolvesHubIDViaHealthz(t *testing.T) {
	remoteHubID := "remote-hub-42"
	hubSrv, usageCalls, reportCalls := newTestHarvestHTTPServer(t, remoteHubID)

	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-remote", projID)
	appendCrashLeftOutboxEvent(t, homeDir, remoteHubID, agentUUID, "run-remote-1")

	hc, err := hubclient.New(hubSrv.URL, hubclient.WithHMACAuth("broker-remote", []byte("secret-key-remote-0123456789abcdef")))
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}

	rt := scionrt.NewDockerRuntime()
	mgr := agent.NewManager(rt)
	// ColocatedHubID is explicitly empty (hosted/remote broker).
	srv := New(ServerConfig{BrokerID: "broker-remote", ColocatedHubID: ""}, mgr, rt, config.RuntimeBuildRecord{})
	srv.hubMu.Lock()
	srv.hubConnections["remote"] = &HubConnection{
		Name:        "remote",
		HubEndpoint: hubSrv.URL,
		BrokerID:    "broker-remote",
		HubClient:   hc,
	}
	srv.hubMu.Unlock()

	dt := &deleteTarget{
		mgr:         mgr,
		name:        "ag-remote",
		runID:       "run-remote-1",
		agentID:     agentUUID,
		projectPath: projDir,
		projectID:   projID,
	}
	rep := srv.runPreDeleteHarvest(context.Background(), nil, deleteFence{}, dt, agentUUID, projID, "run-remote-1", projDir)
	if rep == nil {
		t.Fatal("expected non-nil Report")
	}
	if rep.Outcome != harvest.OutcomeComplete || rep.Usage != harvest.UsageDrained || rep.UsageEventsDrained != 1 {
		t.Fatalf("remote broker usage drain failed: %+v", *rep)
	}
	if usageCalls.Load() != 1 || reportCalls.Load() != 1 {
		t.Fatalf("expected 1 usage call and 1 report call, got usage=%d report=%d", usageCalls.Load(), reportCalls.Load())
	}
}

// TestHarvest_MultiHubRoutingAndReinitialize defeats R3:
// (a) with two HubConnections, a harvest for hub-b hits hub-b (never hub-a);
// (b) after Reinitialize swaps the connection's HubClient, the next harvest
// uses the new client and re-verifies the hub id.
func TestHarvest_MultiHubRoutingAndReinitialize(t *testing.T) {
	hubASrv, usageA, reportA := newTestHarvestHTTPServer(t, "hub-a")
	hubBSrv, usageB, reportB := newTestHarvestHTTPServer(t, "hub-b")
	hubB2Srv, usageB2, reportB2 := newTestHarvestHTTPServer(t, "hub-b-rotated")

	clientA, err := hubclient.New(hubASrv.URL, hubclient.WithHMACAuth("broker-a", []byte("secret-key-a-0123456789abcdefghij")))
	if err != nil {
		t.Fatalf("clientA: %v", err)
	}
	clientB, err := hubclient.New(hubBSrv.URL, hubclient.WithHMACAuth("broker-b", []byte("secret-key-b-0123456789abcdefghij")))
	if err != nil {
		t.Fatalf("clientB: %v", err)
	}

	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-multi", projID)
	appendCrashLeftOutboxEvent(t, homeDir, "hub-b", agentUUID, "run-multi-1")

	rt := scionrt.NewDockerRuntime()
	mgr := agent.NewManager(rt)
	srv := New(ServerConfig{BrokerID: "broker-a"}, mgr, rt, config.RuntimeBuildRecord{})
	connA := &HubConnection{
		Name:        "hub-a",
		HubEndpoint: hubASrv.URL,
		BrokerID:    "broker-a",
		HubClient:   clientA,
	}
	connB := &HubConnection{
		Name:        "hub-b",
		HubEndpoint: hubBSrv.URL,
		BrokerID:    "broker-b",
		HubClient:   clientB,
	}
	srv.hubMu.Lock()
	srv.hubConnections["hub-a"] = connA
	srv.hubConnections["hub-b"] = connB
	srv.hubMu.Unlock()

	// (a) Request carrying X-Scion-Hub-Connection: hub-b routes to hub-b, not hub-a.
	reqB := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/ag-multi", nil)
	reqB.Header.Set("X-Scion-Hub-Connection", "hub-b")
	dt := &deleteTarget{
		mgr:         mgr,
		name:        "ag-multi",
		runID:       "run-multi-1",
		agentID:     agentUUID,
		projectPath: projDir,
		projectID:   projID,
	}
	rep := srv.runPreDeleteHarvest(context.Background(), reqB, deleteFence{}, dt, agentUUID, projID, "run-multi-1", projDir)
	if rep == nil || rep.Outcome != harvest.OutcomeComplete {
		t.Fatalf("hub-b harvest failed: %+v", rep)
	}
	if usageA.Load() != 0 || reportA.Load() != 0 {
		t.Fatalf("hub-a should receive 0 calls, got usage=%d report=%d", usageA.Load(), reportA.Load())
	}
	if usageB.Load() != 1 || reportB.Load() != 1 {
		t.Fatalf("hub-b should receive 1 usage + 1 report call, got usage=%d report=%d", usageB.Load(), reportB.Load())
	}

	// (b) Reinitialize connB with new credentials/endpoint -> next harvest hits hubB2Srv.
	err = connB.Reinitialize(context.Background(), srv, &brokercredentials.BrokerCredentials{
		BrokerID:    "broker-b-new",
		SecretKey:   "c2VjcmV0LWtleS1iMi0wMTIzNDU2Nzg5YWJjZGVmZ2hp",
		HubEndpoint: hubB2Srv.URL,
	})
	if err != nil {
		t.Fatalf("Reinitialize: %v", err)
	}
	rep2 := srv.runPreDeleteHarvest(context.Background(), reqB, deleteFence{}, dt, agentUUID, projID, "run-multi-1", projDir)
	if rep2 == nil || rep2.Outcome != harvest.OutcomeNothingPending {
		t.Fatalf("post-reinit harvest failed: %+v", rep2)
	}
	if reportB2.Load() != 1 {
		t.Fatalf("expected rotated hub-b2 to receive 1 harvest report, got %d (old hub-b reports=%d)", reportB2.Load(), reportB.Load())
	}
	if usageB2.Load() != 0 {
		t.Fatalf("expected 0 duplicate usage calls on replay, got %d", usageB2.Load())
	}
}

// setupVictimAgentHome seeds an agent home at <projDir>/agents/<slug>/home with
// a baselined Claude session containing unshipped trajectory bytes AND a
// non-empty Hub usage outbox, returning snapshots of state.json and staging.jsonl
// so tests can prove neither was modified.
func setupVictimAgentHome(t *testing.T, projDir, slug, hubID, victimAgentID, victimRunID string) (homeDir, statePath, stagingPath string, stateBytes []byte, stateMtime time.Time, stagingBytes []byte) {
	t.Helper()
	agentDir := filepath.Join(projDir, "agents", slug)
	homeDir = filepath.Join(agentDir, "home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir victim homeDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness":"claude"}`), 0o600); err != nil {
		t.Fatalf("write victim scion-agent.json: %v", err)
	}
	sessPath := filepath.Join(homeDir, ".claude", "projects", "p", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(sessPath), 0o755); err != nil {
		t.Fatalf("mkdir victim claude dir: %v", err)
	}
	if err := os.WriteFile(sessPath, []byte("{\"msg\":\"victim-baseline\"}\n"), 0o600); err != nil {
		t.Fatalf("write victim baseline: %v", err)
	}
	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, RunID: victimRunID, Harness: "claude"})
	if err != nil {
		t.Fatalf("shipper.New victim: %v", err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatalf("shipper.Baseline victim: %v", err)
	}
	f, err := os.OpenFile(sessPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open victim sessPath: %v", err)
	}
	if _, err := f.WriteString("{\"msg\":\"victim-unshipped-secret\"}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append victim sessPath: %v", err)
	}
	_ = f.Close()

	appendCrashLeftOutboxEvent(t, homeDir, hubID, victimAgentID, victimRunID)

	statePath = shipper.StatePath(homeDir)
	stateBytes, err = os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read victim state.json: %v", err)
	}
	stInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat victim state.json: %v", err)
	}
	stateMtime = stInfo.ModTime()

	stagingPath = filepath.Join(telemetry.HubAnalyticsOutboxDirFor(homeDir), "staging.jsonl")
	stagingBytes, err = os.ReadFile(stagingPath)
	if err != nil {
		t.Fatalf("read victim staging.jsonl: %v", err)
	}
	return homeDir, statePath, stagingPath, stateBytes, stateMtime, stagingBytes
}

func assertVictimHomeUntouched(t *testing.T, label, statePath, stagingPath string, wantState []byte, wantMtime time.Time, wantStaging []byte) {
	t.Helper()
	gotState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("%s: read state.json after: %v", label, err)
	}
	if !bytes.Equal(gotState, wantState) {
		t.Fatalf("%s: victim state.json was modified!\nbefore=%s\nafter=%s", label, wantState, gotState)
	}
	stInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("%s: stat state.json after: %v", label, err)
	}
	if !stInfo.ModTime().Equal(wantMtime) {
		t.Fatalf("%s: victim state.json mtime changed: before=%v after=%v", label, wantMtime, stInfo.ModTime())
	}
	gotStaging, err := os.ReadFile(stagingPath)
	if err != nil {
		t.Fatalf("%s: victim outbox staging.jsonl missing or unreadable: %v", label, err)
	}
	if !bytes.Equal(gotStaging, wantStaging) {
		t.Fatalf("%s: victim outbox staging.jsonl was modified", label)
	}
}

// TestDeleteAgentFenced_UnresolvedProjectPathDoesNotHarvestOtherAgentHome
// defeats Pass 6 R1: when a soft-delete or hard-delete names a Hub projectId
// but has no resolved projectPath, the broker must NOT fall back to CWD or
// ~/.scion and harvest another agent's home with the same slug; instead it
// reports outcome=unavailable with error_code=home_unresolved and leaves both
// global and CWD victim homes untouched.
func TestDeleteAgentFenced_UnresolvedProjectPathDoesNotHarvestOtherAgentHome(t *testing.T) {
	const slug = "ag-same-slug"
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Victim 1: global ~/.scion/agents/<slug>/home
	globalProjDir := filepath.Join(fakeHome, ".scion")
	_, gStatePath, gStagingPath, gStateBytes, gStateMtime, gStagingBytes := setupVictimAgentHome(
		t, globalProjDir, slug, "hub-1", "victim-global-id", "victim-global-run",
	)

	// Victim 2: broker CWD project <cwd>/.scion/agents/<slug>/home
	cwdRoot := t.TempDir()
	cwdProjDir := filepath.Join(cwdRoot, ".scion")
	_, cStatePath, cStagingPath, cStateBytes, cStateMtime, cStagingBytes := setupVictimAgentHome(
		t, cwdProjDir, slug, "hub-1", "victim-cwd-id", "victim-cwd-run",
	)
	t.Chdir(cwdRoot)

	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name:  "soft_delete_unresolved_project_path",
			query: "deleteFiles=false&softDelete=true",
		},
		{
			name:  "hard_delete_unresolved_project_path",
			query: "deleteFiles=true&softDelete=false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentUUID := api.NewUUID()
			projID := api.NewUUID()
			runID := "run-unresolved-" + tc.name

			fakeHub := &seamFakeHub{}
			rt := scionrt.NewDockerRuntime()
			hm := &harvestHandlerManager{
				rt: rt,
				listAgents: []api.AgentInfo{{
					Name:        slug,
					ContainerID: "cid-unresolved",
					ProjectID:   projID,
					RunID:       runID,
					Labels: map[string]string{
						api.LabelAgentID: agentUUID,
					},
					// ProjectPath intentionally empty (unresolved).
				}},
			}
			srv := New(ServerConfig{BrokerID: "b1"}, hm, rt, config.RuntimeBuildRecord{})
			srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

			req := httptest.NewRequest(
				http.MethodDelete,
				"/api/v1/agents/"+slug+"?projectId="+projID+"&agentId="+agentUUID+"&runId="+runID+"&"+tc.query,
				nil,
			)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204; body=%s", w.Code, w.Body.String())
			}
			if fakeHub.segs != 0 {
				t.Fatalf("expected 0 PrepareTrajectorySegment calls, got %d", fakeHub.segs)
			}
			if fakeHub.usageCalls != 0 {
				t.Fatalf("expected 0 IngestUsageEvents calls, got %d", fakeHub.usageCalls)
			}
			if fakeHub.reportCount() != 1 {
				t.Fatalf("expected 1 harvest report, got %d", fakeHub.reportCount())
			}
			rep := fakeHub.lastReport()
			if rep.Outcome != harvest.OutcomeUnavailable || rep.ErrorCode != harvest.ErrCodeHomeUnresolved {
				t.Fatalf("expected outcome=unavailable error_code=home_unresolved, got %+v", rep)
			}
			if rep.Trajectory != harvest.TrajectorySkipped || rep.Usage != harvest.UsageSkipped {
				t.Fatalf("expected trajectory=skipped usage=skipped, got %+v", rep)
			}

			assertVictimHomeUntouched(t, "global victim", gStatePath, gStagingPath, gStateBytes, gStateMtime, gStagingBytes)
			assertVictimHomeUntouched(t, "cwd victim", cStatePath, cStagingPath, cStateBytes, cStateMtime, cStagingBytes)
		})
	}
}

// TestPreResetHarvest_UnresolvedProjectPathDoesNotHarvestOtherAgentHome
// defeats Pass 6 R1 on the pre_reset seam: when opts.ProjectPath is empty
// while req.ProjectID is set, pre_reset must NOT fall back to CWD or ~/.scion
// and must report outcome=unavailable with error_code=home_unresolved while
// leaving both global and CWD victim homes untouched.
func TestPreResetHarvest_UnresolvedProjectPathDoesNotHarvestOtherAgentHome(t *testing.T) {
	const slug = "ag-reset-victim"
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	globalProjDir := filepath.Join(fakeHome, ".scion")
	_, gStatePath, gStagingPath, gStateBytes, gStateMtime, gStagingBytes := setupVictimAgentHome(
		t, globalProjDir, slug, "hub-1", "victim-global-id", "victim-global-run",
	)

	cwdRoot := t.TempDir()
	cwdProjDir := filepath.Join(cwdRoot, ".scion")
	_, cStatePath, cStagingPath, cStateBytes, cStateMtime, cStagingBytes := setupVictimAgentHome(
		t, cwdProjDir, slug, "hub-1", "victim-cwd-id", "victim-cwd-run",
	)
	t.Chdir(cwdRoot)

	fakeHub := &seamFakeHub{}
	rt := &readableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		},
	}
	mgr := agent.NewManager(rt)
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
		ID:        api.NewUUID(),
		Slug:      slug,
		ProjectID: api.NewUUID(),
	}, api.StartOptions{
		Name:        slug,
		RunID:       "run-reset-unresolved",
		ProjectPath: "", // intentionally unresolved
	})
	if rep == nil {
		t.Fatal("expected non-nil pre_reset Report")
	}
	if rep.Outcome != harvest.OutcomeUnavailable || rep.ErrorCode != harvest.ErrCodeHomeUnresolved {
		t.Fatalf("expected outcome=unavailable error_code=home_unresolved, got %+v", *rep)
	}
	if rep.Trajectory != harvest.TrajectorySkipped || rep.Usage != harvest.UsageSkipped {
		t.Fatalf("expected trajectory=skipped usage=skipped, got %+v", *rep)
	}
	if fakeHub.segs != 0 {
		t.Fatalf("expected 0 PrepareTrajectorySegment calls, got %d", fakeHub.segs)
	}
	if fakeHub.usageCalls != 0 {
		t.Fatalf("expected 0 IngestUsageEvents calls, got %d", fakeHub.usageCalls)
	}

	assertVictimHomeUntouched(t, "global victim", gStatePath, gStagingPath, gStateBytes, gStateMtime, gStagingBytes)
	assertVictimHomeUntouched(t, "cwd victim", cStatePath, cStagingPath, cStateBytes, cStateMtime, cStagingBytes)
}

// TestHarvest_LinkedProjectWithDifferingLocalProjectIDRuns defeats FV-R1:
// linked git projects may legitimately have a local .scion/project-id that
// differs from the Hub project ID. When an explicit projectPath is provided,
// pre_delete and pre_reset harvests must still resolve the home and complete.
func TestHarvest_LinkedProjectWithDifferingLocalProjectIDRuns(t *testing.T) {
	const slug = "ag-linked-diff-id"
	hubProjID := api.NewUUID()
	localProjID := api.NewUUID()
	agentUUID := api.NewUUID()

	projDir, _, _, sessPath := setupHarvestTestAgentHome(t, slug, hubProjID)
	// Overwrite local .scion/project-id with a distinct local UUID (as kept on
	// first link for linked git projects).
	if err := os.WriteFile(filepath.Join(projDir, "project-id"), []byte(localProjID+"\n"), 0o600); err != nil {
		t.Fatalf("write differing local project-id: %v", err)
	}

	fakeHub := &seamFakeHub{}
	rt := &readableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
			ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		},
	}
	mgr := agent.NewManager(rt)
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	// 1. pre_delete harvest completes despite differing local project-id.
	dt := &deleteTarget{
		mgr:         mgr,
		name:        slug,
		runID:       "run-linked-1",
		agentID:     agentUUID,
		projectPath: projDir,
		projectID:   hubProjID,
	}
	rep := srv.runPreDeleteHarvest(context.Background(), nil, deleteFence{}, dt, agentUUID, hubProjID, "run-linked-1", projDir)
	if rep == nil || rep.Outcome != harvest.OutcomeComplete || rep.SegmentsCommitted != 1 {
		t.Fatalf("pre_delete on linked project with differing local project-id failed: %+v", rep)
	}

	// 2. Append another line and verify pre_reset harvest also completes.
	f, err := os.OpenFile(sessPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open sessPath: %v", err)
	}
	if _, err := f.WriteString("{\"msg\":\"linked-pre-reset\"}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append sessPath: %v", err)
	}
	_ = f.Close()

	resetRep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
		ID:        agentUUID,
		Slug:      slug,
		ProjectID: hubProjID,
	}, api.StartOptions{
		Name:        slug,
		RunID:       "run-linked-1",
		ProjectPath: projDir,
	})
	if resetRep == nil || resetRep.Outcome != harvest.OutcomeComplete || resetRep.SegmentsCommitted != 1 {
		t.Fatalf("pre_reset on linked project with differing local project-id failed: %+v", resetRep)
	}
}

func TestPreResetHarvest_QuiescenceCheck(t *testing.T) {
	projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-quiesce", "proj-q")
	fakeHub := &seamFakeHub{}

	t.Run("running_container_skips_with_not_quiescent", func(t *testing.T) {
		rt := &readableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{
						ID:              "aid-q",
						Slug:            "ag-quiesce",
						Name:            "ag-quiesce",
						ProjectID:       "proj-q",
						Phase:           "running",
						ContainerStatus: "Up 2 minutes",
					}}, nil
				},
			},
		}
		mgr := agent.NewManager(rt)
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
			ID:        "aid-q",
			Slug:      "ag-quiesce",
			ProjectID: "proj-q",
		}, api.StartOptions{
			Name:        "ag-quiesce",
			RunID:       "run-q",
			ProjectPath: projDir,
		})
		if rep == nil || rep.Outcome != harvest.OutcomeUnavailable || rep.ErrorCode != harvest.ErrCodeNotQuiescent {
			t.Fatalf("expected not_quiescent skip when container is running, got %+v", rep)
		}
	})

	t.Run("list_error_fails_closed_to_not_quiescent", func(t *testing.T) {
		rt := &readableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					return nil, io.ErrUnexpectedEOF
				},
			},
		}
		mgr := agent.NewManager(rt)
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
			ID:        "aid-q",
			Slug:      "ag-quiesce",
			ProjectID: "proj-q",
		}, api.StartOptions{
			Name:        "ag-quiesce",
			RunID:       "run-q",
			ProjectPath: projDir,
		})
		if rep == nil || rep.Outcome != harvest.OutcomeUnavailable || rep.ErrorCode != harvest.ErrCodeNotQuiescent {
			t.Fatalf("expected not_quiescent fail-closed on mgr.List error, got %+v", rep)
		}
	})

	t.Run("stopped_container_harvests_normally", func(t *testing.T) {
		rt := &readableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{
						ID:              "aid-q",
						Slug:            "ag-quiesce",
						Name:            "ag-quiesce",
						ProjectID:       "proj-q",
						Phase:           "stopped",
						ContainerStatus: "Exited (0) 5 seconds ago",
					}}, nil
				},
			},
		}
		mgr := agent.NewManager(rt)
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
			ID:        "aid-q",
			Slug:      "ag-quiesce",
			ProjectID: "proj-q",
		}, api.StartOptions{
			Name:        "ag-quiesce",
			RunID:       "run-q",
			ProjectPath: projDir,
		})
		if rep == nil || rep.Outcome != harvest.OutcomeComplete || rep.SegmentsCommitted != 1 {
			t.Fatalf("expected stopped container pre_reset harvest to complete, got %+v", rep)
		}
	})

	t.Run("unlabelled_running_container_fails_closed_to_not_quiescent", func(t *testing.T) {
		projDir2, _, _, _ := setupHarvestTestAgentHome(t, "ag-unlabelled", "proj-u")
		rt := &readableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					// Matching slug/name with empty ProjectID and no labels:
					// mirrors Reprovision's refuse-when-in-doubt rule.
					return []api.AgentInfo{{
						Name:            "ag-unlabelled",
						Slug:            "ag-unlabelled",
						Phase:           "running",
						ContainerStatus: "Up 1 minute",
					}}, nil
				},
			},
		}
		mgr := agent.NewManager(rt)
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
			ID:        "aid-u",
			Slug:      "ag-unlabelled",
			ProjectID: "proj-u",
		}, api.StartOptions{
			Name:        "ag-unlabelled",
			RunID:       "run-u",
			ProjectPath: projDir2,
		})
		if rep == nil || rep.Outcome != harvest.OutcomeUnavailable || rep.ErrorCode != harvest.ErrCodeNotQuiescent {
			t.Fatalf("expected unlabelled running container to fail closed with not_quiescent, got %+v", rep)
		}
	})

	t.Run("other_project_running_container_does_not_block", func(t *testing.T) {
		projDir3, _, _, _ := setupHarvestTestAgentHome(t, "ag-shared-slug", "proj-a")
		rt := &readableMockRuntime{
			MockRuntime: &scionrt.MockRuntime{
				NameFunc: func() string { return "docker" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
					return []api.AgentInfo{{
						Name:            "ag-shared-slug",
						Slug:            "ag-shared-slug",
						ProjectID:       "proj-b",
						Phase:           "running",
						ContainerStatus: "Up 3 minutes",
					}}, nil
				},
			},
		}
		mgr := agent.NewManager(rt)
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		rep := srv.runPreResetHarvest(context.Background(), nil, mgr, "docker", CreateAgentRequest{
			ID:        "aid-a",
			Slug:      "ag-shared-slug",
			ProjectID: "proj-a",
		}, api.StartOptions{
			Name:        "ag-shared-slug",
			RunID:       "run-a",
			ProjectPath: projDir3,
		})
		if rep == nil || rep.Outcome != harvest.OutcomeComplete || rep.SegmentsCommitted != 1 {
			t.Fatalf("expected running container in another project not to block pre_reset, got %+v", rep)
		}
	})
}

// TestDeleteAgentFenced_StopFailureSkipsRawCopySnapshot verifies that when
// pre_delete's StopTarget fails and the container is still running, the
// harvest ships tracked JSONL segments but skips raw_copy_tar snapshots so a
// live WAL SQLite database is never raw-copied mid-write.
func TestDeleteAgentFenced_StopFailureSkipsRawCopySnapshot(t *testing.T) {
	agentUUID := api.NewUUID()
	projID := api.NewUUID()
	slug := "ag-stopfail"

	projDir := filepath.Join(t.TempDir(), ".scion")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "project-id"), []byte(projID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agentDir, err := config.AgentDirForProject(projDir, slug, true, projID)
	if err != nil {
		t.Fatalf("AgentDirForProject: %v", err)
	}
	homeDir := filepath.Join(agentDir, "home")
	logRel := ".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl"
	dbRel := ".gemini/antigravity-cli/conversations/conv-1.db"
	logPath := filepath.Join(homeDir, filepath.FromSlash(logRel))
	dbPath := filepath.Join(homeDir, filepath.FromSlash(dbRel))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"harness":"antigravity"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sh, err := shipper.New(shipper.Config{HomeDir: homeDir, Harness: "antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sh.Baseline(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Write both a tracked JSONL log and a tracked changed snapshot DB.
	if err := os.WriteFile(logPath, []byte("{\"msg\":\"jsonl-before-delete\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("live-sqlite-bytes-must-not-rawcopy"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, ok, err := shipper.LoadState(homeDir)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.Artifacts[logRel] = &shipper.ArtifactState{
		NativeRelativePath: logRel,
		ArtifactKind:       shipper.ArtifactKindJSONLAppend,
	}
	st.Artifacts[dbRel] = &shipper.ArtifactState{
		NativeRelativePath: dbRel,
		ArtifactKind:       shipper.ArtifactKindSnapshot,
	}
	if err := shipper.SaveState(homeDir, st); err != nil {
		t.Fatal(err)
	}

	rt := &readableMockRuntime{
		MockRuntime: &scionrt.MockRuntime{
			NameFunc: func() string { return "docker" },
		},
	}
	mgr := &harvestHandlerManager{
		rt:      rt,
		stopErr: io.ErrClosedPipe,
		listAgents: []api.AgentInfo{{
			ID:              agentUUID,
			ContainerID:     "cid-stopfail",
			Name:            slug,
			Slug:            slug,
			ProjectID:       projID,
			ProjectPath:     projDir,
			RunID:           "run-stopfail",
			Phase:           "running",
			ContainerStatus: "Up 5 minutes",
			Labels:          map[string]string{api.LabelAgentID: agentUUID},
		}},
	}
	fakeHub := &seamFakeHub{}
	srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
	srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

	req := httptest.NewRequest(
		http.MethodDelete,
		"/api/v1/agents/"+slug+"?projectId="+projID+"&agentId="+agentUUID+"&runId=run-stopfail&deleteFiles=true&projectPath="+projDir,
		nil,
	)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if mgr.stopTargetCalls == 0 {
		t.Fatal("expected StopTarget to be attempted during pre_delete harvest")
	}

	fakeHub.mu.Lock()
	prepared := append([]harvest.PrepareSegmentRequest(nil), fakeHub.prepared...)
	fakeHub.mu.Unlock()

	if len(prepared) != 1 {
		t.Fatalf("expected exactly 1 prepared segment (JSONL only, snapshot skipped), got %d: %+v", len(prepared), prepared)
	}
	if prepared[0].ArtifactKind != telemetrycontract.TrajectoryArtifactKindJSONLAppend || prepared[0].NativeRelativePath != logRel {
		t.Fatalf("expected JSONL segment %q, got kind=%q path=%q method=%q",
			logRel, prepared[0].ArtifactKind, prepared[0].NativeRelativePath, prepared[0].SnapshotMethod)
	}
}
