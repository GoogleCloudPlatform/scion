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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fastWaitReadyPoll(t *testing.T) {
	t.Helper()
	orig := waitReadyPollInterval
	waitReadyPollInterval = time.Millisecond
	t.Cleanup(func() { waitReadyPollInterval = orig })
}

// probeSequence returns each probe in turn, repeating the last one.
func probeSequence(probes ...readyProbe) func(context.Context) (readyProbe, error) {
	i := 0
	return func(context.Context) (readyProbe, error) {
		p := probes[i]
		if i < len(probes)-1 {
			i++
		}
		return p, nil
	}
}

func TestWaitForAgentAcceptsInput_Success(t *testing.T) {
	fastWaitReadyPoll(t)
	var progress bytes.Buffer
	p, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: probeSequence(
			readyProbe{Phase: "starting"},
			readyProbe{Phase: "running", Activity: "initializing"},
			readyProbe{Phase: "running", Activity: "initializing"},
			readyProbe{Phase: "running", Activity: "working"},
		),
		Timeout:  5 * time.Second,
		Progress: &progress,
	})
	require.NoError(t, err)
	assert.Equal(t, "working", p.Activity)
	assert.Equal(t, 1, strings.Count(progress.String(), "Waiting for agent 'a1' to accept input"), "progress is printed once")
}

// An image that predates the initializing activity reports working at once.
func TestWaitForAgentAcceptsInput_OldImageReadyAtOnce(t *testing.T) {
	fastWaitReadyPoll(t)
	var progress bytes.Buffer
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get:       probeSequence(readyProbe{Phase: "running", Activity: "working"}),
		Timeout:   5 * time.Second,
		Progress:  &progress,
	})
	require.NoError(t, err)
	assert.Empty(t, progress.String())
}

// A Hub that only reports the legacy Status string gives no activity; a
// running agent then counts as ready.
func TestWaitForAgentAcceptsInput_LegacyStatusRunning(t *testing.T) {
	fastWaitReadyPoll(t)
	p := hubReadyProbe(&hubclient.Agent{Status: "running"})
	require.True(t, p.LegacyStatus)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1", Get: probeSequence(p), Timeout: time.Second,
	})
	require.NoError(t, err)
}

func TestWaitForAgentAcceptsInput_Timeout(t *testing.T) {
	fastWaitReadyPoll(t)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get:       probeSequence(readyProbe{Phase: "running", Activity: "initializing"}),
		Timeout:   50 * time.Millisecond,
	})
	var te *waitReadyTimeoutError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, exitCodeNotReady, exitCodeFor(err))
	assert.Equal(t, 3, exitCodeFor(err))
	assert.Contains(t, err.Error(), "status: starting")
	assert.Contains(t, err.Error(), "left running")
	assert.False(t, isReportedInJSON(err), "text mode prints the error")
}

func TestWaitForAgentAcceptsInput_FetchErrorsRetried(t *testing.T) {
	fastWaitReadyPoll(t)
	calls := 0
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: func(context.Context) (readyProbe, error) {
			calls++
			if calls < 3 {
				return readyProbe{}, errors.New("transient")
			}
			return readyProbe{Phase: "running", Activity: "thinking"}, nil
		},
		Timeout: 5 * time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
}

func TestWaitForAgentAcceptsInput_AgentStops(t *testing.T) {
	fastWaitReadyPoll(t)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: probeSequence(
			readyProbe{Phase: "running", Activity: "initializing"},
			readyProbe{Phase: "stopped"},
		),
		Timeout: 5 * time.Second,
	})
	require.Error(t, err)
	var te *waitReadyTimeoutError
	assert.False(t, errors.As(err, &te))
	assert.Equal(t, 1, exitCodeFor(err))
}

