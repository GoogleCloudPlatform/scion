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

package analyticsexport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubMessageCursorProvider struct {
	cur          *store.MessageExportCursor
	curErr       error
	oldest       *time.Time
	oldestErr    error
	unexpCount   int64
	unexpCountEr error
}

func (s stubMessageCursorProvider) MessageExportCursor(context.Context) (*store.MessageExportCursor, error) {
	return s.cur, s.curErr
}

func (s stubMessageCursorProvider) OldestUnexportedMessageCreatedAt(context.Context) (*time.Time, error) {
	return s.oldest, s.oldestErr
}

func (s stubMessageCursorProvider) CountUnexportedMessagesBefore(context.Context, time.Time) (int64, error) {
	return s.unexpCount, s.unexpCountEr
}

func TestResolveMessageRetentionCutoff_RealisticRetentionWindows(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

	for _, days := range []int{7, 30, 90} {
		t.Run(fmt.Sprintf("%dd_window", days), func(t *testing.T) {
			cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)

			t.Run("stalled_1m_past_expiry_holds_and_clamps", func(t *testing.T) {
				var buf syncLogBuf
				logger := slog.New(slog.NewJSONHandler(&buf, nil))
				curTS := cutoff.Add(-2 * time.Minute)
				oldest := cutoff.Add(-1 * time.Minute)
				dec := ResolveMessageRetentionCutoff(
					ctx,
					stubMessageCursorProvider{
						cur:        &store.MessageExportCursor{CreatedAt: curTS},
						oldest:     &oldest,
						unexpCount: 17,
					},
					func() bool { return true },
					cutoff, false, DefaultMessageExportMaxHold, "chat-retention", logger,
				)
				if dec.Skip || !dec.Held || dec.ForcedPurge || !dec.EffectiveCutoff.Equal(curTS) {
					t.Fatalf("got %+v, want Held=true, Skip=false, ForcedPurge=false, EffectiveCutoff=%v", dec, curTS)
				}
				if dec.HeldRowsApprox != 17 {
					t.Errorf("HeldRowsApprox = %d, want 17", dec.HeldRowsApprox)
				}
				if !strings.Contains(buf.String(), `"held_rows_approx":17`) || !strings.Contains(buf.String(), `"hold_age_sec":60`) {
					t.Errorf("WARN log missing held_rows_approx/hold_age_sec: %s", buf.String())
				}
			})

			t.Run("stalled_more_than_7d_past_expiry_applies_per_row_cap", func(t *testing.T) {
				var buf syncLogBuf
				logger := slog.New(slog.NewJSONHandler(&buf, nil))
				curTS := cutoff.Add(-9 * 24 * time.Hour)
				oldest := cutoff.Add(-8 * 24 * time.Hour)
				dec := ResolveMessageRetentionCutoff(
					ctx,
					stubMessageCursorProvider{
						cur:        &store.MessageExportCursor{CreatedAt: curTS},
						oldest:     &oldest,
						unexpCount: 42,
					},
					func() bool { return true },
					cutoff, false, DefaultMessageExportMaxHold, "chat-retention", logger,
				)
				wantCap := cutoff.Add(-DefaultMessageExportMaxHold)
				if dec.Skip || dec.Held || !dec.ForcedPurge || !dec.EffectiveCutoff.Equal(wantCap) {
					t.Fatalf("got %+v, want ForcedPurge=true, EffectiveCutoff=%v", dec, wantCap)
				}
				if !strings.Contains(buf.String(), `"forced_purge_unexported":true`) || !strings.Contains(buf.String(), `"held_rows_approx":42`) {
					t.Errorf("expected forced_purge_unexported WARN log, got: %s", buf.String())
				}
			})

			t.Run("idle_fully_exported_hub_neither_holds_nor_warns", func(t *testing.T) {
				var buf syncLogBuf
				logger := slog.New(slog.NewJSONHandler(&buf, nil))
				curTS := cutoff.Add(-15 * 24 * time.Hour)
				dec := ResolveMessageRetentionCutoff(
					ctx,
					stubMessageCursorProvider{
						cur:    &store.MessageExportCursor{CreatedAt: curTS},
						oldest: nil,
					},
					func() bool { return true },
					cutoff, false, DefaultMessageExportMaxHold, "chat-retention", logger,
				)
				if dec.Skip || dec.Held || dec.ForcedPurge || !dec.EffectiveCutoff.Equal(cutoff) {
					t.Fatalf("got %+v, want clean pass-through", dec)
				}
				if buf.String() != "" {
					t.Errorf("idle fully-exported hub emitted unexpected WARN log: %s", buf.String())
				}
			})
		})
	}
}

