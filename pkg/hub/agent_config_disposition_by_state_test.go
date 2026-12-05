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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentConfigPatch_SystemPromptDispositionByProvisionState pins when a
// system prompt edit takes effect, as the PATCH disposition and the GET
// editability report it, by the agent's state and whether its broker
// re-renders provision-rendered keys at start (changedFields, as the
// embedded broker advertises), with held edits off and on
// (ptone/scion#7544).
//
//   - provisioned, never started: a provision-only create rendered the
//     prompt on the broker. The first start keeps it unless the broker
//     re-renders, so the edit waits for a reincarnation, or is applied on
//     a re-rendering broker.
//   - running: with held edits the edit is saved, held for the next start
//     on a re-rendering broker and for a reincarnation otherwise; without
//     them a config PATCH of a live agent is refused.
//   - stopped with a container: a start reuses the provisioned files, as
//     for a provisioned agent.
func TestAgentConfigPatch_SystemPromptDispositionByProvisionState(t *testing.T) {
	const prompt = "be brief"
	sp := []string{"config.system_prompt"}
	tests := []struct {
		name  string
		phase state.Phase
		// rerendering: the broker advertises changedFields.
		rerendering bool
		heldEdits   bool
		// wantCode is the PATCH status; on 200 the lists below apply.
		wantCode    int
		wantApplied []string
		wantHeld    []string
		wantHFR     []string
		// wantPending is whether the prompt is saved in the pending
		// config rather than written to the inline config.
		wantPending bool
		wantEdit    EditDisposition
	}{
		{name: "provisioned, never started", phase: state.PhaseCreated,
			wantCode: http.StatusOK, wantHFR: sp, wantEdit: EditReincarnate},
		{name: "provisioned, never started, held edits", phase: state.PhaseCreated, heldEdits: true,
			wantCode: http.StatusOK, wantHFR: sp, wantPending: true, wantEdit: EditReincarnate},
		{name: "provisioned, never started, re-rendering broker", phase: state.PhaseCreated, rerendering: true,
			wantCode: http.StatusOK, wantApplied: sp, wantEdit: EditNow},
		{name: "provisioned, never started, re-rendering broker, held edits", phase: state.PhaseCreated, rerendering: true, heldEdits: true,
			wantCode: http.StatusOK, wantApplied: sp, wantEdit: EditNow},
		{name: "running", phase: state.PhaseRunning,
			wantCode: http.StatusConflict, wantEdit: EditLocked},
		{name: "running, held edits", phase: state.PhaseRunning, heldEdits: true,
			wantCode: http.StatusOK, wantHFR: sp, wantPending: true, wantEdit: EditReincarnate},
		{name: "running, re-rendering broker", phase: state.PhaseRunning, rerendering: true,
			wantCode: http.StatusConflict, wantEdit: EditLocked},
		{name: "running, re-rendering broker, held edits", phase: state.PhaseRunning, rerendering: true, heldEdits: true,
			wantCode: http.StatusOK, wantHeld: sp, wantPending: true, wantEdit: EditHeld},
		{name: "stopped with container", phase: state.PhaseStopped,
			wantCode: http.StatusOK, wantHFR: sp, wantEdit: EditReincarnate},
		{name: "stopped with container, held edits", phase: state.PhaseStopped, heldEdits: true,
			wantCode: http.StatusOK, wantHFR: sp, wantPending: true, wantEdit: EditReincarnate},
		{name: "stopped with container, re-rendering broker", phase: state.PhaseStopped, rerendering: true,
			wantCode: http.StatusOK, wantApplied: sp, wantEdit: EditNow},
		{name: "stopped with container, re-rendering broker, held edits", phase: state.PhaseStopped, rerendering: true, heldEdits: true,
			wantCode: http.StatusOK, wantApplied: sp, wantEdit: EditNow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			disp := &inlineCaptureDispatcher{reincarnateTestDispatcher: newReincarnateTestDispatcher()}
			srv, s, project, broker := setupReincarnateTestServer(t, disp)
			setHeldEditsExperiment(t, srv, tc.heldEdits)
			if tc.rerendering {
				setRerenderingBroker(t, s, broker)
			}
			agent := newPromptEditTestAgent(t, s, project, broker, tc.phase)

			assert.Equal(t, tc.wantEdit, getAgentEditability(t, srv, nil, agent.ID).Fields["config.system_prompt"].Disposition,
				"the editability agrees with the PATCH disposition")

			resp, code, body := patchAgentBody(t, srv, agent.ID, map[string]interface{}{
				"config": map[string]interface{}{"system_prompt": prompt},
			})
			require.Equal(t, tc.wantCode, code, body)
			if code != http.StatusOK {
				return
			}
			assert.Equal(t, nonNilStrings(tc.wantApplied), resp.Disposition.Applied)
			assert.Equal(t, nonNilStrings(tc.wantHeld), resp.Disposition.Held)
			assert.Equal(t, nonNilStrings(tc.wantHFR), resp.Disposition.HeldForReincarnate)
			if len(tc.wantHFR) == 0 {
				assert.Empty(t, resp.Warnings, "an edit the next start applies carries no reincarnation warning")
			}

			after := pendingReloadAgent(t, s, agent.ID)
			if tc.wantPending {
				require.NotNil(t, after.PendingConfig)
				assert.Equal(t, sp, pendingConfigKeys(after.PendingConfig))
			} else {
				assert.True(t, after.PendingConfig.IsEmpty(), "nothing is left pending")
				require.NotNil(t, after.AppliedConfig)
				require.NotNil(t, after.AppliedConfig.InlineConfig)
				assert.Equal(t, prompt, after.AppliedConfig.InlineConfig.SystemPrompt, "written to the inline config the next start sends")
			}
		})
	}
}

