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
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGuardAgentPhaseTransition_ReincarnationInFlightSuppressesStatus is the
// status-POST-path half of design §3.4 Amendment A11 item 2: a `sciontool
// /status` report racing an in-flight `scion reincarnate` migration (e.g. the
// OLD container's dying-gasp crash report, sent just as the worker tears it
// down to reprovision) must not clobber the fields the reincarnation worker
// owns — Phase, Activity, ExitCode, ExitReason, and Message — exactly like
// the existing suspended-sticky guard (Guard 0) already does for suspension.
func TestGuardAgentPhaseTransition_ReincarnationInFlightSuppressesStatus(t *testing.T) {
	for _, inFlightState := range []string{
		store.ReincarnationStatePending,
		store.ReincarnationStateStopping,
		store.ReincarnationStateProvisioning,
		store.ReincarnationStateStarting,
	} {
		t.Run(inFlightState, func(t *testing.T) {
			agent := &store.Agent{
				Phase:              "starting", // what the worker itself set
				Activity:           "",
				ReincarnationState: inFlightState,
			}
			ec := 137
			status := &store.AgentStatusUpdate{
				Phase:      "error",
				Activity:   "crashed",
				ExitCode:   &ec,
				ExitReason: "crashed",
				Message:    "container exited unexpectedly",
			}

			guardAgentPhaseTransition(agent, status)

			assert.Equal(t, "", status.Phase, "phase must be suppressed while a reincarnation is in flight")
			assert.Equal(t, "", status.Activity, "activity must be suppressed while a reincarnation is in flight")
			assert.Nil(t, status.ExitCode, "ExitCode must be suppressed while a reincarnation is in flight")
			assert.Equal(t, "", status.ExitReason, "ExitReason must be suppressed while a reincarnation is in flight")
			assert.Equal(t, "", status.Message, "Message must be suppressed while a reincarnation is in flight")
		})
	}
}

// TestGuardAgentPhaseTransition_ReincarnationNotInFlightAllowsStatus is the
// regression counterpart: neither ReincarnationStateNone (never migrated, or
// the previous migration already completed) nor ReincarnationStateFailed (a
// migration ended and the agent is independently owned again) should
// suppress a status update — a crash report must be processed completely
// normally in both cases, exactly as it always has been.
func TestGuardAgentPhaseTransition_ReincarnationNotInFlightAllowsStatus(t *testing.T) {
	for _, notInFlightState := range []string{
		store.ReincarnationStateNone,
		store.ReincarnationStateFailed,
	} {
		t.Run("state="+notInFlightState, func(t *testing.T) {
			agent := &store.Agent{
				Phase:              "running",
				Activity:           "working",
				ReincarnationState: notInFlightState,
			}
			ec := 137
			status := &store.AgentStatusUpdate{
				Phase:      "error",
				Activity:   "crashed",
				ExitCode:   &ec,
				ExitReason: "crashed",
				Message:    "container exited unexpectedly",
			}

			guardAgentPhaseTransition(agent, status)

			assert.Equal(t, "error", status.Phase)
			assert.Equal(t, "crashed", status.Activity)
			if assert.NotNil(t, status.ExitCode) {
				assert.Equal(t, 137, *status.ExitCode)
			}
			assert.Equal(t, "crashed", status.ExitReason)
			assert.Equal(t, "container exited unexpectedly", status.Message)
		})
	}
}

// TestGuardAgentPhaseTransition_SuspendedStillSuppressesStatus is a
// regression test for the pre-existing Guard 0 (suspended-sticky), pinning
// its behavior now that Guard 0b (reincarnation-sticky) sits next to it:
// suspension must still suppress Phase/Activity exactly as before.
func TestGuardAgentPhaseTransition_SuspendedStillSuppressesStatus(t *testing.T) {
	agent := &store.Agent{Phase: "suspended"}
	status := &store.AgentStatusUpdate{Phase: "stopped", Activity: "crashed"}

	guardAgentPhaseTransition(agent, status)

	assert.Equal(t, "", status.Phase)
	assert.Equal(t, "", status.Activity)
}

