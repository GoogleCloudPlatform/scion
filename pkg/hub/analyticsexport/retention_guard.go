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
	"context"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MessageExportCursorProvider returns the durable analytics export watermark
// and unexported-row bounds for message_events so message retention sweeps
// hold back unexported rows up to DefaultMessageExportMaxHold (7d past expiry).
type MessageExportCursorProvider interface {
	MessageExportCursor(ctx context.Context) (*store.MessageExportCursor, error)
	OldestUnexportedMessageCreatedAt(ctx context.Context) (*time.Time, error)
	CountUnexportedMessagesBefore(ctx context.Context, createdBefore time.Time) (int64, error)
}

// MessageRetentionGuardDecision describes the retention cutoff and hold state
// resolved by ResolveMessageRetentionCutoff.
type MessageRetentionGuardDecision struct {
	EffectiveCutoff time.Time
	Held            bool
	Skip            bool
	ForcedPurge     bool
	HoldAge         time.Duration
	HeldRowsApprox  int64
	CursorTS        *time.Time
}

// ResolveMessageRetentionCutoff applies the MessageExportCursor guard to a
// message retention sweep's requestedCutoff when analytics export is enabled.
//
// Hold age is measured as how long expired unexported data has been held past
// expiry (requestedCutoff - oldestUnexportedCreatedAt), NOT now - cursorTS, so
// valid retention windows of 7d, 30d, 90d, etc. all receive the full 7-day
// max-hold grace period and idle fully-exported hubs emit zero warnings.
//
// Semantics:
//   - When provider is nil or enabledFn returns false, returns
//     EffectiveCutoff = requestedCutoff with Held=false, Skip=false.
//   - When there are no unexported rows older than requestedCutoff (idle or
//     caught-up hub), returns EffectiveCutoff = requestedCutoff with Held=false,
//     Skip=false, and emits no WARN log.
//   - When expired unexported rows exist and holdAge <= maxHold (default 7d):
//     clamps EffectiveCutoff to cursor.CreatedAt (or sets Skip=true if cursor
//     is nil/unavailable) and emits a structured WARN with hold_age_sec and
//     held_rows_approx.
//   - When expired unexported rows exist and holdAge > maxHold (including when
//     cursor is nil because storage/exporter is misconfigured): DB hygiene
//     takes precedence, returning EffectiveCutoff = requestedCutoff with
//     ForcedPurge=true and logging a structured WARN.
func ResolveMessageRetentionCutoff(
	ctx context.Context,
	provider MessageExportCursorProvider,
	enabledFn func() bool,
	requestedCutoff time.Time,
	_ time.Time,
	maxHold time.Duration,
	sweeperName string,
	logger *slog.Logger,
) MessageRetentionGuardDecision {
	if provider == nil || (enabledFn != nil && !enabledFn()) {
		return MessageRetentionGuardDecision{EffectiveCutoff: requestedCutoff}
	}
	if maxHold <= 0 {
		maxHold = DefaultMessageExportMaxHold
	}
	if logger == nil {
		logger = slog.Default()
	}

	reqTS := requestedCutoff.UTC()
	cur, curErr := provider.MessageExportCursor(ctx)

	var cursorTSPtr *time.Time
	if curErr == nil && cur != nil {
		ts := cur.CreatedAt.UTC()
		cursorTSPtr = &ts
		// Fast path: cursor is already at or ahead of requestedCutoff.
		if !ts.Before(reqTS) {
			return MessageRetentionGuardDecision{
				EffectiveCutoff: requestedCutoff,
				CursorTS:        cursorTSPtr,
			}
		}
	}

	oldest, oldestErr := provider.OldestUnexportedMessageCreatedAt(ctx)
	if oldestErr != nil {
		logger.Warn("analytics export: message retention held back (failed to inspect unexported messages)",
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"error", oldestErr,
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		)
		return MessageRetentionGuardDecision{
			Held:     true,
			Skip:     true,
			CursorTS: cursorTSPtr,
		}
	}

	// No unexported messages older than requestedCutoff: idle or caught-up hub.
	if oldest == nil || !oldest.UTC().Before(reqTS) {
		return MessageRetentionGuardDecision{
			EffectiveCutoff: requestedCutoff,
			CursorTS:        cursorTSPtr,
		}
	}

	holdAge := reqTS.Sub(oldest.UTC())
	if holdAge < 0 {
		holdAge = 0
	}
	heldRows, _ := provider.CountUnexportedMessagesBefore(ctx, reqTS)

	cursorTSAttr := ""
	if cursorTSPtr != nil {
		cursorTSAttr = cursorTSPtr.UTC().Format(time.RFC3339Nano)
	}

	if holdAge > maxHold {
		attrs := []any{
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"forced_purge_unexported", true,
			"hold_age_sec", int64(holdAge.Seconds()),
			"held_rows_approx", heldRows,
			"cursor_ts", cursorTSAttr,
			"requested_cutoff", reqTS.Format(time.RFC3339Nano),
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		}
		if curErr != nil {
			attrs = append(attrs, "error", curErr)
		}
		logger.Warn("analytics export: message retention max-hold cap exceeded; proceeding with forced purge", attrs...)
		return MessageRetentionGuardDecision{
			EffectiveCutoff: requestedCutoff,
			ForcedPurge:     true,
			HoldAge:         holdAge,
			HeldRowsApprox:  heldRows,
			CursorTS:        cursorTSPtr,
		}
	}

	// Within the 7d max-hold cap: if cursor is missing or errored, fail closed (skip);
	// otherwise clamp effectiveCutoff to cursor.CreatedAt.
	if curErr != nil || cursorTSPtr == nil {
		attrs := []any{
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"hold_age_sec", int64(holdAge.Seconds()),
			"held_rows_approx", heldRows,
			"cursor_ts", cursorTSAttr,
			"requested_cutoff", reqTS.Format(time.RFC3339Nano),
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		}
		if curErr != nil {
			attrs = append(attrs, "error", curErr)
		}
		logger.Warn("analytics export: message retention held back (cursor unavailable)", attrs...)
		return MessageRetentionGuardDecision{
			Held:           true,
			Skip:           true,
			HoldAge:        holdAge,
			HeldRowsApprox: heldRows,
		}
	}

	logger.Warn("analytics export: message retention clamped to message_events export cursor",
		"stream", StreamMessageEvents,
		"sweeper", sweeperName,
		"hold_age_sec", int64(holdAge.Seconds()),
		"held_rows_approx", heldRows,
		"cursor_ts", cursorTSAttr,
		"requested_cutoff", reqTS.Format(time.RFC3339Nano),
		"max_hold_cap_sec", int64(maxHold.Seconds()),
	)
	return MessageRetentionGuardDecision{
		EffectiveCutoff: *cursorTSPtr,
		Held:            true,
		HoldAge:         holdAge,
		HeldRowsApprox:  heldRows,
		CursorTS:        cursorTSPtr,
	}
}

// LogForcedMessageRetentionPurge emits a structured WARN quantifying the actual
// purged_rows after a forced purge (when holdAge exceeded DefaultMessageExportMaxHold).
func LogForcedMessageRetentionPurge(logger *slog.Logger, sweeperName string, purgedRows int64, dec MessageRetentionGuardDecision) {
	if !dec.ForcedPurge || purgedRows <= 0 {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	cursorTSAttr := ""
	if dec.CursorTS != nil {
		cursorTSAttr = dec.CursorTS.UTC().Format(time.RFC3339Nano)
	}
	logger.Warn("analytics export: completed forced message retention purge past max-hold cap",
		"stream", StreamMessageEvents,
		"sweeper", sweeperName,
		"forced_purge_unexported", true,
		"purged_rows", purgedRows,
		"hold_age_sec", int64(dec.HoldAge.Seconds()),
		"cursor_ts", cursorTSAttr,
	)
}
