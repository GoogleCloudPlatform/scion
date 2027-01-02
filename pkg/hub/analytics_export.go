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
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetryemit"
)

const analyticsExportJobName = "analytics-export"

// analyticsExportConfig returns the resolved Hub analytics export settings from
// the server's active operational settings (falling back to compiled defaults).
func (s *Server) analyticsExportConfig() analyticsexport.Config {
	s.mu.RLock()
	ae := s.config.AnalyticsExport
	s.mu.RUnlock()
	resolved := ae.Resolve()
	return analyticsexport.Config{
		TickInterval:      resolved.TickInterval,
		BatchSize:         resolved.BatchSize,
		LagWindow:         resolved.LagWindow,
		MaxBatchesPerTick: analyticsexport.DefaultMaxBatchesPerTick,
	}
}

// usageAnalyticsStreamLocked returns (lazily constructing on first call) the
// usage_events export stream. Caller must hold s.mu.
func (s *Server) usageAnalyticsStreamLocked() *analyticsexport.UsageEventsStream {
	if s.analyticsUsageStream == nil && s.store != nil {
		s.analyticsUsageStream = analyticsexport.NewUsageEventsStream(s.store)
	}
	return s.analyticsUsageStream
}

// lifecycleAnalyticsStreamLocked returns (lazily constructing on first call)
// the lifecycle_events export stream when the store supports durable queues.
// Caller must hold s.mu.
func (s *Server) lifecycleAnalyticsStreamLocked() *analyticsexport.LifecycleEventsStream {
	if s.analyticsLifecycleStream == nil && s.store != nil {
		if dq, ok := s.store.(store.DurableQueueStore); ok {
			s.analyticsLifecycleStream = analyticsexport.NewLifecycleEventsStream(
				dq,
				analyticsexport.WithLifecycleClock(s.store.DBNow),
				analyticsexport.WithLifecycleMetrics(s.analyticsExportMetricsLocked()),
			)
		}
	}
	return s.analyticsLifecycleStream
}

// analyticsExportMetricsLocked returns (lazily constructing on first call) the
// shared OTel metrics for analytics export. Caller must hold s.mu.
func (s *Server) analyticsExportMetricsLocked() *analyticsexport.Metrics {
	if s.analyticsExportMetrics == nil {
		m, err := analyticsexport.NewMetrics(nil)
		if err != nil {
			slog.Warn("analytics export: failed to initialize OTel metrics", "error", err)
			return nil
		}
		s.analyticsExportMetrics = m
	}
	return s.analyticsExportMetrics
}

// AnalyticsExporter returns (lazily constructing on first call) the Hub's
// analytics exporter wired to Hub storage and registered streams. Returns nil
// if Hub storage or store is not configured.
func (s *Server) AnalyticsExporter() *analyticsexport.Exporter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.analyticsExporter != nil {
		return s.analyticsExporter
	}
	st := s.storage
	if st == nil || s.store == nil {
		return nil
	}
	opts := []analyticsexport.Option{
		analyticsexport.WithClock(s.store.DBNow),
	}
	if m := s.analyticsExportMetricsLocked(); m != nil {
		opts = append(opts, analyticsexport.WithMetrics(m))
	}
	exp, err := analyticsexport.NewExporter(s.hubID, st, opts...)
	if err != nil {
		slog.Error("analytics export: failed to construct exporter", "error", err)
		return nil
	}
	if stream := s.usageAnalyticsStreamLocked(); stream != nil {
		exp.RegisterStream(stream)
	}
	if stream := s.lifecycleAnalyticsStreamLocked(); stream != nil {
		exp.RegisterStream(stream)
	}
	if stream := messageAnalyticsStreamLocked(s); stream != nil {
		exp.RegisterStream(stream)
	}
	s.analyticsExporter = exp
	return s.analyticsExporter
}

// messageAnalyticsStreamLocked returns (lazily constructing on first call) the
// message_events export stream when the store implements
// store.MessageAnalyticsExportStore. Caller must hold s.mu.
func messageAnalyticsStreamLocked(s *Server) *analyticsexport.MessageEventsStream {
	if s.analyticsMessageStream == nil && s.store != nil {
		if ms, ok := s.store.(store.MessageAnalyticsExportStore); ok {
			s.analyticsMessageStream = analyticsexport.NewMessageEventsStream(
				ms,
				s.hubID,
				analyticsexport.WithMessageClock(s.store.DBNow),
			)
		}
	}
	return s.analyticsMessageStream
}

// wireMessageExportGuard attaches the message_events export cursor guard to sw
// when the server's store supports MessageAnalyticsExportStore, avoiding a
// typed-nil interface value when the stream is unavailable.
func wireMessageExportGuard(s *Server, sw *chatRetentionSweeper) {
	s.mu.Lock()
	ms := messageAnalyticsStreamLocked(s)
	s.mu.Unlock()
	if ms != nil {
		sw.messageExportCursor = ms
	}
	sw.messageExportEnabled = func() bool {
		return s.experimentEnabled(experiments.TokenomicsAnalyticsExport)
	}
}