// TestUpdateAgentStatus_ReincarnationInFlight_PostedMessageDiscarded is the
// end-to-end half of Guard 0b's reincarnation-sticky rule (design Amendment
// A26.8): a self-reported status update carrying Phase and Activity while a
// migration is in flight must be entirely discarded by the real HTTP
// handler, not just by guardAgentPhaseTransition in isolation — the agent
// row must keep whatever the reincarnation worker itself wrote (e.g.
// "migrating to generation N"), never whatever a racing status POST tried to
// write.
func TestUpdateAgentStatus_ReincarnationInFlight_PostedMessageDiscarded(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = "starting"
	})
	// ReincarnationState is not a CreateAgent field (only a real reincarnate
	// or a direct UpdateAgent sets it), so it is set here the same way
	// TestReincarnateAgent_BackstopResetsOrphanAgentState does.
	agent.Message = "migrating to generation 2"
	agent.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, s.UpdateAgent(context.Background(), agent))
	require.NoError(t, s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{Message: "migrating to generation 2"}))

	// Simulate the OLD container's dying-gasp crash report racing the
	// migration — the exact scenario Guard 0b exists for.
	body, err := json.Marshal(store.AgentStatusUpdate{
		Phase: "error", Activity: "crashed", Message: "container exited unexpectedly",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/status", bytes.NewReader(body))
	req = req.WithContext(contextWithIdentity(req.Context(), agentIdentityFor(agent.ID, project.ID, ScopeAgentStatusUpdate)))
	rec := httptest.NewRecorder()
	srv.updateAgentStatus(rec, req, agent.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	final, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "migrating to generation 2", final.Message,
		"Guard 0b must block the status POST's Message from landing while a reincarnation is in flight")
	assert.Equal(t, "starting", final.Phase, "Phase must also stay blocked")
}

// TestUpdateAgentStatus_DispatchReadyAndHarnessReadyTiming is a regression test
// for the real startup/readiness status reports and adjacent startup_ms
// metadata parsing (see ptone/scion#2519, ptone/scion#4483, ptone/scion#4831):
//   - sciontool init sends running/initializing "Agent started" with
//     Metadata["startup_ms"] (see cmd/sciontool/commands/init.go).
//   - the harness SessionStart hook sends running/working "Session started".
//   - watchHarnessReady sends running/working (or running/idle when promptless)
//     "Harness ready" (hook mode) or "Harness started" (settle mode).
func TestUpdateAgentStatus_DispatchReadyAndHarnessReadyTiming(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(prevLogger)

	srv, s := testServer(t)
	ctx := context.Background()

	newAgent := func(t *testing.T, suffix string) *store.Agent {
		t.Helper()
		project := &store.Project{
			ID: tid("project-dr-" + suffix), Name: "Dispatch Ready Project " + suffix,
			Slug: "dispatch-ready-project-" + suffix,
		}
		require.NoError(t, s.CreateProject(ctx, project))
		agent := &store.Agent{
			ID: tid("agent-dr-" + suffix), Slug: "agent-dr-slug-" + suffix,
			Name: "Agent Dispatch Ready " + suffix, ProjectID: project.ID,
			Phase: string(state.PhaseStarting),
		}
		require.NoError(t, s.CreateAgent(ctx, agent))
		return agent
	}

	post := func(t *testing.T, agentID string, status store.AgentStatusUpdate) {
		t.Helper()
		body, err := json.Marshal(status)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/status", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	t.Run("Agent started with initializing and valid startup_ms logs dispatch-ready and startup timing", func(t *testing.T) {
		logBuf.Reset()
		agent := newAgent(t, "started")

		// Real wire shape of sciontool init's initial running report since
		// ptone/scion#4483 (cmd/sciontool/commands/init.go).
		post(t, agent.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
			Message:  "Agent started",
			Metadata: map[string]string{"startup_ms": "358"},
		})

		logged := logBuf.String()
		assert.Contains(t, logged, "agent reported startup timing", "startup_ms line must fire")
		assert.Contains(t, logged, "startup_ms=358")
		assert.Contains(t, logged, "dispatch ready: Agent started status received",
			"the dispatch-ready since_create_ms line must fire on the initializing Agent started report")
		assert.Contains(t, logged, "since_create_ms=")
		assert.NotContains(t, logged, "harness ready",
			"the harness-ready line must not fire for an Agent started report")
	})

	t.Run("Agent started with working activity does not log dispatch-ready", func(t *testing.T) {
		logBuf.Reset()
		agent := newAgent(t, "started-working")

		post(t, agent.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWorking),
			Message:  "Agent started",
		})

		logged := logBuf.String()
		assert.NotContains(t, logged, "dispatch ready")
		assert.NotContains(t, logged, "harness ready")
	})

	t.Run("Session started logs harness-ready, not dispatch-ready", func(t *testing.T) {
		logBuf.Reset()
		agent := newAgent(t, "session")

		// Real wire shape of the harness SessionStart hook (see
		// TestHubHandler_SessionStart_WirePayloadShape in
		// pkg/sciontool/hooks/handlers/hub_test.go for the sending side).
		post(t, agent.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWorking),
			Message:  "Session started",
		})

		logged := logBuf.String()
		assert.Contains(t, logged, "harness ready: SessionStart status received",
			"the harness-ready since_create_ms line must fire on a Session started report")
		assert.Contains(t, logged, "since_create_ms=")
		assert.NotContains(t, logged, "dispatch ready",
			"the dispatch-ready (Agent started) line must not fire for a Session started report")
		assert.NotContains(t, logged, "agent reported startup timing")
	})

	for _, tc := range []struct {
		suffix   string
		activity state.Activity
		message  string
	}{
		{"harness-ready-working", state.ActivityWorking, "Harness ready"},
		{"harness-ready-idle", state.ActivityIdle, "Harness ready"},
		{"harness-started-working", state.ActivityWorking, "Harness started"},
		{"harness-started-idle", state.ActivityIdle, "Harness started"},
	} {
		t.Run(tc.suffix+" logs harness-ready, not dispatch-ready", func(t *testing.T) {
			logBuf.Reset()
			agent := newAgent(t, tc.suffix)

			post(t, agent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(tc.activity),
				Message:  tc.message,
			})

			logged := logBuf.String()
			assert.Contains(t, logged, "harness ready: "+tc.message+" status received",
				"the harness-ready since_create_ms line must fire on "+tc.message)
			assert.Contains(t, logged, "since_create_ms=")
			assert.NotContains(t, logged, "dispatch ready")
		})
	}

	for i, malformed := range []string{"abc", "", "12x"} {
		t.Run(fmt.Sprintf("malformed startup_ms %q never logs the raw value", malformed), func(t *testing.T) {
			logBuf.Reset()
			agent := newAgent(t, fmt.Sprintf("malformed-%d", i))

			post(t, agent.ID, store.AgentStatusUpdate{
				Metadata: map[string]string{"startup_ms": malformed},
			})

			logged := logBuf.String()
			assert.NotContains(t, logged, "agent reported startup timing",
				"an unparseable startup_ms must never produce a startup-timing line")
			if malformed != "" {
				assert.NotContains(t, logged, malformed,
					"the unparseable raw startup_ms value must never be logged")
			}
		})
	}

	t.Run("absent metadata logs nothing startup- or dispatch-related", func(t *testing.T) {
		logBuf.Reset()
		agent := newAgent(t, "nometa")

		post(t, agent.ID, store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityWorking),
		})

		logged := logBuf.String()
		assert.NotContains(t, logged, "agent reported startup timing")
		assert.NotContains(t, logged, "dispatch ready")
		assert.NotContains(t, logged, "harness ready")
	})
}

