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
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for a cross-node dispatch that the broker rejects: the executing node
// records the broker's HTTP error on the failed dispatch row, and the
// originating node returns the same typed error a direct dispatch returns.

const typedSkillErrorBody = `{"error":{"code":"skill_resolution_failed","message":"required skill \"gh://owner/repo/my-skill@main\" could not be resolved: rate limited","details":{"skill":"gh://owner/repo/my-skill@main","cause":"rate_limited"}}}`

func typedSkillError() *brokerStatusError {
	return &brokerStatusError{StatusCode: http.StatusTooManyRequests, Body: typedSkillErrorBody, RetryAfter: "30"}
}

func typedRuntimeUnavailableError() *brokerStatusError {
	return &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: brokerRuntimeUnavailableBody, RetryAfter: "17"}
}

// requireSkillRelay asserts err relays as the broker's typed skill error.
func requireSkillRelay(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	rec := httptest.NewRecorder()
	require.True(t, relaySkillResolutionError(rec, err), "error is not the broker's typed skill error: %v", err)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))
	apiErr := decodeAPIError(t, rec.Body.Bytes()).Error
	code, details := apiErr.Code, apiErr.Details
	assert.Equal(t, skillResolutionErrorCode, code)
	assert.Equal(t, "rate_limited", details["cause"])
	assert.Contains(t, rec.Body.String(), "could not be resolved: rate limited")
	assert.NotContains(t, rec.Body.String(), "runtime broker returned error", "relayed without a hub prefix")
}

func TestCrossNodeLifecycle_RelaysTypedBrokerError(t *testing.T) {
	cases := []struct {
		name string
		call func(ctx context.Context, f *crossNodeFixture) error
	}{
		{"start", func(ctx context.Context, f *crossNodeFixture) error {
			return f.requester.DispatchAgentStart(ctx, f.agent, "task", false)
		}},
		{"resume", func(ctx context.Context, f *crossNodeFixture) error {
			return f.requester.DispatchAgentStart(ctx, f.agent, "", true)
		}},
		{"restart", func(ctx context.Context, f *crossNodeFixture) error {
			return f.requester.DispatchAgentRestart(ctx, f.agent)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrossNodeFixture(t, typedSkillError(), true)
			began := time.Now()
			err := tc.call(crossNodeCtx(t), f)
			requireSkillRelay(t, err)
			assert.Less(t, time.Since(began), 3*time.Second)
		})
	}
}

// The carrier is generic: a broker runtime_unavailable 503 on a cross-node
// start reaches the caller as the same retryable 503 with its Retry-After.
func TestCrossNodeStart_RelaysRuntimeUnavailable(t *testing.T) {
	f := newCrossNodeFixture(t, typedRuntimeUnavailableError(), true)
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	require.Error(t, err)

	rec := httptest.NewRecorder()
	require.True(t, writeBrokerRuntimeUnavailable(rec, err, "docker"), "error is not the broker's runtime_unavailable: %v", err)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "17", rec.Header().Get("Retry-After"))
	code := decodeAPIError(t, rec.Body.Bytes()).Error.Code
	assert.Equal(t, brokerCodeRuntimeUnavailable, code)
}

// A cross-node stop the broker rejects returns the broker's error as soon
// as the row fails, instead of waiting out the rolling window.
func TestCrossNodeStop_ReturnsTypedFailure(t *testing.T) {
	f := newCrossNodeFixture(t, typedRuntimeUnavailableError(), true)
	began := time.Now()
	err := f.requester.DispatchAgentStop(crossNodeCtx(t), f.agent)
	require.Error(t, err)
	assert.True(t, isBrokerRuntimeUnavailable(err), "error is not the broker's runtime_unavailable: %v", err)
	assert.Less(t, time.Since(began), 3*time.Second)
}

// crossNodeStopRunMismatchBody is the broker's run_mismatch 404 body for a
// stop naming run-1 while run-2 holds the agent's name.
const crossNodeStopRunMismatchBody = `{"error":{"code":"` + api.BrokerErrorCodeRunMismatch + `","message":"Agent not found for the requested run","details":{"runId":"run-1","currentRunId":"run-2"}}}`

