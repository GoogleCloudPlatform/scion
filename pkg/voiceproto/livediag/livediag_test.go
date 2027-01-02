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

package livediag_test

import (
	"bytes"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/livediagtest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// captureOrdinaryOutput redirects everything the Hub's ordinary logging could
// reach and returns what was written to it.
func captureOrdinaryOutput(t *testing.T, fn func()) string {
	t.Helper()
	var logged bytes.Buffer
	prevSlog, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	prevStdout, prevStderr := os.Stdout, os.Stderr
	r, wr, err := os.Pipe()
	require.NoError(t, err)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(&logged)
	os.Stdout, os.Stderr = wr, wr
	defer func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		os.Stdout, os.Stderr = prevStdout, prevStderr
	}()
	fn()
	require.NoError(t, wr.Close())
	piped, err := io.ReadAll(r)
	require.NoError(t, err)
	return logged.String() + string(piped)
}

func TestDisabledIsNoOp(t *testing.T) {
	restore := livediag.Install(nil)
	defer restore()
	out := captureOrdinaryOutput(t, func() {
		livediag.Record(livediag.SignalGate, "quiet_hours")
		var e *livediag.Emitter
		e.Record(livediag.SignalGate, "quiet_hours")
		e.Close(time.Second)
		assert.Zero(t, e.Failures())
	})
	assert.Empty(t, out)
	assert.Zero(t, testing.AllocsPerRun(100, func() { livediag.Record(livediag.SignalGate, "quiet_hours") }))
}

func TestOnlyVocabularyValuesAreEmitted(t *testing.T) {
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	for _, bad := range []string{"", "user_id=abc", "vs_secret_session", "Bearer tok-123", "please send the report"} {
		livediag.Record(livediag.SignalGate, bad)
		livediag.Record(livediag.Signal(bad), "quiet_hours")
	}
	livediag.Record(livediag.SignalDownstream, "quiet_hours")
	flush()
	assert.Empty(t, sink.Entries())
}

func TestEveryRecallReasonIsInBothRecallVocabularies(t *testing.T) {
	for _, reason := range recall.ValidFallbackReasons() {
		assert.True(t, livediag.Known(livediag.SignalRecallSourceView, string(reason)), reason)
		assert.True(t, livediag.Known(livediag.SignalRecallSession, string(reason)), reason)
	}
}

func TestPollFloodIsAggregated(t *testing.T) {
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	livediag.Record(livediag.SignalGate, "quiet_hours")
	sink.AwaitEntries(t, 1) // the first occurrence is not delayed
	for range 1000 {
		livediag.Record(livediag.SignalGate, "quiet_hours")
	}
	assert.Len(t, sink.Entries(), 1, "repeats within the interval must be held")
	flush()
	entries := sink.Entries()
	require.Len(t, entries, 2)
	assert.Equal(t, int64(1), entries[0].Count)
	assert.Equal(t, int64(1000), entries[1].Count)
	assert.Equal(t, "eligibility", entries[1].Stage)
	assert.True(t, sink.Closed())
	livediagtest.AssertClean(t, entries)
}

func TestNewReasonIsNotDelayedByAnotherReasonsInterval(t *testing.T) {
	sink := &livediagtest.Sink{}
	livediagtest.Install(t, sink)
	livediag.Record(livediag.SignalGate, "quiet_hours")
	sink.AwaitEntries(t, 1)
	livediag.Record(livediag.SignalGate, "device_muted")
	sink.AwaitEntries(t, 2)
}

func TestAggregatedDeltasFlushEveryInterval(t *testing.T) {
	sink := &livediagtest.Sink{}
	e := livediag.New(sink, livediag.Options{Interval: 20 * time.Millisecond})
	defer e.Close(time.Second)
	// Each round writes without Close, so the interval timer must do the work.
	for round := 1; round <= 4; round++ {
		e.Record(livediag.SignalGate, "rate_limited")
		sink.AwaitEntries(t, round)
	}
	assert.Equal(t, int64(4), sink.Totals()["gate/rate_limited"])
}

func TestFailingSinkNeverReachesOrdinaryLogs(t *testing.T) {
	for name, sink := range map[string]livediag.Sink{
		"error": &livediagtest.Sink{Err: errors.New("boom user-1234")},
		"panic": panicSink{},
	} {
		t.Run(name, func(t *testing.T) {
			var e *livediag.Emitter
			out := captureOrdinaryOutput(t, func() {
				e = livediag.New(sink, livediag.Options{Interval: time.Hour})
				e.Record(livediag.SignalGate, "quiet_hours")
				e.Record(livediag.SignalDownstream, "synth_failed")
				e.Close(5 * time.Second)
			})
			assert.Empty(t, out)
			assert.GreaterOrEqual(t, e.Failures(), int64(2))
		})
	}
}

type panicSink struct{}

func (panicSink) Write(livediag.Entry) error { panic("user-1234") }
func (panicSink) Close() error               { panic("user-1234") }

func TestBlockedSinkNeverBlocksRecordOrShutdown(t *testing.T) {
	sink := &livediagtest.Sink{Block: make(chan struct{})}
	e := livediag.New(sink, livediag.Options{Interval: time.Millisecond})
	start := time.Now()
	for range 10000 {
		e.Record(livediag.SignalGate, "quiet_hours")
		e.Record(livediag.SignalRecallSession, "lookup_failed")
	}
	assert.Less(t, time.Since(start), 5*time.Second)
	start = time.Now()
	e.Close(50 * time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second)
	close(sink.Block) // let the worker finish
	e.Close(5 * time.Second)
	assert.True(t, sink.Closed())
}

func TestCloseStopsAcceptingAndConcurrentUseIsSafe(t *testing.T) {
	sink := &livediagtest.Sink{}
	e := livediag.New(sink, livediag.Options{Interval: time.Millisecond})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				e.Record(livediag.SignalDownstream, "completed")
			}
		}()
	}
	wg.Wait()
	e.Close(5 * time.Second)
	assert.Equal(t, int64(4000), sink.Totals()["downstream/completed"])
	e.Record(livediag.SignalDownstream, "completed")
	e.Close(time.Second)
	assert.Equal(t, int64(4000), sink.Totals()["downstream/completed"])
}