// analyticsExportHandler returns the 1-minute recurring singleton handler
// registered with Scheduler under store.LockAnalyticsExport. Gated behind
// tokenomics.analytics_export (re-checked on every tick).
func (s *Server) analyticsExportHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		if !s.experimentEnabled(experiments.TokenomicsAnalyticsExport) {
			s.mu.Lock()
			s.lifecycleExportDepWarned = false
			s.mu.Unlock()
			return
		}
		s.checkLifecycleExportDependency(ctx)
		exp := s.AnalyticsExporter()
		if exp == nil {
			s.mu.RLock()
			hasStorage := s.storage != nil
			s.mu.RUnlock()
			if !hasStorage {
				s.recordAnalyticsExportUnavailable(ctx, analyticsexport.StageStorageUnavailable)
				slog.Warn("analytics export: enabled but Hub storage is not configured; skipping tick")
			} else {
				s.recordAnalyticsExportUnavailable(ctx, analyticsexport.StageConfigInvalid)
				slog.Warn("analytics export: enabled but exporter configuration is invalid (check hub_id); skipping tick")
			}
			return
		}
		exp.RunTick(ctx, s.analyticsExportConfig())
	}
}

// checkLifecycleExportDependency logs and records a metric once when
// tokenomics.analytics_export is enabled while hub.lifecycle_events is off or
// the lifecycle observer is refused (for example due to an unpinned hub ID),
// because lifecycle event derivation requires an active lifecycle observer.
func (s *Server) checkLifecycleExportDependency(ctx context.Context) {
	lifecycleOn := s.experimentEnabled(experiments.LifecycleEvents)
	obsState := s.lifecycleObserverState(lifecycleOn)
	if lifecycleOn && obsState == telemetryemit.ObserverStateEnabled {
		s.mu.Lock()
		s.lifecycleExportDepWarned = false
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	if s.lifecycleExportDepWarned {
		s.mu.Unlock()
		return
	}
	s.lifecycleExportDepWarned = true
	m := s.analyticsExportMetricsLocked()
	s.mu.Unlock()

	if !lifecycleOn {
		slog.Warn("analytics export: tokenomics.analytics_export is enabled but hub.lifecycle_events is off; lifecycle_events stream will not receive new events until hub.lifecycle_events is enabled")
	} else {
		slog.Warn("analytics export: tokenomics.analytics_export is enabled but lifecycle observer is refused; lifecycle_events stream will not receive new events until a pinned hub ID is configured",
			"lifecycle_observer_state", obsState)
	}
	if m != nil {
		m.RecordFailure(ctx, analyticsexport.StreamLifecycleEvents, analyticsexport.StageDependencyDisabled)
	}
}

func (s *Server) recordAnalyticsExportUnavailable(ctx context.Context, stage string) {
	s.mu.Lock()
	m := s.analyticsExportMetricsLocked()
	usageStream := s.usageAnalyticsStreamLocked()
	lifecycleStream := s.lifecycleAnalyticsStreamLocked()
	messageStream := messageAnalyticsStreamLocked(s)
	st := s.store
	s.mu.Unlock()

	now := time.Now().UTC()
	if st != nil {
		if dbNow, err := st.DBNow(ctx); err == nil {
			now = dbNow.UTC()
		}
	}
	if m != nil {
		m.RecordFailure(ctx, analyticsexport.StreamUsageEvents, stage)
		if usageStream != nil {
			if lag, err := usageStream.UnexportedLag(ctx, now); err == nil {
				m.RecordLag(ctx, analyticsexport.StreamUsageEvents, lag)
			}
		}
		if lifecycleStream != nil {
			m.RecordFailure(ctx, analyticsexport.StreamLifecycleEvents, stage)
			if lag, err := lifecycleStream.UnexportedLag(ctx, now); err == nil {
				m.RecordLag(ctx, analyticsexport.StreamLifecycleEvents, lag)
			}
		}
		if messageStream != nil {
			m.RecordFailure(ctx, analyticsexport.StreamMessageEvents, stage)
			if lag, err := messageStream.UnexportedLag(ctx, now); err == nil {
				m.RecordLag(ctx, analyticsexport.StreamMessageEvents, lag)
			}
		}
	}
	// Still enforce durable queue bounds when object storage is unavailable so
	// unexported lifecycle items cannot grow without bound.
	if lifecycleStream != nil {
		if err := lifecycleStream.Maintain(ctx, now); err != nil && m != nil {
			m.RecordFailure(ctx, analyticsexport.StreamLifecycleEvents, analyticsexport.StageTrim)
		}
	}
}