// An agent whose harness is up but in harness_error is not ready: the wait
// fails at once with the reason instead of reporting ready or timing out.
func TestWaitForAgentAcceptsInput_HarnessError(t *testing.T) {
	fastWaitReadyPoll(t)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: probeSequence(
			readyProbe{Phase: "running", Activity: "initializing"},
			readyProbe{Phase: "running", Activity: "harness_error", Message: "model API: 403 Permission denied\x1b[2J"},
		),
		Timeout: 5 * time.Second,
	})
	require.Error(t, err)
	var te *waitReadyTimeoutError
	assert.False(t, errors.As(err, &te), "a harness error is not a timeout")
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Contains(t, err.Error(), "agent 'a1' has a harness error")
	assert.Contains(t, err.Error(), ": model API: 403 Permission denied")
	assert.NotContains(t, err.Error(), "\x1b", "the agent-controlled reason is made safe for the terminal")
}

func TestWaitForAgentAcceptsInput_QuotaExhausted(t *testing.T) {
	fastWaitReadyPoll(t)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: probeSequence(
			readyProbe{Phase: "running", Activity: "initializing"},
			readyProbe{Phase: "running", Activity: "quota_exhausted", Message: "model API: RESOURCE_EXHAUSTED (code 429) (retry after 5m)"},
		),
		Timeout: 5 * time.Second,
	})
	require.Error(t, err)
	var te *waitReadyTimeoutError
	assert.False(t, errors.As(err, &te), "a quota exhaustion error is not a timeout")
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Contains(t, err.Error(), "agent 'a1' hit model quota/rate limit")
	assert.Contains(t, err.Error(), "retry after 5m")
}

func TestWaitForAgentAcceptsInput_SessionStartStall(t *testing.T) {
	fastWaitReadyPoll(t)
	reason := "session_start_timeout"
	p := hubReadyProbe(&hubclient.Agent{
		Phase:               "running",
		Activity:            "stalled",
		StalledFromActivity: "initializing",
		StallReason:         &reason,
		Message:             "session_start_timeout: Please log in\x1b[2J",
	})
	assert.Equal(t, "initializing", p.StalledFromActivity)
	assert.Equal(t, reason, p.StallReason)

	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1",
		Get: probeSequence(
			readyProbe{Phase: "running", Activity: "initializing"},
			p,
		),
		Timeout: 5 * time.Second,
	})
	require.Error(t, err)
	var te *waitReadyTimeoutError
	assert.False(t, errors.As(err, &te), "a session-start stall is not a timeout")
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Contains(t, err.Error(), "agent 'a1' stalled before harness reached SessionStart")
	assert.Contains(t, err.Error(), "Please log in")
	assert.NotContains(t, err.Error(), "\x1b")

	// Also fails cleanly when StalledFromActivity == "initializing" even without StallReason.
	_, err = waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a2",
		Get: probeSequence(readyProbe{
			Phase:               "running",
			Activity:            "stalled",
			StalledFromActivity: "initializing",
		}),
		Timeout: 5 * time.Second,
	})
	require.Error(t, err)
	assert.Equal(t, 1, exitCodeFor(err))
}

// The Hub's message reaches the probe, and a crash's reason is part of
// the error when the agent leaves the running phase.
func TestWaitForAgentAcceptsInput_ErrorPhaseCarriesReason(t *testing.T) {
	fastWaitReadyPoll(t)
	p := hubReadyProbe(&hubclient.Agent{Phase: "error", Message: "Agent crashed with exit code 127: claude: not found"})
	assert.Equal(t, "Agent crashed with exit code 127: claude: not found", p.Message)
	_, err := waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
		AgentName: "a1", Get: probeSequence(p), Timeout: time.Second,
	})
	require.Error(t, err)
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Contains(t, err.Error(), "entered phase error while waiting for it to accept input: Agent crashed with exit code 127: claude: not found")
}

func TestMarkWaitReadyReported(t *testing.T) {
	assert.NoError(t, markWaitReadyReported(nil))

	err := markWaitReadyReported(&waitReadyTimeoutError{Agent: "a1", Timeout: time.Second})
	assert.True(t, isReportedInJSON(err), "JSON mode prints no banner")
	assert.Equal(t, exitCodeNotReady, exitCodeFor(err))

	err = markWaitReadyReported(errors.New("agent stopped"))
	assert.True(t, isReportedInJSON(err))
	assert.Equal(t, 1, exitCodeFor(err))
}

