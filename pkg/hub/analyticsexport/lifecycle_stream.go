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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// StreamLifecycleEvents is the canonical stream name for Hub lifecycle_events
// analytics exports.
const StreamLifecycleEvents = "lifecycle_events"

// Default lease, retry, and trim parameters for LifecycleEventsStream.
const (
	DefaultLifecycleLeaseDuration    = 2 * time.Minute
	DefaultLifecycleMaxAge           = 72 * time.Hour
	DefaultLifecycleMaxRows          = 100_000
	DefaultLifecycleMaxPermanent     = 1
	DefaultLifecycleRetryBackoffBase = 5 * time.Second
	DefaultLifecycleRetryBackoffMax  = 5 * time.Minute

	defaultLifecycleMaxPoisonLoops = 10
	defaultLifecycleMaxTrimPasses  = 5
)

// LifecycleStreamOption configures a LifecycleEventsStream.
type LifecycleStreamOption func(*LifecycleEventsStream)

// WithLifecycleLeaseOwner sets the lease owner identity used when claiming
// durable_queue_items rows (defaults to a random per-stream UUID).
func WithLifecycleLeaseOwner(owner string) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if owner != "" {
			s.owner = owner
		}
	}
}

// WithLifecycleLeaseDuration sets the lease duration for claimed items.
func WithLifecycleLeaseDuration(d time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if d > 0 {
			s.leaseDuration = d
		}
	}
}

// WithLifecycleMaxAge sets the maximum item age before trim drops unexported items.
func WithLifecycleMaxAge(d time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if d > 0 {
			s.maxAge = d
		}
	}
}

// WithLifecycleMaxRows sets the maximum queue depth before trim drops overflow items.
func WithLifecycleMaxRows(n int) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if n > 0 {
			s.maxRows = n
		}
	}
}

// WithLifecycleMaxPermanent sets the permanent-failure poison threshold.
func WithLifecycleMaxPermanent(n int) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if n > 0 {
			s.maxPermanent = n
		}
	}
}

// WithLifecycleRetryBackoff sets the exponential retry backoff base and cap
// applied when releasing a batch after a transient export failure.
func WithLifecycleRetryBackoff(base, max time.Duration) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if base >= 0 {
			s.retryBackoffBase = base
		}
		if max >= 0 {
			s.retryBackoffMax = max
		}
	}
}

// WithLifecycleMetrics attaches the shared analytics export metrics so
// LifecycleEventsStream records queue depth, poison failures, and trim drops.
func WithLifecycleMetrics(m *Metrics) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		s.metrics = m
	}
}