// TestStatusUpdateIsEmpty_EveryFieldCounts catches drift between
// store.AgentStatusUpdate and statusUpdateIsEmpty: a field added to the
// struct but not to the predicate would let a report carrying only that
// field be dropped as a guarded no-op ({"applied":false}) during a delete
// or reincarnation. Each field is set to a non-zero value in turn.
func TestStatusUpdateIsEmpty_EveryFieldCounts(t *testing.T) {
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{}), "the zero value is empty")
	// IfRunID is a precondition on the write, not a field being written
	// (ptone/scion#2550): an update carrying only IfRunID writes nothing.
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{IfRunID: "x"}), "an update with only IfRunID is empty")
	// StartWrite only selects which delete guard applies to the write
	// (GoogleCloudPlatform/scion#2679); on its own it writes nothing.
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{StartWrite: true}), "an update with only StartWrite is empty")
	// IfPhase and IfNotTerminalPhase, like IfRunID, are preconditions on the
	// write (ptone/scion#3414, ptone/scion#9919); on their own they write nothing.
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{IfPhase: "x"}), "an update with only IfPhase is empty")
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{IfNotTerminalPhase: true}), "an update with only IfNotTerminalPhase is empty")
	// GuardReincarnation only turns on the store's reincarnation guard for
	// the write (ptone/scion#2887); on its own it writes nothing.
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{GuardReincarnation: true}), "an update with only GuardReincarnation is empty")
	// SkipContainerStatusIfDeleteHeld only extends the store's delete guard
	// to ContainerStatus (ptone/scion#3886); on its own it writes nothing.
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{SkipContainerStatusIfDeleteHeld: true}), "an update with only SkipContainerStatusIfDeleteHeld is empty")
	// ContainerStatusIf and RuntimeStateIf only condition ContainerStatus /
	// RuntimeState writes on the locked row (ptone/scion#11401); on their own
	// they write nothing.
	emptyStr := ""
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{ContainerStatusIf: &emptyStr}), "an update with only ContainerStatusIf is empty")
	require.True(t, statusUpdateIsEmpty(store.AgentStatusUpdate{RuntimeStateIf: &emptyStr}), "an update with only RuntimeStateIf is empty")

	// Negative JSON decode check at the handleAgentStatus request-body layer:
	// ContainerStatusIf and RuntimeStateIf carry json:"-" and must never be
	// populated from external HTTP JSON payloads.
	t.Run("json_ignores_conditional_preconditions", func(t *testing.T) {
		var body struct {
			store.AgentStatusUpdate
			SSHHostKey string `json:"sshHostKey,omitempty"`
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test/status", bytes.NewBufferString(`{
			"containerStatus": "running",
			"runtimeState": "container:1",
			"containerStatusIf": "stopped",
			"ContainerStatusIf": "stopped",
			"container_status_if": "stopped",
			"runtimeStateIf": "container:0",
			"RuntimeStateIf": "container:0",
			"runtime_state_if": "container:0",
			"sshHostKey": "ssh-ed25519 AAAA"
		}`))
		require.NoError(t, readJSON(req, &body))
		assert.Equal(t, "running", body.ContainerStatus)
		assert.Equal(t, "container:1", body.RuntimeState)
		assert.Equal(t, "ssh-ed25519 AAAA", body.SSHHostKey)
		assert.Nil(t, body.ContainerStatusIf, "ContainerStatusIf must not decode from status request JSON")
		assert.Nil(t, body.RuntimeStateIf, "RuntimeStateIf must not decode from status request JSON")
	})

	// statusUpdatePreconditionFields are AgentStatusUpdate fields that only
	// condition the write and so do not make an update non-empty.
	// ReportSource, ReportRunID, Restore and Result (ptone/scion#4853), and
	// ReportAgentToken (the restart window), likewise only
	// condition or report on the write.
	// SuspendReason (ptone/scion#7826) qualifies a Phase write and writes
	// nothing on its own.
	statusUpdatePreconditionFields := map[string]bool{"IfPhase": true, "IfNotTerminalPhase": true, "IfRunID": true, "IfIdleSuspendCommit": true, "IfIdleSuspendRecover": true,
		"IfNoStartClaim": true, "IfNoActiveIdleClaim": true, "IfAutoWakeReason": true, "StartWrite": true, "SkipContainerStatusIfDeleteHeld": true, "GuardReincarnation": true,
		"ContainerStatusIf": true, "RuntimeStateIf": true,
		"ReportSource": true, "ReportRunID": true, "ReportAgentToken": true, "Restore": true, "Result": true, "CapturePriorAgent": true,
		"SuspendReason": true, "RetainedActivity": true, "RetainedMessage": true, "BackgroundLivenessCaps": true, "PreserveLastSeen": true}

	typ := reflect.TypeOf(store.AgentStatusUpdate{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if statusUpdatePreconditionFields[field.Name] {
			continue
		}
		t.Run(field.Name, func(t *testing.T) {
			var su store.AgentStatusUpdate
			v := reflect.ValueOf(&su).Elem().Field(i)
			switch v.Kind() {
			case reflect.String:
				v.SetString("x")
			case reflect.Bool:
				v.SetBool(true)
			case reflect.Pointer:
				elem := reflect.New(v.Type().Elem())
				v.Set(elem)
			case reflect.Map:
				m := reflect.MakeMap(v.Type())
				m.SetMapIndex(reflect.ValueOf("k").Convert(v.Type().Key()), reflect.Zero(v.Type().Elem()))
				v.Set(m)
			case reflect.Slice:
				s := reflect.MakeSlice(v.Type(), 1, 1)
				v.Set(s)
			default:
				t.Fatalf("unhandled kind %s for AgentStatusUpdate.%s: extend this test and statusUpdateIsEmpty", v.Kind(), field.Name)
			}
			require.False(t, reflect.ValueOf(su).IsZero(), "sanity: the field must be non-zero")
			assert.False(t, statusUpdateIsEmpty(su),
				"statusUpdateIsEmpty must report false when AgentStatusUpdate.%s is set", field.Name)
		})
	}
}

// reincarnateBeforeStatusStore sets the agent's ReincarnationState just
// before the first UpdateAgentStatus reaches the store, as if a
// reincarnation started after the status handler read the agent. It acts
// only once its fault switch is armed; before that it is a pass-through.
type reincarnateBeforeStatusStore struct {
	store.Store
	fault *storeFaultSwitch
	t     *testing.T
	done  bool
}

func (r *reincarnateBeforeStatusStore) UpdateAgentStatus(ctx context.Context, id string, su store.AgentStatusUpdate) error {
	if r.fault.Active() && !r.done {
		r.done = true
		a, err := r.GetAgent(ctx, id)
		require.NoError(r.t, err)
		a.ReincarnationState = store.ReincarnationStateStopping
		require.NoError(r.t, r.UpdateAgent(ctx, a))
	}
	return r.Store.UpdateAgentStatus(ctx, id, su)
}

// TestAgentStatusUpdate_ReincarnationStartedAfterRead covers the window
// between the status handler's read of the agent and its store write
// (ptone/scion#2887): a reincarnation that starts in between still keeps
// the report from moving the phase, because the handler marks the write
// GuardReincarnation and the store re-checks on the row it locks. The
// fields the reincarnation does not own still apply.
func TestAgentStatusUpdate_ReincarnationStartedAfterRead(t *testing.T) {
	srv, s, wrapped, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *reincarnateBeforeStatusStore {
		return &reincarnateBeforeStatusStore{Store: inner, fault: f, t: t}
	})
	ctx := context.Background()

	project := &store.Project{ID: tid("proj-reinc-race"), Name: "Reinc Race Project", Slug: "reinc-race-project"}
	require.NoError(t, s.CreateProject(ctx, project))
	agent := &store.Agent{
		ID: tid("agent-reinc-race"), Slug: "reinc-race-slug", Name: "Reinc Race Agent",
		ProjectID: project.ID, Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking),
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	fault.Arm()

	rec := postAgentStatusAsAgent(t, srv, agent,
		`{"phase":"error","activity":"crashed","message":"boom","exitCode":1,"exitReason":"crashed","containerStatus":"Exited (1)"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.True(t, wrapped.done, "the store wrapper must have run")

	after, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStateStopping, after.ReincarnationState)
	assert.Equal(t, string(state.PhaseRunning), after.Phase, "the phase must not change")
	assert.Equal(t, string(state.ActivityWorking), after.Activity)
	assert.Empty(t, after.Message)
	assert.Nil(t, after.ExitCode)
	assert.Empty(t, after.ExitReason)
	assert.Equal(t, "Exited (1)", after.ContainerStatus, "the unguarded field must be written")
}

func TestRecoverStoppedSelfReport_SameRun(t *testing.T) {
	exitZero := 0
	exitOne := 1
	tests := []struct {
		name      string
		agent     *store.Agent
		status    store.AgentStatusUpdate
		wantPhase string
	}{
		{
			name: "recovers stopped to running on same-run active hook",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityExecuting),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: string(state.PhaseRunning),
		},
		{
			name: "does not recover when run intent is stopped",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentStopped,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityExecuting),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover for a different run",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-2",
				RunIntent: store.RunIntentRunning,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityThinking),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover for a run-less token",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityWorking),
				ReportAgentToken: true,
				ReportRunID:      "",
			},
			wantPhase: "",
		},
		{
			name: "does not recover for a non-agent token",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityWorking),
				ReportAgentToken: false,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover when exit code 0 is recorded",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
				ExitCode:  &exitZero,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityWorking),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover when non-zero exit code is recorded",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
				ExitCode:  &exitOne,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityWorking),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover when exit reason is recorded",
			agent: &store.Agent{
				Phase:      string(state.PhaseStopped),
				RunID:      "run-1",
				RunIntent:  store.RunIntentRunning,
				ExitReason: string(state.ExitReasonSignaled),
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityWorking),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
		{
			name: "does not recover for non-running activity",
			agent: &store.Agent{
				Phase:     string(state.PhaseStopped),
				RunID:     "run-1",
				RunIntent: store.RunIntentRunning,
			},
			status: store.AgentStatusUpdate{
				Activity:         string(state.ActivityCrashed),
				ReportAgentToken: true,
				ReportRunID:      "run-1",
			},
			wantPhase: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			su := tt.status
			store.RecoverStoppedSelfReport(tt.agent, &su)
			assert.Equal(t, tt.wantPhase, su.Phase)
		})
	}
}

