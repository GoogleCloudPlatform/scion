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

package telemetry

import (
	"context"
	"errors"
	"time"
)

// ErrOutboxHardLinkRefused is returned by DrainOutboxOnce when running as root
// (euid == 0) and an outbox file has st_nlink > 1 (hard-linked aliasing).
var ErrOutboxHardLinkRefused = errors.New("analytics outbox: hard-linked file refused when running as root")

// ErrOutboxTooLarge is returned by DrainOutboxOnce when an outbox directory
// has too many entries or outbox files exceed the broker's per-file or
// per-drain byte scan cap.
var ErrOutboxTooLarge = errors.New("analytics outbox: exceeds broker scan/size limit")

const hubAnalyticsOutboxName = "analytics-outbox-hub"

type outboxAccountingDeadlineKey struct{}

// WithOutboxAccountingDeadline attaches a hard upper bound for post-drain /
// post-deadline pending accounting in DrainOutboxOnce (for example, a
// pre_delete notAfter fence deadline). When set, accounting uses
// min(now+2s, deadline) and never extends past deadline.
func WithOutboxAccountingDeadline(ctx context.Context, deadline time.Time) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, outboxAccountingDeadlineKey{}, deadline)
}

// DrainStats summarizes a one-shot broker harvest drain of the Hub usage outbox.
type DrainStats struct {
	// NoOutbox is true when <home>/.scion/analytics-outbox-hub does not exist.
	// DrainOutboxOnce creates no files or directories in that case.
	NoOutbox bool
	// HubMismatch is true when the outbox is pinned to a different hub_id than
	// verifiedHubID or has recorded a relocation marker. Nothing is drained.
	HubMismatch bool
	// EventsDrained is the number of usage events delivered to the Hub in this call.
	EventsDrained int
	// EventsDropped is the number of usage events skipped/dropped without
	// delivery because they exceeded analyticsMaxLineBytes, failed JSON or
	// hub_id validation, or were permanently rejected by the Hub ingest API.
	EventsDropped int
	// EventsPending is the number of usage event lines still undelivered in
	// staging, finalizing, or ready files after this call.
	EventsPending int
	// PendingBytes is the undelivered byte count remaining after this call.
	PendingBytes int64
	// OldestPending is the modification time of the oldest pending file, or
	// zero when nothing is pending.
	OldestPending time.Time
}

// DrainOutboxOnce performs a one-shot, broker-safe, symlink-safe drain of the
// Hub analytics outbox under homeDir (<home>/.scion/analytics-outbox-hub).
//
// # Hostile-Home Contract (Broker Harvest)
//
// Because the Runtime Broker invokes DrainOutboxOnce on the host against an
// agent-controlled home directory (bind-mounted or NFS), every directory and
// file inside homeDir is treated as untrusted input:
//
//  1. On Unix, homeDir -> .scion -> analytics-outbox-hub are opened strictly
//     with openat(2) + O_DIRECTORY|O_NOFOLLOW; symlinks or non-directories are
//     refused with privatefs.ErrReparsePoint, and directories not owned by the
//     home owner (when root) or the broker's euid (when non-root) are refused
//     with privatefs.ErrNotPrivate.
//  2. Every file open, read, atomic cursor update, and unlink operates
//     strictly relative to the pinned outbox directory fd with O_NOFOLLOW and
//     O_NONBLOCK. Non-regular files (FIFOs, sockets, devices, directories) are
//     refused, and when running as root (euid == 0) files with st_nlink > 1
//     are refused with ErrOutboxHardLinkRefused.
//  3. DrainOutboxOnce never creates files or directories when .scion or
//     analytics-outbox-hub is absent, never follows or appends to
//     dead_letter.jsonl / dead_letters (and fails closed if either is a
//     symlink or hard link as root), and preserves owner ownership via fchown
//     on any created lock/cursor temp file when running as root.
//  4. All line reads are bounded at analyticsMaxLineBytes (64 KiB) via a fixed
//     ReadSlice buffer; over-long lines are discarded and counted in
//     EventsDropped without unbounded allocation. Per-file and per-drain total
//     byte scans are capped (64 MiB each), directory listing is capped at 4096
//     entries, and ctx cancellation/deadline is checked on every 32 KiB chunk.
//  5. It never stamps a hub_id other than the outbox's pinned hub_id; on a
//     pinned-hub mismatch or relocation marker it returns HubMismatch=true and
//     drains nothing.
//  6. In-place drain design (deviation from finalize-then-drain): to avoid
//     writing new attacker-derived ready-N.jsonl files on the broker host,
//     staging.jsonl and finalizing-*.jsonl are streamed directly in place with
//     in-memory hub_id stamping, skipping intent-file recovery (any leftover
//     intent resolves on the next in-container append). Each file is unlinked
//     via unlinkat only after all its batches succeed; on a transient mid-file
//     failure the file remains intact and earlier batches may be re-sent on
//     retry (deduped by the Hub on event_id).
//  7. On non-Unix platforms it fails closed with errors.ErrUnsupported.
func DrainOutboxOnce(
	ctx context.Context,
	homeDir string,
	owner *OutboxOwner,
	post UsageIngestPostFunc,
	verifiedHubID string,
) (DrainStats, error) {
	return drainOutboxOncePlatform(ctx, homeDir, owner, post, verifiedHubID)
}
