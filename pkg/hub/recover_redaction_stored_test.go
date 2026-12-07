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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

type storedRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *storedRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *storedRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *storedRecoverLogCapture) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(c.String())
	if raw == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "invalid JSON log line: %s", line)
		out = append(out, rec)
	}
	return out
}

func captureStoredRecoverLogs(t *testing.T) *storedRecoverLogCapture {
	t.Helper()
	cap := &storedRecoverLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findStoredRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type storedPanicSecretPayload struct {
	Token string
}

type storedPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func storedPanicSentinelCases(secret string) []storedPanicSentinelCase {
	return []storedPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: storedPanicSecretPayload{Token: secret}, wantPanicType: "hub.storedPanicSecretPayload"},
	}
}

func assertNoPanicLeakInLogs(t *testing.T, logs *storedRecoverLogCapture, secret string) {
	t.Helper()
	allLogs := logs.String()
	assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
	assert.NotContains(t, allLogs, "goroutine ", "captured logs must not embed stack trace")
}

// Site 1: pkg/hub/scheduler.go — (*Scheduler).fireEvent
func TestRecoverRedaction_SchedulerFireEvent(t *testing.T) {
	const secret = "ghp_SUPERSECRET_SCHEDULER_FIRE_9876543210"

	for _, tc := range storedPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureStoredRecoverLogs(t)
			srv, s := testServer(t)
			ctx := context.Background()

			proj := &store.Project{
				ID:   tid("proj-sched-panic-" + tc.name),
				Name: "sched-panic-" + tc.name,
				Slug: "sched-panic-" + tc.name,
			}
			require.NoError(t, s.CreateProject(ctx, proj))

			evt := &store.ScheduledEvent{
				ID:        tid("evt-sched-panic-" + tc.name),
				ProjectID: proj.ID,
				EventType: "message",
				FireAt:    time.Now().UTC().Add(-time.Minute),
				Payload:   `{}`,
				Status:    store.ScheduledEventPending,
			}
			require.NoError(t, s.CreateScheduledEvent(ctx, evt))

			sched := NewScheduler(s, slog.Default())
			sched.RegisterAction(newTestFireAction("message", func(_ context.Context, _ hubfire.FireRequest) error {
				panic(tc.val)
			}))

			assert.NotPanics(t, func() {
				sched.fireEvent(ctx, *evt, false)
			})

			// 1. Persisted DB record.
			storedEvt, err := s.GetScheduledEvent(ctx, evt.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduledEventFailed, storedEvt.Status)
			assert.Equal(t, "handler panicked", storedEvt.Error)
			assert.NotContains(t, storedEvt.Error, secret, "stored ScheduledEvent.Error must not contain panic value")

			// 2. API representation as a client reads it.
			rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/scheduled-events/"+evt.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), secret, "scheduled-event API response must not contain panic value")
			assert.Contains(t, rec.Body.String(), "handler panicked")

			// 3. Captured logs.
			assertNoPanicLeakInLogs(t, logs, secret)
			panicRec := findStoredRecoverLogRecord(logs.Records(t), "Scheduler: event handler panicked")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, evt.ID, panicRec["eventID"])
			assert.Equal(t, evt.EventType, panicRec["type"])
			_, hasRawPanic := panicRec["panic"]
			assert.False(t, hasRawPanic, "log record must not carry raw panic attribute")
		})
	}
}

type panicReincarnateDispatcher struct {
	AgentDispatcher
	panicVal any
}

func (d *panicReincarnateDispatcher) DispatchAgentStop(context.Context, *store.Agent) error {
	panic(d.panicVal)
}

