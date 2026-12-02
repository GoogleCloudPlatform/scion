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

package opsettings

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// Compiled defaults and bounds for Hub analytics export settings (Tokenomics P8).
const (
	DefaultAnalyticsExportTickInterval = 5 * time.Minute
	MinAnalyticsExportTickInterval     = time.Minute
	MaxAnalyticsExportTickInterval     = 24 * time.Hour

	DefaultAnalyticsExportBatchSize = 5000
	MinAnalyticsExportBatchSize     = 500
	MaxAnalyticsExportBatchSize     = 50000

	DefaultAnalyticsExportLagWindow = 2 * time.Minute
	MinAnalyticsExportLagWindow     = 30 * time.Second
	MaxAnalyticsExportLagWindow     = time.Hour
)

// ResolvedTelemetryAnalyticsExport holds validated, defaulted Hub analytics
// export settings ready for the exporter singleton.
type ResolvedTelemetryAnalyticsExport struct {
	TickInterval time.Duration
	BatchSize    int
	LagWindow    time.Duration
}

// DefaultResolvedTelemetryAnalyticsExport returns the compiled defaults for
// Hub analytics export.
func DefaultResolvedTelemetryAnalyticsExport() ResolvedTelemetryAnalyticsExport {
	return ResolvedTelemetryAnalyticsExport{
		TickInterval: DefaultAnalyticsExportTickInterval,
		BatchSize:    DefaultAnalyticsExportBatchSize,
		LagWindow:    DefaultAnalyticsExportLagWindow,
	}
}

// Resolve applies compiled defaults and defensive bounds clamping to s (which
// may be nil). Callers validating operator input should call
// ValidateTelemetryAnalyticsExport first.
func (s *TelemetryAnalyticsExportSettings) Resolve() ResolvedTelemetryAnalyticsExport {
	out := DefaultResolvedTelemetryAnalyticsExport()
	if s == nil {
		return out
	}
	if raw := strings.TrimSpace(s.TickInterval); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= MinAnalyticsExportTickInterval && d <= MaxAnalyticsExportTickInterval {
			out.TickInterval = d
		}
	}
	if s.BatchSize != nil {
		bs := *s.BatchSize
		if bs >= MinAnalyticsExportBatchSize && bs <= MaxAnalyticsExportBatchSize {
			out.BatchSize = bs
		}
	}
	if raw := strings.TrimSpace(s.LagWindow); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= MinAnalyticsExportLagWindow && d <= MaxAnalyticsExportLagWindow {
			out.LagWindow = d
		}
	}
	return out
}

// ValidateAnalyticsExportSettings validates telemetry.analytics_export.* values.
func ValidateAnalyticsExportSettings(s *TelemetryAnalyticsExportSettings) error {
	if s == nil {
		return nil
	}
	if raw := strings.TrimSpace(s.TickInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("telemetry.analytics_export.tick_interval: invalid duration %q: %w", s.TickInterval, err)
		}
		if d < MinAnalyticsExportTickInterval || d > MaxAnalyticsExportTickInterval {
			return fmt.Errorf("telemetry.analytics_export.tick_interval: must be between %s and %s, got %s",
				MinAnalyticsExportTickInterval, MaxAnalyticsExportTickInterval, d)
		}
	}
	if s.BatchSize != nil {
		bs := *s.BatchSize
		if bs < MinAnalyticsExportBatchSize || bs > MaxAnalyticsExportBatchSize {
			return fmt.Errorf("telemetry.analytics_export.batch_size: must be between %d and %d, got %d",
				MinAnalyticsExportBatchSize, MaxAnalyticsExportBatchSize, bs)
		}
	}
	if raw := strings.TrimSpace(s.LagWindow); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("telemetry.analytics_export.lag_window: invalid duration %q: %w", s.LagWindow, err)
		}
		if d < MinAnalyticsExportLagWindow || d > MaxAnalyticsExportLagWindow {
			return fmt.Errorf("telemetry.analytics_export.lag_window: must be between %s and %s, got %s",
				MinAnalyticsExportLagWindow, MaxAnalyticsExportLagWindow, d)
		}
	}
	return nil
}

// ValidateTelemetryAnalyticsExport applies ValidateAnalyticsExportSettings to a
// telemetry section JSON document. With no analytics_export object, the document
// is valid.
func ValidateTelemetryAnalyticsExport(doc json.RawMessage) []config.ValidationError {
	var ts TelemetrySettings
	if err := json.Unmarshal(doc, &ts); err != nil {
		return []config.ValidationError{{Message: "telemetry: " + err.Error()}}
	}
	if ts.AnalyticsExport == nil {
		return nil
	}
	if err := ValidateAnalyticsExportSettings(ts.AnalyticsExport); err != nil {
		return []config.ValidationError{{Path: "analytics_export", Message: err.Error()}}
	}
	return nil
}
