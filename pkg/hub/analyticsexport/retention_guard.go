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
// Hold age is measured as how long the oldest unexported row has been past
// requestedCutoff (requestedCutoff - oldestUnexportedCreatedAt), so every row
// across 7d, 30d, 90d, etc. retention windows receives up to maxHold (default
// 7d) of export protection and idle fully-exported hubs emit zero warnings.
//
// Semantics:
//   - When provider is nil or enabledFn returns false, returns
//     EffectiveCutoff = requestedCutoff with Held=false, Skip=false.
//   - When there are no unexported rows older than requestedCutoff (idle or
//     caught-up hub), returns EffectiveCutoff = requestedCutoff with Held=false,
//     Skip=false, and emits no WARN log.
//   - When unexported rows older than requestedCutoff exist and holdAge <= maxHold:
//     clamps EffectiveCutoff to cursor.CreatedAt (or sets Skip=true if cursor
//     is nil/unavailable) and emits a structured WARN (unless dryRun is true).
//   - When unexported rows older than requestedCutoff exist and holdAge > maxHold
//     (including when cursor is nil or state-read errored): per-row 7d cap
//     applies, setting EffectiveCutoff = max(cursor, requestedCutoff - maxHold)
//     so rows past maxHold are purged while more recently expired rows still
//     receive their full maxHold grace period. Emits a structured WARN unless
//     dryRun is true.
func ResolveMessageRetentionCutoff(
	ctx context.Context,
	provider MessageExportCursorProvider,
	enabledFn func() bool,
	requestedCutoff time.Time,
	dryRun bool,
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
		if !dryRun {
			logger.Warn("analytics export: message retention held back (failed to inspect unexported messages)",
				"stream", StreamMessageEvents,
				"sweeper", sweeperName,
				"error", oldestErr,
				"max_hold_cap_sec", int64(maxHold.Seconds()),
			)
		}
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
		// Per-row 7d cap: purge rows older than max(cursor, requestedCutoff - maxHold)
		// while preserving the full maxHold grace period for more recently expired rows.
		capCutoff := reqTS.Add(-maxHold)
		eff := capCutoff
		if cursorTSPtr != nil && cursorTSPtr.After(capCutoff) {
			eff = *cursorTSPtr
		}
		if !dryRun {
			attrs := []any{
				"stream", StreamMessageEvents,
				"sweeper", sweeperName,
				"forced_purge_unexported", true,
				"hold_age_sec", int64(holdAge.Seconds()),
				"held_rows_approx", heldRows,
				"cursor_ts", cursorTSAttr,
				"requested_cutoff", reqTS.Format(time.RFC3339Nano),
				"effective_cutoff", eff.UTC().Format(time.RFC3339Nano),
				"max_hold_cap_sec", int64(maxHold.Seconds()),
			}
			if curErr != nil {
				attrs = append(attrs, "error", curErr)
			}
			logger.Warn("analytics export: unexported messages older than retention cutoff exceeded max-hold cap; applying per-row cap cutoff", attrs...)
		}
		return MessageRetentionGuardDecision{
			EffectiveCutoff: eff,
			ForcedPurge:     true,
			HoldAge:         holdAge,
			HeldRowsApprox:  heldRows,
			CursorTS:        cursorTSPtr,
		}
	}

	// Within the 7d max-hold cap: if cursor is missing or errored, fail closed (skip);
	// otherwise clamp effectiveCutoff to cursor.CreatedAt.
	if curErr != nil || cursorTSPtr == nil {
		if !dryRun {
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
			logger.Warn("analytics export: holding retention for unexported messages older than retention cutoff (cursor unavailable)", attrs...)
		}
		return MessageRetentionGuardDecision{
			Held:           true,
			Skip:           true,
			HoldAge:        holdAge,
			HeldRowsApprox: heldRows,
		}
	}

	if !dryRun {
		logger.Warn("analytics export: clamping retention cutoff to message_events export cursor for unexported messages older than retention cutoff",
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"hold_age_sec", int64(holdAge.Seconds()),
			"held_rows_approx", heldRows,
			"cursor_ts", cursorTSAttr,
			"requested_cutoff", reqTS.Format(time.RFC3339Nano),
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		)
	}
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