func TestUpdateAgentStatus_RecoversStoppedPhaseOnSameRunActiveHook(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID: tid("proj-stopped-rec"), Name: "Stopped Recovery Project", Slug: "stopped-rec-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	newStoppedAgent := func(t *testing.T, suffix string, intent store.RunIntent) *store.Agent {
		t.Helper()
		a := &store.Agent{
			ID: tid("agent-stopped-rec-" + suffix), Slug: "stopped-rec-" + suffix,
			Name: "Stopped Recovery " + suffix, ProjectID: project.ID,
			Phase: string(state.PhaseStopped),
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		_, err := s.SetAgentRunID(ctx, a.ID, "run-1", nil)
		require.NoError(t, err)
		_, err = s.SetRunIntent(ctx, a.ID, intent)
		require.NoError(t, err)
		return a
	}

	postHook := func(t *testing.T, a *store.Agent, runID string, su store.AgentStatusUpdate) {
		t.Helper()
		body, err := json.Marshal(su)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+a.ID+"/status", bytes.NewReader(body))
		req = req.WithContext(agentClaimsCtx(req.Context(), a, runID, ScopeAgentStatusUpdate))
		rec := httptest.NewRecorder()
		srv.updateAgentStatus(rec, req, a.ID)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	t.Run("same-run active hook recovers stopped agent when RunIntent is running", func(t *testing.T) {
		a := newStoppedAgent(t, "recover", store.RunIntentRunning)
		postHook(t, a, "run-1", store.AgentStatusUpdate{
			Activity: string(state.ActivityExecuting),
			ToolName: "Bash",
		})
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Equal(t, string(state.ActivityExecuting), got.Activity)
	})

	t.Run("user-stopped agent stays stopped on late active hook", func(t *testing.T) {
		a := newStoppedAgent(t, "user-stop", store.RunIntentStopped)
		postHook(t, a, "run-1", store.AgentStatusUpdate{
			Activity: string(state.ActivityExecuting),
			ToolName: "Bash",
		})
		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase)
	})
}

