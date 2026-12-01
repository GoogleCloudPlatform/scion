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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type lifecycleRecoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *lifecycleRecoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *lifecycleRecoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *lifecycleRecoverLogCapture) parseRecords() ([]map[string]any, error) {
	raw := strings.TrimSpace(c.String())
	if raw == "" {
		return nil, nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func (c *lifecycleRecoverLogCapture) Records(t *testing.T) []map[string]any {
	t.Helper()
	out, err := c.parseRecords()
	require.NoError(t, err, "invalid JSON log output:\n%s", c.String())
	return out
}

func newLifecycleRecoverLogger() (*slog.Logger, *lifecycleRecoverLogCapture) {
	cap := &lifecycleRecoverLogCapture{}
	logger := slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, cap
}

func captureLifecycleDefaultLogs(t *testing.T) *lifecycleRecoverLogCapture {
	t.Helper()
	logger, cap := newLifecycleRecoverLogger()
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findLifecycleRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type lifecyclePanicSecretPayload struct {
	Token string
}

type lifecyclePanicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func lifecyclePanicSentinelCases(secret string) []lifecyclePanicSentinelCase {
	return []lifecyclePanicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: lifecyclePanicSecretPayload{Token: secret}, wantPanicType: "hub.lifecyclePanicSecretPayload"},
	}
}

func assertLifecyclePanicRedacted(t *testing.T, logs *lifecycleRecoverLogCapture, secret, wantMsg, wantPanicType string) map[string]any {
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

	panicRec := findLifecycleRecoverLogRecord(records, wantMsg)
	require.NotNil(t, panicRec, "expected panic log record %q; got:\n%s", wantMsg, allLogs)
	assert.Equal(t, wantPanicType, panicRec["panic_type"])
	return panicRec
}

type lifecyclePanicDeduper struct {
	val any
}

func (d lifecyclePanicDeduper) IsTransition(context.Context, string, string) (bool, error) {
	panic(d.val)
}

func (d lifecyclePanicDeduper) Forget(context.Context, string) error {
	return nil
}

type lifecyclePanicHookExecutor struct {
	val any
}

func (e lifecyclePanicHookExecutor) Execute(context.Context, *store.LifecycleHook, *store.Agent, string) error {
	panic(e.val)
}

func TestRecoverRedaction_DeleteEngineRun(t *testing.T) {
	const secret = "scion_SECRET_DELETE_ENGINE_RUN_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnGetAgent: func(context.Context, string) (*store.Agent, error) {
					panic(tc.val)
				},
				OnUpdateAgentDeletion: func(context.Context, string, store.DeletionPredicate, store.DeletionFields) (int, error) {
					return 0, nil
				},
				OnListUserDeletionAgentsForAgent: func(context.Context, string) ([]store.UserDeletionAgent, error) {
					return nil, nil
				},
			}
			srv := &Server{store: st, agentLifecycleLog: logger}
			plan := &agentDeletionPlan{
				snapshot: &store.Agent{ID: "ag-del-run-1"},
				claim:    41,
			}

			out := <-srv.runAgentDeletion(context.Background(), plan)
			srv.userDeletionWork.stop(context.Background(), time.Second, time.Second)

			assert.Equal(t, deletionOutcomeFailed, out.kind)
			assert.Equal(t, store.DeletionCodeAbandoned, out.code)
			assert.NotContains(t, out.message, secret)

			rec := assertLifecyclePanicRedacted(t, logs, secret, "delete engine panicked", tc.wantPanicType)
			assert.Equal(t, "ag-del-run-1", rec["agent_id"])
			assert.Equal(t, float64(41), rec["claim"])
			assert.Equal(t, false, rec["finished"])
		})
	}
}

func TestRecoverRedaction_DeleteEngineTailStep(t *testing.T) {
	const secret = "scion_SECRET_DELETE_TAIL_STEP_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			e := &deletionEngine{
				s: &Server{agentLifecycleLog: logger},
				plan: &agentDeletionPlan{
					snapshot: &store.Agent{ID: "ag-del-tail-1"},
				},
			}

			assert.NotPanics(t, func() {
				e.tailStep("quota-release", func() {
					panic(tc.val)
				})
			})

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"delete engine: post-finish step panicked", tc.wantPanicType)
			assert.Equal(t, "ag-del-tail-1", rec["agent_id"])
			assert.Equal(t, "quota-release", rec["step"])
		})
	}
}

func TestRecoverRedaction_DeleteEngineStartRenewal(t *testing.T) {
	const secret = "scion_SECRET_DELETE_RENEWAL_9876543210"

	origInterval := deleteLeaseRenewInterval
	deleteLeaseRenewInterval = 10 * time.Millisecond
	t.Cleanup(func() { deleteLeaseRenewInterval = origInterval })

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnUpdateAgentDeletion: func(context.Context, string, store.DeletionPredicate, store.DeletionFields) (int, error) {
					panic(tc.val)
				},
			}
			base := context.Background()
			engineCtx, cancel := context.WithCancelCause(base)
			defer cancel(nil)
			e := &deletionEngine{
				s:      &Server{store: st, agentLifecycleLog: logger},
				plan:   &agentDeletionPlan{snapshot: &store.Agent{ID: "ag-del-renew-1"}, claim: 42},
				base:   base,
				ctx:    engineCtx,
				cancel: cancel,
			}

			e.startRenewal()
			<-e.renewDone
			assert.ErrorIs(t, context.Cause(engineCtx), errDeletionLeaseLapsing)

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"delete engine: lease renewal panicked", tc.wantPanicType)
			assert.Equal(t, "ag-del-renew-1", rec["agent_id"])
			assert.Equal(t, float64(42), rec["claim"])
		})
	}
}