// TestAgentConfigPatch_BrokerLookupErrorWritesNothing: when the agent's
// broker record cannot be read, a config PATCH whose disposition depends on
// it answers 503 and writes nothing, instead of reporting an edit the
// broker applies at the next start as held for reincarnation
// (ptone/scion#7544). Without held edits, an edit whose disposition does
// not depend on the broker (a model change) needs no lookup and succeeds.
// With held edits the broker decides how the request and the pending keys
// are split, so every config PATCH needs it.
func TestAgentConfigPatch_BrokerLookupErrorWritesNothing(t *testing.T) {
	for _, heldEdits := range []bool{false, true} {
		name := "held edits off"
		if heldEdits {
			name = "held edits on"
		}
		t.Run(name, func(t *testing.T) {
			disp := &inlineCaptureDispatcher{reincarnateTestDispatcher: newReincarnateTestDispatcher()}
			srv, s, project, broker := setupReincarnateTestServer(t, disp)
			_, fault := installBrokerReadFault(t, srv)
			setHeldEditsExperiment(t, srv, heldEdits)
			setRerenderingBroker(t, s, broker)
			agent := newPromptEditTestAgent(t, s, project, broker, state.PhaseCreated)
			fault.Arm()

			_, code, body := patchAgentBody(t, srv, agent.ID, map[string]interface{}{
				"config": map[string]interface{}{"system_prompt": "be brief"},
			})
			require.Equal(t, http.StatusServiceUnavailable, code, body)
			assert.Contains(t, body, brokerUnavailableMessage)
			after := pendingReloadAgent(t, s, agent.ID)
			assert.Equal(t, agent.StateVersion, after.StateVersion, "nothing written")
			assert.Empty(t, after.AppliedConfig.InlineConfig.SystemPrompt)
			assert.True(t, after.PendingConfig.IsEmpty())

			_, code, body = patchAgentBody(t, srv, agent.ID, map[string]interface{}{
				"config": map[string]interface{}{"model": "other-model"},
			})
			if heldEdits {
				require.Equal(t, http.StatusServiceUnavailable, code, body)
				assert.Equal(t, agent.StateVersion, pendingReloadAgent(t, s, agent.ID).StateVersion, "nothing written")
			} else {
				require.Equal(t, http.StatusOK, code, body)
			}
		})
	}
}