func TestGuardAgentPhaseTransition_SuspendedDropsGenericShutdownMessage(t *testing.T) {
	suspended := &store.Agent{
		Phase:   string(state.PhaseSuspended),
		Message: "Waiting for PR review",
	}
	for _, msg := range []string{"Agent shutting down", "Agent stopped", "Session ended"} {
		su := store.AgentStatusUpdate{
			Phase:   string(state.PhaseStopped),
			Message: msg,
		}
		guardAgentPhaseTransition(suspended, &su)
		assert.Empty(t, su.Phase)
		assert.Empty(t, su.Message, "generic shutdown message %q must be dropped for suspended agent with retained message", msg)
	}

	// Non-generic message is left alone.
	su := store.AgentStatusUpdate{
		Phase:   string(state.PhaseStopped),
		Message: "custom note",
	}
	guardAgentPhaseTransition(suspended, &su)
	assert.Equal(t, "custom note", su.Message)
}

func TestUpdateAgentStatus_TerminalPhaseGuard(t *testing.T) {
	for _, tc := range []struct{ from, to string }{{"stopped", "error"}, {"stopped", "running"}, {"error", "running"}} {
		t.Run(tc.from+"_to_"+tc.to, func(t *testing.T) {
			srv, s := testServer(t)
			ctx := context.Background()
			project := &store.Project{ID: tid("terminal-proj"), Name: "Terminal", Slug: "terminal"}
			require.NoError(t, s.CreateProject(ctx, project))
			a := &store.Agent{ID: tid("terminal-agent"), Name: "Terminal Agent", Slug: "terminal-agent", ProjectID: project.ID, Phase: tc.from, Message: "original"}
			require.NoError(t, s.CreateAgent(ctx, a))
			_, err := s.SetAgentRunID(ctx, a.ID, "run-1", nil)
			require.NoError(t, err)
			body, err := json.Marshal(store.AgentStatusUpdate{Phase: tc.to, Message: "late report"})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+a.ID+"/status", bytes.NewReader(body))
			req = req.WithContext(agentClaimsCtx(req.Context(), a, "run-1", ScopeAgentStatusUpdate))
			rec := httptest.NewRecorder()
			srv.updateAgentStatus(rec, req, a.ID)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var result statusUpdateResult
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			assert.False(t, result.Applied)
			assert.Equal(t, "terminal_phase", result.Reason)
			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.from, got.Phase)
			assert.Equal(t, "original", got.Message)
		})
	}
}

