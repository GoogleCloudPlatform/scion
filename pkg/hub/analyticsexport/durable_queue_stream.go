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
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Default lease, retry, and trim parameters for DurableQueueStream.
const (
	DefaultDurableQueueLeaseDuration    = 2 * time.Minute
	DefaultDurableQueueMaxAge           = 72 * time.Hour
	DefaultDurableQueueMaxRows          = 100_000
	DefaultDurableQueueMaxPermanent     = 1
	DefaultDurableQueueRetryBackoffBase = 5 * time.Second
	DefaultDurableQueueRetryBackoffMax  = 5 * time.Minute

	defaultDurableQueueMaxPoisonLoops = 10
	defaultDurableQueueMaxTrimPasses  = 5
)

// DurableQueuePayloadValidator validates one queued NDJSON payload before it is
// written to object storage. Returning a non-nil error isolates the item as a
// permanent poison failure so it never blocks valid rows.
type DurableQueuePayloadValidator func(payload []byte) error

// DurableQueueStreamOption configures a DurableQueueStream.
type DurableQueueStreamOption func(*DurableQueueStream)

// WithDurableQueueLeaseOwner sets the lease owner identity used when claiming
// durable_queue_items rows (defaults to a random per-stream UUID).
func WithDurableQueueLeaseOwner(owner string) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if owner != "" {
			s.owner = owner
		}
	}
}

// WithDurableQueueLeaseDuration sets the lease duration for claimed items.
func WithDurableQueueLeaseDuration(d time.Duration) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if d > 0 {
			s.leaseDuration = d
		}
	}
}

// WithDurableQueueMaxAge sets the maximum item age before trim drops unexported items.
func WithDurableQueueMaxAge(d time.Duration) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if d > 0 {
			s.maxAge = d
		}
	}
}

// WithDurableQueueMaxRows sets the maximum queue depth before trim drops overflow items.
func WithDurableQueueMaxRows(n int) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if n > 0 {
			s.maxRows = n
		}
	}
}

// WithDurableQueueMaxPermanent sets the permanent-failure poison threshold.
func WithDurableQueueMaxPermanent(n int) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if n > 0 {
			s.maxPermanent = n
		}
	}
}

// WithDurableQueueRetryBackoff sets the exponential retry backoff base and cap
// applied when releasing a batch after a transient export failure.
func WithDurableQueueRetryBackoff(base, max time.Duration) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if base >= 0 {
			s.retryBackoffBase = base
		}
		if max >= 0 {
			s.retryBackoffMax = max
		}
	}
}

// WithDurableQueueMetrics attaches the shared analytics export metrics so
// DurableQueueStream records queue depth, poison failures, and trim drops.
func WithDurableQueueMetrics(m *Metrics) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		s.metrics = m
	}
}

// WithDurableQueueLogger sets the structured logger used by DurableQueueStream.
func WithDurableQueueLogger(l *slog.Logger) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithDurableQueueClock sets the clock used at each batch claim to compute
// leaseUntil and retry backoff (typically store.DBNow), so a slow preceding
// stream during catch-up never leaves the batch with an already-expired lease.
// When nil, NextBatch falls back to the tick's now timestamp.
func WithDurableQueueClock(fn func(context.Context) (time.Time, error)) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// WithDurableQueueValidator overrides the payload validator run on each claimed
// row before including it in an export batch.
func WithDurableQueueValidator(fn DurableQueuePayloadValidator) DurableQueueStreamOption {
	return func(s *DurableQueueStream) {
		if fn != nil {
			s.validatePayload = fn
		}
	}
}

// DurableQueueStream exports pre-serialized NDJSON payloads from
// durable_queue_items of a given kind as gzipped NDJSON objects with
// ack-after-write, poison isolation, exponential retry backoff, and bounded
// queue trimming (maxAge=72h, maxRows=100_000 by default).
type DurableQueueStream struct {
	store            store.DurableQueueStore
	streamName       string
	kind             string
	owner            string
	leaseDuration    time.Duration
	maxAge           time.Duration
	maxRows          int
	maxPermanent     int
	retryBackoffBase time.Duration
	retryBackoffMax  time.Duration
	clock            func(context.Context) (time.Time, error)
	validatePayload  DurableQueuePayloadValidator
	metrics          *Metrics
	logger           *slog.Logger
	droppedTotal     atomic.Int64
}

var (
	_ Stream     = (*DurableQueueStream)(nil)
	_ Maintainer = (*DurableQueueStream)(nil)
)