// TestAgentPendingConfig_StartRefusedOnBrokerLookupError: a start that
// folds held edits while the agent's broker record cannot be read is
// refused before its dispatch, with a 503, and writes nothing
// (ptone/scion#7544). Without the refusal the fold would treat the broker
// as not re-rendering: the held system prompt would stay pending as
// reincarnation-only and the start would be dispatched without it.
func TestAgentPendingConfig_StartRefusedOnBrokerLookupError(t *testing.T) {
	disp := &inlineCaptureDispatcher{reincarnateTestDispatcher: newReincarnateTestDispatcher()}
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *startSupportReadFaultStore {
		return &startSupportReadFaultStore{Store: inner, fault: f}
	})
	setHeldEditsExperiment(t, srv, true)
	setRerenderingBroker(t, s, broker)
	agent := newPromptEditTestAgent(t, s, project, broker, state.PhaseRunning)

	resp := patchPending(t, srv, agent.ID, map[string]interface{}{
		"config": map[string]interface{}{"system_prompt": "be brief"},
	})
	require.Equal(t, []string{"config.system_prompt"}, resp.Disposition.Held, "applied by the next start on this broker")
	pendingLifecycleWarnings(t, srv, agent.ID, "stop")
	before := pendingReloadAgent(t, s, agent.ID)
	require.Equal(t, string(state.PhaseStopped), before.Phase)
	pendingBefore, appliedBefore := gateARowSnapshot(t, s, agent.ID)

	fault.Arm()
	rec := gateAStart(t, srv, agent.ID)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), pendingFoldBrokerUnavailableMessage)
	assert.Empty(t, disp.snapshot(), "no dispatch")
	after := pendingReloadAgent(t, s, agent.ID)
	assert.Equal(t, before.StateVersion, after.StateVersion, "nothing written")
	require.NotNil(t, after.PendingConfig)
	assert.Equal(t, []string{"config.system_prompt"}, pendingConfigKeys(after.PendingConfig))
	pendingAfter, appliedAfter := gateARowSnapshot(t, s, agent.ID)
	assert.Equal(t, pendingBefore, pendingAfter)
	assert.Equal(t, appliedBefore, appliedAfter)
}

// startSupportReadFaultStore fails, once armed, the runtime broker reads
// made by agentBrokerStartSupport (and the strict read under it), and lets
// every other read through: the start's own placement check reads the same
// record before the fold, so a fault on every read would refuse the start
// before the fold runs.
type startSupportReadFaultStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (f *startSupportReadFaultStore) GetRuntimeBroker(ctx context.Context, id string) (*store.RuntimeBroker, error) {
	if f.fault.Active() && calledFromAgentBrokerStartSupport() {
		return nil, errors.New("store unavailable")
	}
	return f.Store.GetRuntimeBroker(ctx, id)
}

// calledFromAgentBrokerStartSupport reports whether the caller's stack
// includes Server.agentBrokerStartSupport or Server.agentBrokerStartSupportStrict.
func calledFromAgentBrokerStartSupport() bool {
	pc := make([]uintptr, 64)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, ".(*Server).agentBrokerStartSupport") {
			return true
		}
		if !more {
			return false
		}
	}
}

// newPromptEditTestAgent is an agent in phase with a stored inline config
// and no system prompt, on broker.
func newPromptEditTestAgent(t *testing.T, s store.Store, project *store.Project, broker *store.RuntimeBroker, phase state.Phase) *store.Agent {
	t.Helper()
	a := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = string(phase)
		a.AppliedConfig.Model = "old-model"
		a.AppliedConfig.InlineConfig = &api.ScionConfig{
			Harness:  "claude",
			Model:    "old-model",
			MaxTurns: api.IntPtr(3),
		}
	})
	return pendingReloadAgent(t, s, a.ID)
}

// nonNilStrings returns v, or an empty non-nil list for nil, matching the
// disposition's lists, which are never null.
func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// provisionControlDispatcher wraps inlineCaptureDispatcher with configurable
// DispatchAgentProvision and DispatchAgentStart errors.
type provisionControlDispatcher struct {
	*inlineCaptureDispatcher
	provisionErr error
	startErr     error
	onProvision  func(ctx context.Context, agent *store.Agent)
}

func (d *provisionControlDispatcher) DispatchAgentProvision(ctx context.Context, agent *store.Agent) error {
	if d.onProvision != nil {
		d.onProvision(ctx, agent)
	}
	return d.provisionErr
}

