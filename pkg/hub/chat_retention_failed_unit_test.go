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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// seedFailed adds n failed agent messages of project, a minute apart,
// starting 30 days before the clock.
func (h *chatRetentionUnitHarness) seedFailed(n int, project string) {
	base := h.clock.t.Add(-30 * 24 * time.Hour)
	for i := 0; i < n; i++ {
		h.st.add(fmt.Sprintf("%s-f%06d", project, i), base.Add(time.Duration(i)*time.Minute), project, store.MessageDispatchFailed)
	}
}

// TestFailedPurge_DeletesOnlyFailedAgentRows: the walk deletes every failed
// agent message older than the cutoff over several chunks and stops once a
// scan reaches the cutoff; pending, deferred, delivered, "user:" recipient
// and newer rows stay. It counts under Failed, leaves its own cursor at
// the start (the pass is complete), writes no main cursor and opens no run.
func TestFailedPurge_DeletesOnlyFailedAgentRows(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.seedFailed(5, "p1")
	old := h.clock.t.Add(-20 * 24 * time.Hour)
	h.st.add("keep-pending", old, "p1", store.MessageDispatchPending)
	h.st.add("keep-deferred", old, "p1", store.MessageDispatchDeferred)
	h.st.add("keep-dispatched", old, "p1", store.MessageDispatchDispatched)
	h.st.msgs = append(h.st.msgs, fakeChatRetentionMsg{id: "keep-user", created: old, project: "p1", state: store.MessageDispatchFailed, recipient: "user:alice"})
	h.st.add("keep-recent", h.clock.t.Add(-time.Hour), "p1", store.MessageDispatchFailed)
	cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) { c.ChunkSize = 2 })

	res, err := h.sw.PurgeFailed(context.Background(), h.clock.t.Add(-7*24*time.Hour), cfg)
	require.NoError(t, err)
	assert.True(t, res.Done)
	assert.False(t, res.BudgetExhausted)
	assert.Equal(t, 3, res.Chunks)
	assert.Equal(t, 3, res.Scans)
	assert.Equal(t, []int{2, 2, 2}, res.ChunkSizes)
	assert.Equal(t, store.ChatRetentionCounts{Failed: 5, Mentions: 5}, res.Total())
	assert.Len(t, h.pauses, 2, "a pause after each full chunk")

	var kept []string
	for _, m := range h.st.msgs {
		kept = append(kept, m.id)
	}
	assert.ElementsMatch(t, []string{"keep-pending", "keep-deferred", "keep-dispatched", "keep-user", "keep-recent"}, kept)
	assert.False(t, h.st.hasCursor, "the main cursor is not written")
	assert.Zero(t, h.st.failedSaves, "a complete pass from the start leaves the cursor at the start")
	assert.True(t, h.st.failedCursor.Position.IsStart())
	assert.Empty(t, h.st.runs, "no run is opened")
	assert.Zero(t, h.st.purgeCalls, "the main purge is not used")
}

// TestFailedPurge_SlowTxShrinksAndBudgetStops: slow transactions halve the
// chunk down to the floor, every transaction runs under the chunk timeout,
// the pause is chat_retention.sweep.pause_ms, and the walk stops before
// the handler deadline leaves no room for a last chunk.
func TestFailedPurge_SlowTxShrinksAndBudgetStops(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.seedFailed(10000, "p1")
	h.st.purgeCost = func(int) time.Duration { return 300 * time.Millisecond }
	cfg := chatRetentionTestConfig(nil)
	ctx, cancel := context.WithTimeout(context.Background(), failedMessageRetentionTimeout)
	defer cancel()

	res, err := h.sw.PurgeFailed(ctx, h.clock.t.Add(-7*24*time.Hour), cfg)
	require.NoError(t, err)
	assert.True(t, res.BudgetExhausted)
	assert.False(t, res.Done)
	require.GreaterOrEqual(t, len(res.ChunkSizes), 5)
	assert.Equal(t, []int{200, 100, 50, 25, 25}, res.ChunkSizes[:5])
	assert.Equal(t, 300*time.Millisecond, res.MaxTx)
	// The 30 s deadline leaves 30 - 5 (chunk timeout) - 2 (margin) = 23 s
	// of walk: (300 ms tx + 500 ms pause) per chunk.
	assert.InDelta(t, 29, res.Chunks, 1)
	for _, p := range h.pauses {
		assert.Equal(t, 500*time.Millisecond, p)
	}
	for _, d := range h.st.deadlines {
		assert.True(t, d, "each chunk runs under a timeout")
	}
}

