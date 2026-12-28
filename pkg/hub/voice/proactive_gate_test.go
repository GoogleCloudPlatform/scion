// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package voice

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProactiveGateReason_ClosedContentFreeCodes(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	seen := map[string]bool{}
	for r := GateReasonNone; r < gateReasonCount; r++ {
		name := r.String()
		require.NotEqual(t, "", name, "reason %d must have a code", r)
		require.NotEqual(t, "unknown", name)
		require.Regexp(t, re, name)
		require.False(t, seen[name], "duplicate code %q", name)
		seen[name] = true
	}
	require.Equal(t, "unknown", gateReasonCount.String())
	require.Equal(t, "unknown", ProactiveGateReason(250).String())
}

func TestProactiveScheduler_GateReasonCountsBounded(t *testing.T) {
	var nilSched *ProactiveScheduler
	require.Empty(t, nilSched.GateReasonCounts())

	s := &ProactiveScheduler{}
	s.recordGate(GateReasonQuietHours)
	s.recordGate(GateReasonQuietHours)
	s.recordGate(ProactiveGateReason(250)) // out of range is dropped
	require.Equal(t, map[string]int64{"quiet_hours": 2}, s.GateReasonCounts())
}

func TestClassifyProactiveInterruptReason_ExplicitClientInterruptedAndPlaybackError(t *testing.T) {
	cases := []struct {
		raw  string
		want ProactiveInterruptReason
	}{
		{"client_interrupted", ProactiveInterruptClientInterrupted},
		{"  CLIENT_INTERRUPTED  ", ProactiveInterruptClientInterrupted},
		{"playback_error", ProactiveInterruptPlaybackError},
		{"audio_playback_error_secret_device_99", ProactiveInterruptPlaybackError},
		// Generic "interrupted" must never be inferred as playback_error or client_interrupted.
		{"interrupted", ProactiveInterruptOther},
		{"unknown_secret_summary_xyz", ProactiveInterruptOther},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, ClassifyProactiveInterruptReason(tc.raw), "raw=%q", tc.raw)
	}
	require.Equal(t, ProactiveInterruptReason("client_interrupted"), ProactiveInterruptClientInterrupted)
	require.Equal(t, ProactiveInterruptReason("playback_error"), ProactiveInterruptPlaybackError)
}

func TestProactiveMetrics_DownstreamCountersBoundedAndZeroValueSafe(t *testing.T) {
	var m ProactiveMetrics
	m.RecordSpeechOutcome(ProactiveSpeechOutcomeSynthFailed)
	m.RecordSpeechOutcome(ProactiveSpeechOutcomeVerifyRejected)
	m.RecordSpeechOutcome(ProactiveSpeechOutcomeSkippedBusy)
	m.RecordSpeechOutcome(ProactiveSpeechOutcomeInterruptedBeforeClaim)
	m.RecordSpeechOutcome(ProactiveSpeechOutcomeReason("secret_unbounded_code_123"))

	m.RecordAckOutcome(ProactiveAckOutcomeCompleted)
	m.RecordAckOutcome(ProactiveAckOutcomeInterrupted)
	m.RecordAckOutcome(ProactiveAckOutcome("secret_ack_code_456"))

	m.RecordRefusal(ProactiveRefusalReason("unbounded_refusal_789"))

	snap := m.Snapshot()
	require.Equal(t, map[ProactiveSpeechOutcomeReason]int64{
		ProactiveSpeechOutcomeSynthFailed:            1,
		ProactiveSpeechOutcomeVerifyRejected:         1,
		ProactiveSpeechOutcomeSkippedBusy:            1,
		ProactiveSpeechOutcomeInterruptedBeforeClaim: 1,
	}, snap.SpeechOutcomes)
	require.Equal(t, map[ProactiveAckOutcome]int64{
		ProactiveAckOutcomeCompleted:   1,
		ProactiveAckOutcomeInterrupted: 1,
	}, snap.AckOutcomes)
	// Unknown refusal must never collapse into already_claimed.
	require.Zero(t, snap.ClaimRefusals[ProactiveRefusalAlreadyClaimed])
	require.Equal(t, int64(1), snap.ClaimRefusals[ProactiveRefusalClaimError])

	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	for _, forbidden := range []string{"secret", "unbounded", "123", "456", "789"} {
		require.False(t, strings.Contains(strings.ToLower(string(raw)), forbidden),
			"snapshot leaked %q: %s", forbidden, string(raw))
	}
}