// Site 2: pkg/hub/reincarnate_worker.go — (*Server).runReincarnationWorker
func TestRecoverRedaction_ReincarnationWorker(t *testing.T) {
	const secret = "ghp_SUPERSECRET_REINCARNATE_PANIC_9876543210"

	for _, tc := range storedPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureStoredRecoverLogs(t)
			srv, s := testServer(t)
			ctx := context.Background()

			proj := &store.Project{
				ID:   tid("proj-reinc-panic-" + tc.name),
				Name: "reinc-panic-" + tc.name,
				Slug: "reinc-panic-" + tc.name,
			}
			require.NoError(t, s.CreateProject(ctx, proj))

			broker := &store.RuntimeBroker{
				ID:     tid("broker-reinc-panic-" + tc.name),
				Name:   "broker-reinc-panic-" + tc.name,
				Slug:   "broker-reinc-panic-" + tc.name,
				Status: store.BrokerStatusOnline,
			}
			require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

			ag := &store.Agent{
				ID:              tid("agent-reinc-panic-" + tc.name),
				Slug:            "agent-reinc-panic-" + tc.name,
				Name:            "agent-reinc-panic-" + tc.name,
				ProjectID:       proj.ID,
				RuntimeBrokerID: broker.ID,
				Phase:           "running",
				Generation:      1,
				AppliedConfig:   &store.AgentAppliedConfig{Image: "img:1"},
			}
			require.NoError(t, s.CreateAgent(ctx, ag))
			_, err := s.ClaimAgentReincarnation(ctx, ag.ID, ag.StateVersion, time.Now().UTC())
			require.NoError(t, err)

			reincID := tid("reinc-panic-" + tc.name)
			reincRec := &store.AgentReincarnation{
				ID:             reincID,
				AgentID:        ag.ID,
				FromGeneration: 1,
				ToGeneration:   2,
				State:          store.AgentReincarnationStatePending,
				RequestedAt:    time.Now().UTC(),
			}
			require.NoError(t, s.CreateAgentReincarnation(ctx, reincRec))

			srv.SetDispatcher(&panicReincarnateDispatcher{panicVal: tc.val})

			// Subscribe to agent status events published by failReincarnationUnknownState.
			pub := NewChannelEventPublisher()
			t.Cleanup(pub.Close)
			srv.events = pub
			ch, unsub := pub.Subscribe("project." + proj.ID + ".agent.>")
			t.Cleanup(unsub)

			assert.NotPanics(t, func() {
				srv.runReincarnationWorker(
					ctx, ag.ID, reincID,
					&store.AgentAppliedConfig{Image: "img:1"},
					&store.AgentAppliedConfig{Image: "img:2"},
					"", time.Now().UTC(), "admin", nil, 2, 0, nil, nil,
				)
			})

			// 1. Persisted DB records (AgentReincarnation.Error and Agent.Message).
			gotReinc, err := s.GetAgentReincarnation(ctx, reincID)
			require.NoError(t, err)
			assert.Equal(t, store.AgentReincarnationStateFailed, gotReinc.State)
			assert.Equal(t, "worker panic", gotReinc.Error)
			assert.NotContains(t, gotReinc.Error, secret, "AgentReincarnation.Error must not contain panic value")

			gotAgent, err := s.GetAgent(ctx, ag.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ReincarnationStateFailed, gotAgent.ReincarnationState)
			assert.Equal(t, "error", gotAgent.Phase)
			assert.Equal(t, "reincarnation failed: worker panic", gotAgent.Message)
			assert.NotContains(t, gotAgent.Message, secret, "Agent.Message must not contain panic value")

			// 2. API representation as a client reads it.
			rec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+ag.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), secret, "GET agent API response must not contain panic value")
			assert.Contains(t, rec.Body.String(), "reincarnation failed: worker panic")

			// 3. Published agent status event.
			var sawEvent bool
			deadline := time.After(2 * time.Second)
		drainLoop:
			for {
				select {
				case ev := <-ch:
					sawEvent = true
					assert.NotContains(t, string(ev.Data), secret, "published agent status event must not contain panic value")
					if strings.Contains(string(ev.Data), "reincarnation failed: worker panic") {
						break drainLoop
					}
				case <-deadline:
					break drainLoop
				}
			}
			assert.True(t, sawEvent, "expected published agent status event")

			// 4. Captured logs (both worker panic and failReincarnationUnknownState).
			assertNoPanicLeakInLogs(t, logs, secret)
			records := logs.Records(t)
			panicRec := findStoredRecoverLogRecord(records, "reincarnation worker panicked")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, ag.ID, panicRec["agent_id"])
			assert.Equal(t, reincID, panicRec["reincarnation_id"])
			_, hasRawPanic := panicRec["panic"]
			assert.False(t, hasRawPanic, "log record must not carry raw panic attribute")

			failRec := findStoredRecoverLogRecord(records, "reincarnation failed")
			require.NotNil(t, failRec, "expected reincarnation failed log record; got:\n%s", logs.String())
			assert.Equal(t, "worker panic", failRec["error"])
		})
	}
}