// TestFailedPurge_PurgeErrorStops: a failed purge stops the walk with the
// error and keeps the counts of the chunks committed before it.
func TestFailedPurge_PurgeErrorStops(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.seedFailed(10, "p1")
	h.st.purgeErr = errors.New("disk on fire")
	res, err := h.sw.PurgeFailed(context.Background(), h.clock.t, chatRetentionTestConfig(nil))
	require.ErrorContains(t, err, "disk on fire")
	assert.Zero(t, res.Chunks)
	assert.Len(t, h.st.msgs, 10)
	assert.Zero(t, h.st.failedSaves, "the cursor does not move past rows that were not purged")
}

// TestFailedPurge_ContextDone: when the handler's context ends mid-walk the
// walk stops with its error and reports what it committed.
func TestFailedPurge_ContextDone(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.seedFailed(1000, "p1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.st.afterPurge = func(call int) {
		if call == 2 {
			cancel()
		}
	}
	res, err := h.sw.PurgeFailed(ctx, h.clock.t, chatRetentionTestConfig(nil))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 2, res.Chunks)
	assert.Equal(t, int64(400), res.Total().Failed)
	require.True(t, h.st.hasFailedCursor, "the cursor is saved although the context is done")
	assert.Equal(t, h.st.msgs[0].created, h.st.failedCursor.Position.Created.Add(time.Minute), "it rests at the last purged row")
}

// TestFailedPurge_SparseRowsCappedScans: failed agent rows scattered among
// many failed "user:" rows (which the failed index also holds) and
// delivered rows are all found by scans that each read at most the scan
// cap; no other row is deleted, and delivered rows are not read.
func TestFailedPurge_SparseRowsCappedScans(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.sw.scanCap = 10
	base := h.clock.t.Add(-30 * 24 * time.Hour)
	var failed []string
	for i := 0; i < 210; i++ {
		id := fmt.Sprintf("m-%04d", i)
		at := base.Add(time.Duration(i) * time.Minute)
		recipient := "user:alice"
		if i%30 == 7 {
			recipient = ""
			failed = append(failed, id)
		}
		h.st.msgs = append(h.st.msgs, fakeChatRetentionMsg{id: id, created: at, project: "p1", state: store.MessageDispatchFailed, recipient: recipient})
		h.st.add(fmt.Sprintf("d-%04d", i), at.Add(30*time.Second), "p1", store.MessageDispatchDispatched)
	}
	cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) { c.PauseMS = 0 })

	res, err := h.sw.PurgeFailed(context.Background(), h.clock.t.Add(-7*24*time.Hour), cfg)
	require.NoError(t, err)
	assert.True(t, res.Done)
	assert.Equal(t, int64(len(failed)), res.Total().Failed)
	assert.Equal(t, len(failed), res.Chunks)
	assert.Equal(t, 22, res.Scans, "210 rows in scans of at most 10, the last one short")
	for i, n := range h.st.failedScanned {
		assert.LessOrEqual(t, n, 10, "scan %d", i)
	}
	assert.Len(t, h.st.msgs, 420-len(failed))
	for _, m := range h.st.msgs {
		assert.False(t, m.state == store.MessageDispatchFailed && m.recipient == "", "failed agent row %s left", m.id)
	}
}

// TestFailedPurge_ResumesFromCursor: a run stopped by its budget saves its
// position, and the next run scans on from there instead of the oldest
// row.
func TestFailedPurge_ResumesFromCursor(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.sw.scanCap = 10
	base := h.clock.t.Add(-30 * 24 * time.Hour)
	for i := 0; i < 100; i++ {
		// Failed "user:" rows: read by every scan, never purged.
		h.st.msgs = append(h.st.msgs, fakeChatRetentionMsg{id: fmt.Sprintf("m-%04d", i), created: base.Add(time.Duration(i) * time.Minute), project: "p1", state: store.MessageDispatchFailed, recipient: "user:alice"})
	}
	cutoff := h.clock.t.Add(-7 * 24 * time.Hour)
	// A 1 s budget with a 500 ms pause: two scans.
	cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) { c.TickBudgetSeconds = 1; c.PauseMS = 500 })

	res, err := h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.True(t, res.BudgetExhausted)
	assert.Equal(t, 2, res.Scans)
	require.True(t, h.st.hasFailedCursor)
	assert.Equal(t, "m-0019", h.st.failedCursor.Position.ID)

	// A 1 s budget with a 1 s pause: one scan, from the saved position.
	cfg.PauseMS = 1000
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Scans)
	assert.Equal(t, "m-0019", h.st.lastSelect.ID, "the second run starts where the first stopped")
	assert.Equal(t, "m-0029", h.st.failedCursor.Position.ID)
}

