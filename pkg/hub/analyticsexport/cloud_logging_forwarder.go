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
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

// Default Cloud Logging usage forwarder parameters.
const (
	DefaultCLForwarderBatchSize         = 200
	DefaultCLForwarderMaxBatchesPerTick = 10
	DefaultCLForwarderLagWindow         = DefaultLagWindow
	DefaultCLForwarderMaxBacklogAge     = 72 * time.Hour
	DefaultCLForwarderMaxBacklogRows    = 100_000
)

// CloudLoggingForwarderStore is the store subset needed by
// CloudLoggingUsageForwarder.
type CloudLoggingForwarderStore interface {
	store.UsageAnalyticsExportStore
	store.UsageCloudLoggingForwarderStore
}

// CloudLoggingForwarderConfig controls one forwarding tick.
type CloudLoggingForwarderConfig struct {
	// BatchSize is the maximum number of usage_events fetched per batch.
	BatchSize int
	// MaxBatchesPerTick caps how many consecutive batches are processed per tick.
	MaxBatchesPerTick int
	// LagWindow is the commit-order safety lag (received_at <= now - LagWindow).
	LagWindow time.Duration
	// MaxBacklogAge bounds how old an unforwarded event may become before being
	// trimmed so extended Cloud Logging outages do not wedge usage_events
	// retention indefinitely. Zero disables age-based trimming.
	MaxBacklogAge time.Duration
	// MaxBacklogRows bounds the maximum number of eligible unforwarded rows
	// retained in the forwarder backlog before oldest rows are trimmed. Zero
	// disables row-count trimming.
	MaxBacklogRows int
}

// DefaultCloudLoggingForwarderConfig returns the compiled defaults for the
// Cloud Logging agent.usage forwarder.
func DefaultCloudLoggingForwarderConfig() CloudLoggingForwarderConfig {
	return CloudLoggingForwarderConfig{
		BatchSize:         DefaultCLForwarderBatchSize,
		MaxBatchesPerTick: DefaultCLForwarderMaxBatchesPerTick,
		LagWindow:         DefaultCLForwarderLagWindow,
		MaxBacklogAge:     DefaultCLForwarderMaxBacklogAge,
		MaxBacklogRows:    DefaultCLForwarderMaxBacklogRows,
	}
}

func (c CloudLoggingForwarderConfig) normalized() CloudLoggingForwarderConfig {
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultCLForwarderBatchSize
	}
	if c.MaxBatchesPerTick <= 0 {
		c.MaxBatchesPerTick = DefaultCLForwarderMaxBatchesPerTick
	}
	if c.LagWindow < 0 {
		c.LagWindow = 0
	}
	if c.MaxBacklogAge < 0 {
		c.MaxBacklogAge = 0
	}
	if c.MaxBacklogRows < 0 {
		c.MaxBacklogRows = 0
	}
	return c
}

// CloudLoggingForwarderReport summarizes one RunTick call.
type CloudLoggingForwarderReport struct {
	StartedAt         time.Time
	Duration          time.Duration
	Forwarded         int64
	Trimmed           int64
	PermanentFailures int64
	Lag               time.Duration
	Err               error
}

// CloudLoggingForwarderOption configures a CloudLoggingUsageForwarder.
type CloudLoggingForwarderOption func(*CloudLoggingUsageForwarder)

// WithForwarderClock overrides the clock used for lag windows and trim cutoffs.
func WithForwarderClock(fn func(ctx context.Context) (time.Time, error)) CloudLoggingForwarderOption {
	return func(f *CloudLoggingUsageForwarder) {
		if fn != nil {
			f.nowFn = fn
		}
	}
}

// WithForwarderMetrics installs OTel metrics on the forwarder.
func WithForwarderMetrics(m *CloudLoggingForwarderMetrics) CloudLoggingForwarderOption {
	return func(f *CloudLoggingUsageForwarder) {
		f.metrics = m
	}
}

// WithForwarderLogger sets the structured logger used by the forwarder.
func WithForwarderLogger(l *slog.Logger) CloudLoggingForwarderOption {
	return func(f *CloudLoggingUsageForwarder) {
		if l != nil {
			f.logger = l
		}
	}
}

