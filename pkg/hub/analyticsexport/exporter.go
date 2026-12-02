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

// Package analyticsexport implements the Hub-to-object-storage analytics export
// framework (Tokenomics P8). Streams plug into Exporter via the Stream
// interface: fetch bounded batch -> NDJSON rows -> deterministic gzip +
// no-overwrite object write -> durable cursor/ack commit.
package analyticsexport

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// Default export parameters (matching opsettings defaults).
const (
	DefaultTickInterval      = 5 * time.Minute
	DefaultBatchSize         = 5000
	DefaultLagWindow         = 2 * time.Minute
	DefaultMaxBatchesPerTick = 10

	// minRemainingTickBudget prevents starting a new batch when the tick
	// context's deadline is too close to complete fetch + upload + ack cleanly.
	minRemainingTickBudget = 15 * time.Second
	// finalizeTimeout bounds Ack and Release calls, which run on a detached
	// context (context.WithoutCancel) so a tick deadline expiring right after
	// Upload still commits the cursor or releases a lease.
	finalizeTimeout = 5 * time.Second
	// tickIntervalTolerance subtracts a small margin from TickInterval so a
	// 1-minute scheduler landing a few milliseconds early still maintains a
	// steady ~12 objects/hour cadence at the 5m default.
	tickIntervalTolerance = 5 * time.Second
)

// Config controls one export tick across registered streams.
type Config struct {
	// TickInterval is the minimum interval between export runs per stream at
	// steady state. When a stream returns a full batch (len(Rows) >= BatchSize),
	// catch-up mode bypasses TickInterval until a partial or empty batch is
	// observed. Zero disables interval gating (useful in tests).
	TickInterval time.Duration
	// BatchSize is the maximum number of rows written per export object.
	BatchSize int
	// LagWindow is the commit-order safety lag for table-tailed streams.
	LagWindow time.Duration
	// MaxBatchesPerTick caps how many consecutive full batches a single stream
	// may export within one RunTick call during catch-up so one tick cannot
	// monopolize the singleton lock. Defaults to DefaultMaxBatchesPerTick.
	MaxBatchesPerTick int
}

// DefaultConfig returns the compiled default export configuration.
func DefaultConfig() Config {
	return Config{
		TickInterval:      DefaultTickInterval,
		BatchSize:         DefaultBatchSize,
		LagWindow:         DefaultLagWindow,
		MaxBatchesPerTick: DefaultMaxBatchesPerTick,
	}
}

func (c Config) normalized() Config {
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultBatchSize
	}
	if c.LagWindow < 0 {
		c.LagWindow = 0
	}
	if c.TickInterval < 0 {
		c.TickInterval = 0
	}
	if c.MaxBatchesPerTick <= 0 {
		c.MaxBatchesPerTick = DefaultMaxBatchesPerTick
	}
	return c
}

// WriteResult describes the object written for a non-empty Batch.
type WriteResult struct {
	ObjectPath string
	ExportULID string
	WrittenAt  time.Time
	RowCount   int
	BytesRaw   int
	BytesGzip  int
}

// Batch is one bounded slice of pre-serialized compact JSON rows from a Stream.
// Ack commits stream progress (advancing a durable cursor or completing leased
// durable queue items) and is called ONLY after the object write succeeds.
// Release is an optional hook called on any non-ack failure exit after
// NextBatch returned rows (encode, upload, or ack error) so leased streams
// (such as durable_queue_items) can release leases and record failure attempts.
type Batch struct {
	Rows    [][]byte
	Ack     func(ctx context.Context, res WriteResult) error
	Release func(ctx context.Context, err error)
}

// Stream is one logical analytics export stream (e.g. "usage_events",
// "lifecycle_events"). Additional streams plug into Exporter by implementing
// this interface.
type Stream interface {
	// Name returns the canonical stream path segment under
	// {hub_id}/analytics/v1/{name}/dt=YYYY-MM-DD/{ulid}.jsonl.gz.
	Name() string

	// NextBatch fetches up to cfg.BatchSize eligible rows. Returning an empty
	// Batch (len(Rows) == 0) with nil error causes the exporter to write no object.
	NextBatch(ctx context.Context, now time.Time, cfg Config) (Batch, error)

	// UnexportedLag returns the age of the oldest unexported record (0 when
	// caught up). Errors are logged and do not fail the export tick.
	UnexportedLag(ctx context.Context, now time.Time) (time.Duration, error)
}