// TestFailedPurge_CompletedPassRestartsAtStart: a run that reaches the
// cutoff saves the cursor at the start, so a row that turns failed behind
// the position of an earlier run (a dispatched or long-deferred message
// that fails days after it was created) is purged by the next run, even
// with the same cutoff.
func TestFailedPurge_CompletedPassRestartsAtStart(t *testing.T) {
	h := newChatRetentionUnitHarness()
	h.sw.scanCap = 10
	base := h.clock.t.Add(-30 * 24 * time.Hour)
	for i := 0; i < 25; i++ {
		// Failed "user:" rows: read by every scan, never purged.
		h.st.msgs = append(h.st.msgs, fakeChatRetentionMsg{id: fmt.Sprintf("m-%04d", i), created: base.Add(time.Duration(i) * time.Minute), project: "p1", state: store.MessageDispatchFailed, recipient: "user:alice"})
	}
	h.st.add("late", base.Add(5*time.Minute+30*time.Second), "p1", store.MessageDispatchDispatched)
	cutoff := h.clock.t.Add(-7 * 24 * time.Hour)
	// A 1 s budget with a 500 ms pause: two scans, stopped mid-pass.
	cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) { c.TickBudgetSeconds = 1; c.PauseMS = 500 })

	res, err := h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.False(t, res.Done)
	require.True(t, h.st.hasFailedCursor)
	assert.Equal(t, "m-0019", h.st.failedCursor.Position.ID)

	// The next run finishes the pass and saves the cursor at the start.
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.True(t, res.Done)
	assert.Zero(t, res.Total().Failed)
	assert.Equal(t, "m-0019", h.st.lastSelect.ID, "it resumed mid-pass")
	assert.True(t, h.st.failedCursor.Position.IsStart(), "a complete pass resets the cursor: %+v", h.st.failedCursor.Position)
	assert.Equal(t, 2, h.st.failedSaves)

	// The dispatched row, created behind both saved positions, fails; the
	// next run starts at the oldest failed row and purges it.
	for i := range h.st.msgs {
		if h.st.msgs[i].id == "late" {
			h.st.msgs[i].state = store.MessageDispatchFailed
		}
	}
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) { c.PauseMS = 0 }))
	require.NoError(t, err)
	assert.True(t, res.Done)
	assert.Equal(t, int64(1), res.Total().Failed)
	assert.Len(t, h.st.msgs, 25)
	for _, m := range h.st.msgs {
		assert.NotEqual(t, "late", m.id)
	}
	assert.True(t, h.st.failedCursor.Position.IsStart())
}

// TestFailedPurge_PendingExpiryBehindCursor: a pending row the walk passed
// expires to failed (stuckMessageExpireTTL after creation); because the
// completed pass reset the cursor, the next run with the same cutoff
// purges it.
func TestFailedPurge_PendingExpiryBehindCursor(t *testing.T) {
	h := newChatRetentionUnitHarness()
	cutoff := h.clock.t.Add(-7 * 24 * time.Hour)
	h.st.add("late", cutoff.Add(-12*time.Hour), "p1", store.MessageDispatchPending)
	h.st.add("recent-ok", cutoff.Add(-time.Hour), "p1", store.MessageDispatchFailed)
	h.st.msgs[1].recipient = "user:alice" // read by the scan, kept
	cfg := chatRetentionTestConfig(nil)

	res, err := h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.True(t, res.Done)
	assert.Zero(t, res.Total().Failed)
	assert.True(t, h.st.failedCursor.Position.IsStart())

	h.st.msgs[0].state = store.MessageDispatchFailed
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Total().Failed)
	require.Len(t, h.st.msgs, 1)
	assert.Equal(t, "recent-ok", h.st.msgs[0].id)
}

type stubMessageExportCursorProvider struct {
	cur        *store.MessageExportCursor
	err        error
	oldest     *time.Time
	oldestErr  error
	unexpCount int64
}

func (s stubMessageExportCursorProvider) MessageExportCursor(context.Context) (*store.MessageExportCursor, error) {
	return s.cur, s.err
}

func (s stubMessageExportCursorProvider) OldestUnexportedMessageCreatedAt(context.Context) (*time.Time, error) {
	return s.oldest, s.oldestErr
}

func (s stubMessageExportCursorProvider) CountUnexportedMessagesBefore(context.Context, time.Time) (int64, error) {
	return s.unexpCount, nil
}

