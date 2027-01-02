// Copyright 2027 Google LLC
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

package voice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/livediagtest"
)

func testerSentinels(h *parityHarness) []string {
	return []string{h.ownerID, h.projectID, h.agentID, h.installationID, h.deviceID, "vs_parity_", "Build blocked", "Atlas", "Not/AZone"}
}

func TestLiveDiagnostics_VocabulariesMatchProducers(t *testing.T) {
	for r := GateReasonNone + 1; r < gateReasonCount; r++ {
		assert.True(t, livediag.Known(livediag.SignalGate, r.String()), r.String())
	}
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	m := NewProactiveMetrics()
	for _, r := range []ProactiveInterruptReason{ProactiveInterruptBargeIn, ProactiveInterruptMute, ProactiveInterruptLeaseLoss, ProactiveInterruptVisibility, ProactiveInterruptPrefsChanged, ProactiveInterruptTopicClosed, ProactiveInterruptClientClose, ProactiveInterruptClientInterrupted, ProactiveInterruptPlaybackError, ProactiveInterruptOther} {
		m.RecordInterruption(r)
	}
	for _, r := range []ProactiveRefusalReason{ProactiveRefusalAlreadyClaimed, ProactiveRefusalNotClaimable, ProactiveRefusalRateLimited, ProactiveRefusalLeaseLost, ProactiveRefusalDuplicateSubmission, ProactiveRefusalClaimError} {
		m.RecordRefusal(r)
	}
	for _, r := range []ProactiveSpeechOutcomeReason{ProactiveSpeechOutcomeSynthFailed, ProactiveSpeechOutcomeVerifyRejected, ProactiveSpeechOutcomeSkippedBusy, ProactiveSpeechOutcomeInterruptedBeforeClaim} {
		m.RecordSpeechOutcome(r)
	}
	m.RecordAckOutcome(ProactiveAckOutcomeCompleted)
	m.RecordAckOutcome(ProactiveAckOutcomeInterrupted)
	for _, d := range []time.Duration{time.Millisecond, 2 * time.Second, 10 * time.Second, time.Minute, time.Hour} {
		m.RecordHoldTime(d)
	}
	m.RecordManualPlay()
	m.RecordDigestOffer()
	m.RecordDigestHighlightsRead()
	m.RecordDigestDefer()
	flush()
	// 10 interruptions, 6 refusals, 4 speech, 2 ack, 5 buckets, 4 scalars.
	assert.Len(t, sink.Totals(), 31)
	livediagtest.AssertClean(t, sink.Entries())
}

func TestLiveDiagnostics_OneTesterPollFlood(t *testing.T) {
	h := newParityHarness(t, "gemini", false, "")
	h.seedUpdate("Build blocked", h.clock())
	h.advance(2 * time.Second)
	setPrefs(t, h, func(p *store.VoiceProactivePreferences) {
		p.QuietHoursEnabled = true
		p.QuietTimezone = "Not/AZone"
	})
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)

	const polls = 300
	require.False(t, h.sched.EvaluateAndSpeak(context.Background()))
	sink.AwaitEntries(t, 1)
	for range polls - 1 {
		require.False(t, h.sched.EvaluateAndSpeak(context.Background()))
	}
	assert.Len(t, sink.Entries(), 1)
	flush()

	assert.Len(t, sink.Entries(), 2)
	assert.Equal(t, map[string]int64{"gate/quiet_hours": polls}, sink.Totals())
	assert.Equal(t, int64(polls), h.sched.GateReasonCounts()["quiet_hours"])
	livediagtest.AssertClean(t, sink.Entries(), testerSentinels(h)...)
}

type listFaultStore struct{ ProactiveStore }

func (listFaultStore) ListUpdatesForDigest(context.Context, string, int) ([]*store.VoiceProactiveUpdate, error) {
	return nil, errors.New("synthetic list failure")
}

func TestLiveDiagnostics_CandidateListFailure(t *testing.T) {
	h := newParityHarness(t, "gemini", false, "")
	h.advance(2 * time.Second)
	h.sched.store = listFaultStore{h.sched.store}
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	require.False(t, h.sched.EvaluateAndSpeak(context.Background()))
	flush()
	require.Len(t, sink.Entries(), 1)
	assert.Equal(t, "candidate_list", sink.Entries()[0].Stage)
	assert.Equal(t, "candidate_list_failed", sink.Entries()[0].Reason)
	livediagtest.AssertClean(t, sink.Entries(), "synthetic list failure", h.ownerID)
}

// TestLiveDiagnostics_NoEffectOnDelivery runs the same delivery with each kind
// of sink, including one that never returns, and expects the same outcome.
func TestLiveDiagnostics_NoEffectOnDelivery(t *testing.T) {
	blocked := &livediagtest.Sink{Block: make(chan struct{})}
	for _, c := range []struct {
		name string
		sink *livediagtest.Sink
	}{
		{"disabled", nil},
		{"healthy", &livediagtest.Sink{}},
		{"failing", &livediagtest.Sink{Err: errors.New("sink down")}},
		{"blocked", blocked},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			h.seedUpdate("Build blocked", h.clock())
			h.advance(2 * time.Second)
			var emitter *livediag.Emitter
			if c.sink != nil {
				emitter = livediag.New(c.sink, livediag.Options{Interval: time.Hour})
			}
			restore := livediag.Install(emitter)
			defer restore()

			require.True(t, h.sched.EvaluateAndSpeak(context.Background()))
			calls, _, _ := h.mock.snapshot()
			assert.Equal(t, 1, calls)
			assert.Empty(t, h.sched.GateReasonCounts())

			if c.sink == blocked {
				close(blocked.Block)
			}
			emitter.Close(5 * time.Second)
			if c.sink != nil {
				assert.NotEmpty(t, c.sink.Entries(), "the delivery path emits a downstream entry")
				livediagtest.AssertClean(t, c.sink.Entries(), testerSentinels(h)...)
			}
		})
	}
}