// LastExportTimeProvider is an optional interface a Stream may implement so
// tick_interval gating survives Hub restarts without over-emitting objects.
type LastExportTimeProvider interface {
	LastExportAt(ctx context.Context) (*time.Time, error)
}

// Maintainer is an optional interface a Stream may implement for periodic
// housekeeping (such as trimming bounded durable queues). RunTick invokes
// Maintain once per tick regardless of whether the stream exported, skipped,
// or failed, so queue bounds are enforced even while object storage writes
// are failing.
type Maintainer interface {
	Maintain(ctx context.Context, now time.Time) error
}

// StreamRunReport summarizes one stream's outcome during a RunTick call.
type StreamRunReport struct {
	Stream          string
	Skipped         bool
	SkippedReason   string
	RowsExported    int
	BatchesExported int
	ObjectPath      string
	ObjectPaths     []string
	BytesRaw        int
	BytesGzip       int
	Lag             time.Duration
	CatchingUp      bool
	Stage           string
	Err             error
}

// RunReport summarizes one RunTick across all registered streams.
type RunReport struct {
	StartedAt time.Time
	Duration  time.Duration
	Streams   []StreamRunReport
}

// Option configures an Exporter.
type Option func(*Exporter)

// WithClock overrides the clock used for lag windows, dt partitioning, and ULIDs.
func WithClock(fn func(ctx context.Context) (time.Time, error)) Option {
	return func(e *Exporter) {
		if fn != nil {
			e.nowFn = fn
		}
	}
}

// WithULIDGenerator overrides ULID generation (primarily for deterministic tests).
func WithULIDGenerator(fn func(time.Time) (string, error)) Option {
	return func(e *Exporter) {
		if fn != nil {
			e.ulidFn = fn
		}
	}
}

// WithMetrics installs OTel metrics on the exporter.
func WithMetrics(m *Metrics) Option {
	return func(e *Exporter) {
		e.metrics = m
	}
}

// WithLogger sets the structured logger used by the exporter.
func WithLogger(l *slog.Logger) Option {
	return func(e *Exporter) {
		if l != nil {
			e.logger = l
		}
	}
}

// Exporter orchestrates periodic batch exports across registered Streams to
// Hub object storage with deterministic gzip, no-overwrite preconditions, and
// at-least-once cursor/ack advancement.
type Exporter struct {
	hubID   string
	storage storage.Storage
	metrics *Metrics
	nowFn   func(ctx context.Context) (time.Time, error)
	ulidFn  func(time.Time) (string, error)
	logger  *slog.Logger

	mu         sync.Mutex
	streams    []Stream
	lastTick   map[string]time.Time
	catchingUp map[string]bool
}

