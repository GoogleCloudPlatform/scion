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
	s.analyticsExporter = exp
	return s.analyticsExporter
}

// analyticsExportHandler returns the 1-minute recurring singleton handler
// registered with Scheduler under store.LockAnalyticsExport. Gated behind
// tokenomics.analytics_export (re-checked on every tick).
func (s *Server) analyticsExportHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		if !s.experimentEnabled(experiments.TokenomicsAnalyticsExport) {
			return
		}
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

func (s *Server) recordAnalyticsExportUnavailable(ctx context.Context, stage string) {
	s.mu.Lock()
	m := s.analyticsExportMetricsLocked()
	stream := s.usageAnalyticsStreamLocked()
	st := s.store
	s.mu.Unlock()
	if m == nil {
		return
	}
	m.RecordFailure(ctx, analyticsexport.StreamUsageEvents, stage)
	if stream != nil && st != nil {
		now, err := st.DBNow(ctx)
		if err != nil {
			now = time.Now().UTC()
		}
		if lag, err := stream.UnexportedLag(ctx, now); err == nil {
			m.RecordLag(ctx, analyticsexport.StreamUsageEvents, lag)
		}
	}
}