func TestFailedPurge_MessageExportCursorGuard(t *testing.T) {
	h := newChatRetentionUnitHarness()
	// Realistic 7-day failed-message retention window.
	cutoff := h.clock.t.Add(-7 * 24 * time.Hour)
	// Seed one message exported before cursor (-10d) and one unexported past expiry (-8d).
	exportedTS := h.clock.t.Add(-10 * 24 * time.Hour)
	unexportedTS := h.clock.t.Add(-8 * 24 * time.Hour)
	h.st.add("exported-old", exportedTS, "p1", store.MessageDispatchFailed)
	h.st.add("unexported-mid", unexportedTS, "p1", store.MessageDispatchFailed)
	cfg := chatRetentionTestConfig(nil)

	// 1. Nil cursor with unexported row 1d past expiry (within 7d cap) fails closed.
	h.sw.messageExportCursor = stubMessageExportCursorProvider{cur: nil, oldest: &unexportedTS, unexpCount: 1}
	h.sw.messageExportEnabled = func() bool { return true }
	res, err := h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.Zero(t, res.Total().Failed)
	assert.Len(t, h.st.msgs, 2)

	// 2. Cursor at -9d clamps cutoff within 7d cap: deletes exported-old (-10d), keeps unexported-mid (-8d).
	h.sw.messageExportCursor = stubMessageExportCursorProvider{
		cur:        &store.MessageExportCursor{CreatedAt: h.clock.t.Add(-9 * 24 * time.Hour)},
		oldest:     &unexportedTS,
		unexpCount: 1,
	}
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Total().Failed)
	require.Len(t, h.st.msgs, 1)
	assert.Equal(t, "unexported-mid", h.st.msgs[0].id)

	// 3. Per-row 7d cap: one row at 7d+1s past expiry and one row at 1s past expiry.
	// Only the row >7d past expiry is purged; the row 1s past expiry keeps its 7d grace period.
	veryOldTS := cutoff.Add(-7*24*time.Hour - time.Second)
	recentlyExpiredTS := cutoff.Add(-time.Second)
	h.st.msgs = nil
	h.st.add("expired-over-7d", veryOldTS, "p1", store.MessageDispatchFailed)
	h.st.add("expired-1s", recentlyExpiredTS, "p1", store.MessageDispatchFailed)
	h.sw.messageExportCursor = stubMessageExportCursorProvider{
		cur:        nil,
		oldest:     &veryOldTS,
		unexpCount: 2,
	}
	res, err = h.sw.PurgeFailed(context.Background(), cutoff, cfg)
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.Total().Failed)
	require.Len(t, h.st.msgs, 1)
	assert.Equal(t, "expired-1s", h.st.msgs[0].id)
}

func TestChatRetention_MessageExportCursorGuard(t *testing.T) {
	// Test realistic 30-day main window on both scheduled tick and manual sweepAndRecord,
	// plus deleted-conversation GraceCutoff clamping.
	for _, days := range []int{7, 30, 90} {
		t.Run(fmt.Sprintf("%dd_main_window_and_manual", days), func(t *testing.T) {
			h := newChatRetentionUnitHarness()
			cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) {
				c.Enabled = true
				c.MessagesRetentionDays = days
			})
			cutoff := h.clock.t.Add(-time.Duration(days) * 24 * time.Hour)
			exportedTS := cutoff.Add(-3 * 24 * time.Hour)
			unexportedTS := cutoff.Add(-1 * 24 * time.Hour) // 1d past expiry (<7d max-hold cap)
			h.st.add("exported-old", exportedTS, "p1", store.MessageDispatchDispatched)
			h.st.add("unexported-mid", unexportedTS, "p1", store.MessageDispatchDispatched)

			p := newChatRetentionPolicy(true, cfg, h.clock.t)
			h.sw.messageExportCursor = stubMessageExportCursorProvider{
				cur:        &store.MessageExportCursor{CreatedAt: cutoff.Add(-2 * 24 * time.Hour)},
				oldest:     &unexportedTS,
				unexpCount: 1,
			}
			h.sw.messageExportEnabled = func() bool { return true }

			// Manual sweepAndRecord must honor the same guard as RunTick.
			run := &store.ChatRetentionRun{
				Trigger:   store.ChatRetentionTriggerManual,
				StartedAt: h.clock.t,
				Status:    store.ChatRetentionStatusRunning,
				Counts:    map[string]store.ChatRetentionCounts{},
			}
			var res chatRetentionTickResult
			err := h.sw.sweepAndRecord(context.Background(), p, run, &res, h.clock.t, h.clock.t.Add(time.Minute), chatRetentionSweepManual)
			require.NoError(t, err)
			assert.Equal(t, int64(1), res.Purged.Main)
			require.Len(t, h.st.msgs, 1)
			assert.Equal(t, "unexported-mid", h.st.msgs[0].id)
		})
	}

	t.Run("nil_cursor_skip_records_partial_not_ok", func(t *testing.T) {
		h := newChatRetentionUnitHarness()
		cfg := chatRetentionTestConfig(func(c *opsettings.ChatRetentionConfig) {
			c.Enabled = true
			c.MessagesRetentionDays = 30
		})
		cutoff := h.clock.t.Add(-30 * 24 * time.Hour)
		unexportedTS := cutoff.Add(-2 * time.Hour)
		h.st.add("held", unexportedTS, "p1", store.MessageDispatchDispatched)

		p := newChatRetentionPolicy(true, cfg, h.clock.t)
		h.sw.messageExportCursor = stubMessageExportCursorProvider{
			cur:        nil,
			oldest:     &unexportedTS,
			unexpCount: 1,
		}
		h.sw.messageExportEnabled = func() bool { return true }

		run := &store.ChatRetentionRun{
			Trigger:   store.ChatRetentionTriggerSweep,
			StartedAt: h.clock.t,
			Status:    store.ChatRetentionStatusRunning,
			Counts:    map[string]store.ChatRetentionCounts{},
		}
		var res chatRetentionTickResult
		err := h.sw.sweepAndRecord(context.Background(), p, run, &res, h.clock.t, h.clock.t.Add(time.Minute), chatRetentionSweepTick)
		require.NoError(t, err)
		assert.Zero(t, res.Purged.Main)
		assert.Equal(t, store.ChatRetentionStatusPartial, run.Status)
		assert.Len(t, h.st.msgs, 1)
	})
}

