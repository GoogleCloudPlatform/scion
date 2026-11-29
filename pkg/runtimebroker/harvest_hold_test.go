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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type failingHoldFakeHub struct {
	seamFakeHub
	failPrepare error
}

func (f *failingHoldFakeHub) PrepareTrajectorySegment(ctx context.Context, agentID string, req harvest.PrepareSegmentRequest) (*telemetrycontract.TrajectorySegmentPrepareResponse, error) {
	if f.failPrepare != nil {
		if f.onPrepare != nil {
			f.onPrepare(ctx)
		}
		return nil, f.failPrepare
	}
	return f.seamFakeHub.PrepareTrajectorySegment(ctx, agentID, req)
}

func TestShouldHoldPreDelete_Matrix(t *testing.T) {
	cases := []struct {
		name string
		rep  *harvest.Report
		want bool
	}{
		{
			name: "nil report holds (harvest_not_run)",
			rep:  nil,
			want: true,
		},
		{
			name: "complete proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeComplete, Trajectory: harvest.TrajectoryShipped, Usage: harvest.UsageDrained},
			want: false,
		},
		{
			name: "nothing_pending proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryNothingPending, Usage: harvest.UsageNothingPending},
			want: false,
		},
		{
			name: "unavailable proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeUnavailable, Trajectory: harvest.TrajectorySkipped, Usage: harvest.UsageSkipped, ErrorCode: harvest.ErrCodeHomeUnreadable},
			want: false,
		},
		{
			name: "trajectory no_state with clean usage proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryNoState, Usage: harvest.UsageNoOutbox},
			want: false,
		},
		{
			name: "trajectory capture_refused proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryCaptureRefused, Usage: harvest.UsageNothingPending},
			want: false,
		},
		{
			name: "trajectory skipped proceeds",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectorySkipped, Usage: harvest.UsageNothingPending},
			want: false,
		},
		{
			name: "usage hub_mismatch only proceeds",
			rep: &harvest.Report{
				Outcome:            harvest.OutcomePartial,
				Trajectory:         harvest.TrajectoryShipped,
				PendingBytes:       0,
				Usage:              harvest.UsageSkipped,
				UsageEventsPending: 5,
				ErrorCode:          harvest.ErrCodeHubMismatch,
			},
			want: false,
		},
		{
			name: "usage hub_mismatch with pending trajectory bytes holds",
			rep: &harvest.Report{
				Outcome:            harvest.OutcomePartial,
				Trajectory:         harvest.TrajectoryError,
				PendingBytes:       256,
				Usage:              harvest.UsageSkipped,
				UsageEventsPending: 5,
				ErrorCode:          harvest.ErrCodeHubMismatch,
			},
			want: true,
		},
		{
			name: "usage_rejected dropped lines proceeds",
			rep: &harvest.Report{
				Outcome:            harvest.OutcomeFailed,
				Trajectory:         harvest.TrajectoryNothingPending,
				PendingBytes:       0,
				Usage:              harvest.UsageError,
				UsageEventsPending: 0,
				ErrorCode:          harvest.ErrCodeUsageRejected,
			},
			want: false,
		},
		{
			name: "failed trajectory hub_unavailable with pending bytes holds",
			rep: &harvest.Report{
				Outcome:      harvest.OutcomeFailed,
				Trajectory:   harvest.TrajectoryError,
				PendingBytes: 1024,
				Usage:        harvest.UsageNoOutbox,
				ErrorCode:    harvest.ErrCodeHubUnavailable,
			},
			want: true,
		},
		{
			name: "failed trajectory lock_timeout holds even with 0 accounted bytes",
			rep: &harvest.Report{
				Outcome:    harvest.OutcomeFailed,
				Trajectory: harvest.TrajectoryError,
				Usage:      harvest.UsageNoOutbox,
				ErrorCode:  harvest.ErrCodeLockTimeout,
			},
			want: true,
		},
		{
			name: "failed trajectory deadline holds",
			rep: &harvest.Report{
				Outcome:    harvest.OutcomeFailed,
				Trajectory: harvest.TrajectoryError,
				Usage:      harvest.UsageError,
				ErrorCode:  harvest.ErrCodeDeadline,
			},
			want: true,
		},
		{
			name: "trajectory no_state but deliverable usage events pending on hub_unavailable holds",
			rep: &harvest.Report{
				Outcome:            harvest.OutcomeFailed,
				Trajectory:         harvest.TrajectoryNoState,
				Usage:              harvest.UsageError,
				UsageEventsPending: 3,
				ErrorCode:          harvest.ErrCodeHubUnavailable,
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldHoldPreDelete(tc.rep); got != tc.want {
				t.Fatalf("shouldHoldPreDelete(%+v) = %v, want %v", tc.rep, got, tc.want)
			}
		})
	}
}