func TestRecoverRedaction_OnAgentHalted(t *testing.T) {
	const secret = "scion_SECRET_AGENT_HALTED_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			ev := &LifecycleHookEvaluator{
				deduper: lifecyclePanicDeduper{val: tc.val},
				log:     logger,
			}
			srv := &Server{
				agentLifecycleLog:      logger,
				lifecycleHookEvaluator: ev,
			}
			agent := &store.Agent{
				ID:        "ag-halted-1",
				Slug:      "halted-worker",
				ProjectID: "proj-1",
			}

			done := srv.onAgentHalted(context.Background(), agent, string(state.PhaseRunning))
			<-done

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"halted agent notification panicked", tc.wantPanicType)
			assert.Equal(t, "ag-halted-1", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_BestEffortCleanupStep(t *testing.T) {
	const secret = "scion_SECRET_CLEANUP_STEP_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()

			err := runBestEffortCleanupStep(
				context.Background(),
				time.Second,
				logger,
				"revoke_creds",
				"",
				[]any{"agent_id", "ag-cleanup-1"},
				func(context.Context) error {
					panic(tc.val)
				},
			)
			require.ErrorIs(t, err, errCleanupStepPanicked)
			assert.NotContains(t, err.Error(), secret, "returned error must not contain panic value")

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"Recovered panic in best-effort cleanup step", tc.wantPanicType)
			assert.Equal(t, "revoke_creds", rec["step"])
			assert.Equal(t, "ag-cleanup-1", rec["agent_id"])
		})
	}
}

func allowAdminAuthz(st *hubstorefakes.HookStore, userID string) {
	st.OnGetUser = func(context.Context, string) (*store.User, error) {
		return &store.User{ID: userID, Email: "admin@example.com", Role: "admin", Status: "active"}, nil
	}
	st.OnGetEffectiveGroups = func(context.Context, string) ([]string, error) {
		return nil, nil
	}
	st.OnListRoleBindingsForPrincipals = func(context.Context, []store.PrincipalRef, []string, []string) ([]*store.RoleBinding, error) {
		return []*store.RoleBinding{
			{
				ID:               "rb-admin",
				RoleDefinitionID: "rd-admin",
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      userID,
				ScopeType:        store.RoleScopeSystem,
			},
		}, nil
	}
	st.OnGetRoleDefinitionsByIDs = func(context.Context, []string) (map[string]*store.RoleDefinition, error) {
		return map[string]*store.RoleDefinition{
			"rd-admin": {
				ID:          "rd-admin",
				Name:        "hub-admin",
				ScopeType:   store.RoleScopeSystem,
				Permissions: []string{"agent.stop_all", "skill.read"},
			},
		}, nil
	}
	st.OnListAccessConstraints = func(context.Context, int, int) ([]*store.AccessConstraint, error) {
		return nil, nil
	}
}

