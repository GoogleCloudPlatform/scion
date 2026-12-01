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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type settingsRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *settingsRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *settingsRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *settingsRecoverLogCapture) Records(t *testing.T) []map[string]any {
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

func newSettingsRecoverLogger() (*slog.Logger, *settingsRecoverLogCapture) {
	cap := &settingsRecoverLogCapture{}
	logger := slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, cap
}

func captureSettingsDefaultLogs(t *testing.T) *settingsRecoverLogCapture {
	t.Helper()
	logger, cap := newSettingsRecoverLogger()
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findSettingsRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type settingsPanicSecretPayload struct {
	Token string
}

type settingsPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func settingsPanicSentinelCases(secret string) []settingsPanicSentinelCase {
	return []settingsPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: settingsPanicSecretPayload{Token: secret}, wantPanicType: "hub.settingsPanicSecretPayload"},
	}
}

func assertSettingsPanicRedacted(t *testing.T, logs *settingsRecoverLogCapture, secret, wantMsg, wantPanicType string) map[string]any {
	t.Helper()
	allLogs := logs.String()
	assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
	assert.NotContains(t, allLogs, "goroutine ", "captured logs must never contain raw stack trace")

	records := logs.Records(t)
	for i, rec := range records {
		_, hasPanic := rec["panic"]
		assert.False(t, hasPanic, "log record %d must not carry raw panic attribute", i)
		_, hasStack := rec["stack"]
		assert.False(t, hasStack, "log record %d must not carry stack attribute", i)
	}

	panicRec := findSettingsRecoverLogRecord(records, wantMsg)
	require.NotNil(t, panicRec, "expected panic log record %q; got:\n%s", wantMsg, allLogs)
	assert.Equal(t, wantPanicType, panicRec["panic_type"])
	return panicRec
}