func TestValidateWaitReadyFlags(t *testing.T) {
	origReady, origNoWait := startWaitReady, startNoWait
	t.Cleanup(func() { startWaitReady, startNoWait = origReady, origNoWait })

	startWaitReady, startNoWait = true, true
	assert.ErrorContains(t, validateWaitReadyFlags(), "--wait-ready cannot be used with --no-wait")
	startWaitReady, startNoWait = true, false
	assert.NoError(t, validateWaitReadyFlags())
	startWaitReady, startNoWait = false, true
	assert.NoError(t, validateWaitReadyFlags())
}

func TestRemainingWaitReadyTimeout(t *testing.T) {
	orig := startWaitTimeout
	t.Cleanup(func() { startWaitTimeout = orig })

	startWaitTimeout = 0
	assert.Equal(t, 120*time.Second, remainingWaitReadyTimeout(time.Now()))
	startWaitTimeout = time.Minute
	got := remainingWaitReadyTimeout(time.Now().Add(-20 * time.Second))
	assert.InDelta(t, float64(40*time.Second), float64(got), float64(time.Second))
	assert.Equal(t, minWaitReadyTimeout, remainingWaitReadyTimeout(time.Now().Add(-2*time.Minute)))
}

// Hub path: --wait-ready with JSON output. The agent reaches running but
// stays initializing, so the command writes details.ready=false, prints no
// error banner, and exits 3.
func TestFinishHubStart_WaitReadyTimeoutJSON(t *testing.T) {
	hub := &launchMockHub{t: t, created: true, afterCreate: []interface{}{
		hubclient.Agent{ID: "id-1", Slug: "a1", Phase: "running", Activity: "initializing"},
	}}
	hubCtx := setupLaunchStartTest(t, hub)
	fastWaitReadyPoll(t)
	origReady := startWaitReady
	t.Cleanup(func() { startWaitReady = origReady })
	startWaitReady, outputFormat, startWaitTimeout = true, "json", 50*time.Millisecond

	var err error
	stdout := captureStdout(t, func() {
		err = finishHubStart(hubCtx, launchTestProjectID, "a1", false, false, finalizeCreateResponse(nil), nil, true)
	})
	require.Error(t, err)
	assert.Equal(t, exitCodeNotReady, exitCodeFor(err))
	assert.True(t, isReportedInJSON(err), "the result is already in the JSON document")

	var result ActionResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), "stdout must be one JSON document: %q", stdout)
	assert.Equal(t, false, result.Details["ready"])
	assert.Equal(t, "initializing", result.Details["activity"])
}

// Hub path: --wait-ready in text mode waits through initializing and
// reports the agent ready.
func TestFinishHubStart_WaitReadySuccessText(t *testing.T) {
	hub := &launchMockHub{t: t, created: true, afterCreate: []interface{}{
		hubclient.Agent{ID: "id-1", Slug: "a1", Phase: "running", Activity: "initializing"},
		hubclient.Agent{ID: "id-1", Slug: "a1", Phase: "running", Activity: "initializing"},
		hubclient.Agent{ID: "id-1", Slug: "a1", Phase: "running", Activity: "working"},
	}}
	hubCtx := setupLaunchStartTest(t, hub)
	fastWaitReadyPoll(t)
	origReady := startWaitReady
	t.Cleanup(func() { startWaitReady = origReady })
	startWaitReady = true

	var err error
	stderr := captureStderr(t, func() {
		_ = captureStdout(t, func() {
			err = finishHubStart(hubCtx, launchTestProjectID, "a1", false, false, finalizeCreateResponse(nil), nil, true)
		})
	})
	require.NoError(t, err)
	assert.Contains(t, stderr, "to accept input (starting)")
	assert.Contains(t, stderr, "Agent 'a1' is ready.")
}