func (d *provisionControlDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.startErr != nil {
		return d.startErr
	}
	return d.inlineCaptureDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

// TestAgentConfigPatch_FailedProvisionOnlyCreateAppliesAtFirstStart reproduces
// ptone/scion#7546: when a provision-only create's broker provision fails, the
// agent stays in phase created with nothing provisioned on the broker. Editing
// a provision-rendered key like system_prompt must apply directly (not be held
// for reincarnation) so the first start renders the new value.
func TestAgentConfigPatch_FailedProvisionOnlyCreateAppliesAtFirstStart(t *testing.T) {
	for _, heldEdits := range []bool{true, false} {
		name := "held edits off"
		if heldEdits {
			name = "held edits on"
		}
		t.Run(name, func(t *testing.T) {
			disp := &provisionControlDispatcher{
				inlineCaptureDispatcher: &inlineCaptureDispatcher{
					reincarnateTestDispatcher: newReincarnateTestDispatcher(),
				},
				provisionErr: errors.New("broker unreachable"),
			}
			srv, s, project := setupCreateAgentServer(t, disp)
			setHeldEditsExperiment(t, srv, heldEdits)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:          "failed-po-agent",
				ProjectID:     project.ID,
				ProvisionOnly: true,
				Config: &api.ScionConfig{
					Harness:      "claude",
					Model:        "old-model",
					SystemPrompt: "old prompt",
				},
			})
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var createResp CreateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
			require.NotNil(t, createResp.Agent)
			require.NotNil(t, createResp.Provisioned)
			assert.False(t, *createResp.Provisioned)
			agentID := createResp.Agent.ID

			// Editability must agree that config.system_prompt applies now,
			// and config.resources does not flag SubfieldClearUnsupported while unprovisioned.
			editability := getAgentEditability(t, srv, nil, agentID)
			assert.Equal(t, EditNow, editability.Fields["config.system_prompt"].Disposition)
			assert.False(t, editability.Fields["config.system_prompt"].ClearNeedsReincarnate)
			assert.False(t, editability.Fields["config.resources"].SubfieldClearUnsupported)

			// Editing system_prompt must apply directly with nothing held.
			patchResp, code, body := patchAgentBody(t, srv, agentID, map[string]interface{}{
				"config": map[string]interface{}{"system_prompt": "new prompt"},
			})
			require.Equal(t, http.StatusOK, code, body)
			assert.Equal(t, []string{"config.system_prompt"}, patchResp.Disposition.Applied)
			assert.Empty(t, patchResp.Disposition.Held)
			assert.Empty(t, patchResp.Disposition.HeldForReincarnate)
			assert.Empty(t, patchResp.Warnings)

			afterPatch := pendingReloadAgent(t, s, agentID)
			assert.True(t, afterPatch.PendingConfig.IsEmpty(), "nothing should be held")
			require.NotNil(t, afterPatch.AppliedConfig)
			require.NotNil(t, afterPatch.AppliedConfig.InlineConfig)
			assert.Equal(t, "new prompt", afterPatch.AppliedConfig.InlineConfig.SystemPrompt)
			assert.Empty(t, afterPatch.AppliedConfig.InlineConfig.ChangedFields)

			// First start must render the new value with no held edit.
			startRec := gateAStart(t, srv, agentID)
			require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
			starts := disp.snapshot()
			require.Len(t, starts, 1)
			assert.Equal(t, "new prompt", starts[0].inline.SystemPrompt)

			// Marker must be persisted during failure, hidden from API JSON,
			// and cleared once the first start succeeds.
			afterStart := pendingReloadAgent(t, s, agentID)
			require.NotNil(t, afterStart.AppliedConfig)
			assert.False(t, afterStart.AppliedConfig.ProvisionFailed, "marker must be cleared after successful start")
			assert.True(t, afterStart.PendingConfig.IsEmpty())

			// After stopping, subsequent system_prompt edits on this
			// non-rerendering broker must be held for reincarnation again, and
			// config.resources must report SubfieldClearUnsupported again.
			pendingLifecycleWarnings(t, srv, agentID, "stop")
			afterStopEdit := getAgentEditability(t, srv, nil, agentID)
			assert.Equal(t, EditReincarnate, afterStopEdit.Fields["config.system_prompt"].Disposition)
			assert.True(t, afterStopEdit.Fields["config.resources"].SubfieldClearUnsupported)
			patchAfterStop, code, body := patchAgentBody(t, srv, agentID, map[string]interface{}{
				"config": map[string]interface{}{"system_prompt": "third prompt"},
			})
			require.Equal(t, http.StatusOK, code, body)
			assert.Equal(t, []string{"config.system_prompt"}, patchAfterStop.Disposition.HeldForReincarnate)
		})
	}
}