// TestDeleteAgentFenced_CaptureHold_Modes exercises the real deleteAgentFenced
// HTTP handler across every delete mode (hard delete, softDelete, purgeRetained,
// localOnly, and notAfter expiring mid-harvest) per P6.2 H5.
func TestDeleteAgentFenced_CaptureHold_Modes(t *testing.T) {
	t.Run("hard delete holds on transient failure and keeps files intact", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-hard", projID)

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable", Message: "hub down"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-hard",
				ContainerID: "cid-hold-hard",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-hold-1",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-hard?projectId="+projID+"&agentId="+agentUUID+"&runId=run-hold-1&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending (body=%s)", rec.Code, rec.Body.String())
		}
		var errBody struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("unmarshal error body: %v", err)
		}
		if errBody.Error.Code != api.BrokerErrCodeCapturePending {
			t.Fatalf("error.code = %q, want %q", errBody.Error.Code, api.BrokerErrCodeCapturePending)
		}
		if pb, _ := errBody.Error.Details["pending_bytes"].(float64); pb <= 0 {
			t.Fatalf("expected pending_bytes > 0 in details, got %+v", errBody.Error.Details)
		}
		if ec, _ := errBody.Error.Details["error_code"].(string); ec != harvest.ErrCodeHubUnavailable {
			t.Fatalf("error_code = %q, want %q", ec, harvest.ErrCodeHubUnavailable)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when held", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after 409 capture_pending: %v", err)
		}

		// Clear failure and retry: should succeed (204) and call DeleteTarget.
		fakeHub.failPrepare = nil
		req2 := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-hard?projectId="+projID+"&agentId="+agentUUID+"&runId=run-hold-1&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusNoContent {
			t.Fatalf("retry status = %d, want 204 (body=%s)", rec2.Code, rec2.Body.String())
		}
		if mgr.deleteTargetCalls != 1 {
			t.Fatalf("DeleteTarget called %d times, want 1 after harvest succeeded", mgr.deleteTargetCalls)
		}
	})

	t.Run("softDelete never holds even when harvest fails", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-hold-soft", projID)

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-soft",
				ContainerID: "cid-hold-soft",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-soft-1",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-soft?projectId="+projID+"&agentId="+agentUUID+"&runId=run-soft-1&deleteFiles=false&softDelete=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("softDelete status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		if mgr.deleteTargetCalls != 1 {
			t.Fatalf("DeleteTarget called %d times, want 1 on softDelete", mgr.deleteTargetCalls)
		}
	})

	t.Run("purgeRetained holds on transient failure and keeps files intact", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-purge", projID)
		// Mark home/agent-info.json as soft-deleted so retainedPurgeRefusal allows purge.
		infoBytes := []byte(`{"name":"ag-hold-purge","phase":"deleted","deletedAt":"2026-10-01T00:00:00Z"}`)
		if err := os.WriteFile(filepath.Join(homeDir, "agent-info.json"), infoBytes, 0o600); err != nil {
			t.Fatalf("write agent-info.json: %v", err)
		}

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{rt: rt}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-purge?projectId="+projID+"&agentId="+agentUUID+"&purgeRetained=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("purgeRetained status = %d, want 409 capture_pending (body=%s)", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte(api.BrokerErrCodeCapturePending)) {
			t.Fatalf("expected capture_pending body, got %s", rec.Body.String())
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when purgeRetained is held", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("retained files must stay intact after 409 capture_pending: %v", err)
		}
	})

	t.Run("localOnly never harvests and never holds", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, _, _ := setupHarvestTestAgentHome(t, "ag-hold-local", projID)

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-local",
				ContainerID: "cid-hold-local",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-local-1",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-local?projectId="+projID+"&agentId="+agentUUID+"&runId=run-local-1&deleteFiles=true&localOnly=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("localOnly status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		if mgr.deleteTargetCalls != 1 {
			t.Fatalf("DeleteTarget called %d times, want 1 on localOnly", mgr.deleteTargetCalls)
		}
	})

	t.Run("notAfter expiring mid-harvest with captureHold still returns stale_dispatch", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-fence", projID)

		now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		curTime := now
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}
		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		fakeHub.onPrepare = func(context.Context) {
			clockMu.Lock()
			curTime = now.Add(30 * time.Second)
			clockMu.Unlock()
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-fence",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-fence-hold",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1", DeleteClock: getNow}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		notAfter := now.Add(10 * time.Second).Format(time.RFC3339)
		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-fence?projectId="+projID+"&agentId="+agentUUID+"&runId=run-fence-hold&deleteFiles=true&captureHold=true&projectPath="+projDir+"&notAfter="+notAfter,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte("stale_dispatch")) {
			t.Fatalf("expected 409 stale_dispatch, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after stale_dispatch: %v", err)
		}
	})

	t.Run("fence budget exhausted before harvest refuses with 409 harvest_not_run (R1)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-nobudget", projID)

		now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-nobudget",
				ContainerID: "cid-hold-nobudget",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-nobudget",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1", DeleteClock: func() time.Time { return now }}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		// notAfter is now+1s: within [now, now+2s], so fence budget <= 0
		// while refuseStaleDelete does not trigger yet (skew is 5s).
		notAfter := now.Add(1 * time.Second).Format(time.RFC3339)
		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-nobudget?projectId="+projID+"&agentId="+agentUUID+"&runId=run-nobudget&deleteFiles=true&captureHold=true&projectPath="+projDir+"&notAfter="+notAfter,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending (body=%s)", rec.Code, rec.Body.String())
		}
		var errBody struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("unmarshal error body: %v", err)
		}
		if errBody.Error.Code != api.BrokerErrCodeCapturePending {
			t.Fatalf("error.code = %q, want %q", errBody.Error.Code, api.BrokerErrCodeCapturePending)
		}
		if ec, _ := errBody.Error.Details["error_code"].(string); ec != harvest.ErrCodeHarvestNotRun {
			t.Fatalf("error_code = %q, want %q", ec, harvest.ErrCodeHarvestNotRun)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when fence budget exhausted", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after 409 harvest_not_run: %v", err)
		}
	})

	t.Run("no harvest engine or hub client resolvable refuses with 409 harvest_not_run (R1)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-noeng", projID)

		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-noeng",
				ContainerID: "cid-hold-noeng",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-noeng",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		// Intentionally do NOT call SetHarvestEngine and leave hubClient nil.
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-noeng?projectId="+projID+"&agentId="+agentUUID+"&runId=run-noeng&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending (body=%s)", rec.Code, rec.Body.String())
		}
		var errBody struct {
			Error struct {
				Code    string                 `json:"code"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("unmarshal error body: %v", err)
		}
		if errBody.Error.Code != api.BrokerErrCodeCapturePending {
			t.Fatalf("error.code = %q, want %q", errBody.Error.Code, api.BrokerErrCodeCapturePending)
		}
		if ec, _ := errBody.Error.Details["error_code"].(string); ec != harvest.ErrCodeHarvestNotRun {
			t.Fatalf("error_code = %q, want %q", ec, harvest.ErrCodeHarvestNotRun)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when no harvest engine is resolvable", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after 409 harvest_not_run: %v", err)
		}
	})
}