// NewDurableQueueStream constructs a DurableQueueStream exporting durable queue
// items of `kind` to analytics stream `streamName`.
func NewDurableQueueStream(
	st store.DurableQueueStore,
	streamName string,
	kind string,
	opts ...DurableQueueStreamOption,
) *DurableQueueStream {
	s := &DurableQueueStream{
		store:            st,
		streamName:       streamName,
		kind:             kind,
		owner:            fmt.Sprintf("analytics-%s-export:%s", streamName, uuid.NewString()),
		leaseDuration:    DefaultDurableQueueLeaseDuration,
		maxAge:           DefaultDurableQueueMaxAge,
		maxRows:          DefaultDurableQueueMaxRows,
		maxPermanent:     DefaultDurableQueueMaxPermanent,
		retryBackoffBase: DefaultDurableQueueRetryBackoffBase,
		retryBackoffMax:  DefaultDurableQueueRetryBackoffMax,
		validatePayload:  ValidateJSONObjectPayload,
		logger:           slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// ValidateJSONObjectPayload checks that payload is a non-empty single-line
// JSON object suitable for NDJSON export.
func ValidateJSONObjectPayload(payload []byte) error {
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
	return nil
}

// Name implements Stream.
func (s *DurableQueueStream) Name() string {
	return s.streamName
}

// NextBatch implements Stream. It leases up to cfg.BatchSize items of s.kind,
// isolates malformed payloads as permanent failures so they never block valid
// rows, and returns valid payloads verbatim.
func (s *DurableQueueStream) NextBatch(ctx context.Context, now time.Time, cfg Config) (Batch, error) {
	if s.store == nil {
		return Batch{}, fmt.Errorf("%s stream: durable queue store is nil", s.streamName)
	}
	claimNow := now.UTC()
	if s.clock != nil {
		if t, err := s.clock(ctx); err == nil {
			claimNow = t.UTC()
		}
	}
	leaseUntil := claimNow.Add(s.leaseDuration)

	var validRows []store.DurableQueueRow
	for loop := 0; loop < defaultDurableQueueMaxPoisonLoops; loop++ {
		if ctx.Err() != nil {
			return Batch{}, ctx.Err()
		}
		claimed, err := s.store.ClaimDurableItems(ctx, s.kind, s.owner, claimNow, leaseUntil, cfg.BatchSize, s.maxPermanent)
		if err != nil {
			return Batch{}, fmt.Errorf("claim %s export queue items: %w", s.streamName, err)
		}
		if len(claimed) == 0 {
			return Batch{}, nil
		}

		for _, row := range claimed {
			if s.validatePayload != nil {
				if err := s.validatePayload(row.Payload); err != nil {
					s.failPoisonItem(ctx, row, claimNow, err)
					continue
				}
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

func (s *DurableQueueStream) failPoisonItem(ctx context.Context, row store.DurableQueueRow, now time.Time, valErr error) {
	_, err := s.store.FailDurableItem(ctx, row.Seq, s.owner, store.DurableQueueFailure{
		CountAttempt:  true,
		Permanent:     true,
		NextAttemptAt: now.UTC(),
		LastError:     fmt.Sprintf("malformed %s payload: %s", s.streamName, valErr.Error()),
	})
	if err != nil {
		s.logger.Warn("analytics export: failed to dead-letter malformed queue item",
			"stream", s.streamName,
			"seq", row.Seq,
			"dedup_key", row.DedupKey,
			"error", err,
		)
		return
	}
	s.metrics.RecordFailure(ctx, s.streamName, StagePoison)
	s.logger.Warn("analytics export: dead-lettered malformed queue item",
		"stream", s.streamName,
		"seq", row.Seq,
		"dedup_key", row.DedupKey,
		"reason", valErr.Error(),
	)
}

func (s *DurableQueueStream) completeItems(ctx context.Context, seqs []int64) error {
	if bc, ok := s.store.(store.DurableQueueBatchCompleter); ok {
		n, err := bc.CompleteDurableItemsBatch(ctx, seqs, s.owner)
		if err != nil {
			return fmt.Errorf("complete %s export batch: %w", s.streamName, err)
		}
		if n < len(seqs) {
			s.logger.Warn("analytics export: some queue items lost lease before ack (at-least-once replay possible)",
				"stream", s.streamName,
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
			return fmt.Errorf("complete %s export item %d: %w", s.streamName, seq, err)
		}
		if !held {
			lost++
		}
	}
	if lost > 0 {
		s.logger.Warn("analytics export: some queue items lost lease before ack (at-least-once replay possible)",
			"stream", s.streamName,
			"expected", len(seqs),
			"lost", lost,
		)
	}
	return nil
}

func (s *DurableQueueStream) releaseItems(ctx context.Context, seqs []int64, now time.Time, maxAttempts int, cause error) {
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
			s.logger.Warn("analytics export: failed to release export batch",
				"stream", s.streamName,
				"count", len(seqs),
				"error", err,
			)
		}
		return
	}
	for _, seq := range seqs {
		if _, err := s.store.FailDurableItem(ctx, seq, s.owner, failure); err != nil {
			s.logger.Warn("analytics export: failed to release export item",
				"stream", s.streamName,
				"seq", seq,
				"error", err,
			)
		}
	}
}

func (s *DurableQueueStream) retryBackoff(attempts int) time.Duration {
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
func (s *DurableQueueStream) UnexportedLag(ctx context.Context, now time.Time) (time.Duration, error) {
	if s.store == nil {
		return 0, fmt.Errorf("%s stream: durable queue store is nil", s.streamName)
	}
	now = now.UTC()
	stats, err := s.store.DurableQueueStats(ctx, s.kind, "", now)
	if err != nil {
		return 0, err
	}
	s.metrics.RecordQueueDepth(ctx, s.streamName, stats.Pending)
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
func (s *DurableQueueStream) Maintain(ctx context.Context, now time.Time) error {
	if s.store == nil {
		return nil
	}
	now = now.UTC()
	for pass := 0; pass < defaultDurableQueueMaxTrimPasses; pass++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		trim, err := s.store.TrimDurableQueue(ctx, s.kind, now, s.maxAge, s.maxRows, s.maxPermanent)
		if err != nil {
			return fmt.Errorf("trim %s export queue: %w", s.streamName, err)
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

func (s *DurableQueueStream) reportTrimDrops(ctx context.Context, reason string, count int) {
	if count <= 0 {
		return
	}
	total := s.droppedTotal.Add(int64(count))
	s.metrics.RecordDropped(ctx, s.streamName, reason, count)
	s.logger.Warn("analytics export: trimmed unexported queue items",
		"stream", s.streamName,
		"kind", s.kind,
		"reason", reason,
		"count", count,
		"analytics_export_dropped_total", total,
	)
}
