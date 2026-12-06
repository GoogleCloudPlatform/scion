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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControlPathSweep_MissingBindSourceStickyHoldAndListFailure(t *testing.T) {
	_, outside := controlPathTestHome(t)
	missingDir := filepath.Join(outside, "moved-shared-dir")
	local := func() (bool, error) { return true, nil }

	rt := newSweepRuntime([]api.AgentInfo{
		{
			ContainerID: "cid-legacy",
			Name:        "legacy-agent",
			Slug:        "legacy-agent",
			ProjectID:   "proj-1",
			Phase:       "running",
			Labels:      map[string]string{"scion.name": "legacy-agent", "scion.project_id": "proj-1"},
		},
	}, map[string][]sweepInspect{
		"cid-legacy": {{
			binds: []scionrt.BindMount{
				{Source: outside, Destination: "/workspace"},
				{Source: missingDir, Destination: "/shared"},
			},
			unrecorded:  true,
			daemonLocal: local,
		}},
	})

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	holds := newUnverifiedMountRegistry()
	sw := newControlPathSweeperWithHolds(func() []scionrt.Runtime { return []scionrt.Runtime{rt} }, log, holds)
	sw.markError = func(agentRef) {}

	now := time.Now()
	sw.tick(context.Background(), now)

	// Container must NOT be stopped and must be held unverified.
	assert.Empty(t, rt.stopped)
	entry, held := holds.CheckContainer(rt.Name(), "cid-legacy")
	require.True(t, held)
	assert.Equal(t, []int{1}, entry.MissingIndices)
	assert.NotContains(t, logBuf.String(), missingDir, "transition log must not leak raw host path")
	assert.Contains(t, logBuf.String(), "volume_index=1")

	// Next full sweep with same missing bind must not spam duplicate transition logs.
	firstLogCount := strings.Count(logBuf.String(), "holding agent as unverified")
	assert.Equal(t, 1, firstLogCount)
	sw.tick(context.Background(), now.Add(controlPathSweepInterval))
	assert.Equal(t, 1, strings.Count(logBuf.String(), "holding agent as unverified"))
	assert.Empty(t, rt.stopped)

	// Hardening #4: transient rt.List failure must preserve hold entries.
	origList := rt.ListFunc
	rt.ListFunc = func(context.Context, map[string]string) ([]api.AgentInfo, error) {
		return nil, errors.New("docker daemon transient timeout")
	}
	sw.tick(context.Background(), now.Add(2*controlPathSweepInterval))
	_, held = holds.CheckContainer(rt.Name(), "cid-legacy")
	assert.True(t, held, "hold must be preserved when rt.List fails")
	rt.ListFunc = origList

	// Option B (sticky hold): recreating the missing directory on disk must NOT auto-clear the hold.
	require.NoError(t, os.MkdirAll(missingDir, 0o755))
	sw.tick(context.Background(), now.Add(3*controlPathSweepInterval))
	_, held = holds.CheckContainer(rt.Name(), "cid-legacy")
	assert.True(t, held, "sticky hold (Option B) must not auto-clear on sweep when path reappears")
}