// WithForwarderProducerBuild sets the producer_build envelope field emitted on
// forwarded agent.usage events.
func WithForwarderProducerBuild(build string) CloudLoggingForwarderOption {
	return func(f *CloudLoggingUsageForwarder) {
		f.producerBuild = build
	}
}

// CloudLoggingUsageForwarder tails committed usage_events in
// (received_at, event_id) order with commit-order lag safety and emits
// validated telemetrycontract.UsageEvent payloads to a telemetryemit.Sink
// (Cloud Logging's scion-analytics log in production).
//
// It persists its own durable cursor in hub_settings strictly AFTER successful
// sink emission (at-least-once delivery), bounds backlog with visible trimming
// when Cloud Logging is unavailable, and implements hub.UsageExportCursorProvider.
type CloudLoggingUsageForwarder struct {
	hubID         string
	producerBuild string
	store         CloudLoggingForwarderStore
	sink          telemetryemit.Sink
	metrics       *CloudLoggingForwarderMetrics
	nowFn         func(ctx context.Context) (time.Time, error)
	logger        *slog.Logger
}

// NewCloudLoggingUsageForwarder constructs a CloudLoggingUsageForwarder.
// sink may be nil at construction time if the caller only uses UsageExportCursor
// or checks UnforwardedLag; RunTick requires a non-nil sink.
func NewCloudLoggingUsageForwarder(hubID string, st CloudLoggingForwarderStore, sink telemetryemit.Sink, opts ...CloudLoggingForwarderOption) (*CloudLoggingUsageForwarder, error) {
	if err := telemetrycontract.ValidateHubID(hubID); err != nil {
		return nil, fmt.Errorf("cloud logging usage forwarder: invalid hub_id: %w", err)
	}
	if st == nil {
		return nil, fmt.Errorf("cloud logging usage forwarder: store is required")
	}
	f := &CloudLoggingUsageForwarder{
		hubID:  hubID,
		store:  st,
		sink:   sink,
		nowFn:  func(context.Context) (time.Time, error) { return time.Now().UTC(), nil },
		logger: slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.metrics == nil {
		m, err := NewCloudLoggingForwarderMetrics(nil)
		if err != nil {
			return nil, err
		}
		f.metrics = m
	}
	return f, nil
}

// UsageExportCursor returns the durable forwarding watermark for usage_events,
// satisfying hub.UsageExportCursorProvider. Returns (nil, nil) until the first
// event has been forwarded or trimmed, causing UsageRetentionSweeper to fail
// closed while the forwarder gate is active.
func (f *CloudLoggingUsageForwarder) UsageExportCursor(ctx context.Context) (*store.UsageExportCursor, error) {
	st, err := f.store.GetUsageCloudLoggingForwarderState(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil || st.Cursor == nil {
		return nil, nil
	}
	cur := *st.Cursor
	cur.ReceivedAt = cur.ReceivedAt.UTC()
	return &cur, nil
}

// UnforwardedLag returns the age of the oldest usage_events row strictly after
// the forwarder's durable cursor (0 when caught up).
func (f *CloudLoggingUsageForwarder) UnforwardedLag(ctx context.Context, now time.Time) (time.Duration, error) {
	st, err := f.store.GetUsageCloudLoggingForwarderState(ctx)
	if err != nil {
		return 0, err
	}
	return f.unforwardedLagFromCursor(ctx, st.Cursor, now)
}

func (f *CloudLoggingUsageForwarder) unforwardedLagFromCursor(ctx context.Context, cursor *store.UsageExportCursor, now time.Time) (time.Duration, error) {
	oldest, err := f.store.OldestUnexportedUsageEventReceivedAt(ctx, cursor)
	if err != nil {
		return 0, err
	}
	if oldest == nil {
		return 0, nil
	}
	lag := now.UTC().Sub(oldest.UTC())
	if lag < 0 {
		return 0, nil
	}
	return lag, nil
}

// RunTick executes one bounded forwarding pass: trims any backlog exceeding
// MaxBacklogAge / MaxBacklogRows, then forwards up to MaxBatchesPerTick batches
// of eligible rows to the sink, advancing the durable cursor only after
// successful sink emission.
func (f *CloudLoggingUsageForwarder) RunTick(ctx context.Context, cfg CloudLoggingForwarderConfig) CloudLoggingForwarderReport {
	started := time.Now()
	report := CloudLoggingForwarderReport{StartedAt: started}
	cfg = cfg.normalized()

	now, err := f.nowFn(ctx)
	if err != nil {
		f.logger.Error("cloud logging usage forwarder: failed to read clock", "error", err)
		report.Err = err
		report.Duration = time.Since(started)
		return report
	}
	now = now.UTC()

	state, err := f.store.GetUsageCloudLoggingForwarderState(ctx)
	if err != nil {
		f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonLoadState)
		f.logger.Error("cloud logging usage forwarder: failed to load state", "error", err)
		report.Err = err
		report.Duration = time.Since(started)
		return report
	}
	cursor := state.Cursor

	if f.sink == nil {
		f.metrics.RecordFailure(ctx, CLFailureClassConfig, CLFailureReasonSinkUnavailable)
		f.observeLag(ctx, cursor, now, &report)
		report.Err = fmt.Errorf("cloud logging usage forwarder: sink is not configured")
		report.Duration = time.Since(started)
		return report
	}

	receivedBefore := now.Add(-cfg.LagWindow)

	// First enable (no cursor): forward-only. Start at now - lag instead of
	// replaying the whole retained ledger (which would flood Cloud Logging
	// with up to the backlog bound of historical rows). The cursor is
	// persisted immediately so the retention guard also sees it.
	if cursor == nil {
		cursor = &store.UsageExportCursor{ReceivedAt: receivedBefore}
		if saveErr := f.saveCursor(ctx, cursor, state.LastForwardedAt); saveErr != nil {
			f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonSaveState)
			f.logger.Error("cloud logging usage forwarder: failed to persist initial cursor", "error", saveErr)
			report.Err = saveErr
			report.Duration = time.Since(started)
			return report
		}
		f.logger.Info("cloud logging usage forwarder: first enable, forwarding only rows received after the cursor start",
			"cursor_received_at", receivedBefore.UTC().Format(time.RFC3339Nano))
	}

	// 1. Bounded backlog trimming (age first, then row count). Trimming advances
	// only the forwarder's cursor in hub_settings (never deletes usage_events
	// rows directly) so extended Cloud Logging outages cannot wedge DB retention.
	if cfg.MaxBacklogAge > 0 {
		ageCutoff := now.Add(-cfg.MaxBacklogAge)
		if ageCutoff.After(receivedBefore) {
			ageCutoff = receivedBefore
		}
		trimCur, skipped, trimErr := f.store.TrimUsageEventsBeforeAge(ctx, cursor, ageCutoff)
		if trimErr != nil {
			f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonTrim)
			f.logger.Error("cloud logging usage forwarder: age trim query failed", "error", trimErr)
			f.observeLag(ctx, cursor, now, &report)
			report.Err = trimErr
			report.Duration = time.Since(started)
			return report
		}
		if skipped > 0 && trimCur != nil {
			if saveErr := f.saveCursor(ctx, trimCur, state.LastForwardedAt); saveErr != nil {
				f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonSaveState)
				f.logger.Error("cloud logging usage forwarder: failed to persist age-trim cursor", "error", saveErr)
				f.observeLag(ctx, cursor, now, &report)
				report.Err = saveErr
				report.Duration = time.Since(started)
				return report
			}
			cursor = trimCur
			report.Trimmed += skipped
			f.metrics.RecordTrimmed(ctx, skipped, CLTrimReasonAge)
			f.logger.Warn("cloud logging usage forwarder: trimmed unforwarded backlog exceeding max age",
				"trimmed", skipped,
				"max_backlog_age", cfg.MaxBacklogAge.String(),
				"new_cursor_event_id", trimCur.EventID,
			)
		}
	}

	if cfg.MaxBacklogRows > 0 {
		trimCur, skipped, trimErr := f.store.TrimUsageEventsExcessRows(ctx, cursor, receivedBefore, cfg.MaxBacklogRows)
		if trimErr != nil {
			f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonTrim)
			f.logger.Error("cloud logging usage forwarder: excess-row trim query failed", "error", trimErr)
			f.observeLag(ctx, cursor, now, &report)
			report.Err = trimErr
			report.Duration = time.Since(started)
			return report
		}
		if skipped > 0 && trimCur != nil {
			if saveErr := f.saveCursor(ctx, trimCur, state.LastForwardedAt); saveErr != nil {
				f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonSaveState)
				f.logger.Error("cloud logging usage forwarder: failed to persist row-trim cursor", "error", saveErr)
				f.observeLag(ctx, cursor, now, &report)
				report.Err = saveErr
				report.Duration = time.Since(started)
				return report
			}
			cursor = trimCur
			report.Trimmed += skipped
			f.metrics.RecordTrimmed(ctx, skipped, CLTrimReasonMaxRows)
			f.logger.Warn("cloud logging usage forwarder: trimmed unforwarded backlog exceeding max rows",
				"trimmed", skipped,
				"max_backlog_rows", cfg.MaxBacklogRows,
				"new_cursor_event_id", trimCur.EventID,
			)
		}
	}

	// 2. Forward bounded batches in (received_at, event_id) order.
	for batchIdx := 0; batchIdx < cfg.MaxBatchesPerTick; batchIdx++ {
		if ctx.Err() != nil {
			break
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < minRemainingTickBudget {
			break
		}

		events, listErr := f.store.ListUsageEventsForExport(ctx, cursor, receivedBefore, cfg.BatchSize)
		if listErr != nil {
			f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonFetch)
			f.logger.Error("cloud logging usage forwarder: fetch batch failed", "error", listErr)
			report.Err = listErr
			break
		}
		if len(events) == 0 {
			break
		}

		var lastCommitted *store.UsageExportCursor
		var batchForwarded int64
		var batchStoppedOnError bool

		for _, ev := range events {
			evCursor := &store.UsageExportCursor{
				ReceivedAt: ev.ReceivedAt.UTC(),
				EventID:    ev.EventID,
			}

			contractEv, convErr := UsageEventToContract(ev, f.hubID, f.producerBuild)
			if convErr != nil {
				f.metrics.RecordFailure(ctx, telemetryemit.ClassPermanent.String(), telemetryemit.ReasonInvalidPayload)
				f.metrics.RecordTrimmed(ctx, 1, CLTrimReasonPermanentFailure)
				report.Trimmed++
				report.PermanentFailures++
				f.logger.Warn("cloud logging usage forwarder: skipping usage event failing contract validation",
					"event_id", ev.EventID,
					"error", convErr,
				)
				lastCommitted = evCursor
				continue
			}

			payload, marshalErr := telemetrycontract.Marshal(contractEv)
			if marshalErr != nil {
				f.metrics.RecordFailure(ctx, telemetryemit.ClassPermanent.String(), telemetryemit.ReasonInvalidPayload)
				f.metrics.RecordTrimmed(ctx, 1, CLTrimReasonPermanentFailure)
				report.Trimmed++
				report.PermanentFailures++
				f.logger.Warn("cloud logging usage forwarder: skipping usage event failing contract marshal",
					"event_id", ev.EventID,
					"error", marshalErr,
				)
				lastCommitted = evCursor
				continue
			}

			if len(payload) > telemetryemit.MaxCloudLoggingEntryBytes {
				f.metrics.RecordFailure(ctx, telemetryemit.ClassPermanent.String(), telemetryemit.ReasonTooLarge)
				f.metrics.RecordTrimmed(ctx, 1, CLTrimReasonTooLarge)
				report.Trimmed++
				report.PermanentFailures++
				f.logger.Warn("cloud logging usage forwarder: skipping oversized usage event",
					"event_id", ev.EventID,
					"bytes", len(payload),
					"max_bytes", telemetryemit.MaxCloudLoggingEntryBytes,
				)
				lastCommitted = evCursor
				continue
			}

			if emitErr := f.sink.Emit(ctx, payload); emitErr != nil {
				class, reason := telemetryemit.Classify(emitErr)
				f.metrics.RecordFailure(ctx, class.String(), reason)
				if class == telemetryemit.ClassPermanent {
					trimReason := CLTrimReasonPermanentFailure
					if reason == telemetryemit.ReasonTooLarge {
						trimReason = CLTrimReasonTooLarge
					}
					f.metrics.RecordTrimmed(ctx, 1, trimReason)
					report.Trimmed++
					report.PermanentFailures++
					f.logger.Warn("cloud logging usage forwarder: skipping permanently rejected event",
						"event_id", ev.EventID,
						"reason", reason,
						"error", emitErr,
					)
					lastCommitted = evCursor
					continue
				}
				// Transient or blocked failure: stop immediately without
				// advancing cursor past this event so the next tick retries it.
				report.Err = emitErr
				batchStoppedOnError = true
				f.logger.Warn("cloud logging usage forwarder: sink emit failed; stopping tick for retry",
					"class", class.String(),
					"reason", reason,
					"event_id", ev.EventID,
					"error", emitErr,
				)
				break
			}

			batchForwarded++
			lastCommitted = evCursor
		}

		if lastCommitted != nil {
			lastFwd := state.LastForwardedAt
			if batchForwarded > 0 {
				t := now
				lastFwd = &t
			}
			if saveErr := f.saveCursor(ctx, lastCommitted, lastFwd); saveErr != nil {
				f.metrics.RecordFailure(ctx, CLFailureClassStore, CLFailureReasonSaveState)
				f.logger.Error("cloud logging usage forwarder: failed to persist cursor after emit", "error", saveErr)
				report.Err = saveErr
				break
			}
			cursor = lastCommitted
			state.LastForwardedAt = lastFwd
			if batchForwarded > 0 {
				report.Forwarded += batchForwarded
				f.metrics.RecordForwarded(ctx, batchForwarded)
			}
		}

		if batchStoppedOnError || len(events) < cfg.BatchSize {
			break
		}
	}

	f.observeLag(ctx, cursor, now, &report)
	report.Duration = time.Since(started)
	return report
}

