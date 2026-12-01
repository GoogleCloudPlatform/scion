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
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type workerRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *workerRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *workerRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *workerRecoverLogCapture) Records(t *testing.T) []map[string]any {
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

func newWorkerRecoverLogger() (*slog.Logger, *workerRecoverLogCapture) {
	cap := &workerRecoverLogCapture{}
	logger := slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, cap
}

func captureWorkerDefaultLogs(t *testing.T) *workerRecoverLogCapture {
	t.Helper()
	logger, cap := newWorkerRecoverLogger()
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findWorkerRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type workerPanicSecretPayload struct {
	Token string
}

type workerPanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func workerPanicSentinelCases(secret string) []workerPanicSentinelCase {
	return []workerPanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: workerPanicSecretPayload{Token: secret}, wantPanicType: "hub.workerPanicSecretPayload"},
	}
}

func assertWorkerPanicRedacted(t *testing.T, logs *workerRecoverLogCapture, secret, wantMsg, wantPanicType string) map[string]any {
	t.Helper()
	allLogs := logs.String()
	assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
	assert.NotContains(t, allLogs, "goroutine ", "captured logs must never contain raw debug.Stack() output")

	records := logs.Records(t)
	for i, rec := range records {
		_, hasPanic := rec["panic"]
		assert.False(t, hasPanic, "log record %d must not carry raw panic attribute", i)
		_, hasStack := rec["stack"]
		assert.False(t, hasStack, "log record %d must not carry stack attribute", i)
	}

	panicRec := findWorkerRecoverLogRecord(records, wantMsg)
	require.NotNil(t, panicRec, "expected panic log record %q; got:\n%s", wantMsg, allLogs)
	assert.Equal(t, wantPanicType, panicRec["panic_type"])
	return panicRec
}

type panicIntegrationManager struct {
	IntegrationManager
	val any
}

func (m panicIntegrationManager) BrokerInfo(string) (string, string, []string, error) {
	panic(m.val)
}

func TestRecoverRedaction_AsyncStartGateRefresh(t *testing.T) {
	const secret = "scion_SECRET_ASYNC_START_GATE_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnListHubInstances: func(context.Context, time.Duration) ([]store.HubInstance, time.Time, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st, agentLifecycleLog: logger}

			assert.NotPanics(t, func() {
				srv.refreshAsyncStartGate(context.Background())
			})
			assert.False(t, srv.asyncStartAllowed(), "panicked refresh must fail closed")

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"async start disabled: "+asyncStartGatePanicked+"; continuing", tc.wantPanicType)
			assert.Equal(t, float64(0), rec["suppressed_since_last_log"])
		})
	}
}

func TestRecoverRedaction_AutoSuspendWorkerBatch(t *testing.T) {
	const secret = "scion_SECRET_AUTO_SUSPEND_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWorkerDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(context.Context, string) (*store.Agent, error) {
					panic(tc.val)
				},
			}
			srv := &Server{store: st}
			srv.autoSuspend.queued = map[string]bool{"agent-1": true}
			batch := []autoSuspendItem{
				{agent: store.Agent{ID: "agent-1", Name: "a1"}, reason: state.SuspendReasonStalled},
			}

			assert.NotPanics(t, func() {
				srv.runAutoSuspendBatch(context.Background(), batch)
			})
			assert.False(t, srv.isAutoSuspendQueued("agent-1"), "panicked batch must still clear queued set")

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"Scheduler: auto-suspend worker panicked", tc.wantPanicType)
			assert.Equal(t, float64(1), rec["batch_size"])
		})
	}
}

func TestRecoverRedaction_HubInstanceRegistrySafeTick(t *testing.T) {
	const secret = "scion_SECRET_HUB_REGISTRY_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			reg := &hubInstanceRegistry{
				id:  "hub-inst-test",
				log: logger,
				snapshot: func(context.Context) hubInstanceSnapshot {
					panic(tc.val)
				},
			}

			assert.NotPanics(t, func() {
				reg.safeTick(context.Background())
			})
			assert.True(t, reg.writeUncertain.Load(), "panicked tick must mark writeUncertain")

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"hub instance registry: tick panicked; continuing", tc.wantPanicType)
			assert.Equal(t, "hub-inst-test", rec["instance_id"])
			assert.Equal(t, float64(0), rec["suppressed_since_last_log"])
		})
	}
}