func TestUnverifiedMountHold_GatesAllOperationsAndMatchesAgentParity(t *testing.T) {
	_, outside := controlPathTestHome(t)
	missingDir := filepath.Join(outside, "super-secret-host-path")

	var execCalls atomic.Int32
	var execStdinCalls atomic.Int32

	mockRT := &scionrt.MockRuntime{
		NameFunc: func() string { return "docker" },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
			return []api.AgentInfo{{
				ContainerID: "cid-held",
				Name:        "agent-held",
				Slug:        "agent-held",
				ProjectID:   "proj-1",
				Phase:       "running",
				Labels: map[string]string{
					"scion.name":       "agent-held",
					"scion.project_id": "proj-1",
				},
			}}, nil
		},
		ExecFunc: func(context.Context, string, []string) (string, error) {
			execCalls.Add(1)
			return "should-not-run", nil
		},
		ExecWithStdinFunc: func(context.Context, string, []string, io.Reader) (string, error) {
			execStdinCalls.Add(1)
			return "should-not-run", nil
		},
	}

	cfg := DefaultServerConfig()
	cfg.BrokerAuthEnabled = false
	srv := New(cfg, agent.NewManager(mockRT), mockRT, config.RuntimeBuildRecord{})
	binds := []scionrt.BindMount{{Source: missingDir, Destination: "/mnt/data"}}
	srv.unverifiedMountTracker().Hold("docker", api.AgentInfo{
		ContainerID: "cid-held",
		Name:        "agent-held",
		Slug:        "agent-held",
		ProjectID:   "proj-1",
		Phase:       "running",
		Labels: map[string]string{
			"scion.name":       "agent-held",
			"scion.project_id": "proj-1",
		},
	}, scionrt.BindMountsDigest(binds), []int{0})

	assertRefused := func(t *testing.T, rec *httptest.ResponseRecorder, name string) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, rec.Code, "%s: body=%s", name, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeAgentMountsUnverified, "%s", name)
		assert.Contains(t, rec.Body.String(), "volume_index", "%s", name)
		assert.NotContains(t, rec.Body.String(), missingDir, "%s: response leaked host path", name)
	}

	// 1. start refused (with projectId, without projectId, and by containerID — Hardening #3).
	for _, tc := range []struct {
		name string
		path string
	}{
		{"start_with_project", "/api/v1/agents/agent-held/start?projectId=proj-1"},
		{"start_empty_project", "/api/v1/agents/agent-held/start"},
		{"start_by_container_id", "/api/v1/agents/cid-held/start"},
		{"restart_with_project", "/api/v1/agents/agent-held/restart?projectId=proj-1"},
		{"restart_empty_project", "/api/v1/agents/agent-held/restart"},
		{"restart_by_container_id", "/api/v1/agents/cid-held/restart"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, tc.name)
	}

	// 2. createAgent refused when matching held agent (Hardening #3).
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(`{"name":"agent-held","projectId":"proj-1"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "createAgent")
	}

	// 3. exec refused without calling rt.Exec.
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-held/exec?projectId=proj-1", strings.NewReader(`{"command":["id"]}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "exec")
	}

	// 4. reset-auth refused without calling rt.ExecWithStdin (Hardening #2).
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-held/reset-auth?projectId=proj-1", strings.NewReader(`{"token":"fresh-tok"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "reset-auth")
	}

	// 5. sendKeys refused without calling rt.Exec (Hardening #2).
	{
		keysBody, _ := json.Marshal(agentkeys.BrokerRequest{
			OperationID:   "op-1",
			ProjectID:     "proj-1",
			AgentID:       "agent-held",
			Keys:          "echo hi",
			ExecuteBefore: time.Now().Add(20 * time.Second).UTC(),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-held/keys?projectId=proj-1", bytes.NewReader(keysBody))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "sendKeys")
	}

	// 6. sendMessage refused without calling rt.Exec / rt.ExecWithStdin (Hardening #2).
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-held/message?projectId=proj-1", strings.NewReader(`{"message":"hello"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "sendMessage")
	}

	// 7. Direct WS attach refused pre-upgrade with 409.
	{
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/agent-held/attach?projectId=proj-1", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assertRefused(t, rec, "direct_attach")
	}

	// 8. Control-channel attach checker reports held -> 4403 mounts_unverified.
	assert.True(t, srv.IsContainerMountsUnverified("docker", "cid-held", "agent-held", "proj-1"))
	assert.Equal(t, "mounts_unverified", wsprotocol.CloseReasonMountsUnverified)

	// Confirm zero Exec / ExecWithStdin calls occurred across all refused operations.
	assert.Zero(t, execCalls.Load(), "rt.Exec must not be called while held")
	assert.Zero(t, execStdinCalls.Load(), "rt.ExecWithStdin must not be called while held")

	// 9. Unrelated project with same slug is NOT blocked.
	_, otherProjHeld := srv.unverifiedMountTracker().CheckAgent("agent-held", "proj-other")
	assert.False(t, otherProjHeld, "held agent in proj-1 must not block unrelated proj-other")
}