// NewExporter constructs an Exporter targeting hubID and st.
func NewExporter(hubID string, st storage.Storage, opts ...Option) (*Exporter, error) {
	if err := telemetrycontract.ValidateHubID(hubID); err != nil {
		return nil, fmt.Errorf("analytics exporter: invalid hub_id: %w", err)
	}
	if st == nil {
		return nil, fmt.Errorf("analytics exporter: storage is required")
	}
	e := &Exporter{
		hubID:      hubID,
		storage:    st,
		nowFn:      func(context.Context) (time.Time, error) { return time.Now().UTC(), nil },
		ulidFn:     NewULID,
		logger:     slog.Default(),
		lastTick:   make(map[string]time.Time),
		catchingUp: make(map[string]bool),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.metrics == nil {
		m, err := NewMetrics(nil)
		if err != nil {
			return nil, err
		}
		e.metrics = m
	}
	return e, nil
}

// RegisterStream appends a stream to the exporter.
func (e *Exporter) RegisterStream(s Stream) {
	if s == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.streams = append(e.streams, s)
}

// RunTick runs one bounded export pass across all registered streams.
func (e *Exporter) RunTick(ctx context.Context, cfg Config) RunReport {
	started := time.Now()
	cfg = cfg.normalized()

	now, err := e.nowFn(ctx)
	if err != nil {
		e.logger.Error("analytics export: failed to read clock", "error", err)
		return RunReport{StartedAt: started, Duration: time.Since(started)}
	}
	now = now.UTC()

	e.mu.Lock()
	streams := append([]Stream(nil), e.streams...)
	e.mu.Unlock()

	report := RunReport{
		StartedAt: started,
		Streams:   make([]StreamRunReport, 0, len(streams)),
	}
	for _, stream := range streams {
		sr := e.runStream(ctx, stream, now, cfg)
		report.Streams = append(report.Streams, sr)
	}
	report.Duration = time.Since(started)
	return report
}

func (e *Exporter) runStream(ctx context.Context, stream Stream, now time.Time, cfg Config) StreamRunReport {
	name := stream.Name()
	sr := StreamRunReport{Stream: name}
	defer e.runMaintain(ctx, stream, now)

	// At steady state, honor TickInterval (minus a small tolerance so a
	// whole-minute scheduler landing a few ms early keeps ~12 objects/hour).
	// While catching up after a full batch, bypass TickInterval so backlogs
	// drain promptly without waiting a full tick interval per batch.
	if cfg.TickInterval > 0 && !e.isCatchingUp(name) {
		effectiveInterval := cfg.TickInterval
		if effectiveInterval > tickIntervalTolerance {
			effectiveInterval -= tickIntervalTolerance
		}
		if last, ok := e.lastTickTime(ctx, stream); ok && now.Sub(last) < effectiveInterval {
			sr.Skipped = true
			sr.SkippedReason = "tick_interval_not_elapsed"
			return sr
		}
	}

	for batchIdx := 0; batchIdx < cfg.MaxBatchesPerTick; batchIdx++ {
		if ctx.Err() != nil {
			break
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < minRemainingTickBudget {
			if sr.BatchesExported == 0 {
				sr.Skipped = true
				sr.SkippedReason = "insufficient_tick_budget"
			}
			break
		}

		batch, err := stream.NextBatch(ctx, now, cfg)
		if err != nil {
			sr.Stage = StageFetch
			sr.Err = err
			e.metrics.recordFailure(ctx, name, StageFetch)
			e.observeLag(ctx, stream, now, &sr)
			e.logger.Error("analytics export: fetch batch failed", "stream", name, "error", err)
			return sr
		}

		if len(batch.Rows) == 0 {
			e.setCatchingUp(name, false)
			e.setLastTick(name, now)
			e.observeLag(ctx, stream, now, &sr)
			if sr.BatchesExported == 0 {
				sr.Skipped = true
				sr.SkippedReason = "empty_batch"
			}
			return sr
		}

		ndjson, err := EncodeNDJSON(batch.Rows)
		if err != nil {
			releaseBatch(ctx, batch, err)
			sr.Stage = StageEncode
			sr.Err = err
			e.metrics.recordFailure(ctx, name, StageEncode)
			e.observeLag(ctx, stream, now, &sr)
			e.logger.Error("analytics export: encode ndjson failed", "stream", name, "rows", len(batch.Rows), "error", err)
			return sr
		}
		gzBytes, err := GzipDeterministic(ndjson)
		if err != nil {
			releaseBatch(ctx, batch, err)
			sr.Stage = StageEncode
			sr.Err = err
			e.metrics.recordFailure(ctx, name, StageEncode)
			e.observeLag(ctx, stream, now, &sr)
			e.logger.Error("analytics export: gzip failed", "stream", name, "rows", len(batch.Rows), "error", err)
			return sr
		}

		exportULID, err := e.ulidFn(now)
		if err != nil {
			releaseBatch(ctx, batch, err)
			sr.Stage = StageEncode
			sr.Err = err
			e.metrics.recordFailure(ctx, name, StageEncode)
			e.observeLag(ctx, stream, now, &sr)
			e.logger.Error("analytics export: generate ulid failed", "stream", name, "error", err)
			return sr
		}

		objectPath := ObjectPath(e.hubID, name, now, exportULID)
		zero := int64(0)
		_, err = e.storage.Upload(ctx, objectPath, bytes.NewReader(gzBytes), storage.UploadOptions{
			ContentType:       ContentTypeNDJSON,
			IfGenerationMatch: &zero,
		})
		if err != nil {
			releaseBatch(ctx, batch, err)
			sr.Stage = StageWrite
			sr.Err = err
			e.metrics.recordFailure(ctx, name, StageWrite)
			e.observeLag(ctx, stream, now, &sr)
			e.logger.Error("analytics export: object write failed",
				"stream", name,
				"object_path", objectPath,
				"rows", len(batch.Rows),
				"error", err,
			)
			return sr
		}

		writeRes := WriteResult{
			ObjectPath: objectPath,
			ExportULID: exportULID,
			WrittenAt:  now,
			RowCount:   len(batch.Rows),
			BytesRaw:   len(ndjson),
			BytesGzip:  len(gzBytes),
		}
		if batch.Ack != nil {
			ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
			ackErr := batch.Ack(ackCtx, writeRes)
			ackCancel()
			if ackErr != nil {
				releaseBatch(ctx, batch, ackErr)
				sr.Stage = StageAck
				sr.ObjectPath = objectPath
				sr.Err = ackErr
				e.metrics.recordFailure(ctx, name, StageAck)
				e.observeLag(ctx, stream, now, &sr)
				e.logger.Error("analytics export: cursor/ack commit failed after object write",
					"stream", name,
					"object_path", objectPath,
					"rows", len(batch.Rows),
					"error", ackErr,
				)
				return sr
			}
		}

		e.metrics.recordExport(ctx, name, len(batch.Rows))
		sr.BatchesExported++
		sr.RowsExported += len(batch.Rows)
		sr.ObjectPath = objectPath
		sr.ObjectPaths = append(sr.ObjectPaths, objectPath)
		sr.BytesRaw += len(ndjson)
		sr.BytesGzip += len(gzBytes)

		e.logger.Info("analytics export: batch exported",
			"stream", name,
			"object_path", objectPath,
			"rows", len(batch.Rows),
			"bytes_raw", len(ndjson),
			"bytes_gzip", len(gzBytes),
		)

		if len(batch.Rows) < cfg.BatchSize {
			// Partial batch means we drained the eligible backlog; return to
			// steady-state TickInterval cadence.
			e.setCatchingUp(name, false)
			e.setLastTick(name, now)
			break
		}
		// Full batch: stay in catch-up mode for subsequent batches (this tick
		// up to MaxBatchesPerTick, and on the next scheduler tick without
		// waiting TickInterval).
		e.setCatchingUp(name, true)
		sr.CatchingUp = true
	}

	e.observeLag(ctx, stream, now, &sr)
	return sr
}

func releaseBatch(ctx context.Context, batch Batch, err error) {
	if batch.Release != nil {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
		defer cancel()
		batch.Release(relCtx, err)
	}
}

func (e *Exporter) observeLag(ctx context.Context, stream Stream, now time.Time, sr *StreamRunReport) {
	lag, err := stream.UnexportedLag(ctx, now)
	if err != nil {
		e.logger.Warn("analytics export: failed to compute unexported lag", "stream", stream.Name(), "error", err)
		return
	}
	sr.Lag = lag
	e.metrics.recordLag(ctx, stream.Name(), lag)
}

func (e *Exporter) runMaintain(ctx context.Context, stream Stream, now time.Time) {
	m, ok := stream.(Maintainer)
	if !ok {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < finalizeTimeout {
		return
	}
	if err := m.Maintain(ctx, now); err != nil {
		e.metrics.recordFailure(ctx, stream.Name(), StageTrim)
		e.logger.Warn("analytics export: stream maintenance failed", "stream", stream.Name(), "error", err)
	}
}

func (e *Exporter) isCatchingUp(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.catchingUp[name]
}

func (e *Exporter) setCatchingUp(name string, v bool) {
	e.mu.Lock()
	e.catchingUp[name] = v
	e.mu.Unlock()
}

func (e *Exporter) lastTickTime(ctx context.Context, stream Stream) (time.Time, bool) {
	name := stream.Name()
	e.mu.Lock()
	memLast, hasMem := e.lastTick[name]
	e.mu.Unlock()

	if p, ok := stream.(LastExportTimeProvider); ok {
		if dbLast, err := p.LastExportAt(ctx); err == nil && dbLast != nil {
			if !hasMem || dbLast.After(memLast) {
				return dbLast.UTC(), true
			}
		}
	}
	if hasMem {
		return memLast, true
	}
	return time.Time{}, false
}

func (e *Exporter) setLastTick(name string, t time.Time) {
	e.mu.Lock()
	e.lastTick[name] = t.UTC()
	e.mu.Unlock()
}