// Site 3: pkg/hub/admin_maintenance.go — (*Server).executeMigration
func TestRecoverRedaction_ExecuteMigration(t *testing.T) {
	const secret = "ghp_SUPERSECRET_MIGRATION_PANIC_9876543210"
	const key = entadapter.ProjectStorageMigrateKey

	for _, tc := range storedPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureStoredRecoverLogs(t)
			srv, s, wrapped, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnListProjects: func(context.Context, store.ProjectFilter, store.ListOptions) (*store.ListResult[store.Project], error) {
						panic(tc.val)
					},
				}
			})
			_ = wrapped
			srv.config.ProjectStorageConfig = projectStorageFromWorkspace(nfsConfig(t.TempDir()))
			ctx := context.Background()

			// Ensure the migration operation starts in pending state.
			op, err := s.GetMaintenanceOperation(ctx, key)
			require.NoError(t, err)
			op.Status = store.MaintenanceStatusPending
			op.Result = ""
			require.NoError(t, s.UpdateMaintenanceOperation(ctx, op))

			fault.Arm()

			admin := NewAuthenticatedUser("u-mig-"+tc.name, "admin@example.com", "Admin", "admin", "cli")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/migrations/"+key+"/run", nil)
			req = req.WithContext(contextWithIdentity(req.Context(), admin))
			rr := httptest.NewRecorder()
			srv.handleAdminMaintenanceMigrations(rr, req)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			// Poll (>= 10ms interval) until the async migration goroutine records failure.
			var gotOp *store.MaintenanceOperation
			require.Eventually(t, func() bool {
				cur, gerr := s.GetMaintenanceOperation(ctx, key)
				if gerr != nil {
					return false
				}
				if cur.Status == store.MaintenanceStatusFailed {
					gotOp = cur
					return true
				}
				return false
			}, 5*time.Second, 20*time.Millisecond, "migration did not transition to failed")

			// 1. Persisted DB field.
			assert.NotContains(t, gotOp.Result, secret, "stored MaintenanceOperation.Result must not contain panic value")
			var storedRes map[string]any
			require.NoError(t, json.Unmarshal([]byte(gotOp.Result), &storedRes))
			assert.Equal(t, "executor panic", storedRes["error"])

			// 2. API representation as a client reads it.
			listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
			listReq = listReq.WithContext(contextWithIdentity(listReq.Context(), admin))
			listRR := httptest.NewRecorder()
			srv.handleAdminMaintenanceOps(listRR, listReq)
			require.Equal(t, http.StatusOK, listRR.Code, listRR.Body.String())
			assert.NotContains(t, listRR.Body.String(), secret, "maintenance operations API response must not contain panic value")
			assert.Contains(t, listRR.Body.String(), "executor panic")

			// 3. Captured logs.
			assertNoPanicLeakInLogs(t, logs, secret)
			panicRec := findStoredRecoverLogRecord(logs.Records(t), "Migration executor panicked")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, key, panicRec["operation_key"])
			_, hasRawPanic := panicRec["panic"]
			assert.False(t, hasRawPanic, "log record must not carry raw panic attribute")
		})
	}
}

type storedPanicRunExecutor struct {
	runPanic    any
	resultPanic any
}

func (e *storedPanicRunExecutor) Run(_ context.Context, logger io.Writer, _ map[string]string) error {
	_, _ = io.WriteString(logger, "before panic\n")
	panic(e.runPanic)
}