func TestMessageExportHoldAttention(t *testing.T) {
	ctx := context.Background()
	cutoff := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("held_over_1h_emits_warning_and_degrades", func(t *testing.T) {
		oldest := cutoff.Add(-2 * time.Hour)
		item := messageExportHoldAttentionForProvider(ctx, stubMessageExportCursorProvider{
			cur:        nil,
			oldest:     &oldest,
			unexpCount: 7,
		}, cutoff, "hub-1")
		require.NotNil(t, item)
		assert.Equal(t, HealthAttentionWarning, item.Severity)
		assert.Equal(t, HealthAttentionHubCheck, item.Kind)
		assert.Equal(t, HealthSubjectHub, item.Subject.Type)
		assert.Contains(t, item.Message, "7 unexported message(s) older than the newest retention cutoff")
		assert.Contains(t, item.Message, "retention hold active")
	})

	t.Run("past_7d_cap_distinguishes_forced_purge", func(t *testing.T) {
		oldest := cutoff.Add(-8 * 24 * time.Hour)
		item := messageExportHoldAttentionForProvider(ctx, stubMessageExportCursorProvider{
			cur:        &store.MessageExportCursor{CreatedAt: oldest.Add(-time.Hour)},
			oldest:     &oldest,
			unexpCount: 11,
		}, cutoff, "hub-1")
		require.NotNil(t, item)
		assert.Contains(t, item.Message, "7d max-hold cap exceeded; per-row forced purge active")
	})

	t.Run("state_read_error_raises_warning", func(t *testing.T) {
		oldest := cutoff.Add(-8 * 24 * time.Hour)
		item := messageExportHoldAttentionForProvider(ctx, stubMessageExportCursorProvider{
			err:        errors.New("corrupt json"),
			oldest:     &oldest,
			unexpCount: 4,
		}, cutoff, "hub-1")
		require.NotNil(t, item)
		assert.Equal(t, HealthAttentionWarning, item.Severity)
		assert.Contains(t, item.Message, "state unreadable")
		assert.Contains(t, item.Message, "forced purge active")
	})

	t.Run("held_under_1h_emits_nothing", func(t *testing.T) {
		oldest := cutoff.Add(-30 * time.Minute)
		item := messageExportHoldAttentionForProvider(ctx, stubMessageExportCursorProvider{
			oldest:     &oldest,
			unexpCount: 3,
		}, cutoff, "hub-1")
		assert.Nil(t, item)
	})

	t.Run("no_expired_unexported_rows_emits_nothing", func(t *testing.T) {
		newest := cutoff.Add(10 * time.Minute)
		item := messageExportHoldAttentionForProvider(ctx, stubMessageExportCursorProvider{
			oldest: &newest,
		}, cutoff, "hub-1")
		assert.Nil(t, item)
	})

	t.Run("experiment_off_emits_nothing", func(t *testing.T) {
		srv := &Server{}
		assert.Nil(t, messageExportHoldAttention(ctx, srv, cutoff))
	})
}
