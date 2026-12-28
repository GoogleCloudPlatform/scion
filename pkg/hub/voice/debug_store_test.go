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

package voice

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type fakeDebugClock struct{ t time.Time }

func (c *fakeDebugClock) now() time.Time          { return c.t }
func (c *fakeDebugClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestDebugStore(cfg DebugCaptureConfig) (*DebugCaptureStore, *fakeDebugClock) {
	clk := &fakeDebugClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	cfg.Clock = clk.now
	return NewDebugCaptureStore(cfg), clk
}

func allowAll() bool { return true }

// record stamps ev with the sink's current capture generation (what Session
// does for a turn admitted now) and records it.
func record(sink voiceproto.DebugTranscriptSink, ev voiceproto.TurnCaptureEvent) {
	ev.CaptureGen = sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
	sink.RecordTurn(ev)
}

func synthTurn(text string) voiceproto.TurnCaptureEvent {
	return voiceproto.TurnCaptureEvent{
		EntryKind: voiceproto.DebugEntryOrdinaryTurn, TurnGroupKey: "g", AttemptSeq: 1, PlaybackID: "pb",
		IntendedSpeech: voiceproto.IntendedSpeechField{TaggedText: voiceproto.NewTaggedTextOK(text), Source: voiceproto.IntendedSourceSynthesisInput},
	}
}

func TestDebugStore_NoBackfillAndWindowExpiry(t *testing.T) {
	st, clk := newTestDebugStore(DebugCaptureConfig{CaptureWindow: 10 * time.Minute, Retention: 20 * time.Minute})
	sink := st.Sink("u1", allowAll)
	record(sink, synthTurn("before start"))

	s, err := st.Start("u1")
	require.NoError(t, err)
	assert.True(t, s.Active)
	assert.Equal(t, 0, s.EntryCount, "no backfill")
	again, err := st.Start("u1")
	require.NoError(t, err)
	assert.Equal(t, *s.LogSessionID, *again.LogSessionID)
	assert.Equal(t, *s.CaptureExpiresAt, *again.CaptureExpiresAt, "start never extends the window")

	record(sink, synthTurn("during"))
	clk.advance(10 * time.Minute)
	assert.False(t, sink.Active())
	record(sink, synthTurn("after expiry"))
	sink.UpdatePlaybackStatus("pb", voiceproto.PlaybackStatus{PlaybackAckReceived: true})

	status, entries, err := st.Entries("u1", "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.False(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)
	assert.False(t, status.Active)
	assert.Equal(t, DebugStopCaptureExpired, *status.StopReason)

	clk.advance(20 * time.Minute)
	_, _, err = st.Entries("u1", "")
	assert.ErrorIs(t, err, ErrDebugNotFound, "retention elapsed")
	assert.False(t, st.Status("u1").Active)
}

func TestDebugStore_StopDeleteRevokeRejectLateWrites(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	sink := st.Sink("u1", allowAll)

	_, _ = st.Start("u1")
	st.Stop("u1")
	record(sink, synthTurn("late"))
	_, e, _ := st.Entries("u1", "")
	assert.Empty(t, e)

	s, _ := st.Start("u1")
	record(sink, synthTurn("one"))
	n, err := st.DeleteSession("u1", *s.LogSessionID)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	record(sink, synthTurn("after delete"))
	_, _, err = st.Entries("u1", *s.LogSessionID)
	assert.ErrorIs(t, err, ErrDebugNotFound)

	_, _ = st.Start("u1")
	rs := st.Revoke("u1")
	assert.Equal(t, DebugStopRevoked, *rs.StopReason)
	record(sink, synthTurn("after revoke"))

	_, _ = st.Start("u1")
	record(sink, synthTurn("x"))
	assert.Positive(t, st.DeleteAll("u1"))
	assert.False(t, sink.Active())
}

func TestDebugStore_OwnerIsolation(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	a, _ := st.Start("alice")
	record(st.Sink("alice", allowAll), synthTurn("alice-private"))
	_, entries, err := st.Entries("bob", "")
	assert.ErrorIs(t, err, ErrDebugNotFound)
	assert.Empty(t, entries)
	_, _, err = st.Entries("bob", *a.LogSessionID)
	assert.ErrorIs(t, err, ErrDebugNotFound)
	_, err = st.DeleteSession("bob", *a.LogSessionID)
	assert.ErrorIs(t, err, ErrDebugNotFound)
	_, err = st.EntriesByID("bob", []string{*a.LogSessionID + "_1"})
	assert.ErrorIs(t, err, ErrDebugNotFound)
	assert.False(t, st.Status("bob").Active)
	assert.False(t, st.Sink("bob", allowAll).Active())
	assert.True(t, st.Status("alice").Active)
}

func TestDebugStore_Bounds(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{MaxEntries: 2, MaxSessions: 2, MaxOwners: 2, MaxFieldBytes: 8})
	_, _ = st.Start("u1")
	sink := st.Sink("u1", allowAll)
	for i := 0; i < 5; i++ {
		record(sink, synthTurn(strings.Repeat("é", 20)))
	}
	status, entries, err := st.Entries("u1", "")
	require.NoError(t, err)
	assert.Len(t, entries, 2)
	assert.True(t, status.StorageCapReached)
	require.NotNil(t, entries[0].IntendedSpeech.Text)
	assert.LessOrEqual(t, len(*entries[0].IntendedSpeech.Text), 8)
	assert.True(t, entries[0].IntendedSpeech.Truncated)

	st.Stop("u1")
	_, err = st.Start("u1")
	require.NoError(t, err)
	st.Stop("u1")
	_, err = st.Start("u1")
	assert.ErrorIs(t, err, ErrDebugSessionLimit)

	_, err = st.Start("u2")
	require.NoError(t, err)
	_, err = st.Start("u3")
	assert.ErrorIs(t, err, ErrDebugStoreFull)
}

func TestDebugStore_SinkIneligibleDropsEverything(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	_, _ = st.Start("u1")
	on := true
	sink := st.Sink("u1", func() bool { return on })
	record(sink, synthTurn("ok"))
	on = false
	assert.False(t, sink.Active())
	record(sink, synthTurn("dropped"))
	assert.False(t, st.Sink("u1", nil).Active())
	assert.False(t, st.Status("u1").Active, "ineligibility revokes the capture for good")
	on = true
	assert.False(t, sink.Active(), "recovery must not resume a revoked capture")
	_, entries, _ := st.Entries("u1", "")
	assert.Len(t, entries, 1)
}

func TestDebugStore_PlaybackStatusUpdatesActiveEntry(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	_, _ = st.Start("u1")
	sink := st.Sink("u1", allowAll)
	record(sink, synthTurn("hi"))
	sink.UpdatePlaybackStatus("pb", voiceproto.PlaybackStatus{PlaybackAckReceived: true})
	sink.UpdatePlaybackStatus("other", voiceproto.PlaybackStatus{PlaybackAckReceived: true})
	_, entries, _ := st.Entries("u1", "")
	require.Len(t, entries, 1)
	assert.True(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)
}

func TestDebugStore_NoBackfillAndCrossCaptureBinding(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	sink := st.Sink("u1", allowAll)
	rep := sink.(voiceproto.DebugGenerationReporter)

	// A turn admitted before Start carries generation 0 and never appears.
	preStart := rep.CaptureGeneration()
	assert.Zero(t, preStart)
	_, _ = st.Start("u1")
	ev := synthTurn("begun before start")
	ev.CaptureGen = preStart
	sink.RecordTurn(ev)
	_, entries, _ := st.Entries("u1", "")
	assert.Empty(t, entries, "no backfill of a turn begun before Start")

	// A turn begun under capture A completes after Stop and Start B: dropped.
	genA := rep.CaptureGeneration()
	require.NotZero(t, genA)
	st.Stop("u1")
	b, err := st.Start("u1")
	require.NoError(t, err)
	late := synthTurn("late result from A")
	late.CaptureGen = genA
	sink.RecordTurn(late)
	assert.NotEqual(t, genA, rep.CaptureGeneration())
	_, entriesB, _ := st.Entries("u1", *b.LogSessionID)
	assert.Empty(t, entriesB, "late result from A must never appear in B")

	// Same after Delete and after expiry.
	genB := rep.CaptureGeneration()
	_, _ = st.DeleteSession("u1", *b.LogSessionID)
	c, _ := st.Start("u1")
	lateB := synthTurn("late result from B")
	lateB.CaptureGen = genB
	sink.RecordTurn(lateB)
	_, entriesC, _ := st.Entries("u1", *c.LogSessionID)
	assert.Empty(t, entriesC)
	record(sink, synthTurn("current"))
	_, entriesC, _ = st.Entries("u1", *c.LogSessionID)
	assert.Len(t, entriesC, 1)
}

func TestDebugStore_ExpiredThenRestartRejectsOldGeneration(t *testing.T) {
	st, clk := newTestDebugStore(DebugCaptureConfig{CaptureWindow: time.Minute})
	sink := st.Sink("u1", allowAll)
	_, _ = st.Start("u1")
	genA := sink.(voiceproto.DebugGenerationReporter).CaptureGeneration()
	clk.advance(2 * time.Minute)
	_, _ = st.Start("u1")
	ev := synthTurn("from expired A")
	ev.CaptureGen = genA
	sink.RecordTurn(ev)
	_, entries, _ := st.Entries("u1", "")
	assert.Empty(t, entries)
}

func TestDebugStore_GateChangeRevokesPermanently(t *testing.T) {
	open, token := true, int64(1)
	st, _ := newTestDebugStore(DebugCaptureConfig{Gate: func() (bool, int64) { return open, token }})
	_, err := st.Start("u1")
	require.NoError(t, err)
	assert.True(t, st.Status("u1").Active)

	// Close and re-open between observations: the token change alone revokes.
	token = 2
	status := st.Status("u1")
	assert.False(t, status.Active)
	assert.Equal(t, DebugStopRevoked, *status.StopReason)

	// Gate closed: Start is refused; once reopened the owner must opt in anew.
	open = false
	_, err = st.Start("u1")
	assert.ErrorIs(t, err, ErrDebugGateClosed)
	open = true
	assert.False(t, st.Status("u1").Active, "recovery never resumes a revoked capture")
	s, err := st.Start("u1")
	require.NoError(t, err)
	assert.True(t, s.Active)
}

func TestDebugStore_IdleExpiryCleansUpWithoutFurtherRequests(t *testing.T) {
	st := NewDebugCaptureStore(DebugCaptureConfig{CaptureWindow: 30 * time.Millisecond, Retention: 30 * time.Millisecond})
	_, err := st.Start("idle-owner")
	require.NoError(t, err)
	record(st.Sink("idle-owner", allowAll), synthTurn("x"))
	require.Equal(t, 1, st.heldOwners())
	// No owner request is made from here on; the timers must delete the data.
	require.Eventually(t, func() bool { return st.heldOwners() == 0 }, 3*time.Second, 10*time.Millisecond)
}

func TestDebugStore_DefaultReadNeverFallsBackToOlderLog(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	sink := st.Sink("u1", allowAll)
	a, _ := st.Start("u1")
	record(sink, synthTurn("log A"))
	st.Revoke("u1") // A is stopped but retained
	b, err := st.Start("u1")
	require.NoError(t, err)
	_, err = st.DeleteSession("u1", *b.LogSessionID)
	require.NoError(t, err)

	_, _, err = st.Entries("u1", "")
	assert.ErrorIs(t, err, ErrDebugNotFound, "unqualified read must not fall back to A")
	assert.Nil(t, st.Status("u1").LogSessionID, "status must not report A either")
	record(sink, synthTurn("late write after B deleted"))
	_, entries, err := st.Entries("u1", *a.LogSessionID)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "A is reachable by explicit id and untouched")
	_, _, err = st.Entries("u1", *b.LogSessionID)
	assert.ErrorIs(t, err, ErrDebugNotFound)
}