func (e *storedPanicRunExecutor) RunResult() map[string]any {
	if e.resultPanic != nil {
		panic(e.resultPanic)
	}
	return map[string]any{"commit": "abc"}
}

// Site 4: pkg/hub/admin_maintenance_run.go — (*Server).launchMaintenanceRunWithBuf
func TestRecoverRedaction_LaunchMaintenanceRun(t *testing.T) {
	const runSecret = "ghp_SUPERSECRET_RUN_EXEC_PANIC_9876543210"
	const resSecret = "ghp_SUPERSECRET_RUN_RESULT_PANIC_1234567890"

	for _, tc := range storedPanicSentinelCases(runSecret) {
		t.Run("executor_and_result/"+tc.name, func(t *testing.T) {
			logs := captureStoredRecoverLogs(t)
			srv, s := testServer(t)
			ctx := context.Background()

			var resPanicVal any
			switch tc.name {
			case "string":
				resPanicVal = resSecret
			case "error":
				resPanicVal = errors.New("result failed: " + resSecret)
			case "struct":
				resPanicVal = storedPanicSecretPayload{Token: resSecret}
			}

			now := time.Now().UTC()
			run := &store.MaintenanceOperationRun{
				ID:           tid("run-panic-" + tc.name),
				OperationKey: "pull-images",
				Status:       store.MaintenanceStatusRunning,
				StartedAt:    now,
				StartedBy:    "admin@example.com",
			}
			require.NoError(t, s.CreateMaintenanceRun(ctx, run))

			srv.launchMaintenanceRun(run, &storedPanicRunExecutor{
				runPanic:    tc.val,
				resultPanic: resPanicVal,
			}, map[string]string{})

			var gotRun *store.MaintenanceOperationRun
			require.Eventually(t, func() bool {
				cur, gerr := s.GetMaintenanceRun(ctx, run.ID)
				if gerr != nil {
					return false
				}
				if cur.Status == store.MaintenanceStatusFailed {
					gotRun = cur
					return true
				}
				return false
			}, 5*time.Second, 20*time.Millisecond, "maintenance run did not transition to failed")

			// 1. Persisted DB fields.
			assert.NotContains(t, gotRun.Result, runSecret, "stored run.Result must not contain executor panic value")
			assert.NotContains(t, gotRun.Result, resSecret, "stored run.Result must not contain RunResult panic value")
			assert.NotContains(t, gotRun.Log, runSecret)
			assert.NotContains(t, gotRun.Log, resSecret)

			var storedRes map[string]any
			require.NoError(t, json.Unmarshal([]byte(gotRun.Result), &storedRes))
			assert.Equal(t, "executor panic", storedRes["error"])
			assert.Equal(t, "internal", storedRes["resultError"])

			// 2. API representation as a client reads it.
			admin := NewAuthenticatedUser("u-run-"+tc.name, "admin@example.com", "Admin", "admin", "cli")
			getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations/pull-images/runs/"+run.ID, nil)
			getReq = getReq.WithContext(contextWithIdentity(getReq.Context(), admin))
			getRR := httptest.NewRecorder()
			srv.handleAdminMaintenanceOps(getRR, getReq)
			require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
			assert.NotContains(t, getRR.Body.String(), runSecret, "run API response must not contain executor panic value")
			assert.NotContains(t, getRR.Body.String(), resSecret, "run API response must not contain RunResult panic value")
			assert.Contains(t, getRR.Body.String(), "executor panic")

			// 3. Captured logs (both executor panic and RunResult panic).
			assertNoPanicLeakInLogs(t, logs, runSecret)
			assertNoPanicLeakInLogs(t, logs, resSecret)
			records := logs.Records(t)

			execRec := findStoredRecoverLogRecord(records, "Operation executor panicked")
			require.NotNil(t, execRec, "expected executor panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, execRec["panic_type"])
			assert.Equal(t, "pull-images", execRec["operation_key"])
			assert.Equal(t, run.ID, execRec["run_id"])
			_, hasRawExecPanic := execRec["panic"]
			assert.False(t, hasRawExecPanic, "executor panic log must not carry raw panic attribute")

			resRec := findStoredRecoverLogRecord(records, "Operation executor's RunResult panicked; storing only the run error")
			require.NotNil(t, resRec, "expected RunResult panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, resRec["panic_type"])
			assert.Equal(t, "pull-images", resRec["operation_key"])
			assert.Equal(t, run.ID, resRec["run_id"])
			_, hasRawResPanic := resRec["panic"]
			assert.False(t, hasRawResPanic, "RunResult panic log must not carry raw panic attribute")
		})
	}
}

// Site 7: pkg/hub/utc_timestamp_normalize.go — (*Server).autoNormalizeTimestamps
func TestRecoverRedaction_AutoNormalizeTimestamps(t *testing.T) {
	const secret = "ghp_SUPERSECRET_UTCNORM_PANIC_9876543210"

	for _, tc := range storedPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureStoredRecoverLogs(t)
			path := filepath.Join(t.TempDir(), "hub.db")
			s, err := newTestStore(t, path)
			require.NoError(t, err)
			db := s.(interface{ DB() *sql.DB }).DB()

			srv, err := New(DefaultServerConfig(), s)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

			ctx := context.Background()
			proj := &store.Project{
				ID:   tid("proj-utcnorm-panic-" + tc.name),
				Name: "utcnorm-panic-" + tc.name,
				Slug: "utcnorm-panic-" + tc.name,
			}
			require.NoError(t, s.CreateProject(ctx, proj))
			msgID := tid("msg-utcnorm-panic-" + tc.name)
			require.NoError(t, s.CreateMessage(ctx, &store.Message{
				ID: msgID, ProjectID: proj.ID, Sender: "user:alice", Recipient: "agent:bot",
				Msg: "panic", Channel: "web", CreatedAt: time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC),
			}))
			_, err = db.Exec("UPDATE messages SET created = ? WHERE id = ?", "2026-10-01 13:00:00 +0900 JST", msgID)
			require.NoError(t, err)

			origSnapshot := timestampSnapshot
			timestampSnapshot = func(context.Context, *sql.DB, string, time.Time) (entadapter.SQLiteSnapshot, error) {
				panic(tc.val)
			}
			t.Cleanup(func() { timestampSnapshot = origSnapshot })

			assert.NotPanics(t, func() {
				srv.checkStoredTimestamps(ctx)
			})

			// 1. Persisted DB field.
			op, err := s.GetMaintenanceOperation(ctx, entadapter.UTCTimestampNormalizeKey)
			require.NoError(t, err)
			assert.Equal(t, store.MaintenanceStatusFailed, op.Status)
			assert.NotContains(t, op.Result, secret, "stored MaintenanceOperation.Result must not contain panic value")
			var storedRes map[string]any
			require.NoError(t, json.Unmarshal([]byte(op.Result), &storedRes))
			assert.Equal(t, "panic", storedRes["error"])

			// 2. API representation as a client reads it.
			admin := NewAuthenticatedUser("u-norm-"+tc.name, "admin@example.com", "Admin", "admin", "cli")
			listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/maintenance/operations", nil)
			listReq = listReq.WithContext(contextWithIdentity(listReq.Context(), admin))
			listRR := httptest.NewRecorder()
			srv.handleAdminMaintenanceOps(listRR, listReq)
			require.Equal(t, http.StatusOK, listRR.Code, listRR.Body.String())
			assert.NotContains(t, listRR.Body.String(), secret, "maintenance operations API response must not contain panic value")

			// 3. Captured logs.
			assertNoPanicLeakInLogs(t, logs, secret)
			panicRec := findStoredRecoverLogRecord(logs.Records(t), "timestamp normalize: recovered from panic; the hub retries at the next start")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", logs.String())
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			_, hasRawPanic := panicRec["panic"]
			assert.False(t, hasRawPanic, "log record must not carry raw panic attribute")
		})
	}
}