func TestUpdateAgentStatus_ActivityRecoveryUsesLockedPhase(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name      string
		intent    store.RunIntent
		exitCode  *int
		changeRun bool
		explicit  string
		want      string
	}{
		{name: "same run activity", intent: store.RunIntentRunning, want: "running"},
		{name: "requested stop", intent: store.RunIntentStopped, want: "stopped"},
		{name: "confirmed exit", intent: store.RunIntentRunning, exitCode: &zero, want: "stopped"},
		{name: "replaced run", intent: store.RunIntentRunning, changeRun: true, want: "stopped"},
		{name: "explicit running", intent: store.RunIntentRunning, explicit: "running", want: "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			injected := false
			srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{Store: inner, Fault: f, OnUpdateAgentStatus: func(ctx context.Context, id string, update store.AgentStatusUpdate) error {
					if !injected && update.ReportSource == store.StatusReportSourceAgent {
						injected = true
						require.NoError(t, inner.UpdateAgentStatus(ctx, id, store.AgentStatusUpdate{Phase: "stopped", ExitCode: tc.exitCode}))
						_, err := inner.SetRunIntent(ctx, id, tc.intent)
						require.NoError(t, err)
						if tc.changeRun {
							_, err := inner.SetAgentRunID(ctx, id, "run-2", nil)
							require.NoError(t, err)
						}
					}
					return inner.UpdateAgentStatus(ctx, id, update)
				}}
			})
			project := &store.Project{ID: tid("recovery-race-project"), Name: "Recovery Race", Slug: "recovery-race"}
			require.NoError(t, st.CreateProject(ctx, project))
			a := &store.Agent{ID: tid("recovery-race-agent"), Name: "Recovery Race", Slug: "recovery-race-agent", ProjectID: project.ID, Phase: "starting"}
			require.NoError(t, st.CreateAgent(ctx, a))
			_, err := st.SetAgentRunID(ctx, a.ID, "run-1", nil)
			require.NoError(t, err)
			_, err = st.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
			require.NoError(t, err)
			fault.Arm()
			body, err := json.Marshal(store.AgentStatusUpdate{Phase: tc.explicit, Activity: "executing"})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+a.ID+"/status", bytes.NewReader(body))
			req = req.WithContext(agentClaimsCtx(req.Context(), a, "run-1", ScopeAgentStatusUpdate))
			rec := httptest.NewRecorder()
			srv.updateAgentStatus(rec, req, a.ID)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.True(t, injected)
			got, err := st.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Phase)
		})
	}
}