// A cross-node run-scoped stop that the owning broker answers with its
// run_mismatch 404 (ErrStopRunNotFound on the owning node,
// ptone/scion#3079) fails the dispatch row, and the requester's wait ends
// as soon as the row fails, with the broker's 404, instead of waiting for
// a stopped phase that will not come.
func TestCrossNodeStop_RunMismatch404ReleasesWait(t *testing.T) {
	ownerErr := stopAgentError(&brokerStatusError{StatusCode: http.StatusNotFound, Body: crossNodeStopRunMismatchBody}, "run-1")
	require.ErrorIs(t, ownerErr, ErrStopRunNotFound, "fixture: the owner's error is the run-scoped stop's 404")
	f := newCrossNodeFixture(t, ownerErr, true)
	f.agent.RunID = "run-1"

	began := time.Now()
	err := f.requester.DispatchAgentStop(crossNodeCtx(t), f.agent)
	elapsed := time.Since(began)

	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "the wait ran to the caller's deadline")
	require.NotErrorIs(t, err, ErrDispatchFailed, "the wait ran out its rolling window")
	var se *brokerStatusError
	require.True(t, errors.As(err, &se), "error is not the broker's status error: %v", err)
	assert.Equal(t, http.StatusNotFound, se.StatusCode)
	current, ok := brokerRunMismatch(err)
	assert.True(t, ok, "error is not the broker's run_mismatch 404: %v", err)
	assert.Equal(t, "run-2", current)
	assert.Less(t, elapsed, 3*time.Second)
	assert.Equal(t, int32(1), f.ownerDisp.stopCalled.Load(), "the owning node sent the stop once")
}

// An error phase that reaches the requester before the done event (a stale
// status, or a status from another node) does not hide the typed error.
func TestCrossNodeStart_ErrorPhaseBeforeDone(t *testing.T) {
	f := newCrossNodeFixture(t, typedSkillError(), true)
	f.ownerDisp.beforeStart = func() {
		errored := *f.agent
		errored.Phase = string(state.PhaseError)
		f.events.PublishAgentStatus(context.Background(), &errored)
		time.Sleep(100 * time.Millisecond)
	}
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	requireSkillRelay(t, err)
}

// A done event that finds the row not yet failed (the executor's write lost
// its CAS, or a reaper requeued the row) does not end the wait; the next
// done event with the failed row does.
func TestCrossNodeStart_DoneWithNonTerminalRowKeepsWaiting(t *testing.T) {
	f := newCrossNodeFixture(t, nil, false)
	go func() {
		row, ok := f.claimPending(t)
		if !ok {
			return
		}
		f.events.PublishDispatchDone(context.Background(), row.ID) // row is in_progress
		time.Sleep(100 * time.Millisecond)
		if !f.failRow(t, row.ID, typedSkillError()) {
			return
		}
		f.events.PublishDispatchDone(context.Background(), row.ID)
	}()
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	requireSkillRelay(t, err)
}

// A missed done event is recovered by the row poll, even while status
// heartbeats keep resetting the rolling window.
func TestCrossNodeStart_MissedDoneFoundByRowPoll(t *testing.T) {
	setLifecycleTimings(t, 200*time.Millisecond, 50*time.Millisecond, 0)
	f := newCrossNodeFixture(t, nil, false)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		row, ok := f.claimPending(t)
		if !ok || !f.failRow(t, row.ID, typedSkillError()) { // no done event
			return
		}
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				hb := *f.agent
				hb.Phase = string(state.PhaseStarting)
				f.events.PublishAgentStatus(context.Background(), &hb)
			}
		}
	}()
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	requireSkillRelay(t, err)
}

// A failed row with no envelope (an executor that predates it, or a failure
// that is not a broker HTTP answer) still ends the wait, with the row's
// error text and no typed error.
func TestCrossNodeStart_FailedRowWithoutEnvelope(t *testing.T) {
	f := newCrossNodeFixture(t, errors.New("owner exploded"), true)
	began := time.Now()
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owner exploded")
	var se *brokerStatusError
	assert.False(t, errors.As(err, &se))
	assert.Less(t, time.Since(began), 3*time.Second)
}