func (f *CloudLoggingUsageForwarder) saveCursor(ctx context.Context, cursor *store.UsageExportCursor, lastForwardedAt *time.Time) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
	defer cancel()
	return f.store.SaveUsageCloudLoggingForwarderState(saveCtx, &store.UsageCloudLoggingForwarderState{
		Cursor:          cursor,
		LastForwardedAt: lastForwardedAt,
	})
}

func (f *CloudLoggingUsageForwarder) observeLag(ctx context.Context, cursor *store.UsageExportCursor, now time.Time, report *CloudLoggingForwarderReport) {
	lag, err := f.unforwardedLagFromCursor(ctx, cursor, now)
	if err != nil {
		f.logger.Warn("cloud logging usage forwarder: failed to compute unforwarded lag", "error", err)
		return
	}
	report.Lag = lag
	f.metrics.RecordLag(ctx, lag)
}

// SourceSchemaVersionHubSynthesized is the source_schema_version of agent.usage
// events whose provenance fields were synthesized by the Hub because the
// usage_events row predates persisted provenance. Consumers that need exact
// provenance should filter these out.
const SourceSchemaVersionHubSynthesized = "hub-synthesized-1"

// hasStoredProvenance reports whether ingest recorded provenance for ev. The
// four columns are written together, so identity_ambiguous being non-NULL
// marks a row with stored provenance.
func hasStoredProvenance(ev *store.UsageEvent) bool {
	return ev.IdentityAmbiguous != nil
}