// TestAgentConfigPatch_ProvisionOnlyFailureMarkerLifecycle verifies the
// remaining cases of ptone/scion#7546:
//   - successful provision-only create keeps holding system_prompt;
//   - failed start preserves ProvisionFailed until a later start succeeds;
//   - normal (non-provision-only) create leaves ProvisionFailed false;
//   - ProvisionFailed is never emitted in API JSON responses.
func TestAgentConfigPatch_ProvisionOnlyFailureMarkerLifecycle(t *testing.T) {
	t.Run("successful provision-only create keeps holding", func(t *testing.T) {
		disp := &provisionControlDispatcher{
			inlineCaptureDispatcher: &inlineCaptureDispatcher{
				reincarnateTestDispatcher: newReincarnateTestDispatcher(),
			},
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "ok-po-agent",
			ProjectID:     project.ID,
			ProvisionOnly: true,
			Config: &api.ScionConfig{
				Harness:      "claude",
				Model:        "old-model",
				SystemPrompt: "old prompt",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var createResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
		require.NotNil(t, createResp.Provisioned)
		assert.True(t, *createResp.Provisioned)
		agentID := createResp.Agent.ID

		stored := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, stored.AppliedConfig)
		assert.False(t, stored.AppliedConfig.ProvisionFailed)

		okEdit := getAgentEditability(t, srv, nil, agentID)
		assert.Equal(t, EditReincarnate, okEdit.Fields["config.system_prompt"].Disposition)
		assert.True(t, okEdit.Fields["config.resources"].SubfieldClearUnsupported)

		patchResp, code, body := patchAgentBody(t, srv, agentID, map[string]interface{}{
			"config": map[string]interface{}{"system_prompt": "new prompt"},
		})
		require.Equal(t, http.StatusOK, code, body)
		assert.Empty(t, patchResp.Disposition.Applied)
		assert.Equal(t, []string{"config.system_prompt"}, patchResp.Disposition.HeldForReincarnate)

		afterPatch := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, afterPatch.PendingConfig)
		assert.Equal(t, []string{"config.system_prompt"}, pendingConfigKeys(afterPatch.PendingConfig))
		assert.Equal(t, "old prompt", afterPatch.AppliedConfig.InlineConfig.SystemPrompt)
	})

	t.Run("marker hidden from JSON, kept on failed start, cleared on later successful start", func(t *testing.T) {
		disp := &provisionControlDispatcher{
			inlineCaptureDispatcher: &inlineCaptureDispatcher{
				reincarnateTestDispatcher: newReincarnateTestDispatcher(),
			},
			provisionErr: errors.New("broker unreachable"),
			startErr:     fmt.Errorf("broker unreachable: %w", errStartRequestNotSent),
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "retry-start-agent",
			ProjectID:     project.ID,
			ProvisionOnly: true,
			Config: &api.ScionConfig{
				Harness:      "claude",
				Model:        "old-model",
				SystemPrompt: "old prompt",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "provisionFailed", "marker must not leak into API JSON")
		var createResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
		agentID := createResp.Agent.ID

		stored := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, stored.AppliedConfig)
		assert.True(t, stored.AppliedConfig.ProvisionFailed)

		// First start fails: marker must stay set.
		failStartRec := gateAStart(t, srv, agentID)
		require.NotEqual(t, http.StatusOK, failStartRec.Code)
		afterFailStart := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, afterFailStart.AppliedConfig)
		assert.True(t, afterFailStart.AppliedConfig.ProvisionFailed, "failed start must not clear marker")

		// Edit still applies directly while marker is set.
		patchResp, code, body := patchAgentBody(t, srv, agentID, map[string]interface{}{
			"config": map[string]interface{}{"system_prompt": "retry prompt"},
		})
		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, []string{"config.system_prompt"}, patchResp.Disposition.Applied)
		assert.Empty(t, patchResp.Disposition.HeldForReincarnate)

		// Second start succeeds: renders retry prompt and clears marker.
		disp.startErr = nil
		okStartRec := gateAStart(t, srv, agentID)
		require.Equal(t, http.StatusOK, okStartRec.Code, okStartRec.Body.String())
		starts := disp.snapshot()
		require.Len(t, starts, 1)
		assert.Equal(t, "retry prompt", starts[0].inline.SystemPrompt)

		afterOKStart := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, afterOKStart.AppliedConfig)
		assert.False(t, afterOKStart.AppliedConfig.ProvisionFailed, "successful start must clear marker")
	})

	t.Run("normal non-provision-only create unchanged", func(t *testing.T) {
		disp := &provisionControlDispatcher{
			inlineCaptureDispatcher: &inlineCaptureDispatcher{
				reincarnateTestDispatcher: newReincarnateTestDispatcher(),
			},
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "normal-create-agent",
			ProjectID:     project.ID,
			ProvisionOnly: false,
			Config: &api.ScionConfig{
				Harness:      "claude",
				Model:        "old-model",
				SystemPrompt: "old prompt",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var createResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
		assert.Nil(t, createResp.Provisioned)
		agentID := createResp.Agent.ID

		stored := pendingReloadAgent(t, s, agentID)
		require.NotNil(t, stored.AppliedConfig)
		assert.False(t, stored.AppliedConfig.ProvisionFailed)

		// Running agent with held edits holds system_prompt for reincarnation.
		assert.Equal(t, EditReincarnate, getAgentEditability(t, srv, nil, agentID).Fields["config.system_prompt"].Disposition)
	})

	t.Run("concurrent PATCH during failed provision preserves patched key alongside ProvisionFailed", func(t *testing.T) {
		disp := &provisionControlDispatcher{
			inlineCaptureDispatcher: &inlineCaptureDispatcher{
				reincarnateTestDispatcher: newReincarnateTestDispatcher(),
			},
			provisionErr: errors.New("broker unreachable"),
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		var patchedDuringProvision bool
		disp.onProvision = func(_ context.Context, agent *store.Agent) {
			// Simulate a concurrent PATCH of a T1 key arriving while
			// DispatchAgentProvision is in flight.
			_, code, body := patchAgentBody(t, srv, agent.ID, map[string]interface{}{
				"config": map[string]interface{}{"model": "patched-model"},
			})
			require.Equal(t, http.StatusOK, code, body)
			patchedDuringProvision = true
		}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "concurrent-patch-po-agent",
			ProjectID:     project.ID,
			ProvisionOnly: true,
			Config: &api.ScionConfig{
				Harness:      "claude",
				Model:        "old-model",
				SystemPrompt: "old prompt",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.True(t, patchedDuringProvision)
		var createResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createResp))
		require.NotNil(t, createResp.Provisioned)
		assert.False(t, *createResp.Provisioned)

		stored := pendingReloadAgent(t, s, createResp.Agent.ID)
		require.NotNil(t, stored.AppliedConfig)
		assert.True(t, stored.AppliedConfig.ProvisionFailed, "ProvisionFailed must be recorded")
		require.NotNil(t, stored.AppliedConfig.InlineConfig)
		assert.Equal(t, "patched-model", stored.AppliedConfig.InlineConfig.Model, "concurrent T1 PATCH must not be reverted by recording ProvisionFailed")
	})

	t.Run("async launch report clears ProvisionFailed on succeeded", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("lr-pf-proj"), Slug: "lr-pf-proj", Name: "LR PF Proj", Created: time.Now(), Updated: time.Now()}
		require.NoError(t, s.CreateProject(ctx, project))
		agent := &store.Agent{
			ID:              tid("lr-pf-agent"),
			Slug:            "lr-pf-agent",
			Name:            "lr-pf-agent",
			ProjectID:       project.ID,
			Phase:           string(state.PhaseCreated),
			RuntimeBrokerID: "broker-1",
			StateVersion:    1,
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig:    &api.ScionConfig{Harness: "claude", SystemPrompt: "prompt"},
				ProvisionFailed: true,
			},
			Created: time.Now(),
			Updated: time.Now(),
		}
		require.NoError(t, s.CreateAgent(ctx, agent))
		require.NoError(t, s.UpdateAgentStatus(ctx, agent.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStarting)}))
		launchID, err := s.BeginStartLaunch(ctx, agent.ID, store.LaunchKindStart, 5*time.Minute, store.BeginLaunchOptions{PriorPhase: string(state.PhaseCreated)})
		require.NoError(t, err)

		// Progress report must not clear ProvisionFailed.
		progRec := postLaunchReport(t, srv, "broker-1", agent.ID, "broker-1", AgentLaunchReport{
			LaunchID:   launchID,
			InstanceID: "inst-1",
			State:      "progress",
		})
		require.Equal(t, http.StatusOK, progRec.Code, progRec.Body.String())
		mid := pendingReloadAgent(t, s, agent.ID)
		require.NotNil(t, mid.AppliedConfig)
		assert.True(t, mid.AppliedConfig.ProvisionFailed, "progress launch report must not clear ProvisionFailed")

		// Succeeded report must clear ProvisionFailed.
		okRec := postLaunchReport(t, srv, "broker-1", agent.ID, "broker-1", AgentLaunchReport{
			LaunchID:   launchID,
			InstanceID: "inst-1",
			State:      "succeeded",
		})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		after := pendingReloadAgent(t, s, agent.ID)
		require.NotNil(t, after.AppliedConfig)
		assert.False(t, after.AppliedConfig.ProvisionFailed, "succeeded launch report must clear ProvisionFailed")
	})
}