// WithLifecycleLogger sets the structured logger used by LifecycleEventsStream.
func WithLifecycleLogger(l *slog.Logger) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithLifecycleClock sets the clock used at each batch claim to compute
// leaseUntil and retry backoff (typically store.DBNow), so a slow preceding
// stream during catch-up never leaves the lifecycle batch with an already-
// expired lease. When nil, NextBatch falls back to the tick's now timestamp.
func WithLifecycleClock(fn func(context.Context) (time.Time, error)) LifecycleStreamOption {
	return func(s *LifecycleEventsStream) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// LifecycleEventsStream exports serialized telemetrycontract.LifecycleEvent
// payloads from durable_queue_items (kind analytics.lifecycle_export) verbatim
// as gzipped NDJSON objects with ack-after-write, poison isolation, and
// bounded queue trimming.
type LifecycleEventsStream struct {
	store            store.DurableQueueStore
	kind             string
	owner            string
	leaseDuration    time.Duration
	maxAge           time.Duration
	maxRows          int
	maxPermanent     int
	retryBackoffBase time.Duration
	retryBackoffMax  time.Duration
	clock            func(context.Context) (time.Time, error)
	metrics          *Metrics
	logger           *slog.Logger
}

var (
	_ Stream     = (*LifecycleEventsStream)(nil)
	_ Maintainer = (*LifecycleEventsStream)(nil)
)

// NewLifecycleEventsStream constructs a LifecycleEventsStream backed by st.
func NewLifecycleEventsStream(st store.DurableQueueStore, opts ...LifecycleStreamOption) *LifecycleEventsStream {
	s := &LifecycleEventsStream{
		store:            st,
		kind:             store.DurableQueueKindAnalyticsLifecycleExport,
		owner:            "analytics-lifecycle-export:" + uuid.NewString(),
		leaseDuration:    DefaultLifecycleLeaseDuration,
		maxAge:           DefaultLifecycleMaxAge,
		maxRows:          DefaultLifecycleMaxRows,
		maxPermanent:     DefaultLifecycleMaxPermanent,
		retryBackoffBase: DefaultLifecycleRetryBackoffBase,
		retryBackoffMax:  DefaultLifecycleRetryBackoffMax,
		logger:           slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Name implements Stream.
func (s *LifecycleEventsStream) Name() string {
	return StreamLifecycleEvents
}

// lifecycleEnvelopeCheck validates only envelope-level JSON structure.
// It deliberately does NOT validate transition against any closed enum so
// additive transitions emitted by newer replicas (e.g. activity_changed) pass
// through verbatim without failing export.
type lifecycleEnvelopeCheck struct {
	SchemaVersion int    `json:"schema_version"`
	EventType     string `json:"event_type"`
	EventID       string `json:"event_id"`
}

func validateLifecyclePayload(payload []byte) error {
	if len(payload) == 0 {
		return errors.New("empty payload")
	}
	if bytes.IndexByte(payload, '\n') >= 0 || bytes.IndexByte(payload, '\r') >= 0 {
		return errors.New("payload contains embedded newline")
	}
	if !json.Valid(payload) {
		return errors.New("payload is not valid JSON")
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("payload is not a JSON object")
	}
	var env lifecycleEnvelopeCheck
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return fmt.Errorf("payload envelope invalid: %w", err)
	}
	if env.SchemaVersion < 1 || env.EventType == "" || env.EventID == "" {
		return errors.New("payload missing required envelope fields (schema_version, event_type, event_id)")
	}
	return nil
}

// NextBatch implements Stream. It leases up to cfg.BatchSize items of kind
// analytics.lifecycle_export, isolates malformed payloads as permanent failures
// so they never block valid rows, and returns valid payloads verbatim.
func (s *LifecycleEventsStream) NextBatch(ctx context.Context, now time.Time, cfg Config) (Batch, error) {
	if s.store == nil {
		return Batch{}, errors.New("lifecycle_events stream: durable queue store is nil")
	}
	claimNow := now.UTC()
	if s.clock != nil {
		if t, err := s.clock(ctx); err == nil {
			claimNow = t.UTC()
		}
	}
	leaseUntil := claimNow.Add(s.leaseDuration)

	var validRows []store.DurableQueueRow
	for loop := 0; loop < defaultLifecycleMaxPoisonLoops; loop++ {
		if ctx.Err() != nil {
			return Batch{}, ctx.Err()
		}
		claimed, err := s.store.ClaimDurableItems(ctx, s.kind, s.owner, claimNow, leaseUntil, cfg.BatchSize, s.maxPermanent)
		if err != nil {
			return Batch{}, fmt.Errorf("claim lifecycle export queue items: %w", err)
		}
		if len(claimed) == 0 {
			return Batch{}, nil
		}

		for _, row := range claimed {
			if err := validateLifecyclePayload(row.Payload); err != nil {
				s.failPoisonItem(ctx, row, claimNow, err)
				continue
			}
			validRows = append(validRows, row)
		}
		if len(validRows) > 0 || len(claimed) < cfg.BatchSize {
			break
		}
	}

	if len(validRows) == 0 {
		return Batch{}, nil
	}

	rows := make([][]byte, len(validRows))
	seqs := make([]int64, len(validRows))
	maxAttempts := 0
	for i, r := range validRows {
		// Pass the stored serialized payload bytes verbatim (no re-serialization).
		rows[i] = r.Payload
		seqs[i] = r.Seq
		if r.Attempts > maxAttempts {
			maxAttempts = r.Attempts
		}
	}

	return Batch{
		Rows: rows,
		Ack: func(ackCtx context.Context, _ WriteResult) error {
			return s.completeItems(ackCtx, seqs)
		},
		Release: func(relCtx context.Context, cause error) {
			s.releaseItems(relCtx, seqs, claimNow, maxAttempts, cause)
		},
	}, nil
}

func (s *LifecycleEventsStream) failPoisonItem(ctx context.Context, row store.DurableQueueRow, now time.Time, valErr error) {
	_, err := s.store.FailDurableItem(ctx, row.Seq, s.owner, store.DurableQueueFailure{
		CountAttempt:  true,
		Permanent:     true,
		NextAttemptAt: now.UTC(),
		LastError:     "malformed lifecycle_events payload: " + valErr.Error(),
	})
	if err != nil {
		s.logger.Warn("analytics export: failed to dead-letter malformed lifecycle item",
			"stream", StreamLifecycleEvents,
			"seq", row.Seq,
			"dedup_key", row.DedupKey,
			"error", err,
		)
		return
	}
	s.metrics.RecordFailure(ctx, StreamLifecycleEvents, StagePoison)
	s.logger.Warn("analytics export: dead-lettered malformed lifecycle item",
		"stream", StreamLifecycleEvents,
		"seq", row.Seq,
		"dedup_key", row.DedupKey,
		"reason", valErr.Error(),
	)
}

func (s *LifecycleEventsStream) completeItems(ctx context.Context, seqs []int64) error {
	if bc, ok := s.store.(store.DurableQueueBatchCompleter); ok {
		n, err := bc.CompleteDurableItemsBatch(ctx, seqs, s.owner)
		if err != nil {
			return fmt.Errorf("complete lifecycle export batch: %w", err)
		}
		if n < len(seqs) {
			s.logger.Warn("analytics export: some lifecycle items lost lease before ack (at-least-once replay possible)",
				"stream", StreamLifecycleEvents,
				"expected", len(seqs),
				"completed", n,
			)
		}
		return nil
	}
	lost := 0
	for _, seq := range seqs {
		held, err := s.store.CompleteDurableItem(ctx, seq, s.owner)
		if err != nil {
			return fmt.Errorf("complete lifecycle export item %d: %w", seq, err)
		}
		if !held {
			lost++
		}
	}
	if lost > 0 {
		s.logger.Warn("analytics export: some lifecycle items lost lease before ack (at-least-once replay possible)",
			"stream", StreamLifecycleEvents,
			"expected", len(seqs),
			"lost", lost,
		)
	}
	return nil
}

func (s *LifecycleEventsStream) releaseItems(ctx context.Context, seqs []int64, now time.Time, maxAttempts int, cause error) {
	backoff := s.retryBackoff(maxAttempts)
	msg := "export batch failed"
	if cause != nil {
		msg = cause.Error()
	}
	failure := store.DurableQueueFailure{
		CountAttempt:  true,
		Permanent:     false,
		NextAttemptAt: now.UTC().Add(backoff),
		LastError:     msg,
	}
	if bc, ok := s.store.(store.DurableQueueBatchCompleter); ok {
		if _, err := bc.FailDurableItemsBatch(ctx, seqs, s.owner, failure); err != nil {
			s.logger.Warn("analytics export: failed to release lifecycle export batch",
				"stream", StreamLifecycleEvents,
				"count", len(seqs),
				"error", err,
			)
		}
		return
	}
	for _, seq := range seqs {
		if _, err := s.store.FailDurableItem(ctx, seq, s.owner, failure); err != nil {
			s.logger.Warn("analytics export: failed to release lifecycle export item",
				"stream", StreamLifecycleEvents,
				"seq", seq,
				"error", err,
			)
		}
	}
}

func (s *LifecycleEventsStream) retryBackoff(attempts int) time.Duration {
	if s.retryBackoffBase <= 0 {
		return 0
	}
	shift := attempts
	if shift < 0 {
		shift = 0
	}
	if shift > 8 {
		shift = 8
	}
	d := s.retryBackoffBase << shift
	if s.retryBackoffMax > 0 && d > s.retryBackoffMax {
		return s.retryBackoffMax
	}
	return d
}

// UnexportedLag implements Stream. It also records the stream's pending queue
// depth metric from the same DurableQueueStats sample.
func (s *LifecycleEventsStream) UnexportedLag(ctx context.Context, now time.Time) (time.Duration, error) {
	if s.store == nil {
		return 0, errors.New("lifecycle_events stream: durable queue store is nil")
	}
	now = now.UTC()
	stats, err := s.store.DurableQueueStats(ctx, s.kind, "", now)
	if err != nil {
		return 0, err
	}
	s.metrics.RecordQueueDepth(ctx, StreamLifecycleEvents, stats.Pending)
	if stats.Oldest == nil {
		return 0, nil
	}
	lag := now.Sub(stats.Oldest.UTC())
	if lag < 0 {
		return 0, nil
	}
	return lag, nil
}

// Maintain implements Maintainer. It bounds queue growth (age, row cap, and
// poisoned items) even while object storage writes are failing, counting and
// logging every drop without PII.
func (s *LifecycleEventsStream) Maintain(ctx context.Context, now time.Time) error {
	if s.store == nil {
		return nil
	}
	now = now.UTC()
	for pass := 0; pass < defaultLifecycleMaxTrimPasses; pass++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		trim, err := s.store.TrimDurableQueue(ctx, s.kind, now, s.maxAge, s.maxRows, s.maxPermanent)
		if err != nil {
			return fmt.Errorf("trim lifecycle export queue: %w", err)
		}
		s.reportTrimDrops(ctx, DropReasonAge, len(trim.Age))
		s.reportTrimDrops(ctx, DropReasonOverflow, len(trim.Overflow))
		s.reportTrimDrops(ctx, DropReasonPoison, len(trim.Poison))
		if !trim.More {
			break
		}
	}
	return nil
}

func (s *LifecycleEventsStream) reportTrimDrops(ctx context.Context, reason string, count int) {
	if count <= 0 {
		return
	}
	s.metrics.RecordDropped(ctx, StreamLifecycleEvents, reason, count)
	s.logger.Warn("analytics export: trimmed unexported lifecycle queue items",
		"stream", StreamLifecycleEvents,
		"kind", s.kind,
		"reason", reason,
		"count", count,
	)
}