// Cross-node create, finalize_env and check_prompt read the same failed row
// and return the broker's typed error.
func TestCrossNodeDataOps_RelayTypedBrokerError(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		f := newCrossNodeFixture(t, typedSkillError(), true)
		_, err := f.requester.deferredCreateWithGather(crossNodeCtx(t), f.agent)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dispatch create failed:")
		rec := httptest.NewRecorder()
		dispatchCreateErrorResponse(rec, err, f.agent.ID)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		code := decodeAPIError(t, rec.Body.Bytes()).Error.Code
		assert.Equal(t, skillResolutionErrorCode, code)
	})
	t.Run("finalize_env", func(t *testing.T) {
		f := newCrossNodeFixture(t, typedSkillError(), true)
		_, err := f.requester.deferredFinalizeEnv(crossNodeCtx(t), f.agent, map[string]string{"K": "v"})
		requireSkillRelay(t, err)
	})
	t.Run("check_prompt", func(t *testing.T) {
		f := newCrossNodeFixture(t, typedRuntimeUnavailableError(), true)
		_, err := f.requester.deferredCheckPrompt(crossNodeCtx(t), f.agent)
		require.Error(t, err)
		assert.True(t, isBrokerRuntimeUnavailable(err), "error is not the broker's runtime_unavailable: %v", err)
	})
}

// The executing node records the broker's HTTP error as the envelope on the
// failed row, records the row's error text as dispatchFailureText (the
// broker's code and filtered message, never its body), and records no
// result for a failure that is not a broker HTTP answer.
func TestReconcile_FailedDispatchRecordsBrokerErrorEnvelope(t *testing.T) {
	run := func(t *testing.T, ownerErr error) *store.BrokerDispatch {
		t.Helper()
		f := newCrossNodeFixture(t, ownerErr, false)
		args, err := MarshalDispatchArgs(&StartDispatchArgs{})
		require.NoError(t, err)
		row := &store.BrokerDispatch{ID: uuid.NewString(), BrokerID: f.agent.RuntimeBrokerID, AgentID: f.agent.ID, Op: "start", Args: args}
		require.NoError(t, f.store.InsertBrokerDispatch(context.Background(), row))
		f.owner.reconcileBroker(context.Background(), f.agent.RuntimeBrokerID)
		got, err := f.store.GetBrokerDispatch(context.Background(), row.ID)
		require.NoError(t, err)
		require.Equal(t, store.DispatchStateFailed, got.State)
		return got
	}

	t.Run("broker HTTP error", func(t *testing.T) {
		got := run(t, typedSkillError())
		assert.Equal(t, "dispatch start: "+typedSkillError().Error()+": "+brokerErrorGenericMessage, got.Error,
			"the code is recorded; the message holds a path separator, so the generic text replaces it")
		var env dispatchFailureEnvelope
		require.NoError(t, json.Unmarshal([]byte(got.Result), &env), got.Result)
		require.NotNil(t, env.BrokerError)
		assert.Equal(t, http.StatusTooManyRequests, env.BrokerError.Status)
		assert.Equal(t, skillResolutionErrorCode, env.BrokerError.Code)
		assert.Equal(t, typedSkillErrorBody, env.BrokerError.Body)
		assert.Equal(t, "30", env.BrokerError.RetryAfter)
	})
	t.Run("other error", func(t *testing.T) {
		got := run(t, errors.New("no tunnel"))
		assert.Equal(t, "dispatch start: no tunnel", got.Error)
		assert.Empty(t, got.Result)
	})
}

