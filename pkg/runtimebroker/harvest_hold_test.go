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
	"errors"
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
		if csf, _ := errBody.Error.Details["container_stop_failed"].(bool); csf {
			t.Fatalf("container_stop_failed should not be true when StopTarget succeeds")
		}
		if mgr.stopTargetCalls != 1 {
			t.Fatalf("StopTarget called %d times, want 1 before 409 harvest_not_run (O2)", mgr.stopTargetCalls)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when no harvest engine is resolvable", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after 409 harvest_not_run: %v", err)
		}
	})

	t.Run("no harvest engine with StopTarget failure reports container_stop_failed in 409 details (O2)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-stopfail", projID)

		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt:      rt,
			stopErr: errors.New("docker daemon unreachable"),
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-stopfail",
				ContainerID: "cid-hold-stopfail",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-stopfail",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-stopfail?projectId="+projID+"&agentId="+agentUUID+"&runId=run-stopfail&deleteFiles=true&captureHold=true&projectPath="+projDir,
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
		if csf, _ := errBody.Error.Details["container_stop_failed"].(bool); !csf {
			t.Fatalf("container_stop_failed = %v, want true when StopTarget failed (details=%+v)", errBody.Error.Details["container_stop_failed"], errBody.Error.Details)
		}
		if mgr.stopTargetCalls != 1 {
			t.Fatalf("StopTarget called %d times, want 1", mgr.stopTargetCalls)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact: %v", err)
		}
	})

	t.Run("post-round accounting failure sets PendingUnknown and holds under captureHold (O4)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not prevent root reads")
		}
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-acctfail", projID)
		artifactPath := filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")
		// Make the tracked artifact unreadable so both the round and post-round
		// PendingBytesForTrackedChecked fail to open it (non-NotExist error),
		// exercising PendingUnknown=true on post-round accounting failure.
		if err := os.Chmod(artifactPath, 0o000); err != nil {
			t.Fatalf("chmod 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(artifactPath, 0o600) })

		fakeHub := &failingHoldFakeHub{}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-acctfail",
				ContainerID: "cid-hold-acctfail",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-acctfail",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-acctfail?projectId="+projID+"&agentId="+agentUUID+"&runId=run-acctfail&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending when post-round accounting fails (body=%s)", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte(api.BrokerErrCodeCapturePending)) {
			t.Fatalf("expected capture_pending body, got %s", rec.Body.String())
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when post-round accounting is incomplete", mgr.deleteTargetCalls)
		}
	})

	t.Run("tracked artifact whose parent directory was removed proceeds with 204 under captureHold (O4)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-rmparent", projID)
		// Remove the tracked artifact's parent directory ("p"). The harvest
		// round skips the missing artifact cleanly; post-round accounting
		// (PendingBytesForTrackedChecked) must unwrap openArtifactNoFollow's
		// fmt-wrapped ENOENT and treat it as not incomplete so delete proceeds.
		if err := os.RemoveAll(filepath.Join(homeDir, ".claude", "projects", "p")); err != nil {
			t.Fatalf("remove parent dir: %v", err)
		}

		fakeHub := &failingHoldFakeHub{}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-rmparent",
				ContainerID: "cid-hold-rmparent",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-rmparent",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-rmparent?projectId="+projID+"&agentId="+agentUUID+"&runId=run-rmparent&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204 when tracked artifact parent dir was removed (body=%s)", rec.Code, rec.Body.String())
		}
		if mgr.deleteTargetCalls != 1 {
			t.Fatalf("DeleteTarget called %d times, want 1", mgr.deleteTargetCalls)
		}
	})

	t.Run("fence already past notAfter within skew skips StopTarget and reports container_stop_failed (O2 nit)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-pastfence", projID)

		now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-pastfence",
				ContainerID: "cid-hold-pastfence",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-pastfence",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1", DeleteClock: func() time.Time { return now }}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		// notAfter is now-1s: already elapsed (remaining <= 0), still within the
		// 5s deleteNotAfterSkew so refuseStaleDelete does not trigger, and
		// harvest_not_run must skip StopTarget rather than running past the fence.
		notAfter := now.Add(-1 * time.Second).Format(time.RFC3339)
		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-pastfence?projectId="+projID+"&agentId="+agentUUID+"&runId=run-pastfence&deleteFiles=true&captureHold=true&projectPath="+projDir+"&notAfter="+notAfter,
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
		if csf, _ := errBody.Error.Details["container_stop_failed"].(bool); !csf {
			t.Fatalf("container_stop_failed = %v, want true when StopTarget was skipped past fence", errBody.Error.Details["container_stop_failed"])
		}
		if mgr.stopTargetCalls != 0 {
			t.Fatalf("StopTarget called %d times, want 0 when notAfter fence already elapsed", mgr.stopTargetCalls)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact: %v", err)
		}
	})

	t.Run("softDelete with deleteFiles=true (retain_files=false) holds with 409 capture_pending (R1)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-soft-rm", projID)

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-soft-rm",
				ContainerID: "cid-hold-soft-rm",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-soft-rm",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-soft-rm?projectId="+projID+"&agentId="+agentUUID+"&runId=run-soft-rm&deleteFiles=true&softDelete=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending for softDelete with deleteFiles=true (body=%s)", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte(api.BrokerErrCodeCapturePending)) {
			t.Fatalf("expected capture_pending body, got %s", rec.Body.String())
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when softDelete+deleteFiles=true is held", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after 409 on softDelete+deleteFiles=true: %v", err)
		}
	})

	t.Run("rep != nil with StopTarget failure reports container_stop_failed in 409 details (O2)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-rep-stopfail", projID)

		fakeHub := &failingHoldFakeHub{
			failPrepare: &harvest.HTTPError{Operation: "prepare", StatusCode: http.StatusServiceUnavailable, Code: "unavailable"},
		}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt:      rt,
			stopErr: errors.New("docker stop timed out"),
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-rep-stopfail",
				ContainerID: "cid-hold-rep-stopfail",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-rep-stopfail",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-rep-stopfail?projectId="+projID+"&agentId="+agentUUID+"&runId=run-rep-stopfail&deleteFiles=true&captureHold=true&projectPath="+projDir,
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
		if csf, _ := errBody.Error.Details["container_stop_failed"].(bool); !csf {
			t.Fatalf("container_stop_failed = %v, want true when pre-harvest StopTarget failed (details=%+v)", errBody.Error.Details["container_stop_failed"], errBody.Error.Details)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact: %v", err)
		}
	})

	t.Run("missing_run_id with unreadable tracked artifact sets PendingUnknown and holds under captureHold (O3)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not prevent root reads")
		}
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-missing-runid", projID)
		artifactPath := filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")
		if err := os.Chmod(artifactPath, 0o000); err != nil {
			t.Fatalf("chmod 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(artifactPath, 0o600) })

		fakeHub := &failingHoldFakeHub{}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-missing-runid",
				ContainerID: "cid-hold-missing-runid",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-missing-runid?projectId="+projID+"&agentId="+agentUUID+"&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending on missing_run_id with incomplete accounting (body=%s)", rec.Code, rec.Body.String())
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
		if ec, _ := errBody.Error.Details["error_code"].(string); ec != harvest.ErrCodeMissingRunID {
			t.Fatalf("error_code = %q, want %q", ec, harvest.ErrCodeMissingRunID)
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when missing_run_id has PendingUnknown", mgr.deleteTargetCalls)
		}
	})

	t.Run("unknown pending from LoadState failure holds under captureHold (O5)", func(t *testing.T) {
		agentUUID := api.NewUUID()
		projID := api.NewUUID()
		projDir, _, homeDir, _ := setupHarvestTestAgentHome(t, "ag-hold-badstate", projID)
		// Corrupt state.json so shipper.LoadState fails with PendingUnknown=true.
		statePath := filepath.Join(homeDir, ".scion", "trajectory-shipper", "state.json")
		if err := os.WriteFile(statePath, []byte("{corrupt-json"), 0o600); err != nil {
			t.Fatalf("corrupt state.json: %v", err)
		}

		fakeHub := &failingHoldFakeHub{}
		rt := scionrt.NewDockerRuntime()
		mgr := &harvestHandlerManager{
			rt: rt,
			listAgents: []api.AgentInfo{{
				Name:        "ag-hold-badstate",
				ContainerID: "cid-hold-badstate",
				ProjectID:   projID,
				ProjectPath: projDir,
				RunID:       "run-badstate",
				Labels:      map[string]string{api.LabelAgentID: agentUUID},
			}},
		}
		srv := New(ServerConfig{BrokerID: "b1"}, mgr, rt, config.RuntimeBuildRecord{})
		srv.SetHarvestEngine(harvest.New(harvest.Config{Hub: fakeHub, HubID: "hub-1"}))

		req := httptest.NewRequest(
			http.MethodDelete,
			"/api/v1/agents/ag-hold-badstate?projectId="+projID+"&agentId="+agentUUID+"&runId=run-badstate&deleteFiles=true&captureHold=true&projectPath="+projDir,
			nil,
		)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 capture_pending on LoadState failure (body=%s)", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte(api.BrokerErrCodeCapturePending)) {
			t.Fatalf("expected capture_pending body, got %s", rec.Body.String())
		}
		if mgr.deleteTargetCalls != 0 {
			t.Fatalf("DeleteTarget called %d times, want 0 when pending bytes unknown", mgr.deleteTargetCalls)
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects", "p", "s.jsonl")); err != nil {
			t.Fatalf("files must remain intact after LoadState failure hold: %v", err)
		}
	})
}