// Site 1: pkg/hub/operational_settings.go — (*OperationalSettings).StartPropagation (subscription loop)
func TestRecoverRedaction_SettingsPropagationSubscriptionLoop(t *testing.T) {
	const secret = "scion_SECRET_PROP_SUB_LOOP_9876543210"
	const wantMsg = "Settings propagation subscription loop panicked — propagation stopped on this replica"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			pub := NewChannelEventPublisher()
			st := &hubstorefakes.HookStore{
				OnListHubSettings: func(context.Context) ([]store.HubSetting, error) {
					panic(tc.val)
				},
			}
			ops := &OperationalSettings{
				store:        st,
				events:       pub,
				PollInterval: time.Hour,
			}

			ops.StartPropagation(context.Background(), &Server{})
			t.Cleanup(ops.StopPropagation)

			pub.PublishRaw(settingsUpdatedSubject, SettingsUpdatedEvent{Section: "hub", Revision: 1})

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected subscription loop panic log record")

			ops.StopPropagation()
			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 2: pkg/hub/operational_settings.go — (*OperationalSettings).StartPropagation (poll backstop)
func TestRecoverRedaction_SettingsPropagationPollBackstop(t *testing.T) {
	const secret = "scion_SECRET_PROP_POLL_BACKSTOP_9876543210"
	const wantMsg = "Settings propagation poll backstop panicked — propagation stopped on this replica"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			pub := NewChannelEventPublisher()
			st := &hubstorefakes.HookStore{
				OnListHubSettings: func(context.Context) ([]store.HubSetting, error) {
					panic(tc.val)
				},
			}
			ops := &OperationalSettings{
				store:        st,
				events:       pub,
				PollInterval: 10 * time.Millisecond,
			}

			ops.StartPropagation(context.Background(), &Server{})
			t.Cleanup(ops.StopPropagation)

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected poll backstop panic log record")

			ops.StopPropagation()
			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 3: pkg/hub/operational_settings.go — (*OperationalSettings).StartPropagation (profile reference worker)
func TestRecoverRedaction_SettingsPropagationProfileRefWorker(t *testing.T) {
	const secret = "scion_SECRET_PROP_PROFILE_REF_WORKER_9876543210"
	const wantMsg = "Built-in profile reference worker panicked — reference counts stopped on this replica"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			pub := NewChannelEventPublisher()
			ops := &OperationalSettings{
				events:       pub,
				PollInterval: time.Hour,
				profileRefWorkerFn: func(context.Context) {
					panic(tc.val)
				},
			}

			ops.StartPropagation(context.Background(), &Server{})
			t.Cleanup(ops.StopPropagation)

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected profile reference worker panic log record")

			ops.StopPropagation()
			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 4: pkg/hub/profile_references.go — (*Server).runProfileReferenceCount
func TestRecoverRedaction_RunProfileReferenceCount(t *testing.T) {
	const secret = "scion_SECRET_PROFILE_REF_COUNT_9876543210"
	const wantMsg = "Built-in profile reference count panicked; keeping the previous references"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetBrokerProjects: func(context.Context, string) ([]store.ProjectProvider, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}
			srv.profileRefs.overlay = &config.SettingsOverlay{}
			srv.profileRefs.brokerID = "broker-colocated-1"

			assert.NotPanics(t, func() {
				srv.runProfileReferenceCount(context.Background())
			})

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 5: pkg/hub/admin_settings_placement_preflight.go — (*Server).placementPreflight
func TestRecoverRedaction_PlacementPreflight(t *testing.T) {
	const secret = "scion_SECRET_PLACEMENT_PREFLIGHT_9876543210"
	const wantMsg = "GET server-config: placement pre-upgrade report failed"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			orig := scanSettingsPlacement
			scanSettingsPlacement = func(map[string]config.V1RuntimeConfig, map[string]config.V1ProfileConfig) config.SettingsPlacementReport {
				panic(tc.val)
			}
			t.Cleanup(func() { scanSettingsPlacement = orig })

			srv := &Server{}
			ops := NewOperationalSettings(nil, koanf.New("."), koanf.New("."))
			var view *PlacementPreflightView
			assert.NotPanics(t, func() {
				view = srv.placementPreflight(context.Background(), ops)
			})
			require.NotNil(t, view)
			assert.True(t, view.SettingsIncomplete, "panicked preflight must report settings incomplete")
			assert.True(t, view.AgentRecordsUnreadable, "panicked preflight must report agent records unreadable")

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 6: pkg/hub/admin_settings_placement_preflight.go — (*Server).scanColocatedPlacement
func TestRecoverRedaction_ScanColocatedPlacement(t *testing.T) {
	const secret = "scion_SECRET_SCAN_COLOCATED_9876543210"
	const wantMsg = "GET server-config: placement pre-upgrade scan failed"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetBrokerProjects: func(context.Context, string) ([]store.ProjectProvider, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}

			var rep config.PlacementPreflightReport
			assert.NotPanics(t, func() {
				rep = srv.scanColocatedPlacement(context.Background(), "broker-colocated-1", "", nil)
			})
			assert.True(t, rep.RecordsUnreadable, "panicked scan must mark records unreadable")

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 7: pkg/hub/cloned_project_identity.go — (*Server).startClonedProjectIdentityAlignment
func TestRecoverRedaction_StartClonedProjectIdentityAlignment(t *testing.T) {
	const secret = "scion_SECRET_CLONED_PROJ_ID_9876543210"
	const wantMsg = "cloned project identity: recovered from panic"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			done := make(chan struct{})
			st := &hubstorefakes.HookStore{
				OnListProjects: func(context.Context, store.ProjectFilter, store.ListOptions) (*store.ListResult[store.Project], error) {
					defer close(done)
					panic(tc.val)
				},
			}
			srv := &Server{store: st}

			srv.startClonedProjectIdentityAlignment(context.Background())

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("cloned project identity alignment did not run")
			}

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected cloned project identity panic log record")

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 8: pkg/hub/project_config_identity.go — (*Server).startProjectConfigIdentityEnsure
func TestRecoverRedaction_StartProjectConfigIdentityEnsure(t *testing.T) {
	const secret = "scion_SECRET_PROJ_CONFIG_ID_9876543210"
	const wantMsg = "project configuration identity: recovered from panic"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			done := make(chan struct{})
			st := &hubstorefakes.HookStore{
				OnListProjects: func(context.Context, store.ProjectFilter, store.ListOptions) (*store.ListResult[store.Project], error) {
					defer close(done)
					panic(tc.val)
				},
			}
			srv := &Server{
				config: ServerConfig{
					ProjectStorageConfig: &config.V1ProjectStorageConfig{
						Backend: config.WorkspaceStorageBackendNFS,
					},
				},
				store: st,
			}

			srv.startProjectConfigIdentityEnsure(context.Background())

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("project config identity ensure did not run")
			}

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected project config identity panic log record")

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 9: pkg/hub/provision_promote.go — (*Server).startLegacyProvisionPromotion
func TestRecoverRedaction_StartLegacyProvisionPromotion(t *testing.T) {
	const secret = "scion_SECRET_PROVISION_PROMOTE_9876543210"
	const wantMsg = "provisioning state promotion: recovered from panic"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			done := make(chan struct{})
			orig := legacyProvisionPromote
			legacyProvisionPromote = func(*Server, context.Context) legacyPromotionCounts {
				defer close(done)
				panic(tc.val)
			}
			t.Cleanup(func() { legacyProvisionPromote = orig })

			srv := &Server{
				config: ServerConfig{
					ProjectStorageConfig: &config.V1ProjectStorageConfig{
						Backend: config.WorkspaceStorageBackendNFS,
					},
				},
			}

			srv.startLegacyProvisionPromotion(context.Background())

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("legacy provision promotion did not run")
			}

			require.Eventually(t, func() bool {
				return findSettingsRecoverLogRecord(logs.Records(t), wantMsg) != nil
			}, 5*time.Second, 10*time.Millisecond, "expected provisioning state promotion panic log record")

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 10: pkg/hub/utc_timestamp_normalize.go — (*Server).startStoredTimestampCheck
func TestRecoverRedaction_StartStoredTimestampCheck(t *testing.T) {
	const secret = "scion_SECRET_TIMESTAMP_CHECK_9876543210"
	const wantMsg = "timestamp check: recovered from panic"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			done := make(chan struct{})
			orig := storedTimestampCheck
			storedTimestampCheck = func(*Server, context.Context) {
				defer close(done)
				panic(tc.val)
			}
			t.Cleanup(func() { storedTimestampCheck = orig })

			srv := &Server{}
			srv.startStoredTimestampCheck(context.Background())

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("stored timestamp check did not run")
			}
			srv.stopStoredTimestampCheck()

			assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
		})
	}
}

// Site 11: pkg/hub/audit_authz.go — (*Server).recordMutationAudit
func TestRecoverRedaction_RecordMutationAudit(t *testing.T) {
	const secret = "scion_SECRET_MUTATION_AUDIT_9876543210"
	const wantMsg = "recovered panic in mutation audit emit"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSettingsDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnCreateMutationAudit: func(context.Context, *store.MutationAuditRecord) error {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}
			record := &store.MutationAuditRecord{
				MutationType: "policy.update",
				TargetID:     "target-123",
			}

			assert.NotPanics(t, func() {
				srv.recordMutationAudit(context.Background(), record, false)
			})

			rec := assertSettingsPanicRedacted(t, logs, secret, wantMsg, tc.wantPanicType)
			assert.Equal(t, "policy.update", rec["mutation_type"])
			assert.Equal(t, "target-123", rec["target_id"])
		})
	}
}