func TestDispatchFailureError_EnvelopeFallbacks(t *testing.T) {
	row := func(result string) *store.BrokerDispatch {
		return &store.BrokerDispatch{Op: "start", State: store.DispatchStateFailed, Error: "dispatch start: boom", Result: result}
	}
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"empty", ""},
		{"not JSON", "{garbage"},
		{"no envelope", `{"superseded":true}`},
		{"status zero", `{"brokerError":{"status":0,"body":"x"}}`},
		{"status 200", `{"brokerError":{"status":200,"body":"x"}}`},
		{"status 600", `{"brokerError":{"status":600,"body":"x"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := dispatchFailureError(row(tc.result))
			assert.EqualError(t, err, "dispatch start failed: dispatch start: boom")
			var se *brokerStatusError
			assert.False(t, errors.As(err, &se))
		})
	}

	t.Run("valid envelope", func(t *testing.T) {
		err := dispatchFailureError(row(dispatchFailureResult(typedSkillError())))
		var se *brokerStatusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, typedSkillError(), se)
		assert.True(t, strings.HasPrefix(err.Error(), "dispatch start failed: "))
	})

	t.Run("env still missing", func(t *testing.T) {
		reqs := &RemoteEnvRequirementsResponse{AgentID: "a", Needs: []string{"K"}}
		result := dispatchFailureResult(fmt.Errorf("dispatch finalize_env: %w", &ErrEnvStillMissing{Requirements: reqs}))
		err := dispatchFailureError(row(result))
		var missing *ErrEnvStillMissing
		require.ErrorAs(t, err, &missing)
		assert.Equal(t, reqs, missing.Requirements)
	})

	t.Run("env still missing without needs falls back", func(t *testing.T) {
		assert.Empty(t, dispatchFailureResult(&ErrEnvStillMissing{Requirements: &RemoteEnvRequirementsResponse{}}))
		for _, result := range []string{
			`{"envStillMissing":{"agentId":"a","needs":[]}}`,
			`{"envStillMissing":null}`,
		} {
			err := dispatchFailureError(row(result))
			assert.EqualError(t, err, "dispatch start failed: dispatch start: boom")
			var missing *ErrEnvStillMissing
			assert.False(t, errors.As(err, &missing))
		}
	})

	t.Run("broker error wins over env still missing", func(t *testing.T) {
		result := dispatchFailureResult(errors.Join(typedSkillError(), &ErrEnvStillMissing{Requirements: &RemoteEnvRequirementsResponse{Needs: []string{"K"}}}))
		err := dispatchFailureError(row(result))
		var se *brokerStatusError
		require.ErrorAs(t, err, &se)
		var missing *ErrEnvStillMissing
		assert.False(t, errors.As(err, &missing))
	})

	t.Run("no envelope for non-HTTP status", func(t *testing.T) {
		assert.Empty(t, dispatchFailureResult(&brokerStatusError{StatusCode: 0, Body: "x"}))
		assert.Empty(t, dispatchFailureResult(errors.New("plain")))
	})

	t.Run("oversized body is cut on a UTF-8 boundary", func(t *testing.T) {
		body := strings.Repeat("é", maxBrokerErrorBodyBytes) // 2 bytes each
		result := dispatchFailureResult(&brokerStatusError{StatusCode: http.StatusBadGateway, Body: "x" + body})
		se := brokerErrorFromResult(result)
		require.NotNil(t, se)
		assert.Equal(t, http.StatusBadGateway, se.StatusCode)
		assert.LessOrEqual(t, len(se.Body), maxBrokerErrorBodyBytes)
		assert.Greater(t, len(se.Body), maxBrokerErrorBodyBytes-utf8.UTFMax)
		assert.True(t, utf8.ValidString(se.Body))
	})
}

// A cross-node delete the broker rejects is classified as a direct delete
// is: runtime_unavailable rolls back with the broker's Retry-After, and a
// 409 is a conflict.
func TestAgentDeleteEngine_DeferredTypedFailureClassifies(t *testing.T) {
	cases := []struct {
		name       string
		brokerErr  *brokerStatusError
		wantStatus int
		wantCode   string
		retryAfter string
	}{
		{"runtime_unavailable", typedRuntimeUnavailableError(), http.StatusServiceUnavailable, store.DeletionCodeRuntimeUnavailable, "17"},
		{"conflict", &brokerStatusError{StatusCode: http.StatusConflict, Body: `{"error":{"message":"ambiguous"}}`}, http.StatusConflict, store.DeletionCodeConflict, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setDeleteWaitTimeout(t, func(context.Context) time.Duration { return 10 * time.Second })
			f := newDeferredDeleteFixture(t, "typed-"+tc.name, nil)
			go func() {
				assert.Eventually(t, func() bool {
					all, _ := f.store.ListPendingDispatch(context.Background(), f.agent.RuntimeBrokerID)
					for _, d := range all {
						if d.AgentID != f.agent.ID {
							continue
						}
						if ok, _ := f.store.ClaimBrokerDispatch(context.Background(), d.ID, "test-owner"); ok {
							execErr := errors.Join(errors.New("dispatch delete"), tc.brokerErr)
							_ = f.store.FailBrokerDispatch(context.Background(), d.ID, execErr.Error(), dispatchFailureResult(execErr))
						}
						f.bus.PublishDispatchDone(context.Background(), d.ID)
						return true
					}
					return false
				}, 5*time.Second, 10*time.Millisecond, "the delete intent was never written")
			}()

			r := f.del(t, "")
			require.Equal(t, tc.wantStatus, r.rec.Code, r.rec.Body.String())
			if tc.retryAfter != "" {
				assert.Equal(t, tc.retryAfter, r.rec.Header().Get("Retry-After"))
			}
			got := mustGetAgent(t, f.store, f.agent.ID)
			assert.Equal(t, tc.wantCode, got.DeletionCode)
			assert.Equal(t, string(state.PhaseRunning), got.Phase, "the prior phase is restored")
		})
	}
}

// An error phase after the executor completed the row (the broker accepted
// the start and the container then failed) is the outcome at once: there is
// no failed row to wait for.
func TestCrossNodeStart_ErrorPhaseOnDoneRowReturnsAtOnce(t *testing.T) {
	f := newCrossNodeFixture(t, nil, true)
	go func() {
		if !assert.Eventually(t, func() bool {
			ds, _ := f.store.ListPendingDispatch(context.Background(), f.agent.RuntimeBrokerID)
			if len(ds) != 0 {
				return false
			}
			done, _ := f.store.HasCompletedBrokerDispatchSince(context.Background(), f.agent.ID, "start", time.Time{})
			return done
		}, 5*time.Second, 5*time.Millisecond, "the start row never completed") {
			return
		}
		errored := *f.agent
		errored.Phase = string(state.PhaseError)
		f.events.PublishAgentStatus(context.Background(), &errored)
	}()
	began := time.Now()
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered error phase during start")
	assert.Less(t, time.Since(began), 2*time.Second, "an error phase on a done row waited for the grace")
}

// An error phase that arrives while the row is still pending starts the
// grace, but the executor then completes the row (the broker accepted the
// start): the done event ends the wait with the error-phase error at once.
func TestCrossNodeStart_ErrorPhaseThenRowDoneReturnsAtOnce(t *testing.T) {
	f := newCrossNodeFixture(t, nil, true)
	f.ownerDisp.beforeStart = func() {
		errored := *f.agent
		errored.Phase = string(state.PhaseError)
		f.events.PublishAgentStatus(context.Background(), &errored)
		time.Sleep(100 * time.Millisecond)
	}
	began := time.Now()
	err := f.requester.DispatchAgentStart(crossNodeCtx(t), f.agent, "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent entered error phase during start")
	assert.Less(t, time.Since(began), 2*time.Second, "the grace outlived the row being done")
}

// A cross-node finalize_env that still lacks required keys is answered by
// the env handler with the single-node 422 missing_env_vars, built from the
// owner's requirements.
func TestCrossNodeFinalizeEnvHandler_RelaysEnvStillMissing(t *testing.T) {
	srv, agent, ownerDisp := crossNodeHandlerServerWithOwner(t, nil, state.PhaseProvisioning)
	ownerDisp.finalizeErr = &ErrEnvStillMissing{Requirements: &RemoteEnvRequirementsResponse{
		AgentID:      agent.ID,
		Required:     []string{"A_KEY", "B_KEY", "C_KEY"},
		HubHas:       []string{"A_KEY"},
		BrokerHas:    []string{"C_KEY"},
		Needs:        []string{"B_KEY"},
		SecretInfo:   map[string]SecretKeyInfo{"B_KEY": {Description: "the B key", Source: "harness", Type: "environment"}},
		Alternatives: map[string][]string{"B_KEY": {"B_KEY_ALT"}},
	}}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+agent.ProjectID+"/agents/"+agent.Slug+"/env",
		map[string]interface{}{"env": map[string]string{"A_KEY": "v"}})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	apiErr := decodeAPIError(t, rec.Body.Bytes()).Error
	code, details := apiErr.Code, apiErr.Details
	assert.Equal(t, ErrCodeMissingEnvVars, code)
	assert.Equal(t, []interface{}{"B_KEY"}, details["missingKeys"])
	gather, ok := details["envGather"].(map[string]interface{})
	require.True(t, ok, "envGather missing: %s", rec.Body.String())
	assert.Equal(t, []interface{}{"A_KEY", "B_KEY", "C_KEY"}, gather["required"])
	assert.Equal(t, []interface{}{"B_KEY"}, gather["needs"])
	assert.Equal(t, []interface{}{"C_KEY"}, gather["brokerHas"])
	assert.Equal(t, map[string]interface{}{"B_KEY": map[string]interface{}{"description": "the B key", "source": "harness", "type": "environment"}}, gather["secretInfo"])
	assert.Equal(t, map[string]string{"A_KEY": "v"}, ownerDisp.lastFinalizeEnv, "the submitted env reached the owner")
}

// A cross-node create whose as_needed second pass is still partial returns
// the remaining needs for the CLI to gather, as a direct create does.
func TestCrossNodeCreate_AsNeededPartialReturnsRemainingNeeds(t *testing.T) {
	const hubID = "hub-as-needed"
	f := newCrossNodeFixture(t, nil, true)
	// The requester's own broker client defers create as well.
	f.requester.client = &mockRuntimeBrokerClient{returnErr: ErrLifecycleDeferred}
	f.requester.SetHubID(hubID)
	require.NoError(t, f.store.CreateEnvVar(context.Background(), &store.EnvVar{
		ID:            uuid.NewString(),
		Key:           "AS_NEEDED_KEY",
		Value:         "resolved",
		Scope:         store.ScopeHub,
		ScopeID:       hubID,
		InjectionMode: store.InjectionModeAsNeeded,
	}))
	f.ownerDisp.createResult = envReqsResult(&RemoteEnvRequirementsResponse{
		AgentID: f.agent.ID, Required: []string{"AS_NEEDED_KEY", "USER_KEY"}, Needs: []string{"AS_NEEDED_KEY", "USER_KEY"},
	})
	remaining := &RemoteEnvRequirementsResponse{AgentID: f.agent.ID, Required: []string{"AS_NEEDED_KEY", "USER_KEY"}, Needs: []string{"USER_KEY"}}
	f.ownerDisp.finalizeErr = &ErrEnvStillMissing{Requirements: remaining}

	res, err := f.requester.DispatchAgentCreateWithGather(crossNodeCtx(t), f.agent)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.EnvRequirements())
	assert.Equal(t, []string{"USER_KEY"}, res.EnvRequirements().Needs)
	assert.Equal(t, map[string]string{"AS_NEEDED_KEY": "resolved"}, f.ownerDisp.lastFinalizeEnv, "the as_needed value was sent to the owner")
}

// crossNodeHandlerServer is a hub server whose dispatcher defers every
// lifecycle op to an owner node running the real reconcileBroker.
func crossNodeHandlerServer(t *testing.T, ownerErr error, phase state.Phase) (*Server, *store.Agent) {
	t.Helper()
	srv, agent, _ := crossNodeHandlerServerWithOwner(t, ownerErr, phase)
	return srv, agent
}

// crossNodeHandlerServerWithOwner is crossNodeHandlerServer that also returns
// the owner's dispatcher, so a test can set per-op answers.
func crossNodeHandlerServerWithOwner(t *testing.T, ownerErr error, phase state.Phase) (*Server, *store.Agent, *ownerErrDispatcher) {
	t.Helper()
	srv, s := testServer(t)
	bus := NewChannelEventPublisher()
	t.Cleanup(bus.Close)
	srv.events = bus

	owner := &Server{
		store:             s,
		instanceID:        "hub-owner-" + uuid.NewString()[:8],
		agentLifecycleLog: slog.Default(),
		events:            bus,
	}
	ownerDisp := &ownerErrDispatcher{err: ownerErr}
	owner.SetDispatcher(ownerDisp)
	owner.execDispatch = owner.executeDispatch
	owner.deliverMsg = owner.deliverMessage

	requester := NewHTTPAgentDispatcherWithClient(s, &mockRuntimeBrokerClient{returnErr: ErrLifecycleDeferred}, false, slog.Default())
	requester.SetTokenGenerator(staticTokenGenerator{token: "test-token"})
	requester.SetCrossNodeDeps(bus, ownerSignalBus{owner: owner})
	srv.SetDispatcher(requester)

	agent := setupBrokerAgentInPhase(t, s, "xnode-"+string(phase), phase)
	return srv, agent, ownerDisp
}

// The lifecycle handler answers a cross-node start the broker rejected with
// the broker's typed error, as it does for a direct start.
func TestCrossNodeStartHandler_RelaysTypedSkillError(t *testing.T) {
	srv, agent := crossNodeHandlerServer(t, typedSkillError(), state.PhaseStopped)
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+string(api.AgentActionStart), nil)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))
	apiErr := decodeAPIError(t, rec.Body.Bytes()).Error
	code, details := apiErr.Code, apiErr.Details
	assert.Equal(t, skillResolutionErrorCode, code)
	assert.Equal(t, "rate_limited", details["cause"])
}

// The lifecycle handler answers a cross-node stop the broker rejected with
// runtime_unavailable as the retryable 503 with the broker's Retry-After.
func TestCrossNodeStopHandler_RelaysRuntimeUnavailable(t *testing.T) {
	srv, agent := crossNodeHandlerServer(t, typedRuntimeUnavailableError(), state.PhaseRunning)
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+string(api.AgentActionStop), nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, "17", rec.Header().Get("Retry-After"))
	code := decodeAPIError(t, rec.Body.Bytes()).Error.Code
	assert.Equal(t, brokerCodeRuntimeUnavailable, code)
}

// A cross-node finalize_env that the owner refused because a delete holds
// the row answers 409 delete_in_progress, and one refused because the agent
// left the launchable phases answers 409 invalid_state, as a direct
// finalize does.
func TestCrossNodeFinalizeEnvHandler_RelaysHubRefusals(t *testing.T) {
	cases := []struct {
		name     string
		ownerErr error
		wantCode string
	}{
		{"delete in progress", fmt.Errorf("%w: %w: %w", ErrLaunchInvalidPhase, store.ErrInvalidPhase, store.ErrDeleteInProgress), ErrCodeDeleteInProgress},
		{"launch invalid phase", fmt.Errorf("%w: %w", ErrLaunchInvalidPhase, store.ErrInvalidPhase), "invalid_state"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, agent, ownerDisp := crossNodeHandlerServerWithOwner(t, nil, state.PhaseProvisioning)
			ownerDisp.finalizeErr = tc.ownerErr
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+agent.ProjectID+"/agents/"+agent.Slug+"/env",
				map[string]interface{}{"env": map[string]string{"A_KEY": "v"}})
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			code := decodeAPIError(t, rec.Body.Bytes()).Error.Code
			assert.Equal(t, tc.wantCode, code)
		})
	}
}

// A cross-node create the owner refused because a delete claimed the row
// answers 409 delete_in_progress, as a direct create does.
func TestCrossNodeCreate_RelaysDeleteInProgress(t *testing.T) {
	f := newCrossNodeFixture(t, fmt.Errorf("failed to record the run ID for agent x: %w", store.ErrDeleteInProgress), true)
	_, err := f.requester.deferredCreateWithGather(crossNodeCtx(t), f.agent)
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrDeleteInProgress)
	rec := httptest.NewRecorder()
	dispatchCreateErrorResponse(rec, err, f.agent.ID)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	apiErr := decodeAPIError(t, rec.Body.Bytes()).Error
	code, details := apiErr.Code, apiErr.Details
	assert.Equal(t, ErrCodeDeleteInProgress, code)
	assert.Equal(t, f.agent.ID, details["agentId"])
}

func TestDispatchFailureError_HubSentinels(t *testing.T) {
	row := func(result string) *store.BrokerDispatch {
		return &store.BrokerDispatch{Op: "finalize_env", State: store.DispatchStateFailed, Error: "dispatch finalize_env: refused", Result: result}
	}

	t.Run("round trip", func(t *testing.T) {
		execErr := fmt.Errorf("dispatch finalize_env: %w", fmt.Errorf("%w: %w", ErrLaunchInvalidPhase, store.ErrDeleteInProgress))
		err := dispatchFailureError(row(dispatchFailureResult(execErr)))
		assert.ErrorIs(t, err, store.ErrDeleteInProgress)
		assert.ErrorIs(t, err, ErrLaunchInvalidPhase)
		assert.EqualError(t, err, "dispatch finalize_env failed: dispatch finalize_env: refused", "the row's error text is kept")
	})

	t.Run("no sentinel, no envelope", func(t *testing.T) {
		assert.Empty(t, dispatchFailureResult(errors.New("plain")))
	})

	t.Run("unknown names are ignored", func(t *testing.T) {
		err := dispatchFailureError(row(`{"hubErrors":["not_a_sentinel"]}`))
		assert.EqualError(t, err, "dispatch finalize_env failed: dispatch finalize_env: refused")
		assert.NotErrorIs(t, err, store.ErrDeleteInProgress)
		assert.NotErrorIs(t, err, ErrLaunchInvalidPhase)
	})

	t.Run("env still missing wins over a sentinel", func(t *testing.T) {
		execErr := errors.Join(&ErrEnvStillMissing{Requirements: &RemoteEnvRequirementsResponse{Needs: []string{"K"}}}, store.ErrDeleteInProgress)
		err := dispatchFailureError(row(dispatchFailureResult(execErr)))
		var missing *ErrEnvStillMissing
		assert.ErrorAs(t, err, &missing)
		assert.NotErrorIs(t, err, store.ErrDeleteInProgress)
	})

	t.Run("pre-send start sentinels and dial failure round trip", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			exec error
			want error
		}{
			{"broker not connected", fmt.Errorf("broker b1 not connected: %w", errStartBrokerNotConnected), errStartBrokerNotConnected},
			{"request not sent", fmt.Errorf("failed to send: %w (%w)", context.DeadlineExceeded, errStartRequestNotSent), errStartRequestNotSent},
			{"run not begun", fmt.Errorf("%w: %w", errStartRunNotBegun, errors.New("store down")), errStartRunNotBegun},
			{"bare dial OpError", fmt.Errorf("failed to send: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}), errStartRequestNotSent},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := dispatchFailureError(row(dispatchFailureResult(tc.exec)))
				assert.ErrorIs(t, err, tc.want)
				assert.Equal(t, startReleased, startOutcomeOf(err))
			})
		}
	})
}

// A cross-node create that the owner refused because the agent left the
// launchable phases (a stop or delete reached the record first) answers 409
// invalid_state through the create handler and leaves the record to that
// operation, as a direct create does: no failed-create cleanup runs.
func TestCrossNodeCreateHandler_LaunchInvalidPhaseKeepsRecord(t *testing.T) {
	srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{})
	bus := NewChannelEventPublisher()
	t.Cleanup(bus.Close)
	srv.events = bus

	owner := &Server{
		store:             s,
		instanceID:        "hub-owner-" + uuid.NewString()[:8],
		agentLifecycleLog: slog.Default(),
		events:            bus,
	}
	ownerDisp := &ownerErrDispatcher{err: fmt.Errorf("%w: %w", ErrLaunchInvalidPhase, store.ErrInvalidPhase)}
	owner.SetDispatcher(ownerDisp)
	owner.execDispatch = owner.executeDispatch
	owner.deliverMsg = owner.deliverMessage

	requesterClient := &mockRuntimeBrokerClient{returnErr: ErrLifecycleDeferred}
	requester := NewHTTPAgentDispatcherWithClient(s, requesterClient, false, slog.Default())
	requester.SetTokenGenerator(staticTokenGenerator{token: "test-token"})
	requester.SetCrossNodeDeps(bus, ownerSignalBus{owner: owner})
	srv.SetDispatcher(requester)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", map[string]interface{}{
		"name": "xnode-invalid-phase", "projectId": project.ID, "task": "do it",
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "invalid_state", decodeLaunchGuardError(t, rec).Code)
	assert.Equal(t, int32(1), ownerDisp.createCalled.Load(), "the owner ran the create")
	assert.False(t, requesterClient.deleteCalled, "no failed-create delete")
	_, err := s.GetAgentBySlug(context.Background(), project.ID, "xnode-invalid-phase")
	assert.NoError(t, err, "the record is left to the operation that stopped it")
}