func TestAcknowledgeMounts_LiveReverifyDigestBindingAndControlPathStop(t *testing.T) {
	global, outside := controlPathTestHome(t)
	missing0 := filepath.Join(outside, "missing-zero")
	dir1 := filepath.Join(outside, "dir-one")
	require.NoError(t, os.MkdirAll(dir1, 0o755))
	local := func() (bool, error) { return true, nil }

	var currentBinds []scionrt.BindMount
	var currentDaemonLocal func() (bool, error)
	currentBinds = []scionrt.BindMount{
		{Source: missing0, Destination: "/mnt/zero"},
		{Source: dir1, Destination: "/mnt/one"},
	}
	currentDaemonLocal = local

	rt := newSweepRuntime([]api.AgentInfo{{
		ContainerID: "cid-ack",
		Name:        "ack-agent",
		Slug:        "ack-agent",
		ProjectID:   "proj-1",
		Phase:       "running",
		Labels:      map[string]string{"scion.name": "ack-agent", "scion.project_id": "proj-1"},
	}}, nil)
	// Override InspectBindMounts dynamically via a wrapper runtime.
	dynRT := &dynamicInspectRuntime{
		sweepRuntime: rt,
		inspectFn: func(context.Context, string) (scionrt.InspectedBinds, error) {
			return scionrt.InspectedBinds{
				ReportedKnown: true,
				Reported:      currentBinds,
				DaemonLocal:   currentDaemonLocal,
			}, nil
		},
	}

	cfg := DefaultServerConfig()
	cfg.BrokerAuthEnabled = false
	srv := New(cfg, agent.NewManager(dynRT), dynRT, config.RuntimeBuildRecord{})
	sw := newControlPathSweeperWithHolds(func() []scionrt.Runtime { return []scionrt.Runtime{dynRT} }, slog.Default(), srv.unverifiedMountTracker())
	sw.markError = func(agentRef) {}

	// Initial sweep holds cid-ack for missing index [0].
	now := time.Now()
	sw.tick(context.Background(), now)
	_, held := srv.unverifiedMountTracker().CheckContainer(dynRT.Name(), "cid-ack")
	require.True(t, held)

	// Acknowledge succeeds when live check returns MissingBindSourceError.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/ack-agent/acknowledge-mounts?projectId=proj-1", strings.NewReader(`{"actorId":"admin-1"}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), missing0)
	var ackResp AcknowledgeMountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ackResp))
	assert.Equal(t, "acknowledged", ackResp.Status)
	assert.Equal(t, []int{0}, ackResp.MissingIndices)
	assert.Equal(t, "admin-1", ackResp.AcknowledgedBy)

	// Hold is now cleared for (bindsDigest, [0]).
	_, held = srv.unverifiedMountTracker().CheckContainer(dynRT.Name(), "cid-ack")
	assert.False(t, held)

	// Next sweep with same missing index [0] keeps acknowledgement active.
	sw.tick(context.Background(), now.Add(controlPathSweepInterval))
	_, held = srv.unverifiedMountTracker().CheckContainer(dynRT.Name(), "cid-ack")
	assert.False(t, held)

	// Hardening #5: bind 1 subsequently disappears -> next sweep MUST invalidate ack and re-hold!
	require.NoError(t, os.Remove(dir1))
	sw.tick(context.Background(), now.Add(2*controlPathSweepInterval))
	entry, held := srv.unverifiedMountTracker().CheckContainer(dynRT.Name(), "cid-ack")
	require.True(t, held, "newly missing bind 1 must invalidate prior ack")
	assert.Equal(t, []int{0, 1}, entry.MissingIndices)

	// Hardening #5: non-ENOENT unverifiable (remote daemon) refuses ack.
	currentDaemonLocal = func() (bool, error) { return false, nil }
	req = httptest.NewRequest(http.MethodPost, "/api/v1/agents/ack-agent/acknowledge-mounts?projectId=proj-1", strings.NewReader(`{"actorId":"admin-1"}`))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusConflict, rec.Code)
	_, held = srv.unverifiedMountTracker().CheckContainer(dynRT.Name(), "cid-ack")
	assert.True(t, held, "refused ack must not clear hold")

	// Hardening #5: control-path violation on live ack refuses ack AND stops container immediately!
	currentDaemonLocal = local
	currentBinds = []scionrt.BindMount{
		{Source: missing0, Destination: "/mnt/zero"},
		{Source: global, Destination: "/mnt/control"},
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/agents/ack-agent/acknowledge-mounts?projectId=proj-1", strings.NewReader(`{"actorId":"admin-1"}`))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), brokercontrol.ErrorCode)
	assert.Equal(t, []string{"cid-ack"}, rt.stopped, "control-path violation during ack must stop container immediately")
}

type dynamicInspectRuntime struct {
	*sweepRuntime
	inspectFn func(context.Context, string) (scionrt.InspectedBinds, error)
}

func (d *dynamicInspectRuntime) InspectBindMounts(ctx context.Context, id string) (scionrt.InspectedBinds, error) {
	return d.inspectFn(ctx, id)
}