// UsageEventToContract converts a committed store.UsageEvent row into a
// validated telemetrycontract.UsageEvent (event_type = "agent.usage") for
// Cloud Logging emission.
//
// Provenance (input_derivation, identity_ambiguous, source_occurrence,
// source_event_id) is forwarded from the values stored at ingest. Rows ingested
// before those columns existed have NULL provenance; they are forwarded with
// source_schema_version = SourceSchemaVersionHubSynthesized and conservative
// values (identity_ambiguous = true unless the identity kind is request_id,
// occurrence 1, input_derivation "reported" when input is present).
// SessionID is intentionally omitted (usage_events stores only session_id_hash).
func UsageEventToContract(ev *store.UsageEvent, defaultHubID, producerBuild string) (*telemetrycontract.UsageEvent, error) {
	if ev == nil {
		return nil, fmt.Errorf("usage event is nil")
	}
	hubID := ev.HubID
	if hubID == "" {
		hubID = defaultHubID
	}
	producerNS := hubID
	if producerNS == "" {
		producerNS = "scion-hub"
	}
	observedTS := ev.ReceivedAt
	if observedTS.IsZero() {
		observedTS = ev.EventTS
	}
	env := telemetrycontract.NewEnvelope(
		telemetrycontract.EventTypeUsage,
		ev.EventID,
		producerNS,
		ev.EventTS,
		observedTS,
	)
	env.HubID = hubID
	env.ProjectID = ev.ProjectID
	env.AgentID = ev.AgentID
	env.BrokerID = ev.BrokerID
	env.ProducerBuild = producerBuild

	harness := ev.Harness
	if harness == "" {
		harness = "unknown"
	}
	model := ev.Model
	if model == "" {
		model = telemetrycontract.UnknownModel
	}
	sourceKind := ev.SourceKind
	if sourceKind == "" {
		sourceKind = "hub.usage_ledger"
	}
	sourceIdentity := ev.SourceIdentity
	if sourceIdentity == "" {
		sourceIdentity = telemetrycontract.SourceIdentityNone
	}
	producerEpoch := ev.ProducerEpoch
	if producerEpoch == "" {
		producerEpoch = "hub-ledger"
	}
	producerSeq := ev.ProducerSeq
	if producerSeq < 1 {
		producerSeq = 1
	}

	var (
		schemaVersion     = "1"
		sourceEventID     string
		identityAmbiguous bool
		sourceOccurrence  int64 = 1
		inputDerivation   string
	)
	if hasStoredProvenance(ev) {
		// Forward exactly what ingest recorded.
		if ev.SourceEventID != nil {
			sourceEventID = *ev.SourceEventID
		}
		identityAmbiguous = *ev.IdentityAmbiguous
		if ev.SourceOccurrence != nil {
			sourceOccurrence = *ev.SourceOccurrence
		}
		if ev.InputDerivation != nil {
			inputDerivation = *ev.InputDerivation
		}
	} else {
		// Pre-migration row: provenance was never recorded. Synthesize
		// conservative values and mark them with a distinct schema version so
		// consumers can filter them out.
		schemaVersion = SourceSchemaVersionHubSynthesized
		switch sourceIdentity {
		case telemetrycontract.SourceIdentityRequestID:
			if ev.NativeRequestID != nil && *ev.NativeRequestID != "" {
				sourceEventID = *ev.NativeRequestID
			} else {
				sourceEventID = ev.EventID
			}
		case telemetrycontract.SourceIdentityComposite, telemetrycontract.SourceIdentityMetricInterval:
			sourceEventID = ev.EventID
			identityAmbiguous = true
		case telemetrycontract.SourceIdentityNone:
			identityAmbiguous = true
		}
		if ev.Input != nil {
			inputDerivation = telemetrycontract.InputDerivationReported
		}
	}

	malformed := []string{}
	if len(ev.MalformedFields) > 0 {
		malformed = append([]string(nil), ev.MalformedFields...)
	}

	out := &telemetrycontract.UsageEvent{
		Envelope:            env,
		UsageSource:         ev.UsageSource,
		SourceKind:          sourceKind,
		SourceSchemaVersion: schemaVersion,
		SourceEventID:       sourceEventID,
		SourceIdentity:      sourceIdentity,
		SourceOccurrence:    sourceOccurrence,
		IdentityAmbiguous:   identityAmbiguous,
		ProducerEpoch:       producerEpoch,
		ProducerSeq:         producerSeq,
		RunID:               ev.RunID,
		Harness:             harness,
		Model:               model,
		ModelSource:         ev.ModelSource,
		Status:              ev.Status,
		Calls:               ev.Calls,
		Input:               ev.Input,
		Output:              ev.Output,
		CacheRead:           ev.CacheRead,
		CacheWrite:          ev.CacheWrite,
		CacheWrite1h:        ev.CacheWrite1h,
		Reasoning:           ev.Reasoning,
		InputDerivation:     inputDerivation,
		TokenStatus:         ev.TokenStatus,
		MalformedFields:     malformed,
	}

	if ev.ReportedCostMicros != nil &&
		ev.ReportedCostCurrency != nil && *ev.ReportedCostCurrency != "" &&
		ev.ReportedCostSource != nil && *ev.ReportedCostSource != "" {
		out.ReportedCostMicros = ev.ReportedCostMicros
		out.ReportedCostCurrency = *ev.ReportedCostCurrency
		out.ReportedCostSource = *ev.ReportedCostSource
	}

	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}