func TestResolveMessageRetentionCutoff_PerRowCapAndDryRunSilent(t *testing.T) {
	ctx := context.Background()
	cutoff := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

	// One row 7d+1s past expiry and one row 1s past expiry:
	// EffectiveCutoff = max(cursor, cutoff - 7d) = cutoff - 7d, so only the first is purged.
	rowOld := cutoff.Add(-DefaultMessageExportMaxHold - time.Second)
	rowRecent := cutoff.Add(-time.Second)
	curTS := cutoff.Add(-10 * 24 * time.Hour)

	dec := ResolveMessageRetentionCutoff(
		ctx,
		stubMessageCursorProvider{
			cur:        &store.MessageExportCursor{CreatedAt: curTS},
			oldest:     &rowOld,
			unexpCount: 2,
		},
		func() bool { return true },
		cutoff, false, DefaultMessageExportMaxHold, "chat-retention", nil,
	)
	if !dec.ForcedPurge || !rowOld.Before(dec.EffectiveCutoff) || rowRecent.Before(dec.EffectiveCutoff) {
		t.Fatalf("per-row cap failed: EffectiveCutoff=%v rowOld=%v rowRecent=%v", dec.EffectiveCutoff, rowOld, rowRecent)
	}

	// Preview (dryRun=true) must never emit forced-purge WARN logs.
	var buf syncLogBuf
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	_ = ResolveMessageRetentionCutoff(
		ctx,
		stubMessageCursorProvider{
			cur:        &store.MessageExportCursor{CreatedAt: curTS},
			oldest:     &rowOld,
			unexpCount: 2,
		},
		func() bool { return true },
		cutoff, true, DefaultMessageExportMaxHold, "chat-retention-preview", logger,
	)
	if buf.String() != "" {
		t.Errorf("dryRun=true emitted unexpected WARN log: %s", buf.String())
	}
}

func TestResolveMessageRetentionCutoff_UninitializedCursorAndErrorBoundedBy7dCap(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	wantCap := cutoff.Add(-DefaultMessageExportMaxHold)

	t.Run("nil_cursor_within_7d_past_expiry_holds", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		oldest := cutoff.Add(-2 * 24 * time.Hour)
		dec := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: nil, oldest: &oldest, unexpCount: 5},
			func() bool { return true },
			cutoff, false, DefaultMessageExportMaxHold, "failed-message-retention", logger,
		)
		if !dec.Skip || !dec.Held || dec.ForcedPurge {
			t.Fatalf("got %+v, want Skip=true, Held=true, ForcedPurge=false", dec)
		}
		if !strings.Contains(buf.String(), `"held_rows_approx":5`) {
			t.Errorf("expected WARN with held_rows_approx, got: %s", buf.String())
		}
	})

	t.Run("nil_cursor_over_7d_past_expiry_applies_per_row_cap", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		oldest := cutoff.Add(-8 * 24 * time.Hour)
		dec := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: nil, oldest: &oldest, unexpCount: 99},
			func() bool { return true },
			cutoff, false, DefaultMessageExportMaxHold, "chat-retention", logger,
		)
		if dec.Skip || dec.Held || !dec.ForcedPurge || !dec.EffectiveCutoff.Equal(wantCap) {
			t.Fatalf("got %+v, want ForcedPurge=true, EffectiveCutoff=%v", dec, wantCap)
		}
		if !strings.Contains(buf.String(), `"forced_purge_unexported":true`) {
			t.Errorf("expected forced_purge_unexported WARN, got: %s", buf.String())
		}
	})

	t.Run("cursor_error_over_7d_past_expiry_applies_per_row_cap", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		oldest := cutoff.Add(-8 * 24 * time.Hour)
		dec := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{curErr: errors.New("db error"), oldest: &oldest, unexpCount: 12},
			func() bool { return true },
			cutoff, false, DefaultMessageExportMaxHold, "chat-retention", logger,
		)
		if dec.Skip || dec.Held || !dec.ForcedPurge || !dec.EffectiveCutoff.Equal(wantCap) {
			t.Fatalf("got %+v, want ForcedPurge=true, EffectiveCutoff=%v", dec, wantCap)
		}
	})

	t.Run("disabled_passes_through", func(t *testing.T) {
		dec := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{curErr: errors.New("boom")},
			func() bool { return false },
			cutoff, false, DefaultMessageExportMaxHold, "chat-retention", nil,
		)
		if dec.Skip || dec.Held || dec.ForcedPurge || !dec.EffectiveCutoff.Equal(cutoff) {
			t.Fatalf("got %+v, want clean pass-through", dec)
		}
	})
}