func TestRecoverRedaction_StopAllAgents(t *testing.T) {
	const secret = "scion_SECRET_STOP_ALL_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnListAgents: func(context.Context, store.AgentFilter, store.ListOptions) (*store.ListResult[store.Agent], error) {
					return &store.ListResult[store.Agent]{
						Items: []store.Agent{
							{ID: "ag-stopall-1", Name: "stopall-1", ProjectID: "proj-1", Phase: string(state.PhaseRunning)},
						},
					}, nil
				},
				OnGetAgent: func(context.Context, string) (*store.Agent, error) {
					panic(tc.val)
				},
			}
			allowAdminAuthz(st, "admin-1")
			srv := &Server{
				store:             st,
				authzService:      NewAuthzService(st, logger),
				agentLifecycleLog: logger,
			}

			admin := NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "api")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/agents/stop-all", nil)
			req = req.WithContext(contextWithIdentity(req.Context(), admin))
			w := httptest.NewRecorder()

			srv.handleStopAllAgents(w, req, "proj-1")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), secret, "HTTP response must not contain panic value")

			var resp StopAllAgentsResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, 1, resp.Failed)
			require.Len(t, resp.Results, 1)
			assert.Equal(t, "internal error stopping agent", resp.Results[0].Error)

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"stop-all: recovered panic stopping agent", tc.wantPanicType)
			assert.Equal(t, "ag-stopall-1", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_LifecycleHookExecuteSafe(t *testing.T) {
	const secret = "scion_SECRET_LIFECYCLE_HOOK_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			ev := &LifecycleHookEvaluator{
				executor: lifecyclePanicHookExecutor{val: tc.val},
				log:      logger,
			}
			hook := &store.LifecycleHook{ID: "hook-1", Name: "notify-hook"}
			agent := &store.Agent{ID: "ag-hook-1"}

			assert.NotPanics(t, func() {
				ev.executeHookSafe(context.Background(), hook, agent, store.LifecycleHookTriggerRunning)
			})

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"Panic in lifecycle hook executor (recovered)", tc.wantPanicType)
			assert.Equal(t, "hook-1", rec["hook_id"])
			assert.Equal(t, "notify-hook", rec["hook_name"])
			assert.Equal(t, store.LifecycleHookTriggerRunning, rec["trigger"])
			assert.Equal(t, "ag-hook-1", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_StopRunOnLimitsExceeded(t *testing.T) {
	const secret = "scion_SECRET_LIMITS_EXCEEDED_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnGetRuntimeBroker: func(context.Context, string) (*store.RuntimeBroker, error) {
					panic(tc.val)
				},
			}
			srv := &Server{
				store:             st,
				agentLifecycleLog: logger,
			}
			before := &store.Agent{
				ID:              "ag-limits-1",
				RunID:           "run-1",
				RuntimeBrokerID: "broker-1",
				Phase:           string(state.PhaseRunning),
				Activity:        string(state.ActivityThinking),
			}
			upd := store.AgentStatusUpdate{
				Activity:    string(state.ActivityLimitsExceeded),
				ReportRunID: "run-1",
			}

			srv.stopRunOnLimitsExceeded(context.Background(), before, upd)
			srv.limitsStopsInFlight.Wait()

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"limits_exceeded stop panicked", tc.wantPanicType)
			assert.Equal(t, "ag-limits-1", rec["agent_id"])
		})
	}
}

func TestRecoverRedaction_DeliverDeletedNotification(t *testing.T) {
	const secret = "scion_SECRET_DELETED_NOTIF_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLifecycleRecoverLogger()
			st := &hubstorefakes.HookStore{
				OnCreateNotification: func(context.Context, *store.Notification) error {
					panic(tc.val)
				},
			}
			nd := &NotificationDispatcher{
				store: st,
				log:   logger,
			}
			pending := &pendingDeletedNotification{
				sub: store.NotificationSubscription{
					ID:             "sub-del-1",
					ProjectID:      "proj-1",
					SubscriberType: store.SubscriberTypeUser,
					SubscriberID:   "user-1",
				},
				agent: store.Agent{
					ID:        "ag-notif-1",
					Slug:      "deleted-worker",
					ProjectID: "proj-1",
				},
			}

			assert.NotPanics(t, func() {
				nd.deliverDeletedNotification(context.Background(), pending)
			})

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"DELETED notification delivery panicked", tc.wantPanicType)
			assert.Equal(t, "ag-notif-1", rec["agent_id"])
			assert.Equal(t, "sub-del-1", rec["subscriptionID"])
		})
	}
}

func TestRecoverRedaction_SkillVersionDownloadCount(t *testing.T) {
	const secret = "scion_SECRET_SKILL_DL_COUNT_9876543210"

	for _, tc := range lifecyclePanicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLifecycleDefaultLogs(t)
			st := &hubstorefakes.HookStore{
				OnGetSkillBySlug: func(context.Context, string, string, string) (*store.Skill, error) {
					return &store.Skill{
						ID:    "skill-1",
						Name:  "my-skill",
						Slug:  "my-skill",
						Scope: store.SkillScopeGlobal,
					}, nil
				},
				OnResolveSkillVersion: func(context.Context, string, string) (*store.SkillVersion, error) {
					return &store.SkillVersion{
						ID:          "sv-1",
						SkillID:     "skill-1",
						Version:     "1.0.0",
						ContentHash: "sha256:abc",
					}, nil
				},
				OnIncrementSkillVersionDownloadCount: func(context.Context, string) error {
					panic(tc.val)
				},
			}
			allowAdminAuthz(st, "admin-1")
			srv := &Server{
				store:        st,
				authzService: NewAuthzService(st, slog.Default()),
			}
			admin := NewAuthenticatedUser("admin-1", "admin@example.com", "Admin", "admin", "api")
			uri, err := api.ParseSkillURI("skill://global/my-skill@1.0.0")
			require.NoError(t, err)

			entry, resolveErr := srv.resolveRegistrySkillRef(context.Background(), admin, "skill://global/my-skill@1.0.0", uri, "", "", "")
			require.Nil(t, resolveErr)
			require.NotNil(t, entry)

			require.Eventually(t, func() bool {
				recs, parseErr := logs.parseRecords()
				return parseErr == nil && findLifecycleRecoverLogRecord(recs, "panic incrementing skill version download count") != nil
			}, 5*time.Second, 10*time.Millisecond, "expected panic log record from skill download counter goroutine")

			rec := assertLifecyclePanicRedacted(t, logs, secret,
				"panic incrementing skill version download count", tc.wantPanicType)
			assert.Equal(t, "sv-1", rec["version_id"])
		})
	}
}
