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
// for message_events so message retention sweeps do not purge unexported rows.
type MessageExportCursorProvider interface {
	MessageExportCursor(ctx context.Context) (*store.MessageExportCursor, error)
}

// ResolveMessageRetentionCutoff applies the MessageExportCursor guard to a
// message retention sweep's requestedCutoff when analytics export is enabled.
//
// Semantics:
//   - When provider is nil or enabledFn returns false, returns
//     (requestedCutoff, false, false) so retention proceeds by age only.
//   - When enabled and cursor lookup fails or returns nil (uninitialized),
//     fails closed with skip=true and logs a structured WARN.
//   - When enabled and cursor.CreatedAt < requestedCutoff:
//   - If holdAge <= maxHold (default 7d), clamps effectiveCutoff to
//     cursor.CreatedAt (held=true) and logs a structured WARN.
//   - If holdAge > maxHold, DB hygiene takes precedence: returns
//     requestedCutoff with forced_purge_unexported=true in a WARN log.
//   - When cursor.CreatedAt >= requestedCutoff, returns (requestedCutoff, false, false).
func ResolveMessageRetentionCutoff(
	ctx context.Context,
	provider MessageExportCursorProvider,
	enabledFn func() bool,
	requestedCutoff time.Time,
	now time.Time,
	maxHold time.Duration,
	sweeperName string,
	logger *slog.Logger,
) (effectiveCutoff time.Time, held bool, skip bool) {
	if provider == nil || (enabledFn != nil && !enabledFn()) {
		return requestedCutoff, false, false
	}
	if maxHold <= 0 {
		maxHold = DefaultMessageExportMaxHold
	}
	if logger == nil {
		logger = slog.Default()
	}

	cur, err := provider.MessageExportCursor(ctx)
	if err != nil {
		logger.Warn("analytics export: message retention held back (cursor error)",
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"error", err,
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		)
		return time.Time{}, true, true
	}
	if cur == nil {
		logger.Warn("analytics export: message retention held back (cursor unavailable)",
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		)
		return time.Time{}, true, true
	}

	cursorTS := cur.CreatedAt.UTC()
	reqTS := requestedCutoff.UTC()
	if !cursorTS.Before(reqTS) {
		return requestedCutoff, false, false
	}

	holdAge := now.UTC().Sub(cursorTS)
	if holdAge < 0 {
		holdAge = 0
	}
	if holdAge > maxHold {
		logger.Warn("analytics export: message retention max-hold cap exceeded; proceeding with forced purge",
			"stream", StreamMessageEvents,
			"sweeper", sweeperName,
			"forced_purge_unexported", true,
			"hold_age_sec", int64(holdAge.Seconds()),
			"cursor_ts", cursorTS.Format(time.RFC3339Nano),
			"requested_cutoff", reqTS.Format(time.RFC3339Nano),
			"max_hold_cap_sec", int64(maxHold.Seconds()),
		)
		return requestedCutoff, false, false
	}

	logger.Warn("analytics export: message retention clamped to message_events export cursor",
		"stream", StreamMessageEvents,
		"sweeper", sweeperName,
		"hold_age_sec", int64(holdAge.Seconds()),
		"cursor_ts", cursorTS.Format(time.RFC3339Nano),
		"requested_cutoff", reqTS.Format(time.RFC3339Nano),
		"max_hold_cap_sec", int64(maxHold.Seconds()),
	)
	return cursorTS, true, false
}