func TestRecoverRedaction_TokenBudgetBreachHandleCrossing(t *testing.T) {
	const secret = "scion_SECRET_BUDGET_BREACH_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			h := &BudgetBreachHandler{
				store:  &hubstorefakes.HookStore{},
				server: &Server{},
				logger: logger,
				enabledFn: func() bool {
					panic(tc.val)
				},
			}
			crossing := BudgetThresholdCrossing{
				LimitName:   store.LimitLLMTokensPerProjectDay,
				ScopeKind:   store.UsageScopeKindProject,
				ScopeID:     "proj-1",
				CrossedBits: store.UsageBudgetThresholdBit100,
			}

			assert.NotPanics(t, func() {
				h.handleCrossing(context.Background(), crossing)
			})

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"token budget breach handler panicked; recovered", tc.wantPanicType)
			assert.Equal(t, crossing.LimitName, rec["limit"])
			assert.Equal(t, crossing.ScopeKind, rec["scope_kind"])
			assert.Equal(t, crossing.ScopeID, rec["scope_id"])
		})
	}
}

func TestRecoverRedaction_TokenBudgetReevalEntitlement(t *testing.T) {
	const secret = "scion_SECRET_REEVAL_ENTITLEMENT_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			e := &TokenBudgetEvaluator{
				store:     &hubstorefakes.HookStore{},
				quota:     &QuotaService{},
				logger:    logger,
				enabledFn: func() bool { return true },
				nowFn: func() time.Time {
					panic(tc.val)
				},
			}
			def := &store.LimitDefinition{
				ID:           "lim-1",
				Name:         store.LimitLLMTokensPerProjectDay,
				ResourceType: store.LimitResourceTypeLLMTokens,
			}
			binding := &store.EntitlementBinding{
				ID:          "bind-1",
				SubjectType: store.EntitlementSubjectSystemDefault,
				ScopeType:   store.QuotaScopeProject,
				ScopeID:     "proj-1",
			}

			e.ScheduleReevaluateAfterEntitlementChange(context.Background(), def, binding)
			e.reevalWG.Wait()
			assert.Equal(t, int64(1), e.EvalErrors())

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"panic in async token budget entitlement re-evaluation", tc.wantPanicType)
			assert.Equal(t, def.Name, rec["limit"])
		})
	}
}

func TestRecoverRedaction_TokenBudgetReevalLimitDefault(t *testing.T) {
	const secret = "scion_SECRET_REEVAL_DEFAULT_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			e := &TokenBudgetEvaluator{
				store:     &hubstorefakes.HookStore{},
				quota:     &QuotaService{},
				logger:    logger,
				enabledFn: func() bool { return true },
				nowFn: func() time.Time {
					panic(tc.val)
				},
			}
			def := &store.LimitDefinition{
				ID:           "lim-2",
				Name:         store.LimitLLMTokensPerUserDay,
				ResourceType: store.LimitResourceTypeLLMTokens,
			}

			e.ScheduleReevaluateAfterLimitDefaultChange(context.Background(), def)
			e.reevalWG.Wait()
			assert.Equal(t, int64(1), e.EvalErrors())

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"panic in async token budget limit-default re-evaluation", tc.wantPanicType)
			assert.Equal(t, def.Name, rec["limit"])
		})
	}
}

