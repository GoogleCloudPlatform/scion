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

func synthTurn(text string) voiceproto.TurnCaptureEvent {
	return voiceproto.TurnCaptureEvent{
		EntryKind: voiceproto.DebugEntryOrdinaryTurn, TurnGroupKey: "g", AttemptSeq: 1, PlaybackID: "pb",
		IntendedSpeech: voiceproto.IntendedSpeechField{TaggedText: voiceproto.NewTaggedTextOK(text), Source: voiceproto.IntendedSourceSynthesisInput},
	}
}

func TestDebugStore_NoBackfillAndWindowExpiry(t *testing.T) {
	st, clk := newTestDebugStore(DebugCaptureConfig{CaptureWindow: 10 * time.Minute, Retention: 20 * time.Minute})
	sink := st.Sink("u1", allowAll)
	sink.RecordTurn(synthTurn("before start"))

	s, err := st.Start("u1")
	require.NoError(t, err)
	assert.True(t, s.Active)
	assert.Equal(t, 0, s.EntryCount, "no backfill")
	again, err := st.Start("u1")
	require.NoError(t, err)
	assert.Equal(t, *s.LogSessionID, *again.LogSessionID)
	assert.Equal(t, *s.CaptureExpiresAt, *again.CaptureExpiresAt, "start never extends the window")

	sink.RecordTurn(synthTurn("during"))
	clk.advance(10 * time.Minute)
	assert.False(t, sink.Active())
	sink.RecordTurn(synthTurn("after expiry"))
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
	sink.RecordTurn(synthTurn("late"))
	_, e, _ := st.Entries("u1", "")
	assert.Empty(t, e)

	s, _ := st.Start("u1")
	sink.RecordTurn(synthTurn("one"))
	n, err := st.DeleteSession("u1", *s.LogSessionID)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	sink.RecordTurn(synthTurn("after delete"))
	_, _, err = st.Entries("u1", *s.LogSessionID)
	assert.ErrorIs(t, err, ErrDebugNotFound)

	_, _ = st.Start("u1")
	rs := st.Revoke("u1")
	assert.Equal(t, DebugStopRevoked, *rs.StopReason)
	sink.RecordTurn(synthTurn("after revoke"))

	_, _ = st.Start("u1")
	sink.RecordTurn(synthTurn("x"))
	assert.Positive(t, st.DeleteAll("u1"))
	assert.False(t, sink.Active())
}

func TestDebugStore_OwnerIsolation(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	a, _ := st.Start("alice")
	st.Sink("alice", allowAll).RecordTurn(synthTurn("alice-private"))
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
		sink.RecordTurn(synthTurn(strings.Repeat("é", 20)))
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
	sink.RecordTurn(synthTurn("ok"))
	on = false
	assert.False(t, sink.Active())
	sink.RecordTurn(synthTurn("dropped"))
	assert.False(t, st.Sink("u1", nil).Active())
	_, entries, _ := st.Entries("u1", "")
	assert.Len(t, entries, 1)
}

func TestDebugStore_PlaybackStatusUpdatesActiveEntry(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	_, _ = st.Start("u1")
	sink := st.Sink("u1", allowAll)
	sink.RecordTurn(synthTurn("hi"))
	sink.UpdatePlaybackStatus("pb", voiceproto.PlaybackStatus{PlaybackAckReceived: true})
	sink.UpdatePlaybackStatus("other", voiceproto.PlaybackStatus{PlaybackAckReceived: true})
	_, entries, _ := st.Entries("u1", "")
	require.Len(t, entries, 1)
	assert.True(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)
}