type panicRunResultTestExecutor struct {
	runPanic    any
	resultPanic any
}

func (e *panicRunResultTestExecutor) Run(context.Context, io.Writer, map[string]string) error {
	panic(e.runPanic)
}

func (e *panicRunResultTestExecutor) RunResult() map[string]any {
	panic(e.resultPanic)
}

// Site 13: pkg/hub/admin_maintenance.go (panicRunResult) and pkg/hub/admin_maintenance_run.go
func TestRecoverRedaction_PanicRunResult(t *testing.T) {
	const secret = "scion_SECRET_PANIC_RUN_RESULT_9876543210"
	const wantMsg = "Operation executor's RunResult panicked; storing only the run error"

	for _, tc := range settingsPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newSettingsRecoverLogger()
			done := make(chan struct{})
			var savedRun *store.MaintenanceOperationRun
			st := &hubstorefakes.HookStore{
				OnUpdateMaintenanceRun: func(_ context.Context, r *store.MaintenanceOperationRun) error {
					cp := *r
					savedRun = &cp
					close(done)
					return nil
				},
				OnGetHubSetting: func(context.Context, string) (*store.HubSetting, error) {
					return nil, store.ErrNotFound
				},
			}
			srv := &Server{
				store:          st,
				maintenanceLog: logger,
			}
			run := &store.MaintenanceOperationRun{
				ID:           "run-redact-1",
				OperationKey: "test-op",
				Status:       store.MaintenanceStatusRunning,
			}
			exec := &panicRunResultTestExecutor{
				runPanic:    "outer-executor-failure",
				resultPanic: tc.val,
			}

			directResult, directPanicType := panicRunResult(exec, "executor panic: outer")
			assert.Equal(t, tc.wantPanicType, directPanicType)
			assert.Equal(t, "internal", directResult[resultErrorKey])
			directJSON, err := json.Marshal(directResult)
			require.NoError(t, err)
			assert.NotContains(t, string(directJSON), secret, "panicRunResult output must never contain panic value")

			srv.launchMaintenanceRun(run, exec, nil)

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("maintenance run did not finish")
			}

			require.NotNil(t, savedRun)
			assert.Equal(t, store.MaintenanceStatusFailed, savedRun.Status)
			assert.Contains(t, savedRun.Result, `"resultError":"internal"`)
			assert.NotContains(t, savedRun.Result, secret, "stored run Result must never contain RunResult panic value")

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain RunResult panic value")
			assert.NotContains(t, allLogs, "goroutine ", "captured logs must never contain raw stack trace")

			records := logs.Records(t)
			panicRec := findSettingsRecoverLogRecord(records, wantMsg)
			require.NotNil(t, panicRec, "expected RunResult panic log record %q; got:\n%s", wantMsg, allLogs)
			_, hasPanic := panicRec["panic"]
			assert.False(t, hasPanic, "RunResult panic log record must not carry raw panic attribute")
			_, hasStack := panicRec["stack"]
			assert.False(t, hasStack, "RunResult panic log record must not carry stack attribute")
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, "test-op", panicRec["operation_key"])
			assert.Equal(t, "run-redact-1", panicRec["run_id"])
		})
	}
}