func TestRecoverRedaction_TokenBudgetThresholdHook(t *testing.T) {
	const secret = "scion_SECRET_THRESHOLD_HOOK_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			e := &TokenBudgetEvaluator{logger: logger}
			e.SetThresholdHook(func(context.Context, BudgetThresholdCrossing) {
				panic(tc.val)
			})
			crossing := BudgetThresholdCrossing{
				LimitName:      store.LimitLLMTokensPerUserProjectDay,
				ScopeKind:      store.UsageScopeKindUserProject,
				ScopeID:        "user-1",
				ProjectScopeID: "proj-1",
				NewState:       store.UsageBudgetStateExhausted,
			}

			assert.NotPanics(t, func() {
				e.fireThresholdHook(context.Background(), crossing)
			})
			assert.Equal(t, int64(1), e.HookPanics())

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"token budget threshold hook panicked; recovered", tc.wantPanicType)
			assert.Equal(t, crossing.LimitName, rec["limit"])
			assert.Equal(t, crossing.ScopeKind, rec["scope_kind"])
			assert.Equal(t, crossing.ScopeID, rec["scope_id"])
			assert.Equal(t, crossing.ProjectScopeID, rec["project_scope_id"])
			assert.Equal(t, crossing.NewState, rec["new_state"])
		})
	}
}

func TestRecoverRedaction_SchedulerLaunchReaperTick(t *testing.T) {
	const secret = "scion_SECRET_LAUNCH_REAPER_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			s := &Scheduler{log: logger}

			assert.NotPanics(t, func() {
				s.runLaunchReaperTick(context.Background(), func(context.Context) {
					panic(tc.val)
				})
			})

			assertWorkerPanicRedacted(t, logs, secret,
				"Scheduler: launch reaper tick panicked", tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_SchedulerRecurringHandler(t *testing.T) {
	const secret = "scion_SECRET_RECURRING_HANDLER_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			s := &Scheduler{
				log:    logger,
				stopCh: make(chan struct{}),
			}
			handler := RecurringHandler{
				Name: "test-recurring-job",
				Fn: func(context.Context) {
					panic(tc.val)
				},
			}

			s.launchRecurringHandler(context.Background(), handler, 1, false)
			s.wg.Wait()

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"Scheduler: recurring handler panicked", tc.wantPanicType)
			assert.Equal(t, "test-recurring-job", rec["name"])
		})
	}
}

func TestRecoverRedaction_PostgresEventPublisherOnListen(t *testing.T) {
	const secret = "scion_SECRET_PG_ON_LISTEN_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			p := &PostgresEventPublisher{log: logger}
			p.AddOnListen(func() {
				panic(tc.val)
			})

			p.runOnListen()
			require.Eventually(t, func() bool {
				return findWorkerRecoverLogRecord(logs.Records(t), "Listen callback panicked") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected Listen callback panicked log record")

			assertWorkerPanicRedacted(t, logs, secret,
				"Listen callback panicked", tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_PostgresEventPublisherOnReconnect(t *testing.T) {
	const secret = "scion_SECRET_PG_ON_RECONNECT_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newWorkerRecoverLogger()
			p := &PostgresEventPublisher{log: logger}
			p.SetOnReconnect(func() {
				panic(tc.val)
			})

			p.runOnReconnect()
			require.Eventually(t, func() bool {
				return findWorkerRecoverLogRecord(logs.Records(t), "Reconnect callback panicked") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected Reconnect callback panicked log record")

			assertWorkerPanicRedacted(t, logs, secret,
				"Reconnect callback panicked", tc.wantPanicType)
		})
	}
}

func TestRecoverRedaction_IntegrationHealthQuery(t *testing.T) {
	const secret = "scion_SECRET_INTEGRATION_HEALTH_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWorkerDefaultLogs(t)
			srv := &Server{}
			mgr := panicIntegrationManager{val: tc.val}

			f := srv.integrationHealthQuery(mgr, "slack-plugin")
			<-f.done
			assert.Equal(t, "slack-plugin", f.row.Name)
			assert.Equal(t, "unknown", f.row.Health)

			rec := assertWorkerPanicRedacted(t, logs, secret,
				"hub instance registry: integration health query panicked", tc.wantPanicType)
			assert.Equal(t, "slack-plugin", rec["integration"])
		})
	}
}

func TestRecoverRedaction_RunOnListening(t *testing.T) {
	const secret = "scion_SECRET_ON_LISTENING_9876543210"

	for _, tc := range workerPanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWorkerDefaultLogs(t)

			assert.NotPanics(t, func() {
				runOnListening(func() {
					panic(tc.val)
				})
			})

			assertWorkerPanicRedacted(t, logs, secret,
				"On-listening hook panicked", tc.wantPanicType)
		})
	}
}