// TestShouldHoldPreDelete_DecisionTable exhaustively verifies the P6.2 H2
// custody-hold decision matrix across trajectory outcome × usage outcome ×
// error class (none, transient, permanent, unknown_pending, usage_rejected,
// hub_mismatch, mixed per-part failures) × delete mode (hard, purge, soft,
// localOnly, nil_report, fence_expired).
func TestShouldHoldPreDelete_DecisionTable(t *testing.T) {
	type deleteMode string
	const (
		modeHard         deleteMode = "hard"
		modePurge        deleteMode = "purge"
		modeSoft         deleteMode = "soft"
		modeLocalOnly    deleteMode = "localOnly"
		modeNilReport    deleteMode = "nil_report"
		modeFenceExpired deleteMode = "fence_expired"
	)

	// evalMode mirrors deleteAgentFenced's exact gating around shouldHoldPreDelete:
	//   - soft / localOnly never hold;
	//   - fence_expired returns 409 stale_dispatch before shouldHoldPreDelete;
	//   - nil_report passes rep=nil into shouldHoldPreDelete (409 harvest_not_run);
	//   - hard / purge pass rep into shouldHoldPreDelete.
	evalMode := func(mode deleteMode, rep *harvest.Report) string {
		switch mode {
		case modeSoft, modeLocalOnly:
			return "proceed"
		case modeFenceExpired:
			return "409_stale_dispatch"
		case modeNilReport:
			if shouldHoldPreDelete(nil) {
				return "409_capture_pending"
			}
			return "proceed"
		case modeHard, modePurge:
			if shouldHoldPreDelete(rep) {
				return "409_capture_pending"
			}
			return "proceed"
		default:
			t.Fatalf("unknown mode %q", mode)
			return ""
		}
	}

	type scenario struct {
		name string
		rep  *harvest.Report
		want string // expected outcome for hard & purge modes
	}

	scenarios := []scenario{
		// Clean / terminal outcomes -> proceed
		{
			name: "complete: traj=shipped usage=drained err=none",
			rep:  &harvest.Report{Outcome: harvest.OutcomeComplete, Trajectory: harvest.TrajectoryShipped, Usage: harvest.UsageDrained},
			want: "proceed",
		},
		{
			name: "nothing_pending: traj=nothing_pending usage=nothing_pending err=none",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryNothingPending, Usage: harvest.UsageNothingPending},
			want: "proceed",
		},
		{
			name: "unavailable: runtime home unreadable -> proceed",
			rep:  &harvest.Report{Outcome: harvest.OutcomeUnavailable, Trajectory: harvest.TrajectorySkipped, Usage: harvest.UsageSkipped, ErrorCode: harvest.ErrCodeHomeUnreadable},
			want: "proceed",
		},
		{
			name: "traj=no_state usage=no_outbox err=none",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryNoState, Usage: harvest.UsageNoOutbox},
			want: "proceed",
		},
		{
			name: "traj=capture_refused usage=nothing_pending err=none",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectoryCaptureRefused, Usage: harvest.UsageNothingPending},
			want: "proceed",
		},
		{
			name: "traj=skipped usage=nothing_pending err=none",
			rep:  &harvest.Report{Outcome: harvest.OutcomeNothingPending, Trajectory: harvest.TrajectorySkipped, Usage: harvest.UsageNothingPending},
			want: "proceed",
		},

		// Trajectory error classes (usage clean)
		{
			name: "traj=error transient(hub_unavailable) pending>0 usage=no_outbox -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNoOutbox,
				PendingBytes: 1024, ErrorCode: harvest.ErrCodeHubUnavailable, TrajectoryErrorCode: harvest.ErrCodeHubUnavailable,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=error transient(lock_timeout) pending=0 usage=no_outbox -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNoOutbox,
				PendingBytes: 0, ErrorCode: harvest.ErrCodeLockTimeout, TrajectoryErrorCode: harvest.ErrCodeLockTimeout,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=error transient(deadline) pending=0 usage=nothing_pending -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNothingPending,
				PendingBytes: 0, ErrorCode: harvest.ErrCodeDeadline, TrajectoryErrorCode: harvest.ErrCodeDeadline,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=error permanent(uid_mismatch) pending>0 usage=no_outbox -> hold (amended H2)",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNoOutbox,
				PendingBytes: 512, ErrorCode: harvest.ErrCodeUIDMismatch, TrajectoryErrorCode: harvest.ErrCodeUIDMismatch,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=error permanent(uid_mismatch) pending=0 known usage=no_outbox -> proceed",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNoOutbox,
				PendingBytes: 0, ErrorCode: harvest.ErrCodeUIDMismatch, TrajectoryErrorCode: harvest.ErrCodeUIDMismatch,
			},
			want: "proceed",
		},
		{
			name: "traj=error permanent(home_unreadable) pending_unknown=true usage=no_outbox -> hold (O5)",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageNoOutbox,
				PendingBytes: 0, PendingUnknown: true, ErrorCode: harvest.ErrCodeHomeUnreadable, TrajectoryErrorCode: harvest.ErrCodeHomeUnreadable,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=error permanent(missing_run_id) pending>0 usage=drained -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomePartial, Trajectory: harvest.TrajectoryError, Usage: harvest.UsageDrained,
				PendingBytes: 256, ErrorCode: harvest.ErrCodeMissingRunID, TrajectoryErrorCode: harvest.ErrCodeMissingRunID,
			},
			want: "409_capture_pending",
		},

		// Usage error classes (trajectory clean/ignored)
		{
			name: "traj=no_state usage=error transient(hub_unavailable) events>0 -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryNoState, Usage: harvest.UsageError,
				UsageEventsPending: 4, ErrorCode: harvest.ErrCodeHubUnavailable, UsageErrorCode: harvest.ErrCodeHubUnavailable,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=nothing_pending usage=error transient(lock_timeout) events=0 -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryNothingPending, Usage: harvest.UsageError,
				UsageEventsPending: 0, ErrorCode: harvest.ErrCodeLockTimeout, UsageErrorCode: harvest.ErrCodeLockTimeout,
			},
			want: "409_capture_pending",
		},
		{
			name: "traj=shipped usage=skipped hub_mismatch events>0 -> proceed",
			rep: &harvest.Report{
				Outcome: harvest.OutcomePartial, Trajectory: harvest.TrajectoryShipped, Usage: harvest.UsageSkipped,
				PendingBytes: 0, UsageEventsPending: 5, ErrorCode: harvest.ErrCodeHubMismatch, UsageErrorCode: harvest.ErrCodeHubMismatch,
			},
			want: "proceed",
		},
		{
			name: "traj=nothing_pending usage=error usage_rejected events=0 -> proceed",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryNothingPending, Usage: harvest.UsageError,
				UsageEventsPending: 0, ErrorCode: harvest.ErrCodeUsageRejected, UsageErrorCode: harvest.ErrCodeUsageRejected,
			},
			want: "proceed",
		},
		{
			name: "traj=nothing_pending usage=error permanent(uid_mismatch) events>0 -> hold",
			rep: &harvest.Report{
				Outcome: harvest.OutcomeFailed, Trajectory: harvest.TrajectoryNothingPending, Usage: harvest.UsageError,
				UsageEventsPending: 2, ErrorCode: harvest.ErrCodeUIDMismatch, UsageErrorCode: harvest.ErrCodeUIDMismatch,
			},
			want: "409_capture_pending",
		},

		// Mixed per-part error combinations (O1)
		{
			name: "mixed O1: traj=error permanent(uid_mismatch) pending=0 + usage=error transient(lock_timeout) events=0 -> hold",
			rep: &harvest.Report{
				Outcome:             harvest.OutcomeFailed,
				Trajectory:          harvest.TrajectoryError,
				Usage:               harvest.UsageError,
				PendingBytes:        0,
				UsageEventsPending:  0,
				ErrorCode:           harvest.ErrCodeUIDMismatch, // errCodes[0] is trajectory's permanent code
				TrajectoryErrorCode: harvest.ErrCodeUIDMismatch,
				UsageErrorCode:      harvest.ErrCodeLockTimeout,
			},
			want: "409_capture_pending",
		},
		{
			name: "mixed O1: traj=error transient(hub_unavailable) pending>0 + usage=error usage_rejected -> hold",
			rep: &harvest.Report{
				Outcome:             harvest.OutcomeFailed,
				Trajectory:          harvest.TrajectoryError,
				Usage:               harvest.UsageError,
				PendingBytes:        128,
				UsageEventsPending:  0,
				ErrorCode:           harvest.ErrCodeHubUnavailable,
				TrajectoryErrorCode: harvest.ErrCodeHubUnavailable,
				UsageErrorCode:      harvest.ErrCodeUsageRejected,
			},
			want: "409_capture_pending",
		},
		{
			name: "mixed: traj=error pending>0 + usage=skipped hub_mismatch -> hold",
			rep: &harvest.Report{
				Outcome:             harvest.OutcomePartial,
				Trajectory:          harvest.TrajectoryError,
				Usage:               harvest.UsageSkipped,
				PendingBytes:        256,
				UsageEventsPending:  5,
				ErrorCode:           harvest.ErrCodeHubUnavailable,
				TrajectoryErrorCode: harvest.ErrCodeHubUnavailable,
				UsageErrorCode:      harvest.ErrCodeHubMismatch,
			},
			want: "409_capture_pending",
		},
		{
			name: "mixed: traj=error permanent(segment_conflict) pending=0 + usage=error usage_rejected -> proceed",
			rep: &harvest.Report{
				Outcome:             harvest.OutcomeFailed,
				Trajectory:          harvest.TrajectoryError,
				Usage:               harvest.UsageError,
				PendingBytes:        0,
				UsageEventsPending:  0,
				ErrorCode:           harvest.ErrCodeSegmentConflict,
				TrajectoryErrorCode: harvest.ErrCodeSegmentConflict,
				UsageErrorCode:      harvest.ErrCodeUsageRejected,
			},
			want: "proceed",
		},
	}

	modes := []deleteMode{modeHard, modePurge, modeSoft, modeLocalOnly, modeNilReport, modeFenceExpired}
	for _, sc := range scenarios {
		for _, mode := range modes {
			want := sc.want
			switch mode {
			case modeSoft, modeLocalOnly:
				want = "proceed"
			case modeNilReport:
				want = "409_capture_pending"
			case modeFenceExpired:
				want = "409_stale_dispatch"
			}
			t.Run(string(mode)+"/"+sc.name, func(t *testing.T) {
				if got := evalMode(mode, sc.rep); got != want {
					t.Fatalf("mode=%s scenario=%q: got %s, want %s", mode, sc.name, got, want)
				}
			})
		}
	}
}
