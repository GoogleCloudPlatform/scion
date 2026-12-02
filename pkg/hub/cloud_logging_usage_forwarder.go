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
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

const usageCloudLoggingForwarderJobName = "cloud-logging-usage-forwarder"

// usageCloudLoggingCursorProvider reads the forwarder's durable cursor directly
// from the store so UsageRetentionSweeper can enforce the cursor guard even
// when Cloud Logging is not configured or before the forwarder is constructed.
type usageCloudLoggingCursorProvider struct {
	store store.UsageCloudLoggingForwarderStore
}

func (p *usageCloudLoggingCursorProvider) UsageExportCursor(ctx context.Context) (*store.UsageExportCursor, error) {
	st, err := p.store.GetUsageCloudLoggingForwarderState(ctx)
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

// SetUsageCloudLoggingSink configures the Cloud Logging sink used by the
// tokenomics.cloud_logging_usage_forwarder singleton. In production this is
// wired only when Cloud Logging is enabled at startup; when nil, an enabled
// forwarder logs once, records a sink_unavailable metric, and never fails ingest.
func (s *Server) SetUsageCloudLoggingSink(sink telemetryemit.Sink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageCloudLoggingSink = sink
	s.usageCloudLoggingForwarder = nil
	if sink != nil {
		s.usageCloudLoggingSinkWarned = false
		s.usageCloudLoggingRetentionWarned = false
	}
}

// usageCloudLoggingRetentionGuardActive reports whether usage_events retention
// must hold for the forwarder cursor: the experiment is on AND a forwarder can
// actually be built (Cloud Logging sink present, hub_id valid). When the
// experiment is on but no forwarder can run, nothing will ever advance the
// cursor, so holding retention would stop usage_events cleanup forever; in that
// case the guard is released, with one warning and one config-failure metric.
func (s *Server) usageCloudLoggingRetentionGuardActive() bool {
	if !s.experimentEnabled(experiments.TokenomicsCloudLoggingUsageForwarder) {
		return false
	}
	if s.UsageCloudLoggingForwarder() != nil {
		return true
	}
	s.mu.Lock()
	warnNow := !s.usageCloudLoggingRetentionWarned
	s.usageCloudLoggingRetentionWarned = true
	hasSink := s.usageCloudLoggingSink != nil
	m := s.usageCloudLoggingForwarderMetricsLocked()
	s.mu.Unlock()
	if warnNow {
		slog.Warn("cloud logging usage forwarder: enabled but cannot run (missing Cloud Logging sink or invalid hub_id); not holding usage_events retention for its cursor", "sink_configured", hasSink)
		if m != nil {
			reason := analyticsexport.CLFailureReasonSinkUnavailable
			if hasSink {
				reason = analyticsexport.CLFailureReasonConfigInvalid
			}
			m.RecordFailure(context.Background(), analyticsexport.CLFailureClassConfig, reason)
		}
	}
	return false
}

func (s *Server) usageCloudLoggingCursorProviderLocked() UsageExportCursorProvider {
	if s.store == nil {
		return nil
	}
	return &usageCloudLoggingCursorProvider{store: s.store}
}

func (s *Server) usageCloudLoggingForwarderMetricsLocked() *analyticsexport.CloudLoggingForwarderMetrics {
	if s.usageCloudLoggingForwarderMetrics == nil {
		m, err := analyticsexport.NewCloudLoggingForwarderMetrics(nil)
		if err != nil {
			slog.Warn("cloud logging usage forwarder: failed to initialize OTel metrics", "error", err)
			return nil
		}
		s.usageCloudLoggingForwarderMetrics = m
	}
	return s.usageCloudLoggingForwarderMetrics
}

// UsageCloudLoggingForwarder returns (lazily constructing on first call) the
// Hub's Cloud Logging agent.usage forwarder. Returns nil if the Cloud Logging
// sink or store is not configured or hub_id is invalid.
func (s *Server) UsageCloudLoggingForwarder() *analyticsexport.CloudLoggingUsageForwarder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageCloudLoggingForwarder != nil {
		return s.usageCloudLoggingForwarder
	}
	if s.usageCloudLoggingSink == nil || s.store == nil {
		return nil
	}
	opts := []analyticsexport.CloudLoggingForwarderOption{
		analyticsexport.WithForwarderClock(s.store.DBNow),
		analyticsexport.WithForwarderProducerBuild(version.Short()),
	}
	if m := s.usageCloudLoggingForwarderMetricsLocked(); m != nil {
		opts = append(opts, analyticsexport.WithForwarderMetrics(m))
	}
	fwd, err := analyticsexport.NewCloudLoggingUsageForwarder(s.hubID, s.store, s.usageCloudLoggingSink, opts...)
	if err != nil {
		slog.Error("cloud logging usage forwarder: failed to construct forwarder", "error", err)
		return nil
	}
	s.usageCloudLoggingForwarder = fwd
	return s.usageCloudLoggingForwarder
}

// usageCloudLoggingForwarderHandler returns the 1-minute recurring singleton
// handler registered with Scheduler under store.LockCloudLoggingUsageForwarder.
// Gated behind tokenomics.cloud_logging_usage_forwarder (re-checked on every
// tick).
func (s *Server) usageCloudLoggingForwarderHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		if !s.experimentEnabled(experiments.TokenomicsCloudLoggingUsageForwarder) {
			return
		}
		fwd := s.UsageCloudLoggingForwarder()
		if fwd == nil {
			s.mu.Lock()
			hasSink := s.usageCloudLoggingSink != nil
			warnNow := !s.usageCloudLoggingSinkWarned
			if warnNow {
				s.usageCloudLoggingSinkWarned = true
			}
			m := s.usageCloudLoggingForwarderMetricsLocked()
			st := s.store
			s.mu.Unlock()

			reason := analyticsexport.CLFailureReasonSinkUnavailable
			if hasSink {
				reason = analyticsexport.CLFailureReasonConfigInvalid
			}
			if warnNow {
				if !hasSink {
					slog.Warn("cloud logging usage forwarder: enabled but Cloud Logging sink is not configured; skipping ticks until configured")
				} else {
					slog.Warn("cloud logging usage forwarder: enabled but forwarder configuration is invalid (check hub_id); skipping ticks")
				}
			}
			if m != nil {
				m.RecordFailure(ctx, analyticsexport.CLFailureClassConfig, reason)
				if st != nil {
					if state, err := st.GetUsageCloudLoggingForwarderState(ctx); err == nil {
						now, err := st.DBNow(ctx)
						if err != nil {
							now = time.Now().UTC()
						}
						if oldest, err := st.OldestUnexportedUsageEventReceivedAt(ctx, state.Cursor); err == nil {
							var lag time.Duration
							if oldest != nil {
								lag = now.UTC().Sub(oldest.UTC())
							}
							m.RecordLag(ctx, lag)
						}
					}
				}
			}
			return
		}
		fwd.RunTick(ctx, analyticsexport.DefaultCloudLoggingForwarderConfig())
	}
}
